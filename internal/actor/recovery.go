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

// InterruptedToolResultContent is the synthetic tool-result content appended
// for each unanswered assistant tool_call recovered after a daemon restart.
// Interrupted tool calls are never automatically re-executed.
const InterruptedToolResultContent = "error: tool call interrupted by Ratchet daemon restart; it was NOT automatically re-run. Check workspace/process state before deciding whether to retry or report to the user."

const (
	recoveryToolWakeNotice = "[System notice: Your previous turn was interrupted by a Ratchet daemon restart while a tool call was in progress. Interrupted tool call(s) were NOT automatically re-run and have been recorded with an interrupted error result. Check workspace/process state before deciding whether to retry or report to the user.]"
	recoveryTurnWakeNotice = "[System notice: Your previous turn was interrupted by a Ratchet daemon restart before a response was completed. Review the conversation above and continue or respond to the pending request.]"
)

// RecoverInterruptedTurns scans for mailbox events stranded in status
// "processing" from a previous daemon run, synthesizes interrupted tool-result
// messages for any unanswered tool calls (never re-running tools), marks the
// stranded processing rows done, and enqueues at most one recovery wake per
// affected bot or open task. Locked encrypted Pods are deferred untouched until
// UnlockPod invokes RecoverPodInterruptedTurns.
func (e *Engine) RecoverInterruptedTurns(ctx context.Context) {
	if e.deps.Store == nil {
		return
	}
	if ctx == nil {
		ctx = context.Background()
	}
	e.recoverMu.Lock()
	defer e.recoverMu.Unlock()

	events, err := e.deps.Store.ListProcessingMailboxEvents(ctx)
	if err == nil && len(events) > 0 {
		e.recoverMailboxEventsLocked(ctx, events)
	}
	e.recoverRunningBashApprovals(ctx, "")
}

// RecoverPodInterruptedTurns runs deferred restart recovery scoped to podID
// once an encrypted Pod has been unlocked into the Control Plane keyring.
func (e *Engine) RecoverPodInterruptedTurns(ctx context.Context, podID string) {
	if e.deps.Store == nil || strings.TrimSpace(podID) == "" {
		return
	}
	if ctx == nil {
		ctx = context.Background()
	}
	e.recoverMu.Lock()
	defer e.recoverMu.Unlock()

	pod, err := e.deps.Store.GetPod(ctx, podID)
	if err != nil || e.isPodLocked(pod) {
		return
	}
	events, err := e.deps.Store.ListProcessingMailboxEventsByPod(ctx, podID)
	if err == nil && len(events) > 0 {
		e.recoverMailboxEventsLocked(ctx, events)
	}
	e.recoverRunningBashApprovals(ctx, podID)
}

// recoverStrandedForClaimedBot runs on entry to a newly woken runActorLoop (which
// already holds e.running[botID] = true) so that if an inbound SendUserMessage
// or schedule tick won the race to wake(botID) right after an encrypted Pod was
// unlocked, any deferred processing rows for botID are still recovered under
// e.recoverMu before ClaimNextMailbox runs.
func (e *Engine) recoverStrandedForClaimedBot(ctx context.Context, botID string) {
	if e.deps.Store == nil || strings.TrimSpace(botID) == "" {
		return
	}
	bot, err := e.deps.Store.GetBot(ctx, botID)
	if err != nil || strings.TrimSpace(bot.PodID) == "" {
		return
	}
	// Fast check without recoverMu for the common case (0 processing rows).
	probe, err := e.deps.Store.ListProcessingMailboxEventsByPod(ctx, bot.PodID)
	if err != nil || !hasBotEvent(probe, botID) {
		return
	}

	e.recoverMu.Lock()
	defer e.recoverMu.Unlock()

	if botEvs := e.processingEventsOf(ctx, botID, bot.PodID, probe); len(botEvs) > 0 {
		_, _ = e.recoverClaimedBotLocked(ctx, botID, botEvs)
	}
}

// processingEventsOf returns botID's events in status "processing". Only while
// e.running[botID] is held do they belong to an interrupted turn: otherwise a live one
// may be working on them. If they cannot be read it goes by first, an earlier list.
func (e *Engine) processingEventsOf(ctx context.Context, botID, podID string, first []model.MailboxEvent) []model.MailboxEvent {
	events, err := e.deps.Store.ListProcessingMailboxEventsByPod(ctx, podID)
	if err != nil {
		e.recordLog("error", "actor", model.Pod{ID: podID}, model.Bot{ID: botID}, "Failed to read the interrupted events again during recovery", err.Error())
		events = first
	}
	var out []model.MailboxEvent
	for _, ev := range events {
		if ev.BotID == botID {
			out = append(out, ev)
		}
	}
	return out
}

func hasBotEvent(events []model.MailboxEvent, botID string) bool {
	for _, ev := range events {
		if ev.BotID == botID {
			return true
		}
	}
	return false
}

func (e *Engine) recoverMailboxEventsLocked(ctx context.Context, events []model.MailboxEvent) {
	var botOrder []string
	byBot := make(map[string][]model.MailboxEvent)
	for _, ev := range events {
		if strings.TrimSpace(ev.BotID) == "" {
			_ = e.deps.Store.UpdateMailboxStatus(ctx, ev.ID, model.MailboxDone)
			continue
		}
		if _, seen := byBot[ev.BotID]; !seen {
			botOrder = append(botOrder, ev.BotID)
		}
		byBot[ev.BotID] = append(byBot[ev.BotID], ev)
	}

	for _, botID := range botOrder {
		if ctx.Err() != nil {
			return
		}
		evs := byBot[botID]
		if len(evs) == 0 {
			continue
		}
		e.recoverOneBotLocked(ctx, botID, evs)
	}
}

func (e *Engine) recoverOneBotLocked(ctx context.Context, botID string, evs []model.MailboxEvent) {
	// Atomically reserve e.running[botID] = true under e.mu (matching CompactBot)
	// so no concurrent SendUserMessage, schedule tick, or compaction can race
	// while recovery reads/mutates this bot's transcript and mailbox.
	if !e.tryClaimBot(botID) {
		return
	}
	handedOff := false
	wakeIfPendingOnRelease := false
	defer func() {
		if handedOff {
			return
		}
		e.mu.Lock()
		e.clearRunningLocked(botID)
		e.mu.Unlock()
		if wakeIfPendingOnRelease {
			e.wakeIfPending(botID)
		}
	}()

	// evs was read before the claim: a live turn that was working on them may have ended
	// in between, and is not to be recovered. What came in since the claim was not woken for.
	if evs = e.processingEventsOf(ctx, botID, evs[0].PodID, evs); len(evs) == 0 {
		wakeIfPendingOnRelease = true
		return
	}

	shouldWake, allowPendingWake := e.recoverClaimedBotLocked(ctx, botID, evs)
	wakeIfPendingOnRelease = allowPendingWake
	if shouldWake {
		e.mu.Lock()
		cancelled := e.baseCtx != nil && e.baseCtx.Err() != nil
		admitted := !cancelled && e.wg.TryAdd()
		e.mu.Unlock()
		if admitted {
			handedOff = true
			go e.runActorLoopRecovered(botID)
		}
	}
}

// recoverClaimedBotLocked executes recovery for botID while both e.recoverMu and
// e.running[botID] are held. It returns (shouldWake, allowPendingWakeOnRelease).
func (e *Engine) recoverClaimedBotLocked(ctx context.Context, botID string, evs []model.MailboxEvent) (bool, bool) {
	// Check Pod lock status before touching any rows or messages so locked
	// encrypted Pods remain completely untouched until UnlockPod.
	ctx = model.WithTurnEvent(ctx, evs[0].ID)
	bot, berr := e.deps.Store.GetBot(ctx, botID)
	if berr != nil {
		if evs[0].PodID != "" {
			if pod, perr := e.deps.Store.GetPod(ctx, evs[0].PodID); perr == nil && e.isPodLocked(pod) {
				return false, false
			}
		}
		return e.recoveryReadFailed(ctx, model.Pod{ID: evs[0].PodID}, model.Bot{ID: botID}, evs, berr)
	}

	podID := bot.PodID
	if podID == "" {
		podID = evs[0].PodID
	}
	pod, perr := e.deps.Store.GetPod(ctx, podID)
	if perr != nil {
		return e.recoveryReadFailed(ctx, model.Pod{ID: podID}, bot, evs, perr)
	}
	if e.isPodLocked(pod) {
		return false, false
	}

	if e.shouldSkipRecoveryWake(ctx, bot) {
		e.markMailboxEventsDone(ctx, evs)
		return false, false
	}

	if evs = e.requeueCancelledCommands(ctx, evs); len(evs) == 0 {
		return true, false
	}

	e.healBotTransientState(ctx, bot)

	checkpoint := e.loadCheckpoint(ctx, bot)
	afterSeq := int64(0)
	if checkpoint != nil {
		afterSeq = checkpoint.CoveredThroughSeq
	}
	recent, rerr := e.deps.Store.ListMessagesAfterSeq(ctx, bot.ID, afterSeq)
	if rerr != nil {
		if errors.Is(rerr, model.ErrPodLocked) {
			return false, false
		}
		e.recordLog("error", "actor", pod, bot, "Failed to read transcript during restart recovery", rerr.Error())
		return false, true
	}

	// 1. Synthesize interrupted tool results BEFORE materializing any unappended
	//    mailbox payloads or appending the recovery system_notice, so tool results
	//    stay immediately adjacent to assistant(tool_calls) in SQLite.
	refEv := evs[len(evs)-1]
	dangling, asstMsg, asstIdx := model.UnansweredToolCalls(recent)
	for _, tc := range dangling {
		toolChainID := refEv.ChainID
		toolHop := refEv.HopCount
		if toolChainID == "" && asstMsg != nil {
			toolChainID = asstMsg.ChainID
			toolHop = asstMsg.HopCount
		}
		savedTool, terr := e.deps.Store.AppendMessage(ctx, model.Message{
			BotID:      bot.ID,
			PodID:      pod.ID,
			Role:       "tool",
			EventType:  model.EventToolResult,
			ChainID:    toolChainID,
			HopCount:   toolHop,
			Content:    InterruptedToolResultContent,
			ToolCallID: tc.ID,
			CreatedAt:  time.Now().UTC(),
		})
		if terr != nil {
			if errors.Is(terr, model.ErrPodLocked) {
				return false, false
			}
			e.recordLog("error", "actor", pod, bot, "Failed to persist synthetic interrupted tool result", terr.Error())
			return false, true
		}
		e.publish(model.SSEEvent{Type: "message_created", PodID: pod.ID, BotID: bot.ID, Payload: savedTool})
	}

	// 2. Materialize any un-appended stranded event payload (e.g. a resumed
	//    paused_hop_limit event that crashed between ClaimNextMailbox and
	//    materializeEvent) AFTER any dangling tool results are persisted.
	materialized := 0
	for i := range evs {
		p := parseInboxPayload(evs[i].Payload)
		if !p.AlreadyAppended && strings.TrimSpace(p.Content) != "" {
			if merr := e.materializeEvent(ctx, pod, bot, &evs[i]); merr != nil {
				if errors.Is(merr, model.ErrPodLocked) {
					return false, false
				}
			} else {
				materialized++
			}
		}
	}

	// 3. Check whether pending mailbox work already exists for this bot (for
	//    example an inbound message delivered while the crashed turn was in
	//    flight, or a previous recovery attempt that crashed after EnqueueMailbox
	//    before markMailboxEventsDone).
	hasPending := false
	if pendingIDs, perr := e.deps.Store.ListBotsWithPendingMailbox(ctx); perr == nil && containsString(pendingIDs, bot.ID) {
		hasPending = true
	}

	// If the turn had already persisted an interview/secret/approval prompt and
	// crashed right before marking the mailbox event done (with no new pending
	// reply), preserve waiting_input instead of waking the bot before the user
	// answers.
	if len(dangling) == 0 && materialized == 0 && !hasPending && len(recent) > 0 {
		last := recent[len(recent)-1]
		if last.Role == "tool" && (last.EventType == model.EventInterviewPrompt || last.EventType == model.EventSecretPrompt || last.EventType == model.EventBashApprovalPrompt) {
			e.markMailboxEventsDone(ctx, evs)
			activity := "Awaiting user answer"
			if last.EventType == model.EventBashApprovalPrompt {
				activity = e.approvalActivity(ctx, bot.ID)
			}
			e.setState(ctx, pod.ID, bot.ID, model.BotStateWaitingInput, activity)
			return false, true
		}
		if e.hasPendingBashApproval(ctx, bot.ID) {
			e.markMailboxEventsDone(ctx, evs)
			e.setState(ctx, pod.ID, bot.ID, model.BotStateWaitingInput, e.approvalActivity(ctx, bot.ID))
			return false, true
		}
	}

	wakeChainID := refEv.ChainID
	if wakeChainID == "" && asstMsg != nil {
		wakeChainID = asstMsg.ChainID
	}
	if wakeChainID == "" {
		wakeChainID = newChainID()
	}
	notice := recoveryTurnWakeNotice
	if len(dangling) > 0 {
		notice = recoveryToolWakeNotice
	}

	now := time.Now().UTC()
	content := formatEnvelope(model.EventSystemNotice, pod.Slug, "ratchet", "", "", false, refEv.HopCount, e.maxHops(), "", "", "", now, notice)

	// Guard against a prior recovery attempt that persisted the recovery notice
	// before a crash/re-lock interrupted markMailboxEventsDone (even if another
	// user message was appended afterward).
	alreadyNoticed := false
	var noticeSeq int64
	scanStart := 0
	if asstIdx >= 0 {
		scanStart = asstIdx + 1
	}
	for i := scanStart; i < len(recent); i++ {
		m := recent[i]
		if m.Role == "user" && m.EventType == model.EventSystemNotice && m.Sender == "ratchet" &&
			strings.Contains(m.Content, "interrupted by a Ratchet daemon restart") {
			content = m.Content
			noticeSeq = m.Seq
			alreadyNoticed = true
		}
	}

	if !alreadyNoticed {
		savedNotice, nerr := e.deps.Store.AppendMessage(ctx, model.Message{
			BotID:     bot.ID,
			PodID:     pod.ID,
			Role:      "user",
			EventType: model.EventSystemNotice,
			Sender:    "ratchet",
			ChainID:   wakeChainID,
			HopCount:  refEv.HopCount,
			Content:   content,
			CreatedAt: now,
		})
		if nerr != nil {
			if errors.Is(nerr, model.ErrPodLocked) {
				return false, false
			}
			e.recordLog("error", "actor", pod, bot, "Failed to persist restart recovery notice", nerr.Error())
			return false, true
		}
		noticeSeq = savedNotice.Seq
		e.publish(model.SSEEvent{Type: "message_created", PodID: pod.ID, BotID: bot.ID, Payload: savedNotice})
	}

	// Re-check pending mailbox work right before enqueueing: if the bot already
	// has a pending mailbox event, skip enqueuing a second AlreadyAppended wake
	// so runActorLoop runs one clean turn covering all persisted messages instead
	// of firing a duplicate trailing-assistant turn.
	if !hasPending {
		if pendingIDs, perr := e.deps.Store.ListBotsWithPendingMailbox(ctx); perr == nil && containsString(pendingIDs, bot.ID) {
			hasPending = true
		}
	}
	if !hasPending {
		payload, _ := json.Marshal(inboxPayload{
			Content:         content,
			Sender:          "ratchet",
			AlreadyAppended: true,
			MessageSeq:      noticeSeq,
		})
		if _, qerr := e.deps.Store.EnqueueMailbox(ctx, model.MailboxEvent{
			BotID:     bot.ID,
			PodID:     pod.ID,
			EventType: model.EventSystemNotice,
			Payload:   payload,
			ChainID:   wakeChainID,
			HopCount:  refEv.HopCount,
			Status:    model.MailboxPending,
			CreatedAt: now,
		}); qerr != nil {
			if errors.Is(qerr, model.ErrPodLocked) || errors.Is(qerr, model.ErrBotArchived) {
				return false, false
			}
			e.recordLog("error", "actor", pod, bot, "Failed to enqueue restart recovery wake", qerr.Error())
			return false, true
		}
	}

	e.markMailboxEventsDone(ctx, evs)
	e.recordLog("warn", "actor", pod, bot, "Recovered interrupted turn after daemon restart",
		fmt.Sprintf("synthesized_tool_results=%d, mailbox_events=%d", len(dangling), len(evs)))
	return true, false
}

// requeueCancelledCommands puts the events of approved commands that a lock has cancelled
// back in the queue, for the bot to be told, and returns the others.
func (e *Engine) requeueCancelledCommands(ctx context.Context, evs []model.MailboxEvent) (others []model.MailboxEvent) {
	aprStore := e.bashApprovalStore()
	for _, ev := range evs {
		if p := parseInboxPayload(ev.Payload); aprStore != nil && ev.EventType == model.EventBashApprovalResponse && p.ApprovalDecision == model.BashApprovalStatusApproved {
			if apr, err := aprStore.GetBashApproval(ctx, p.ApprovalID); err == nil && cancelledByLock(apr) &&
				e.deps.Store.UpdateMailboxStatus(ctx, ev.ID, model.MailboxPending) == nil {
				continue
			}
		}
		others = append(others, ev)
	}
	return others
}

// recoveryReadFailed gives the events up if their bot or Pod is gone, and leaves them for
// a later recovery if it could only not be read. It returns what recoverClaimedBotLocked
// does.
func (e *Engine) recoveryReadFailed(ctx context.Context, pod model.Pod, bot model.Bot, evs []model.MailboxEvent, err error) (bool, bool) {
	if errors.Is(err, model.ErrNotFound) {
		e.markMailboxEventsDone(ctx, evs)
		return false, false
	}
	e.recordLog("error", "actor", pod, bot, "Failed to read the bot or its Pod during restart recovery", err.Error())
	return false, true
}

func (e *Engine) tryClaimBot(botID string) bool {
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.running[botID] || e.isHeldLocked(botID) {
		return false
	}
	e.running[botID] = true
	return true
}

func (e *Engine) shouldSkipRecoveryWake(ctx context.Context, bot model.Bot) bool {
	if bot.Archived {
		return true
	}
	if bot.IsTask() {
		if bot.TaskStatus == model.TaskStatusClosed {
			return true
		}
		if bot.ParentBotID != "" {
			if parent, err := e.deps.Store.GetBot(ctx, bot.ParentBotID); err == nil && parent.Archived {
				return true
			}
		}
	}
	return false
}

func (e *Engine) markMailboxEventsDone(ctx context.Context, evs []model.MailboxEvent) {
	for _, ev := range evs {
		_ = e.deps.Store.UpdateMailboxStatus(ctx, ev.ID, model.MailboxDone)
	}
}
