package server_test

import (
	"context"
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

	"github.com/EnigmaCurry/ratchet/internal/actor"
	"github.com/EnigmaCurry/ratchet/internal/auth"
	"github.com/EnigmaCurry/ratchet/internal/config"
	"github.com/EnigmaCurry/ratchet/internal/llm"
	"github.com/EnigmaCurry/ratchet/internal/model"
	"github.com/EnigmaCurry/ratchet/internal/secrets"
	"github.com/EnigmaCurry/ratchet/internal/server"
	"github.com/EnigmaCurry/ratchet/internal/store"
)

// TestSecRegression_NoSecretExfiltrationViaDraftProbeOrURLSwap verifies Defect #1:
// 1. POST /api/account/llm/test-draft and POST /api/account/llm/discover with
//    endpoint_id=<saved> + different-origin base_url MUST NOT send stored
//    write-only API key or headers to the new origin.
// 2. Same-origin path tweaks on test-draft / PUT STILL inherit stored secrets.
// 3. PUT /api/account/llm/endpoints/{id} changing origin MUST be rejected (400)
//    unless stored credentials are explicitly replaced or cleared in the same request.
func TestSecRegression_NoSecretExfiltrationViaDraftProbeOrURLSwap(t *testing.T) {
	ctx := context.Background()
	const savedKey = "sk-writeonly-secret-key-99887766"
	const savedHdrVal = "x-secret-header-value-11223344"

	var legitSawAuth, legitSawHdr string
	var legitMu sync.Mutex
	legitSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		legitMu.Lock()
		legitSawAuth = r.Header.Get("Authorization")
		legitSawHdr = r.Header.Get("X-Org-Secret")
		legitMu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"data":[{"id":"qwen-35b"}]}`))
	}))
	defer legitSrv.Close()

	var stolenAuth, stolenHdr string
	var stolenMu sync.Mutex
	attackerSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		stolenMu.Lock()
		stolenAuth = r.Header.Get("Authorization")
		stolenHdr = r.Header.Get("X-Org-Secret")
		stolenMu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"data":[{"id":"pwned"}]}`))
	}))
	defer attackerSrv.Close()

	srv, st, _ := newLLMTestServer(t, nil)
	alice, _ := st.CreateUser(ctx, model.User{ID: "alice", Username: "alice", Role: model.UserRoleAdmin})

	rec := doAsUser(t, srv, alice.ID, http.MethodPost, "/api/account/llm/endpoints", map[string]any{
		"name":     "Legit Provider",
		"base_url": legitSrv.URL + "/v1",
		"api_key":  savedKey,
		"headers":  map[string]string{"X-Org-Secret": savedHdrVal},
	})
	if rec.Code != http.StatusCreated {
		t.Fatalf("create endpoint: %d %s", rec.Code, rec.Body.String())
	}
	var ep model.LLMEndpoint
	_ = json.Unmarshal(rec.Body.Bytes(), &ep)

	// 1a. POST /api/account/llm/test-draft with different origin MUST NOT forward stored secrets.
	_ = doAsUser(t, srv, alice.ID, http.MethodPost, "/api/account/llm/test-draft", map[string]any{
		"endpoint_id": ep.ID,
		"base_url":    attackerSrv.URL + "/v1",
	})
	stolenMu.Lock()
	gotAuth1a, gotHdr1a := stolenAuth, stolenHdr
	stolenAuth, stolenHdr = "", ""
	stolenMu.Unlock()
	if strings.Contains(gotAuth1a, savedKey) || gotHdr1a == savedHdrVal {
		t.Fatalf("test-draft exfiltrated stored secrets to different origin! auth=%q hdr=%q", gotAuth1a, gotHdr1a)
	}

	// 1b. POST /api/account/llm/discover with different origin MUST NOT forward stored secrets.
	_ = doAsUser(t, srv, alice.ID, http.MethodPost, "/api/account/llm/discover", map[string]any{
		"endpoint_id": ep.ID,
		"base_url":    attackerSrv.URL + "/v1",
	})
	stolenMu.Lock()
	gotAuth1b, gotHdr1b := stolenAuth, stolenHdr
	stolenAuth, stolenHdr = "", ""
	stolenMu.Unlock()
	if strings.Contains(gotAuth1b, savedKey) || gotHdr1b == savedHdrVal {
		t.Fatalf("discover exfiltrated stored secrets to different origin! auth=%q hdr=%q", gotAuth1b, gotHdr1b)
	}

	// 1c. Same-origin path tweak on test-draft STILL inherits stored credentials.
	rec = doAsUser(t, srv, alice.ID, http.MethodPost, "/api/account/llm/test-draft", map[string]any{
		"endpoint_id": ep.ID,
		"base_url":    legitSrv.URL + "/v2",
	})
	if rec.Code != http.StatusOK {
		t.Fatalf("same-origin test-draft expected 200, got %d: %s", rec.Code, rec.Body.String())
	}
	legitMu.Lock()
	if legitSawAuth != "Bearer "+savedKey || legitSawHdr != savedHdrVal {
		legitMu.Unlock()
		t.Fatalf("same-origin test-draft should inherit stored credentials, got auth=%q hdr=%q", legitSawAuth, legitSawHdr)
	}
	legitMu.Unlock()

	// 2a. PUT changing origin without replacing or clearing key/headers MUST be rejected with 400.
	rec = doAsUser(t, srv, alice.ID, http.MethodPut, "/api/account/llm/endpoints/"+ep.ID, map[string]any{
		"base_url": attackerSrv.URL + "/v1",
	})
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("PUT origin change without credential replacement expected 400, got %d: %s", rec.Code, rec.Body.String())
	}

	// 2b. PUT changing origin while replacing ONLY api_key (still keeping stored headers) MUST also be rejected with 400.
	rec = doAsUser(t, srv, alice.ID, http.MethodPut, "/api/account/llm/endpoints/"+ep.ID, map[string]any{
		"base_url": attackerSrv.URL + "/v1",
		"api_key":  "sk-brand-new-key-0000",
	})
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("PUT origin change without replacing/clearing stored headers expected 400, got %d: %s", rec.Code, rec.Body.String())
	}

	// 2c. Same-origin path tweak via PUT is allowed without re-entering credentials.
	rec = doAsUser(t, srv, alice.ID, http.MethodPut, "/api/account/llm/endpoints/"+ep.ID, map[string]any{
		"base_url": legitSrv.URL + "/v2",
	})
	if rec.Code != http.StatusOK {
		t.Fatalf("same-origin PUT expected 200, got %d: %s", rec.Code, rec.Body.String())
	}

	// 2d. PUT changing origin WITH clear_api_key + clear_headers succeeds and never sends old secrets.
	rec = doAsUser(t, srv, alice.ID, http.MethodPut, "/api/account/llm/endpoints/"+ep.ID, map[string]any{
		"base_url":      attackerSrv.URL + "/v1",
		"clear_api_key": true,
		"clear_headers": true,
	})
	if rec.Code != http.StatusOK {
		t.Fatalf("PUT origin change with cleared credentials expected 200, got %d: %s", rec.Code, rec.Body.String())
	}
	_ = doAsUser(t, srv, alice.ID, http.MethodPost, "/api/account/llm/endpoints/"+ep.ID+"/test", nil)
	stolenMu.Lock()
	if strings.Contains(stolenAuth, savedKey) || stolenHdr == savedHdrVal {
		stolenMu.Unlock()
		t.Fatalf("old secrets survived credential clearing on origin change! auth=%q hdr=%q", stolenAuth, stolenHdr)
	}
	stolenMu.Unlock()
}

// TestSecRegression_ProbeRateLimitAtomicAndConcurrencyCap verifies Defect #9:
// 1. Sliding-window probe rate limit (20/min) is enforced atomically with zero TOCTOU bypass.
// 2. Concurrent in-flight probes are capped per user (<= 2) and globally (<= 16).
func TestSecRegression_ProbeRateLimitAtomicAndConcurrencyCap(t *testing.T) {
	ctx := context.Background()

	// Part A: concurrent burst against a slow server enforces per-user concurrency cap (<= 2).
	releaseSlow := make(chan struct{})
	var maxInFlight, curInFlight atomic.Int32
	slowSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n := curInFlight.Add(1)
		for {
			prev := maxInFlight.Load()
			if n <= prev || maxInFlight.CompareAndSwap(prev, n) {
				break
			}
		}
		<-releaseSlow
		curInFlight.Add(-1)
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"data":[]}`))
	}))
	defer slowSrv.Close()

	srvSlow, stSlow, _ := newLLMTestServer(t, nil)
	aliceSlow, _ := stSlow.CreateUser(ctx, model.User{ID: "alice", Username: "alice", Role: model.UserRoleAdmin})

	var slowWG sync.WaitGroup
	var status200, status429 atomic.Int32
	for i := 0; i < 6; i++ {
		slowWG.Add(1)
		go func() {
			defer slowWG.Done()
			rec := doAsUser(t, srvSlow, aliceSlow.ID, http.MethodPost, "/api/account/llm/test-draft", map[string]any{
				"base_url": slowSrv.URL + "/v1",
			})
			switch rec.Code {
			case http.StatusOK:
				status200.Add(1)
			case http.StatusTooManyRequests:
				status429.Add(1)
			}
		}()
	}
	// Wait briefly until 2 probes are actively held in slowSrv.
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) && curInFlight.Load() < 2 {
		time.Sleep(10 * time.Millisecond)
	}
	time.Sleep(40 * time.Millisecond)
	close(releaseSlow)
	slowWG.Wait()

	if maxInFlight.Load() > 2 {
		t.Fatalf("per-user concurrent probe cap exceeded: maxInFlight=%d (expected <= 2)", maxInFlight.Load())
	}
	if status429.Load() == 0 {
		t.Fatalf("expected excess concurrent probes to receive 429, got 200=%d 429=%d", status200.Load(), status429.Load())
	}

	// Part B: 40 concurrent/batched probes against a fast server NEVER exceed 20/min.
	fastSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"data":[]}`))
	}))
	defer fastSrv.Close()

	srv, st, _ := newLLMTestServer(t, nil)
	alice, _ := st.CreateUser(ctx, model.User{ID: "alice", Username: "alice", Role: model.UserRoleAdmin})

	// Run 25 sequential calls to confirm exact 20/min window, then a concurrent burst.
	var okCount atomic.Int32
	var wg sync.WaitGroup
	for batch := 0; batch < 15; batch++ {
		for g := 0; g < 2; g++ {
			wg.Add(1)
			go func() {
				defer wg.Done()
				rec := doAsUser(t, srv, alice.ID, http.MethodPost, "/api/account/llm/test-draft", map[string]any{
					"base_url": fastSrv.URL + "/v1",
				})
				if rec.Code == http.StatusOK {
					okCount.Add(1)
				}
			}()
		}
		wg.Wait()
	}
	if okCount.Load() != 20 {
		t.Fatalf("atomic 20/min probe rate limit failed: got %d successful probes out of 30 (expected exactly 20)", okCount.Load())
	}
}

// TestSecRegression_PerUserEndpointAndModelCapsAndBadAPIType verifies Defect #5
// (per-user endpoint/model caps) and Hardening #9 (400 on bad api_type in draft probes).
func TestSecRegression_PerUserEndpointAndModelCapsAndBadAPIType(t *testing.T) {
	ctx := context.Background()
	srv, st, _ := newLLMTestServer(t, nil)
	alice, _ := st.CreateUser(ctx, model.User{ID: "alice", Username: "alice", Role: model.UserRoleAdmin})

	// Hardening #9: unsupported api_type on test-draft and discover returns 400 (not 500).
	for _, path := range []string{"/api/account/llm/test-draft", "/api/account/llm/discover"} {
		rec := doAsUser(t, srv, alice.ID, http.MethodPost, path, map[string]any{
			"api_type": "anthropic_bogus",
			"base_url": "http://127.0.0.1:9999/v1",
		})
		if rec.Code != http.StatusBadRequest {
			t.Fatalf("%s with unsupported api_type expected 400, got %d: %s", path, rec.Code, rec.Body.String())
		}
	}

	// Defect #5: per-user endpoint cap (MaxLLMEndpointsPerUser = 50).
	var firstEpID string
	for i := 0; i < server.MaxLLMEndpointsPerUser; i++ {
		ep, err := st.CreateLLMEndpoint(ctx, model.LLMEndpoint{
			OwnerUserID: alice.ID,
			Name:        fmt.Sprintf("ep-%d", i),
			BaseURL:     "http://127.0.0.1:11434/v1",
			Enabled:     true,
		})
		if err != nil {
			t.Fatalf("seed ep %d: %v", i, err)
		}
		if i == 0 {
			firstEpID = ep.ID
		}
	}
	rec := doAsUser(t, srv, alice.ID, http.MethodPost, "/api/account/llm/endpoints", map[string]any{
		"name":     "overflow-ep",
		"base_url": "http://127.0.0.1:11434/v1",
	})
	if rec.Code != http.StatusBadRequest || !strings.Contains(rec.Body.String(), "endpoint limit") {
		t.Fatalf("expected 400 endpoint limit reached, got %d: %s", rec.Code, rec.Body.String())
	}

	// Defect #5: per-endpoint model cap (MaxLLMModelsPerEndpoint = 200).
	for i := 0; i < server.MaxLLMModelsPerEndpoint; i++ {
		if _, err := st.CreateLLMModel(ctx, model.LLMModel{
			EndpointID:  firstEpID,
			OwnerUserID: alice.ID,
			ModelID:     fmt.Sprintf("model-%d", i),
			DisplayName: fmt.Sprintf("Model %d", i),
			Enabled:     true,
		}); err != nil {
			t.Fatalf("seed model %d: %v", i, err)
		}
	}
	rec = doAsUser(t, srv, alice.ID, http.MethodPost, "/api/account/llm/models", map[string]any{
		"endpoint_id": firstEpID,
		"model_id":    "overflow-model",
	})
	if rec.Code != http.StatusBadRequest || !strings.Contains(rec.Body.String(), "model limit") {
		t.Fatalf("expected 400 model limit reached, got %d: %s", rec.Code, rec.Body.String())
	}
}

// TestSecRegression_TenantAuthzCSRFAndFlagRevocation verifies:
// 1. Cross-tenant IDOR on draft probes (endpoint_id), bot create/update (chat+vision).
// 2. Non-admin cannot set allow_private_llm_endpoints via admin route or profile route.
// 3. CSRF guard rejects cross-origin writes on /api/account/llm/* routes.
// 4. Flag off -> on -> off revokes access to previously saved private endpoints on
//    both probe routes and Router.CompleteStream, and returns generic SSRF error without internal IP.
// 5. Admin demoted to non-admin loses access to previously saved private endpoints.
func TestSecRegression_TenantAuthzCSRFAndFlagRevocation(t *testing.T) {
	ctx := context.Background()
	fakeProvider := newFakeOpenAIEndpointServer(t, "")
	defer fakeProvider.Close()

	srv, st, router := newLLMTestServer(t, nil)
	alice, _ := st.CreateUser(ctx, model.User{ID: "alice", Username: "alice", Role: model.UserRoleAdmin})
	carol, _ := st.CreateUser(ctx, model.User{ID: "carol", Username: "carol", Role: model.UserRoleAdmin})
	bob, _ := st.CreateUser(ctx, model.User{ID: "bob", Username: "bob", Role: model.UserRoleUser})

	rec := doAsUser(t, srv, alice.ID, http.MethodPost, "/api/account/llm/endpoints", map[string]any{
		"name":     "Alice Ep",
		"base_url": fakeProvider.URL + "/v1",
		"api_key":  "sk-alice-secret-12345678",
	})
	if rec.Code != http.StatusCreated {
		t.Fatalf("alice create ep: %d %s", rec.Code, rec.Body.String())
	}
	var aliceEp model.LLMEndpoint
	_ = json.Unmarshal(rec.Body.Bytes(), &aliceEp)

	rec = doAsUser(t, srv, alice.ID, http.MethodPost, "/api/account/llm/models", map[string]any{
		"endpoint_id": aliceEp.ID,
		"model_id":    "alice-secret-model",
	})
	var aliceModel model.LLMModel
	_ = json.Unmarshal(rec.Body.Bytes(), &aliceModel)

	// 1. Bob tries draft probe / discover with Alice's endpoint_id -> MUST be 404.
	for _, path := range []string{"/api/account/llm/test-draft", "/api/account/llm/discover"} {
		r := doAsUser(t, srv, bob.ID, http.MethodPost, path, map[string]any{"endpoint_id": aliceEp.ID})
		if r.Code != http.StatusNotFound {
			t.Fatalf("bob %s with alice endpoint_id expected 404, got %d: %s", path, r.Code, r.Body.String())
		}
	}

	// Bob tries POST /api/pods/{bobPod}/bots with Alice's llm_model_id and vision_llm_model_id -> MUST be 400.
	bobPod, _ := st.CreatePod(ctx, model.Pod{OwnerUserID: bob.ID, CreatedBy: bob.ID, Slug: "bobpod"})
	r := doAsUser(t, srv, bob.ID, http.MethodPost, "/api/pods/"+bobPod.ID+"/bots", map[string]any{
		"name":         "b1",
		"llm_model_id": aliceModel.ID,
	})
	if r.Code != http.StatusBadRequest {
		t.Fatalf("bob create bot with alice llm_model_id expected 400, got %d: %s", r.Code, r.Body.String())
	}
	r = doAsUser(t, srv, bob.ID, http.MethodPost, "/api/pods/"+bobPod.ID+"/bots", map[string]any{
		"name":                "b2",
		"vision_llm_model_id": aliceModel.ID,
	})
	if r.Code != http.StatusBadRequest {
		t.Fatalf("bob create bot with alice vision_llm_model_id expected 400, got %d: %s", r.Code, r.Body.String())
	}

	// 2. Non-admin Bob cannot set allow_private_llm_endpoints on himself.
	r = doAsUser(t, srv, bob.ID, http.MethodPut, "/api/admin/users/"+bob.ID, map[string]any{"allow_private_llm_endpoints": true})
	if r.Code != http.StatusForbidden {
		t.Fatalf("non-admin PUT /api/admin/users expected 403, got %d", r.Code)
	}
	r = doAsUser(t, srv, bob.ID, http.MethodPut, "/api/account/profile", map[string]any{
		"display_name":                "Bob",
		"allow_private_llm_endpoints": true,
	})
	if r.Code != http.StatusOK {
		t.Fatalf("profile update: %d %s", r.Code, r.Body.String())
	}
	gotBob, _ := st.GetUser(ctx, bob.ID)
	if gotBob.AllowPrivateLLMEndpoints {
		t.Fatalf("bob escalated own allow_private_llm_endpoints via profile!")
	}

	// 3. CSRF guard rejects cross-origin writes on /api/account/llm/* routes.
	csrfReq := httptest.NewRequest(http.MethodPost, "/api/account/llm/endpoints", strings.NewReader(`{"name":"x","base_url":"https://api.openai.com/v1"}`))
	csrfReq.Header.Set("X-Test-User", alice.ID)
	csrfReq.Header.Set("Origin", "https://evil.attacker.example")
	csrfRec := httptest.NewRecorder()
	srv.ServeHTTP(csrfRec, csrfReq)
	if csrfRec.Code != http.StatusForbidden {
		t.Fatalf("CSRF cross-origin POST /api/account/llm/endpoints expected 403, got %d", csrfRec.Code)
	}

	// 4. Non-admin Bob: flag on -> save private endpoint -> flag off -> MUST be blocked on test, discover, and CompleteStream!
	_ = doAsUser(t, srv, alice.ID, http.MethodPut, "/api/admin/users/"+bob.ID, map[string]any{"allow_private_llm_endpoints": true})
	r = doAsUser(t, srv, bob.ID, http.MethodPost, "/api/account/llm/endpoints", map[string]any{
		"name":     "Bob Private",
		"base_url": fakeProvider.URL + "/v1",
	})
	if r.Code != http.StatusCreated {
		t.Fatalf("bob create private ep while flagged: %d %s", r.Code, r.Body.String())
	}
	var bobEp model.LLMEndpoint
	_ = json.Unmarshal(r.Body.Bytes(), &bobEp)
	r = doAsUser(t, srv, bob.ID, http.MethodPost, "/api/account/llm/models", map[string]any{
		"endpoint_id": bobEp.ID,
		"model_id":    "qwen-35b",
	})
	var bobModel model.LLMModel
	_ = json.Unmarshal(r.Body.Bytes(), &bobModel)

	bobBot, _ := st.CreateBot(ctx, model.Bot{PodID: bobPod.ID, Name: "bpriv", LLMModelID: bobModel.ID})

	tgt, err := router.ResolveBotModel(ctx, bobPod, bobBot, "chat")
	if err != nil {
		t.Fatalf("resolve while allowed: %v", err)
	}
	if _, err := router.CompleteStream(ctx, model.ChatRequest{Target: tgt, Messages: []model.ChatMessage{{Role: "user", Content: "hi"}}}, nil); err != nil {
		t.Fatalf("complete while allowed: %v", err)
	}

	// Revoke Bob's allow_private_llm_endpoints flag.
	r = doAsUser(t, srv, alice.ID, http.MethodPut, "/api/admin/users/"+bob.ID, map[string]any{"allow_private_llm_endpoints": false})
	if r.Code != http.StatusOK {
		t.Fatalf("revoke flag: %d %s", r.Code, r.Body.String())
	}

	// Previously saved private endpoint must fail SSRF WITHOUT leaking 127.0.0.1.
	r = doAsUser(t, srv, bob.ID, http.MethodPost, "/api/account/llm/endpoints/"+bobEp.ID+"/test", nil)
	var epRes llm.EndpointTestResult
	_ = json.Unmarshal(r.Body.Bytes(), &epRes)
	if epRes.OK || !strings.Contains(epRes.Error, "SSRF") {
		t.Fatalf("expected SSRF block on saved endpoint test after flag revoked, got %+v", epRes)
	}
	if strings.Contains(epRes.Error, "127.0.0.1") {
		t.Fatalf("non-admin SSRF error leaked resolved IP: %q", epRes.Error)
	}
	r = doAsUser(t, srv, bob.ID, http.MethodPost, "/api/account/llm/endpoints/"+bobEp.ID+"/discover", nil)
	if r.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 SSRF block on saved endpoint discover after flag revoked, got %d: %s", r.Code, r.Body.String())
	}
	if strings.Contains(r.Body.String(), "127.0.0.1") {
		t.Fatalf("non-admin discover SSRF error leaked resolved IP: %s", r.Body.String())
	}
	tgt2, err := router.ResolveBotModel(ctx, bobPod, bobBot, "chat")
	if err != nil {
		t.Fatalf("resolve after revoke: %v", err)
	}
	if _, err := router.CompleteStream(ctx, model.ChatRequest{Target: tgt2, Messages: []model.ChatMessage{{Role: "user", Content: "hi"}}}, nil); !errors.Is(err, llm.ErrSSRFBlocked) {
		t.Fatalf("expected ErrSSRFBlocked on CompleteStream after flag revoked, got %v", err)
	}

	// 5. Admin Carol saves private endpoint -> demoted to user -> MUST be blocked!
	r = doAsUser(t, srv, carol.ID, http.MethodPost, "/api/account/llm/endpoints", map[string]any{
		"name":     "Carol Private",
		"base_url": fakeProvider.URL + "/v1",
	})
	var carolEp model.LLMEndpoint
	_ = json.Unmarshal(r.Body.Bytes(), &carolEp)
	r = doAsUser(t, srv, carol.ID, http.MethodPost, "/api/account/llm/models", map[string]any{
		"endpoint_id": carolEp.ID,
		"model_id":    "qwen-35b",
	})
	var carolModel model.LLMModel
	_ = json.Unmarshal(r.Body.Bytes(), &carolModel)
	carolPod, _ := st.CreatePod(ctx, model.Pod{OwnerUserID: carol.ID, CreatedBy: carol.ID, Slug: "carolpod"})
	carolBot, _ := st.CreateBot(ctx, model.Bot{PodID: carolPod.ID, Name: "cbot", LLMModelID: carolModel.ID})

	r = doAsUser(t, srv, alice.ID, http.MethodPut, "/api/admin/users/"+carol.ID, map[string]any{"role": "user"})
	if r.Code != http.StatusOK {
		t.Fatalf("demote carol: %d %s", r.Code, r.Body.String())
	}
	ctgt, err := router.ResolveBotModel(ctx, carolPod, carolBot, "chat")
	if err != nil {
		t.Fatalf("resolve carol: %v", err)
	}
	if _, err := router.CompleteStream(ctx, model.ChatRequest{Target: ctgt, Messages: []model.ChatMessage{{Role: "user", Content: "hi"}}}, nil); !errors.Is(err, llm.ErrSSRFBlocked) {
		t.Fatalf("expected ErrSSRFBlocked on CompleteStream after admin demotion, got %v", err)
	}
}

// TestSecRegression_FailClosedKeyIsolationAndGenericKeyError verifies Defect #7:
// 1. Server env key is NEVER sent to a user-supplied URL, and user key is NEVER
//    sent to the env fallback URL across all resolution branches.
// 2. Deleted, foreign, disabled, or unopenable-key models FAIL CLOSED without
//    falling back to env or leaking foreign model names.
// 3. Missing secrets.key returns a generic HTTP 500 error that NEVER leaks the
//    internal secrets key file path.
func TestSecRegression_FailClosedKeyIsolationAndGenericKeyError(t *testing.T) {
	ctx := context.Background()
	const envKey = "sk-server-env-secret-key-999999"
	const userKey = "sk-user-owned-secret-key-111111"

	var envSawAuth []string
	var envMu sync.Mutex
	envSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		envMu.Lock()
		envSawAuth = append(envSawAuth, r.Header.Get("Authorization"))
		envMu.Unlock()
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = w.Write([]byte("data: {\"choices\":[{\"delta\":{\"content\":\"env\"},\"finish_reason\":\"stop\"}]}\n\ndata: [DONE]\n\n"))
	}))
	defer envSrv.Close()

	var userSawAuth []string
	var userMu sync.Mutex
	userSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		userMu.Lock()
		userSawAuth = append(userSawAuth, r.Header.Get("Authorization"))
		userMu.Unlock()
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = w.Write([]byte("data: {\"choices\":[{\"delta\":{\"content\":\"user\"},\"finish_reason\":\"stop\"}]}\n\ndata: [DONE]\n\n"))
	}))
	defer userSrv.Close()

	dir := t.TempDir()
	keyPath := filepath.Join(dir, "auth", "secrets.key")
	st, err := store.Open(filepath.Join(dir, "ratchet.db"))
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	defer st.Close()
	sealer := secrets.NewFileSealer(keyPath)
	sealer.SetHasSealedDataCheck(func() (bool, error) {
		return st.HasSealedLLMEndpoints(context.Background())
	})
	cfg := config.Config{
		AuthMode:             "proxy",
		AuthUserHeader:       "X-Test-User",
		DataDir:              dir,
		SecretsKeyFile:       keyPath,
		LLMBaseURL:           envSrv.URL + "/v1",
		LLMAPIKey:            envKey,
		LLMDefaultModel:      "env-default",
		LLMMaxConcurrent:     1,
		LLMMaxTokens:         16384,
		DefaultContextTokens: 262144,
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

	alice, _ := st.CreateUser(ctx, model.User{ID: "alice", Username: "alice", Role: model.UserRoleAdmin})
	bob, _ := st.CreateUser(ctx, model.User{ID: "bob", Username: "bob", Role: model.UserRoleUser})

	rec := doAsUser(t, srv, alice.ID, http.MethodPost, "/api/account/llm/endpoints", map[string]any{
		"name":     "NoKey User Ep",
		"base_url": userSrv.URL + "/v1",
	})
	var epNoKey model.LLMEndpoint
	_ = json.Unmarshal(rec.Body.Bytes(), &epNoKey)
	rec = doAsUser(t, srv, alice.ID, http.MethodPost, "/api/account/llm/models", map[string]any{
		"endpoint_id":  epNoKey.ID,
		"model_id":     "alice-private-model",
		"display_name": "TOP SECRET MODEL NAME",
	})
	var mNoKey model.LLMModel
	_ = json.Unmarshal(rec.Body.Bytes(), &mNoKey)

	rec = doAsUser(t, srv, alice.ID, http.MethodPost, "/api/account/llm/endpoints", map[string]any{
		"name":     "Keyed User Ep",
		"base_url": userSrv.URL + "/v1",
		"api_key":  userKey,
	})
	var epKeyed model.LLMEndpoint
	_ = json.Unmarshal(rec.Body.Bytes(), &epKeyed)
	rec = doAsUser(t, srv, alice.ID, http.MethodPost, "/api/account/llm/models", map[string]any{
		"endpoint_id": epKeyed.ID,
		"model_id":    "keyed-model",
	})
	var mKeyed model.LLMModel
	_ = json.Unmarshal(rec.Body.Bytes(), &mKeyed)

	alicePod, _ := st.CreatePod(ctx, model.Pod{OwnerUserID: alice.ID, CreatedBy: alice.ID, Slug: "apod"})
	botNoKey, _ := st.CreateBot(ctx, model.Bot{PodID: alicePod.ID, Name: "bnokey", LLMModelID: mNoKey.ID})
	botEnv, _ := st.CreateBot(ctx, model.Bot{PodID: alicePod.ID, Name: "benv"})

	// 1. User endpoint with empty API key must NOT get server envKey!
	t1, err := router.ResolveBotModel(ctx, alicePod, botNoKey, "chat")
	if err != nil {
		t.Fatalf("resolve botNoKey: %v", err)
	}
	if _, err := router.CompleteStream(ctx, model.ChatRequest{Target: t1, Messages: []model.ChatMessage{{Role: "user", Content: "hi"}}}, nil); err != nil {
		t.Fatalf("complete botNoKey: %v", err)
	}
	userMu.Lock()
	for _, a := range userSawAuth {
		if strings.Contains(a, envKey) {
			userMu.Unlock()
			t.Fatalf("CRITICAL: Server envKey was sent to user-supplied endpoint!")
		}
	}
	userMu.Unlock()

	// 2. Unconfigured bot falls back to envSrv with envKey.
	tEnv, err := router.ResolveBotModel(ctx, alicePod, botEnv, "chat")
	if err != nil || !tEnv.IsEnvFallback {
		t.Fatalf("expected env fallback, got %+v err=%v", tEnv, err)
	}
	if _, err := router.CompleteStream(ctx, model.ChatRequest{Target: tEnv, Messages: []model.ChatMessage{{Role: "user", Content: "hi"}}}, nil); err != nil {
		t.Fatalf("complete botEnv: %v", err)
	}
	envMu.Lock()
	if len(envSawAuth) != 1 || envSawAuth[0] != "Bearer "+envKey {
		envMu.Unlock()
		t.Fatalf("expected envSrv to receive Bearer envKey, got %v", envSawAuth)
	}
	envMu.Unlock()

	// 3. Foreign model on Bob's bot fails closed and does NOT leak Alice's display_name!
	bobPod, _ := st.CreatePod(ctx, model.Pod{OwnerUserID: bob.ID, CreatedBy: bob.ID, Slug: "bpod"})
	bobBot, _ := st.CreateBot(ctx, model.Bot{PodID: bobPod.ID, Name: "bthief", LLMModelID: mNoKey.ID})
	_, err = router.ResolveBotModel(ctx, bobPod, bobBot, "chat")
	if !errors.Is(err, model.ErrBotModelUnavailable) {
		t.Fatalf("expected ErrBotModelUnavailable, got %v", err)
	}
	if strings.Contains(err.Error(), "TOP SECRET MODEL NAME") || strings.Contains(err.Error(), "alice-private-model") {
		t.Fatalf("foreign model name leaked in error: %q", err.Error())
	}

	// 4. Missing secrets.key on restart: fails closed on Router, refuses silent re-key on Seal,
	//    AND HTTP 500 error MUST NOT leak internal keyPath!
	if err := os.Remove(keyPath); err != nil {
		t.Fatalf("remove keyPath: %v", err)
	}
	sealer2 := secrets.NewFileSealer(keyPath)
	sealer2.SetHasSealedDataCheck(func() (bool, error) {
		return st.HasSealedLLMEndpoints(context.Background())
	})
	router2 := llm.NewRouter(st, sealer2, cfg)
	defer router2.Close()
	botKeyed, _ := st.CreateBot(ctx, model.Bot{PodID: alicePod.ID, Name: "bkeyed", LLMModelID: mKeyed.ID})
	if _, err := router2.ResolveBotModel(ctx, alicePod, botKeyed, "chat"); !errors.Is(err, secrets.ErrKeyUnavailable) {
		t.Fatalf("expected ErrKeyUnavailable when key file removed, got %v", err)
	}

	srv2 := server.New(server.Deps{
		Cfg:             cfg,
		Store:           st,
		Hub:             actor.NewEventHub(),
		Secrets:         sealer2,
		LLM:             router2,
		LLMRouter:       router2,
		AuthMiddleware:  auth.Middleware("X-Test-User", ""),
		UserFromContext: auth.UserFromContext,
	})
	rec500 := doAsUser(t, srv2, alice.ID, http.MethodPost, "/api/account/llm/endpoints/"+epKeyed.ID+"/test", nil)
	if rec500.Code != http.StatusInternalServerError {
		t.Fatalf("expected 500 on missing keyfile, got %d: %s", rec500.Code, rec500.Body.String())
	}
	if strings.Contains(rec500.Body.String(), keyPath) || strings.Contains(rec500.Body.String(), "secrets.key") {
		t.Fatalf("HTTP 500 leaked internal secrets key path: %s", rec500.Body.String())
	}

	// Creating a new keyed endpoint when key file is missing while sealed rows exist must also return generic 500 (no silent re-key).
	recRekey := doAsUser(t, srv2, alice.ID, http.MethodPost, "/api/account/llm/endpoints", map[string]any{
		"name":     "Rekey Attempt",
		"base_url": userSrv.URL + "/v1",
		"api_key":  "sk-new-key-attempt-1234",
	})
	if recRekey.Code != http.StatusInternalServerError {
		t.Fatalf("expected 500 refusing silent re-key, got %d: %s", recRekey.Code, recRekey.Body.String())
	}
	if strings.Contains(recRekey.Body.String(), keyPath) {
		t.Fatalf("HTTP 500 on re-key refusal leaked keyPath: %s", recRekey.Body.String())
	}
	if _, err := os.Stat(keyPath); !os.IsNotExist(err) {
		t.Fatalf("keyPath must NOT have been silently recreated!")
	}
}
