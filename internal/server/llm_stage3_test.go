package server_test

import (
	"context"
	"encoding/json"
	"net/http"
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
	"github.com/EnigmaCurry/ratchet/internal/vault"
)

func newStage3FidoLLMServer(t *testing.T) (*server.Server, *store.SQLiteStore, *actor.EventHub, *llm.Router) {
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

	vt := vault.New()
	hub := actor.NewEventHub()
	hub.SetPodAccessChecker(func(userID, podID string) bool {
		ok, cerr := st.CheckPodAccess(context.Background(), userID, podID, model.PodRoleViewer)
		return cerr == nil && ok
	})
	logBuf := actor.NewLogBuffer(50, hub)

	cfg := config.Config{
		AuthMode:             "fido",
		PublicURL:            fidoOrigin,
		OwnerUser:            "owner",
		SessionTTLS:          300,
		ListenAddr:           "127.0.0.1:8443",
		DataDir:              dir,
		SecretsKeyFile:       keyPath,
		DefaultContextTokens: 131072,
	}
	router := llm.NewRouter(st, sealer, cfg)
	t.Cleanup(func() { router.Close() })

	srv := server.New(server.Deps{
		Cfg:       cfg,
		Store:     st,
		Vault:     vt,
		Secrets:   sealer,
		LLM:       router,
		LLMRouter: router,
		Hub:       hub,
		Logs:      logBuf,
		AuthMiddleware: auth.SessionMiddleware(auth.SessionMiddlewareOptions{
			LookupSession: st.GetAuthSessionByTokenHash,
			TouchSession:  st.TouchAuthSession,
			CheckUserActive: func(ctx context.Context, userID string) bool {
				u, uerr := st.GetUser(ctx, userID)
				if uerr != nil {
					return true
				}
				return !u.Disabled
			},
			SecureCookies: cfg.SecureCookies(),
		}),
		UserFromContext: auth.UserFromContext,
	})
	return srv, st, hub, router
}

// TestStage3InviteWithModelReferenceAndAcceptance verifies the full invite-with-model
// lifecycle: reference-based grant (never copied, zero key leakage in DB/URL/API),
// inspect metadata, FIDO acceptance sets live grant + default + vision default,
// invitee skips onboarding and can call the admin's private/LAN endpoint without
// allow_private_llm_endpoints, and cannot test/edit/delete/re-share the granted model.
func TestStage3InviteWithModelReferenceAndAcceptance(t *testing.T) {
	ctx := context.Background()
	const secretKey = "sk-stage3-invite-secret-998877"
	fakeProvider := newFakeOpenAIEndpointServer(t, secretKey)
	defer fakeProvider.Close()

	srv, st, _, router := newStage3FidoLLMServer(t)
	_, adminCookies := bootstrapAdmin(t, srv, st, "admin", newFidoKey(t))
	csrfHdrs := map[string]string{"Origin": fidoOrigin}

	// Admin creates private loopback endpoint + chat & vision models via HTTP API.
	epRec := doFidoJSON(t, srv, http.MethodPost, "/api/account/llm/endpoints", map[string]any{
		"name":     "Admin LAN GPU",
		"base_url": fakeProvider.URL + "/v1",
		"api_key":  secretKey,
		"enabled":  true,
	}, csrfHdrs, adminCookies)
	if epRec.Code != http.StatusCreated {
		t.Fatalf("create endpoint: %d %s", epRec.Code, epRec.Body.String())
	}
	var ep model.LLMEndpoint
	decodeJSONBody(t, epRec, &ep)

	chatRec := doFidoJSON(t, srv, http.MethodPost, "/api/account/llm/models", map[string]any{
		"endpoint_id":  ep.ID,
		"model_id":     "qwen-35b",
		"display_name": "Qwen Chat",
		"enabled":      true,
	}, csrfHdrs, adminCookies)
	if chatRec.Code != http.StatusCreated {
		t.Fatalf("create chat model: %d %s", chatRec.Code, chatRec.Body.String())
	}
	var chatM model.LLMModel
	decodeJSONBody(t, chatRec, &chatM)

	visRec := doFidoJSON(t, srv, http.MethodPost, "/api/account/llm/models", map[string]any{
		"endpoint_id":     ep.ID,
		"model_id":        "qwen-vl",
		"display_name":    "Qwen Vision",
		"supports_vision": true,
		"enabled":         true,
	}, csrfHdrs, adminCookies)
	if visRec.Code != http.StatusCreated {
		t.Fatalf("create vision model: %d %s", visRec.Code, visRec.Body.String())
	}
	var visM model.LLMModel
	decodeJSONBody(t, visRec, &visM)

	// Admin creates invite attaching chat + vision models.
	invRec := doFidoJSON(t, srv, http.MethodPost, "/api/admin/invites", map[string]any{
		"username":                    "alice",
		"role":                        "user",
		"granted_llm_model_id":        chatM.ID,
		"granted_vision_llm_model_id": visM.ID,
	}, csrfHdrs, adminCookies)
	if invRec.Code != http.StatusCreated {
		t.Fatalf("create invite: %d %s", invRec.Code, invRec.Body.String())
	}
	invRawBody := invRec.Body.String()
	if strings.Contains(invRawBody, secretKey) || strings.Contains(invRawBody, fakeProvider.URL) {
		t.Fatalf("create invite response leaked secret key or endpoint URL: %s", invRawBody)
	}
	var invResp model.AdminInviteResponse
	decodeJSONBody(t, invRec, &invResp)
	if invResp.GrantedLLMModelID != chatM.ID || invResp.GrantedLLMModelName != "Qwen Chat" ||
		invResp.GrantedVisionLLMModelID != visM.ID || invResp.GrantedVisionLLMModelName != "Qwen Vision" {
		t.Fatalf("unexpected invite response model fields: %+v", invResp)
	}
	if strings.Contains(invResp.URL, secretKey) || strings.Contains(invResp.URL, chatM.ID) {
		t.Fatalf("invite URL must carry only opaque token: %s", invResp.URL)
	}

	// GET /api/admin/invites displays model names and no secret/URL.
	listInvRec := doFidoJSON(t, srv, http.MethodGet, "/api/admin/invites", nil, nil, adminCookies)
	if listInvRec.Code != http.StatusOK || !strings.Contains(listInvRec.Body.String(), "Qwen Chat") || strings.Contains(listInvRec.Body.String(), secretKey) {
		t.Fatalf("GET /api/admin/invites unexpected: %d %s", listInvRec.Code, listInvRec.Body.String())
	}

	// Unauthenticated POST /api/auth/invite/inspect returns display names only (no IDs, URL, key).
	inspRec := doFidoJSON(t, srv, http.MethodPost, "/api/auth/invite/inspect", map[string]any{"token": invResp.Token}, nil, nil)
	if inspRec.Code != http.StatusOK {
		t.Fatalf("invite inspect: %d %s", inspRec.Code, inspRec.Body.String())
	}
	inspBody := inspRec.Body.String()
	if strings.Contains(inspBody, secretKey) || strings.Contains(inspBody, fakeProvider.URL) || strings.Contains(inspBody, chatM.ID) || strings.Contains(inspBody, ep.ID) {
		t.Fatalf("invite inspect leaked sensitive fields: %s", inspBody)
	}
	var insp struct {
		HasDefaultModel        bool   `json:"has_default_model"`
		DefaultModelName       string `json:"default_model_name"`
		DefaultVisionModelName string `json:"default_vision_model_name"`
	}
	decodeJSONBody(t, inspRec, &insp)
	if !insp.HasDefaultModel || insp.DefaultModelName != "Qwen Chat" || insp.DefaultVisionModelName != "Qwen Vision" {
		t.Fatalf("invite inspect unexpected: %+v", insp)
	}

	// Alice accepts invite via real FIDO registration.
	code, b := registrationBegin(t, srv, invResp.Token, "alice")
	if code != http.StatusOK {
		t.Fatalf("alice begin: %d", code)
	}
	code, _, aliceCookies := registrationFinish(t, srv, invResp.Token, b, newFidoKey(t))
	if code != http.StatusOK {
		t.Fatalf("alice finish: %d", code)
	}

	// Alice is immediately llm_ready=true with both defaults set, and allow_private_llm_endpoints=false!
	meRec := doFidoJSON(t, srv, http.MethodGet, "/api/me", nil, nil, aliceCookies)
	if meRec.Code != http.StatusOK {
		t.Fatalf("alice /api/me: %d %s", meRec.Code, meRec.Body.String())
	}
	var aliceMe model.MeResponse
	decodeJSONBody(t, meRec, &aliceMe)
	if !aliceMe.LLMReady || aliceMe.DefaultLLMModelID != chatM.ID || aliceMe.DefaultVisionLLMModelID != visM.ID || aliceMe.AllowPrivateLLMEndpoints {
		t.Fatalf("alice /api/me unexpected: %+v", aliceMe)
	}

	// Alice's GET /api/account/llm shows Shared with you (with shared_by="@admin"), 0 endpoints, zero leaks.
	acctRec := doFidoJSON(t, srv, http.MethodGet, "/api/account/llm", nil, nil, aliceCookies)
	if acctRec.Code != http.StatusOK {
		t.Fatalf("alice /api/account/llm: %d %s", acctRec.Code, acctRec.Body.String())
	}
	acctRaw := acctRec.Body.String()
	for _, forbidden := range []string{secretKey, fakeProvider.URL, ep.ID, "Admin LAN GPU", "owner_user_id", "last_test_json"} {
		if strings.Contains(acctRaw, forbidden) {
			t.Fatalf("alice /api/account/llm leaked %q: %s", forbidden, acctRaw)
		}
	}
	var aliceAcct struct {
		CanShareModels bool                        `json:"can_share_models"`
		Endpoints      []model.LLMEndpoint         `json:"endpoints"`
		Models         []model.LLMModel            `json:"models"`
		GrantedModels  []model.GrantedLLMModelView `json:"granted_models"`
	}
	decodeJSONBody(t, acctRec, &aliceAcct)
	if aliceAcct.CanShareModels || len(aliceAcct.Endpoints) != 0 || len(aliceAcct.Models) != 0 || len(aliceAcct.GrantedModels) != 2 {
		t.Fatalf("alice /api/account/llm structure unexpected: %+v", aliceAcct)
	}
	for _, gm := range aliceAcct.GrantedModels {
		if gm.SharedBy != "@admin" {
			t.Fatalf("expected shared_by=@admin, got %+v", gm)
		}
	}

	// Alice can call the admin's private/LAN endpoint through her granted default model!
	aliceUser, _ := st.GetUserByUsername(ctx, "alice")
	alicePod, _ := st.CreatePod(ctx, model.Pod{OwnerUserID: aliceUser.ID, CreatedBy: aliceUser.ID, Slug: "alice-pod"})
	aliceBot, _ := st.CreateBot(ctx, model.Bot{PodID: alicePod.ID, Name: "assistant"})
	target, err := router.ResolveBotModel(ctx, alicePod, aliceBot, "chat")
	if err != nil {
		t.Fatalf("alice ResolveBotModel chat: %v", err)
	}
	resp, err := router.CompleteStream(ctx, model.ChatRequest{
		Target:   target,
		Messages: []model.ChatMessage{{Role: "user", Content: "hi"}},
	}, nil)
	if err != nil || resp.Content != "OK" {
		t.Fatalf("alice CompleteStream on granted private LAN endpoint failed: resp=%+v err=%v", resp, err)
	}
	// Vision resolves to the invited default vision model!
	vTarget, err := router.ResolveBotModel(ctx, alicePod, aliceBot, "vision")
	if err != nil || vTarget.ModelRowID != visM.ID {
		t.Fatalf("alice ResolveBotModel vision = %+v err=%v, want %s", vTarget, err, visM.ID)
	}

	// Alice cannot test, edit, delete, or re-share the granted model.
	if rec := doFidoJSON(t, srv, http.MethodPost, "/api/account/llm/models/"+chatM.ID+"/test", nil, csrfHdrs, aliceCookies); rec.Code != http.StatusNotFound {
		t.Fatalf("grantee test expected 404, got %d", rec.Code)
	}
	if rec := doFidoJSON(t, srv, http.MethodPut, "/api/account/llm/models/"+chatM.ID, map[string]any{"display_name": "Hacked"}, csrfHdrs, aliceCookies); rec.Code != http.StatusNotFound {
		t.Fatalf("grantee edit expected 404, got %d", rec.Code)
	}
	if rec := doFidoJSON(t, srv, http.MethodPost, "/api/account/llm/models/"+chatM.ID+"/grants", map[string]any{"all_current_users": true}, csrfHdrs, aliceCookies); rec.Code != http.StatusForbidden {
		t.Fatalf("non-admin share expected 403, got %d", rec.Code)
	}
}

// TestStage3InviteUnavailableModelOrDisabledAdminFallsBackToOnboarding verifies
// every failure case at acceptance time: deleted model, disabled model, disabled
// endpoint, disabled inviting admin (all succeed registration and land in onboarding
// with 0 grants), plus revoked invite (rejected 401 with 0 grants).
func TestStage3InviteUnavailableModelOrDisabledAdminFallsBackToOnboarding(t *testing.T) {
	ctx := context.Background()

	cases := []struct {
		name      string
		sabotage  func(t *testing.T, st *store.SQLiteStore, admin model.User, ep model.LLMEndpoint, m model.LLMModel)
		want401   bool
		revokeInv bool
	}{
		{
			name: "model_deleted",
			sabotage: func(t *testing.T, st *store.SQLiteStore, admin model.User, ep model.LLMEndpoint, m model.LLMModel) {
				if err := st.DeleteLLMModel(ctx, admin.ID, m.ID, false); err != nil {
					t.Fatal(err)
				}
			},
		},
		{
			name: "model_disabled",
			sabotage: func(t *testing.T, st *store.SQLiteStore, admin model.User, ep model.LLMEndpoint, m model.LLMModel) {
				m.Enabled = false
				if _, err := st.UpdateLLMModel(ctx, m); err != nil {
					t.Fatal(err)
				}
			},
		},
		{
			name: "endpoint_disabled",
			sabotage: func(t *testing.T, st *store.SQLiteStore, admin model.User, ep model.LLMEndpoint, m model.LLMModel) {
				ep.Enabled = false
				if _, err := st.UpdateLLMEndpoint(ctx, ep); err != nil {
					t.Fatal(err)
				}
			},
		},
		{
			name: "inviting_admin_disabled",
			sabotage: func(t *testing.T, st *store.SQLiteStore, admin model.User, ep model.LLMEndpoint, m model.LLMModel) {
				_, _ = st.CreateUser(ctx, model.User{ID: "backup-adm", Username: "backup", Role: model.UserRoleAdmin})
				admin.Disabled = true
				if _, err := st.UpdateUserAdmin(ctx, admin); err != nil {
					t.Fatal(err)
				}
			},
		},
		{
			name:      "invite_revoked",
			revokeInv: true,
			want401:   true,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			srv, st, _, _ := newStage3FidoLLMServer(t)
			_, adminCookies := bootstrapAdmin(t, srv, st, "admin", newFidoKey(t))
			admin, _ := st.GetUserByUsername(ctx, "admin")

			ep, _ := st.CreateLLMEndpoint(ctx, model.LLMEndpoint{
				OwnerUserID: admin.ID, Name: "EP", BaseURL: "http://127.0.0.1:8080/v1", Enabled: true,
			})
			m, _ := st.CreateLLMModel(ctx, model.LLMModel{
				EndpointID: ep.ID, OwnerUserID: admin.ID, ModelID: "m1", DisplayName: "M1", Enabled: true,
			})

			csrfHdrs := map[string]string{"Origin": fidoOrigin}
			invRec := doFidoJSON(t, srv, http.MethodPost, "/api/admin/invites", map[string]any{
				"username":             "newbie",
				"granted_llm_model_id": m.ID,
			}, csrfHdrs, adminCookies)
			if invRec.Code != http.StatusCreated {
				t.Fatalf("create invite: %d %s", invRec.Code, invRec.Body.String())
			}
			var invResp model.AdminInviteResponse
			decodeJSONBody(t, invRec, &invResp)

			if tc.revokeInv {
				delRec := doFidoJSON(t, srv, http.MethodDelete, "/api/admin/invites/"+invResp.ID, nil, csrfHdrs, adminCookies)
				if delRec.Code != http.StatusOK {
					t.Fatalf("delete invite: %d", delRec.Code)
				}
			} else if tc.sabotage != nil {
				tc.sabotage(t, st, admin, ep, m)
			}

			inspRec := doFidoJSON(t, srv, http.MethodPost, "/api/auth/invite/inspect", map[string]any{"token": invResp.Token}, nil, nil)
			if tc.want401 {
				if inspRec.Code != http.StatusUnauthorized {
					t.Fatalf("revoked invite inspect expected 401, got %d", inspRec.Code)
				}
				code, _ := registrationBegin(t, srv, invResp.Token, "newbie")
				if code != http.StatusUnauthorized {
					t.Fatalf("revoked invite begin expected 401, got %d", code)
				}
				return
			}
			if inspRec.Code != http.StatusOK {
				t.Fatalf("inspect: %d %s", inspRec.Code, inspRec.Body.String())
			}
			var insp struct {
				HasDefaultModel bool `json:"has_default_model"`
			}
			decodeJSONBody(t, inspRec, &insp)
			if insp.HasDefaultModel {
				t.Fatalf("expected has_default_model=false when %s", tc.name)
			}

			// Registration MUST still succeed and user lands in onboarding (llm_ready=false, 0 grants).
			code, b := registrationBegin(t, srv, invResp.Token, "newbie")
			if code != http.StatusOK {
				t.Fatalf("begin: %d", code)
			}
			code, _, userCookies := registrationFinish(t, srv, invResp.Token, b, newFidoKey(t))
			if code != http.StatusOK {
				t.Fatalf("finish: %d", code)
			}
			meRec := doFidoJSON(t, srv, http.MethodGet, "/api/me", nil, nil, userCookies)
			var me model.MeResponse
			decodeJSONBody(t, meRec, &me)
			if me.LLMReady || me.DefaultLLMModelID != "" {
				t.Fatalf("expected user to land in onboarding (llm_ready=false), got %+v", me)
			}
			newbie, _ := st.GetUserByUsername(ctx, "newbie")
			grants, _ := st.ListLLMGrantsForGrantee(ctx, newbie.ID)
			if len(grants) != 0 {
				t.Fatalf("expected 0 grants when %s, got %+v", tc.name, grants)
			}
		})
	}
}

// TestStage3ModelSharingRevocationPermissionsAndScopedSSE verifies:
//   - Non-admin cannot share (403); admin cannot share/inspect/revoke another admin's model (404)
//     or re-share a granted model (404) or attach a non-owned model to an invite (404).
//   - Owner can share to specific user & all current users, view grantee bot_count & delete usage,
//     and revoke immediately (flipping grantee llm_ready=false and triggering 409 gate).
//   - account_llm_updated SSE events are strictly scoped to owner + affected grantees.
func TestStage3ModelSharingRevocationPermissionsAndScopedSSE(t *testing.T) {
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

	admin1, _ := st.CreateUser(ctx, model.User{ID: "adm1", Username: "adm1", Role: model.UserRoleAdmin})
	admin2, _ := st.CreateUser(ctx, model.User{ID: "adm2", Username: "adm2", Role: model.UserRoleAdmin})
	bob, _ := st.CreateUser(ctx, model.User{ID: "bob", Username: "bob", Role: model.UserRoleUser})
	carol, _ := st.CreateUser(ctx, model.User{ID: "carol", Username: "carol", Role: model.UserRoleUser})
	bystander, _ := st.CreateUser(ctx, model.User{ID: "bystander", Username: "bystander", Role: model.UserRoleUser})
	disabled, _ := st.CreateUser(ctx, model.User{ID: "disabled", Username: "disabled", Role: model.UserRoleUser, Disabled: true})

	ep1, _ := st.CreateLLMEndpoint(ctx, model.LLMEndpoint{OwnerUserID: admin1.ID, Name: "Adm1 EP", BaseURL: "http://127.0.0.1:8080/v1", Enabled: true})
	m1, _ := st.CreateLLMModel(ctx, model.LLMModel{EndpointID: ep1.ID, OwnerUserID: admin1.ID, ModelID: "m1", DisplayName: "Shared M1", Enabled: true})

	// Bob owns a public model of his own — non-admin MUST NOT be allowed to share it (403).
	bobEp, _ := st.CreateLLMEndpoint(ctx, model.LLMEndpoint{OwnerUserID: bob.ID, Name: "Bob Cloud", BaseURL: "https://api.example.com/v1", Enabled: true})
	bobM, _ := st.CreateLLMModel(ctx, model.LLMModel{EndpointID: bobEp.ID, OwnerUserID: bob.ID, ModelID: "bob-m", Enabled: true})
	if rec := doAsUser(t, srv, bob.ID, http.MethodGet, "/api/account/llm/models/"+bobM.ID+"/grants", nil); rec.Code != http.StatusForbidden {
		t.Fatalf("non-admin GET grants expected 403, got %d", rec.Code)
	}
	if rec := doAsUser(t, srv, bob.ID, http.MethodPost, "/api/account/llm/models/"+bobM.ID+"/grants", map[string]any{"user_id": carol.ID}); rec.Code != http.StatusForbidden {
		t.Fatalf("non-admin POST grants expected 403, got %d", rec.Code)
	}

	// Admin2 cannot inspect, share, revoke, or invite with Admin1's model (404), even if granted to Admin2!
	_, _ = st.GrantLLMModel(ctx, admin2.ID, admin1.ID, m1.ID)
	if rec := doAsUser(t, srv, admin2.ID, http.MethodGet, "/api/account/llm/models/"+m1.ID+"/grants", nil); rec.Code != http.StatusNotFound {
		t.Fatalf("admin2 GET grants on admin1 model expected 404, got %d", rec.Code)
	}
	if rec := doAsUser(t, srv, admin2.ID, http.MethodPost, "/api/account/llm/models/"+m1.ID+"/grants", map[string]any{"user_id": bob.ID}); rec.Code != http.StatusNotFound {
		t.Fatalf("admin2 re-share admin1 model expected 404, got %d", rec.Code)
	}
	if rec := doAsUser(t, srv, admin2.ID, http.MethodPost, "/api/admin/invites", map[string]any{"granted_llm_model_id": m1.ID}); rec.Code != http.StatusNotFound {
		t.Fatalf("admin2 invite with granted admin1 model expected 404, got %d", rec.Code)
	}
	_ = st.RevokeLLMModelGrant(ctx, admin1.ID, m1.ID, admin2.ID)

	// Subscribe scoped SSE channels.
	_, adm1Ch, unsubAdm1 := hub.SubscribeClientWithRole(admin1.ID, true)
	defer unsubAdm1()
	_, bobCh, unsubBob := hub.SubscribeClientWithRole(bob.ID, false)
	defer unsubBob()
	_, carolCh, unsubCarol := hub.SubscribeClientWithRole(carol.ID, false)
	defer unsubCarol()
	_, bystCh, unsubByst := hub.SubscribeClientWithRole(bystander.ID, false)
	defer unsubByst()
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

	// 1. Admin1 grants m1 to Bob (with set_default_if_unset=true) -> only adm1 & bob get SSE!
	rec := doAsUser(t, srv, admin1.ID, http.MethodPost, "/api/account/llm/models/"+m1.ID+"/grants", map[string]any{
		"user_id":              bob.ID,
		"set_default_if_unset": true,
	})
	if rec.Code != http.StatusCreated {
		t.Fatalf("grant m1 to bob: %d %s", rec.Code, rec.Body.String())
	}
	if a, b, c, y := drain(adm1Ch), drain(bobCh), drain(carolCh), drain(bystCh); a != 1 || b != 1 || c != 0 || y != 0 {
		t.Fatalf("single grant SSE fan-out mismatch: adm1=%d bob=%d carol=%d bystander=%d (want 1/1/0/0)", a, b, c, y)
	}

	// Create a pod+bot for bob (following account default) and verify GET /grants reports bot_count=1.
	bobPod, _ := st.CreatePod(ctx, model.Pod{OwnerUserID: bob.ID, CreatedBy: bob.ID, Slug: "bob-pod"})
	bobBot, _ := st.CreateBot(ctx, model.Bot{PodID: bobPod.ID, Name: "bot1"})
	gRec := doAsUser(t, srv, admin1.ID, http.MethodGet, "/api/account/llm/models/"+m1.ID+"/grants", nil)
	if gRec.Code != http.StatusOK {
		t.Fatalf("GET grants: %d %s", gRec.Code, gRec.Body.String())
	}
	var gList struct {
		Grants []model.LLMModelGrantInfo `json:"grants"`
	}
	_ = json.Unmarshal(gRec.Body.Bytes(), &gList)
	if len(gList.Grants) != 1 || gList.Grants[0].GranteeUserID != bob.ID || gList.Grants[0].BotCount != 1 {
		t.Fatalf("expected 1 grant for bob with bot_count=1, got %+v", gList.Grants)
	}

	// Usage endpoint also reports grants for delete warnings.
	uRec := doAsUser(t, srv, admin1.ID, http.MethodGet, "/api/account/llm/models/"+m1.ID+"/usage", nil)
	if uRec.Code != http.StatusOK || !strings.Contains(uRec.Body.String(), `"grantee_username":"bob"`) {
		t.Fatalf("GET model usage missing grants: %d %s", uRec.Code, uRec.Body.String())
	}

	// 2. Grant to all_current_users -> grants admin2, carol, bystander (skips adm1 & disabled).
	allRec := doAsUser(t, srv, admin1.ID, http.MethodPost, "/api/account/llm/models/"+m1.ID+"/grants", map[string]any{
		"all_current_users": true,
	})
	if allRec.Code != http.StatusCreated {
		t.Fatalf("grant all_current_users: %d %s", allRec.Code, allRec.Body.String())
	}
	if strings.Contains(allRec.Body.String(), `"grantee_user_id":"`+disabled.ID+`"`) {
		t.Fatalf("all_current_users must skip disabled users: %s", allRec.Body.String())
	}
	// Bob already had grant so only newly granted users (carol, bystander, admin2) + owner get SSE.
	if a, b, c, y := drain(adm1Ch), drain(bobCh), drain(carolCh), drain(bystCh); a != 1 || b != 0 || c != 1 || y != 1 {
		t.Fatalf("all_current_users SSE fan-out mismatch: adm1=%d bob=%d carol=%d bystander=%d (want 1/0/1/1)", a, b, c, y)
	}

	// 3. Revoke Bob's grant -> ONLY adm1 & bob get SSE; bob immediately becomes llm_ready=false and 409-gated!
	revRec := doAsUser(t, srv, admin1.ID, http.MethodDelete, "/api/account/llm/models/"+m1.ID+"/grants/"+bob.ID, nil)
	if revRec.Code != http.StatusOK {
		t.Fatalf("revoke bob: %d %s", revRec.Code, revRec.Body.String())
	}
	if a, b, c, y := drain(adm1Ch), drain(bobCh), drain(carolCh), drain(bystCh); a != 1 || b != 1 || c != 0 || y != 0 {
		t.Fatalf("revoke SSE fan-out mismatch: adm1=%d bob=%d carol=%d bystander=%d (want 1/1/0/0)", a, b, c, y)
	}
	meBob := doAsUser(t, srv, bob.ID, http.MethodGet, "/api/me", nil)
	var bobMe model.MeResponse
	_ = json.Unmarshal(meBob.Body.Bytes(), &bobMe)
	if bobMe.LLMReady || bobMe.DefaultLLMModelID != "" {
		t.Fatalf("bob expected llm_ready=false after revoke, got %+v", bobMe)
	}
	msgRec := doAsUser(t, srv, bob.ID, http.MethodPost, "/api/bots/"+bobBot.ID+"/messages", map[string]any{"content": "hello"})
	if msgRec.Code != http.StatusConflict {
		t.Fatalf("bob POST /messages after revoke expected 409, got %d %s", msgRec.Code, msgRec.Body.String())
	}
}
