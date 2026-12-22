package server_test

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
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

func newLLMTestServer(t *testing.T, fakeLLM *httptest.Server) (*server.Server, *store.SQLiteStore, *llm.Router) {
	t.Helper()
	dir := t.TempDir()
	st, err := store.Open(filepath.Join(dir, "ratchet.db"))
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })

	sealer := secrets.NewFileSealer(filepath.Join(dir, "auth", "secrets.key"))
	baseURL := "http://127.0.0.1:1/v1"
	if fakeLLM != nil {
		baseURL = fakeLLM.URL + "/v1"
	}
	cfg := config.Config{
		AuthMode:             "proxy",
		AuthUserHeader:       "X-Test-User",
		DataDir:              dir,
		SecretsKeyFile:       filepath.Join(dir, "auth", "secrets.key"),
		LLMBaseURL:           baseURL,
		LLMDefaultModel:      "env-default",
		LLMMaxConcurrent:     1,
		LLMMaxTokens:         16384,
		DefaultContextTokens: 262144,
	}
	router := llm.NewRouter(st, sealer, cfg)
	t.Cleanup(func() { router.Close() })

	hub := actor.NewEventHub()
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
	return srv, st, router
}

func doAsUser(t *testing.T, h http.Handler, user, method, path string, body any) *httptest.ResponseRecorder {
	t.Helper()
	var rd io.Reader
	if body != nil {
		b, err := json.Marshal(body)
		if err != nil {
			t.Fatalf("marshal body: %v", err)
		}
		rd = bytes.NewReader(b)
	}
	req := httptest.NewRequest(method, path, rd)
	req.Header.Set("X-Test-User", user)
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	return rec
}

func newFakeOpenAIEndpointServer(t *testing.T, expectedKey string) *httptest.Server {
	t.Helper()
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if expectedKey != "" && r.Header.Get("Authorization") != "Bearer "+expectedKey {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusUnauthorized)
			_, _ = fmt.Fprintf(w, `{"error":{"message":"bad key %s"}}`, r.Header.Get("Authorization"))
			return
		}
		switch r.URL.Path {
		case "/v1/models":
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"data":[{"id":"qwen-35b","context_length":131072},{"id":"qwen-vl","context_length":65536}]}`))
		case "/v1/chat/completions":
			raw, _ := io.ReadAll(r.Body)
			w.Header().Set("Content-Type", "text/event-stream")
			if strings.Contains(string(raw), `"tools"`) {
				if strings.Contains(string(raw), `"role":"tool"`) {
					_, _ = w.Write([]byte("data: {\"choices\":[{\"delta\":{\"content\":\"pong confirmed\"},\"finish_reason\":\"stop\"}]}\n\ndata: [DONE]\n\n"))
					return
				}
				_, _ = w.Write([]byte("data: {\"choices\":[{\"delta\":{\"tool_calls\":[{\"index\":0,\"id\":\"call_1\",\"type\":\"function\",\"function\":{\"name\":\"ratchet_test_ping\",\"arguments\":\"{\\\"value\\\":\\\"pong\\\"}\"}}]},\"finish_reason\":\"tool_calls\"}]}\n\ndata: [DONE]\n\n"))
				return
			}
			_, _ = w.Write([]byte("data: {\"choices\":[{\"delta\":{\"content\":\"OK\"},\"finish_reason\":\"stop\"}]}\n\ndata: {\"choices\":[],\"usage\":{\"prompt_tokens\":12,\"completion_tokens\":2}}\n\ndata: [DONE]\n\n"))
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
}

func TestAccountLLMCRUDIsolationWriteOnlyKeysAndSSRF(t *testing.T) {
	ctx := context.Background()
	const secretKey = "sk-live-supersecret-987654"
	fakeProvider := newFakeOpenAIEndpointServer(t, secretKey)
	defer fakeProvider.Close()

	srv, st, _ := newLLMTestServer(t, nil)

	// Provision admin Alice and regular user Bob.
	alice, err := st.CreateUser(ctx, model.User{ID: "alice", Username: "alice", Role: model.UserRoleAdmin})
	if err != nil {
		t.Fatalf("CreateUser alice: %v", err)
	}
	bob, err := st.CreateUser(ctx, model.User{ID: "bob", Username: "bob", Role: model.UserRoleUser})
	if err != nil {
		t.Fatalf("CreateUser bob: %v", err)
	}

	// 1. SSRF: Admin Alice can add loopback endpoint, but NOT cloud metadata or ssh://.
	for _, bad := range []string{"http://169.254.169.254/latest/meta-data", "ssh://bifrost/v1"} {
		rec := doAsUser(t, srv, alice.ID, http.MethodPost, "/api/account/llm/endpoints", map[string]any{
			"name":     "Blocked",
			"base_url": bad,
		})
		if rec.Code != http.StatusBadRequest {
			t.Fatalf("admin should get 400 for %q, got %d: %s", bad, rec.Code, rec.Body.String())
		}
	}

	// Non-admin Bob is blocked from loopback/private/http endpoints by default.
	for _, bad := range []string{fakeProvider.URL + "/v1", "http://api.openai.com/v1", "https://192.168.1.50/v1", "https://localhost/v1"} {
		rec := doAsUser(t, srv, bob.ID, http.MethodPost, "/api/account/llm/endpoints", map[string]any{
			"name":     "Blocked",
			"base_url": bad,
		})
		if rec.Code != http.StatusBadRequest {
			t.Fatalf("non-admin should get 400 for %q, got %d: %s", bad, rec.Code, rec.Body.String())
		}
	}

	// Admin grants Bob the per-user "may use private endpoints" flag!
	rec := doAsUser(t, srv, alice.ID, http.MethodPut, "/api/admin/users/"+bob.ID, map[string]any{
		"allow_private_llm_endpoints": true,
	})
	if rec.Code != http.StatusOK {
		t.Fatalf("admin enable allow_private_llm_endpoints: %d %s", rec.Code, rec.Body.String())
	}
	// Now Bob MAY add loopback/private endpoints, but STILL blocked from cloud metadata!
	rec = doAsUser(t, srv, bob.ID, http.MethodPost, "/api/account/llm/endpoints", map[string]any{
		"name":     "Bob Local",
		"base_url": fakeProvider.URL + "/v1",
	})
	if rec.Code != http.StatusCreated {
		t.Fatalf("bob with flag on should create private endpoint, got %d: %s", rec.Code, rec.Body.String())
	}
	rec = doAsUser(t, srv, bob.ID, http.MethodPost, "/api/account/llm/endpoints", map[string]any{
		"name":     "Bob Meta",
		"base_url": "http://169.254.169.254/v1",
	})
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("bob with flag on must still block cloud metadata, got %d: %s", rec.Code, rec.Body.String())
	}

	// 2. Alice creates endpoint with write-only API key and custom header.
	rec = doAsUser(t, srv, alice.ID, http.MethodPost, "/api/account/llm/endpoints", map[string]any{
		"name":     "Local GPU",
		"base_url": fakeProvider.URL + "/v1",
		"api_key":  secretKey,
		"headers":  map[string]string{"X-Org": "secret-org-value-999"},
	})
	if rec.Code != http.StatusCreated {
		t.Fatalf("create endpoint: %d %s", rec.Code, rec.Body.String())
	}
	if cc := rec.Header().Get("Cache-Control"); !strings.Contains(cc, "no-store") {
		t.Fatalf("expected Cache-Control: private, no-store, got %q", cc)
	}
	rawBody := rec.Body.String()
	if strings.Contains(rawBody, secretKey) || strings.Contains(rawBody, "secret-org-value-999") {
		t.Fatalf("raw secrets leaked in create response: %s", rawBody)
	}
	var ep model.LLMEndpoint
	if err := json.Unmarshal(rec.Body.Bytes(), &ep); err != nil {
		t.Fatalf("unmarshal endpoint: %v", err)
	}
	if !ep.HasAPIKey || ep.APIKeyHint != "sk-…7654" || len(ep.HeaderNames) != 1 || ep.HeaderNames[0] != "X-Org" {
		t.Fatalf("unexpected masked endpoint metadata: %+v", ep)
	}

	// 3. Updating endpoint without api_key preserves existing encrypted key.
	rec = doAsUser(t, srv, alice.ID, http.MethodPut, "/api/account/llm/endpoints/"+ep.ID, map[string]any{
		"name": "Local GPU Renamed",
	})
	if rec.Code != http.StatusOK {
		t.Fatalf("update endpoint: %d %s", rec.Code, rec.Body.String())
	}
	// Endpoint test succeeds using the preserved encrypted key!
	rec = doAsUser(t, srv, alice.ID, http.MethodPost, "/api/account/llm/endpoints/"+ep.ID+"/test", nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("test endpoint: %d %s", rec.Code, rec.Body.String())
	}
	var epTest llm.EndpointTestResult
	_ = json.Unmarshal(rec.Body.Bytes(), &epTest)
	if !epTest.OK || epTest.ModelCount != 2 {
		t.Fatalf("expected endpoint test OK with 2 models, got %+v", epTest)
	}

	// 4. Discover models on saved endpoint.
	rec = doAsUser(t, srv, alice.ID, http.MethodPost, "/api/account/llm/endpoints/"+ep.ID+"/discover", nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("discover: %d %s", rec.Code, rec.Body.String())
	}
	var disc llm.DiscoverResult
	_ = json.Unmarshal(rec.Body.Bytes(), &disc)
	if !disc.Supported || len(disc.Models) != 2 {
		t.Fatalf("unexpected discover result: %+v", disc)
	}

	// 5. Create model + Test model (completion + 2-turn tools + vision).
	rec = doAsUser(t, srv, alice.ID, http.MethodPost, "/api/account/llm/models", map[string]any{
		"endpoint_id":    ep.ID,
		"model_id":       "qwen-35b",
		"display_name":   "Qwen 35B",
		"context_window": 131072,
	})
	if rec.Code != http.StatusCreated {
		t.Fatalf("create model: %d %s", rec.Code, rec.Body.String())
	}
	var m model.LLMModel
	_ = json.Unmarshal(rec.Body.Bytes(), &m)

	rec = doAsUser(t, srv, alice.ID, http.MethodPost, "/api/account/llm/models/"+m.ID+"/test", map[string]any{
		"include_vision": true,
	})
	if rec.Code != http.StatusOK {
		t.Fatalf("test model: %d %s", rec.Code, rec.Body.String())
	}
	var mTest llm.ModelTestResult
	_ = json.Unmarshal(rec.Body.Bytes(), &mTest)
	if mTest.Status != model.LLMTestStatusOK || !mTest.Checks.Completion.OK || !mTest.Checks.Tools.OK || !mTest.Checks.Vision.OK {
		t.Fatalf("expected full model test OK, got %+v", mTest)
	}

	// 6. Set account default + verify /api/me reflects it.
	rec = doAsUser(t, srv, alice.ID, http.MethodPut, "/api/account/llm/default", map[string]any{
		"llm_model_id": m.ID,
	})
	if rec.Code != http.StatusOK {
		t.Fatalf("set default: %d %s", rec.Code, rec.Body.String())
	}
	rec = doAsUser(t, srv, alice.ID, http.MethodGet, "/api/me", nil)
	var me model.MeResponse
	_ = json.Unmarshal(rec.Body.Bytes(), &me)
	if me.DefaultLLMModelID != m.ID || me.DefaultLLMModelName != "Qwen 35B" || me.LLMModelCount != 1 || !me.LLMReady {
		t.Fatalf("unexpected /api/me LLM fields: %+v", me)
	}

	// 7. Strict cross-tenant isolation: Bob cannot see, edit, delete, test, discover, or default-set Alice's resources!
	for _, tc := range []struct {
		method string
		path   string
		body   any
	}{
		{http.MethodPut, "/api/account/llm/endpoints/" + ep.ID, map[string]any{"name": "pwn"}},
		{http.MethodDelete, "/api/account/llm/endpoints/" + ep.ID, nil},
		{http.MethodGet, "/api/account/llm/endpoints/" + ep.ID + "/usage", nil},
		{http.MethodPost, "/api/account/llm/endpoints/" + ep.ID + "/test", nil},
		{http.MethodPost, "/api/account/llm/endpoints/" + ep.ID + "/discover", nil},
		{http.MethodPost, "/api/account/llm/models", map[string]any{"endpoint_id": ep.ID, "model_id": "hijack"}},
		{http.MethodPut, "/api/account/llm/models/" + m.ID, map[string]any{"display_name": "pwn"}},
		{http.MethodDelete, "/api/account/llm/models/" + m.ID, nil},
		{http.MethodGet, "/api/account/llm/models/" + m.ID + "/usage", nil},
		{http.MethodPost, "/api/account/llm/models/" + m.ID + "/test", nil},
		{http.MethodPut, "/api/account/llm/default", map[string]any{"llm_model_id": m.ID}},
	} {
		rec := doAsUser(t, srv, bob.ID, tc.method, tc.path, tc.body)
		if rec.Code != http.StatusNotFound {
			t.Errorf("cross-tenant %s %s expected 404, got %d: %s", tc.method, tc.path, rec.Code, rec.Body.String())
		}
	}

	// GET /api/account/llm for Bob must never contain Alice's endpoint or model or secret.
	rec = doAsUser(t, srv, bob.ID, http.MethodGet, "/api/account/llm", nil)
	if strings.Contains(rec.Body.String(), ep.ID) || strings.Contains(rec.Body.String(), m.ID) || strings.Contains(rec.Body.String(), secretKey) {
		t.Fatalf("Alice's resources leaked into Bob's GET /api/account/llm: %s", rec.Body.String())
	}

	// 8. Bot settings API: set llm_model_id, verify /usage, clear back to "", set again, delete with ?reset_bots=1.
	pod, _ := st.CreatePod(ctx, model.Pod{OwnerUserID: alice.ID, CreatedBy: alice.ID, Slug: "main"})
	bot, _ := st.CreateBot(ctx, model.Bot{PodID: pod.ID, Name: "ops", DisplayName: "Ops"})

	// Bob's pod cannot reference Alice's model.
	bobPod, _ := st.CreatePod(ctx, model.Pod{OwnerUserID: bob.ID, CreatedBy: bob.ID, Slug: "bpod"})
	bobBot, _ := st.CreateBot(ctx, model.Bot{PodID: bobPod.ID, Name: "bops"})
	rec = doAsUser(t, srv, bob.ID, http.MethodPut, "/api/bots/"+bobBot.ID, map[string]any{"llm_model_id": m.ID})
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("bob assigning alice's model to bot should fail 400, got %d: %s", rec.Code, rec.Body.String())
	}

	// Alice assigns m to bot.
	rec = doAsUser(t, srv, alice.ID, http.MethodPut, "/api/bots/"+bot.ID, map[string]any{"llm_model_id": m.ID})
	if rec.Code != http.StatusOK {
		t.Fatalf("assign bot llm_model_id: %d %s", rec.Code, rec.Body.String())
	}
	// Check /usage lists bot.
	rec = doAsUser(t, srv, alice.ID, http.MethodGet, "/api/account/llm/models/"+m.ID+"/usage", nil)
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), bot.ID) {
		t.Fatalf("expected bot in model usage, got %d: %s", rec.Code, rec.Body.String())
	}
	// Clear llm_model_id back to "" (Account Default).
	rec = doAsUser(t, srv, alice.ID, http.MethodPut, "/api/bots/"+bot.ID, map[string]any{"llm_model_id": ""})
	if rec.Code != http.StatusOK {
		t.Fatalf("clear bot llm_model_id: %d %s", rec.Code, rec.Body.String())
	}
	gotBot, _ := st.GetBot(ctx, bot.ID)
	if gotBot.LLMModelID != "" {
		t.Fatalf("expected cleared llm_model_id, got %q", gotBot.LLMModelID)
	}
	// Re-assign and delete model with reset_bots=1.
	_ = doAsUser(t, srv, alice.ID, http.MethodPut, "/api/bots/"+bot.ID, map[string]any{"llm_model_id": m.ID})
	rec = doAsUser(t, srv, alice.ID, http.MethodDelete, "/api/account/llm/models/"+m.ID+"?reset_bots=1", nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("delete model reset_bots=1: %d %s", rec.Code, rec.Body.String())
	}
	gotBot, _ = st.GetBot(ctx, bot.ID)
	if gotBot.LLMModelID != "" {
		t.Fatalf("expected bot reset to empty on delete?reset_bots=1, got %q", gotBot.LLMModelID)
	}
}

type capturingSpeechLLM struct {
	reqs []model.ChatRequest
}

func (c *capturingSpeechLLM) CompleteStream(ctx context.Context, req model.ChatRequest, onDelta func(model.StreamDelta)) (model.ChatResponse, error) {
	c.reqs = append(c.reqs, req)
	return model.ChatResponse{Content: "Spoken summary for task."}, nil
}

type fakeTestTTS struct{}

func (f *fakeTestTTS) Enabled() bool                                              { return true }
func (f *fakeTestTTS) DefaultVoice() string                                       { return "default" }
func (f *fakeTestTTS) SampleRateForVoice(string) int                              { return 24000 }
func (f *fakeTestTTS) ListVoices(context.Context) ([]string, error)               { return nil, nil }
func (f *fakeTestTTS) StreamSpeech(_ context.Context, _ model.SpeechRequest, w io.Writer) error {
	_, err := w.Write([]byte{0, 0, 1, 0})
	return err
}

func TestSpeakTaskMessageResolvesParentModelAndUserID(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	st, err := store.Open(filepath.Join(dir, "ratchet.db"))
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	defer st.Close()
	sealer := secrets.NewFileSealer(filepath.Join(dir, "auth", "secrets.key"))

	alice, _ := st.CreateUser(ctx, model.User{ID: "alice", Username: "alice", Role: model.UserRoleAdmin})
	ep, _ := st.CreateLLMEndpoint(ctx, model.LLMEndpoint{
		OwnerUserID: alice.ID,
		Name:        "Local",
		BaseURL:     "http://127.0.0.1:8080/v1",
		Enabled:     true,
	})
	m, _ := st.CreateLLMModel(ctx, model.LLMModel{
		EndpointID:  ep.ID,
		OwnerUserID: alice.ID,
		ModelID:     "parent-speech-model",
		Enabled:     true,
	})

	cfg := config.Config{
		AuthMode:       "proxy",
		AuthUserHeader: "X-Test-User",
		DataDir:        dir,
	}
	router := llm.NewRouter(st, sealer, cfg)
	defer router.Close()

	capLLM := &capturingSpeechLLM{}
	srv := server.New(server.Deps{
		Cfg:             cfg,
		Store:           st,
		Secrets:         sealer,
		LLM:             capLLM,
		LLMRouter:       router,
		TTS:             &fakeTestTTS{},
		AuthMiddleware:  auth.Middleware("X-Test-User", ""),
		UserFromContext: auth.UserFromContext,
	})

	pod, _ := st.CreatePod(ctx, model.Pod{OwnerUserID: alice.ID, CreatedBy: alice.ID, Slug: "voicepod"})
	parent, _ := st.CreateBot(ctx, model.Bot{PodID: pod.ID, Name: "parent", LLMModelID: m.ID})
	task, _ := st.CreateTask(ctx, model.Bot{PodID: pod.ID, ParentBotID: parent.ID})
	msg, err := st.AppendMessage(ctx, model.Message{
		BotID:     task.ID,
		PodID:     pod.ID,
		Role:      "assistant",
		EventType: model.EventAssistant,
		Content:   "## Detailed Build Report\n\n" + strings.Repeat("Long markdown line with `code` and tables.\n", 20),
	})
	if err != nil {
		t.Fatalf("AppendMessage: %v", err)
	}

	rec := doAsUser(t, srv, alice.ID, http.MethodPost, fmt.Sprintf("/api/bots/%s/messages/%d/speech", task.ID, msg.Seq), map[string]any{})
	if rec.Code != http.StatusOK {
		t.Fatalf("speech status = %d: %s", rec.Code, rec.Body.String())
	}
	if len(capLLM.reqs) != 1 {
		t.Fatalf("expected 1 LLM call for speech summary, got %d", len(capLLM.reqs))
	}
	if capLLM.reqs[0].UserID != alice.ID {
		t.Fatalf("expected UserID=%q on speech summary request, got %q", alice.ID, capLLM.reqs[0].UserID)
	}
	if capLLM.reqs[0].Model != "parent-speech-model" || capLLM.reqs[0].Target == nil || capLLM.reqs[0].Target.ModelRowID != m.ID {
		t.Fatalf("expected task speech summary to resolve parent bot model, got model=%q target=%+v", capLLM.reqs[0].Model, capLLM.reqs[0].Target)
	}
}
