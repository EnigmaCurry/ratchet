package server_test

import (
	"context"
	"encoding/base64"
	"errors"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/EnigmaCurry/ratchet/internal/actor"
	"github.com/EnigmaCurry/ratchet/internal/auth"
	"github.com/EnigmaCurry/ratchet/internal/config"
	"github.com/EnigmaCurry/ratchet/internal/model"
	"github.com/EnigmaCurry/ratchet/internal/server"
	"github.com/EnigmaCurry/ratchet/internal/store"
	"github.com/EnigmaCurry/ratchet/internal/ui"
	"github.com/EnigmaCurry/ratchet/internal/vault"
)

func newMultiTenantFidoServer(t *testing.T) (*server.Server, model.Store, *actor.EventHub) {
	t.Helper()
	st, err := store.Open(filepath.Join(t.TempDir(), "ratchet.db"))
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })

	vt := vault.New()
	hub := actor.NewEventHub()
	hub.SetPodAccessChecker(func(userID, podID string) bool {
		ok, cerr := st.CheckPodAccess(context.Background(), userID, podID, model.PodRoleViewer)
		return cerr == nil && ok
	})
	logBuf := actor.NewLogBuffer(50, hub)

	cfg := config.Config{
		AuthMode:    "fido",
		PublicURL:   fidoOrigin,
		OwnerUser:   "owner",
		SessionTTLS: 300,
		ListenAddr:  "127.0.0.1:8443",
	}
	srv := server.New(server.Deps{
		Cfg:   cfg,
		Store: st,
		Vault: vt,
		Hub:   hub,
		Logs:  logBuf,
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
		UIHandler:       ui.Handler(),
	})
	return srv, st, hub
}

func bootstrapAdmin(t *testing.T, srv http.Handler, st model.Store, username string, key *fidoKey) (userID string, cookies []*http.Cookie) {
	t.Helper()
	rawTok, tokHash, err := auth.GenerateToken()
	if err != nil {
		t.Fatalf("GenerateToken: %v", err)
	}
	now := time.Now().UTC()
	if _, err := st.CreateBootstrapToken(context.Background(), model.AuthBootstrapToken{
		TokenHash: tokHash,
		User:      username,
		Purpose:   "bootstrap",
		Role:      "admin",
		CreatedAt: now,
		ExpiresAt: now.Add(15 * time.Minute),
	}); err != nil {
		t.Fatalf("CreateBootstrapToken: %v", err)
	}
	return registerWithToken(t, srv, rawTok, username, "Admin Key", key)
}

func registerWithToken(t *testing.T, srv http.Handler, rawTok, username, keyName string, key *fidoKey) (userID string, cookies []*http.Cookie) {
	t.Helper()
	originHdr := map[string]string{"Origin": fidoOrigin}
	rr := doFidoJSON(t, srv, http.MethodPost, "/api/auth/bootstrap/begin", map[string]string{
		"token":    rawTok,
		"user":     username,
		"key_name": keyName,
	}, originHdr, nil)
	if rr.Code != http.StatusOK {
		t.Fatalf("bootstrap/begin status=%d body=%s", rr.Code, rr.Body.String())
	}
	var begin struct {
		ChallengeID string `json:"challenge_id"`
		PublicKey   struct {
			Challenge string `json:"challenge"`
		} `json:"public_key"`
	}
	decodeJSONBody(t, rr, &begin)

	cdj, att := key.buildRegistration(t, begin.PublicKey.Challenge)
	rr = doFidoJSON(t, srv, http.MethodPost, "/api/auth/bootstrap/finish", map[string]any{
		"token":              rawTok,
		"challenge_id":       begin.ChallengeID,
		"key_name":           keyName,
		"credential_id":      base64.RawURLEncoding.EncodeToString(key.credID),
		"client_data_json":   cdj,
		"attestation_object": att,
		"transports":         []string{"usb"},
	}, originHdr, nil)
	if rr.Code != http.StatusOK {
		t.Fatalf("bootstrap/finish status=%d body=%s", rr.Code, rr.Body.String())
	}
	var fin struct {
		OK   bool   `json:"ok"`
		User string `json:"user"`
	}
	decodeJSONBody(t, rr, &fin)
	if !fin.OK || fin.User == "" {
		t.Fatalf("unexpected finish payload: %+v", fin)
	}
	return fin.User, rr.Result().Cookies()
}

func TestMultiTenantInviteOnboardingAndProfileCustomization(t *testing.T) {
	srv, st, _ := newMultiTenantFidoServer(t)
	originHdr := map[string]string{"Origin": fidoOrigin}

	// 1) Bootstrap first admin.
	adminKey := newFidoKey(t)
	adminID, adminCookies := bootstrapAdmin(t, srv, st, "owner", adminKey)

	rr := doFidoJSON(t, srv, http.MethodGet, "/api/me", nil, nil, adminCookies)
	if rr.Code != http.StatusOK {
		t.Fatalf("admin /api/me status=%d body=%s", rr.Code, rr.Body.String())
	}
	var adminMe model.MeResponse
	decodeJSONBody(t, rr, &adminMe)
	if adminMe.User != adminID || adminMe.Role != "admin" || adminMe.Username != "owner" {
		t.Fatalf("unexpected admin /api/me: %+v", adminMe)
	}

	// 2) Open signup does not exist: bogus invite/bootstrap token fails.
	rr = doFidoJSON(t, srv, http.MethodPost, "/api/auth/bootstrap/begin", map[string]string{
		"token": "not-a-valid-invite-token",
		"user":  "stranger",
	}, originHdr, nil)
	if rr.Code != http.StatusUnauthorized && rr.Code != http.StatusForbidden {
		t.Fatalf("bogus token expected 401/403, got %d body=%s", rr.Code, rr.Body.String())
	}

	// 3) Admin mints a single-use invite for Alice.
	rr = doFidoJSON(t, srv, http.MethodPost, "/api/admin/invites", map[string]any{
		"username":    "alice",
		"role":        "user",
		"ttl_seconds": 86400,
		"max_pods":    2,
	}, originHdr, adminCookies)
	if rr.Code != http.StatusCreated {
		t.Fatalf("POST /api/admin/invites status=%d body=%s", rr.Code, rr.Body.String())
	}
	var inviteResp model.AdminInviteResponse
	decodeJSONBody(t, rr, &inviteResp)
	if inviteResp.Token == "" || !strings.Contains(inviteResp.URL, "#invite=") || inviteResp.Role != "user" || inviteResp.Username != "alice" {
		t.Fatalf("unexpected invite response: %+v", inviteResp)
	}

	// 4) Unauthenticated invitee inspects the invite link.
	rr = doFidoJSON(t, srv, http.MethodPost, "/api/auth/invite/inspect", map[string]string{
		"token": inviteResp.Token,
	}, originHdr, nil)
	if rr.Code != http.StatusOK {
		t.Fatalf("POST /api/auth/invite/inspect status=%d body=%s", rr.Code, rr.Body.String())
	}
	var inspectResp struct {
		Purpose  string `json:"purpose"`
		Role     string `json:"role"`
		Username string `json:"username"`
	}
	decodeJSONBody(t, rr, &inspectResp)
	if inspectResp.Purpose != "invite" || inspectResp.Role != "user" || inspectResp.Username != "alice" {
		t.Fatalf("unexpected inspect response: %+v", inspectResp)
	}

	// 5) Alice accepts invite by registering her FIDO2 passkey first.
	aliceKey := newFidoKey(t)
	aliceID, aliceCookies := registerWithToken(t, srv, inviteResp.Token, "", "Alice YubiKey", aliceKey)
	if aliceID == adminID {
		t.Fatalf("alice got same user ID as admin (%q)", aliceID)
	}

	// 6) Single-use invariant: reusing the same invite token fails.
	rr = doFidoJSON(t, srv, http.MethodPost, "/api/auth/invite/inspect", map[string]string{
		"token": inviteResp.Token,
	}, originHdr, nil)
	if rr.Code != http.StatusUnauthorized && rr.Code != http.StatusForbidden {
		t.Fatalf("reused invite inspect expected 401/403, got %d body=%s", rr.Code, rr.Body.String())
	}

	// 7) Alice customizes her display name and email; her username is fixed
	//    and only an admin can rename her. The immutable ID stays intact.
	rr = doFidoJSON(t, srv, http.MethodPut, "/api/account/profile", map[string]string{
		"username": "alice_dev",
	}, originHdr, aliceCookies)
	if rr.Code != http.StatusForbidden {
		t.Fatalf("self rename expected 403, got %d body=%s", rr.Code, rr.Body.String())
	}
	rr = doFidoJSON(t, srv, http.MethodPut, "/api/account/profile", map[string]string{
		"display_name": "Alice Developer",
		"email":        "alice@example.com",
	}, originHdr, aliceCookies)
	if rr.Code != http.StatusOK {
		t.Fatalf("PUT /api/account/profile status=%d body=%s", rr.Code, rr.Body.String())
	}
	rr = doFidoJSON(t, srv, http.MethodPut, "/api/admin/users/"+aliceID, map[string]string{
		"username": "alice_dev",
	}, originHdr, adminCookies)
	if rr.Code != http.StatusOK {
		t.Fatalf("admin rename status=%d body=%s", rr.Code, rr.Body.String())
	}
	rr = doFidoJSON(t, srv, http.MethodGet, "/api/me", nil, nil, aliceCookies)
	var aliceMe model.MeResponse
	decodeJSONBody(t, rr, &aliceMe)
	if aliceMe.User != aliceID || aliceMe.Username != "alice_dev" || aliceMe.DisplayName != "Alice Developer" || aliceMe.Email != "alice@example.com" || aliceMe.Role != "user" || aliceMe.MaxPods != 2 {
		t.Fatalf("unexpected alice /api/me after profile update: %+v", aliceMe)
	}

	// Renaming onto another account's username returns 409 Conflict.
	rr = doFidoJSON(t, srv, http.MethodPut, "/api/admin/users/"+aliceID, map[string]string{
		"username": adminMe.Username,
	}, originHdr, adminCookies)
	if rr.Code != http.StatusConflict {
		t.Fatalf("username collision expected 409, got %d body=%s", rr.Code, rr.Body.String())
	}

	// 8) Multi-user login/begin without username hides allowCredentials (discoverable only),
	//    while providing username="alice_dev" scopes allowCredentials to Alice's key.
	rr = doFidoJSON(t, srv, http.MethodPost, "/api/auth/login/begin", map[string]string{}, originHdr, nil)
	if rr.Code != http.StatusOK {
		t.Fatalf("login/begin (no username) status=%d body=%s", rr.Code, rr.Body.String())
	}
	var loginDiscoverable struct {
		ChallengeID string `json:"challenge_id"`
		PublicKey   struct {
			Challenge        string `json:"challenge"`
			AllowCredentials []any  `json:"allowCredentials"`
		} `json:"public_key"`
	}
	decodeJSONBody(t, rr, &loginDiscoverable)
	if len(loginDiscoverable.PublicKey.AllowCredentials) != 0 {
		t.Fatalf("multi-user login/begin without username leaked %d credentials", len(loginDiscoverable.PublicKey.AllowCredentials))
	}

	rr = doFidoJSON(t, srv, http.MethodPost, "/api/auth/login/begin", map[string]string{"username": "alice_dev"}, originHdr, nil)
	if rr.Code != http.StatusOK {
		t.Fatalf("login/begin (username=alice_dev) status=%d body=%s", rr.Code, rr.Body.String())
	}
	var loginScoped struct {
		ChallengeID string `json:"challenge_id"`
		PublicKey   struct {
			Challenge        string `json:"challenge"`
			AllowCredentials []struct {
				ID string `json:"id"`
			} `json:"allowCredentials"`
		} `json:"public_key"`
	}
	decodeJSONBody(t, rr, &loginScoped)
	if len(loginScoped.PublicKey.AllowCredentials) != 1 || loginScoped.PublicKey.AllowCredentials[0].ID != base64.RawURLEncoding.EncodeToString(aliceKey.credID) {
		t.Fatalf("expected only alice's credential, got %+v", loginScoped.PublicKey.AllowCredentials)
	}

	// Complete login with Alice's key.
	cdj, authData, sig := aliceKey.buildAssertion(t, loginScoped.PublicKey.Challenge, 1)
	rr = doFidoJSON(t, srv, http.MethodPost, "/api/auth/login/finish", map[string]string{
		"challenge_id":       loginScoped.ChallengeID,
		"credential_id":      base64.RawURLEncoding.EncodeToString(aliceKey.credID),
		"client_data_json":   cdj,
		"authenticator_data": authData,
		"signature":          sig,
	}, originHdr, nil)
	if rr.Code != http.StatusOK {
		t.Fatalf("alice login/finish status=%d body=%s", rr.Code, rr.Body.String())
	}
}

func TestMultiTenantIsolationAndAdminGuards(t *testing.T) {
	srv, st, _ := newMultiTenantFidoServer(t)
	originHdr := map[string]string{"Origin": fidoOrigin}

	adminKey := newFidoKey(t)
	_, adminCookies := bootstrapAdmin(t, srv, st, "owner", adminKey)

	// Invite Alice (non-admin).
	rr := doFidoJSON(t, srv, http.MethodPost, "/api/admin/invites", map[string]any{
		"username": "alice",
		"role":     "user",
	}, originHdr, adminCookies)
	var inv struct {
		Token string `json:"token"`
	}
	decodeJSONBody(t, rr, &inv)
	aliceKey := newFidoKey(t)
	_, aliceCookies := registerWithToken(t, srv, inv.Token, "alice", "Alice Key", aliceKey)

	// Both Admin and Alice create a Pod with the SAME slug "webapp".
	rr = doFidoJSON(t, srv, http.MethodPost, "/api/pods", map[string]any{
		"slug":         "webapp",
		"display_name": "Admin WebApp",
	}, originHdr, adminCookies)
	if rr.Code != http.StatusCreated {
		t.Fatalf("admin create pod status=%d body=%s", rr.Code, rr.Body.String())
	}
	var adminPod model.Pod
	decodeJSONBody(t, rr, &adminPod)

	rr = doFidoJSON(t, srv, http.MethodPost, "/api/pods", map[string]any{
		"slug":         "webapp",
		"display_name": "Alice WebApp",
	}, originHdr, aliceCookies)
	if rr.Code != http.StatusCreated {
		t.Fatalf("alice create same-slug pod status=%d body=%s", rr.Code, rr.Body.String())
	}
	var alicePod model.Pod
	decodeJSONBody(t, rr, &alicePod)
	if adminPod.ID == alicePod.ID {
		t.Fatalf("expected distinct pod IDs for same slug across tenants")
	}

	// Each user's ListPods returns ONLY their own Pod (even admin does not see Alice's private Pod).
	rr = doFidoJSON(t, srv, http.MethodGet, "/api/pods", nil, nil, adminCookies)
	var adminPods []model.Pod
	decodeJSONBody(t, rr, &adminPods)
	if len(adminPods) != 1 || adminPods[0].ID != adminPod.ID {
		t.Fatalf("admin should only see own pod, got %+v", adminPods)
	}

	rr = doFidoJSON(t, srv, http.MethodGet, "/api/pods", nil, nil, aliceCookies)
	var alicePods []model.Pod
	decodeJSONBody(t, rr, &alicePods)
	if len(alicePods) != 1 || alicePods[0].ID != alicePod.ID {
		t.Fatalf("alice should only see own pod, got %+v", alicePods)
	}

	// Create a bot inside Admin's pod and inside Alice's pod.
	rr = doFidoJSON(t, srv, http.MethodPost, "/api/pods/"+adminPod.ID+"/bots", map[string]any{
		"name": "adminbot",
	}, originHdr, adminCookies)
	if rr.Code != http.StatusCreated {
		t.Fatalf("admin create bot status=%d body=%s", rr.Code, rr.Body.String())
	}
	var adminBot model.Bot
	decodeJSONBody(t, rr, &adminBot)

	rr = doFidoJSON(t, srv, http.MethodPost, "/api/pods/"+alicePod.ID+"/bots", map[string]any{
		"name": "alicebot",
	}, originHdr, aliceCookies)
	if rr.Code != http.StatusCreated {
		t.Fatalf("alice create bot status=%d body=%s", rr.Code, rr.Body.String())
	}
	var aliceBot model.Bot
	decodeJSONBody(t, rr, &aliceBot)

	// Cross-tenant access checks: Alice -> Admin's pod/bot MUST be 404 (no ID enumeration)
	// and admin-only routes MUST be 403.
	aliceNoPodAccess := [][2]string{
		{http.MethodGet, "/api/pods/" + adminPod.ID},
		{http.MethodDelete, "/api/pods/" + adminPod.ID},
		{http.MethodGet, "/api/pods/" + adminPod.ID + "/bots"},
		{http.MethodGet, "/api/pods/" + adminPod.ID + "/webhooks"},
		{http.MethodGet, "/api/pods/" + adminPod.ID + "/volume"},
		{http.MethodGet, "/api/bots/" + adminBot.ID},
		{http.MethodGet, "/api/bots/" + adminBot.ID + "/messages"},
		{http.MethodGet, "/api/bots/" + adminBot.ID + "/schedules"},
	}
	for _, tc := range aliceNoPodAccess {
		rr = doFidoJSON(t, srv, tc[0], tc[1], nil, originHdr, aliceCookies)
		if rr.Code != http.StatusNotFound && rr.Code != http.StatusForbidden {
			t.Fatalf("alice %s %s expected 404/403, got %d body=%s", tc[0], tc[1], rr.Code, rr.Body.String())
		}
	}
	aliceAdminOnly := [][2]string{
		{http.MethodGet, "/api/logs"},
		{http.MethodGet, "/api/admin/users"},
		{http.MethodGet, "/api/admin/invites"},
	}
	for _, tc := range aliceAdminOnly {
		rr = doFidoJSON(t, srv, tc[0], tc[1], nil, originHdr, aliceCookies)
		if rr.Code != http.StatusForbidden {
			t.Fatalf("alice %s %s expected 403, got %d body=%s", tc[0], tc[1], rr.Code, rr.Body.String())
		}
	}

	// Cross-tenant access checks: Admin -> Alice's private pod/bot MUST also be 404/403.
	rr = doFidoJSON(t, srv, http.MethodGet, "/api/pods/"+alicePod.ID, nil, nil, adminCookies)
	if rr.Code != http.StatusNotFound && rr.Code != http.StatusForbidden {
		t.Fatalf("admin reading alice's private pod expected 404/403, got %d", rr.Code)
	}
	rr = doFidoJSON(t, srv, http.MethodGet, "/api/bots/"+aliceBot.ID, nil, nil, adminCookies)
	if rr.Code != http.StatusNotFound && rr.Code != http.StatusForbidden {
		t.Fatalf("admin reading alice's private bot expected 404/403, got %d", rr.Code)
	}

	// Non-admin cannot create a privileged Pod.
	rr = doFidoJSON(t, srv, http.MethodPost, "/api/pods", map[string]any{
		"slug":       "priv-attempt",
		"privileged": true,
	}, originHdr, aliceCookies)
	if rr.Code != http.StatusForbidden {
		t.Fatalf("alice privileged pod expected 403, got %d body=%s", rr.Code, rr.Body.String())
	}

	// Non-admin cannot install a global skill.
	rr = doFidoJSON(t, srv, http.MethodPost, "/api/skills/install", map[string]any{
		"scope": "global",
		"url":   "https://example.com/skill.git",
	}, originHdr, aliceCookies)
	if rr.Code != http.StatusForbidden {
		t.Fatalf("alice global skill install expected 403, got %d body=%s", rr.Code, rr.Body.String())
	}

	// Admin CAN access /api/logs and /api/admin/users.
	rr = doFidoJSON(t, srv, http.MethodGet, "/api/logs", nil, nil, adminCookies)
	if rr.Code != http.StatusOK {
		t.Fatalf("admin /api/logs expected 200, got %d body=%s", rr.Code, rr.Body.String())
	}
	rr = doFidoJSON(t, srv, http.MethodGet, "/api/admin/users", nil, nil, adminCookies)
	if rr.Code != http.StatusOK {
		t.Fatalf("admin /api/admin/users expected 200, got %d body=%s", rr.Code, rr.Body.String())
	}
}

func TestMultiTenantQuotasDisableAndRecovery(t *testing.T) {
	srv, st, _ := newMultiTenantFidoServer(t)
	originHdr := map[string]string{"Origin": fidoOrigin}

	adminKey := newFidoKey(t)
	adminID, adminCookies := bootstrapAdmin(t, srv, st, "owner", adminKey)

	// Invite Alice with max_pods = 2.
	rr := doFidoJSON(t, srv, http.MethodPost, "/api/admin/invites", map[string]any{
		"username": "alice",
		"role":     "user",
		"max_pods": 2,
	}, originHdr, adminCookies)
	var inv struct {
		Token string `json:"token"`
	}
	decodeJSONBody(t, rr, &inv)
	aliceKey := newFidoKey(t)
	aliceID, aliceCookies := registerWithToken(t, srv, inv.Token, "alice", "Alice Key", aliceKey)

	// Pod 1 & 2 succeed; Pod 3 hits 429 quota exceeded.
	for i, slug := range []string{"p1", "p2", "p3"} {
		rr = doFidoJSON(t, srv, http.MethodPost, "/api/pods", map[string]any{"slug": slug}, originHdr, aliceCookies)
		if i < 2 && rr.Code != http.StatusCreated {
			t.Fatalf("pod %s expected 201, got %d body=%s", slug, rr.Code, rr.Body.String())
		}
		if i == 2 && rr.Code != http.StatusTooManyRequests {
			t.Fatalf("pod %s over quota expected 429, got %d body=%s", slug, rr.Code, rr.Body.String())
		}
	}

	// Admin cannot demote or disable the last active admin.
	rr = doFidoJSON(t, srv, http.MethodPut, "/api/admin/users/"+adminID, map[string]any{
		"role": "user",
	}, originHdr, adminCookies)
	if rr.Code != http.StatusConflict && rr.Code != http.StatusBadRequest {
		t.Fatalf("demoting last admin expected 400/409, got %d body=%s", rr.Code, rr.Body.String())
	}
	rr = doFidoJSON(t, srv, http.MethodPut, "/api/admin/users/"+adminID, map[string]any{
		"disabled": true,
	}, originHdr, adminCookies)
	if rr.Code != http.StatusConflict && rr.Code != http.StatusBadRequest {
		t.Fatalf("disabling last admin expected 400/409, got %d body=%s", rr.Code, rr.Body.String())
	}

	// Admin disables Alice -> existing session immediately revoked/rejected (401/403),
	// and attempting to log back in with Alice's passkey is rejected (403).
	rr = doFidoJSON(t, srv, http.MethodPut, "/api/admin/users/"+aliceID, map[string]any{
		"disabled": true,
	}, originHdr, adminCookies)
	if rr.Code != http.StatusOK {
		t.Fatalf("disabling alice status=%d body=%s", rr.Code, rr.Body.String())
	}
	rr = doFidoJSON(t, srv, http.MethodGet, "/api/me", nil, nil, aliceCookies)
	if rr.Code != http.StatusUnauthorized && rr.Code != http.StatusForbidden {
		t.Fatalf("disabled alice /api/me expected 401/403, got %d body=%s", rr.Code, rr.Body.String())
	}
	rr = doFidoJSON(t, srv, http.MethodPost, "/api/auth/login/begin", map[string]string{}, originHdr, nil)
	if rr.Code != http.StatusOK {
		t.Fatalf("disabled alice login/begin status=%d body=%s", rr.Code, rr.Body.String())
	}
	var disBegin struct {
		ChallengeID string `json:"challenge_id"`
		PublicKey   struct {
			Challenge string `json:"challenge"`
		} `json:"public_key"`
	}
	decodeJSONBody(t, rr, &disBegin)
	cdj, authData, sig := aliceKey.buildAssertion(t, disBegin.PublicKey.Challenge, 2)
	rr = doFidoJSON(t, srv, http.MethodPost, "/api/auth/login/finish", map[string]string{
		"challenge_id":       disBegin.ChallengeID,
		"credential_id":      base64.RawURLEncoding.EncodeToString(aliceKey.credID),
		"client_data_json":   cdj,
		"authenticator_data": authData,
		"signature":          sig,
	}, originHdr, nil)
	if rr.Code != http.StatusForbidden {
		t.Fatalf("disabled alice login/finish expected 403, got %d body=%s", rr.Code, rr.Body.String())
	}

	// Re-enable Alice and mint a recovery link for a second FIDO2 key.
	rr = doFidoJSON(t, srv, http.MethodPut, "/api/admin/users/"+aliceID, map[string]any{
		"disabled": false,
	}, originHdr, adminCookies)
	if rr.Code != http.StatusOK {
		t.Fatalf("re-enabling alice status=%d body=%s", rr.Code, rr.Body.String())
	}
	rr = doFidoJSON(t, srv, http.MethodPost, "/api/admin/users/"+aliceID+"/recovery-link", map[string]any{
		"ttl_minutes": 15,
	}, originHdr, adminCookies)
	if rr.Code != http.StatusCreated {
		t.Fatalf("recovery-link status=%d body=%s", rr.Code, rr.Body.String())
	}
	var rec struct {
		Token string `json:"token"`
	}
	decodeJSONBody(t, rr, &rec)
	if rec.Token == "" {
		t.Fatalf("empty recovery token")
	}

	// Inspect recovery link -> purpose == "enroll".
	rr = doFidoJSON(t, srv, http.MethodPost, "/api/auth/invite/inspect", map[string]string{
		"token": rec.Token,
	}, originHdr, nil)
	if rr.Code != http.StatusOK {
		t.Fatalf("inspect recovery link status=%d body=%s", rr.Code, rr.Body.String())
	}
	var insp struct {
		Purpose string `json:"purpose"`
	}
	decodeJSONBody(t, rr, &insp)
	if insp.Purpose != "enroll" {
		t.Fatalf("recovery link purpose=%q, want enroll", insp.Purpose)
	}

	// Enroll Alice's backup passkey using the recovery link.
	aliceBackupKey := newFidoKey(t)
	enrolledID, _ := registerWithToken(t, srv, rec.Token, "", "Alice Backup Key", aliceBackupKey)
	if enrolledID != aliceID {
		t.Fatalf("recovery enrolled user=%q, want %q", enrolledID, aliceID)
	}
	creds, err := st.ListLoginCredentialsForUser(context.Background(), aliceID)
	if err != nil {
		t.Fatalf("ListLoginCredentialsForUser: %v", err)
	}
	if len(creds) != 2 {
		t.Fatalf("expected 2 login credentials for alice after recovery, got %d", len(creds))
	}
}

func TestNonMemberAndNonexistentPodAndBotReturnIdentical404(t *testing.T) {
	srv, st, _ := newMultiTenantFidoServer(t)
	originHdr := map[string]string{"Origin": fidoOrigin}

	_, adminCookies := bootstrapAdmin(t, srv, st, "owner", newFidoKey(t))

	rr := doFidoJSON(t, srv, http.MethodPost, "/api/admin/invites", map[string]any{
		"username": "alice",
		"role":     "user",
	}, originHdr, adminCookies)
	if rr.Code != http.StatusCreated {
		t.Fatalf("POST /api/admin/invites status=%d body=%s", rr.Code, rr.Body.String())
	}
	var inv struct {
		Token string `json:"token"`
	}
	decodeJSONBody(t, rr, &inv)
	_, aliceCookies := registerWithToken(t, srv, inv.Token, "alice", "Alice Key", newFidoKey(t))

	rr = doFidoJSON(t, srv, http.MethodPost, "/api/pods", map[string]any{
		"slug":         "admin-pod",
		"display_name": "Admin Pod",
	}, originHdr, adminCookies)
	if rr.Code != http.StatusCreated {
		t.Fatalf("admin create pod status=%d body=%s", rr.Code, rr.Body.String())
	}
	var adminPod model.Pod
	decodeJSONBody(t, rr, &adminPod)

	rr = doFidoJSON(t, srv, http.MethodPost, "/api/pods/"+adminPod.ID+"/bots", map[string]any{
		"name": "admin-bot",
	}, originHdr, adminCookies)
	if rr.Code != http.StatusCreated {
		t.Fatalf("admin create bot status=%d body=%s", rr.Code, rr.Body.String())
	}
	var adminBot model.Bot
	decodeJSONBody(t, rr, &adminBot)

	rr = doFidoJSON(t, srv, http.MethodPost, "/api/pods", map[string]any{
		"slug":         "alice-pod",
		"display_name": "Alice Pod",
	}, originHdr, aliceCookies)
	if rr.Code != http.StatusCreated {
		t.Fatalf("alice create pod status=%d body=%s", rr.Code, rr.Body.String())
	}
	var alicePod model.Pod
	decodeJSONBody(t, rr, &alicePod)

	rr = doFidoJSON(t, srv, http.MethodPost, "/api/pods/"+alicePod.ID+"/bots", map[string]any{
		"name": "alice-bot",
	}, originHdr, aliceCookies)
	if rr.Code != http.StatusCreated {
		t.Fatalf("alice create bot status=%d body=%s", rr.Code, rr.Body.String())
	}
	var aliceBot model.Bot
	decodeJSONBody(t, rr, &aliceBot)

	sealWithTestKey(t, st.(*store.SQLiteStore))
	adminWebhook, err := st.CreateWebhook(context.Background(), model.Webhook{
		Slug:        "admin-wh",
		PodID:       adminPod.ID,
		TargetBotID: adminBot.ID,
		SecretMode:  "bearer",
		SecretValue: "a-secret-for-tests",
	})
	if err != nil {
		t.Fatalf("CreateWebhook(admin): %v", err)
	}
	aliceWebhook, err := st.CreateWebhook(context.Background(), model.Webhook{
		Slug:        "alice-wh",
		PodID:       alicePod.ID,
		TargetBotID: aliceBot.ID,
		SecretMode:  "bearer",
		SecretValue: "a-secret-for-tests",
	})
	if err != nil {
		t.Fatalf("CreateWebhook(alice): %v", err)
	}

	const (
		missingPodID     = "00000000-0000-0000-0000-000000000001"
		missingBotID     = "00000000-0000-0000-0000-000000000002"
		missingWebhookID = "00000000-0000-0000-0000-000000000003"
		wantBody         = "{\"error\":\"not found\"}\n"
	)

	assertIdentical404 := func(who string, cookies []*http.Cookie, method, nonMemberPath, missingPath string, body any) {
		t.Helper()
		nm := doFidoJSON(t, srv, method, nonMemberPath, body, originHdr, cookies)
		ms := doFidoJSON(t, srv, method, missingPath, body, originHdr, cookies)
		if nm.Code != http.StatusNotFound {
			t.Fatalf("%s %s %s (non-member): status=%d body=%q, want 404", who, method, nonMemberPath, nm.Code, nm.Body.String())
		}
		if ms.Code != http.StatusNotFound {
			t.Fatalf("%s %s %s (nonexistent): status=%d body=%q, want 404", who, method, missingPath, ms.Code, ms.Body.String())
		}
		if nm.Code != ms.Code || nm.Body.String() != ms.Body.String() {
			t.Fatalf("%s %s non-member=(%d, %q) != nonexistent=(%d, %q)", who, method, nm.Code, nm.Body.String(), ms.Code, ms.Body.String())
		}
		if nm.Body.String() != wantBody {
			t.Fatalf("%s %s body=%q, want %q", who, method, nm.Body.String(), wantBody)
		}
	}

	podCases := []struct {
		method string
		suffix string
		body   any
	}{
		{http.MethodGet, "", nil},
		{http.MethodPut, "", map[string]any{"display_name": "Probe"}},
		{http.MethodDelete, "", nil},
		{http.MethodGet, "/bots", nil},
		{http.MethodGet, "/webhooks", nil},
		{http.MethodGet, "/preview", nil},
	}
	for _, tc := range podCases {
		assertIdentical404("alice", aliceCookies, tc.method, "/api/pods/"+adminPod.ID+tc.suffix, "/api/pods/"+missingPodID+tc.suffix, tc.body)
		assertIdentical404("admin", adminCookies, tc.method, "/api/pods/"+alicePod.ID+tc.suffix, "/api/pods/"+missingPodID+tc.suffix, tc.body)
	}

	botCases := []struct {
		method string
		suffix string
		body   any
	}{
		{http.MethodGet, "", nil},
		{http.MethodPut, "", map[string]any{"name": "probe"}},
		{http.MethodDelete, "", nil},
		{http.MethodGet, "/messages", nil},
		{http.MethodPost, "/messages", map[string]any{"content": "hi"}},
		{http.MethodGet, "/schedules", nil},
	}
	for _, tc := range botCases {
		assertIdentical404("alice", aliceCookies, tc.method, "/api/bots/"+adminBot.ID+tc.suffix, "/api/bots/"+missingBotID+tc.suffix, tc.body)
		assertIdentical404("admin", adminCookies, tc.method, "/api/bots/"+aliceBot.ID+tc.suffix, "/api/bots/"+missingBotID+tc.suffix, tc.body)
	}

	webhookCases := []struct {
		method string
		body   any
	}{
		{http.MethodPut, map[string]any{"enabled": true}},
		{http.MethodDelete, nil},
	}
	for _, tc := range webhookCases {
		assertIdentical404("alice", aliceCookies, tc.method, "/api/webhooks/"+adminWebhook.ID, "/api/webhooks/"+missingWebhookID, tc.body)
		assertIdentical404("admin", adminCookies, tc.method, "/api/webhooks/"+aliceWebhook.ID, "/api/webhooks/"+missingWebhookID, tc.body)
	}
}

type lookupFaultStore struct {
	model.Store
	podFn     func(id string) (model.Pod, error)
	botFn     func(id string) (model.Bot, error)
	webhookFn func(id string) (model.Webhook, error)
}

func (f *lookupFaultStore) GetPod(ctx context.Context, id string) (model.Pod, error) {
	if f.podFn != nil {
		return f.podFn(id)
	}
	return f.Store.GetPod(ctx, id)
}

func (f *lookupFaultStore) GetBot(ctx context.Context, id string) (model.Bot, error) {
	if f.botFn != nil {
		return f.botFn(id)
	}
	return f.Store.GetBot(ctx, id)
}

func (f *lookupFaultStore) GetWebhook(ctx context.Context, id string) (model.Webhook, error) {
	if f.webhookFn != nil {
		return f.webhookFn(id)
	}
	return f.Store.GetWebhook(ctx, id)
}

func TestAccessLookupPreservesStoreErrors(t *testing.T) {
	baseStore, err := store.Open(filepath.Join(t.TempDir(), "ratchet.db"))
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	t.Cleanup(func() { _ = baseStore.Close() })

	const user = "alice"
	if _, err := baseStore.EnsureUser(context.Background(), user, user, model.UserRoleUser); err != nil {
		t.Fatalf("EnsureUser: %v", err)
	}

	fault := &lookupFaultStore{Store: baseStore}
	srv := server.New(server.Deps{
		Cfg:             config.Config{AuthMode: "dev", DataDir: t.TempDir()},
		Store:           fault,
		Vault:           vault.New(),
		UserFromContext: func(context.Context) string { return user },
		UIHandler:       ui.Handler(),
	})

	do := func(method, path string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(method, path, nil)
		rec := httptest.NewRecorder()
		srv.ServeHTTP(rec, req)
		return rec
	}

	dbErr := errors.New("sqlite3: disk I/O error")
	const wantNotFound = "{\"error\":\"not found\"}\n"

	// 1. Direct GetPod / GetBot / GetWebhook store errors stay 500 Internal Server Error.
	fault.podFn = func(string) (model.Pod, error) { return model.Pod{}, dbErr }
	fault.botFn = func(string) (model.Bot, error) { return model.Bot{}, dbErr }
	fault.webhookFn = func(string) (model.Webhook, error) { return model.Webhook{}, dbErr }

	if rec := do(http.MethodGet, "/api/pods/p1"); rec.Code != http.StatusInternalServerError {
		t.Fatalf("GetPod I/O error: status=%d body=%q, want 500", rec.Code, rec.Body.String())
	}
	if rec := do(http.MethodGet, "/api/bots/b1"); rec.Code != http.StatusInternalServerError {
		t.Fatalf("GetBot I/O error: status=%d body=%q, want 500", rec.Code, rec.Body.String())
	}
	if rec := do(http.MethodDelete, "/api/webhooks/w1"); rec.Code != http.StatusInternalServerError {
		t.Fatalf("GetWebhook I/O error: status=%d body=%q, want 500", rec.Code, rec.Body.String())
	}

	// 2. Parent GetPod store errors inside requireBotAccess and requireWebhookAccess stay 500,
	// while store.ErrNotFound on the parent Pod returns the uniform 404 body.
	fault.botFn = func(id string) (model.Bot, error) {
		return model.Bot{ID: id, PodID: "parent-pod", Name: "bot"}, nil
	}
	fault.webhookFn = func(id string) (model.Webhook, error) {
		return model.Webhook{ID: id, PodID: "parent-pod", Slug: "wh"}, nil
	}
	if rec := do(http.MethodGet, "/api/bots/b1"); rec.Code != http.StatusInternalServerError {
		t.Fatalf("bot parent GetPod I/O error: status=%d body=%q, want 500", rec.Code, rec.Body.String())
	}
	if rec := do(http.MethodDelete, "/api/webhooks/w1"); rec.Code != http.StatusInternalServerError {
		t.Fatalf("webhook parent GetPod I/O error: status=%d body=%q, want 500", rec.Code, rec.Body.String())
	}

	fault.podFn = func(string) (model.Pod, error) { return model.Pod{}, store.ErrNotFound }
	if rec := do(http.MethodGet, "/api/bots/b1"); rec.Code != http.StatusNotFound || rec.Body.String() != wantNotFound {
		t.Fatalf("bot parent GetPod ErrNotFound: status=%d body=%q, want 404 %q", rec.Code, rec.Body.String(), wantNotFound)
	}
	if rec := do(http.MethodDelete, "/api/webhooks/w1"); rec.Code != http.StatusNotFound || rec.Body.String() != wantNotFound {
		t.Fatalf("webhook parent GetPod ErrNotFound: status=%d body=%q, want 404 %q", rec.Code, rec.Body.String(), wantNotFound)
	}
}
