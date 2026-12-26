package actor

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/EnigmaCurry/ratchet/internal/bashgate"
	"github.com/EnigmaCurry/ratchet/internal/config"
	"github.com/EnigmaCurry/ratchet/internal/model"
	"github.com/google/uuid"
	"github.com/robfig/cron/v3"
)

// Deps bundles every dependency the actor Engine programs against. All of them
// are interfaces from internal/model (or the plain config.Config value), so the
// Engine never reaches into another package's concrete implementation.
// PreviewController aliases model.PreviewController so callers in or above
// internal/actor can reference it cleanly without importing internal/server.
type (
	PreviewController   = model.PreviewController
	PreviewDriveRequest = model.PreviewDriveRequest
	PreviewDriveResult  = model.PreviewDriveResult
)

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
	Preview      model.PreviewController
	IsPodLocked  func(pod model.Pod) bool
	PeekPodDEK   func(podID string) ([]byte, bool)
	PushNotifier model.PushNotifier
}

// engineWaitTimeout bounds Engine.Wait so a stuck goroutine cannot hang shutdown
// indefinitely. Variable so unit tests can exercise the timeout path quickly.
var engineWaitTimeout = 30 * time.Second

// engineGoroutineTracker guards Engine's WaitGroup against concurrent Add/Wait
// races during shutdown: once CloseAndWait closes admission, subsequent TryAdd
// calls return false instead of racing wg.Wait().
type engineGoroutineTracker struct {
	mu     sync.Mutex
	closed bool
	wg     sync.WaitGroup
}

func (t *engineGoroutineTracker) TryAdd() bool {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.closed {
		return false
	}
	t.wg.Add(1)
	return true
}

func (t *engineGoroutineTracker) Done() {
	t.wg.Done()
}

// CloseAndWait prevents further TryAdd admissions and waits up to timeout for
// already-admitted goroutines to call Done. Returns true when all exited before
// timeout.
func (t *engineGoroutineTracker) CloseAndWait(timeout time.Duration) bool {
	t.mu.Lock()
	t.closed = true
	t.mu.Unlock()

	done := make(chan struct{})
	go func() {
		t.wg.Wait()
		close(done)
	}()
	if timeout <= 0 {
		<-done
		return true
	}
	timer := time.NewTimer(timeout)
	defer timer.Stop()
	select {
	case <-done:
		return true
	case <-timer.C:
		return false
	}
}

// Engine is the pod-scoped bot actor runner. It lazily spawns at most one turn
// goroutine per bot, drains the durable mailbox, and runs LLM/tool turns.
type Engine struct {
	deps      Deps
	mu        sync.Mutex
	recoverMu sync.Mutex                    // serializes restart/unlock recovery passes
	running   map[string]bool               // botID -> a turn goroutine (or recovery/compaction) is active
	cancels   map[string]context.CancelFunc // botID -> cancel func for the in-flight turn
	// cancelMu is held for each change of cancels, together with mu, and alone by StopBot:
	// a loop that ends holds mu while it reads the database, and that can be the wait that
	// Stop is to end.
	cancelMu  sync.Mutex
	executing map[string]bool // approval ID -> this process runs its command, or stores its output
	// failedEvents has the queued events of which a failure is logged (see requeue), and
	// the bot of each.
	failedEvents map[string]string
	// holds counts the EndBot (or task close) calls under way per bot; see holdBot.
	holds map[string]int
	// ending has the bots among them that EndBot holds.
	ending map[string]bool
	// cutLoops has the bots of ending whose loop was running then and has ended since.
	cutLoops map[string]bool
	// compactCancels: botID -> cancel func for the turn's post-turn compaction,
	// which StopBot leaves alone.
	compactCancels map[string]context.CancelFunc

	baseCtx context.Context
	wg      engineGoroutineTracker
	started bool

	// servicesEditMu holds a *sync.Mutex per Pod id: shader_view's lock
	// around its edit of the Pod's services file (servicesEditLock).
	servicesEditMu sync.Map

	// EnableStartTask gates the start_task LLM tool registration. It defaults to
	// true (set in NewEngine) so live servers let bots delegate work to tasks;
	// tests can still construct an Engine and flip it false to exercise the
	// gated path. The handler itself is always implemented.
	EnableStartTask bool

	// liveMu guards the in-memory live turn state for every bot, keyed by botID.
	// liveSeq is a monotonic counter bumped on every live-state mutation so a
	// client can order snapshots and detect staleness across reloads. It starts
	// at the boot time in microseconds (see initialLiveSeq) so it also stays
	// monotonic across daemon restarts.
	liveMu  sync.RWMutex
	liveSeq uint64
	live    map[string]*liveBotEntry
	// bootSeq is liveSeq's starting value: above every seq the previous daemon
	// process handed out and below every seq this one will. See BootSeq.
	bootSeq uint64

	stateSeqs   atomic.Uint64
	stateOrders sync.Map // bot ID -> *stateOrder

	// budgetChanges counts the changes of budgets and models that can end a budget pause.
	budgetChanges atomic.Uint64

	// reqMu serializes concurrent deliver() admissions for the same
	// (botID, requestID) pair so duplicate retries never race AppendMessage.
	// promotableAdmitting tracks mailbox event IDs whose timeline Message has
	// already been appended in this process if UpdateMailboxStatus(pending)
	// transiently failed, allowing a subsequent retry to promote without
	// duplicating the Message or waking a message-less reservation.
	reqMu               sync.Mutex
	inFlightReqs        map[string]chan struct{}
	promotableAdmitting map[string]bool

	previewMu sync.RWMutex
	preview   model.PreviewController

	// taskMetaStarted (guarded by mu) records tasks whose one-shot first-prompt
	// title/description inference has already been started in this process.
	taskMetaStarted map[string]bool

	// gateMu guards clock and gate (injectable seams for deterministic expiry
	// tests and external bash approval judges).
	gateMu sync.RWMutex
	clock  func() time.Time
	gate   bashgate.Judge

	// budgetPauseMu is a leaf mutex guarding per-bot in-flight reserve needs,
	// pause-episode notice deduplication, and scoped release-sweep queues.
	budgetPauseMu         sync.Mutex
	inFlightReserveNeeded map[string]reserveNeed          // botID -> last refused ReserveNeeded
	budgetPauseNoticed    map[string]budgetPauseNoticeKey // botID -> noticed pause episode key
	budgetReleasePending  map[budgetReleaseKey]struct{}
	budgetReleaseAll      bool
	retryBots             map[string]bool // see retryLater
	// budgetReleaseCh wakes budgetPauseSweepLoop immediately when an in-flight
	// grant budget reservation settles or cancels (buffered 1, non-blocking).
	budgetReleaseCh chan struct{}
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
	// contextUsage is the last compactor measurement of the bot's prompt
	// against its context window; it survives state changes.
	contextUsage *model.ContextUsage
}

// NewEngine builds an Engine from its dependencies.
func NewEngine(deps Deps) *Engine {
	bootSeq := initialLiveSeq(time.Now())
	return &Engine{
		deps:                  deps,
		running:               make(map[string]bool),
		cancels:               make(map[string]context.CancelFunc),
		executing:             make(map[string]bool),
		failedEvents:          make(map[string]string),
		holds:                 make(map[string]int),
		ending:                make(map[string]bool),
		cutLoops:              make(map[string]bool),
		compactCancels:        make(map[string]context.CancelFunc),
		baseCtx:               context.Background(),
		live:                  make(map[string]*liveBotEntry),
		liveSeq:               bootSeq,
		bootSeq:               bootSeq,
		inFlightReqs:          make(map[string]chan struct{}),
		promotableAdmitting:   make(map[string]bool),
		taskMetaStarted:       make(map[string]bool),
		EnableStartTask:       true,
		preview:               deps.Preview,
		inFlightReserveNeeded: make(map[string]reserveNeed),
		budgetPauseNoticed:    make(map[string]budgetPauseNoticeKey),
		budgetReleasePending:  make(map[budgetReleaseKey]struct{}),
		budgetReleaseCh:       make(chan struct{}, 1),
	}
}

// initialLiveSeq is where a new Engine's liveSeq starts: the boot time in Unix
// microseconds. A browser keeps the highest seq it has seen per bot and drops
// any bot_state, delta or snapshot with a lower one, and its SSE stream
// reconnects by itself across a daemon restart without reloading the page. A
// counter that restarted at zero would leave every bot's last state frozen in
// that browser (most visibly a durable waiting_input, "Awaiting your answer",
// after the user answers). A process would need more than a million
// increments per second on average to outrun the next boot's start; the value
// stays below 2^53, so JavaScript numbers hold it exactly.
func initialLiveSeq(now time.Time) uint64 {
	if us := now.UnixMicro(); us > 0 {
		return uint64(us)
	}
	return 0
}

// SetPreviewController attaches or replaces the PreviewController used by the
// show_preview bot tool (wired after Server construction).
func (e *Engine) SetPreviewController(pc model.PreviewController) {
	e.previewMu.Lock()
	e.preview = pc
	e.previewMu.Unlock()
}

func (e *Engine) previewController() model.PreviewController {
	e.previewMu.RLock()
	pc := e.preview
	e.previewMu.RUnlock()
	if pc != nil {
		return pc
	}
	return e.deps.Preview
}

func (e *Engine) markAdmittingPromotable(mbID string) {
	e.reqMu.Lock()
	if e.promotableAdmitting == nil {
		e.promotableAdmitting = make(map[string]bool)
	}
	e.promotableAdmitting[mbID] = true
	e.reqMu.Unlock()
}

func (e *Engine) clearAdmittingPromotable(mbID string) {
	e.reqMu.Lock()
	delete(e.promotableAdmitting, mbID)
	e.reqMu.Unlock()
}

func (e *Engine) isAdmittingPromotable(mbID string) bool {
	e.reqMu.Lock()
	ok := e.promotableAdmitting[mbID]
	e.reqMu.Unlock()
	return ok
}

// retryStore calls fn, a store access, up to three times while it fails, each with its own
// time limit. It does not repeat it for something that is gone or once ctx has ended.
func retryStore(ctx context.Context, fn func(context.Context) error) error {
	for attempt := 1; ; attempt++ {
		callCtx, cancel := context.WithTimeout(ctx, model.StoreWriteTimeout)
		err := fn(callCtx)
		cancel()
		if err == nil || attempt == 3 || ctx.Err() != nil || errors.Is(err, model.ErrNotFound) || errors.Is(err, model.ErrBotArchived) {
			return err
		}
		time.Sleep(time.Duration(attempt) * 50 * time.Millisecond)
	}
}

// promoteAdmittingToPending transitions an already-materialized MailboxAdmitting
// row to MailboxPending using a fresh bounded background context, retrying once
// on transient store errors.
func (e *Engine) promoteAdmittingToPending(mbID string) error {
	for attempt := 0; attempt < 2; attempt++ {
		if attempt > 0 {
			time.Sleep(20 * time.Millisecond)
		}
		pctx, cancel := context.WithTimeout(context.Background(), model.StoreWriteTimeout)
		err := e.deps.Store.UpdateMailboxStatus(pctx, mbID, model.MailboxPending)
		cancel()
		if err == nil {
			e.clearAdmittingPromotable(mbID)
			return nil
		}
		if errors.Is(err, model.ErrBotArchived) {
			e.clearAdmittingPromotable(mbID)
			return err
		}
		if attempt == 1 {
			return err
		}
	}
	return nil
}

// acquireRequestSlot serializes concurrent deliver() calls for the same
// (botID, requestID) key without blocking unrelated bots or request IDs.
func (e *Engine) acquireRequestSlot(ctx context.Context, botID, requestID string) (func(), error) {
	key := botID + "\x00" + requestID
	for {
		e.reqMu.Lock()
		if e.inFlightReqs == nil {
			e.inFlightReqs = make(map[string]chan struct{})
		}
		waitCh, busy := e.inFlightReqs[key]
		if !busy {
			ch := make(chan struct{})
			e.inFlightReqs[key] = ch
			e.reqMu.Unlock()
			var once sync.Once
			return func() {
				once.Do(func() {
					e.reqMu.Lock()
					delete(e.inFlightReqs, key)
					close(ch)
					e.reqMu.Unlock()
				})
			}, nil
		}
		e.reqMu.Unlock()
		select {
		case <-waitCh:
		case <-ctx.Done():
			return nil, ctx.Err()
		}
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
	if ms, ok := e.deps.Sandbox.(actorMonitorSandbox); ok {
		ms.SetMonitorCallback(e.handleMonitorNotice)
	}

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
	// Expire any overdue pending bash approvals on unlocked Pods immediately at startup.
	e.SweepExpiredApprovals(ctx)
	// Resume any budget-paused bots whose period rolled over while offline.
	e.SweepBudgetPauses(ctx)

	if ctx.Err() == nil && e.wg.TryAdd() {
		go e.scheduleLoop(ctx)
	}
	if ctx.Err() == nil && e.wg.TryAdd() {
		go e.approvalExpiryLoop(ctx)
	}
	if ctx.Err() == nil && e.wg.TryAdd() {
		// Capture the optional release hook synchronously in Start before
		// launching the goroutine (tests may swap deps.LLM right after Start).
		hook, _ := e.deps.LLM.(budgetReleaseHook)
		if hook != nil {
			hook.SetBudgetReleasedHandler(func(spenderUserID, modelRowID string) {
				e.enqueueBudgetReleaseSweep(spenderUserID, modelRowID)
			})
		}
		go e.budgetPauseSweepLoop(ctx, hook)
	}

	if ids, err := e.deps.Store.ListBotsWithPendingMailbox(ctx); err == nil {
		for _, id := range ids {
			if b, berr := e.deps.Store.GetBot(ctx, id); berr == nil && (b.Archived || (b.IsTask() && b.TaskStatus == model.TaskStatusClosed)) {
				continue
			}
			if _, paused := e.isBotBudgetPaused(ctx, id); paused {
				continue
			}
			e.wake(id)
		}
	}
	return nil
}

// Wait closes goroutine admission and blocks up to engineWaitTimeout for all
// goroutines launched by the engine (actor loops, schedule ticker, recovery
// and metadata/TTS helpers) to exit. Call after cancelling the context passed
// to Start.
func (e *Engine) Wait() {
	if !e.wg.CloseAndWait(engineWaitTimeout) {
		log.Printf("actor: Engine.Wait timed out after %s with goroutines still running", engineWaitTimeout)
	}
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
		if _, bpaused := e.isBotBudgetPaused(ctx, b.ID); bpaused {
			next = model.BotStatePausedBudget
		} else if paused, perr := e.deps.Store.ListPausedMailbox(ctx, b.ID); perr == nil && len(paused) > 0 {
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
				if nextRun.IsZero() { // it never comes, like February 30th
					enabled = false
				}
			}
		default: // "once": fire exactly once, then disable.
			enabled = false
		}
		// Never retry schedules in a tight loop while a bot is paused on a
		// grant budget: skip cron ticks (advancing next_run_at) and defer
		// one-shot timers until the budget resets.
		if pause, bpaused := e.isBotBudgetPaused(ctx, sc.BotID); bpaused {
			if sc.Kind == "cron" {
				_ = e.deps.Store.UpdateScheduleAfterRun(ctx, sc.ID, nextRun, enabled)
			} else {
				deferTo := pause.ResetAt
				if deferTo.IsZero() || !deferTo.After(now) {
					deferTo = now.Add(time.Minute)
				}
				_ = e.deps.Store.UpdateScheduleAfterRun(ctx, sc.ID, deferTo, true)
			}
			continue
		}
		if err := e.enqueueTimerEvent(ctx, sc); err == nil {
			_ = e.deps.Store.UpdateScheduleAfterRun(ctx, sc.ID, nextRun, enabled)
			// A one-shot timer flips enabled=false after it fires, which changes
			// the bot's derived active_schedule_count; broadcast so the UI badge
			// updates live.
			if !enabled && e.deps.Hub != nil {
				if freshBot, gerr := e.deps.Store.GetBot(ctx, sc.BotID); gerr == nil {
					if pod, perr := e.deps.Store.GetPod(ctx, freshBot.PodID); perr == nil && !e.isPodLocked(pod) {
						e.publishBot(ctx, freshBot)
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

// handleMonitorNotice is registered as the SandboxManager monitor callback. It
// enqueues a monitor_event wakeup in the owning bot's mailbox and wakes it.
func (e *Engine) handleMonitorNotice(n model.MonitorNotice) {
	ctx := context.Background()
	bot, err := e.deps.Store.GetBot(ctx, n.BotID)
	if err != nil {
		return
	}
	pod, err := e.deps.Store.GetPod(ctx, bot.PodID)
	if err != nil {
		return
	}
	if e.isPodLocked(pod) {
		return
	}
	// While a bot is budget-paused, coalesce noisy non-terminal monitor stdout
	// batches so they never flood mailbox_events or retry in a loop.
	if _, bpaused := e.isBotBudgetPaused(ctx, bot.ID); bpaused && !n.Exited && !n.TimedOut && !n.RateStopped {
		if parked, perr := e.deps.Store.ListBudgetPausedMailbox(ctx, bot.ID); perr == nil {
			sender := "monitor:" + n.MonitorID
			for _, pev := range parked {
				if pev.EventType == model.EventMonitor && parseInboxPayload(pev.Payload).Sender == sender {
					return
				}
			}
		}
	}
	content := formatMonitorNotice(n)
	_, _, _ = e.deliver(ctx, pod, bot, deliverSpec{
		eventType:     model.EventMonitor,
		content:       content,
		sender:        "monitor:" + n.MonitorID,
		senderPodID:   pod.ID,
		senderPodSlug: pod.Slug,
		hopCount:      0,
		chainID:       newChainID(),
	})
}

// formatMonitorNotice renders the clear, concise event body for a monitor
// stdout batch or terminal notice.
func formatMonitorNotice(n model.MonitorNotice) string {
	title := fmt.Sprintf("Monitor %s (%s)", n.MonitorID, n.Description)
	switch {
	case n.RateStopped:
		return title + " produced excessive unfiltered output and was stopped automatically. Filter stdout (e.g. grep --line-buffered or print only on state changes) when starting a monitor.\n" + n.Output
	case n.TimedOut:
		return title + " timed out.\n" + n.Output
	case n.Exited:
		var b strings.Builder
		fmt.Fprintf(&b, "%s exited with code %d.", title, n.ExitCode)
		if n.Output != "" {
			b.WriteString("\n" + n.Output)
		}
		if n.StderrTail != "" && n.ExitCode != 0 {
			b.WriteString("\nStderr:\n" + n.StderrTail)
		}
		return b.String()
	default:
		return title + ":\n" + n.Output
	}
}

// deliver is the single, consistent inbound path: it formats the XML envelope,
// appends the user-role Message (so the transcript and prompt are byte-stable),
// broadcasts message_created, enqueues the mailbox event marked already
// appended, and wakes the bot. When spec.requestID is non-empty, admission is
// deduplicated on (bot_id, request_id) before appending any message, emitting
// any SSE event, or waking the bot.
func (e *Engine) deliver(ctx context.Context, pod model.Pod, bot model.Bot, spec deliverSpec) (model.Message, model.MailboxEvent, error) {
	if e.isPodLocked(pod) {
		return model.Message{}, model.MailboxEvent{}, model.ErrPodLocked
	}
	if bot.Archived {
		return model.Message{}, model.MailboxEvent{}, model.ErrBotArchived
	}
	reqID := strings.TrimSpace(spec.requestID)
	if reqID != "" {
		release, err := e.acquireRequestSlot(ctx, bot.ID, reqID)
		if err != nil {
			return model.Message{}, model.MailboxEvent{}, err
		}
		defer release()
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
		Origin:        spec.origin,
		CreatedAt:     now,
	}

	_, budgetPaused := e.isBotBudgetPaused(ctx, bot.ID)
	targetStatus := model.MailboxPending
	if budgetPaused && spec.eventType != model.EventUserMessage {
		targetStatus = model.MailboxPausedBudget
	}

	if reqID != "" {
		// Reserve (bot_id, request_id) in mailbox_events BEFORE AppendMessage so
		// duplicate deliveries never append a second message, publish SSE, or wake
		// the actor. MailboxAdmitting hides the row from ClaimNextMailbox /
		// DrainPendingMailbox until AppendMessage has committed.
		admitPayload, _ := json.Marshal(inboxPayload{
			Content:          content,
			Sender:           spec.sender,
			SenderBotID:      spec.senderBotID,
			SenderPodID:      spec.senderPodID,
			SenderPodSlug:    spec.senderPodSlug,
			SenderTaskID:     spec.task,
			Origin:           spec.origin,
			Authority:        spec.authority,
			Privileged:       spec.privileged,
			AlreadyAppended:  true,
			NonHumanResponse: spec.nonHumanResponse,
			OriginNonHuman:   spec.originNonHuman,
			OriginRequester:  spec.originRequester,
		})
		mb := model.MailboxEvent{
			BotID:       bot.ID,
			PodID:       pod.ID,
			SenderPodID: spec.senderPodID,
			RequestID:   reqID,
			EventType:   spec.eventType,
			Payload:     admitPayload,
			ChainID:     spec.chainID,
			HopCount:    spec.hopCount,
			Status:      model.MailboxAdmitting,
			CreatedAt:   now,
		}
		enqueued, err := e.deps.Store.EnqueueMailbox(ctx, mb)
		if err != nil {
			return model.Message{}, model.MailboxEvent{}, err
		}
		if enqueued.Deduplicated {
			if enqueued.Status != model.MailboxAdmitting {
				return model.Message{}, enqueued, nil
			}
			// acquireRequestSlot guarantees no concurrent deliver() is mid-flight
			// for (bot.ID, reqID). An 'admitting' row here means a previous attempt
			// either (a) succeeded AppendMessage and failed promotion to 'pending',
			// or (b) failed both AppendMessage and DeleteAdmittingMailboxEvent.
			if e.isAdmittingPromotable(enqueued.ID) {
				if targetStatus == model.MailboxPausedBudget {
					if err := e.deps.Store.UpdateMailboxStatus(ctx, enqueued.ID, model.MailboxPausedBudget); err != nil {
						return model.Message{}, model.MailboxEvent{}, e.noteIfDropped(pod, bot, err)
					}
					e.clearAdmittingPromotable(enqueued.ID)
					enqueued.Status = model.MailboxPausedBudget
					if e.resumeIfNotPaused(ctx, bot.ID) {
						enqueued.Status = model.MailboxPending
					}
					enqueued.Deduplicated = false
					return model.Message{}, enqueued, nil
				}
				if err := e.promoteAdmittingToPending(enqueued.ID); err != nil {
					return model.Message{}, model.MailboxEvent{}, e.noteIfDropped(pod, bot, err)
				}
				enqueued.Status = model.MailboxPending
				enqueued.Deduplicated = false
				e.wake(bot.ID)
				return model.Message{}, enqueued, nil
			}
			cleanupCtx, cancelCleanup := context.WithTimeout(context.Background(), model.StoreWriteTimeout)
			derr := e.deps.Store.DeleteAdmittingMailboxEvent(cleanupCtx, enqueued.ID)
			cancelCleanup()
			if derr != nil {
				return model.Message{}, model.MailboxEvent{}, derr
			}
			enqueued, err = e.deps.Store.EnqueueMailbox(ctx, mb)
			if err != nil {
				return model.Message{}, model.MailboxEvent{}, err
			}
			if enqueued.Deduplicated {
				return model.Message{}, enqueued, nil
			}
		}
		commitCtx, cancelCommit := context.WithTimeout(context.Background(), model.StoreWriteTimeout)
		saved, err := e.deps.Store.AppendMessage(commitCtx, msg)
		cancelCommit()
		if err != nil {
			// Delete the uncommitted 'admitting' reservation so retries can
			// re-admit cleanly; if delete itself fails, leave status='admitting'
			// so the next server start removes it.
			cleanupCtx, cancelCleanup := context.WithTimeout(context.Background(), model.StoreWriteTimeout)
			_ = e.deps.Store.DeleteAdmittingMailboxEvent(cleanupCtx, enqueued.ID)
			cancelCleanup()
			return model.Message{}, model.MailboxEvent{}, err
		}
		e.markAdmittingPromotable(enqueued.ID)
		e.publish(model.SSEEvent{Type: "message_created", PodID: pod.ID, BotID: bot.ID, Payload: saved})
		if targetStatus == model.MailboxPausedBudget {
			if err := e.deps.Store.UpdateMailboxStatus(ctx, enqueued.ID, model.MailboxPausedBudget); err != nil {
				return saved, model.MailboxEvent{}, e.noteIfDropped(pod, bot, err)
			}
			e.clearAdmittingPromotable(enqueued.ID)
			enqueued.Status = model.MailboxPausedBudget
			if e.resumeIfNotPaused(ctx, bot.ID) {
				enqueued.Status = model.MailboxPending
			}
			return saved, enqueued, nil
		}
		if err := e.promoteAdmittingToPending(enqueued.ID); err != nil {
			return saved, model.MailboxEvent{}, e.noteIfDropped(pod, bot, err)
		}
		enqueued.Status = model.MailboxPending
		e.wake(bot.ID)
		return saved, enqueued, nil
	}

	saved, err := e.deps.Store.AppendMessage(ctx, msg)
	if err != nil {
		return model.Message{}, model.MailboxEvent{}, err
	}
	e.publish(model.SSEEvent{Type: "message_created", PodID: pod.ID, BotID: bot.ID, Payload: saved})

	payload, _ := json.Marshal(inboxPayload{
		Content:          content,
		Sender:           spec.sender,
		SenderBotID:      spec.senderBotID,
		SenderPodID:      spec.senderPodID,
		SenderPodSlug:    spec.senderPodSlug,
		SenderTaskID:     spec.task,
		Origin:           spec.origin,
		Authority:        spec.authority,
		Privileged:       spec.privileged,
		AlreadyAppended:  true,
		MessageSeq:       saved.Seq,
		NonHumanResponse: spec.nonHumanResponse,
		OriginNonHuman:   spec.originNonHuman,
		OriginRequester:  spec.originRequester,
	})
	mb := model.MailboxEvent{
		BotID:       bot.ID,
		PodID:       pod.ID,
		SenderPodID: spec.senderPodID,
		EventType:   spec.eventType,
		Payload:     payload,
		ChainID:     spec.chainID,
		HopCount:    spec.hopCount,
		Status:      targetStatus,
		CreatedAt:   now,
	}
	enqueued, err := e.deps.Store.EnqueueMailbox(ctx, mb)
	if err != nil {
		return saved, model.MailboxEvent{}, e.noteIfDropped(pod, bot, err)
	}
	if targetStatus != model.MailboxPausedBudget {
		e.wake(bot.ID)
	} else if e.resumeIfNotPaused(ctx, bot.ID) {
		enqueued.Status = model.MailboxPending
	}
	return saved, enqueued, nil
}

// noteIfDropped returns err. If the bot was archived after an event's message was
// stored and before the event was queued, it also puts the note about that in the
// log: the archive itself did not count this event.
func (e *Engine) noteIfDropped(pod model.Pod, bot model.Bot, err error) error {
	if !errors.Is(err, model.ErrBotArchived) {
		return err
	}
	ctx, cancel := context.WithTimeout(context.Background(), model.StoreWriteTimeout)
	defer cancel()
	if saved, aerr := e.deps.Store.AppendMessage(ctx, model.ArchiveDropNote(bot.ID, pod.ID, pod.Slug, 1, time.Now().UTC())); aerr == nil {
		e.publish(model.SSEEvent{Type: "message_created", PodID: pod.ID, BotID: bot.ID, Payload: saved})
	}
	return err
}

// pauseHop enqueues a paused_hop_limit mailbox event without appending the
// message: it is only materialized (appended + broadcast) once an operator
// resumes the bot's hops.
func (e *Engine) pauseHop(ctx context.Context, targetPod model.Pod, targetBot model.Bot, spec deliverSpec, nextHop int) error {
	if targetBot.IsTask() && targetBot.TaskStatus == model.TaskStatusClosed {
		return fmt.Errorf("task %q is closed", targetBot.ID)
	}
	enqueued, err := e.deps.Store.EnqueueMailbox(ctx, e.newEvent(targetPod, targetBot, spec, nextHop, model.MailboxPausedHopLimit))
	if err != nil {
		return err
	}
	if !enqueued.Deduplicated {
		e.setState(ctx, targetPod.ID, targetBot.ID, model.BotStatePausedHops, "")
	}
	return nil
}

// newEvent returns a mailbox event whose message is not in the log yet.
func (e *Engine) newEvent(targetPod model.Pod, targetBot model.Bot, spec deliverSpec, nextHop int, status string) model.MailboxEvent {
	now := time.Now().UTC()
	content := spec.content
	if spec.eventType != model.EventTaskEvent {
		content = formatEnvelope(spec.eventType, targetPod.Slug, spec.sender, spec.senderPodSlug, spec.authority, spec.privileged, nextHop, e.maxHops(), spec.interviewID, spec.secretID, spec.task, now, spec.content)
	}
	payload, _ := json.Marshal(inboxPayload{
		Content:         content,
		Sender:          spec.sender,
		SenderBotID:     spec.senderBotID,
		SenderPodID:     spec.senderPodID,
		SenderPodSlug:   spec.senderPodSlug,
		SenderTaskID:    spec.task,
		Authority:       spec.authority,
		Privileged:      spec.privileged,
		AlreadyAppended: false,
	})
	return model.MailboxEvent{
		ID:          uuid.NewString(),
		BotID:       targetBot.ID,
		PodID:       targetPod.ID,
		SenderPodID: spec.senderPodID,
		RequestID:   strings.TrimSpace(spec.requestID),
		EventType:   spec.eventType,
		Payload:     payload,
		ChainID:     spec.chainID,
		HopCount:    nextHop,
		Status:      status,
		CreatedAt:   now,
	}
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
			if _, bpaused := e.isBotBudgetPaused(ctx, b.ID); bpaused {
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
			if _, bpaused := e.isBotBudgetPaused(ctx, t.ID); bpaused {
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
	return e.SendUserMessageFrom(ctx, botID, sender, content, "", "")
}

// CheckBotLLMReady verifies that botID resolves to a usable chat LLM target
// when an LLMResolver (such as *llm.Router) is configured. Returns nil when no
// LLMResolver is attached or the resolved target is usable; otherwise returns
// the resolver error (such as model.ErrNoLLMConfigured,
// model.ErrBotModelUnavailable, or a transient secrets/store error).
func (e *Engine) CheckBotLLMReady(ctx context.Context, botID string) error {
	resolver, ok := e.deps.LLM.(model.LLMResolver)
	if !ok || resolver == nil {
		return nil
	}
	bot, err := e.deps.Store.GetBot(ctx, botID)
	if err != nil {
		return err
	}
	pod, err := e.deps.Store.GetPod(ctx, bot.PodID)
	if err != nil {
		return err
	}
	if e.isPodLocked(pod) {
		return model.ErrPodLocked
	}
	_, err = resolver.ResolveBotModel(ctx, pod, bot, "chat")
	return err
}

// SendUserMessageFrom is SendUserMessage for a message typed somewhere other
// than Ratchet's own UI. A non-empty requestID makes it idempotent: repeating
// a request already admitted for the bot does nothing and returns a zero
// Message.
func (e *Engine) SendUserMessageFrom(ctx context.Context, botID, sender, content, origin, requestID string) (model.Message, error) {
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
	if pause, bpaused := e.isBotBudgetPaused(ctx, bot.ID); bpaused {
		// Opportunistically check if the period just rolled over or the budget
		// was raised before failing fast.
		_ = e.tryResumeBudgetPausedBot(ctx, *pause, false)
		if stillPause, still := e.isBotBudgetPaused(ctx, bot.ID); still {
			return model.Message{}, grantBudgetExceededErrorFromPause(stillPause)
		}
	}
	msg, _, err := e.deliver(ctx, pod, bot, deliverSpec{
		eventType: model.EventUserMessage,
		content:   content,
		sender:    sender,
		origin:    origin,
		requestID: requestID,
		hopCount:  0,
		chainID:   newChainID(),
	})
	return msg, err
}

// SubmitInterviewReply records the user's answers to a pending InterviewPrompt
// and delivers them back to the bot as an interview_response wakeup. If the
// user skipped (no real content) OR the originating interview prompt was asked
// during a non-human turn, the original hop count, chain ID, peer requester,
// and non-human taint are preserved so skipping/answering cannot launder a
// webhook/timer/bot turn into an ungated human-started turn or reset hops.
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

	prompt := e.findInterviewPrompt(ctx, bot.ID, req.InterviewID)
	hasContent := interviewReplyHasContent(req)
	nonHumanResp := !hasContent
	originNonHuman := prompt != nil && prompt.OriginNonHuman

	hopCount := 0
	chainID := newChainID()
	var originRequester *model.BashApprovalRequester
	if prompt != nil && (nonHumanResp || originNonHuman) {
		hopCount = prompt.OriginHop
		if strings.TrimSpace(prompt.OriginChainID) != "" {
			chainID = prompt.OriginChainID
		}
		originRequester = prompt.OriginRequester
	}

	content := formatInterviewReplyMarkdown(req)
	msg, _, err := e.deliver(ctx, pod, bot, deliverSpec{
		eventType:        model.EventInterviewResponse,
		content:          content,
		sender:           sender,
		interviewID:      req.InterviewID,
		hopCount:         hopCount,
		chainID:          chainID,
		nonHumanResponse: nonHumanResp,
		originNonHuman:   originNonHuman,
		originRequester:  originRequester,
	})
	return msg, err
}

func (e *Engine) findInterviewPrompt(ctx context.Context, botID, interviewID string) *model.InterviewPrompt {
	msgs, err := e.deps.Store.ListMessagesAfterSeq(ctx, botID, 0)
	if err != nil {
		return nil
	}
	var latest *model.InterviewPrompt
	wantID := strings.TrimSpace(interviewID)
	for i := len(msgs) - 1; i >= 0; i-- {
		if msgs[i].EventType != model.EventInterviewPrompt {
			continue
		}
		var p model.InterviewPrompt
		if err := json.Unmarshal([]byte(msgs[i].Content), &p); err != nil {
			continue
		}
		if latest == nil {
			cp := p
			latest = &cp
		}
		if wantID != "" && p.ID == wantID {
			cp := p
			return &cp
		}
	}
	return latest
}

func interviewReplyHasContent(req model.InterviewReplyRequest) bool {
	if req.Skipped {
		return false
	}
	for _, a := range req.Answers {
		if a.Skipped {
			continue
		}
		if len(a.Selected) > 0 || strings.TrimSpace(a.Other) != "" {
			return true
		}
	}
	return false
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

// DeliverWebhook renders the webhook prompt template, idempotently admits a
// webhook_event keyed by requestID (extracting a standard webhook delivery ID
// from headers when requestID is empty), and touches/wakes only on first
// admission.
func (e *Engine) DeliverWebhook(ctx context.Context, wh model.Webhook, headers map[string]string, rawBody, requestID string) (model.MailboxEvent, error) {
	bot, err := e.deps.Store.GetBot(ctx, wh.TargetBotID)
	if err != nil {
		return model.MailboxEvent{}, err
	}
	pod, err := e.deps.Store.GetPod(ctx, bot.PodID)
	if err != nil {
		return model.MailboxEvent{}, err
	}
	if pod.Encrypted {
		return model.MailboxEvent{}, fmt.Errorf("actor: encrypted pods do not allow incoming webhooks")
	}
	reqID := strings.TrimSpace(requestID)
	if reqID == "" {
		reqID = model.FormatWebhookRequestID(wh, model.ExtractWebhookDeliveryIDFromMap(headers))
	}
	_, mb, err := e.deliver(ctx, pod, bot, deliverSpec{
		eventType: model.EventWebhook,
		content:   renderWebhookPrompt(wh.PromptTemplate, rawBody),
		sender:    wh.Slug,
		requestID: reqID,
		hopCount:  0,
		chainID:   newChainID(),
	})
	if err != nil {
		return model.MailboxEvent{}, err
	}
	if !mb.Deduplicated {
		_ = e.deps.Store.TouchWebhookTriggered(ctx, wh.ID, time.Now())
	}
	return mb, nil
}

// TriggerWebhook renders the webhook prompt template, enqueues a webhook_event
// (idempotently when a standard delivery header is present), touches the
// webhook trigger time on first admission, wakes the target bot, and returns
// the mailbox event ID.
func (e *Engine) TriggerWebhook(ctx context.Context, wh model.Webhook, headers map[string]string, rawBody string) (string, error) {
	mb, err := e.DeliverWebhook(ctx, wh, headers, rawBody, "")
	if err != nil {
		return "", err
	}
	return mb.ID, nil
}

// setCancel sets how botID's turn is cancelled; nil when it has none. Call it with e.mu
// held.
func (e *Engine) setCancel(botID string, cancel context.CancelFunc) {
	e.cancelMu.Lock()
	defer e.cancelMu.Unlock()
	if cancel == nil {
		delete(e.cancels, botID)
	} else {
		e.cancels[botID] = cancel
	}
}

// StopBot cancels the in-flight turn for botID (aborting the upstream LLM
// stream / tool call) and transitions the bot back to sleeping.
func (e *Engine) StopBot(botID string) bool {
	e.cancelMu.Lock()
	cancel := e.cancels[botID]
	e.cancelMu.Unlock()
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

// ResetBotHistoryState stops any in-flight turn for every bot in botIDs, then
// clears the in-memory live-stream entries, task-metadata start markers, and
// compactor prompt-usage memory so a wiped transcript leaves no stale live
// state or token count behind. It is idempotent and safe for bot IDs that no
// longer exist in the store.
func (e *Engine) ResetBotHistoryState(botIDs []string) {
	// Abort the monitors first, so none wakes a bot again after its stop, and
	// once more after it, for one the stopped turn had just started.
	e.abortBotMonitors(botIDs)
	for _, id := range botIDs {
		e.StopBot(id)
	}
	e.abortBotMonitors(botIDs)
	e.mu.Lock()
	for _, id := range botIDs {
		delete(e.taskMetaStarted, id)
	}
	e.mu.Unlock()
	e.liveMu.Lock()
	for _, id := range botIDs {
		delete(e.live, id)
	}
	e.liveMu.Unlock()
	if f, ok := e.deps.Compactor.(interface{ ForgetPromptUsage(string) }); ok {
		for _, id := range botIDs {
			f.ForgetPromptUsage(id)
		}
	}
}

// abortBotMonitors aborts the active background monitors of every bot in botIDs.
func (e *Engine) abortBotMonitors(botIDs []string) {
	if aborter, ok := e.deps.Sandbox.(podMonitorAborter); ok {
		for _, id := range botIDs {
			if bot, err := e.deps.Store.GetBot(context.Background(), id); err == nil {
				if pod, perr := e.deps.Store.GetPod(context.Background(), bot.PodID); perr == nil {
					aborter.AbortPodMonitors(pod, id)
				}
			}
		}
	}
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
	if pause, bpaused := e.isBotBudgetPaused(ctx, bot.ID); bpaused {
		return nil, grantBudgetExceededErrorFromPause(pause)
	}
	if e.deps.Compactor == nil {
		return nil, fmt.Errorf("compactor unavailable")
	}

	// A task compacts with its parent's live configuration (context window and
	// model) and its own frozen-snapshot + current-task static prefix.
	bot = e.effectiveBot(ctx, bot)

	e.mu.Lock()
	if e.isHeldLocked(botID) {
		e.mu.Unlock()
		return nil, model.ErrBotEnding
	}
	if e.running[botID] {
		e.mu.Unlock()
		return nil, fmt.Errorf("bot is currently busy; wait for it to finish or click Stop first")
	}
	compactCtx, cancel := context.WithCancel(ctx)
	e.running[botID] = true
	e.setCancel(botID, cancel)
	e.mu.Unlock()

	prevWaiting := bot.State == model.BotStateWaitingInput
	e.setState(context.Background(), pod.ID, bot.ID, model.BotStateCompacting, "")
	defer func() {
		cancel()
		bg := context.Background()
		e.mu.Lock()
		e.setCancel(botID, nil)
		seq := e.clearRunningLocked(botID)
		e.mu.Unlock()

		// If mailbox work arrived while compacting, wake the actor loop;
		// otherwise restore waiting_input, paused_hops, or sleeping.
		if pending, perr := e.deps.Store.ListBotsWithPendingMailbox(bg); perr == nil && containsString(pending, botID) {
			e.wake(botID)
			return
		}
		nextState := model.BotStateSleeping
		activity := ""
		if _, bpaused := e.isBotBudgetPaused(bg, botID); bpaused {
			nextState = model.BotStatePausedBudget
			activity = "Paused: model budget reached"
		} else if paused, perr := e.deps.Store.ListPausedMailbox(bg, botID); perr == nil && len(paused) > 0 {
			nextState = model.BotStatePausedHops
		} else if prevWaiting {
			nextState = model.BotStateWaitingInput
			activity = "Awaiting user answer"
		}
		e.setStateAt(bg, seq, pod.ID, botID, nextState, activity)
	}()

	prefix, err := e.buildSystemPrefix(compactCtx, pod, bot)
	if err != nil {
		e.recordLog("error", "compaction", pod, bot, "Failed to prepare compaction prompt", err.Error())
		return nil, err
	}
	target, rerr := e.resolveBotModel(compactCtx, pod, bot, "chat")
	if rerr != nil {
		if errors.Is(rerr, model.ErrGrantBudgetExceeded) {
			// Log at info with empty Pod/Bot/Details so AdminOnly log_entry
			// broadcasts never toast admins or leak grantee Pod/Bot names.
			e.recordLog("info", "compaction", model.Pod{}, model.Bot{}, "Manual context compaction skipped: shared model budget exhausted", "")
			return nil, rerr
		}
		e.recordLog("error", "compaction", pod, bot, "Manual context compaction failed", rerr.Error())
		return nil, rerr
	}
	bot = e.applyResolvedTargetContext(bot, target)
	bot.Model = target.ModelID
	cp, err := e.deps.Compactor.CompactNow(compactCtx, pod, bot, prefix)
	if err != nil {
		if compactCtx.Err() != nil {
			return nil, fmt.Errorf("compaction canceled")
		}
		if errors.Is(err, model.ErrGrantBudgetExceeded) {
			// Log at info with empty Pod/Bot/Details so AdminOnly log_entry
			// broadcasts never toast admins or leak grantee Pod/Bot names.
			e.recordLog("info", "compaction", model.Pod{}, model.Bot{}, "Manual context compaction skipped: shared model budget exhausted", "")
			return nil, err
		}
		e.recordLog("error", "compaction", pod, bot, "Manual context compaction failed", err.Error())
		return nil, err
	}
	if cp != nil {
		_ = e.deps.Store.SetBotActiveCheckpoint(context.Background(), botID, cp.ID)
		e.publish(model.SSEEvent{Type: "checkpoint_created", PodID: pod.ID, BotID: bot.ID, Payload: *cp})
		e.measureContextUsage(context.Background(), pod, bot, prefix, cp)
	}
	return cp, nil
}

// wake spawns a turn goroutine for botID if none is already running. The
// running flag and the actor's final mailbox re-check share the engine mutex so
// an event enqueued immediately before wake() is never stranded.
func (e *Engine) wake(botID string) {
	e.mu.Lock()
	if e.baseCtx != nil && e.baseCtx.Err() != nil {
		e.mu.Unlock()
		return
	}
	// Events for a held bot stay queued; the end of the hold looks at them.
	if e.running[botID] || e.isHeldLocked(botID) {
		e.mu.Unlock()
		return
	}
	if !e.wg.TryAdd() {
		e.mu.Unlock()
		return
	}
	e.running[botID] = true
	e.mu.Unlock()

	go e.runActorLoop(botID)
}

// BootSeq is the seq to report with a bot's durable (SQLite) state when the
// actor has no live entry for it, i.e. it has not changed state since this
// daemon started. It beats any seq a browser kept from the previous process,
// so the durable state (for instance a thinking or compacting bot that
// healBotTransientState reset to sleeping at boot) replaces the frozen one,
// and it loses to every live seq of this process, so it never overrides a
// newer bot_state.
func (e *Engine) BootSeq() uint64 {
	return e.bootSeq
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
	if entry.contextUsage != nil {
		cu := *entry.contextUsage
		st.ContextUsage = &cu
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

// stateSeq is a place in the order in which states of bots replace each other.
type stateSeq uint64

// stateOrder makes the writes of one bot's state wait for each other.
type stateOrder struct {
	mu   sync.Mutex
	last stateSeq // of the state written last

	pauseMu sync.Mutex // see showBudgetPause; taken before mu
}

func (e *Engine) stateOrder(botID string) *stateOrder {
	v, _ := e.stateOrders.LoadOrStore(botID, &stateOrder{})
	return v.(*stateOrder)
}

func (e *Engine) nextStateSeq() stateSeq {
	return stateSeq(e.stateSeqs.Add(1))
}

func (e *Engine) setState(ctx context.Context, podID, botID, state, activity string) {
	e.setStateAt(ctx, e.nextStateSeq(), podID, botID, state, activity)
}

// forgetBotState drops what is remembered of the state of a bot that is deleted.
func (e *Engine) forgetBotState(botID string) {
	e.stateOrders.Delete(botID)
	e.liveMu.Lock()
	delete(e.live, botID)
	e.liveMu.Unlock()
}

// setStateAt writes a bot's state, unless one of a later place has been written. The writes
// for one bot wait for each other, so that the latest is also the last in the store. Do not
// hold e.mu: a write can wait for another process.
func (e *Engine) setStateAt(ctx context.Context, at stateSeq, podID, botID, state, activity string) {
	order := e.stateOrder(botID)
	order.mu.Lock()
	if at < order.last {
		order.mu.Unlock()
		return
	}
	order.last = at
	if err := e.deps.Store.UpdateBotState(ctx, botID, state); errors.Is(err, model.ErrNotFound) {
		order.mu.Unlock()
		e.forgetBotState(botID)
		return
	}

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
	order.mu.Unlock()

	e.publish(model.SSEEvent{
		Type:    "bot_state",
		PodID:   podID,
		BotID:   botID,
		Payload: botStatePayload{State: state, Activity: activity, CurrentActivity: activity, Seq: seq},
	})
}

// measureContextUsage asks the compactor how full the bot's prompt is (the
// system prefix, the tool schemas and reply reserve, the given active
// checkpoint and every message after it: the same inputs ShouldCompact weighs)
// and records and publishes the result.
func (e *Engine) measureContextUsage(ctx context.Context, pod model.Pod, bot model.Bot, systemPrefix string, checkpoint *model.Checkpoint) {
	if e.deps.Compactor == nil {
		return
	}
	afterSeq := int64(0)
	if checkpoint != nil {
		afterSeq = checkpoint.CoveredThroughSeq
	}
	recent, err := e.deps.Store.ListMessagesAfterSeq(ctx, bot.ID, afterSeq)
	if err != nil {
		return
	}
	promptRecent := e.preparePromptMessages(ctx, pod, bot, checkpoint, recent)
	ctxBot, target := e.botWithResolvedContext(ctx, pod, bot)
	e.recordContextUsage(pod, bot.ID, e.deps.Compactor.ContextUsage(ctxBot, checkpoint, promptRecent, systemPrefix, e.promptOverheadFor(pod, ctxBot, target)))
}

// recordContextUsage keeps u as the bot's live context usage and publishes a
// context_usage event. Its seq comes from the live counter so a browser keeps
// the newest of an SSE event and a thread snapshot fetched around it. A bot
// with no live entry yet (none has a turn without a state change first) is
// only published, so its snapshot keeps reporting the boot seq.
func (e *Engine) recordContextUsage(pod model.Pod, botID string, u model.ContextUsage) {
	if e.isPodLocked(pod) {
		return
	}
	e.liveMu.Lock()
	e.liveSeq++
	u.Seq = e.liveSeq
	if entry, ok := e.live[botID]; ok {
		cu := u
		entry.contextUsage = &cu
	}
	e.liveMu.Unlock()
	e.publish(model.SSEEvent{Type: "context_usage", PodID: pod.ID, BotID: botID, Payload: u})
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
	saved, err := e.deps.Store.AppendMessage(ctx, errorNotice(pod, bot, chainID, hop, text))
	if err == nil {
		e.publish(model.SSEEvent{Type: "message_created", PodID: pod.ID, BotID: bot.ID, Payload: saved})
	}
}

func errorNotice(pod model.Pod, bot model.Bot, chainID string, hop int, text string) model.Message {
	return model.Message{
		BotID:     bot.ID,
		PodID:     pod.ID,
		Role:      "system",
		EventType: model.EventErrorNotice,
		Sender:    "ratchet",
		ChainID:   chainID,
		HopCount:  hop,
		Content:   text,
		CreatedAt: time.Now().UTC(),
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
	eventType        string
	content          string
	sender           string
	senderBotID      string
	senderPodID      string
	senderPodSlug    string
	requestID        string
	origin           string
	authority        string
	privileged       bool
	hopCount         int
	chainID          string
	interviewID      string
	secretID         string
	task             string
	nonHumanResponse bool
	originNonHuman   bool
	originRequester  *model.BashApprovalRequester
}

// inboxPayload is the JSON body of a mailbox event's Payload.
type inboxPayload struct {
	Content            string                        `json:"content"`
	Sender             string                        `json:"sender,omitempty"`
	SenderBotID        string                        `json:"sender_bot_id,omitempty"`
	SenderPodID        string                        `json:"sender_pod_id,omitempty"`
	SenderPodSlug      string                        `json:"sender_pod_slug,omitempty"`
	SenderTaskID       string                        `json:"sender_task_id,omitempty"`
	Origin             string                        `json:"origin,omitempty"`
	Authority          string                        `json:"authority,omitempty"`
	Privileged         bool                          `json:"privileged,omitempty"`
	AlreadyAppended    bool                          `json:"already_appended,omitempty"`
	MessageSeq         int64                         `json:"message_seq,omitempty"`
	ApprovalID         string                        `json:"approval_id,omitempty"`
	ApprovalDecision   string                        `json:"approval_decision,omitempty"`
	ApprovalWakeSource *model.BashApprovalWakeSource `json:"approval_wake_source,omitempty"`
	ApprovalRequester  *model.BashApprovalRequester  `json:"approval_requester,omitempty"`
	NonHumanResponse   bool                          `json:"non_human_response,omitempty"`
	OriginNonHuman     bool                          `json:"origin_non_human,omitempty"`
	OriginRequester    *model.BashApprovalRequester  `json:"origin_requester,omitempty"`
}
