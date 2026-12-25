package actor

import (
	"context"
	"errors"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/EnigmaCurry/ratchet/internal/model"
)

func (e *testEnv) loopRunning(botID string) bool {
	e.engine.mu.Lock()
	defer e.engine.mu.Unlock()
	return e.engine.running[botID]
}

func (e *testEnv) monitorNotice(botID string) {
	e.sandbox.mu.Lock()
	cb := e.sandbox.monitorCB
	e.sandbox.mu.Unlock()
	cb(model.MonitorNotice{MonitorID: "m1", BotID: botID, Output: "x\n"})
}

func (e *testEnv) addMonitor(t *testing.T, pod model.Pod, botID string) {
	t.Helper()
	if _, err := e.sandbox.StartMonitor(context.Background(), model.MonitorRequest{Pod: pod, BotID: botID, Command: "x", Description: "d", Persistent: true}); err != nil {
		t.Fatalf("StartMonitor: %v", err)
	}
}

func (e *testEnv) monitorCount(pod model.Pod, botID string) int {
	list, _ := e.sandbox.ListMonitors(context.Background(), pod, botID)
	return len(list)
}

func (e *testEnv) pendingEvents(botID string) int {
	e.store.mu.Lock()
	defer e.store.mu.Unlock()
	n := 0
	for _, ev := range e.store.mailbox[botID] {
		if ev.Status == model.MailboxPending {
			n++
		}
	}
	return n
}

// blockingTurn makes every LLM call block until its turn is cancelled, and
// reports each call on the returned channel.
func (e *testEnv) blockingTurn() chan struct{} {
	e.llm.blocking = true
	e.llm.started = make(chan struct{}, 8)
	return e.llm.started
}

// pauseFirstClaim stops the first loop that claims an event right after the
// claim, before its turn registers: claimed is closed then, and the loop goes on
// once the test closes proceed.
func (e *testEnv) pauseFirstClaim() (claimed, proceed chan struct{}) {
	claimed, proceed = make(chan struct{}), make(chan struct{})
	var once sync.Once
	e.store.mu.Lock()
	defer e.store.mu.Unlock()
	e.store.onClaim = func() {
		once.Do(func() {
			close(claimed)
			<-proceed
		})
	}
	return claimed, proceed
}

// A turn whose event is claimed but which has registered no cancel function yet
// is invisible to StopBot. It must not start once the bot is being ended.
func TestEndBotStopsTurnNotYetRegistered(t *testing.T) {
	env, ctx := newTestEnv(t)
	pod := env.addPod("pod-1", "pod1")
	bot := env.addBot("bot-1", pod.ID, "one")

	claimed, proceed := env.pauseFirstClaim()

	env.monitorNotice(bot.ID)
	<-claimed
	release := env.engine.EndBot(bot.ID)
	close(proceed)
	waitFor(t, func() bool { return !env.loopRunning(bot.ID) }, "the loop to end")
	if n := env.llm.requestCount(); n != 0 {
		t.Fatalf("%d LLM calls for a bot being deleted, want 0", n)
	}
	if n := env.sandbox.beginTurnCount(pod.ID); n != 0 {
		t.Fatalf("%d turns began, want 0", n)
	}
	if n := env.pendingEvents(bot.ID); n != 1 {
		t.Fatalf("%d events queued, want the claimed one back", n)
	}
	_ = env.store.DeleteBot(ctx, bot.ID)
	release()
}

// The same with the hold already released (the delete was quick) when the turn
// comes to register: it is still held, because its loop was running.
func TestReleasedHoldOutlastsRunningLoop(t *testing.T) {
	env, _ := newTestEnv(t)
	pod := env.addPod("pod-1", "pod1")
	bot := env.addBot("bot-1", pod.ID, "one")

	claimed, proceed := env.pauseFirstClaim()

	env.monitorNotice(bot.ID)
	<-claimed
	env.engine.EndBot(bot.ID)()
	if !env.engine.isHeld(bot.ID) {
		t.Fatal("the hold ended while the bot's loop was running")
	}
	bot.Archived = true
	if _, err := env.store.UpdateBot(context.Background(), bot); err != nil {
		t.Fatal(err)
	}
	close(proceed)
	waitFor(t, func() bool { return !env.loopRunning(bot.ID) }, "the loop to end")
	if n := env.llm.requestCount(); n != 0 {
		t.Fatalf("%d LLM calls, want 0", n)
	}
	if env.engine.isHeld(bot.ID) {
		t.Fatal("the hold outlived the loop")
	}
}

// An event that arrives while the bot is busy must not start a turn after the
// busy one is cancelled.
func TestEndBotLeavesQueuedEvents(t *testing.T) {
	env, ctx := newTestEnv(t)
	pod := env.addPod("pod-1", "pod1")
	bot := env.addBot("bot-1", pod.ID, "one")
	started := env.blockingTurn()

	env.monitorNotice(bot.ID)
	<-started
	env.monitorNotice(bot.ID)
	release := env.engine.EndBot(bot.ID)
	waitFor(t, func() bool { return !env.loopRunning(bot.ID) }, "the loop to end")
	env.monitorNotice(bot.ID) // between the end and the delete
	if env.loopRunning(bot.ID) {
		t.Fatal("a notice woke a held bot")
	}
	if n := env.llm.requestCount(); n != 1 {
		t.Fatalf("%d LLM calls, want only the first turn's", n)
	}
	if _, err := env.engine.CompactBot(ctx, bot.ID); err == nil {
		t.Fatal("a held bot was compacted")
	}

	// The delete failed: the bot goes on with what was queued.
	release()
	select {
	case <-started:
	case <-time.After(5 * time.Second):
		t.Fatal("queued events were stranded after the release")
	}
	env.engine.StopBot(bot.ID)
}

// Deleting a bot ends the turns and the monitors of its open tasks as well.
func TestEndBotEndsChildTasks(t *testing.T) {
	env, _ := newTestEnv(t)
	pod := env.addPod("pod-1", "pod1")
	bot := env.addBot("bot-1", pod.ID, "one")
	other := env.addBot("bot-2", pod.ID, "two")
	task := env.addTask("task-1", bot.ID, "x")
	started := env.blockingTurn()
	for _, id := range []string{bot.ID, task.ID, other.ID} {
		env.addMonitor(t, pod, id)
	}
	env.monitorNotice(task.ID)
	<-started
	env.monitorNotice(task.ID)

	release := env.engine.EndBot(bot.ID)
	defer release()
	waitFor(t, func() bool { return !env.loopRunning(task.ID) }, "the task's loop to end")
	if n := env.llm.requestCount(); n != 1 {
		t.Fatalf("%d LLM calls, want 1", n)
	}
	if a, b := env.monitorCount(pod, bot.ID), env.monitorCount(pod, task.ID); a != 0 || b != 0 {
		t.Fatalf("monitors left: bot %d, task %d", a, b)
	}
	if env.monitorCount(pod, other.ID) != 1 {
		t.Fatal("another bot's monitor was aborted")
	}
}

// A monitor still starting while the bot's monitors are aborted ends too.
func TestEndBotEndsMonitorBeingStarted(t *testing.T) {
	env, _ := newTestEnv(t)
	pod := env.addPod("pod-1", "pod1")
	bot := env.addBot("bot-1", pod.ID, "one")
	env.llm.byModel[bot.Model] = []model.ChatResponse{
		{ToolCalls: []model.ToolCall{toolCall("monitor", `{"command":"x","description":"d","persistent":true}`)}},
	}
	env.sandbox.mu.Lock()
	env.sandbox.onStart = func() { env.engine.EndBot(bot.ID) } // never released
	env.sandbox.mu.Unlock()

	env.monitorNotice(bot.ID)
	waitFor(t, func() bool { return env.sandbox.endTurnCount(pod.ID) == 1 }, "the turn to end")
	if n := env.monitorCount(pod, bot.ID); n != 0 {
		t.Fatalf("%d monitors left, want 0", n)
	}
	if n := env.llm.requestCount(); n != 1 {
		t.Fatalf("%d LLM calls, want 1", n)
	}
}

// Nothing wakes an archived bot: no new event is taken, and the engine leaves the
// ones queued before, also that of the cut turn, to the store, which drops them when
// it archives the bot (this fake one does not). Once unarchived the bot works again.
func TestArchivedBotDoesNotWake(t *testing.T) {
	env, ctx := newTestEnv(t)
	pod := env.addPod("pod-1", "pod1")
	bot := env.addBot("bot-1", pod.ID, "one")
	started := env.blockingTurn()

	env.monitorNotice(bot.ID)
	<-started
	env.monitorNotice(bot.ID) // queued before the archive
	release := env.engine.EndBot(bot.ID)
	bot.Archived = true
	if _, err := env.store.UpdateBot(ctx, bot); err != nil {
		t.Fatal(err)
	}
	release()
	waitFor(t, func() bool { return !env.loopRunning(bot.ID) && !env.engine.isHeld(bot.ID) }, "the loop to end")

	before, _ := env.store.ListMessages(ctx, bot.ID, 0, 0)
	env.monitorNotice(bot.ID)
	if after, _ := env.store.ListMessages(ctx, bot.ID, 0, 0); len(after) != len(before) {
		t.Fatal("a notice was delivered to an archived bot")
	}
	env.engine.wake(bot.ID)
	waitFor(t, func() bool { return !env.loopRunning(bot.ID) }, "the woken loop to end")
	if n := env.llm.requestCount(); n != 1 {
		t.Fatalf("%d LLM calls, want only the first turn's", n)
	}
	if n := env.pendingEvents(bot.ID); n != 2 {
		t.Fatalf("%d events queued, want 2", n)
	}

	bot.Archived = false
	if _, err := env.store.UpdateBot(ctx, bot); err != nil {
		t.Fatal(err)
	}
	if _, err := env.engine.SendUserMessage(ctx, bot.ID, "ryan", "hi"); err != nil {
		t.Fatal(err)
	}
	select {
	case <-started:
	case <-time.After(5 * time.Second):
		t.Fatal("the unarchived bot did not wake")
	}
	env.engine.StopBot(bot.ID)
}

// Closing a task ends its monitors, and an event queued while it was busy
// starts no turn on the closed task.
func TestCloseTaskEndsMonitors(t *testing.T) {
	env, ctx := newTestEnv(t)
	pod := env.addPod("pod-1", "pod1")
	parent := env.addBot("bot-1", pod.ID, "one")
	task := env.addTask("task-1", parent.ID, "x")
	started := env.blockingTurn()
	env.addMonitor(t, pod, task.ID)
	env.addMonitor(t, pod, parent.ID)

	env.monitorNotice(task.ID)
	<-started
	env.monitorNotice(task.ID)
	if _, err := env.engine.CloseTaskWithOptions(ctx, task.ID, model.TaskCloseOptions{}); err != nil {
		t.Fatal(err)
	}
	waitFor(t, func() bool { return !env.loopRunning(task.ID) && !env.engine.isHeld(task.ID) }, "the task's loop to end")
	if n := env.llm.requestCount(); n != 1 {
		t.Fatalf("%d LLM calls, want 1", n)
	}
	if n := env.monitorCount(pod, task.ID); n != 0 {
		t.Fatalf("%d monitors of the closed task left, want 0", n)
	}
	if env.monitorCount(pod, parent.ID) != 1 {
		t.Fatal("the parent's monitor was aborted")
	}
}

// A task that completes itself ends its monitors as well.
func TestCompleteTaskEndsMonitors(t *testing.T) {
	env, ctx := newTestEnv(t)
	pod := env.addPod("pod-1", "pod1")
	parent := env.addBot("bot-1", pod.ID, "one")
	task := env.addBotTask("task-1", parent.ID, "x")
	env.addMonitor(t, pod, task.ID)
	tc := &toolCtx{engine: env.engine, ctx: ctx, pod: pod, bot: task, chainID: "c"}
	out, err := env.engine.dispatchTool(tc, "complete_task", map[string]any{"summary": "done"})
	if err != nil || !strings.Contains(out, "Task completed") {
		t.Fatalf("complete_task = %q, %v", out, err)
	}
	if n := env.monitorCount(pod, task.ID); n != 0 {
		t.Fatalf("%d monitors of the completed task left, want 0", n)
	}
}

// The delete or archive failed and released the hold while the bot's loop was
// still running: what was queued wakes the bot once that loop has ended.
func TestReleaseBeforeLoopEndsStrandsNothing(t *testing.T) {
	env, _ := newTestEnv(t)
	pod := env.addPod("pod-1", "pod1")
	bot := env.addBot("bot-1", pod.ID, "one")
	started := env.blockingTurn()
	claimed, proceed := env.pauseFirstClaim()

	env.monitorNotice(bot.ID)
	<-claimed
	env.engine.EndBot(bot.ID)()
	close(proceed)
	select {
	case <-started:
	case <-time.After(5 * time.Second):
		t.Fatal("the queued event was stranded after the loop ended")
	}
	env.engine.StopBot(bot.ID)
}

// resolveHookLLM runs onResolve when a request's model is looked up, right
// before the request is sent.
type resolveHookLLM struct {
	*fakeLLM
	onResolve func()
}

func (l *resolveHookLLM) ResolveBotModel(_ context.Context, _ model.Pod, bot model.Bot, _ string) (*model.LLMTarget, error) {
	l.onResolve()
	return &model.LLMTarget{ModelID: bot.Model, ContextWindow: 32768, SupportsTools: true}, nil
}

// A bot ended after its turn registered, while the request is being prepared:
// nothing is sent to the model.
func TestEndBotWhileRequestIsPrepared(t *testing.T) {
	env, _ := newTestEnv(t)
	pod := env.addPod("pod-1", "pod1")
	bot := env.addBot("bot-1", pod.ID, "one")
	resolving := &resolveHookLLM{fakeLLM: env.llm, onResolve: func() { env.engine.EndBot(bot.ID) }} // never released
	env.engine.deps.LLM = resolving

	env.monitorNotice(bot.ID)
	waitFor(t, func() bool { return !env.loopRunning(bot.ID) }, "the loop to end")
	if n := env.sandbox.endTurnCount(pod.ID); n != 1 {
		t.Fatalf("%d turns ended, want 1", n)
	}
	if n := env.llm.requestCount(); n != 0 {
		t.Fatalf("%d LLM calls, want 0", n)
	}
}

// The compaction after a turn, which Stop leaves alone, ends with the bot.
func TestEndBotCancelsCompaction(t *testing.T) {
	env, _ := newTestEnv(t)
	pod := env.addPod("pod-1", "pod1")
	bot := env.addBot("bot-1", pod.ID, "one")
	compacting := make(chan struct{}, 1)
	env.compactor.onCompact = func(ctx context.Context) {
		compacting <- struct{}{}
		<-ctx.Done()
	}
	env.llm.onCall = func(int, model.ChatRequest) { // compact after the turn, not before it
		env.compactor.mu.Lock()
		env.compactor.shouldCompact = true
		env.compactor.mu.Unlock()
	}

	env.monitorNotice(bot.ID)
	select {
	case <-compacting:
	case <-time.After(5 * time.Second):
		t.Fatal("no compaction")
	}
	defer env.engine.EndBot(bot.ID)()
	waitFor(t, func() bool { return !env.loopRunning(bot.ID) }, "the compaction to end")
}

// A command the user approved does not run once the bot is being ended.
func TestEndBotKeepsApprovedCommandFromRunning(t *testing.T) {
	h := newSQLiteActorHarness(t, filepath.Join(t.TempDir(), "end.db"))
	ctx := context.Background()
	pod, err := h.st.CreatePod(ctx, model.Pod{ID: "p", OwnerUserID: "u1", Slug: "p",
		BashApprovalPolicy: &model.PodBashApprovalPolicy{Mode: model.BashApprovalModeAll}})
	if err != nil {
		t.Fatal(err)
	}
	bot, err := h.st.CreateBot(ctx, model.Bot{ID: "b", PodID: pod.ID, Name: "ops", Model: "m"})
	if err != nil {
		t.Fatal(err)
	}
	h.llm.byModel["m"] = []model.ChatResponse{
		{ToolCalls: []model.ToolCall{toolCallJSON("c1", "bash", map[string]any{"command": "echo x"})}},
	}
	if _, err := h.engine.SendUserMessage(ctx, bot.ID, "ryan", "go"); err != nil {
		t.Fatal(err)
	}
	loopEnded := func() bool {
		h.engine.mu.Lock()
		defer h.engine.mu.Unlock()
		return !h.engine.running[bot.ID]
	}
	var pending []model.BashApproval
	waitFor(t, func() bool {
		pending, _ = h.st.ListPendingBashApprovalsByBot(ctx, bot.ID)
		return len(pending) == 1 && loopEnded()
	}, "the command to wait for approval")

	turns := h.sandbox.endTurnCount(pod.ID)
	h.sandbox.mu.Lock()
	h.sandbox.onBeginTurn = func() { h.engine.EndBot(bot.ID) } // never released
	h.sandbox.mu.Unlock()
	if _, err := h.engine.ResolveBashApproval(ctx, bot.ID, pending[0].ID, "ryan", model.BashApprovalActionRequest{Decision: "approve"}, true); err != nil {
		t.Fatal(err)
	}
	waitFor(t, func() bool { return h.sandbox.endTurnCount(pod.ID) > turns && loopEnded() }, "the turn to end")
	h.sandbox.mu.Lock()
	defer h.sandbox.mu.Unlock()
	if n := len(h.sandbox.bashCalls); n != 0 {
		t.Fatalf("%d commands ran for a bot being ended, want 0", n)
	}
}

// Nor does an approved pod_services call, which acts on the Pod's services.
func TestEndBotKeepsApprovedServicesCallFromRunning(t *testing.T) {
	h := newSQLiteActorHarness(t, "")
	sb := &approvalPodSvcSandbox{fakeSandbox: h.sandbox,
		servicesTOML: "[[service]]\nname = \"demo\"\ncommand = \"sleep 30\"\nautostart = true\n"}
	h.engine.deps.Sandbox = sb
	ctx := context.Background()
	pod, err := h.st.CreatePod(ctx, model.Pod{ID: "p", OwnerUserID: "u1", Slug: "p",
		BashApprovalPolicy: &model.PodBashApprovalPolicy{Mode: model.BashApprovalModeAll}})
	if err != nil {
		t.Fatal(err)
	}
	bot, err := h.st.CreateBot(ctx, model.Bot{ID: "b", PodID: pod.ID, Name: "ops", Model: "m"})
	if err != nil {
		t.Fatal(err)
	}
	h.llm.byModel["m"] = []model.ChatResponse{
		{ToolCalls: []model.ToolCall{toolCallJSON("c1", "pod_services", map[string]any{"action": "reload"})}},
	}
	if _, err := h.engine.SendUserMessage(ctx, bot.ID, "ryan", "go"); err != nil {
		t.Fatal(err)
	}
	apr := h.waitPending(t, bot.ID)
	loopEnded := func() bool {
		h.engine.mu.Lock()
		defer h.engine.mu.Unlock()
		return !h.engine.running[bot.ID]
	}
	waitFor(t, loopEnded, "the call to wait for approval")
	turns := h.sandbox.endTurnCount(pod.ID)
	h.sandbox.mu.Lock()
	h.sandbox.onBeginTurn = func() { h.engine.EndBot(bot.ID) } // never released
	h.sandbox.mu.Unlock()
	if _, err := h.engine.ResolveBashApproval(ctx, bot.ID, apr.ID, "ryan", model.BashApprovalActionRequest{Decision: "approve", CommandSHA256: apr.CommandSHA256}, true); err != nil {
		t.Fatal(err)
	}
	waitFor(t, func() bool { return h.sandbox.endTurnCount(pod.ID) > turns && loopEnded() }, "the turn to end")
	sb.mu.Lock()
	defer sb.mu.Unlock()
	if sb.reloads != 0 {
		t.Fatalf("%d reloads for a bot being ended, want 0", sb.reloads)
	}
}

// Neither recovery nor the inference of a task's title starts for a held bot.
func TestHeldBotIsNotRecoveredOrTitled(t *testing.T) {
	env, _ := newTestEnv(t)
	pod := env.addPod("pod-1", "pod1")
	bot := env.addBot("bot-1", pod.ID, "one")
	task := env.addTask("task-1", bot.ID, "")
	release := env.engine.EndBot(bot.ID)
	for _, id := range []string{bot.ID, task.ID} {
		if env.engine.tryClaimBot(id) {
			t.Fatalf("recovery claimed %s, which is held", id)
		}
	}
	env.engine.spawnTaskMetadataInference(pod, task, "do stuff")
	// Claimed only for an inference that is started.
	if !env.engine.claimTaskMetadataInference(task.ID) {
		t.Fatal("an inference was started for a held task")
	}
	release()
	if !env.engine.tryClaimBot(bot.ID) {
		t.Fatal("a released bot cannot be claimed")
	}
	env.engine.mu.Lock()
	env.engine.clearRunningLocked(bot.ID)
	env.engine.mu.Unlock()
}

// No task is left working under a parent that is being archived or deleted,
// however the two interleave. The parent is ended after the first check of
// CreateTask and before the task is stored, so EndBot does not list the task.
func TestCreateTaskWhileParentEnds(t *testing.T) {
	archive := func(env *testEnv, bot model.Bot) {
		bot.Archived = true
		_, _ = env.store.UpdateBot(context.Background(), bot)
	}
	for _, tc := range []struct {
		name string
		end  func(env *testEnv, bot model.Bot)
		want error // nil: any error
	}{
		{"held", func(env *testEnv, bot model.Bot) { env.engine.EndBot(bot.ID) }, model.ErrBotEnding},
		{"archived", func(env *testEnv, bot model.Bot) {
			defer env.engine.EndBot(bot.ID)()
			archive(env, bot)
		}, model.ErrBotArchived},
		{"deleted", func(env *testEnv, bot model.Bot) {
			defer env.engine.EndBot(bot.ID)()
			_ = env.store.DeleteBot(context.Background(), bot.ID)
		}, nil},
	} {
		for _, when := range []string{"before", "during"} {
			t.Run(tc.name+" "+when, func(t *testing.T) {
				env, ctx := newTestEnv(t)
				pod := env.addPod("pod-1", "pod1")
				bot := env.addBot("bot-1", pod.ID, "one")
				if when == "before" {
					tc.end(env, bot)
				} else {
					env.store.onCreateTask = func() { tc.end(env, bot) }
				}
				task, err := env.engine.CreateTask(ctx, bot.ID, "t", "d", "do it", 0)
				if err == nil || (tc.want != nil && !errors.Is(err, tc.want)) {
					t.Fatalf("CreateTask = %+v, %v; want error %v", task, err, tc.want)
				}
				if tasks, _ := env.store.ListTasksByParent(ctx, bot.ID); len(tasks) != 0 {
					t.Fatalf("task left behind: %+v", tasks)
				}
			})
		}
	}
}

// A secret or an answer for an archived bot is refused before anything is
// written: the bot could not be told of it.
func TestArchivedBotTakesNoSecretOrAnswer(t *testing.T) {
	env, ctx := newTestEnv(t)
	pod := env.addPod("pod-1", "pod1")
	bot := env.addBot("bot-1", pod.ID, "one")
	if _, err := env.store.AppendMessage(ctx, model.Message{BotID: bot.ID, PodID: pod.ID, Role: "tool", EventType: model.EventSecretPrompt,
		Content: `{"id":"s1","name":"k","kind":"file","path":"/workspace/k"}`}); err != nil {
		t.Fatal(err)
	}
	bot.Archived = true
	if _, err := env.store.UpdateBot(ctx, bot); err != nil {
		t.Fatal(err)
	}
	submit := func() error {
		_, err := env.engine.SubmitSecret(ctx, bot.ID, "ryan", model.SecretSubmitRequest{SecretID: "s1", Value: "v"})
		return err
	}
	if err := submit(); !errors.Is(err, model.ErrBotArchived) {
		t.Fatalf("SubmitSecret = %v", err)
	}
	if n := len(env.sandbox.secretWrites); n != 0 {
		t.Fatalf("%d secret files written, want 0", n)
	}
	if _, err := env.engine.SubmitInterviewReply(ctx, bot.ID, "ryan", model.InterviewReplyRequest{InterviewID: "i"}); !errors.Is(err, model.ErrBotArchived) {
		t.Fatalf("SubmitInterviewReply = %v", err)
	}

	bot.Archived = false
	if _, err := env.store.UpdateBot(ctx, bot); err != nil {
		t.Fatal(err)
	}
	if err := submit(); err != nil { // the request itself was fine
		t.Fatalf("SubmitSecret for the unarchived bot = %v", err)
	}
}

// StopBot ends a turn also while a loop holds the engine's mutex, as it does while it reads
// the database: that can wait for the very turn.
func TestStopBotWithoutEngineMutex(t *testing.T) {
	env, ctx := newTestEnv(t)
	turn, cancel := context.WithCancel(ctx)
	defer cancel()
	env.engine.mu.Lock()
	env.engine.setCancel("b", cancel)
	stopped := make(chan bool, 1)
	go func() { stopped <- env.engine.StopBot("b") }()
	select {
	case <-turn.Done():
	case <-time.After(5 * time.Second):
		t.Error("StopBot waits for the engine's mutex")
	}
	env.engine.mu.Unlock()
	if !<-stopped {
		t.Error("StopBot found no turn")
	}
}
