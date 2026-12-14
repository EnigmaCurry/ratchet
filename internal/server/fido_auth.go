package server

import (
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"time"

	"github.com/EnigmaCurry/ratchet/internal/auth"
	"github.com/EnigmaCurry/ratchet/internal/model"
	"github.com/EnigmaCurry/ratchet/internal/ui"
	"github.com/EnigmaCurry/ratchet/internal/vault"
)

// fidoChallenge is a short-lived, single-use server-issued WebAuthn challenge for
// the built-in FIDO2 login / bootstrap / passkey-enrollment ceremonies.
type fidoChallenge struct {
	id           string
	purpose      string // "bootstrap-register" | "login" | "keys-register"
	user         string
	challengeB64 string
	rpID         string
	uv           string
	prfSaltB64   string
	expiresAt    time.Time
}

func randomFidoID() string {
	b := make([]byte, 16)
	if _, err := rand.Read(b); err != nil {
		return hex.EncodeToString([]byte(time.Now().Format(time.RFC3339Nano)))
	}
	return hex.EncodeToString(b)
}

func (s *Server) issueFidoChallenge(purpose, user, challengeB64, rpID, uv, prfSaltB64 string) string {
	id := randomFidoID()
	s.fidoMu.Lock()
	s.fidoChals[id] = &fidoChallenge{
		id:           id,
		purpose:      purpose,
		user:         user,
		challengeB64: challengeB64,
		rpID:         rpID,
		uv:           uv,
		prfSaltB64:   prfSaltB64,
		expiresAt:    time.Now().UTC().Add(3 * time.Minute),
	}
	s.fidoMu.Unlock()
	return id
}

func (s *Server) consumeFidoChallenge(id, purpose string) (*fidoChallenge, error) {
	s.fidoMu.Lock()
	ch, ok := s.fidoChals[id]
	if ok {
		delete(s.fidoChals, id)
	}
	s.fidoMu.Unlock()
	if !ok {
		return nil, errors.New("unknown or already-used challenge")
	}
	if time.Now().After(ch.expiresAt) {
		return nil, errors.New("challenge expired; try again")
	}
	if ch.purpose != purpose {
		return nil, errors.New("challenge purpose mismatch")
	}
	return ch, nil
}

// issueSession mints a persistent login session and sets the session cookie.
func (s *Server) issueSession(w http.ResponseWriter, r *http.Request, user, credentialID string) (model.AuthSession, error) {
	raw, hash, err := auth.GenerateToken()
	if err != nil {
		return model.AuthSession{}, err
	}
	now := time.Now().UTC()
	ttl := s.deps.Cfg.SessionTTLS
	if ttl < 300 {
		ttl = 300
	}
	sess, err := s.deps.Store.CreateAuthSession(r.Context(), model.AuthSession{
		TokenHash:    hash,
		User:         user,
		CredentialID: credentialID,
		UserAgent:    r.UserAgent(),
		IP:           s.clientIP(r),
		CreatedAt:    now,
		ExpiresAt:    now.Add(time.Duration(ttl) * time.Second),
		LastSeenAt:   now,
	})
	if err != nil {
		return model.AuthSession{}, err
	}
	secure := s.deps.Cfg.SecureCookies()
	http.SetCookie(w, &http.Cookie{
		Name:     auth.SessionCookieName(secure),
		Value:    raw,
		Path:     "/",
		MaxAge:   ttl,
		HttpOnly: true,
		Secure:   secure,
		SameSite: http.SameSiteLaxMode,
	})
	return sess, nil
}

// handleAuthStatus reports auth mode, initialization, and (in fido mode) the
// session-cookie-derived authentication state.
func (s *Server) handleAuthStatus(w http.ResponseWriter, r *http.Request) {
	mode := s.deps.Cfg.EffectiveAuthMode()
	resp := map[string]any{
		"auth_mode":     mode,
		"authenticated": false,
		"initialized":   true,
		"user":          "",
		"rp_id":         s.deps.Cfg.EffectiveRPID(),
	}
	if mode != "fido" {
		writeJSON(w, http.StatusOK, resp)
		return
	}
	resp["initialized"] = false
	if s.deps.Store != nil {
		if n, err := s.deps.Store.CountLoginCredentials(r.Context()); err == nil && n > 0 {
			resp["initialized"] = true
		}
	}
	if c, err := r.Cookie(auth.SessionCookieName(s.deps.Cfg.SecureCookies())); err == nil && strings.TrimSpace(c.Value) != "" {
		if sess, lerr := s.deps.Store.GetAuthSessionByTokenHash(r.Context(), auth.HashToken(c.Value)); lerr == nil && time.Now().Before(sess.ExpiresAt) {
			resp["authenticated"] = true
			resp["user"] = sess.User
		}
	}
	writeJSON(w, http.StatusOK, resp)
}

func (s *Server) handleLoginPage(w http.ResponseWriter, r *http.Request) {
	ui.LoginHandler().ServeHTTP(w, r)
}

// --- Bootstrap (first login passkey) ---------------------------------------

type authBootstrapBeginRequest struct {
	Token   string `json:"token"`
	User    string `json:"user"`
	KeyName string `json:"key_name"`
}

func (s *Server) handleAuthBootstrapBegin(w http.ResponseWriter, r *http.Request) {
	ip := s.clientIP(r)
	if !s.authRateLimit.allowed(ip) {
		writeError(w, http.StatusTooManyRequests, "too many attempts; try again later")
		return
	}
	r.Body = http.MaxBytesReader(w, r.Body, 64<<10)
	var req authBootstrapBeginRequest
	if err := decodeJSON(r, &req); err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	req.Token = strings.TrimSpace(req.Token)
	if req.Token == "" {
		writeError(w, http.StatusBadRequest, "bootstrap token is required")
		return
	}
	tok, err := s.deps.Store.GetBootstrapTokenByHash(r.Context(), auth.HashToken(req.Token))
	if err != nil || tok.ConsumedAt != nil || time.Now().After(tok.ExpiresAt) {
		writeError(w, http.StatusUnauthorized, "invalid or expired bootstrap token")
		return
	}

	owner, err := s.deps.Store.GetLoginOwnerUser(r.Context())
	if err != nil {
		s.writeStoreError(w, err)
		return
	}
	// Ratchet is single-owner. The first enrollment picks the owner's account
	// name (typed name, else the token's user, else RATCHET_OWNER_USER); once an
	// owner exists every further passkey is enrolled for that same account.
	var user string
	if owner != "" {
		reqUser := strings.TrimSpace(req.User)
		if reqUser != "" && reqUser != owner {
			writeError(w, http.StatusForbidden, fmt.Sprintf("login credentials are already enrolled for %q; leave the account name blank to add a passkey for it", owner))
			return
		}
		user = owner
	} else {
		user = strings.TrimSpace(req.User)
		if user == "" {
			user = strings.TrimSpace(tok.User)
		}
		if user == "" {
			user = strings.TrimSpace(s.deps.Cfg.OwnerUser)
		}
		if user == "" {
			user = "owner"
		}
		if err := validateAccountName(user); err != nil {
			writeError(w, http.StatusBadRequest, err.Error())
			return
		}
	}

	var exclude []string
	if loginCreds, lerr := s.deps.Store.ListLoginCredentials(r.Context()); lerr == nil {
		for _, c := range loginCreds {
			exclude = append(exclude, c.CredentialIDB64)
		}
	}
	prfSalt, err := vault.GeneratePRFSalt()
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	rpID := s.resolveRPID(r)
	chalB64, opts, err := vault.BuildLoginRegistrationOptions(rpID, "Ratchet", user, prfSalt, exclude)
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	chalID := s.issueFidoChallenge("bootstrap-register", user, chalB64, rpID, "required", prfSalt)
	writeJSON(w, http.StatusOK, map[string]any{
		"challenge_id": chalID,
		"user":         user,
		"public_key":   opts,
	})
}

type authBootstrapFinishRequest struct {
	Token             string   `json:"token"`
	ChallengeID       string   `json:"challenge_id"`
	KeyName           string   `json:"key_name"`
	CredentialID      string   `json:"credential_id"`
	ClientDataJSON    string   `json:"client_data_json"`
	AttestationObject string   `json:"attestation_object"`
	Transports        []string `json:"transports"`
	// PRFOutput is the WebAuthn PRF result from create() (1-touch keys such as
	// YubiKey 5.8+); empty when the key only evaluates PRF on get().
	PRFOutput string `json:"prf_output"`
}

func (s *Server) handleAuthBootstrapFinish(w http.ResponseWriter, r *http.Request) {
	ip := s.clientIP(r)
	if !s.authRateLimit.allowed(ip) {
		writeError(w, http.StatusTooManyRequests, "too many attempts; try again later")
		return
	}
	r.Body = http.MaxBytesReader(w, r.Body, 64<<10)
	var req authBootstrapFinishRequest
	if err := decodeJSON(r, &req); err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	req.Token = strings.TrimSpace(req.Token)
	if req.Token == "" {
		writeError(w, http.StatusBadRequest, "bootstrap token is required")
		return
	}
	ch, err := s.consumeFidoChallenge(req.ChallengeID, "bootstrap-register")
	if err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	payload := model.WebAuthnRegistrationPayload{
		ID:                req.CredentialID,
		RawID:             req.CredentialID,
		ClientDataJSON:    req.ClientDataJSON,
		AttestationObject: req.AttestationObject,
		Transports:        req.Transports,
	}
	cred, regUV, err := vault.VerifyRegistrationWithFlags(ch.challengeB64, ch.rpID, s.allowedOrigins(r), payload)
	if err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	if !regUV {
		writeError(w, http.StatusBadRequest, "passkey user verification (PIN/biometric) is required")
		return
	}

	// Strictly single-use: consume the token before persisting anything.
	if _, err := s.deps.Store.ConsumeBootstrapToken(r.Context(), auth.HashToken(req.Token), time.Now().UTC()); err != nil {
		writeError(w, http.StatusUnauthorized, "invalid or already-used bootstrap token")
		return
	}

	cred.User = ch.user
	cred.Name = strings.TrimSpace(req.KeyName)
	if cred.Name == "" {
		cred.Name = "Passkey"
	}
	cred.PRFSaltB64 = ch.prfSaltB64
	cred.UserVerification = "required"
	cred.CanLogin = true

	// The first passkey also initializes the zero-knowledge Vault so a single
	// hardware key serves both login and encrypted-Pod unlock. With a PRF output
	// from create() this happens now; otherwise the client finishes it with one
	// more touch via /api/auth/vault/activate.
	setupVault := false
	if s.deps.Vault != nil && ch.prfSaltB64 != "" {
		if vcfg, _, verr := s.effectiveVaultConfig(r.Context(), ch.user); verr == nil && vcfg == nil {
			setupVault = true
		}
	}
	var recoveryKey string
	if setupVault && strings.TrimSpace(req.PRFOutput) != "" {
		wrapped, rk, verr := s.initVaultForCredential(r.Context(), ch.user, cred, req.PRFOutput)
		if verr == nil {
			cred.WrappedKey = wrapped
			recoveryKey = rk
		}
	}

	saved, err := s.deps.Store.CreateWebAuthnCredential(r.Context(), cred)
	if err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	if _, err := s.issueSession(w, r, ch.user, saved.CredentialIDB64); err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	resp := map[string]any{"ok": true, "user": ch.user, "credential": saved}
	if recoveryKey != "" {
		resp["recovery_key"] = recoveryKey
	} else if setupVault {
		chalB64, opts, berr := vault.BuildAssertionOptionsWithUV(ch.rpID, ch.prfSaltB64, saved.UserVerification, []model.WebAuthnCredential{saved})
		if berr == nil {
			resp["vault_activation"] = map[string]any{
				"challenge_id": s.issueFidoChallenge("vault-activate", ch.user, chalB64, ch.rpID, saved.UserVerification, ch.prfSaltB64),
				"public_key":   opts,
			}
		}
	}
	writeJSON(w, http.StatusOK, resp)
}

type authVaultActivateRequest struct {
	ChallengeID       string `json:"challenge_id"`
	CredentialID      string `json:"credential_id"`
	ClientDataJSON    string `json:"client_data_json"`
	AuthenticatorData string `json:"authenticator_data"`
	Signature         string `json:"signature"`
	UserHandle        string `json:"user_handle"`
	PRFOutput         string `json:"prf_output"`
}

// handleAuthVaultActivate completes first-run Vault setup for a passkey that
// only returns its PRF output on get() (YubiKey firmware before 5.8): it
// verifies the assertion from the challenge issued by bootstrap/finish, then
// creates the Vault with that passkey as its first unlock slot and returns the
// one-time offline recovery key.
func (s *Server) handleAuthVaultActivate(w http.ResponseWriter, r *http.Request) {
	user := s.deps.UserFromContext(r.Context())
	r.Body = http.MaxBytesReader(w, r.Body, 64<<10)
	var req authVaultActivateRequest
	if err := decodeJSON(r, &req); err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	ch, err := s.consumeFidoChallenge(req.ChallengeID, "vault-activate")
	if err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	if ch.user != user {
		writeError(w, http.StatusForbidden, "challenge was issued for another account")
		return
	}
	if strings.TrimSpace(req.PRFOutput) == "" {
		writeError(w, http.StatusBadRequest, "Security key did not return a WebAuthn PRF output; it may not support FIDO2 hmac-secret. You can still sign in, and set up the Vault later with a PRF-capable key under Security.")
		return
	}
	vcfg, _, err := s.effectiveVaultConfig(r.Context(), user)
	if err != nil {
		s.writeStoreError(w, err)
		return
	}
	if vcfg != nil {
		writeError(w, http.StatusConflict, "the Vault is already set up")
		return
	}
	payload := model.WebAuthnAssertionPayload{
		ID:                req.CredentialID,
		RawID:             req.CredentialID,
		ClientDataJSON:    req.ClientDataJSON,
		AuthenticatorData: req.AuthenticatorData,
		Signature:         req.Signature,
		UserHandle:        req.UserHandle,
	}
	credIDB64, err := canonicalAssertionCredID(&payload)
	if err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	stored, err := s.deps.Store.GetWebAuthnCredentialByCredID(r.Context(), credIDB64)
	if err != nil || stored.User != user || !stored.CanLogin || strings.TrimSpace(stored.WrappedKey) != "" || stored.PRFSaltB64 != ch.prfSaltB64 {
		writeError(w, http.StatusBadRequest, "unknown security key for Vault setup")
		return
	}
	newCount, err := vault.VerifyAssertion(ch.challengeB64, ch.rpID, s.allowedOrigins(r), stored, payload)
	if err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	wrapped, recoveryKey, err := s.initVaultForCredential(r.Context(), user, stored, req.PRFOutput)
	if err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	if err := s.deps.Store.UpdateWebAuthnCredentialSlot(r.Context(), stored.ID, wrapped, stored.UserVerification); err != nil {
		_ = s.deps.Store.DeleteVaultConfig(r.Context(), user)
		s.writeStoreError(w, err)
		return
	}
	_ = s.deps.Store.UpdateWebAuthnCredentialUsage(r.Context(), stored.ID, newCount, time.Now().UTC())
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "recovery_key": recoveryKey})
}

// --- Login -----------------------------------------------------------------

func (s *Server) handleAuthLoginBegin(w http.ResponseWriter, r *http.Request) {
	ip := s.clientIP(r)
	if !s.authRateLimit.allowed(ip) {
		writeError(w, http.StatusTooManyRequests, "too many attempts; try again later")
		return
	}
	loginCreds, err := s.deps.Store.ListLoginCredentials(r.Context())
	if err != nil {
		s.writeStoreError(w, err)
		return
	}
	if len(loginCreds) == 0 {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": "no login keys enrolled", "initialized": false})
		return
	}
	rpID := s.resolveRPID(r)
	chalB64, opts, err := vault.BuildAssertionOptionsWithUV(rpID, "", "required", loginCreds)
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	chalID := s.issueFidoChallenge("login", "", chalB64, rpID, "required", "")
	writeJSON(w, http.StatusOK, map[string]any{
		"challenge_id": chalID,
		"public_key":   opts,
	})
}

type authLoginFinishRequest struct {
	ChallengeID       string `json:"challenge_id"`
	CredentialID      string `json:"credential_id"`
	ClientDataJSON    string `json:"client_data_json"`
	AuthenticatorData string `json:"authenticator_data"`
	Signature         string `json:"signature"`
	UserHandle        string `json:"user_handle"`
}

func (s *Server) handleAuthLoginFinish(w http.ResponseWriter, r *http.Request) {
	ip := s.clientIP(r)
	if !s.authRateLimit.allowed(ip) {
		writeError(w, http.StatusTooManyRequests, "too many attempts; try again later")
		return
	}
	r.Body = http.MaxBytesReader(w, r.Body, 64<<10)
	var req authLoginFinishRequest
	if err := decodeJSON(r, &req); err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	ch, err := s.consumeFidoChallenge(req.ChallengeID, "login")
	if err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	payload := model.WebAuthnAssertionPayload{
		ID:                req.CredentialID,
		RawID:             req.CredentialID,
		ClientDataJSON:    req.ClientDataJSON,
		AuthenticatorData: req.AuthenticatorData,
		Signature:         req.Signature,
		UserHandle:        req.UserHandle,
	}
	credIDB64, err := canonicalAssertionCredID(&payload)
	if err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	stored, err := s.deps.Store.GetWebAuthnCredentialByCredID(r.Context(), credIDB64)
	if err != nil {
		writeError(w, http.StatusUnauthorized, "unknown passkey")
		return
	}
	if !stored.CanLogin {
		writeError(w, http.StatusUnauthorized, "this passkey is not enabled for login")
		return
	}
	newCount, gotUV, err := vault.VerifyAssertionWithFlags(ch.challengeB64, ch.rpID, s.allowedOrigins(r), stored, payload)
	if err != nil {
		writeError(w, http.StatusUnauthorized, err.Error())
		return
	}
	if !gotUV {
		writeError(w, http.StatusUnauthorized, "passkey user verification (PIN/biometric) is required")
		return
	}
	_ = s.deps.Store.UpdateWebAuthnCredentialUsage(r.Context(), stored.ID, newCount, time.Now().UTC())
	if _, err := s.issueSession(w, r, stored.User, stored.CredentialIDB64); err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "user": stored.User})
}

// --- Session management (authenticated) -------------------------------------

func (s *Server) handleAuthLogout(w http.ResponseWriter, r *http.Request) {
	if sessionID := auth.SessionIDFromContext(r.Context()); sessionID != "" {
		_ = s.deps.Store.DeleteAuthSession(r.Context(), sessionID, s.deps.UserFromContext(r.Context()))
	}
	secure := s.deps.Cfg.SecureCookies()
	http.SetCookie(w, &http.Cookie{
		Name:     auth.SessionCookieName(secure),
		Value:    "",
		Path:     "/",
		MaxAge:   -1,
		HttpOnly: true,
		Secure:   secure,
		SameSite: http.SameSiteLaxMode,
	})
	writeJSON(w, http.StatusOK, map[string]bool{"ok": true})
}

type authSessionView struct {
	model.AuthSession
	Current bool `json:"current"`
}

func (s *Server) handleAuthSessions(w http.ResponseWriter, r *http.Request) {
	user := s.deps.UserFromContext(r.Context())
	currentID := auth.SessionIDFromContext(r.Context())
	sessions, err := s.deps.Store.ListAuthSessions(r.Context(), user)
	if err != nil {
		s.writeStoreError(w, err)
		return
	}
	out := make([]authSessionView, 0, len(sessions))
	for _, sess := range sessions {
		out = append(out, authSessionView{AuthSession: sess, Current: sess.ID == currentID})
	}
	writeJSON(w, http.StatusOK, map[string]any{"sessions": out})
}

func (s *Server) handleAuthDeleteSession(w http.ResponseWriter, r *http.Request) {
	user := s.deps.UserFromContext(r.Context())
	id := r.PathValue("id")
	if id == "others" {
		if err := s.deps.Store.DeleteOtherAuthSessions(r.Context(), user, auth.SessionIDFromContext(r.Context())); err != nil {
			s.writeStoreError(w, err)
			return
		}
	} else {
		if err := s.deps.Store.DeleteAuthSession(r.Context(), id, user); err != nil {
			s.writeStoreError(w, err)
			return
		}
	}
	writeJSON(w, http.StatusOK, map[string]bool{"ok": true})
}

// --- Additional login passkeys (authenticated) ------------------------------

type authKeysRegisterBeginRequest struct {
	StepUpToken string `json:"step_up_token"`
}

func (s *Server) handleAuthKeysRegisterBegin(w http.ResponseWriter, r *http.Request) {
	user := s.deps.UserFromContext(r.Context())
	if user == "" {
		writeError(w, http.StatusBadRequest, "authenticated user is required")
		return
	}
	var req authKeysRegisterBeginRequest
	if r.ContentLength != 0 {
		if err := decodeJSON(r, &req); err != nil {
			writeError(w, http.StatusBadRequest, err.Error())
			return
		}
	}
	if s.deps.Cfg.EffectiveAuthMode() == "fido" {
		if n, err := s.deps.Store.CountLoginCredentials(r.Context()); err == nil && n > 0 {
			if s.deps.Vault == nil || !s.deps.Vault.ValidStepUpToken(user, strings.TrimSpace(req.StepUpToken)) {
				writeError(w, http.StatusForbidden, "Step-up verification required before enrolling another login passkey.")
				return
			}
		}
	}

	var exclude []string
	if loginCreds, lerr := s.deps.Store.ListLoginCredentials(r.Context()); lerr == nil {
		for _, c := range loginCreds {
			exclude = append(exclude, c.CredentialIDB64)
		}
	}
	prfSalt, err := vault.GeneratePRFSalt()
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	rpID := s.resolveRPID(r)
	chalB64, opts, err := vault.BuildLoginRegistrationOptions(rpID, "Ratchet", user, prfSalt, exclude)
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	chalID := s.issueFidoChallenge("keys-register", user, chalB64, rpID, "required", prfSalt)
	writeJSON(w, http.StatusOK, map[string]any{
		"challenge_id": chalID,
		"user":         user,
		"public_key":   opts,
	})
}

type authKeysRegisterFinishRequest struct {
	ChallengeID       string   `json:"challenge_id"`
	KeyName           string   `json:"key_name"`
	CredentialID      string   `json:"credential_id"`
	ClientDataJSON    string   `json:"client_data_json"`
	AttestationObject string   `json:"attestation_object"`
	Transports        []string `json:"transports"`
	StepUpToken       string   `json:"step_up_token"`
}

func (s *Server) handleAuthKeysRegisterFinish(w http.ResponseWriter, r *http.Request) {
	user := s.deps.UserFromContext(r.Context())
	if user == "" {
		writeError(w, http.StatusBadRequest, "authenticated user is required")
		return
	}
	var req authKeysRegisterFinishRequest
	if err := decodeJSON(r, &req); err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	ch, err := s.consumeFidoChallenge(req.ChallengeID, "keys-register")
	if err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	if ch.user != user {
		writeError(w, http.StatusForbidden, "challenge does not belong to the current user")
		return
	}
	if s.deps.Cfg.EffectiveAuthMode() == "fido" {
		if n, cerr := s.deps.Store.CountLoginCredentials(r.Context()); cerr == nil && n > 0 {
			if s.deps.Vault == nil || !s.deps.Vault.ValidStepUpToken(user, strings.TrimSpace(req.StepUpToken)) {
				writeError(w, http.StatusForbidden, "Step-up verification required before enrolling another login passkey.")
				return
			}
		}
	}

	payload := model.WebAuthnRegistrationPayload{
		ID:                req.CredentialID,
		RawID:             req.CredentialID,
		ClientDataJSON:    req.ClientDataJSON,
		AttestationObject: req.AttestationObject,
		Transports:        req.Transports,
	}
	cred, regUV, err := vault.VerifyRegistrationWithFlags(ch.challengeB64, ch.rpID, s.allowedOrigins(r), payload)
	if err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	if !regUV {
		writeError(w, http.StatusBadRequest, "passkey user verification (PIN/biometric) is required")
		return
	}

	owner, err := s.deps.Store.GetLoginOwnerUser(r.Context())
	if err != nil {
		s.writeStoreError(w, err)
		return
	}
	if owner != "" && owner != user {
		writeError(w, http.StatusForbidden, "login credentials are already enrolled for another owner")
		return
	}

	cred.User = user
	cred.Name = strings.TrimSpace(req.KeyName)
	if cred.Name == "" {
		cred.Name = "Passkey"
	}
	cred.PRFSaltB64 = ch.prfSaltB64
	cred.UserVerification = "required"
	cred.CanLogin = true
	saved, err := s.deps.Store.CreateWebAuthnCredential(r.Context(), cred)
	if err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "user": user, "credential": saved})
}

// validateAccountName accepts a username or email address for the owner
// account: 1-64 characters from letters, digits and . _ @ + -.
func validateAccountName(name string) error {
	if len(name) == 0 || len(name) > 64 {
		return fmt.Errorf("account name must be 1-64 characters")
	}
	for _, c := range name {
		switch {
		case c >= 'a' && c <= 'z', c >= 'A' && c <= 'Z', c >= '0' && c <= '9':
		case c == '.' || c == '_' || c == '@' || c == '+' || c == '-':
		default:
			return fmt.Errorf("account name may only contain letters, digits and . _ @ + -")
		}
	}
	return nil
}
