package server

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"html"
	"io"
	"log"
	"net"
	"net/http"
	"net/http/httputil"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/EnigmaCurry/ratchet/internal/auth"
	"github.com/EnigmaCurry/ratchet/internal/model"
	"github.com/EnigmaCurry/ratchet/internal/sandbox"
	"github.com/EnigmaCurry/ratchet/internal/store"
)

// Pod Preview: an owner-only HTTP proxy into a Pod, served on its own domain.
//
// Each Pod and port has its own hostname, <port>-<preview key>.<preview
// domain>, so every target is a separate browser origin: a page served by one
// Pod cannot read another Pod's preview, and none of them shares an origin
// with Ratchet itself. Requests for a preview hostname never reach the main
// mux, and the main host never proxies.

const (
	// previewReservedPrefix is never proxied to the Pod. It is reserved for
	// the preview host's own endpoints.
	previewReservedPrefix = "/__ratchet_preview/"
	// previewMaxTunnelsPerPod caps a Pod's concurrent exec tunnels across all
	// of its ports, bounding how many relay processes a preview can start.
	previewMaxTunnelsPerPod = 32
	// previewMaxConnsPerTarget makes requests to one Pod port queue for a
	// connection rather than fail when a page asks for many assets at once.
	previewMaxConnsPerTarget = 16
	// previewTunnelHostSuffix marks the transport's internal addresses. It is
	// never resolved: the dialer reads the Pod's preview key back out of it.
	previewTunnelHostSuffix = ".pod.invalid"
)

var (
	errPreviewTooManyTunnels = errors.New("preview: too many open connections to this pod")
	errPreviewTunnelClosed   = errors.New("preview: pod preview closed during dial")
)

// previewSandbox is the slice of SandboxManager the preview proxy needs.
// *sandbox.SandboxManager implements it; s.deps.Sandbox is type-asserted to it
// (same pattern as sshSandbox).
type previewSandbox interface {
	DialPodPort(ctx context.Context, pod model.Pod, port int) (net.Conn, error)
}

// previewStore is the slice of the store the preview proxy needs beyond
// model.Store. *store.SQLiteStore implements it.
type previewStore interface {
	EnsurePodPreviewKey(ctx context.Context, podID string) (string, error)
	GetPodByPreviewKey(ctx context.Context, key string) (model.Pod, error)
}

// previewTarget is the Pod and port a preview hostname names.
type previewTarget struct {
	key  string
	port int
}

// tunnelAuthority is the transport-internal address for the target. Go's
// http.Transport pools idle connections by this value, so it must identify the
// Pod as well as the port: a pool keyed on "localhost:<port>" would hand one
// Pod's idle tunnel to a request for another Pod.
func (t previewTarget) tunnelAuthority() string {
	return t.key + previewTunnelHostSuffix + ":" + strconv.Itoa(t.port)
}

// upstreamHost is the Host header the Pod's server sees. Dev servers such as
// Vite reject hosts they do not know, and all of them accept localhost.
func (t previewTarget) upstreamHost() string {
	return "localhost:" + strconv.Itoa(t.port)
}

// parsePreviewHost splits a normalized (lowercase, no port) request host into
// its target. isPreview reports whether the host belongs to the preview
// domain at all; ok reports whether it also names a well-formed target.
func parsePreviewHost(host, domain string) (target previewTarget, isPreview, ok bool) {
	if domain == "" {
		return previewTarget{}, false, false
	}
	host = strings.TrimRight(host, ".")
	if host == domain {
		return previewTarget{}, true, false
	}
	label, found := strings.CutSuffix(host, "."+domain)
	if !found {
		return previewTarget{}, false, false
	}
	portStr, key, found := strings.Cut(label, "-")
	if !found || len(key) != store.PreviewKeyLen || len(portStr) == 0 || len(portStr) > 5 || portStr[0] == '0' {
		return previewTarget{}, true, false
	}
	for _, c := range key {
		if !(c >= 'a' && c <= 'z') && !(c >= '2' && c <= '7') {
			return previewTarget{}, true, false
		}
	}
	for _, c := range portStr {
		if c < '0' || c > '9' {
			return previewTarget{}, true, false
		}
	}
	port, err := strconv.Atoi(portStr)
	if err != nil || port < 1 || port > 65535 {
		return previewTarget{}, true, false
	}
	return previewTarget{key: key, port: port}, true, true
}

// previewProxy serves every request that arrives on a preview hostname.
type previewProxy struct {
	s       *Server
	domain  string
	sandbox previewSandbox
	store   previewStore
	tunnels *previewTunnels
	auth    *previewAuth
	proxy   *httputil.ReverseProxy
}

type previewCtxKey struct{}
type previewSessionCtxKey struct{}

func newPreviewProxy(s *Server) *previewProxy {
	p := &previewProxy{
		s:       s,
		domain:  s.deps.Cfg.PreviewDomain,
		tunnels: newPreviewTunnels(),
		auth:    newPreviewAuth(),
	}
	p.sandbox, _ = s.deps.Sandbox.(previewSandbox)
	p.store, _ = s.deps.Store.(previewStore)
	p.proxy = &httputil.ReverseProxy{
		Rewrite: p.rewrite,
		Transport: &http.Transport{
			Proxy:               nil,
			DialContext:         p.dial,
			DisableCompression:  true, // pass the Pod's encoding through untouched
			ForceAttemptHTTP2:   false,
			MaxIdleConns:        256,
			MaxIdleConnsPerHost: 8,
			MaxConnsPerHost:     previewMaxConnsPerTarget,
			IdleConnTimeout:     30 * time.Second,
		},
		FlushInterval: -1, // flush at once: server-sent events and streamed responses
		// Closed tunnels and departed browsers are routine here, not log-worthy.
		ErrorLog:       log.New(io.Discard, "", 0),
		ModifyResponse: p.modifyResponse,
		ErrorHandler:   p.handleProxyError,
	}
	return p
}

// requestHost returns the normalized host a request was addressed to, honoring
// X-Forwarded-Host only where proxy headers are trusted (never in fido mode,
// so a forged header cannot steer a request into or out of the preview
// handler).
func (s *Server) requestHost(r *http.Request) string {
	host := r.Host
	if s.deps.Cfg.TrustProxyHeaders() {
		if h := firstHeaderValue(r, "X-Forwarded-Host"); h != "" {
			host = h
		}
	}
	return normalizeHost(host)
}

func (p *previewProxy) ServeHTTP(w http.ResponseWriter, r *http.Request, target previewTarget, ok bool) {
	if !ok {
		p.writeError(w, r, http.StatusNotFound, "not_found", "Not found", "This preview address does not exist.", false)
		return
	}
	// The reserved prefix belongs to the preview host itself and is never
	// proxied, whatever the method.
	reserved := strings.HasPrefix(r.URL.Path, previewReservedPrefix)
	if p.sandbox == nil || p.store == nil {
		p.writeError(w, r, http.StatusServiceUnavailable, "unavailable", "Preview unavailable", "This Ratchet instance cannot proxy into Pods.", false)
		return
	}
	// A hostname whose key matches no Pod answers exactly like one the
	// caller has no session for, so hostnames cannot be used to probe for
	// Pods.
	pod, err := p.store.GetPodByPreviewKey(r.Context(), target.key)
	if err != nil {
		if !errors.Is(err, store.ErrNotFound) {
			p.writeError(w, r, http.StatusInternalServerError, "error", "Preview error", "Could not look up this preview.", false)
			return
		}
		p.writeAuthRequired(w, r)
		return
	}
	if r.URL.Path == previewReservedPrefix+"enter" && r.Method == http.MethodGet {
		p.serveEnter(w, r, pod, target)
		return
	}
	if reserved {
		p.writeError(w, r, http.StatusNotFound, "not_found", "Not found", "This preview address does not exist.", false)
		return
	}
	// A valid session means: this Pod, this port, a login that still holds,
	// and a user who still owns the Pod. All of it is re-checked per request.
	sess, ctx, done, ok := p.authenticate(r, pod, target.port)
	if !ok {
		p.writeAuthRequired(w, r)
		return
	}
	defer done()
	if p.s.isPodLocked(pod) {
		p.auth.dropPod(pod.ID)
		p.tunnels.closePod(pod.ID)
		p.writeError(w, r, http.StatusLocked, "pod_locked", "Pod is locked", "Unlock this Pod in Ratchet to preview it.", false)
		return
	}
	ctx = context.WithValue(ctx, previewCtxKey{}, target)
	ctx = context.WithValue(ctx, previewSessionCtxKey{}, sess)
	p.proxy.ServeHTTP(w, r.WithContext(ctx))
}

func (p *previewProxy) writeAuthRequired(w http.ResponseWriter, r *http.Request) {
	p.writeError(w, r, http.StatusForbidden, "auth_required", "Sign-in required", "Open this preview from Ratchet.", false)
}

// originFor returns the browser origin of a preview target. Preview hostnames
// are served by the same listener as the main app, so they share the main
// origin's scheme and port.
func (p *previewProxy) originFor(mainOrigin string, target previewTarget) string {
	scheme, port := "https", ""
	if u, err := url.Parse(mainOrigin); err == nil {
		if u.Scheme != "" {
			scheme = u.Scheme
		}
		port = u.Port()
	}
	origin := scheme + "://" + strconv.Itoa(target.port) + "-" + target.key + "." + p.domain
	if port != "" {
		origin += ":" + port
	}
	return origin
}

// rewrite points the outbound request at the Pod's tunnel and makes it look,
// to the Pod's server, like a request for http://localhost:<port>.
func (p *previewProxy) rewrite(pr *httputil.ProxyRequest) {
	target, _ := pr.In.Context().Value(previewCtxKey{}).(previewTarget)
	scheme := "https"
	if pr.In.TLS == nil {
		scheme = "http"
		if p.s.deps.Cfg.TrustProxyHeaders() {
			if fp := strings.ToLower(firstHeaderValue(pr.In, "X-Forwarded-Proto")); fp == "https" {
				scheme = "https"
			}
		}
	}
	publicHost := pr.In.Host
	if p.s.deps.Cfg.TrustProxyHeaders() {
		if h := firstHeaderValue(pr.In, "X-Forwarded-Host"); h != "" {
			publicHost = h
		}
	}

	pr.Out.URL.Scheme = "http"
	pr.Out.URL.Host = target.tunnelAuthority()
	pr.Out.Host = target.upstreamHost()

	// Tell the app its public address, but not the owner's IP: the code
	// behind this port is untrusted and has no use for it.
	pr.Out.Header.Set("X-Forwarded-Host", publicHost)
	pr.Out.Header.Set("X-Forwarded-Proto", scheme)

	// The preview cookies authenticate the owner to Ratchet, not to the Pod.
	stripPreviewRequestCookies(pr.Out.Header)

	// Dev servers check Origin (WebSocket upgrades) and Referer against their
	// own address, so present the preview origin as the upstream one.
	publicOrigin := scheme + "://" + strings.ToLower(publicHost)
	upstreamOrigin := "http://" + target.upstreamHost()
	if strings.EqualFold(pr.Out.Header.Get("Origin"), publicOrigin) {
		pr.Out.Header.Set("Origin", upstreamOrigin)
	}
	if ref := pr.Out.Header.Get("Referer"); len(ref) >= len(publicOrigin) && strings.EqualFold(ref[:len(publicOrigin)], publicOrigin) {
		if rest := ref[len(publicOrigin):]; rest == "" || rest[0] == '/' || rest[0] == '?' || rest[0] == '#' {
			pr.Out.Header.Set("Referer", upstreamOrigin+rest)
		}
	}
}

// dial opens the exec tunnel for a transport address built by tunnelAuthority.
// It resolves the Pod again on every dial, so a Pod that was deleted or locked
// since the request was authorized gets no new tunnel.
func (p *previewProxy) dial(ctx context.Context, _, addr string) (net.Conn, error) {
	host, portStr, err := net.SplitHostPort(addr)
	if err != nil {
		return nil, fmt.Errorf("preview: bad tunnel address %q", addr)
	}
	key, ok := strings.CutSuffix(host, previewTunnelHostSuffix)
	port, perr := strconv.Atoi(portStr)
	if !ok || perr != nil {
		return nil, fmt.Errorf("preview: bad tunnel address %q", addr)
	}
	pod, err := p.store.GetPodByPreviewKey(ctx, key)
	if err != nil {
		return nil, err
	}
	if p.s.isPodLocked(pod) {
		p.auth.dropPod(pod.ID)
		p.tunnels.closePod(pod.ID)
		return nil, model.ErrPodLocked
	}
	if p.s.isPodInternalCDPPort(pod, port) {
		return nil, sandbox.ErrPodPortRefused
	}
	gen, release, err := p.tunnels.reserve(pod.ID)
	if err != nil {
		return nil, err
	}
	conn, err := p.sandbox.DialPodPort(ctx, pod, port)
	if err != nil {
		release()
		return nil, err
	}
	return p.tunnels.track(pod.ID, gen, conn)
}

// modifyResponse adjusts the Pod's response for where it is being shown:
// framing is limited to Ratchet, the app's cookies are made to work (and
// confined to this hostname), and redirects the Pod's server addressed to
// itself (http://localhost:<port>/...) are made relative so they stay on the
// preview hostname.
func (p *previewProxy) modifyResponse(resp *http.Response) error {
	target, _ := resp.Request.Context().Value(previewCtxKey{}).(previewTarget)
	sess, _ := resp.Request.Context().Value(previewSessionCtxKey{}).(previewSession)
	rewritePreviewFraming(resp.Header, sess.mainOrigin)
	rewritePreviewSetCookies(resp.Header, sess.mode == previewModeIframe)
	loc := resp.Header.Get("Location")
	if loc == "" {
		return nil
	}
	u, err := url.Parse(loc)
	if err != nil || u.Scheme != "http" || u.Port() != strconv.Itoa(target.port) {
		return nil
	}
	switch u.Hostname() {
	case "localhost", "127.0.0.1", "::1":
	default:
		return nil
	}
	rel := url.URL{Path: u.Path, RawPath: u.RawPath, RawQuery: u.RawQuery, Fragment: u.Fragment, RawFragment: u.RawFragment}
	if rel.Path == "" {
		rel.Path = "/"
	}
	resp.Header.Set("Location", rel.String())
	return nil
}

func (p *previewProxy) handleProxyError(w http.ResponseWriter, r *http.Request, err error) {
	target, _ := r.Context().Value(previewCtxKey{}).(previewTarget)
	switch {
	case context.Cause(r.Context()) == errAccountDisabled:
		p.writeAuthRequired(w, r)
	case errors.Is(err, context.Canceled):
		// The browser went away; there is nobody to answer.
		w.WriteHeader(http.StatusBadGateway)
	case errors.Is(err, sandbox.ErrPodPortRefused):
		p.writeError(w, r, http.StatusBadGateway, "port_refused", "Nothing is listening",
			fmt.Sprintf("Nothing in this Pod is listening on port %d. This page retries every few seconds.", target.port), true)
	case errors.Is(err, sandbox.ErrForeignInstance):
		p.writeError(w, r, http.StatusConflict, "foreign_instance", "Pod belongs to another instance", err.Error(), false)
	case errors.Is(err, sandbox.ErrPodNotRunning):
		p.writeError(w, r, http.StatusServiceUnavailable, "pod_asleep", "Pod is asleep", "Wake this Pod in Ratchet to preview it.", false)
	case errors.Is(err, model.ErrPodLocked):
		p.writeError(w, r, http.StatusLocked, "pod_locked", "Pod is locked", "Unlock this Pod in Ratchet to preview it.", false)
	case errors.Is(err, store.ErrNotFound):
		p.writeError(w, r, http.StatusNotFound, "not_found", "Not found", "This preview address does not exist.", false)
	case errors.Is(err, sandbox.ErrPodPortNoRelay):
		p.writeError(w, r, http.StatusBadGateway, "no_relay", "Preview unavailable",
			"This Pod's sandbox image has neither socat nor python3. Rebuild the sandbox image to use Preview.", false)
	case errors.Is(err, errPreviewTooManyTunnels):
		p.writeError(w, r, http.StatusServiceUnavailable, "too_many_connections", "Too many connections",
			"This Pod has too many open preview connections. Close some preview tabs and try again.", false)
	case errors.Is(err, errPreviewTunnelClosed):
		p.writeError(w, r, http.StatusForbidden, "auth_required", "Sign-in required", "Open this preview from Ratchet while signed in.", false)
	default:
		p.writeError(w, r, http.StatusBadGateway, "bad_gateway", "Preview error", "The connection to the Pod failed.", false)
	}
}

// writeError serves one of the preview host's own pages. The code is repeated
// in X-Ratchet-Preview-Error so callers can tell these pages from the Pod's
// own responses with the same status.
func (p *previewProxy) writeError(w http.ResponseWriter, r *http.Request, status int, code, title, detail string, retry bool) {
	h := w.Header()
	h.Set("Content-Type", "text/html; charset=utf-8")
	h.Set("Cache-Control", "no-store")
	h.Set("X-Content-Type-Options", "nosniff")
	h.Set("Referrer-Policy", "no-referrer")
	// The page's one script tells a framing Ratchet tab which error this is,
	// so the app can react (mint a new ticket, offer to wake the Pod). The
	// message carries only the code and status, nothing secret, so it is safe
	// to post even when the main origin is not pinned in config.
	nonce, _, _ := auth.GenerateToken()
	h.Set("Content-Security-Policy", "default-src 'none'; style-src 'unsafe-inline'; script-src 'nonce-"+nonce+"'")
	h.Set("X-Ratchet-Preview-Error", code)
	w.WriteHeader(status)
	if r.Method == http.MethodHead {
		return
	}
	refresh := ""
	if retry && r.Method == http.MethodGet {
		refresh = `<meta http-equiv="refresh" content="3">`
	}
	parentOrigin := "*"
	if o := strings.TrimRight(p.s.deps.Cfg.EffectiveOrigin(), "/"); o != "" {
		parentOrigin = o
	}
	msg, _ := json.Marshal(map[string]any{"source": "ratchet-preview", "code": code, "status": status})
	target, _ := json.Marshal(parentOrigin)
	fmt.Fprintf(w, `<!doctype html>
<html lang="en"><head><meta charset="utf-8"><meta name="viewport" content="width=device-width, initial-scale=1">%s
<title>%s</title>
<style>body{font:15px/1.5 system-ui,sans-serif;margin:0;min-height:100vh;display:grid;place-items:center;background:#16181d;color:#d8dbe2}main{max-width:32rem;padding:2rem}h1{font-size:1.15rem;margin:0 0 .5rem}p{margin:0;color:#9aa1ad}</style>
</head><body><main><h1>%s</h1><p>%s</p></main>
<script nonce="%s">if (window.parent !== window) window.parent.postMessage(%s, %s);</script>
</body></html>
`, refresh, html.EscapeString(title), html.EscapeString(title), html.EscapeString(detail), nonce, msg, target)
}

// previewTunnels tracks every open exec tunnel by Pod. It enforces the per-Pod
// cap and lets Pod lock, reset and delete close a Pod's tunnels at once,
// including WebSockets and streams that would otherwise outlive the event.
// Tunnels are indexed by Pod, not by who opened them, because a pooled
// connection is shared by every request for that Pod.
type previewTunnels struct {
	mu    sync.Mutex
	byPod map[string]*previewPodTunnels
}

type previewPodTunnels struct {
	gen      uint64 // incremented by closePod so in-flight dials fail closed
	reserved int    // dials in progress, counted against the cap
	conns    map[*previewTunnel]struct{}
}

func newPreviewTunnels() *previewTunnels {
	return &previewTunnels{byPod: map[string]*previewPodTunnels{}}
}

// reserve claims a slot for a dial in progress. The caller must either call
// release (dial failed) or track (dial succeeded), never both.
func (t *previewTunnels) reserve(podID string) (gen uint64, release func(), err error) {
	t.mu.Lock()
	defer t.mu.Unlock()
	pt := t.byPod[podID]
	if pt == nil {
		pt = &previewPodTunnels{conns: map[*previewTunnel]struct{}{}}
		t.byPod[podID] = pt
	}
	if pt.reserved+len(pt.conns) >= previewMaxTunnelsPerPod {
		return 0, nil, errPreviewTooManyTunnels
	}
	pt.reserved++
	gen = pt.gen
	var once sync.Once
	return gen, func() {
		once.Do(func() {
			t.mu.Lock()
			defer t.mu.Unlock()
			pt.reserved--
			t.dropIfEmptyLocked(podID, pt)
		})
	}, nil
}

// track converts a reservation into an open tunnel. If closePod ran while the
// dial was in flight (pt.gen != gen), the reservation is released, conn is
// closed, and errPreviewTunnelClosed is returned.
func (t *previewTunnels) track(podID string, gen uint64, conn net.Conn) (net.Conn, error) {
	pc := &previewTunnel{Conn: conn, tunnels: t, podID: podID}
	t.mu.Lock()
	pt := t.byPod[podID]
	if pt == nil || pt.gen != gen {
		if pt != nil {
			pt.reserved--
			t.dropIfEmptyLocked(podID, pt)
		}
		t.mu.Unlock()
		_ = conn.Close()
		return nil, errPreviewTunnelClosed
	}
	pt.reserved--
	pt.conns[pc] = struct{}{}
	t.mu.Unlock()
	return pc, nil
}

func (t *previewTunnels) dropIfEmptyLocked(podID string, pt *previewPodTunnels) {
	if pt.reserved == 0 && len(pt.conns) == 0 && t.byPod[podID] == pt {
		delete(t.byPod, podID)
	}
}

func (t *previewTunnels) forget(pc *previewTunnel) {
	t.mu.Lock()
	defer t.mu.Unlock()
	if pt := t.byPod[pc.podID]; pt != nil {
		delete(pt.conns, pc)
		t.dropIfEmptyLocked(pc.podID, pt)
	}
}

// count returns the Pod's open tunnels plus dials in progress.
func (t *previewTunnels) count(podID string) int {
	t.mu.Lock()
	defer t.mu.Unlock()
	if pt := t.byPod[podID]; pt != nil {
		return pt.reserved + len(pt.conns)
	}
	return 0
}

// closePod closes every open tunnel into the Pod and invalidates any dials in
// flight so they fail closed on completion.
func (t *previewTunnels) closePod(podID string) {
	t.mu.Lock()
	var conns []*previewTunnel
	if pt := t.byPod[podID]; pt != nil {
		pt.gen++
		for pc := range pt.conns {
			conns = append(conns, pc)
		}
	}
	t.mu.Unlock()
	for _, pc := range conns {
		_ = pc.Close()
	}
}

// previewTunnel is one tracked exec tunnel.
type previewTunnel struct {
	net.Conn
	tunnels *previewTunnels
	podID   string
	once    sync.Once
	err     error
}

func (c *previewTunnel) Close() error {
	c.once.Do(func() {
		c.tunnels.forget(c)
		c.err = c.Conn.Close()
	})
	return c.err
}

// ClosePodPreviewTunnels ends every preview of the Pod: its preview sessions
// and pending tickets are dropped, and every open connection into it (idle,
// in flight, WebSocket or streaming) is closed. Call it whenever the Pod is
// locked, reset or deleted. Previewing it again takes a new ticket.
func (s *Server) ClosePodPreviewTunnels(podID string) {
	if s.preview != nil {
		s.preview.auth.dropPod(podID)
		s.preview.tunnels.closePod(podID)
	}
}

// handleGetPodPreview tells the Pod's owner whether Preview is enabled and,
// if so, the origin each of the Pod's ports is served on.
func (s *Server) handleGetPodPreview(w http.ResponseWriter, r *http.Request) {
	pod, _, ok := s.requirePodAccess(w, r, r.PathValue("podID"), model.PodRoleOwner)
	if !ok {
		return
	}
	if s.preview == nil || s.preview.store == nil || s.preview.sandbox == nil {
		writeJSON(w, http.StatusOK, map[string]any{"enabled": false})
		return
	}
	key, err := s.preview.store.EnsurePodPreviewKey(r.Context(), pod.ID)
	if err != nil {
		s.writeStoreError(w, err)
		return
	}
	// Preview hostnames are served by this same listener, so they share the
	// main origin's scheme and port.
	origin := "https://{port}-" + key + "." + s.preview.domain
	if u, err := url.Parse(s.expectedOrigin(r)); err == nil {
		if u.Scheme != "" {
			origin = u.Scheme + "://{port}-" + key + "." + s.preview.domain
		}
		if p := u.Port(); p != "" {
			origin += ":" + p
		}
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"enabled":         true,
		"domain":          s.preview.domain,
		"origin_template": origin,
	})
}
