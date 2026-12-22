package llm_test

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/EnigmaCurry/ratchet/internal/config"
	"github.com/EnigmaCurry/ratchet/internal/llm"
	"github.com/EnigmaCurry/ratchet/internal/model"
	"github.com/EnigmaCurry/ratchet/internal/secrets"
	"github.com/EnigmaCurry/ratchet/internal/store"
)

func newFakeOpenAIServer(t *testing.T, replyText string, delay time.Duration, onReq func(*http.Request, map[string]any)) *httptest.Server {
	t.Helper()
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body map[string]any
		_ = json.NewDecoder(r.Body).Decode(&body)
		if onReq != nil {
			onReq(r, body)
		}
		if delay > 0 {
			time.Sleep(delay)
		}
		w.Header().Set("Content-Type", "text/event-stream")
		chunk, _ := json.Marshal(map[string]any{
			"choices": []map[string]any{{
				"delta":         map[string]any{"content": replyText},
				"finish_reason": "stop",
			}},
		})
		_, _ = w.Write([]byte("data: " + string(chunk) + "\n\ndata: [DONE]\n\n"))
	}))
}

func TestRouterResolutionOrderFailClosedAndPerEndpointConcurrency(t *testing.T) {
	ctx := context.Background()
	st, err := store.Open(filepath.Join(t.TempDir(), "router.db"))
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	defer st.Close()
	sealer := secrets.NewFileSealer(filepath.Join(t.TempDir(), "auth", "secrets.key"))

	admin, err := st.CreateUser(ctx, model.User{ID: "u-admin", Username: "admin", Role: model.UserRoleAdmin})
	if err != nil {
		t.Fatalf("CreateUser admin: %v", err)
	}
	other, err := st.CreateUser(ctx, model.User{ID: "u-other", Username: "other", Role: model.UserRoleUser})
	if err != nil {
		t.Fatalf("CreateUser other: %v", err)
	}

	var gotHeaders sync.Map
	srvA := newFakeOpenAIServer(t, "from-A", 120*time.Millisecond, func(r *http.Request, body map[string]any) {
		gotHeaders.Store("A-auth", r.Header.Get("Authorization"))
		gotHeaders.Store("A-custom", r.Header.Get("X-Tenant"))
		gotHeaders.Store("A-model", body["model"])
	})
	defer srvA.Close()
	srvB := newFakeOpenAIServer(t, "from-B", 120*time.Millisecond, nil)
	defer srvB.Close()
	cfg := config.Config{
		DefaultContextTokens: 262144,
	}
	router := llm.NewRouter(st, sealer, cfg)
	defer router.Close()

	// Seal API key & custom headers for Endpoint A.
	epAID := "ep-a"
	keyEnc, err := sealer.Seal("sk-endpoint-a-secret-9999", secrets.EndpointAAD(admin.ID, epAID, "api_key"))
	if err != nil {
		t.Fatalf("Seal api key: %v", err)
	}
	hdrEnc, err := sealer.Seal(`{"X-Tenant":"alpha-header-secret"}`, secrets.EndpointAAD(admin.ID, epAID, "headers"))
	if err != nil {
		t.Fatalf("Seal headers: %v", err)
	}
	epA, err := st.CreateLLMEndpoint(ctx, model.LLMEndpoint{
		ID:            epAID,
		OwnerUserID:   admin.ID,
		Name:          "Server A",
		BaseURL:       srvA.URL + "/v1",
		APIKeyEnc:     keyEnc,
		APIKeyHint:    secrets.MaskAPIKey("sk-endpoint-a-secret-9999"),
		HeadersEnc:    hdrEnc,
		HeaderNames:   []string{"X-Tenant"},
		MaxConcurrent: 1,
		Enabled:       true,
	})
	if err != nil {
		t.Fatalf("CreateLLMEndpoint A: %v", err)
	}
	epB, err := st.CreateLLMEndpoint(ctx, model.LLMEndpoint{
		ID:            "ep-b",
		OwnerUserID:   admin.ID,
		Name:          "Server B",
		BaseURL:       srvB.URL + "/v1",
		MaxConcurrent: 1,
		Enabled:       true,
	})
	if err != nil {
		t.Fatalf("CreateLLMEndpoint B: %v", err)
	}

	mA, err := st.CreateLLMModel(ctx, model.LLMModel{
		EndpointID:    epA.ID,
		OwnerUserID:   admin.ID,
		ModelID:       "model-a",
		DisplayName:   "Model A",
		ContextWindow: 65536,
		MaxTokens:     4096,
		SupportsTools: true,
		Enabled:       true,
	})
	if err != nil {
		t.Fatalf("CreateLLMModel A: %v", err)
	}
	mB, err := st.CreateLLMModel(ctx, model.LLMModel{
		EndpointID:     epB.ID,
		OwnerUserID:    admin.ID,
		ModelID:        "model-b-vision",
		DisplayName:    "Model B Vision",
		SupportsTools:  true,
		SupportsVision: true,
		Enabled:        true,
	})
	if err != nil {
		t.Fatalf("CreateLLMModel B: %v", err)
	}

	pod, err := st.CreatePod(ctx, model.Pod{OwnerUserID: admin.ID, CreatedBy: admin.ID, Slug: "main"})
	if err != nil {
		t.Fatalf("CreatePod: %v", err)
	}
	botDefault, err := st.CreateBot(ctx, model.Bot{PodID: pod.ID, Name: "bot-default"})
	if err != nil {
		t.Fatalf("CreateBot default: %v", err)
	}

	// 1. No account default yet -> Stage 2 fails closed with ErrNoLLMConfigured + ErrBotModelUnavailable (never env fallback).
	if _, err := router.ResolveBotModel(ctx, pod, botDefault, "chat"); !errors.Is(err, model.ErrNoLLMConfigured) || !errors.Is(err, model.ErrBotModelUnavailable) {
		t.Fatalf("expected fail-closed ErrNoLLMConfigured+ErrBotModelUnavailable when no default set, got err=%v", err)
	}
	if _, err := router.CompleteStream(ctx, model.ChatRequest{Messages: []model.ChatMessage{{Role: "user", Content: "hi"}}}, nil); !errors.Is(err, model.ErrNoLLMConfigured) {
		t.Fatalf("expected CompleteStream without target to return ErrNoLLMConfigured, got err=%v", err)
	}

	// 2. Set account default to mA -> bot with "" now routes to mA with decrypted key + headers.
	if err := st.SetUserDefaultLLMModel(ctx, admin.ID, mA.ID); err != nil {
		t.Fatalf("SetUserDefaultLLMModel: %v", err)
	}
	tDef, err := router.ResolveBotModel(ctx, pod, botDefault, "chat")
	if err != nil || tDef.IsEnvFallback || tDef.ModelID != "model-a" || tDef.ContextWindow != 65536 || tDef.MaxTokens != 4096 {
		t.Fatalf("expected account default mA, got %+v, err=%v", tDef, err)
	}
	resp, err := router.CompleteStream(ctx, model.ChatRequest{Target: tDef, Messages: []model.ChatMessage{{Role: "user", Content: "hi"}}}, nil)
	if err != nil || resp.Content != "from-A" {
		t.Fatalf("mA dispatch failed: resp=%+v, err=%v", resp, err)
	}
	if v, _ := gotHeaders.Load("A-auth"); v != "Bearer sk-endpoint-a-secret-9999" {
		t.Fatalf("expected decrypted Bearer key, got %v", v)
	}
	if v, _ := gotHeaders.Load("A-custom"); v != "alpha-header-secret" {
		t.Fatalf("expected decrypted custom header, got %v", v)
	}

	// 3. Per-endpoint concurrency isolation: calling epA (120ms) and epB (120ms) simultaneously completes in < 220ms!
	botB, _ := st.CreateBot(ctx, model.Bot{PodID: pod.ID, Name: "bot-b", LLMModelID: mB.ID})
	tB, err := router.ResolveBotModel(ctx, pod, botB, "chat")
	if err != nil || tB.ModelID != "model-b-vision" {
		t.Fatalf("expected explicit mB, got %+v, err=%v", tB, err)
	}
	start := time.Now()
	var wg sync.WaitGroup
	wg.Add(2)
	var errA, errB error
	go func() {
		defer wg.Done()
		_, errA = router.CompleteStream(ctx, model.ChatRequest{Target: tDef, Messages: []model.ChatMessage{{Role: "user", Content: "a"}}}, nil)
	}()
	go func() {
		defer wg.Done()
		_, errB = router.CompleteStream(ctx, model.ChatRequest{Target: tB, Messages: []model.ChatMessage{{Role: "user", Content: "b"}}}, nil)
	}()
	wg.Wait()
	elapsed := time.Since(start)
	if errA != nil || errB != nil {
		t.Fatalf("concurrent calls failed: errA=%v, errB=%v", errA, errB)
	}
	if elapsed >= 220*time.Millisecond {
		t.Fatalf("endpoints serialized behind one global queue! elapsed=%v (expected ~120ms)", elapsed)
	}

	// 4. Task inherits parent bot's explicit LLMModelID automatically.
	taskB, err := st.CreateTask(ctx, model.Bot{ParentBotID: botB.ID, PodID: pod.ID})
	if err != nil {
		t.Fatalf("CreateTask: %v", err)
	}
	tTask, err := router.ResolveBotModel(ctx, pod, taskB, "chat")
	if err != nil || tTask.ModelID != "model-b-vision" {
		t.Fatalf("task should inherit parent mB, got %+v, err=%v", tTask, err)
	}

	// 5. Cross-tenant isolation: another user's pod with bot pointing at admin's mB FAILS CLOSED!
	otherPod, _ := st.CreatePod(ctx, model.Pod{OwnerUserID: other.ID, CreatedBy: other.ID, Slug: "other-pod"})
	otherBot, _ := st.CreateBot(ctx, model.Bot{PodID: otherPod.ID, Name: "thief", LLMModelID: mB.ID})
	if _, err := router.ResolveBotModel(ctx, otherPod, otherBot, "chat"); !errors.Is(err, model.ErrBotModelUnavailable) {
		t.Fatalf("foreign user pointing at admin's model must fail closed with ErrBotModelUnavailable, got %v", err)
	}

	// 6. Disabling mB makes botB FAIL CLOSED (never falls back to account default mA or env).
	mB.Enabled = false
	if _, err := st.UpdateLLMModel(ctx, mB); err != nil {
		t.Fatalf("disable mB: %v", err)
	}
	if _, err := router.ResolveBotModel(ctx, pod, botB, "chat"); !errors.Is(err, model.ErrBotModelUnavailable) {
		t.Fatalf("disabled explicit model must fail closed, got %v", err)
	} else if !strings.Contains(err.Error(), "Model B Vision") {
		t.Fatalf("expected error to name disabled model, got %q", err.Error())
	}

	// 7. Deleting mB (resetBots=false) makes botB FAIL CLOSED.
	if err := st.DeleteLLMModel(ctx, admin.ID, mB.ID, false); err != nil {
		t.Fatalf("DeleteLLMModel mB: %v", err)
	}
	if _, err := router.ResolveBotModel(ctx, pod, botB, "chat"); !errors.Is(err, model.ErrBotModelUnavailable) {
		t.Fatalf("deleted explicit model must fail closed, got %v", err)
	}

	// 7b. Granting mA to non-admin 'other' lets other set default to mA and use it (preserving admin's endpoint privacy/SSRF).
	if _, err := st.GrantLLMModel(ctx, other.ID, admin.ID, mA.ID); err != nil {
		t.Fatalf("GrantLLMModel: %v", err)
	}
	if err := st.SetUserDefaultLLMModel(ctx, other.ID, mA.ID); err != nil {
		t.Fatalf("SetUserDefaultLLMModel for grantee: %v", err)
	}
	otherDefaultBot, _ := st.CreateBot(ctx, model.Bot{PodID: otherPod.ID, Name: "other-default"})
	tOther, err := router.ResolveBotModel(ctx, otherPod, otherDefaultBot, "chat")
	if err != nil || tOther.ModelID != "model-a" {
		t.Fatalf("grantee should resolve granted default model-a, got %+v, err=%v", tOther, err)
	}
	// Note: admin owns epA (loopback), grantee 'other' is non-admin, so AllowPrivateURLs must be derived from endpoint owner (admin -> true).
	if !tOther.AllowPrivateURLs {
		t.Fatalf("granted model owned by admin should honor endpoint owner's AllowPrivateURLs")
	}
	if resp, err := router.CompleteStream(ctx, model.ChatRequest{Target: tOther, Messages: []model.ChatMessage{{Role: "user", Content: "hi"}}}, nil); err != nil || resp.Content != "from-A" {
		t.Fatalf("grantee CompleteStream via granted model failed: resp=%+v, err=%v", resp, err)
	}

	// 7c. Disabling or deleting account default mA makes botDefault FAIL CLOSED (never falls back to env).
	mA.Enabled = false
	if _, err := st.UpdateLLMModel(ctx, mA); err != nil {
		t.Fatalf("disable mA: %v", err)
	}
	if _, err := router.ResolveBotModel(ctx, pod, botDefault, "chat"); !errors.Is(err, model.ErrBotModelUnavailable) || !errors.Is(err, model.ErrNoLLMConfigured) {
		t.Fatalf("disabled account default must fail closed with ErrBotModelUnavailable+ErrNoLLMConfigured, got %v", err)
	}
	if err := st.DeleteLLMModel(ctx, admin.ID, mA.ID, false); err != nil {
		t.Fatalf("DeleteLLMModel mA: %v", err)
	}
	if _, err := router.ResolveBotModel(ctx, pod, botDefault, "chat"); !errors.Is(err, model.ErrBotModelUnavailable) || !errors.Is(err, model.ErrNoLLMConfigured) {
		t.Fatalf("deleted account default must fail closed with ErrBotModelUnavailable+ErrNoLLMConfigured, got %v", err)
	}

	// 8. Disabled user with AllowPrivateLLMEndpoints=true must NOT get AllowPrivate on runtime resolution.
	disabledUser, err := st.CreateUser(ctx, model.User{
		ID:                       "disabled-priv",
		Username:                 "disabled-priv",
		Role:                     model.UserRoleUser,
		AllowPrivateLLMEndpoints: true,
		Disabled:                 true,
	})
	if err != nil {
		t.Fatalf("CreateUser disabled: %v", err)
	}
	epDis, err := st.CreateLLMEndpoint(ctx, model.LLMEndpoint{
		OwnerUserID: disabledUser.ID,
		Name:        "Disabled Private Ep",
		BaseURL:     srvA.URL + "/v1",
		Enabled:     true,
	})
	if err != nil {
		t.Fatalf("CreateLLMEndpoint disabled: %v", err)
	}
	mDis, err := st.CreateLLMModel(ctx, model.LLMModel{
		EndpointID:  epDis.ID,
		OwnerUserID: disabledUser.ID,
		ModelID:     "model-dis",
		DisplayName: "Model Dis",
		Enabled:     true,
	})
	if err != nil {
		t.Fatalf("CreateLLMModel disabled: %v", err)
	}
	disPod, _ := st.CreatePod(ctx, model.Pod{OwnerUserID: disabledUser.ID, CreatedBy: disabledUser.ID, Slug: "dis-pod"})
	disBot, _ := st.CreateBot(ctx, model.Bot{PodID: disPod.ID, Name: "dis-bot", LLMModelID: mDis.ID})
	tDis, err := router.ResolveBotModel(ctx, disPod, disBot, "chat")
	if err != nil {
		t.Fatalf("ResolveBotModel disabled: %v", err)
	}
	if tDis.AllowPrivateURLs {
		t.Fatalf("disabled user must not have AllowPrivateURLs=true on resolved target")
	}
	if _, err := router.CompleteStream(ctx, model.ChatRequest{Target: tDis, Messages: []model.ChatMessage{{Role: "user", Content: "hi"}}}, nil); !errors.Is(err, llm.ErrSSRFBlocked) {
		t.Fatalf("expected ErrSSRFBlocked for disabled user hitting private endpoint, got %v", err)
	}
}

// TestRouterTwoModelsOneEndpointNoPoolThrash verifies that two models on the
// same endpoint with different max_tokens share a single scheduler pool without
// evicting each other, canceling queued jobs, or violating max_concurrent.
func TestRouterTwoModelsOneEndpointNoPoolThrash(t *testing.T) {
	ctx := context.Background()
	tmp := t.TempDir()
	st, err := store.Open(filepath.Join(tmp, "ratchet.db"))
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	defer st.Close()
	sealer := secrets.NewFileSealer(filepath.Join(tmp, "auth", "secrets.key"))
	admin, _ := st.CreateUser(ctx, model.User{ID: "u-admin", Username: "admin", Role: model.UserRoleAdmin})

	var inFlight, maxInFlight atomic.Int32
	firstHit := make(chan struct{})
	var firstOnce sync.Once
	gate := make(chan struct{})
	var reqMu sync.Mutex
	seenMaxTok := map[string]int{}

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		cur := inFlight.Add(1)
		for {
			prev := maxInFlight.Load()
			if cur <= prev || maxInFlight.CompareAndSwap(prev, cur) {
				break
			}
		}
		defer inFlight.Add(-1)
		var body struct {
			Model     string `json:"model"`
			MaxTokens int    `json:"max_tokens"`
		}
		_ = json.NewDecoder(r.Body).Decode(&body)
		reqMu.Lock()
		seenMaxTok[body.Model] = body.MaxTokens
		reqMu.Unlock()
		firstOnce.Do(func() { close(firstHit) })
		<-gate
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = w.Write([]byte("data: {\"choices\":[{\"delta\":{\"content\":\"ok\"},\"finish_reason\":\"stop\"}]}\n\ndata: [DONE]\n\n"))
	}))
	defer srv.Close()

	cfg := config.Config{DataDir: tmp, DefaultContextTokens: 262144}
	router := llm.NewRouter(st, sealer, cfg)
	defer router.Close()

	ep, _ := st.CreateLLMEndpoint(ctx, model.LLMEndpoint{
		OwnerUserID:   admin.ID,
		Name:          "Shared GPU",
		BaseURL:       srv.URL + "/v1",
		MaxConcurrent: 1,
		Enabled:       true,
	})
	mA, _ := st.CreateLLMModel(ctx, model.LLMModel{
		EndpointID: ep.ID, OwnerUserID: admin.ID, ModelID: "model-a", MaxTokens: 4096, Enabled: true,
	})
	mB, _ := st.CreateLLMModel(ctx, model.LLMModel{
		EndpointID: ep.ID, OwnerUserID: admin.ID, ModelID: "model-b", MaxTokens: 16384, Enabled: true,
	})
	pod, _ := st.CreatePod(ctx, model.Pod{OwnerUserID: admin.ID, CreatedBy: admin.ID, Slug: "p"})
	botA, _ := st.CreateBot(ctx, model.Bot{PodID: pod.ID, Name: "ba", LLMModelID: mA.ID})
	botB, _ := st.CreateBot(ctx, model.Bot{PodID: pod.ID, Name: "bb", LLMModelID: mB.ID})

	tA, err := router.ResolveBotModel(ctx, pod, botA, "chat")
	if err != nil {
		t.Fatalf("Resolve mA: %v", err)
	}
	tB, err := router.ResolveBotModel(ctx, pod, botB, "chat")
	if err != nil {
		t.Fatalf("Resolve mB: %v", err)
	}

	var wg sync.WaitGroup
	errs := make([]error, 3)

	wg.Add(1)
	go func() {
		defer wg.Done()
		_, errs[0] = router.CompleteStream(ctx, model.ChatRequest{Target: tA, Messages: []model.ChatMessage{{Role: "user", Content: "a1"}}}, nil)
	}()
	<-firstHit

	wg.Add(1)
	go func() {
		defer wg.Done()
		_, errs[1] = router.CompleteStream(ctx, model.ChatRequest{Target: tA, Messages: []model.ChatMessage{{Role: "user", Content: "a2"}}}, nil)
	}()
	time.Sleep(40 * time.Millisecond)

	wg.Add(1)
	go func() {
		defer wg.Done()
		_, errs[2] = router.CompleteStream(ctx, model.ChatRequest{Target: tB, Messages: []model.ChatMessage{{Role: "user", Content: "b1"}}}, nil)
	}()
	time.Sleep(80 * time.Millisecond)
	close(gate)
	wg.Wait()

	for i, e := range errs {
		if e != nil {
			t.Fatalf("req %d failed (expected no cancellation/thrashing): %v", i, e)
		}
	}
	if maxInFlight.Load() != 1 {
		t.Fatalf("max_concurrent=1 violated: maxInFlight=%d", maxInFlight.Load())
	}
	reqMu.Lock()
	defer reqMu.Unlock()
	if seenMaxTok["model-a"] != 4096 || seenMaxTok["model-b"] != 16384 {
		t.Fatalf("per-model max_tokens did not travel with request: %+v", seenMaxTok)
	}
}

// TestRouterDefaultVisionModelResolutionAndFailClosed verifies B-D3:
// bots with empty VisionLLMModelID resolve user_settings.default_vision_llm_model_id
// for purpose="vision" (both owned and granted), fail closed if that default
// vision model is disabled/revoked, and fall through to chat model when unset.
func TestRouterDefaultVisionModelResolutionAndFailClosed(t *testing.T) {
	ctx := context.Background()
	tmp := t.TempDir()
	st, err := store.Open(filepath.Join(tmp, "ratchet.db"))
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	defer st.Close()
	sealer := secrets.NewFileSealer(filepath.Join(tmp, "auth", "secrets.key"))
	admin, _ := st.CreateUser(ctx, model.User{ID: "u-admin", Username: "admin", Role: model.UserRoleAdmin})
	bob, _ := st.CreateUser(ctx, model.User{ID: "u-bob", Username: "bob", Role: model.UserRoleUser})

	ep, _ := st.CreateLLMEndpoint(ctx, model.LLMEndpoint{
		OwnerUserID: admin.ID, Name: "Local", BaseURL: "http://127.0.0.1:8080/v1", Enabled: true,
	})
	chatM, _ := st.CreateLLMModel(ctx, model.LLMModel{
		EndpointID: ep.ID, OwnerUserID: admin.ID, ModelID: "chat-m", DisplayName: "Chat", Enabled: true,
	})
	visM, _ := st.CreateLLMModel(ctx, model.LLMModel{
		EndpointID: ep.ID, OwnerUserID: admin.ID, ModelID: "vis-m", DisplayName: "Vision", SupportsVision: true, Enabled: true,
	})
	_ = st.SetUserDefaultLLMModel(ctx, admin.ID, chatM.ID)
	_ = st.SetUserDefaultVisionLLMModel(ctx, admin.ID, visM.ID)
	_, _ = st.GrantLLMModel(ctx, bob.ID, admin.ID, chatM.ID)
	_, _ = st.GrantLLMModel(ctx, bob.ID, admin.ID, visM.ID)
	_ = st.SetUserDefaultLLMModel(ctx, bob.ID, chatM.ID)
	_ = st.SetUserDefaultVisionLLMModel(ctx, bob.ID, visM.ID)

	pod, _ := st.CreatePod(ctx, model.Pod{OwnerUserID: bob.ID, CreatedBy: bob.ID, Slug: "bob-pod"})
	bot, _ := st.CreateBot(ctx, model.Bot{PodID: pod.ID, Name: "b"})

	router := llm.NewRouter(st, sealer, config.Config{DataDir: tmp, DefaultContextTokens: 262144})
	defer router.Close()

	// Empty VisionLLMModelID resolves bob's account default vision model (granted vis-m).
	tVis, err := router.ResolveBotModel(ctx, pod, bot, "vision")
	if err != nil {
		t.Fatalf("ResolveBotModel vision: %v", err)
	}
	if tVis.ModelID != "vis-m" || tVis.ModelRowID != visM.ID {
		t.Fatalf("expected default vision model vis-m, got %+v", tVis)
	}

	// Disabling vis-m causes purpose="vision" to fail closed (not silently fall back to chat-m).
	visM.Enabled = false
	if _, err := st.UpdateLLMModel(ctx, visM); err != nil {
		t.Fatalf("disable visM: %v", err)
	}
	if _, err := router.ResolveBotModel(ctx, pod, bot, "vision"); !errors.Is(err, model.ErrBotModelUnavailable) {
		t.Fatalf("disabled account default vision model must fail closed with ErrBotModelUnavailable, got %v", err)
	}

	// Clearing bob's default vision model falls back to chat model as before.
	if err := st.SetUserDefaultVisionLLMModel(ctx, bob.ID, ""); err != nil {
		t.Fatalf("clear default vision: %v", err)
	}
	tVisFallback, err := router.ResolveBotModel(ctx, pod, bot, "vision")
	if err != nil || tVisFallback.ModelID != "chat-m" {
		t.Fatalf("cleared default vision should fall back to chat-m, got %+v err=%v", tVisFallback, err)
	}
}
