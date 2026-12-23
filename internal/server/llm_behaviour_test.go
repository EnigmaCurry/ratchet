package server_test

import (
	"bytes"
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

type captureLLMHub struct {
	mu     sync.Mutex
	events []model.SSEEvent
}

func (h *captureLLMHub) Publish(ev model.SSEEvent) {
	h.mu.Lock()
	h.events = append(h.events, ev)
	h.mu.Unlock()
}

func (h *captureLLMHub) Subscribe() (<-chan model.SSEEvent, func()) {
	ch := make(chan model.SSEEvent)
	return ch, func() { close(ch) }
}

func (h *captureLLMHub) snapshot() []model.SSEEvent {
	h.mu.Lock()
	defer h.mu.Unlock()
	out := make([]model.SSEEvent, len(h.events))
	copy(out, h.events)
	return out
}

// TestBehaviourRegression_OmitEmptySerializationAndBotUpdatedSSE verifies B2:
// llm_model_id, vision_llm_model_id, allow_private_llm_endpoints, default_llm_model_id,
// default_llm_model_name, and header_names always serialize even when empty/false,
// including inside bot_updated SSE events.
func TestBehaviourRegression_OmitEmptySerializationAndBotUpdatedSSE(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	st, err := store.Open(filepath.Join(dir, "ratchet.db"))
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	defer st.Close()
	sealer := secrets.NewFileSealer(filepath.Join(dir, "auth", "secrets.key"))
	hub := &captureLLMHub{}
	cfg := config.Config{AuthMode: "proxy", AuthUserHeader: "X-Test-User", DataDir: dir, DefaultContextTokens: 262144}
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

	alice, _ := st.CreateUser(ctx, model.User{ID: "alice", Username: "alice", Role: model.UserRoleAdmin})
	bob, _ := st.CreateUser(ctx, model.User{ID: "bob", Username: "bob", Role: model.UserRoleUser, AllowPrivateLLMEndpoints: true})

	ep, _ := st.CreateLLMEndpoint(ctx, model.LLMEndpoint{OwnerUserID: alice.ID, Name: "EP", BaseURL: "http://127.0.0.1:8080/v1", Enabled: true})
	m1, _ := st.CreateLLMModel(ctx, model.LLMModel{EndpointID: ep.ID, OwnerUserID: alice.ID, ModelID: "m1", Enabled: true})

	pod, _ := st.CreatePod(ctx, model.Pod{OwnerUserID: alice.ID, CreatedBy: alice.ID, Slug: "alpha"})
	bot, _ := st.CreateBot(ctx, model.Bot{
		PodID:            pod.ID,
		Name:             "coder",
		DisplayName:      "Senior Coder",
		Description:      "Builds code",
		SystemPrompt:     "Expert engineer.",
		LLMModelID:       m1.ID,
		VisionLLMModelID: m1.ID,
		ReasoningEffort:  "high",
		DisabledSkills:   []string{"web-search"},
	})

	// Full PUT clearing llm_model_id and vision_llm_model_id preserves all other fields
	// and explicitly serializes empty strings in both HTTP response and bot_updated SSE.
	before := len(hub.snapshot())
	rec := doAsUser(t, srv, alice.ID, http.MethodPut, "/api/bots/"+bot.ID, map[string]any{
		"name":                bot.Name,
		"display_name":        bot.DisplayName,
		"description":         bot.Description,
		"system_prompt":       bot.SystemPrompt,
		"model":               bot.Model,
		"vision_model":        bot.VisionModel,
		"llm_model_id":        "",
		"vision_llm_model_id": "",
		"reasoning_effort":    bot.ReasoningEffort,
		"temperature":         bot.Temperature,
		"context_window":      bot.ContextWindow,
		"default_cwd":         bot.DefaultCwd,
		"disabled_skills":     bot.DisabledSkills,
	})
	if rec.Code != http.StatusOK {
		t.Fatalf("PUT bot: %d %s", rec.Code, rec.Body.String())
	}
	var respMap map[string]any
	_ = json.Unmarshal(rec.Body.Bytes(), &respMap)
	for _, k := range []string{"llm_model_id", "vision_llm_model_id"} {
		v, ok := respMap[k]
		if !ok || v != "" {
			t.Fatalf("PUT /api/bots response must serialize %q:\"\", got ok=%v val=%v body=%s", k, ok, v, rec.Body.String())
		}
	}
	var sawSSE bool
	for _, ev := range hub.snapshot()[before:] {
		if ev.Type != "bot_updated" || ev.BotID != bot.ID {
			continue
		}
		raw, _ := json.Marshal(ev.Payload)
		var m map[string]any
		_ = json.Unmarshal(raw, &m)
		v1, ok1 := m["llm_model_id"]
		v2, ok2 := m["vision_llm_model_id"]
		if ok1 && v1 == "" && ok2 && v2 == "" {
			sawSSE = true
		}
	}
	if !sawSSE {
		t.Fatalf("bot_updated SSE payload must explicitly serialize llm_model_id:\"\" and vision_llm_model_id:\"\"")
	}
	after, _ := st.GetBot(ctx, bot.ID)
	if after.DisplayName != "Senior Coder" || after.Description != "Builds code" || after.SystemPrompt != "Expert engineer." || after.ReasoningEffort != "high" || len(after.DisabledSkills) != 1 {
		t.Fatalf("bot metadata damaged after full PUT: %+v", after)
	}

	// User.allow_private_llm_endpoints=false serializes explicitly.
	rec = doAsUser(t, srv, alice.ID, http.MethodPut, "/api/admin/users/"+bob.ID, map[string]any{"allow_private_llm_endpoints": false})
	if rec.Code != http.StatusOK {
		t.Fatalf("PUT admin user: %d %s", rec.Code, rec.Body.String())
	}
	var userMap map[string]any
	_ = json.Unmarshal(rec.Body.Bytes(), &userMap)
	if v, ok := userMap["allow_private_llm_endpoints"]; !ok || v != false {
		t.Fatalf("User JSON must serialize allow_private_llm_endpoints:false, got ok=%v val=%v body=%s", ok, v, rec.Body.String())
	}

	// GET /api/me explicitly serializes empty default_llm_model_id, default_llm_model_name, and allow_private_llm_endpoints:false.
	rec = doAsUser(t, srv, bob.ID, http.MethodGet, "/api/me", nil)
	var meMap map[string]any
	_ = json.Unmarshal(rec.Body.Bytes(), &meMap)
	for _, k := range []string{"default_llm_model_id", "default_llm_model_name", "allow_private_llm_endpoints"} {
		if _, ok := meMap[k]; !ok {
			t.Fatalf("GET /api/me omitted %q when empty/false: %s", k, rec.Body.String())
		}
	}

	// LLMEndpoint.header_names always serializes (even when empty).
	rec = doAsUser(t, srv, alice.ID, http.MethodPut, "/api/account/llm/endpoints/"+ep.ID, map[string]any{"clear_headers": true})
	if rec.Code != http.StatusOK {
		t.Fatalf("PUT endpoint clear_headers: %d %s", rec.Code, rec.Body.String())
	}
	var epMap map[string]any
	_ = json.Unmarshal(rec.Body.Bytes(), &epMap)
	if _, ok := epMap["header_names"]; !ok {
		t.Fatalf("LLMEndpoint JSON omitted header_names when empty: %s", rec.Body.String())
	}
}

// TestBehaviourRegression_PodArchiveImportModelIDsAndFallback verifies B4:
//   - Same-owner import restores accessible LLMModelID & VisionLLMModelID.
//   - Importing an archive referencing a foreign or deleted model succeeds without
//     failing the import, resets to Account Default (""), and returns warnings.
func TestBehaviourRegression_PodArchiveImportModelIDsAndFallback(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	st, err := store.Open(filepath.Join(dir, "ratchet.db"))
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	defer st.Close()
	sealer := secrets.NewFileSealer(filepath.Join(dir, "auth", "secrets.key"))
	sb := newFakeSandbox()
	cfg := config.Config{AuthMode: "proxy", AuthUserHeader: "X-Test-User", DataDir: dir, DefaultContextTokens: 262144}
	router := llm.NewRouter(st, sealer, cfg)
	defer router.Close()

	srv := server.New(server.Deps{
		Cfg:             cfg,
		Store:           st,
		Sandbox:         sb,
		Hub:             actor.NewEventHub(),
		Secrets:         sealer,
		LLM:             router,
		LLMRouter:       router,
		AuthMiddleware:  auth.Middleware("X-Test-User", ""),
		UserFromContext: auth.UserFromContext,
	})

	alice, _ := st.CreateUser(ctx, model.User{ID: "alice", Username: "alice", Role: model.UserRoleAdmin})
	bob, _ := st.CreateUser(ctx, model.User{ID: "bob", Username: "bob", Role: model.UserRoleUser})

	ep, _ := st.CreateLLMEndpoint(ctx, model.LLMEndpoint{OwnerUserID: alice.ID, Name: "EP", BaseURL: "http://127.0.0.1:8080/v1", Enabled: true})
	m1, _ := st.CreateLLMModel(ctx, model.LLMModel{EndpointID: ep.ID, OwnerUserID: alice.ID, ModelID: "chat-m", Enabled: true})
	m2, _ := st.CreateLLMModel(ctx, model.LLMModel{EndpointID: ep.ID, OwnerUserID: alice.ID, ModelID: "vis-m", SupportsVision: true, Enabled: true})

	podSrc, _ := st.CreatePod(ctx, model.Pod{OwnerUserID: alice.ID, CreatedBy: alice.ID, Slug: "src"})
	_, _ = st.CreateBot(ctx, model.Bot{
		PodID:            podSrc.ID,
		Name:             "pinned",
		DisplayName:      "Pinned",
		LLMModelID:       m1.ID,
		VisionLLMModelID: m2.ID,
	})

	rec := doAsUser(t, srv, alice.ID, http.MethodGet, "/api/pods/"+podSrc.ID+"/workspace/export", nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("export: %d %s", rec.Code, rec.Body.String())
	}
	archiveBytes := rec.Body.Bytes()

	// 1. Same owner imports -> both model IDs restored intact, no warnings.
	podAliceDst, _ := st.CreatePod(ctx, model.Pod{OwnerUserID: alice.ID, CreatedBy: alice.ID, Slug: "alice-dst"})
	req1 := httptest.NewRequest(http.MethodPost, "/api/pods/"+podAliceDst.ID+"/workspace/import", bytes.NewReader(archiveBytes))
	req1.Header.Set("X-Test-User", alice.ID)
	rec1 := httptest.NewRecorder()
	srv.ServeHTTP(rec1, req1)
	if rec1.Code != http.StatusOK {
		t.Fatalf("same-owner import: %d %s", rec1.Code, rec1.Body.String())
	}
	var res1 struct {
		Warnings []string `json:"warnings"`
	}
	_ = json.Unmarshal(rec1.Body.Bytes(), &res1)
	if len(res1.Warnings) != 0 {
		t.Fatalf("same-owner import should have no warnings, got %v", res1.Warnings)
	}
	aliceBots, _ := st.ListBotsByPod(ctx, podAliceDst.ID)
	if len(aliceBots) != 1 || aliceBots[0].LLMModelID != m1.ID || aliceBots[0].VisionLLMModelID != m2.ID {
		t.Fatalf("same-owner import did not restore model IDs: %+v", aliceBots)
	}

	// 2. Different owner (Bob, who cannot use Alice's models) imports -> succeeds,
	//    falls back to Account Default (""), and returns warnings naming both resets.
	podBobDst, _ := st.CreatePod(ctx, model.Pod{OwnerUserID: bob.ID, CreatedBy: bob.ID, Slug: "bob-dst"})
	req2 := httptest.NewRequest(http.MethodPost, "/api/pods/"+podBobDst.ID+"/workspace/import", bytes.NewReader(archiveBytes))
	req2.Header.Set("X-Test-User", bob.ID)
	rec2 := httptest.NewRecorder()
	srv.ServeHTTP(rec2, req2)
	if rec2.Code != http.StatusOK {
		t.Fatalf("cross-owner import should succeed with fallback, got %d %s", rec2.Code, rec2.Body.String())
	}
	var res2 struct {
		Warnings []string `json:"warnings"`
	}
	_ = json.Unmarshal(rec2.Body.Bytes(), &res2)
	if len(res2.Warnings) != 2 {
		t.Fatalf("expected 2 warnings for inaccessible chat+vision models, got %v", res2.Warnings)
	}
	bobBots, _ := st.ListBotsByPod(ctx, podBobDst.ID)
	if len(bobBots) != 1 || bobBots[0].LLMModelID != "" || bobBots[0].VisionLLMModelID != "" {
		t.Fatalf("cross-owner import must reset inaccessible model IDs to \"\", got %+v", bobBots)
	}
}

// TestBehaviourRegression_DefaultBotContextWindowZeroInheritance verifies B5:
// newly created Pod default bots and Account-Default bots store ContextWindow=0
// so they inherit the Account Default model's context_window.
func TestBehaviourRegression_DefaultBotContextWindowZeroInheritance(t *testing.T) {
	ctx := context.Background()
	srv, st, router := newLLMTestServer(t, nil)
	admin, _ := st.CreateUser(ctx, model.User{ID: "u-admin", Username: "admin", Role: model.UserRoleAdmin})
	ep, _ := st.CreateLLMEndpoint(ctx, model.LLMEndpoint{OwnerUserID: admin.ID, Name: "SmallEP", BaseURL: "http://127.0.0.1:8080/v1", Enabled: true})
	mSmall, _ := st.CreateLLMModel(ctx, model.LLMModel{
		EndpointID: ep.ID, OwnerUserID: admin.ID, ModelID: "small-32k", ContextWindow: 32768, MaxTokens: 4096, Enabled: true,
	})
	_ = st.SetUserDefaultLLMModel(ctx, admin.ID, mSmall.ID)

	rec := doAsUser(t, srv, admin.ID, http.MethodPost, "/api/pods", map[string]any{"slug": "smallpod", "display_name": "Small Pod"})
	if rec.Code != http.StatusCreated {
		t.Fatalf("POST /api/pods: %d %s", rec.Code, rec.Body.String())
	}
	var pod model.Pod
	_ = json.Unmarshal(rec.Body.Bytes(), &pod)
	bots, _ := st.ListBotsByPod(ctx, pod.ID)
	if len(bots) != 1 || bots[0].ContextWindow != 0 {
		t.Fatalf("auto-created default bot must have ContextWindow=0 (inherit), got %+v", bots)
	}

	rec = doAsUser(t, srv, admin.ID, http.MethodPost, "/api/pods/"+pod.ID+"/bots", map[string]any{
		"name":           "helper",
		"llm_model_id":   "",
		"context_window": 0,
	})
	if rec.Code != http.StatusCreated {
		t.Fatalf("POST bot: %d %s", rec.Code, rec.Body.String())
	}
	var createdBot model.Bot
	_ = json.Unmarshal(rec.Body.Bytes(), &createdBot)
	if createdBot.ContextWindow != 0 {
		t.Fatalf("Account-Default bot created with context_window=0 must store 0, got %d", createdBot.ContextWindow)
	}
	target, err := router.ResolveBotModel(ctx, pod, createdBot, "chat")
	if err != nil || target.ContextWindow != 32768 {
		t.Fatalf("expected resolved Account Default context_window=32768, got %+v err=%v", target, err)
	}
}

// TestBehaviourRegression_LegacyUnownedPodAdminOnlyModelAssignment verifies B7:
// an active admin can assign their model to a bot in a legacy unowned pod,
// whereas a non-admin cannot.
func TestBehaviourRegression_LegacyUnownedPodAdminOnlyModelAssignment(t *testing.T) {
	ctx := context.Background()
	srv, st, _ := newLLMTestServer(t, nil)
	admin, _ := st.CreateUser(ctx, model.User{ID: "u-admin", Username: "admin", Role: model.UserRoleAdmin})
	bob, _ := st.CreateUser(ctx, model.User{ID: "u-bob", Username: "bob", Role: model.UserRoleUser})

	epA, _ := st.CreateLLMEndpoint(ctx, model.LLMEndpoint{OwnerUserID: admin.ID, Name: "AdminEP", BaseURL: "http://127.0.0.1:8080/v1", Enabled: true})
	mA, _ := st.CreateLLMModel(ctx, model.LLMModel{EndpointID: epA.ID, OwnerUserID: admin.ID, ModelID: "admin-m1", Enabled: true})

	epB, _ := st.CreateLLMEndpoint(ctx, model.LLMEndpoint{OwnerUserID: bob.ID, Name: "BobEP", BaseURL: "https://api.example.com/v1", Enabled: true})
	mB, _ := st.CreateLLMModel(ctx, model.LLMModel{EndpointID: epB.ID, OwnerUserID: bob.ID, ModelID: "bob-m1", Enabled: true})

	legacyPod, _ := st.CreatePod(ctx, model.Pod{Slug: "legacy-pod", DisplayName: "Legacy"})
	legacyBot, _ := st.CreateBot(ctx, model.Bot{PodID: legacyPod.ID, Name: "legbot"})

	// Admin succeeds on PUT and POST.
	rec := doAsUser(t, srv, admin.ID, http.MethodPut, "/api/bots/"+legacyBot.ID, map[string]any{
		"name":         "legbot",
		"display_name": "Legbot",
		"llm_model_id": mA.ID,
	})
	if rec.Code != http.StatusOK {
		t.Fatalf("admin PUT on legacy unowned pod bot failed: %d %s", rec.Code, rec.Body.String())
	}
	rec = doAsUser(t, srv, admin.ID, http.MethodPost, "/api/pods/"+legacyPod.ID+"/bots", map[string]any{
		"name":         "legbot2",
		"llm_model_id": mA.ID,
	})
	if rec.Code != http.StatusCreated {
		t.Fatalf("admin POST on legacy unowned pod failed: %d %s", rec.Code, rec.Body.String())
	}

	// Non-admin Bob must NOT be able to access or assign his model to a legacy unowned pod.
	rec = doAsUser(t, srv, bob.ID, http.MethodPut, "/api/bots/"+legacyBot.ID, map[string]any{
		"name":         "legbot",
		"llm_model_id": mB.ID,
	})
	if rec.Code != http.StatusNotFound && rec.Code != http.StatusForbidden && rec.Code != http.StatusBadRequest {
		t.Fatalf("non-admin PUT on legacy unowned pod expected 404/403/400, got %d %s", rec.Code, rec.Body.String())
	}
	// Even if Bob is explicitly added as an editor on the legacy unowned pod, he is NOT an admin,
	// so botOwnerUserIDForLLM must refuse assigning his model (400).
	if err := st.SetPodMember(ctx, legacyPod.ID, bob.ID, model.PodRoleEditor); err != nil {
		t.Fatalf("SetPodMember: %v", err)
	}
	rec = doAsUser(t, srv, bob.ID, http.MethodPut, "/api/bots/"+legacyBot.ID, map[string]any{
		"name":         "legbot",
		"llm_model_id": mB.ID,
	})
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("non-admin editor PUT on legacy unowned pod expected 400 (cannot resolve owner), got %d %s", rec.Code, rec.Body.String())
	}
}

// TestBehaviourRegression_DraftProbeClearFlagsCleanHeadersAndReasoningEffort verifies B10 + Nits:
// - test-draft honors clear_api_key and clear_headers on same origin.
// - test-draft strips Authorization via cleanHeadersMap.
// - POST /api/account/llm/models/{id}/test sends the model's default_reasoning_effort.
func TestBehaviourRegression_DraftProbeClearFlagsCleanHeadersAndReasoningEffort(t *testing.T) {
	ctx := context.Background()
	const savedKey = "sk-saved-draft-key-99999"
	const savedHdr = "saved-hdr-val"

	var (
		mu         sync.Mutex
		lastAuth   string
		lastCustom string
		lastEffort string
	)
	upSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		lastAuth = r.Header.Get("Authorization")
		lastCustom = r.Header.Get("X-Custom")
		mu.Unlock()
		if r.URL.Path == "/v1/models" {
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"data":[{"id":"qwen"}]}`))
			return
		}
		var body struct {
			ReasoningEffort string `json:"reasoning_effort"`
		}
		_ = json.NewDecoder(r.Body).Decode(&body)
		mu.Lock()
		lastEffort = body.ReasoningEffort
		mu.Unlock()
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = w.Write([]byte("data: {\"choices\":[{\"delta\":{\"content\":\"OK\"},\"finish_reason\":\"stop\"}]}\n\ndata: [DONE]\n\n"))
	}))
	defer upSrv.Close()

	srv, st, _ := newLLMTestServer(t, nil)
	alice, _ := st.CreateUser(ctx, model.User{ID: "alice", Username: "alice", Role: model.UserRoleAdmin})

	rec := doAsUser(t, srv, alice.ID, http.MethodPost, "/api/account/llm/endpoints", map[string]any{
		"name":     "EP",
		"base_url": upSrv.URL + "/v1",
		"api_key":  savedKey,
		"headers":  map[string]string{"X-Custom": savedHdr},
	})
	var ep model.LLMEndpoint
	_ = json.Unmarshal(rec.Body.Bytes(), &ep)

	// 1. Same-origin test-draft with clear_api_key + clear_headers MUST NOT send saved key or headers.
	rec = doAsUser(t, srv, alice.ID, http.MethodPost, "/api/account/llm/test-draft", map[string]any{
		"endpoint_id":   ep.ID,
		"base_url":      upSrv.URL + "/v1",
		"clear_api_key": true,
		"clear_headers": true,
	})
	if rec.Code != http.StatusOK {
		t.Fatalf("test-draft clear flags: %d %s", rec.Code, rec.Body.String())
	}
	mu.Lock()
	if lastAuth != "" || lastCustom != "" {
		mu.Unlock()
		t.Fatalf("clear_api_key/clear_headers ignored on test-draft! auth=%q custom=%q", lastAuth, lastCustom)
	}
	mu.Unlock()

	// 2. Draft probe runs cleanHeadersMap -> Authorization inside custom headers is stripped.
	rec = doAsUser(t, srv, alice.ID, http.MethodPost, "/api/account/llm/test-draft", map[string]any{
		"base_url": upSrv.URL + "/v1",
		"headers":  map[string]string{"Authorization": "Bearer spoofed", "X-Custom": "allowed-hdr"},
	})
	if rec.Code != http.StatusOK {
		t.Fatalf("test-draft cleanHeaders: %d %s", rec.Code, rec.Body.String())
	}
	mu.Lock()
	if lastAuth != "" || lastCustom != "allowed-hdr" {
		mu.Unlock()
		t.Fatalf("draft probe did not sanitize headers via cleanHeadersMap: auth=%q custom=%q", lastAuth, lastCustom)
	}
	mu.Unlock()

	// 3. Saved model test sends model's default_reasoning_effort.
	rec = doAsUser(t, srv, alice.ID, http.MethodPost, "/api/account/llm/models", map[string]any{
		"endpoint_id":              ep.ID,
		"model_id":                 "qwen",
		"default_reasoning_effort": "medium",
	})
	var m model.LLMModel
	_ = json.Unmarshal(rec.Body.Bytes(), &m)

	rec = doAsUser(t, srv, alice.ID, http.MethodPost, "/api/account/llm/models/"+m.ID+"/test", map[string]any{})
	if rec.Code != http.StatusOK {
		t.Fatalf("test model: %d %s", rec.Code, rec.Body.String())
	}
	mu.Lock()
	gotEffort := lastEffort
	mu.Unlock()
	if !strings.EqualFold(gotEffort, "medium") {
		t.Fatalf("POST /api/account/llm/models/{id}/test did not send default_reasoning_effort=\"medium\", got %q", gotEffort)
	}
}
