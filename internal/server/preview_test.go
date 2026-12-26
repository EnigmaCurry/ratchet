package server_test

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/EnigmaCurry/ratchet/internal/auth"
	"github.com/EnigmaCurry/ratchet/internal/config"
	"github.com/EnigmaCurry/ratchet/internal/model"
	"github.com/EnigmaCurry/ratchet/internal/sandbox"
	"github.com/EnigmaCurry/ratchet/internal/server"
	"github.com/EnigmaCurry/ratchet/internal/store"
	"github.com/EnigmaCurry/ratchet/internal/vault"
)

const (
	previewTestDomain = "preview.test"
	previewTestUser   = "dev@localhost"
)

// previewSandbox is fakeSandbox plus DialPodPort: each (pod, port) it knows
// about is a real local HTTP server standing in for a process inside the Pod.
type previewSandbox struct {
	*fakeSandbox

	mu       sync.Mutex
	backends map[string]string // "<podID>:<port>" -> host:port
	asleep   map[string]bool   // podID
	dials    []string          // "<podID>:<port>", in order
}

func newPreviewSandbox() *previewSandbox {
	return &previewSandbox{fakeSandbox: newFakeSandbox(), backends: map[string]string{}, asleep: map[string]bool{}}
}

func (p *previewSandbox) DialPodPort(ctx context.Context, pod model.Pod, port int) (net.Conn, error) {
	key := fmt.Sprintf("%s:%d", pod.ID, port)
	p.mu.Lock()
	p.dials = append(p.dials, key)
	addr, ok := p.backends[key]
	asleep := p.asleep[pod.ID]
	p.mu.Unlock()
	if asleep {
		return nil, sandbox.ErrPodNotRunning
	}
	if !ok {
		return nil, sandbox.ErrPodPortRefused
	}
	return (&net.Dialer{}).DialContext(ctx, "tcp", addr)
}

func (p *previewSandbox) dialCount(podID string, port int) int {
	key := fmt.Sprintf("%s:%d", podID, port)
	p.mu.Lock()
	defer p.mu.Unlock()
	n := 0
	for _, d := range p.dials {
		if d == key {
			n++
		}
	}
	return n
}

func (p *previewSandbox) totalDials() int {
	p.mu.Lock()
	defer p.mu.Unlock()
	return len(p.dials)
}

type previewEnv struct {
	t       *testing.T
	srv     *server.Server
	st      *store.SQLiteStore
	sb      *previewSandbox
	vt      *vault.Vault
	mode    string
	userID  string
	otherID string
	// login is the main-host session cookie (fido mode only).
	login   *http.Cookie
	loginID string
}

const previewMainOrigin = "https://ratchet.test"

// newPreviewEnv builds a server with Preview enabled. authMode is "dev"
// (the default for ""), "fido" or "proxy". In fido mode the test user has a
// real login session, whose cookie main-host requests carry.
func newPreviewEnv(t *testing.T, authMode string) *previewEnv {
	t.Helper()
	return newPreviewEnvWith(t, authMode, nil)
}

// newPreviewEnvWith is newPreviewEnv with another store in front of the real one.
func newPreviewEnvWith(t *testing.T, authMode string, wrap func(*store.SQLiteStore) model.Store) *previewEnv {
	t.Helper()
	st, err := store.Open(filepath.Join(t.TempDir(), "ratchet.db"))
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })
	if authMode == "" {
		authMode = "dev"
	}
	ctx := context.Background()
	u, err := st.EnsureUser(ctx, previewTestUser, previewTestUser, model.UserRoleAdmin)
	if err != nil {
		t.Fatalf("EnsureUser: %v", err)
	}
	other, err := st.EnsureUser(ctx, "other@localhost", "other@localhost", "")
	if err != nil {
		t.Fatalf("EnsureUser other: %v", err)
	}
	e := &previewEnv{t: t, st: st, sb: newPreviewSandbox(), vt: vault.New(), mode: authMode, userID: u.ID, otherID: other.ID}
	cfg := config.Config{
		AuthMode:       authMode,
		DevUser:        previewTestUser,
		AuthUserHeader: "X-Auth-Request-Email",
		PublicURL:      previewMainOrigin,
		PreviewDomain:  previewTestDomain,
		ListenAddr:     "127.0.0.1:443",
		SessionTTLS:    3600,
	}
	var mw func(http.Handler) http.Handler
	switch authMode {
	case "fido":
		mw = auth.SessionMiddleware(auth.SessionMiddlewareOptions{
			LookupSession: st.GetAuthSessionByTokenHash,
			TouchSession:  st.TouchAuthSession,
			SecureCookies: true,
		})
		e.login, e.loginID = e.newLogin(u.ID)
	case "proxy":
		cfg.DevUser = ""
		mw = auth.Middleware(cfg.AuthUserHeader, "")
	default:
		mw = auth.DevMiddleware(previewTestUser)
	}
	var seen model.Store = st
	if wrap != nil {
		seen = wrap(st)
	}
	e.srv = server.New(server.Deps{
		Cfg:             cfg,
		Store:           seen,
		Sandbox:         e.sb,
		Vault:           e.vt,
		AuthMiddleware:  mw,
		UserFromContext: auth.UserFromContext,
	})
	return e
}

// newLogin creates a login session for userID and returns its cookie and ID.
func (e *previewEnv) newLogin(userID string) (*http.Cookie, string) {
	e.t.Helper()
	raw, hash, err := auth.GenerateToken()
	if err != nil {
		e.t.Fatalf("GenerateToken: %v", err)
	}
	sess, err := e.st.CreateAuthSession(context.Background(), model.AuthSession{TokenHash: hash, User: userID})
	if err != nil {
		e.t.Fatalf("CreateAuthSession: %v", err)
	}
	return &http.Cookie{Name: auth.SessionCookieName(true), Value: raw}, sess.ID
}

// pod creates a Pod owned by ownerID and returns it with its preview key.
func (e *previewEnv) pod(slug, ownerID string) (model.Pod, string) {
	e.t.Helper()
	pod, err := e.st.CreatePod(context.Background(), model.Pod{Slug: slug, DisplayName: slug, OwnerUserID: ownerID})
	if err != nil {
		e.t.Fatalf("CreatePod %s: %v", slug, err)
	}
	key, err := e.st.EnsurePodPreviewKey(context.Background(), pod.ID)
	if err != nil {
		e.t.Fatalf("EnsurePodPreviewKey: %v", err)
	}
	return pod, key
}

// encryptedPod creates an encrypted Pod owned by ownerID with autoLockSeconds
// and returns it with its preview key (starting locked in e.vt).
func (e *previewEnv) encryptedPod(slug, ownerID string, autoLockSeconds int) (model.Pod, string) {
	e.t.Helper()
	pod, err := e.st.CreatePod(context.Background(), model.Pod{
		Slug:            slug,
		DisplayName:     slug,
		OwnerUserID:     ownerID,
		Encrypted:       true,
		AutoLockSeconds: autoLockSeconds,
	})
	if err != nil {
		e.t.Fatalf("CreatePod %s: %v", slug, err)
	}
	key, err := e.st.EnsurePodPreviewKey(context.Background(), pod.ID)
	if err != nil {
		e.t.Fatalf("EnsurePodPreviewKey: %v", err)
	}
	return pod, key
}

// backend starts a local server and registers it as pod's port.
func (e *previewEnv) backend(pod model.Pod, port int, h http.Handler) {
	e.t.Helper()
	ts := httptest.NewServer(h)
	e.t.Cleanup(ts.Close)
	e.sb.mu.Lock()
	e.sb.backends[fmt.Sprintf("%s:%d", pod.ID, port)] = ts.Listener.Addr().String()
	e.sb.mu.Unlock()
}

func previewHost(port int, key string) string {
	return fmt.Sprintf("%d-%s.%s", port, key, previewTestDomain)
}

// do sends one request to the server in-process, addressed to host.
func (e *previewEnv) do(method, host, path string, mods ...func(*http.Request)) *httptest.ResponseRecorder {
	e.t.Helper()
	req := httptest.NewRequest(method, "http://"+host+path, nil)
	req.Host = host
	for _, mod := range mods {
		if mod != nil {
			mod(req)
		}
	}
	rr := httptest.NewRecorder()
	e.srv.ServeHTTP(rr, req)
	return rr
}

func withCookies(cookies ...*http.Cookie) func(*http.Request) {
	return func(r *http.Request) {
		for _, c := range cookies {
			if c != nil {
				r.AddCookie(c)
			}
		}
	}
}

// main sends an authenticated request to the main host the way the app would:
// with the login (cookie or proxy header) and a same-origin Origin header.
func (e *previewEnv) main(method, path, body string, login *http.Cookie) *httptest.ResponseRecorder {
	e.t.Helper()
	var rd io.Reader
	if body != "" {
		rd = strings.NewReader(body)
	}
	req := httptest.NewRequest(method, previewMainOrigin+path, rd)
	req.Host = "ratchet.test"
	req.Header.Set("Origin", previewMainOrigin)
	if body != "" {
		req.Header.Set("Content-Type", "application/json")
	}
	if login != nil {
		req.AddCookie(login)
	}
	if e.mode == "proxy" {
		req.Header.Set("X-Auth-Request-Email", previewTestUser)
	}
	rr := httptest.NewRecorder()
	e.srv.ServeHTTP(rr, req)
	return rr
}

// mint asks the main host for a preview ticket and returns the enter URL.
func (e *previewEnv) mint(pod model.Pod, port int, path, mode string) *url.URL {
	e.t.Helper()
	body, _ := json.Marshal(map[string]any{"port": port, "path": path, "mode": mode})
	rr := e.main(http.MethodPost, "/api/pods/"+pod.ID+"/preview/sessions", string(body), e.login)
	if rr.Code != http.StatusOK {
		e.t.Fatalf("mint ticket: %d %q", rr.Code, rr.Body.String())
	}
	var out struct {
		URL string `json:"url"`
	}
	if err := json.Unmarshal(rr.Body.Bytes(), &out); err != nil {
		e.t.Fatalf("decode ticket: %v", err)
	}
	u, err := url.Parse(out.URL)
	if err != nil {
		e.t.Fatalf("parse ticket url %q: %v", out.URL, err)
	}
	return u
}

// enter redeems a ticket URL on its preview host.
func (e *previewEnv) enter(u *url.URL) *httptest.ResponseRecorder {
	e.t.Helper()
	return e.do(http.MethodGet, u.Host, u.RequestURI())
}

// open runs the whole handoff for one Pod port and returns the preview cookie.
func (e *previewEnv) open(pod model.Pod, port int, mode string) *http.Cookie {
	e.t.Helper()
	rr := e.enter(e.mint(pod, port, "/", mode))
	if rr.Code != http.StatusSeeOther {
		e.t.Fatalf("enter: %d %q", rr.Code, rr.Body.String())
	}
	cookies := rr.Result().Cookies()
	if len(cookies) != 1 {
		e.t.Fatalf("enter set %d cookies, want 1", len(cookies))
	}
	return cookies[0]
}

func wantPreviewError(t *testing.T, rr *httptest.ResponseRecorder, status int, code string) {
	t.Helper()
	if rr.Code != status || rr.Header().Get("X-Ratchet-Preview-Error") != code {
		t.Fatalf("got %d %q, want %d %q (body %q)", rr.Code, rr.Header().Get("X-Ratchet-Preview-Error"), status, code, rr.Body.String())
	}
}

// wantProxied fails unless the response came from the Pod's server.
func wantProxied(t *testing.T, rr *httptest.ResponseRecorder) {
	t.Helper()
	if rr.Code != http.StatusOK || rr.Header().Get("X-Ratchet-Preview-Error") != "" {
		t.Fatalf("not proxied: %d %q (body %q)", rr.Code, rr.Header().Get("X-Ratchet-Preview-Error"), rr.Body.String())
	}
}

// echoHeaders replies with the request line and headers the Pod's server saw.
func echoHeaders(w http.ResponseWriter, r *http.Request) {
	_ = json.NewEncoder(w).Encode(map[string]any{
		"path":   r.URL.RequestURI(),
		"host":   r.Host,
		"header": r.Header,
	})
}

func TestPreviewProxiesToThePodPort(t *testing.T) {
	e := newPreviewEnv(t, "")
	pod, key := e.pod("alpha", e.userID)
	e.backend(pod, 3000, http.HandlerFunc(echoHeaders))
	host := previewHost(3000, key)
	session := e.open(pod, 3000, "iframe")

	rr := e.do(http.MethodGet, host, "/some/path?q=1", withCookies(session), func(r *http.Request) {
		r.Header.Set("Origin", "http://"+host)
		r.Header.Set("Referer", "http://"+host+"/page?x=1")
		r.Header.Set("X-Forwarded-For", "203.0.113.9")
		r.AddCookie(&http.Cookie{Name: "app_session", Value: "keep-me"})
		r.AddCookie(&http.Cookie{Name: "__Host-ratchet-preview-tab", Value: "stale"})
		r.AddCookie(&http.Cookie{Name: "__Host-ratchet_session", Value: "must-never-arrive"})
	})
	wantProxied(t, rr)
	var seen struct {
		Path   string
		Host   string
		Header http.Header
	}
	if err := json.Unmarshal(rr.Body.Bytes(), &seen); err != nil {
		t.Fatalf("decode: %v (%q)", err, rr.Body.String())
	}
	if seen.Path != "/some/path?q=1" {
		t.Errorf("upstream path = %q", seen.Path)
	}
	// Dev servers reject hosts they do not know.
	if seen.Host != "localhost:3000" {
		t.Errorf("upstream Host = %q, want localhost:3000", seen.Host)
	}
	if got := seen.Header.Get("Origin"); got != "http://localhost:3000" {
		t.Errorf("upstream Origin = %q, want http://localhost:3000", got)
	}
	if got := seen.Header.Get("Referer"); got != "http://localhost:3000/page?x=1" {
		t.Errorf("upstream Referer = %q", got)
	}
	if got := seen.Header.Get("X-Forwarded-Host"); got != host {
		t.Errorf("upstream X-Forwarded-Host = %q, want %q", got, host)
	}
	// The owner's address is not given to code running in the Pod.
	if got := seen.Header.Get("X-Forwarded-For"); got != "" {
		t.Errorf("upstream X-Forwarded-For = %q, want none", got)
	}
	// Ratchet's cookies stop at the proxy; the app's own pass through.
	if got := seen.Header.Get("Cookie"); got != "app_session=keep-me" {
		t.Errorf("upstream Cookie = %q, want only the app's cookie", got)
	}
	// The main app's framing ban must not be stamped on proxied pages.
	if got := rr.Header().Get("X-Frame-Options"); got != "" {
		t.Errorf("X-Frame-Options = %q on a proxied response, want none", got)
	}
}

func TestPreviewLeavesAForeignOriginAlone(t *testing.T) {
	e := newPreviewEnv(t, "")
	pod, key := e.pod("alpha", e.userID)
	e.backend(pod, 3000, http.HandlerFunc(echoHeaders))
	session := e.open(pod, 3000, "iframe")

	rr := e.do(http.MethodGet, previewHost(3000, key), "/", withCookies(session), func(r *http.Request) {
		r.Header.Set("Origin", "https://evil.example")
	})
	if !strings.Contains(rr.Body.String(), "https://evil.example") {
		t.Fatalf("a foreign Origin must reach the Pod unchanged so its own checks still work; body %q", rr.Body.String())
	}
}

// Idle connections are pooled per target. Two Pods serving the same port must
// never share one: Pod B's request must not ride Pod A's idle tunnel.
func TestPreviewNeverReusesATunnelAcrossPods(t *testing.T) {
	e := newPreviewEnv(t, "")
	podA, keyA := e.pod("alpha", e.userID)
	podB, keyB := e.pod("beta", e.userID)
	e.backend(podA, 3000, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { _, _ = io.WriteString(w, "from A") }))
	e.backend(podB, 3000, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { _, _ = io.WriteString(w, "from B") }))
	sessA, sessB := e.open(podA, 3000, "iframe"), e.open(podB, 3000, "iframe")

	for i := 0; i < 3; i++ {
		if got := e.do(http.MethodGet, previewHost(3000, keyA), "/", withCookies(sessA)).Body.String(); got != "from A" {
			t.Fatalf("round %d: pod A's hostname served %q", i, got)
		}
		if got := e.do(http.MethodGet, previewHost(3000, keyB), "/", withCookies(sessB)).Body.String(); got != "from B" {
			t.Fatalf("round %d: pod B's hostname served %q", i, got)
		}
	}
	// Keep-alive works within a Pod (one dial each), so the bodies above were
	// served over pooled connections and still never crossed.
	if a, b := e.sb.dialCount(podA.ID, 3000), e.sb.dialCount(podB.ID, 3000); a != 1 || b != 1 {
		t.Fatalf("dials = %d to A, %d to B; want 1 each", a, b)
	}
}

// A session is good for exactly the Pod and port its ticket named.
func TestPreviewSessionIsBoundToItsPodAndPort(t *testing.T) {
	e := newPreviewEnv(t, "")
	podA, keyA := e.pod("alpha", e.userID)
	podB, keyB := e.pod("beta", e.userID)
	for _, p := range []model.Pod{podA, podB} {
		e.backend(p, 3000, http.HandlerFunc(echoHeaders))
		e.backend(p, 4000, http.HandlerFunc(echoHeaders))
	}
	sessA := e.open(podA, 3000, "iframe")

	wantProxied(t, e.do(http.MethodGet, previewHost(3000, keyA), "/", withCookies(sessA)))
	// The owner's own other Pod, and another port of the same Pod, both
	// refuse it.
	wantPreviewError(t, e.do(http.MethodGet, previewHost(3000, keyB), "/", withCookies(sessA)), http.StatusForbidden, "auth_required")
	wantPreviewError(t, e.do(http.MethodGet, previewHost(4000, keyA), "/", withCookies(sessA)), http.StatusForbidden, "auth_required")
	// No cookie, a made-up cookie, and a hostname for no Pod all look alike.
	wantPreviewError(t, e.do(http.MethodGet, previewHost(3000, keyA), "/"), http.StatusForbidden, "auth_required")
	wantPreviewError(t, e.do(http.MethodGet, previewHost(3000, keyA), "/", withCookies(&http.Cookie{Name: sessA.Name, Value: "forged"})), http.StatusForbidden, "auth_required")
	wantPreviewError(t, e.do(http.MethodGet, previewHost(3000, "aaaaaaaaaaaaaaaa"), "/", withCookies(sessA)), http.StatusForbidden, "auth_required")
	if n := e.sb.totalDials(); n != 1 {
		t.Fatalf("%d tunnels dialed, want 1 (only the authorized request)", n)
	}
}

func TestPreviewTicketsAreOwnerOnly(t *testing.T) {
	e := newPreviewEnv(t, "")
	theirs, key := e.pod("theirs", e.otherID)
	e.backend(theirs, 3000, http.HandlerFunc(echoHeaders))

	// Another user's Pod: no ticket, and the same answer as a missing Pod.
	rr := e.main(http.MethodPost, "/api/pods/"+theirs.ID+"/preview/sessions", `{"port":3000}`, e.login)
	if rr.Code != http.StatusNotFound {
		t.Fatalf("ticket for another user's pod: %d %q, want 404", rr.Code, rr.Body.String())
	}
	wantPreviewError(t, e.do(http.MethodGet, previewHost(3000, key), "/"), http.StatusForbidden, "auth_required")
	if n := e.sb.totalDials(); n != 0 {
		t.Fatalf("%d tunnel(s) dialed for requests that were refused", n)
	}
}

// The user is re-checked on every request, not just when the ticket is made.
func TestPreviewEndsWhenTheUserIsDisabled(t *testing.T) {
	e := newPreviewEnv(t, "")
	pod, key := e.pod("alpha", e.userID)
	e.backend(pod, 3000, http.HandlerFunc(echoHeaders))
	session := e.open(pod, 3000, "iframe")
	wantProxied(t, e.do(http.MethodGet, previewHost(3000, key), "/", withCookies(session)))

	if _, err := e.st.UpdateUserAdmin(context.Background(), model.User{ID: e.userID, Username: previewTestUser, Role: model.UserRoleAdmin, Disabled: true}); err != nil {
		t.Fatalf("disable user: %v", err)
	}
	wantPreviewError(t, e.do(http.MethodGet, previewHost(3000, key), "/", withCookies(session)), http.StatusForbidden, "auth_required")
}

// Nor does a preview that is open, such as the WebSocket of an app, outlive it.
func TestOpenPreviewEndsWhenTheUserIsDisabled(t *testing.T) {
	for _, mode := range []string{"proxy", "fido"} {
		t.Run(mode, func(t *testing.T) {
			e := newPreviewEnv(t, mode)
			if _, err := e.st.UpdateUserAdmin(t.Context(), model.User{ID: e.otherID, Username: "other@localhost", Role: model.UserRoleAdmin}); err != nil {
				t.Fatal(err)
			}
			pod, key := e.pod("alpha", e.userID)
			e.backend(pod, 3000, http.HandlerFunc(streamHandler))
			session := e.open(pod, 3000, "iframe")
			body := openStream(t, e, previewHost(3000, key), session)
			if rr := e.main(http.MethodPut, "/api/admin/users/"+e.userID, `{"disabled":true}`, e.login); rr.Code != http.StatusOK {
				t.Fatalf("disable: %d %s", rr.Code, rr.Body)
			}
			wantStreamEnds(t, body, "disabling the user")
			wantPreviewError(t, e.do(http.MethodGet, previewHost(3000, key), "/", withCookies(session)), http.StatusForbidden, "auth_required")
		})
	}
}

// previewSteps calls at before the nth answer about a Pod by its preview key, and with 0
// before one about who owns it, which is the last check of a session.
type previewSteps struct {
	*store.SQLiteStore
	mu sync.Mutex
	n  int
	at func(n int)
}

func (s *previewSteps) GetPodByPreviewKey(ctx context.Context, key string) (model.Pod, error) {
	pod, err := s.SQLiteStore.GetPodByPreviewKey(ctx, key)
	s.mu.Lock()
	s.n++
	n, at := s.n, s.at
	s.mu.Unlock()
	if at != nil {
		at(n)
	}
	return pod, err
}

func (s *previewSteps) CheckPodAccess(ctx context.Context, userID, podID string, role model.PodRole) (bool, error) {
	ok, err := s.SQLiteStore.CheckPodAccess(ctx, userID, podID, role)
	s.mu.Lock()
	at := s.at
	s.mu.Unlock()
	if at != nil {
		at(0)
	}
	return ok, err
}

// The user is disabled while a preview opens: before or as they are checked, or after that and
// before the tunnel into the Pod is made, when closing the Pod's tunnels finds none.
func TestPreviewThatOpensWhileTheUserIsDisabled(t *testing.T) {
	for _, mode := range []string{"proxy", "fido"} {
		for _, at := range []int{1, 0, 2} {
			t.Run(fmt.Sprint(mode, at), func(t *testing.T) {
				st := &previewSteps{}
				e := newPreviewEnvWith(t, mode, func(real *store.SQLiteStore) model.Store { st.SQLiteStore = real; return st })
				if _, err := e.st.UpdateUserAdmin(t.Context(), model.User{ID: e.otherID, Username: "other@localhost", Role: model.UserRoleAdmin}); err != nil {
					t.Fatal(err)
				}
				pod, key := e.pod("alpha", e.userID)
				e.backend(pod, 3000, http.HandlerFunc(streamHandler))
				session := e.open(pod, 3000, "iframe")
				disabled := make(chan struct{})
				var once sync.Once
				st.mu.Lock()
				st.n, st.at = 0, func(n int) {
					if n != at {
						return
					}
					once.Do(func() {
						if rr := e.main(http.MethodPut, "/api/admin/users/"+e.userID, `{"disabled":true}`, e.login); rr.Code != http.StatusOK {
							t.Errorf("disable: %d %s", rr.Code, rr.Body)
						}
						close(disabled)
					})
				}
				st.mu.Unlock()
				conn, br := previewRaw(t, e, "GET /events HTTP/1.1\r\nHost: "+previewHost(3000, key)+"\r\n"+cookieHeader(session)+"\r\n")
				_ = conn.SetReadDeadline(time.Now().Add(5 * time.Second))
				resp, err := http.ReadResponse(br, nil)
				if err != nil {
					t.Fatal(err)
				}
				<-disabled
				if _, err := io.Copy(io.Discard, resp.Body); err != nil {
					t.Errorf("answered %d and still open: %v", resp.StatusCode, err)
				}
				if resp.StatusCode != http.StatusForbidden || resp.Header.Get("X-Ratchet-Preview-Error") != "auth_required" {
					t.Errorf("answered %d", resp.StatusCode)
				}
				waitUntil(t, 5*time.Second, func() bool { return e.srv.OpenRequests() == 0 }, "the request to be forgotten")
			})
		}
	}
}

func TestPreviewTicketRules(t *testing.T) {
	e := newPreviewEnv(t, "")
	pod, key := e.pod("alpha", e.userID)
	other, otherKey := e.pod("beta", e.userID)
	e.backend(pod, 3000, http.HandlerFunc(echoHeaders))
	e.backend(other, 3000, http.HandlerFunc(echoHeaders))
	now := time.Now()
	e.srv.SetPreviewClock(func() time.Time { return now })

	t.Run("single use", func(t *testing.T) {
		u := e.mint(pod, 3000, "/start?x=1", "iframe")
		first := e.enter(u)
		if first.Code != http.StatusSeeOther || first.Header().Get("Location") != "/start?x=1" {
			t.Fatalf("first use: %d Location %q", first.Code, first.Header().Get("Location"))
		}
		if first.Header().Get("Cache-Control") != "no-store" || first.Header().Get("Referrer-Policy") != "no-referrer" {
			t.Errorf("enter must not be cached or leak the ticket by Referer: %v", first.Header())
		}
		wantPreviewError(t, e.enter(u), http.StatusForbidden, "auth_required")
	})

	t.Run("expires", func(t *testing.T) {
		u := e.mint(pod, 3000, "/", "iframe")
		now = now.Add(31 * time.Second)
		wantPreviewError(t, e.enter(u), http.StatusForbidden, "auth_required")
	})

	t.Run("bound to its pod and port", func(t *testing.T) {
		for _, host := range []string{previewHost(3000, otherKey), previewHost(4000, key)} {
			u := e.mint(pod, 3000, "/", "iframe")
			wantPreviewError(t, e.do(http.MethodGet, host, u.RequestURI()), http.StatusForbidden, "auth_required")
			// Presenting it on the wrong host spent it.
			wantPreviewError(t, e.enter(u), http.StatusForbidden, "auth_required")
		}
	})

	t.Run("GET only", func(t *testing.T) {
		u := e.mint(pod, 3000, "/", "iframe")
		wantPreviewError(t, e.do(http.MethodPost, u.Host, u.RequestURI()), http.StatusNotFound, "not_found")
	})

	t.Run("next must stay on the preview host", func(t *testing.T) {
		for _, next := range []string{"//evil.example", "/\\evil.example", "https://evil.example/", "evil", "/a\r\nSet-Cookie: x=1", "/a\nb"} {
			// The API refuses to mint it...
			body, _ := json.Marshal(map[string]any{"port": 3000, "path": next})
			if rr := e.main(http.MethodPost, "/api/pods/"+pod.ID+"/preview/sessions", string(body), e.login); rr.Code != http.StatusBadRequest {
				t.Errorf("mint with path %q: %d, want 400", next, rr.Code)
			}
			// ...and enter refuses it even on a genuine ticket whose next
			// was swapped afterwards.
			u := e.mint(pod, 3000, "/", "iframe")
			q := u.Query()
			q.Set("next", next)
			u.RawQuery = q.Encode()
			rr := e.enter(u)
			wantPreviewError(t, rr, http.StatusForbidden, "auth_required")
			if rr.Header().Get("Location") != "" || len(rr.Result().Cookies()) != 0 {
				t.Errorf("next %q: refused enter still redirected or set a cookie", next)
			}
		}
	})

	t.Run("bad requests", func(t *testing.T) {
		for _, body := range []string{`{"port":0}`, `{"port":65536}`, `{"port":3000,"mode":"popup"}`, `{"port":3000,"path":"/__ratchet_preview/enter"}`, `not json`} {
			if rr := e.main(http.MethodPost, "/api/pods/"+pod.ID+"/preview/sessions", body, e.login); rr.Code != http.StatusBadRequest {
				t.Errorf("mint %s: %d, want 400", body, rr.Code)
			}
		}
	})
}

func TestPreviewCookiesPerMode(t *testing.T) {
	e := newPreviewEnv(t, "")
	pod, key := e.pod("alpha", e.userID)
	e.backend(pod, 3000, http.HandlerFunc(echoHeaders))

	iframe := e.open(pod, 3000, "iframe")
	if iframe.Name != "__Host-ratchet-preview" || !iframe.HttpOnly || !iframe.Secure || iframe.Path != "/" || iframe.Domain != "" ||
		iframe.SameSite != http.SameSiteNoneMode || !iframe.Partitioned {
		t.Errorf("iframe cookie = %+v; want __Host-ratchet-preview, HttpOnly, Secure, Path=/, SameSite=None, Partitioned", iframe)
	}
	tab := e.open(pod, 3000, "tab")
	if tab.Name != "__Host-ratchet-preview-tab" || !tab.HttpOnly || !tab.Secure || tab.Path != "/" || tab.Domain != "" ||
		tab.SameSite != http.SameSiteLaxMode || tab.Partitioned {
		t.Errorf("tab cookie = %+v; want __Host-ratchet-preview-tab, HttpOnly, Secure, Path=/, SameSite=Lax, not Partitioned", tab)
	}

	host := previewHost(3000, key)
	// Each works alone, and a request carrying both (the same-site layout
	// sends both) works too.
	wantProxied(t, e.do(http.MethodGet, host, "/", withCookies(iframe)))
	wantProxied(t, e.do(http.MethodGet, host, "/", withCookies(tab)))
	wantProxied(t, e.do(http.MethodGet, host, "/", withCookies(iframe, tab)))
	// A dead iframe cookie beside a live tab cookie must not block the tab.
	wantProxied(t, e.do(http.MethodGet, host, "/", withCookies(&http.Cookie{Name: iframe.Name, Value: "stale"}, tab)))
}

func TestPreviewRewritesFramingAndCookies(t *testing.T) {
	e := newPreviewEnv(t, "")
	pod, key := e.pod("alpha", e.userID)
	e.backend(pod, 3000, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		h := w.Header()
		h.Set("X-Frame-Options", "DENY")
		h.Add("Content-Security-Policy", "default-src 'self'; frame-ancestors\t'none'")
		h.Add("Content-Security-Policy", "frame-ancestors 'self', script-src 'self'; Frame-Ancestors https://x.example")
		h.Add("Set-Cookie", "sid=abc; Path=/; Domain=preview.test; SameSite=Strict; HttpOnly")
		h.Add("Set-Cookie", "plain=1")
		h.Add("Set-Cookie", "__Host-ratchet-preview=hijack; Path=/; Secure")
		h.Add("Set-Cookie", "__Host-ratchet-preview-tab=hijack; Path=/; Secure")
		h.Add("Set-Cookie", "__Host-ratchet_session=hijack; Path=/; Secure")
	}))
	host := previewHost(3000, key)

	for mode, wantCookies := range map[string][]string{
		// Framed: third-party context, so the app's SameSite is replaced.
		"iframe": {"sid=abc; Path=/; HttpOnly; Secure; SameSite=None; Partitioned", "plain=1; Secure; SameSite=None; Partitioned"},
		// Tab: first-party, so the app's SameSite stands.
		"tab": {"sid=abc; Path=/; SameSite=Strict; HttpOnly; Secure", "plain=1; Secure"},
	} {
		rr := e.do(http.MethodGet, host, "/", withCookies(e.open(pod, 3000, mode)))
		if got := rr.Header().Values("X-Frame-Options"); len(got) != 0 {
			t.Errorf("%s: X-Frame-Options = %v, want none", mode, got)
		}
		// Every frame-ancestors the Pod sent is gone, in whichever header or
		// comma-separated policy it was, and Ratchet's is the only one left.
		wantCSP := []string{"default-src 'self'", "script-src 'self'", "frame-ancestors " + previewMainOrigin}
		if got := rr.Header().Values("Content-Security-Policy"); strings.Join(got, " | ") != strings.Join(wantCSP, " | ") {
			t.Errorf("%s: CSP = %q, want %q", mode, got, wantCSP)
		}
		// Domain is stripped (it would send the cookie to every other
		// preview) and Ratchet's own cookie names cannot be set by a Pod.
		if got := rr.Header().Values("Set-Cookie"); strings.Join(got, " | ") != strings.Join(wantCookies, " | ") {
			t.Errorf("%s: Set-Cookie = %q, want %q", mode, got, wantCookies)
		}
	}
}

func TestPreviewHostNeverServesTheMainApp(t *testing.T) {
	e := newPreviewEnv(t, "")
	pod, key := e.pod("alpha", e.userID)
	e.backend(pod, 3000, http.HandlerFunc(echoHeaders))
	session := e.open(pod, 3000, "iframe")

	// On a valid target (including trailing-dot FQDN forms with or without :port),
	// /api/* and /healthz go to the Pod, not to Ratchet...
	for _, host := range []string{
		previewHost(3000, key),
		previewHost(3000, key) + ".",
		previewHost(3000, key) + ".:443",
	} {
		for _, path := range []string{"/api/me", "/healthz", "/api/pods"} {
			rr := e.do(http.MethodGet, host, path, withCookies(session))
			if rr.Code != http.StatusOK || !strings.Contains(rr.Body.String(), `"host":"localhost:3000"`) {
				t.Errorf("%s on preview host %q was not proxied to the Pod: %d %q", path, host, rr.Code, rr.Body.String())
			}
			// ...and without a preview session they go nowhere, even with a
			// valid main login cookie.
			wantPreviewError(t, e.do(http.MethodGet, host, path, withCookies(e.login)), http.StatusForbidden, "auth_required")
		}
	}
	// Anything else on the preview domain (including trailing-dot FQDN) is a
	// preview 404, never the app.
	for _, host := range []string{
		previewTestDomain,
		previewTestDomain + ".",
		previewTestDomain + ".:443",
		"www." + previewTestDomain,
		"www." + previewTestDomain + ".",
		"3000-short." + previewTestDomain,
		"3000-short." + previewTestDomain + ".",
	} {
		for _, path := range []string{"/", "/api/me", "/healthz"} {
			wantPreviewError(t, e.do(http.MethodGet, host, path, withCookies(session)), http.StatusNotFound, "not_found")
		}
	}
	// The reserved prefix is never proxied.
	before := e.sb.totalDials()
	for _, path := range []string{"/__ratchet_preview/", "/__ratchet_preview/other", "/__ratchet_preview/enter/x"} {
		wantPreviewError(t, e.do(http.MethodGet, previewHost(3000, key), path, withCookies(session)), http.StatusNotFound, "not_found")
		wantPreviewError(t, e.do(http.MethodPost, previewHost(3000, key), path, withCookies(session)), http.StatusNotFound, "not_found")
	}
	if rr := e.do(http.MethodGet, previewHost(3000, key), "/__ratchet_preview/enter", withCookies(session)); rr.Code != http.StatusSeeOther || rr.Header().Get("Location") != "/" {
		t.Errorf("GET /__ratchet_preview/enter with active session = %d Location %q, want 303 /", rr.Code, rr.Header().Get("Location"))
	}
	wantPreviewError(t, e.do(http.MethodGet, previewHost(3000, key), "/__ratchet_preview/enter"), http.StatusForbidden, "auth_required")
	if n := e.sb.totalDials(); n != before {
		t.Fatalf("the reserved prefix reached the Pod (%d new dial(s))", n-before)
	}
}

func TestMainHostNeverProxies(t *testing.T) {
	e := newPreviewEnv(t, "")
	pod, key := e.pod("alpha", e.userID)
	e.backend(pod, 3000, http.HandlerFunc(echoHeaders))
	session := e.open(pod, 3000, "iframe")
	before := e.sb.totalDials()

	rr := e.do(http.MethodGet, "ratchet.test", "/healthz", withCookies(session))
	if rr.Code != http.StatusOK || !strings.Contains(rr.Body.String(), `"ok":true`) {
		t.Fatalf("main host /healthz = %d %q", rr.Code, rr.Body.String())
	}
	// Outside proxy mode X-Forwarded-Host is not trusted, so it cannot steer
	// a main-host request into the preview handler...
	rr = e.do(http.MethodGet, "ratchet.test", "/healthz", withCookies(session), func(r *http.Request) {
		r.Header.Set("X-Forwarded-Host", previewHost(3000, key))
	})
	if rr.Code != http.StatusOK || !strings.Contains(rr.Body.String(), `"ok":true`) {
		t.Fatalf("forged X-Forwarded-Host reached the preview handler: %d %q", rr.Code, rr.Body.String())
	}
	// ...nor a preview-host request out of it.
	rr = e.do(http.MethodGet, previewTestDomain, "/healthz", func(r *http.Request) {
		r.Header.Set("X-Forwarded-Host", "ratchet.test")
	})
	wantPreviewError(t, rr, http.StatusNotFound, "not_found")
	if n := e.sb.totalDials(); n != before {
		t.Fatalf("%d tunnel(s) dialed", n-before)
	}
}

func TestPreviewErrorPages(t *testing.T) {
	e := newPreviewEnv(t, "")
	pod, key := e.pod("alpha", e.userID)
	session := e.open(pod, 4000, "iframe")

	// Nothing listening: a retrying page, but only for GET.
	rr := e.do(http.MethodGet, previewHost(4000, key), "/", withCookies(session))
	wantPreviewError(t, rr, http.StatusBadGateway, "port_refused")
	if !strings.Contains(rr.Body.String(), `http-equiv="refresh"`) || !strings.Contains(rr.Body.String(), "port 4000") {
		t.Errorf("refused page should name the port and retry: %q", rr.Body.String())
	}
	if rr.Header().Get("Cache-Control") != "no-store" {
		t.Errorf("error pages must not be cached, Cache-Control = %q", rr.Header().Get("Cache-Control"))
	}
	// The page tells a framing Ratchet tab what went wrong, to that origin only.
	if !strings.Contains(rr.Body.String(), `postMessage({"code":"port_refused","source":"ratchet-preview","status":502}, "`+previewMainOrigin+`")`) {
		t.Errorf("error page should post its code to the Ratchet origin: %q", rr.Body.String())
	}
	rr = e.do(http.MethodPost, previewHost(4000, key), "/", withCookies(session))
	wantPreviewError(t, rr, http.StatusBadGateway, "port_refused")
	if strings.Contains(rr.Body.String(), `http-equiv="refresh"`) {
		t.Error("a refused POST must not auto-retry")
	}

	e.sb.mu.Lock()
	e.sb.asleep[pod.ID] = true
	e.sb.mu.Unlock()
	wantPreviewError(t, e.do(http.MethodGet, previewHost(4000, key), "/", withCookies(session)), http.StatusServiceUnavailable, "pod_asleep")
}

func TestPreviewKeepsRedirectsOnThePreviewHost(t *testing.T) {
	e := newPreviewEnv(t, "")
	pod, key := e.pod("alpha", e.userID)
	e.backend(pod, 3000, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Location", r.URL.Query().Get("to"))
		w.WriteHeader(http.StatusFound)
	}))
	session := e.open(pod, 3000, "iframe")
	for to, want := range map[string]string{
		"http://localhost:3000/login?next=%2F": "/login?next=%2F",
		"http://127.0.0.1:3000":                "/",
		"/already/relative":                    "/already/relative",
		// Not the Pod's own address: left exactly as sent.
		"http://localhost:9999/other-port": "http://localhost:9999/other-port",
		"https://example.com/elsewhere":    "https://example.com/elsewhere",
	} {
		rr := e.do(http.MethodGet, previewHost(3000, key), "/?to="+url.QueryEscape(to), withCookies(session))
		if got := rr.Header().Get("Location"); got != want {
			t.Errorf("Location %q became %q, want %q", to, got, want)
		}
	}
}

// previewRaw opens a raw connection to a real listener serving e.srv and
// writes a request, for the upgrade and streaming tests.
func previewRaw(t *testing.T, e *previewEnv, request string) (net.Conn, *bufio.Reader) {
	t.Helper()
	front := httptest.NewServer(e.srv)
	t.Cleanup(front.Close)
	conn, err := net.Dial("tcp", front.Listener.Addr().String())
	if err != nil {
		t.Fatalf("dial: %v", err)
	}
	t.Cleanup(func() { _ = conn.Close() })
	_ = conn.SetDeadline(time.Now().Add(10 * time.Second))
	if _, err := io.WriteString(conn, request); err != nil {
		t.Fatalf("write request: %v", err)
	}
	return conn, bufio.NewReader(conn)
}

func cookieHeader(c *http.Cookie) string { return "Cookie: " + c.Name + "=" + c.Value + "\r\n" }

func TestPreviewPassesWebSocketUpgrades(t *testing.T) {
	e := newPreviewEnv(t, "")
	pod, key := e.pod("alpha", e.userID)
	host := previewHost(3000, key)
	gotOrigin := make(chan string, 1)
	e.backend(pod, 3000, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotOrigin <- r.Header.Get("Origin")
		conn, buf, err := w.(http.Hijacker).Hijack()
		if err != nil {
			return
		}
		defer conn.Close()
		_, _ = buf.WriteString("HTTP/1.1 101 Switching Protocols\r\nUpgrade: websocket\r\nConnection: Upgrade\r\n\r\n")
		_ = buf.Flush()
		line, err := buf.ReadString('\n')
		if err != nil {
			return
		}
		_, _ = buf.WriteString(strings.ToUpper(line))
		_ = buf.Flush()
	}))
	session := e.open(pod, 3000, "iframe")

	conn, br := previewRaw(t, e, "GET /hmr HTTP/1.1\r\nHost: "+host+"\r\n"+cookieHeader(session)+"Origin: http://"+host+"\r\nConnection: Upgrade\r\nUpgrade: websocket\r\n\r\n")
	resp, err := http.ReadResponse(br, nil)
	if err != nil {
		t.Fatalf("read upgrade response: %v", err)
	}
	if resp.StatusCode != http.StatusSwitchingProtocols {
		t.Fatalf("status = %d, want 101", resp.StatusCode)
	}
	// Hot-reload servers check the WebSocket Origin against their own address.
	if got := <-gotOrigin; got != "http://localhost:3000" {
		t.Errorf("upstream WebSocket Origin = %q, want http://localhost:3000", got)
	}
	if _, err := io.WriteString(conn, "hello over the tunnel\n"); err != nil {
		t.Fatalf("write after upgrade: %v", err)
	}
	line, err := br.ReadString('\n')
	if err != nil || line != "HELLO OVER THE TUNNEL\n" {
		t.Fatalf("echo = %q, %v", line, err)
	}
}

// openStream starts a server-sent-events response through the proxy and
// returns its body once the first event has arrived.
func openStream(t *testing.T, e *previewEnv, host string, session *http.Cookie) *bufio.Reader {
	t.Helper()
	_, br := previewRaw(t, e, "GET /events HTTP/1.1\r\nHost: "+host+"\r\n"+cookieHeader(session)+"\r\n")
	resp, err := http.ReadResponse(br, nil)
	if err != nil || resp.StatusCode != http.StatusOK {
		t.Fatalf("stream response: %v, %v", resp, err)
	}
	body := bufio.NewReader(resp.Body)
	// The first event arrives while the response is still open: the proxy
	// flushes as it goes rather than buffering the stream.
	if line, err := body.ReadString('\n'); err != nil || line != "data: first\n" {
		t.Fatalf("first event = %q, %v", line, err)
	}
	_, _ = body.ReadString('\n') // the blank line that ends the event
	return body
}

func streamHandler(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "text/event-stream")
	_, _ = io.WriteString(w, "data: first\n\n")
	w.(http.Flusher).Flush()
	<-r.Context().Done()
}

func wantStreamEnds(t *testing.T, body *bufio.Reader, what string) {
	t.Helper()
	ended := make(chan struct{})
	go func() { _, _ = io.Copy(io.Discard, body); close(ended) }()
	select {
	case <-ended:
	case <-time.After(5 * time.Second):
		t.Fatalf("stream still open 5s after %s", what)
	}
}

func wantStreamOpen(t *testing.T, body *bufio.Reader, what string) {
	t.Helper()
	closed := make(chan struct{})
	go func() { _, _ = body.ReadByte(); close(closed) }()
	select {
	case <-closed:
		t.Fatalf("%s ended a stream it should not have", what)
	case <-time.After(300 * time.Millisecond):
	}
}

// Locking, resetting or deleting a Pod must end previews that are already
// open, not just refuse new requests, and must leave other Pods alone.
func TestClosePodPreviewTunnelsEndsThePreview(t *testing.T) {
	e := newPreviewEnv(t, "")
	pod, key := e.pod("alpha", e.userID)
	other, otherKey := e.pod("beta", e.userID)
	e.backend(pod, 3000, http.HandlerFunc(streamHandler))
	e.backend(other, 3000, http.HandlerFunc(streamHandler))
	session, otherSession := e.open(pod, 3000, "iframe"), e.open(other, 3000, "iframe")
	body := openStream(t, e, previewHost(3000, key), session)
	otherBody := openStream(t, e, previewHost(3000, otherKey), otherSession)

	e.srv.ClosePodPreviewTunnels(pod.ID)

	wantStreamEnds(t, body, "ClosePodPreviewTunnels")
	wantStreamOpen(t, otherBody, "closing pod alpha")
	// The session is gone too: previewing again takes a new ticket.
	wantPreviewError(t, e.do(http.MethodGet, previewHost(3000, key), "/", withCookies(session)), http.StatusForbidden, "auth_required")
	if n := e.srv.PreviewSessionCount(); n != 1 {
		t.Fatalf("%d preview sessions left, want 1 (pod beta's)", n)
	}
}

// When an encrypted Pod auto-locks (or is deleted) without handleLockPod being
// called, revalidate must close active preview tunnels and drop all sessions
// and pending tickets for that Pod, while leaving unlocked Pods untouched.
func TestPreviewRevalidateClosesTunnelsAndDropsSessionsOnPodLock(t *testing.T) {
	e := newPreviewEnv(t, "")
	pod, key := e.encryptedPod("alpha-enc", e.userID, 1)
	other, otherKey := e.pod("beta-open", e.userID)
	e.backend(pod, 3000, http.HandlerFunc(streamHandler))
	e.backend(other, 3000, http.HandlerFunc(streamHandler))

	dek := bytes.Repeat([]byte{0x42}, 32)
	e.vt.UnlockPodWithDEK(pod, dek)

	iframeSess := e.open(pod, 3000, "iframe")
	tabSess := e.open(pod, 3000, "tab")
	pendingTicket := e.mint(pod, 3000, "/", "iframe")
	otherSess := e.open(other, 3000, "iframe")

	body := openStream(t, e, previewHost(3000, key), iframeSess)
	otherBody := openStream(t, e, previewHost(3000, otherKey), otherSess)

	// Wait for the 1s Vault TTL to expire without calling handleLockPod.
	time.Sleep(1100 * time.Millisecond)

	e.srv.RevalidatePreviewSessions(context.Background())

	wantStreamEnds(t, body, "revalidate after encrypted Pod TTL expiry")
	wantStreamOpen(t, otherBody, "revalidate on sibling unlocked Pod")

	if n := e.srv.PreviewSessionCount(); n != 1 {
		t.Fatalf("%d preview sessions left after revalidate, want 1 (pod beta's)", n)
	}
	wantPreviewError(t, e.do(http.MethodGet, previewHost(3000, key), "/", withCookies(iframeSess)), http.StatusForbidden, "auth_required")
	wantPreviewError(t, e.do(http.MethodGet, previewHost(3000, key), "/", withCookies(tabSess)), http.StatusForbidden, "auth_required")
	wantPreviewError(t, e.enter(pendingTicket), http.StatusForbidden, "auth_required")

	// Lazy expiry inside revalidate must not starve Vault.SweepExpired().
	if swept := e.vt.SweepExpired(); len(swept) != 1 || swept[0] != pod.ID {
		t.Fatalf("Vault.SweepExpired() after revalidate = %v, want [%s]", swept, pod.ID)
	}

	// Deleting a Pod directly in the store and revalidating also tears down its
	// active stream and drops its session.
	delPod, delKey := e.pod("gamma-del", e.userID)
	e.backend(delPod, 3000, http.HandlerFunc(streamHandler))
	delSess := e.open(delPod, 3000, "iframe")
	delBody := openStream(t, e, previewHost(3000, delKey), delSess)
	if err := e.st.DeletePod(context.Background(), delPod.ID); err != nil {
		t.Fatalf("DeletePod: %v", err)
	}
	e.srv.RevalidatePreviewSessions(context.Background())
	wantStreamEnds(t, delBody, "revalidate after Pod deletion")
	if n := e.srv.PreviewSessionCount(); n != 1 {
		t.Fatalf("%d preview sessions left after deleting gamma, want 1 (pod beta's)", n)
	}
}

// When previewProxy.ServeHTTP encounters a locked encrypted Pod, it must close
// active preview tunnels and revoke preview sessions for that Pod before
// returning 423 pod_locked.
func TestPreviewServeHTTPClosesTunnelsAndDropsSessionsWhenPodLocked(t *testing.T) {
	e := newPreviewEnv(t, "")
	pod, key := e.encryptedPod("alpha-enc", e.userID, 1)
	other, otherKey := e.pod("beta-open", e.userID)
	host := previewHost(3000, key)

	mux := http.NewServeMux()
	mux.HandleFunc("/events", streamHandler)
	mux.HandleFunc("/", echoHeaders)
	e.backend(pod, 3000, mux)
	e.backend(other, 3000, http.HandlerFunc(streamHandler))

	dek := bytes.Repeat([]byte{0x99}, 32)
	e.vt.UnlockPodWithDEK(pod, dek)

	iframeSess := e.open(pod, 3000, "iframe")
	tabSess := e.open(pod, 3000, "tab")
	otherSess := e.open(other, 3000, "iframe")

	body := openStream(t, e, host, iframeSess)
	otherBody := openStream(t, e, previewHost(3000, otherKey), otherSess)

	// Let the 1s auto-lock expire without invoking handleLockPod.
	time.Sleep(1100 * time.Millisecond)

	// First request with a previously valid session observes the lock, closes
	// all open tunnels and drops sessions for the Pod, and answers 423 pod_locked.
	rr := e.do(http.MethodGet, host, "/", withCookies(iframeSess))
	wantPreviewError(t, rr, http.StatusLocked, "pod_locked")
	wantStreamEnds(t, body, "ServeHTTP on locked Pod")
	wantStreamOpen(t, otherBody, "ServeHTTP lock teardown on sibling Pod")

	if n := e.srv.PreviewSessionCount(); n != 1 {
		t.Fatalf("%d preview sessions left after locked ServeHTTP, want 1 (pod beta's)", n)
	}
	// Both sessions for the locked Pod were revoked: even after re-unlocking,
	// old preview cookies cannot be reused without minting a fresh ticket.
	e.vt.UnlockPodWithDEK(pod, dek)
	wantPreviewError(t, e.do(http.MethodGet, host, "/", withCookies(iframeSess)), http.StatusForbidden, "auth_required")
	wantPreviewError(t, e.do(http.MethodGet, host, "/", withCookies(tabSess)), http.StatusForbidden, "auth_required")

	freshSess := e.open(pod, 3000, "iframe")
	wantProxied(t, e.do(http.MethodGet, host, "/", withCookies(freshSess)))
}

func TestPreviewClosedOnTerminalLockoutUpdatePodAndLastBotDelete(t *testing.T) {
	t.Run("terminal WebSocket auto-lockout tears down active preview", func(t *testing.T) {
		e := newPreviewEnv(t, "")
		pod, key := e.encryptedPod("term-lock", e.userID, 1)
		e.backend(pod, 3000, http.HandlerFunc(streamHandler))
		e.vt.UnlockPodWithDEK(pod, bytes.Repeat([]byte{0x77}, 32))

		sess := e.open(pod, 3000, "iframe")
		body := openStream(t, e, previewHost(3000, key), sess)

		ts := httptest.NewServer(e.srv)
		defer ts.Close()
		conn, br := wsTestDial(t, ts.URL, "/api/pods/"+pod.ID+"/terminal/ws?mode=start")
		_ = conn.SetReadDeadline(time.Now().Add(6 * time.Second))
		if m := wsReadText(t, br); m["type"] != "ready" {
			t.Fatalf("expected terminal ready, got %+v", m)
		}

		// Wait for the 1s TTL + 2s terminal lockout ticker.
		_ = conn.SetReadDeadline(time.Now().Add(6 * time.Second))
		for {
			op, payload, err := wsReadFrameRaw(br)
			if err != nil {
				t.Fatalf("read terminal frame awaiting lockout: %v", err)
			}
			if op == 0x1 {
				var msg map[string]any
				if json.Unmarshal(payload, &msg) == nil && msg["type"] == "locked" {
					break
				}
			}
		}
		wsReadClose(t, br)

		wantStreamEnds(t, body, "terminal WebSocket auto-lockout")
		if n := e.srv.PreviewSessionCount(); n != 0 {
			t.Fatalf("%d preview sessions left after terminal lockout, want 0", n)
		}
	})

	t.Run("handleUpdatePod on locked encrypted Pod tears down active preview", func(t *testing.T) {
		e := newPreviewEnv(t, "")
		pod, key := e.encryptedPod("upd-lock", e.userID, 60)
		e.backend(pod, 3000, http.HandlerFunc(streamHandler))
		e.vt.UnlockPodWithDEK(pod, bytes.Repeat([]byte{0x88}, 32))

		sess := e.open(pod, 3000, "iframe")
		body := openStream(t, e, previewHost(3000, key), sess)

		e.vt.LockPod(pod.ID)
		rr := e.main(http.MethodPut, "/api/pods/"+pod.ID, `{"display_name":"Renamed"}`, nil)
		if rr.Code != http.StatusOK {
			t.Fatalf("PUT /api/pods/%s = %d %q", pod.ID, rr.Code, rr.Body.String())
		}
		wantStreamEnds(t, body, "handleUpdatePod while locked")
		if n := e.srv.PreviewSessionCount(); n != 0 {
			t.Fatalf("%d preview sessions left after locked UpdatePod, want 0", n)
		}
	})

	t.Run("deleting last bot puts Pod VM to sleep and tears down active preview", func(t *testing.T) {
		e := newPreviewEnv(t, "")
		pod, key := e.pod("sleep-pod", e.userID)
		bot, err := e.st.CreateBot(context.Background(), model.Bot{PodID: pod.ID, Name: "solo", DisplayName: "Solo"})
		if err != nil {
			t.Fatalf("CreateBot: %v", err)
		}
		e.backend(pod, 3000, http.HandlerFunc(streamHandler))

		sess := e.open(pod, 3000, "iframe")
		body := openStream(t, e, previewHost(3000, key), sess)

		if rr := e.main(http.MethodPost, "/api/bots/"+bot.ID+"/archive", `{"archived":true}`, nil); rr.Code != http.StatusOK {
			t.Fatalf("POST /api/bots/%s/archive = %d %q", bot.ID, rr.Code, rr.Body.String())
		}
		rr := e.main(http.MethodDelete, "/api/bots/"+bot.ID, "", nil)
		if rr.Code != http.StatusNoContent {
			t.Fatalf("DELETE /api/bots/%s = %d %q", bot.ID, rr.Code, rr.Body.String())
		}
		wantStreamEnds(t, body, "deleting last bot")
		if n := e.srv.PreviewSessionCount(); n != 0 {
			t.Fatalf("%d preview sessions left after deleting last bot, want 0", n)
		}
	})
}

// In fido mode a preview lives exactly as long as the login it was opened
// under: logging out ends it at once, open stream included.
func TestPreviewEndsOnLogout(t *testing.T) {
	e := newPreviewEnv(t, "fido")
	pod, key := e.pod("alpha", e.userID)
	e.backend(pod, 3000, http.HandlerFunc(streamHandler))
	host := previewHost(3000, key)

	// A second login of the same user, with its own preview of the same Pod.
	otherLogin, _ := e.newLogin(e.userID)
	session := e.open(pod, 3000, "iframe")
	firstLogin := e.login
	e.login = otherLogin
	otherSession := e.open(pod, 3000, "tab")
	e.login = firstLogin

	body := openStream(t, e, host, session)
	if rr := e.main(http.MethodPost, "/api/auth/logout", "", e.login); rr.Code != http.StatusOK {
		t.Fatalf("logout: %d %q", rr.Code, rr.Body.String())
	}
	wantStreamEnds(t, body, "logout")
	wantPreviewError(t, e.do(http.MethodGet, host, "/", withCookies(session)), http.StatusForbidden, "auth_required")

	// The other login is untouched and its preview reconnects.
	_ = openStream(t, e, host, otherSession)
	if n := e.srv.PreviewSessionCount(); n != 1 {
		t.Fatalf("%d preview sessions left, want 1", n)
	}
}

func TestPreviewEndsWhenTheLoginIsRevokedOrExpires(t *testing.T) {
	t.Run("session deleted from another device", func(t *testing.T) {
		e := newPreviewEnv(t, "fido")
		pod, key := e.pod("alpha", e.userID)
		e.backend(pod, 3000, http.HandlerFunc(echoHeaders))
		session := e.open(pod, 3000, "iframe")
		otherLogin, _ := e.newLogin(e.userID)
		if rr := e.main(http.MethodDelete, "/api/auth/sessions/"+e.loginID, "", otherLogin); rr.Code != http.StatusOK {
			t.Fatalf("delete session: %d %q", rr.Code, rr.Body.String())
		}
		wantPreviewError(t, e.do(http.MethodGet, previewHost(3000, key), "/", withCookies(session)), http.StatusForbidden, "auth_required")
		if n := e.srv.PreviewSessionCount(); n != 0 {
			t.Fatalf("%d preview sessions left after revocation, want 0", n)
		}
	})

	t.Run("login row removed with no hook", func(t *testing.T) {
		// Whatever deletes the login (CLI revoke-all, pruning), the next
		// request notices: the check is per request, not event-driven.
		e := newPreviewEnv(t, "fido")
		pod, key := e.pod("alpha", e.userID)
		e.backend(pod, 3000, http.HandlerFunc(echoHeaders))
		session := e.open(pod, 3000, "iframe")
		wantProxied(t, e.do(http.MethodGet, previewHost(3000, key), "/", withCookies(session)))
		if _, err := e.st.RevokeAllAuthSessions(context.Background()); err != nil {
			t.Fatalf("RevokeAllAuthSessions: %v", err)
		}
		wantPreviewError(t, e.do(http.MethodGet, previewHost(3000, key), "/", withCookies(session)), http.StatusForbidden, "auth_required")
	})

	t.Run("login expires", func(t *testing.T) {
		e := newPreviewEnv(t, "fido")
		pod, key := e.pod("alpha", e.userID)
		e.backend(pod, 3000, http.HandlerFunc(echoHeaders))
		start := time.Now()
		session := e.open(pod, 3000, "iframe")
		// Logins last 7 days by default; advance in 12h steps (< 24h previewIdleTTL)
		// so s.lastUsed stays fresh and sessionValid exercises login.ExpiresAt.
		for h := 12; h <= 6*24+12; h += 12 {
			tVal := start.Add(time.Duration(h) * time.Hour)
			e.srv.SetPreviewClock(func() time.Time { return tVal })
			wantProxied(t, e.do(http.MethodGet, previewHost(3000, key), "/", withCookies(session)))
		}
		expiredAt := start.Add(7*24*time.Hour + 6*time.Hour) // 18h since last touch (< 24h idle TTL), > 7d login TTL
		e.srv.SetPreviewClock(func() time.Time { return expiredAt })
		wantPreviewError(t, e.do(http.MethodGet, previewHost(3000, key), "/", withCookies(session)), http.StatusForbidden, "auth_required")
	})
}

// Proxy and dev modes have no login row to check, so a preview lives only
// while the main app keeps saying the user is still there.
func TestPreviewKeepaliveOutsideFidoMode(t *testing.T) {
	for _, mode := range []string{"dev", "proxy"} {
		t.Run(mode, func(t *testing.T) {
			e := newPreviewEnv(t, mode)
			pod, key := e.pod("alpha", e.userID)
			e.backend(pod, 3000, http.HandlerFunc(echoHeaders))
			host := previewHost(3000, key)
			start := time.Now()
			now := start
			e.srv.SetPreviewClock(func() time.Time { return now })
			session := e.open(pod, 3000, "iframe")

			now = start.Add(4 * time.Minute)
			wantProxied(t, e.do(http.MethodGet, host, "/", withCookies(session)))
			// Using the preview does not extend it; only the main app can.
			rr := e.main(http.MethodPost, "/api/pods/"+pod.ID+"/preview/keepalive", "", nil)
			if rr.Code != http.StatusOK || !strings.Contains(rr.Body.String(), `"sessions":1`) {
				t.Fatalf("keepalive: %d %q", rr.Code, rr.Body.String())
			}
			now = start.Add(8 * time.Minute)
			wantProxied(t, e.do(http.MethodGet, host, "/", withCookies(session)))
			now = start.Add(10 * time.Minute)
			wantPreviewError(t, e.do(http.MethodGet, host, "/", withCookies(session)), http.StatusForbidden, "auth_required")
		})
	}
}

// The ticket, keepalive, and all other state-changing endpoints sit behind the
// main app's CSRF guard across every auth mode (fido, proxy, and dev), so a
// page served from a Pod cannot mint itself tickets or invoke control-plane writes.
func TestPreviewTicketEndpointRejectsCrossOriginCallers(t *testing.T) {
	for _, mode := range []string{"fido", "proxy", "dev"} {
		t.Run(mode, func(t *testing.T) {
			e := newPreviewEnv(t, mode)
			pod, key := e.pod("alpha", e.userID)

			attachAuth := func(req *http.Request) {
				req.Host = "ratchet.test"
				if e.login != nil {
					req.AddCookie(e.login)
				}
				if mode == "proxy" {
					req.Header.Set("X-Auth-Request-Email", previewTestUser)
				}
			}

			// Cross-origin Origin headers (including a sibling preview host,
			// an external site, and a sandboxed "null" origin) are rejected.
			for _, origin := range []string{"https://" + previewHost(3000, key), "https://evil.example", "null"} {
				for _, method := range []string{http.MethodPost, http.MethodPut, http.MethodPatch, http.MethodDelete} {
					req := httptest.NewRequest(method, previewMainOrigin+"/api/pods/"+pod.ID+"/preview/sessions", strings.NewReader(`{"port":3000}`))
					attachAuth(req)
					req.Header.Set("Origin", origin)
					rr := httptest.NewRecorder()
					e.srv.ServeHTTP(rr, req)
					if rr.Code != http.StatusForbidden {
						t.Errorf("%s %s from Origin=%s: %d, want 403", mode, method, origin, rr.Code)
					}
				}
			}

			// Cross-site and sibling-subdomain Sec-Fetch-Site values are
			// rejected even if Origin is absent.
			for _, site := range []string{"same-site", "cross-site"} {
				req := httptest.NewRequest(http.MethodPost, previewMainOrigin+"/api/pods/"+pod.ID+"/preview/sessions", strings.NewReader(`{"port":3000}`))
				attachAuth(req)
				req.Header.Set("Sec-Fetch-Site", site)
				rr := httptest.NewRecorder()
				e.srv.ServeHTTP(rr, req)
				if rr.Code != http.StatusForbidden {
					t.Errorf("%s Sec-Fetch-Site=%s: %d, want 403", mode, site, rr.Code)
				}
			}

			// Headerless callers (neither Origin nor Sec-Fetch-Site):
			// rejected in fido mode, allowed for non-browser CLI callers in proxy/dev.
			req := httptest.NewRequest(http.MethodPost, previewMainOrigin+"/api/pods/"+pod.ID+"/preview/sessions", strings.NewReader(`{"port":3000}`))
			attachAuth(req)
			rr := httptest.NewRecorder()
			e.srv.ServeHTTP(rr, req)
			wantCode := http.StatusOK
			if mode == "fido" {
				wantCode = http.StatusForbidden
			}
			if rr.Code != wantCode {
				t.Errorf("%s headerless POST: %d (%s), want %d", mode, rr.Code, rr.Body.String(), wantCode)
			}

			// Unauthenticated requests still fail with 401 in fido and proxy modes.
			if mode != "dev" {
				unauth := httptest.NewRequest(http.MethodPost, previewMainOrigin+"/api/pods/"+pod.ID+"/preview/sessions", strings.NewReader(`{"port":3000}`))
				unauth.Host = "ratchet.test"
				unauth.Header.Set("Origin", previewMainOrigin)
				rrUnauth := httptest.NewRecorder()
				e.srv.ServeHTTP(rrUnauth, unauth)
				if rrUnauth.Code != http.StatusUnauthorized {
					t.Errorf("%s unauthenticated POST: %d, want 401", mode, rrUnauth.Code)
				}
			}
		})
	}
}

func TestGetPodPreviewInfo(t *testing.T) {
	e := newPreviewEnv(t, "")
	pod, key := e.pod("alpha", e.userID)
	theirs, _ := e.pod("theirs", e.otherID)

	rr := e.main(http.MethodGet, "/api/pods/"+pod.ID+"/preview", "", nil)
	if rr.Code != http.StatusOK {
		t.Fatalf("status = %d %q", rr.Code, rr.Body.String())
	}
	var info struct {
		Enabled        bool   `json:"enabled"`
		Domain         string `json:"domain"`
		OriginTemplate string `json:"origin_template"`
	}
	if err := json.Unmarshal(rr.Body.Bytes(), &info); err != nil {
		t.Fatalf("decode: %v", err)
	}
	want := "https://{port}-" + key + "." + previewTestDomain
	if !info.Enabled || info.Domain != previewTestDomain || info.OriginTemplate != want {
		t.Fatalf("info = %+v, want origin_template %q", info, want)
	}
	// The ticket URL is on that origin.
	if u := e.mint(pod, 8080, "/x", "tab"); u.Scheme+"://"+u.Host != strings.Replace(want, "{port}", "8080", 1) || u.Query().Get("next") != "/x" {
		t.Fatalf("ticket url = %s", u)
	}

	// Another user's Pod is not found.
	if rr := e.main(http.MethodGet, "/api/pods/"+theirs.ID+"/preview", "", nil); rr.Code != http.StatusNotFound {
		t.Fatalf("other user's pod status = %d, want 404", rr.Code)
	}

	// The app shows its Preview view only when /api/me says so.
	if rr := e.main(http.MethodGet, "/api/me", "", nil); rr.Code != http.StatusOK || !strings.Contains(rr.Body.String(), `"preview_enabled":true`) {
		t.Fatalf("/api/me = %d %q, want preview_enabled true", rr.Code, rr.Body.String())
	}
}

// Before it loads the frame, the app probes the preview origin with a no-cors
// request that carries no cookie, to tell "cannot connect" (DNS, certificate)
// from everything else. The probe must get an HTTP answer without a session,
// must not reach the Pod, and must not be answered by the main app.
func TestPreviewReachabilityProbeNeedsNoSession(t *testing.T) {
	e := newPreviewEnv(t, "")
	pod, key := e.pod("alpha", e.userID)
	e.backend(pod, 3000, http.HandlerFunc(echoHeaders))

	rr := e.do(http.MethodGet, previewHost(3000, key), "/__ratchet_preview/ping")
	wantPreviewError(t, rr, http.StatusNotFound, "not_found")
	if n := e.sb.totalDials(); n != 0 {
		t.Fatalf("the probe dialled the Pod %d times", n)
	}
}

func TestPreviewDisabledWithoutADomain(t *testing.T) {
	st, err := store.Open(filepath.Join(t.TempDir(), "ratchet.db"))
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })
	u, _ := st.EnsureUser(context.Background(), previewTestUser, previewTestUser, model.UserRoleAdmin)
	pod, err := st.CreatePod(context.Background(), model.Pod{Slug: "alpha", OwnerUserID: u.ID})
	if err != nil {
		t.Fatalf("CreatePod: %v", err)
	}
	sb := newPreviewSandbox()
	srv := server.New(server.Deps{
		Cfg:             config.Config{AuthMode: "dev", DevUser: previewTestUser},
		Store:           st,
		Sandbox:         sb,
		AuthMiddleware:  auth.DevMiddleware(previewTestUser),
		UserFromContext: auth.UserFromContext,
	})
	serve := func(method, host, path, body string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(method, path, strings.NewReader(body))
		if host != "" {
			req.Host = host
		}
		rr := httptest.NewRecorder()
		srv.ServeHTTP(rr, req)
		return rr
	}

	if rr := serve(http.MethodGet, "", "/api/pods/"+pod.ID+"/preview", ""); rr.Code != http.StatusOK || strings.TrimSpace(rr.Body.String()) != `{"enabled":false}` {
		t.Fatalf("disabled info = %d %q", rr.Code, rr.Body.String())
	}
	for _, path := range []string{"/preview/sessions", "/preview/keepalive"} {
		if rr := serve(http.MethodPost, "", "/api/pods/"+pod.ID+path, `{"port":3000}`); rr.Code != http.StatusNotFound {
			t.Fatalf("%s with Preview disabled: %d, want 404", path, rr.Code)
		}
	}
	if rr := serve(http.MethodGet, "", "/api/me", ""); rr.Code != http.StatusOK || !strings.Contains(rr.Body.String(), `"preview_enabled":false`) {
		t.Fatalf("/api/me = %d %q, want preview_enabled false", rr.Code, rr.Body.String())
	}
	// With no preview domain, a preview-shaped hostname is just the main app.
	rr := serve(http.MethodGet, "3000-aaaaaaaaaaaaaaaa.preview.test", "/healthz", "")
	if rr.Code != http.StatusOK || rr.Header().Get("X-Ratchet-Preview-Error") != "" {
		t.Fatalf("preview handler ran with Preview disabled: %d %q", rr.Code, rr.Body.String())
	}
	if n := sb.totalDials(); n != 0 {
		t.Fatalf("%d tunnel(s) dialed with Preview disabled", n)
	}
}

func TestPreviewBookmarksAPI(t *testing.T) {
	e := newPreviewEnv(t, "")
	pod, _ := e.pod("alpha", e.userID)
	theirs, _ := e.pod("theirs", e.otherID)
	base := "/api/pods/" + pod.ID + "/preview/bookmarks"

	rr := e.main(http.MethodPost, base, `{"name":"  App  ","port":3000}`, nil)
	if rr.Code != http.StatusCreated {
		t.Fatalf("create = %d %q", rr.Code, rr.Body.String())
	}
	var created model.PreviewBookmark
	if err := json.Unmarshal(rr.Body.Bytes(), &created); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if created.ID == "" || created.Name != "App" || created.Port != 3000 || created.Path != "/" || created.PodID != pod.ID {
		t.Fatalf("created = %+v", created)
	}

	for name, body := range map[string]string{
		"no name":       `{"name":" ","port":3000}`,
		"long name":     `{"name":"` + strings.Repeat("n", 101) + `","port":3000}`,
		"control char":  `{"name":"a\nb","port":3000}`,
		"port zero":     `{"name":"x","port":0}`,
		"port too big":  `{"name":"x","port":65536}`,
		"relative path": `{"name":"x","port":3000,"path":"docs"}`,
		"other host":    `{"name":"x","port":3000,"path":"//evil.example/"}`,
		"absolute url":  `{"name":"x","port":3000,"path":"https://evil.example/"}`,
		"reserved path": `{"name":"x","port":3000,"path":"/__ratchet_preview/enter"}`,
		"long path":     `{"name":"x","port":3000,"path":"/` + strings.Repeat("p", 2048) + `"}`,
		"not json":      `nope`,
	} {
		if rr := e.main(http.MethodPost, base, body, nil); rr.Code != http.StatusBadRequest {
			t.Errorf("create with %s = %d, want 400", name, rr.Code)
		}
		if rr := e.main(http.MethodPut, base+"/"+created.ID, body, nil); rr.Code != http.StatusBadRequest {
			t.Errorf("update with %s = %d, want 400", name, rr.Code)
		}
	}

	if rr := e.main(http.MethodPut, base+"/"+created.ID, `{"name":"Docs","port":8000,"path":"/docs?x=1"}`, nil); rr.Code != http.StatusOK {
		t.Fatalf("update = %d %q", rr.Code, rr.Body.String())
	}
	rr = e.main(http.MethodGet, base, "", nil)
	var list struct {
		Bookmarks []model.PreviewBookmark `json:"bookmarks"`
	}
	if err := json.Unmarshal(rr.Body.Bytes(), &list); err != nil || rr.Code != http.StatusOK {
		t.Fatalf("list = %d %q (%v)", rr.Code, rr.Body.String(), err)
	}
	if len(list.Bookmarks) != 1 || list.Bookmarks[0].Name != "Docs" || list.Bookmarks[0].Port != 8000 || list.Bookmarks[0].Path != "/docs?x=1" {
		t.Fatalf("list = %+v", list.Bookmarks)
	}

	// Another user's Pod does not exist as far as this user can tell, and a
	// bookmark ID is no use through a different Pod.
	other := "/api/pods/" + theirs.ID + "/preview/bookmarks"
	for _, c := range []struct{ method, path, body string }{
		{http.MethodGet, other, ""},
		{http.MethodPost, other, `{"name":"x","port":3000}`},
		{http.MethodPut, other + "/" + created.ID, `{"name":"x","port":3000}`},
		{http.MethodDelete, other + "/" + created.ID, ""},
	} {
		if rr := e.main(c.method, c.path, c.body, nil); rr.Code != http.StatusNotFound {
			t.Errorf("%s %s = %d, want 404", c.method, c.path, rr.Code)
		}
	}
	if rr := e.main(http.MethodPut, base+"/no-such-id", `{"name":"x","port":3000}`, nil); rr.Code != http.StatusNotFound {
		t.Errorf("update of an unknown bookmark = %d, want 404", rr.Code)
	}

	if rr := e.main(http.MethodDelete, base+"/"+created.ID, "", nil); rr.Code != http.StatusNoContent {
		t.Fatalf("delete = %d %q", rr.Code, rr.Body.String())
	}
	if rr := e.main(http.MethodDelete, base+"/"+created.ID, "", nil); rr.Code != http.StatusNotFound {
		t.Fatalf("second delete = %d, want 404", rr.Code)
	}

	// The per-Pod cap.
	for i := 0; i < 100; i++ {
		if rr := e.main(http.MethodPost, base, `{"name":"b","port":3000}`, nil); rr.Code != http.StatusCreated {
			t.Fatalf("create #%d = %d %q", i, rr.Code, rr.Body.String())
		}
	}
	if rr := e.main(http.MethodPost, base, `{"name":"one too many","port":3000}`, nil); rr.Code != http.StatusConflict {
		t.Fatalf("create past the cap = %d, want 409", rr.Code)
	}
}

func TestPreviewEnterSpentTicketSessionFallback(t *testing.T) {
	t.Run("replayed spent or expired ticket with valid cookie redirects cleanly", func(t *testing.T) {
		e := newPreviewEnv(t, "")
		podA, keyA := e.pod("alpha", e.userID)
		podB, keyB := e.pod("beta", e.userID)
		e.backend(podA, 3000, http.HandlerFunc(echoHeaders))
		e.backend(podA, 4000, http.HandlerFunc(echoHeaders))
		e.backend(podB, 3000, http.HandlerFunc(echoHeaders))

		start := time.Now()
		setClock := func(tVal time.Time) {
			e.srv.SetPreviewClock(func() time.Time { return tVal })
		}
		setClock(start)

		u := e.mint(podA, 3000, "/dashboard?tab=logs", "iframe")
		first := e.enter(u)
		if first.Code != http.StatusSeeOther || first.Header().Get("Location") != "/dashboard?tab=logs" {
			t.Fatalf("first enter: %d Location %q", first.Code, first.Header().Get("Location"))
		}
		cookies := first.Result().Cookies()
		if len(cookies) != 1 {
			t.Fatalf("first enter set %d cookies, want 1", len(cookies))
		}
		sessA := cookies[0]

		// Replaying the spent ticket URL WITHOUT the preview cookie still fails 403.
		wantPreviewError(t, e.enter(u), http.StatusForbidden, "auth_required")

		// Replaying the spent ticket URL WITH the valid preview cookie redirects 303 to next
		// with Cache-Control: no-store, Referrer-Policy: no-referrer, and frame-ancestors CSP.
		replay := e.do(http.MethodGet, u.Host, u.RequestURI(), withCookies(sessA))
		if replay.Code != http.StatusSeeOther || replay.Header().Get("Location") != "/dashboard?tab=logs" {
			t.Fatalf("spent ticket replay with valid cookie: %d Location %q, want 303 /dashboard?tab=logs (body %q)",
				replay.Code, replay.Header().Get("Location"), replay.Body.String())
		}
		if replay.Header().Get("X-Ratchet-Preview-Error") != "" {
			t.Errorf("unexpected error header %q", replay.Header().Get("X-Ratchet-Preview-Error"))
		}
		if replay.Header().Get("Cache-Control") != "no-store" || replay.Header().Get("Referrer-Policy") != "no-referrer" {
			t.Errorf("missing safe redirect headers: %v", replay.Header())
		}
		if got := replay.Header().Values("X-Frame-Options"); len(got) != 0 {
			t.Errorf("X-Frame-Options = %v, want none", got)
		}
		if got := replay.Header().Values("Content-Security-Policy"); strings.Join(got, " | ") != "frame-ancestors "+previewMainOrigin {
			t.Errorf("CSP = %q, want frame-ancestors %s", got, previewMainOrigin)
		}

		// Fragment routes containing dot-segments or double slashes must be preserved
		// verbatim in Location (never cleaned across '#' into /__ratchet_preview/enter).
		for _, fragNext := range []string{
			"/foo#/../../__ratchet_preview/enter",
			"/app#/a/../b",
			"/dir/?k=1#/foo//bar",
		} {
			fragTicket := e.mint(podA, 3000, fragNext, "iframe")
			firstFrag := e.enter(fragTicket)
			if firstFrag.Code != http.StatusSeeOther || firstFrag.Header().Get("Location") != fragNext {
				t.Fatalf("first enter with fragment %q: got %d Location %q", fragNext, firstFrag.Code, firstFrag.Header().Get("Location"))
			}
			sessA = firstFrag.Result().Cookies()[0]
			replayFrag := e.do(http.MethodGet, fragTicket.Host, fragTicket.RequestURI(), withCookies(sessA))
			if replayFrag.Code != http.StatusSeeOther || replayFrag.Header().Get("Location") != fragNext {
				t.Fatalf("replay enter with fragment %q: got %d Location %q", fragNext, replayFrag.Code, replayFrag.Header().Get("Location"))
			}
		}

		// An unredeemed ticket that expired past previewTicketTTL (30s) also falls back
		// when the caller already holds an active preview session cookie.
		expiredTicketURL := e.mint(podA, 3000, "/after-ttl", "iframe")
		setClock(start.Add(45 * time.Second))
		wantPreviewError(t, e.enter(expiredTicketURL), http.StatusForbidden, "auth_required")
		expiredReplay := e.do(http.MethodGet, expiredTicketURL.Host, expiredTicketURL.RequestURI(), withCookies(sessA))
		if expiredReplay.Code != http.StatusSeeOther || expiredReplay.Header().Get("Location") != "/after-ttl" {
			t.Fatalf("expired ticket with active cookie: %d Location %q, want 303 /after-ttl",
				expiredReplay.Code, expiredReplay.Header().Get("Location"))
		}

		// Cookie for a DIFFERENT Pod or a DIFFERENT port of the same Pod must NOT satisfy enter.
		sessB := e.open(podB, 3000, "iframe")
		sessA4000 := e.open(podA, 4000, "iframe")
		wantPreviewError(t, e.do(http.MethodGet, u.Host, u.RequestURI(), withCookies(sessB)), http.StatusForbidden, "auth_required")
		wantPreviewError(t, e.do(http.MethodGet, u.Host, u.RequestURI(), withCookies(sessA4000)), http.StatusForbidden, "auth_required")
		wantPreviewError(t, e.do(http.MethodGet, previewHost(3000, keyB), u.RequestURI(), withCookies(sessA)), http.StatusForbidden, "auth_required")
		wantPreviewError(t, e.do(http.MethodGet, previewHost(4000, keyA), u.RequestURI(), withCookies(sessA)), http.StatusForbidden, "auth_required")

		// Invalid or reserved next paths (including dot-segment and percent-encoded
		// reserved-prefix variants) must fail 400 on mint and 403 auth_required on enter
		// even WITH a valid cookie.
		reservedVariants := []string{
			"/__ratchet_preview/",
			"/__ratchet_preview/enter",
			"/__ratchet_preview/ping",
			"/./__ratchet_preview/enter",
			"/a/../__ratchet_preview/enter",
			"/%5f%5fratchet_preview/enter",
			"/__ratchet_preview%2fenter",
			"/%2e/__ratchet_preview/enter",
			"/__ratchet_preview/.",
			"/__ratchet_preview/a/..",
		}
		for _, reservedPath := range reservedVariants {
			body, _ := json.Marshal(map[string]any{"port": 3000, "path": reservedPath, "mode": "iframe"})
			if rr := e.main(http.MethodPost, "/api/pods/"+podA.ID+"/preview/sessions", string(body), e.login); rr.Code != http.StatusBadRequest {
				t.Errorf("mint with reserved path %q: got %d, want 400", reservedPath, rr.Code)
			}
		}
		for _, badNext := range append([]string{
			"//evil.com",
			"/\\evil.com",
			"https://evil.com",
			"https://evil.com/path",
			"evil/path",
			"/a\r\nSet-Cookie: x=1",
			"/a\nb",
		}, reservedVariants...) {
			badURL := *u
			q := badURL.Query()
			q.Set("next", badNext)
			badURL.RawQuery = q.Encode()
			rr := e.do(http.MethodGet, badURL.Host, badURL.RequestURI(), withCookies(sessA))
			wantPreviewError(t, rr, http.StatusForbidden, "auth_required")
			if rr.Header().Get("Location") != "" {
				t.Errorf("bad next %q redirected to %q", badNext, rr.Header().Get("Location"))
			}
		}

		// Presenting a VALID (unspent) ticket minted for a different Pod or different port
		// MUST fail 403 and NEVER silently fall back to the caller's valid cookie for podA:3000.
		wrongPodTicket := e.mint(podB, 3000, "/ok", "iframe")
		wantPreviewError(t, e.do(http.MethodGet, previewHost(3000, keyA), wrongPodTicket.RequestURI(), withCookies(sessA)), http.StatusForbidden, "auth_required")
		// And that misused ticket was consumed, so it cannot be redeemed on podB without a cookie either.
		wantPreviewError(t, e.enter(wrongPodTicket), http.StatusForbidden, "auth_required")

		wrongPortTicket := e.mint(podA, 4000, "/ok", "iframe")
		wantPreviewError(t, e.do(http.MethodGet, previewHost(3000, keyA), wrongPortTicket.RequestURI(), withCookies(sessA)), http.StatusForbidden, "auth_required")
		wantPreviewError(t, e.enter(wrongPortTicket), http.StatusForbidden, "auth_required")

		// Once keepalive TTL expires in dev/proxy mode, replaying the spent ticket with the expired cookie fails 403.
		setClock(start.Add(6 * time.Minute))
		wantPreviewError(t, e.do(http.MethodGet, u.Host, u.RequestURI(), withCookies(sessA)), http.StatusForbidden, "auth_required")
	})

	t.Run("revoked login, idle expiry, and locked pod reject spent ticket replay", func(t *testing.T) {
		e := newPreviewEnv(t, "fido")
		pod, key := e.encryptedPod("alpha-enc", e.userID, 1)
		e.backend(pod, 3000, http.HandlerFunc(echoHeaders))
		host := previewHost(3000, key)

		dek := bytes.Repeat([]byte{0x55}, 32)
		e.vt.UnlockPodWithDEK(pod, dek)

		u := e.mint(pod, 3000, "/secret", "iframe")
		first := e.enter(u)
		if first.Code != http.StatusSeeOther {
			t.Fatalf("first enter: %d", first.Code)
		}
		sess := first.Result().Cookies()[0]

		// While unlocked and logged in, replaying spent ticket redirects 303.
		if rr := e.do(http.MethodGet, host, u.RequestURI(), withCookies(sess)); rr.Code != http.StatusSeeOther || rr.Header().Get("Location") != "/secret" {
			t.Fatalf("unlocked replay: %d Location %q, want 303 /secret", rr.Code, rr.Header().Get("Location"))
		}

		// Let the 1s Vault auto-lock expire: spent ticket replay observes the lock,
		// drops sessions for the Pod, and returns 423 pod_locked (then 403 once dropped).
		time.Sleep(1100 * time.Millisecond)
		wantPreviewError(t, e.do(http.MethodGet, host, u.RequestURI(), withCookies(sess)), http.StatusLocked, "pod_locked")
		e.vt.UnlockPodWithDEK(pod, dek)
		wantPreviewError(t, e.do(http.MethodGet, host, u.RequestURI(), withCookies(sess)), http.StatusForbidden, "auth_required")

		// Mint a fresh session, verify idle expiry (>24h) rejects spent ticket replay.
		baseNow := time.Now()
		setClock := func(tVal time.Time) {
			e.srv.SetPreviewClock(func() time.Time { return tVal })
		}
		setClock(baseNow)
		e.vt.UnlockPodWithDEK(pod, dek)
		openPod, _ := e.pod("beta-fido", e.userID)
		e.backend(openPod, 3000, http.HandlerFunc(echoHeaders))
		uOpen := e.mint(openPod, 3000, "/app", "iframe")
		firstOpen := e.enter(uOpen)
		sessOpen := firstOpen.Result().Cookies()[0]

		// Touch at baseNow, then jump 25h (> 24h previewIdleTTL, while 7d FIDO login is still valid).
		if rr := e.do(http.MethodGet, uOpen.Host, uOpen.RequestURI(), withCookies(sessOpen)); rr.Code != http.StatusSeeOther {
			t.Fatalf("replay before idle TTL: %d", rr.Code)
		}
		setClock(baseNow.Add(25 * time.Hour))
		wantPreviewError(t, e.do(http.MethodGet, uOpen.Host, uOpen.RequestURI(), withCookies(sessOpen)), http.StatusForbidden, "auth_required")

		// Mint another session and revoke the underlying FIDO login session -> 403 auth_required.
		setClock(baseNow)
		uRevoke := e.mint(openPod, 3000, "/app", "iframe")
		sessRevoke := e.enter(uRevoke).Result().Cookies()[0]
		if _, err := e.st.RevokeAllAuthSessions(context.Background()); err != nil {
			t.Fatalf("RevokeAllAuthSessions: %v", err)
		}
		wantPreviewError(t, e.do(http.MethodGet, uRevoke.Host, uRevoke.RequestURI(), withCookies(sessRevoke)), http.StatusForbidden, "auth_required")
	})
}
