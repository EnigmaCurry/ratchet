package server_test

import (
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"testing"
	"time"

	"github.com/EnigmaCurry/ratchet/internal/auth"
	"github.com/EnigmaCurry/ratchet/internal/config"
	"github.com/EnigmaCurry/ratchet/internal/model"
	"github.com/EnigmaCurry/ratchet/internal/server"
	"github.com/EnigmaCurry/ratchet/internal/store"
	"github.com/EnigmaCurry/ratchet/internal/ui"
	"github.com/EnigmaCurry/ratchet/internal/vault"
)

// buildAssertionFlags is buildAssertion with explicit authenticator flags (so
// tests can clear UV).
func (k *fidoKey) buildAssertionFlags(t *testing.T, challengeB64 string, signCount uint32, flags byte) (clientDataJSONB64, authenticatorDataB64, signatureB64 string) {
	t.Helper()
	clientGet, _ := json.Marshal(map[string]string{
		"type":      "webauthn.get",
		"challenge": challengeB64,
		"origin":    fidoOrigin,
	})
	rpHash := sha256.Sum256([]byte(fidoRPID))
	var authData bytes.Buffer
	authData.Write(rpHash[:])
	authData.WriteByte(flags)
	_ = binary.Write(&authData, binary.BigEndian, signCount)
	clientHash := sha256.Sum256(clientGet)
	signed := append(append([]byte(nil), authData.Bytes()...), clientHash[:]...)
	digest := sha256.Sum256(signed)
	sig, err := ecdsa.SignASN1(rand.Reader, k.priv, digest[:])
	if err != nil {
		t.Fatalf("ecdsa.SignASN1: %v", err)
	}
	return base64.RawURLEncoding.EncodeToString(clientGet),
		base64.RawURLEncoding.EncodeToString(authData.Bytes()),
		base64.RawURLEncoding.EncodeToString(sig)
}

func (k *fidoKey) credIDB64() string { return base64.RawURLEncoding.EncodeToString(k.credID) }

// assertionPayload returns a /api/security credential assertion JSON object.
func (k *fidoKey) assertionPayload(t *testing.T, challengeB64 string, signCount uint32, flags byte) map[string]any {
	t.Helper()
	cd, ad, sig := k.buildAssertionFlags(t, challengeB64, signCount, flags)
	return map[string]any{
		"id":                 k.credIDB64(),
		"raw_id":             k.credIDB64(),
		"type":               "public-key",
		"client_data_json":   cd,
		"authenticator_data": ad,
		"signature":          sig,
	}
}

// registrationPayload returns a /api/security credential registration JSON object.
func (k *fidoKey) registrationPayload(t *testing.T, challengeB64 string) map[string]any {
	t.Helper()
	cd, att := k.buildRegistration(t, challengeB64)
	return map[string]any{
		"id":                 k.credIDB64(),
		"raw_id":             k.credIDB64(),
		"type":               "public-key",
		"client_data_json":   cd,
		"attestation_object": att,
		"transports":         []string{"usb"},
	}
}

type secBeginResp struct {
	ChallengeID string         `json:"challenge_id"`
	PRFSalt     string         `json:"prf_salt"`
	PublicKey   map[string]any `json:"public_key"`
}

func (b secBeginResp) challenge() string { c, _ := b.PublicKey["challenge"].(string); return c }

func authenticatorSelection(t *testing.T, pk map[string]any) map[string]any {
	t.Helper()
	sel, _ := pk["authenticatorSelection"].(map[string]any)
	if sel == nil {
		t.Fatalf("no authenticatorSelection in %v", pk)
	}
	return sel
}

type fidoClient struct {
	t      *testing.T
	srv    http.Handler
	cookie *http.Cookie
}

func (c fidoClient) post(path string, body any) (int, []byte) {
	c.t.Helper()
	rr := doFidoJSON(c.t, c.srv, http.MethodPost, path, body, map[string]string{"Origin": fidoOrigin}, []*http.Cookie{c.cookie})
	return rr.Code, rr.Body.Bytes()
}

func (c fidoClient) postRaw(path string, raw []byte) (int, []byte) {
	c.t.Helper()
	req, _ := http.NewRequest(http.MethodPost, path, bytes.NewReader(raw))
	req.Header.Set("Origin", fidoOrigin)
	req.AddCookie(c.cookie)
	rr := httptest.NewRecorder()
	c.srv.ServeHTTP(rr, req)
	return rr.Code, rr.Body.Bytes()
}

func (c fidoClient) me() model.MeResponse {
	c.t.Helper()
	rr := doFidoJSON(c.t, c.srv, http.MethodGet, "/api/me", nil, nil, []*http.Cookie{c.cookie})
	if rr.Code != http.StatusOK {
		c.t.Fatalf("/api/me code=%d body=%s", rr.Code, rr.Body.String())
	}
	var me model.MeResponse
	decodeJSONBody(c.t, rr, &me)
	return me
}

func mustDecode(t *testing.T, code, want int, body []byte, dst any, what string) {
	t.Helper()
	if code != want {
		t.Fatalf("%s code=%d want %d body=%s", what, code, want, body)
	}
	if dst != nil {
		if err := json.Unmarshal(body, dst); err != nil {
			t.Fatalf("%s decode %s: %v", what, body, err)
		}
	}
}

// loginOnlyStepUp runs authenticate/begin {"purpose":"step_up"} + step-up with
// a login-only key and returns the step-up token.
func loginOnlyStepUp(t *testing.T, c fidoClient, key *fidoKey, signCount uint32) string {
	t.Helper()
	var b secBeginResp
	code, body := c.post("/api/security/webauthn/authenticate/begin", map[string]any{"purpose": "step_up"})
	mustDecode(t, code, http.StatusOK, body, &b, "authenticate/begin step_up")
	code, body = c.post("/api/security/step-up", map[string]any{
		"method":       "webauthn",
		"challenge_id": b.ChallengeID,
		"credential":   key.assertionPayload(t, b.challenge(), signCount, 0x01|0x04),
	})
	var su model.StepUpVerifyResponse
	mustDecode(t, code, http.StatusOK, body, &su, "step-up (login-only)")
	if su.StepUpToken == "" {
		t.Fatal("empty step-up token")
	}
	return su.StepUpToken
}

func newFidoTestServer(t *testing.T) (*store.SQLiteStore, *server.Server) {
	t.Helper()
	st, err := store.Open(filepath.Join(t.TempDir(), "ratchet.db"))
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	t.Cleanup(func() { st.Close() })
	return st, newFidoServer(t, st, vault.New())
}

// A non-PRF passkey enrolled via a setup link (login-only, no Vault) can step up
// and authorize adding a PRF key, which then initializes the Vault.
func TestSecurityLoginOnlyPasskeyStepUpBreaksVaultDeadlock(t *testing.T) {
	st, srv := newFidoTestServer(t)
	passkey := newFidoKey(t) // non-PRF passkey (e.g. Windows Hello)
	_, cookie := bootstrapEnroll(t, st, srv, passkey, "")
	c := fidoClient{t: t, srv: srv, cookie: cookie}
	user := userIDOf(t, st, "ryan")

	if vcfg, _ := st.GetVaultConfig(context.Background(), user); vcfg != nil {
		t.Fatalf("vault unexpectedly initialized: %+v", vcfg)
	}
	if me := c.me(); me.VaultInitialized || me.HasUnlockFactors || me.WebAuthnCount != 1 {
		t.Fatalf("me before = %+v", me)
	}

	// No step-up: register/begin is refused (no more 409 deadlock, but 403).
	code, body := c.post("/api/security/webauthn/register/begin", map[string]any{"name": "YubiKey"})
	if code != http.StatusForbidden {
		t.Fatalf("register/begin without step-up code=%d body=%s, want 403", code, body)
	}

	// The default Vault-unlock assertion still refuses login-only keys, with an
	// empty body and with no body at all.
	if code, body := c.post("/api/security/webauthn/authenticate/begin", map[string]any{}); code != http.StatusBadRequest {
		t.Fatalf("authenticate/begin default code=%d body=%s, want 400", code, body)
	}
	if code, body := c.postRaw("/api/security/webauthn/authenticate/begin", nil); code != http.StatusBadRequest {
		t.Fatalf("authenticate/begin no body code=%d body=%s, want 400", code, body)
	}

	// step_up purpose: UV required, no PRF, allowCredentials = login passkeys.
	var b secBeginResp
	code, body = c.post("/api/security/webauthn/authenticate/begin", map[string]any{"purpose": "step_up"})
	mustDecode(t, code, http.StatusOK, body, &b, "authenticate/begin step_up")
	if b.PublicKey["userVerification"] != "required" || b.PublicKey["extensions"] != nil || b.PRFSalt != "" {
		t.Fatalf("step_up options = %v (prf_salt %q)", b.PublicKey, b.PRFSalt)
	}
	allow, _ := b.PublicKey["allowCredentials"].([]any)
	if len(allow) != 1 || allow[0].(map[string]any)["id"] != passkey.credIDB64() {
		t.Fatalf("allowCredentials = %v", allow)
	}

	// A UV=0 assertion fails step-up.
	code, body = c.post("/api/security/step-up", map[string]any{
		"method": "webauthn", "challenge_id": b.ChallengeID,
		"credential": passkey.assertionPayload(t, b.challenge(), 1, 0x01),
	})
	if code != http.StatusUnauthorized {
		t.Fatalf("step-up UV=0 code=%d body=%s, want 401", code, body)
	}

	tok := loginOnlyStepUp(t, c, passkey, 2)

	// register/begin authorized; fido mode enrollment requires UV.
	var rb secBeginResp
	code, body = c.post("/api/security/webauthn/register/begin", map[string]any{"name": "YubiKey", "step_up_token": tok})
	mustDecode(t, code, http.StatusOK, body, &rb, "register/begin with step-up")
	if uv := authenticatorSelection(t, rb.PublicKey)["userVerification"]; uv != "required" {
		t.Fatalf("register/begin userVerification = %v, want required", uv)
	}

	yubi := newFidoKey(t)
	prf := base64.RawURLEncoding.EncodeToString([]byte("0123456789abcdef0123456789abcdef"))

	// register/finish without the step-up token is rejected before any Vault or
	// credential is created.
	code, body = c.post("/api/security/webauthn/register/finish", map[string]any{
		"challenge_id": rb.ChallengeID, "name": "YubiKey", "prf_output": prf,
		"credential": yubi.registrationPayload(t, rb.challenge()),
	})
	if code != http.StatusForbidden {
		t.Fatalf("register/finish without step-up code=%d body=%s, want 403", code, body)
	}
	if vcfg, _ := st.GetVaultConfig(context.Background(), user); vcfg != nil {
		t.Fatal("vault initialized by an unauthorized register/finish")
	}
	if _, err := st.GetWebAuthnCredentialByCredID(context.Background(), yubi.credIDB64()); err == nil {
		t.Fatal("credential stored by an unauthorized register/finish")
	}

	// With the step-up token the PRF key initializes the Vault.
	code, body = c.post("/api/security/webauthn/register/begin", map[string]any{"name": "YubiKey", "step_up_token": tok})
	mustDecode(t, code, http.StatusOK, body, &rb, "register/begin #2")
	var fin model.WebAuthnFinishRegisterResponse
	code, body = c.post("/api/security/webauthn/register/finish", map[string]any{
		"challenge_id": rb.ChallengeID, "name": "YubiKey", "prf_output": prf, "step_up_token": tok,
		"credential": yubi.registrationPayload(t, rb.challenge()),
	})
	mustDecode(t, code, http.StatusCreated, body, &fin, "register/finish with step-up")
	if fin.RecoveryKey == "" || fin.Credential == nil || !fin.Credential.CanLogin {
		t.Fatalf("finish = %+v", fin)
	}
	assertVaultUnlockable(t, st, user, yubi, prf, fin.RecoveryKey)
	if me := c.me(); !me.VaultInitialized || !me.HasUnlockFactors || me.WebAuthnCount != 2 {
		t.Fatalf("me after = %+v", me)
	}
}

// register/activate (2-touch path) also cannot bypass the step-up check.
func TestSecurityRegisterActivateRequiresStepUpForLoginOnlyAccount(t *testing.T) {
	st, srv := newFidoTestServer(t)
	passkey := newFidoKey(t)
	_, cookie := bootstrapEnroll(t, st, srv, passkey, "")
	c := fidoClient{t: t, srv: srv, cookie: cookie}
	tok := loginOnlyStepUp(t, c, passkey, 1)

	var rb secBeginResp
	code, body := c.post("/api/security/webauthn/register/begin", map[string]any{"name": "Old YubiKey", "step_up_token": tok})
	mustDecode(t, code, http.StatusOK, body, &rb, "register/begin")
	yubi := newFidoKey(t)
	var fin model.WebAuthnFinishRegisterResponse
	code, body = c.post("/api/security/webauthn/register/finish", map[string]any{
		"challenge_id": rb.ChallengeID, "name": "Old YubiKey", "step_up_token": tok,
		"credential": yubi.registrationPayload(t, rb.challenge()),
	})
	mustDecode(t, code, http.StatusOK, body, &fin, "register/finish (2-touch)")
	pk, _ := fin.PublicKey.(map[string]any)
	if !fin.ActivationRequired || pk["userVerification"] != "required" {
		t.Fatalf("finish = %+v", fin)
	}
	chal, _ := pk["challenge"].(string)
	prf := base64.RawURLEncoding.EncodeToString([]byte("fedcba9876543210fedcba9876543210"))
	code, body = c.post("/api/security/webauthn/register/activate", map[string]any{
		"pending_id": fin.PendingID, "challenge_id": fin.ChallengeID, "prf_output": prf,
		"credential": yubi.assertionPayload(t, chal, 1, 0x01|0x04),
	})
	if code != http.StatusForbidden {
		t.Fatalf("register/activate without step-up code=%d body=%s, want 403", code, body)
	}
	if vcfg, _ := st.GetVaultConfig(context.Background(), userIDOf(t, st, "ryan")); vcfg != nil {
		t.Fatal("vault initialized by an unauthorized register/activate")
	}
}

// fido mode: register/activate rejects an assertion without user verification.
func TestSecurityRegisterActivateRejectsUVZeroInFidoMode(t *testing.T) {
	st, srv := newFidoTestServer(t)
	passkey := newFidoKey(t)
	_, cookie := bootstrapEnroll(t, st, srv, passkey, "")
	c := fidoClient{t: t, srv: srv, cookie: cookie}
	tok := loginOnlyStepUp(t, c, passkey, 1)

	yubi := newFidoKey(t)
	prf := base64.RawURLEncoding.EncodeToString([]byte("abababababababababababababababab"))
	stage := func() (model.WebAuthnFinishRegisterResponse, string) {
		var rb secBeginResp
		code, body := c.post("/api/security/webauthn/register/begin", map[string]any{"step_up_token": tok})
		mustDecode(t, code, http.StatusOK, body, &rb, "register/begin")
		var fin model.WebAuthnFinishRegisterResponse
		code, body = c.post("/api/security/webauthn/register/finish", map[string]any{
			"challenge_id": rb.ChallengeID, "step_up_token": tok,
			"credential": yubi.registrationPayload(t, rb.challenge()),
		})
		mustDecode(t, code, http.StatusOK, body, &fin, "register/finish")
		pk, _ := fin.PublicKey.(map[string]any)
		chal, _ := pk["challenge"].(string)
		return fin, chal
	}

	fin, chal := stage()
	code, body := c.post("/api/security/webauthn/register/activate", map[string]any{
		"pending_id": fin.PendingID, "challenge_id": fin.ChallengeID, "prf_output": prf, "step_up_token": tok,
		"credential": yubi.assertionPayload(t, chal, 1, 0x01), // UP only
	})
	if code != http.StatusBadRequest {
		t.Fatalf("register/activate UV=0 code=%d body=%s, want 400", code, body)
	}

	fin, chal = stage()
	var done model.WebAuthnFinishRegisterResponse
	code, body = c.post("/api/security/webauthn/register/activate", map[string]any{
		"pending_id": fin.PendingID, "challenge_id": fin.ChallengeID, "prf_output": prf, "step_up_token": tok,
		"credential": yubi.assertionPayload(t, chal, 2, 0x01|0x04),
	})
	mustDecode(t, code, http.StatusCreated, body, &done, "register/activate UV=1")
	if done.RecoveryKey == "" {
		t.Fatal("activate did not initialize the Vault")
	}
}

// Once a Vault exists, a step-up grant from a login-only passkey carries no
// Vault key and cannot enroll another key.
func TestSecurityLoginOnlyStepUpCannotEnrollIntoExistingVault(t *testing.T) {
	st, srv := newFidoTestServer(t)
	vaultKey, loginOnly := newFidoKey(t), newFidoKey(t)
	prf := base64.RawURLEncoding.EncodeToString([]byte("11111111111111111111111111111111"))
	fin, cookie := bootstrapEnroll(t, st, srv, vaultKey, prf)
	rk, _ := fin["recovery_key"].(string)
	if rk == "" {
		t.Fatalf("bootstrap = %v", fin)
	}
	// A login-only recovery passkey on the same account.
	enrollWithToken(t, st, srv, loginOnly, "", "enroll", "ryan")
	c := fidoClient{t: t, srv: srv, cookie: cookie}

	// step_up purpose with a Vault keeps the PRF Vault-key assertion (only
	// Vault-wrapped keys), so the login-only key is not offered.
	var b secBeginResp
	code, body := c.post("/api/security/webauthn/authenticate/begin", map[string]any{"purpose": "step_up"})
	mustDecode(t, code, http.StatusOK, body, &b, "authenticate/begin step_up with vault")
	allow, _ := b.PublicKey["allowCredentials"].([]any)
	if len(allow) != 1 || allow[0].(map[string]any)["id"] != vaultKey.credIDB64() || b.PublicKey["extensions"] == nil {
		t.Fatalf("step_up with vault options = %v", b.PublicKey)
	}

	// Obtain a login-only step-up grant directly (any "authenticate" challenge
	// accepts a login-only key in /api/security/step-up).
	code, body = c.post("/api/security/step-up", map[string]any{
		"method": "webauthn", "challenge_id": b.ChallengeID,
		"credential": loginOnly.assertionPayload(t, b.challenge(), 1, 0x01|0x04),
	})
	var su model.StepUpVerifyResponse
	mustDecode(t, code, http.StatusOK, body, &su, "login-only step-up")

	code, body = c.post("/api/security/webauthn/register/begin", map[string]any{"step_up_token": su.StepUpToken})
	if code != http.StatusForbidden {
		t.Fatalf("register/begin with login-only grant code=%d body=%s, want 403", code, body)
	}

	// A Vault-key grant (recovery key) passes begin; finish with the login-only
	// grant is still refused by finalizeKeyEnrollment.
	code, body = c.post("/api/security/step-up", map[string]any{"method": "recovery", "recovery_key": rk})
	var vsu model.StepUpVerifyResponse
	mustDecode(t, code, http.StatusOK, body, &vsu, "recovery step-up")
	var rb secBeginResp
	code, body = c.post("/api/security/webauthn/register/begin", map[string]any{"step_up_token": vsu.StepUpToken})
	mustDecode(t, code, http.StatusOK, body, &rb, "register/begin with vault grant")
	backup := newFidoKey(t)
	code, body = c.post("/api/security/webauthn/register/finish", map[string]any{
		"challenge_id": rb.ChallengeID, "step_up_token": su.StepUpToken,
		"prf_output": base64.RawURLEncoding.EncodeToString([]byte("22222222222222222222222222222222")),
		"credential": backup.registrationPayload(t, rb.challenge()),
	})
	if code != http.StatusForbidden {
		t.Fatalf("register/finish with login-only grant code=%d body=%s, want 403", code, body)
	}
	if _, err := st.GetWebAuthnCredentialByCredID(context.Background(), backup.credIDB64()); err == nil {
		t.Fatal("backup key stored with a login-only grant")
	}
}

// /api/me has_unlock_factors counts only Vault-wrapped keys.
func TestMeHasUnlockFactorsIgnoresLoginOnlyKeys(t *testing.T) {
	st, srv := newFidoTestServer(t)
	ctx := context.Background()
	raw, hash, _ := auth.GenerateToken()
	now := time.Now().UTC()
	if _, err := st.CreateAuthSession(ctx, model.AuthSession{
		TokenHash: hash, User: "owner", CreatedAt: now, ExpiresAt: now.Add(time.Hour), LastSeenAt: now,
	}); err != nil {
		t.Fatal(err)
	}
	c := fidoClient{t: t, srv: srv, cookie: &http.Cookie{Name: "__Host-ratchet_session", Value: raw, Path: "/"}}

	if _, err := st.CreateWebAuthnCredential(ctx, model.WebAuthnCredential{
		User: "owner", Name: "Login Key", CredentialIDB64: "cred-me-login",
		PublicKeyAlg: -7, PublicKeyB64: "pkix", CanLogin: true,
	}); err != nil {
		t.Fatal(err)
	}
	if me := c.me(); me.VaultInitialized || me.HasUnlockFactors || me.WebAuthnCount != 1 || me.VaultKeyCount != 0 {
		t.Fatalf("no vault, login-only: %+v", me)
	}

	// An encrypted Pod keeps the Vault alive even though no key can unlock it
	// by touch (only the Offline Recovery Key can).
	if _, err := st.CreatePod(ctx, model.Pod{
		OwnerUserID: "owner", CreatedBy: "owner", Slug: "secret", DisplayName: "Secret",
		Encrypted: true, AutoLockSeconds: 3600,
	}); err != nil {
		t.Fatalf("CreatePod: %v", err)
	}
	if err := st.SaveVaultConfig(ctx, model.VaultConfig{
		User: "owner", PublicKeyB64: "pub", PRFSaltB64: "salt", RecoverySaltB64: "rs", RecoveryWrappedKey: "rw",
	}); err != nil {
		t.Fatal(err)
	}
	if me := c.me(); !me.VaultInitialized || me.HasUnlockFactors || me.WebAuthnCount != 1 {
		t.Fatalf("vault + login-only: %+v", me)
	}

	if _, err := st.CreateWebAuthnCredential(ctx, model.WebAuthnCredential{
		User: "owner", Name: "Vault Key", CredentialIDB64: "cred-me-vault",
		PublicKeyAlg: -7, PublicKeyB64: "pkix2", WrappedKey: "wrapped-slot", CanLogin: true,
	}); err != nil {
		t.Fatal(err)
	}
	if me := c.me(); !me.VaultInitialized || !me.HasUnlockFactors || me.WebAuthnCount != 2 || me.VaultKeyCount != 1 {
		t.Fatalf("vault + wrapped key: %+v", me)
	}
}

// proxy mode keeps "preferred" UV for Security enrollment unless require_pin.
func TestSecurityRegisterBeginUVPolicyProxyMode(t *testing.T) {
	st, err := store.Open(filepath.Join(t.TempDir(), "ratchet.db"))
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	defer st.Close()
	cfg := config.Config{
		AuthMode: "proxy", AuthUserHeader: "X-Forwarded-User",
		WebAuthnRPID: fidoRPID, WebAuthnOrigin: fidoOrigin, MaxBotHops: 12,
	}
	srv := server.New(server.Deps{
		Cfg: cfg, Store: st, Vault: vault.New(),
		AuthMiddleware:  auth.Middleware(cfg.AuthUserHeader, ""),
		UserFromContext: auth.UserFromContext,
		UIHandler:       ui.Handler(),
	})
	hdr := map[string]string{"X-Forwarded-User": "alice", "Origin": fidoOrigin}
	for _, tc := range []struct {
		body map[string]any
		want string
	}{
		{map[string]any{"name": "Key"}, "preferred"},
		{map[string]any{"name": "Key", "require_pin": true}, "required"},
	} {
		rr := doFidoJSON(t, srv, http.MethodPost, "/api/security/webauthn/register/begin", tc.body, hdr, nil)
		var b secBeginResp
		mustDecode(t, rr.Code, http.StatusOK, rr.Body.Bytes(), &b, "proxy register/begin")
		if uv := authenticatorSelection(t, b.PublicKey)["userVerification"]; uv != tc.want {
			t.Fatalf("proxy register/begin %v userVerification = %v, want %s", tc.body, uv, tc.want)
		}
	}
}
