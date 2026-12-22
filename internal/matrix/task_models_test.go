package matrix

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/EnigmaCurry/ratchet/internal/actor"
	"github.com/EnigmaCurry/ratchet/internal/compaction"
	"github.com/EnigmaCurry/ratchet/internal/config"
	"github.com/EnigmaCurry/ratchet/internal/llm"
	"github.com/EnigmaCurry/ratchet/internal/model"
	"github.com/EnigmaCurry/ratchet/internal/secrets"
	"github.com/EnigmaCurry/ratchet/internal/store"
)

// TestMatrixTurnOnTaskUsesTaskModelAndAttributesUsage verifies decision #10:
// a Pod turn originating from Matrix that lands in a task resolves the task's
// model (not the parent's) via the shared overlay and attributes usage to the
// task model with (parent.ID, task.ID).
func TestMatrixTurnOnTaskUsesTaskModelAndAttributesUsage(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	st, err := store.Open(filepath.Join(dir, "matrix-task-model.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	sealer := secrets.NewFileSealer(filepath.Join(dir, "secrets.key"))

	var callsA, callsB atomic.Int32
	srvA := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		callsA.Add(1)
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = w.Write([]byte("data: {\"choices\":[{\"delta\":{\"content\":\"from parent model A\"},\"finish_reason\":\"stop\"}],\"usage\":{\"prompt_tokens\":30,\"completion_tokens\":10}}\n\ndata: [DONE]\n\n"))
	}))
	t.Cleanup(srvA.Close)
	srvB := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		callsB.Add(1)
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = w.Write([]byte("data: {\"choices\":[{\"delta\":{\"content\":\"from task model B\"},\"finish_reason\":\"stop\"}],\"usage\":{\"prompt_tokens\":45,\"completion_tokens\":15}}\n\ndata: [DONE]\n\n"))
	}))
	t.Cleanup(srvB.Close)

	admin, err := st.CreateUser(ctx, model.User{ID: "u-admin", Username: "admin", Role: model.UserRoleAdmin})
	if err != nil {
		t.Fatal(err)
	}
	epA, _ := st.CreateLLMEndpoint(ctx, model.LLMEndpoint{OwnerUserID: admin.ID, Name: "EP-A", BaseURL: srvA.URL + "/v1", Enabled: true})
	epB, _ := st.CreateLLMEndpoint(ctx, model.LLMEndpoint{OwnerUserID: admin.ID, Name: "EP-B", BaseURL: srvB.URL + "/v1", Enabled: true})
	mA, _ := st.CreateLLMModel(ctx, model.LLMModel{EndpointID: epA.ID, OwnerUserID: admin.ID, ModelID: "m-a", SupportsTools: true, Enabled: true})
	mB, _ := st.CreateLLMModel(ctx, model.LLMModel{EndpointID: epB.ID, OwnerUserID: admin.ID, ModelID: "m-b", SupportsTools: true, Enabled: true})

	pod, _ := st.CreatePod(ctx, model.Pod{Slug: "mpod", OwnerUserID: admin.ID, CreatedBy: admin.ID})
	parent, _ := st.CreateBot(ctx, model.Bot{PodID: pod.ID, Name: "helper", LLMModelID: mA.ID, TaskLLMModelID: mB.ID})
	task, _ := st.CreateTask(ctx, model.Bot{PodID: pod.ID, ParentBotID: parent.ID, TaskTitle: "Matrix task", TaskOrigin: model.TaskOriginUser})

	hs := newFakeHS(t)
	cfg := config.Config{
		PublicURL:            "https://ratchet.test",
		MatrixHomeserverURL:  hs.URL,
		MatrixServerName:     "example.com",
		MatrixASToken:        strings.Repeat("a", 64),
		MatrixHSToken:        strings.Repeat("b", 64),
		MatrixPrefix:         "ratchet",
		DefaultContextTokens: 65536,
		CompactHighPct:       80,
		CompactLowPct:        50,
		MaxBotHops:           4,
	}
	router := llm.NewRouter(st, sealer, cfg)
	t.Cleanup(router.Close)

	hub := actor.NewEventHub()
	eng := actor.NewEngine(actor.Deps{
		Cfg: cfg, Store: st, Sandbox: &noopSandbox{}, LLM: router,
		Compactor: compaction.NewCompactor(st, router, 80, 50, 65536),
		Hub:       hub, Logs: actor.NewLogBuffer(50, hub),
	})
	engCtx, engCancel := context.WithCancel(ctx)
	t.Cleanup(engCancel)
	if err := eng.Start(engCtx); err != nil {
		t.Fatal(err)
	}

	// Deliver a Matrix-originated user message directly onto the task.
	if _, err := eng.SendUserMessageFrom(ctx, task.ID, admin.Username, "hello from matrix into task", model.MessageOriginMatrix, "matrix:$ev-task-1"); err != nil {
		t.Fatalf("SendUserMessageFrom: %v", err)
	}
	deadline := time.Now().Add(4 * time.Second)
	for time.Now().Before(deadline) {
		b, _ := st.GetBot(ctx, task.ID)
		if b.State == model.BotStateSleeping && callsB.Load() >= 1 {
			break
		}
		time.Sleep(15 * time.Millisecond)
	}
	if callsB.Load() != 1 {
		t.Fatalf("expected Matrix turn on task to hit task model B (callsB=%d, callsA=%d)", callsB.Load(), callsA.Load())
	}
	if err := router.FlushUsage(ctx); err != nil {
		t.Fatal(err)
	}
	rep, err := st.QueryUserLLMUsage(ctx, model.LLMUsageQuery{SpenderUserID: admin.ID})
	if err != nil {
		t.Fatal(err)
	}
	var sawB bool
	for _, m := range rep.ByModel {
		if m.LLMModelID == mB.ID && m.Calls >= 1 {
			sawB = true
		}
	}
	if !sawB {
		t.Fatalf("expected usage attributed to task model mB, got %+v", rep.ByModel)
	}
	_ = json.Marshal
}

// TestMatrixGrantBudgetExceededIsPermanentDeliveryRefusal verifies D6:
// ErrGrantBudgetExceeded is on permanentDeliveryErrors so Matrix acknowledges
// the transaction immediately (no 503 retry loop) and posts a sanitized refusal
// notice without leaking raw internal error details.
func TestMatrixGrantBudgetExceededIsPermanentDeliveryRefusal(t *testing.T) {
	budgetErr := &model.GrantBudgetExceededError{
		ModelRowID: "secret-model-row-id",
		Reason:     "internal-endpoint-secret-detail",
	}
	if !isPermanentDeliveryError(budgetErr) {
		t.Fatalf("expected GrantBudgetExceededError to be a permanent delivery error")
	}
	notice := refusalNotice(budgetErr, "https://ratchet.test/bots/b1")
	if !strings.Contains(notice, "budget is exhausted") || !strings.Contains(notice, "https://ratchet.test/bots/b1") {
		t.Fatalf("unexpected refusalNotice: %q", notice)
	}
	if strings.Contains(notice, "secret-model-row-id") || strings.Contains(notice, "internal-endpoint-secret-detail") {
		t.Fatalf("refusalNotice must not leak raw error details: %q", notice)
	}

	e := newEnv(t)
	e.link()
	e.enable()
	ctx := context.Background()

	before := len(e.hs.bodies(e.room().RoomID))
	e.eng.err = budgetErr
	ev := e.event(me, "hello over budget")
	if err := e.b.HandleTransaction(ctx, "txn-budget-refusal", []Event{ev}); err != nil {
		t.Fatalf("HandleTransaction returned error for ErrGrantBudgetExceeded (must ack without 503 retry): %v", err)
	}
	e.eventually("budget refusal notice posted", func() bool {
		return len(e.hs.bodies(e.room().RoomID)) == before+1
	})
	bodies := e.hs.bodies(e.room().RoomID)
	last := bodies[len(bodies)-1]
	if !strings.Contains(last, "budget is exhausted") || !strings.Contains(last, e.b.deepLink(e.bot.ID)) {
		t.Fatalf("room refusal notice = %q, want budget exhausted notice with deep link", last)
	}
	if strings.Contains(last, "internal-endpoint-secret-detail") {
		t.Fatalf("room refusal notice leaked raw error detail: %q", last)
	}
}
