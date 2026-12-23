package server_test

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/EnigmaCurry/ratchet/internal/actor"
	"github.com/EnigmaCurry/ratchet/internal/auth"
	"github.com/EnigmaCurry/ratchet/internal/config"
	"github.com/EnigmaCurry/ratchet/internal/llm"
	"github.com/EnigmaCurry/ratchet/internal/model"
	"github.com/EnigmaCurry/ratchet/internal/secrets"
	"github.com/EnigmaCurry/ratchet/internal/server"
	"github.com/EnigmaCurry/ratchet/internal/store"
)

// TestOnboardingGateFreshInstallAdminAndNormalUser verifies Stage 2 fresh install
// behaviour (no env vars): both an admin and a regular user start with
// llm_ready=false, are gated with 409 Conflict on /messages, /compact, and
// /tasks (with prompt), and unlock once they configure an endpoint + model +
// default (with normal users still restricted to public https unless
// allow_private_llm_endpoints is enabled).
func TestOnboardingGateFreshInstallAdminAndNormalUser(t *testing.T) {
	ctx := context.Background()
	fakeProvider := newFakeOpenAIEndpointServer(t, "sk-fresh-123456")
	defer fakeProvider.Close()

	srv, st, _ := newLLMTestServer(t, nil)

	admin, err := st.CreateUser(ctx, model.User{ID: "admin-1", Username: "admin", Role: model.UserRoleAdmin})
	if err != nil {
		t.Fatalf("CreateUser admin: %v", err)
	}
	normal, err := st.CreateUser(ctx, model.User{ID: "user-1", Username: "alice", Role: model.UserRoleUser})
	if err != nil {
		t.Fatalf("CreateUser normal: %v", err)
	}

	adminPod, _ := st.CreatePod(ctx, model.Pod{OwnerUserID: admin.ID, CreatedBy: admin.ID, Slug: "admin-pod"})
	adminBot, _ := st.CreateBot(ctx, model.Bot{PodID: adminPod.ID, Name: "ops"})
	userPod, _ := st.CreatePod(ctx, model.Pod{OwnerUserID: normal.ID, CreatedBy: normal.ID, Slug: "user-pod"})
	userBot, _ := st.CreateBot(ctx, model.Bot{PodID: userPod.ID, Name: "helper"})

	// 1. Both admin and normal user start with llm_ready=false.
	for _, u := range []model.User{admin, normal} {
		rec := doAsUser(t, srv, u.ID, http.MethodGet, "/api/me", nil)
		if rec.Code != http.StatusOK {
			t.Fatalf("/api/me for %s: %d %s", u.Username, rec.Code, rec.Body.String())
		}
		var me model.MeResponse
		_ = json.Unmarshal(rec.Body.Bytes(), &me)
		if me.LLMReady {
			t.Fatalf("fresh install user %s should have llm_ready=false, got true", u.Username)
		}
		if me.DefaultLLMModelID != "" || me.LLMModelCount != 0 {
			t.Fatalf("fresh install user %s expected empty default & 0 models, got %+v", u.Username, me)
		}
	}

	// 2. Both admin and normal user are blocked with 409 on /messages, /compact, and /tasks (with prompt).
	for _, tc := range []struct {
		userID string
		botID  string
	}{
		{admin.ID, adminBot.ID},
		{normal.ID, userBot.ID},
	} {
		rec := doAsUser(t, srv, tc.userID, http.MethodPost, "/api/bots/"+tc.botID+"/messages", map[string]any{"content": "hello"})
		if rec.Code != http.StatusConflict {
			t.Fatalf("user %s /messages before onboarding expected 409, got %d: %s", tc.userID, rec.Code, rec.Body.String())
		}
		rec = doAsUser(t, srv, tc.userID, http.MethodPost, "/api/bots/"+tc.botID+"/compact", nil)
		if rec.Code != http.StatusConflict {
			t.Fatalf("user %s /compact before onboarding expected 409, got %d: %s", tc.userID, rec.Code, rec.Body.String())
		}
		rec = doAsUser(t, srv, tc.userID, http.MethodPost, "/api/bots/"+tc.botID+"/tasks", map[string]any{"prompt": "do work"})
		if rec.Code != http.StatusConflict {
			t.Fatalf("user %s /tasks(prompt) before onboarding expected 409, got %d: %s", tc.userID, rec.Code, rec.Body.String())
		}
	}

	// 3. Normal user cannot onboard onto private loopback endpoint without allow_private_llm_endpoints.
	rec := doAsUser(t, srv, normal.ID, http.MethodPost, "/api/account/llm/endpoints", map[string]any{
		"name":     "Local",
		"base_url": fakeProvider.URL + "/v1",
		"api_key":  "sk-fresh-123456",
	})
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("normal user private endpoint expected 400, got %d: %s", rec.Code, rec.Body.String())
	}

	// 4. Admin adds loopback endpoint, model, sets default -> llm_ready flips to true.
	rec = doAsUser(t, srv, admin.ID, http.MethodPost, "/api/account/llm/endpoints", map[string]any{
		"name":     "Local GPU",
		"base_url": fakeProvider.URL + "/v1",
		"api_key":  "sk-fresh-123456",
	})
	if rec.Code != http.StatusCreated {
		t.Fatalf("admin create endpoint: %d %s", rec.Code, rec.Body.String())
	}
	var ep model.LLMEndpoint
	_ = json.Unmarshal(rec.Body.Bytes(), &ep)

	rec = doAsUser(t, srv, admin.ID, http.MethodPost, "/api/account/llm/models", map[string]any{
		"endpoint_id":  ep.ID,
		"model_id":     "qwen-35b",
		"display_name": "Qwen 35B",
	})
	if rec.Code != http.StatusCreated {
		t.Fatalf("admin create model: %d %s", rec.Code, rec.Body.String())
	}
	var m model.LLMModel
	_ = json.Unmarshal(rec.Body.Bytes(), &m)

	// Still not ready until account default is set!
	rec = doAsUser(t, srv, admin.ID, http.MethodGet, "/api/me", nil)
	var me model.MeResponse
	_ = json.Unmarshal(rec.Body.Bytes(), &me)
	if me.LLMReady {
		t.Fatalf("admin should remain llm_ready=false until default model is set")
	}

	// A bot with its own model can chat without a default; one on the account
	// default still cannot (web/llm-models.js isBotChatBlocked mirrors this).
	pinnedBot, err := st.CreateBot(ctx, model.Bot{PodID: adminPod.ID, Name: "pinned", LLMModelID: m.ID})
	if err != nil {
		t.Fatalf("CreateBot pinned: %v", err)
	}
	for _, tc := range []struct {
		botID   string
		refused bool
	}{{pinnedBot.ID, false}, {adminBot.ID, true}} {
		rec = doAsUser(t, srv, admin.ID, http.MethodPost, "/api/bots/"+tc.botID+"/messages", map[string]any{"content": "hello"})
		if refused := rec.Code == http.StatusConflict; refused != tc.refused {
			t.Fatalf("bot %s without an account default: refused=%v, want %v (%d %s)", tc.botID, refused, tc.refused, rec.Code, rec.Body.String())
		}
	}

	rec = doAsUser(t, srv, admin.ID, http.MethodPut, "/api/account/llm/default", map[string]any{"llm_model_id": m.ID})
	if rec.Code != http.StatusOK {
		t.Fatalf("admin set default: %d %s", rec.Code, rec.Body.String())
	}
	rec = doAsUser(t, srv, admin.ID, http.MethodGet, "/api/me", nil)
	_ = json.Unmarshal(rec.Body.Bytes(), &me)
	if !me.LLMReady || me.DefaultLLMModelID != m.ID || me.DefaultLLMModelName != "Qwen 35B" {
		t.Fatalf("admin expected llm_ready=true after setting default, got %+v", me)
	}

	// Normal user is STILL gated (no cross-tenant leakage).
	rec = doAsUser(t, srv, normal.ID, http.MethodGet, "/api/me", nil)
	var normalMe model.MeResponse
	_ = json.Unmarshal(rec.Body.Bytes(), &normalMe)
	if normalMe.LLMReady {
		t.Fatalf("normal user must remain llm_ready=false when only admin onboarded")
	}

	// 5. Deleting admin's default model flips llm_ready back to false and re-engages the 409 gate!
	rec = doAsUser(t, srv, admin.ID, http.MethodDelete, "/api/account/llm/models/"+m.ID, nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("delete default model: %d %s", rec.Code, rec.Body.String())
	}
	rec = doAsUser(t, srv, admin.ID, http.MethodGet, "/api/me", nil)
	_ = json.Unmarshal(rec.Body.Bytes(), &me)
	if me.LLMReady {
		t.Fatalf("admin must flip back to llm_ready=false after deleting default model")
	}
	rec = doAsUser(t, srv, admin.ID, http.MethodPost, "/api/bots/"+adminBot.ID+"/messages", map[string]any{"content": "hello"})
	if rec.Code != http.StatusConflict {
		t.Fatalf("admin /messages after deleting default expected 409, got %d: %s", rec.Code, rec.Body.String())
	}
}

// TestUpgradeFromMasterDBWithEnvImportAndWithoutEnv tests the full upgrade path
// from an existing Stage-1 database with users + bots:
//   - Case A (env set): imports once into first admin, grants to existing normal
//     user, both have llm_ready=true, GET /api/account/llm exposes granted_models
//     to normal user without leaking admin's endpoint/key, and 2nd start is no-op.
//   - Case B (env unset): marks migration complete without creating rows, both
//     users have llm_ready=false and hit the onboarding gate.
func TestUpgradeFromMasterDBWithEnvImportAndWithoutEnv(t *testing.T) {
	ctx := context.Background()
	fakeProvider := newFakeOpenAIEndpointServer(t, "sk-upgrade-secret-777")
	defer fakeProvider.Close()

	// --- Case A: Upgrade with legacy RATCHET_LLM_* env set ---
	t.Run("with_env_set", func(t *testing.T) {
		dir := t.TempDir()
		st, err := store.Open(filepath.Join(dir, "ratchet.db"))
		if err != nil {
			t.Fatalf("store.Open: %v", err)
		}
		defer st.Close()
		sealer := secrets.NewFileSealer(filepath.Join(dir, "auth", "secrets.key"))
		sealer.SetHasSealedDataCheck(func() (bool, error) {
			return st.HasSealedLLMEndpoints(context.Background())
		})

		admin, _ := st.CreateUser(ctx, model.User{ID: "u-admin", Username: "admin", Role: model.UserRoleAdmin})
		bob, _ := st.CreateUser(ctx, model.User{ID: "u-bob", Username: "bob", Role: model.UserRoleUser})
		pod, _ := st.CreatePod(ctx, model.Pod{OwnerUserID: bob.ID, CreatedBy: bob.ID, Slug: "bpod"})
		bot, _ := st.CreateBot(ctx, model.Bot{PodID: pod.ID, Name: "dev", Model: "qwen-35b", VisionModel: "qwen-vl"})

		res1, err := st.ImportLegacyLLMEnv(ctx, sealer, config.LegacyLLMEnv{
			BaseURL:       fakeProvider.URL + "/v1",
			APIKey:        "sk-upgrade-secret-777",
			DefaultModel:  "qwen-35b",
			VisionModel:   "qwen-vl",
			MaxConcurrent: 2,
			MaxTokens:     12000,
		})
		if err != nil {
			t.Fatalf("ImportLegacyLLMEnv #1: %v", err)
		}
		if res1.Skipped || res1.GrantedUsers != 1 || res1.MappedBots != 1 {
			t.Fatalf("unexpected import #1 result: %+v", res1)
		}

		// Second start must be a pure no-op even if env is still set.
		res2, err := st.ImportLegacyLLMEnv(ctx, sealer, config.LegacyLLMEnv{
			BaseURL:      fakeProvider.URL + "/v1",
			APIKey:       "sk-upgrade-secret-777",
			DefaultModel: "qwen-35b",
		})
		if err != nil || !res2.Skipped || res2.Reason != "already imported" {
			t.Fatalf("expected 2nd start no-op, got %+v err=%v", res2, err)
		}

		cfg := config.Config{
			AuthMode:             "proxy",
			AuthUserHeader:       "X-Test-User",
			DataDir:              dir,
			SecretsKeyFile:       filepath.Join(dir, "auth", "secrets.key"),
			DefaultContextTokens: 131072,
		}
		router := llm.NewRouter(st, sealer, cfg)
		defer router.Close()
		srv := server.New(server.Deps{
			Cfg:             cfg,
			Store:           st,
			Hub:             actor.NewEventHub(),
			Secrets:         sealer,
			LLM:             router,
			LLMRouter:       router,
			AuthMiddleware:  auth.Middleware("X-Test-User", ""),
			UserFromContext: auth.UserFromContext,
		})

		// Both admin and bob are llm_ready=true!
		for _, uid := range []string{admin.ID, bob.ID} {
			rec := doAsUser(t, srv, uid, http.MethodGet, "/api/me", nil)
			var me model.MeResponse
			_ = json.Unmarshal(rec.Body.Bytes(), &me)
			if !me.LLMReady || me.DefaultLLMModelID != res1.DefaultModelID {
				t.Fatalf("user %s expected llm_ready=true with default=%s, got %+v", uid, res1.DefaultModelID, me)
			}
		}

		// Bob's GET /api/account/llm shows granted_models, ZERO endpoints, and NEVER leaks admin's secret or endpoint URL.
		rec := doAsUser(t, srv, bob.ID, http.MethodGet, "/api/account/llm", nil)
		if rec.Code != http.StatusOK {
			t.Fatalf("bob GET /api/account/llm: %d %s", rec.Code, rec.Body.String())
		}
		body := rec.Body.String()
		if strings.Contains(body, "sk-upgrade-secret-777") || strings.Contains(body, fakeProvider.URL) {
			t.Fatalf("bob GET /api/account/llm leaked admin key or URL: %s", body)
		}
		var acct struct {
			Endpoints     []model.LLMEndpoint         `json:"endpoints"`
			Models        []model.LLMModel            `json:"models"`
			GrantedModels []model.GrantedLLMModelView `json:"granted_models"`
		}
		_ = json.Unmarshal(rec.Body.Bytes(), &acct)
		if len(acct.Endpoints) != 0 || len(acct.Models) != 0 || len(acct.GrantedModels) != 2 {
			t.Fatalf("bob expected 0 endpoints, 0 owned models, 2 granted models; got %+v", acct)
		}

		// Bob's bot follows Account Default for chat (qwen-35b) and maps VisionLLMModelID to qwen-vl!
		gotBot, _ := st.GetBot(ctx, bot.ID)
		if gotBot.LLMModelID != "" || gotBot.VisionLLMModelID != res1.VisionModelID {
			t.Fatalf("expected bot LLMModelID='' and VisionLLMModelID=%s, got chat=%q vision=%q", res1.VisionModelID, gotBot.LLMModelID, gotBot.VisionLLMModelID)
		}
		target, err := router.ResolveBotModel(ctx, pod, gotBot, "chat")
		if err != nil {
			t.Fatalf("bob ResolveBotModel: %v", err)
		}
		resp, err := router.CompleteStream(ctx, model.ChatRequest{
			Target:   target,
			Messages: []model.ChatMessage{{Role: "user", Content: "hi"}},
		}, nil)
		if err != nil || resp.Content != "OK" {
			t.Fatalf("bob CompleteStream via granted imported model failed: resp=%+v err=%v", resp, err)
		}
	})

	// --- Case B: Upgrade with env unset ---
	t.Run("with_env_unset", func(t *testing.T) {
		dir := t.TempDir()
		st, err := store.Open(filepath.Join(dir, "ratchet.db"))
		if err != nil {
			t.Fatalf("store.Open: %v", err)
		}
		defer st.Close()
		sealer := secrets.NewFileSealer(filepath.Join(dir, "auth", "secrets.key"))
		admin, _ := st.CreateUser(ctx, model.User{ID: "u-admin", Username: "admin", Role: model.UserRoleAdmin})

		res, err := st.ImportLegacyLLMEnv(ctx, sealer, config.LegacyLLMEnv{})
		if err != nil || !res.Skipped {
			t.Fatalf("expected Skipped=true when env unset, got %+v err=%v", res, err)
		}

		cfg := config.Config{AuthMode: "proxy", AuthUserHeader: "X-Test-User", DataDir: dir}
		router := llm.NewRouter(st, sealer, cfg)
		defer router.Close()
		srv := server.New(server.Deps{
			Cfg:             cfg,
			Store:           st,
			Hub:             actor.NewEventHub(),
			Secrets:         sealer,
			LLM:             router,
			LLMRouter:       router,
			AuthMiddleware:  auth.Middleware("X-Test-User", ""),
			UserFromContext: auth.UserFromContext,
		})
		rec := doAsUser(t, srv, admin.ID, http.MethodGet, "/api/me", nil)
		var me model.MeResponse
		_ = json.Unmarshal(rec.Body.Bytes(), &me)
		if me.LLMReady {
			t.Fatalf("upgrade with env unset must leave admin llm_ready=false")
		}
	})
}

// TestAtomicEndpointCapViaHTTP verifies Carried Security Fix 6b: concurrent HTTP
// POST /api/account/llm/endpoints requests cannot exceed MaxLLMEndpointsPerUser.
func TestAtomicEndpointCapViaHTTP(t *testing.T) {
	ctx := context.Background()
	srv, st, _ := newLLMTestServer(t, nil)
	admin, _ := st.CreateUser(ctx, model.User{ID: "cap-admin", Username: "cap-admin", Role: model.UserRoleAdmin})

	// Pre-fill MaxLLMEndpointsPerUser - 2 endpoints.
	for i := 0; i < server.MaxLLMEndpointsPerUser-2; i++ {
		if _, err := st.CreateLLMEndpoint(ctx, model.LLMEndpoint{
			OwnerUserID: admin.ID,
			Name:        "pre",
			BaseURL:     "http://127.0.0.1:8080/v1",
			Enabled:     true,
		}); err != nil {
			t.Fatalf("prefill %d: %v", i, err)
		}
	}

	const burst = 10
	var wg sync.WaitGroup
	codes := make([]int, burst)
	for i := 0; i < burst; i++ {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			rec := doAsUser(t, srv, admin.ID, http.MethodPost, "/api/account/llm/endpoints", map[string]any{
				"name":     "race",
				"base_url": "http://127.0.0.1:8080/v1",
			})
			codes[idx] = rec.Code
		}(i)
	}
	wg.Wait()

	created := 0
	for _, c := range codes {
		if c == http.StatusCreated {
			created++
		}
	}
	if created != 2 {
		t.Fatalf("expected exactly 2 created out of %d concurrent requests, got %d (codes=%v)", burst, created, codes)
	}
	eps, err := st.ListLLMEndpointsByOwner(ctx, admin.ID)
	if err != nil {
		t.Fatalf("ListLLMEndpointsByOwner: %v", err)
	}
	if len(eps) != server.MaxLLMEndpointsPerUser {
		t.Fatalf("final endpoint count = %d, want %d", len(eps), server.MaxLLMEndpointsPerUser)
	}
}

// TestStage2DraftTestPersistVisionDefaultAndSSE verifies:
//   - UX1: passing POST /api/account/llm/test-draft is persisted onto the newly
//     created model on POST /api/account/llm/models (status=ok + last_test_json).
//   - B-D3: PUT /api/account/llm/default updates vision_llm_model_id independently
//     without clobbering llm_model_id, reflected in /api/me and /api/account/llm.
//   - B-D6: mutations publish account_llm_updated SSE events for live multi-tab sync.
func TestStage2DraftTestPersistVisionDefaultAndSSE(t *testing.T) {
	ctx := context.Background()
	fakeProvider := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/v1/models" {
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"data":[{"id":"qwen-35b"},{"id":"qwen-vl"}]}`))
			return
		}
		if r.URL.Path == "/v1/chat/completions" {
			var req map[string]any
			_ = json.NewDecoder(r.Body).Decode(&req)
			if tools, ok := req["tools"].([]any); ok && len(tools) > 0 {
				msgs, _ := req["messages"].([]any)
				hasToolResult := false
				for _, rawM := range msgs {
					if m, ok := rawM.(map[string]any); ok && m["role"] == "tool" {
						hasToolResult = true
					}
				}
				w.Header().Set("Content-Type", "text/event-stream")
				if !hasToolResult {
					_, _ = w.Write([]byte("data: {\"choices\":[{\"delta\":{\"tool_calls\":[{\"index\":0,\"id\":\"c1\",\"type\":\"function\",\"function\":{\"name\":\"ratchet_test_ping\",\"arguments\":\"{\\\"value\\\":\\\"pong\\\"}\"}}]},\"finish_reason\":\"tool_calls\"}]}\n\ndata: [DONE]\n\n"))
					return
				}
				_, _ = w.Write([]byte("data: {\"choices\":[{\"delta\":{\"content\":\"pong\"},\"finish_reason\":\"stop\"}]}\n\ndata: [DONE]\n\n"))
				return
			}
			w.Header().Set("Content-Type", "text/event-stream")
			_, _ = w.Write([]byte("data: {\"choices\":[{\"delta\":{\"content\":\"OK\"},\"finish_reason\":\"stop\"}],\"usage\":{\"prompt_tokens\":5,\"completion_tokens\":1,\"total_tokens\":6}}\n\ndata: [DONE]\n\n"))
			return
		}
		w.WriteHeader(http.StatusNotFound)
	}))
	defer fakeProvider.Close()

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
	admin, _ := st.CreateUser(ctx, model.User{ID: "adm-ux", Username: "adm-ux", Role: model.UserRoleAdmin})

	sseCh, unsub := hub.Subscribe()
	defer unsub()

	// 1. Run onboarding test-draft against fake provider.
	rec := doAsUser(t, srv, admin.ID, http.MethodPost, "/api/account/llm/test-draft", map[string]any{
		"base_url": fakeProvider.URL + "/v1",
		"model_id": "qwen-35b",
	})
	if rec.Code != http.StatusOK {
		t.Fatalf("test-draft: %d %s", rec.Code, rec.Body.String())
	}

	// 2. Save endpoint and model: UX1 must persist last_test_status="ok" and last_test_json onto created model!
	epRec := doAsUser(t, srv, admin.ID, http.MethodPost, "/api/account/llm/endpoints", map[string]any{
		"name":     "Local",
		"base_url": fakeProvider.URL + "/v1",
		"enabled":  true,
	})
	if epRec.Code != http.StatusCreated {
		t.Fatalf("create endpoint: %d %s", epRec.Code, epRec.Body.String())
	}
	var ep model.LLMEndpoint
	_ = json.Unmarshal(epRec.Body.Bytes(), &ep)

	mRec := doAsUser(t, srv, admin.ID, http.MethodPost, "/api/account/llm/models", map[string]any{
		"endpoint_id": ep.ID,
		"model_id":    "qwen-35b",
		"enabled":     true,
	})
	if mRec.Code != http.StatusCreated {
		t.Fatalf("create chat model: %d %s", mRec.Code, mRec.Body.String())
	}
	var chatM model.LLMModel
	_ = json.Unmarshal(mRec.Body.Bytes(), &chatM)
	if chatM.LastTestStatus != model.LLMTestStatusOK || chatM.LastTestJSON == "" {
		t.Fatalf("UX1 violation: newly created model after passing test-draft must carry last_test_status=ok, got status=%q json=%q", chatM.LastTestStatus, chatM.LastTestJSON)
	}

	vRec := doAsUser(t, srv, admin.ID, http.MethodPost, "/api/account/llm/models", map[string]any{
		"endpoint_id":     ep.ID,
		"model_id":        "qwen-vl",
		"display_name":    "Qwen Vision",
		"supports_vision": true,
		"enabled":         true,
	})
	if vRec.Code != http.StatusCreated {
		t.Fatalf("create vision model: %d %s", vRec.Code, vRec.Body.String())
	}
	var visM model.LLMModel
	_ = json.Unmarshal(vRec.Body.Bytes(), &visM)

	// 3. Set chat default, then independently set vision default — chat default must remain intact.
	def1 := doAsUser(t, srv, admin.ID, http.MethodPut, "/api/account/llm/default", map[string]any{
		"llm_model_id": chatM.ID,
	})
	if def1.Code != http.StatusOK {
		t.Fatalf("set chat default: %d %s", def1.Code, def1.Body.String())
	}
	def2 := doAsUser(t, srv, admin.ID, http.MethodPut, "/api/account/llm/default", map[string]any{
		"vision_llm_model_id": visM.ID,
	})
	if def2.Code != http.StatusOK {
		t.Fatalf("set vision default: %d %s", def2.Code, def2.Body.String())
	}

	meRec := doAsUser(t, srv, admin.ID, http.MethodGet, "/api/me", nil)
	var me model.MeResponse
	_ = json.Unmarshal(meRec.Body.Bytes(), &me)
	if !me.LLMReady || me.DefaultLLMModelID != chatM.ID || me.DefaultVisionLLMModelID != visM.ID || me.DefaultVisionLLMModelName != "Qwen Vision" {
		t.Fatalf("B-D3 /api/me mismatch: %+v", me)
	}

	// 4. B-D6: verify account_llm_updated SSE events were published on Hub.
	seenLLMUpdated := 0
	for {
		select {
		case ev := <-sseCh:
			if ev.Type == "account_llm_updated" {
				seenLLMUpdated++
			}
		default:
			goto doneDrain
		}
	}
doneDrain:
	if seenLLMUpdated < 3 {
		t.Fatalf("B-D6: expected >=3 account_llm_updated SSE events, got %d", seenLLMUpdated)
	}
}
