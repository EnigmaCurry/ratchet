package actor

import (
	"context"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/EnigmaCurry/ratchet/internal/model"
)

func countAssistant(env *testEnv, botID string) int {
	msgs, _ := env.store.ListMessages(context.Background(), botID, 0, 0)
	n := 0
	for _, m := range msgs {
		if m.Role == "assistant" {
			n++
		}
	}
	return n
}

func TestStartTaskSchemaRequiresTitleAndDescription(t *testing.T) {
	env, _ := newTestEnv(t)
	pod := env.addPod("pod-1", "pod1")
	parent := env.addBot("bot-parent", pod.ID, "parent")
	for _, d := range env.engine.toolDefinitions(pod, parent) {
		if d.Function.Name != "start_task" {
			continue
		}
		req, _ := d.Function.Parameters["required"].([]string)
		if !reflect.DeepEqual(req, []string{"title", "description", "mode"}) {
			t.Fatalf("start_task required = %v, want [title description mode]", req)
		}
		props := d.Function.Parameters["properties"].(map[string]any)
		for name, p := range props {
			if typ := p.(map[string]any)["type"]; typ != "string" {
				t.Errorf("start_task prop %q type = %v, want flat string", name, typ)
			}
		}
		if desc := props["title"].(map[string]any)["description"].(string); !strings.Contains(desc, "Required") {
			t.Errorf("title prop should say it is required: %q", desc)
		}
		modeProp := props["mode"].(map[string]any)
		enumVals, _ := modeProp["enum"].([]string)
		if !reflect.DeepEqual(enumVals, []string{model.TaskModeOneOff, model.TaskModeOpenEnded}) {
			t.Errorf("mode prop enum = %v, want [%s %s]", enumVals, model.TaskModeOneOff, model.TaskModeOpenEnded)
		}
		if desc := modeProp["description"].(string); !strings.Contains(desc, "one_off") || !strings.Contains(desc, "open_ended") {
			t.Errorf("mode prop description should explain one_off and open_ended: %q", desc)
		}
		return
	}
	t.Fatal("start_task not registered")
}

func TestStartTaskRejectsMissingTitleOrDescription(t *testing.T) {
	env, ctx := newTestEnv(t)
	pod := env.addPod("pod-1", "pod1")
	parent := env.addBot("bot-parent", pod.ID, "parent")
	tc := &toolCtx{engine: env.engine, ctx: ctx, pod: pod, bot: parent, chainID: "c", hop: 0}

	if _, err := env.engine.toolStartTask(tc, map[string]any{"title": "   ", "description": "do it", "mode": model.TaskModeOneOff}); err == nil || err.Error() != "title is required" {
		t.Errorf("blank title err = %v, want title is required", err)
	}
	if _, err := env.engine.toolStartTask(tc, map[string]any{"title": "Do it", "description": "  ", "mode": model.TaskModeOneOff}); err == nil || err.Error() != "description is required" {
		t.Errorf("blank description err = %v, want description is required", err)
	}
	if _, err := env.engine.toolStartTask(tc, map[string]any{"title": "Do it", "description": "do it"}); err == nil || !strings.Contains(err.Error(), "mode is required") {
		t.Errorf("missing mode err = %v, want mode is required", err)
	}
	if _, err := env.engine.toolStartTask(tc, map[string]any{"title": "Do it", "description": "do it", "mode": "forever"}); err == nil || !strings.Contains(err.Error(), "invalid mode") {
		t.Errorf("invalid mode err = %v, want invalid mode", err)
	}
	if tasks, _ := env.store.ListTasksByParent(ctx, parent.ID); len(tasks) != 0 {
		t.Errorf("no task should be created on validation failure, got %d", len(tasks))
	}

	out, err := env.engine.toolStartTask(tc, map[string]any{"title": " Do it ", "description": " Do the thing. ", "mode": model.TaskModeOneOff})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out, `title="Do it"`) || !strings.Contains(out, "mode=one_off") {
		t.Errorf("unexpected one_off result %q", out)
	}

	outOpen, err := env.engine.toolStartTask(tc, map[string]any{"title": " Build app ", "description": " Build a web app. ", "mode": model.TaskModeOpenEnded})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(outOpen, `title="Build app"`) || !strings.Contains(outOpen, "mode=open_ended") || !strings.Contains(outOpen, "open-ended") {
		t.Errorf("unexpected open_ended result %q", outOpen)
	}

	tasks, _ := env.store.ListTasksByParent(ctx, parent.ID)
	if len(tasks) != 2 {
		t.Fatalf("expected 2 tasks, got %d", len(tasks))
	}
	if !tasks[0].TaskTitleManual || !tasks[0].TaskDescriptionManual || tasks[0].TaskDescription != "Do the thing." || tasks[0].TaskMode != model.TaskModeOneOff {
		t.Fatalf("bot-created one_off task metadata wrong: %+v", tasks[0])
	}
	if tasks[1].TaskTitle != "Build app" || tasks[1].TaskMode != model.TaskModeOpenEnded || tasks[1].TaskOrigin != model.TaskOriginBot {
		t.Fatalf("bot-created open_ended task metadata wrong: %+v", tasks[1])
	}
}

func TestDisplayTaskTitleFallsBackToTaskSeq(t *testing.T) {
	cases := []struct {
		bot  model.Bot
		want string
	}{
		{model.Bot{TaskTitle: "  Ship it ", TaskSeq: 2, Name: "p--t2"}, "Ship it"},
		{model.Bot{TaskSeq: 3, Name: "p--t3"}, "Task #3"},
		{model.Bot{Name: "p--t0"}, "p--t0"},
	}
	for _, c := range cases {
		if got := displayTaskTitle(c.bot); got != c.want {
			t.Errorf("displayTaskTitle(%+v) = %q, want %q", c.bot, got, c.want)
		}
	}
}

func TestCreateBlankUserTaskDoesNotWakeLLM(t *testing.T) {
	env, ctx := newTestEnv(t)
	pod := env.addPod("pod-1", "pod1")
	parent := env.addBot("bot-parent", pod.ID, "parent")
	ch, unsub := env.hub.Subscribe()
	defer unsub()

	task, err := env.engine.CreateTask(ctx, parent.ID, "  ", "  ", "   ", 0)
	if err != nil {
		t.Fatal(err)
	}
	if task.TaskStatus != model.TaskStatusOpen || task.State != model.BotStateSleeping {
		t.Errorf("blank task should be open+sleeping: %+v", task)
	}
	if task.TaskTitleManual || task.TaskDescriptionManual || task.TaskTitle != "" || task.TaskDescription != "" {
		t.Errorf("blank task must carry no pinned metadata: %+v", task)
	}
	events := drainEvents(t, ch)
	if !containsEventType(events, "bot_created") {
		t.Errorf("bot_created not published")
	}
	evs := taskEvents(env, parent.ID)
	if len(evs) != 1 || evs[0].Action != model.TaskActionStarted || evs[0].Summary != "" || evs[0].TaskTitle != "Task #1" {
		t.Errorf("parent started event wrong: %+v", evs)
	}
	time.Sleep(50 * time.Millisecond)
	if msgs, _ := env.store.ListMessages(ctx, task.ID, 0, 0); len(msgs) != 0 {
		t.Errorf("blank task should have no messages, got %d", len(msgs))
	}
	if env.llm.requestCount() != 0 || env.llm.metaRequestCount() != 0 {
		t.Errorf("blank task must not wake the LLM (turn=%d meta=%d)", env.llm.requestCount(), env.llm.metaRequestCount())
	}
	if _, err := env.store.LookupTaskByChain(ctx, "anything"); err == nil {
		t.Errorf("no task chain should be recorded")
	}
}

func TestCreateTaskTrimsAndPinsSuppliedFields(t *testing.T) {
	env, ctx := newTestEnv(t)
	pod := env.addPod("pod-1", "pod1")
	parent := env.addBot("bot-parent", pod.ID, "parent")

	// Title only: pinned title, blank description, still a blank (no-prompt) task.
	task, err := env.engine.CreateTask(ctx, parent.ID, "  Named  ", " ", "", 0)
	if err != nil {
		t.Fatal(err)
	}
	if task.TaskTitle != "Named" || !task.TaskTitleManual || task.TaskDescriptionManual {
		t.Errorf("title-only task flags wrong: %+v", task)
	}

	// Title + description: both pinned; description becomes the prompt and no
	// metadata inference runs.
	env.llm.byModel[parent.Model] = []model.ChatResponse{{Content: "on it"}}
	task2, err := env.engine.CreateTask(ctx, parent.ID, "Docs", "  Write the docs.  ", "", 0)
	if err != nil {
		t.Fatal(err)
	}
	if !task2.TaskTitleManual || !task2.TaskDescriptionManual || task2.TaskDescription != "Write the docs." {
		t.Errorf("pinned task flags wrong: %+v", task2)
	}
	waitFor(t, func() bool { return countAssistant(env, task2.ID) == 1 }, "task2 turn completed")
	time.Sleep(50 * time.Millisecond)
	if n := env.llm.metaRequestCount(); n != 0 {
		t.Errorf("fully pinned task must not run inference, got %d", n)
	}
	msgs, _ := env.store.ListMessages(ctx, task2.ID, 0, 0)
	if len(msgs) == 0 || !strings.Contains(msgs[0].Content, "Write the docs.") {
		t.Errorf("description should be delivered as the prompt: %+v", msgs)
	}
}

func TestBlankTaskFirstPromptInfersMetadataOnce(t *testing.T) {
	env, ctx := newTestEnv(t)
	pod := env.addPod("pod-1", "pod1")
	parent := env.addBot("bot-parent", pod.ID, "parent")

	task, err := env.engine.CreateTask(ctx, parent.ID, "", "", "", 0)
	if err != nil {
		t.Fatal(err)
	}

	var turnCallsAtMeta int
	env.llm.metaHook = func(ctx context.Context, req model.ChatRequest) error {
		turnCallsAtMeta = env.llm.requestCount()
		return nil
	}
	env.llm.metaResponses = []model.ChatResponse{{Content: "```json\n{\"title\": \"Rust Haiku.\", \"description\": \"Write a haiku about the Rust language.\"}\n```"}}
	env.llm.byModel[parent.Model] = []model.ChatResponse{{Content: "haiku 1"}, {Content: "haiku 2"}}

	if _, err := env.engine.SendUserMessage(ctx, task.ID, "ryan", "write a haiku about <rust> & safety"); err != nil {
		t.Fatal(err)
	}
	waitFor(t, func() bool {
		b, _ := env.store.GetBot(ctx, task.ID)
		return b.TaskTitle != "" && b.TaskDescription != ""
	}, "metadata inferred")

	got, _ := env.store.GetBot(ctx, task.ID)
	if got.TaskTitle != "Rust Haiku" || got.TaskDescription != "Write a haiku about the Rust language." {
		t.Errorf("inferred metadata = %q / %q", got.TaskTitle, got.TaskDescription)
	}
	if got.TaskTitleManual || got.TaskDescriptionManual {
		t.Errorf("inferred metadata must not be pinned: %+v", got)
	}
	if turnCallsAtMeta < 1 {
		t.Errorf("P3 inference must start only after the first P0 turn call was served (turn calls at meta = %d)", turnCallsAtMeta)
	}

	env.llm.mu.Lock()
	req := env.llm.metaRequests[0]
	env.llm.mu.Unlock()
	if req.Priority != model.PriorityCompaction || req.ReasoningEffort != "low" || req.MaxTokens != 512 || req.Tools != nil || req.Model != parent.Model {
		t.Errorf("metadata request config wrong: %+v", req)
	}
	userMsg := req.Messages[len(req.Messages)-1].Content
	if !strings.Contains(userMsg, "write a haiku about <rust> & safety") || strings.Contains(userMsg, "<event") {
		t.Errorf("metadata prompt should carry the unwrapped first prompt: %q", userMsg)
	}

	evs := taskEvents(env, task.ID)
	if len(evs) != 1 || evs[0].Action != model.TaskActionTitled || evs[0].TaskTitle != "Rust Haiku" {
		t.Errorf("titled event wrong: %+v", evs)
	}

	// A later prompt never re-triggers inference.
	waitFor(t, func() bool { return countAssistant(env, task.ID) == 1 }, "first turn done")
	if _, err := env.engine.SendUserMessage(ctx, task.ID, "ryan", "another one"); err != nil {
		t.Fatal(err)
	}
	waitFor(t, func() bool { return countAssistant(env, task.ID) == 2 }, "second turn done")
	time.Sleep(50 * time.Millisecond)
	if n := env.llm.metaRequestCount(); n != 1 {
		t.Errorf("inference must run at most once, got %d", n)
	}
}

func TestSlashTaskPromptInfersTitleAndDescription(t *testing.T) {
	env, ctx := newTestEnv(t)
	pod := env.addPod("pod-1", "pod1")
	parent := env.addBot("bot-parent", pod.ID, "parent")
	env.llm.byModel[parent.Model] = []model.ChatResponse{{Content: "building"}}
	env.llm.metaResponses = []model.ChatResponse{{Content: "Title: Build Docs Site\nDescription: Build and publish the documentation site."}}

	task, err := env.engine.CreateTask(ctx, parent.ID, "", "", "build the docs site", 0)
	if err != nil {
		t.Fatal(err)
	}
	if task.TaskTitleManual || task.TaskDescriptionManual {
		t.Errorf("/task prompt must not pin metadata: %+v", task)
	}
	waitFor(t, func() bool {
		b, _ := env.store.GetBot(ctx, task.ID)
		return b.TaskTitle == "Build Docs Site" && b.TaskDescription == "Build and publish the documentation site."
	}, "metadata inferred from /task prompt")
}

func TestMetadataInferenceRunsWhenFirstTurnCompletesTask(t *testing.T) {
	env, ctx := newTestEnv(t)
	pod := env.addPod("pod-1", "pod1")
	parent := env.addBot("bot-parent", pod.ID, "parent")
	task := env.addBotTask("task-1", parent.ID, "do a thing") // blank title

	env.llm.byModel[parent.Model] = []model.ChatResponse{
		{ToolCalls: []model.ToolCall{toolCall("complete_task", `{"summary":"done"}`)}},
		{Content: "noted"},
	}
	env.llm.metaResponses = []model.ChatResponse{{Content: `{"title":"Do A Thing","description":"ignored"}`}}

	if _, err := env.engine.SendUserMessage(ctx, task.ID, "ryan", "please do it"); err != nil {
		t.Fatal(err)
	}
	waitFor(t, func() bool {
		b, _ := env.store.GetBot(ctx, task.ID)
		return b.TaskStatus == model.TaskStatusClosed && b.TaskTitle == "Do A Thing"
	}, "task completed and titled")
	got, _ := env.store.GetBot(ctx, task.ID)
	if got.TaskDescription != "do a thing" {
		t.Errorf("existing description must not be replaced, got %q", got.TaskDescription)
	}
}

func TestMetadataInferenceManualEditWins(t *testing.T) {
	env, ctx := newTestEnv(t)
	pod := env.addPod("pod-1", "pod1")
	parent := env.addBot("bot-parent", pod.ID, "parent")
	task, err := env.engine.CreateTask(ctx, parent.ID, "", "", "", 0)
	if err != nil {
		t.Fatal(err)
	}
	// The user pins a title while the inference request is in flight.
	env.llm.metaHook = func(context.Context, model.ChatRequest) error {
		_, err := env.store.UpdateTaskMetadata(ctx, task.ID, "Pinned", true, "", false)
		return err
	}
	env.llm.metaResponses = []model.ChatResponse{{Content: `{"title":"Auto","description":"Auto description."}`}}

	ch, unsub := env.hub.Subscribe()
	defer unsub()
	env.engine.inferTaskMetadata(ctx, pod, task, "do stuff")

	got, _ := env.store.GetBot(ctx, task.ID)
	if got.TaskTitle != "Pinned" || !got.TaskTitleManual {
		t.Errorf("manual title must win: %+v", got)
	}
	if got.TaskDescription != "Auto description." {
		t.Errorf("blank, unpinned description should still be inferred: %q", got.TaskDescription)
	}
	if evs := taskEvents(env, task.ID); len(evs) != 0 {
		t.Errorf("no titled event when the title was not changed by inference: %+v", evs)
	}
	if !containsEventType(drainEvents(t, ch), "bot_updated") {
		t.Errorf("description change should publish bot_updated")
	}
}

func TestMetadataInferenceIgnoresUnparseableReply(t *testing.T) {
	env, ctx := newTestEnv(t)
	pod := env.addPod("pod-1", "pod1")
	parent := env.addBot("bot-parent", pod.ID, "parent")
	task, _ := env.engine.CreateTask(ctx, parent.ID, "", "", "", 0)
	env.llm.metaResponses = []model.ChatResponse{{Content: ""}}
	env.engine.inferTaskMetadata(ctx, pod, task, "do stuff")
	got, _ := env.store.GetBot(ctx, task.ID)
	if got.TaskTitle != "" || got.TaskDescription != "" {
		t.Errorf("nothing should be stored: %+v", got)
	}
}

func TestParseTaskMetadata(t *testing.T) {
	long := strings.Repeat("word ", 60)
	cases := []struct {
		raw, title, desc string
	}{
		{`{"title": "Deploy API", "description": "Deploy the API."}`, "Deploy API", "Deploy the API."},
		{"<think>hmm {\"title\":\"x\"}</think>\n{\"title\": \"\\\"Quoted Title!\\\"\", \"description\": \"  spaced   out  \"}", "Quoted Title", "spaced out"},
		{"Title: **Fix Login**\nDescription: Fix the login redirect loop.", "Fix Login", "Fix the login redirect loop."},
		{"just some prose", "", ""},
		{"", "", ""},
	}
	for _, c := range cases {
		title, desc := parseTaskMetadata(c.raw)
		if title != c.title || desc != c.desc {
			t.Errorf("parseTaskMetadata(%q) = %q, %q; want %q, %q", c.raw, title, desc, c.title, c.desc)
		}
	}
	_, desc := parseTaskMetadata(`{"title":"T","description":"` + long + `"}`)
	if n := len([]rune(desc)); n > 160 || !strings.HasSuffix(desc, "…") {
		t.Errorf("long description not capped: %d runes %q", n, desc)
	}
}

func TestUnwrapEventEnvelope(t *testing.T) {
	env := formatEnvelope(model.EventUserMessage, "pod", "ryan", "", "", false, 0, 12, "", "", "", time.Now(), "a <b> & c")
	if got := unwrapEventEnvelope(env); got != "a <b> & c" {
		t.Errorf("unwrap = %q", got)
	}
	if got := unwrapEventEnvelope("plain"); got != "plain" {
		t.Errorf("non-envelope = %q", got)
	}
}

func TestTaskMetadataClaimedOnlyWhenLaunched(t *testing.T) {
	env, ctx := newTestEnv(t)
	pod := env.addPod("pod-1", "pod1")
	parent := env.addBot("bot-parent", pod.ID, "parent")
	task, _ := env.engine.CreateTask(ctx, parent.ID, "", "", "", 0)
	recent := []model.Message{{Role: "user", EventType: model.EventUserMessage, Content: "do stuff"}}

	// Selecting the first prompt does not claim it: a turn cancelled before its
	// first LLM call must not suppress inference on the next attempt.
	if p := env.engine.firstTaskPromptForMetadata(task, nil, recent); p != "do stuff" {
		t.Fatalf("first selection = %q", p)
	}
	if p := env.engine.firstTaskPromptForMetadata(task, nil, recent); p != "do stuff" {
		t.Fatalf("selection after an unlaunched attempt = %q", p)
	}
	// Launching claims it; later selections and launches are no-ops.
	env.engine.spawnTaskMetadataInference(pod, task, "do stuff")
	env.engine.spawnTaskMetadataInference(pod, task, "do stuff")
	waitFor(t, func() bool { return env.llm.metaRequestCount() == 1 }, "one inference launched")
	if p := env.engine.firstTaskPromptForMetadata(task, nil, recent); p != "" {
		t.Fatalf("selection after launch = %q", p)
	}
	time.Sleep(50 * time.Millisecond)
	if n := env.llm.metaRequestCount(); n != 1 {
		t.Fatalf("inference launched %d times, want 1", n)
	}
}
