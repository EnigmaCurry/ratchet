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

// Task snapshot bounds: a task's frozen parent context is capped so it never
// balloons the static system prefix or leaks unbounded history into the child.
const (
	taskSnapshotMessageLimit = 40
	taskSnapshotMaxChars     = 16000
	taskSnapshotMsgChars     = 600
)

// complete_task output capture bounds: an auto-captured assistant deliverable is
// capped tighter than an explicit output so an unverified stream never balloons
// the parent's wake-up prompt.
const (
	maxAutoOutputChars     = 12000
	maxExplicitOutputChars = 24000
)

// jobReassigner is the optional SandboxManager capability the Engine uses to
// hand a task's still-running background jobs over to its parent on close.
type jobReassigner interface {
	ReassignBotJobs(podKeyOrID, fromBotID, toBotID string, only ...string) []string
}

// effectiveBot overlays a parent bot's live configuration onto a task row while
// preserving the task's own identity fields and task-model resolution order.
// Uses the shared model.ResolveEffectiveBot helper so actor, router, and server
// never disagree.
func (e *Engine) effectiveBot(ctx context.Context, bot model.Bot) model.Bot {
	return model.ResolveEffectiveBot(ctx, e.deps.Store, bot)
}

// isTaskCrossEndpoint reports whether a task's configured chat model override
// (task's own pin, else parent's task_llm_model_id) is on a different endpoint
// from its parent bot's configured chat model (parent's llm_model_id, else
// owner's Account Default), resolved directly from the store. Runtime model
// availability, fallback, or env-fallback state never opens withholding.
// Unknown or missing endpoints fail closed (true).
func (e *Engine) isTaskCrossEndpoint(ctx context.Context, pod model.Pod, bot model.Bot) bool {
	if !bot.IsTask() || bot.ParentBotID == "" {
		return false
	}
	eff := e.effectiveBot(ctx, bot)
	if eff.TaskOverlay == nil {
		// Fail closed if the parent row could not be loaded while the task
		// carries an explicit model pin.
		return strings.TrimSpace(bot.LLMModelID) != ""
	}
	overrideID := strings.TrimSpace(eff.TaskOverlay.OverrideID)
	if overrideID == "" {
		return false
	}
	return model.AreConfiguredModelsCrossEndpoint(ctx, e.deps.Store, podOwnerID(pod), eff.TaskOverlay.Parent.LLMModelID, overrideID)
}

// isTaskParentContextWithheld reports whether parent conversation context
// (frozen snapshot, read_parent_history, list_tasks, sibling read_task) must be
// withheld from bot because its configured chat model runs on a different
// endpoint from its parent without the per-bot TaskShareParentContext opt-in.
func (e *Engine) isTaskParentContextWithheld(ctx context.Context, pod model.Pod, bot model.Bot) bool {
	if !bot.IsTask() {
		return false
	}
	eff := e.effectiveBot(ctx, bot)
	if eff.TaskShareParentContext {
		return false
	}
	return e.isTaskCrossEndpoint(ctx, pod, eff)
}

// markTaskHoldsParentContext permanently flags a task as holding parent
// conversation context (from a sent frozen snapshot or a parent/sibling
// history tool result) so it will stay on the parent's model if later pointed
// at a different endpoint while TaskShareParentContext is off.
func (e *Engine) markTaskHoldsParentContext(ctx context.Context, pod model.Pod, bot *model.Bot) {
	if bot == nil || !bot.IsTask() || bot.HoldsParentContext {
		return
	}
	bot.HoldsParentContext = true
	if e.deps.Store != nil {
		if err := e.deps.Store.SetTaskHoldsParentContext(ctx, bot.ID); err == nil {
			if fresh, gerr := e.deps.Store.GetBot(ctx, bot.ID); gerr == nil {
				e.publish(model.SSEEvent{Type: "bot_updated", PodID: pod.ID, BotID: bot.ID, Payload: fresh})
			}
		}
	}
}

// WorkspaceBotName returns the name used for filesystem-scoped resources
// (MEMORY.md paths, skills, avatars): a task resolves to its parent's live
// name, while a real bot returns its own name.
func (e *Engine) WorkspaceBotName(ctx context.Context, bot model.Bot) string {
	if bot.IsTask() && bot.ParentBotID != "" && e.deps.Store != nil {
		if parent, err := e.deps.Store.GetBot(ctx, bot.ParentBotID); err == nil && strings.TrimSpace(parent.Name) != "" {
			return parent.Name
		}
	}
	return bot.Name
}

// displayTaskTitle returns the task's title, falling back to "Task #<seq>"
// while the title is still empty (matching the web UI and push notifier), and
// to the internal name only when no seq is known.
func displayTaskTitle(t model.Bot) string {
	if s := strings.TrimSpace(t.TaskTitle); s != "" {
		return s
	}
	if t.TaskSeq > 0 {
		return fmt.Sprintf("Task #%d", t.TaskSeq)
	}
	return t.Name
}

// stripVoiceTags removes inline <voice>...</voice> spoken cues from assistant
// text so an auto-captured task deliverable is the visible content, not a TTS
// cue. It preserves all visible Markdown and newlines.
func stripVoiceTags(s string) string {
	var sb strings.Builder
	f := newVoiceTagStreamFilter(func(visible string) { sb.WriteString(visible) }, func(string, string) {})
	f.Write(s)
	f.Flush()
	return strings.TrimSpace(sb.String())
}

// boundOutput caps a task deliverable to maxChars runes, appending a clear
// read_task pointer when truncation occurs.
func boundOutput(output string, maxChars int, taskID string) string {
	runes := []rune(output)
	if len(runes) <= maxChars {
		return output
	}
	return string(runes[:maxChars]) + fmt.Sprintf("\n\n[Task output truncated to %d characters — call read_task(task_id=%q) for the full result.]", maxChars, taskID)
}

// scheduleIDs extracts the IDs of cancelled schedules for task_event reporting.
func scheduleIDs(scs []model.Schedule) []string {
	out := make([]string, 0, len(scs))
	for _, sc := range scs {
		out = append(out, sc.ID)
	}
	return out
}

// captureTaskSnapshot builds a bounded, frozen snapshot of the parent's recent
// context (active checkpoint summary + recent turns) for a newly created task.
func (e *Engine) captureTaskSnapshot(ctx context.Context, parent model.Bot) string {
	var b strings.Builder
	if parent.ActiveCheckpointID != "" {
		if cp, err := e.deps.Store.GetCheckpoint(ctx, parent.ActiveCheckpointID); err == nil && strings.TrimSpace(cp.SummaryMarkdown) != "" {
			b.WriteString("## Parent Checkpoint Summary\n")
			b.WriteString(strings.TrimSpace(cp.SummaryMarkdown))
			b.WriteString("\n\n")
		}
	}
	if msgs, err := e.deps.Store.ListMessages(ctx, parent.ID, 0, taskSnapshotMessageLimit); err == nil && len(msgs) > 0 {
		b.WriteString("## Recent Parent Context\n")
		for _, m := range msgs {
			content := m.Content
			if len(content) > taskSnapshotMsgChars {
				content = content[:taskSnapshotMsgChars] + "..."
			}
			fmt.Fprintf(&b, "[seq %d] %s: %s\n", m.Seq, m.Role, strings.ReplaceAll(content, "\n", " "))
		}
	}
	out := b.String()
	if len(out) > taskSnapshotMaxChars {
		out = out[:taskSnapshotMaxChars] + "\n...(snapshot truncated)"
	}
	return out
}

// taskSystemSection renders the task-specific trailing part of a task's static
// system prefix: the frozen snapshot (when not withheld across endpoints) and a
// Current Task section carrying the task identity and its read-only MEMORY.md /
// complete_task policies.
func (e *Engine) taskSystemSection(ctx context.Context, bot model.Bot, withholdParentContext bool) string {
	var b strings.Builder
	if !withholdParentContext {
		if snap := strings.TrimSpace(bot.TaskContextSnapshot); snap != "" {
			b.WriteString("\n## Frozen Context Snapshot\n")
			b.WriteString(snap)
			b.WriteString("\n")
		}
	}
	parentName := e.WorkspaceBotName(ctx, bot)
	if parentName == "" {
		parentName = bot.ParentBotID
	}
	b.WriteString("\n## Current Task\n")
	b.WriteString("You are a task child of bot " + parentName + ".\n")
	b.WriteString("Task ID: " + bot.ID + "\n")
	if t := strings.TrimSpace(bot.TaskTitle); t != "" {
		b.WriteString("Title: " + t + "\n")
	}
	if d := strings.TrimSpace(bot.TaskDescription); d != "" {
		b.WriteString("Description: " + d + "\n")
	}
	b.WriteString("Parent: " + parentName + "\n")
	if bot.IsOneOffTask() {
		b.WriteString("Mode: one_off (auto-closes on completion and reports back to " + parentName + ")\n")
		b.WriteString("Task rules:\n")
		b.WriteString("- You are the worker thread for this task: perform the requested work directly here using your tools.\n")
		b.WriteString("- MEMORY.md is read-only for tasks: you cannot call memory_update. Record durable facts for the parent by passing them in complete_task's facts field.\n")
		b.WriteString("- When the task is done, call complete_task with the complete deliverable in the output field (plus a concise summary and optional facts). The parent bot only sees what you pass in output — never rely on it re-reading your transcript. complete_task ends this turn and stops any further tool calls.\n")
	} else {
		b.WriteString("Mode: open_ended (stays open until the user closes it)\n")
		b.WriteString("Task rules:\n")
		if bot.IsBotStartedTask() {
			b.WriteString("- You are the worker thread for this open-ended task under " + parentName + ": " + parentName + " passed on the user's request as your opening brief. Address the human user directly in this chat, perform the work here, and work interactively with them — do not try to auto-close or call send_bot_message back to " + parentName + ".\n")
		} else {
			b.WriteString("- You are the worker thread for this user-started task under " + parentName + ": perform the requested work directly here and work interactively with the user without trying to auto-close or notify the parent.\n")
		}
		b.WriteString("- You cannot call complete_task. The user verifies and closes this task themselves, so continue the conversation and let the user decide when it is finished.\n")
		b.WriteString("- MEMORY.md is read-only for tasks: you cannot call memory_update.\n")
	}
	if withholdParentContext {
		b.WriteString("- This task runs on a different model endpoint from " + parentName + ", so parent conversation context and sibling task transcripts are withheld (read_parent_history, list_tasks, and sibling read_task calls are refused). Your prompt, MEMORY.md, and workspace files remain available.\n")
	}
	return b.String()
}

// preparePromptMessages returns a shallow copy of recent adjusted for prompt
// building without mutating stored messages. For a bot-started open-ended task,
// its opening handoff from the parent bot is reframed as the user's brief so
// BuildPromptMessages does not wrap it with peer-bot reply instructions.
func (e *Engine) preparePromptMessages(ctx context.Context, pod model.Pod, bot model.Bot, cp *model.Checkpoint, recent []model.Message) []model.Message {
	if !bot.IsOpenEndedTask() || !bot.IsBotStartedTask() || len(recent) == 0 {
		return recent
	}
	if cp != nil && cp.CoveredThroughSeq > 0 {
		return recent
	}
	parentName := e.WorkspaceBotName(ctx, bot)
	for i, m := range recent {
		if m.EventType == model.EventErrorNotice || m.Role == "system" {
			continue
		}
		if e.isTaskOwnOpeningBrief(ctx, pod, bot, m, parentName) {
			out := make([]model.Message, len(recent))
			copy(out, recent)
			out[i].EventType = model.EventUserMessage
			out[i].Content = model.FormatOpenEndedTaskBriefPrompt(parentName, m.Content)
			return out
		}
		break
	}
	return recent
}

// isTaskOwnOpeningBrief reports whether m (the first non-system message on a
// bot-started open-ended task's thread) is the opening brief handed off by its
// parent bot. Matching via the task's recorded task_chains entry survives a
// mid-task parent rename; matching m.Sender == parentName remains as fallback
// for synthetic fixtures without task_chains rows.
func (e *Engine) isTaskOwnOpeningBrief(ctx context.Context, pod model.Pod, bot model.Bot, m model.Message, parentName string) bool {
	if m.EventType != model.EventBotMessage {
		return false
	}
	if m.SenderPodID != "" && m.SenderPodID != pod.ID {
		return false
	}
	if m.ChainID != "" && e.deps.Store != nil {
		if owner, err := e.deps.Store.LookupTaskByChain(ctx, m.ChainID); err == nil && owner.ID == bot.ID {
			return true
		}
	}
	return m.Sender == parentName
}

// requesterFromEvent extracts the peer bot that triggered ev, if any, so a
// child task started during this turn can record who requested the work.
func (e *Engine) requesterFromEvent(ctx context.Context, pod model.Pod, bot model.Bot, ev *model.MailboxEvent) taskRequester {
	if ev == nil || bot.IsTask() || e.deps.Store == nil {
		return taskRequester{}
	}
	switch ev.EventType {
	case model.EventBotMessage:
		p := parseInboxPayload(ev.Payload)
		senderPodID := p.SenderPodID
		if senderPodID == "" {
			senderPodID = ev.SenderPodID
		}
		if senderPodID == "" {
			senderPodID = pod.ID
		}
		senderBotID := p.SenderBotID
		if senderBotID == "" && strings.TrimSpace(p.Sender) != "" {
			if b, err := e.deps.Store.GetBotByPodAndName(ctx, senderPodID, p.Sender); err == nil {
				senderBotID = b.ID
			}
		}
		if senderBotID == "" || senderBotID == bot.ID {
			return taskRequester{}
		}
		return taskRequester{
			botID:   senderBotID,
			podID:   senderPodID,
			chainID: ev.ChainID,
			hop:     ev.HopCount,
			taskID:  p.SenderTaskID,
		}
	case model.EventTaskEvent:
		p := parseInboxPayload(ev.Payload)
		var te model.TaskEventPayload
		if err := json.Unmarshal([]byte(p.Content), &te); err != nil {
			return taskRequester{}
		}
		if te.RequesterBotID == "" || te.RequesterBotID == bot.ID {
			return taskRequester{}
		}
		reqPodID := ""
		if te.TaskID != "" {
			if t, err := e.deps.Store.GetBot(ctx, te.TaskID); err == nil {
				reqPodID = t.TaskRequesterPodID
			}
		}
		if reqPodID == "" {
			if rb, err := e.deps.Store.GetBot(ctx, te.RequesterBotID); err == nil {
				reqPodID = rb.PodID
			}
		}
		return taskRequester{
			botID:   te.RequesterBotID,
			podID:   reqPodID,
			chainID: ev.ChainID,
			hop:     ev.HopCount,
			taskID:  te.RequesterTaskID,
		}
	default:
		return taskRequester{}
	}
}

// resolveRequesterName returns the live send_bot_message address for a task's
// recorded peer requester ("<bot>" same-pod, "<pod_slug>/<bot>" cross-pod), or
// "" if no requester is recorded, the requester is deleted/archived, its pod
// cannot be loaded, or parentBot is not permitted to reply to it under the
// same cross-pod access rule enforced by send_bot_message.
func (e *Engine) resolveRequesterName(ctx context.Context, currentPod model.Pod, parentBot model.Bot, reqBotID, reqPodID, reqChainID string) string {
	if reqBotID == "" || e.deps.Store == nil {
		return ""
	}
	reqBot, err := e.deps.Store.GetBot(ctx, reqBotID)
	if err != nil || reqBot.Archived {
		return ""
	}
	if reqBot.IsTask() {
		if reqBot.ParentBotID == "" {
			return ""
		}
		reqBot, err = e.deps.Store.GetBot(ctx, reqBot.ParentBotID)
		if err != nil || reqBot.Archived {
			return ""
		}
	}
	podID := reqBot.PodID
	if podID == "" {
		podID = reqPodID
	}
	if podID == "" {
		return ""
	}
	if podID == currentPod.ID {
		return reqBot.Name
	}
	reqPod, err := e.deps.Store.GetPod(ctx, podID)
	if err != nil || strings.TrimSpace(reqPod.Slug) == "" {
		return ""
	}
	replyTC := toolCtx{
		engine:  e,
		ctx:     ctx,
		pod:     currentPod,
		bot:     parentBot,
		chainID: reqChainID,
	}
	allowed, _ := e.crossPodAllowed(replyTC, reqPod, reqBot)
	if !allowed {
		return ""
	}
	return reqPod.Slug + "/" + reqBot.Name
}

// appendTaskEvent persists a structured task_event message on bot's thread and
// broadcasts it as message_created. It is informational only: it never enqueues
// a mailbox wakeup.
func (e *Engine) appendTaskEvent(ctx context.Context, pod model.Pod, bot model.Bot, payload model.TaskEventPayload) {
	raw, err := json.Marshal(payload)
	if err != nil {
		return
	}
	saved, err := e.deps.Store.AppendMessage(ctx, taskEventMessage(pod, bot, payload.TaskID, string(raw)))
	if err == nil {
		e.publish(model.SSEEvent{Type: "message_created", PodID: pod.ID, BotID: bot.ID, Payload: saved})
	}
}

func taskEventMessage(pod model.Pod, bot model.Bot, taskID, payload string) model.Message {
	return model.Message{
		BotID:     bot.ID,
		PodID:     pod.ID,
		Role:      "user",
		EventType: model.EventTaskEvent,
		Sender:    "task:" + taskID,
		Content:   payload,
		CreatedAt: time.Now().UTC(),
	}
}

// reopenTask flips a closed task back open, logs a reopened task_event on the
// parent, and broadcasts bot_updated.
func (e *Engine) reopenTask(ctx context.Context, task model.Bot) (model.Bot, error) {
	reopened, err := e.deps.Store.ReopenTask(ctx, task.ID)
	if err != nil {
		return model.Bot{}, err
	}
	pod, perr := e.deps.Store.GetPod(ctx, task.PodID)
	if perr != nil {
		pod = model.Pod{ID: task.PodID}
	}
	if parent, gerr := e.deps.Store.GetBot(ctx, task.ParentBotID); gerr == nil {
		e.appendTaskEvent(ctx, pod, parent, model.TaskEventPayload{
			Action:    model.TaskActionReopened,
			TaskID:    task.ID,
			TaskTitle: displayTaskTitle(reopened),
		})
	}
	e.publish(model.SSEEvent{Type: "bot_updated", PodID: pod.ID, BotID: reopened.ID, Payload: reopened})
	return reopened, nil
}

// CreateTask creates a task child of parentBotID, freezes the parent's recent
// context into the task, logs a started task_event on the parent, broadcasts
// bot_created, and enqueues the initial work prompt. hop is the initial task
// turn's hop count: 0 for a user-initiated task, else the delegating caller's
// hop+1 (bot-initiated via start_task).
//
// A non-empty title/description is pinned as manual. When there is no prompt
// (and no description to fall back on) the task is created blank: it stays
// open and sleeping with no messages and never wakes the LLM until the user
// sends its first prompt.
func (e *Engine) CreateTask(ctx context.Context, parentBotID, title, description, prompt string, hop int) (model.Bot, error) {
	mode := model.TaskModeOpenEnded
	if hop > 0 {
		mode = model.TaskModeOneOff
	}
	return e.CreateTaskWithMode(ctx, parentBotID, title, description, prompt, mode, hop)
}

// CreateTaskWithMode creates a task child of parentBotID with an explicit
// lifecycle mode ("one_off" or "open_ended").
func (e *Engine) CreateTaskWithMode(ctx context.Context, parentBotID, title, description, prompt, mode string, hop int) (model.Bot, error) {
	return e.createTaskWithRequester(ctx, parentBotID, title, description, prompt, mode, "", hop, taskRequester{})
}

// CreateTaskWithOptions creates a task child of parentBotID using the full
// TaskCreateRequest (including an optional per-task llm_model_id override).
func (e *Engine) CreateTaskWithOptions(ctx context.Context, parentBotID string, req model.TaskCreateRequest, hop int) (model.Bot, error) {
	mode := model.TaskModeOpenEnded
	if hop > 0 {
		mode = model.TaskModeOneOff
	}
	return e.createTaskWithRequester(ctx, parentBotID, req.Title, req.Description, req.Prompt, mode, req.LLMModelID, hop, taskRequester{})
}

// checkTaskParent refuses a parent bot that is being ended (EndBot), archived or
// gone: its new task would work on.
func (e *Engine) checkTaskParent(ctx context.Context, parentBotID string) error {
	// The hold first: one released before this read has stored its outcome.
	if e.isHeld(parentBotID) {
		return model.ErrBotEnding
	}
	parent, err := e.deps.Store.GetBot(ctx, parentBotID)
	if err != nil {
		return err
	}
	if parent.Archived {
		return model.ErrBotArchived
	}
	return nil
}

func (e *Engine) createTaskWithRequester(ctx context.Context, parentBotID, title, description, prompt, mode, llmModelID string, hop int, req taskRequester) (model.Bot, error) {
	parent, err := e.deps.Store.GetBot(ctx, parentBotID)
	if err != nil {
		return model.Bot{}, err
	}
	if parent.IsTask() {
		return model.Bot{}, fmt.Errorf("task parent %q is not a bot", parentBotID)
	}
	pod, err := e.deps.Store.GetPod(ctx, parent.PodID)
	if err != nil {
		return model.Bot{}, err
	}
	if e.isPodLocked(pod) {
		return model.Bot{}, model.ErrPodLocked
	}
	if err := e.checkTaskParent(ctx, parentBotID); err != nil {
		return model.Bot{}, err
	}
	title = strings.TrimSpace(title)
	description = strings.TrimSpace(description)
	prompt = strings.TrimSpace(prompt)
	if prompt == "" {
		prompt = description
	}

	origin := model.TaskOriginUser
	if hop > 0 {
		origin = model.TaskOriginBot
	}
	mode = strings.TrimSpace(mode)
	if mode == "" {
		if origin == model.TaskOriginBot {
			mode = model.TaskModeOneOff
		} else {
			mode = model.TaskModeOpenEnded
		}
	}
	if mode != model.TaskModeOneOff && mode != model.TaskModeOpenEnded {
		return model.Bot{}, fmt.Errorf("invalid task mode %q (must be %q or %q)", mode, model.TaskModeOneOff, model.TaskModeOpenEnded)
	}

	task, err := e.deps.Store.CreateTask(ctx, model.Bot{
		ParentBotID:           parent.ID,
		LLMModelID:            strings.TrimSpace(llmModelID),
		TaskTitle:             title,
		TaskTitleManual:       title != "",
		TaskDescription:       description,
		TaskDescriptionManual: description != "",
		TaskOrigin:            origin,
		TaskMode:              mode,
		TaskRequesterBotID:    req.botID,
		TaskRequesterPodID:    req.podID,
		TaskRequesterChainID:  req.chainID,
		TaskRequesterHop:      req.hop,
		TaskRequesterTaskID:   req.taskID,
	})
	if err != nil {
		return model.Bot{}, err
	}
	// Again, now that the task is stored: an EndBot from here on lists it, and
	// one before that, which may have missed it, is seen here.
	if err := e.checkTaskParent(ctx, parentBotID); err != nil {
		_ = e.deps.Store.DeleteBot(context.WithoutCancel(ctx), task.ID)
		return model.Bot{}, err
	}
	if !e.isTaskParentContextWithheld(ctx, pod, task) {
		if snapshot := e.captureTaskSnapshot(ctx, parent); snapshot != "" {
			if updated, serr := e.deps.Store.SetTaskContextSnapshot(ctx, task.ID, snapshot); serr == nil {
				task = updated
			}
		}
	}

	e.appendTaskEvent(ctx, pod, parent, model.TaskEventPayload{
		Action:    model.TaskActionStarted,
		TaskID:    task.ID,
		TaskTitle: displayTaskTitle(task),
		TaskMode:  task.EffectiveTaskMode(),
		Summary:   description,
	})
	e.publish(model.SSEEvent{Type: "bot_created", PodID: pod.ID, BotID: task.ID, Payload: task})

	if prompt == "" {
		// Blank user-created task: nothing to work on yet.
		return task, nil
	}

	chainID := newChainID()
	_ = e.deps.Store.RecordTaskChain(ctx, chainID, task.ID, pod.ID)
	eventType := model.EventUserMessage
	sender := "user"
	if hop > 0 {
		eventType = model.EventBotMessage
		sender = e.WorkspaceBotName(ctx, task)
	}
	if _, _, derr := e.deliver(ctx, pod, task, deliverSpec{
		eventType:     eventType,
		content:       prompt,
		sender:        sender,
		senderPodID:   pod.ID,
		senderPodSlug: pod.Slug,
		hopCount:      hop,
		chainID:       chainID,
	}); derr != nil {
		if errors.Is(derr, model.ErrBotArchived) && task.IsOneOffTask() && task.IsBotStartedTask() {
			e.closeUnstartedTask(ctx, pod, task)
		}
		return task, derr
	}
	return task, nil
}

// closeUnstartedTask closes a task whose bot was archived after the task was stored and
// before its first message was queued. The archive found nothing to drop, and did not close
// it like the others.
func (e *Engine) closeUnstartedTask(ctx context.Context, pod model.Pod, task model.Bot) {
	// Not as the turn that started it, which was dropped.
	ctx, cancel := context.WithTimeout(model.WithTurnEvent(context.WithoutCancel(ctx), ""), model.StoreWriteTimeout)
	defer cancel()
	task, err := e.deps.Store.GetBot(ctx, task.ID)
	if err != nil || !task.Archived || task.TaskStatus == model.TaskStatusClosed { // its Pod was reset, or it was closed
		return
	}
	closed, err := e.deps.Store.CloseTask(ctx, task.ID, model.ArchivedTaskResult)
	if err != nil {
		e.recordLog("error", "actor", pod, task, "Failed to close a task that did not start", err.Error())
		return
	}
	payload := model.TaskEventPayload{Action: model.TaskActionClosed, TaskID: task.ID, TaskTitle: displayTaskTitle(task), TaskMode: task.EffectiveTaskMode(), Summary: model.ArchivedTaskResult}
	e.appendTaskEvent(ctx, pod, task, payload)
	e.appendTaskEvent(ctx, pod, model.Bot{ID: task.ParentBotID}, payload)
	e.publish(model.SSEEvent{Type: "bot_updated", PodID: pod.ID, BotID: closed.ID, Payload: closed})
}

// CloseTask is a user-initiated silent task close (no parent notification),
// kept for backward compatibility. It cancels the task's in-flight LLM turn,
// cancels its schedules, hands its running background jobs over to the parent,
// marks it closed, logs a closed task_event on both threads WITHOUT waking the
// parent, and broadcasts bot_updated.
func (e *Engine) CloseTask(ctx context.Context, taskID string) (model.Bot, error) {
	return e.CloseTaskWithOptions(ctx, taskID, model.TaskCloseOptions{})
}

// CloseTaskWithOptions is the full user-initiated task close. NotifyParent
// opts into reporting the completion back to the parent (marking the task
// reported and waking the parent with the deliverable); otherwise the task
// closes silently without waking the parent.
func (e *Engine) CloseTaskWithOptions(ctx context.Context, taskID string, opts model.TaskCloseOptions) (model.Bot, error) {
	task, err := e.deps.Store.GetBot(ctx, taskID)
	if err != nil {
		return model.Bot{}, err
	}
	if !task.IsTask() {
		return model.Bot{}, fmt.Errorf("bot %q is not a task", taskID)
	}
	if task.TaskStatus == model.TaskStatusClosed {
		return task, nil
	}
	parent, err := e.deps.Store.GetBot(ctx, task.ParentBotID)
	if err != nil {
		return model.Bot{}, err
	}
	pod, err := e.deps.Store.GetPod(ctx, task.PodID)
	if err != nil {
		return model.Bot{}, err
	}

	// Cancel the task's in-flight LLM turn (only a user Close cancels it), start
	// no other until the task is closed, and end its monitors: they would keep
	// their slots in the Pod.
	defer e.holdBot(taskID, false)()
	e.abortBotMonitors([]string{taskID})

	if opts.NotifyParent {
		e.CancelTaskBashApprovals(ctx, taskID, "system:task_closed")
		return e.closeAndReport(ctx, pod, task, parent, opts)
	}

	cancelled, _ := e.deps.Store.CancelSchedulesByBot(ctx, taskID)
	e.CancelTaskBashApprovals(ctx, taskID, "system:task_closed")
	var procIDs []string
	if r, ok := e.deps.Sandbox.(jobReassigner); ok {
		procIDs = r.ReassignBotJobs(pod.ID, taskID, parent.ID)
	}
	closed, err := e.deps.Store.CloseTask(ctx, taskID, "")
	if err != nil {
		return model.Bot{}, err
	}
	payload := model.TaskEventPayload{
		Action:          model.TaskActionClosed,
		TaskID:          taskID,
		TaskTitle:       displayTaskTitle(task),
		TaskMode:        closed.EffectiveTaskMode(),
		CancelledTimers: scheduleIDs(cancelled),
		HandedOverProcs: procIDs,
	}
	// A closed task_event on both threads, WITHOUT enqueuing any mailbox wakeup.
	e.appendTaskEvent(ctx, pod, task, payload)
	e.appendTaskEvent(ctx, pod, parent, payload)

	e.publish(model.SSEEvent{Type: "bot_updated", PodID: pod.ID, BotID: closed.ID, Payload: closed})
	return closed, nil
}

// closeAndReport closes a task for the user and tells its parent, which it wakes to
// evaluate the deliverable or relay it back: both or neither.
func (e *Engine) closeAndReport(ctx context.Context, pod model.Pod, task, parent model.Bot, opts model.TaskCloseOptions) (model.Bot, error) {
	summary := strings.TrimSpace(opts.Summary)
	output := strings.TrimSpace(opts.Output)
	// Automatically capture the task's latest assistant deliverable when the
	// user did not supply one (mirrors complete_task's fallback).
	if output == "" {
		output = boundOutput(e.latestTaskAssistantOutput(ctx, task.ID), maxAutoOutputChars, task.ID)
	} else {
		output = boundOutput(output, maxExplicitOutputChars, task.ID)
	}
	if summary == "" {
		summary = "Task completed and reported by user"
	}
	const hop = 1
	report := e.reportToParent(ctx, pod, task, parent, summary, output, strings.TrimSpace(opts.Facts), "user", hop)
	report.Reported = true
	untold := report.TaskCompletion // for a parent that takes no event
	untold.Event = model.MailboxEvent{}
	report.Messages = append(report.Messages, eventMessage(&report.Event))

	saved, err := []model.Message(nil), model.ErrBotArchived
	if hop <= e.maxHops() {
		saved, err = e.deps.Store.CompleteTask(ctx, report.TaskCompletion)
	}
	if told := err == nil; told {
		defer e.wakeForReport(ctx, report.Event)
	} else if errors.Is(err, model.ErrBotArchived) {
		saved, err = e.deps.Store.CompleteTask(ctx, untold)
	}
	if err != nil {
		if now, open := report.notStored(); !open && now.ID != "" { // someone else was faster
			return now, nil
		}
		return model.Bot{}, err
	}
	for _, m := range saved {
		e.publish(model.SSEEvent{Type: "message_created", PodID: pod.ID, BotID: m.BotID, Payload: m})
	}
	closed, err := e.deps.Store.GetBot(ctx, task.ID)
	if err != nil {
		return model.Bot{}, err
	}
	e.publish(model.SSEEvent{Type: "bot_updated", PodID: pod.ID, BotID: closed.ID, Payload: closed})
	return closed, nil
}

// taskReport is a task that ends, and what its parent is told of it.
type taskReport struct {
	model.TaskCompletion
	requesterName string
	// notStored gives the task its background jobs back if it is still open, and returns
	// it as it is.
	notStored func() (task model.Bot, open bool)
}

// reportToParent hands the background jobs of task over to its parent and returns what
// Store.CompleteTask needs to close the task and tell the parent. Messages has only the
// completion task_event on the task's own thread (Slice 5's bottom summary card reads it
// there); the caller adds the parent's.
func (e *Engine) reportToParent(ctx context.Context, pod model.Pod, task, parent model.Bot, summary, output, facts, authority string, hop int) taskReport {
	keepJobs := func() {}
	r := taskReport{notStored: func() (model.Bot, bool) {
		ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), model.StoreWriteTimeout)
		defer cancel()
		now, err := e.deps.Store.GetBot(ctx, task.ID)
		open := err == nil && now.TaskStatus != model.TaskStatusClosed
		if open {
			keepJobs()
		}
		return now, open
	}}
	payload := model.TaskEventPayload{
		Action:    model.TaskActionCompleted,
		TaskID:    task.ID,
		TaskTitle: displayTaskTitle(task),
		TaskMode:  task.EffectiveTaskMode(),
		Summary:   summary,
		Output:    output,
		Facts:     facts,
	}
	if scs, err := e.deps.Store.ListSchedulesByBot(ctx, task.ID); err == nil {
		for _, sc := range scs {
			if sc.Enabled {
				payload.CancelledTimers = append(payload.CancelledTimers, sc.ID) // by CompleteTask
			}
		}
	}
	if j, ok := e.deps.Sandbox.(jobReassigner); ok {
		if ids := j.ReassignBotJobs(pod.ID, task.ID, parent.ID); len(ids) > 0 {
			payload.HandedOverProcs = ids
			keepJobs = func() { j.ReassignBotJobs(pod.ID, parent.ID, task.ID, ids...) }
		}
	}
	// Wake the parent with the SAME task_event carrying the hop forward.
	// When this task was started on behalf of a reachable peer bot, preserve
	// the peer's original chain so cross-pod replyAllowed and task_chains
	// routing hold when the parent relays the outcome back. Otherwise use a
	// fresh chain so user-started or unreachable-peer work stays isolated.
	chainID := ""
	if task.TaskRequesterBotID != "" {
		if name := e.resolveRequesterName(ctx, pod, parent, task.TaskRequesterBotID, task.TaskRequesterPodID, task.TaskRequesterChainID); name != "" {
			payload.RequesterBotID = task.TaskRequesterBotID
			payload.RequesterName = name
			payload.RequesterTaskID = task.TaskRequesterTaskID
			r.requesterName = name
			chainID = task.TaskRequesterChainID
		} else {
			payload.RequesterUnreachable = true
		}
	}
	if chainID == "" {
		chainID = newChainID()
	}
	status := model.MailboxPending
	if hop > e.maxHops() {
		status = model.MailboxPausedHopLimit
	} else if _, paused := e.isBotBudgetPaused(ctx, parent.ID); paused {
		status = model.MailboxPausedBudget
	}
	raw, _ := json.Marshal(payload)
	r.TaskID = task.ID
	r.Result = joinReport(summary, output, facts)
	r.Messages = []model.Message{taskEventMessage(pod, task, task.ID, string(raw))}
	r.Event = e.newEvent(pod, parent, deliverSpec{
		eventType:     model.EventTaskEvent,
		content:       string(raw),
		sender:        e.WorkspaceBotName(ctx, task),
		senderPodID:   pod.ID,
		senderPodSlug: pod.Slug,
		authority:     authority,
		chainID:       chainID,
		task:          task.ID,
	}, hop, status)
	return r
}

// joinReport returns the result of a task as it is stored.
func joinReport(summary, output, facts string) string {
	result := summary
	for _, part := range []string{output, facts} {
		if part != "" {
			result += "\n\n" + part
		}
	}
	return result
}

// wakeForReport has a parent go on with the event about a task that CompleteTask stored.
func (e *Engine) wakeForReport(ctx context.Context, ev model.MailboxEvent) {
	switch ev.Status {
	case model.MailboxPausedHopLimit:
		e.setState(ctx, ev.PodID, ev.BotID, model.BotStatePausedHops, "")
	case model.MailboxPausedBudget:
		e.resumeIfNotPaused(ctx, ev.BotID)
	case model.MailboxPending:
		e.wake(ev.BotID)
	}
}

// latestTaskAssistantOutput returns the task's most recent non-empty assistant
// message (visible text with <voice> cues stripped), used as the automatic
// deliverable fallback when a user reports a task without an explicit output.
func (e *Engine) latestTaskAssistantOutput(ctx context.Context, taskID string) string {
	msgs, err := e.deps.Store.ListMessagesAfterSeq(ctx, taskID, 0)
	if err != nil {
		return ""
	}
	for i := len(msgs) - 1; i >= 0; i-- {
		if msgs[i].Role != "assistant" {
			continue
		}
		if t := strings.TrimSpace(stripVoiceTags(msgs[i].Content)); t != "" {
			return t
		}
	}
	return ""
}

// ReopenTask reopens a closed task, logs a reopened task_event on the parent,
// and broadcasts bot_updated.
func (e *Engine) ReopenTask(ctx context.Context, taskID string) (model.Bot, error) {
	task, err := e.deps.Store.GetBot(ctx, taskID)
	if err != nil {
		return model.Bot{}, err
	}
	if !task.IsTask() {
		return model.Bot{}, fmt.Errorf("bot %q is not a task", taskID)
	}
	return e.reopenTask(ctx, task)
}

// sanitizeTaskTitle trims an auto-generated title down to a clean, short label.
func sanitizeTaskTitle(raw string) string {
	t := strings.TrimSpace(raw)
	t = strings.Trim(t, "\"'`*_#[]()\n\t ")
	t = strings.Join(strings.Fields(t), " ")
	t = strings.TrimRight(t, ".:;,!?")
	if r := []rune(t); len(r) > 80 {
		t = strings.TrimSpace(string(r[:80]))
	}
	return t
}

// routeTaskTarget applies the incoming send_bot_message routing rules: an
// explicit reply_to_task override first, then the chain→task mapping, else the
// target bot unchanged. Closed or missing tasks fall back to the parent, and a
// sender never routes back onto itself (a task messaging its own parent on its
// own chain delivers to the parent, not back onto the task).
func (e *Engine) routeTaskTarget(ctx context.Context, targetBot model.Bot, senderBotID, replyToTask, chainID string) model.Bot {
	if replyToTask != "" {
		if t, err := e.deps.Store.GetBot(ctx, replyToTask); err == nil && t.ID != "" &&
			t.IsTask() && t.ParentBotID == targetBot.ID && t.TaskStatus == model.TaskStatusOpen &&
			t.ID != senderBotID {
			return t
		}
		return targetBot
	}
	if chainID != "" {
		if t, err := e.deps.Store.LookupTaskByChain(ctx, chainID); err == nil && t.ID != "" &&
			t.IsTask() && t.ParentBotID == targetBot.ID && t.TaskStatus == model.TaskStatusOpen &&
			t.ID != senderBotID {
			return t
		}
	}
	return targetBot
}

// --- Task tools -------------------------------------------------------------

func (e *Engine) toolListTasks(tc *toolCtx, _ map[string]any) (string, error) {
	if tc.bot.IsTask() && e.isTaskParentContextWithheld(tc.ctx, tc.pod, tc.bot) {
		return "Refused: sibling task list is withheld because this task runs on a different model endpoint from its parent bot. Enable \"Share parent conversation history across endpoints\" in the parent bot's settings to allow list_tasks.", nil
	}
	parentID := tc.bot.ID
	if tc.bot.IsTask() {
		parentID = tc.bot.ParentBotID
	}
	tasks, err := e.deps.Store.ListTasksByParent(tc.ctx, parentID)
	if err != nil {
		return "", err
	}
	if len(tasks) == 0 {
		return "No tasks.", nil
	}
	if tc.bot.IsTask() {
		e.markTaskHoldsParentContext(tc.ctx, tc.pod, &tc.bot)
	}
	var b strings.Builder
	for _, t := range tasks {
		title := displayTaskTitle(t)
		fmt.Fprintf(&b, "- id=%s title=%q status=%s mode=%s", t.ID, title, t.TaskStatus, t.EffectiveTaskMode())
		if d := strings.TrimSpace(t.TaskDescription); d != "" {
			fmt.Fprintf(&b, " description=%q", d)
		}
		fmt.Fprintf(&b, " created=%s", t.CreatedAt.Format(time.RFC3339))
		if t.TaskClosedAt != nil {
			fmt.Fprintf(&b, " closed=%s", t.TaskClosedAt.Format(time.RFC3339))
		}
		if r := strings.TrimSpace(t.TaskResult); r != "" {
			runes := []rune(r)
			if len(runes) > 120 {
				r = string(runes[:120]) + "..."
			}
			fmt.Fprintf(&b, " result=%q", r)
		}
		b.WriteString("\n")
	}
	return b.String(), nil
}

func (e *Engine) toolReadTask(tc *toolCtx, args map[string]any) (string, error) {
	taskID := strArg(args, "task_id")
	if strings.TrimSpace(taskID) == "" {
		return "", fmt.Errorf("task_id is required")
	}
	task, err := e.deps.Store.GetBot(tc.ctx, taskID)
	if err != nil {
		return "", fmt.Errorf("task %q not found", taskID)
	}
	parentID := tc.bot.ID
	if tc.bot.IsTask() {
		parentID = tc.bot.ParentBotID
	}
	if !task.IsTask() || task.ParentBotID != parentID {
		return "", fmt.Errorf("task %q is not under this bot's parent", taskID)
	}
	if tc.bot.IsTask() && taskID != tc.bot.ID && e.isTaskParentContextWithheld(tc.ctx, tc.pod, tc.bot) {
		return "Refused: sibling task transcripts are withheld because this task runs on a different model endpoint from its parent bot. Enable \"Share parent conversation history across endpoints\" in the parent bot's settings to allow reading sibling tasks.", nil
	}
	out, count, err := e.searchHistoryWithCount(tc, taskID, args)
	if err != nil {
		return "", err
	}
	if tc.bot.IsTask() && taskID != tc.bot.ID && count > 0 {
		e.markTaskHoldsParentContext(tc.ctx, tc.pod, &tc.bot)
	}
	return out, nil
}

func (e *Engine) toolReadParentHistory(tc *toolCtx, args map[string]any) (string, error) {
	if !tc.bot.IsTask() {
		return "", fmt.Errorf("read_parent_history is only available to tasks")
	}
	if e.isTaskParentContextWithheld(tc.ctx, tc.pod, tc.bot) {
		return "Refused: parent conversation history is withheld because this task runs on a different model endpoint from its parent bot. Enable \"Share parent conversation history across endpoints\" in the parent bot's settings to allow read_parent_history.", nil
	}
	out, count, err := e.searchHistoryWithCount(tc, tc.bot.ParentBotID, args)
	if err != nil {
		return "", err
	}
	if count > 0 {
		e.markTaskHoldsParentContext(tc.ctx, tc.pod, &tc.bot)
	}
	return out, nil
}

func (e *Engine) searchHistoryWithCount(tc *toolCtx, botID string, args map[string]any) (string, int, error) {
	opts := transcriptOptionsFromArgs(args)
	startSeq := int64(intArg(args, "start_seq", 0))
	endSeq := int64(intArg(args, "end_seq", 0))
	limit := intArg(args, "limit", 20)
	if seq := intArg(args, "seq", 0); seq > 0 {
		startSeq, endSeq, limit = int64(seq), int64(seq), 1
		opts.full = true
	}
	msgs, err := e.deps.Store.SearchBotHistory(tc.ctx, botID, startSeq, endSeq, limit, strArg(args, "query"))
	if err != nil {
		return "", 0, err
	}
	return formatTranscript(msgs, opts), len(msgs), nil
}

// canStartTasks is the single gate controlling whether bot may create child
// tasks via start_task (and whether it receives the main-bot task delegation
// prompt). Tasks never start child tasks, and a main bot opts out via
// DisableAutoTasks (or when Engine.EnableStartTask is disabled).
func (e *Engine) canStartTasks(bot model.Bot) bool {
	return !bot.IsTask() && e.EnableStartTask && !bot.DisableAutoTasks
}

func (e *Engine) toolStartTask(tc *toolCtx, args map[string]any) (string, error) {
	if tc.bot.IsTask() {
		return "", fmt.Errorf("start_task is only available to bots (a task cannot spawn child tasks)")
	}
	if !e.canStartTasks(tc.bot) {
		return "", fmt.Errorf("start_task is disabled for this bot")
	}
	title := strings.TrimSpace(strArg(args, "title"))
	if title == "" {
		return "", fmt.Errorf("title is required")
	}
	description := strings.TrimSpace(strArg(args, "description"))
	if description == "" {
		return "", fmt.Errorf("description is required")
	}
	mode := strings.TrimSpace(strArg(args, "mode"))
	if mode == "" {
		return "", fmt.Errorf("mode is required (must be %q or %q)", model.TaskModeOneOff, model.TaskModeOpenEnded)
	}
	if mode != model.TaskModeOneOff && mode != model.TaskModeOpenEnded {
		return "", fmt.Errorf("invalid mode %q (must be %q or %q)", mode, model.TaskModeOneOff, model.TaskModeOpenEnded)
	}
	nextHop := tc.hop + 1
	if nextHop > e.maxHops() {
		return "", fmt.Errorf("MAX_BOT_HOPS (%d) reached; cannot start child task", e.maxHops())
	}
	task, err := e.createTaskWithRequester(tc.ctx, tc.bot.ID, title, description, strArg(args, "prompt"), mode, "", nextHop, tc.requester)
	if err != nil {
		return "", err
	}
	if tc.requester.botID != "" {
		reqName := e.resolveRequesterName(tc.ctx, tc.pod, tc.bot, tc.requester.botID, tc.requester.podID, tc.requester.chainID)
		if reqName != "" {
			if mode == model.TaskModeOpenEnded {
				return fmt.Sprintf("Task created: id=%s title=%q mode=%s (requested by %s)\nThis is an open-ended task: it opens as its own chat tile and stays open until the user closes it (it will not auto-close or report back on its own). Inform %q via send_bot_message that you started %q as an open-ended task where the user can continue, then end your turn.", task.ID, displayTaskTitle(task), mode, reqName, reqName, displayTaskTitle(task)), nil
			}
			return fmt.Sprintf("Task created: id=%s title=%q mode=%s (requested by %s)\nEnd your turn now without replying to %q yet and without polling — you will be woken automatically when the task finishes so you can relay the complete outcome back to %q via send_bot_message.", task.ID, displayTaskTitle(task), mode, reqName, reqName, reqName), nil
		}
	}
	if mode == model.TaskModeOpenEnded {
		return fmt.Sprintf("Task created: id=%s title=%q mode=%s\nThis is an open-ended task: it opens as its own chat tile and stays open until the user closes it (it will not auto-close or report back on its own). Tell the user in one sentence what you started as an open-ended task and that they can continue there, then end your turn.", task.ID, displayTaskTitle(task), mode), nil
	}
	return fmt.Sprintf("Task created: id=%s title=%q mode=%s\nTell the user in one sentence what you started as a one-off task and end your turn — do NOT poll list_tasks or read_task in a loop; you will be woken automatically when the task finishes and reports back.", task.ID, displayTaskTitle(task), mode), nil
}

func (e *Engine) toolSendToTask(tc *toolCtx, args map[string]any) (string, error) {
	if tc.bot.IsTask() {
		return "", fmt.Errorf("send_to_task is only available to bots (a task cannot send to a sibling task)")
	}
	taskID := strings.TrimSpace(strArg(args, "task_id"))
	message := strings.TrimSpace(strArg(args, "message"))
	if taskID == "" || message == "" {
		return "", fmt.Errorf("task_id and message are required")
	}
	task, err := e.deps.Store.GetBot(tc.ctx, taskID)
	if err != nil {
		return "", fmt.Errorf("task %q not found", taskID)
	}
	if !task.IsTask() {
		return "", fmt.Errorf("bot %q is not a task", taskID)
	}
	if task.ParentBotID != tc.bot.ID {
		return "", fmt.Errorf("task %q is not a child of this bot", taskID)
	}
	// Authorization/origin guard: a user-origin task must have been explicitly
	// reported to this parent before the parent may send it back.
	if !task.IsBotStartedTask() && !task.TaskReportedToParent {
		return "", fmt.Errorf("the user has not reported task %q to this parent yet; it cannot be sent back with revision notes", taskID)
	}
	nextHop := tc.hop + 1
	if nextHop > e.maxHops() {
		return "", fmt.Errorf("MAX_BOT_HOPS (%d) reached; cannot send back to task", e.maxHops())
	}
	// Reopen a closed task before delivering back to it, refusing to silently
	// activate a cross-endpoint pinned task on an encrypted or share-enabled Pod.
	// Re-fetch the live parent bot from the store rather than trusting tc.bot so
	// mid-turn parent model or share-flag changes are enforced immediately.
	if task.TaskStatus == model.TaskStatusClosed {
		if strings.TrimSpace(task.LLMModelID) != "" {
			liveParent, perr := e.deps.Store.GetBot(tc.ctx, tc.bot.ID)
			if perr != nil {
				return "", fmt.Errorf("cannot verify parent model state before reopening task %q: %w", taskID, perr)
			}
			ownerID := strings.TrimSpace(tc.pod.OwnerUserID)
			if ownerID == "" {
				ownerID = strings.TrimSpace(tc.pod.CreatedBy)
			}
			if (tc.pod.Encrypted || liveParent.TaskShareParentContext) &&
				model.AreConfiguredModelsCrossEndpoint(tc.ctx, e.deps.Store, ownerID, liveParent.LLMModelID, task.LLMModelID) {
				return "", fmt.Errorf("cannot automatically reopen closed task %q because its pinned model is on a different endpoint from this bot; ask the Pod owner to reopen it explicitly", taskID)
			}
		}
		reopened, rerr := e.reopenTask(tc.ctx, task)
		if rerr != nil {
			return "", rerr
		}
		task = reopened
	}
	pod, err := e.deps.Store.GetPod(tc.ctx, task.PodID)
	if err != nil {
		return "", err
	}
	if _, _, err := e.deliver(tc.ctx, pod, task, deliverSpec{
		eventType:     model.EventBotMessage,
		content:       message,
		sender:        tc.bot.Name,
		senderPodID:   tc.pod.ID,
		senderPodSlug: tc.pod.Slug,
		authority:     "delegated_user",
		hopCount:      nextHop,
		chainID:       newChainID(),
	}); err != nil {
		return "", err
	}
	if task.IsOpenEndedTask() {
		return fmt.Sprintf("Sent message to open-ended task %q. Open-ended tasks continue in their own chat and do not auto-close or report back on their own — end your turn now without polling.", taskID), nil
	}
	return fmt.Sprintf("Sent revision notes back to task %q.\nDo NOT poll list_tasks or read_task in a loop — end your turn now (or do independent work) and you will be woken automatically when the task reports back.", taskID), nil
}

func (e *Engine) toolCompleteTask(tc *toolCtx, args map[string]any) (string, error) {
	if !tc.bot.IsTask() {
		return "", fmt.Errorf("complete_task is only available to tasks")
	}
	if !tc.bot.IsOneOffTask() {
		if tc.bot.IsBotStartedTask() {
			return "", fmt.Errorf("complete_task is only available to one-off tasks: open-ended tasks stay open until the user closes them")
		}
		return "", fmt.Errorf("complete_task is not available to user-started or open-ended tasks: these tasks are verified and closed by the user, so they never auto-close or auto-notify the parent")
	}
	summary := strings.TrimSpace(strArg(args, "summary"))
	if summary == "" {
		return "", fmt.Errorf("summary is required")
	}
	output := strings.TrimSpace(strArg(args, "output"))
	facts := strings.TrimSpace(strArg(args, "facts"))

	// Automatic fallback capture: when the task did not pass an explicit
	// output, surface its deliverable from the same step's assistant text (or,
	// failing that, the most recent non-empty assistant message) so the parent
	// receives the actual work instead of only a summary.
	if output == "" {
		if t := strings.TrimSpace(stripVoiceTags(tc.assistantText)); t != "" {
			output = t
		} else {
			output = e.latestTaskAssistantOutput(tc.ctx, tc.bot.ID)
		}
		output = boundOutput(output, maxAutoOutputChars, tc.bot.ID)
	} else {
		output = boundOutput(output, maxExplicitOutputChars, tc.bot.ID)
	}

	fresh, err := e.deps.Store.GetBot(tc.ctx, tc.bot.ID)
	if err != nil {
		return "", err
	}
	if fresh.TaskStatus == model.TaskStatusClosed {
		return "", fmt.Errorf("task is already closed")
	}
	parent, err := e.deps.Store.GetBot(tc.ctx, tc.bot.ParentBotID)
	if err != nil {
		return "", err
	}

	// The task is closed and its parent told, in one transaction. A cut of the turn before
	// that is stored, also while the database is busy, leaves the task open.
	storeCtx, cancel := context.WithTimeout(tc.ctx, model.StoreWriteTimeout)
	defer cancel()
	report := e.reportToParent(storeCtx, tc.pod, fresh, parent, summary, output, facts, "delegated_user", tc.hop+1)
	hopPaused := report.Event.Status == model.MailboxPausedHopLimit

	answer := fmt.Sprintf("Task completed. Result: %s", summary)
	if hopPaused {
		answer = fmt.Sprintf("Task completed (MAX_BOT_HOPS (%d) reached: parent wakeup paused and awaits operator resume in the UI). Result: %s", e.maxHops(), summary)
	}
	// The completion task_event on the task's own thread (Slice 5's bottom summary
	// card reads it here), the answer to this tool call, and the parent's message.
	msgs := report.Messages
	msgs[0].EndsEvents = tc.turnEvents
	if tc.toolCallID != "" {
		msgs = append(msgs, model.Message{
			BotID: tc.bot.ID, PodID: tc.pod.ID, Role: "tool", EventType: model.EventToolResult,
			ChainID: tc.chainID, HopCount: tc.hop, Content: answer, ToolCallID: tc.toolCallID, CreatedAt: time.Now().UTC(),
		})
	}
	if hopPaused {
		notice := fmt.Sprintf("MAX_BOT_HOPS (%d) reached when task %q (%s) completed: automatic parent wakeup was paused for operator resume.", e.maxHops(), displayTaskTitle(tc.bot), tc.bot.ID)
		if report.requesterName != "" {
			notice = fmt.Sprintf("MAX_BOT_HOPS (%d) reached when task %q (%s) completed (requested by %s): automatic parent wakeup was paused for operator resume.", e.maxHops(), displayTaskTitle(tc.bot), tc.bot.ID, report.requesterName)
		}
		msgs = append(msgs, errorNotice(tc.pod, parent, report.Event.ChainID, report.Event.HopCount, notice))
	} else {
		msgs = append(msgs, eventMessage(&report.Event))
	}
	report.Messages = msgs
	saved, err := e.deps.Store.CompleteTask(storeCtx, report.TaskCompletion)
	if err != nil {
		report.notStored()
		return "", err
	}
	ctx := context.WithoutCancel(tc.ctx) // it is done, whatever comes of the turn
	// A closed task takes no notices; its monitors would only keep their slots.
	e.abortBotMonitors([]string{tc.bot.ID})
	for _, m := range saved {
		if m.Role == "tool" {
			tc.savedResult = m // runTurn publishes it
			continue
		}
		e.publish(model.SSEEvent{Type: "message_created", PodID: tc.pod.ID, BotID: m.BotID, Payload: m})
	}
	e.wakeForReport(ctx, report.Event)

	// Notify live UI clients that the task transitioned to closed.
	if closed, err := e.deps.Store.GetBot(ctx, tc.bot.ID); err == nil {
		e.publish(model.SSEEvent{Type: "bot_updated", PodID: tc.pod.ID, BotID: closed.ID, Payload: closed})
	}

	// Terminal: stop any further tool calls this turn. The turn's own context is
	// deliberately NOT cancelled — only a user Close cancels an active turn.
	tc.completeTask = true
	return answer, nil
}
