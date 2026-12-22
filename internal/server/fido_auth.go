package server

import (
	"context"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/EnigmaCurry/ratchet/internal/auth"
	"github.com/EnigmaCurry/ratchet/internal/model"
	"github.com/EnigmaCurry/ratchet/internal/store"
	"github.com/EnigmaCurry/ratchet/internal/ui"
	"github.com/EnigmaCurry/ratchet/internal/vault"
)

const (
	fidoChallengeTTL              = 3 * time.Minute
	fidoMaxChallengesPerSource    = 32
	fidoMaxChallengesGlobal       = 2048
	fidoMaxAuthedChallengesGlobal = 1024
	fidoGlobalTieGrace            = 15 * time.Second
)

var errFidoChallengeBusy = errors.New("sign-in service temporarily busy; try again shortly")

// fidoChallenge is a short-lived, single-use server-issued WebAuthn challenge for
// the built-in FIDO2 login / bootstrap / invite / passkey-enrollment ceremonies.
type fidoChallenge struct {
	id               string
	source           string // fairness bucket: "ip:<addr-or-/64>" or "user:<id>"
	seq              uint64 // monotonic insertion sequence for deterministic eviction
	createdAt        time.Time
	purpose          string // "bootstrap-register" | "login" | "vault-activate" | "enable-vault:<credID>"
	tokenPurpose     string // "bootstrap" | "invite" | "enroll"
	tokenHash        string // SHA-256 hash of the token that began this ceremony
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

type fidoChallengePool struct {
	maxPerSource int
	maxGlobal    int
	chals        map[string]*fidoChallenge
	sourceCounts map[string]int
}

func (p *fidoChallengePool) init(defaultPerSource, defaultGlobal int) {
	if p.chals == nil {
		p.chals = map[string]*fidoChallenge{}
	}
	if p.sourceCounts == nil {
		p.sourceCounts = map[string]int{}
	}
	if p.maxPerSource <= 0 {
		p.maxPerSource = defaultPerSource
	}
	if p.maxGlobal <= 0 {
		p.maxGlobal = defaultGlobal
	}
	if p.maxPerSource > p.maxGlobal {
		p.maxPerSource = p.maxGlobal
	}
}

func (p *fidoChallengePool) delete(id string) {
	ch, ok := p.chals[id]
	if !ok {
		return
	}
	delete(p.chals, id)
	if n := p.sourceCounts[ch.source] - 1; n <= 0 {
		delete(p.sourceCounts, ch.source)
	} else {
		p.sourceCounts[ch.source] = n
	}
}

func (p *fidoChallengePool) pruneExpired(now time.Time) {
	pruned := 0
	for id, ch := range p.chals {
		if now.After(ch.expiresAt) {
			p.delete(id)
			pruned++
		}
	}
	if pruned > 0 && len(p.chals) == 0 {
		p.chals = map[string]*fidoChallenge{}
		p.sourceCounts = map[string]int{}
	}
}

func (p *fidoChallengePool) evictOldestForSource(source string) bool {
	var victimID string
	var victim *fidoChallenge
	for id, ch := range p.chals {
		if ch.source != source {
			continue
		}
		if victim == nil || olderFidoChallenge(ch, victim) {
			victimID = id
			victim = ch
		}
	}
	if victim == nil {
		return false
	}
	p.delete(victimID)
	return true
}

func (p *fidoChallengePool) heaviestSourceOldest() (victimID string, victim *fidoChallenge, victimCount int) {
	for id, ch := range p.chals {
		cnt := p.sourceCounts[ch.source]
		if victim == nil || cnt > victimCount || (cnt == victimCount && olderFidoChallenge(ch, victim)) {
			victimID = id
			victim = ch
			victimCount = cnt
		}
	}
	return victimID, victim, victimCount
}

// fidoChallengeStore stores short-lived, single-use FIDO2 challenges in memory
// without spawning a background goroutine.
//
// Unauthenticated ("ip:") and authenticated ("user:") ceremonies live in two
// separate bounded pools so unauthenticated floods can never evict or starve
// authenticated Vault activation / enablement ceremonies:
//   - Per-source cap (32): evicts the oldest unconsumed challenge of that same
//     source so one address/user never stalls behind its own abandoned prompts
//     or affects others.
//   - Unauthenticated global cap (2048): trims the heaviest source (count > 1)
//     first. When every occupied slot ties at count == 1 (a distributed flood),
//     young in-flight challenges (< fidoGlobalTieGrace, 15s) are protected by
//     refusing the incoming unauthenticated begin with HTTP 503 + Retry-After;
//     once the oldest tied entry reaches 15s, it is FIFO-evicted so an attacker
//     cannot hold the table locked for the full 3-minute TTL by dripping.
//   - Authenticated global cap (1024): reserved exclusively for authenticated
//     "user:" challenges, trimming the heaviest user on saturation.
type fidoChallengeStore struct {
	mu      sync.Mutex
	now     func() time.Time
	grace   time.Duration // 0 uses fidoGlobalTieGrace; negative disables grace
	nextSeq uint64
	unauth  fidoChallengePool
	authed  fidoChallengePool
}

func (c *fidoChallengeStore) initLocked() {
	c.unauth.init(fidoMaxChallengesPerSource, fidoMaxChallengesGlobal)
	c.authed.init(fidoMaxChallengesPerSource, fidoMaxAuthedChallengesGlobal)
}

func (c *fidoChallengeStore) graceLocked() time.Duration {
	if c.grace < 0 {
		return 0
	}
	if c.grace == 0 {
		return fidoGlobalTieGrace
	}
	return c.grace
}

func (c *fidoChallengeStore) nowLocked() time.Time {
	if c.now != nil {
		return c.now().UTC()
	}
	return time.Now().UTC()
}

func olderFidoChallenge(a, b *fidoChallenge) bool {
	if !a.expiresAt.Equal(b.expiresAt) {
		return a.expiresAt.Before(b.expiresAt)
	}
	return a.seq < b.seq
}

func (c *fidoChallengeStore) uniqueIDLocked(id string) string {
	for {
		_, inUnauth := c.unauth.chals[id]
		_, inAuthed := c.authed.chals[id]
		if !inUnauth && !inAuthed {
			return id
		}
		id = randomFidoID()
	}
}

func (c *fidoChallengeStore) insertUnauth(ch *fidoChallenge) (string, time.Duration, error) {
	id := randomFidoID()
	c.mu.Lock()
	defer c.mu.Unlock()
	c.initLocked()
	now := c.nowLocked()
	c.unauth.pruneExpired(now)

	for c.unauth.sourceCounts[ch.source] >= c.unauth.maxPerSource {
		if !c.unauth.evictOldestForSource(ch.source) {
			break
		}
	}
	grace := c.graceLocked()
	for len(c.unauth.chals) >= c.unauth.maxGlobal {
		victimID, victim, victimCount := c.unauth.heaviestSourceOldest()
		if victim == nil {
			break
		}
		if victimCount <= 1 && grace > 0 {
			if age := now.Sub(victim.createdAt); age < grace {
				return "", grace - age, errFidoChallengeBusy
			}
		}
		c.unauth.delete(victimID)
	}

	id = c.uniqueIDLocked(id)
	c.nextSeq++
	ch.id = id
	ch.seq = c.nextSeq
	ch.createdAt = now
	ch.expiresAt = now.Add(fidoChallengeTTL)
	c.unauth.chals[id] = ch
	c.unauth.sourceCounts[ch.source]++
	return id, 0, nil
}

func (c *fidoChallengeStore) insertAuthed(ch *fidoChallenge) string {
	id := randomFidoID()
	c.mu.Lock()
	defer c.mu.Unlock()
	c.initLocked()
	now := c.nowLocked()
	c.authed.pruneExpired(now)

	for c.authed.sourceCounts[ch.source] >= c.authed.maxPerSource {
		if !c.authed.evictOldestForSource(ch.source) {
			break
		}
	}
	for len(c.authed.chals) >= c.authed.maxGlobal {
		victimID, victim, _ := c.authed.heaviestSourceOldest()
		if victim == nil {
			break
		}
		c.authed.delete(victimID)
	}

	id = c.uniqueIDLocked(id)
	c.nextSeq++
	ch.id = id
	ch.seq = c.nextSeq
	ch.createdAt = now
	ch.expiresAt = now.Add(fidoChallengeTTL)
	c.authed.chals[id] = ch
	c.authed.sourceCounts[ch.source]++
	return id
}

func (c *fidoChallengeStore) consume(id, purpose string) (*fidoChallenge, error) {
	c.mu.Lock()
	now := c.nowLocked()
	ch, ok := c.unauth.chals[id]
	if ok {
		c.unauth.delete(id)
	} else if ch, ok = c.authed.chals[id]; ok {
		c.authed.delete(id)
	}
	c.mu.Unlock()
	if !ok {
		return nil, errors.New("unknown or already-used challenge")
	}
	if now.After(ch.expiresAt) {
		return nil, errors.New("challenge expired; try again")
	}
	if ch.purpose != purpose {
		return nil, errors.New("challenge purpose mismatch")
	}
	return ch, nil
}

func fidoSourceIP(ip string) string {
	return "ip:" + clientBucketKey(ip)
}

func fidoSourceUser(user string) string {
	return "user:" + strings.TrimSpace(user)
}

func writeChallengeBusy(w http.ResponseWriter, retryAfter time.Duration) {
	secs := int((retryAfter + time.Second - 1) / time.Second)
	if secs < 1 {
		secs = 1
	}
	w.Header().Set("Retry-After", strconv.Itoa(secs))
	writeError(w, http.StatusServiceUnavailable, errFidoChallengeBusy.Error())
}

func randomFidoID() string {
	b := make([]byte, 16)
	if _, err := rand.Read(b); err != nil {
		return hex.EncodeToString([]byte(time.Now().Format(time.RFC3339Nano)))
	}
	return hex.EncodeToString(b)
}

// issueFidoChallenge issues a challenge for an authenticated user ceremony
// ("vault-activate" or "enable-vault:*") in the dedicated authenticated pool.
func (s *Server) issueFidoChallenge(source, purpose, user, challengeB64, rpID, uv, prfSaltB64 string) string {
	return s.fidoChals.insertAuthed(&fidoChallenge{
		source:       source,
		purpose:      purpose,
		user:         user,
		challengeB64: challengeB64,
		rpID:         rpID,
		uv:           uv,
		prfSaltB64:   prfSaltB64,
	})
}

func (s *Server) consumeFidoChallenge(id, purpose string) (*fidoChallenge, error) {
	return s.fidoChals.consume(id, purpose)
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

// acquireAuthRateLimit atomically enforces both a generous total-request burst
// ceiling (300/5m, allowing shared-NAT logins while bounding unauthenticated
// flood traffic) and a strict failed-attempt budget (20/5m). Callers invoke the
// returned markSuccess() before writing HTTP 200 so successful steps refund
// their failure-budget slot and legitimate users are never locked out.
func (s *Server) acquireAuthRateLimit(w http.ResponseWriter, r *http.Request) (func(), bool) {
	ip := s.clientIP(r)
	if !s.authBurstLimit.allowAndRecord(ip) {
		writeError(w, http.StatusTooManyRequests, "too many attempts; try again later")
		return nil, false
	}
	ok, refund := s.authRateLimit.acquire(ip)
	if !ok {
		writeError(w, http.StatusTooManyRequests, "too many attempts; try again later")
		return nil, false
	}
	return refund, true
}

// handleAuthInviteInspect validates an unconsumed invite/bootstrap/enroll token
// without consuming it so /login can render the appropriate onboarding view.
func (s *Server) handleAuthInviteInspect(w http.ResponseWriter, r *http.Request) {
	markSuccess, ok := s.acquireAuthRateLimit(w, r)
	if !ok {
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
	switch tok.Purpose {
	case "bootstrap":
		if done, derr := s.firstRunComplete(r.Context()); derr != nil || done {
			if derr != nil {
				s.writeStoreError(w, derr)
				return
			}
			writeError(w, http.StatusUnauthorized, errFirstRunComplete)
			return
		}
	case "enroll":
		u, uerr := s.resolveEnrollTarget(r.Context(), tok.User)
		if uerr != nil {
			writeError(w, http.StatusUnauthorized, "this recovery link is for an account that does not exist")
			return
		}
		username = u.Username
	}
	resp := map[string]any{
		"valid":      true,
		"purpose":    tok.Purpose,
		"username":   username,
		"role":       tok.Role,
		"expires_at": tok.ExpiresAt,
	}
	if tok.Purpose == "invite" {
		if m, _, ok := s.resolveLiveInviteModel(r.Context(), tok.InvitedBy, tok.GrantedLLMModelID); ok {
			name := m.DisplayName
			if name == "" {
				name = m.ModelID
			}
			resp["has_default_model"] = true
			resp["default_model_name"] = name
		} else {
			resp["has_default_model"] = false
		}
		if vm, _, ok := s.resolveLiveInviteModel(r.Context(), tok.InvitedBy, tok.GrantedVisionLLMModelID); ok {
			vname := vm.DisplayName
			if vname == "" {
				vname = vm.ModelID
			}
			resp["default_vision_model_name"] = vname
		}
	}
	markSuccess()
	writeJSON(w, http.StatusOK, resp)
}

// --- Bootstrap / Invite / Recovery Enroll (FIDO registration first) ---------

type authBootstrapBeginRequest struct {
	Token    string `json:"token"`
	User     string `json:"user"`
	Username string `json:"username"`
	KeyName  string `json:"key_name"`
}

func (s *Server) handleAuthBootstrapBegin(w http.ResponseWriter, r *http.Request) {
	markSuccess, ok := s.acquireAuthRateLimit(w, r)
	if !ok {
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
		if code, err := s.checkNewUsername(r.Context(), username, ""); err != nil {
			writeError(w, code, err.Error())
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
		existing, uerr := s.resolveEnrollTarget(r.Context(), tok.User)
		if uerr != nil {
			if errors.Is(uerr, errUnknownEnrollTarget) {
				writeError(w, http.StatusUnauthorized, "this recovery link is for an account that does not exist")
				return
			}
			s.writeStoreError(w, uerr)
			return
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
		// A bootstrap token only ever creates the first admin. The server mints
		// one on every start while no passkey exists (and logs it), so leftover
		// tokens must not reach any account once setup is done; adding a passkey
		// to an existing account takes a recovery ("enroll") token instead.
		if done, derr := s.firstRunComplete(r.Context()); derr != nil || done {
			if derr != nil {
				s.writeStoreError(w, derr)
				return
			}
			writeError(w, http.StatusUnauthorized, errFirstRunComplete)
			return
		}
		// The first admin's account name: typed name first, else the token's
		// user, else RATCHET_OWNER_USER, else "owner". No passkey exists yet, so
		// there is nothing to exclude.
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
		// Like every other account, the first admin gets an opaque immutable ID,
		// so user IDs and usernames never share a namespace.
		targetUserID = randomFidoID() + randomFidoID()
		role = model.UserRoleAdmin
	}

	prfSalt, err := vault.GeneratePRFSalt()
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	rpID := s.resolveRPID(r)
	chalB64, opts, err := vault.BuildLoginRegistrationOptions(rpID, "Ratchet", targetUserID, prfSalt, exclude)
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	vault.SetUserName(opts, username)
	chalID, retryAfter, err := s.fidoChals.insertUnauth(&fidoChallenge{
		source:           fidoSourceIP(s.clientIP(r)),
		purpose:          "bootstrap-register",
		tokenPurpose:     tok.Purpose,
		tokenHash:        tok.TokenHash,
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
	})
	if err != nil {
		writeChallengeBusy(w, retryAfter)
		return
	}
	markSuccess()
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
	markSuccess, ok := s.acquireAuthRateLimit(w, r)
	if !ok {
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

	// Re-check what begin checked: a concurrent ceremony may have finished
	// first. Checking before consuming keeps a failed attempt from burning the
	// token.
	switch ch.tokenPurpose {
	case "bootstrap":
		if done, derr := s.firstRunComplete(r.Context()); derr != nil || done {
			if derr != nil {
				s.writeStoreError(w, derr)
				return
			}
			writeError(w, http.StatusConflict, errFirstRunComplete)
			return
		}
	case "invite":
		if _, uerr := s.deps.Store.GetUserByUsername(r.Context(), ch.username); uerr == nil {
			writeError(w, http.StatusConflict, "that username was just taken; choose another")
			return
		}
	}

	// Strictly single-use and bound to the exact token that began the ceremony:
	// verify tokenHash before consuming so a swapped token cannot burn another
	// pending invite/bootstrap token.
	tokHash := auth.HashToken(req.Token)
	if ch.tokenHash != "" && ch.tokenHash != tokHash {
		writeError(w, http.StatusUnauthorized, "token does not match this registration")
		return
	}
	consumedTok, err := s.deps.Store.ConsumeBootstrapToken(r.Context(), tokHash, time.Now().UTC())
	if err != nil {
		writeError(w, http.StatusUnauthorized, "invalid or already-used invite or bootstrap token")
		return
	}
	if consumedTok.Purpose != ch.tokenPurpose {
		writeError(w, http.StatusUnauthorized, "token does not match this registration")
		return
	}
	// releaseToken hands the token back when nothing was enrolled with it.
	releaseToken := func() {
		if consumedTok.ConsumedAt != nil {
			_ = s.deps.Store.ReleaseBootstrapToken(r.Context(), tokHash, *consumedTok.ConsumedAt)
		}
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
			releaseToken()
			writeError(w, http.StatusConflict, "that username was just taken; choose another")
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
	var saved model.WebAuthnCredential
	stored := false
	if setupVault && strings.TrimSpace(req.PRFOutput) != "" {
		if cfg, wrapped, rk, verr := newFirstVaultSlot(userID, cred, req.PRFOutput); verr == nil {
			withSlot := cred
			withSlot.WrappedKey = wrapped
			// Vault and passkey are stored in one transaction that fails if a
			// concurrent enrollment created the Vault first; then this passkey
			// is stored login-only instead of overwriting that Vault.
			sv, cerr := s.deps.Store.CreateVaultWithCredential(r.Context(), cfg, withSlot)
			switch {
			case cerr == nil:
				saved, recoveryKey, stored = sv, rk, true
			case errors.Is(cerr, store.ErrVaultExists):
				setupVault = false
			default:
				writeError(w, http.StatusBadRequest, cerr.Error())
				return
			}
		}
	}

	if !stored {
		var err error
		saved, err = s.deps.Store.CreateWebAuthnCredential(r.Context(), cred)
		if err != nil {
			writeError(w, http.StatusBadRequest, err.Error())
			return
		}
	}
	if consumedTok.Purpose == "bootstrap" {
		// The first admin exists: every other bootstrap token (one is minted
		// and logged on each start until now) is dead, so remove them.
		s.revokeBootstrapTokens(r.Context())
	} else if consumedTok.Purpose == "invite" {
		s.applyInviteLLMGrants(r.Context(), consumedTok, userID)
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
				"challenge_id": s.issueFidoChallenge(fidoSourceUser(userID), "vault-activate", userID, chalB64, ch.rpID, saved.UserVerification, ch.prfSaltB64),
				"public_key":   opts,
			}
		}
	}
	markSuccess()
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
		writeError(w, http.StatusBadRequest, "Your security key or passkey did not return a WebAuthn PRF output; it may not support WebAuthn PRF (FIDO2 hmac-secret). You can still sign in, and set up the Vault later by adding a PRF-capable security key or passkey under Security.")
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
	recoveryKey, err := s.initVaultForCredential(r.Context(), user, stored, req.PRFOutput)
	if err != nil {
		s.writeInitVaultError(w, err)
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
	markSuccess, ok := s.acquireAuthRateLimit(w, r)
	if !ok {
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
		allowCreds = s.usernameLoginCredentials(r.Context(), uname)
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
	chalID, retryAfter, err := s.fidoChals.insertUnauth(&fidoChallenge{
		source:       fidoSourceIP(s.clientIP(r)),
		purpose:      "login",
		challengeB64: chalB64,
		rpID:         rpID,
		uv:           "required",
	})
	if err != nil {
		writeChallengeBusy(w, retryAfter)
		return
	}
	markSuccess()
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
	markSuccess, ok := s.acquireAuthRateLimit(w, r)
	if !ok {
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
	markSuccess()
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "user": stored.User})
}

// --- Session management (authenticated) -------------------------------------

func (s *Server) handleAuthLogout(w http.ResponseWriter, r *http.Request) {
	if sessionID := auth.SessionIDFromContext(r.Context()); sessionID != "" {
		_ = s.deps.Store.DeleteAuthSession(r.Context(), sessionID, s.deps.UserFromContext(r.Context()))
	}
	// Previews opened under this login end with it.
	s.RevalidatePreviewSessions(r.Context())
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
	s.RevalidatePreviewSessions(r.Context())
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

// errFirstRunComplete is returned for a bootstrap token used after the first
// admin passkey exists.
const errFirstRunComplete = "first-run setup is already complete; ask an admin for a recovery link, or run `ratchet auth bootstrap` (`just bootstrap`) on the host"

// firstRunComplete reports whether any login passkey exists, after which
// bootstrap tokens are no longer accepted.
func (s *Server) firstRunComplete(ctx context.Context) (bool, error) {
	n, err := s.deps.Store.CountLoginCredentials(ctx)
	return n > 0, err
}

var errUnknownEnrollTarget = errors.New("recovery token names an unknown account")

// resolveEnrollTarget finds the existing account a recovery ("enroll") token is
// bound to, by immutable user ID or else by username. A database from before
// the users table existed has login passkeys but no user rows yet; only while
// that is the case is a token naming its sole legacy owner accepted. Any other
// unknown name is rejected rather than guessed.
func (s *Server) resolveEnrollTarget(ctx context.Context, tokUser string) (model.User, error) {
	tokUser = strings.TrimSpace(tokUser)
	if tokUser == "" {
		return model.User{}, errUnknownEnrollTarget
	}
	if u, err := s.deps.Store.GetUser(ctx, tokUser); err == nil {
		return u, nil
	}
	if u, err := s.deps.Store.GetUserByUsername(ctx, tokUser); err == nil {
		return u, nil
	}
	n, err := s.deps.Store.CountUsers(ctx)
	if err != nil {
		return model.User{}, err
	}
	if n == 0 {
		owner, err := s.deps.Store.GetLoginOwnerUser(ctx)
		if err != nil {
			return model.User{}, err
		}
		if owner != "" && owner == tokUser {
			return model.User{ID: owner, Username: owner, Role: model.UserRoleAdmin}, nil
		}
	}
	return model.User{}, errUnknownEnrollTarget
}

// usernameLoginCredentials returns allowCredentials for a username-first login.
// An unknown or disabled username gets stable decoy credential IDs instead of
// an empty list, so the response does not reveal whether the account exists.
// Transports are omitted for real credentials too so both look alike.
func (s *Server) usernameLoginCredentials(ctx context.Context, uname string) []model.WebAuthnCredential {
	u, err := s.deps.Store.GetUserByUsername(ctx, uname)
	if err != nil {
		u, err = s.deps.Store.GetUser(ctx, uname)
	}
	if err == nil && !u.Disabled {
		if creds, lerr := s.deps.Store.ListLoginCredentialsForUser(ctx, u.ID); lerr == nil && len(creds) > 0 {
			out := make([]model.WebAuthnCredential, len(creds))
			for i, c := range creds {
				out[i] = model.WebAuthnCredential{CredentialIDB64: c.CredentialIDB64}
			}
			return out
		}
	}
	return s.decoyLoginCredentials(uname)
}

// decoyLoginCredentials derives one or two 64-byte credential IDs (the length
// of a non-resident YubiKey credential ID) from HMAC(key, username). The key is
// kept in the data directory so the decoys stay the same across restarts.
func (s *Server) decoyLoginCredentials(uname string) []model.WebAuthnCredential {
	key := s.loginDecoySecret()
	norm := strings.ToLower(strings.TrimSpace(uname))
	mac := func(parts ...string) []byte {
		h := hmac.New(sha256.New, key)
		for _, p := range parts {
			h.Write([]byte(p))
			h.Write([]byte{0})
		}
		return h.Sum(nil)
	}
	count := 1 + int(mac("ratchet-login-decoy-count", norm)[0]%2)
	out := make([]model.WebAuthnCredential, 0, count)
	for i := 0; i < count; i++ {
		idx := strconv.Itoa(i)
		id := append(mac("ratchet-login-decoy-id", norm, idx, "a"), mac("ratchet-login-decoy-id", norm, idx, "b")...)
		out = append(out, model.WebAuthnCredential{CredentialIDB64: base64.RawURLEncoding.EncodeToString(id)})
	}
	return out
}

// loginDecoySecret loads (or creates, 0600) <data dir>/auth/login-decoy.key,
// falling back to a per-process random key when the data dir is unusable.
func (s *Server) loginDecoySecret() []byte {
	s.loginDecoyOnce.Do(func() {
		if dir := strings.TrimSpace(s.deps.Cfg.DataDir); dir != "" {
			path := filepath.Join(dir, "auth", "login-decoy.key")
			if b, err := os.ReadFile(path); err == nil && len(b) == 32 {
				s.loginDecoyKey = b
				return
			}
			key := make([]byte, 32)
			if _, err := rand.Read(key); err == nil {
				if os.MkdirAll(filepath.Dir(path), 0o700) == nil && os.WriteFile(path, key, 0o600) == nil {
					s.loginDecoyKey = key
					return
				}
			}
		}
		key := make([]byte, 32)
		_, _ = rand.Read(key)
		s.loginDecoyKey = key
	})
	return s.loginDecoyKey
}

// revokeBootstrapTokens deletes every pending first-run bootstrap token. Called
// once the first admin passkey exists, after which they cannot be used.
func (s *Server) revokeBootstrapTokens(ctx context.Context) {
	pending, err := s.deps.Store.ListPendingBootstrapTokens(ctx, time.Now().UTC())
	if err != nil {
		return
	}
	for _, t := range pending {
		if t.Purpose == "bootstrap" {
			_ = s.deps.Store.DeleteBootstrapToken(ctx, t.ID)
		}
	}
}

// reservedUsernames cannot be taken by invitees or renames, so nobody can pose
// as the operator or a system identity. The first admin may still choose one.
var reservedUsernames = map[string]bool{
	"admin": true, "administrator": true, "root": true, "system": true,
	"support": true, "security": true, "ratchet": true, "owner": true,
	"superuser": true, "sysadmin": true, "staff": true, "help": true,
	"abuse": true, "postmaster": true, "webmaster": true, "hostmaster": true,
	"noreply": true, "no-reply": true, "nobody": true, "everyone": true,
	"all": true, "here": true, "channel": true,
}

// checkNewUsername validates a username being newly claimed by an invitee or
// an admin rename (selfID is the account being renamed, "" for a new one). It
// returns the HTTP status to use on failure. A username must follow the account
// name rules, must not be reserved, and must not equal another account's
// username or immutable user ID: lookups accept either, so overlap would let
// one account shadow another.
func (s *Server) checkNewUsername(ctx context.Context, username, selfID string) (int, error) {
	if err := validateAccountName(username); err != nil {
		return http.StatusBadRequest, err
	}
	if u, err := s.deps.Store.GetUserByUsername(ctx, username); err == nil && u.ID != selfID {
		return http.StatusConflict, errors.New("that username is already taken; choose another")
	}
	if u, err := s.deps.Store.GetUser(ctx, username); err == nil && u.ID != selfID {
		return http.StatusConflict, errors.New("that username is already taken; choose another")
	}
	if reservedUsernames[strings.ToLower(username)] {
		return http.StatusBadRequest, fmt.Errorf("the username %q is reserved; choose another", username)
	}
	return 0, nil
}
