package server_test

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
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

func newStage3SecProxyServer(t *testing.T) (*server.Server, *store.SQLiteStore, *secrets.Sealer, *llm.Router, *actor.EventHub) {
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
		return st.HasSealedLLMEndpoints(context.Background())
	})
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
	return srv, st, sealer, router, hub
}

// TestStage3Sec_S1_DemotedAdminGrantsDormantScopedSSEAndAdminRevoke verifies
// Security Defect S1:
//   - Demoting a sharing admin immediately makes all their grants dormant
//     (fail-closed across /api/me, /api/account/llm, ResolveBotModel, 409 gate).
//   - Demotion and re-promotion fan out account_llm_updated to owner + grantees
//     only (never bystanders).
//   - Demoted non-admin owner no longer receives grantee metadata from /usage.
//   - GET /api/admin/users exposes shared_llm_grantee_count for the UI warning.
//   - Re-promoting restores dormant grants.
//   - Any active admin can inspect and revoke dormant grants via
//     GET/DELETE /api/admin/users/{id}/llm-grants (without leaking endpoint secrets).
func TestStage3Sec_S1_DemotedAdminGrantsDormantScopedSSEAndAdminRevoke(t *testing.T) {
	ctx := context.Background()
	srv, st, sealer, router, hub := newStage3SecProxyServer(t)

	adminA, _ := st.CreateUser(ctx, model.User{ID: "s1-admA", Username: "admA", Role: model.UserRoleAdmin})
	adminB, _ := st.CreateUser(ctx, model.User{ID: "s1-admB", Username: "admB", Role: model.UserRoleAdmin})
	bob, _ := st.CreateUser(ctx, model.User{ID: "s1-bob", Username: "bob", Role: model.UserRoleUser})
	bystander, _ := st.CreateUser(ctx, model.User{ID: "s1-byst", Username: "byst", Role: model.UserRoleUser})

	fakeUpstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = w.Write([]byte("data: {\"choices\":[{\"delta\":{\"content\":\"ok\"},\"finish_reason\":\"stop\"}]}\n\ndata: [DONE]\n\n"))
	}))
	defer fakeUpstream.Close()

	epPriv, err := st.CreateLLMEndpoint(ctx, model.LLMEndpoint{
		OwnerUserID: adminA.ID,
		Name:        "AdminA-Private",
		APIType:     model.LLMAPITypeOpenAIChat,
		BaseURL:     fakeUpstream.URL + "/v1",
		Enabled:     true,
	})
	if err != nil {
		t.Fatalf("CreateLLMEndpoint priv: %v", err)
	}
	encPriv, err := sealer.Seal("sk-adminA-priv-key-1111", secrets.EndpointAAD(adminA.ID, epPriv.ID, "api_key"))
	if err != nil {
		t.Fatalf("Seal priv: %v", err)
	}
	epPriv.APIKeyEnc = encPriv
	epPriv.HasAPIKey = true
	epPriv.APIKeyHint = "1111"
	if _, err := st.UpdateLLMEndpoint(ctx, epPriv); err != nil {
		t.Fatalf("UpdateLLMEndpoint priv: %v", err)
	}
	mPriv, err := st.CreateLLMModel(ctx, model.LLMModel{
		EndpointID:  epPriv.ID,
		OwnerUserID: adminA.ID,
		ModelID:     "priv-model",
		DisplayName: "AdminA Private Model",
		Enabled:     true,
	})
	if err != nil {
		t.Fatalf("CreateLLMModel priv: %v", err)
	}

	epPub, err := st.CreateLLMEndpoint(ctx, model.LLMEndpoint{
		OwnerUserID: adminA.ID,
		Name:        "AdminA-Public",
		APIType:     model.LLMAPITypeOpenAIChat,
		BaseURL:     "https://api.example.test/v1",
		Enabled:     true,
	})
	if err != nil {
		t.Fatalf("CreateLLMEndpoint pub: %v", err)
	}
	encPub, err := sealer.Seal("sk-adminA-paid-key-2222", secrets.EndpointAAD(adminA.ID, epPub.ID, "api_key"))
	if err != nil {
		t.Fatalf("Seal pub: %v", err)
	}
	epPub.APIKeyEnc = encPub
	epPub.HasAPIKey = true
	epPub.APIKeyHint = "2222"
	if _, err := st.UpdateLLMEndpoint(ctx, epPub); err != nil {
		t.Fatalf("UpdateLLMEndpoint pub: %v", err)
	}
	mPub, err := st.CreateLLMModel(ctx, model.LLMModel{
		EndpointID:  epPub.ID,
		OwnerUserID: adminA.ID,
		ModelID:     "pub-model",
		DisplayName: "AdminA Public Model",
		Enabled:     true,
	})
	if err != nil {
		t.Fatalf("CreateLLMModel pub: %v", err)
	}

	// Admin A grants both models to Bob; Bob sets mPriv as Account Default and creates a bot.
	if _, err := st.GrantLLMModel(ctx, bob.ID, adminA.ID, mPriv.ID); err != nil {
		t.Fatalf("GrantLLMModel priv: %v", err)
	}
	if _, err := st.GrantLLMModel(ctx, bob.ID, adminA.ID, mPub.ID); err != nil {
		t.Fatalf("GrantLLMModel pub: %v", err)
	}
	if err := st.SetUserDefaultLLMModel(ctx, bob.ID, mPriv.ID); err != nil {
		t.Fatalf("SetUserDefaultLLMModel: %v", err)
	}
	bobPod, _ := st.CreatePod(ctx, model.Pod{OwnerUserID: bob.ID, CreatedBy: bob.ID, Slug: "s1-bob-pod"})
	bobBotDef, _ := st.CreateBot(ctx, model.Bot{PodID: bobPod.ID, Name: "bot-def"})
	bobBotPub, _ := st.CreateBot(ctx, model.Bot{PodID: bobPod.ID, Name: "bot-pub", LLMModelID: mPub.ID})

	// Check GET /api/admin/users includes shared_llm_grantee_count == 1 for adminA.
	listRec := doAsUser(t, srv, adminB.ID, http.MethodGet, "/api/admin/users", nil)
	if listRec.Code != http.StatusOK {
		t.Fatalf("GET /api/admin/users: %d %s", listRec.Code, listRec.Body.String())
	}
	var listResp struct {
		Users []model.AdminUserSummary `json:"users"`
	}
	if err := json.Unmarshal(listRec.Body.Bytes(), &listResp); err != nil {
		t.Fatalf("decode users: %v", err)
	}
	foundCount := -1
	for _, u := range listResp.Users {
		if u.ID == adminA.ID {
			foundCount = u.SharedLLMGranteeCount
		}
	}
	if foundCount != 1 {
		t.Fatalf("adminA shared_llm_grantee_count = %d, want 1", foundCount)
	}

	// Subscribe to SSE before demotion.
	_, admACh, unsubA := hub.SubscribeClientWithRole(adminA.ID, true)
	defer unsubA()
	_, bobCh, unsubB := hub.SubscribeClientWithRole(bob.ID, false)
	defer unsubB()
	_, bystCh, unsubY := hub.SubscribeClientWithRole(bystander.ID, false)
	defer unsubY()
	drain := func(ch <-chan model.SSEEvent) int {
		n := 0
		for {
			select {
			case ev := <-ch:
				if ev.Type == "account_llm_updated" {
					n++
				}
			default:
				return n
			}
		}
	}

	// Admin B demotes Admin A to regular user.
	demRec := doAsUser(t, srv, adminB.ID, http.MethodPut, "/api/admin/users/"+adminA.ID, map[string]any{"role": "user"})
	if demRec.Code != http.StatusOK {
		t.Fatalf("demote adminA: %d %s", demRec.Code, demRec.Body.String())
	}

	// 1. Scoped SSE: adminA and bob notified, bystander NOT notified.
	if a, b, y := drain(admACh), drain(bobCh), drain(bystCh); a != 1 || b != 1 || y != 0 {
		t.Fatalf("demotion SSE fan-out mismatch: admA=%d bob=%d bystander=%d (want 1/1/0)", a, b, y)
	}

	// 2. Bob immediately fails closed across /api/me, /api/account/llm, ResolveBotModel (both priv & pub), and 409 gate.
	meBob := doAsUser(t, srv, bob.ID, http.MethodGet, "/api/me", nil)
	var bobMe model.MeResponse
	_ = json.Unmarshal(meBob.Body.Bytes(), &bobMe)
	if bobMe.LLMReady {
		t.Fatalf("bob must become llm_ready=false immediately on grantor demotion, got %+v", bobMe)
	}
	accRec := doAsUser(t, srv, bob.ID, http.MethodGet, "/api/account/llm", nil)
	if strings.Contains(accRec.Body.String(), mPriv.ID) || strings.Contains(accRec.Body.String(), mPub.ID) {
		t.Fatalf("bob /api/account/llm still lists dormant granted models: %s", accRec.Body.String())
	}
	if tgt, err := router.ResolveBotModel(ctx, bobPod, bobBotDef, "chat"); !errors.Is(err, model.ErrBotModelUnavailable) || tgt != nil {
		t.Fatalf("bob default bot should fail closed after grantor demotion, got tgt=%v err=%v", tgt, err)
	}
	if tgt, err := router.ResolveBotModel(ctx, bobPod, bobBotPub, "chat"); !errors.Is(err, model.ErrBotModelUnavailable) || tgt != nil {
		t.Fatalf("bob pinned public granted bot should fail closed after grantor demotion, got tgt=%v err=%v", tgt, err)
	}
	msgRec := doAsUser(t, srv, bob.ID, http.MethodPost, "/api/bots/"+bobBotDef.ID+"/messages", map[string]any{"content": "hi"})
	if msgRec.Code != http.StatusConflict {
		t.Fatalf("bob POST /messages after grantor demotion expected 409, got %d %s", msgRec.Code, msgRec.Body.String())
	}

	// 3. Demoted non-admin Admin A gets empty grants in /usage (no grantee metadata leak).
	for _, path := range []string{
		"/api/account/llm/models/" + mPub.ID + "/usage",
		"/api/account/llm/endpoints/" + epPriv.ID + "/usage",
	} {
		uRec := doAsUser(t, srv, adminA.ID, http.MethodGet, path, nil)
		if uRec.Code != http.StatusOK {
			t.Fatalf("GET %s: %d %s", path, uRec.Code, uRec.Body.String())
		}
		if strings.Contains(uRec.Body.String(), `"grantee_username":"bob"`) {
			t.Fatalf("demoted non-admin received grantee metadata from %s: %s", path, uRec.Body.String())
		}
	}

	// 4. Non-admin cannot access /api/admin/users/{id}/llm-grants or owner sharing routes.
	if forb := doAsUser(t, srv, adminA.ID, http.MethodGet, "/api/admin/users/"+adminA.ID+"/llm-grants", nil); forb.Code != http.StatusForbidden {
		t.Fatalf("demoted adminA GET admin grants expected 403, got %d", forb.Code)
	}
	if forb := doAsUser(t, srv, adminA.ID, http.MethodDelete, "/api/account/llm/models/"+mPub.ID+"/grants/"+bob.ID, nil); forb.Code != http.StatusForbidden {
		t.Fatalf("demoted adminA DELETE model grant expected 403, got %d", forb.Code)
	}
	if notFound := doAsUser(t, srv, adminB.ID, http.MethodDelete, "/api/account/llm/models/"+mPub.ID+"/grants/"+bob.ID, nil); notFound.Code != http.StatusNotFound {
		t.Fatalf("other admin DELETE owner-scoped model grant expected 404, got %d", notFound.Code)
	}

	// 5. Remaining active Admin B can inspect Admin A's dormant grants (without leaking URL/key).
	gListRec := doAsUser(t, srv, adminB.ID, http.MethodGet, "/api/admin/users/"+adminA.ID+"/llm-grants", nil)
	if gListRec.Code != http.StatusOK {
		t.Fatalf("adminB GET /api/admin/users/{adminA}/llm-grants: %d %s", gListRec.Code, gListRec.Body.String())
	}
	bodyStr := gListRec.Body.String()
	for _, forbidden := range []string{"sk-adminA", fakeUpstream.URL, "api.example.test"} {
		if strings.Contains(bodyStr, forbidden) {
			t.Fatalf("admin grants response leaked %q: %s", forbidden, bodyStr)
		}
	}
	var adminGrants struct {
		IsActiveAdmin bool                          `json:"is_active_admin"`
		Grants        []model.AdminGrantorGrantInfo `json:"grants"`
	}
	if err := json.Unmarshal(gListRec.Body.Bytes(), &adminGrants); err != nil {
		t.Fatalf("decode admin grants: %v", err)
	}
	if adminGrants.IsActiveAdmin || len(adminGrants.Grants) != 2 {
		t.Fatalf("expected is_active_admin=false and 2 dormant grants, got %+v", adminGrants)
	}
	for _, g := range adminGrants.Grants {
		if !g.Dormant {
			t.Fatalf("expected dormant=true on grant %+v", g)
		}
	}

	// 6. Re-promoting Admin A makes dormant grants live again and notifies adminA + bob.
	reRec := doAsUser(t, srv, adminB.ID, http.MethodPut, "/api/admin/users/"+adminA.ID, map[string]any{"role": "admin"})
	if reRec.Code != http.StatusOK {
		t.Fatalf("re-promote adminA: %d %s", reRec.Code, reRec.Body.String())
	}
	if a, b, y := drain(admACh), drain(bobCh), drain(bystCh); a != 1 || b != 1 || y != 0 {
		t.Fatalf("re-promotion SSE fan-out mismatch: admA=%d bob=%d bystander=%d (want 1/1/0)", a, b, y)
	}
	if tgt, err := router.ResolveBotModel(ctx, bobPod, bobBotDef, "chat"); err != nil || tgt == nil || !tgt.AllowPrivateURLs {
		t.Fatalf("re-promoted grantor should restore Bob's private granted model, got tgt=%+v err=%v", tgt, err)
	}

	// 7. Demote again and have Admin B permanently revoke one dormant grant via admin endpoint.
	_ = doAsUser(t, srv, adminB.ID, http.MethodPut, "/api/admin/users/"+adminA.ID, map[string]any{"role": "user"})
	drain(admACh)
	drain(bobCh)
	var privGrantID string
	for _, g := range adminGrants.Grants {
		if g.LLMModelID == mPriv.ID {
			privGrantID = g.ID
		}
	}
	revRec := doAsUser(t, srv, adminB.ID, http.MethodDelete, "/api/admin/users/"+adminA.ID+"/llm-grants/"+privGrantID, nil)
	if revRec.Code != http.StatusOK {
		t.Fatalf("adminB revoke dormant grant: %d %s", revRec.Code, revRec.Body.String())
	}
	if a, b, y := drain(admACh), drain(bobCh), drain(bystCh); a != 1 || b != 1 || y != 0 {
		t.Fatalf("admin revoke SSE fan-out mismatch: admA=%d bob=%d bystander=%d (want 1/1/0)", a, b, y)
	}
	// Bob's default_llm_model_id was cleared by revocation.
	if us, _ := st.GetUserSettings(ctx, bob.ID); us != nil && us.DefaultLLMModelID != "" {
		t.Fatalf("expected Bob default_llm_model_id cleared after admin revoke, got %q", us.DefaultLLMModelID)
	}
}

// TestStage3Sec_S2_QueuedSFQRequestsFailClosed verifies Security Defect S2:
//  1. A granted request already queued in the endpoint's SFQ scheduler fails
//     closed with *model.BotModelUnavailableError (zero upstream HTTP) if the
//     grant is revoked (or grantor demoted) before the worker pops it.
//  2. An owner's own queued request fails closed with *model.BotModelUnavailableError
//     (zero upstream HTTP) if the model is disabled/deleted before dispatch.
func TestStage3Sec_S2_QueuedSFQRequestsFailClosed(t *testing.T) {
	ctx := context.Background()
	_, st, sealer, router, _ := newStage3SecProxyServer(t)

	adminA, _ := st.CreateUser(ctx, model.User{ID: "s2-adm", Username: "s2adm", Role: model.UserRoleAdmin})
	bob, _ := st.CreateUser(ctx, model.User{ID: "s2-bob", Username: "s2bob", Role: model.UserRoleUser})

	req1Started := make(chan struct{})
	releaseReq1 := make(chan struct{})
	var providerCalls atomic.Int32
	fakeProvider := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n := providerCalls.Add(1)
		if n == 1 {
			close(req1Started)
			<-releaseReq1
		}
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = w.Write([]byte("data: {\"choices\":[{\"delta\":{\"content\":\"hi\"},\"finish_reason\":\"stop\"}]}\n\ndata: [DONE]\n\n"))
	}))
	defer fakeProvider.Close()

	ep, err := st.CreateLLMEndpoint(ctx, model.LLMEndpoint{
		OwnerUserID:   adminA.ID,
		Name:          "Admin-1Slot",
		APIType:       model.LLMAPITypeOpenAIChat,
		BaseURL:       fakeProvider.URL + "/v1",
		MaxConcurrent: 1,
		Enabled:       true,
	})
	if err != nil {
		t.Fatalf("CreateLLMEndpoint: %v", err)
	}
	enc, _ := sealer.Seal("sk-admin-sfq-key", secrets.EndpointAAD(adminA.ID, ep.ID, "api_key"))
	ep.APIKeyEnc = enc
	ep.HasAPIKey = true
	_, _ = st.UpdateLLMEndpoint(ctx, ep)

	m1, _ := st.CreateLLMModel(ctx, model.LLMModel{
		EndpointID:  ep.ID,
		OwnerUserID: adminA.ID,
		ModelID:     "model-shared",
		DisplayName: "Shared Model",
		Enabled:     true,
	})
	m2, _ := st.CreateLLMModel(ctx, model.LLMModel{
		EndpointID:  ep.ID,
		OwnerUserID: adminA.ID,
		ModelID:     "model-owned-2",
		DisplayName: "Owned Model 2",
		Enabled:     true,
	})
	if _, err := st.GrantLLMModel(ctx, bob.ID, adminA.ID, m1.ID); err != nil {
		t.Fatalf("GrantLLMModel: %v", err)
	}
	_ = st.SetUserDefaultLLMModel(ctx, bob.ID, m1.ID)

	adminPod, _ := st.CreatePod(ctx, model.Pod{OwnerUserID: adminA.ID, CreatedBy: adminA.ID, Slug: "s2-adm-pod"})
	adminBot1, _ := st.CreateBot(ctx, model.Bot{PodID: adminPod.ID, Name: "adm-b1", LLMModelID: m1.ID})
	adminBot2, _ := st.CreateBot(ctx, model.Bot{PodID: adminPod.ID, Name: "adm-b2", LLMModelID: m2.ID})
	bobPod, _ := st.CreatePod(ctx, model.Pod{OwnerUserID: bob.ID, CreatedBy: bob.ID, Slug: "s2-bob-pod"})
	bobBot, _ := st.CreateBot(ctx, model.Bot{PodID: bobPod.ID, Name: "bob-b1"})

	tAdm1, err := router.ResolveBotModel(ctx, adminPod, adminBot1, "chat")
	if err != nil {
		t.Fatalf("admin1 ResolveBotModel: %v", err)
	}
	tAdm2, err := router.ResolveBotModel(ctx, adminPod, adminBot2, "chat")
	if err != nil {
		t.Fatalf("admin2 ResolveBotModel: %v", err)
	}
	tBob, err := router.ResolveBotModel(ctx, bobPod, bobBot, "chat")
	if err != nil {
		t.Fatalf("bob ResolveBotModel: %v", err)
	}

	// 1. Admin occupies the single SFQ slot.
	doneAdm1 := make(chan error, 1)
	go func() {
		_, cerr := router.CompleteStream(ctx, model.ChatRequest{UserID: adminA.ID, Target: tAdm1, Model: tAdm1.ModelID}, nil)
		doneAdm1 <- cerr
	}()
	<-req1Started

	// 2. Bob's granted request AND Admin's m2 request both queue behind req1.
	doneBob := make(chan error, 1)
	go func() {
		_, cerr := router.CompleteStream(ctx, model.ChatRequest{UserID: bob.ID, Target: tBob, Model: tBob.ModelID}, nil)
		doneBob <- cerr
	}()
	doneAdm2 := make(chan error, 1)
	go func() {
		_, cerr := router.CompleteStream(ctx, model.ChatRequest{UserID: adminA.ID, Target: tAdm2, Model: tAdm2.ModelID}, nil)
		doneAdm2 <- cerr
	}()
	time.Sleep(60 * time.Millisecond)

	// 3. Revoke Bob's grant AND disable m2 while both are waiting in SFQ.
	if err := st.RevokeLLMModelGrant(ctx, adminA.ID, m1.ID, bob.ID); err != nil {
		t.Fatalf("RevokeLLMModelGrant: %v", err)
	}
	m2.Enabled = false
	if _, err := st.UpdateLLMModel(ctx, m2); err != nil {
		t.Fatalf("disable m2: %v", err)
	}

	// 4. Release req1; both queued requests must fail closed without touching fakeProvider.
	close(releaseReq1)
	if err := <-doneAdm1; err != nil {
		t.Fatalf("admin1 CompleteStream: %v", err)
	}
	bobErr := <-doneBob
	adm2Err := <-doneAdm2
	if !errors.Is(bobErr, model.ErrBotModelUnavailable) {
		t.Fatalf("Bob queued granted request after revoke: expected ErrBotModelUnavailable, got %v", bobErr)
	}
	if !errors.Is(adm2Err, model.ErrBotModelUnavailable) {
		t.Fatalf("Owner queued request after model disable: expected ErrBotModelUnavailable, got %v", adm2Err)
	}
	if got := providerCalls.Load(); got != 1 {
		t.Fatalf("expected strictly 1 upstream provider call (req1 only), got %d", got)
	}
}

// TestStage3Sec_H1_AuthRateLimitEnforcesLimit verifies Hardening H1:
//  1. 30 successful FIDO2 logins from one IP within 5 minutes all succeed
//     (successful auth steps refund their failure-budget slot).
//  2. 21 failed attempts from one IP are throttled (21st returns 429).
//  3. Interleaving successful logins with failed attempts never consumes the
//     failure budget or locks out the IP sooner than failures alone would.
func TestStage3Sec_H1_AuthRateLimitEnforcesLimit(t *testing.T) {
	csrfHdrs := map[string]string{"Origin": fidoOrigin}

	doSuccessLogin := func(t *testing.T, srv *server.Server, key *fidoKey, signCount uint32) {
		t.Helper()
		bRec := doFidoJSON(t, srv, http.MethodPost, "/api/auth/login/begin", nil, csrfHdrs, nil)
		if bRec.Code != http.StatusOK {
			t.Fatalf("login/begin (n=%d) = %d %s, want 200", signCount, bRec.Code, bRec.Body.String())
		}
		var loginBegin struct {
			ChallengeID string         `json:"challenge_id"`
			PublicKey   map[string]any `json:"public_key"`
		}
		decodeJSONBody(t, bRec, &loginBegin)
		loginChal, _ := loginBegin.PublicKey["challenge"].(string)
		cdGet, authData, sig := key.buildAssertion(t, loginChal, signCount)
		fRec := doFidoJSON(t, srv, http.MethodPost, "/api/auth/login/finish", map[string]any{
			"challenge_id":       loginBegin.ChallengeID,
			"credential_id":      base64.RawURLEncoding.EncodeToString(key.credID),
			"client_data_json":   cdGet,
			"authenticator_data": authData,
			"signature":          sig,
		}, csrfHdrs, nil)
		if fRec.Code != http.StatusOK {
			t.Fatalf("login/finish (n=%d) = %d %s, want 200", signCount, fRec.Code, fRec.Body.String())
		}
	}

	// Subtest 1: 30 successful logins from one IP all succeed.
	t.Run("30_successful_logins_succeed", func(t *testing.T) {
		srv, st, _, _ := newStage3FidoLLMServer(t)
		key := newFidoKey(t)
		bootstrapAdmin(t, srv, st, "h1ok", key)
		for i := uint32(1); i <= 30; i++ {
			doSuccessLogin(t, srv, key, i)
		}
	})

	// Subtest 2: 21 failed attempts from one IP -> 21st returns 429.
	t.Run("21_failed_attempts_limited", func(t *testing.T) {
		srv, _, _, _ := newStage3FidoLLMServer(t)
		for i := 1; i <= 20; i++ {
			rr := doFidoJSON(t, srv, http.MethodPost, "/api/auth/invite/inspect", map[string]any{"token": "nonexistent"}, csrfHdrs, nil)
			if rr.Code != http.StatusUnauthorized {
				t.Fatalf("failed attempt %d = %d, want 401", i, rr.Code)
			}
		}
		rr21 := doFidoJSON(t, srv, http.MethodPost, "/api/auth/invite/inspect", map[string]any{"token": "nonexistent"}, csrfHdrs, nil)
		if rr21.Code != http.StatusTooManyRequests {
			t.Fatalf("failed attempt 21 = %d %s, want 429 Too Many Requests", rr21.Code, rr21.Body.String())
		}
	})

	// Subtest 3: Mixed traffic — 15 failures + 30 successful logins + 5 failures
	// all execute cleanly (successes do not eat the 20-failure budget), then the
	// 21st failure returns 429.
	t.Run("mixed_successes_do_not_shorten_failure_budget", func(t *testing.T) {
		srv, st, _, _ := newStage3FidoLLMServer(t)
		key := newFidoKey(t)
		bootstrapAdmin(t, srv, st, "h1mix", key)

		for i := 1; i <= 15; i++ {
			rr := doFidoJSON(t, srv, http.MethodPost, "/api/auth/invite/inspect", map[string]any{"token": "bad"}, csrfHdrs, nil)
			if rr.Code != http.StatusUnauthorized {
				t.Fatalf("initial failure %d = %d, want 401", i, rr.Code)
			}
		}
		for i := uint32(1); i <= 30; i++ {
			doSuccessLogin(t, srv, key, i)
		}
		for i := 16; i <= 20; i++ {
			rr := doFidoJSON(t, srv, http.MethodPost, "/api/auth/invite/inspect", map[string]any{"token": "bad"}, csrfHdrs, nil)
			if rr.Code != http.StatusUnauthorized {
				t.Fatalf("post-success failure %d = %d, want 401 (successes must not consume failure budget)", i, rr.Code)
			}
		}
		rr21 := doFidoJSON(t, srv, http.MethodPost, "/api/auth/invite/inspect", map[string]any{"token": "bad"}, csrfHdrs, nil)
		if rr21.Code != http.StatusTooManyRequests {
			t.Fatalf("failure 21 = %d %s, want 429", rr21.Code, rr21.Body.String())
		}
	})
}

// TestStage3Sec_H2_FidoChallengeBindsTokenHash verifies Hardening H2:
// a bootstrap/invite ceremony started with token A cannot be finished by
// presenting token B, and token B remains unconsumed.
func TestStage3Sec_H2_FidoChallengeBindsTokenHash(t *testing.T) {
	ctx := context.Background()
	srv, st, _, _ := newStage3FidoLLMServer(t)
	csrfHdrs := map[string]string{"Origin": fidoOrigin}

	_, adminCookies := bootstrapAdmin(t, srv, st, "h2admin", newFidoKey(t))

	// Create two distinct invites (tokA for admin, tokB for regular user).
	invA := doFidoJSON(t, srv, http.MethodPost, "/api/admin/invites", map[string]any{
		"username": "usera",
		"role":     "admin",
	}, csrfHdrs, adminCookies)
	if invA.Code != http.StatusCreated {
		t.Fatalf("create invite A: %d %s", invA.Code, invA.Body.String())
	}
	var respA model.AdminInviteResponse
	decodeJSONBody(t, invA, &respA)

	invB := doFidoJSON(t, srv, http.MethodPost, "/api/admin/invites", map[string]any{
		"username": "userb",
		"role":     "user",
	}, csrfHdrs, adminCookies)
	if invB.Code != http.StatusCreated {
		t.Fatalf("create invite B: %d %s", invB.Code, invB.Body.String())
	}
	var respB model.AdminInviteResponse
	decodeJSONBody(t, invB, &respB)

	// Begin ceremony with token A, then try to finish with token B.
	code, beginResp := registrationBegin(t, srv, respA.Token, "usera")
	if code != http.StatusOK {
		t.Fatalf("bootstrap begin with tokA: %d", code)
	}
	finCode, _, _ := registrationFinish(t, srv, respB.Token, beginResp, newFidoKey(t))
	if finCode != http.StatusUnauthorized {
		t.Fatalf("swapped token finish = %d, want 401", finCode)
	}
	// Verify token B was NOT consumed by the failed swap attempt.
	tokB, err := st.GetBootstrapTokenByHash(ctx, auth.HashToken(respB.Token))
	if err != nil {
		t.Fatalf("GetBootstrapTokenByHash(tokB): %v", err)
	}
	if tokB.ConsumedAt != nil {
		t.Fatalf("token B must remain unconsumed after rejected token swap")
	}
}

// TestStage3Sec_H3_ApplyInviteLLMGrantAtomic verifies Hardening H3:
// ApplyInviteLLMGrantIfLive atomically verifies the active-admin + enabled
// predicate inside a single SQLite transaction before writing grant or default.
func TestStage3Sec_H3_ApplyInviteLLMGrantAtomic(t *testing.T) {
	ctx := context.Background()
	_, st, _, _, _ := newStage3SecProxyServer(t)

	adm, _ := st.CreateUser(ctx, model.User{ID: "h3-adm", Username: "h3adm", Role: model.UserRoleAdmin})
	u1, _ := st.CreateUser(ctx, model.User{ID: "h3-u1", Username: "h3u1", Role: model.UserRoleUser})
	u2, _ := st.CreateUser(ctx, model.User{ID: "h3-u2", Username: "h3u2", Role: model.UserRoleUser})
	u3, _ := st.CreateUser(ctx, model.User{ID: "h3-u3", Username: "h3u3", Role: model.UserRoleUser})

	ep, _ := st.CreateLLMEndpoint(ctx, model.LLMEndpoint{
		OwnerUserID: adm.ID,
		Name:        "EP",
		BaseURL:     "https://api.example.test/v1",
		Enabled:     true,
	})
	m, _ := st.CreateLLMModel(ctx, model.LLMModel{
		EndpointID:  ep.ID,
		OwnerUserID: adm.ID,
		ModelID:     "m1",
		DisplayName: "M1",
		Enabled:     true,
	})

	// Live -> applied + sets default.
	ok, err := st.ApplyInviteLLMGrantIfLive(ctx, u1.ID, adm.ID, m.ID, "chat")
	if err != nil || !ok {
		t.Fatalf("ApplyInviteLLMGrantIfLive live = (%v, %v), want (true, nil)", ok, err)
	}
	if us, _ := st.GetUserSettings(ctx, u1.ID); us == nil || us.DefaultLLMModelID != m.ID {
		t.Fatalf("expected u1 default=%s, got %+v", m.ID, us)
	}

	// Disabled model -> not applied, zero grant/default rows.
	m.Enabled = false
	_, _ = st.UpdateLLMModel(ctx, m)
	ok, err = st.ApplyInviteLLMGrantIfLive(ctx, u2.ID, adm.ID, m.ID, "chat")
	if err != nil || ok {
		t.Fatalf("ApplyInviteLLMGrantIfLive disabled model = (%v, %v), want (false, nil)", ok, err)
	}
	if gs, _ := st.ListLLMGrantsForGrantee(ctx, u2.ID); len(gs) != 0 {
		t.Fatalf("expected 0 grants for u2, got %d", len(gs))
	}

	// Re-enable model, demote admin -> not applied, zero grant/default rows.
	m.Enabled = true
	_, _ = st.UpdateLLMModel(ctx, m)
	adm.Role = model.UserRoleUser
	_, _ = st.UpdateUserAdmin(ctx, adm)
	ok, err = st.ApplyInviteLLMGrantIfLive(ctx, u3.ID, adm.ID, m.ID, "chat")
	if err != nil || ok {
		t.Fatalf("ApplyInviteLLMGrantIfLive demoted admin = (%v, %v), want (false, nil)", ok, err)
	}
	if gs, _ := st.ListLLMGrantsForGrantee(ctx, u3.ID); len(gs) != 0 {
		t.Fatalf("expected 0 grants for u3, got %d", len(gs))
	}
	if _, err := st.GetAccessibleLLMModel(ctx, u1.ID, m.ID); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("expected u1 grant dormant after admin demotion, got err=%v", err)
	}
}

// TestStage3Beh_AllCurrentUsersSetDefaultForExistingGrantee verifies Behaviour
// Nit 1: POST /grants with all_current_users=true and set_default_if_unset=true
// sets the default and delivers account_llm_updated SSE for a user who ALREADY
// held the grant but had no usable default (llm_ready=false).
func TestStage3Beh_AllCurrentUsersSetDefaultForExistingGrantee(t *testing.T) {
	ctx := context.Background()
	srv, st, _, _, hub := newStage3SecProxyServer(t)

	adm, _ := st.CreateUser(ctx, model.User{ID: "n1-adm", Username: "n1adm", Role: model.UserRoleAdmin})
	alice, _ := st.CreateUser(ctx, model.User{ID: "n1-alice", Username: "n1alice", Role: model.UserRoleUser})
	bob, _ := st.CreateUser(ctx, model.User{ID: "n1-bob", Username: "n1bob", Role: model.UserRoleUser})
	carol, _ := st.CreateUser(ctx, model.User{ID: "n1-carol", Username: "n1carol", Role: model.UserRoleUser})

	ep, _ := st.CreateLLMEndpoint(ctx, model.LLMEndpoint{
		OwnerUserID: adm.ID,
		Name:        "EP",
		BaseURL:     "https://api.example.test/v1",
		Enabled:     true,
	})
	m, _ := st.CreateLLMModel(ctx, model.LLMModel{
		EndpointID:  ep.ID,
		OwnerUserID: adm.ID,
		ModelID:     "m-shared",
		DisplayName: "Shared M",
		Enabled:     true,
	})

	type grantResp struct {
		GrantedCount int `json:"granted_count"`
		DefaultsSet  int `json:"defaults_set"`
	}

	// 0. Single new user WITH set_default_if_unset=true -> granted_count=1, defaults_set=1 (never double-counted).
	recAlice := doAsUser(t, srv, adm.ID, http.MethodPost, "/api/account/llm/models/"+m.ID+"/grants", map[string]any{
		"user_id":              alice.ID,
		"set_default_if_unset": true,
	})
	if recAlice.Code != http.StatusCreated {
		t.Fatalf("grant alice: %d %s", recAlice.Code, recAlice.Body.String())
	}
	var gAlice grantResp
	_ = json.Unmarshal(recAlice.Body.Bytes(), &gAlice)
	if gAlice.GrantedCount != 1 || gAlice.DefaultsSet != 1 {
		t.Fatalf("single user with set_default: got %+v, want granted_count=1 defaults_set=1", gAlice)
	}

	// 1. Grant to Bob WITHOUT setting default (Bob holds grant, but llm_ready=false).
	rec := doAsUser(t, srv, adm.ID, http.MethodPost, "/api/account/llm/models/"+m.ID+"/grants", map[string]any{
		"user_id":              bob.ID,
		"set_default_if_unset": false,
	})
	if rec.Code != http.StatusCreated {
		t.Fatalf("initial grant bob: %d %s", rec.Code, rec.Body.String())
	}
	var gBob grantResp
	_ = json.Unmarshal(rec.Body.Bytes(), &gBob)
	if gBob.GrantedCount != 1 || gBob.DefaultsSet != 0 {
		t.Fatalf("single user without default: got %+v, want granted_count=1 defaults_set=0", gBob)
	}
	if us, _ := st.GetUserSettings(ctx, bob.ID); us != nil && us.DefaultLLMModelID != "" {
		t.Fatalf("expected Bob to have no default initially, got %+v", us)
	}

	_, aliceCh, unsubAlice := hub.SubscribeClientWithRole(alice.ID, false)
	defer unsubAlice()
	_, bobCh, unsubBob := hub.SubscribeClientWithRole(bob.ID, false)
	defer unsubBob()
	_, carolCh, unsubCarol := hub.SubscribeClientWithRole(carol.ID, false)
	defer unsubCarol()

	// 2. Share with all_current_users + set_default_if_unset=true:
	//    - alice already has grant + default (untouched -> 0 SSE)
	//    - bob already has grant, lacks default (default set -> 1 SSE)
	//    - carol is newly granted + default set (1 SSE)
	//    Expect granted_count=1 (carol only), defaults_set=2 (bob + carol).
	allRec := doAsUser(t, srv, adm.ID, http.MethodPost, "/api/account/llm/models/"+m.ID+"/grants", map[string]any{
		"all_current_users":    true,
		"set_default_if_unset": true,
	})
	if allRec.Code != http.StatusCreated {
		t.Fatalf("all_current_users + set_default: %d %s", allRec.Code, allRec.Body.String())
	}
	var gAll grantResp
	_ = json.Unmarshal(allRec.Body.Bytes(), &gAll)
	if gAll.GrantedCount != 1 || gAll.DefaultsSet != 2 {
		t.Fatalf("all_current_users + set_default: got %+v, want granted_count=1 defaults_set=2", gAll)
	}

	// Both Bob (pre-existing grantee with no default) and Carol (new grantee) get default + SSE!
	for _, u := range []model.User{bob, carol} {
		us, _ := st.GetUserSettings(ctx, u.ID)
		if us == nil || us.DefaultLLMModelID != m.ID {
			t.Fatalf("user %s expected default=%s, got %+v", u.Username, m.ID, us)
		}
		meRec := doAsUser(t, srv, u.ID, http.MethodGet, "/api/me", nil)
		var me model.MeResponse
		_ = json.Unmarshal(meRec.Body.Bytes(), &me)
		if !me.LLMReady {
			t.Fatalf("user %s expected llm_ready=true, got %+v", u.Username, me)
		}
	}
	drainOne := func(ch <-chan model.SSEEvent) int {
		n := 0
		for {
			select {
			case ev := <-ch:
				if ev.Type == "account_llm_updated" {
					n++
				}
			default:
				return n
			}
		}
	}
	if a, b, c := drainOne(aliceCh), drainOne(bobCh), drainOne(carolCh); a != 0 || b != 1 || c != 1 {
		t.Fatalf("expected SSE alice=0 bob=1 carol=1, got alice=%d bob=%d carol=%d", a, b, c)
	}
}
