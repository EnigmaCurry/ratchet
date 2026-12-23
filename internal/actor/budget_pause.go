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
	BudgetPeriod string    `json:"budget_period,omitempty"`
	TokenLimit   int64     `json:"token_limit,omitempty"`
	TokensUsed   int64     `json:"tokens_used,omitempty"`
	ResetAt      time.Time `json:"reset_at,omitempty"`
	PausedAt     time.Time `json:"paused_at,omitempty"`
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
		return &model.GrantBudgetExceededError{Reason: "shared LLM model budget exhausted"}
	}
	reason := "shared LLM model budget exhausted"
	if pause.TokenLimit > 0 && pause.BudgetPeriod != "" && !pause.ResetAt.IsZero() {
		reason = fmt.Sprintf("%d / %d tokens used this %s (resets %s UTC)",
			pause.TokensUsed, pause.TokenLimit, pause.BudgetPeriod, pause.ResetAt.UTC().Format("2006-01-02 15:04"))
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
) {
	// Never pause an ending, archived, or closed bot/task.
	if e.isHeld(bot.ID) || bot.Archived || (bot.IsTask() && bot.TaskStatus == model.TaskStatusClosed) {
		_ = e.deps.Store.UpdateMailboxStatus(ctx, ev.ID, model.MailboxDone)
		for i := range preDrained {
			_ = e.deps.Store.UpdateMailboxStatus(ctx, preDrained[i].ID, model.MailboxDone)
		}
		return
	}

	now := e.now()
	var gbe *model.GrantBudgetExceededError
	_ = errors.As(budgetErr, &gbe)

	normPurpose := "chat"
	if strings.EqualFold(strings.TrimSpace(purpose), "vision") {
		normPurpose = "vision"
	}

	pause := model.BotBudgetPause{
		BotID:     bot.ID,
		PodID:     pod.ID,
		SpenderID: podOwnerID(pod),
		Purpose:   normPurpose,
		PausedAt:  now,
	}
	if gbe != nil {
		pause.LLMModelID = strings.TrimSpace(gbe.ModelRowID)
		pause.BudgetPeriod = strings.TrimSpace(gbe.BudgetPeriod)
		pause.TokenLimit = gbe.TokenLimit
		pause.TokensUsed = gbe.TokensUsed
		pause.ResetAt = gbe.ResetAt.UTC()
	}

	if !needsContinuation {
		_ = e.deps.Store.UpdateMailboxStatus(ctx, ev.ID, model.MailboxPausedBudget)
		for i := range preDrained {
			_ = e.deps.Store.UpdateMailboxStatus(ctx, preDrained[i].ID, model.MailboxPausedBudget)
		}
	} else {
		_ = e.deps.Store.UpdateMailboxStatus(ctx, ev.ID, model.MailboxDone)
		for i := range preDrained {
			_ = e.deps.Store.UpdateMailboxStatus(ctx, preDrained[i].ID, model.MailboxDone)
		}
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
			Status:    model.MailboxPausedBudget,
			CreatedAt: now,
		})
	}

	// Ensure no pending bash approval card stays open forever while paused.
	e.cancelPendingBashApprovalsForBudgetPause(ctx, pod, bot, now)

	_ = e.deps.Store.UpsertBotBudgetPause(ctx, pause)
	e.recordLog("warn", "llm", pod, bot, "Model grant budget exhausted", budgetErr.Error())
	e.appendErrorNotice(ctx, pod, bot, ev.ChainID, ev.HopCount, formatGrantBudgetExceededNotice(budgetErr))
	e.setState(ctx, pod.ID, bot.ID, model.BotStatePausedBudget, "Paused: model budget reached")
	e.publish(model.SSEEvent{
		Type:  "bot_budget_pause",
		PodID: pod.ID,
		BotID: bot.ID,
		Payload: budgetPauseSSEPayload{
			Paused:       true,
			BotID:        pause.BotID,
			PodID:        pause.PodID,
			LLMModelID:   pause.LLMModelID,
			BudgetPeriod: pause.BudgetPeriod,
			TokenLimit:   pause.TokenLimit,
			TokensUsed:   pause.TokensUsed,
			ResetAt:      pause.ResetAt,
			PausedAt:     pause.PausedAt,
		},
	})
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
// rollovers (day/month) resume them automatically without a daemon restart.
func (e *Engine) budgetPauseSweepLoop(ctx context.Context) {
	defer e.wg.Done()
	ticker := time.NewTicker(budgetPauseSweepInterval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			e.SweepBudgetPauses(ctx)
		}
	}
}

// SweepBudgetPauses inspects every persisted bot_budget_pauses row and resumes
// any bot/task whose budget period has rolled over, whose budget was raised or
// cleared, or whose model changed. Locked encrypted Pods, archived bots, closed
// tasks, and held bots are never woken.
func (e *Engine) SweepBudgetPauses(ctx context.Context) int {
	if e.deps.Store == nil {
		return 0
	}
	if ctx == nil {
		ctx = context.Background()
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
func (e *Engine) tryResumeBudgetPausedBot(ctx context.Context, pause model.BotBudgetPause, forceIfNoResolver bool) bool {
	if e.isHeld(pause.BotID) {
		return false
	}
	bot, err := e.deps.Store.GetBot(ctx, pause.BotID)
	if err != nil {
		_ = e.deps.Store.DeleteBotBudgetPause(ctx, pause.BotID)
		return false
	}
	if bot.Archived || (bot.IsTask() && bot.TaskStatus == model.TaskStatusClosed) {
		return false
	}
	pod, err := e.deps.Store.GetPod(ctx, bot.PodID)
	if err != nil {
		return false
	}
	if e.isPodLocked(pod) {
		return false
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
		_, rerr := resolver.ResolveBotModel(ctx, pod, bot, checkPurpose)
		if rerr != nil {
			if errors.Is(rerr, model.ErrGrantBudgetExceeded) {
				// Still over budget; refresh stored limit/used/reset if changed.
				var gbe *model.GrantBudgetExceededError
				if errors.As(rerr, &gbe) &&
					(gbe.TokenLimit != pause.TokenLimit || gbe.TokensUsed != pause.TokensUsed || !gbe.ResetAt.Equal(pause.ResetAt)) {
					pause.TokenLimit = gbe.TokenLimit
					pause.TokensUsed = gbe.TokensUsed
					pause.BudgetPeriod = gbe.BudgetPeriod
					pause.ResetAt = gbe.ResetAt.UTC()
					_ = e.deps.Store.UpsertBotBudgetPause(ctx, pause)
				}
				return false
			}
			// Model was revoked/deleted/disabled: clear the misleading
			// "resets at ..." budget pause without waking a failing loop.
			shouldWake = false
		}
	} else if !forceIfNoResolver {
		if pause.ResetAt.IsZero() || e.now().Before(pause.ResetAt) {
			return false
		}
	}

	if err := e.deps.Store.DeleteBotBudgetPause(ctx, bot.ID); err != nil {
		return false
	}
	resumedEvents, _ := e.deps.Store.ResumeBudgetPausedMailbox(ctx, bot.ID)

	e.publish(model.SSEEvent{
		Type:  "bot_budget_pause",
		PodID: pod.ID,
		BotID: bot.ID,
		Payload: budgetPauseSSEPayload{
			Paused: false,
			BotID:  bot.ID,
			PodID:  pod.ID,
		},
	})

	if !shouldWake {
		nextState := model.BotStateSleeping
		if pausedHops, perr := e.deps.Store.ListPausedMailbox(ctx, bot.ID); perr == nil && len(pausedHops) > 0 {
			nextState = model.BotStatePausedHops
		}
		e.setState(ctx, pod.ID, bot.ID, nextState, "")
		return true
	}

	hasPending := resumedEvents > 0
	if !hasPending {
		if ids, perr := e.deps.Store.ListBotsWithPendingMailbox(ctx); perr == nil && containsString(ids, bot.ID) {
			hasPending = true
		}
	}
	if hasPending {
		e.setState(ctx, pod.ID, bot.ID, model.BotStateSleeping, "")
		e.wake(bot.ID)
	} else {
		nextState := model.BotStateSleeping
		if pausedHops, perr := e.deps.Store.ListPausedMailbox(ctx, bot.ID); perr == nil && len(pausedHops) > 0 {
			nextState = model.BotStatePausedHops
		}
		e.setState(ctx, pod.ID, bot.ID, nextState, "")
	}
	return true
}
