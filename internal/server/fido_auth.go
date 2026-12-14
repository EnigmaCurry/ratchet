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
// the built-in FIDO2 login / bootstrap / invite / passkey-enrollment ceremonies.
type fidoChallenge struct {
	id               string
	purpose          string // "bootstrap-register" | "login" | "keys-register"
	tokenPurpose     string // "bootstrap" | "invite" | "enroll"
	user             string // immutable user ID (or target user ID for enroll)
	username         string // chosen/suggested username for bootstrap/invite
	role             string // "admin" | "user"
	maxPods          int
	maxRunningPods   int
	maxTotalCPUs     float64
	maxTotalMemoryMB int64
	challengeB64     string
	rpID             string
	uv               string
	prfSaltB64       string
	expiresAt        time.Time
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

// handleAuthInviteInspect validates an unconsumed invite/bootstrap/enroll token
// without consuming it so /login can render the appropriate onboarding view.
func (s *Server) handleAuthInviteInspect(w http.ResponseWriter, r *http.Request) {
	ip := s.clientIP(r)
	if !s.authRateLimit.allowed(ip) {
		writeError(w, http.StatusTooManyRequests, "too many attempts; try again later")
		return
	}
	r.Body = http.MaxBytesReader(w, r.Body, 16<<10)
	var req struct {
		Token string `json:"token"`
	}
	if err := decodeJSON(r, &req); err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	req.Token = strings.TrimSpace(req.Token)
	if req.Token == "" {
		writeError(w, http.StatusBadRequest, "token is required")
		return
	}
	tok, err := s.deps.Store.GetBootstrapTokenByHash(r.Context(), auth.HashToken(req.Token))
	if err != nil || tok.ConsumedAt != nil || time.Now().After(tok.ExpiresAt) {
		writeError(w, http.StatusUnauthorized, "invalid or expired invite token")
		return
	}
	username := tok.User
	if tok.Purpose == "enroll" {
		if u, uerr := s.deps.Store.GetUser(r.Context(), tok.User); uerr == nil {
			username = u.Username
		}
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"valid":      true,
		"purpose":    tok.Purpose,
		"username":   username,
		"role":       tok.Role,
		"expires_at": tok.ExpiresAt,
	})
}

// --- Bootstrap / Invite / Recovery Enroll (FIDO registration first) ---------

type authBootstrapBeginRequest struct {
	Token    string `json:"token"`
	User     string `json:"user"`
	Username string `json:"username"`
	KeyName  string `json:"key_name"`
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
		writeError(w, http.StatusBadRequest, "invite or bootstrap token is required")
		return
	}
	tok, err := s.deps.Store.GetBootstrapTokenByHash(r.Context(), auth.HashToken(req.Token))
	if err != nil || tok.ConsumedAt != nil || time.Now().After(tok.ExpiresAt) {
		writeError(w, http.StatusUnauthorized, "invalid or expired invite or bootstrap token")
		return
	}

	reqUser := strings.TrimSpace(req.Username)
	if reqUser == "" {
		reqUser = strings.TrimSpace(req.User)
	}

	var targetUserID, username, role string
	var exclude []string

	switch tok.Purpose {
	case "invite":
		username = strings.ToLower(strings.TrimSpace(reqUser))
		if username == "" {
			username = strings.ToLower(strings.TrimSpace(tok.User))
		}
		if username == "" {
			writeError(w, http.StatusBadRequest, "username is required to accept this invite")
			return
		}
		if err := validateAccountName(username); err != nil {
			writeError(w, http.StatusBadRequest, err.Error())
			return
		}
		if _, err := s.deps.Store.GetUserByUsername(r.Context(), username); err == nil {
			writeError(w, http.StatusConflict, "that username is already taken; choose another")
			return
		}
		role = tok.Role
		if role == "" {
			role = model.UserRoleUser
		}
		// New immutable user ID assigned once invite completes.
		targetUserID = randomFidoID() + randomFidoID()
	case "enroll":
		// Recovery enrollment for an existing user (bound strictly to tok.User).
		existing, uerr := s.deps.Store.GetUser(r.Context(), tok.User)
		if uerr != nil {
			// Fallback: lookup by username or allow pre-users-table owner.
			if byName, berr := s.deps.Store.GetUserByUsername(r.Context(), tok.User); berr == nil {
				existing = byName
			} else if owner, oerr := s.deps.Store.GetLoginOwnerUser(r.Context()); oerr == nil && owner != "" {
				existing = model.User{ID: owner, Username: owner, Role: model.UserRoleAdmin}
			} else {
				existing = model.User{ID: tok.User, Username: tok.User, Role: model.UserRoleAdmin}
			}
		}
		if existing.Disabled {
			writeError(w, http.StatusForbidden, "account is disabled")
			return
		}
		if reqUser != "" && !strings.EqualFold(reqUser, existing.Username) && reqUser != existing.ID {
			writeError(w, http.StatusForbidden, fmt.Sprintf("login credentials are already enrolled for %q; leave the account name blank to add a passkey for it", existing.Username))
			return
		}
		targetUserID = existing.ID
		username = existing.Username
		role = existing.Role
		if creds, lerr := s.deps.Store.ListLoginCredentialsForUser(r.Context(), targetUserID); lerr == nil {
			for _, c := range creds {
				exclude = append(exclude, c.CredentialIDB64)
			}
		}
	default: // "bootstrap" (initial admin setup)
		owner, oerr := s.deps.Store.GetLoginOwnerUser(r.Context())
		if oerr != nil {
			s.writeStoreError(w, oerr)
			return
		}
		if owner != "" {
			ownerUsername := owner
			if u, uerr := s.deps.Store.GetUser(r.Context(), owner); uerr == nil && u.Username != "" {
				ownerUsername = u.Username
			}
			if reqUser != "" && reqUser != owner && !strings.EqualFold(reqUser, ownerUsername) {
				writeError(w, http.StatusForbidden, fmt.Sprintf("login credentials are already enrolled for %q; leave the account name blank to add a passkey for it", ownerUsername))
				return
			}
			targetUserID = owner
			username = ownerUsername
		} else {
			// First enrollment picks the owner's account name: typed name first,
			// else token user, else RATCHET_OWNER_USER, else "owner".
			username = strings.TrimSpace(reqUser)
			if username == "" {
				username = strings.TrimSpace(tok.User)
			}
			if username == "" {
				username = strings.TrimSpace(s.deps.Cfg.OwnerUser)
			}
			if username == "" {
				username = "owner"
			}
			if err := validateAccountName(username); err != nil {
				writeError(w, http.StatusBadRequest, err.Error())
				return
			}
			targetUserID = username
		}
		role = model.UserRoleAdmin
		if tok.Role != "" {
			role = tok.Role
		}
		if creds, lerr := s.deps.Store.ListLoginCredentialsForUser(r.Context(), targetUserID); lerr == nil {
			for _, c := range creds {
				exclude = append(exclude, c.CredentialIDB64)
			}
		}
	}

	prfSalt, err := vault.GeneratePRFSalt()
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	rpID := s.resolveRPID(r)
	chalB64, opts, err := vault.BuildLoginRegistrationOptions(rpID, "Ratchet", username, prfSalt, exclude)
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	chalID := randomFidoID()
	s.fidoMu.Lock()
	s.fidoChals[chalID] = &fidoChallenge{
		id:               chalID,
		purpose:          "bootstrap-register",
		tokenPurpose:     tok.Purpose,
		user:             targetUserID,
		username:         username,
		role:             role,
		maxPods:          tok.MaxPods,
		maxRunningPods:   tok.MaxRunningPods,
		maxTotalCPUs:     tok.MaxTotalCPUs,
		maxTotalMemoryMB: tok.MaxTotalMemoryMB,
		challengeB64:     chalB64,
		rpID:             rpID,
		uv:               "required",
		prfSaltB64:       prfSalt,
		expiresAt:        time.Now().UTC().Add(3 * time.Minute),
	}
	s.fidoMu.Unlock()
	writeJSON(w, http.StatusOK, map[string]any{
		"challenge_id": chalID,
		"user":         username,
		"purpose":      tok.Purpose,
		"role":         role,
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
		writeError(w, http.StatusBadRequest, "invite or bootstrap token is required")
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
	consumedTok, err := s.deps.Store.ConsumeBootstrapToken(r.Context(), auth.HashToken(req.Token), time.Now().UTC())
	if err != nil {
		writeError(w, http.StatusUnauthorized, "invalid or already-used invite or bootstrap token")
		return
	}

	userID := ch.user
	switch consumedTok.Purpose {
	case "invite":
		created, uerr := s.deps.Store.CreateUser(r.Context(), model.User{
			ID:               userID,
			Username:         ch.username,
			DisplayName:      ch.username,
			Role:             ch.role,
			MaxPods:          ch.maxPods,
			MaxRunningPods:   ch.maxRunningPods,
			MaxTotalCPUs:     ch.maxTotalCPUs,
			MaxTotalMemoryMB: ch.maxTotalMemoryMB,
		})
		if uerr != nil {
			writeError(w, http.StatusConflict, uerr.Error())
			return
		}
		userID = created.ID
	case "enroll":
		ensured, uerr := s.deps.Store.EnsureUser(r.Context(), userID, ch.username, ch.role)
		if uerr != nil {
			writeError(w, http.StatusInternalServerError, uerr.Error())
			return
		}
		if ensured.Disabled {
			writeError(w, http.StatusForbidden, "account is disabled")
			return
		}
		userID = ensured.ID
	default: // "bootstrap"
		ensured, uerr := s.deps.Store.EnsureUser(r.Context(), userID, ch.username, model.UserRoleAdmin)
		if uerr != nil {
			writeError(w, http.StatusInternalServerError, uerr.Error())
			return
		}
		userID = ensured.ID
	}

	cred.User = userID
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
		if vcfg, _, verr := s.effectiveVaultConfig(r.Context(), userID); verr == nil && vcfg == nil {
			setupVault = true
		}
	}
	var recoveryKey string
	if setupVault && strings.TrimSpace(req.PRFOutput) != "" {
		wrapped, rk, verr := s.initVaultForCredential(r.Context(), userID, cred, req.PRFOutput)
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
	if _, err := s.issueSession(w, r, userID, saved.CredentialIDB64); err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	resp := map[string]any{
		"ok":         true,
		"user":       userID,
		"username":   ch.username,
		"role":       ch.role,
		"credential": saved,
	}
	if recoveryKey != "" {
		resp["recovery_key"] = recoveryKey
	} else if setupVault {
		chalB64, opts, berr := vault.BuildAssertionOptionsWithUV(ch.rpID, ch.prfSaltB64, saved.UserVerification, []model.WebAuthnCredential{saved})
		if berr == nil {
			resp["vault_activation"] = map[string]any{
				"challenge_id": s.issueFidoChallenge("vault-activate", userID, chalB64, ch.rpID, saved.UserVerification, ch.prfSaltB64),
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

type authLoginBeginRequest struct {
	Username string `json:"username,omitempty"`
}

func (s *Server) handleAuthLoginBegin(w http.ResponseWriter, r *http.Request) {
	ip := s.clientIP(r)
	if !s.authRateLimit.allowed(ip) {
		writeError(w, http.StatusTooManyRequests, "too many attempts; try again later")
		return
	}
	var req authLoginBeginRequest
	if r.ContentLength != 0 && r.Body != nil {
		r.Body = http.MaxBytesReader(w, r.Body, 16<<10)
		_ = decodeJSON(r, &req)
	}
	totalCreds, err := s.deps.Store.CountLoginCredentials(r.Context())
	if err != nil {
		s.writeStoreError(w, err)
		return
	}
	if totalCreds == 0 {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": "no login keys enrolled", "initialized": false})
		return
	}

	// Never leak all tenants' credential IDs on a multi-user instance:
	// - If username is supplied, return only that user's credentials (empty if unknown).
	// - Otherwise, if only <= 1 user exists, include their credentials for smooth
	//   non-resident hardware key UX; with 2+ users, pass empty allowCredentials
	//   for discoverable passkey login.
	var allowCreds []model.WebAuthnCredential
	if uname := strings.TrimSpace(req.Username); uname != "" {
		if u, uerr := s.deps.Store.GetUserByUsername(r.Context(), uname); uerr == nil && !u.Disabled {
			allowCreds, _ = s.deps.Store.ListLoginCredentialsForUser(r.Context(), u.ID)
		} else if u, uerr := s.deps.Store.GetUser(r.Context(), uname); uerr == nil && !u.Disabled {
			allowCreds, _ = s.deps.Store.ListLoginCredentialsForUser(r.Context(), u.ID)
		}
	} else {
		userCount, _ := s.deps.Store.CountUsers(r.Context())
		if userCount <= 1 {
			allowCreds, _ = s.deps.Store.ListLoginCredentials(r.Context())
		}
	}

	rpID := s.resolveRPID(r)
	chalB64, opts, err := vault.BuildLoginAssertionOptions(rpID, "required", allowCreds)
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
	if u, uerr := s.deps.Store.GetUser(r.Context(), stored.User); uerr == nil && u.Disabled {
		writeError(w, http.StatusForbidden, "account is disabled")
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
