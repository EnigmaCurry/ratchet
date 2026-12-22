package actor

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/EnigmaCurry/ratchet/internal/compaction"
	"github.com/EnigmaCurry/ratchet/internal/config"
	"github.com/EnigmaCurry/ratchet/internal/llm"
	"github.com/EnigmaCurry/ratchet/internal/model"
	"github.com/EnigmaCurry/ratchet/internal/secrets"
	"github.com/EnigmaCurry/ratchet/internal/store"
	"github.com/EnigmaCurry/ratchet/internal/voicestyle"
)

type recordedStubCall struct {
	Model           string
	ReasoningEffort string
	SystemContent   string
	MaxTokens       int
	HasImage        bool
}

type stubOpenAIEndpoint struct {
	mu      sync.Mutex
	calls   []recordedStubCall
	handler func(body map[string]any, callIdx int) (content string, toolCalls []map[string]any)
	srv     *httptest.Server
}

func newStubOpenAIEndpoint(t *testing.T, handler func(body map[string]any, callIdx int) (string, []map[string]any)) *stubOpenAIEndpoint {
	t.Helper()
	ep := &stubOpenAIEndpoint{handler: handler}
	ep.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body map[string]any
		_ = json.NewDecoder(r.Body).Decode(&body)
		rec := recordedStubCall{}
		rec.Model, _ = body["model"].(string)
		rec.ReasoningEffort, _ = body["reasoning_effort"].(string)
		if mt, ok := body["max_tokens"].(float64); ok {
			rec.MaxTokens = int(mt)
		}
		if msgs, ok := body["messages"].([]any); ok {
			for _, raw := range msgs {
				m, _ := raw.(map[string]any)
				if m["role"] == "system" {
					if s, ok := m["content"].(string); ok {
						rec.SystemContent += s
					}
				}
				if parts, ok := m["content"].([]any); ok {
					for _, p := range parts {
						pm, _ := p.(map[string]any)
						if pm["type"] == "image_url" {
							rec.HasImage = true
						}
					}
				}
			}
		}
		ep.mu.Lock()
		idx := len(ep.calls)
		ep.calls = append(ep.calls, rec)
		fn := ep.handler
		ep.mu.Unlock()

		content := "ok"
		var tcs []map[string]any
		if fn != nil {
			content, tcs = fn(body, idx)
		}
		w.Header().Set("Content-Type", "text/event-stream")
		delta := map[string]any{}
		if content != "" {
			delta["content"] = content
		}
		if len(tcs) > 0 {
			delta["tool_calls"] = tcs
		}
		chunk := map[string]any{
			"choices": []map[string]any{{"index": 0, "delta": delta, "finish_reason": "stop"}},
			"usage":   map[string]any{"prompt_tokens": 120, "completion_tokens": 30},
		}
		if len(tcs) > 0 {
			chunk["choices"].([]map[string]any)[0]["finish_reason"] = "tool_calls"
		}
		b, _ := json.Marshal(chunk)
		_, _ = w.Write([]byte("data: " + string(b) + "\n\ndata: [DONE]\n\n"))
	}))
	t.Cleanup(ep.srv.Close)
	return ep
}

func (e *stubOpenAIEndpoint) snapshotCalls() []recordedStubCall {
	e.mu.Lock()
	defer e.mu.Unlock()
	out := make([]recordedStubCall, len(e.calls))
	copy(out, e.calls)
	return out
}

func waitUntil(t *testing.T, timeout time.Duration, desc string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if cond() {
			return
		}
		time.Sleep(15 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for: %s", desc)
}

func TestActorTaskModelsRoutingAttributionTitleCompactionVoiceAndFallback(t *testing.T) {
	ctx := context.Background()
	tmp := t.TempDir()
	st, err := store.Open(filepath.Join(tmp, "actor-tm.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	sealer := secrets.NewFileSealer(filepath.Join(tmp, "secrets.key"))
	admin, err := st.CreateUser(ctx, model.User{ID: "u-admin", Username: "admin", Role: model.UserRoleAdmin})
	if err != nil {
		t.Fatal(err)
	}

	stubA := newStubOpenAIEndpoint(t, func(body map[string]any, _ int) (string, []map[string]any) {
		// Detect task title metadata call.
		if msgs, ok := body["messages"].([]any); ok && len(msgs) > 0 {
			if m0, _ := msgs[0].(map[string]any); m0 != nil {
				if sc, _ := m0["content"].(string); strings.Contains(sc, "You name tasks.") {
					return `{"title":"Audit build","description":"Check build scripts"}`, nil
				}
			}
		}
		return "reply from model A", nil
	})
	stubB := newStubOpenAIEndpoint(t, func(body map[string]any, _ int) (string, []map[string]any) {
		return "reply from model B", nil
	})

	cfg := config.Config{DefaultContextTokens: 262144, CompactHighPct: 80, CompactLowPct: 50, MaxBotHops: 4}
	router := llm.NewRouter(st, sealer, cfg)
	defer router.Close()

	epA, _ := st.CreateLLMEndpoint(ctx, model.LLMEndpoint{OwnerUserID: admin.ID, Name: "EP-A", BaseURL: stubA.srv.URL + "/v1", Enabled: true})
	epB, _ := st.CreateLLMEndpoint(ctx, model.LLMEndpoint{OwnerUserID: admin.ID, Name: "EP-B", BaseURL: stubB.srv.URL + "/v1", Enabled: true})
	mA, _ := st.CreateLLMModel(ctx, model.LLMModel{
		EndpointID: epA.ID, OwnerUserID: admin.ID, ModelID: "model-a", DisplayName: "Model A",
		ContextWindow: 262144, MaxTokens: 8192, SupportsTools: true, SupportsVision: true, DefaultReasoningEffort: "high", Enabled: true,
	})
	mB, _ := st.CreateLLMModel(ctx, model.LLMModel{
		EndpointID: epB.ID, OwnerUserID: admin.ID, ModelID: "model-b", DisplayName: "Model B",
		ContextWindow: 32768, MaxTokens: 4096, SupportsTools: true, SupportsVision: false, DefaultReasoningEffort: "low", Enabled: true,
	})

	pod, _ := st.CreatePod(ctx, model.Pod{OwnerUserID: admin.ID, CreatedBy: admin.ID, Slug: "work"})
	parent, _ := st.CreateBot(ctx, model.Bot{
		PodID:           pod.ID,
		Name:            "coder",
		LLMModelID:      mA.ID,
		TaskLLMModelID:  mB.ID,
		ReasoningEffort: "high",
		ContextWindow:   0,
	})
	sb := newFakeSandbox()
	_ = st.SaveCachedMemory(ctx, parent.ID, "# Memory\nKeep builds green.")
	hub := NewEventHub()
	comp := compaction.NewCompactor(st, router, 80, 50, 262144)
	eng := NewEngine(Deps{
		Cfg: cfg, Store: st, Sandbox: sb, LLM: router, Compactor: comp, Hub: hub, Logs: NewLogBuffer(50, hub),
	})
	runCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	if err := eng.Start(runCtx); err != nil {
		t.Fatal(err)
	}

	// 1. Parent turn runs on Model A (reasoning_effort="high").
	if _, err := eng.SendUserMessage(ctx, parent.ID, "admin", "SECRET_PARENT_CONTEXT hello parent"); err != nil {
		t.Fatal(err)
	}
	waitUntil(t, 3*time.Second, "parent turn completes", func() bool {
		b, _ := st.GetBot(ctx, parent.ID)
		return b.State == model.BotStateSleeping && len(stubA.snapshotCalls()) >= 1
	})
	if c := stubA.snapshotCalls()[0]; c.Model != "model-a" || c.ReasoningEffort != "high" {
		t.Fatalf("parent call mismatch: %+v", c)
	}

	// 2. Task inheriting parent.TaskLLMModelID runs on Model B (32k window, effort="low");
	//    Title inference MUST stay on Model A; cross-endpoint snapshot suppressed; MEMORY.md present!
	task, err := eng.CreateTaskWithOptions(ctx, parent.ID, model.TaskCreateRequest{
		Prompt: "audit the build scripts",
	}, 0)
	if err != nil {
		t.Fatal(err)
	}
	if task.TaskContextSnapshot != "" {
		t.Fatalf("cross-endpoint task should not have captured parent snapshot, got %q", task.TaskContextSnapshot)
	}
	waitUntil(t, 4*time.Second, "task turn + title inference complete", func() bool {
		b, _ := st.GetBot(ctx, task.ID)
		return b.State == model.BotStateSleeping && b.TaskTitle == "Audit build" && len(stubB.snapshotCalls()) >= 1
	})
	bCalls := stubB.snapshotCalls()
	if bCalls[0].Model != "model-b" || bCalls[0].ReasoningEffort != "low" {
		t.Fatalf("task turn call mismatch: %+v", bCalls[0])
	}
	if strings.Contains(bCalls[0].SystemContent, "SECRET_PARENT_CONTEXT") || strings.Contains(bCalls[0].SystemContent, "Frozen Context Snapshot") {
		t.Fatalf("cross-endpoint task leaked parent snapshot in system prompt")
	}
	if !strings.Contains(bCalls[0].SystemContent, "Keep builds green.") {
		t.Fatalf("cross-endpoint task should still include MEMORY.md in system prompt")
	}
	if live, ok := eng.LiveState(task.ID); !ok || live.ContextUsage == nil || live.ContextUsage.Window != 32768 {
		t.Fatalf("task context pie window = %+v, want 32768 from Model B", live.ContextUsage)
	}
	// Title inference must have hit Stub A (Model A), NOT Stub B!
	if len(stubA.snapshotCalls()) < 2 || stubA.snapshotCalls()[1].Model != "model-a" {
		t.Fatalf("expected title inference on stub A (model-a), stubA calls=%+v", stubA.snapshotCalls())
	}

	// 3. Task compaction runs on Model B (and respects MaxTokensCeiling=4096).
	cp, err := eng.CompactBot(ctx, task.ID)
	if err != nil || cp == nil {
		t.Fatalf("CompactBot(task): cp=%+v err=%v", cp, err)
	}
	bCallsAfterComp := stubB.snapshotCalls()
	if len(bCallsAfterComp) < 2 || bCallsAfterComp[len(bCallsAfterComp)-1].Model != "model-b" {
		t.Fatalf("expected task compaction on model-b, got %+v", bCallsAfterComp)
	}
	if bCallsAfterComp[len(bCallsAfterComp)-1].MaxTokens > 4096 {
		t.Fatalf("compaction MaxTokens=%d exceeded model-b ceiling 4096", bCallsAfterComp[len(bCallsAfterComp)-1].MaxTokens)
	}

	// 4. Task voice summary runs on Model B.
	effTask := eng.effectiveBot(ctx, task)
	_ = eng.summarizeForFallbackSpeech(ctx, pod, effTask, voicestyle.Resolve(voicestyle.Default, ""), strings.Repeat("Long output text. ", 40))
	bCallsAfterVoice := stubB.snapshotCalls()
	if len(bCallsAfterVoice) < 3 || bCallsAfterVoice[len(bCallsAfterVoice)-1].Model != "model-b" {
		t.Fatalf("expected task voice summary on model-b, got %+v", bCallsAfterVoice)
	}

	// 5. Disable Model B mid-task -> turn falls back to Model A + emits EXACTLY ONE notice.
	mBDisabled := mB
	mBDisabled.Enabled = false
	if _, err := st.UpdateLLMModel(ctx, mBDisabled); err != nil {
		t.Fatal(err)
	}
	aBefore := len(stubA.snapshotCalls())
	if _, err := eng.SendUserMessage(ctx, task.ID, "admin", "turn after disable 1"); err != nil {
		t.Fatal(err)
	}
	waitUntil(t, 3*time.Second, "fallback turn 1 completes", func() bool {
		b, _ := st.GetBot(ctx, task.ID)
		return b.State == model.BotStateSleeping && len(stubA.snapshotCalls()) > aBefore
	})
	countSystemNotices := func() int {
		msgs, _ := st.ListMessages(ctx, task.ID, 0, 50)
		n := 0
		for _, m := range msgs {
			if m.Role == "system" && m.EventType == model.EventSystemNotice && strings.Contains(m.Content, "falling back to parent") {
				n++
			}
		}
		return n
	}
	if got := countSystemNotices(); got != 1 {
		t.Fatalf("expected 1 fallback notice after first fallback turn, got %d", got)
	}

	// Turn 2 while still disabled -> still runs on Model A, NO duplicate notice!
	aBefore2 := len(stubA.snapshotCalls())
	if _, err := eng.SendUserMessage(ctx, task.ID, "admin", "turn after disable 2"); err != nil {
		t.Fatal(err)
	}
	waitUntil(t, 3*time.Second, "fallback turn 2 completes", func() bool {
		b, _ := st.GetBot(ctx, task.ID)
		return b.State == model.BotStateSleeping && len(stubA.snapshotCalls()) > aBefore2
	})
	if got := countSystemNotices(); got != 1 {
		t.Fatalf("expected still 1 fallback notice (deduped), got %d", got)
	}

	// Re-enable Model B -> task runs on Model B again and clears noticed key!
	mBDisabled.Enabled = true
	if _, err := st.UpdateLLMModel(ctx, mBDisabled); err != nil {
		t.Fatal(err)
	}
	bBeforeRec := len(stubB.snapshotCalls())
	if _, err := eng.SendUserMessage(ctx, task.ID, "admin", "turn after recovery"); err != nil {
		t.Fatal(err)
	}
	waitUntil(t, 3*time.Second, "recovery turn completes on Model B", func() bool {
		b, _ := st.GetBot(ctx, task.ID)
		return b.State == model.BotStateSleeping && len(stubB.snapshotCalls()) > bBeforeRec
	})
	refreshedTask, _ := st.GetBot(ctx, task.ID)
	if refreshedTask.TaskFallbackNoticedKey != "" {
		t.Fatalf("expected TaskFallbackNoticedKey cleared on recovery, got %q", refreshedTask.TaskFallbackNoticedKey)
	}

	// Disable Model B a second time -> emits a 2nd notice!
	mBDisabled.Enabled = false
	if _, err := st.UpdateLLMModel(ctx, mBDisabled); err != nil {
		t.Fatal(err)
	}
	aBefore3 := len(stubA.snapshotCalls())
	if _, err := eng.SendUserMessage(ctx, task.ID, "admin", "turn after second disable"); err != nil {
		t.Fatal(err)
	}
	waitUntil(t, 3*time.Second, "second fallback completes", func() bool {
		b, _ := st.GetBot(ctx, task.ID)
		return b.State == model.BotStateSleeping && len(stubA.snapshotCalls()) > aBefore3
	})
	if got := countSystemNotices(); got != 2 {
		t.Fatalf("expected 2 fallback notices after recovery + second disable, got %d", got)
	}

	// 6. Verify usage ledger attribution: flush and inspect exact rows!
	if err := router.FlushUsage(ctx); err != nil {
		t.Fatal(err)
	}
	rep, err := st.QueryUserLLMUsage(ctx, model.LLMUsageQuery{SpenderUserID: admin.ID})
	if err != nil {
		t.Fatal(err)
	}
	// Check purposes recorded: turn, task_title, compaction, voice_summary.
	seenPurpose := map[string]int64{}
	for _, p := range rep.ByPurpose {
		seenPurpose[p.Purpose] = p.Calls
	}
	for _, wantP := range []string{model.UsagePurposeTurn, model.UsagePurposeTaskTitle, model.UsagePurposeCompaction, model.UsagePurposeVoiceSummary} {
		if seenPurpose[wantP] == 0 {
			t.Fatalf("missing usage ledger rows for purpose %q; got %+v", wantP, seenPurpose)
		}
	}
	// Both mA (parent turns, title, fallback turns) and mB (task turns, compaction, voice summary) must have calls recorded.
	seenModel := map[string]int64{}
	for _, m := range rep.ByModel {
		seenModel[m.LLMModelID] = m.Calls
	}
	if seenModel[mA.ID] < 4 || seenModel[mB.ID] < 4 {
		t.Fatalf("expected usage attributed to both mA (%d) and mB (%d), got %+v", seenModel[mA.ID], seenModel[mB.ID], seenModel)
	}
}

func TestActorTaskCrossEndpointToolsAndSnapshotSuppressionOnLiveSwitch(t *testing.T) {
	ctx := context.Background()
	tmp := t.TempDir()
	st, err := store.Open(filepath.Join(tmp, "actor-cross.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	sealer := secrets.NewFileSealer(filepath.Join(tmp, "secrets.key"))
	admin, _ := st.CreateUser(ctx, model.User{ID: "u-admin", Username: "admin", Role: model.UserRoleAdmin})

	stubA := newStubOpenAIEndpoint(t, nil)
	stubB := newStubOpenAIEndpoint(t, nil)
	cfg := config.Config{DefaultContextTokens: 65536, CompactHighPct: 80, CompactLowPct: 50, MaxBotHops: 4}
	router := llm.NewRouter(st, sealer, cfg)
	defer router.Close()

	epA, _ := st.CreateLLMEndpoint(ctx, model.LLMEndpoint{OwnerUserID: admin.ID, Name: "EP-A", BaseURL: stubA.srv.URL + "/v1", Enabled: true})
	epB, _ := st.CreateLLMEndpoint(ctx, model.LLMEndpoint{OwnerUserID: admin.ID, Name: "EP-B", BaseURL: stubB.srv.URL + "/v1", Enabled: true})
	mA, _ := st.CreateLLMModel(ctx, model.LLMModel{EndpointID: epA.ID, OwnerUserID: admin.ID, ModelID: "m-a", SupportsTools: true, Enabled: true})
	mB, _ := st.CreateLLMModel(ctx, model.LLMModel{EndpointID: epB.ID, OwnerUserID: admin.ID, ModelID: "m-b", SupportsTools: true, Enabled: true})

	pod, _ := st.CreatePod(ctx, model.Pod{OwnerUserID: admin.ID, CreatedBy: admin.ID, Slug: "work"})
	parent, _ := st.CreateBot(ctx, model.Bot{PodID: pod.ID, Name: "coder", LLMModelID: mA.ID})
	_, _ = st.AppendMessage(ctx, model.Message{BotID: parent.ID, PodID: pod.ID, Role: "user", EventType: model.EventUserMessage, Content: "PRIVATE_PARENT_MSG"})

	eng := NewEngine(Deps{Cfg: cfg, Store: st, Sandbox: newFakeSandbox(), LLM: router, Hub: NewEventHub()})

	// Create task while inheriting parent (same endpoint) -> snapshot IS captured.
	task1, err := eng.CreateTaskWithOptions(ctx, parent.ID, model.TaskCreateRequest{Title: "Task 1"}, 0)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(task1.TaskContextSnapshot, "PRIVATE_PARENT_MSG") {
		t.Fatalf("same-endpoint task should capture parent snapshot, got %q", task1.TaskContextSnapshot)
	}
	sibling, err := eng.CreateTaskWithOptions(ctx, parent.ID, model.TaskCreateRequest{Title: "Sibling"}, 0)
	if err != nil {
		t.Fatal(err)
	}
	_, _ = st.AppendMessage(ctx, model.Message{BotID: sibling.ID, PodID: pod.ID, Role: "user", EventType: model.EventUserMessage, Content: "SIBLING_SECRET"})

	// Live-switch parent.TaskLLMModelID to mB (Endpoint B) with TaskShareParentContext=false!
	parent.TaskLLMModelID = mB.ID
	if _, err := st.UpdateBot(ctx, parent); err != nil {
		t.Fatal(err)
	}

	effTask1 := eng.effectiveBot(ctx, task1)
	prefix, err := eng.buildSystemPrefix(ctx, pod, effTask1)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(prefix, "PRIVATE_PARENT_MSG") || strings.Contains(prefix, "Frozen Context Snapshot") {
		t.Fatalf("snapshot must be suppressed at prompt assembly after live switch to cross-endpoint model")
	}

	// Tools: read_parent_history, list_tasks, and sibling read_task MUST return legible refusals.
	tc := &toolCtx{engine: eng, ctx: ctx, pod: pod, bot: effTask1}
	if res, err := eng.toolReadParentHistory(tc, map[string]any{}); err != nil || !strings.HasPrefix(res, "Refused:") {
		t.Fatalf("read_parent_history = (%q, %v), want Refused", res, err)
	}
	if res, err := eng.toolListTasks(tc, map[string]any{}); err != nil || !strings.HasPrefix(res, "Refused:") {
		t.Fatalf("list_tasks = (%q, %v), want Refused", res, err)
	}
	if res, err := eng.toolReadTask(tc, map[string]any{"task_id": sibling.ID}); err != nil || !strings.HasPrefix(res, "Refused:") {
		t.Fatalf("sibling read_task = (%q, %v), want Refused", res, err)
	}
	// Reading own task transcript is NOT refused.
	if res, err := eng.toolReadTask(tc, map[string]any{"task_id": task1.ID}); err != nil || strings.HasPrefix(res, "Refused:") {
		t.Fatalf("own read_task = (%q, %v), should be allowed", res, err)
	}

	// Opt-in enabled -> snapshot and tools are allowed!
	parent.TaskShareParentContext = true
	if _, err := st.UpdateBot(ctx, parent); err != nil {
		t.Fatal(err)
	}
	effTask1OptIn := eng.effectiveBot(ctx, task1)
	prefixOptIn, err := eng.buildSystemPrefix(ctx, pod, effTask1OptIn)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(prefixOptIn, "PRIVATE_PARENT_MSG") {
		t.Fatalf("snapshot should be included when TaskShareParentContext=true")
	}
	tcOptIn := &toolCtx{engine: eng, ctx: ctx, pod: pod, bot: effTask1OptIn}
	if res, err := eng.toolReadParentHistory(tcOptIn, map[string]any{}); err != nil || !strings.Contains(res, "PRIVATE_PARENT_MSG") {
		t.Fatalf("read_parent_history with opt-in = (%q, %v), want parent msg", res, err)
	}
	if res, err := eng.toolListTasks(tcOptIn, map[string]any{}); err != nil || strings.HasPrefix(res, "Refused:") {
		t.Fatalf("list_tasks with opt-in = (%q, %v), want task list", res, err)
	}
}

func TestActorPreTurnOverflowCompactsOrEmitsLegibleError(t *testing.T) {
	ctx := context.Background()
	tmp := t.TempDir()
	st, err := store.Open(filepath.Join(tmp, "actor-overflow.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	sealer := secrets.NewFileSealer(filepath.Join(tmp, "secrets.key"))
	admin, _ := st.CreateUser(ctx, model.User{ID: "u-admin", Username: "admin", Role: model.UserRoleAdmin})

	stub := newStubOpenAIEndpoint(t, func(body map[string]any, _ int) (string, []map[string]any) {
		return "compact summary or answer", nil
	})
	cfg := config.Config{DefaultContextTokens: 65536, CompactHighPct: 80, CompactLowPct: 50, MaxBotHops: 4}
	router := llm.NewRouter(st, sealer, cfg)
	defer router.Close()

	ep, _ := st.CreateLLMEndpoint(ctx, model.LLMEndpoint{OwnerUserID: admin.ID, Name: "EP", BaseURL: stub.srv.URL + "/v1", Enabled: true})
	// Tiny window (512 tokens) that cannot even fit system prefix + tools!
	mTiny, _ := st.CreateLLMModel(ctx, model.LLMModel{
		EndpointID: ep.ID, OwnerUserID: admin.ID, ModelID: "tiny", ContextWindow: 512, MaxTokens: 128, SupportsTools: true, Enabled: true,
	})
	// Medium window (20000 tokens -> prompt budget = 18000) where old history overflows unless compacted first.
	mMed, _ := st.CreateLLMModel(ctx, model.LLMModel{
		EndpointID: ep.ID, OwnerUserID: admin.ID, ModelID: "med", ContextWindow: 20000, MaxTokens: 2000, SupportsTools: true, Enabled: true,
	})
	pod, _ := st.CreatePod(ctx, model.Pod{OwnerUserID: admin.ID, CreatedBy: admin.ID, Slug: "work"})
	parent, _ := st.CreateBot(ctx, model.Bot{PodID: pod.ID, Name: "coder", LLMModelID: mMed.ID})
	task, _ := st.CreateTask(ctx, model.Bot{PodID: pod.ID, ParentBotID: parent.ID, TaskTitle: "Overflow test"})

	hub := NewEventHub()
	comp := compaction.NewCompactor(st, router, 80, 50, 65536)
	eng := NewEngine(Deps{Cfg: cfg, Store: st, Sandbox: newFakeSandbox(), LLM: router, Compactor: comp, Hub: hub, Logs: NewLogBuffer(50, hub)})
	runCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	if err := eng.Start(runCtx); err != nil {
		t.Fatal(err)
	}

	// Seed large prior history (~11k tokens) on the task as if it previously ran on a 256k model.
	bigBlock := strings.Repeat("historical detail text ", 2000)
	_, _ = st.AppendMessage(ctx, model.Message{BotID: task.ID, PodID: pod.ID, Role: "user", EventType: model.EventUserMessage, Content: bigBlock})
	_, _ = st.AppendMessage(ctx, model.Message{BotID: task.ID, PodID: pod.ID, Role: "assistant", EventType: model.EventAssistant, Content: bigBlock})

	// Case 1: Live-switched to mMed (12k window). Pre-turn check compacts old history FIRST, then answers!
	if _, err := eng.SendUserMessage(ctx, task.ID, "admin", "short follow-up"); err != nil {
		t.Fatal(err)
	}
	waitUntil(t, 4*time.Second, "pre-turn compaction + reply completes", func() bool {
		b, _ := st.GetBot(ctx, task.ID)
		return b.State == model.BotStateSleeping && b.ActiveCheckpointID != "" && len(stub.snapshotCalls()) >= 2
	})
	gotTask, _ := st.GetBot(ctx, task.ID)
	if gotTask.ActiveCheckpointID == "" {
		t.Fatalf("expected pre-turn compaction to create a checkpoint before calling LLM")
	}

	// Case 2: Switch parent.TaskLLMModelID to mTiny (512 tokens — cannot fit even after compaction).
	// Must emit a legible error notice and NOT send the turn to the provider!
	parent.TaskLLMModelID = mTiny.ID
	if _, err := st.UpdateBot(ctx, parent); err != nil {
		t.Fatal(err)
	}
	callsBeforeTiny := len(stub.snapshotCalls())
	if _, err := eng.SendUserMessage(ctx, task.ID, "admin", "impossible prompt"); err != nil {
		t.Fatal(err)
	}
	waitUntil(t, 3*time.Second, "overflow error notice emitted", func() bool {
		msgs, _ := st.ListMessages(ctx, task.ID, 0, 50)
		for i := len(msgs) - 1; i >= 0; i-- {
			if msgs[i].EventType == model.EventErrorNotice && strings.Contains(msgs[i].Content, "Context exceeds model window") {
				return true
			}
		}
		return false
	})
	// Check that no chat turn call was sent to mTiny (at most 1 compaction attempt may run, never a chat turn loop).
	for _, c := range stub.snapshotCalls()[callsBeforeTiny:] {
		if strings.Contains(c.SystemContent, "Current Task") {
			t.Fatalf("turn prompt should NOT have been sent to mTiny on overflow: %+v", c)
		}
	}
}

func TestActorTaskBudgetExhaustedDoesNotFallbackToParent(t *testing.T) {
	ctx := context.Background()
	tmp := t.TempDir()
	st, err := store.Open(filepath.Join(tmp, "actor-budget.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	sealer := secrets.NewFileSealer(filepath.Join(tmp, "secrets.key"))
	admin, _ := st.CreateUser(ctx, model.User{ID: "u-admin", Username: "admin", Role: model.UserRoleAdmin})

	stubA := newStubOpenAIEndpoint(t, nil)
	stubB := newStubOpenAIEndpoint(t, nil)
	cfg := config.Config{DefaultContextTokens: 65536, CompactHighPct: 80, CompactLowPct: 50, MaxBotHops: 4}
	router := llm.NewRouter(st, sealer, cfg)
	defer router.Close()

	epA, _ := st.CreateLLMEndpoint(ctx, model.LLMEndpoint{OwnerUserID: admin.ID, Name: "EP-A", BaseURL: stubA.srv.URL + "/v1", Enabled: true})
	epB, _ := st.CreateLLMEndpoint(ctx, model.LLMEndpoint{OwnerUserID: admin.ID, Name: "EP-B", BaseURL: stubB.srv.URL + "/v1", Enabled: true})
	mA, _ := st.CreateLLMModel(ctx, model.LLMModel{EndpointID: epA.ID, OwnerUserID: admin.ID, ModelID: "m-a", SupportsTools: true, Enabled: true})
	mB, _ := st.CreateLLMModel(ctx, model.LLMModel{EndpointID: epB.ID, OwnerUserID: admin.ID, ModelID: "m-b", DisplayName: "Model B", SupportsTools: true, Enabled: true})

	router.SetBudgetChecker(func(_ context.Context, _ string, target *model.LLMTarget) error {
		if target.ModelRowID == mB.ID {
			return &model.GrantBudgetExceededError{ModelRowID: mB.ID, ModelLabel: target.DisplayName, Reason: "token budget exhausted"}
		}
		return nil
	})

	pod, _ := st.CreatePod(ctx, model.Pod{OwnerUserID: admin.ID, CreatedBy: admin.ID, Slug: "work"})
	parent, _ := st.CreateBot(ctx, model.Bot{PodID: pod.ID, Name: "coder", LLMModelID: mA.ID})
	task, _ := st.CreateTask(ctx, model.Bot{PodID: pod.ID, ParentBotID: parent.ID, LLMModelID: mB.ID, TaskTitle: "Budgeted"})

	hub := NewEventHub()
	eng := NewEngine(Deps{Cfg: cfg, Store: st, Sandbox: newFakeSandbox(), LLM: router, Compactor: compaction.NewCompactor(st, router, 80, 50, 65536), Hub: hub, Logs: NewLogBuffer(50, hub)})
	runCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	if err := eng.Start(runCtx); err != nil {
		t.Fatal(err)
	}

	if _, err := eng.SendUserMessage(ctx, task.ID, "admin", "do work"); err != nil {
		t.Fatal(err)
	}
	waitUntil(t, 3*time.Second, "budget exhausted error notice emitted", func() bool {
		msgs, _ := st.ListMessages(ctx, task.ID, 0, 20)
		for _, m := range msgs {
			if m.EventType == model.EventErrorNotice && strings.Contains(m.Content, "Model budget exhausted") {
				return true
			}
		}
		return false
	})
	if len(stubA.snapshotCalls()) != 0 || len(stubB.snapshotCalls()) != 0 {
		t.Fatalf("expected 0 calls to both parent and task endpoints on budget exhaustion; got A=%d B=%d", len(stubA.snapshotCalls()), len(stubB.snapshotCalls()))
	}
}

func TestActorTaskMidTurnBeforeDispatchRevocationFallbackAndVisionAttribution(t *testing.T) {
	ctx := context.Background()
	tmp := t.TempDir()
	st, err := store.Open(filepath.Join(tmp, "actor-midturn.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	sealer := secrets.NewFileSealer(filepath.Join(tmp, "secrets.key"))
	admin, _ := st.CreateUser(ctx, model.User{ID: "u-admin", Username: "admin", Role: model.UserRoleAdmin})

	stubA := newStubOpenAIEndpoint(t, func(body map[string]any, _ int) (string, []map[string]any) {
		return "fallback reply from A", nil
	})
	// Endpoint B blocks its first request (the blocker) until we disable mB,
	// so the task's request is already queued in Endpoint B's SFQ with a
	// resolved target when mB is disabled -> verifyTargetBeforeDispatch rejects
	// it and runTurn falls back cleanly to Model A with 1 notice!
	blockerStarted := make(chan struct{})
	releaseBlocker := make(chan struct{})
	var bMu sync.Mutex
	var bCalls int
	srvB := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		bMu.Lock()
		bCalls++
		idx := bCalls
		bMu.Unlock()
		if idx == 1 {
			close(blockerStarted)
			<-releaseBlocker
		}
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = w.Write([]byte("data: {\"choices\":[{\"delta\":{\"content\":\"from B\"},\"finish_reason\":\"stop\"}],\"usage\":{\"prompt_tokens\":50,\"completion_tokens\":10}}\n\ndata: [DONE]\n\n"))
	}))
	defer srvB.Close()

	cfg := config.Config{DefaultContextTokens: 65536, CompactHighPct: 80, CompactLowPct: 50, MaxBotHops: 4}
	router := llm.NewRouter(st, sealer, cfg)
	defer router.Close()

	epA, _ := st.CreateLLMEndpoint(ctx, model.LLMEndpoint{OwnerUserID: admin.ID, Name: "EP-A", BaseURL: stubA.srv.URL + "/v1", Enabled: true})
	epB, _ := st.CreateLLMEndpoint(ctx, model.LLMEndpoint{OwnerUserID: admin.ID, Name: "EP-B", BaseURL: srvB.URL + "/v1", MaxConcurrent: 1, Enabled: true})
	mA, _ := st.CreateLLMModel(ctx, model.LLMModel{
		EndpointID: epA.ID, OwnerUserID: admin.ID, ModelID: "m-a", DisplayName: "Model A",
		SupportsTools: true, SupportsVision: true, Enabled: true,
	})
	mB, _ := st.CreateLLMModel(ctx, model.LLMModel{
		EndpointID: epB.ID, OwnerUserID: admin.ID, ModelID: "m-b", DisplayName: "Model B",
		SupportsTools: true, SupportsVision: false, Enabled: true,
	})

	pod, _ := st.CreatePod(ctx, model.Pod{OwnerUserID: admin.ID, CreatedBy: admin.ID, Slug: "work"})
	parent, _ := st.CreateBot(ctx, model.Bot{PodID: pod.ID, Name: "coder", LLMModelID: mA.ID})
	blockerBot, _ := st.CreateBot(ctx, model.Bot{PodID: pod.ID, Name: "blocker", LLMModelID: mB.ID})
	task, _ := st.CreateTask(ctx, model.Bot{PodID: pod.ID, ParentBotID: parent.ID, LLMModelID: mB.ID, TaskTitle: "Queued revocation"})

	hub := NewEventHub()
	eng := NewEngine(Deps{Cfg: cfg, Store: st, Sandbox: newFakeSandbox(), LLM: router, Compactor: compaction.NewCompactor(st, router, 80, 50, 65536), Hub: hub, Logs: NewLogBuffer(50, hub)})
	runCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	if err := eng.Start(runCtx); err != nil {
		t.Fatal(err)
	}

	// 1. Occupy Endpoint B's single concurrency slot with blockerBot.
	if _, err := eng.SendUserMessage(ctx, blockerBot.ID, "admin", "hold slot"); err != nil {
		t.Fatal(err)
	}
	<-blockerStarted

	// 2. Start the task turn: it resolves mB while mB is still enabled, then
	//    blocks waiting in Endpoint B's SFQ.
	if _, err := eng.SendUserMessage(ctx, task.ID, "admin", "run while queued"); err != nil {
		t.Fatal(err)
	}
	time.Sleep(150 * time.Millisecond)

	// 3. Disable mB BEFORE releasing blockerBot -> task's queued call hits
	//    verifyTargetBeforeDispatch -> returns ErrBotModelUnavailable -> runTurn
	//    retries onto parent's Model A + emits 1 notice instead of failing!
	mBOff := mB
	mBOff.Enabled = false
	if _, err := st.UpdateLLMModel(ctx, mBOff); err != nil {
		t.Fatal(err)
	}
	close(releaseBlocker)

	waitUntil(t, 4*time.Second, "mid-turn fallback completes on Model A", func() bool {
		b, _ := st.GetBot(ctx, task.ID)
		return b.State == model.BotStateSleeping && len(stubA.snapshotCalls()) >= 1
	})
	msgs, _ := st.ListMessages(ctx, task.ID, 0, 20)
	var sawFallbackNotice, sawReply, sawError bool
	for _, m := range msgs {
		if m.Role == "system" && m.EventType == model.EventSystemNotice && strings.Contains(m.Content, "falling back to parent") {
			sawFallbackNotice = true
		}
		if m.Role == "assistant" && strings.Contains(m.Content, "fallback reply from A") {
			sawReply = true
		}
		if m.EventType == model.EventErrorNotice {
			sawError = true
		}
	}
	if !sawFallbackNotice || !sawReply || sawError {
		t.Fatalf("mid-turn beforeDispatch fallback mismatch: notice=%v reply=%v error=%v msgs=%+v", sawFallbackNotice, sawReply, sawError, msgs)
	}
	bMu.Lock()
	gotBCalls := bCalls
	bMu.Unlock()
	if gotBCalls != 1 {
		t.Fatalf("expected task call NOT to hit revoked Endpoint B (only blocker call = 1), got %d", gotBCalls)
	}

	// 4. Verify task vision attribution (task model lacks vision -> falls back to parent's vision model mA, attributed to mA with BotID=parent, TaskID=task).
	mBOff.Enabled = true
	_, _ = st.UpdateLLMModel(ctx, mBOff)
	effTask := eng.effectiveBot(ctx, task)
	opts := eng.goldeneyeAlignOptions(ctx, pod, effTask, "", "")
	if opts.FallbackVision == nil {
		t.Fatalf("expected non-nil FallbackVision for task")
	}
	if _, err := opts.FallbackVision(ctx, []byte("png"), "inspect"); err != nil {
		t.Fatalf("FallbackVision(task): %v", err)
	}
	if err := router.FlushUsage(ctx); err != nil {
		t.Fatal(err)
	}
	rep, err := st.QueryUserLLMUsage(ctx, model.LLMUsageQuery{SpenderUserID: admin.ID})
	if err != nil {
		t.Fatal(err)
	}
	var sawVision bool
	for _, p := range rep.ByPurpose {
		if p.Purpose == model.UsagePurposeVision && p.Calls >= 1 {
			sawVision = true
		}
	}
	if !sawVision {
		t.Fatalf("expected vision usage row recorded for task, got %+v", rep.ByPurpose)
	}
}
