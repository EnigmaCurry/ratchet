package actor

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/EnigmaCurry/ratchet/internal/model"
)

const budgetPauseSweepInterval = 15 * time.Second

// budgetPauseSSEPayload is published as SSE event type "bot_budget_pause".
// It intentionally omits ModelLabel so non-owner Pod collaborators cannot
// learn private model names over broadcast SSE; viewers resolve the label via
// GET /api/bots/{id}/messages or their own /api/account/llm catalog.
type budgetPauseSSEPayload struct {
	Paused       bool      `json:"paused"`
	BotID        string    `json:"bot_id"`
	PodID        string    `json:"pod_id"`
	LLMModelID   string    `json:"llm_model_id,omitempty"`
	PauseReason  string    `json:"pause_reason,omitempty"`
	BudgetPeriod string    `json:"budget_period,omitempty"`
	TokenLimit   int64     `json:"token_limit,omitempty"`
	TokensUsed   int64     `json:"tokens_used,omitempty"`
	ResetAt      time.Time `json:"reset_at,omitempty"`
	PausedAt     time.Time `json:"paused_at,omitempty"`
}

// budgetHeadroomChecker is optionally implemented by *llm.Router so the
// pause-resume sweeper counts in-flight reservations alongside settled spend.
type budgetHeadroomChecker interface {
	CheckBudgetHeadroom(ctx context.Context, spenderUserID, botID string, target *model.LLMTarget, minNeeded int64, requireZeroReserved bool) error
}

type budgetPauseNoticeKey struct {
	modelID     string
	pauseReason string
}

type budgetReleaseKey struct {
	spenderUserID string
	modelRowID    string
}

const maxScopedBudgetReleaseKeys = 256

// reserveNeed is what the call needs that a pause has refused.
type reserveNeed struct {
	pausedAt time.Time // which pause: a bot can have another one by now
	tokens   int64
}

func (e *Engine) setInFlightReserveNeeded(pause model.BotBudgetPause, needed int64) {
	e.budgetPauseMu.Lock()
	defer e.budgetPauseMu.Unlock()
	if needed <= 0 {
		delete(e.inFlightReserveNeeded, pause.BotID)
		return
	}
	if e.inFlightReserveNeeded == nil {
		e.inFlightReserveNeeded = map[string]reserveNeed{}
	}
	e.inFlightReserveNeeded[pause.BotID] = reserveNeed{pausedAt: pause.PausedAt, tokens: needed}
}

// forgetInFlightReserveNeeded forgets what pause needs, but not what a later one does.
func (e *Engine) forgetInFlightReserveNeeded(pause model.BotBudgetPause) {
	e.budgetPauseMu.Lock()
	defer e.budgetPauseMu.Unlock()
	if e.inFlightReserveNeeded[pause.BotID].pausedAt.Equal(pause.PausedAt) {
		delete(e.inFlightReserveNeeded, pause.BotID)
	}
}

// getInFlightReserveNeeded returns 0 if it is not known.
func (e *Engine) getInFlightReserveNeeded(pause model.BotBudgetPause) int64 {
	e.budgetPauseMu.Lock()
	defer e.budgetPauseMu.Unlock()
	if n := e.inFlightReserveNeeded[pause.BotID]; n.pausedAt.Equal(pause.PausedAt) {
		return n.tokens
	}
	return 0
}

func (e *Engine) clearBudgetPauseRuntimeState(botID string) {
	e.budgetPauseMu.Lock()
	delete(e.inFlightReserveNeeded, botID)
	delete(e.budgetPauseNoticed, botID)
	e.budgetPauseMu.Unlock()
}

func (e *Engine) clearBudgetPauseNoticeEpisode(botID string) {
	e.budgetPauseMu.Lock()
	delete(e.budgetPauseNoticed, botID)
	e.budgetPauseMu.Unlock()
}

// shouldAppendBudgetPauseNotice enforces one timeline pause notice per pause
// episode ((model, pause_reason)): an episode ends when an LLM call succeeds,
// the turn finishes via Stop or another error, the pause clears because the
// model became unavailable, or the bot ends.
func (e *Engine) shouldAppendBudgetPauseNotice(ctx context.Context, pod model.Pod, botID string, existingPause *model.BotBudgetPause, pause model.BotBudgetPause, noticeContent string) bool {
	if existingPause != nil &&
		existingPause.LLMModelID == pause.LLMModelID &&
		normalizeBudgetPauseReason(existingPause.PauseReason) == pause.PauseReason {
		return false
	}
	key := budgetPauseNoticeKey{
		modelID:     pause.LLMModelID,
		pauseReason: pause.PauseReason,
	}
	e.budgetPauseMu.Lock()
	prev, seen := e.budgetPauseNoticed[botID]
	if seen && prev == key {
		e.budgetPauseMu.Unlock()
		return false
	}
	e.budgetPauseMu.Unlock()

	// Cold post-restart fallback (only when !seen): if the bot's latest
	// timeline message is already the exact same pause notice body, suppress
	// a repeat without hiding a different model's or different period's notice.
	if !seen && !e.isPodLocked(pod) && e.deps.Store != nil {
		if msgs, err := e.deps.Store.ListMessages(ctx, botID, 0, 1); err == nil && len(msgs) == 1 {
			if msgs[0].EventType == model.EventErrorNotice &&
				strings.TrimSpace(msgs[0].Content) == strings.TrimSpace(noticeContent) {
				e.budgetPauseMu.Lock()
				if e.budgetPauseNoticed == nil {
					e.budgetPauseNoticed = map[string]budgetPauseNoticeKey{}
				}
				e.budgetPauseNoticed[botID] = key
				e.budgetPauseMu.Unlock()
				return false
			}
		}
	}

	e.budgetPauseMu.Lock()
	if e.budgetPauseNoticed == nil {
		e.budgetPauseNoticed = map[string]budgetPauseNoticeKey{}
	}
	e.budgetPauseNoticed[botID] = key
	e.budgetPauseMu.Unlock()
	return true
}

func (e *Engine) enqueueBudgetReleaseSweep(spenderUserID, modelRowID string) {
	if e.budgetReleaseCh == nil {
		return
	}
	sp := strings.TrimSpace(spenderUserID)
	mid := strings.TrimSpace(modelRowID)
	e.budgetPauseMu.Lock()
	if sp == "" || mid == "" {
		e.budgetReleaseAll = true
	} else if !e.budgetReleaseAll {
		if e.budgetReleasePending == nil {
			e.budgetReleasePending = map[budgetReleaseKey]struct{}{}
		}
		if len(e.budgetReleasePending) >= maxScopedBudgetReleaseKeys {
			e.budgetReleaseAll = true
			clear(e.budgetReleasePending)
		} else {
			e.budgetReleasePending[budgetReleaseKey{spenderUserID: sp, modelRowID: mid}] = struct{}{}
		}
	}
	e.budgetPauseMu.Unlock()
	select {
	case e.budgetReleaseCh <- struct{}{}:
	default:
	}
}

func (e *Engine) sweepReleasedBudgetGrants(ctx context.Context) int {
	e.budgetPauseMu.Lock()
	all := e.budgetReleaseAll
	e.budgetReleaseAll = false
	var keys []budgetReleaseKey
	if !all && len(e.budgetReleasePending) > 0 {
		keys = make([]budgetReleaseKey, 0, len(e.budgetReleasePending))
		for k := range e.budgetReleasePending {
			keys = append(keys, k)
		}
	}
	clear(e.budgetReleasePending)
	e.budgetPauseMu.Unlock()

	if all {
		return e.SweepBudgetPauses(ctx)
	}
	resumed := 0
	for _, k := range keys {
		if ctx.Err() != nil {
			break
		}
		pauses, err := e.deps.Store.ListBotBudgetPausesByGrant(ctx, k.spenderUserID, k.modelRowID)
		if err != nil || len(pauses) == 0 {
			continue
		}
		for _, p := range pauses {
			if ctx.Err() != nil {
				break
			}
			if e.tryResumeBudgetPausedBot(ctx, p, false) {
				resumed++
			}
		}
	}
	return resumed
}

// budgetReleaseHook is optionally implemented by *llm.Router so settling or
// cancelling an in-flight reservation wakes budgetPauseSweepLoop immediately
// without waiting for the 15 s periodic tick.
type budgetReleaseHook interface {
	SetBudgetReleasedHandler(fn func(spenderUserID, modelRowID string))
}

func normalizeBudgetPauseReason(raw string) string {
	if strings.EqualFold(strings.TrimSpace(raw), model.BudgetPauseReasonInFlight) {
		return model.BudgetPauseReasonInFlight
	}
	return model.BudgetPauseReasonExhausted
}

func (e *Engine) isBotBudgetPaused(ctx context.Context, botID string) (*model.BotBudgetPause, bool) {
	if e.deps.Store == nil || strings.TrimSpace(botID) == "" {
		return nil, false
	}
	p, err := e.deps.Store.GetBotBudgetPause(ctx, botID)
	if err != nil || p == nil {
		return nil, false
	}
	return p, true
}

func grantBudgetExceededErrorFromPause(pause *model.BotBudgetPause) *model.GrantBudgetExceededError {
	if pause == nil {
		return &model.GrantBudgetExceededError{
			PauseReason: model.BudgetPauseReasonExhausted,
			Reason:      "shared LLM model budget exhausted",
		}
	}
	pauseReason := normalizeBudgetPauseReason(pause.PauseReason)
	reason := "shared LLM model budget exhausted"
	if pauseReason == model.BudgetPauseReasonInFlight {
		reason = "in-flight calls are holding remaining budget headroom"
		if pause.TokenLimit > 0 && pause.BudgetPeriod != "" && !pause.ResetAt.IsZero() {
			reason = fmt.Sprintf("in-flight calls are holding remaining budget headroom — %s / %s tokens settled this %s; resets %s UTC",
				model.FormatTokenInt(pause.TokensUsed), model.FormatTokenInt(pause.TokenLimit), pause.BudgetPeriod, pause.ResetAt.UTC().Format("2006-01-02 15:04"))
		}
	} else if pause.TokenLimit > 0 && pause.BudgetPeriod != "" && !pause.ResetAt.IsZero() {
		reason = fmt.Sprintf("%s / %s tokens used this %s; resets %s UTC",
			model.FormatTokenInt(pause.TokensUsed), model.FormatTokenInt(pause.TokenLimit), pause.BudgetPeriod, pause.ResetAt.UTC().Format("2006-01-02 15:04"))
	} else if !pause.ResetAt.IsZero() {
		reason = fmt.Sprintf("resets %s UTC", pause.ResetAt.UTC().Format("2006-01-02 15:04"))
	}
	return &model.GrantBudgetExceededError{
		BotID:        pause.BotID,
		ModelRowID:   pause.LLMModelID,
		BudgetPeriod: pause.BudgetPeriod,
		TokenLimit:   pause.TokenLimit,
		TokensUsed:   pause.TokensUsed,
		ResetAt:      pause.ResetAt,
		PauseReason:  pauseReason,
		Reason:       reason,
	}
}

// pauseBotForBudget transitions a bot or task into a durable paused_budget
// state when a shared-model grant budget is exhausted.
//
// When needsContinuation is false (iter == 0 and no approved bash command ran
// yet), the claimed mailbox events are parked back as paused_budget so they
// replay cleanly on resume. When needsContinuation is true (iter > 0 after
// tool calls/results were appended, or after executePendingApprovedEvents
// already executed an approved command), the original mailbox events are marked
// done and one synthetic continuation paused_budget row is enqueued with
// preserved wake-source and peer-requester metadata so resume never relocates
// user messages across tool-call framing, never re-runs or drops an executed
// approval, and never loses cross-bot relay provenance.
//
// It returns stop if the pause could not be stored: the events are queued again, and the
// bot's loop is to end (see runTurn).
func (e *Engine) pauseBotForBudget(
	ctx context.Context,
	pod model.Pod,
	bot model.Bot,
	ev *model.MailboxEvent,
	preDrained []model.MailboxEvent,
	needsContinuation bool,
	purpose string,
	turnEv turnEventContext,
	budgetErr error,
) (stop bool) {
	// Never pause an ending, archived, or closed bot/task.
	if e.isHeld(bot.ID) || bot.Archived || (bot.IsTask() && bot.TaskStatus == model.TaskStatusClosed) {
		status := model.MailboxDone
		if e.isEnding(bot.ID) {
			status = model.MailboxPending
		}
		_ = e.deps.Store.UpdateMailboxStatus(ctx, ev.ID, status)
		for i := range preDrained {
			_ = e.deps.Store.UpdateMailboxStatus(ctx, preDrained[i].ID, status)
		}
		return false
	}

	now := e.now()
	var gbe *model.GrantBudgetExceededError
	_ = errors.As(budgetErr, &gbe)

	normPurpose := "chat"
	if strings.EqualFold(strings.TrimSpace(purpose), "vision") {
		normPurpose = "vision"
	}

	pause := model.BotBudgetPause{
		BotID:       bot.ID,
		PodID:       pod.ID,
		SpenderID:   podOwnerID(pod),
		Purpose:     normPurpose,
		PauseReason: model.BudgetPauseReasonExhausted,
		PausedAt:    now,
	}
	if gbe != nil {
		pause.LLMModelID = strings.TrimSpace(gbe.ModelRowID)
		pause.PauseReason = normalizeBudgetPauseReason(gbe.PauseReason)
		pause.BudgetPeriod = strings.TrimSpace(gbe.BudgetPeriod)
		pause.TokenLimit = gbe.TokenLimit
		pause.TokensUsed = gbe.TokensUsed
		pause.ResetAt = gbe.ResetAt.UTC()
	}

	// Ensure no pending bash approval card stays open forever while paused.
	e.cancelPendingBashApprovalsForBudgetPause(ctx, pod, bot, now)

	if pause.PauseReason == model.BudgetPauseReasonInFlight && gbe != nil && gbe.ReserveNeeded > 0 {
		e.setInFlightReserveNeeded(pause, gbe.ReserveNeeded)
	} else {
		e.setInFlightReserveNeeded(pause, 0)
	}

	existingPause, _ := e.deps.Store.GetBotBudgetPause(ctx, bot.ID)
	logMsg := "Model grant budget exhausted"
	if pause.PauseReason == model.BudgetPauseReasonInFlight {
		logMsg = "Model grant budget headroom held by in-flight calls"
	}
	// Append the pause notice and record budgetPauseNoticed BEFORE persisting
	// bot_budget_pauses so any concurrent resume/revoke or reader observing the
	// pause row sees both the timeline notice and notice-episode state already committed.
	// Log at info (never warn/error, so admins do not get flooded with red toasts)
	// once per pause episode, omitting private grantee Pod/Bot names.
	noticeContent := formatGrantBudgetExceededNotice(budgetErr)
	if e.shouldAppendBudgetPauseNotice(ctx, pod, bot.ID, existingPause, pause, noticeContent) {
		e.recordLog("info", "llm", model.Pod{}, model.Bot{}, logMsg, "")
		e.appendErrorNotice(ctx, pod, bot, ev.ChainID, ev.HopCount, noticeContent)
	}
	// The events are parked only after this: without the row nothing would resume them.
	parked := model.MailboxPausedBudget
	if err := retryStore(ctx, func(ctx context.Context) error { return e.deps.Store.UpsertBotBudgetPause(ctx, pause) }); err != nil {
		e.recordLog("error", "actor", pod, bot, "Failed to store a budget pause; the bot's events stay queued and are tried again", err.Error())
		parked, stop = model.MailboxPending, true
	}
	if !needsContinuation {
		_ = e.deps.Store.UpdateMailboxStatus(ctx, ev.ID, parked)
		for i := range preDrained {
			_ = e.deps.Store.UpdateMailboxStatus(ctx, preDrained[i].ID, parked)
		}
	} else {
		var originReq *model.BashApprovalRequester
		if turnEv.requester.botID != "" {
			originReq = &model.BashApprovalRequester{
				BotID:   turnEv.requester.botID,
				PodID:   turnEv.requester.podID,
				ChainID: turnEv.requester.chainID,
				Hop:     turnEv.requester.hop,
				TaskID:  turnEv.requester.taskID,
			}
		}
		var wsPtr *model.BashApprovalWakeSource
		if turnEv.wakeInitialized {
			wsCopy := turnEv.wakeSource
			wsPtr = &wsCopy
		}
		contPayload, _ := json.Marshal(inboxPayload{
			AlreadyAppended:    true,
			MessageSeq:         0,
			ApprovalWakeSource: wsPtr,
			ApprovalRequester:  originReq,
			OriginNonHuman:     turnEv.nonHumanTainted,
			OriginRequester:    originReq,
		})
		chainID := turnEv.chainID
		if chainID == "" {
			chainID = ev.ChainID
		}
		_, _ = e.deps.Store.EnqueueMailbox(ctx, model.MailboxEvent{
			BotID:     bot.ID,
			PodID:     pod.ID,
			EventType: ev.EventType,
			Payload:   contPayload,
			ChainID:   chainID,
			HopCount:  turnEv.hop,
			Status:    parked,
			CreatedAt: now,
		})
		// Only now, so that an archive at any moment finds something to drop.
		_ = e.deps.Store.UpdateMailboxStatus(ctx, ev.ID, model.MailboxDone)
		for i := range preDrained {
			_ = e.deps.Store.UpdateMailboxStatus(ctx, preDrained[i].ID, model.MailboxDone)
		}
	}
	if stop || e.resumeIfNotPaused(ctx, bot.ID) {
		return stop
	}

	e.showBudgetPause(ctx, pod.ID, bot.ID, true)
	// A budget raised (or a model changed) before the pause was stored found no pause to end.
	// Nor did a call that has ended since this one was refused, which waits for just that.
	// One that ends from here on finds the pause.
	if e.budgetChanges.Load() != turnEv.budgetChanges || pause.PauseReason == model.BudgetPauseReasonInFlight {
		e.tryResumeBudgetPausedBot(ctx, pause, false)
	}
	return false
}

// showBudgetPause publishes whether botID is paused, and with setState writes the state of a
// bot that is. Whoever has stored, changed or ended a pause calls it afterwards. It goes by
// the row, not by what the caller did, since others can have changed it meanwhile; and one
// call for a bot waits for the other, so that the last event always tells what is stored. If
// the row cannot be read, the next sweep publishes it.
//
// It returns the place of the state that the bot has instead if it is not paused, so that the
// state of a later pause stays, and 0 if it is paused or that is not known.
func (e *Engine) showBudgetPause(ctx context.Context, podID, botID string, setState bool) (rest stateSeq) {
	ctx = context.WithoutCancel(ctx) // the change is stored, whatever becomes of the request
	order := e.stateOrder(botID)
	order.pauseMu.Lock()
	defer order.pauseMu.Unlock()
	var pause *model.BotBudgetPause
	if err := retryStore(ctx, func(ctx context.Context) (err error) {
		pause, err = e.deps.Store.GetBotBudgetPause(ctx, botID)
		return err
	}); err != nil {
		e.retryLater(botID)
		return 0
	}
	payload := budgetPauseSSEPayload{BotID: botID, PodID: podID}
	if pause != nil {
		payload = budgetPauseSSEPayload{
			Paused:       true,
			BotID:        botID,
			PodID:        podID,
			LLMModelID:   pause.LLMModelID,
			PauseReason:  pause.PauseReason,
			BudgetPeriod: pause.BudgetPeriod,
			TokenLimit:   pause.TokenLimit,
			TokensUsed:   pause.TokensUsed,
			ResetAt:      pause.ResetAt,
			PausedAt:     pause.PausedAt,
		}
		if setState {
			activity := "Paused: model budget reached"
			if pause.PauseReason == model.BudgetPauseReasonInFlight {
				activity = "Paused: waiting for model budget headroom"
			}
			e.setState(ctx, podID, botID, model.BotStatePausedBudget, activity)
		}
	} else {
		rest = e.nextStateSeq()
	}
	e.publish(model.SSEEvent{Type: "bot_budget_pause", PodID: podID, BotID: botID, Payload: payload})
	return rest
}

// resumeIfNotPaused is for whoever has just parked an event of botID as paused_budget. If
// the pause ended after they had looked, nothing else would resume the event: it is queued
// and the bot woken. Queued events of a bot that is paused after all wait as well. If the
// event cannot be queued, the next sweep tries again.
func (e *Engine) resumeIfNotPaused(ctx context.Context, botID string) bool {
	return e.resumeUnpaused(context.WithoutCancel(ctx), botID) // the event is stored, whatever becomes of the request
}

func (e *Engine) resumeUnpaused(ctx context.Context, botID string) bool {
	if _, paused := e.isBotBudgetPaused(ctx, botID); paused {
		return false
	}
	if err := retryStore(ctx, func(ctx context.Context) error {
		_, err := e.deps.Store.ResumeBudgetPausedMailbox(ctx, botID)
		return err
	}); err != nil {
		if ctx.Err() == nil {
			e.recordLog("error", "actor", model.Pod{}, model.Bot{ID: botID}, "Failed to resume events after a budget pause; it is tried again", err.Error())
		}
		e.retryLater(botID)
		return false
	}
	e.wakeQueued(ctx, botID, false)
	return true
}

func (e *Engine) cancelPendingBashApprovalsForBudgetPause(ctx context.Context, pod model.Pod, bot model.Bot, now time.Time) {
	aprStore := e.bashApprovalStore()
	if aprStore == nil {
		return
	}
	var candidates []model.BashApproval
	if !e.isPodLocked(pod) {
		if list, err := aprStore.ListPendingBashApprovalsByBot(ctx, bot.ID); err == nil {
			candidates = append(candidates, list...)
		}
		if appList, err := aprStore.ListApprovedBashApprovalsByPod(ctx, pod.ID); err == nil {
			for _, a := range appList {
				if a.BotID == bot.ID {
					candidates = append(candidates, a)
				}
			}
		}
	}
	n, err := aprStore.CancelPendingBashApprovalsForExactBot(ctx, bot.ID, "system", now)
	if err != nil || n == 0 {
		return
	}
	if !e.isPodLocked(pod) {
		e.emitCancelledApprovalDecisions(ctx, pod, candidates, "system", "paused: shared model budget exhausted", now)
	}
	e.publishPodApprovalCountUpdate(ctx, pod.ID)
}

// budgetPauseSweepLoop periodically checks paused bots/tasks so UTC period
// rollovers (day/month) and settling in-flight reservations resume them
// automatically without a daemon restart.
func (e *Engine) budgetPauseSweepLoop(ctx context.Context, hook budgetReleaseHook) {
	defer e.wg.Done()
	if hook != nil {
		defer hook.SetBudgetReleasedHandler(nil)
	}
	ticker := time.NewTicker(budgetPauseSweepInterval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			e.SweepBudgetPauses(ctx)
		case <-e.budgetReleaseCh:
			e.sweepReleasedBudgetGrants(ctx)
		}
	}
}

// retryLater has the next sweep wake botID, and resume its parked events if it is not
// paused: for when the store failed. It is forgotten if the process ends.
func (e *Engine) retryLater(botID string) {
	e.budgetPauseMu.Lock()
	defer e.budgetPauseMu.Unlock()
	if e.retryBots == nil {
		e.retryBots = make(map[string]bool)
	}
	e.retryBots[botID] = true
}

// SweepBudgetPauses inspects every persisted bot_budget_pauses row and resumes
// any bot/task whose budget period has rolled over, whose budget was raised or
// cleared, or whose model changed. Locked encrypted Pods, archived bots, closed
// tasks, and held bots are never woken. It also takes up what retryLater left.
func (e *Engine) SweepBudgetPauses(ctx context.Context) int {
	if e.deps.Store == nil {
		return 0
	}
	if ctx == nil {
		ctx = context.Background()
	}
	e.budgetPauseMu.Lock()
	again := e.retryBots
	e.retryBots = nil
	e.budgetPauseMu.Unlock()
	for id := range again {
		if ctx.Err() != nil {
			return 0 // the process ends
		}
		seq := e.nextStateSeq() // any state of the bot that is woken here is a later one
		unpaused := e.resumeUnpaused(ctx, id)
		if bot, err := e.deps.Store.GetBot(ctx, id); err == nil {
			if unpaused && bot.State == model.BotStatePausedBudget { // it may have no event to run
				e.setIdleState(ctx, seq, id)
			}
			e.showBudgetPause(ctx, bot.PodID, id, false)
		} else if !errors.Is(err, model.ErrNotFound) {
			e.retryLater(id)
		}
	}
	pauses, err := e.deps.Store.ListBotBudgetPauses(ctx)
	if err != nil || len(pauses) == 0 {
		return 0
	}
	resumed := 0
	for _, p := range pauses {
		if ctx.Err() != nil {
			break
		}
		if e.tryResumeBudgetPausedBot(ctx, p, false) {
			resumed++
		}
	}
	return resumed
}

// ResumeBudgetPausedForGrant re-checks and resumes any bots/tasks paused on
// (spenderUserID, llmModelID) — called immediately after the owner raises or
// clears a grant budget or revokes a grant.
func (e *Engine) ResumeBudgetPausedForGrant(ctx context.Context, spenderUserID, llmModelID string) int {
	if e.deps.Store == nil {
		return 0
	}
	e.budgetChanges.Add(1)
	pauses, err := e.deps.Store.ListBotBudgetPausesByGrant(ctx, spenderUserID, llmModelID)
	if err != nil || len(pauses) == 0 {
		return 0
	}
	resumed := 0
	for _, p := range pauses {
		if e.tryResumeBudgetPausedBot(ctx, p, true) {
			resumed++
		}
	}
	return resumed
}

// ResumeBudgetPausedForUser re-checks and resumes any paused bots/tasks owned
// by spenderUserID (e.g. when their Account Default model changes).
func (e *Engine) ResumeBudgetPausedForUser(ctx context.Context, spenderUserID string) int {
	return e.ResumeBudgetPausedForGrant(ctx, spenderUserID, "")
}

// ResumeBudgetPausedForBot re-checks and resumes botID and any of its child
// tasks (e.g. when a bot's model or a task's model override is switched).
func (e *Engine) ResumeBudgetPausedForBot(ctx context.Context, botID string) int {
	if e.deps.Store == nil || strings.TrimSpace(botID) == "" {
		return 0
	}
	e.budgetChanges.Add(1)
	ids := []string{botID}
	if tasks, err := e.deps.Store.ListTasksByParent(ctx, botID); err == nil {
		for _, t := range tasks {
			ids = append(ids, t.ID)
		}
	}
	resumed := 0
	for _, id := range ids {
		if p, err := e.deps.Store.GetBotBudgetPause(ctx, id); err == nil && p != nil {
			if e.tryResumeBudgetPausedBot(ctx, *p, true) {
				resumed++
			}
		}
	}
	return resumed
}

// ResumeBudgetPausedForPod re-checks and resumes any paused bots/tasks in
// podID once an encrypted Pod is unlocked.
func (e *Engine) ResumeBudgetPausedForPod(ctx context.Context, podID string) int {
	if e.deps.Store == nil || strings.TrimSpace(podID) == "" {
		return 0
	}
	pauses, err := e.deps.Store.ListBotBudgetPausesByPod(ctx, podID)
	if err != nil || len(pauses) == 0 {
		return 0
	}
	resumed := 0
	for _, p := range pauses {
		if e.tryResumeBudgetPausedBot(ctx, p, false) {
			resumed++
		}
	}
	return resumed
}

// tryResumeBudgetPausedBot evaluates whether a single budget-paused bot/task
// can resume. When forceIfNoResolver is true and no LLMResolver is configured
// (plain fake-LLM unit tests), the pause is cleared unconditionally; otherwise
// it clears only once ResetAt has elapsed.
//
// pause is as the caller read it. Several can do this at once for one bot, so a pause is
// ended or changed only if it is still as it was looked at; if not, it is read and looked at
// again. A copy of one that has ended is never stored.
func (e *Engine) tryResumeBudgetPausedBot(ctx context.Context, pause model.BotBudgetPause, forceIfNoResolver bool) bool {
	for range 5 { // others can change it only so often; the next sweep goes on
		resumed, changed := e.resumeBudgetPause(ctx, pause, forceIfNoResolver)
		if !changed {
			return resumed
		}
		now, err := e.deps.Store.GetBotBudgetPause(ctx, pause.BotID)
		if err != nil || now == nil { // who has ended it has woken the bot
			return false
		}
		pause = *now
	}
	return false
}

// resumeBudgetPause does what tryResumeBudgetPausedBot says, once. It returns changed if
// the pause is not as given any more, or is now one of another model, so that it is to be
// looked at again.
func (e *Engine) resumeBudgetPause(ctx context.Context, pause model.BotBudgetPause, forceIfNoResolver bool) (resumed, changed bool) {
	if e.isHeld(pause.BotID) {
		return false, false
	}
	bot, err := e.deps.Store.GetBot(ctx, pause.BotID)
	if err != nil {
		if !errors.Is(err, model.ErrNotFound) {
			return false, false
		}
		_ = e.deps.Store.DeleteBotBudgetPause(ctx, pause.BotID)
		e.clearBudgetPauseRuntimeState(pause.BotID)
		return false, false
	}
	if bot.Archived || (bot.IsTask() && bot.TaskStatus == model.TaskStatusClosed) {
		return false, false
	}
	pod, err := e.deps.Store.GetPod(ctx, bot.PodID)
	if err != nil {
		return false, false
	}
	if e.isPodLocked(pod) {
		return false, false
	}

	shouldWake := true
	if resolver, ok := e.deps.LLM.(model.LLMResolver); ok && resolver != nil {
		// Resolve the exact purpose that caused this pause ("chat" or "vision")
		// so a bot paused on an exhausted vision model is never falsely woken
		// while its chat model is unlimited.
		checkPurpose := strings.ToLower(strings.TrimSpace(pause.Purpose))
		if checkPurpose == "" && pause.LLMModelID != "" &&
			strings.TrimSpace(bot.VisionLLMModelID) == pause.LLMModelID &&
			strings.TrimSpace(bot.LLMModelID) != pause.LLMModelID {
			checkPurpose = "vision"
		}
		if checkPurpose != "vision" {
			checkPurpose = "chat"
		}
		target, rerr := resolver.ResolveBotModel(ctx, pod, bot, checkPurpose)
		if rerr == nil {
			// Also count in-flight reservations so a bot paused because other
			// streaming calls held remaining headroom does not flap awake and
			// re-pause on every 15 s sweep while those calls are still running.
			// Use the bot's remembered ReserveNeeded when known; if unknown
			// (e.g. after a daemon restart) and the pause reason is in_flight,
			// stay paused while any in-flight reservation is held (reserved > 0).
			if hc, ok := e.deps.LLM.(budgetHeadroomChecker); ok && hc != nil {
				minNeeded := e.getInFlightReserveNeeded(pause)
				sameModel := target == nil || strings.TrimSpace(target.ModelRowID) == "" || strings.TrimSpace(target.ModelRowID) == pause.LLMModelID
				if !sameModel {
					minNeeded = 0
				}
				requireZeroReserved := sameModel && normalizeBudgetPauseReason(pause.PauseReason) == model.BudgetPauseReasonInFlight && minNeeded <= 0
				rerr = hc.CheckBudgetHeadroom(ctx, podOwnerID(pod), bot.ID, target, minNeeded, requireZeroReserved)
			}
		}
		if rerr != nil {
			if errors.Is(rerr, model.ErrGrantBudgetExceeded) {
				// Still over budget or held by in-flight calls; refresh stored
				// metadata (including model/purpose switch and in_flight ->
				// exhausted transitions) without waking or posting duplicate notices.
				var gbe *model.GrantBudgetExceededError
				if errors.As(rerr, &gbe) {
					nextModelID := strings.TrimSpace(gbe.ModelRowID)
					if nextModelID == "" {
						nextModelID = pause.LLMModelID
					}
					nextReason := normalizeBudgetPauseReason(gbe.PauseReason)
					curReason := normalizeBudgetPauseReason(pause.PauseReason)
					modelChanged := nextModelID != pause.LLMModelID
					purposeChanged := checkPurpose != strings.ToLower(strings.TrimSpace(pause.Purpose))
					if modelChanged ||
						purposeChanged ||
						gbe.TokenLimit != pause.TokenLimit ||
						gbe.TokensUsed != pause.TokensUsed ||
						gbe.BudgetPeriod != pause.BudgetPeriod ||
						!gbe.ResetAt.Equal(pause.ResetAt) ||
						nextReason != curReason {
						prev := pause
						pause.LLMModelID = nextModelID
						pause.Purpose = checkPurpose
						pause.TokenLimit = gbe.TokenLimit
						pause.TokensUsed = gbe.TokensUsed
						pause.BudgetPeriod = gbe.BudgetPeriod
						pause.ResetAt = gbe.ResetAt.UTC()
						pause.PauseReason = nextReason
						if ok, err := e.deps.Store.ReplaceBotBudgetPause(ctx, prev, pause); err != nil {
							e.retryLater(bot.ID) // it may be changed all the same: the next sweep would find nothing to tell then
							return false, false
						} else if !ok {
							return false, true
						}
						e.showBudgetPause(ctx, pod.ID, bot.ID, nextReason != curReason)
						// A call to the new model that has ended meanwhile did not find
						// the pause among those of that model.
						changed = modelChanged
					}
					if modelChanged || nextReason != model.BudgetPauseReasonInFlight {
						e.forgetInFlightReserveNeeded(pause)
					}
				}
				return false, changed
			}
			if errors.Is(rerr, context.Canceled) || errors.Is(rerr, context.DeadlineExceeded) {
				return false, false
			}
			// Model was revoked/deleted/disabled: clear the misleading
			// "resets at ..." budget pause without waking a failing loop.
			shouldWake = false
		}
	} else if !forceIfNoResolver {
		if pause.ResetAt.IsZero() || e.now().Before(pause.ResetAt) {
			return false, false
		}
	}

	// This is completed also if ctx ends (a request whose browser went away). retryStore
	// sets the time limits.
	ctx = context.WithoutCancel(ctx)
	resumedEvents, ended, unsure := 0, false, false
	if err := retryStore(ctx, func(ctx context.Context) (err error) {
		resumedEvents, ended, err = e.deps.Store.EndBudgetPause(ctx, pause)
		if err == nil && !ended && unsure { // the try that failed may have ended it all the same
			now, gerr := e.deps.Store.GetBotBudgetPause(ctx, bot.ID)
			ended, err = gerr == nil && now == nil, gerr
		}
		unsure = unsure || err != nil
		return err
	}); err != nil {
		e.retryLater(bot.ID) // a try may have ended it all the same: no pause is left to sweep then
		return false, false
	}
	if !ended {
		return false, true
	}
	e.forgetInFlightReserveNeeded(pause)

	rest := e.showBudgetPause(ctx, pod.ID, bot.ID, false)
	setState := func(state string) {
		if rest != 0 { // else whoever has paused it again sets the state, or the next sweep
			e.setStateAt(ctx, rest, pod.ID, bot.ID, state, "")
		}
	}

	if !shouldWake {
		e.clearBudgetPauseNoticeEpisode(bot.ID)
		nextState := model.BotStateSleeping
		if pausedHops, perr := e.deps.Store.ListPausedMailbox(ctx, bot.ID); perr == nil && len(pausedHops) > 0 {
			nextState = model.BotStatePausedHops
		}
		setState(nextState)
		return true, false
	}

	hasPending := resumedEvents > 0
	if !hasPending {
		if ids, perr := e.deps.Store.ListBotsWithPendingMailbox(ctx); perr == nil && containsString(ids, bot.ID) {
			hasPending = true
		}
	}
	if hasPending {
		setState(model.BotStateSleeping)
		e.wake(bot.ID)
	} else {
		nextState := model.BotStateSleeping
		if pausedHops, perr := e.deps.Store.ListPausedMailbox(ctx, bot.ID); perr == nil && len(pausedHops) > 0 {
			nextState = model.BotStatePausedHops
		}
		setState(nextState)
	}
	return true, false
}
