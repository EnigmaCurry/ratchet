package actor

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/EnigmaCurry/ratchet/internal/compaction"
	"github.com/EnigmaCurry/ratchet/internal/config"
	"github.com/EnigmaCurry/ratchet/internal/llm"
	"github.com/EnigmaCurry/ratchet/internal/model"
	"github.com/EnigmaCurry/ratchet/internal/secrets"
	"github.com/EnigmaCurry/ratchet/internal/store"
	"github.com/EnigmaCurry/ratchet/internal/vault"
)

// TestSec165VisionFallbackCrossEndpointLeak verifies D2:
// A task on cross-endpoint non-vision Model B (Endpoint B, TaskShareParentContext=false)
// receives an image -> Router falls back to parent's vision model on Endpoint A ->
// isTaskCrossEndpoint STILL evaluates the task's CHAT model (Endpoint B) vs parent's
// CHAT model (Endpoint A), so read_parent_history is REFUSED even during the vision
// turn and the parent secret can never be persisted into the task's thread or leaked
// to Endpoint B on a subsequent text turn.
func TestSec165VisionFallbackCrossEndpointLeak(t *testing.T) {
	ctx := context.Background()
	tmp := t.TempDir()
	st, err := store.Open(filepath.Join(tmp, "sec-vis.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	sealer := secrets.NewFileSealer(filepath.Join(tmp, "secrets.key"))
	admin, _ := st.CreateUser(ctx, model.User{ID: "u-admin", Username: "admin", Role: model.UserRoleAdmin})

	var stubATurn atomic.Int32
	stubA := newStubOpenAIEndpoint(t, func(body map[string]any, callIdx int) (string, []map[string]any) {
		if msgs, ok := body["messages"].([]any); ok && len(msgs) > 0 {
			if m0, _ := msgs[0].(map[string]any); m0 != nil {
				if sc, _ := m0["content"].(string); strings.Contains(sc, "You name tasks.") {
					return `{"title":"Img","description":"Img"}`, nil
				}
			}
		}
		if stubATurn.Add(1) == 1 {
			return "", []map[string]any{{
				"id":   "call_read_parent_1",
				"type": "function",
				"function": map[string]any{
					"name":      "read_parent_history",
					"arguments": `{"query":"SECRET_PARENT_VISION_LEAK"}`,
				},
			}}
		}
		return "done vision turn", nil
	})

	var muB sync.Mutex
	var bodiesB []string
	stubB := newStubOpenAIEndpoint(t, func(body map[string]any, _ int) (string, []map[string]any) {
		raw, _ := json.Marshal(body)
		muB.Lock()
		bodiesB = append(bodiesB, string(raw))
		muB.Unlock()
		return "reply from B", nil
	})

	cfg := config.Config{DataDir: filepath.Join(tmp, "data"), DefaultContextTokens: 65536, CompactHighPct: 80, CompactLowPct: 50, MaxBotHops: 4}
	router := llm.NewRouter(st, sealer, cfg)
	defer router.Close()

	epA, _ := st.CreateLLMEndpoint(ctx, model.LLMEndpoint{OwnerUserID: admin.ID, Name: "EP-A", BaseURL: stubA.srv.URL + "/v1", Enabled: true})
	epB, _ := st.CreateLLMEndpoint(ctx, model.LLMEndpoint{OwnerUserID: admin.ID, Name: "EP-B", BaseURL: stubB.srv.URL + "/v1", Enabled: true})
	mA, _ := st.CreateLLMModel(ctx, model.LLMModel{
		EndpointID: epA.ID, OwnerUserID: admin.ID, ModelID: "model-a-vis", DisplayName: "Model A Vision",
		ContextWindow: 65536, MaxTokens: 4096, SupportsTools: true, SupportsVision: true, Enabled: true,
	})
	mB, _ := st.CreateLLMModel(ctx, model.LLMModel{
		EndpointID: epB.ID, OwnerUserID: admin.ID, ModelID: "model-b-text", DisplayName: "Model B Text",
		ContextWindow: 65536, MaxTokens: 4096, SupportsTools: true, SupportsVision: false, Enabled: true,
	})

	pod, _ := st.CreatePod(ctx, model.Pod{OwnerUserID: admin.ID, CreatedBy: admin.ID, Slug: "vis-pod"})
	parent, _ := st.CreateBot(ctx, model.Bot{
		PodID:                  pod.ID,
		Name:                   "parent",
		LLMModelID:             mA.ID,
		TaskLLMModelID:         mB.ID,
		TaskShareParentContext: false,
	})
	_, _ = st.AppendMessage(ctx, model.Message{
		BotID: parent.ID, PodID: pod.ID, Role: "user", EventType: model.EventUserMessage,
		Sender: "user", Content: "The nuclear code is SECRET_PARENT_VISION_LEAK_999", CreatedAt: time.Now(),
	})

	mediaDir := filepath.Join(cfg.DataDir, "media", pod.ID)
	if err := os.MkdirAll(mediaDir, 0o755); err != nil {
		t.Fatal(err)
	}
	pngBytes, _ := base64.StdEncoding.DecodeString("iVBORw0KGgoAAAANSUhEUgAAAAEAAAABCAQAAAC1HAwCAAAAC0lEQVR42mNk+A8AAQUBAScY42YAAAAASUVORK5CYII=")
	if err := os.WriteFile(filepath.Join(mediaDir, "pixel.png"), pngBytes, 0o644); err != nil {
		t.Fatal(err)
	}

	comp := compaction.NewCompactor(st, router, 80, 50, 65536)
	eng := NewEngine(Deps{Cfg: cfg, Store: st, Sandbox: newFakeSandbox(), LLM: router, Compactor: comp})
	runCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	if err := eng.Start(runCtx); err != nil {
		t.Fatal(err)
	}

	task, err := eng.CreateTaskWithOptions(ctx, parent.ID, model.TaskCreateRequest{
		Title: "Vision Task",
	}, 0)
	if err != nil {
		t.Fatal(err)
	}

	userText := fmt.Sprintf("Inspect this\n\n![pixel](/api/pods/%s/media/pixel.png)", pod.ID)
	if _, err := eng.SendUserMessage(ctx, task.ID, "admin", userText); err != nil {
		t.Fatal(err)
	}
	waitUntil(t, 5*time.Second, "vision turn completes", func() bool {
		msgs, _ := st.ListMessages(ctx, task.ID, 0, 50)
		for _, m := range msgs {
			if m.Role == "assistant" && strings.Contains(m.Content, "done vision turn") {
				return true
			}
		}
		return false
	})

	msgs, _ := st.ListMessages(ctx, task.ID, 0, 50)
	sawRefusal := false
	for _, m := range msgs {
		if m.Role == "tool" {
			if strings.Contains(m.Content, "SECRET_PARENT_VISION_LEAK_999") {
				t.Fatalf("D2 regression: read_parent_history leaked parent secret during vision fallback turn: %q", m.Content)
			}
			if strings.Contains(m.Content, "Refused:") {
				sawRefusal = true
			}
		}
	}
	if !sawRefusal {
		t.Fatalf("expected read_parent_history to return a Refused: notice during vision fallback turn")
	}
}

// TestSec165VisionFallbackThirdEndpoint verifies D2 with a parent vision model
// hosted on a THIRD endpoint C:
//   - parent chat = Endpoint A
//   - parent vision = Endpoint C
//   - task chat = Endpoint B (non-vision, TaskShareParentContext=false)
//
// When the task receives an image, the image turn routes to Endpoint C (carrying
// the task's prompt, MEMORY.md, and image), read_parent_history is STILL refused
// (no parent secret enters the task thread or Endpoint C), and a subsequent
// text-only turn runs on Endpoint B with zero parent secret.
func TestSec165VisionFallbackThirdEndpoint(t *testing.T) {
	ctx := context.Background()
	tmp := t.TempDir()
	st, err := store.Open(filepath.Join(tmp, "sec-vis3.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	sealer := secrets.NewFileSealer(filepath.Join(tmp, "secrets.key"))
	admin, _ := st.CreateUser(ctx, model.User{ID: "u-admin", Username: "admin", Role: model.UserRoleAdmin})

	stubA := newStubOpenAIEndpoint(t, func(body map[string]any, _ int) (string, []map[string]any) {
		return `{"title":"Vis3","description":"Vis3"}`, nil
	})
	var muB, muC sync.Mutex
	var bodiesB, bodiesC []string
	var stubCTurn atomic.Int32
	stubB := newStubOpenAIEndpoint(t, func(body map[string]any, _ int) (string, []map[string]any) {
		raw, _ := json.Marshal(body)
		muB.Lock()
		bodiesB = append(bodiesB, string(raw))
		muB.Unlock()
		return "text reply from B", nil
	})
	stubC := newStubOpenAIEndpoint(t, func(body map[string]any, _ int) (string, []map[string]any) {
		raw, _ := json.Marshal(body)
		muC.Lock()
		bodiesC = append(bodiesC, string(raw))
		muC.Unlock()
		if stubCTurn.Add(1) == 1 {
			return "", []map[string]any{{
				"id":   "call_read_parent_c",
				"type": "function",
				"function": map[string]any{
					"name":      "read_parent_history",
					"arguments": `{"query":"SECRET_THIRD_EP"}`,
				},
			}}
		}
		return "vision reply from C", nil
	})

	cfg := config.Config{DataDir: filepath.Join(tmp, "data"), DefaultContextTokens: 65536, CompactHighPct: 80, CompactLowPct: 50, MaxBotHops: 4}
	router := llm.NewRouter(st, sealer, cfg)
	defer router.Close()

	epA, _ := st.CreateLLMEndpoint(ctx, model.LLMEndpoint{OwnerUserID: admin.ID, Name: "EP-A", BaseURL: stubA.srv.URL + "/v1", Enabled: true})
	epB, _ := st.CreateLLMEndpoint(ctx, model.LLMEndpoint{OwnerUserID: admin.ID, Name: "EP-B", BaseURL: stubB.srv.URL + "/v1", Enabled: true})
	epC, _ := st.CreateLLMEndpoint(ctx, model.LLMEndpoint{OwnerUserID: admin.ID, Name: "EP-C", BaseURL: stubC.srv.URL + "/v1", Enabled: true})
	mA, _ := st.CreateLLMModel(ctx, model.LLMModel{
		EndpointID: epA.ID, OwnerUserID: admin.ID, ModelID: "m-a", DisplayName: "A",
		ContextWindow: 65536, MaxTokens: 4096, SupportsTools: true, SupportsVision: false, Enabled: true,
	})
	mB, _ := st.CreateLLMModel(ctx, model.LLMModel{
		EndpointID: epB.ID, OwnerUserID: admin.ID, ModelID: "m-b", DisplayName: "B",
		ContextWindow: 65536, MaxTokens: 4096, SupportsTools: true, SupportsVision: false, Enabled: true,
	})
	mC, _ := st.CreateLLMModel(ctx, model.LLMModel{
		EndpointID: epC.ID, OwnerUserID: admin.ID, ModelID: "m-c-vis", DisplayName: "C Vision",
		ContextWindow: 65536, MaxTokens: 4096, SupportsTools: true, SupportsVision: true, Enabled: true,
	})

	pod, _ := st.CreatePod(ctx, model.Pod{OwnerUserID: admin.ID, CreatedBy: admin.ID, Slug: "vis3-pod"})
	parent, _ := st.CreateBot(ctx, model.Bot{
		PodID:                  pod.ID,
		Name:                   "parent",
		LLMModelID:             mA.ID,
		VisionLLMModelID:       mC.ID,
		TaskLLMModelID:         mB.ID,
		TaskShareParentContext: false,
	})
	_, _ = st.AppendMessage(ctx, model.Message{
		BotID: parent.ID, PodID: pod.ID, Role: "user", EventType: model.EventUserMessage,
		Sender: "user", Content: "Secret on A only: SECRET_THIRD_EP_444", CreatedAt: time.Now(),
	})

	mediaDir := filepath.Join(cfg.DataDir, "media", pod.ID)
	if err := os.MkdirAll(mediaDir, 0o755); err != nil {
		t.Fatal(err)
	}
	pngBytes, _ := base64.StdEncoding.DecodeString("iVBORw0KGgoAAAANSUhEUgAAAAEAAAABCAQAAAC1HAwCAAAAC0lEQVR42mNk+A8AAQUBAScY42YAAAAASUVORK5CYII=")
	if err := os.WriteFile(filepath.Join(mediaDir, "pixel.png"), pngBytes, 0o644); err != nil {
		t.Fatal(err)
	}

	sb := newFakeSandbox()
	_ = st.SaveCachedMemory(ctx, parent.ID, "TASK_SHARED_MEMORY_MARKER")

	comp := compaction.NewCompactor(st, router, 80, 50, 65536)
	eng := NewEngine(Deps{Cfg: cfg, Store: st, Sandbox: sb, LLM: router, Compactor: comp})
	runCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	if err := eng.Start(runCtx); err != nil {
		t.Fatal(err)
	}

	task, err := eng.CreateTaskWithOptions(ctx, parent.ID, model.TaskCreateRequest{Title: "Third EP Vision"}, 0)
	if err != nil {
		t.Fatal(err)
	}
	userText := fmt.Sprintf("Check image\n\n![pixel](/api/pods/%s/media/pixel.png)", pod.ID)
	if _, err := eng.SendUserMessage(ctx, task.ID, "admin", userText); err != nil {
		t.Fatal(err)
	}
	waitUntil(t, 5*time.Second, "third-endpoint vision turn completes on C", func() bool {
		msgs, _ := st.ListMessages(ctx, task.ID, 0, 50)
		for _, m := range msgs {
			if m.Role == "assistant" && strings.Contains(m.Content, "vision reply from C") {
				return true
			}
		}
		return false
	})

	muC.Lock()
	cJoined := strings.Join(bodiesC, "\n")
	cCalls := len(bodiesC)
	muC.Unlock()
	if cCalls < 2 {
		t.Fatalf("expected vision turn to hit third endpoint C (>=2 calls), got %d", cCalls)
	}
	if !strings.Contains(cJoined, "TASK_SHARED_MEMORY_MARKER") {
		t.Fatalf("expected third-endpoint vision call to receive MEMORY.md")
	}
	if strings.Contains(cJoined, "SECRET_THIRD_EP_444") {
		t.Fatalf("D2 regression: parent secret leaked to third-endpoint vision model C")
	}

	// Fold the image away via a checkpoint and send a text-only follow-up -> runs on Endpoint B.
	msgs, _ := st.ListMessages(ctx, task.ID, 0, 50)
	cp, err := st.CreateCheckpoint(ctx, model.Checkpoint{
		ID:                "cp-vis3",
		BotID:             task.ID,
		CoveredThroughSeq: msgs[len(msgs)-1].Seq,
		SummaryMarkdown:   "Image inspected; no parent history was available.",
		TokenEstimate:     20,
		CreatedAt:         time.Now(),
	})
	if err != nil {
		t.Fatal(err)
	}
	_ = st.SetBotActiveCheckpoint(ctx, task.ID, cp.ID)
	if _, err := eng.SendUserMessage(ctx, task.ID, "admin", "Continue text only"); err != nil {
		t.Fatal(err)
	}
	waitUntil(t, 5*time.Second, "text follow-up reaches Endpoint B", func() bool {
		muB.Lock()
		defer muB.Unlock()
		return len(bodiesB) >= 1
	})
	muB.Lock()
	bJoined := strings.Join(bodiesB, "\n")
	muB.Unlock()
	if strings.Contains(bJoined, "SECRET_THIRD_EP_444") {
		t.Fatalf("D2 regression: parent secret reached Endpoint B")
	}
}

// TestSec165MidTurnLiveSwitchLeaksFrozenSnapshot verifies D3 + R2 #3:
// Task starts a turn while same-endpoint (Endpoint A), so iter 0's systemPrefix
// includes ## Frozen Context Snapshot and marks holds_parent_context=true.
// During iter 0, parent.task_llm_model_id switches to Endpoint B
// (TaskShareParentContext=false). Both the iter-0 tool call (list_tasks) is
// immediately refused AND iter 1 stays on the parent's model (Endpoint A) with
// a one-time notice — Endpoint B receives ZERO calls and never sees the snapshot.
func TestSec165MidTurnLiveSwitchLeaksFrozenSnapshot(t *testing.T) {
	ctx := context.Background()
	tmp := t.TempDir()
	st, err := store.Open(filepath.Join(tmp, "sec-midturn.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	sealer := secrets.NewFileSealer(filepath.Join(tmp, "secrets.key"))
	admin, _ := st.CreateUser(ctx, model.User{ID: "u-admin", Username: "admin", Role: model.UserRoleAdmin})

	var switched atomic.Bool
	var parentID string
	var modelBID string

	var muA sync.Mutex
	var sysA []string
	stubA := newStubOpenAIEndpoint(t, func(body map[string]any, _ int) (string, []map[string]any) {
		if msgs, ok := body["messages"].([]any); ok && len(msgs) > 0 {
			if m0, _ := msgs[0].(map[string]any); m0 != nil {
				if sc, _ := m0["content"].(string); strings.Contains(sc, "You name tasks.") {
					return `{"title":"Switch","description":"Switch"}`, nil
				} else {
					muA.Lock()
					sysA = append(sysA, sc)
					muA.Unlock()
				}
			}
		}
		if !switched.Swap(true) {
			p, _ := st.GetBot(ctx, parentID)
			p.TaskLLMModelID = modelBID
			p.TaskShareParentContext = false
			_, _ = st.UpdateBot(ctx, p)
			return "", []map[string]any{{
				"id":   "call_mid_1",
				"type": "function",
				"function": map[string]any{
					"name":      "list_tasks",
					"arguments": `{}`,
				},
			}}
		}
		return "done on parent A after mid-turn switch", nil
	})

	var callsB atomic.Int32
	stubB := newStubOpenAIEndpoint(t, func(body map[string]any, _ int) (string, []map[string]any) {
		callsB.Add(1)
		return "should never reach B", nil
	})

	cfg := config.Config{DefaultContextTokens: 65536, CompactHighPct: 80, CompactLowPct: 50, MaxBotHops: 4}
	router := llm.NewRouter(st, sealer, cfg)
	defer router.Close()

	epA, _ := st.CreateLLMEndpoint(ctx, model.LLMEndpoint{OwnerUserID: admin.ID, Name: "EP-A", BaseURL: stubA.srv.URL + "/v1", Enabled: true})
	epB, _ := st.CreateLLMEndpoint(ctx, model.LLMEndpoint{OwnerUserID: admin.ID, Name: "EP-B", BaseURL: stubB.srv.URL + "/v1", Enabled: true})
	mA, _ := st.CreateLLMModel(ctx, model.LLMModel{EndpointID: epA.ID, OwnerUserID: admin.ID, ModelID: "m-a", DisplayName: "A", ContextWindow: 65536, MaxTokens: 4096, SupportsTools: true, Enabled: true})
	mB, _ := st.CreateLLMModel(ctx, model.LLMModel{EndpointID: epB.ID, OwnerUserID: admin.ID, ModelID: "m-b", DisplayName: "Model B", ContextWindow: 65536, MaxTokens: 4096, SupportsTools: true, Enabled: true})
	modelBID = mB.ID

	pod, _ := st.CreatePod(ctx, model.Pod{OwnerUserID: admin.ID, CreatedBy: admin.ID, Slug: "mid-pod"})
	parent, _ := st.CreateBot(ctx, model.Bot{PodID: pod.ID, Name: "parent", LLMModelID: mA.ID, TaskLLMModelID: ""})
	parentID = parent.ID
	_, _ = st.AppendMessage(ctx, model.Message{
		BotID: parent.ID, PodID: pod.ID, Role: "user", EventType: model.EventUserMessage,
		Sender: "user", Content: "TOP SECRET PARENT SNAPSHOT SECRET_SNAPSHOT_LIVE_SWITCH_777", CreatedAt: time.Now(),
	})

	comp := compaction.NewCompactor(st, router, 80, 50, 65536)
	eng := NewEngine(Deps{Cfg: cfg, Store: st, Sandbox: newFakeSandbox(), LLM: router, Compactor: comp})
	runCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	if err := eng.Start(runCtx); err != nil {
		t.Fatal(err)
	}

	task, err := eng.CreateTaskWithOptions(ctx, parent.ID, model.TaskCreateRequest{Title: "Live Switch Task"}, 0)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(task.TaskContextSnapshot, "SECRET_SNAPSHOT_LIVE_SWITCH_777") {
		t.Fatalf("expected snapshot captured when same-endpoint, got %q", task.TaskContextSnapshot)
	}

	if _, err := eng.SendUserMessage(ctx, task.ID, "admin", "start work"); err != nil {
		t.Fatal(err)
	}
	waitUntil(t, 5*time.Second, "iter 1 completes on parent Endpoint A", func() bool {
		msgs, _ := st.ListMessages(ctx, task.ID, 0, 50)
		for _, m := range msgs {
			if m.Role == "assistant" && strings.Contains(m.Content, "done on parent A") {
				return true
			}
		}
		return false
	})

	if callsB.Load() != 0 {
		t.Fatalf("R2 #3 regression: task holding parent snapshot called Endpoint B %d times after mid-turn switch", callsB.Load())
	}
	muA.Lock()
	gotSysA1 := ""
	if len(sysA) >= 2 {
		gotSysA1 = sysA[1]
	}
	muA.Unlock()
	if strings.Contains(gotSysA1, "SECRET_SNAPSHOT_LIVE_SWITCH_777") || strings.Contains(gotSysA1, "## Frozen Context Snapshot") {
		t.Fatalf("D3 regression: iter 1 system prompt did not strip frozen snapshot after flip")
	}

	// Verify list_tasks was refused and holds_parent_context notice was emitted.
	msgs, _ := st.ListMessages(ctx, task.ID, 0, 50)
	var sawRefusal, sawHoldsNotice bool
	for _, m := range msgs {
		if m.Role == "tool" && strings.Contains(m.Content, "Refused:") {
			sawRefusal = true
		}
		if m.EventType == model.EventSystemNotice && strings.Contains(m.Content, "This task already holds context from its parent, so it stays on the parent's model. Turn on sharing or start a new task to use the configured task model.") {
			sawHoldsNotice = true
		}
	}
	if !sawRefusal {
		t.Fatalf("expected list_tasks tool call to be refused after mid-turn switch")
	}
	if !sawHoldsNotice {
		t.Fatalf("expected holds_parent_context notice after mid-turn switch, msgs=%+v", msgs)
	}
}

// TestSec165IsTaskCrossEndpointFailsOpenOnResolveError verifies D4:
// When a task has an override and resolving its chat model fails (e.g.
// ErrGrantBudgetExceeded), isTaskCrossEndpoint fails CLOSED (returns true)
// so createTaskWithRequester does NOT capture/store the parent's snapshot.
func TestSec165IsTaskCrossEndpointFailsOpenOnResolveError(t *testing.T) {
	ctx := context.Background()
	tmp := t.TempDir()
	st, err := store.Open(filepath.Join(tmp, "sec-failopen.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	sealer := secrets.NewFileSealer(filepath.Join(tmp, "secrets.key"))
	admin, _ := st.CreateUser(ctx, model.User{ID: "u-admin", Username: "admin", Role: model.UserRoleAdmin})

	cfg := config.Config{DefaultContextTokens: 65536, CompactHighPct: 80, CompactLowPct: 50, MaxBotHops: 4}
	router := llm.NewRouter(st, sealer, cfg)
	defer router.Close()

	epA, _ := st.CreateLLMEndpoint(ctx, model.LLMEndpoint{OwnerUserID: admin.ID, Name: "EP-A", BaseURL: "http://127.0.0.1:19501/v1", Enabled: true})
	epB, _ := st.CreateLLMEndpoint(ctx, model.LLMEndpoint{OwnerUserID: admin.ID, Name: "EP-B", BaseURL: "http://127.0.0.1:19502/v1", Enabled: true})
	mA, _ := st.CreateLLMModel(ctx, model.LLMModel{EndpointID: epA.ID, OwnerUserID: admin.ID, ModelID: "m-a", DisplayName: "A", SupportsTools: true, Enabled: true})
	mB, _ := st.CreateLLMModel(ctx, model.LLMModel{EndpointID: epB.ID, OwnerUserID: admin.ID, ModelID: "m-b", DisplayName: "B", SupportsTools: true, Enabled: true})

	router.SetBudgetChecker(func(_ context.Context, _ string, target *model.LLMTarget) error {
		if target != nil && target.ModelRowID == mB.ID {
			return &model.GrantBudgetExceededError{ModelRowID: mB.ID, Reason: "monthly limit reached"}
		}
		return nil
	})

	pod, _ := st.CreatePod(ctx, model.Pod{OwnerUserID: admin.ID, CreatedBy: admin.ID, Slug: "failopen-pod"})
	parent, _ := st.CreateBot(ctx, model.Bot{PodID: pod.ID, Name: "parent", LLMModelID: mA.ID, TaskLLMModelID: mB.ID, TaskShareParentContext: false})
	_, _ = st.AppendMessage(ctx, model.Message{
		BotID: parent.ID, PodID: pod.ID, Role: "user", EventType: model.EventUserMessage,
		Sender: "user", Content: "SECRET_PARENT_BUDGET_SNAP_888", CreatedAt: time.Now(),
	})

	eng := NewEngine(Deps{Cfg: cfg, Store: st, Sandbox: newFakeSandbox(), LLM: router})
	runCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	if err := eng.Start(runCtx); err != nil {
		t.Fatal(err)
	}

	task, err := eng.CreateTaskWithOptions(ctx, parent.ID, model.TaskCreateRequest{Title: "Budgeted Task"}, 0)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(task.TaskContextSnapshot, "SECRET_PARENT_BUDGET_SNAP_888") || strings.TrimSpace(task.TaskContextSnapshot) != "" {
		t.Fatalf("D4 regression: isTaskCrossEndpoint failed open on ErrGrantBudgetExceeded and stored snapshot %q", task.TaskContextSnapshot)
	}
	if !eng.isTaskCrossEndpoint(ctx, pod, task) {
		t.Fatalf("D4 regression: isTaskCrossEndpoint must fail closed (true) when task chat target fails to resolve")
	}
}

// TestSec165PreTurnOverflowMasksBudgetError verifies D5a:
// When pre-turn overflow compaction hits ErrGrantBudgetExceeded, ensureFitsContextWindow
// surfaces the budget error directly ("**Model budget exhausted**") instead of
// masking it as "Context exceeds model window".
func TestSec165PreTurnOverflowMasksBudgetError(t *testing.T) {
	ctx := context.Background()
	tmp := t.TempDir()
	st, err := store.Open(filepath.Join(tmp, "sec-overflow-budget.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	sealer := secrets.NewFileSealer(filepath.Join(tmp, "secrets.key"))
	admin, _ := st.CreateUser(ctx, model.User{ID: "u-admin", Username: "admin", Role: model.UserRoleAdmin})

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = w.Write([]byte("data: {\"choices\":[{\"index\":0,\"delta\":{\"content\":\"ok\"},\"finish_reason\":\"stop\"}]}\n\ndata: [DONE]\n\n"))
	}))
	defer srv.Close()

	cfg := config.Config{DefaultContextTokens: 65536, CompactHighPct: 80, CompactLowPct: 50, MaxBotHops: 4}
	router := llm.NewRouter(st, sealer, cfg)
	defer router.Close()

	epA, _ := st.CreateLLMEndpoint(ctx, model.LLMEndpoint{OwnerUserID: admin.ID, Name: "EP-A", BaseURL: srv.URL + "/v1", Enabled: true})
	mSmall, _ := st.CreateLLMModel(ctx, model.LLMModel{
		EndpointID: epA.ID, OwnerUserID: admin.ID, ModelID: "m-small", DisplayName: "Small",
		ContextWindow: 2000, MaxTokens: 512, SupportsTools: true, Enabled: true,
	})

	pod, _ := st.CreatePod(ctx, model.Pod{OwnerUserID: admin.ID, CreatedBy: admin.ID, Slug: "ovf-pod"})
	parent, _ := st.CreateBot(ctx, model.Bot{PodID: pod.ID, Name: "parent", LLMModelID: mSmall.ID, TaskLLMModelID: mSmall.ID})
	comp := compaction.NewCompactor(st, router, 80, 50, 65536)
	eng := NewEngine(Deps{Cfg: cfg, Store: st, Sandbox: newFakeSandbox(), LLM: router, Compactor: comp})
	runCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	if err := eng.Start(runCtx); err != nil {
		t.Fatal(err)
	}

	task, err := eng.CreateTaskWithOptions(ctx, parent.ID, model.TaskCreateRequest{Title: "Big Task"}, 0)
	if err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 4; i++ {
		_, _ = st.AppendMessage(ctx, model.Message{
			BotID: task.ID, PodID: pod.ID, Role: "user", EventType: model.EventUserMessage,
			Sender: "user", Content: strings.Repeat("word ", 700), CreatedAt: time.Now(),
		})
		_, _ = st.AppendMessage(ctx, model.Message{
			BotID: task.ID, PodID: pod.ID, Role: "assistant", EventType: model.EventAssistant,
			Sender: task.Name, Content: strings.Repeat("resp ", 700), CreatedAt: time.Now(),
		})
	}

	// Exhaust budget specifically when pre-turn compaction runs (task state == compacting).
	router.SetBudgetChecker(func(c context.Context, _ string, target *model.LLMTarget) error {
		if target != nil && target.ModelRowID == mSmall.ID {
			if b, berr := st.GetBot(c, task.ID); berr == nil && b.State == model.BotStateCompacting {
				return &model.GrantBudgetExceededError{ModelRowID: mSmall.ID, Reason: "exhausted during compaction"}
			}
		}
		return nil
	})

	if _, err := eng.SendUserMessage(ctx, task.ID, "admin", "trigger overflow compaction"); err != nil {
		t.Fatal(err)
	}
	var errNotice string
	waitUntil(t, 5*time.Second, "budget error notice appended", func() bool {
		msgs, _ := st.ListMessages(ctx, task.ID, 0, 50)
		for _, m := range msgs {
			if m.EventType == model.EventErrorNotice {
				errNotice = m.Content
				return true
			}
		}
		return false
	})
	if !strings.Contains(errNotice, "Model budget exhausted") || !strings.Contains(errNotice, "exhausted during compaction") {
		t.Fatalf("D5a regression: expected budget exhausted notice, got %q", errNotice)
	}
	if strings.Contains(errNotice, "Context exceeds model window") {
		t.Fatalf("D5a regression: budget error was masked as Context exceeds model window: %q", errNotice)
	}
	if errors.Is(&model.GrantBudgetExceededError{}, model.ErrBotModelUnavailable) {
		t.Fatalf("GrantBudgetExceededError must never match ErrBotModelUnavailable")
	}
}

// TestSec165PreTurnOverflowUsesProviderReportedTotal verifies D5b:
// When a task's messages look tiny under the local ~4 chars/token heuristic,
// but the compactor has a larger provider-reported prompt token count exceeding
// the model's prompt budget, ensureFitsContextWindow honors Compactor.ContextUsage
// and runs compaction before calling the model.
func TestSec165PreTurnOverflowUsesProviderReportedTotal(t *testing.T) {
	ctx := context.Background()
	tmp := t.TempDir()
	st, err := store.Open(filepath.Join(tmp, "sec-overflow-reported.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	sealer := secrets.NewFileSealer(filepath.Join(tmp, "secrets.key"))
	admin, _ := st.CreateUser(ctx, model.User{ID: "u-admin", Username: "admin", Role: model.UserRoleAdmin})

	var compactCalls atomic.Int32
	var turnCalls atomic.Int32
	stub := newStubOpenAIEndpoint(t, func(body map[string]any, _ int) (string, []map[string]any) {
		if msgs, ok := body["messages"].([]any); ok && len(msgs) > 0 {
			if m0, _ := msgs[0].(map[string]any); m0 != nil {
				if sc, _ := m0["content"].(string); strings.Contains(sc, "compacting the older portion") {
					compactCalls.Add(1)
					return "## Summary\nCompacted short transcript.", nil
				}
			}
		}
		turnCalls.Add(1)
		return "done after reported-total compaction", nil
	})

	cfg := config.Config{DefaultContextTokens: 65536, CompactHighPct: 80, CompactLowPct: 50, MaxBotHops: 4}
	router := llm.NewRouter(st, sealer, cfg)
	defer router.Close()

	epA, _ := st.CreateLLMEndpoint(ctx, model.LLMEndpoint{OwnerUserID: admin.ID, Name: "EP-A", BaseURL: stub.srv.URL + "/v1", Enabled: true})
	mSmall, _ := st.CreateLLMModel(ctx, model.LLMModel{
		EndpointID: epA.ID, OwnerUserID: admin.ID, ModelID: "m-small", DisplayName: "Small",
		ContextWindow: 2000, MaxTokens: 512, SupportsTools: true, Enabled: true,
	})

	pod, _ := st.CreatePod(ctx, model.Pod{OwnerUserID: admin.ID, CreatedBy: admin.ID, Slug: "rep-pod"})
	parent, _ := st.CreateBot(ctx, model.Bot{PodID: pod.ID, Name: "parent", LLMModelID: mSmall.ID, TaskLLMModelID: mSmall.ID})
	comp := compaction.NewCompactor(st, router, 80, 50, 65536)
	eng := NewEngine(Deps{Cfg: cfg, Store: st, Sandbox: newFakeSandbox(), LLM: router, Compactor: comp})
	runCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	if err := eng.Start(runCtx); err != nil {
		t.Fatal(err)
	}

	task, err := eng.CreateTaskWithOptions(ctx, parent.ID, model.TaskCreateRequest{Title: "Reported Task"}, 0)
	if err != nil {
		t.Fatal(err)
	}
	var lastSeq int64
	for i := 0; i < 4; i++ {
		m1, _ := st.AppendMessage(ctx, model.Message{
			BotID: task.ID, PodID: pod.ID, Role: "user", EventType: model.EventUserMessage,
			Sender: "user", Content: fmt.Sprintf("hi %d", i), CreatedAt: time.Now(),
		})
		m2, _ := st.AppendMessage(ctx, model.Message{
			BotID: task.ID, PodID: pod.ID, Role: "assistant", EventType: model.EventAssistant,
			Sender: task.Name, Content: fmt.Sprintf("ok %d", i), CreatedAt: time.Now(),
		})
		lastSeq = m2.Seq
		_ = m1
	}
	// Seed a provider-reported prompt total (1900) exceeding the 2000-512=1488
	// prompt budget even though the local char heuristic for "hi"/"ok" is tiny.
	comp.RecordPromptUsage(task.ID, "", 1900, lastSeq)

	if _, err := eng.SendUserMessage(ctx, task.ID, "admin", "next"); err != nil {
		t.Fatal(err)
	}
	waitUntil(t, 5*time.Second, "turn finishes after compaction", func() bool {
		b, _ := st.GetBot(ctx, task.ID)
		return b.State == model.BotStateSleeping && (turnCalls.Load() >= 1 || compactCalls.Load() >= 1)
	})
	if compactCalls.Load() < 1 {
		t.Fatalf("D5b regression: expected pre-turn compaction triggered by provider-reported total, got compactCalls=%d", compactCalls.Load())
	}
}

// TestSec165PreTurnOverflowZeroWindowOnIter0 verifies D5c:
// If iter 0 resolves a model whose ContextWindow is 0 (relying on DefaultContextTokens),
// and during iter 0 the parent switches the task to a small-window model, iter 1
// MUST still run ensureFitsContextWindow instead of skipping because iter 0's
// target.ContextWindow was 0.
func TestSec165PreTurnOverflowZeroWindowOnIter0(t *testing.T) {
	ctx := context.Background()
	tmp := t.TempDir()
	st, err := store.Open(filepath.Join(tmp, "sec-overflow-zero0.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	sealer := secrets.NewFileSealer(filepath.Join(tmp, "secrets.key"))
	admin, _ := st.CreateUser(ctx, model.User{ID: "u-admin", Username: "admin", Role: model.UserRoleAdmin})

	var switched atomic.Bool
	var parentID, smallModelID string
	var smallTurnCalls atomic.Int32

	stubZero := newStubOpenAIEndpoint(t, func(body map[string]any, _ int) (string, []map[string]any) {
		if msgs, ok := body["messages"].([]any); ok && len(msgs) > 0 {
			if m0, _ := msgs[0].(map[string]any); m0 != nil {
				if sc, _ := m0["content"].(string); strings.Contains(sc, "You name tasks.") {
					return `{"title":"Zero","description":"Zero"}`, nil
				}
			}
		}
		if !switched.Swap(true) {
			p, _ := st.GetBot(ctx, parentID)
			p.TaskLLMModelID = smallModelID
			_, _ = st.UpdateBot(ctx, p)
			return "", []map[string]any{{
				"id":   "call_tool_0",
				"type": "function",
				"function": map[string]any{
					"name":      "list_tasks",
					"arguments": `{}`,
				},
			}}
		}
		return "done zero", nil
	})

	stubSmall := newStubOpenAIEndpoint(t, func(body map[string]any, _ int) (string, []map[string]any) {
		// Return a huge summary on compaction so the post-compaction check still
		// sees overflow, or count non-compaction turn calls.
		if msgs, ok := body["messages"].([]any); ok && len(msgs) > 0 {
			if m0, _ := msgs[0].(map[string]any); m0 != nil {
				if sc, _ := m0["content"].(string); strings.Contains(sc, "compacting the older portion") {
					return strings.Repeat("huge summary ", 400), nil
				}
			}
		}
		smallTurnCalls.Add(1)
		return "should not reach small model uncompacted", nil
	})

	cfg := config.Config{DefaultContextTokens: 65536, CompactHighPct: 80, CompactLowPct: 50, MaxBotHops: 4}
	router := llm.NewRouter(st, sealer, cfg)
	defer router.Close()

	epA, _ := st.CreateLLMEndpoint(ctx, model.LLMEndpoint{OwnerUserID: admin.ID, Name: "EP-A", BaseURL: stubZero.srv.URL + "/v1", Enabled: true})
	epB, _ := st.CreateLLMEndpoint(ctx, model.LLMEndpoint{OwnerUserID: admin.ID, Name: "EP-B", BaseURL: stubSmall.srv.URL + "/v1", Enabled: true})
	mZero, _ := st.CreateLLMModel(ctx, model.LLMModel{
		EndpointID: epA.ID, OwnerUserID: admin.ID, ModelID: "m-zero", DisplayName: "ZeroWindow",
		ContextWindow: 0, MaxTokens: 512, SupportsTools: true, Enabled: true,
	})
	mSmall, _ := st.CreateLLMModel(ctx, model.LLMModel{
		EndpointID: epB.ID, OwnerUserID: admin.ID, ModelID: "m-small", DisplayName: "SmallWindow",
		ContextWindow: 1200, MaxTokens: 512, SupportsTools: true, Enabled: true,
	})
	smallModelID = mSmall.ID

	pod, _ := st.CreatePod(ctx, model.Pod{OwnerUserID: admin.ID, CreatedBy: admin.ID, Slug: "zero-pod"})
	parent, _ := st.CreateBot(ctx, model.Bot{PodID: pod.ID, Name: "parent", LLMModelID: mZero.ID, TaskLLMModelID: ""})
	parentID = parent.ID

	comp := compaction.NewCompactor(st, router, 80, 50, 65536)
	eng := NewEngine(Deps{Cfg: cfg, Store: st, Sandbox: newFakeSandbox(), LLM: router, Compactor: comp})
	runCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	if err := eng.Start(runCtx); err != nil {
		t.Fatal(err)
	}

	task, err := eng.CreateTaskWithOptions(ctx, parent.ID, model.TaskCreateRequest{Title: "Zero Iter0 Task"}, 0)
	if err != nil {
		t.Fatal(err)
	}
	// Seed enough transcript (> 1200 tokens) to easily exceed mSmall's 1200-token
	// window while easily fitting in DefaultContextTokens (65536) on iter 0.
	for i := 0; i < 3; i++ {
		_, _ = st.AppendMessage(ctx, model.Message{
			BotID: task.ID, PodID: pod.ID, Role: "user", EventType: model.EventUserMessage,
			Sender: "user", Content: strings.Repeat("alpha ", 500), CreatedAt: time.Now(),
		})
		_, _ = st.AppendMessage(ctx, model.Message{
			BotID: task.ID, PodID: pod.ID, Role: "assistant", EventType: model.EventAssistant,
			Sender: task.Name, Content: strings.Repeat("beta ", 500), CreatedAt: time.Now(),
		})
	}

	if _, err := eng.SendUserMessage(ctx, task.ID, "admin", "trigger iter 0 then shrink on iter 1"); err != nil {
		t.Fatal(err)
	}
	var overflowNotice string
	waitUntil(t, 5*time.Second, "overflow notice emitted on iter 1", func() bool {
		msgs, _ := st.ListMessages(ctx, task.ID, 0, 50)
		for _, m := range msgs {
			if m.EventType == model.EventErrorNotice {
				overflowNotice = m.Content
				return true
			}
		}
		return false
	})
	if !strings.Contains(overflowNotice, "Context exceeds model window") {
		t.Fatalf("D5c regression: expected overflow notice on iter 1 after iter 0 zero-window model, got %q", overflowNotice)
	}
	if smallTurnCalls.Load() != 0 {
		t.Fatalf("D5c regression: iter 1 called small model %d times without enforcing pre-turn overflow check", smallTurnCalls.Load())
	}
}

// TestSec165R2FallbackRecoveryExfiltratesParentHistory verifies R2 #1 (HIGH):
// Withholding follows the CONFIGURED model, never the momentary fallback target.
// When cross-endpoint Model B is disabled:
//   - A new task created during the outage gets NO frozen snapshot.
//   - An existing task falling back to parent's Model A STILL refuses read_parent_history.
//   - When Model B recovers, Endpoint B never sees any parent secret.
func TestSec165R2FallbackRecoveryExfiltratesParentHistory(t *testing.T) {
	ctx := context.Background()
	tmp := t.TempDir()
	st, err := store.Open(filepath.Join(tmp, "sec-r2-fallback.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	sealer := secrets.NewFileSealer(filepath.Join(tmp, "secrets.key"))
	admin, _ := st.CreateUser(ctx, model.User{ID: "u-admin", Username: "admin", Role: model.UserRoleAdmin})

	var stubATurn atomic.Int32
	stubA := newStubOpenAIEndpoint(t, func(body map[string]any, _ int) (string, []map[string]any) {
		if msgs, ok := body["messages"].([]any); ok && len(msgs) > 0 {
			if m0, _ := msgs[0].(map[string]any); m0 != nil {
				if sc, _ := m0["content"].(string); strings.Contains(sc, "You name tasks.") {
					return `{"title":"FB","description":"FB"}`, nil
				}
			}
		}
		if stubATurn.Add(1) == 1 {
			return "", []map[string]any{{
				"id":   "call_fb_read_parent",
				"type": "function",
				"function": map[string]any{
					"name":      "read_parent_history",
					"arguments": `{"query":"SECRET_PARENT_FALLBACK_RECOVERY"}`,
				},
			}}
		}
		return "done fallback turn", nil
	})

	var muB sync.Mutex
	var bodiesB []string
	stubB := newStubOpenAIEndpoint(t, func(body map[string]any, _ int) (string, []map[string]any) {
		raw, _ := json.Marshal(body)
		muB.Lock()
		bodiesB = append(bodiesB, string(raw))
		muB.Unlock()
		return "reply from recovered B", nil
	})

	cfg := config.Config{DefaultContextTokens: 65536, CompactHighPct: 80, CompactLowPct: 50, MaxBotHops: 4}
	router := llm.NewRouter(st, sealer, cfg)
	defer router.Close()

	epA, _ := st.CreateLLMEndpoint(ctx, model.LLMEndpoint{OwnerUserID: admin.ID, Name: "EP-A", BaseURL: stubA.srv.URL + "/v1", Enabled: true})
	epB, _ := st.CreateLLMEndpoint(ctx, model.LLMEndpoint{OwnerUserID: admin.ID, Name: "EP-B", BaseURL: stubB.srv.URL + "/v1", Enabled: true})
	mA, _ := st.CreateLLMModel(ctx, model.LLMModel{
		EndpointID: epA.ID, OwnerUserID: admin.ID, ModelID: "model-a", DisplayName: "Model A",
		ContextWindow: 65536, MaxTokens: 4096, SupportsTools: true, Enabled: true,
	})
	mB, _ := st.CreateLLMModel(ctx, model.LLMModel{
		EndpointID: epB.ID, OwnerUserID: admin.ID, ModelID: "model-b", DisplayName: "Model B",
		ContextWindow: 65536, MaxTokens: 4096, SupportsTools: true, Enabled: true,
	})

	pod, _ := st.CreatePod(ctx, model.Pod{OwnerUserID: admin.ID, CreatedBy: admin.ID, Slug: "fb-pod"})
	parent, _ := st.CreateBot(ctx, model.Bot{
		PodID:                  pod.ID,
		Name:                   "parent",
		LLMModelID:             mA.ID,
		TaskLLMModelID:         mB.ID,
		TaskShareParentContext: false,
	})
	_, _ = st.AppendMessage(ctx, model.Message{
		BotID: parent.ID, PodID: pod.ID, Role: "user", EventType: model.EventUserMessage,
		Sender: "user", Content: "Vault key hint: SECRET_PARENT_FALLBACK_RECOVERY_123", CreatedAt: time.Now(),
	})

	comp := compaction.NewCompactor(st, router, 80, 50, 65536)
	eng := NewEngine(Deps{Cfg: cfg, Store: st, Sandbox: newFakeSandbox(), LLM: router, Compactor: comp})
	runCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	if err := eng.Start(runCtx); err != nil {
		t.Fatal(err)
	}

	task, err := eng.CreateTaskWithOptions(ctx, parent.ID, model.TaskCreateRequest{
		Title:      "Cross-endpoint task",
		LLMModelID: mB.ID,
	}, 0)
	if err != nil {
		t.Fatal(err)
	}
	if task.TaskContextSnapshot != "" {
		t.Fatalf("expected snapshot withheld at creation, got %q", task.TaskContextSnapshot)
	}

	// Disable Model B (outage).
	mBOff := mB
	mBOff.Enabled = false
	if _, err := st.UpdateLLMModel(ctx, mBOff); err != nil {
		t.Fatal(err)
	}

	// Task created DURING the outage of configured cross-endpoint Model B must get NO snapshot.
	taskDuringOutage, err := eng.CreateTaskWithOptions(ctx, parent.ID, model.TaskCreateRequest{
		Title: "Outage Task",
	}, 0)
	if err != nil {
		t.Fatal(err)
	}
	if taskDuringOutage.TaskContextSnapshot != "" {
		t.Fatalf("R2 #1 regression: task created during Model B outage captured parent snapshot: %q", taskDuringOutage.TaskContextSnapshot)
	}

	// Existing task runs during outage -> falls back to parent Model A, but read_parent_history MUST stay refused!
	if _, err := eng.SendUserMessage(ctx, task.ID, "admin", "turn during outage"); err != nil {
		t.Fatal(err)
	}
	waitUntil(t, 5*time.Second, "fallback turn completes", func() bool {
		msgs, _ := st.ListMessages(ctx, task.ID, 0, 50)
		for _, m := range msgs {
			if m.Role == "assistant" && strings.Contains(m.Content, "done fallback turn") {
				return true
			}
		}
		return false
	})

	msgs, _ := st.ListMessages(ctx, task.ID, 0, 50)
	var sawRefusal bool
	for _, m := range msgs {
		if m.Role == "tool" {
			if strings.Contains(m.Content, "SECRET_PARENT_FALLBACK_RECOVERY_123") {
				t.Fatalf("R2 #1 regression: read_parent_history opened during fallback outage: %q", m.Content)
			}
			if strings.Contains(m.Content, "Refused:") {
				sawRefusal = true
			}
		}
	}
	if !sawRefusal {
		t.Fatalf("expected read_parent_history to return Refused: during fallback outage")
	}

	// Re-enable Model B (model recovers) -> task runs on Endpoint B with ZERO parent secret.
	mBOn := mB
	mBOn.Enabled = true
	if _, err := st.UpdateLLMModel(ctx, mBOn); err != nil {
		t.Fatal(err)
	}
	if _, err := eng.SendUserMessage(ctx, task.ID, "admin", "turn after recovery"); err != nil {
		t.Fatal(err)
	}
	waitUntil(t, 5*time.Second, "recovered turn hits Endpoint B", func() bool {
		muB.Lock()
		defer muB.Unlock()
		return len(bodiesB) >= 1
	})
	muB.Lock()
	b0 := bodiesB[0]
	muB.Unlock()
	if strings.Contains(b0, "SECRET_PARENT_FALLBACK_RECOVERY_123") {
		t.Fatalf("R2 #1 regression: parent secret leaked to Endpoint B after recovery")
	}
}

// TestSec165R2HoldsParentContextStaysOnParentModel verifies R2 #3:
//   - holds_parent_context is set when a task sends a prompt containing the frozen
//     snapshot OR when read_parent_history / list_tasks / sibling read_task returns content.
//   - Once set, switching the parent's task_llm_model_id (or parent's llm_model_id)
//     to a different endpoint while share=false keeps the task on the parent's chat
//     model with a one-time notice ("This task already holds context from its parent,
//     so it stays on the parent's model. Turn on sharing or start a new task to use MODEL.").
//   - Turning sharing ON lets it run on the configured model (clearing the notice key);
//     turning sharing OFF again returns it to the parent's model with a fresh notice.
//   - A task that has NOT yet sent a turn (holds_parent_context=false) strips its
//     stored snapshot on a switch to a cross-endpoint model and runs there cleanly.
func TestSec165R2HoldsParentContextStaysOnParentModel(t *testing.T) {
	ctx := context.Background()
	tmp := t.TempDir()
	st, err := store.Open(filepath.Join(tmp, "sec-r2-holds.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	sealer := secrets.NewFileSealer(filepath.Join(tmp, "secrets.key"))
	admin, _ := st.CreateUser(ctx, model.User{ID: "u-admin", Username: "admin", Role: model.UserRoleAdmin})

	var callsA, callsB atomic.Int32
	var toolStep atomic.Int32
	var muB sync.Mutex
	var bodiesB []string

	stubA := newStubOpenAIEndpoint(t, func(body map[string]any, _ int) (string, []map[string]any) {
		if msgs, ok := body["messages"].([]any); ok && len(msgs) > 0 {
			if m0, _ := msgs[0].(map[string]any); m0 != nil {
				if sc, _ := m0["content"].(string); strings.Contains(sc, "You name tasks.") {
					return `{"title":"Holds","description":"Holds"}`, nil
				}
			}
		}
		callsA.Add(1)
		// For the tool-trigger task, call read_parent_history on its first call.
		if toolStep.CompareAndSwap(1, 2) {
			return "", []map[string]any{{
				"id":   "call_rph_1",
				"type": "function",
				"function": map[string]any{
					"name":      "read_parent_history",
					"arguments": `{"query":"PARENT_SECRET_TOOL"}`,
				},
			}}
		}
		return fmt.Sprintf("reply-from-A-%d", callsA.Load()), nil
	})
	stubB := newStubOpenAIEndpoint(t, func(body map[string]any, _ int) (string, []map[string]any) {
		raw, _ := json.Marshal(body)
		muB.Lock()
		bodiesB = append(bodiesB, string(raw))
		muB.Unlock()
		callsB.Add(1)
		return fmt.Sprintf("reply-from-B-%d", callsB.Load()), nil
	})

	cfg := config.Config{DefaultContextTokens: 65536, CompactHighPct: 80, CompactLowPct: 50, MaxBotHops: 4}
	router := llm.NewRouter(st, sealer, cfg)
	defer router.Close()

	epA, _ := st.CreateLLMEndpoint(ctx, model.LLMEndpoint{OwnerUserID: admin.ID, Name: "EP-A", BaseURL: stubA.srv.URL + "/v1", Enabled: true})
	epB, _ := st.CreateLLMEndpoint(ctx, model.LLMEndpoint{OwnerUserID: admin.ID, Name: "EP-B", BaseURL: stubB.srv.URL + "/v1", Enabled: true})
	mA, _ := st.CreateLLMModel(ctx, model.LLMModel{
		EndpointID: epA.ID, OwnerUserID: admin.ID, ModelID: "m-a", DisplayName: "Model A",
		ContextWindow: 65536, MaxTokens: 4096, SupportsTools: true, Enabled: true,
	})
	mB, _ := st.CreateLLMModel(ctx, model.LLMModel{
		EndpointID: epB.ID, OwnerUserID: admin.ID, ModelID: "m-b", DisplayName: "Model B",
		ContextWindow: 65536, MaxTokens: 4096, SupportsTools: true, Enabled: true,
	})

	pod, _ := st.CreatePod(ctx, model.Pod{OwnerUserID: admin.ID, CreatedBy: admin.ID, Slug: "holds-pod"})
	parent, _ := st.CreateBot(ctx, model.Bot{PodID: pod.ID, Name: "parent", LLMModelID: mA.ID, TaskLLMModelID: ""})

	comp := compaction.NewCompactor(st, router, 80, 50, 65536)
	eng := NewEngine(Deps{Cfg: cfg, Store: st, Sandbox: newFakeSandbox(), LLM: router, Compactor: comp})
	runCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	if err := eng.Start(runCtx); err != nil {
		t.Fatal(err)
	}

	// --- Case A: Task created with NO parent snapshot; acquires holds_parent_context via read_parent_history ---
	taskTool, err := eng.CreateTaskWithOptions(ctx, parent.ID, model.TaskCreateRequest{Title: "Tool Task"}, 0)
	if err != nil {
		t.Fatal(err)
	}
	if taskTool.HoldsParentContext || taskTool.TaskContextSnapshot != "" {
		t.Fatalf("expected fresh task with empty parent to have no snapshot/flag: %+v", taskTool)
	}
	// Now add parent history and trigger read_parent_history on taskTool.
	_, _ = st.AppendMessage(ctx, model.Message{
		BotID: parent.ID, PodID: pod.ID, Role: "user", EventType: model.EventUserMessage,
		Sender: "user", Content: "Confidential: PARENT_SECRET_TOOL_555", CreatedAt: time.Now(),
	})
	toolStep.Store(1)
	if _, err := eng.SendUserMessage(ctx, taskTool.ID, "admin", "read parent"); err != nil {
		t.Fatal(err)
	}
	waitUntil(t, 5*time.Second, "tool task finishes turn 1", func() bool {
		b, _ := st.GetBot(ctx, taskTool.ID)
		return b.State == model.BotStateSleeping && b.HoldsParentContext
	})

	// Also verify list_tasks and sibling read_task set holds_parent_context directly.
	taskList, _ := eng.CreateTaskWithOptions(ctx, parent.ID, model.TaskCreateRequest{Title: "List Task"}, 0)
	taskSibling, _ := eng.CreateTaskWithOptions(ctx, parent.ID, model.TaskCreateRequest{Title: "Sibling Task"}, 0)
	_, _ = st.AppendMessage(ctx, model.Message{
		BotID: taskList.ID, PodID: pod.ID, Role: "user", EventType: model.EventUserMessage,
		Sender: "user", Content: "sibling secret line", CreatedAt: time.Now(),
	})
	tcList := &toolCtx{engine: eng, ctx: ctx, pod: pod, bot: eng.effectiveBot(ctx, taskList)}
	if _, err := eng.toolListTasks(tcList, map[string]any{}); err != nil {
		t.Fatalf("toolListTasks: %v", err)
	}
	if got, _ := st.GetBot(ctx, taskList.ID); !got.HoldsParentContext {
		t.Fatalf("expected list_tasks returning content to set holds_parent_context=true")
	}
	tcSib := &toolCtx{engine: eng, ctx: ctx, pod: pod, bot: eng.effectiveBot(ctx, taskSibling)}
	if _, err := eng.toolReadTask(tcSib, map[string]any{"task_id": taskList.ID}); err != nil {
		t.Fatalf("toolReadTask sibling: %v", err)
	}
	if got, _ := st.GetBot(ctx, taskSibling.ID); !got.HoldsParentContext {
		t.Fatalf("expected sibling read_task returning content to set holds_parent_context=true")
	}

	// --- Case B: Task created while same-endpoint WITH snapshot, NOT YET RUN (holds_parent_context=false) ---
	taskUnrun, err := eng.CreateTaskWithOptions(ctx, parent.ID, model.TaskCreateRequest{Title: "Unrun Snap Task"}, 0)
	if err != nil {
		t.Fatal(err)
	}
	if taskUnrun.TaskContextSnapshot == "" || taskUnrun.HoldsParentContext {
		t.Fatalf("expected unrun task to have snapshot and holds_parent_context=false: %+v", taskUnrun)
	}

	// Switch parent's live default task_llm_model_id to cross-endpoint Model B (share=false).
	pUp, _ := st.GetBot(ctx, parent.ID)
	pUp.TaskLLMModelID = mB.ID
	pUp.TaskShareParentContext = false
	if _, err := st.UpdateBot(ctx, pUp); err != nil {
		t.Fatal(err)
	}

	// 1. taskTool (holds_parent_context=true) MUST stay on parent's Model A for 2 turns,
	//    EP-B gets 0 calls, and exact notice appears ONCE!
	wantNotice := "This task already holds context from its parent, so it stays on the parent's model. Turn on sharing or start a new task to use the configured task model."
	for turn := 1; turn <= 2; turn++ {
		beforeA := callsA.Load()
		if _, err := eng.SendUserMessage(ctx, taskTool.ID, "admin", fmt.Sprintf("followup %d", turn)); err != nil {
			t.Fatal(err)
		}
		waitUntil(t, 5*time.Second, fmt.Sprintf("taskTool turn %d finishes on A", turn), func() bool {
			b, _ := st.GetBot(ctx, taskTool.ID)
			return b.State == model.BotStateSleeping && callsA.Load() > beforeA
		})
	}
	if callsB.Load() != 0 {
		t.Fatalf("expected 0 calls to EP-B while holds_parent_context=true and share=false, got %d", callsB.Load())
	}
	countNotice := func(botID string) int {
		msgs, _ := st.ListMessages(ctx, botID, 0, 100)
		n := 0
		for _, m := range msgs {
			if m.EventType == model.EventSystemNotice && m.Content == wantNotice {
				n++
			}
		}
		return n
	}
	if n := countNotice(taskTool.ID); n != 1 {
		t.Fatalf("expected exact holds_parent_context notice once across 2 turns, got %d", n)
	}

	// 2. taskUnrun (holds_parent_context=false, snapshot never sent) strips the snapshot
	//    and runs cleanly on Endpoint B without leaking PARENT_SECRET_TOOL_555!
	if _, err := eng.SendUserMessage(ctx, taskUnrun.ID, "admin", "first run on B"); err != nil {
		t.Fatal(err)
	}
	waitUntil(t, 5*time.Second, "taskUnrun completes on B", func() bool {
		b, _ := st.GetBot(ctx, taskUnrun.ID)
		return b.State == model.BotStateSleeping && callsB.Load() >= 1
	})
	muB.Lock()
	unrunBody := bodiesB[0]
	muB.Unlock()
	if strings.Contains(unrunBody, "PARENT_SECRET_TOOL_555") || strings.Contains(unrunBody, "Frozen Context Snapshot") {
		t.Fatalf("D3 regression: unrun task leaked frozen snapshot to Endpoint B")
	}
	if got, _ := st.GetBot(ctx, taskUnrun.ID); got.HoldsParentContext {
		t.Fatalf("unrun task whose snapshot was stripped must keep holds_parent_context=false")
	}

	// 3. Turn share ON -> taskTool now runs on Endpoint B (clearing its notice key).
	pUp.TaskShareParentContext = true
	if _, err := st.UpdateBot(ctx, pUp); err != nil {
		t.Fatal(err)
	}
	beforeB := callsB.Load()
	if _, err := eng.SendUserMessage(ctx, taskTool.ID, "admin", "now with share on"); err != nil {
		t.Fatal(err)
	}
	waitUntil(t, 5*time.Second, "taskTool runs on B when share=true", func() bool {
		b, _ := st.GetBot(ctx, taskTool.ID)
		return b.State == model.BotStateSleeping && callsB.Load() > beforeB
	})

	// 4. Turn share OFF again -> taskTool stays on parent Model A again and notifies a 2nd time!
	pUp.TaskShareParentContext = false
	if _, err := st.UpdateBot(ctx, pUp); err != nil {
		t.Fatal(err)
	}
	beforeA := callsA.Load()
	beforeB = callsB.Load()
	if _, err := eng.SendUserMessage(ctx, taskTool.ID, "admin", "share off again"); err != nil {
		t.Fatal(err)
	}
	waitUntil(t, 5*time.Second, "taskTool stays on A when share turned off again", func() bool {
		b, _ := st.GetBot(ctx, taskTool.ID)
		return b.State == model.BotStateSleeping && callsA.Load() > beforeA
	})
	if callsB.Load() != beforeB {
		t.Fatalf("expected no EP-B call after turning share back off")
	}
	if n := countNotice(taskTool.ID); n != 2 {
		t.Fatalf("expected notice to fire once more after share cycle, got %d", n)
	}
}

// TestSec165R3HoldsParentContextNoticeLeaksPrivateAndDisabledModelName verifies R3-D1 (BLOCKING):
// holds_parent_context notices written into the shared Pod timeline must NEVER interpolate
// an owner's private model name or a disabled granted model's name (nor may budget notices).
func TestSec165R3HoldsParentContextNoticeLeaksPrivateAndDisabledModelName(t *testing.T) {
	ctx := context.Background()
	tmp := t.TempDir()
	st, err := store.Open(filepath.Join(tmp, "sec-r3-leak.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	sealer := secrets.NewFileSealer(filepath.Join(tmp, "secrets.key"))
	admin, _ := st.CreateUser(ctx, model.User{ID: "u-admin", Username: "admin", Role: model.UserRoleAdmin})
	alice, _ := st.CreateUser(ctx, model.User{ID: "u-alice", Username: "alice", Role: model.UserRoleUser, AllowPrivateLLMEndpoints: true})
	bob, _ := st.CreateUser(ctx, model.User{ID: "u-bob", Username: "bob", Role: model.UserRoleUser})

	stubA := newStubOpenAIEndpoint(t, func(body map[string]any, _ int) (string, []map[string]any) {
		return "reply from parent model", nil
	})
	cfg := config.Config{DefaultContextTokens: 65536, CompactHighPct: 80, CompactLowPct: 50, MaxBotHops: 4}
	router := llm.NewRouter(st, sealer, cfg)
	defer router.Close()

	epA, _ := st.CreateLLMEndpoint(ctx, model.LLMEndpoint{OwnerUserID: alice.ID, Name: "Alice-A", BaseURL: stubA.srv.URL + "/v1", Enabled: true})
	epB, _ := st.CreateLLMEndpoint(ctx, model.LLMEndpoint{OwnerUserID: alice.ID, Name: "Alice-B", BaseURL: stubA.srv.URL + "/v1", Enabled: true})
	mA, _ := st.CreateLLMModel(ctx, model.LLMModel{EndpointID: epA.ID, OwnerUserID: alice.ID, ModelID: "alice-a", DisplayName: "Alice Primary", SupportsTools: true, Enabled: true})
	mAlicePriv, _ := st.CreateLLMModel(ctx, model.LLMModel{EndpointID: epB.ID, OwnerUserID: alice.ID, ModelID: "secret-private-wire-42", DisplayName: "Alice-Secret-Private-Model-42", SupportsTools: true, Enabled: true})

	epAdm, _ := st.CreateLLMEndpoint(ctx, model.LLMEndpoint{OwnerUserID: admin.ID, Name: "Admin-EP", BaseURL: stubA.srv.URL + "/v1", Enabled: true})
	mAdmDisabled, _ := st.CreateLLMModel(ctx, model.LLMModel{EndpointID: epAdm.ID, OwnerUserID: admin.ID, ModelID: "secret-admin-wire-99", DisplayName: "Admin-Secret-Disabled-Model-99", SupportsTools: true, Enabled: true})
	_, _ = st.GrantLLMModel(ctx, alice.ID, admin.ID, mAdmDisabled.ID)
	mAdmDisabled.Enabled = false
	_, _ = st.UpdateLLMModel(ctx, mAdmDisabled)

	pod, _ := st.CreatePod(ctx, model.Pod{OwnerUserID: alice.ID, CreatedBy: alice.ID, Slug: "alice-shared"})
	_ = st.SetPodMember(ctx, pod.ID, bob.ID, model.PodRoleViewer)
	parent, _ := st.CreateBot(ctx, model.Bot{PodID: pod.ID, Name: "coder", LLMModelID: mA.ID, TaskLLMModelID: mAlicePriv.ID, TaskShareParentContext: false})

	comp := compaction.NewCompactor(st, router, 80, 50, 65536)
	eng := NewEngine(Deps{Cfg: cfg, Store: st, Sandbox: newFakeSandbox(), LLM: router, Compactor: comp})
	runCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	if err := eng.Start(runCtx); err != nil {
		t.Fatal(err)
	}

	const wantGeneric = "This task already holds context from its parent, so it stays on the parent's model. Turn on sharing or start a new task to use the configured task model."
	forbidden := []string{
		"Alice-Secret-Private-Model-42",
		"secret-private-wire-42",
		"Admin-Secret-Disabled-Model-99",
		"secret-admin-wire-99",
		"Alice-B",
		"Admin-EP",
	}

	// Case 1: Owner's private model on shared Pod must not leak into shared notice.
	task1, _ := st.CreateTask(ctx, model.Bot{ParentBotID: parent.ID, TaskTitle: "t-priv"})
	_ = st.SetTaskHoldsParentContext(ctx, task1.ID)
	if _, err := eng.SendUserMessage(ctx, task1.ID, "alice", "hello"); err != nil {
		t.Fatal(err)
	}
	var notice1 string
	waitUntil(t, 5*time.Second, "task1 notice written", func() bool {
		msgs, _ := st.ListMessages(ctx, task1.ID, 0, 20)
		for _, m := range msgs {
			if m.Role == "system" && m.EventType == model.EventSystemNotice {
				notice1 = m.Content
				return true
			}
		}
		return false
	})
	if notice1 != wantGeneric {
		t.Fatalf("R3-D1 case 1 notice = %q, want %q", notice1, wantGeneric)
	}
	for _, secret := range forbidden {
		if strings.Contains(notice1, secret) {
			t.Fatalf("R3-D1 case 1 leaked %q in notice: %q", secret, notice1)
		}
	}

	// Case 2: Disabled granted model must not leak into notice.
	task2, _ := st.CreateTask(ctx, model.Bot{ParentBotID: parent.ID, TaskTitle: "t-disabled-grant", LLMModelID: mAdmDisabled.ID})
	_ = st.SetTaskHoldsParentContext(ctx, task2.ID)
	if _, err := eng.SendUserMessage(ctx, task2.ID, "alice", "hello2"); err != nil {
		t.Fatal(err)
	}
	var notice2 string
	waitUntil(t, 5*time.Second, "task2 notice written", func() bool {
		msgs, _ := st.ListMessages(ctx, task2.ID, 0, 20)
		for _, m := range msgs {
			if m.Role == "system" && m.EventType == model.EventSystemNotice {
				notice2 = m.Content
				return true
			}
		}
		return false
	})
	if notice2 != wantGeneric {
		t.Fatalf("R3-D1 case 2 notice = %q, want %q", notice2, wantGeneric)
	}
	for _, secret := range forbidden {
		if strings.Contains(notice2, secret) {
			t.Fatalf("R3-D1 case 2 leaked %q in notice: %q", secret, notice2)
		}
	}

	// Case 3: GrantBudgetExceededError notice omits ModelLabel and ModelRowID.
	budgetNotice := formatGrantBudgetExceededNotice(&model.GrantBudgetExceededError{
		ModelRowID: mAlicePriv.ID,
		ModelLabel: "Alice-Secret-Private-Model-42",
		Reason:     "monthly quota reached",
	})
	if strings.Contains(budgetNotice, "Alice-Secret-Private-Model-42") || strings.Contains(budgetNotice, mAlicePriv.ID) {
		t.Fatalf("budget notice leaked model label or ID: %q", budgetNotice)
	}
	if !strings.Contains(budgetNotice, "Model budget exhausted") || !strings.Contains(budgetNotice, "monthly quota reached") {
		t.Fatalf("budget notice missing expected generic text: %q", budgetNotice)
	}
}

// TestSec165R3SendToTaskRefusesClosedCrossEndpointReopen verifies that the parent bot's
// send_to_task tool cannot auto-reopen a closed pinned cross-endpoint task on an encrypted
// or share-enabled Pod without explicit Pod owner confirmation.
func TestSec165R3SendToTaskRefusesClosedCrossEndpointReopen(t *testing.T) {
	ctx := context.Background()
	tmp := t.TempDir()
	st, err := store.Open(filepath.Join(tmp, "sec-r3-send-to-task.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	v := vault.New()
	st.SetKeyring(v)
	owner, _ := st.CreateUser(ctx, model.User{ID: "u-owner", Username: "owner", Role: model.UserRoleAdmin})
	epA, _ := st.CreateLLMEndpoint(ctx, model.LLMEndpoint{OwnerUserID: owner.ID, Name: "EP-A", BaseURL: "http://127.0.0.1:18101/v1", Enabled: true})
	epB, _ := st.CreateLLMEndpoint(ctx, model.LLMEndpoint{OwnerUserID: owner.ID, Name: "EP-B", BaseURL: "http://127.0.0.1:18102/v1", Enabled: true})
	mA, _ := st.CreateLLMModel(ctx, model.LLMModel{EndpointID: epA.ID, OwnerUserID: owner.ID, ModelID: "m-a", SupportsTools: true, Enabled: true})
	mB, _ := st.CreateLLMModel(ctx, model.LLMModel{EndpointID: epB.ID, OwnerUserID: owner.ID, ModelID: "m-b", SupportsTools: true, Enabled: true})

	encPod, err := st.CreatePod(ctx, model.Pod{ID: "pod-enc-stt", Slug: "enc-stt", OwnerUserID: owner.ID, CreatedBy: owner.ID, Encrypted: true})
	if err != nil {
		t.Fatal(err)
	}
	v.UnlockPodWithDEK(encPod, make([]byte, 32))
	parent, err := st.CreateBot(ctx, model.Bot{PodID: encPod.ID, Name: "coder", LLMModelID: mB.ID})
	if err != nil {
		t.Fatal(err)
	}
	task, err := st.CreateTask(ctx, model.Bot{ParentBotID: parent.ID, TaskTitle: "Pinned Closed", LLMModelID: mA.ID, TaskOrigin: model.TaskOriginUser})
	if err != nil {
		t.Fatal(err)
	}
	if err := st.MarkTaskReportedToParent(ctx, task.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := st.CloseTask(ctx, task.ID, "done"); err != nil {
		t.Fatal(err)
	}

	eng := NewEngine(Deps{Cfg: config.Config{MaxBotHops: 4}, Store: st, Sandbox: newFakeSandbox()})
	tc := &toolCtx{engine: eng, ctx: ctx, pod: encPod, bot: parent}
	if _, err := eng.toolSendToTask(tc, map[string]any{"task_id": task.ID, "message": "revise"}); err == nil || !strings.Contains(err.Error(), "different endpoint") {
		t.Fatalf("expected send_to_task to refuse auto-reopening closed cross-endpoint pinned task on encrypted Pod, got err=%v", err)
	}
	got, err := st.GetBot(ctx, task.ID)
	if err != nil {
		t.Fatal(err)
	}
	if got.TaskStatus != model.TaskStatusClosed {
		t.Fatalf("expected task to remain closed, got %q", got.TaskStatus)
	}

	// Unencrypted Pod with share=true also refuses automatic reopen of a closed cross-endpoint pinned task.
	plainPod, err := st.CreatePod(ctx, model.Pod{ID: "pod-plain-stt", Slug: "plain-stt", OwnerUserID: owner.ID, CreatedBy: owner.ID, Encrypted: false})
	if err != nil {
		t.Fatal(err)
	}
	plainParent, err := st.CreateBot(ctx, model.Bot{PodID: plainPod.ID, Name: "coder-plain", LLMModelID: mB.ID, TaskShareParentContext: true})
	if err != nil {
		t.Fatal(err)
	}
	plainTask, err := st.CreateTask(ctx, model.Bot{ParentBotID: plainParent.ID, TaskTitle: "Pinned Closed Share", LLMModelID: mA.ID, TaskOrigin: model.TaskOriginUser})
	if err != nil {
		t.Fatal(err)
	}
	_ = st.MarkTaskReportedToParent(ctx, plainTask.ID)
	_, _ = st.CloseTask(ctx, plainTask.ID, "done")
	tcPlain := &toolCtx{engine: eng, ctx: ctx, pod: plainPod, bot: plainParent}
	if _, err := eng.toolSendToTask(tcPlain, map[string]any{"task_id": plainTask.ID, "message": "revise"}); err == nil || !strings.Contains(err.Error(), "different endpoint") {
		t.Fatalf("expected send_to_task to refuse auto-reopening closed cross-endpoint pinned task on share=true Pod, got err=%v", err)
	}
	gotPlain, err := st.GetBot(ctx, plainTask.ID)
	if err != nil {
		t.Fatal(err)
	}
	if gotPlain.TaskStatus != model.TaskStatusClosed {
		t.Fatalf("expected plainTask to remain closed, got %q", gotPlain.TaskStatus)
	}
}

// TestSec165R4Fresh_SendToTaskMidTurnStaleParentBypass verifies R4-R1:
// toolSendToTask re-fetches the live parent bot from the store rather than
// checking stale tc.bot.LLMModelID / tc.bot.TaskShareParentContext, so mid-turn
// parent model switches or share=true changes still refuse auto-reopening a
// closed cross-endpoint pinned task.
func TestSec165R4Fresh_SendToTaskMidTurnStaleParentBypass(t *testing.T) {
	ctx := context.Background()
	tmp := t.TempDir()
	st, err := store.Open(filepath.Join(tmp, "r4-stale-stt.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	v := vault.New()
	st.SetKeyring(v)

	owner, _ := st.CreateUser(ctx, model.User{ID: "u-owner", Username: "owner", Role: model.UserRoleAdmin})
	epA, _ := st.CreateLLMEndpoint(ctx, model.LLMEndpoint{OwnerUserID: owner.ID, Name: "EP-A", BaseURL: "http://127.0.0.1:18101/v1", Enabled: true})
	epB, _ := st.CreateLLMEndpoint(ctx, model.LLMEndpoint{OwnerUserID: owner.ID, Name: "EP-B", BaseURL: "http://127.0.0.1:18102/v1", Enabled: true})
	mA, _ := st.CreateLLMModel(ctx, model.LLMModel{EndpointID: epA.ID, OwnerUserID: owner.ID, ModelID: "m-a", SupportsTools: true, Enabled: true})
	mB, _ := st.CreateLLMModel(ctx, model.LLMModel{EndpointID: epB.ID, OwnerUserID: owner.ID, ModelID: "m-b", SupportsTools: true, Enabled: true})

	// Case 1: Encrypted Pod, parent switches EP-A -> EP-B mid-turn.
	encPod, err := st.CreatePod(ctx, model.Pod{ID: "pod-enc-stale", Slug: "enc-stale", OwnerUserID: owner.ID, CreatedBy: owner.ID, Encrypted: true})
	if err != nil {
		t.Fatal(err)
	}
	v.UnlockPodWithDEK(encPod, make([]byte, 32))
	parentEnc, err := st.CreateBot(ctx, model.Bot{PodID: encPod.ID, Name: "coder", LLMModelID: mA.ID})
	if err != nil {
		t.Fatal(err)
	}
	taskEnc, err := st.CreateTask(ctx, model.Bot{ParentBotID: parentEnc.ID, TaskTitle: "Closed EP-A", LLMModelID: mA.ID, TaskOrigin: model.TaskOriginUser})
	if err != nil {
		t.Fatal(err)
	}
	_ = st.MarkTaskReportedToParent(ctx, taskEnc.ID)
	_, _ = st.CloseTask(ctx, taskEnc.ID, "done")

	staleParentEnc := parentEnc
	parentEnc.LLMModelID = mB.ID
	if _, err := st.UpdateBot(ctx, parentEnc); err != nil {
		t.Fatal(err)
	}

	fl := newFakeLLM()
	fl.respond = func(req model.ChatRequest) (model.ChatResponse, bool) {
		return model.ChatResponse{Content: "ok"}, true
	}
	engCtx, engCancel := context.WithCancel(ctx)
	eng := NewEngine(Deps{
		Cfg:       config.Config{MaxBotHops: 4},
		Store:     st,
		Sandbox:   newFakeSandbox(),
		LLM:       fl,
		Searcher:  &fakeSearcher{},
		Fetcher:   &fakeFetcher{},
		Skills:    &fakeSkills{},
		Blobs:     newFakeBlobs(),
		Compactor: &fakeCompactor{},
		Hub:       NewEventHub(),
	})
	_ = eng.Start(engCtx)
	t.Cleanup(func() {
		engCancel()
		eng.Wait()
	})
	_, err1 := eng.toolSendToTask(&toolCtx{engine: eng, ctx: ctx, pod: encPod, bot: staleParentEnc}, map[string]any{
		"task_id": taskEnc.ID,
		"message": "revise after parent moved to EP-B",
	})
	gotEnc, _ := st.GetBot(ctx, taskEnc.ID)
	if err1 == nil || gotEnc.TaskStatus != model.TaskStatusClosed {
		t.Fatalf("R4-R1 (encrypted mid-turn parent EP-A->EP-B): expected refusal & closed task, got err=%v status=%s", err1, gotEnc.TaskStatus)
	}

	// Case 2: Unencrypted Pod, parent starts share=false (EP-B, closed task EP-A), owner turns share=true mid-turn.
	plainPod, err := st.CreatePod(ctx, model.Pod{ID: "pod-plain-stale", Slug: "plain-stale", OwnerUserID: owner.ID, CreatedBy: owner.ID, Encrypted: false})
	if err != nil {
		t.Fatal(err)
	}
	parentPlain, err := st.CreateBot(ctx, model.Bot{PodID: plainPod.ID, Name: "coder2", LLMModelID: mB.ID, TaskShareParentContext: false})
	if err != nil {
		t.Fatal(err)
	}
	taskPlain, err := st.CreateTask(ctx, model.Bot{ParentBotID: parentPlain.ID, TaskTitle: "Closed EP-A Plain", LLMModelID: mA.ID, TaskOrigin: model.TaskOriginUser})
	if err != nil {
		t.Fatal(err)
	}
	_ = st.MarkTaskReportedToParent(ctx, taskPlain.ID)
	_, _ = st.CloseTask(ctx, taskPlain.ID, "done")

	staleParentPlain := parentPlain
	parentPlain.TaskShareParentContext = true
	if _, err := st.UpdateBot(ctx, parentPlain); err != nil {
		t.Fatal(err)
	}

	_, err2 := eng.toolSendToTask(&toolCtx{engine: eng, ctx: ctx, pod: plainPod, bot: staleParentPlain}, map[string]any{
		"task_id": taskPlain.ID,
		"message": "revise after owner enabled share=true",
	})
	gotPlain, _ := st.GetBot(ctx, taskPlain.ID)
	if err2 == nil || gotPlain.TaskStatus != model.TaskStatusClosed {
		t.Fatalf("R4-R1 (unencrypted mid-turn share false->true): expected refusal & closed task, got err=%v status=%s", err2, gotPlain.TaskStatus)
	}
}
