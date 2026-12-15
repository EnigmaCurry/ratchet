package actor

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"sync"
	"time"

	"github.com/EnigmaCurry/ratchet/internal/config"
	"github.com/EnigmaCurry/ratchet/internal/model"
	"github.com/google/uuid"
	"github.com/robfig/cron/v3"
)

// Deps bundles every dependency the actor Engine programs against. All of them
// are interfaces from internal/model (or the plain config.Config value), so the
// Engine never reaches into another package's concrete implementation.
type Deps struct {
	Cfg          config.Config
	Store        model.Store
	Sandbox      model.SandboxManager
	LLM          model.LLMClient
	Searcher     model.WebSearcher
	Fetcher      model.WebFetcher
	Skills       model.SkillManager
	Blobs        model.BlobSpiller
	Compactor    model.ContextCompactor
	Hub          model.EventBroadcaster
	Logs         model.LogStore
	ImageGen     model.ImageGenerator
	IsPodLocked  func(pod model.Pod) bool
	PeekPodDEK   func(podID string) ([]byte, bool)
	PushNotifier model.PushNotifier
}

// Engine is the pod-scoped bot actor runner. It lazily spawns at most one turn
// goroutine per bot, drains the durable mailbox, and runs LLM/tool turns.
type Engine struct {
	deps      Deps
	mu        sync.Mutex
	recoverMu sync.Mutex                    // serializes restart/unlock recovery passes
	running   map[string]bool               // botID -> a turn goroutine (or recovery/compaction) is active
	cancels   map[string]context.CancelFunc // botID -> cancel func for the in-flight turn
	baseCtx   context.Context
	wg        sync.WaitGroup
	started   bool

	// EnableStartTask gates the start_task LLM tool registration. It defaults to
	// true (set in NewEngine) so live servers let bots delegate work to tasks;
	// tests can still construct an Engine and flip it false to exercise the
	// gated path. The handler itself is always implemented.
	EnableStartTask bool

	// liveMu guards the in-memory live turn state for every bot, keyed by botID.
	// liveSeq is a monotonic counter bumped on every live-state mutation so a
	// client can order snapshots and detect staleness across reloads.
	liveMu  sync.RWMutex
	liveSeq uint64
	live    map[string]*liveBotEntry
}

// liveBotEntry holds the ephemeral in-flight state for a single bot.
type liveBotEntry struct {
	podID     string
	state     string
	activity  string
	content   strings.Builder
	reasoning strings.Builder
	seq       uint64
	updatedAt time.Time
}

// NewEngine builds an Engine from its dependencies.
func NewEngine(deps Deps) *Engine {
	return &Engine{
		deps:            deps,
		running:         make(map[string]bool),
		cancels:         make(map[string]context.CancelFunc),
		baseCtx:         context.Background(),
		live:            make(map[string]*liveBotEntry),
		EnableStartTask: true,
	}
}

// Start registers the sandbox exit callback, resumes any bots with pending
// mailbox events, and launches the schedule ticker. It returns immediately;
// cancellation of ctx stops the background loops.
func (e *Engine) Start(ctx context.Context) error {
	e.mu.Lock()
	if e.started {
		e.mu.Unlock()
		return nil
	}
	e.started = true
	e.baseCtx = ctx
	e.mu.Unlock()

	e.deps.Sandbox.SetExitCallback(e.handleProcessExit)

	// Heal any stale transient states (thinking, running_tool, compacting)
	// persisted in SQLite from a previous daemon run before waking pending work.
	// Durable states (sleeping, paused_hops, waiting_input) are left untouched:
	// waiting_input means a bot is mid-interview and must resume on the user's
	// reply, never be silently reset to sleeping.
	if bots, err := e.deps.Store.ListAllBots(ctx); err == nil {
		for _, b := range bots {
			e.healBotTransientState(ctx, b)
		}
	}
	// ListAllBots returns real bots only; also heal any task rows stuck in a
	// transient state (thinking/running_tool/compacting) from a prior daemon run.
	if pods, perr := e.deps.Store.ListPods(ctx); perr == nil {
		for _, p := range pods {
			if tasks, terr := e.deps.Store.ListTasksByPod(ctx, p.ID); terr == nil {
				for _, t := range tasks {
					e.healBotTransientState(ctx, t)
				}
			}
		}
	}

	// Synthesize interrupted tool results and re-wake any turns left in
	// "processing" from a previous daemon run (deferring locked encrypted Pods).
	e.RecoverInterruptedTurns(ctx)

	e.wg.Add(1)
	go e.scheduleLoop(ctx)

	if ids, err := e.deps.Store.ListBotsWithPendingMailbox(ctx); err == nil {
		for _, id := range ids {
			if b, berr := e.deps.Store.GetBot(ctx, id); berr == nil && (b.Archived || (b.IsTask() && b.TaskStatus == model.TaskStatusClosed)) {
				continue
			}
			e.wake(id)
		}
	}
	return nil
}

// healBotTransientState resets a bot (or task) stuck in a transient runtime
// state from a previous daemon run back to an idle state, preserving
// paused_hops when paused mailbox work exists. Durable states (sleeping,
// paused_hops, waiting_input) are left untouched.
func (e *Engine) healBotTransientState(ctx context.Context, b model.Bot) {
	if b.Archived {
		return
	}
	switch b.State {
	case model.BotStateThinking, model.BotStateRunningTool, model.BotStateCompacting:
		next := model.BotStateSleeping
		if paused, perr := e.deps.Store.ListPausedMailbox(ctx, b.ID); perr == nil && len(paused) > 0 {
			next = model.BotStatePausedHops
		}
		_ = e.deps.Store.UpdateBotState(ctx, b.ID, next)
	}
}

// scheduleLoop wakes due one-shot timers and cron schedules every second.
func (e *Engine) scheduleLoop(ctx context.Context) {
	defer e.wg.Done()
	ticker := time.NewTicker(time.Second)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case now := <-ticker.C:
			e.tickSchedules(ctx, now)
		}
	}
}

func (e *Engine) tickSchedules(ctx context.Context, now time.Time) {
	due, err := e.deps.Store.ListDueSchedules(ctx, now)
	if err != nil {
		return
	}
	for _, sc := range due {
		var nextRun time.Time
		enabled := sc.Enabled
		switch sc.Kind {
		case "cron":
			sched, perr := cron.ParseStandard(sc.Spec)
			if perr != nil {
				enabled = false
			} else {
				nextRun = sched.Next(now)
			}
		default: // "once": fire exactly once, then disable.
			enabled = false
		}
		if err := e.enqueueTimerEvent(ctx, sc); err == nil {
			_ = e.deps.Store.UpdateScheduleAfterRun(ctx, sc.ID, nextRun, enabled)
			// A one-shot timer flips enabled=false after it fires, which changes
			// the bot's derived active_schedule_count; broadcast so the UI badge
			// updates live.
			if !enabled && e.deps.Hub != nil {
				if freshBot, gerr := e.deps.Store.GetBot(ctx, sc.BotID); gerr == nil {
					if pod, perr := e.deps.Store.GetPod(ctx, freshBot.PodID); perr == nil && !e.isPodLocked(pod) {
						e.deps.Hub.Publish(model.SSEEvent{Type: "bot_updated", PodID: pod.ID, BotID: freshBot.ID, Payload: freshBot})
					}
				}
			}
		} else if errors.Is(err, model.ErrPodLocked) {
			// Leave next_run_at untouched so the schedule fires once unlocked.
			continue
		}
	}
}

// enqueueTimerEvent delivers a timer_event wakeup for a due schedule.
func (e *Engine) enqueueTimerEvent(ctx context.Context, sc model.Schedule) error {
	bot, err := e.deps.Store.GetBot(ctx, sc.BotID)
	if err != nil {
		return err
	}
	pod, err := e.deps.Store.GetPod(ctx, bot.PodID)
	if err != nil {
		return err
	}
	_, _, err = e.deliver(ctx, pod, bot, deliverSpec{
		eventType: model.EventTimer,
		content:   sc.Prompt,
		sender:    "timer",
		hopCount:  0,
		chainID:   newChainID(),
	})
	return err
}

// handleProcessExit is registered as the SandboxManager exit callback. It
// enqueues a process_event wakeup in the owning bot's mailbox and wakes it.
func (e *Engine) handleProcessExit(n model.ProcessExitNotice) {
	ctx := context.Background()
	bot, err := e.deps.Store.GetBot(ctx, n.BotID)
	if err != nil {
		return
	}
	pod, err := e.deps.Store.GetPod(ctx, bot.PodID)
	if err != nil {
		return
	}
	e.publishWorkspaceChanged(pod, bot.ID, nil, "process_exit")
	content := fmt.Sprintf("Background process %s (%s) exited with code %d.\nLog path: %s\n%s",
		n.ProcID, n.Command, n.ExitCode, n.LogPath, strings.TrimSpace(n.TailOutput))
	_, _, _ = e.deliver(ctx, pod, bot, deliverSpec{
		eventType:     model.EventProcessExit,
		content:       content,
		sender:        "process:" + n.ProcID,
		senderPodID:   pod.ID,
		senderPodSlug: pod.Slug,
		hopCount:      0,
		chainID:       newChainID(),
	})
}

// deliver is the single, consistent inbound path: it formats the XML envelope,
// appends the user-role Message (so the transcript and prompt are byte-stable),
// broadcasts message_created, enqueues the mailbox event marked already
// appended, and wakes the bot. Returns the persisted Message and MailboxEvent.
func (e *Engine) deliver(ctx context.Context, pod model.Pod, bot model.Bot, spec deliverSpec) (model.Message, model.MailboxEvent, error) {
	if e.isPodLocked(pod) {
		return model.Message{}, model.MailboxEvent{}, model.ErrPodLocked
	}
	// Mailbox guard for tasks: a closed task never accepts non-user wakeups; a
	// user message auto-reopens it and re-enqueues at hop 0 on a fresh chain.
	if bot.IsTask() && bot.TaskStatus == model.TaskStatusClosed {
		switch spec.eventType {
		case model.EventUserMessage, model.EventInterviewResponse:
			reopened, rerr := e.reopenTask(ctx, bot)
			if rerr != nil {
				return model.Message{}, model.MailboxEvent{}, rerr
			}
			bot = reopened
			spec.hopCount = 0
			spec.chainID = newChainID()
		default:
			return model.Message{}, model.MailboxEvent{}, fmt.Errorf("task %q is closed", bot.ID)
		}
	}
	now := time.Now().UTC()
	// A task_event is persisted as the structured JSON payload itself (not an
	// XML envelope) so Slice 4 archive remapping and Slice 5 UI cards can read
	// it directly; the prompt builder renders it readably later.
	content := spec.content
	if spec.eventType != model.EventTaskEvent {
		content = formatEnvelope(spec.eventType, pod.Slug, spec.sender, spec.senderPodSlug, spec.authority, spec.privileged, spec.hopCount, e.maxHops(), spec.interviewID, spec.secretID, spec.task, now, spec.content)
	}

	msg := model.Message{
		BotID:         bot.ID,
		PodID:         pod.ID,
		Role:          "user",
		EventType:     spec.eventType,
		Sender:        spec.sender,
		SenderPodID:   spec.senderPodID,
		SenderPodSlug: spec.senderPodSlug,
		ChainID:       spec.chainID,
		HopCount:      spec.hopCount,
		Content:       content,
		CreatedAt:     now,
	}
	saved, err := e.deps.Store.AppendMessage(ctx, msg)
	if err != nil {
		return model.Message{}, model.MailboxEvent{}, err
	}
	e.publish(model.SSEEvent{Type: "message_created", PodID: pod.ID, BotID: bot.ID, Payload: saved})

	payload, _ := json.Marshal(inboxPayload{
		Content:         content,
		Sender:          spec.sender,
		SenderPodID:     spec.senderPodID,
		SenderPodSlug:   spec.senderPodSlug,
		Authority:       spec.authority,
		Privileged:      spec.privileged,
		AlreadyAppended: true,
		MessageSeq:      saved.Seq,
	})
	mb := model.MailboxEvent{
		BotID:       bot.ID,
		PodID:       pod.ID,
		SenderPodID: spec.senderPodID,
		EventType:   spec.eventType,
		Payload:     payload,
		ChainID:     spec.chainID,
		HopCount:    spec.hopCount,
		Status:      model.MailboxPending,
		CreatedAt:   now,
	}
	enqueued, err := e.deps.Store.EnqueueMailbox(ctx, mb)
	if err != nil {
		return saved, model.MailboxEvent{}, err
	}
	e.wake(bot.ID)
	return saved, enqueued, nil
}

// pauseHop enqueues a paused_hop_limit mailbox event without appending the
// message: it is only materialized (appended + broadcast) once an operator
// resumes the bot's hops.
func (e *Engine) pauseHop(ctx context.Context, targetPod model.Pod, targetBot model.Bot, spec deliverSpec, nextHop int) error {
	if targetBot.IsTask() && targetBot.TaskStatus == model.TaskStatusClosed {
		return fmt.Errorf("task %q is closed", targetBot.ID)
	}
	now := time.Now().UTC()
	env := formatEnvelope(spec.eventType, targetPod.Slug, spec.sender, spec.senderPodSlug, spec.authority, spec.privileged, nextHop, e.maxHops(), spec.interviewID, spec.secretID, spec.task, now, spec.content)
	payload, _ := json.Marshal(inboxPayload{
		Content:         env,
		Sender:          spec.sender,
		SenderPodID:     spec.senderPodID,
		SenderPodSlug:   spec.senderPodSlug,
		Authority:       spec.authority,
		Privileged:      spec.privileged,
		AlreadyAppended: false,
	})
	mb := model.MailboxEvent{
		BotID:       targetBot.ID,
		PodID:       targetPod.ID,
		SenderPodID: spec.senderPodID,
		EventType:   spec.eventType,
		Payload:     payload,
		ChainID:     spec.chainID,
		HopCount:    nextHop,
		Status:      model.MailboxPausedHopLimit,
		CreatedAt:   now,
	}
	if _, err := e.deps.Store.EnqueueMailbox(ctx, mb); err != nil {
		return err
	}
	e.setState(ctx, targetPod.ID, targetBot.ID, model.BotStatePausedHops, "")
	return nil
}

func (e *Engine) isPodLocked(pod model.Pod) bool {
	if !pod.Encrypted {
		return false
	}
	if e.deps.IsPodLocked == nil {
		return false
	}
	return e.deps.IsPodLocked(pod)
}

// WakePendingForPod wakes any bots or open tasks in podID that have pending
// mailbox events queued while the Pod was locked.
func (e *Engine) WakePendingForPod(ctx context.Context, podID string) {
	pending, err := e.deps.Store.ListBotsWithPendingMailbox(ctx)
	if err != nil || len(pending) == 0 {
		return
	}
	if bots, berr := e.deps.Store.ListBotsByPod(ctx, podID); berr == nil {
		for _, b := range bots {
			if b.Archived {
				continue
			}
			if containsString(pending, b.ID) {
				e.wake(b.ID)
			}
		}
	}
	if tasks, terr := e.deps.Store.ListTasksByPod(ctx, podID); terr == nil {
		for _, t := range tasks {
			if t.Archived || t.TaskStatus == model.TaskStatusClosed {
				continue
			}
			if containsString(pending, t.ID) {
				e.wake(t.ID)
			}
		}
	}
}

// SendUserMessage records and delivers a human user_message with a fresh chain
// (hop_count = 0), wakes the bot (or injects mid-turn), and returns the
// persisted Message synchronously.
func (e *Engine) SendUserMessage(ctx context.Context, botID, sender, content string) (model.Message, error) {
	bot, err := e.deps.Store.GetBot(ctx, botID)
	if err != nil {
		return model.Message{}, err
	}
	pod, err := e.deps.Store.GetPod(ctx, bot.PodID)
	if err != nil {
		return model.Message{}, err
	}
	if e.isPodLocked(pod) {
		return model.Message{}, model.ErrPodLocked
	}
	msg, _, err := e.deliver(ctx, pod, bot, deliverSpec{
		eventType: model.EventUserMessage,
		content:   content,
		sender:    sender,
		hopCount:  0,
		chainID:   newChainID(),
	})
	return msg, err
}

// SubmitInterviewReply records the user's answers to a pending InterviewPrompt
// and delivers them back to the bot as an interview_response wakeup on a fresh
// chain, then wakes the bot.
func (e *Engine) SubmitInterviewReply(ctx context.Context, botID, sender string, req model.InterviewReplyRequest) (model.Message, error) {
	bot, err := e.deps.Store.GetBot(ctx, botID)
	if err != nil {
		return model.Message{}, err
	}
	pod, err := e.deps.Store.GetPod(ctx, bot.PodID)
	if err != nil {
		return model.Message{}, err
	}
	if e.isPodLocked(pod) {
		return model.Message{}, model.ErrPodLocked
	}
	content := formatInterviewReplyMarkdown(req)
	msg, _, err := e.deliver(ctx, pod, bot, deliverSpec{
		eventType:   model.EventInterviewResponse,
		content:     content,
		sender:      sender,
		interviewID: req.InterviewID,
		hopCount:    0,
		chainID:     newChainID(),
	})
	return msg, err
}

// formatInterviewReplyMarkdown renders clean readable Markdown for the body of
// an interview_response envelope.
func formatInterviewReplyMarkdown(req model.InterviewReplyRequest) string {
	var b strings.Builder
	if req.Title != "" {
		fmt.Fprintf(&b, "### Interview Answers: %s\n", req.Title)
	} else {
		b.WriteString("### Interview Answers\n")
	}
	if req.Skipped {
		b.WriteString("_User skipped the interview._\n")
		return b.String()
	}
	for _, a := range req.Answers {
		label := a.Question
		switch {
		case a.Header != "" && a.Question != "":
			label = "[" + a.Header + "] " + a.Question
		case a.Header != "":
			label = a.Header
		}
		var parts []string
		parts = append(parts, a.Selected...)
		if strings.TrimSpace(a.Other) != "" {
			parts = append(parts, a.Other)
		}
		if len(parts) == 0 && a.Skipped {
			parts = append(parts, "_Skipped_")
		}
		if len(parts) == 0 {
			continue
		}
		fmt.Fprintf(&b, "- **%s**: %s\n", label, strings.Join(parts, ", "))
	}
	if strings.TrimSpace(req.Notes) != "" {
		b.WriteString("\n**Additional Notes:** " + req.Notes)
	}
	return b.String()
}

// TriggerWebhook renders the webhook prompt template, enqueues a webhook_event
// with a fresh chain, touches the webhook trigger time, wakes the target bot,
// and returns the enqueued mailbox event ID.
func (e *Engine) TriggerWebhook(ctx context.Context, wh model.Webhook, headers map[string]string, rawBody string) (string, error) {
	bot, err := e.deps.Store.GetBot(ctx, wh.TargetBotID)
	if err != nil {
		return "", err
	}
	pod, err := e.deps.Store.GetPod(ctx, bot.PodID)
	if err != nil {
		return "", err
	}
	if pod.Encrypted {
		return "", fmt.Errorf("actor: encrypted pods do not allow incoming webhooks")
	}
	_, mb, err := e.deliver(ctx, pod, bot, deliverSpec{
		eventType: model.EventWebhook,
		content:   renderWebhookPrompt(wh.PromptTemplate, rawBody),
		sender:    wh.Slug,
		hopCount:  0,
		chainID:   newChainID(),
	})
	if err != nil {
		return "", err
	}
	_ = e.deps.Store.TouchWebhookTriggered(ctx, wh.ID, time.Now())
	return mb.ID, nil
}

// StopBot cancels the in-flight turn for botID (aborting the upstream LLM
// stream / tool call) and transitions the bot back to sleeping.
func (e *Engine) StopBot(botID string) bool {
	e.mu.Lock()
	cancel := e.cancels[botID]
	e.mu.Unlock()
	if cancel == nil {
		return false
	}
	cancel()

	podID := ""
	if bot, err := e.deps.Store.GetBot(context.Background(), botID); err == nil {
		podID = bot.PodID
	}
	// Wipe in-RAM streaming buffers immediately so a lock/auto-lock never leaks
	// live plaintext content/reasoning back through LiveState.
	e.clearLiveStream(podID, botID)
	e.setState(context.Background(), podID, botID, model.BotStateSleeping, "")
	return true
}

// ResumeBotHops resumes paused_hop_limit mailbox events for botID and wakes it.
func (e *Engine) ResumeBotHops(ctx context.Context, botID string) (int, error) {
	bot, err := e.deps.Store.GetBot(ctx, botID)
	if err != nil {
		return 0, err
	}
	pod, err := e.deps.Store.GetPod(ctx, bot.PodID)
	if err != nil {
		return 0, err
	}
	if e.isPodLocked(pod) {
		return 0, model.ErrPodLocked
	}
	n, err := e.deps.Store.ResumePausedMailbox(ctx, botID)
	if err != nil {
		return 0, err
	}
	if n > 0 {
		e.setState(ctx, pod.ID, botID, model.BotStateSleeping, "")
		e.wake(botID)
	}
	return n, nil
}

// CompactBot runs an explicit manual compaction ("Compact Now") for botID,
// always restoring the bot's idle/paused state when finished (even on error,
// cancellation, or client disconnect), and broadcasts checkpoint_created when
// a new checkpoint is produced.
func (e *Engine) CompactBot(ctx context.Context, botID string) (*model.Checkpoint, error) {
	bot, err := e.deps.Store.GetBot(ctx, botID)
	if err != nil {
		return nil, err
	}
	pod, err := e.deps.Store.GetPod(ctx, bot.PodID)
	if err != nil {
		return nil, err
	}
	if e.isPodLocked(pod) {
		return nil, model.ErrPodLocked
	}
	if e.deps.Compactor == nil {
		return nil, fmt.Errorf("compactor unavailable")
	}

	// A task compacts with its parent's live configuration (context window and
	// model) and its own frozen-snapshot + current-task static prefix.
	bot = e.effectiveBot(ctx, bot)

	e.mu.Lock()
	if e.running[botID] {
		e.mu.Unlock()
		return nil, fmt.Errorf("bot is currently busy; wait for it to finish or click Stop first")
	}
	compactCtx, cancel := context.WithCancel(ctx)
	e.running[botID] = true
	e.cancels[botID] = cancel
	e.mu.Unlock()

	prevWaiting := bot.State == model.BotStateWaitingInput
	e.setState(context.Background(), pod.ID, bot.ID, model.BotStateCompacting, "")
	defer func() {
		cancel()
		bg := context.Background()
		e.mu.Lock()
		delete(e.cancels, botID)
		delete(e.running, botID)
		e.mu.Unlock()

		// If mailbox work arrived while compacting, wake the actor loop;
		// otherwise restore waiting_input, paused_hops, or sleeping.
		if pending, perr := e.deps.Store.ListBotsWithPendingMailbox(bg); perr == nil && containsString(pending, botID) {
			e.wake(botID)
			return
		}
		nextState := model.BotStateSleeping
		activity := ""
		if paused, perr := e.deps.Store.ListPausedMailbox(bg, botID); perr == nil && len(paused) > 0 {
			nextState = model.BotStatePausedHops
		} else if prevWaiting {
			nextState = model.BotStateWaitingInput
			activity = "Awaiting user answer"
		}
		e.setState(bg, pod.ID, botID, nextState, activity)
	}()

	prefix, err := e.buildSystemPrefix(compactCtx, pod, bot)
	if err != nil {
		e.recordLog("error", "compaction", pod, bot, "Failed to prepare compaction prompt", err.Error())
		return nil, err
	}
	bot.Model = e.modelFor(bot)
	cp, err := e.deps.Compactor.CompactNow(compactCtx, pod, bot, prefix)
	if err != nil {
		if compactCtx.Err() != nil {
			return nil, fmt.Errorf("compaction canceled")
		}
		e.recordLog("error", "compaction", pod, bot, "Manual context compaction failed", err.Error())
		return nil, err
	}
	if cp != nil {
		_ = e.deps.Store.SetBotActiveCheckpoint(context.Background(), botID, cp.ID)
		e.publish(model.SSEEvent{Type: "checkpoint_created", PodID: pod.ID, BotID: bot.ID, Payload: *cp})
	}
	return cp, nil
}

// wake spawns a turn goroutine for botID if none is already running. The
// running flag and the actor's final mailbox re-check share the engine mutex so
// an event enqueued immediately before wake() is never stranded.
func (e *Engine) wake(botID string) {
	e.mu.Lock()
	if e.running[botID] {
		e.mu.Unlock()
		return
	}
	e.running[botID] = true
	e.mu.Unlock()

	e.wg.Add(1)
	go e.runActorLoop(botID)
}

// LiveState returns the current in-memory live state for botID. The second
// return value is false when the actor has not yet recorded any state for the
// bot (e.g. no turn has run since daemon boot), or when the bot's encrypted Pod
// is locked (in which case the in-RAM streaming buffers are wiped first).
func (e *Engine) LiveState(botID string) (model.BotLiveState, bool) {
	e.liveMu.RLock()
	entry, ok := e.live[botID]
	if !ok {
		e.liveMu.RUnlock()
		return model.BotLiveState{}, false
	}
	st := model.BotLiveState{
		BotID:           botID,
		PodID:           entry.podID,
		State:           entry.state,
		CurrentActivity: entry.activity,
		Content:         entry.content.String(),
		Reasoning:       entry.reasoning.String(),
		Seq:             entry.seq,
		UpdatedAt:       entry.updatedAt,
	}
	e.liveMu.RUnlock()

	if e.deps.Store != nil {
		if b, err := e.deps.Store.GetBot(context.Background(), botID); err == nil {
			if p, perr := e.deps.Store.GetPod(context.Background(), b.PodID); perr == nil && e.isPodLocked(p) {
				e.clearLiveStream(p.ID, botID)
				return model.BotLiveState{}, false
			}
		}
	}
	return st, true
}

// clearLiveStream resets the accumulated streaming content and reasoning for a
// bot after an LLM call has been committed to the durable transcript (or
// discarded on error/cancel), returning the new monotonic seq.
func (e *Engine) clearLiveStream(podID, botID string) uint64 {
	e.liveMu.Lock()
	defer e.liveMu.Unlock()
	e.liveSeq++
	seq := e.liveSeq
	entry, ok := e.live[botID]
	if !ok {
		entry = &liveBotEntry{}
		e.live[botID] = entry
	}
	entry.podID = podID
	entry.content.Reset()
	entry.reasoning.Reset()
	entry.seq = seq
	entry.updatedAt = time.Now().UTC()
	return seq
}

func (e *Engine) setState(ctx context.Context, podID, botID, state, activity string) {
	_ = e.deps.Store.UpdateBotState(ctx, botID, state)

	e.liveMu.Lock()
	e.liveSeq++
	seq := e.liveSeq
	entry, ok := e.live[botID]
	if !ok {
		entry = &liveBotEntry{}
		e.live[botID] = entry
	}
	entry.podID = podID
	entry.state = state
	entry.activity = activity
	entry.seq = seq
	entry.updatedAt = time.Now().UTC()
	// Every state transition starts fresh (or leaves "thinking") streaming
	// buffers so a reload mid-turn never re-reads committed text.
	entry.content.Reset()
	entry.reasoning.Reset()
	e.liveMu.Unlock()

	e.publish(model.SSEEvent{
		Type:    "bot_state",
		PodID:   podID,
		BotID:   botID,
		Payload: botStatePayload{State: state, Activity: activity, CurrentActivity: activity, Seq: seq},
	})
}

func (e *Engine) publish(ev model.SSEEvent) {
	if e.deps.Hub != nil {
		e.deps.Hub.Publish(ev)
	}
}

func (e *Engine) publishWorkspaceChanged(pod model.Pod, botID string, paths []string, reason string) {
	if e.isPodLocked(pod) {
		return
	}
	var cleaned []string
	for _, p := range paths {
		if c := strings.TrimSpace(p); c != "" {
			cleaned = append(cleaned, c)
		}
	}
	e.publish(model.SSEEvent{
		Type:  "workspace_changed",
		PodID: pod.ID,
		BotID: botID,
		Payload: model.WorkspaceChangedPayload{
			PodID:  pod.ID,
			Paths:  cleaned,
			Reason: reason,
		},
	})
}

func (e *Engine) recordLog(level, source string, pod model.Pod, bot model.Bot, message, details string) {
	if e.deps.Logs == nil {
		return
	}
	e.deps.Logs.Record(model.LogEntry{
		Level:   level,
		Source:  source,
		PodID:   pod.ID,
		PodSlug: pod.Slug,
		BotID:   bot.ID,
		BotName: bot.Name,
		Message: message,
		Details: details,
	})
}

func (e *Engine) appendErrorNotice(ctx context.Context, pod model.Pod, bot model.Bot, chainID string, hop int, text string) {
	saved, err := e.deps.Store.AppendMessage(ctx, model.Message{
		BotID:     bot.ID,
		PodID:     pod.ID,
		Role:      "system",
		EventType: model.EventErrorNotice,
		Sender:    "ratchet",
		ChainID:   chainID,
		HopCount:  hop,
		Content:   text,
		CreatedAt: time.Now().UTC(),
	})
	if err == nil {
		e.publish(model.SSEEvent{Type: "message_created", PodID: pod.ID, BotID: bot.ID, Payload: saved})
	}
}

func (e *Engine) maxHops() int {
	if e.deps.Cfg.MaxBotHops <= 0 {
		return 12
	}
	return e.deps.Cfg.MaxBotHops
}

func newChainID() string {
	return uuid.NewString()
}

// renderWebhookPrompt substitutes {{payload}} / {{body}} when present, else
// appends the raw JSON body.
func renderWebhookPrompt(template, rawBody string) string {
	if strings.Contains(template, "{{payload}}") || strings.Contains(template, "{{body}}") {
		out := strings.ReplaceAll(template, "{{payload}}", rawBody)
		return strings.ReplaceAll(out, "{{body}}", rawBody)
	}
	return strings.TrimSpace(template) + "\n\n" + rawBody
}

// deliverSpec describes one inbound event for the single deliver path.
type deliverSpec struct {
	eventType     string
	content       string
	sender        string
	senderPodID   string
	senderPodSlug string
	authority     string
	privileged    bool
	hopCount      int
	chainID       string
	interviewID   string
	secretID      string
	task          string
}

// inboxPayload is the JSON body of a mailbox event's Payload.
type inboxPayload struct {
	Content         string `json:"content"`
	Sender          string `json:"sender,omitempty"`
	SenderPodID     string `json:"sender_pod_id,omitempty"`
	SenderPodSlug   string `json:"sender_pod_slug,omitempty"`
	Authority       string `json:"authority,omitempty"`
	Privileged      bool   `json:"privileged,omitempty"`
	AlreadyAppended bool   `json:"already_appended,omitempty"`
	MessageSeq      int64  `json:"message_seq,omitempty"`
}
