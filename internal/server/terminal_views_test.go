package server_test

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"net/url"
	"path/filepath"
	"strings"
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

// hostileViewPathIDs are escaped path segments that decode to invalid ids.
var hostileViewPathIDs = []string{
	"a%3Bid",      // a;id
	"%24%28id%29", // $(id)
	"%60id%60",    // `id`
	"a%3A0",       // a:0
	"%3Dmain",     // =main
	"a.b",         // tmux window separator
	"a%20b",       // space
	"a%27b",       // quote
	"a%0Ab",       // newline
	"%C3%A4",      // ä
	"..",          // dot-dot
	"a%2Fb",       // a/b
	"aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa", // 41 chars
}

func TestPodTerminalViews(t *testing.T) {
	st, err := store.Open(filepath.Join(t.TempDir(), "ratchet.db"))
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	defer st.Close()

	cfg := config.Config{
		AuthMode:         "proxy",
		AuthUserHeader:   "X-Forwarded-User",
		DefaultAutoLockS: 43200,
		MaxBotHops:       12,
	}
	sb := newFakeSandbox()
	srv := server.New(server.Deps{
		Cfg:             cfg,
		Store:           st,
		Sandbox:         sb,
		Vault:           vault.New(),
		AuthMiddleware:  auth.Middleware(cfg.AuthUserHeader, ""),
		UserFromContext: auth.UserFromContext,
	})

	ctx := context.Background()
	mkUser := func(id, name string) model.User {
		u, err := st.EnsureUser(ctx, id, name, model.UserRoleUser)
		if err != nil {
			t.Fatalf("EnsureUser %s: %v", name, err)
		}
		return u
	}
	owner := mkUser("u-owner", "owner")
	editor := mkUser("u-editor", "editor")
	viewer := mkUser("u-viewer", "viewer")
	outsider := mkUser("u-outsider", "outsider")

	pod, err := st.CreatePod(ctx, model.Pod{OwnerUserID: owner.ID, CreatedBy: owner.ID, Slug: "term-views", DisplayName: "Term Views"})
	if err != nil {
		t.Fatalf("CreatePod: %v", err)
	}
	for _, m := range []struct {
		u    model.User
		role model.PodRole
	}{{owner, model.PodRoleOwner}, {editor, model.PodRoleEditor}, {viewer, model.PodRoleViewer}} {
		if err := st.SetPodMember(ctx, pod.ID, m.u.ID, m.role); err != nil {
			t.Fatal(err)
		}
	}

	do := func(method, user, path string, hdr map[string]string) *httptest.ResponseRecorder {
		t.Helper()
		req := httptest.NewRequest(method, path, nil)
		if user != "" {
			req.Header.Set("X-Forwarded-User", user)
		}
		for k, v := range hdr {
			req.Header.Set(k, v)
		}
		rr := httptest.NewRecorder()
		srv.ServeHTTP(rr, req)
		return rr
	}
	viewPath := func(id string) string { return "/api/pods/" + pod.ID + "/terminal/views/" + id }
	killCount := func() int {
		sb.mu.Lock()
		defer sb.mu.Unlock()
		return len(sb.viewKills)
	}

	// 1. Access: DELETE .../terminal/views/{id} needs exactly the role that
	//    attaching a terminal needs (editor). Viewers and outsiders get the
	//    same answer as on terminal/stop, and never reach the sandbox.
	for _, tc := range []struct {
		user model.User
		ok   bool
	}{{owner, true}, {editor, true}, {viewer, false}, {outsider, false}} {
		before := killCount()
		rr := do(http.MethodDelete, tc.user.ID, viewPath("sidebar"), nil)
		stop := do(http.MethodPost, tc.user.ID, "/api/pods/"+pod.ID+"/terminal/stop", nil)
		if tc.ok {
			if rr.Code != http.StatusOK {
				t.Fatalf("%s DELETE view = %d, want 200: %s", tc.user.Username, rr.Code, rr.Body.String())
			}
			var body map[string]any
			_ = json.Unmarshal(rr.Body.Bytes(), &body)
			if body["pod_id"] != pod.ID || body["view"] != "sidebar" {
				t.Fatalf("unexpected DELETE body: %+v", body)
			}
			if killCount() != before+1 {
				t.Fatalf("%s: KillPodTerminalView not called", tc.user.Username)
			}
			continue
		}
		if rr.Code != http.StatusNotFound && rr.Code != http.StatusForbidden {
			t.Fatalf("%s DELETE view = %d, want 404/403", tc.user.Username, rr.Code)
		}
		if rr.Code != stop.Code {
			t.Fatalf("%s DELETE view = %d but terminal/stop = %d; roles must match", tc.user.Username, rr.Code, stop.Code)
		}
		ws := do(http.MethodGet, tc.user.ID, "/api/pods/"+pod.ID+"/terminal/ws?mode=attach&view=sidebar", nil)
		if ws.Code != rr.Code {
			t.Fatalf("%s terminal/ws = %d but DELETE view = %d; roles must match", tc.user.Username, ws.Code, rr.Code)
		}
		if killCount() != before {
			t.Fatalf("%s reached the sandbox", tc.user.Username)
		}
	}
	// Unauthenticated, and cross-origin (CSRF), are refused too.
	if rr := do(http.MethodDelete, "", viewPath("sidebar"), nil); rr.Code == http.StatusOK {
		t.Fatalf("unauthenticated DELETE view = 200")
	}
	if rr := do(http.MethodDelete, owner.ID, viewPath("sidebar"), map[string]string{"Origin": "https://evil.example"}); rr.Code != http.StatusForbidden {
		t.Fatalf("cross-origin DELETE view = %d, want 403", rr.Code)
	}
	// An unknown Pod is 404 for everyone.
	if rr := do(http.MethodDelete, owner.ID, "/api/pods/nope/terminal/views/sidebar", nil); rr.Code != http.StatusNotFound {
		t.Fatalf("unknown pod DELETE view = %d, want 404", rr.Code)
	}

	// 2. Hostile ids: 400 for a member, never reaching the sandbox; an
	//    outsider still gets 404 (no probing through the id check).
	for _, id := range hostileViewPathIDs {
		before := killCount()
		rr := do(http.MethodDelete, owner.ID, viewPath(id), nil)
		switch rr.Code {
		case http.StatusBadRequest:
		case http.StatusNotFound, http.StatusMovedPermanently, http.StatusTemporaryRedirect, http.StatusPermanentRedirect:
			// The mux itself refuses or cleans the path ("..", "a/b"): the
			// handler never runs.
		default:
			t.Fatalf("DELETE view %q = %d, want 400 (or a mux 404/30x)", id, rr.Code)
		}
		if killCount() != before {
			t.Fatalf("hostile id %q reached the sandbox", id)
		}
		if rr := do(http.MethodDelete, outsider.ID, viewPath(id), nil); rr.Code == http.StatusBadRequest || rr.Code == http.StatusOK {
			t.Fatalf("outsider DELETE view %q = %d, want 404", id, rr.Code)
		}
	}

	// 3. Sandbox errors map to statuses.
	sb.mu.Lock()
	sb.viewKillErr = sandbox.ErrTerminalViewUngrouped
	sb.mu.Unlock()
	if rr := do(http.MethodDelete, owner.ID, viewPath("rogue"), nil); rr.Code != http.StatusConflict {
		t.Fatalf("ungrouped view DELETE = %d, want 409", rr.Code)
	}
	sb.mu.Lock()
	sb.viewKillErr = nil
	sb.viewKilled = true
	sb.mu.Unlock()
	sb.mu.Lock()
	sb.viewKillErr = errors.New("SECRET-FROM-POD")
	sb.mu.Unlock()
	if rr := do(http.MethodDelete, owner.ID, viewPath("sidebar"), nil); rr.Code != http.StatusInternalServerError || strings.Contains(rr.Body.String(), "SECRET-FROM-POD") {
		t.Fatalf("failed DELETE = %d %q; want 500 without the error text", rr.Code, rr.Body.String())
	}
	sb.mu.Lock()
	sb.viewKillErr = nil
	sb.mu.Unlock()
	rr := do(http.MethodDelete, owner.ID, viewPath("Tile_9-x"), nil)
	var body map[string]any
	_ = json.Unmarshal(rr.Body.Bytes(), &body)
	if rr.Code != http.StatusOK || body["killed"] != true {
		t.Fatalf("DELETE view = %d %+v, want 200 killed", rr.Code, body)
	}
	sb.mu.Lock()
	lastKill := sb.viewKills[len(sb.viewKills)-1]
	sb.mu.Unlock()
	if lastKill != "Tile_9-x" {
		t.Fatalf("sandbox got view %q, want Tile_9-x", lastKill)
	}
}

func TestPodTerminalWebSocketViewParam(t *testing.T) {
	st, err := store.Open(filepath.Join(t.TempDir(), "ratchet.db"))
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	defer st.Close()
	cfg := config.Config{AuthMode: "proxy", AuthUserHeader: "X-Forwarded-User", DefaultAutoLockS: 43200, MaxBotHops: 12}
	sb := newFakeSandbox()
	srv := server.New(server.Deps{
		Cfg:             cfg,
		Store:           st,
		Sandbox:         sb,
		Vault:           vault.New(),
		AuthMiddleware:  auth.Middleware(cfg.AuthUserHeader, ""),
		UserFromContext: auth.UserFromContext,
	})
	ts := httptest.NewServer(srv)
	defer ts.Close()

	pod, err := st.CreatePod(context.Background(), model.Pod{Slug: "ws-view", DisplayName: "View"})
	if err != nil {
		t.Fatalf("CreatePod: %v", err)
	}

	// A hostile view id is refused with 400 before the upgrade, with real
	// WebSocket handshake headers, and never reaches the sandbox.
	u, _ := url.Parse(ts.URL)
	for _, id := range hostileViewPathIDs {
		for _, mode := range []string{"start", "attach"} {
			req, _ := http.NewRequest(http.MethodGet, ts.URL+"/api/pods/"+pod.ID+"/terminal/ws?mode="+mode+"&view="+id, nil)
			req.Header.Set("Upgrade", "websocket")
			req.Header.Set("Connection", "Upgrade")
			req.Header.Set("Sec-WebSocket-Key", "cmF0Y2hldC10ZXN0LWtleS0wMTIz")
			req.Header.Set("Sec-WebSocket-Version", "13")
			req.Header.Set("X-Forwarded-User", "ryan@rymcg.tech")
			req.Host = u.Host
			resp, err := http.DefaultClient.Do(req)
			if err != nil {
				t.Fatalf("view %q: %v", id, err)
			}
			_ = resp.Body.Close()
			if resp.StatusCode != http.StatusBadRequest {
				t.Fatalf("terminal/ws view=%q mode=%s = %d, want 400", id, mode, resp.StatusCode)
			}
		}
	}
	sb.mu.Lock()
	serveCalls := sb.serveCalls
	sb.mu.Unlock()
	if serveCalls != 0 {
		t.Fatalf("hostile ws views reached ServePodTerminal %d times", serveCalls)
	}
	for _, tc := range []struct{ query, want string }{
		{"mode=start&view=sidebar", "sidebar"},
		{"mode=start", ""}, // no view: the legacy attach to main
		{"mode=start&view=", ""},
	} {
		conn, br := wsTestDial(t, ts.URL, "/api/pods/"+pod.ID+"/terminal/ws?"+tc.query)
		m := wsReadText(t, br)
		if m["type"] != "ready" {
			t.Fatalf("%s: unexpected first message %+v", tc.query, m)
		}
		wsWriteFrame(t, conn, 0x2, []byte{0x04})
		m = wsReadText(t, br)
		if m["type"] != "exit" {
			t.Fatalf("%s: unexpected exit message %+v", tc.query, m)
		}
		wsReadClose(t, br)
		sb.mu.Lock()
		got := sb.serveViews[len(sb.serveViews)-1]
		sb.mu.Unlock()
		if got != tc.want {
			t.Fatalf("%s: ServePodTerminal view = %q, want %q", tc.query, got, tc.want)
		}
	}
	// A view that cannot be made (too many, or its name is in the way) is a
	// plain error message for the tile, not a detach or an exit.
	// The Pod's tmux usually still runs then (stillActive): the tile must get
	// the error and tmux_active true, not a "detached" with no message (T1/V9).
	for _, still := range []bool{true, false} {
		for _, verr := range []error{sandbox.ErrTerminalViewLimit, sandbox.ErrTerminalViewHeld} {
			sb.mu.Lock()
			sb.serveErr = verr
			sb.serveStill = still
			sb.mu.Unlock()
			_, br := wsTestDial(t, ts.URL, "/api/pods/"+pod.ID+"/terminal/ws?mode=start&view=sidebar")
			m := wsReadText(t, br)
			if m["type"] != "error" || m["message"] != verr.Error() || m["tmux_active"] != still {
				t.Fatalf("view error %v (still active %v): message %+v", verr, still, m)
			}
			wsReadClose(t, br)
		}
	}
	sb.mu.Lock()
	sb.serveErr = nil
	sb.serveStill = false
	sb.mu.Unlock()

	// N4: status and stop are bounded when the Pod's tmux never answers.
	restore := server.SetPodTerminalTimeouts(200*time.Millisecond, 200*time.Millisecond)
	defer restore()
	release := make(chan struct{})
	sb.mu.Lock()
	sb.termBlock = release
	sb.mu.Unlock()
	// If a request does hang, release it so the test server can shut down.
	defer close(release)
	client := &http.Client{Timeout: 5 * time.Second}
	for _, tc := range []struct{ method, path string }{
		{http.MethodGet, "/api/pods/" + pod.ID + "/terminal/status"},
		{http.MethodPost, "/api/pods/" + pod.ID + "/terminal/stop"},
	} {
		done := make(chan int, 1)
		go func() {
			req, _ := http.NewRequest(tc.method, ts.URL+tc.path, nil)
			req.Header.Set("X-Forwarded-User", "ryan@rymcg.tech")
			resp, err := client.Do(req)
			if err != nil {
				done <- -1
				return
			}
			resp.Body.Close()
			done <- resp.StatusCode
		}()
		select {
		case code := <-done:
			if code == -1 {
				t.Fatalf("%s %s hung on a tmux that never answers", tc.method, tc.path)
			}
			if tc.method == http.MethodGet && code != http.StatusOK {
				t.Fatalf("%s %s with a hung tmux: %d, want 200 (inactive)", tc.method, tc.path, code)
			}
			if tc.method == http.MethodPost && code != http.StatusInternalServerError {
				t.Fatalf("%s %s with a hung tmux: %d, want 500", tc.method, tc.path, code)
			}
		case <-time.After(10 * time.Second):
			t.Fatalf("%s %s hung on a tmux that never answers", tc.method, tc.path)
		}
	}
	sb.mu.Lock()
	sb.termBlock = nil
	sb.mu.Unlock()
}
