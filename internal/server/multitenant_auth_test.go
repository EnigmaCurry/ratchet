package server_test

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"net/http"
	"testing"
	"time"

	"github.com/EnigmaCurry/ratchet/internal/auth"
	"github.com/EnigmaCurry/ratchet/internal/model"
)

// mintToken stores a single-use token of the given purpose and returns it raw.
func mintToken(t *testing.T, st model.Store, purpose, user, role string) string {
	t.Helper()
	raw, hash, err := auth.GenerateToken()
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC()
	if _, err := st.CreateBootstrapToken(context.Background(), model.AuthBootstrapToken{
		TokenHash: hash, User: user, Purpose: purpose, Role: role,
		CreatedAt: now, ExpiresAt: now.Add(15 * time.Minute),
	}); err != nil {
		t.Fatal(err)
	}
	return raw
}

type beginResp struct {
	ChallengeID string         `json:"challenge_id"`
	PublicKey   map[string]any `json:"public_key"`
}

func registrationBegin(t *testing.T, srv http.Handler, rawTok, username string) (int, beginResp) {
	t.Helper()
	rr := doFidoJSON(t, srv, http.MethodPost, "/api/auth/bootstrap/begin", map[string]any{"token": rawTok, "username": username}, nil, nil)
	var b beginResp
	if rr.Code == http.StatusOK {
		decodeJSONBody(t, rr, &b)
	}
	return rr.Code, b
}

func registrationFinish(t *testing.T, srv http.Handler, rawTok string, b beginResp, key *fidoKey) (int, map[string]any, []*http.Cookie) {
	t.Helper()
	chal, _ := b.PublicKey["challenge"].(string)
	cdj, att := key.buildRegistration(t, chal)
	rr := doFidoJSON(t, srv, http.MethodPost, "/api/auth/bootstrap/finish", map[string]any{
		"token":              rawTok,
		"challenge_id":       b.ChallengeID,
		"key_name":           "Key",
		"credential_id":      base64.RawURLEncoding.EncodeToString(key.credID),
		"client_data_json":   cdj,
		"attestation_object": att,
	}, nil, nil)
	var out map[string]any
	if rr.Code == http.StatusOK {
		decodeJSONBody(t, rr, &out)
	}
	return rr.Code, out, rr.Result().Cookies()
}

func webauthnUserHandle(id string) string {
	h := sha256.Sum256([]byte("ratchet-webauthn-user:" + id))
	return base64.RawURLEncoding.EncodeToString(h[:])
}

func TestInviteTokenNotBurnedWhenUsernameTaken(t *testing.T) {
	srv, st, _ := newMultiTenantFidoServer(t)
	bootstrapAdmin(t, srv, st, "ryan", newFidoKey(t))
	invite := mintToken(t, st, "invite", "", "user")

	code, b := registrationBegin(t, srv, invite, "bob")
	if code != http.StatusOK {
		t.Fatalf("invite begin code=%d", code)
	}
	// Someone else takes "bob" between begin and finish.
	if _, err := st.CreateUser(context.Background(), model.User{ID: "bob-id", Username: "bob", Role: "user"}); err != nil {
		t.Fatal(err)
	}
	if code, _, _ := registrationFinish(t, srv, invite, b, newFidoKey(t)); code != http.StatusConflict {
		t.Fatalf("finish with taken username code=%d, want 409", code)
	}
	tok, err := st.GetBootstrapTokenByHash(context.Background(), auth.HashToken(invite))
	if err != nil || tok.ConsumedAt != nil {
		t.Fatalf("invite was burned by the failed attempt: %+v %v", tok, err)
	}

	// The same invite still works with another name.
	code, b = registrationBegin(t, srv, invite, "carol")
	if code != http.StatusOK {
		t.Fatalf("retry begin code=%d", code)
	}
	if code, out, _ := registrationFinish(t, srv, invite, b, newFidoKey(t)); code != http.StatusOK || out["username"] != "carol" {
		t.Fatalf("retry finish code=%d out=%v", code, out)
	}
}

func TestRegistrationOptionsDiscoverableWithStableUserHandle(t *testing.T) {
	srv, st, _ := newMultiTenantFidoServer(t)
	bootstrapAdmin(t, srv, st, "ryan", newFidoKey(t))
	invite := mintToken(t, st, "invite", "", "user")

	code, b := registrationBegin(t, srv, invite, "bob")
	if code != http.StatusOK {
		t.Fatalf("invite begin code=%d", code)
	}
	sel, _ := b.PublicKey["authenticatorSelection"].(map[string]any)
	if sel["residentKey"] != "preferred" || sel["requireResidentKey"] != false {
		t.Fatalf("authenticatorSelection = %v, want residentKey preferred / requireResidentKey false", sel)
	}
	user, _ := b.PublicKey["user"].(map[string]any)
	if user["name"] != "bob" || user["displayName"] != "bob" {
		t.Fatalf("webauthn user = %v, want name bob", user)
	}
	code, out, _ := registrationFinish(t, srv, invite, b, newFidoKey(t))
	if code != http.StatusOK {
		t.Fatalf("invite finish code=%d", code)
	}
	// user.id derives from the immutable user ID, not the (changeable) username.
	userID, _ := out["user"].(string)
	if userID == "" || userID == "bob" || user["id"] != webauthnUserHandle(userID) {
		t.Fatalf("webauthn user.id = %v, want handle of user ID %q", user["id"], userID)
	}
}

func TestSecurityKeyRegistrationIsDiscoverableInFidoMode(t *testing.T) {
	srv, st, _ := newMultiTenantFidoServer(t)
	key := newFidoKey(t)
	prf := base64.RawURLEncoding.EncodeToString([]byte("0123456789abcdef0123456789abcdef"))
	fin, cookie := bootstrapEnroll(t, st, srv, key, prf)
	rk, _ := fin["recovery_key"].(string)
	origin := map[string]string{"Origin": fidoOrigin}

	rr := doFidoJSON(t, srv, http.MethodPost, "/api/security/step-up", map[string]any{"method": "recovery", "recovery_key": rk}, origin, []*http.Cookie{cookie})
	if rr.Code != http.StatusOK {
		t.Fatalf("step-up code=%d body=%s", rr.Code, rr.Body.String())
	}
	var su struct {
		StepUpToken string `json:"step_up_token"`
	}
	decodeJSONBody(t, rr, &su)
	rr = doFidoJSON(t, srv, http.MethodPost, "/api/security/webauthn/register/begin", map[string]any{"step_up_token": su.StepUpToken}, origin, []*http.Cookie{cookie})
	if rr.Code != http.StatusOK {
		t.Fatalf("register/begin code=%d body=%s", rr.Code, rr.Body.String())
	}
	var b beginResp
	decodeJSONBody(t, rr, &b)
	sel, _ := b.PublicKey["authenticatorSelection"].(map[string]any)
	if sel["residentKey"] != "preferred" || sel["requireResidentKey"] != false {
		t.Fatalf("authenticatorSelection = %v, want discoverable-preferred", sel)
	}
	user, _ := b.PublicKey["user"].(map[string]any)
	if user["name"] != "ryan" || user["id"] != webauthnUserHandle(userIDOf(t, st, "ryan")) {
		t.Fatalf("webauthn user = %v, want name ryan with the account's user handle", user)
	}
}

func TestUsernameLoginDoesNotRevealAccounts(t *testing.T) {
	srv, st, _ := newMultiTenantFidoServer(t)
	adminKey := newFidoKey(t)
	bootstrapAdmin(t, srv, st, "ryan", adminKey)

	allow := func(username string) []map[string]any {
		t.Helper()
		rr := doFidoJSON(t, srv, http.MethodPost, "/api/auth/login/begin", map[string]any{"username": username}, nil, nil)
		if rr.Code != http.StatusOK {
			t.Fatalf("login/begin(%q) code=%d body=%s", username, rr.Code, rr.Body.String())
		}
		var b beginResp
		decodeJSONBody(t, rr, &b)
		raw, _ := b.PublicKey["allowCredentials"].([]any)
		out := make([]map[string]any, 0, len(raw))
		for _, e := range raw {
			m, _ := e.(map[string]any)
			out = append(out, m)
		}
		return out
	}

	real := allow("ryan")
	if len(real) != 1 || real[0]["id"] != base64.RawURLEncoding.EncodeToString(adminKey.credID) || real[0]["transports"] != nil {
		t.Fatalf("real allowCredentials = %v, want the admin key without transports", real)
	}
	ghost := allow("ghost")
	if len(ghost) < 1 || len(ghost) > 2 {
		t.Fatalf("decoy allowCredentials = %v, want 1-2 entries", ghost)
	}
	for _, c := range ghost {
		id, _ := c["id"].(string)
		if raw, err := base64.RawURLEncoding.DecodeString(id); err != nil || len(raw) != 64 || c["transports"] != nil {
			t.Fatalf("decoy credential %v, want a 64-byte ID without transports", c)
		}
	}
	again := allow("GHOST")
	if len(again) != len(ghost) || again[0]["id"] != ghost[0]["id"] {
		t.Fatalf("decoys not stable: %v vs %v", ghost, again)
	}
}

func TestUnownedPodsAreAdminOnly(t *testing.T) {
	srv, st, _ := newMultiTenantFidoServer(t)
	_, adminCookies := bootstrapAdmin(t, srv, st, "ryan", newFidoKey(t))
	_, userCookies := registerWithToken(t, srv, mintToken(t, st, "invite", "", "user"), "bob", "Key", newFidoKey(t))
	pod, err := st.CreatePod(context.Background(), model.Pod{Slug: "legacy", DisplayName: "legacy"})
	if err != nil {
		t.Fatal(err)
	}
	if pod.OwnerUserID != "" {
		t.Fatalf("fixture pod has owner %q", pod.OwnerUserID)
	}

	listed := func(cookies []*http.Cookie) bool {
		t.Helper()
		rr := doFidoJSON(t, srv, http.MethodGet, "/api/pods", nil, nil, cookies)
		if rr.Code != http.StatusOK {
			t.Fatalf("list pods code=%d body=%s", rr.Code, rr.Body.String())
		}
		var pods []struct {
			ID string `json:"id"`
		}
		decodeJSONBody(t, rr, &pods)
		for _, p := range pods {
			if p.ID == pod.ID {
				return true
			}
		}
		return false
	}
	if listed(userCookies) {
		t.Fatal("non-admin sees an unowned Pod in the list")
	}
	if rr := doFidoJSON(t, srv, http.MethodGet, "/api/pods/"+pod.ID, nil, nil, userCookies); rr.Code != http.StatusNotFound {
		t.Fatalf("non-admin GET unowned Pod code=%d, want 404", rr.Code)
	}
	if !listed(adminCookies) {
		t.Fatal("admin does not see the unowned Pod")
	}
	if rr := doFidoJSON(t, srv, http.MethodGet, "/api/pods/"+pod.ID, nil, nil, adminCookies); rr.Code != http.StatusOK {
		t.Fatalf("admin GET unowned Pod code=%d, want 200", rr.Code)
	}
}

func TestUsernameIsReadOnlyExceptForAdmins(t *testing.T) {
	srv, st, _ := newMultiTenantFidoServer(t)
	adminID, adminCookies := bootstrapAdmin(t, srv, st, "ryan", newFidoKey(t))
	bobID, bobCookies := registerWithToken(t, srv, mintToken(t, st, "invite", "", "user"), "bob", "Key", newFidoKey(t))
	origin := map[string]string{"Origin": fidoOrigin}

	// First admin: opaque immutable ID, like every other account.
	if adminID == "ryan" || len(adminID) < 32 {
		t.Fatalf("first admin ID = %q, want an opaque random ID", adminID)
	}

	// A user cannot rename themselves, but can still edit display name and email
	// (sending the current username is fine).
	if rr := doFidoJSON(t, srv, http.MethodPut, "/api/account/profile", map[string]any{"username": "robert"}, origin, bobCookies); rr.Code != http.StatusForbidden {
		t.Fatalf("self rename code=%d, want 403", rr.Code)
	}
	rr := doFidoJSON(t, srv, http.MethodPut, "/api/account/profile", map[string]any{"username": "bob", "display_name": "Bob B", "email": "bob@example.com"}, origin, bobCookies)
	if rr.Code != http.StatusOK {
		t.Fatalf("profile update code=%d body=%s", rr.Code, rr.Body.String())
	}

	rename := func(name string) int {
		t.Helper()
		return doFidoJSON(t, srv, http.MethodPut, "/api/admin/users/"+bobID, map[string]any{"username": name}, origin, adminCookies).Code
	}
	for name, want := range map[string]int{
		"bad name/x": http.StatusBadRequest, // account name rules
		"admin":      http.StatusBadRequest, // reserved
		"Support":    http.StatusBadRequest, // reserved, any case
		"ryan":       http.StatusConflict,   // another account's username
		adminID:      http.StatusConflict,   // another account's user ID
	} {
		if code := rename(name); code != want {
			t.Errorf("admin rename to %q code=%d, want %d", name, code, want)
		}
	}
	if code := rename("Robert"); code != http.StatusOK {
		t.Fatalf("admin rename code=%d, want 200", code)
	}
	u, err := st.GetUser(context.Background(), bobID)
	if err != nil || u.Username != "robert" || u.DisplayName != "Bob B" || u.Email != "bob@example.com" {
		t.Fatalf("after rename: %+v %v (want username robert, profile kept)", u, err)
	}

	// Invites apply the same rules, both when minted and when accepted.
	if rr := doFidoJSON(t, srv, http.MethodPost, "/api/admin/invites", map[string]any{"username": "root"}, origin, adminCookies); rr.Code != http.StatusBadRequest {
		t.Fatalf("invite with reserved suggested name code=%d, want 400", rr.Code)
	}
	if code, _ := registrationBegin(t, srv, mintToken(t, st, "invite", "", "user"), "admin"); code != http.StatusBadRequest {
		t.Fatalf("accept invite as reserved name code=%d, want 400", code)
	}
	if code, _ := registrationBegin(t, srv, mintToken(t, st, "invite", "", "user"), adminID); code != http.StatusConflict {
		t.Fatalf("accept invite as another user's ID code=%d, want 409", code)
	}
}

func TestFirstAdminEnrollmentRevokesOtherBootstrapTokens(t *testing.T) {
	srv, st, _ := newMultiTenantFidoServer(t)
	// The server logs a bootstrap token on start, and `just bootstrap` mints another.
	logged := mintToken(t, st, "bootstrap", "owner", "")
	used := mintToken(t, st, "bootstrap", "owner", "")

	code, b := registrationBegin(t, srv, used, "ryan")
	if code != http.StatusOK {
		t.Fatalf("bootstrap begin code=%d", code)
	}
	code, _, cookies := registrationFinish(t, srv, used, b, newFidoKey(t))
	if code != http.StatusOK {
		t.Fatalf("bootstrap finish code=%d", code)
	}
	if _, err := st.GetBootstrapTokenByHash(context.Background(), auth.HashToken(logged)); err == nil {
		t.Fatal("leftover bootstrap token was not deleted after the first admin enrolled")
	}

	// A bootstrap token minted any other way is still never listed as an invite.
	mintToken(t, st, "bootstrap", "owner", "")
	mintToken(t, st, "invite", "bob", "user")
	rr := doFidoJSON(t, srv, http.MethodGet, "/api/admin/invites", nil, nil, cookies)
	if rr.Code != http.StatusOK {
		t.Fatalf("list invites code=%d body=%s", rr.Code, rr.Body.String())
	}
	var res struct {
		Invites []model.AuthBootstrapToken `json:"invites"`
	}
	decodeJSONBody(t, rr, &res)
	if len(res.Invites) != 1 || res.Invites[0].Purpose != "invite" {
		t.Fatalf("invites = %+v, want only the real invite", res.Invites)
	}
}
