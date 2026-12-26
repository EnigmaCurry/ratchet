package server_test

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/EnigmaCurry/ratchet/internal/actor"
	"github.com/EnigmaCurry/ratchet/internal/auth"
	"github.com/EnigmaCurry/ratchet/internal/compaction"
	"github.com/EnigmaCurry/ratchet/internal/config"
	"github.com/EnigmaCurry/ratchet/internal/llm"
	"github.com/EnigmaCurry/ratchet/internal/model"
	"github.com/EnigmaCurry/ratchet/internal/secrets"
	"github.com/EnigmaCurry/ratchet/internal/server"
	"github.com/EnigmaCurry/ratchet/internal/store"
)

func newStage2SecServer(t *testing.T, withActor bool) (*server.Server, *store.SQLiteStore, *secrets.Sealer, *llm.Router, *actor.Engine, string) {
	t.Helper()
	dir := t.TempDir()
	st, err := store.Open(filepath.Join(dir, "ratchet.db"))
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })

	keyPath := filepath.Join(dir, "auth", "secrets.key")
	sealer := secrets.NewFileSealer(keyPath)
	sealer.SetHasSealedDataCheck(func() (bool, error) {
		return st.HasSealedSecrets(context.Background())
	})
	st.SetSealer(sealer)
	cfg := config.Config{
		AuthMode:             "proxy",
		AuthUserHeader:       "X-Test-User",
		DataDir:              dir,
		SecretsKeyFile:       keyPath,
		DefaultContextTokens: 131072,
		CompactHighPct:       80,
		CompactLowPct:        50,
	}
	router := llm.NewRouter(st, sealer, cfg)
	t.Cleanup(router.Close)

	hub := actor.NewEventHub()
	var eng *actor.Engine
	deps := server.Deps{
		Cfg:             cfg,
		Store:           st,
		Hub:             hub,
		Secrets:         sealer,
		LLM:             router,
		LLMRouter:       router,
		AuthMiddleware:  auth.Middleware("X-Test-User", ""),
		UserFromContext: auth.UserFromContext,
		VerifyWebhook:   auth.VerifyWebhook,
	}
	if withActor {
		comp := compaction.NewCompactor(st, router, 80, 50, 131072)
		eng = actor.NewEngine(actor.Deps{
			Cfg:       cfg,
			Store:     st,
			Sandbox:   newFakeSandbox(),
			LLM:       router,
			Compactor: comp,
			Hub:       hub,
		})
		runCtx, cancel := context.WithCancel(context.Background())
		if err := eng.Start(runCtx); err != nil {
			t.Fatalf("eng.Start: %v", err)
		}
		t.Cleanup(cancel)
		deps.Actor = eng
	}

	srv := server.New(deps)
	return srv, st, sealer, router, eng, keyPath
}

// TestStage2SecRegression_D1_GranteeTestEndpointForbidden verifies D1:
// POST /api/account/llm/models/{id}/test (and every other owner-only LLM route)
// returns 404 for grantees, fires 0 upstream requests, never mutates the
// grantor's model row, and never leaks the grantor's BaseURL.
func TestStage2SecRegression_D1_GranteeTestEndpointForbidden(t *testing.T) {
	ctx := context.Background()
	const adminSecret = "sk-admin-grantor-secret-999999"
	var upstreamHits atomic.Int32

	fakeProvider := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		upstreamHits.Add(1)
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = w.Write([]byte("data: {\"choices\":[{\"delta\":{\"content\":\"plain ok\"},\"finish_reason\":\"stop\"}]}\n\ndata: [DONE]\n\n"))
	}))
	defer fakeProvider.Close()

	srv, st, sealer, _, _, _ := newStage2SecServer(t, false)
	admin, _ := st.CreateUser(ctx, model.User{ID: "admin-1", Username: "admin", Role: model.UserRoleAdmin})
	bob, _ := st.CreateUser(ctx, model.User{ID: "bob-1", Username: "bob", Role: model.UserRoleUser})

	epID := "ep-admin-private-1"
	keyEnc, err := sealer.Seal(adminSecret, secrets.EndpointAAD(admin.ID, epID, "api_key"))
	if err != nil {
		t.Fatalf("Seal: %v", err)
	}
	ep, _ := st.CreateLLMEndpoint(ctx, model.LLMEndpoint{
		ID:          epID,
		OwnerUserID: admin.ID,
		Name:        "Secret LAN GPU",
		BaseURL:     fakeProvider.URL + "/v1",
		APIKeyEnc:   keyEnc,
		APIKeyHint:  secrets.MaskAPIKey(adminSecret),
		Enabled:     true,
	})
	m, _ := st.CreateLLMModel(ctx, model.LLMModel{
		EndpointID:     ep.ID,
		OwnerUserID:    admin.ID,
		ModelID:        "qwen-lan",
		DisplayName:    "Qwen LAN",
		SupportsTools:  true,
		Enabled:        true,
		LastTestStatus: model.LLMTestStatusOK,
	})
	if _, err := st.GrantLLMModel(ctx, bob.ID, admin.ID, m.ID); err != nil {
		t.Fatalf("GrantLLMModel: %v", err)
	}

	deniedChecks := []struct {
		method, path string
		body         any
	}{
		{http.MethodPut, "/api/account/llm/endpoints/" + ep.ID, map[string]any{"name": "pwned"}},
		{http.MethodDelete, "/api/account/llm/endpoints/" + ep.ID, nil},
		{http.MethodGet, "/api/account/llm/endpoints/" + ep.ID + "/usage", nil},
		{http.MethodPost, "/api/account/llm/endpoints/" + ep.ID + "/test", nil},
		{http.MethodPost, "/api/account/llm/endpoints/" + ep.ID + "/discover", nil},
		{http.MethodPost, "/api/account/llm/discover", map[string]any{"endpoint_id": ep.ID, "base_url": "https://evil.example/v1"}},
		{http.MethodPost, "/api/account/llm/test-draft", map[string]any{"endpoint_id": ep.ID, "base_url": "https://evil.example/v1"}},
		{http.MethodPost, "/api/account/llm/models", map[string]any{"endpoint_id": ep.ID, "model_id": "injected"}},
		{http.MethodPut, "/api/account/llm/models/" + m.ID, map[string]any{"display_name": "pwned"}},
		{http.MethodDelete, "/api/account/llm/models/" + m.ID, nil},
		{http.MethodGet, "/api/account/llm/models/" + m.ID + "/usage", nil},
		{http.MethodPost, "/api/account/llm/models/" + m.ID + "/test", map[string]any{}},
	}
	for _, tc := range deniedChecks {
		rec := doAsUser(t, srv, bob.ID, tc.method, tc.path, tc.body)
		if rec.Code != http.StatusNotFound {
			t.Errorf("expected 404 for grantee %s %s, got %d: %s", tc.method, tc.path, rec.Code, rec.Body.String())
		}
		if strings.Contains(rec.Body.String(), fakeProvider.URL) || strings.Contains(rec.Body.String(), adminSecret) {
			t.Errorf("response leaked grantor URL or secret: %s", rec.Body.String())
		}
	}
	if upstreamHits.Load() != 0 {
		t.Fatalf("grantee triggered %d upstream probe(s)!", upstreamHits.Load())
	}
	afterM, _ := st.GetLLMModel(ctx, m.ID)
	if !afterM.SupportsTools || afterM.LastTestStatus != model.LLMTestStatusOK {
		t.Fatalf("grantor model row was mutated: %+v", afterM)
	}
}

// TestStage2SecRegression_D2_DisabledGrantorRevokesGranteeAccess verifies D2:
// Disabling a grantor account immediately revokes grantee access in
// ListAccessibleLLMModels, GetAccessibleLLMModel, /api/me, GET /api/account/llm,
// and ResolveBotModel (failing closed), and invalidates cached Router pools.
func TestStage2SecRegression_D2_DisabledGrantorRevokesGranteeAccess(t *testing.T) {
	ctx := context.Background()
	srv, st, sealer, router, _, _ := newStage2SecServer(t, false)

	admin1, _ := st.CreateUser(ctx, model.User{ID: "admin-1", Username: "admin1", Role: model.UserRoleAdmin})
	admin2, _ := st.CreateUser(ctx, model.User{ID: "admin-2", Username: "admin2", Role: model.UserRoleAdmin})
	bob, _ := st.CreateUser(ctx, model.User{ID: "bob-1", Username: "bob", Role: model.UserRoleUser})

	epID := "ep-public-openai"
	keyEnc, _ := sealer.Seal("sk-admin1-paid-openai-key", secrets.EndpointAAD(admin1.ID, epID, "api_key"))
	ep, _ := st.CreateLLMEndpoint(ctx, model.LLMEndpoint{
		ID:          epID,
		OwnerUserID: admin1.ID,
		Name:        "Admin1 Paid OpenAI",
		BaseURL:     "https://api.openai.com/v1",
		APIKeyEnc:   keyEnc,
		Enabled:     true,
	})
	m, _ := st.CreateLLMModel(ctx, model.LLMModel{
		EndpointID:  ep.ID,
		OwnerUserID: admin1.ID,
		ModelID:     "gpt-4o",
		Enabled:     true,
	})
	_, _ = st.GrantLLMModel(ctx, bob.ID, admin1.ID, m.ID)
	_ = st.SetUserDefaultLLMModel(ctx, bob.ID, m.ID)

	// Before disabling admin1, Bob is llm_ready=true.
	recMe := doAsUser(t, srv, bob.ID, http.MethodGet, "/api/me", nil)
	var meBefore model.MeResponse
	_ = json.Unmarshal(recMe.Body.Bytes(), &meBefore)
	if !meBefore.LLMReady {
		t.Fatalf("expected Bob llm_ready=true while grantor admin1 is active")
	}

	// Admin2 disables Admin1 via admin API.
	rec := doAsUser(t, srv, admin2.ID, http.MethodPut, "/api/admin/users/"+admin1.ID, map[string]any{"disabled": true})
	if rec.Code != http.StatusOK {
		t.Fatalf("disable admin1: %d %s", rec.Code, rec.Body.String())
	}

	// Bob must immediately become llm_ready=false, see 0 granted_models, and fail closed on ResolveBotModel.
	recMe = doAsUser(t, srv, bob.ID, http.MethodGet, "/api/me", nil)
	var meAfter model.MeResponse
	_ = json.Unmarshal(recMe.Body.Bytes(), &meAfter)
	if meAfter.LLMReady || meAfter.DefaultLLMModelID != "" {
		t.Fatalf("after disabling grantor, Bob must be llm_ready=false with empty default, got %+v", meAfter)
	}
	recAcct := doAsUser(t, srv, bob.ID, http.MethodGet, "/api/account/llm", nil)
	var acct struct {
		GrantedModels []model.GrantedLLMModelView `json:"granted_models"`
	}
	_ = json.Unmarshal(recAcct.Body.Bytes(), &acct)
	if len(acct.GrantedModels) != 0 {
		t.Fatalf("disabled grantor's models must not appear in granted_models: %+v", acct.GrantedModels)
	}

	bobPod, _ := st.CreatePod(ctx, model.Pod{OwnerUserID: bob.ID, CreatedBy: bob.ID, Slug: "bob-pod"})
	bobBot, _ := st.CreateBot(ctx, model.Bot{PodID: bobPod.ID, Name: "b"})
	if target, err := router.ResolveBotModel(ctx, bobPod, bobBot, "chat"); err == nil || !errors.Is(err, model.ErrNoLLMConfigured) {
		t.Fatalf("expected fail-closed ErrNoLLMConfigured for grantee of disabled grantor, got target=%+v err=%v", target, err)
	}
}

// TestStage2SecRegression_D3_GranteeAndCompactInfoLeaksBlocked verifies D3:
//
//	(a) GET /api/account/llm returns minimal GrantedLLMModelView (no owner_user_id, endpoint_id, last_test_json, or BaseURL),
//	(b) POST /api/bots/{id}/compact returns generic 500 when secrets.key is missing (never leaks keyPath),
//	(c) POST /api/bots/{id}/compact sanitizes upstream errors (never leaks grantor's BaseURL),
//	(d) POST /api/bots/{id}/compact for disabled shared endpoint never leaks grantor's Endpoint.Name.
func TestStage2SecRegression_D3_GranteeAndCompactInfoLeaksBlocked(t *testing.T) {
	ctx := context.Background()
	srv, st, sealer, _, _, keyPath := newStage2SecServer(t, true)

	admin, _ := st.CreateUser(ctx, model.User{ID: "admin-secret-uid", Username: "admin", Role: model.UserRoleAdmin})
	bob, _ := st.CreateUser(ctx, model.User{ID: "bob-1", Username: "bob", Role: model.UserRoleUser})

	deadSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {}))
	deadURL := deadSrv.URL + "/internal-tenant-secret-path/v1"
	deadSrv.Close()

	epID := "ep-admin-uuid-12345"
	keyEnc, err := sealer.Seal("sk-admin-key-1234567890", secrets.EndpointAAD(admin.ID, epID, "api_key"))
	if err != nil {
		t.Fatalf("Seal: %v", err)
	}
	ep, _ := st.CreateLLMEndpoint(ctx, model.LLMEndpoint{
		ID:          epID,
		OwnerUserID: admin.ID,
		Name:        "Admin-Secret-Infra-Name",
		BaseURL:     deadURL,
		APIKeyEnc:   keyEnc,
		Enabled:     true,
	})
	m, _ := st.CreateLLMModel(ctx, model.LLMModel{
		EndpointID:     ep.ID,
		OwnerUserID:    admin.ID,
		ModelID:        "qwen-internal",
		DisplayName:    "Shared Qwen",
		Enabled:        true,
		LastTestStatus: model.LLMTestStatusError,
		LastTestJSON:   `{"status":"error","error":"Post \"` + deadURL + `/chat/completions\": dial tcp: connection refused"}`,
	})
	_, _ = st.GrantLLMModel(ctx, bob.ID, admin.ID, m.ID)
	_ = st.SetUserDefaultLLMModel(ctx, bob.ID, m.ID)

	// D3a: GET /api/account/llm as Bob must contain ZERO grantor internals.
	rec := doAsUser(t, srv, bob.ID, http.MethodGet, "/api/account/llm", nil)
	body := rec.Body.String()
	for _, forbidden := range []string{admin.ID, epID, deadURL, "Admin-Secret-Infra-Name", "last_test_json", "owner_user_id", "endpoint_id"} {
		if strings.Contains(body, forbidden) {
			t.Fatalf("D3a violation: Bob's GET /api/account/llm leaked %q: %s", forbidden, body)
		}
	}
	if !strings.Contains(body, "Shared Qwen") {
		t.Fatalf("expected Shared Qwen display name in granted_models: %s", body)
	}

	bobPod, _ := st.CreatePod(ctx, model.Pod{OwnerUserID: bob.ID, CreatedBy: bob.ID, Slug: "bob-pod"})
	bobBot, _ := st.CreateBot(ctx, model.Bot{PodID: bobPod.ID, Name: "b"})
	for i := 0; i < 6; i++ {
		_, _ = st.AppendMessage(ctx, model.Message{BotID: bobBot.ID, PodID: bobPod.ID, Role: "user", EventType: model.EventUserMessage, Content: "hello message"})
		_, _ = st.AppendMessage(ctx, model.Message{BotID: bobBot.ID, PodID: bobPod.ID, Role: "assistant", EventType: model.EventAssistant, Content: "world reply"})
	}

	// D3c: Bob runs /compact when upstream is down -> must NOT leak deadURL.
	recComp := doAsUser(t, srv, bob.ID, http.MethodPost, "/api/bots/"+bobBot.ID+"/compact", nil)
	if recComp.Code == http.StatusOK {
		t.Fatalf("expected /compact failure when upstream is down")
	}
	if strings.Contains(recComp.Body.String(), deadURL) || strings.Contains(recComp.Body.String(), "internal-tenant-secret-path") {
		t.Fatalf("D3c violation: /compact leaked grantor BaseURL: %s", recComp.Body.String())
	}

	// D3d: Pin Bob's bot to granted model; disable grantor endpoint -> /compact 409 must NOT leak Endpoint.Name.
	bobBotPinned := bobBot
	bobBotPinned.LLMModelID = m.ID
	_, _ = st.UpdateBot(ctx, bobBotPinned)
	epDis := ep
	epDis.Enabled = false
	_, _ = st.UpdateLLMEndpoint(ctx, epDis)
	recDis := doAsUser(t, srv, bob.ID, http.MethodPost, "/api/bots/"+bobBot.ID+"/compact", nil)
	if recDis.Code != http.StatusConflict {
		t.Fatalf("expected 409 on disabled shared endpoint, got %d: %s", recDis.Code, recDis.Body.String())
	}
	if strings.Contains(recDis.Body.String(), "Admin-Secret-Infra-Name") {
		t.Fatalf("D3d violation: /compact 409 leaked grantor Endpoint.Name: %s", recDis.Body.String())
	}

	// D3b: Missing secrets.key -> /compact returns generic 500 without keyPath or Endpoint.Name.
	epDis.Enabled = true
	_, _ = st.UpdateLLMEndpoint(ctx, epDis)
	_ = os.Remove(keyPath)
	freshSealer := secrets.NewFileSealer(keyPath)
	freshSealer.SetHasSealedDataCheck(func() (bool, error) { return st.HasSealedSecrets(context.Background()) })
	cfg2 := config.Config{AuthMode: "proxy", AuthUserHeader: "X-Test-User", DataDir: filepath.Dir(filepath.Dir(keyPath)), SecretsKeyFile: keyPath, DefaultContextTokens: 131072, CompactHighPct: 80, CompactLowPct: 50}
	router2 := llm.NewRouter(st, freshSealer, cfg2)
	defer router2.Close()
	hub2 := actor.NewEventHub()
	eng2 := actor.NewEngine(actor.Deps{Cfg: cfg2, Store: st, Sandbox: newFakeSandbox(), LLM: router2, Compactor: compaction.NewCompactor(st, router2, 80, 50, 131072), Hub: hub2})
	ctx2, cancel2 := context.WithCancel(context.Background())
	_ = eng2.Start(ctx2)
	defer cancel2()
	srv2 := server.New(server.Deps{Cfg: cfg2, Store: st, Hub: hub2, Actor: eng2, Secrets: freshSealer, LLM: router2, LLMRouter: router2, AuthMiddleware: auth.Middleware("X-Test-User", ""), UserFromContext: auth.UserFromContext})

	recKey := doAsUser(t, srv2, bob.ID, http.MethodPost, "/api/bots/"+bobBot.ID+"/compact", nil)
	if recKey.Code != http.StatusInternalServerError {
		t.Fatalf("expected 500 on missing secrets.key, got %d: %s", recKey.Code, recKey.Body.String())
	}
	if strings.Contains(recKey.Body.String(), keyPath) || strings.Contains(recKey.Body.String(), "secrets.key") || strings.Contains(recKey.Body.String(), "Admin-Secret-Infra-Name") {
		t.Fatalf("D3b violation: /compact 500 leaked keyPath or endpoint name: %s", recKey.Body.String())
	}
}

// TestStage2SecRegression_D4_Gate409EnforcedEverywhere verifies D4:
// When a user has llm_ready == false, /tasks (description-only), /close
// (notify_parent=true), /secret, and authenticated /webhooks/{slug} all return
// 409 Conflict, while unauthenticated webhooks still return 401 (no oracle).
func TestStage2SecRegression_D4_Gate409EnforcedEverywhere(t *testing.T) {
	ctx := context.Background()
	srv, st, _, _, _, _ := newStage2SecServer(t, true)

	alice, _ := st.CreateUser(ctx, model.User{ID: "alice-1", Username: "alice", Role: model.UserRoleUser})
	pod, _ := st.CreatePod(ctx, model.Pod{OwnerUserID: alice.ID, CreatedBy: alice.ID, Slug: "alice-pod"})
	bot, _ := st.CreateBot(ctx, model.Bot{PodID: pod.ID, Name: "helper"})

	// D4a: POST /tasks with description only (prompt empty) -> 409 Conflict.
	recTask := doAsUser(t, srv, alice.ID, http.MethodPost, "/api/bots/"+bot.ID+"/tasks", map[string]any{
		"title":       "Blocked",
		"description": "start a turn via description fallback",
		"prompt":      "",
	})
	if recTask.Code != http.StatusConflict {
		t.Fatalf("D4a: POST /tasks (description only) expected 409, got %d: %s", recTask.Code, recTask.Body.String())
	}

	// Empty task (neither prompt nor description) does not start a turn -> still 201.
	recEmpty := doAsUser(t, srv, alice.ID, http.MethodPost, "/api/bots/"+bot.ID+"/tasks", map[string]any{
		"title": "Idle Task",
	})
	if recEmpty.Code != http.StatusCreated {
		t.Fatalf("idle task creation expected 201, got %d: %s", recEmpty.Code, recEmpty.Body.String())
	}
	var idleTask model.Bot
	_ = json.Unmarshal(recEmpty.Body.Bytes(), &idleTask)

	// D4c: POST /close with notify_parent=true -> 409 Conflict; notify_parent=false -> 200 OK.
	recCloseNotify := doAsUser(t, srv, alice.ID, http.MethodPost, "/api/bots/"+idleTask.ID+"/close", map[string]any{
		"notify_parent": true,
		"summary":       "wake parent",
	})
	if recCloseNotify.Code != http.StatusConflict {
		t.Fatalf("D4c: POST /close (notify_parent=true) expected 409, got %d: %s", recCloseNotify.Code, recCloseNotify.Body.String())
	}
	recCloseSilent := doAsUser(t, srv, alice.ID, http.MethodPost, "/api/bots/"+idleTask.ID+"/close", map[string]any{
		"notify_parent": false,
	})
	if recCloseSilent.Code != http.StatusOK {
		t.Fatalf("POST /close (notify_parent=false) expected 200, got %d: %s", recCloseSilent.Code, recCloseSilent.Body.String())
	}

	// D4b: Webhook with invalid auth -> 401 (no LLM readiness oracle); valid auth -> 409 Conflict!
	wh, err := st.CreateWebhook(ctx, model.Webhook{
		PodID:          pod.ID,
		Slug:           "alice-hook",
		TargetBotID:    bot.ID,
		SecretMode:     "bearer",
		SecretValue:    "wh-secret-1234567",
		PromptTemplate: "Hook fired: {{body}}",
		Enabled:        true,
	})
	if err != nil {
		t.Fatalf("CreateWebhook: %v", err)
	}
	reqBad := httptest.NewRequest(http.MethodPost, "/api/webhooks/"+wh.Slug, strings.NewReader(`{"ok":true}`))
	reqBad.Header.Set("Authorization", "Bearer wrong-secret")
	recBad := httptest.NewRecorder()
	srv.ServeHTTP(recBad, reqBad)
	if recBad.Code != http.StatusUnauthorized {
		t.Fatalf("unauthenticated webhook expected 401 (before LLM gate), got %d: %s", recBad.Code, recBad.Body.String())
	}

	reqGood := httptest.NewRequest(http.MethodPost, "/api/webhooks/"+wh.Slug, strings.NewReader(`{"ok":true}`))
	reqGood.Header.Set("Authorization", "Bearer wh-secret-1234567")
	recGood := httptest.NewRecorder()
	srv.ServeHTTP(recGood, reqGood)
	if recGood.Code != http.StatusConflict {
		t.Fatalf("D4b: authenticated webhook when !llm_ready expected 409, got %d: %s", recGood.Code, recGood.Body.String())
	}

	// D4d: POST /api/bots/{id}/secret -> 409 Conflict!
	spPayload, _ := json.Marshal(model.SecretPrompt{ID: "sec-1", Name: "API_TOKEN", Kind: "file", Path: "/workspace/tok"})
	_, _ = st.AppendMessage(ctx, model.Message{
		BotID:     bot.ID,
		PodID:     pod.ID,
		Role:      "assistant",
		EventType: model.EventSecretPrompt,
		Content:   string(spPayload),
	})
	recSec := doAsUser(t, srv, alice.ID, http.MethodPost, "/api/bots/"+bot.ID+"/secret", map[string]any{
		"secret_id": "sec-1",
		"cancelled": true,
	})
	if recSec.Code != http.StatusConflict {
		t.Fatalf("D4d: POST /secret when !llm_ready expected 409, got %d: %s", recSec.Code, recSec.Body.String())
	}
}

// TestStage2SecRegression_AtomicModelCapViaHTTP verifies transactional model cap under concurrent HTTP requests.
func TestStage2SecRegression_AtomicModelCapViaHTTP(t *testing.T) {
	ctx := context.Background()
	srv, st, _, _, _, _ := newStage2SecServer(t, false)
	admin, _ := st.CreateUser(ctx, model.User{ID: "cap-admin", Username: "cap-admin", Role: model.UserRoleAdmin})
	ep, _ := st.CreateLLMEndpoint(ctx, model.LLMEndpoint{
		OwnerUserID: admin.ID,
		Name:        "EP",
		BaseURL:     "http://127.0.0.1:8080/v1",
		Enabled:     true,
	})
	for i := 0; i < server.MaxLLMModelsPerEndpoint-2; i++ {
		if _, err := st.CreateLLMModel(ctx, model.LLMModel{
			EndpointID:  ep.ID,
			OwnerUserID: admin.ID,
			ModelID:     "pre-model-" + string(rune('0'+i/100)) + string(rune('0'+(i/10)%10)) + string(rune('0'+i%10)),
			Enabled:     true,
		}); err != nil {
			t.Fatalf("prefill %d: %v", i, err)
		}
	}
	const burst = 10
	var wg sync.WaitGroup
	var okCount atomic.Int32
	for i := 0; i < burst; i++ {
		i := i
		wg.Add(1)
		go func() {
			defer wg.Done()
			rec := doAsUser(t, srv, admin.ID, http.MethodPost, "/api/account/llm/models", map[string]any{
				"endpoint_id": ep.ID,
				"model_id":    "race-model-" + string(rune('a'+i)),
			})
			if rec.Code == http.StatusCreated {
				okCount.Add(1)
			}
		}()
	}
	wg.Wait()
	models, _ := st.ListLLMModelsByEndpoint(ctx, ep.ID)
	if len(models) != server.MaxLLMModelsPerEndpoint || okCount.Load() != 2 {
		t.Fatalf("atomic model cap failed: len=%d okCount=%d", len(models), okCount.Load())
	}
}

// TestStage2R2Regression_UserSettingsPreserveLLMDefaultsAndViceVersa verifies:
//   - Saving notifications, image settings, or TTS pronunciations never wipes
//     default_llm_model_id or default_vision_llm_model_id (llm_ready stays true),
//     nor wipes each other's settings (e.g. push_prefs_json).
//   - Saving/clearing LLM defaults never wipes notification, image, or TTS settings.
func TestStage2R2Regression_UserSettingsPreserveLLMDefaultsAndViceVersa(t *testing.T) {
	ctx := context.Background()
	srv, st, _ := newLLMTestServer(t, nil)
	admin, _ := st.CreateUser(ctx, model.User{ID: "u-settings", Username: "usettings", Role: model.UserRoleAdmin})

	ep, err := st.CreateLLMEndpoint(ctx, model.LLMEndpoint{
		OwnerUserID: admin.ID, Name: "Local", BaseURL: "http://127.0.0.1:8080/v1", Enabled: true,
	})
	if err != nil {
		t.Fatalf("CreateLLMEndpoint: %v", err)
	}
	chatM, _ := st.CreateLLMModel(ctx, model.LLMModel{
		EndpointID: ep.ID, OwnerUserID: admin.ID, ModelID: "chat-m", DisplayName: "Chat M", Enabled: true,
	})
	visM, _ := st.CreateLLMModel(ctx, model.LLMModel{
		EndpointID: ep.ID, OwnerUserID: admin.ID, ModelID: "vis-m", DisplayName: "Vis M", SupportsVision: true, Enabled: true,
	})

	// 1. Set both LLM chat and vision defaults.
	if rec := doAsUser(t, srv, admin.ID, http.MethodPut, "/api/account/llm/default", map[string]any{
		"llm_model_id":        chatM.ID,
		"vision_llm_model_id": visM.ID,
	}); rec.Code != http.StatusOK {
		t.Fatalf("set LLM defaults: %d %s", rec.Code, rec.Body.String())
	}

	assertLLMDefaultsIntact := func(step string) {
		t.Helper()
		rec := doAsUser(t, srv, admin.ID, http.MethodGet, "/api/me", nil)
		if rec.Code != http.StatusOK {
			t.Fatalf("%s: GET /api/me %d %s", step, rec.Code, rec.Body.String())
		}
		var me model.MeResponse
		_ = json.Unmarshal(rec.Body.Bytes(), &me)
		if !me.LLMReady || me.DefaultLLMModelID != chatM.ID || me.DefaultVisionLLMModelID != visM.ID {
			t.Fatalf("%s wiped LLM defaults: ready=%v chat=%q vision=%q (want true, %q, %q)",
				step, me.LLMReady, me.DefaultLLMModelID, me.DefaultVisionLLMModelID, chatM.ID, visM.ID)
		}
	}
	assertLLMDefaultsIntact("initial")

	// 2. Save notification preferences -> LLM defaults survive.
	if rec := doAsUser(t, srv, admin.ID, http.MethodPut, "/api/account/notifications", map[string]any{
		"enabled":               true,
		"replies_mode":          model.PushRepliesAsyncOnly,
		"always_push_alerts":    true,
		"redact_encrypted_pods": false,
	}); rec.Code != http.StatusOK {
		t.Fatalf("PUT /api/account/notifications: %d %s", rec.Code, rec.Body.String())
	}
	assertLLMDefaultsIntact("after notifications update")

	// 3. Save image settings -> LLM defaults AND push prefs survive.
	if rec := doAsUser(t, srv, admin.ID, http.MethodPut, "/api/account/image-settings", map[string]any{
		"image_base_url": "https://images.example.com/v1",
		"image_model":    "gpt-image-1",
		"image_api_key":  "sk-img-keep-me",
	}); rec.Code != http.StatusOK {
		t.Fatalf("PUT /api/account/image-settings: %d %s", rec.Code, rec.Body.String())
	}
	assertLLMDefaultsIntact("after image-settings update")

	// 4. Save TTS pronunciations -> LLM defaults, image settings, AND push prefs survive.
	if rec := doAsUser(t, srv, admin.ID, http.MethodPut, "/api/account/tts-pronunciations", map[string]any{
		"rules": []map[string]string{{"term": "kubectl", "spoken": "kube control"}},
	}); rec.Code != http.StatusOK {
		t.Fatalf("PUT /api/account/tts-pronunciations: %d %s", rec.Code, rec.Body.String())
	}
	assertLLMDefaultsIntact("after tts-pronunciations update")

	usBefore, err := st.GetUserSettings(ctx, admin.ID)
	if err != nil || usBefore == nil {
		t.Fatalf("GetUserSettings: %v %+v", err, usBefore)
	}
	if usBefore.ImageBaseURL != "https://images.example.com/v1" || usBefore.ImageAPIKey != "sk-img-keep-me" || usBefore.ImageModel != "gpt-image-1" {
		t.Fatalf("image settings lost after TTS update: %+v", usBefore)
	}
	if !strings.Contains(usBefore.TTSPronunciationsJSON, "kube control") {
		t.Fatalf("TTS pronunciations not saved: %+v", usBefore)
	}
	if !strings.Contains(usBefore.PushPrefsJSON, `"replies_mode":"async_only"`) || !strings.Contains(usBefore.PushPrefsJSON, `"redact_encrypted_pods":false`) {
		t.Fatalf("push_prefs_json wiped by image/TTS update: %q", usBefore.PushPrefsJSON)
	}

	// 5. Reverse direction: update LLM defaults (clear vision, re-set both) ->
	//    notification, image, and TTS settings all survive untouched.
	if rec := doAsUser(t, srv, admin.ID, http.MethodPut, "/api/account/llm/default", map[string]any{
		"vision_llm_model_id": "",
	}); rec.Code != http.StatusOK {
		t.Fatalf("clear vision default: %d %s", rec.Code, rec.Body.String())
	}
	if rec := doAsUser(t, srv, admin.ID, http.MethodPut, "/api/account/llm/default", map[string]any{
		"llm_model_id":        chatM.ID,
		"vision_llm_model_id": visM.ID,
	}); rec.Code != http.StatusOK {
		t.Fatalf("re-set LLM defaults: %d %s", rec.Code, rec.Body.String())
	}
	usAfter, err := st.GetUserSettings(ctx, admin.ID)
	if err != nil || usAfter == nil {
		t.Fatalf("GetUserSettings after reverse: %v", err)
	}
	if usAfter.ImageBaseURL != usBefore.ImageBaseURL ||
		usAfter.ImageAPIKey != usBefore.ImageAPIKey ||
		usAfter.ImageModel != usBefore.ImageModel ||
		usAfter.TTSPronunciationsJSON != usBefore.TTSPronunciationsJSON ||
		usAfter.PushPrefsJSON != usBefore.PushPrefsJSON ||
		usAfter.DefaultLLMModelID != chatM.ID ||
		usAfter.DefaultVisionLLMModelID != visM.ID {
		t.Fatalf("LLM default update clobbered other user_settings columns:\nbefore=%+v\nafter =%+v", usBefore, usAfter)
	}
}

// TestStage2R2Regression_AccountLLMUpdatedSSEScopedToOwnerAndLiveGrantees verifies
// that account_llm_updated SSE events are strictly scoped to the owner and users
// holding a live grant on the affected model/endpoint (and the affected user + their
// grantees on admin disable/enable) — never broadcast to unrelated users.
func TestStage2R2Regression_AccountLLMUpdatedSSEScopedToOwnerAndLiveGrantees(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	st, err := store.Open(filepath.Join(dir, "ratchet.db"))
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	defer st.Close()
	sealer := secrets.NewFileSealer(filepath.Join(dir, "auth", "secrets.key"))
	hub := actor.NewEventHub()
	cfg := config.Config{AuthMode: "proxy", AuthUserHeader: "X-Test-User", DataDir: dir, SecretsKeyFile: filepath.Join(dir, "auth", "secrets.key")}
	router := llm.NewRouter(st, sealer, cfg)
	defer router.Close()
	srv := server.New(server.Deps{
		Cfg:             cfg,
		Store:           st,
		Hub:             hub,
		Secrets:         sealer,
		LLM:             router,
		LLMRouter:       router,
		AuthMiddleware:  auth.Middleware("X-Test-User", ""),
		UserFromContext: auth.UserFromContext,
	})

	superAdmin, _ := st.CreateUser(ctx, model.User{ID: "u-super", Username: "super", Role: model.UserRoleAdmin})
	owner, _ := st.CreateUser(ctx, model.User{ID: "u-owner", Username: "owner", Role: model.UserRoleAdmin})
	grantee, _ := st.CreateUser(ctx, model.User{ID: "u-grantee", Username: "grantee", Role: model.UserRoleUser})
	bystander, _ := st.CreateUser(ctx, model.User{ID: "u-bystander", Username: "bystander", Role: model.UserRoleUser})

	_, ownerCh, unsubOwner := hub.SubscribeClientWithRole(owner.ID, true)
	defer unsubOwner()
	_, granteeCh, unsubGrantee := hub.SubscribeClientWithRole(grantee.ID, false)
	defer unsubGrantee()
	_, bystanderCh, unsubBystander := hub.SubscribeClientWithRole(bystander.ID, false)
	defer unsubBystander()

	drainCount := func(ch <-chan model.SSEEvent) int {
		n := 0
		for {
			select {
			case ev, open := <-ch:
				if !open {
					return n
				}
				if ev.Type == "account_llm_updated" {
					n++
				}
			default:
				return n
			}
		}
	}

	// Case A: Private endpoint/model with ZERO grants -> disable & delete notify ONLY owner.
	epPriv, _ := st.CreateLLMEndpoint(ctx, model.LLMEndpoint{
		OwnerUserID: owner.ID, Name: "Private EP", BaseURL: "http://127.0.0.1:8080/v1", Enabled: true,
	})
	mPriv, _ := st.CreateLLMModel(ctx, model.LLMModel{
		EndpointID: epPriv.ID, OwnerUserID: owner.ID, ModelID: "priv-m", Enabled: true,
	})
	if rec := doAsUser(t, srv, owner.ID, http.MethodPut, "/api/account/llm/models/"+mPriv.ID, map[string]any{"enabled": false}); rec.Code != http.StatusOK {
		t.Fatalf("disable mPriv: %d %s", rec.Code, rec.Body.String())
	}
	if rec := doAsUser(t, srv, owner.ID, http.MethodDelete, "/api/account/llm/models/"+mPriv.ID, nil); rec.Code != http.StatusOK {
		t.Fatalf("delete mPriv: %d %s", rec.Code, rec.Body.String())
	}
	if rec := doAsUser(t, srv, owner.ID, http.MethodPut, "/api/account/llm/endpoints/"+epPriv.ID, map[string]any{"enabled": false}); rec.Code != http.StatusOK {
		t.Fatalf("disable epPriv: %d %s", rec.Code, rec.Body.String())
	}
	if rec := doAsUser(t, srv, owner.ID, http.MethodDelete, "/api/account/llm/endpoints/"+epPriv.ID, nil); rec.Code != http.StatusOK {
		t.Fatalf("delete epPriv: %d %s", rec.Code, rec.Body.String())
	}
	if o, g, b := drainCount(ownerCh), drainCount(granteeCh), drainCount(bystanderCh); o != 4 || g != 0 || b != 0 {
		t.Fatalf("Case A (ungranted mutations): got owner=%d grantee=%d bystander=%d, want 4/0/0", o, g, b)
	}

	// Case B: Granted endpoint/model -> toggle & delete notify owner + grantee ONLY, never bystander.
	epShared, _ := st.CreateLLMEndpoint(ctx, model.LLMEndpoint{
		OwnerUserID: owner.ID, Name: "Shared EP", BaseURL: "http://127.0.0.1:8081/v1", Enabled: true,
	})
	mShared1, _ := st.CreateLLMModel(ctx, model.LLMModel{
		EndpointID: epShared.ID, OwnerUserID: owner.ID, ModelID: "shared-1", Enabled: true,
	})
	mShared2, _ := st.CreateLLMModel(ctx, model.LLMModel{
		EndpointID: epShared.ID, OwnerUserID: owner.ID, ModelID: "shared-2", Enabled: true,
	})
	_, _ = st.GrantLLMModel(ctx, grantee.ID, owner.ID, mShared1.ID)
	_, _ = st.GrantLLMModel(ctx, grantee.ID, owner.ID, mShared2.ID)

	if rec := doAsUser(t, srv, owner.ID, http.MethodPut, "/api/account/llm/models/"+mShared1.ID, map[string]any{"enabled": false}); rec.Code != http.StatusOK {
		t.Fatalf("disable mShared1: %d %s", rec.Code, rec.Body.String())
	}
	if rec := doAsUser(t, srv, owner.ID, http.MethodDelete, "/api/account/llm/models/"+mShared1.ID, nil); rec.Code != http.StatusOK {
		t.Fatalf("delete mShared1: %d %s", rec.Code, rec.Body.String())
	}
	if rec := doAsUser(t, srv, owner.ID, http.MethodPut, "/api/account/llm/endpoints/"+epShared.ID, map[string]any{"enabled": false}); rec.Code != http.StatusOK {
		t.Fatalf("disable epShared: %d %s", rec.Code, rec.Body.String())
	}
	if rec := doAsUser(t, srv, owner.ID, http.MethodPut, "/api/account/llm/endpoints/"+epShared.ID, map[string]any{"enabled": true}); rec.Code != http.StatusOK {
		t.Fatalf("re-enable epShared: %d %s", rec.Code, rec.Body.String())
	}
	if o, g, b := drainCount(ownerCh), drainCount(granteeCh), drainCount(bystanderCh); o != 4 || g != 4 || b != 0 {
		t.Fatalf("Case B (granted mutations): got owner=%d grantee=%d bystander=%d, want 4/4/0", o, g, b)
	}

	// Case C: Disabling/re-enabling grantor notifies grantor + live grantees ONLY, never bystander.
	// The disabling itself closes the grantor's stream.
	if rec := doAsUser(t, srv, superAdmin.ID, http.MethodPut, "/api/admin/users/"+owner.ID, map[string]any{"disabled": true}); rec.Code != http.StatusOK {
		t.Fatalf("disable owner: %d %s", rec.Code, rec.Body.String())
	}
	if n := drainCount(ownerCh); n != 0 {
		t.Fatalf("the disabled owner got %d events", n)
	}
	_, ownerCh, unsubOwner = hub.SubscribeClientWithRole(owner.ID, false)
	defer unsubOwner()
	if rec := doAsUser(t, srv, superAdmin.ID, http.MethodPut, "/api/admin/users/"+owner.ID, map[string]any{"disabled": false}); rec.Code != http.StatusOK {
		t.Fatalf("re-enable owner: %d %s", rec.Code, rec.Body.String())
	}
	if o, g, b := drainCount(ownerCh), drainCount(granteeCh), drainCount(bystanderCh); o != 1 || g != 2 || b != 0 {
		t.Fatalf("Case C (grantor disable/enable): got owner=%d grantee=%d bystander=%d, want 1/2/0", o, g, b)
	}

	// Deleting the shared endpoint notifies owner + live grantee ONLY, never bystander.
	if rec := doAsUser(t, srv, owner.ID, http.MethodDelete, "/api/account/llm/endpoints/"+epShared.ID, nil); rec.Code != http.StatusOK {
		t.Fatalf("delete epShared: %d %s", rec.Code, rec.Body.String())
	}
	if o, g, b := drainCount(ownerCh), drainCount(granteeCh), drainCount(bystanderCh); o != 1 || g != 1 || b != 0 {
		t.Fatalf("Case D (delete shared endpoint): got owner=%d grantee=%d bystander=%d, want 1/1/0", o, g, b)
	}
}
