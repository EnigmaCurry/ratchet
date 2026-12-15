package server_test

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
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
	userID  string
	otherID string
}

// newPreviewEnv builds a dev-mode server with Preview enabled. authMode
// overrides the auth mode ("" means dev).
func newPreviewEnv(t *testing.T, authMode string) *previewEnv {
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
	sb := newPreviewSandbox()
	srv := server.New(server.Deps{
		Cfg: config.Config{
			AuthMode:      authMode,
			DevUser:       previewTestUser,
			PreviewDomain: previewTestDomain,
			ListenAddr:    "127.0.0.1:8443",
		},
		Store:           st,
		Sandbox:         sb,
		AuthMiddleware:  auth.DevMiddleware(previewTestUser),
		UserFromContext: auth.UserFromContext,
	})
	return &previewEnv{t: t, srv: srv, st: st, sb: sb, userID: u.ID, otherID: other.ID}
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
func (e *previewEnv) do(method, host, path string, mod func(*http.Request)) *httptest.ResponseRecorder {
	e.t.Helper()
	req := httptest.NewRequest(method, "http://"+host+path, nil)
	req.Host = host
	if mod != nil {
		mod(req)
	}
	rr := httptest.NewRecorder()
	e.srv.ServeHTTP(rr, req)
	return rr
}

func wantPreviewError(t *testing.T, rr *httptest.ResponseRecorder, status int, code string) {
	t.Helper()
	if rr.Code != status || rr.Header().Get("X-Ratchet-Preview-Error") != code {
		t.Fatalf("got %d %q, want %d %q (body %q)", rr.Code, rr.Header().Get("X-Ratchet-Preview-Error"), status, code, rr.Body.String())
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

	rr := e.do(http.MethodGet, host, "/some/path?q=1", func(r *http.Request) {
		r.Header.Set("Origin", "http://"+host)
		r.Header.Set("Referer", "http://"+host+"/page?x=1")
		r.Header.Set("X-Forwarded-For", "203.0.113.9")
	})
	if rr.Code != http.StatusOK {
		t.Fatalf("status = %d, body %q", rr.Code, rr.Body.String())
	}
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
	// The main app's framing ban must not be stamped on proxied pages.
	if got := rr.Header().Get("X-Frame-Options"); got != "" {
		t.Errorf("X-Frame-Options = %q on a proxied response, want none", got)
	}
}

func TestPreviewLeavesAForeignOriginAlone(t *testing.T) {
	e := newPreviewEnv(t, "")
	pod, key := e.pod("alpha", e.userID)
	e.backend(pod, 3000, http.HandlerFunc(echoHeaders))

	rr := e.do(http.MethodGet, previewHost(3000, key), "/", func(r *http.Request) {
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

	for i := 0; i < 3; i++ {
		if got := e.do(http.MethodGet, previewHost(3000, keyA), "/", nil).Body.String(); got != "from A" {
			t.Fatalf("round %d: pod A's hostname served %q", i, got)
		}
		if got := e.do(http.MethodGet, previewHost(3000, keyB), "/", nil).Body.String(); got != "from B" {
			t.Fatalf("round %d: pod B's hostname served %q", i, got)
		}
	}
	// Keep-alive works within a Pod (one dial each), so the bodies above were
	// served over pooled connections and still never crossed.
	if a, b := e.sb.dialCount(podA.ID, 3000), e.sb.dialCount(podB.ID, 3000); a != 1 || b != 1 {
		t.Fatalf("dials = %d to A, %d to B; want 1 each", a, b)
	}
}

func TestPreviewIsOwnerOnly(t *testing.T) {
	e := newPreviewEnv(t, "")
	pod, key := e.pod("theirs", e.otherID)
	e.backend(pod, 3000, http.HandlerFunc(echoHeaders))

	// Another user's Pod answers exactly like a Pod that does not exist.
	wantPreviewError(t, e.do(http.MethodGet, previewHost(3000, key), "/", nil), http.StatusNotFound, "not_found")
	wantPreviewError(t, e.do(http.MethodGet, previewHost(3000, "aaaaaaaaaaaaaaaa"), "/", nil), http.StatusNotFound, "not_found")
	if n := e.sb.totalDials(); n != 0 {
		t.Fatalf("%d tunnel(s) dialed for requests that were refused", n)
	}
}

// Until preview sessions exist, only the dev bypass may reach a Pod. Every
// other auth mode is refused before the Pod is even looked up.
func TestPreviewRefusesNonDevAuthModes(t *testing.T) {
	for _, mode := range []string{"fido", "proxy"} {
		t.Run(mode, func(t *testing.T) {
			e := newPreviewEnv(t, mode)
			pod, key := e.pod("alpha", e.userID)
			e.backend(pod, 3000, http.HandlerFunc(echoHeaders))
			wantPreviewError(t, e.do(http.MethodGet, previewHost(3000, key), "/", nil), http.StatusForbidden, "auth_required")
			if n := e.sb.totalDials(); n != 0 {
				t.Fatalf("%d tunnel(s) dialed in %s mode", n, mode)
			}
		})
	}
}

func TestPreviewHostNeverServesTheMainApp(t *testing.T) {
	e := newPreviewEnv(t, "")
	pod, key := e.pod("alpha", e.userID)
	e.backend(pod, 3000, http.HandlerFunc(echoHeaders))

	// On a valid target, /api/* and /healthz go to the Pod, not to Ratchet.
	for _, path := range []string{"/api/me", "/healthz", "/api/pods"} {
		rr := e.do(http.MethodGet, previewHost(3000, key), path, nil)
		if rr.Code != http.StatusOK || !strings.Contains(rr.Body.String(), `"host":"localhost:3000"`) {
			t.Errorf("%s on a preview host was not proxied to the Pod: %d %q", path, rr.Code, rr.Body.String())
		}
	}
	// Anything else on the preview domain is a preview 404, never the app.
	for _, host := range []string{previewTestDomain, "www." + previewTestDomain, "3000-short." + previewTestDomain} {
		for _, path := range []string{"/", "/api/me", "/healthz"} {
			wantPreviewError(t, e.do(http.MethodGet, host, path, nil), http.StatusNotFound, "not_found")
		}
	}
	// The reserved prefix is never proxied.
	before := e.sb.totalDials()
	for _, path := range []string{"/__ratchet_preview/", "/__ratchet_preview/enter", "/__ratchet_preview/x/y"} {
		wantPreviewError(t, e.do(http.MethodGet, previewHost(3000, key), path, nil), http.StatusNotFound, "not_found")
		wantPreviewError(t, e.do(http.MethodPost, previewHost(3000, key), path, nil), http.StatusNotFound, "not_found")
	}
	if n := e.sb.totalDials(); n != before {
		t.Fatalf("the reserved prefix reached the Pod (%d new dial(s))", n-before)
	}
}

func TestMainHostNeverProxies(t *testing.T) {
	e := newPreviewEnv(t, "")
	pod, key := e.pod("alpha", e.userID)
	e.backend(pod, 3000, http.HandlerFunc(echoHeaders))

	rr := e.do(http.MethodGet, "ratchet.test", "/healthz", nil)
	if rr.Code != http.StatusOK || !strings.Contains(rr.Body.String(), `"ok":true`) {
		t.Fatalf("main host /healthz = %d %q", rr.Code, rr.Body.String())
	}
	// Outside proxy mode X-Forwarded-Host is not trusted, so it cannot steer
	// a main-host request into the preview handler...
	rr = e.do(http.MethodGet, "ratchet.test", "/healthz", func(r *http.Request) {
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
	if n := e.sb.totalDials(); n != 0 {
		t.Fatalf("%d tunnel(s) dialed", n)
	}
}

func TestPreviewErrorPages(t *testing.T) {
	e := newPreviewEnv(t, "")
	pod, key := e.pod("alpha", e.userID)

	// Nothing listening: a retrying page, but only for GET.
	rr := e.do(http.MethodGet, previewHost(4000, key), "/", nil)
	wantPreviewError(t, rr, http.StatusBadGateway, "port_refused")
	if !strings.Contains(rr.Body.String(), `http-equiv="refresh"`) || !strings.Contains(rr.Body.String(), "port 4000") {
		t.Errorf("refused page should name the port and retry: %q", rr.Body.String())
	}
	if rr.Header().Get("Cache-Control") != "no-store" {
		t.Errorf("error pages must not be cached, Cache-Control = %q", rr.Header().Get("Cache-Control"))
	}
	rr = e.do(http.MethodPost, previewHost(4000, key), "/", nil)
	wantPreviewError(t, rr, http.StatusBadGateway, "port_refused")
	if strings.Contains(rr.Body.String(), `http-equiv="refresh"`) {
		t.Error("a refused POST must not auto-retry")
	}

	e.sb.mu.Lock()
	e.sb.asleep[pod.ID] = true
	e.sb.mu.Unlock()
	wantPreviewError(t, e.do(http.MethodGet, previewHost(4000, key), "/", nil), http.StatusServiceUnavailable, "pod_asleep")
}

func TestPreviewKeepsRedirectsOnThePreviewHost(t *testing.T) {
	e := newPreviewEnv(t, "")
	pod, key := e.pod("alpha", e.userID)
	e.backend(pod, 3000, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Location", r.URL.Query().Get("to"))
		w.WriteHeader(http.StatusFound)
	}))
	for to, want := range map[string]string{
		"http://localhost:3000/login?next=%2F": "/login?next=%2F",
		"http://127.0.0.1:3000":                "/",
		"/already/relative":                    "/already/relative",
		// Not the Pod's own address: left exactly as sent.
		"http://localhost:9999/other-port": "http://localhost:9999/other-port",
		"https://example.com/elsewhere":    "https://example.com/elsewhere",
	} {
		rr := e.do(http.MethodGet, previewHost(3000, key), "/?to="+strings.ReplaceAll(strings.ReplaceAll(to, "%", "%25"), "?", "%3F"), nil)
		if got := rr.Header().Get("Location"); got != want {
			t.Errorf("Location %q became %q, want %q", to, got, want)
		}
	}
}

// previewRaw opens a raw connection to a real listener serving e.srv and
// writes a request for host, for the upgrade and streaming tests.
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

	conn, br := previewRaw(t, e, "GET /hmr HTTP/1.1\r\nHost: "+host+"\r\nOrigin: http://"+host+"\r\nConnection: Upgrade\r\nUpgrade: websocket\r\n\r\n")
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

// Locking, resetting or deleting a Pod must end previews that are already
// open, not just refuse new requests.
func TestClosePodPreviewTunnelsEndsAnOpenStream(t *testing.T) {
	e := newPreviewEnv(t, "")
	pod, key := e.pod("alpha", e.userID)
	other, otherKey := e.pod("beta", e.userID)
	stream := func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(w, "data: first\n\n")
		w.(http.Flusher).Flush()
		<-r.Context().Done()
	}
	e.backend(pod, 3000, http.HandlerFunc(stream))
	e.backend(other, 3000, http.HandlerFunc(stream))

	open := func(key string) *bufio.Reader {
		_, br := previewRaw(t, e, "GET /events HTTP/1.1\r\nHost: "+previewHost(3000, key)+"\r\n\r\n")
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
	body := open(key)
	otherBody := open(otherKey)

	e.srv.ClosePodPreviewTunnels(pod.ID)

	ended := make(chan error, 1)
	go func() { _, err := io.Copy(io.Discard, body); ended <- err }()
	select {
	case <-ended:
	case <-time.After(5 * time.Second):
		t.Fatal("stream still open 5s after ClosePodPreviewTunnels")
	}

	// The other Pod's stream is still open: reading it blocks.
	stillOpen := make(chan struct{})
	go func() { _, _ = otherBody.ReadByte(); close(stillOpen) }()
	select {
	case <-stillOpen:
		t.Fatal("closing pod alpha's tunnels ended pod beta's stream")
	case <-time.After(300 * time.Millisecond):
	}
}

func TestGetPodPreviewInfo(t *testing.T) {
	e := newPreviewEnv(t, "")
	pod, key := e.pod("alpha", e.userID)
	theirs, _ := e.pod("theirs", e.otherID)

	rr := e.do(http.MethodGet, "ratchet.test:8443", "/api/pods/"+pod.ID+"/preview", nil)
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
	// Preview shares the main listener, so it has the main origin's scheme and
	// port (plain http here only because the test request carries no TLS).
	want := "http://{port}-" + key + "." + previewTestDomain + ":8443"
	if !info.Enabled || info.Domain != previewTestDomain || info.OriginTemplate != want {
		t.Fatalf("info = %+v, want origin_template %q", info, want)
	}

	// Another user's Pod is not found, and gets no preview key as a side effect.
	if rr := e.do(http.MethodGet, "ratchet.test:8443", "/api/pods/"+theirs.ID+"/preview", nil); rr.Code != http.StatusNotFound {
		t.Fatalf("other user's pod status = %d, want 404", rr.Code)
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

	req := httptest.NewRequest(http.MethodGet, "/api/pods/"+pod.ID+"/preview", nil)
	rr := httptest.NewRecorder()
	srv.ServeHTTP(rr, req)
	if rr.Code != http.StatusOK || strings.TrimSpace(rr.Body.String()) != `{"enabled":false}` {
		t.Fatalf("disabled info = %d %q", rr.Code, rr.Body.String())
	}

	// With no preview domain, a preview-shaped hostname is just the main app.
	req = httptest.NewRequest(http.MethodGet, "/healthz", nil)
	req.Host = "3000-aaaaaaaaaaaaaaaa.preview.test"
	rr = httptest.NewRecorder()
	srv.ServeHTTP(rr, req)
	if rr.Code != http.StatusOK || rr.Header().Get("X-Ratchet-Preview-Error") != "" {
		t.Fatalf("preview handler ran with Preview disabled: %d %q", rr.Code, rr.Body.String())
	}
	if n := sb.totalDials(); n != 0 {
		t.Fatalf("%d tunnel(s) dialed with Preview disabled", n)
	}
}
