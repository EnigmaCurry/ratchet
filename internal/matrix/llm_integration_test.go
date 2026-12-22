package matrix

import (
	"context"
	"encoding/json"
	"fmt"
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

type noopSandbox struct {
	model.SandboxManager
}

func (*noopSandbox) EnsurePodResources(context.Context, model.Pod) error { return nil }
func (*noopSandbox) BeginTurn(string)                                    {}
func (*noopSandbox) EndTurn(string)                                      {}
func (*noopSandbox) SetExitCallback(func(model.ProcessExitNotice))       {}
func (*noopSandbox) SetVMStatusCallback(func(model.PodVMStatus))         {}
func (*noopSandbox) StartReaper(context.Context)                         {}
func (*noopSandbox) ReadRawFileIfActive(context.Context, model.Pod, string) (string, bool, error) {
	return "", false, nil
}
func (*noopSandbox) ListPodSkillFilesIfActive(context.Context, model.Pod, string) ([]model.SkillFileEntry, bool, error) {
	return nil, false, nil
}
func (*noopSandbox) PodStatus(context.Context, model.Pod) (model.PodVMStatus, error) {
	return model.PodVMStatus{State: "stopped"}, nil
}

func TestMatrixInboundLLMReadinessGateAndDormantGrant(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	st, err := store.Open(filepath.Join(dir, "matrix-llm.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	sealer := secrets.NewFileSealer(filepath.Join(dir, "secrets.key"))

	hs := newFakeHS(t)
	var llmCalls atomic.Int32
	fakeLLM := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		llmCalls.Add(1)
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = w.Write([]byte("data: {\"choices\":[{\"delta\":{\"content\":\"matrix llm reply\"},\"finish_reason\":\"stop\"}]}\n\ndata: [DONE]\n\n"))
	}))
	t.Cleanup(fakeLLM.Close)

	admin, err := st.CreateUser(ctx, model.User{ID: "u-admin", Username: "admin", Role: model.UserRoleAdmin})
	if err != nil {
		t.Fatal(err)
	}
	bob, err := st.CreateUser(ctx, model.User{ID: "u-bob", Username: "bob", Role: model.UserRoleUser})
	if err != nil {
		t.Fatal(err)
	}
	pod, err := st.CreatePod(ctx, model.Pod{Slug: "bobpod", DisplayName: "Bob Pod", OwnerUserID: bob.ID, CreatedBy: bob.ID})
	if err != nil {
		t.Fatal(err)
	}
	bot, err := st.CreateBot(ctx, model.Bot{PodID: pod.ID, Name: "helper", DisplayName: "Helper"})
	if err != nil {
		t.Fatal(err)
	}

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
	logs := actor.NewLogBuffer(50, hub)
	comp := compaction.NewCompactor(st, router, 80, 50, 65536)
	eng := actor.NewEngine(actor.Deps{
		Cfg:       cfg,
		Store:     st,
		Sandbox:   &noopSandbox{},
		LLM:       router,
		Compactor: comp,
		Hub:       hub,
		Logs:      logs,
	})
	engCtx, engCancel := context.WithCancel(ctx)
	t.Cleanup(engCancel)
	if err := eng.Start(engCtx); err != nil {
		t.Fatal(err)
	}

	b := New(cfg, st, eng, hub)
	bCtx, bCancel := context.WithCancel(ctx)
	b.Start(bCtx)
	t.Cleanup(func() {
		bCancel()
		b.Wait()
	})

	if err := st.CompleteMatrixLink(ctx, model.MatrixLink{UserID: bob.ID, MXID: me, VerifiedAt: time.Now()}); err != nil {
		t.Fatal(err)
	}
	if err := b.SetPodEnabled(ctx, pod, true); err != nil {
		t.Fatal(err)
	}
	var room model.MatrixRoom
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if r, err := st.GetMatrixRoom(ctx, bot.ID); err == nil && r.State == model.MatrixRoomActive {
			room = r
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	if room.RoomID == "" {
		t.Fatal("timed out waiting for active Matrix room")
	}

	seq := 0
	sendEv := func(body string) Event {
		seq++
		raw, _ := json.Marshal(map[string]string{"msgtype": "m.text", "body": body})
		return Event{
			ID:        fmt.Sprintf("$llm-ev-%d", seq),
			RoomID:    room.RoomID,
			Sender:    me,
			Type:      "m.room.message",
			Timestamp: time.Now().UnixMilli() + 1000,
			Content:   raw,
		}
	}
	waitBodies := func(wantCount int) []string {
		t.Helper()
		dl := time.Now().Add(5 * time.Second)
		for time.Now().Before(dl) {
			if got := hs.bodies(room.RoomID); len(got) >= wantCount {
				return got
			}
			time.Sleep(10 * time.Millisecond)
		}
		t.Fatalf("timed out waiting for %d Matrix messages, got %d: %q", wantCount, len(hs.bodies(room.RoomID)), hs.bodies(room.RoomID))
		return nil
	}

	// 1. No LLM configured for Bob -> permanent refusal (200 OK), notice posted,
	//    nothing stored in timeline, no LLM call made, event marked seen.
	ev1 := sendEv("hello without llm")
	if err := b.HandleTransaction(ctx, "txn-no-llm", []Event{ev1}); err != nil {
		t.Fatalf("no-LLM refusal returned error (would 503-retry): %v", err)
	}
	bodies := waitBodies(1)
	if !strings.Contains(bodies[0], "no working LLM model is configured") || !strings.Contains(bodies[0], b.deepLink(bot.ID)) {
		t.Fatalf("unexpected no-LLM notice: %q", bodies[0])
	}
	if msgs, _ := st.ListMessages(ctx, bot.ID, 0, 100); len(msgs) != 0 {
		t.Fatalf("prompt was stored despite no LLM configured: %d messages", len(msgs))
	}
	if seen, _ := st.HasMatrixSeenEvent(ctx, ev1.ID); !seen {
		t.Fatalf("refused event %s not marked seen", ev1.ID)
	}

	// 2. Admin grants a working model to Bob and Bob sets it as Account Default ->
	//    Matrix message succeeds and bot's reply bridges back to Matrix.
	ep, err := st.CreateLLMEndpoint(ctx, model.LLMEndpoint{
		OwnerUserID: admin.ID,
		Name:        "Admin Secret GPU",
		BaseURL:     fakeLLM.URL + "/v1",
		Enabled:     true,
	})
	if err != nil {
		t.Fatal(err)
	}
	mShared, err := st.CreateLLMModel(ctx, model.LLMModel{
		EndpointID:    ep.ID,
		OwnerUserID:   admin.ID,
		ModelID:       "shared-model",
		DisplayName:   "Shared Model",
		SupportsTools: true,
		Enabled:       true,
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := st.GrantLLMModel(ctx, bob.ID, admin.ID, mShared.ID); err != nil {
		t.Fatal(err)
	}
	if err := st.SetUserDefaultLLMModel(ctx, bob.ID, mShared.ID); err != nil {
		t.Fatal(err)
	}

	ev2 := sendEv("hello with shared grant")
	if err := b.HandleTransaction(ctx, "txn-with-grant", []Event{ev2}); err != nil {
		t.Fatalf("HandleTransaction with live grant: %v", err)
	}
	bodies = waitBodies(2)
	if !strings.Contains(bodies[1], "matrix llm reply") {
		t.Fatalf("expected bridged LLM reply, got %q", bodies[1])
	}
	if llmCalls.Load() != 1 {
		t.Fatalf("expected 1 LLM call, got %d", llmCalls.Load())
	}

	// 3. Admin is demoted -> grant becomes dormant -> Bob's next Matrix prompt
	//    is refused once (200 OK), NOT appended to timeline, NOT sent to LLM,
	//    sanitized notice posted with no admin/endpoint leak.
	admin.Role = model.UserRoleUser
	if _, err := st.UpdateUserAdmin(ctx, admin); err != nil {
		t.Fatal(err)
	}
	msgsBefore := 0
	if msgs, _ := st.ListMessages(ctx, bot.ID, 0, 100); msgs != nil {
		msgsBefore = len(msgs)
	}
	ev3 := sendEv("hello after grantor demoted")
	if err := b.HandleTransaction(ctx, "txn-dormant-grant", []Event{ev3}); err != nil {
		t.Fatalf("dormant-grant refusal returned error: %v", err)
	}
	bodies = waitBodies(3)
	if !strings.Contains(bodies[2], "no working LLM model is configured") || !strings.Contains(bodies[2], b.deepLink(bot.ID)) {
		t.Fatalf("unexpected dormant-grant notice: %q", bodies[2])
	}
	if strings.Contains(bodies[2], "Admin Secret GPU") || strings.Contains(bodies[2], fakeLLM.URL) {
		t.Fatalf("dormant-grant notice leaked endpoint details: %q", bodies[2])
	}
	if msgs, _ := st.ListMessages(ctx, bot.ID, 0, 100); len(msgs) != msgsBefore {
		t.Fatalf("prompt stored despite dormant grant: before=%d after=%d", msgsBefore, len(msgs))
	}
	if llmCalls.Load() != 1 {
		t.Fatalf("LLM was called despite dormant grant: calls=%d", llmCalls.Load())
	}
	if seen, _ := st.HasMatrixSeenEvent(ctx, ev3.ID); !seen {
		t.Fatalf("dormant-grant event %s not marked seen", ev3.ID)
	}

	// 4. Re-promote admin and pin a second model on the bot, then disable that
	//    pinned model while Account Default remains healthy -> fail closed with
	//    ErrBotModelUnavailable notice (no silent fallback to Account Default).
	admin.Role = model.UserRoleAdmin
	if _, err := st.UpdateUserAdmin(ctx, admin); err != nil {
		t.Fatal(err)
	}
	mPinned, err := st.CreateLLMModel(ctx, model.LLMModel{
		EndpointID:    ep.ID,
		OwnerUserID:   admin.ID,
		ModelID:       "pinned-model",
		DisplayName:   "Pinned Model",
		SupportsTools: true,
		Enabled:       true,
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := st.GrantLLMModel(ctx, bob.ID, admin.ID, mPinned.ID); err != nil {
		t.Fatal(err)
	}
	bot.LLMModelID = mPinned.ID
	if _, err := st.UpdateBot(ctx, bot); err != nil {
		t.Fatal(err)
	}
	mPinned.Enabled = false
	if _, err := st.UpdateLLMModel(ctx, mPinned); err != nil {
		t.Fatal(err)
	}
	ev4 := sendEv("hello with disabled pinned model")
	if err := b.HandleTransaction(ctx, "txn-pinned-disabled", []Event{ev4}); err != nil {
		t.Fatalf("pinned-disabled refusal returned error: %v", err)
	}
	bodies = waitBodies(4)
	if !strings.Contains(bodies[3], "selected LLM model is unavailable") || !strings.Contains(bodies[3], b.deepLink(bot.ID)) {
		t.Fatalf("unexpected pinned-unavailable notice: %q", bodies[3])
	}
	if strings.Contains(bodies[3], "Pinned Model") || strings.Contains(bodies[3], "Admin Secret GPU") {
		t.Fatalf("pinned-unavailable notice leaked model/endpoint details: %q", bodies[3])
	}
	if llmCalls.Load() != 1 {
		t.Fatalf("LLM was called despite disabled pinned model: calls=%d", llmCalls.Load())
	}

	// 5. Secrets key unavailable (transient server error) must NOT be treated
	//    as a permanent refusal: returns error (503 retry), event not marked seen.
	encKey, err := sealer.Seal("sk-secret-test", secrets.EndpointAAD(admin.ID, ep.ID, "api_key"))
	if err != nil {
		t.Fatal(err)
	}
	ep.APIKeyEnc = encKey
	if _, err := st.UpdateLLMEndpoint(ctx, ep); err != nil {
		t.Fatal(err)
	}
	bot.LLMModelID = ""
	if _, err := st.UpdateBot(ctx, bot); err != nil {
		t.Fatal(err)
	}
	noSealerRouter := llm.NewRouter(st, nil, cfg)
	t.Cleanup(noSealerRouter.Close)
	engNoSealer := actor.NewEngine(actor.Deps{
		Cfg:       cfg,
		Store:     st,
		Sandbox:   &noopSandbox{},
		LLM:       noSealerRouter,
		Compactor: compaction.NewCompactor(st, noSealerRouter, 80, 50, 65536),
		Hub:       hub,
		Logs:      logs,
	})
	b.engine = engNoSealer
	ev5 := sendEv("hello while secrets key missing")
	if err := b.HandleTransaction(ctx, "txn-secrets-err", []Event{ev5}); err == nil {
		t.Fatal("expected secrets.ErrKeyUnavailable to be treated as transient (503 retry), got nil")
	}
	if seen, _ := st.HasMatrixSeenEvent(ctx, ev5.ID); seen {
		t.Fatalf("transient secrets error event %s must not be marked seen", ev5.ID)
	}
}

func TestMatrixInboundTurnRecordsLLMUsage(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	st, err := store.Open(filepath.Join(dir, "matrix-usage.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	sealer := secrets.NewFileSealer(filepath.Join(dir, "secrets.key"))

	hs := newFakeHS(t)
	var llmCalls atomic.Int32
	fakeLLM := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		llmCalls.Add(1)
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = w.Write([]byte(
			"data: {\"choices\":[{\"delta\":{\"content\":\"matrix usage reply\"},\"finish_reason\":\"stop\"}]}\n\n" +
				"data: {\"choices\":[],\"usage\":{\"prompt_tokens\":111,\"completion_tokens\":29,\"prompt_tokens_details\":{\"cached_tokens\":40}}}\n\n" +
				"data: [DONE]\n\n",
		))
	}))
	t.Cleanup(fakeLLM.Close)

	admin, err := st.CreateUser(ctx, model.User{ID: "u-admin", Username: "admin", Role: model.UserRoleAdmin})
	if err != nil {
		t.Fatal(err)
	}
	bob, err := st.CreateUser(ctx, model.User{ID: "u-bob", Username: "bob", Role: model.UserRoleUser})
	if err != nil {
		t.Fatal(err)
	}
	pod, err := st.CreatePod(ctx, model.Pod{Slug: "bobpod", DisplayName: "Bob Pod", OwnerUserID: bob.ID, CreatedBy: bob.ID})
	if err != nil {
		t.Fatal(err)
	}
	bot, err := st.CreateBot(ctx, model.Bot{PodID: pod.ID, Name: "helper", DisplayName: "Helper"})
	if err != nil {
		t.Fatal(err)
	}
	ep, err := st.CreateLLMEndpoint(ctx, model.LLMEndpoint{
		OwnerUserID: admin.ID,
		Name:        "Shared Endpoint",
		BaseURL:     fakeLLM.URL + "/v1",
		Enabled:     true,
	})
	if err != nil {
		t.Fatal(err)
	}
	mShared, err := st.CreateLLMModel(ctx, model.LLMModel{
		EndpointID:    ep.ID,
		OwnerUserID:   admin.ID,
		ModelID:       "shared-model",
		DisplayName:   "Shared Model",
		SupportsTools: true,
		Enabled:       true,
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := st.GrantLLMModel(ctx, bob.ID, admin.ID, mShared.ID); err != nil {
		t.Fatal(err)
	}
	if err := st.SetUserDefaultLLMModel(ctx, bob.ID, mShared.ID); err != nil {
		t.Fatal(err)
	}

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
	logs := actor.NewLogBuffer(50, hub)
	comp := compaction.NewCompactor(st, router, 80, 50, 65536)
	eng := actor.NewEngine(actor.Deps{
		Cfg:       cfg,
		Store:     st,
		Sandbox:   &noopSandbox{},
		LLM:       router,
		Compactor: comp,
		Hub:       hub,
		Logs:      logs,
	})
	engCtx, engCancel := context.WithCancel(ctx)
	t.Cleanup(engCancel)
	if err := eng.Start(engCtx); err != nil {
		t.Fatal(err)
	}

	b := New(cfg, st, eng, hub)
	bCtx, bCancel := context.WithCancel(ctx)
	b.Start(bCtx)
	t.Cleanup(func() {
		bCancel()
		b.Wait()
	})

	if err := st.CompleteMatrixLink(ctx, model.MatrixLink{UserID: bob.ID, MXID: me, VerifiedAt: time.Now()}); err != nil {
		t.Fatal(err)
	}
	if err := b.SetPodEnabled(ctx, pod, true); err != nil {
		t.Fatal(err)
	}
	var room model.MatrixRoom
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if r, err := st.GetMatrixRoom(ctx, bot.ID); err == nil && r.State == model.MatrixRoomActive {
			room = r
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	if room.RoomID == "" {
		t.Fatal("timed out waiting for active Matrix room")
	}

	raw1, _ := json.Marshal(map[string]string{"msgtype": "m.text", "body": "hello from matrix"})
	ev1 := Event{
		ID:        "$usage-ev-1",
		RoomID:    room.RoomID,
		Sender:    me,
		Type:      "m.room.message",
		Timestamp: time.Now().UnixMilli() + 1000,
		Content:   raw1,
	}
	if err := b.HandleTransaction(ctx, "txn-usage-1", []Event{ev1}); err != nil {
		t.Fatalf("HandleTransaction: %v", err)
	}
	dl := time.Now().Add(5 * time.Second)
	for time.Now().Before(dl) {
		if got := hs.bodies(room.RoomID); len(got) >= 1 && strings.Contains(got[0], "matrix usage reply") {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	if got := hs.bodies(room.RoomID); len(got) == 0 || !strings.Contains(got[0], "matrix usage reply") {
		t.Fatalf("expected bridged reply, got %q", got)
	}

	// Revoke grant -> next Matrix message is refused before dispatch and must
	// record zero additional usage rows.
	if err := st.RevokeLLMModelGrant(ctx, admin.ID, mShared.ID, bob.ID); err != nil {
		t.Fatal(err)
	}
	raw2, _ := json.Marshal(map[string]string{"msgtype": "m.text", "body": "after revoke"})
	ev2 := Event{
		ID:        "$usage-ev-2",
		RoomID:    room.RoomID,
		Sender:    me,
		Type:      "m.room.message",
		Timestamp: time.Now().UnixMilli() + 2000,
		Content:   raw2,
	}
	if err := b.HandleTransaction(ctx, "txn-usage-2", []Event{ev2}); err != nil {
		t.Fatalf("HandleTransaction after revoke: %v", err)
	}
	dl = time.Now().Add(5 * time.Second)
	for time.Now().Before(dl) {
		if len(hs.bodies(room.RoomID)) >= 2 {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	if llmCalls.Load() != 1 {
		t.Fatalf("expected exactly 1 upstream LLM call, got %d", llmCalls.Load())
	}

	// Flush async usage writer synchronously before asserting ledger state.
	engCancel()
	router.Close()

	bobReport, err := st.QueryUserLLMUsage(ctx, model.LLMUsageQuery{SpenderUserID: bob.ID})
	if err != nil {
		t.Fatalf("QueryUserLLMUsage(bob): %v", err)
	}
	if bobReport.Totals.Calls != 1 || bobReport.Totals.PromptTokens != 111 || bobReport.Totals.CompletionTokens != 29 || bobReport.Totals.EstimatedCalls != 0 {
		t.Fatalf("unexpected bob totals: %+v", bobReport.Totals)
	}
	if bobReport.Totals.CachedPromptTokens == nil || *bobReport.Totals.CachedPromptTokens != 40 {
		t.Fatalf("expected cached_prompt_tokens=40, got %v", bobReport.Totals.CachedPromptTokens)
	}
	if len(bobReport.ByModel) != 1 || bobReport.ByModel[0].LLMModelID != mShared.ID || bobReport.ByModel[0].EndpointOwnerUserID != admin.ID {
		t.Fatalf("unexpected by_model: %+v", bobReport.ByModel)
	}
	if len(bobReport.ByBot) != 1 || bobReport.ByBot[0].BotID != bot.ID {
		t.Fatalf("unexpected by_bot: %+v", bobReport.ByBot)
	}
	if len(bobReport.ByPurpose) != 1 || bobReport.ByPurpose[0].Purpose != model.UsagePurposeTurn {
		t.Fatalf("unexpected by_purpose: %+v", bobReport.ByPurpose)
	}

	// Spend must be attributed to Bob (spender), not Admin (endpoint owner).
	adminReport, err := st.QueryUserLLMUsage(ctx, model.LLMUsageQuery{SpenderUserID: admin.ID})
	if err != nil {
		t.Fatalf("QueryUserLLMUsage(admin): %v", err)
	}
	if adminReport.Totals.Calls != 0 {
		t.Fatalf("expected 0 spend calls for admin, got %+v", adminReport.Totals)
	}
}
