package server_test

import (
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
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

// --- minimal CBOR encoding helpers (mirrors vault test helpers) -------------

func cborUint(major byte, n uint64) []byte {
	switch {
	case n < 24:
		return []byte{(major << 5) | byte(n)}
	case n <= 0xff:
		return []byte{(major << 5) | 24, byte(n)}
	case n <= 0xffff:
		return []byte{(major << 5) | 25, byte(n >> 8), byte(n)}
	default:
		b := make([]byte, 5)
		b[0] = (major << 5) | 26
		binary.BigEndian.PutUint32(b[1:], uint32(n))
		return b
	}
}
func cborNeg(n int) []byte     { return cborUint(1, uint64(-1-n)) }
func cborBstr(b []byte) []byte { return append(cborUint(2, uint64(len(b))), b...) }
func cborTstr(s string) []byte { return append(cborUint(3, uint64(len(s))), s...) }

const (
	fidoOrigin = "https://ratchet.example.com"
	fidoRPID   = "ratchet.example.com"
)

func newFidoServer(t *testing.T, st model.Store, vt *vault.Vault) *server.Server {
	t.Helper()
	cfg := config.Config{
		AuthMode:    "fido",
		PublicURL:   fidoOrigin,
		OwnerUser:   "owner",
		SessionTTLS: 300,
		ListenAddr:  "127.0.0.1:8080",
	}
	return server.New(server.Deps{
		Cfg:   cfg,
		Store: st,
		Vault: vt,
		AuthMiddleware: auth.SessionMiddleware(auth.SessionMiddlewareOptions{
			LookupSession: st.GetAuthSessionByTokenHash,
			TouchSession:  st.TouchAuthSession,
			SecureCookies: cfg.SecureCookies(),
		}),
		UserFromContext: auth.UserFromContext,
		UIHandler:       ui.Handler(),
	})
}

type fidoKey struct {
	priv   *ecdsa.PrivateKey
	credID []byte
}

func newFidoKey(t *testing.T) *fidoKey {
	t.Helper()
	priv, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatalf("ecdsa.GenerateKey: %v", err)
	}
	return &fidoKey{priv: priv, credID: []byte("cred-" + randomTestSuffix())}
}

func randomTestSuffix() string {
	b := make([]byte, 6)
	_, _ = rand.Read(b)
	return base64.RawURLEncoding.EncodeToString(b)
}

// buildRegistration builds a valid WebAuthn registration ceremony for a P-256 key.
func (k *fidoKey) buildRegistration(t *testing.T, challengeB64 string) (clientDataJSONB64, attestationObjectB64 string) {
	t.Helper()
	return k.buildRegistrationFlags(t, challengeB64, 0x01|0x04|0x40) // UP | UV | AT
}

// buildRegistrationFlags is buildRegistration with explicit authenticator data
// flags (AT must be set), so tests can clear UV.
func (k *fidoKey) buildRegistrationFlags(t *testing.T, challengeB64 string, flags byte) (clientDataJSONB64, attestationObjectB64 string) {
	t.Helper()
	xBytes := make([]byte, 32)
	yBytes := make([]byte, 32)
	k.priv.PublicKey.X.FillBytes(xBytes)
	k.priv.PublicKey.Y.FillBytes(yBytes)

	var cose bytes.Buffer
	cose.Write(cborUint(5, 5))
	cose.Write(cborUint(0, 1))
	cose.Write(cborUint(0, 2))
	cose.Write(cborUint(0, 3))
	cose.Write(cborNeg(-7))
	cose.Write(cborNeg(-1))
	cose.Write(cborUint(0, 1))
	cose.Write(cborNeg(-2))
	cose.Write(cborBstr(xBytes))
	cose.Write(cborNeg(-3))
	cose.Write(cborBstr(yBytes))

	rpHash := sha256.Sum256([]byte(fidoRPID))
	var authData bytes.Buffer
	authData.Write(rpHash[:])
	authData.WriteByte(flags)
	_ = binary.Write(&authData, binary.BigEndian, uint32(0))
	authData.Write(make([]byte, 16))
	_ = binary.Write(&authData, binary.BigEndian, uint16(len(k.credID)))
	authData.Write(k.credID)
	authData.Write(cose.Bytes())

	var attObj bytes.Buffer
	attObj.Write(cborUint(5, 2))
	attObj.Write(cborTstr("fmt"))
	attObj.Write(cborTstr("none"))
	attObj.Write(cborTstr("authData"))
	attObj.Write(cborBstr(authData.Bytes()))

	clientCreate, _ := json.Marshal(map[string]string{
		"type":      "webauthn.create",
		"challenge": challengeB64,
		"origin":    fidoOrigin,
	})
	return base64.RawURLEncoding.EncodeToString(clientCreate), base64.RawURLEncoding.EncodeToString(attObj.Bytes())
}

// buildAssertion builds a valid WebAuthn assertion for the key with UV set.
func (k *fidoKey) buildAssertion(t *testing.T, challengeB64 string, signCount uint32) (clientDataJSONB64, authenticatorDataB64, signatureB64 string) {
	t.Helper()
	clientGet, _ := json.Marshal(map[string]string{
		"type":      "webauthn.get",
		"challenge": challengeB64,
		"origin":    fidoOrigin,
	})
	rpHash := sha256.Sum256([]byte(fidoRPID))
	var authData bytes.Buffer
	authData.Write(rpHash[:])
	authData.WriteByte(0x01 | 0x04) // UP | UV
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

func doFidoJSON(t *testing.T, srv http.Handler, method, path string, body any, headers map[string]string, cookies []*http.Cookie) *httptest.ResponseRecorder {
	t.Helper()
	var rd *bytes.Reader
	if body != nil {
		b, err := json.Marshal(body)
		if err != nil {
			t.Fatalf("marshal body: %v", err)
		}
		rd = bytes.NewReader(b)
	} else {
		rd = bytes.NewReader(nil)
	}
	req := httptest.NewRequest(method, path, rd)
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	for _, c := range cookies {
		req.AddCookie(c)
	}
	rr := httptest.NewRecorder()
	srv.ServeHTTP(rr, req)
	return rr
}

func decodeJSONBody(t *testing.T, rr *httptest.ResponseRecorder, dst any) {
	t.Helper()
	if err := json.Unmarshal(rr.Body.Bytes(), dst); err != nil {
		t.Fatalf("decode body %q: %v", rr.Body.String(), err)
	}
}

func sessionCookie(t *testing.T, rr *httptest.ResponseRecorder) *http.Cookie {
	t.Helper()
	for _, c := range rr.Result().Cookies() {
		if c.Name == "__Host-ratchet_session" || c.Name == "ratchet_session" {
			return c
		}
	}
	t.Fatalf("no session cookie in response (cookies=%v)", rr.Result().Cookies())
	return nil
}

func TestFIDOBootstrapLoginSessionAndLogout(t *testing.T) {
	st, err := store.Open(filepath.Join(t.TempDir(), "ratchet.db"))
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	defer st.Close()
	vt := vault.New()
	srv := newFidoServer(t, st, vt)
	ctx := context.Background()

	// Mint a bootstrap token.
	rawTok, tokHash, err := auth.GenerateToken()
	if err != nil {
		t.Fatal(err)
	}
	if _, err := st.CreateBootstrapToken(ctx, model.AuthBootstrapToken{
		TokenHash: tokHash, User: "owner", Purpose: "bootstrap",
		CreatedAt: time.Now().UTC(), ExpiresAt: time.Now().UTC().Add(15 * time.Minute),
	}); err != nil {
		t.Fatalf("CreateBootstrapToken: %v", err)
	}

	key := newFidoKey(t)

	// 1. bootstrap begin.
	rr := doFidoJSON(t, srv, http.MethodPost, "/api/auth/bootstrap/begin", map[string]any{"token": rawTok}, nil, nil)
	if rr.Code != http.StatusOK {
		t.Fatalf("bootstrap/begin code=%d body=%s", rr.Code, rr.Body.String())
	}
	var begin struct {
		ChallengeID string         `json:"challenge_id"`
		User        string         `json:"user"`
		PublicKey   map[string]any `json:"public_key"`
	}
	decodeJSONBody(t, rr, &begin)
	if begin.User != "owner" {
		t.Fatalf("bootstrap user = %q", begin.User)
	}
	chal, _ := begin.PublicKey["challenge"].(string)
	if chal == "" {
		t.Fatalf("missing challenge in public_key: %v", begin.PublicKey)
	}

	// 2. bootstrap finish.
	cdJSON, attObj := key.buildRegistration(t, chal)
	rr = doFidoJSON(t, srv, http.MethodPost, "/api/auth/bootstrap/finish", map[string]any{
		"token":              rawTok,
		"challenge_id":       begin.ChallengeID,
		"key_name":           "YubiKey",
		"credential_id":      base64.RawURLEncoding.EncodeToString(key.credID),
		"client_data_json":   cdJSON,
		"attestation_object": attObj,
		"transports":         []string{"usb"},
	}, nil, nil)
	if rr.Code != http.StatusOK {
		t.Fatalf("bootstrap/finish code=%d body=%s", rr.Code, rr.Body.String())
	}
	cookie := sessionCookie(t, rr)

	// 3. Authenticated API works with the session cookie.
	rr = doFidoJSON(t, srv, http.MethodGet, "/api/me", nil, nil, []*http.Cookie{cookie})
	if rr.Code != http.StatusOK {
		t.Fatalf("/api/me code=%d body=%s", rr.Code, rr.Body.String())
	}
	var me model.MeResponse
	decodeJSONBody(t, rr, &me)
	// The account is named "owner" but its user ID is opaque.
	if me.Username != "owner" || me.User == "owner" || me.User == "" || me.AuthMode != "fido" {
		t.Fatalf("me = %+v", me)
	}

	// 4. Security status shows can_login=true, vault_enabled=false.
	rr = doFidoJSON(t, srv, http.MethodGet, "/api/security/status", nil, nil, []*http.Cookie{cookie})
	if rr.Code != http.StatusOK {
		t.Fatalf("security/status code=%d body=%s", rr.Code, rr.Body.String())
	}
	var sec model.SecurityStatusResponse
	decodeJSONBody(t, rr, &sec)
	if sec.AuthMode != "fido" || len(sec.WebAuthn) != 1 || !sec.WebAuthn[0].CanLogin || sec.WebAuthn[0].VaultEnabled {
		t.Fatalf("security status = %+v", sec)
	}

	// 5. Login flow (fresh ceremony after logout later): begin.
	rr = doFidoJSON(t, srv, http.MethodPost, "/api/auth/login/begin", nil, nil, nil)
	if rr.Code != http.StatusOK {
		t.Fatalf("login/begin code=%d body=%s", rr.Code, rr.Body.String())
	}
	var loginBegin struct {
		ChallengeID string         `json:"challenge_id"`
		PublicKey   map[string]any `json:"public_key"`
	}
	decodeJSONBody(t, rr, &loginBegin)
	loginChal, _ := loginBegin.PublicKey["challenge"].(string)

	cdGet, authData, sig := key.buildAssertion(t, loginChal, 1)
	rr = doFidoJSON(t, srv, http.MethodPost, "/api/auth/login/finish", map[string]any{
		"challenge_id":       loginBegin.ChallengeID,
		"credential_id":      base64.RawURLEncoding.EncodeToString(key.credID),
		"client_data_json":   cdGet,
		"authenticator_data": authData,
		"signature":          sig,
	}, nil, nil)
	if rr.Code != http.StatusOK {
		t.Fatalf("login/finish code=%d body=%s", rr.Code, rr.Body.String())
	}
	loginCookie := sessionCookie(t, rr)

	// 6. Logout revokes the session.
	rr = doFidoJSON(t, srv, http.MethodPost, "/api/auth/logout", nil, map[string]string{"Origin": fidoOrigin}, []*http.Cookie{loginCookie})
	if rr.Code != http.StatusOK {
		t.Fatalf("logout code=%d body=%s", rr.Code, rr.Body.String())
	}

	// 7. Reusing the revoked cookie is rejected.
	rr = doFidoJSON(t, srv, http.MethodGet, "/api/me", nil, nil, []*http.Cookie{loginCookie})
	if rr.Code != http.StatusUnauthorized {
		t.Fatalf("reused revoked cookie code=%d, want 401", rr.Code)
	}
}

func TestFIDOCSRFOriginGuard(t *testing.T) {
	st, err := store.Open(filepath.Join(t.TempDir(), "ratchet.db"))
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	defer st.Close()
	vt := vault.New()
	srv := newFidoServer(t, st, vt)
	ctx := context.Background()

	// Mint a valid session directly.
	raw, hash, err := auth.GenerateToken()
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC()
	if _, err := st.CreateAuthSession(ctx, model.AuthSession{
		TokenHash: hash, User: "owner", CreatedAt: now, ExpiresAt: now.Add(time.Hour), LastSeenAt: now,
	}); err != nil {
		t.Fatal(err)
	}
	cookie := &http.Cookie{Name: "__Host-ratchet_session", Value: raw, Path: "/", HttpOnly: true}

	// Cross-origin POST rejected.
	rr := doFidoJSON(t, srv, http.MethodPost, "/api/pods", map[string]any{"slug": "x"}, map[string]string{
		"Origin": "https://evil.example.com",
	}, []*http.Cookie{cookie})
	if rr.Code != http.StatusForbidden {
		t.Fatalf("cross-origin POST code=%d body=%s", rr.Code, rr.Body.String())
	}

	// Missing Origin + Sec-Fetch-Site rejected.
	rr = doFidoJSON(t, srv, http.MethodPost, "/api/pods", map[string]any{"slug": "x"}, nil, []*http.Cookie{cookie})
	if rr.Code != http.StatusForbidden {
		t.Fatalf("missing origin+sec-fetch-site POST code=%d body=%s", rr.Code, rr.Body.String())
	}

	// Same-origin POST with Sec-Fetch-Site is allowed (reaches handler: pod created).
	rr = doFidoJSON(t, srv, http.MethodPost, "/api/pods", map[string]any{"slug": "ok-pod"}, map[string]string{
		"Origin":         fidoOrigin,
		"Sec-Fetch-Site": "same-origin",
	}, []*http.Cookie{cookie})
	if rr.Code != http.StatusCreated {
		t.Fatalf("same-origin POST code=%d body=%s", rr.Code, rr.Body.String())
	}
}

func TestFIDORefuseDeleteLastLoginKey(t *testing.T) {
	st, err := store.Open(filepath.Join(t.TempDir(), "ratchet.db"))
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	defer st.Close()
	vt := vault.New()
	srv := newFidoServer(t, st, vt)
	ctx := context.Background()

	cred, err := st.CreateWebAuthnCredential(ctx, model.WebAuthnCredential{
		User: "owner", Name: "Login Key", CredentialIDB64: "cred-login-last",
		PublicKeyAlg: -7, PublicKeyB64: "pkix", CanLogin: true,
	})
	if err != nil {
		t.Fatal(err)
	}

	// Session + step-up token.
	raw, hash, _ := auth.GenerateToken()
	now := time.Now().UTC()
	if _, err := st.CreateAuthSession(ctx, model.AuthSession{
		TokenHash: hash, User: "owner", CreatedAt: now, ExpiresAt: now.Add(time.Hour), LastSeenAt: now,
	}); err != nil {
		t.Fatal(err)
	}
	stepTok, _, err := vt.IssueStepUpToken("owner", nil)
	if err != nil {
		t.Fatal(err)
	}

	rr := doFidoJSON(t, srv, http.MethodDelete, "/api/security/webauthn/"+cred.ID, nil, map[string]string{
		"Origin": fidoOrigin, "X-Step-Up-Token": stepTok,
	}, []*http.Cookie{{Name: "__Host-ratchet_session", Value: raw, Path: "/", HttpOnly: true}})
	if rr.Code != http.StatusBadRequest {
		t.Fatalf("delete last login key code=%d body=%s", rr.Code, rr.Body.String())
	}
	if !strings.Contains(rr.Body.String(), "login passkey") {
		t.Fatalf("unexpected body: %s", rr.Body.String())
	}
}

func TestFIDOLoginOnlyKeyCoexistsWithVault(t *testing.T) {
	st, err := store.Open(filepath.Join(t.TempDir(), "ratchet.db"))
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	defer st.Close()
	vt := vault.New()
	srv := newFidoServer(t, st, vt)
	ctx := context.Background()

	// Login-only key + vault-wrapped key for the same owner.
	if _, err := st.CreateWebAuthnCredential(ctx, model.WebAuthnCredential{
		User: "owner", Name: "Login Key", CredentialIDB64: "cred-login-coexist",
		PublicKeyAlg: -7, PublicKeyB64: "pkix", CanLogin: true,
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := st.CreateWebAuthnCredential(ctx, model.WebAuthnCredential{
		User: "owner", Name: "Vault Key", CredentialIDB64: "cred-vault-coexist",
		PublicKeyAlg: -7, PublicKeyB64: "pkix2", WrappedKey: "wrapped-slot", CanLogin: false,
	}); err != nil {
		t.Fatal(err)
	}
	if err := st.SaveVaultConfig(ctx, model.VaultConfig{
		User: "owner", PublicKeyB64: "pub", PRFSaltB64: "salt", RecoverySaltB64: "rs", RecoveryWrappedKey: "rw",
	}); err != nil {
		t.Fatal(err)
	}

	raw, hash, _ := auth.GenerateToken()
	now := time.Now().UTC()
	if _, err := st.CreateAuthSession(ctx, model.AuthSession{
		TokenHash: hash, User: "owner", CreatedAt: now, ExpiresAt: now.Add(time.Hour), LastSeenAt: now,
	}); err != nil {
		t.Fatal(err)
	}
	cookie := []*http.Cookie{{Name: "__Host-ratchet_session", Value: raw, Path: "/", HttpOnly: true}}

	rr := doFidoJSON(t, srv, http.MethodGet, "/api/security/status", nil, nil, cookie)
	if rr.Code != http.StatusOK {
		t.Fatalf("security/status code=%d body=%s", rr.Code, rr.Body.String())
	}
	var sec model.SecurityStatusResponse
	decodeJSONBody(t, rr, &sec)
	if !sec.VaultInitialized || !sec.HasUnlockFactors {
		t.Fatalf("expected vault initialized with unlock factors, got %+v", sec)
	}
	if len(sec.WebAuthn) != 2 {
		t.Fatalf("expected 2 credentials, got %+v", sec.WebAuthn)
	}
	byID := map[string]model.WebAuthnCredential{}
	for _, c := range sec.WebAuthn {
		byID[c.CredentialIDB64] = c
	}
	if byID["cred-login-coexist"].VaultEnabled || !byID["cred-login-coexist"].CanLogin {
		t.Fatalf("login-only key flags wrong: %+v", byID["cred-login-coexist"])
	}
	if !byID["cred-vault-coexist"].VaultEnabled {
		t.Fatalf("vault key should be vault_enabled: %+v", byID["cred-vault-coexist"])
	}

	// Archive keyring must only include the vault-wrapped key.
	rr = doFidoJSON(t, srv, http.MethodGet, "/api/security/archive-keyring", nil, nil, cookie)
	if rr.Code != http.StatusOK {
		t.Fatalf("archive-keyring code=%d body=%s", rr.Code, rr.Body.String())
	}
	var akr model.ArchiveKeyringResponse
	decodeJSONBody(t, rr, &akr)
	if len(akr.Credentials) != 1 || akr.Credentials[0].CredentialIDB64 != "cred-vault-coexist" {
		t.Fatalf("archive keyring = %+v", akr.Credentials)
	}
}

func TestAuthStatusProxyModeAndSecurityHeaders(t *testing.T) {
	st, err := store.Open(filepath.Join(t.TempDir(), "ratchet.db"))
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	defer st.Close()
	// Explicit proxy mode: /api/auth/status reports auth_mode=proxy and security headers apply.
	cfg := config.Config{AuthMode: "proxy", AuthUserHeader: "X-Forwarded-User", MaxBotHops: 12}
	srv := server.New(server.Deps{
		Cfg:             cfg,
		Store:           st,
		AuthMiddleware:  auth.Middleware(cfg.AuthUserHeader, ""),
		UserFromContext: auth.UserFromContext,
		UIHandler:       ui.Handler(),
	})

	rr := doFidoJSON(t, srv, http.MethodGet, "/api/auth/status", nil, nil, nil)
	if rr.Code != http.StatusOK {
		t.Fatalf("status code=%d body=%s", rr.Code, rr.Body.String())
	}
	var status map[string]any
	decodeJSONBody(t, rr, &status)
	if status["auth_mode"] != "proxy" || status["initialized"] != true {
		t.Fatalf("status = %+v", status)
	}

	// Default (unset AuthMode) is secure-by-default "fido" (never trusts X-Forwarded-*).
	defaultSrv := server.New(server.Deps{
		Cfg:             config.Config{ListenAddr: "127.0.0.1:8080"},
		Store:           st,
		AuthMiddleware:  auth.SessionMiddleware(auth.SessionMiddlewareOptions{LookupSession: st.GetAuthSessionByTokenHash, TouchSession: st.TouchAuthSession}),
		UserFromContext: auth.UserFromContext,
		UIHandler:       ui.Handler(),
	})
	rrDef := doFidoJSON(t, defaultSrv, http.MethodGet, "/api/auth/status", nil, nil, nil)
	var defStatus map[string]any
	decodeJSONBody(t, rrDef, &defStatus)
	if defStatus["auth_mode"] != "fido" {
		t.Fatalf("default auth_mode = %+v, want fido", defStatus)
	}
	rrSpoof := doFidoJSON(t, defaultSrv, http.MethodGet, "/api/me", nil, map[string]string{"X-Forwarded-User": "admin@evil.example"}, nil)
	if rrSpoof.Code != http.StatusUnauthorized {
		t.Fatalf("default fido server accepted spoofed X-Forwarded-User: code=%d", rrSpoof.Code)
	}

	// Security headers are applied globally; HSTS is omitted in selfsigned mode
	// and sent in ACME/files modes.
	rr = doFidoJSON(t, srv, http.MethodGet, "/healthz", nil, nil, nil)
	if rr.Header().Get("X-Content-Type-Options") != "nosniff" ||
		rr.Header().Get("X-Frame-Options") != "DENY" ||
		rr.Header().Get("Referrer-Policy") != "no-referrer" {
		t.Fatalf("missing security headers: %v", rr.Header())
	}
	if hsts := rr.Header().Get("Strict-Transport-Security"); hsts != "" {
		t.Fatalf("selfsigned mode should omit HSTS, got %q", hsts)
	}

	acmeSrv := server.New(server.Deps{
		Cfg:             config.Config{AuthMode: "fido", TLSMode: "acme-alpn", PublicURL: "https://ratchet.example.com"},
		Store:           st,
		AuthMiddleware:  auth.SessionMiddleware(auth.SessionMiddlewareOptions{LookupSession: st.GetAuthSessionByTokenHash, TouchSession: st.TouchAuthSession}),
		UserFromContext: auth.UserFromContext,
		UIHandler:       ui.Handler(),
	})
	rrACME := doFidoJSON(t, acmeSrv, http.MethodGet, "/healthz", nil, nil, nil)
	if hsts := rrACME.Header().Get("Strict-Transport-Security"); hsts != "max-age=31536000" {
		t.Fatalf("acme-alpn HSTS = %q, want max-age=31536000", hsts)
	}
}

func TestFIDOBootstrapAccountName(t *testing.T) {
	st, err := store.Open(filepath.Join(t.TempDir(), "ratchet.db"))
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	defer st.Close()
	srv := newFidoServer(t, st, vault.New())
	ctx := context.Background()

	mintFor := func(purpose, user string) string {
		raw, hash, err := auth.GenerateToken()
		if err != nil {
			t.Fatal(err)
		}
		if _, err := st.CreateBootstrapToken(ctx, model.AuthBootstrapToken{
			TokenHash: hash, User: user, Purpose: purpose,
			CreatedAt: time.Now().UTC(), ExpiresAt: time.Now().UTC().Add(15 * time.Minute),
		}); err != nil {
			t.Fatal(err)
		}
		return raw
	}
	mint := func() string { return mintFor("bootstrap", "owner") }
	beginUser := func(tok, user string) (int, string) {
		rr := doFidoJSON(t, srv, http.MethodPost, "/api/auth/bootstrap/begin", map[string]any{"token": tok, "user": user}, nil, nil)
		var body struct {
			User string `json:"user"`
		}
		if rr.Code == http.StatusOK {
			decodeJSONBody(t, rr, &body)
		}
		return rr.Code, body.User
	}

	// First enrollment: the typed account name wins over the token's "owner".
	if code, user := beginUser(mint(), "ryan"); code != http.StatusOK || user != "ryan" {
		t.Fatalf("first enrollment with name: code=%d user=%q, want 200 ryan", code, user)
	}
	// Blank falls back to the token's user.
	if code, user := beginUser(mint(), ""); code != http.StatusOK || user != "owner" {
		t.Fatalf("first enrollment blank: code=%d user=%q, want 200 owner", code, user)
	}
	// Invalid names are rejected.
	if code, _ := beginUser(mint(), "bad name/../x"); code != http.StatusBadRequest {
		t.Fatalf("invalid name code=%d, want 400", code)
	}

	// Once an account exists, bootstrap tokens are dead (the server logs one on
	// every start while none exists); a recovery token adds passkeys to the
	// account it names, and only that one.
	if _, err := st.CreateWebAuthnCredential(ctx, model.WebAuthnCredential{
		User: "ryan", Name: "Login Key", CredentialIDB64: "cred-ryan",
		PublicKeyAlg: -7, PublicKeyB64: "pkix", CanLogin: true,
	}); err != nil {
		t.Fatal(err)
	}
	leftover := mint()
	if code, _ := beginUser(leftover, ""); code != http.StatusUnauthorized {
		t.Fatalf("leftover bootstrap token after setup: code=%d, want 401", code)
	}
	if rr := doFidoJSON(t, srv, http.MethodPost, "/api/auth/invite/inspect", map[string]any{"token": leftover}, nil, nil); rr.Code != http.StatusUnauthorized {
		t.Fatalf("inspect leftover bootstrap token: code=%d, want 401", rr.Code)
	}
	if code, user := beginUser(mintFor("enroll", "ryan"), ""); code != http.StatusOK || user != "ryan" {
		t.Fatalf("enroll blank with owner: code=%d user=%q, want 200 ryan", code, user)
	}
	if code, _ := beginUser(mintFor("enroll", "ryan"), "mallory"); code != http.StatusForbidden {
		t.Fatalf("enroll other name with owner: code=%d, want 403", code)
	}
	// A recovery token naming no account is rejected, never redirected to
	// another account (such as the oldest passkey's owner).
	if code, _ := beginUser(mintFor("enroll", "nobody"), ""); code != http.StatusUnauthorized {
		t.Fatalf("enroll for unknown account: code=%d, want 401", code)
	}
}

// bootstrapEnroll runs bootstrap begin+finish for a fresh key, passing prfOutput
// (may be empty) to finish, and returns the decoded finish response and cookie.
func bootstrapEnroll(t *testing.T, st model.Store, srv http.Handler, key *fidoKey, prfOutput string) (map[string]any, *http.Cookie) {
	t.Helper()
	return enrollWithToken(t, st, srv, key, prfOutput, "bootstrap", "owner")
}

// enrollWithToken mints a token of the given purpose for tokUser and runs the
// bootstrap begin+finish ceremony with it (typing the account name "ryan").
func enrollWithToken(t *testing.T, st model.Store, srv http.Handler, key *fidoKey, prfOutput, purpose, tokUser string) (map[string]any, *http.Cookie) {
	t.Helper()
	ctx := context.Background()
	rawTok, tokHash, err := auth.GenerateToken()
	if err != nil {
		t.Fatal(err)
	}
	if _, err := st.CreateBootstrapToken(ctx, model.AuthBootstrapToken{
		TokenHash: tokHash, User: tokUser, Purpose: purpose,
		CreatedAt: time.Now().UTC(), ExpiresAt: time.Now().UTC().Add(15 * time.Minute),
	}); err != nil {
		t.Fatal(err)
	}
	rr := doFidoJSON(t, srv, http.MethodPost, "/api/auth/bootstrap/begin", map[string]any{"token": rawTok, "user": "ryan"}, nil, nil)
	if rr.Code != http.StatusOK {
		t.Fatalf("bootstrap/begin code=%d body=%s", rr.Code, rr.Body.String())
	}
	var begin struct {
		ChallengeID string         `json:"challenge_id"`
		PublicKey   map[string]any `json:"public_key"`
	}
	decodeJSONBody(t, rr, &begin)
	chal, _ := begin.PublicKey["challenge"].(string)
	cdJSON, attObj := key.buildRegistration(t, chal)
	rr = doFidoJSON(t, srv, http.MethodPost, "/api/auth/bootstrap/finish", map[string]any{
		"token":              rawTok,
		"challenge_id":       begin.ChallengeID,
		"key_name":           "YubiKey",
		"credential_id":      base64.RawURLEncoding.EncodeToString(key.credID),
		"client_data_json":   cdJSON,
		"attestation_object": attObj,
		"prf_output":         prfOutput,
	}, nil, nil)
	if rr.Code != http.StatusOK {
		t.Fatalf("bootstrap/finish code=%d body=%s", rr.Code, rr.Body.String())
	}
	var fin map[string]any
	decodeJSONBody(t, rr, &fin)
	return fin, sessionCookie(t, rr)
}

// assertVaultUnlockable checks the Vault exists for user and that both the
// passkey's PRF slot and the recovery key unwrap the same Vault private key.
// userIDOf returns the immutable user ID of the account named username.
func userIDOf(t *testing.T, st model.Store, username string) string {
	t.Helper()
	u, err := st.GetUserByUsername(context.Background(), username)
	if err != nil {
		t.Fatalf("GetUserByUsername(%q): %v", username, err)
	}
	return u.ID
}

func assertVaultUnlockable(t *testing.T, st model.Store, user string, key *fidoKey, prfOutput, recoveryKey string) {
	t.Helper()
	ctx := context.Background()
	vcfg, err := st.GetVaultConfig(ctx, user)
	if err != nil || vcfg == nil {
		t.Fatalf("vault config for %q: %v %v", user, vcfg, err)
	}
	credID := base64.RawURLEncoding.EncodeToString(key.credID)
	stored, err := st.GetWebAuthnCredentialByCredID(ctx, credID)
	if err != nil {
		t.Fatal(err)
	}
	if stored.WrappedKey == "" || !stored.CanLogin || stored.UserVerification != "required" || stored.PRFSaltB64 != vcfg.PRFSaltB64 {
		t.Fatalf("stored cred = %+v (vault salt %q)", stored, vcfg.PRFSaltB64)
	}
	viaPRF, err := vault.UnwrapVaultKeyWithPRF(user, stored.CredentialIDB64, prfOutput, stored.WrappedKey)
	if err != nil {
		t.Fatalf("unwrap with PRF: %v", err)
	}
	viaRK, err := vault.UnwrapVaultKeyWithRecovery(user, recoveryKey, vcfg.RecoverySaltB64, vcfg.RecoveryWrappedKey)
	if err != nil {
		t.Fatalf("unwrap with recovery key: %v", err)
	}
	if string(viaPRF) != string(viaRK) {
		t.Fatal("PRF and recovery slots unwrap different Vault keys")
	}
}

func TestFIDOBootstrapInitializesVaultOneTouch(t *testing.T) {
	st, err := store.Open(filepath.Join(t.TempDir(), "ratchet.db"))
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	defer st.Close()
	srv := newFidoServer(t, st, vault.New())
	key := newFidoKey(t)
	prf := base64.RawURLEncoding.EncodeToString([]byte("0123456789abcdef0123456789abcdef"))

	fin, _ := bootstrapEnroll(t, st, srv, key, prf)
	rk, _ := fin["recovery_key"].(string)
	if rk == "" || fin["vault_activation"] != nil {
		t.Fatalf("finish response = %v, want recovery_key and no vault_activation", fin)
	}
	assertVaultUnlockable(t, st, userIDOf(t, st, "ryan"), key, prf, rk)
}

func TestFIDOBootstrapInitializesVaultTwoTouch(t *testing.T) {
	st, err := store.Open(filepath.Join(t.TempDir(), "ratchet.db"))
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	defer st.Close()
	srv := newFidoServer(t, st, vault.New())
	key := newFidoKey(t)
	prf := base64.RawURLEncoding.EncodeToString([]byte("fedcba9876543210fedcba9876543210"))

	fin, cookie := bootstrapEnroll(t, st, srv, key, "")
	if fin["recovery_key"] != nil {
		t.Fatalf("unexpected recovery_key without PRF output: %v", fin)
	}
	act, _ := fin["vault_activation"].(map[string]any)
	pk, _ := act["public_key"].(map[string]any)
	chal, _ := pk["challenge"].(string)
	chalID, _ := act["challenge_id"].(string)
	if chal == "" || chalID == "" || pk["userVerification"] != "required" {
		t.Fatalf("vault_activation = %v", act)
	}

	cd, authData, sig := key.buildAssertion(t, chal, 1)
	body := map[string]any{
		"challenge_id":       chalID,
		"credential_id":      base64.RawURLEncoding.EncodeToString(key.credID),
		"client_data_json":   cd,
		"authenticator_data": authData,
		"signature":          sig,
		"prf_output":         prf,
	}
	origin := map[string]string{"Origin": fidoOrigin}

	// Unauthenticated callers are rejected.
	if rr := doFidoJSON(t, srv, http.MethodPost, "/api/auth/vault/activate", body, origin, nil); rr.Code != http.StatusUnauthorized {
		t.Fatalf("activate without session code=%d, want 401", rr.Code)
	}
	rr := doFidoJSON(t, srv, http.MethodPost, "/api/auth/vault/activate", body, origin, []*http.Cookie{cookie})
	if rr.Code != http.StatusOK {
		t.Fatalf("activate code=%d body=%s", rr.Code, rr.Body.String())
	}
	var res struct {
		RecoveryKey string `json:"recovery_key"`
	}
	decodeJSONBody(t, rr, &res)
	if res.RecoveryKey == "" {
		t.Fatal("activate returned no recovery key")
	}
	assertVaultUnlockable(t, st, userIDOf(t, st, "ryan"), key, prf, res.RecoveryKey)

	// The challenge is single-use.
	if rr := doFidoJSON(t, srv, http.MethodPost, "/api/auth/vault/activate", body, origin, []*http.Cookie{cookie}); rr.Code != http.StatusBadRequest {
		t.Fatalf("replayed activate code=%d, want 400", rr.Code)
	}
}

// enableVault runs the enable-vault begin/finish ceremony for key and returns
// the finish response code and decoded body.
func enableVault(t *testing.T, st model.Store, srv http.Handler, cookie *http.Cookie, key *fidoKey, prf, stepUp string, signCount uint32) (int, map[string]any) {
	t.Helper()
	credID := base64.RawURLEncoding.EncodeToString(key.credID)
	stored, err := st.GetWebAuthnCredentialByCredID(context.Background(), credID)
	if err != nil {
		t.Fatal(err)
	}
	origin := map[string]string{"Origin": fidoOrigin}
	base := "/api/security/webauthn/" + stored.ID + "/enable-vault"
	rr := doFidoJSON(t, srv, http.MethodPost, base+"/begin", map[string]any{"step_up_token": stepUp}, origin, []*http.Cookie{cookie})
	if rr.Code != http.StatusOK {
		return rr.Code, nil
	}
	var begin struct {
		ChallengeID string         `json:"challenge_id"`
		PublicKey   map[string]any `json:"public_key"`
	}
	decodeJSONBody(t, rr, &begin)
	chal, _ := begin.PublicKey["challenge"].(string)
	cd, authData, sig := key.buildAssertion(t, chal, signCount)
	rr = doFidoJSON(t, srv, http.MethodPost, base+"/finish", map[string]any{
		"challenge_id": begin.ChallengeID,
		"credential": map[string]any{
			"id":                 credID,
			"raw_id":             credID,
			"type":               "public-key",
			"client_data_json":   cd,
			"authenticator_data": authData,
			"signature":          sig,
		},
		"prf_output":    prf,
		"step_up_token": stepUp,
	}, origin, []*http.Cookie{cookie})
	var out map[string]any
	if rr.Code == http.StatusOK {
		decodeJSONBody(t, rr, &out)
	}
	return rr.Code, out
}

func TestEnableVaultOnLoginOnlyKeyCreatesVault(t *testing.T) {
	st, err := store.Open(filepath.Join(t.TempDir(), "ratchet.db"))
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	defer st.Close()
	srv := newFidoServer(t, st, vault.New())
	key := newFidoKey(t)
	prf := base64.RawURLEncoding.EncodeToString([]byte("aaaaaaaaaaaaaaaabbbbbbbbbbbbbbbb"))

	// A login-only key (as enrolled before this release): skip the activation.
	_, cookie := bootstrapEnroll(t, st, srv, key, "")

	// Adding another key needs a step-up with the existing login passkey.
	rr := doFidoJSON(t, srv, http.MethodPost, "/api/security/webauthn/register/begin", map[string]any{}, map[string]string{"Origin": fidoOrigin}, []*http.Cookie{cookie})
	if rr.Code != http.StatusForbidden {
		t.Fatalf("register/begin with login-only keys and no step-up code=%d, want 403 body=%s", rr.Code, rr.Body.String())
	}

	code, out := enableVault(t, st, srv, cookie, key, prf, "", 1)
	rk, _ := out["recovery_key"].(string)
	if code != http.StatusOK || rk == "" {
		t.Fatalf("enable-vault code=%d out=%v, want 200 with recovery_key", code, out)
	}
	assertVaultUnlockable(t, st, userIDOf(t, st, "ryan"), key, prf, rk)

	// Enabling again is a conflict.
	if code, _ := enableVault(t, st, srv, cookie, key, prf, "", 2); code != http.StatusConflict {
		t.Fatalf("second enable-vault code=%d, want 409", code)
	}
}

func TestEnableVaultOnLoginOnlyKeyJoinsExistingVault(t *testing.T) {
	st, err := store.Open(filepath.Join(t.TempDir(), "ratchet.db"))
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	defer st.Close()
	srv := newFidoServer(t, st, vault.New())
	key1, key2 := newFidoKey(t), newFidoKey(t)
	prf1 := base64.RawURLEncoding.EncodeToString([]byte("11111111111111111111111111111111"))
	prf2 := base64.RawURLEncoding.EncodeToString([]byte("22222222222222222222222222222222"))

	fin, cookie := bootstrapEnroll(t, st, srv, key1, prf1)
	rk, _ := fin["recovery_key"].(string)
	// Re-enroll with a recovery token (e.g. after losing key1): login-only.
	fin2, _ := enrollWithToken(t, st, srv, key2, prf2, "enroll", "ryan")
	if fin2["recovery_key"] != nil || fin2["vault_activation"] != nil {
		t.Fatalf("second enrollment touched the existing Vault: %v", fin2)
	}

	// Without step-up the Vault slot cannot be added.
	if code, _ := enableVault(t, st, srv, cookie, key2, prf2, "", 1); code != http.StatusForbidden {
		t.Fatalf("enable-vault without step-up code=%d, want 403", code)
	}

	// Step up with the offline recovery key, then enable.
	rr := doFidoJSON(t, srv, http.MethodPost, "/api/security/step-up", map[string]any{"method": "recovery", "recovery_key": rk}, map[string]string{"Origin": fidoOrigin}, []*http.Cookie{cookie})
	if rr.Code != http.StatusOK {
		t.Fatalf("step-up code=%d body=%s", rr.Code, rr.Body.String())
	}
	var su struct {
		StepUpToken string `json:"step_up_token"`
	}
	decodeJSONBody(t, rr, &su)
	code, out := enableVault(t, st, srv, cookie, key2, prf2, su.StepUpToken, 1)
	if code != http.StatusOK || out["recovery_key"] != nil {
		t.Fatalf("enable-vault code=%d out=%v, want 200 without a new recovery key", code, out)
	}
	assertVaultUnlockable(t, st, userIDOf(t, st, "ryan"), key2, prf2, rk)
	assertVaultUnlockable(t, st, userIDOf(t, st, "ryan"), key1, prf1, rk)
}
