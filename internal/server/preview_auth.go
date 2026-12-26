package server

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"path"
	"strings"
	"sync"
	"time"

	"github.com/EnigmaCurry/ratchet/internal/auth"
	"github.com/EnigmaCurry/ratchet/internal/model"
)

// Preview authentication.
//
// The main session cookie is host-only on the Ratchet origin and is never
// sent to, or accepted by, a preview hostname. Instead the main app mints a
// single-use ticket for one Pod and port, and the preview hostname exchanges
// it (at /__ratchet_preview/enter) for a preview session with its own cookie.
// Every proxied request then re-checks that the login the session was opened
// under is still valid.

const (
	// Two cookie names, one per mode. When the preview domain is a sibling
	// subdomain of Ratchet (same site), a framed preview and a preview tab
	// share one cookie partition, and a single name would collide.
	previewCookieIframe = "__Host-ratchet-preview"
	previewCookieTab    = "__Host-ratchet-preview-tab"

	previewModeIframe = "iframe"
	previewModeTab    = "tab"

	previewTicketTTL = 30 * time.Second
	// previewMaxTicketsPerUser bounds unredeemed tickets, which only pile up
	// if a client mints them without ever loading the URL.
	previewMaxTicketsPerUser = 64
	// previewKeepaliveTTL is how long a session lasts after the main app's
	// last keepalive in proxy and dev modes, which have no login session row
	// to check.
	previewKeepaliveTTL = 5 * time.Minute
	// previewIdleTTL drops sessions nothing has used for a day, in every mode.
	previewIdleTTL = 24 * time.Hour
	// previewSweepInterval is how often open sessions are re-validated, so a
	// login that expires or is revoked ends previews that are sitting idle
	// with a WebSocket or stream open.
	previewSweepInterval = 30 * time.Second
)

// previewAuthStore is the store lookup fido mode needs to check a login.
type previewAuthStore interface {
	GetAuthSession(ctx context.Context, id string) (model.AuthSession, error)
}

type previewTicket struct {
	userID        string
	authSessionID string
	podID         string
	port          int
	mode          string
	mainOrigin    string
	expires       time.Time
}

type previewSession struct {
	userID        string
	authSessionID string // "" outside fido mode
	podID         string
	port          int
	mode          string
	// mainOrigin is the Ratchet origin the ticket was minted on: the only
	// origin allowed to frame this preview.
	mainOrigin string
	lastUsed   time.Time
	// keepaliveUntil bounds the session in proxy and dev modes.
	keepaliveUntil time.Time
}

// previewAuth holds tickets and sessions in memory, keyed by the SHA-256 of
// their secret. A restart drops them all; the app mints a new ticket on the
// next load.
type previewAuth struct {
	mu       sync.Mutex
	now      func() time.Time
	tickets  map[string]*previewTicket
	sessions map[string]*previewSession
	sweeping bool
}

func newPreviewAuth() *previewAuth {
	return &previewAuth{
		now:      time.Now,
		tickets:  map[string]*previewTicket{},
		sessions: map[string]*previewSession{},
	}
}

// mintTicket stores a ticket and returns its secret.
func (a *previewAuth) mintTicket(t previewTicket) (string, error) {
	raw, hash, err := auth.GenerateToken()
	if err != nil {
		return "", err
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	now := a.now()
	outstanding := 0
	for h, old := range a.tickets {
		if !now.Before(old.expires) {
			delete(a.tickets, h)
		} else if old.userID == t.userID {
			outstanding++
		}
	}
	if outstanding >= previewMaxTicketsPerUser {
		return "", errors.New("too many pending preview tickets")
	}
	t.expires = now.Add(previewTicketTTL)
	a.tickets[hash] = &t
	return raw, nil
}

// redeemTicket consumes a ticket. It is gone after the first call whether or
// not it turns out to be usable, so a ticket can never be presented twice.
func (a *previewAuth) redeemTicket(raw string) (previewTicket, bool) {
	if raw == "" {
		return previewTicket{}, false
	}
	hash := auth.HashToken(raw)
	a.mu.Lock()
	defer a.mu.Unlock()
	t, ok := a.tickets[hash]
	if !ok {
		return previewTicket{}, false
	}
	delete(a.tickets, hash)
	if !a.now().Before(t.expires) {
		return previewTicket{}, false
	}
	return *t, true
}

// createSession turns a redeemed ticket into a session and returns the cookie
// value. It replaces any session for the same login, Pod, port and mode: that
// one lived in the same cookie jar under the same name, so the browser has
// just overwritten its cookie and nothing can present it again.
func (a *previewAuth) createSession(t previewTicket) (string, error) {
	raw, hash, err := auth.GenerateToken()
	if err != nil {
		return "", err
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	now := a.now()
	for h, old := range a.sessions {
		if old.userID == t.userID && old.authSessionID == t.authSessionID && old.podID == t.podID && old.port == t.port && old.mode == t.mode {
			delete(a.sessions, h)
		}
	}
	a.sessions[hash] = &previewSession{
		userID:         t.userID,
		authSessionID:  t.authSessionID,
		podID:          t.podID,
		port:           t.port,
		mode:           t.mode,
		mainOrigin:     t.mainOrigin,
		lastUsed:       now,
		keepaliveUntil: now.Add(previewKeepaliveTTL),
	}
	return raw, nil
}

// lookup returns a copy of the session for a cookie value and marks it used.
func (a *previewAuth) lookup(raw string) (previewSession, string, bool) {
	if raw == "" {
		return previewSession{}, "", false
	}
	hash := auth.HashToken(raw)
	a.mu.Lock()
	defer a.mu.Unlock()
	s, ok := a.sessions[hash]
	if !ok {
		return previewSession{}, "", false
	}
	now := a.now()
	if now.Sub(s.lastUsed) > previewIdleTTL {
		delete(a.sessions, hash)
		return previewSession{}, "", false
	}
	s.lastUsed = now
	return *s, hash, true
}

func (a *previewAuth) drop(hash string) {
	a.mu.Lock()
	defer a.mu.Unlock()
	delete(a.sessions, hash)
}

// keepalive extends the user's sessions for a Pod and reports how many.
func (a *previewAuth) keepalive(userID, podID string) int {
	a.mu.Lock()
	defer a.mu.Unlock()
	until := a.now().Add(previewKeepaliveTTL)
	n := 0
	for _, s := range a.sessions {
		if s.userID == userID && s.podID == podID {
			s.keepaliveUntil = until
			n++
		}
	}
	return n
}

// dropPod removes every session and pending ticket for a Pod.
func (a *previewAuth) dropPod(podID string) {
	a.mu.Lock()
	defer a.mu.Unlock()
	for h, s := range a.sessions {
		if s.podID == podID {
			delete(a.sessions, h)
		}
	}
	for h, t := range a.tickets {
		if t.podID == podID {
			delete(a.tickets, h)
		}
	}
}

func (a *previewAuth) timeNow() time.Time {
	a.mu.Lock()
	fn := a.now
	a.mu.Unlock()
	return fn()
}

func (a *previewAuth) snapshot() map[string]previewSession {
	a.mu.Lock()
	defer a.mu.Unlock()
	out := make(map[string]previewSession, len(a.sessions))
	for h, s := range a.sessions {
		out[h] = *s
	}
	return out
}

// sessionValid reports whether the login a session was opened under still
// holds, and its user still owns the Pod. It is the whole of "only while
// logged in": it runs on every proxied request and on every sweep.
func (p *previewProxy) sessionValid(ctx context.Context, sess previewSession) bool {
	now := p.auth.timeNow()
	if now.Sub(sess.lastUsed) > previewIdleTTL {
		return false
	}
	if p.s.deps.Cfg.EffectiveAuthMode() == "fido" {
		as, ok := p.s.deps.Store.(previewAuthStore)
		if !ok || sess.authSessionID == "" {
			return false
		}
		login, err := as.GetAuthSession(ctx, sess.authSessionID)
		if err != nil || login.User != sess.userID || !now.Before(login.ExpiresAt) {
			return false
		}
	} else if !now.Before(sess.keepaliveUntil) {
		return false
	}
	u, err := p.s.deps.Store.GetUser(ctx, sess.userID)
	if err != nil || u.Disabled {
		return false
	}
	allowed, err := p.s.deps.Store.CheckPodAccess(ctx, sess.userID, sess.podID, model.PodRoleOwner)
	return err == nil && allowed
}

// authenticate finds a valid preview session on the request for exactly this
// Pod and port. Either cookie will do; when both are valid (the same-site
// layout sends both) the iframe session wins.
//
// The request is registered in openRequests before its user is checked, as in admitRequest,
// which preview hosts never reach: a tunnel that is opened after the user's were closed is
// found by nobody. It goes on with ctx, and the caller calls done.
func (p *previewProxy) authenticate(r *http.Request, pod model.Pod, port int) (_ previewSession, ctx context.Context, done func(), ok bool) {
	for _, name := range []string{previewCookieIframe, previewCookieTab} {
		c, err := r.Cookie(name)
		if err != nil {
			continue
		}
		sess, hash, ok := p.auth.lookup(c.Value)
		if !ok || sess.podID != pod.ID || sess.port != port {
			continue
		}
		ctx, done := p.s.openRequests.begin(r.Context(), sess.userID)
		if !p.sessionValid(ctx, sess) {
			done()
			p.auth.drop(hash)
			continue
		}
		return sess, ctx, done, true
	}
	return previewSession{}, nil, nil, false
}

func (p *previewProxy) podLockedOrMissing(ctx context.Context, podID string) bool {
	if p.s == nil || p.s.deps.Store == nil {
		return true
	}
	pod, err := p.s.deps.Store.GetPod(ctx, podID)
	if err != nil {
		return true
	}
	return p.s.isPodLocked(pod)
}

// revalidate re-checks every open session and ends the ones whose login has
// gone or whose Pod has locked or been deleted: the session is dropped and
// every tunnel into its Pod is closed, so WebSockets and streams end too. A
// Pod's tunnels are shared by all of its sessions, so a session that is still
// valid simply reconnects.
func (p *previewProxy) revalidate(ctx context.Context) {
	closePods := map[string]bool{}
	lockedPods := map[string]bool{}
	for hash, sess := range p.auth.snapshot() {
		locked, checked := lockedPods[sess.podID]
		if !checked {
			locked = p.podLockedOrMissing(ctx, sess.podID)
			lockedPods[sess.podID] = locked
		}
		if locked || !p.sessionValid(ctx, sess) {
			p.auth.drop(hash)
			closePods[sess.podID] = true
		}
	}
	for podID, locked := range lockedPods {
		if locked {
			p.auth.dropPod(podID)
		}
	}
	for podID := range closePods {
		p.tunnels.closePod(podID)
	}
}

// startSweeper runs revalidate periodically for as long as any session
// exists, then exits. createSession's caller starts it.
func (p *previewProxy) startSweeper() {
	p.auth.mu.Lock()
	if p.auth.sweeping {
		p.auth.mu.Unlock()
		return
	}
	p.auth.sweeping = true
	p.auth.mu.Unlock()
	go func() {
		ticker := time.NewTicker(previewSweepInterval)
		defer ticker.Stop()
		for range ticker.C {
			p.revalidate(context.Background())
			p.auth.mu.Lock()
			if len(p.auth.sessions) == 0 {
				p.auth.sweeping = false
				p.auth.mu.Unlock()
				return
			}
			p.auth.mu.Unlock()
		}
	}()
}

// validPreviewPath reports whether path is safe to redirect to on a preview
// hostname: a same-host absolute path and nothing else. "//host" and "/\host"
// are read by browsers as another host, and control characters have no
// business in a Location header.
func validPreviewPath(path string) bool {
	if !strings.HasPrefix(path, "/") || strings.HasPrefix(path, "//") {
		return false
	}
	for _, c := range path {
		if c == '\\' || c < 0x20 || c == 0x7f {
			return false
		}
	}
	u, err := url.Parse(path)
	return err == nil && u.Scheme == "" && u.Host == ""
}

// isPreviewReservedPath reports whether raw resolves (after percent-decoding
// and dot-segment cleaning of its URL path) into /__ratchet_preview/.
func isPreviewReservedPath(raw string) bool {
	u, err := url.Parse(raw)
	if err != nil {
		return true
	}
	clean := path.Clean(u.Path)
	if strings.HasPrefix(clean, previewReservedPrefix) {
		return true
	}
	reservedRoot := strings.TrimSuffix(previewReservedPrefix, "/")
	if clean == reservedRoot &&
		(strings.HasSuffix(u.Path, "/") || strings.HasSuffix(u.Path, "/.") || strings.HasSuffix(u.Path, "/..")) {
		return true
	}
	return false
}

func redirectPreviewEnter(w http.ResponseWriter, r *http.Request, next, mainOrigin string) {
	h := w.Header()
	rewritePreviewFraming(h, mainOrigin)
	h.Set("Cache-Control", "no-store")
	h.Set("Referrer-Policy", "no-referrer")
	beforeFrag, frag, hasFrag := strings.Cut(next, "#")
	if !hasFrag {
		http.Redirect(w, r, next, http.StatusSeeOther)
		return
	}
	rawPath, rawQuery, hasQuery := strings.Cut(beforeFrag, "?")
	trailing := strings.HasSuffix(rawPath, "/")
	cleaned := path.Clean(rawPath)
	if trailing && !strings.HasSuffix(cleaned, "/") {
		cleaned += "/"
	}
	loc := cleaned
	if hasQuery {
		loc += "?" + rawQuery
	}
	loc += "#" + frag
	for i := 0; i < len(loc); i++ {
		if loc[i] >= 0x80 {
			var b strings.Builder
			b.Grow(len(loc) + 16)
			for j := 0; j < len(loc); j++ {
				if loc[j] >= 0x80 {
					fmt.Fprintf(&b, "%%%02X", loc[j])
				} else {
					b.WriteByte(loc[j])
				}
			}
			loc = b.String()
			break
		}
	}
	h.Set("Location", loc)
	if r.Method == http.MethodGet || r.Method == http.MethodHead {
		h.Set("Content-Type", "text/html; charset=utf-8")
	}
	w.WriteHeader(http.StatusSeeOther)
}

// serveEnter handles /__ratchet_preview/enter: it redeems a ticket for this
// hostname's Pod and port, sets the preview cookie and redirects into the
// preview. If the ticket is already spent, missing, or expired (for example
// when a browser reloads an iframe whose src still points at the enter URL),
// an existing valid preview session cookie for this exact Pod and port also
// redirects into next.
func (p *previewProxy) serveEnter(w http.ResponseWriter, r *http.Request, pod model.Pod, target previewTarget) {
	q := r.URL.Query()
	next := q.Get("next")
	if next == "" {
		next = "/"
	}
	validNext := validPreviewPath(next) && !isPreviewReservedPath(next)
	ticket, ok := p.auth.redeemTicket(q.Get("t"))
	if !ok {
		if !validNext {
			p.writeError(w, r, http.StatusForbidden, "auth_required", "Sign-in required", "Open this preview from Ratchet.", false)
			return
		}
		sess, _, done, authed := p.authenticate(r, pod, target.port)
		if !authed {
			p.writeError(w, r, http.StatusForbidden, "auth_required", "Sign-in required", "Open this preview from Ratchet.", false)
			return
		}
		defer done()
		if p.s.isPodLocked(pod) {
			p.auth.dropPod(pod.ID)
			p.tunnels.closePod(pod.ID)
			p.writeError(w, r, http.StatusLocked, "pod_locked", "Pod is locked", "Unlock this Pod in Ratchet to preview it.", false)
			return
		}
		redirectPreviewEnter(w, r, next, sess.mainOrigin)
		return
	}
	// The ticket is spent either way. It must have been minted for exactly
	// this hostname's Pod and port, and next must stay on this host.
	if ticket.podID != pod.ID || ticket.port != target.port || !validNext {
		p.writeError(w, r, http.StatusForbidden, "auth_required", "Sign-in required", "Open this preview from Ratchet.", false)
		return
	}
	now := p.auth.timeNow()
	sess := previewSession{userID: ticket.userID, authSessionID: ticket.authSessionID, podID: ticket.podID, lastUsed: now, keepaliveUntil: now.Add(previewKeepaliveTTL)}
	if !p.sessionValid(r.Context(), sess) {
		p.writeError(w, r, http.StatusForbidden, "auth_required", "Sign-in required", "Open this preview from Ratchet.", false)
		return
	}
	if p.s.isPodLocked(pod) {
		p.auth.dropPod(pod.ID)
		p.tunnels.closePod(pod.ID)
		p.writeError(w, r, http.StatusLocked, "pod_locked", "Pod is locked", "Unlock this Pod in Ratchet to preview it.", false)
		return
	}
	raw, err := p.auth.createSession(ticket)
	if err != nil {
		p.writeError(w, r, http.StatusInternalServerError, "error", "Preview error", "Could not start this preview.", false)
		return
	}
	p.startSweeper()

	cookie := &http.Cookie{Value: raw, Path: "/", HttpOnly: true, Secure: true}
	if ticket.mode == previewModeTab {
		// A top-level tab is first-party. Lax keeps the cookie off
		// cross-site POSTs to a preview URL that leaked.
		cookie.Name = previewCookieTab
		cookie.SameSite = http.SameSiteLaxMode
	} else {
		// A framed preview is a third-party context when the preview domain
		// is a different site, so the cookie needs SameSite=None, and
		// Partitioned to be kept at all once third-party cookies are blocked.
		cookie.Name = previewCookieIframe
		cookie.SameSite = http.SameSiteNoneMode
		cookie.Partitioned = true
	}
	http.SetCookie(w, cookie)
	redirectPreviewEnter(w, r, next, ticket.mainOrigin)
}

type previewSessionRequest struct {
	Port int    `json:"port"`
	Path string `json:"path"`
	Mode string `json:"mode"`
}

// handleCreatePodPreviewSession mints a ticket for one Pod port and returns
// the URL that redeems it. Owner only; the authed mux applies the CSRF guard.
func (s *Server) handleCreatePodPreviewSession(w http.ResponseWriter, r *http.Request) {
	pod, u, ok := s.requirePodAccess(w, r, r.PathValue("podID"), model.PodRoleOwner)
	if !ok {
		return
	}
	if s.preview == nil || s.preview.store == nil || s.preview.sandbox == nil {
		writeError(w, http.StatusNotFound, "preview is not enabled")
		return
	}
	// Owner only, with no admin fallback: requirePodAccess lets an admin
	// reach a legacy ownerless Pod, but a preview runs that Pod's code in
	// the caller's browser.
	if allowed, err := s.deps.Store.CheckPodAccess(r.Context(), u.ID, pod.ID, model.PodRoleOwner); err != nil || !allowed {
		writeError(w, http.StatusNotFound, "not found")
		return
	}
	var req previewSessionRequest
	if err := decodeJSON(r, &req); err != nil {
		writeError(w, http.StatusBadRequest, "invalid JSON body")
		return
	}
	if req.Port < 1 || req.Port > 65535 {
		writeError(w, http.StatusBadRequest, "port must be between 1 and 65535")
		return
	}
	if s.isPodInternalCDPPort(pod, req.Port) {
		writeError(w, http.StatusBadRequest, "port cannot target the internal CDP debugging endpoint")
		return
	}
	if req.Path == "" {
		req.Path = "/"
	}
	if !validPreviewPath(req.Path) || isPreviewReservedPath(req.Path) {
		writeError(w, http.StatusBadRequest, "path must be an absolute path on the preview host")
		return
	}
	switch req.Mode {
	case "":
		req.Mode = previewModeIframe
	case previewModeIframe, previewModeTab:
	default:
		writeError(w, http.StatusBadRequest, `mode must be "iframe" or "tab"`)
		return
	}
	if s.isPodLocked(pod) {
		s.ClosePodPreviewTunnels(pod.ID)
		s.ClosePodCDPSessions(pod.ID)
		writeJSON(w, http.StatusLocked, map[string]any{"error": "Pod is locked", "code": "pod_locked"})
		return
	}
	authSessionID := auth.SessionIDFromContext(r.Context())
	if s.deps.Cfg.EffectiveAuthMode() == "fido" && authSessionID == "" {
		writeError(w, http.StatusUnauthorized, "unauthorized")
		return
	}
	key, err := s.preview.store.EnsurePodPreviewKey(r.Context(), pod.ID)
	if err != nil {
		s.writeStoreError(w, err)
		return
	}
	mainOrigin := s.expectedOrigin(r)
	raw, err := s.preview.auth.mintTicket(previewTicket{
		userID:        u.ID,
		authSessionID: authSessionID,
		podID:         pod.ID,
		port:          req.Port,
		mode:          req.Mode,
		mainOrigin:    mainOrigin,
	})
	if err != nil {
		writeError(w, http.StatusTooManyRequests, err.Error())
		return
	}
	origin := s.preview.originFor(mainOrigin, previewTarget{key: key, port: req.Port})
	writeJSON(w, http.StatusOK, map[string]any{
		"url":        origin + previewReservedPrefix + "enter?t=" + url.QueryEscape(raw) + "&next=" + url.QueryEscape(req.Path),
		"origin":     origin,
		"mode":       req.Mode,
		"expires_in": int(previewTicketTTL / time.Second),
	})
}

// handlePodPreviewKeepalive extends the caller's preview sessions for a Pod.
// The app calls it every minute while a preview is open. Proxy and dev modes
// depend on it; in fido mode the login session is checked directly and this
// is harmless.
func (s *Server) handlePodPreviewKeepalive(w http.ResponseWriter, r *http.Request) {
	pod, u, ok := s.requirePodAccess(w, r, r.PathValue("podID"), model.PodRoleOwner)
	if !ok {
		return
	}
	if s.preview == nil {
		writeError(w, http.StatusNotFound, "preview is not enabled")
		return
	}
	if s.isPodLocked(pod) {
		s.ClosePodPreviewTunnels(pod.ID)
		s.ClosePodCDPSessions(pod.ID)
		writeJSON(w, http.StatusLocked, map[string]any{"error": "Pod is locked", "code": "pod_locked"})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "sessions": s.preview.auth.keepalive(u.ID, pod.ID)})
}

// RevalidatePreviewSessions re-checks every open preview session at once.
// Call it after anything that ends a login (logout, session deletion, an
// admin revoking or disabling a user) so previews end immediately rather
// than at the next sweep.
func (s *Server) RevalidatePreviewSessions(ctx context.Context) {
	if s.preview != nil {
		s.preview.revalidate(ctx)
	}
	if s.previewCDP != nil {
		s.previewCDP.revalidate(ctx)
	}
}
