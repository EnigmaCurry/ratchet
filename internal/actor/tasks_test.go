package actor

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/EnigmaCurry/ratchet/internal/config"
	"github.com/EnigmaCurry/ratchet/internal/model"
)

func (e *testEnv) addTask(id, parentID, description string) model.Bot {
	task := model.Bot{ID: id, ParentBotID: parentID, TaskDescription: description}
	created, err := e.store.CreateTask(context.Background(), task)
	if err != nil {
		panic(err)
	}
	return created
}

func (e *testEnv) addBotTask(id, parentID, description string) model.Bot {
	task := model.Bot{ID: id, ParentBotID: parentID, TaskDescription: description, TaskOrigin: model.TaskOriginBot}
	created, err := e.store.CreateTask(context.Background(), task)
	if err != nil {
		panic(err)
	}
	return created
}

func taskEvents(env *testEnv, botID string) []model.TaskEventPayload {
	msgs, _ := env.store.ListMessages(context.Background(), botID, 0, 0)
	var out []model.TaskEventPayload
	for _, m := range msgs {
		if m.EventType != model.EventTaskEvent {
			continue
		}
		var p model.TaskEventPayload
		if json.Unmarshal([]byte(m.Content), &p) == nil {
			out = append(out, p)
		}
	}
	return out
}

// ---------------------------------------------------------------------------
// effectiveBot / WorkspaceBotName / memory policy.
// ---------------------------------------------------------------------------

func TestEffectiveBotOverlaysParentConfig(t *testing.T) {
	env, ctx := newTestEnv(t)
	pod := env.addPod("pod-1", "pod1")
	parent := env.addBot("bot-parent", pod.ID, "parent")
	parent.Model = "parent-model"
	parent.VisionModel = "parent-vision"
	parent.ReasoningEffort = "high"
	parent.Temperature = 0.7
	parent.ContextWindow = 32000
	parent.SystemPrompt = "You are parent."
	parent.Env = map[string]string{"FOO": "bar"}
	parent.DisabledSkills = []string{"web_search"}
	parent.TTSEnabled = true
	parent.TTSVoice = "nova"
	parent.TTSStyle = "chime"
	parent.AvatarHead = model.AvatarHeadCyber
	parent.AvatarConfig = `{"a":1}`
	parent.DefaultCwd = "/workspace/parent"
	if _, err := env.store.UpdateBot(ctx, parent); err != nil {
		t.Fatal(err)
	}

	task := env.addTask("task-1", parent.ID, "do a thing")

	eff := env.engine.effectiveBot(ctx, task)
	// Identity preserved.
	if eff.ID != task.ID || eff.Name != task.Name || eff.Kind != model.BotKindTask || eff.ParentBotID != parent.ID {
		t.Fatalf("task identity not preserved: %+v", eff)
	}
	if eff.TaskDescription != "do a thing" {
		t.Errorf("task description lost: %q", eff.TaskDescription)
	}
	// Live config overlaid.
	if eff.Model != "parent-model" || eff.VisionModel != "parent-vision" || eff.ReasoningEffort != "high" {
		t.Errorf("model overlay wrong: model=%q vision=%q reasoning=%q", eff.Model, eff.VisionModel, eff.ReasoningEffort)
	}
	if eff.Temperature != 0.7 || eff.ContextWindow != 32000 || eff.SystemPrompt != "You are parent." {
		t.Errorf("config overlay wrong: %+v", eff)
	}
	if eff.Env["FOO"] != "bar" || len(eff.DisabledSkills) != 1 || eff.DisabledSkills[0] != "web_search" {
		t.Errorf("env/skills overlay wrong: %+v", eff)
	}
	if !eff.TTSEnabled || eff.TTSVoice != "nova" || eff.TTSStyle != "chime" {
		t.Errorf("tts overlay wrong: %+v", eff)
	}
	if eff.AvatarHead != model.AvatarHeadCyber || eff.AvatarConfig != `{"a":1}` || eff.DefaultCwd != "/workspace/parent" {
		t.Errorf("avatar/cwd overlay wrong: %+v", eff)
	}

	if got := env.engine.WorkspaceBotName(ctx, task); got != "parent" {
		t.Errorf("WorkspaceBotName(task) = %q, want parent", got)
	}
	if got := env.engine.WorkspaceBotName(ctx, parent); got != "parent" {
		t.Errorf("WorkspaceBotName(bot) = %q, want parent", got)
	}
}

func TestTaskMemoryPolicyAndParentCachedMemory(t *testing.T) {
	env, ctx := newTestEnv(t)
	pod := env.addPod("pod-1", "pod1")
	parent := env.addBot("bot-parent", pod.ID, "parent")
	if err := env.store.SaveCachedMemory(ctx, parent.ID, "parent memory content"); err != nil {
		t.Fatal(err)
	}
	task := env.addBotTask("task-1", parent.ID, "do a thing")

	eff := env.engine.effectiveBot(ctx, task)

	// memory_update is omitted from the task tool list.
	defs := env.engine.toolDefinitions(pod, eff)
	if hasTool(defs, "memory_update") {
		t.Errorf("task tool list should omit memory_update")
	}
	// ... but the task tools are present.
	for _, name := range []string{"list_tasks", "read_task", "read_parent_history", "complete_task"} {
		if !hasTool(defs, name) {
			t.Errorf("task tool list missing %q", name)
		}
	}

	// Execution guard rejects memory_update for a task.
	tc := &toolCtx{engine: env.engine, ctx: ctx, pod: pod, bot: eff}
	if _, err := env.engine.dispatchTool(tc, "memory_update", map[string]any{"action": "read"}); err == nil || !strings.Contains(err.Error(), "read-only") {
		t.Errorf("expected read-only memory error, got %v", err)
	}

	// Parent cached memory resolves transparently for the task.
	if got, err := env.store.GetCachedMemory(ctx, task.ID); err != nil || got != "parent memory content" {
		t.Errorf("task cached memory = %q, %v; want parent content", got, err)
	}
}

// ---------------------------------------------------------------------------
// Frozen snapshot / static prefix / roster exclusion.
// ---------------------------------------------------------------------------

func TestTaskSystemPrefixFrozenSnapshotAndRosterExclusion(t *testing.T) {
	env, ctx := newTestEnv(t)
	pod := env.addPod("pod-1", "pod1")
	parent := env.addBot("bot-parent", pod.ID, "parent")
	sibling := env.addBot("bot-sibling", pod.ID, "sibling")

	// Parent checkpoint + a couple of messages to freeze.
	cp, _ := env.store.CreateCheckpoint(ctx, model.Checkpoint{BotID: parent.ID, SummaryMarkdown: "parent summary", CoveredThroughSeq: 0})
	parent.ActiveCheckpointID = cp.ID
	env.store.UpdateBot(ctx, parent)
	env.store.AppendMessage(ctx, model.Message{BotID: parent.ID, PodID: pod.ID, Role: "user", Content: "recent context", Seq: 1})

	task := env.addTask("task-1", parent.ID, "do a thing")
	if task.TaskContextSnapshot == "" {
		// Snapshot is captured on CreateTask, not on raw store.CreateTask.
		t.Log("snapshot empty for raw store.CreateTask (expected); capturing via engine.CreateTask")
	}
	// Use engine.CreateTask to capture the frozen snapshot.
	task, err := env.engine.CreateTask(ctx, parent.ID, "Fix the bug", "fix the deploy bug", "please fix it", 0)
	if err != nil {
		t.Fatal(err)
	}

	eff := env.engine.effectiveBot(ctx, task)
	prefix, err := env.engine.buildSystemPrefix(ctx, pod, eff)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(prefix, "## Frozen Context Snapshot") {
		t.Errorf("task prefix missing frozen snapshot section")
	}
	if !strings.Contains(prefix, "parent summary") {
		t.Errorf("task prefix missing parent checkpoint summary")
	}
	if !strings.Contains(prefix, "## Current Task") || !strings.Contains(prefix, task.ID) || !strings.Contains(prefix, "Fix the bug") {
		t.Errorf("task prefix missing current-task section: %q", prefix)
	}
	if !strings.Contains(prefix, "read-only for tasks") {
		t.Errorf("task prefix missing read-only MEMORY.md policy")
	}
	if strings.Contains(prefix, "call complete_task with the complete deliverable") {
		t.Errorf("user-origin task prefix must not carry the bot-origin complete_task instruction")
	}
	if !strings.Contains(prefix, "user-started task") {
		t.Errorf("user-origin task prefix missing user-started guidance")
	}

	// Parent's static prefix keeps NO open tasks (preserves KV cache).
	parentPrefix, err := env.engine.buildSystemPrefix(ctx, pod, parent)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(parentPrefix, task.ID) || strings.Contains(parentPrefix, "Fix the bug") {
		t.Errorf("parent static prefix should not mention open tasks")
	}

	// Pod Roster excludes tasks (and the parent/sibling are both real bots).
	if !strings.Contains(prefix, "Pod Roster") {
		t.Errorf("task prefix missing Pod Roster")
	}
	if strings.Contains(prefix, task.Name) {
		t.Errorf("Pod Roster should not include the task's internal name")
	}
	// The roster should list the sibling real bot.
	if !strings.Contains(prefix, sibling.Name) {
		t.Errorf("Pod Roster missing sibling bot %q", sibling.Name)
	}
}

// ---------------------------------------------------------------------------
// start_task gating + tool dispatch.
// ---------------------------------------------------------------------------

func TestStartTaskGatedByFlag(t *testing.T) {
	env, _ := newTestEnv(t)
	pod := env.addPod("pod-1", "pod1")
	parent := env.addBot("bot-parent", pod.ID, "parent")

	// NewEngine defaults EnableStartTask to true for live servers.
	if !env.engine.EnableStartTask {
		t.Errorf("EnableStartTask should default to true")
	}
	defs := env.engine.toolDefinitions(pod, parent)
	if !hasTool(defs, "start_task") {
		t.Errorf("start_task should be registered by default")
	}
	for _, name := range []string{"list_tasks", "read_task"} {
		if !hasTool(defs, name) {
			t.Errorf("bot tool list missing %q", name)
		}
	}

	// Explicitly gating it off removes the tool while leaving list/read intact.
	env.engine.EnableStartTask = false
	defs = env.engine.toolDefinitions(pod, parent)
	if hasTool(defs, "start_task") {
		t.Errorf("start_task should be gated off when EnableStartTask = false")
	}
	for _, name := range []string{"list_tasks", "read_task"} {
		if !hasTool(defs, name) {
			t.Errorf("bot tool list missing %q", name)
		}
	}

	// Re-enabling registers it again.
	env.engine.EnableStartTask = true
	defs = env.engine.toolDefinitions(pod, parent)
	if !hasTool(defs, "start_task") {
		t.Errorf("start_task should be registered when enabled")
	}
}

func TestMainBotTaskDelegationPromptGating(t *testing.T) {
	env, ctx := newTestEnv(t)
	pod := env.addPod("pod-1", "pod1")
	parent := env.addBot("bot-parent", pod.ID, "parent")

	// Main bot with start_task enabled gets the delegation section.
	env.engine.EnableStartTask = true
	mainBuiltin, err := env.engine.BuiltinSystemPrompt(ctx, pod, parent)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(mainBuiltin, "## Working Through Tasks") ||
		!strings.Contains(mainBuiltin, `mode="one_off"`) ||
		!strings.Contains(mainBuiltin, `mode="open_ended"`) {
		t.Errorf("main bot builtin prompt missing task delegation guidance: %s", mainBuiltin)
	}
	mainPrefix, err := env.engine.buildSystemPrefix(ctx, pod, parent)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(mainPrefix, "## Working Through Tasks") {
		t.Errorf("main bot system prefix missing task delegation guidance")
	}

	// Main bot with start_task disabled omits the delegation section.
	env.engine.EnableStartTask = false
	disabledBuiltin, err := env.engine.BuiltinSystemPrompt(ctx, pod, parent)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(disabledBuiltin, "## Working Through Tasks") {
		t.Errorf("bot with start_task disabled must not see task delegation guidance")
	}

	// Child tasks (one-off, bot open-ended, user open-ended) must NEVER see the
	// delegation section even when EnableStartTask is true.
	env.engine.EnableStartTask = true
	oneOffTask := env.addBotTask("task-one-off", parent.ID, "install pkg")
	botOpenTask, err := env.store.CreateTask(ctx, model.Bot{
		ID:              "task-bot-open",
		ParentBotID:     parent.ID,
		TaskTitle:       "Build app",
		TaskDescription: "build a small app",
		TaskOrigin:      model.TaskOriginBot,
		TaskMode:        model.TaskModeOpenEnded,
	})
	if err != nil {
		t.Fatal(err)
	}
	userTask := env.addTask("task-user", parent.ID, "chat")
	for _, tk := range []model.Bot{oneOffTask, botOpenTask, userTask} {
		eff := env.engine.effectiveBot(ctx, tk)
		prefix, err := env.engine.buildSystemPrefix(ctx, pod, eff)
		if err != nil {
			t.Fatal(err)
		}
		if strings.Contains(prefix, "## Working Through Tasks") {
			t.Errorf("task %s (mode=%s) must never inherit main-bot delegation guidance", tk.ID, tk.EffectiveTaskMode())
		}
	}
}

func TestDisableAutoTasksGatingAndNextTurnEffect(t *testing.T) {
	env, ctx := newTestEnv(t)
	pod := env.addPod("pod-1", "pod1")
	bot := env.addBot("bot-main", pod.ID, "main")

	// Default: automatic task creation is ON.
	if bot.DisableAutoTasks {
		t.Fatalf("new bot should default DisableAutoTasks=false")
	}
	if !hasTool(env.engine.toolDefinitions(pod, bot), "start_task") {
		t.Fatalf("bot with DisableAutoTasks=false should have start_task tool")
	}
	if p, err := env.engine.BuiltinSystemPrompt(ctx, pod, bot); err != nil || !strings.Contains(p, "## Working Through Tasks") {
		t.Fatalf("bot with DisableAutoTasks=false should include delegation prompt (err=%v)", err)
	}

	// Turn DisableAutoTasks ON (disabling automatic task creation) without restarting the engine.
	bot.DisableAutoTasks = true
	if _, err := env.store.UpdateBot(ctx, bot); err != nil {
		t.Fatal(err)
	}

	defsOff := env.engine.toolDefinitions(pod, bot)
	if hasTool(defsOff, "start_task") {
		t.Errorf("bot with DisableAutoTasks=true must NOT have start_task in tool list")
	}
	for _, keep := range []string{"list_tasks", "read_task", "send_to_task"} {
		if !hasTool(defsOff, keep) {
			t.Errorf("bot with DisableAutoTasks=true should keep %q tool", keep)
		}
	}
	if p, err := env.engine.BuiltinSystemPrompt(ctx, pod, bot); err != nil || strings.Contains(p, "## Working Through Tasks") {
		t.Errorf("bot with DisableAutoTasks=true must NOT see delegation prompt (err=%v)", err)
	}

	// Direct tool dispatch also refuses start_task when disabled for the bot.
	tc := &toolCtx{engine: env.engine, ctx: ctx, pod: pod, bot: bot, chainID: "c", hop: 0}
	if _, err := env.engine.dispatchTool(tc, "start_task", map[string]any{
		"title": "Install jq", "description": "install jq", "mode": model.TaskModeOneOff,
	}); err == nil || !strings.Contains(err.Error(), "disabled") {
		t.Errorf("expected start_task disabled error, got %v", err)
	}

	// Manual task creation (hop=0, e.g. UI / HTTP API) still works cleanly.
	manualTask, err := env.engine.CreateTask(ctx, bot.ID, "Manual task", "", "", 0)
	if err != nil {
		t.Fatalf("manual CreateTask should still work when DisableAutoTasks=true: %v", err)
	}
	if manualTask.TaskMode != model.TaskModeOpenEnded || manualTask.TaskOrigin != model.TaskOriginUser {
		t.Fatalf("manual task wrong: %+v", manualTask)
	}

	// Next live turn picks up DisableAutoTasks=true immediately without restart:
	// the LLM request must omit start_task and the delegation prompt.
	env.llm.byModel[bot.Model] = []model.ChatResponse{
		{Content: "done inline"},
		{Content: "back to delegating"},
	}
	if _, err := env.engine.SendUserMessage(ctx, bot.ID, "ryan", "install jq"); err != nil {
		t.Fatal(err)
	}
	waitFor(t, func() bool {
		b, _ := env.store.GetBot(ctx, bot.ID)
		return env.llm.requestCount() >= 1 && b.State == model.BotStateSleeping && countAssistant(env, bot.ID) >= 1
	}, "first turn completes with DisableAutoTasks=true")
	req1 := env.llm.requests[0]
	if hasTool(req1.Tools, "start_task") {
		t.Errorf("turn 1 LLM tools must omit start_task when DisableAutoTasks=true")
	}
	if len(req1.Messages) == 0 || strings.Contains(req1.Messages[0].Content, "## Working Through Tasks") {
		t.Errorf("turn 1 system prompt must omit delegation rule when DisableAutoTasks=true")
	}

	// Re-enable automatic tasks (DisableAutoTasks=false) without restart and verify next turn gets both back.
	bot.DisableAutoTasks = false
	if _, err := env.store.UpdateBot(ctx, bot); err != nil {
		t.Fatal(err)
	}
	if _, err := env.engine.SendUserMessage(ctx, bot.ID, "ryan", "install rg"); err != nil {
		t.Fatal(err)
	}
	waitFor(t, func() bool {
		b, _ := env.store.GetBot(ctx, bot.ID)
		return env.llm.requestCount() >= 2 && b.State == model.BotStateSleeping && countAssistant(env, bot.ID) >= 2
	}, "second turn completes with DisableAutoTasks=false")
	req2 := env.llm.requests[1]
	if !hasTool(req2.Tools, "start_task") {
		t.Errorf("turn 2 LLM tools must include start_task after re-enabling")
	}
	if len(req2.Messages) == 0 || !strings.Contains(req2.Messages[0].Content, "## Working Through Tasks") {
		t.Errorf("turn 2 system prompt must include delegation rule after re-enabling")
	}
}

func TestOpenEndedTaskOpeningBriefFraming(t *testing.T) {
	env, ctx := newTestEnv(t)
	pod := env.addPod("pod-1", "pod1")
	parent := env.addBot("bot-parent", pod.ID, "coder")

	// Queue one assistant reply for the open-ended task's turn 1 and one for a one-off task's turn 1.
	env.llm.byModel[parent.Model] = []model.ChatResponse{
		{Content: "Let's design the todo app together!"},
		{Content: "Installed ripgrep."},
	}

	tc := &toolCtx{engine: env.engine, ctx: ctx, pod: pod, bot: parent, chainID: "c-parent", hop: 0}
	if _, err := env.engine.toolStartTask(tc, map[string]any{
		"title":       "Build todo app",
		"description": "Build a small todo web app interactively",
		"mode":        model.TaskModeOpenEnded,
		"prompt":      "Build a todo web app with the user",
	}); err != nil {
		t.Fatal(err)
	}
	waitFor(t, func() bool { return env.llm.requestCount() >= 1 }, "open-ended task turn 1")

	tasks, _ := env.store.ListTasksByParent(ctx, parent.ID)
	if len(tasks) != 1 {
		t.Fatalf("expected 1 task, got %d", len(tasks))
	}
	openTask := tasks[0]

	// Stored DB message preserves full bot_message provenance for later stages.
	storedMsgs, _ := env.store.ListMessages(ctx, openTask.ID, 0, 0)
	var storedOpening *model.Message
	for i := range storedMsgs {
		if storedMsgs[i].Role == "user" {
			storedOpening = &storedMsgs[i]
			break
		}
	}
	if storedOpening == nil {
		t.Fatal("missing stored opening message")
	}
	if storedOpening.EventType != model.EventBotMessage || storedOpening.Sender != "coder" || storedOpening.SenderPodID != pod.ID || storedOpening.HopCount != 1 || storedOpening.ChainID == "" {
		t.Errorf("stored opening provenance altered: %+v", *storedOpening)
	}

	// What the model ACTUALLY sees on turn 1 must read as a user brief handed
	// off by coder, with NO instruction to reply to coder via send_bot_message.
	req := env.llm.requests[0]
	if len(req.Messages) < 2 {
		t.Fatalf("expected system + opening message, got %d", len(req.Messages))
	}
	sysMsg := req.Messages[0].Content
	turn1User := req.Messages[1].Content
	if !strings.Contains(sysMsg, "Mode: open_ended") || !strings.Contains(sysMsg, "You cannot call complete_task") {
		t.Errorf("open-ended system prompt missing mode/rules: %s", sysMsg)
	}
	if !strings.Contains(turn1User, "Task Brief") || !strings.Contains(turn1User, "Build a todo web app with the user") {
		t.Errorf("open-ended turn 1 missing task brief framing: %q", turn1User)
	}
	for _, forbidden := range []string{
		"NOT the human user",
		"Peer Bot Message",
		`to reply to this bot, call send_bot_message`,
		`<event type="bot_message"`,
	} {
		if strings.Contains(turn1User, forbidden) {
			t.Errorf("open-ended turn 1 must NOT contain %q, got:\n%s", forbidden, turn1User)
		}
	}

	// Contrast: a one-off bot-started task keeps today's Peer Bot Message framing.
	if _, err := env.engine.toolStartTask(tc, map[string]any{
		"title":       "Install ripgrep",
		"description": "Install ripgrep via mise",
		"mode":        model.TaskModeOneOff,
		"prompt":      "Install ripgrep",
	}); err != nil {
		t.Fatal(err)
	}
	waitFor(t, func() bool { return env.llm.requestCount() >= 2 }, "one-off task turn 1")
	oneOffTurn1 := env.llm.requests[1].Messages[1].Content
	if !strings.Contains(oneOffTurn1, "Peer Bot Message") {
		t.Errorf("one-off task turn 1 should keep Peer Bot Message framing, got:\n%s", oneOffTurn1)
	}

	// toolSendToTask return text is mode-aware for open-ended tasks.
	sendOut, err := env.engine.toolSendToTask(tc, map[string]any{
		"task_id": openTask.ID,
		"message": "Also support dark mode",
	})
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(sendOut, "woken automatically when the task reports back") {
		t.Errorf("toolSendToTask for open-ended task must not promise automatic report-back wakeup: %q", sendOut)
	}
}

func TestStartTaskCreatesTaskAndEnqueuesInitialWork(t *testing.T) {
	env, ctx := newTestEnv(t)
	pod := env.addPod("pod-1", "pod1")
	parent := env.addBot("bot-parent", pod.ID, "parent")
	env.engine.EnableStartTask = true
	// Give the parent some context so the frozen snapshot is non-empty.
	env.store.AppendMessage(ctx, model.Message{BotID: parent.ID, PodID: pod.ID, Role: "user", Content: "recent parent context"})

	ch, unsub := env.hub.Subscribe()
	defer unsub()

	tc := &toolCtx{engine: env.engine, ctx: ctx, pod: pod, bot: parent, chainID: "chain-1", hop: 2}
	out, err := env.engine.toolStartTask(tc, map[string]any{
		"description": "deploy the app",
		"title":       "Deploy app",
		"mode":        model.TaskModeOneOff,
		"prompt":      "run the deploy",
	})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out, "Task created") {
		t.Errorf("unexpected start_task result: %q", out)
	}

	tasks, err := env.store.ListTasksByParent(ctx, parent.ID)
	if err != nil || len(tasks) != 1 {
		t.Fatalf("expected 1 task, got %d (err=%v)", len(tasks), err)
	}
	task := tasks[0]
	if task.TaskTitle != "Deploy app" || !task.TaskTitleManual || task.TaskMode != model.TaskModeOneOff {
		t.Errorf("task title/manual/mode wrong: %+v", task)
	}
	// bot_created SSE carries task_mode.
	var sawBotCreated bool
	for drain := true; drain; {
		select {
		case ev := <-ch:
			if ev.Type == "bot_created" && ev.BotID == task.ID {
				b, ok := ev.Payload.(model.Bot)
				if !ok || b.TaskMode != model.TaskModeOneOff || b.TaskOrigin != model.TaskOriginBot {
					t.Errorf("bot_created payload missing mode/origin: %#v", ev.Payload)
				}
				sawBotCreated = true
			}
		default:
			drain = false
		}
	}
	if !sawBotCreated {
		t.Errorf("expected bot_created SSE event for created task")
	}
	if task.TaskContextSnapshot == "" {
		t.Errorf("task snapshot should be captured")
	}
	// Parent got a "started" task_event.
	evs := taskEvents(env, parent.ID)
	if len(evs) != 1 || evs[0].Action != model.TaskActionStarted || evs[0].TaskID != task.ID {
		t.Errorf("parent started task_event wrong: %+v", evs)
	}
	// Initial work was delivered at hop+1 on a fresh chain (assert on the
	// persisted message rather than racing the mailbox slice).
	msgs, _ := env.store.ListMessages(ctx, task.ID, 0, 0)
	var initial *model.Message
	for i := range msgs {
		if msgs[i].EventType == model.EventBotMessage {
			initial = &msgs[i]
		}
	}
	if initial == nil {
		t.Fatalf("no initial work message on task thread")
	}
	if initial.HopCount != 3 {
		t.Errorf("initial work hop = %d, want 3", initial.HopCount)
	}
	// The chain is recorded so replies route back to the task.
	got, err := env.store.LookupTaskByChain(ctx, initial.ChainID)
	if err != nil || got.ID != task.ID {
		t.Errorf("chain not recorded for task: %+v (err=%v)", got, err)
	}
}

// ---------------------------------------------------------------------------
// list_tasks / read_task / read_parent_history.
// ---------------------------------------------------------------------------

func TestTaskListReadTools(t *testing.T) {
	env, ctx := newTestEnv(t)
	pod := env.addPod("pod-1", "pod1")
	parent := env.addBot("bot-parent", pod.ID, "parent")

	task := env.addTask("task-1", parent.ID, "first task")
	env.store.UpdateTaskTitle(ctx, task.ID, "First Task", true)

	// list_tasks as the parent.
	tc := &toolCtx{engine: env.engine, ctx: ctx, pod: pod, bot: parent}
	out, err := env.engine.toolListTasks(tc, nil)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out, task.ID) || !strings.Contains(out, "First Task") || !strings.Contains(out, "open") {
		t.Errorf("list_tasks output wrong: %q", out)
	}

	// read_task scoped to the parent.
	env.store.AppendMessage(ctx, model.Message{BotID: task.ID, PodID: pod.ID, Role: "user", Content: "hello from task"})
	out, err = env.engine.toolReadTask(tc, map[string]any{"task_id": task.ID})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out, "hello from task") {
		t.Errorf("read_task output wrong: %q", out)
	}

	// read_task rejects a task from another parent.
	other := env.addBot("bot-other", pod.ID, "other")
	otherTask := env.addTask("task-other", other.ID, "other task")
	if _, err := env.engine.toolReadTask(tc, map[string]any{"task_id": otherTask.ID}); err == nil {
		t.Errorf("read_task should reject a task under another parent")
	}

	// read_parent_history is task-only.
	env.store.AppendMessage(ctx, model.Message{BotID: parent.ID, PodID: pod.ID, Role: "user", Content: "parent context"})
	taskTC := &toolCtx{engine: env.engine, ctx: ctx, pod: pod, bot: env.engine.effectiveBot(ctx, task)}
	out, err = env.engine.toolReadParentHistory(taskTC, nil)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out, "parent context") {
		t.Errorf("read_parent_history output wrong: %q", out)
	}
	if _, err := env.engine.toolReadParentHistory(tc, nil); err == nil {
		t.Errorf("read_parent_history should be rejected for a real bot")
	}
}

// ---------------------------------------------------------------------------
// complete_task.
// ---------------------------------------------------------------------------

func TestCompleteTaskTerminalAndHandover(t *testing.T) {
	env, ctx := newTestEnv(t)
	pod := env.addPod("pod-1", "pod1")
	parent := env.addBot("bot-parent", pod.ID, "parent")
	task := env.addBotTask("task-1", parent.ID, "do a thing")

	// A schedule owned by the task and a running background job to hand over.
	sc, _ := env.store.CreateSchedule(ctx, model.Schedule{BotID: task.ID, Prompt: "tick", Enabled: true})
	env.sandbox.reassignedProcs = []string{"proc-1", "proc-2"}

	ch, unsub := env.hub.Subscribe()
	defer unsub()

	// The task's turn calls complete_task; the parent's wakeup turn then
	// acknowledges it (both use the parent's effective model).
	env.llm.byModel[parent.Model] = []model.ChatResponse{
		{ToolCalls: []model.ToolCall{toolCall("complete_task", `{"summary":"shipped it","facts":"deployed v2"}`)}},
		{Content: "noted"},
	}

	msg, err := env.engine.SendUserMessage(ctx, task.ID, "ryan", "please finish")
	if err != nil {
		t.Fatal(err)
	}
	waitFor(t, func() bool {
		t, _ := env.store.GetBot(ctx, task.ID)
		return t.TaskStatus == model.TaskStatusClosed
	}, "task closed")
	waitFor(t, func() bool { return env.llm.requestCount() == 2 }, "parent acknowledgment turn")

	closed, _ := env.store.GetBot(ctx, task.ID)
	if !strings.Contains(closed.TaskResult, "shipped it") || !strings.Contains(closed.TaskResult, "deployed v2") {
		t.Errorf("task result wrong: %q", closed.TaskResult)
	}

	// Schedule cancelled.
	if _, err := env.store.GetSchedule(ctx, sc.ID); err == nil {
		t.Errorf("task schedule should be cancelled")
	}
	// Background jobs handed over to the parent.
	if len(env.sandbox.reassignedCalls) != 1 {
		t.Fatalf("expected 1 ReassignBotJobs call, got %d", len(env.sandbox.reassignedCalls))
	}
	rc := env.sandbox.reassignedCalls[0]
	if rc.fromBotID != task.ID || rc.toBotID != parent.ID {
		t.Errorf("ReassignBotJobs args wrong: %+v", rc)
	}

	// Parent completed task_event carries timers + procs.
	pevs := taskEvents(env, parent.ID)
	var completed *model.TaskEventPayload
	for i := range pevs {
		if pevs[i].Action == model.TaskActionCompleted {
			completed = &pevs[i]
		}
	}
	if completed == nil {
		t.Fatalf("parent missing completed task_event: %+v", pevs)
	}
	if len(completed.CancelledTimers) != 1 || completed.CancelledTimers[0] != sc.ID {
		t.Errorf("cancelled timers wrong: %+v", completed.CancelledTimers)
	}
	if len(completed.HandedOverProcs) != 2 {
		t.Errorf("handed over procs wrong: %+v", completed.HandedOverProcs)
	}

	// The task's own thread also carries a completion task_event (Slice 5
	// bottom summary card).
	tevs := taskEvents(env, task.ID)
	foundTaskCompleted := false
	for i := range tevs {
		if tevs[i].Action == model.TaskActionCompleted {
			foundTaskCompleted = true
		}
	}
	if !foundTaskCompleted {
		t.Errorf("task thread missing completed task_event: %+v", tevs)
	}

	// Parent woke up with a single task_event (not a separate bot_message),
	// carrying hop+1 on a fresh chain (task's turn hop was 0).
	var parentTE *model.Message
	parentMsgs, _ := env.store.ListMessages(ctx, parent.ID, 0, 0)
	for i := range parentMsgs {
		if parentMsgs[i].EventType == model.EventTaskEvent {
			parentTE = &parentMsgs[i]
		}
	}
	if parentTE == nil {
		t.Fatalf("parent not woken with task_event")
	}
	if parentTE.HopCount != 1 {
		t.Errorf("parent wakeup hop = %d, want 1", parentTE.HopCount)
	}
	if parentTE.ChainID == msg.ChainID {
		t.Errorf("parent wakeup should use a FRESH chain, not the task's turn chain")
	}
	// No stray EventBotMessage completion should remain on the parent timeline.
	for i := range parentMsgs {
		if parentMsgs[i].EventType == model.EventBotMessage && strings.Contains(parentMsgs[i].Content, "shipped it") {
			t.Errorf("complete_task must not also enqueue a bot_message completion")
		}
	}

	// The completion was terminal: exactly two LLM calls (task complete_task,
	// then the parent's acknowledgment) and no further task iteration.
	if env.llm.requestCount() != 2 {
		t.Errorf("expected 2 LLM calls (task + parent ack), got %d", env.llm.requestCount())
	}

	// complete_task must publish bot_updated with task_status=closed so live UI
	// clients immediately see the one-off task close without reloading.
	var sawClosedUpdate bool
	for drain := true; drain; {
		select {
		case ev := <-ch:
			if ev.Type == "bot_updated" && ev.BotID == task.ID {
				b, ok := ev.Payload.(model.Bot)
				if ok && b.TaskStatus == model.TaskStatusClosed && b.TaskMode == model.TaskModeOneOff {
					sawClosedUpdate = true
				}
			}
		default:
			drain = false
		}
	}
	if !sawClosedUpdate {
		t.Errorf("expected bot_updated SSE with task_status=closed and task_mode=one_off on complete_task")
	}
}

func TestCompleteTaskDoubleCompleteGuardAndNotATask(t *testing.T) {
	env, ctx := newTestEnv(t)
	pod := env.addPod("pod-1", "pod1")
	parent := env.addBot("bot-parent", pod.ID, "parent")
	task := env.addBotTask("task-1", parent.ID, "do a thing")
	eff := env.engine.effectiveBot(ctx, task)

	tc := &toolCtx{engine: env.engine, ctx: ctx, pod: pod, bot: eff, chainID: "c", hop: 0}

	// First completion succeeds.
	if _, err := env.engine.toolCompleteTask(tc, map[string]any{"summary": "done"}); err != nil {
		t.Fatalf("first complete_task: %v", err)
	}
	if !tc.completeTask {
		t.Errorf("complete_task should mark the turn terminal")
	}
	// Second completion is refused.
	if _, err := env.engine.toolCompleteTask(tc, map[string]any{"summary": "again"}); err == nil || !strings.Contains(err.Error(), "already closed") {
		t.Errorf("double complete should be refused, got %v", err)
	}
	// complete_task on a real bot is refused.
	botTC := &toolCtx{engine: env.engine, ctx: ctx, pod: pod, bot: parent}
	if _, err := env.engine.toolCompleteTask(botTC, map[string]any{"summary": "x"}); err == nil {
		t.Errorf("complete_task on a real bot should be refused")
	}
}

// parentWakeupPromptContains reports whether any LLM request for modelName
// carries want in one of its prompt messages (the parent's wake-up turn, which
// shares the parent's model with the task's own turn).
func parentWakeupPromptContains(env *testEnv, t *testing.T, modelName, want string) bool {
	t.Helper()
	reqs := env.llm.requestsFor(modelName)
	for _, r := range reqs {
		for _, m := range r.Messages {
			if strings.Contains(m.Content, want) {
				return true
			}
		}
	}
	return false
}

func TestCompleteTaskExplicitOutputIntoParentWakeup(t *testing.T) {
	env, ctx := newTestEnv(t)
	pod := env.addPod("pod-1", "pod1")
	parent := env.addBot("bot-parent", pod.ID, "parent")
	task := env.addBotTask("task-1", parent.ID, "tell the story")

	env.llm.byModel[parent.Model] = []model.ChatResponse{
		{ToolCalls: []model.ToolCall{toolCall("complete_task", `{"summary":"story shipped","output":"Once upon a time, Winnie the Pooh sat down for honey.","facts":"delivered the Morse story"}`)}},
		{Content: "noted"},
	}

	if _, err := env.engine.SendUserMessage(ctx, task.ID, "ryan", "write it"); err != nil {
		t.Fatal(err)
	}
	waitFor(t, func() bool {
		tk, _ := env.store.GetBot(ctx, task.ID)
		return tk.TaskStatus == model.TaskStatusClosed
	}, "task closed")
	waitFor(t, func() bool { return env.llm.requestCount() == 2 }, "parent acknowledgment turn")

	// The parent's wake-up prompt must carry the full deliverable, not just the summary.
	if !parentWakeupPromptContains(env, t, parent.Model, "Once upon a time, Winnie the Pooh sat down for honey.") {
		t.Errorf("parent wake-up prompt missing full task output; requests=%+v", env.llm.requestsFor(parent.Model))
	}
	// task_result also retains the output for read_task / list_tasks.
	closed, _ := env.store.GetBot(ctx, task.ID)
	if !strings.Contains(closed.TaskResult, "Once upon a time, Winnie the Pooh sat down for honey.") {
		t.Errorf("task_result missing output: %q", closed.TaskResult)
	}
}

func TestCompleteTaskAutoFallbackCapturesDeliverable(t *testing.T) {
	t.Run("same-turn assistant text", func(t *testing.T) {
		env, ctx := newTestEnv(t)
		pod := env.addPod("pod-1", "pod1")
		parent := env.addBot("bot-parent", pod.ID, "parent")
		task := env.addBotTask("task-1", parent.ID, "write the story")

		// The model writes the deliverable as visible text in the SAME step it
		// calls complete_task (with no explicit output).
		env.llm.byModel[parent.Model] = []model.ChatResponse{
			{ToolCalls: []model.ToolCall{toolCall("complete_task", `{"summary":"done"}`)}, Content: "Once upon a time, the same-turn story."},
			{Content: "noted"},
		}

		if _, err := env.engine.SendUserMessage(ctx, task.ID, "ryan", "write it"); err != nil {
			t.Fatal(err)
		}
		waitFor(t, func() bool {
			tk, _ := env.store.GetBot(ctx, task.ID)
			return tk.TaskStatus == model.TaskStatusClosed
		}, "task closed")
		waitFor(t, func() bool { return env.llm.requestCount() == 2 }, "parent acknowledgment turn")

		if !parentWakeupPromptContains(env, t, parent.Model, "Once upon a time, the same-turn story.") {
			t.Errorf("same-turn fallback did not deliver assistant text to parent; requests=%+v", env.llm.requestsFor(parent.Model))
		}
	})

	t.Run("previous-turn assistant message", func(t *testing.T) {
		env, ctx := newTestEnv(t)
		pod := env.addPod("pod-1", "pod1")
		parent := env.addBot("bot-parent", pod.ID, "parent")
		task := env.addBotTask("task-1", parent.ID, "write the story")

		// The deliverable was already written in a prior assistant turn.
		env.store.AppendMessage(ctx, model.Message{BotID: task.ID, PodID: pod.ID, Role: "assistant", EventType: model.EventAssistant, Content: "Once upon a time, the previous-turn story."})

		env.llm.byModel[parent.Model] = []model.ChatResponse{
			{ToolCalls: []model.ToolCall{toolCall("complete_task", `{"summary":"done"}`)}},
			{Content: "noted"},
		}

		if _, err := env.engine.SendUserMessage(ctx, task.ID, "ryan", "finish"); err != nil {
			t.Fatal(err)
		}
		waitFor(t, func() bool {
			tk, _ := env.store.GetBot(ctx, task.ID)
			return tk.TaskStatus == model.TaskStatusClosed
		}, "task closed")
		waitFor(t, func() bool { return env.llm.requestCount() == 2 }, "parent acknowledgment turn")

		if !parentWakeupPromptContains(env, t, parent.Model, "Once upon a time, the previous-turn story.") {
			t.Errorf("previous-turn fallback did not deliver prior assistant message to parent; requests=%+v", env.llm.requestsFor(parent.Model))
		}
	})
}

func TestTaskEventMidTurnInjectionFormatsOutput(t *testing.T) {
	env, ctx := newTestEnv(t)
	pod := env.addPod("pod-1", "pod1")
	parent := env.addBot("bot-parent", pod.ID, "parent")

	// The parent starts a turn whose first iteration runs a blocking bash tool;
	// the task_event arrives mid-turn (after the initial prompt is built) and
	// must be injected as a readable prompt line, not raw JSON.
	env.sandbox.releaseBash = make(chan struct{})
	env.llm.byModel[parent.Model] = []model.ChatResponse{
		{ToolCalls: []model.ToolCall{toolCall("bash", `{"command":"echo hi"}`)}},
		{Content: "acknowledged"},
	}

	if _, err := env.engine.SendUserMessage(ctx, parent.ID, "ryan", "go"); err != nil {
		t.Fatal(err)
	}
	waitFor(t, func() bool { return env.llm.requestCount() == 1 }, "parent first iteration started")

	rawTaskEvent := `{"task_id":"task-1","task_title":"Tell story","action":"completed","summary":"done","output":"Once upon a time, the injected story."}`
	teMsg, _ := env.store.AppendMessage(ctx, model.Message{BotID: parent.ID, PodID: pod.ID, Role: "user", EventType: model.EventTaskEvent, Sender: "task:task-1", ChainID: "chain-te", HopCount: 1, Content: rawTaskEvent})
	tePayload, _ := json.Marshal(inboxPayload{Content: teMsg.Content, Sender: teMsg.Sender, AlreadyAppended: true})
	env.store.EnqueueMailbox(ctx, model.MailboxEvent{BotID: parent.ID, PodID: pod.ID, EventType: model.EventTaskEvent, Payload: tePayload, ChainID: "chain-te", HopCount: 1, Status: model.MailboxPending, CreatedAt: time.Now().UTC()})

	close(env.sandbox.releaseBash)
	waitFor(t, func() bool { return env.llm.requestCount() == 2 }, "parent injected task_event mid-turn")

	reqs := env.llm.requestsFor(parent.Model)
	if len(reqs) != 2 {
		t.Fatalf("expected 2 requests, got %d", len(reqs))
	}
	foundOutput := false
	for _, m := range reqs[1].Messages {
		if strings.Contains(m.Content, "Once upon a time, the injected story.") {
			foundOutput = true
		}
		if strings.Contains(m.Content, `"task_id"`) {
			t.Errorf("mid-turn injection leaked raw JSON task_event: %q", m.Content)
		}
	}
	if !foundOutput {
		t.Errorf("mid-turn injection missing task output; messages=%+v", reqs[1].Messages)
	}
}

func TestCompleteTaskOutputTruncationIncludesReadTaskHint(t *testing.T) {
	env, ctx := newTestEnv(t)
	pod := env.addPod("pod-1", "pod1")
	parent := env.addBot("bot-parent", pod.ID, "parent")
	task := env.addBotTask("task-1", parent.ID, "do a thing")
	eff := env.engine.effectiveBot(ctx, task)

	big := strings.Repeat("a", 25000)
	tc := &toolCtx{engine: env.engine, ctx: ctx, pod: pod, bot: eff, chainID: "c", hop: 0}
	if _, err := env.engine.toolCompleteTask(tc, map[string]any{"summary": "big output", "output": big}); err != nil {
		t.Fatal(err)
	}

	evs := taskEvents(env, parent.ID)
	var completed *model.TaskEventPayload
	for i := range evs {
		if evs[i].Action == model.TaskActionCompleted {
			completed = &evs[i]
		}
	}
	if completed == nil {
		t.Fatalf("missing completed task_event on parent: %+v", evs)
	}
	if !strings.HasPrefix(completed.Output, strings.Repeat("a", maxExplicitOutputChars)) {
		t.Errorf("explicit output not truncated to %d chars (len=%d)", maxExplicitOutputChars, len(completed.Output))
	}
	if !strings.Contains(completed.Output, `read_task(task_id="task-1")`) {
		t.Errorf("truncated output missing read_task hint: %q", completed.Output[maxExplicitOutputChars:])
	}

	// task_result also retains the truncated output + hint.
	closed, _ := env.store.GetBot(ctx, task.ID)
	if !strings.Contains(closed.TaskResult, `read_task(task_id="task-1")`) {
		t.Errorf("task_result missing read_task hint: %q", closed.TaskResult)
	}
}

// ---------------------------------------------------------------------------
// send_bot_message routing + task stamping.
// ---------------------------------------------------------------------------

func TestSendBotMessageTaskStampingAndChainRouting(t *testing.T) {
	env, ctx := newTestEnv(t)
	pod := env.addPod("pod-1", "pod1")
	parent := env.addBot("bot-parent", pod.ID, "parent")
	sibling := env.addBot("bot-sibling", pod.ID, "sibling")
	task := env.addTask("task-1", parent.ID, "do a thing")
	eff := env.engine.effectiveBot(ctx, task)

	tc := &toolCtx{engine: env.engine, ctx: ctx, pod: pod, bot: eff, chainID: "task-chain", hop: 2}
	out, err := env.engine.toolSendBotMessage(*tc, map[string]any{"to_bot": "sibling", "message": "please help"})
	if err != nil {
		t.Fatal(err)
	}
	_ = out

	// The sibling received a task-stamped envelope: from=parent, task=taskID
	// (assert on the persisted message, not the live mailbox slice).
	msgs, _ := env.store.ListMessages(ctx, sibling.ID, 0, 0)
	var mb *model.Message
	for i := range msgs {
		if msgs[i].EventType == model.EventBotMessage {
			mb = &msgs[i]
		}
	}
	if mb == nil {
		t.Fatalf("sibling not messaged")
	}
	if mb.Sender != "parent" {
		t.Errorf("sender should be parent name, got %q", mb.Sender)
	}
	if !strings.Contains(mb.Content, `from="parent"`) || !strings.Contains(mb.Content, `task="task-1"`) {
		t.Errorf("task-stamped envelope missing from/task attrs: %q", mb.Content)
	}
	// The chain was recorded so replies route back to the task.
	got, err := env.store.LookupTaskByChain(ctx, "task-chain")
	if err != nil || got.ID != task.ID {
		t.Errorf("chain not recorded: %+v (err=%v)", got, err)
	}
	// A sibling replying to the parent on that chain (task speaks as parent)
	// routes back to the task.
	if routed := env.engine.routeTaskTarget(ctx, parent, sibling.ID, "", "task-chain"); routed.ID != task.ID {
		t.Errorf("chain routing should return task, got %+v", routed)
	}
	// A sibling replying with an explicit reply_to_task also routes to the task.
	if routed := env.engine.routeTaskTarget(ctx, parent, sibling.ID, task.ID, ""); routed.ID != task.ID {
		t.Errorf("reply_to_task routing should return task, got %+v", routed)
	}
}

func TestTaskMessagesOwnParentDeliversToParent(t *testing.T) {
	env, ctx := newTestEnv(t)
	pod := env.addPod("pod-1", "pod1")
	parent := env.addBot("bot-parent", pod.ID, "parent")
	task := env.addTask("task-1", parent.ID, "do a thing")
	eff := env.engine.effectiveBot(ctx, task)

	// The task's own chain maps to itself (RecordTaskChain on every outgoing
	// message). Messaging its own parent must deliver to the parent, not bounce
	// back onto the task.
	if err := env.store.RecordTaskChain(ctx, "task-chain", task.ID, pod.ID); err != nil {
		t.Fatal(err)
	}
	if routed := env.engine.routeTaskTarget(ctx, parent, task.ID, "", "task-chain"); routed.ID != parent.ID {
		t.Errorf("task messaging its own parent should route to the parent, got %+v", routed)
	}

	// Full tool path: the parent receives the message.
	tc := &toolCtx{engine: env.engine, ctx: ctx, pod: pod, bot: eff, chainID: "task-chain", hop: 2}
	if _, err := env.engine.toolSendBotMessage(*tc, map[string]any{"to_bot": "parent", "message": "status update"}); err != nil {
		t.Fatal(err)
	}
	parentMsgs, _ := env.store.ListMessages(ctx, parent.ID, 0, 0)
	found := false
	for i := range parentMsgs {
		if parentMsgs[i].EventType == model.EventBotMessage && strings.Contains(parentMsgs[i].Content, "status update") {
			found = true
		}
	}
	if !found {
		t.Errorf("parent should receive the task's message")
	}
}

func TestRouteTaskTargetReplyToTaskOverrideAndClosedFallback(t *testing.T) {
	env, ctx := newTestEnv(t)
	pod := env.addPod("pod-1", "pod1")
	parent := env.addBot("bot-parent", pod.ID, "parent")
	openTask := env.addTask("task-open", parent.ID, "open")
	closedTask := env.addTask("task-closed", parent.ID, "closed")
	if _, err := env.store.CloseTask(ctx, closedTask.ID, "done"); err != nil {
		t.Fatal(err)
	}

	// reply_to_task override routes to an open task.
	if got := env.engine.routeTaskTarget(ctx, parent, "sender", openTask.ID, "unrelated-chain"); got.ID != openTask.ID {
		t.Errorf("reply_to_task should route to open task, got %+v", got)
	}
	// reply_to_task for a closed task falls back to the parent.
	if got := env.engine.routeTaskTarget(ctx, parent, "sender", closedTask.ID, ""); got.ID != parent.ID {
		t.Errorf("closed task should fall back to parent, got %+v", got)
	}
	// reply_to_task for a missing task falls back to parent.
	if got := env.engine.routeTaskTarget(ctx, parent, "sender", "missing", ""); got.ID != parent.ID {
		t.Errorf("missing task should fall back to parent, got %+v", got)
	}
	// chain routing for an open task.
	if err := env.store.RecordTaskChain(ctx, "chain-open", openTask.ID, pod.ID); err != nil {
		t.Fatal(err)
	}
	if got := env.engine.routeTaskTarget(ctx, parent, "sender", "", "chain-open"); got.ID != openTask.ID {
		t.Errorf("chain routing should route to open task, got %+v", got)
	}
	// chain routing for a closed task falls back to parent.
	if err := env.store.RecordTaskChain(ctx, "chain-closed", closedTask.ID, pod.ID); err != nil {
		t.Fatal(err)
	}
	if got := env.engine.routeTaskTarget(ctx, parent, "sender", "", "chain-closed"); got.ID != parent.ID {
		t.Errorf("closed chain task should fall back to parent, got %+v", got)
	}
	// no routing info routes to the target normally.
	if got := env.engine.routeTaskTarget(ctx, parent, "sender", "", "unknown-chain"); got.ID != parent.ID {
		t.Errorf("no routing should return target, got %+v", got)
	}
	// a sender never routes back onto itself.
	if got := env.engine.routeTaskTarget(ctx, parent, openTask.ID, openTask.ID, ""); got.ID != parent.ID {
		t.Errorf("sender must never route onto itself, got %+v", got)
	}
	if got := env.engine.routeTaskTarget(ctx, parent, openTask.ID, "", "chain-open"); got.ID != parent.ID {
		t.Errorf("sender's own chain must never route onto itself, got %+v", got)
	}
}

// ---------------------------------------------------------------------------
// User Close vs mailbox guard.
// ---------------------------------------------------------------------------

func TestCloseTaskCancelsTurnSchedulesAndJobs(t *testing.T) {
	env, ctx := newTestEnv(t)
	pod := env.addPod("pod-1", "pod1")
	parent := env.addBot("bot-parent", pod.ID, "parent")
	task := env.addTask("task-1", parent.ID, "do a thing")

	sc, _ := env.store.CreateSchedule(ctx, model.Schedule{BotID: task.ID, Prompt: "tick", Enabled: true})
	env.sandbox.reassignedProcs = []string{"proc-9"}

	// Start a blocking turn so CloseTask cancels an active turn context.
	env.llm.blocking = true
	if _, err := env.engine.SendUserMessage(ctx, task.ID, "ryan", "start working"); err != nil {
		t.Fatal(err)
	}
	waitFor(t, func() bool { return env.llm.requestCount() == 1 }, "blocking turn started")

	closed, err := env.engine.CloseTask(ctx, task.ID)
	if err != nil {
		t.Fatal(err)
	}
	if closed.TaskStatus != model.TaskStatusClosed {
		t.Errorf("task should be closed")
	}
	if _, err := env.store.GetSchedule(ctx, sc.ID); err == nil {
		t.Errorf("task schedule should be cancelled")
	}
	if len(env.sandbox.reassignedCalls) != 1 || env.sandbox.reassignedCalls[0].fromBotID != task.ID || env.sandbox.reassignedCalls[0].toBotID != parent.ID {
		t.Errorf("jobs not handed over: %+v", env.sandbox.reassignedCalls)
	}
	// closed task_event on both parent and task threads.
	if evs := taskEvents(env, parent.ID); len(evs) != 1 || evs[0].Action != model.TaskActionClosed {
		t.Errorf("parent closed event wrong: %+v", evs)
	}
	if evs := taskEvents(env, task.ID); len(evs) != 1 || evs[0].Action != model.TaskActionClosed {
		t.Errorf("task closed event wrong: %+v", evs)
	}
}

func TestMailboxGuardBlocksNonUserAndAutoReopensOnUserMessage(t *testing.T) {
	env, ctx := newTestEnv(t)
	pod := env.addPod("pod-1", "pod1")
	parent := env.addBot("bot-parent", pod.ID, "parent")
	task := env.addTask("task-1", parent.ID, "do a thing")
	if _, err := env.store.CloseTask(ctx, task.ID, ""); err != nil {
		t.Fatal(err)
	}

	// Non-user enqueue to a closed task is blocked.
	closed, _ := env.store.GetBot(ctx, task.ID)
	if _, _, err := env.engine.deliver(ctx, pod, closed, deliverSpec{eventType: model.EventBotMessage, content: "hi", sender: "sibling", hopCount: 1, chainID: "c1"}); err == nil {
		t.Errorf("non-user enqueue to closed task should be blocked")
	}

	// A user message auto-reopens and enqueues at hop 0 on a fresh chain.
	msg, err := env.engine.SendUserMessage(ctx, task.ID, "ryan", "reopen please")
	if err != nil {
		t.Fatal(err)
	}
	if msg.HopCount != 0 {
		t.Errorf("user message should enqueue at hop 0, got %d", msg.HopCount)
	}
	reopened, _ := env.store.GetBot(ctx, task.ID)
	if reopened.TaskStatus != model.TaskStatusOpen || reopened.TaskClosedAt != nil {
		t.Errorf("task should be reopened: %+v", reopened)
	}
	if evs := taskEvents(env, parent.ID); len(evs) != 1 || evs[0].Action != model.TaskActionReopened {
		t.Errorf("parent reopened event wrong: %+v", evs)
	}
}

// ---------------------------------------------------------------------------
// Auto-title.
// ---------------------------------------------------------------------------

func TestAutoTitleAfterFirstTurn(t *testing.T) {
	env, ctx := newTestEnv(t)
	pod := env.addPod("pod-1", "pod1")
	parent := env.addBot("bot-parent", pod.ID, "parent")
	task := env.addTask("task-1", parent.ID, "deploy the api service")

	env.llm.byModel[parent.Model] = []model.ChatResponse{
		{Content: "deploy finished"}, // first turn final answer
	}
	env.llm.metaResponses = []model.ChatResponse{{Content: `{"title": "Deploy the API", "description": "Deploy the API service."}`}}

	if _, err := env.engine.SendUserMessage(ctx, task.ID, "ryan", "deploy it"); err != nil {
		t.Fatal(err)
	}
	waitFor(t, func() bool {
		t, _ := env.store.GetBot(ctx, task.ID)
		return t.TaskTitle != ""
	}, "task auto-titled")

	got, _ := env.store.GetBot(ctx, task.ID)
	if got.TaskTitle != "Deploy the API" {
		t.Errorf("auto title = %q, want %q", got.TaskTitle, "Deploy the API")
	}
	// The existing (non-empty) description is never replaced by inference.
	if got.TaskDescription != "deploy the api service" {
		t.Errorf("description should be untouched, got %q", got.TaskDescription)
	}
	if evs := taskEvents(env, task.ID); len(evs) != 1 || evs[0].Action != model.TaskActionTitled {
		t.Errorf("titled event wrong: %+v", evs)
	}
}

func TestAutoTitleDoesNotFlashThinkingAfterReply(t *testing.T) {
	env, ctx := newTestEnv(t)
	pod := env.addPod("pod-1", "pod1")
	parent := env.addBot("bot-parent", pod.ID, "parent")
	task := env.addTask("task-1", parent.ID, "deploy the api service")

	env.llm.byModel[parent.Model] = []model.ChatResponse{
		{Content: "deploy finished"}, // first turn final answer
	}
	env.llm.metaResponses = []model.ChatResponse{{Content: `{"title": "Deploy the API", "description": "Deploy the API service."}`}}

	ch, unsub := env.hub.Subscribe()
	defer unsub()

	if _, err := env.engine.SendUserMessage(ctx, task.ID, "ryan", "deploy it"); err != nil {
		t.Fatal(err)
	}
	waitFor(t, func() bool {
		b, _ := env.store.GetBot(ctx, task.ID)
		return b.TaskTitle != "" && b.State == model.BotStateSleeping
	}, "task auto-titled and settled at sleeping")

	events := drainEvents(t, ch)
	for _, ev := range events {
		if ev.Type != "bot_state" {
			continue
		}
		p, ok := ev.Payload.(botStatePayload)
		if !ok {
			continue
		}
		if p.Activity == "Generating task title" {
			t.Fatalf("auto-title must not flash thinking after the final reply: %+v", p)
		}
	}

	// The last bot_state broadcast must settle cleanly at sleeping.
	var lastState string
	for _, ev := range events {
		if ev.Type == "bot_state" {
			if p, ok := ev.Payload.(botStatePayload); ok {
				lastState = p.State
			}
		}
	}
	if lastState != model.BotStateSleeping {
		t.Fatalf("final bot_state = %q, want sleeping", lastState)
	}
}

func TestAutoTitleRespectsManualTitle(t *testing.T) {
	env, ctx := newTestEnv(t)
	pod := env.addPod("pod-1", "pod1")
	parent := env.addBot("bot-parent", pod.ID, "parent")
	task := env.addTask("task-1", parent.ID, "deploy")
	if _, err := env.store.UpdateTaskTitle(ctx, task.ID, "Manual Title", true); err != nil {
		t.Fatal(err)
	}

	env.llm.byModel[parent.Model] = []model.ChatResponse{{Content: "done"}}

	if _, err := env.engine.SendUserMessage(ctx, task.ID, "ryan", "go"); err != nil {
		t.Fatal(err)
	}
	waitFor(t, func() bool {
		msgs, _ := env.store.ListMessages(ctx, task.ID, 0, 0)
		for _, m := range msgs {
			if m.Role == "assistant" {
				return true
			}
		}
		return false
	}, "task turn completed")

	got, _ := env.store.GetBot(ctx, task.ID)
	if got.TaskTitle != "Manual Title" {
		t.Errorf("manual title should be preserved, got %q", got.TaskTitle)
	}
	// Exactly one LLM call: no auto-title fired.
	if env.llm.requestCount() != 1 {
		t.Errorf("expected 1 LLM call (no auto-title), got %d", env.llm.requestCount())
	}
	if n := env.llm.metaRequestCount(); n != 0 {
		t.Errorf("no metadata inference expected with a manual title and existing description, got %d", n)
	}
}

// ---------------------------------------------------------------------------
// Startup transient-state healing for tasks.
// ---------------------------------------------------------------------------

func TestStartupHealsTaskTransientState(t *testing.T) {
	store := newFakeStore()
	sandbox := newFakeSandbox()
	ctx := context.Background()

	pod, _ := store.CreatePod(ctx, model.Pod{ID: "pod-1", Slug: "pod1"})
	parent, _ := store.CreateBot(ctx, model.Bot{ID: "bot-parent", PodID: pod.ID, Name: "parent"})
	task, _ := store.CreateTask(ctx, model.Bot{ID: "task-1", ParentBotID: parent.ID, TaskDescription: "x"})
	if err := store.UpdateBotState(ctx, task.ID, model.BotStateRunningTool); err != nil {
		t.Fatal(err)
	}
	// A durable waiting_input task is left untouched.
	task2, _ := store.CreateTask(ctx, model.Bot{ID: "task-2", ParentBotID: parent.ID, TaskDescription: "y"})
	if err := store.UpdateBotState(ctx, task2.ID, model.BotStateWaitingInput); err != nil {
		t.Fatal(err)
	}

	engine := NewEngine(Deps{
		Cfg:     config.Config{MaxBotHops: 12},
		Store:   store,
		Sandbox: sandbox,
		LLM:     newFakeLLM(),
	})
	ctx2, cancel := context.WithCancel(context.Background())
	defer cancel()
	if err := engine.Start(ctx2); err != nil {
		t.Fatal(err)
	}

	got, _ := store.GetBot(ctx, task.ID)
	if got.State != model.BotStateSleeping {
		t.Errorf("transient task state should heal to sleeping, got %q", got.State)
	}
	got2, _ := store.GetBot(ctx, task2.ID)
	if got2.State != model.BotStateWaitingInput {
		t.Errorf("waiting_input task should be preserved, got %q", got2.State)
	}
}

// TestBatchedMultiChainSiblingReplyRouting covers the batched multi-chain
// sibling turn: the sibling receives a parent message on chain A and a
// task-stamped message on chain B in one turn, echoes reply_to_task for the
// task (landing on the task) and a plain reply on chain A (landing on parent).
func TestBatchedMultiChainSiblingReplyRouting(t *testing.T) {
	env, ctx := newTestEnv(t)
	pod := env.addPod("pod-1", "pod1")
	parent := env.addBot("bot-parent", pod.ID, "parent")
	sibling := env.addBot("bot-sibling", pod.ID, "sibling")
	task := env.addTask("task-1", parent.ID, "do a thing")

	now := time.Now().UTC()
	envA := formatEnvelope(model.EventBotMessage, pod.Slug, "parent", pod.Slug, "delegated_user", false, 1, 12, "", "", "", now, "parent says hi")
	msgA, _ := env.store.AppendMessage(ctx, model.Message{BotID: sibling.ID, PodID: pod.ID, Role: "user", EventType: model.EventBotMessage, Sender: "parent", SenderPodID: pod.ID, SenderPodSlug: pod.Slug, ChainID: "chain-A", HopCount: 1, Content: envA})
	envB := formatEnvelope(model.EventBotMessage, pod.Slug, "parent", pod.Slug, "delegated_user", false, 1, 12, "", "", task.ID, now, "task says hi")
	msgB, _ := env.store.AppendMessage(ctx, model.Message{BotID: sibling.ID, PodID: pod.ID, Role: "user", EventType: model.EventBotMessage, Sender: "parent", SenderPodID: pod.ID, SenderPodSlug: pod.Slug, ChainID: "chain-B", HopCount: 1, Content: envB})

	// Sibling echoes reply_to_task on the task-stamped reply; the chain-A reply
	// omits it. Script the replies before the wake: the turn may consume them as
	// soon as the actor runs.
	env.llm.byModel["sibling-model"] = []model.ChatResponse{
		{ToolCalls: []model.ToolCall{
			toolCall("send_bot_message", `{"to_bot":"parent","message":"re: task","reply_to_task":"task-1"}`),
			toolCall("send_bot_message", `{"to_bot":"parent","message":"re: chain A"}`),
		}},
		{Content: "replied"},
	}

	// Enqueue both mailbox events (already appended) and wake the sibling once.
	for _, m := range []model.Message{msgA, msgB} {
		payload, _ := json.Marshal(inboxPayload{Content: m.Content, Sender: m.Sender, SenderPodID: m.SenderPodID, SenderPodSlug: m.SenderPodSlug, AlreadyAppended: true})
		env.store.EnqueueMailbox(ctx, model.MailboxEvent{BotID: sibling.ID, PodID: pod.ID, SenderPodID: pod.ID, EventType: model.EventBotMessage, Payload: payload, ChainID: m.ChainID, HopCount: m.HopCount, Status: model.MailboxPending, CreatedAt: now})
	}
	env.engine.wake(sibling.ID)

	waitFor(t, func() bool {
		tmsgs, _ := env.store.ListMessages(ctx, task.ID, 0, 0)
		for _, m := range tmsgs {
			if m.EventType == model.EventBotMessage && strings.Contains(m.Content, "re: task") {
				return true
			}
		}
		return false
	}, "task received echoed reply")
	waitFor(t, func() bool {
		pmsgs, _ := env.store.ListMessages(ctx, parent.ID, 0, 0)
		for _, m := range pmsgs {
			if m.EventType == model.EventBotMessage && strings.Contains(m.Content, "re: chain A") {
				return true
			}
		}
		return false
	}, "parent received chain-A reply")

	// The parent must NOT receive the task reply, and the task must NOT receive
	// the chain-A reply.
	tmsgs, _ := env.store.ListMessages(ctx, task.ID, 0, 0)
	for _, m := range tmsgs {
		if m.EventType == model.EventBotMessage && strings.Contains(m.Content, "re: chain A") {
			t.Errorf("chain-A reply should land on the parent, not the task")
		}
	}
	pmsgs, _ := env.store.ListMessages(ctx, parent.ID, 0, 0)
	for _, m := range pmsgs {
		if m.EventType == model.EventBotMessage && strings.Contains(m.Content, "re: task") {
			t.Errorf("task reply should land on the task, not the parent")
		}
	}
}

// TestTaskEventFormatAndPriority covers the envelope + priority handling for
// the new task_event type and its readable prompt rendering.
func TestTaskEventFormatAndPriority(t *testing.T) {
	if got := priorityForEventType(model.EventTaskEvent); got != model.PriorityExternal {
		t.Errorf("task_event priority = %v, want %v", got, model.PriorityExternal)
	}
	env := formatEnvelope(model.EventTaskEvent, "pod1", "ratchet", "", "authority", false, 0, 12, "", "", "", time.Now(), `{"task_id":"t1"}`)
	if !strings.Contains(env, `type="task_event"`) {
		t.Errorf("task_event envelope wrong: %q", env)
	}
	// A task-stamped bot message carries both from and task attributes.
	stamped := formatEnvelope(model.EventBotMessage, "pod1", "parent", "pod1", "delegated_user", false, 2, 12, "", "", "task-9", time.Now(), "hi")
	if !strings.Contains(stamped, `from="parent"`) || !strings.Contains(stamped, `task="task-9"`) {
		t.Errorf("task-stamped envelope wrong: %q", stamped)
	}
	// task_event JSON is rendered readably for prompts (not raw JSON).
	readable := model.FormatTaskEventContent(`{"task_id":"t1","task_title":"Ship it","action":"completed","summary":"deployed"}`)
	if !strings.Contains(readable, `Ship it`) || !strings.Contains(readable, "deployed") {
		t.Errorf("task_event prompt rendering wrong: %q", readable)
	}
	if strings.Contains(readable, `"task_id"`) {
		t.Errorf("task_event prompt rendering should not leak raw JSON keys: %q", readable)
	}
}

// TestTaskEventFormatForPromptCompletionGuidance locks in the parent-directed
// completion directive: it must include the full Output and the explicit
// "already visible to the user / do not repeat verbatim" guidance, plus the
// send_to_task and read_task hints.
func TestTaskEventFormatForPromptCompletionGuidance(t *testing.T) {
	p := model.TaskEventPayload{
		TaskID:    "task-1",
		TaskTitle: "Ship it",
		Action:    model.TaskActionCompleted,
		Summary:   "deployed v2",
		Output:    "The full deliverable text.",
		Facts:     "ran the deploy",
	}
	got := p.FormatForPrompt()

	for _, want := range []string{
		"Ship it",
		"completed",
		"deployed v2",                // Summary
		"The full deliverable text.", // Output
		"ran the deploy",             // Facts
		"already sees this task's completion card",
		"do NOT repeat, quote, or copy-paste the task's deliverable verbatim",
		`send_to_task(task_id="task-1")`,
		`read_task(task_id="task-1")`,
	} {
		if !strings.Contains(got, want) {
			t.Errorf("FormatForPrompt missing %q:\n%s", want, got)
		}
	}
	if strings.Contains(got, `"task_id"`) {
		t.Errorf("FormatForPrompt should not leak raw JSON keys: %s", got)
	}
}

// ---------------------------------------------------------------------------
// Task origin semantics (user-origin vs bot-origin).
// ---------------------------------------------------------------------------

func TestTaskOriginToolGatingAndRejection(t *testing.T) {
	env, ctx := newTestEnv(t)
	pod := env.addPod("pod-1", "pod1")
	parent := env.addBot("bot-parent", pod.ID, "parent")
	userTask := env.addTask("task-user", parent.ID, "user task")
	botTask := env.addBotTask("task-bot", parent.ID, "bot task")

	userEff := env.engine.effectiveBot(ctx, userTask)
	botEff := env.engine.effectiveBot(ctx, botTask)
	if userEff.IsBotStartedTask() {
		t.Errorf("user-origin task must not be IsBotStartedTask")
	}
	if !botEff.IsBotStartedTask() {
		t.Errorf("bot-origin task must be IsBotStartedTask")
	}

	// Tool list: user-origin omits complete_task; bot-origin includes it.
	userDefs := env.engine.toolDefinitions(pod, userEff)
	if hasTool(userDefs, "complete_task") {
		t.Errorf("user-origin task must omit complete_task")
	}
	if !hasTool(userDefs, "read_parent_history") {
		t.Errorf("task must keep read_parent_history")
	}
	botDefs := env.engine.toolDefinitions(pod, botEff)
	if !hasTool(botDefs, "complete_task") {
		t.Errorf("bot-origin task must allow complete_task")
	}

	// Dispatch rejects complete_task for a user-origin task.
	tc := &toolCtx{engine: env.engine, ctx: ctx, pod: pod, bot: userEff, chainID: "c", hop: 0}
	if _, err := env.engine.dispatchTool(tc, "complete_task", map[string]any{"summary": "x"}); err == nil || !strings.Contains(err.Error(), "user-started") {
		t.Errorf("expected user-started complete_task rejection, got %v", err)
	}

	// Bot-started open-ended task: IsBotStartedTask is true, IsOneOffTask is
	// false, complete_task is omitted and refused on dispatch.
	botOpenTask, err := env.store.CreateTask(ctx, model.Bot{
		ID:              "task-bot-open",
		ParentBotID:     parent.ID,
		TaskTitle:       "Build app",
		TaskDescription: "ongoing app work",
		TaskOrigin:      model.TaskOriginBot,
		TaskMode:        model.TaskModeOpenEnded,
	})
	if err != nil {
		t.Fatal(err)
	}
	botOpenEff := env.engine.effectiveBot(ctx, botOpenTask)
	if !botOpenEff.IsBotStartedTask() || botOpenEff.IsOneOffTask() || !botOpenEff.IsOpenEndedTask() {
		t.Errorf("bot-started open_ended flags wrong: %+v", botOpenEff)
	}
	botOpenDefs := env.engine.toolDefinitions(pod, botOpenEff)
	if hasTool(botOpenDefs, "complete_task") {
		t.Errorf("bot-started open_ended task must omit complete_task")
	}
	tcOpen := &toolCtx{engine: env.engine, ctx: ctx, pod: pod, bot: botOpenEff, chainID: "c", hop: 1}
	if _, err := env.engine.dispatchTool(tcOpen, "complete_task", map[string]any{"summary": "x"}); err == nil || !strings.Contains(err.Error(), "open-ended") {
		t.Errorf("expected open-ended complete_task rejection, got %v", err)
	}
	openPrompt, err := env.engine.buildSystemPrefix(ctx, pod, botOpenEff)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(openPrompt, "Mode: open_ended") || !strings.Contains(openPrompt, "You cannot call complete_task") {
		t.Errorf("open_ended task system section missing mode/rule: %s", openPrompt)
	}
	oneOffPrompt, err := env.engine.buildSystemPrefix(ctx, pod, botEff)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(oneOffPrompt, "Mode: one_off") || !strings.Contains(oneOffPrompt, "call complete_task") {
		t.Errorf("one_off task system section missing mode/rule: %s", oneOffPrompt)
	}

	// Parent (real bot) has send_to_task registered when EnableStartTask.
	parentDefs := env.engine.toolDefinitions(pod, parent)
	if !hasTool(parentDefs, "send_to_task") {
		t.Errorf("parent should have send_to_task tool")
	}
	if !hasTool(parentDefs, "start_task") {
		t.Errorf("parent should keep start_task")
	}
}

func TestSilentCloseDoesNotWakeParentAndSendToTaskGuard(t *testing.T) {
	env, ctx := newTestEnv(t)
	pod := env.addPod("pod-1", "pod1")
	parent := env.addBot("bot-parent", pod.ID, "parent")
	task := env.addTask("task-1", parent.ID, "ongoing")

	closed, err := env.engine.CloseTask(ctx, task.ID)
	if err != nil {
		t.Fatal(err)
	}
	if closed.TaskStatus != model.TaskStatusClosed {
		t.Errorf("task should be closed")
	}
	if closed.TaskReportedToParent {
		t.Errorf("silent close must not mark task reported to parent")
	}

	// Parent has an informational "closed" task_event but NO pending mailbox wake.
	pevs := taskEvents(env, parent.ID)
	if len(pevs) != 1 || pevs[0].Action != model.TaskActionClosed {
		t.Errorf("parent closed event wrong: %+v", pevs)
	}
	if ids, _ := env.store.ListBotsWithPendingMailbox(ctx); containsString(ids, parent.ID) {
		t.Errorf("silent close must not wake the parent")
	}

	// send_to_task on the unreported user-origin task is rejected.
	parentTC := &toolCtx{engine: env.engine, ctx: ctx, pod: pod, bot: parent, chainID: "p", hop: 0}
	if _, err := env.engine.toolSendToTask(parentTC, map[string]any{"task_id": task.ID, "message": "revise"}); err == nil || !strings.Contains(err.Error(), "not reported") {
		t.Errorf("expected unreported-user-origin send_to_task rejection, got %v", err)
	}
}

func TestCloseTaskWithOptionsNotifyParentCapturesOutput(t *testing.T) {
	env, ctx := newTestEnv(t)
	pod := env.addPod("pod-1", "pod1")
	parent := env.addBot("bot-parent", pod.ID, "parent")
	task := env.addTask("task-1", parent.ID, "write the story")

	// A prior assistant deliverable on the task thread.
	env.store.AppendMessage(ctx, model.Message{BotID: task.ID, PodID: pod.ID, Role: "assistant", EventType: model.EventAssistant, Content: "Once upon a time, the reported story."})

	closed, err := env.engine.CloseTaskWithOptions(ctx, task.ID, model.TaskCloseOptions{NotifyParent: true, Summary: "shipped"})
	if err != nil {
		t.Fatal(err)
	}
	if closed.TaskStatus != model.TaskStatusClosed {
		t.Errorf("task should be closed")
	}
	if !closed.TaskReportedToParent {
		t.Errorf("task should be marked reported to parent")
	}
	got, _ := env.store.GetBot(ctx, task.ID)
	if !got.TaskReportedToParent {
		t.Errorf("reported flag not persisted")
	}

	// Parent woken with the captured deliverable on a fresh chain at hop 1.
	parentMsgs, _ := env.store.ListMessages(ctx, parent.ID, 0, 0)
	found := false
	for _, m := range parentMsgs {
		if m.EventType == model.EventTaskEvent && strings.Contains(m.Content, "Once upon a time, the reported story.") {
			found = true
			if m.HopCount != 1 {
				t.Errorf("parent wakeup hop = %d, want 1", m.HopCount)
			}
		}
	}
	if !found {
		t.Errorf("parent not woken with deliverable: %+v", parentMsgs)
	}

	// Task thread carries a completed task_event with summary.
	tevs := taskEvents(env, task.ID)
	var completed *model.TaskEventPayload
	for i := range tevs {
		if tevs[i].Action == model.TaskActionCompleted {
			completed = &tevs[i]
		}
	}
	if completed == nil || completed.Summary != "shipped" {
		t.Fatalf("task completed event wrong: %+v", tevs)
	}
}

func TestSendToTaskReopensAndEnqueuesRevisionNotes(t *testing.T) {
	env, ctx := newTestEnv(t)
	pod := env.addPod("pod-1", "pod1")
	parent := env.addBot("bot-parent", pod.ID, "parent")

	// Case 1: bot-origin task (no explicit report needed).
	botTask := env.addBotTask("task-bot", parent.ID, "bot task")
	if _, err := env.store.CloseTask(ctx, botTask.ID, "done"); err != nil {
		t.Fatal(err)
	}
	parentTC := &toolCtx{engine: env.engine, ctx: ctx, pod: pod, bot: parent, chainID: "p", hop: 1}
	if _, err := env.engine.toolSendToTask(parentTC, map[string]any{"task_id": botTask.ID, "message": "please revise"}); err != nil {
		t.Fatal(err)
	}
	got, _ := env.store.GetBot(ctx, botTask.ID)
	if got.TaskStatus != model.TaskStatusOpen {
		t.Errorf("bot-origin task should be reopened, got %q", got.TaskStatus)
	}
	assertTaskReceivedRevisionNotes(t, env, botTask.ID, "please revise")

	// Case 2: user-origin task explicitly reported by the user.
	userTask := env.addTask("task-user", parent.ID, "user task")
	if _, err := env.engine.CloseTaskWithOptions(ctx, userTask.ID, model.TaskCloseOptions{NotifyParent: true}); err != nil {
		t.Fatal(err)
	}
	if _, err := env.engine.toolSendToTask(parentTC, map[string]any{"task_id": userTask.ID, "message": "one more tweak"}); err != nil {
		t.Fatal(err)
	}
	gotUser, _ := env.store.GetBot(ctx, userTask.ID)
	if gotUser.TaskStatus != model.TaskStatusOpen {
		t.Errorf("reported user-origin task should be reopened, got %q", gotUser.TaskStatus)
	}
	assertTaskReceivedRevisionNotes(t, env, userTask.ID, "one more tweak")

	// Parent logged a reopened event for each.
	pevs := taskEvents(env, parent.ID)
	reopened := 0
	for i := range pevs {
		if pevs[i].Action == model.TaskActionReopened {
			reopened++
		}
	}
	if reopened != 2 {
		t.Errorf("parent should log 2 reopened events, got %d: %+v", reopened, pevs)
	}
}

func assertTaskReceivedRevisionNotes(t *testing.T, env *testEnv, taskID, want string) {
	t.Helper()
	msgs, _ := env.store.ListMessages(context.Background(), taskID, 0, 0)
	for _, m := range msgs {
		if m.EventType == model.EventBotMessage && m.Sender == "parent" && strings.Contains(m.Content, want) {
			return
		}
	}
	t.Fatalf("task %q did not receive parent revision notes %q: %+v", taskID, want, msgs)
}
