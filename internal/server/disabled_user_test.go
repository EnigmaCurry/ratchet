package server_test

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/EnigmaCurry/ratchet/internal/actor"
	"github.com/EnigmaCurry/ratchet/internal/auth"
	"github.com/EnigmaCurry/ratchet/internal/config"
	"github.com/EnigmaCurry/ratchet/internal/matrix"
	"github.com/EnigmaCurry/ratchet/internal/model"
	"github.com/EnigmaCurry/ratchet/internal/sandbox"
	"github.com/EnigmaCurry/ratchet/internal/server"
	"github.com/EnigmaCurry/ratchet/internal/store"
	"github.com/EnigmaCurry/ratchet/internal/ui"
	"github.com/EnigmaCurry/ratchet/internal/vault"
)

// accessEnv is a server with the admin "boss", who owns the Pod p1, and its editor "member".
// A user's ID is "u-" and their name; the proxy or the login says the ID.
type accessEnv struct {
	t      *testing.T
	mode   string
	st     *store.SQLiteStore
	hub    *actor.EventHub
	sb     *sshUntilDone
	srv    *server.Server
	matrix *matrix.Bridge
	ts     *httptest.Server
	logins map[string]*http.Cookie
}

// sshUntilDone has SSH sessions that end with their context.
type sshUntilDone struct {
	*fakeSandbox
	started chan struct{}
}

func (s *sshUntilDone) ServePodSSH(ctx context.Context, _ model.Pod, _ []string) (*sandbox.SSHSession, error) {
	s.started <- struct{}{}
	<-ctx.Done()
	return nil, ctx.Err()
}

func newAccessEnv(t *testing.T, mode string, wrap func(*store.SQLiteStore) model.Store) *accessEnv {
	t.Helper()
	st, err := store.Open(filepath.Join(t.TempDir(), "ratchet.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })
	sealWithTestKey(t, st)
	e := &accessEnv{t: t, mode: mode, st: st, hub: actor.NewEventHub(), logins: map[string]*http.Cookie{},
		sb: &sshUntilDone{newFakeSandbox(), make(chan struct{}, 8)}}
	e.hub.SetPodAccessChecker(func(userID, podID string) bool {
		ok, err := st.CheckPodAccess(context.Background(), userID, podID, model.PodRoleViewer)
		return err == nil && ok
	})
	for name, role := range map[string]string{"boss": model.UserRoleAdmin, "member": model.UserRoleUser} {
		if _, err := st.EnsureUser(t.Context(), "u-"+name, name, role); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := st.CreatePod(t.Context(), model.Pod{ID: "p1", Slug: "p1", OwnerUserID: "u-boss", CreatedBy: "u-boss", SSHEnabled: true}); err != nil {
		t.Fatal(err)
	}
	if err := st.SetPodMember(t.Context(), "p1", "u-member", model.PodRoleEditor); err != nil {
		t.Fatal(err)
	}
	var seen model.Store = st
	if wrap != nil {
		seen = wrap(st)
	}
	cfg := config.Config{AuthMode: mode, AuthUserHeader: "X-Forwarded-User", DataDir: t.TempDir(), SessionTTLS: 3600, PushAllowPrivateURLs: true}
	mw := auth.Middleware(cfg.AuthUserHeader, "")
	if mode == "fido" {
		cfg.PublicURL = fidoOrigin
		mw = auth.SessionMiddleware(auth.SessionMiddlewareOptions{LookupSession: st.GetAuthSessionByTokenHash, TouchSession: st.TouchAuthSession, SecureCookies: cfg.SecureCookies(),
			CheckUserActive: func(ctx context.Context, userID string) bool {
				u, err := st.GetUser(ctx, userID)
				return err != nil || !u.Disabled
			}})
		e.login("boss")
		e.login("member")
	}
	e.matrix = matrix.New(cfg, st, nil, nil)
	e.srv = server.New(server.Deps{Cfg: cfg, Store: seen, Sandbox: e.sb, Vault: vault.New(), Hub: e.hub, Presence: e.hub, Actor: &fakeActor{st: st}, Matrix: e.matrix,
		AuthMiddleware: mw, UserFromContext: auth.UserFromContext, UIHandler: ui.Handler()})
	e.ts = httptest.NewServer(e.srv)
	t.Cleanup(func() { // Close waits for the streams
		e.ts.CloseClientConnections()
		e.ts.Close()
	})
	return e
}

// login gives a user a new login session, also a disabled one.
func (e *accessEnv) login(name string) {
	e.t.Helper()
	raw, hash, err := auth.GenerateToken()
	if err != nil {
		e.t.Fatal(err)
	}
	if _, err := e.st.CreateAuthSession(context.Background(), model.AuthSession{TokenHash: hash, User: "u-" + name, ExpiresAt: time.Now().Add(time.Hour)}); err != nil {
		e.t.Fatal(err)
	}
	e.logins[name] = &http.Cookie{Name: auth.SessionCookieName(true), Value: raw}
}

func (e *accessEnv) header(name string) http.Header {
	h := http.Header{}
	if e.mode == "fido" {
		h.Set("Origin", fidoOrigin)
		h.Set("Cookie", e.logins[name].String())
	} else {
		h.Set("X-Forwarded-User", "u-"+name)
	}
	return h
}

func (e *accessEnv) do(h http.Header, method, path, body string) (int, string) {
	e.t.Helper()
	req := httptest.NewRequest(method, path, strings.NewReader(body))
	for k, v := range h {
		req.Header[k] = v
	}
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	e.srv.ServeHTTP(rec, req)
	return rec.Code, rec.Body.String()
}

func (e *accessEnv) disable(name string, disabled bool) {
	e.t.Helper()
	if code, body := e.do(e.header("boss"), "PUT", "/api/admin/users/u-"+name, fmt.Sprintf(`{"disabled":%v}`, disabled)); code != 200 {
		e.t.Fatalf("disabled %v: %d %s", disabled, code, body)
	}
}

// stream opens /api/events. The events come from lines, which is closed at the end.
func (e *accessEnv) stream(h http.Header) (status int, lines <-chan string) {
	e.t.Helper()
	req, err := http.NewRequestWithContext(e.t.Context(), "GET", e.ts.URL+"/api/events", nil)
	if err != nil {
		e.t.Fatal(err)
	}
	req.Header = h
	res, err := e.ts.Client().Do(req)
	if err != nil {
		e.t.Fatal(err)
	}
	ch := make(chan string, 100)
	go func() {
		defer close(ch)
		defer res.Body.Close()
		for sc := bufio.NewScanner(res.Body); sc.Scan(); {
			if strings.HasPrefix(sc.Text(), "data: ") {
				ch <- sc.Text()
			}
		}
	}()
	if res.StatusCode == 200 {
		wantEvent(e.t, ch, `"connected"`)
	}
	return res.StatusCode, ch
}

func wantEvent(t *testing.T, lines <-chan string, text string) {
	t.Helper()
	select {
	case line, open := <-lines:
		if !open || !strings.Contains(line, text) {
			t.Fatalf("got %q, open %v; want %s", line, open, text)
		}
	case <-time.After(5 * time.Second):
		t.Fatalf("no %s", text)
	}
}

func wantEnd(t *testing.T, lines <-chan string) {
	t.Helper()
	select {
	case line, open := <-lines:
		if open {
			t.Fatalf("got %q after they were disabled", line)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("the stream is still open")
	}
}

func inBothModes(t *testing.T, f func(t *testing.T, mode string)) {
	for _, mode := range []string{"proxy", "fido"} {
		t.Run(mode, func(t *testing.T) { f(t, mode) })
	}
}

func (e *accessEnv) publish(name string) {
	e.hub.Publish(model.SSEEvent{Type: "pod_updated", PodID: "p1", Payload: model.Pod{ID: "p1", DisplayName: name}})
}

// Disabling a user ends their event streams at once, and they can open none until they are
// enabled again. Others keep theirs.
func TestDisabledUserHasNoEventStream(t *testing.T) {
	inBothModes(t, func(t *testing.T, mode string) {
		e := newAccessEnv(t, mode, nil)
		_, first := e.stream(e.header("member"))
		_, second := e.stream(e.header("member"))
		_, boss := e.stream(e.header("boss"))
		_, direct, stop := e.hub.SubscribeClient("u-member") // of no request: the hub's own check
		defer stop()
		e.publish("before")
		for _, lines := range []<-chan string{first, second, boss} {
			wantEvent(t, lines, "before")
		}

		e.disable("member", true)
		e.publish("secret")
		wantEnd(t, first)
		wantEnd(t, second)
		wantEvent(t, boss, "secret")
		if ev := <-direct; ev.Type != "pod_updated" { // the one before
			t.Errorf("the hub sent %v", ev)
		}
		if ev, open := <-direct; open {
			t.Errorf("the hub sent %v after they were disabled", ev)
		}
		if mode == "fido" {
			if code, _ := e.stream(e.header("member")); code != 401 {
				t.Errorf("a stream with the old login: %d", code)
			}
			e.login("member")
		}
		if code, _ := e.stream(e.header("member")); code != 403 {
			t.Errorf("a new stream: %d", code)
		}

		e.disable("member", false)
		if mode == "fido" {
			e.login("member")
		}
		code, again := e.stream(e.header("member"))
		if code != 200 {
			t.Fatalf("enabled again: %d", code)
		}
		e.publish("after")
		wantEvent(t, again, "after")
	})
}

// staleUser answers with the user as they were before between ran.
type staleUser struct {
	model.Store
	mu      sync.Mutex
	skip    int // reads before that
	between func()
}

func (s *staleUser) GetUser(ctx context.Context, id string) (model.User, error) {
	u, err := s.Store.GetUser(ctx, id)
	if id == "u-member" {
		s.mu.Lock()
		f := s.between
		if f != nil && s.skip > 0 {
			f = nil
			s.skip--
		} else {
			s.between = nil
		}
		s.mu.Unlock()
		if f != nil {
			f()
		}
	}
	return u, err
}

// A user who is disabled just as they are let in.
func TestDisabledWhileAStreamOpens(t *testing.T) {
	inBothModes(t, func(t *testing.T, mode string) {
		st := &staleUser{}
		e := newAccessEnv(t, mode, func(real *store.SQLiteStore) model.Store { st.Store = real; return st })
		st.mu.Lock()
		st.between = func() { e.disable("member", true) }
		st.mu.Unlock()
		req, _ := http.NewRequestWithContext(t.Context(), "GET", e.ts.URL+"/api/events", nil)
		req.Header = e.header("member")
		res, err := e.ts.Client().Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer res.Body.Close()
		ended := make(chan string, 1)
		go func() { b, _ := io.ReadAll(res.Body); ended <- string(b) }()
		e.publish("secret")
		select {
		case got := <-ended:
			if strings.Contains(got, "secret") {
				t.Errorf("they got %s", got)
			}
		case <-time.After(5 * time.Second):
			t.Error("the stream is still open")
		}
	})
}

// The same for an SSH connection, at each of the two checks before it opens.
func TestDisabledWhileSSHOpens(t *testing.T) {
	for skip := range 2 {
		st := &staleUser{skip: skip}
		e := newAccessEnv(t, "proxy", func(real *store.SQLiteStore) model.Store { st.Store = real; return st })
		if _, err := e.st.CreateSSHClient(t.Context(), model.SSHClient{ID: "ws", UserID: "u-member", Name: "n", SecretHash: sshTestHash("s"), Status: model.SSHClientStatusActive}); err != nil {
			t.Fatal(err)
		}
		st.mu.Lock()
		st.between = func() { e.disable("member", true) }
		st.mu.Unlock()
		ws, code, _ := dialTestWS(t, e.ts.URL+"/api/ssh/pods/p1/connect", http.Header{"Authorization": {"Bearer ws.s"}}, nil)
		if ws == nil {
			if code != 403 {
				t.Errorf("after read %d: %d", skip+1, code)
			}
			continue
		}
		_ = ws.conn.SetReadDeadline(time.Now().Add(5 * time.Second))
		if _, err := io.Copy(io.Discard, ws.br); err != nil {
			t.Errorf("after read %d: still open: %v", skip+1, err)
		}
		ws.close()
	}
}

// lateEdit holds the answer of the edit that disables.
type lateEdit struct {
	model.Store
	saved, goOn chan struct{}
}

func (s *lateEdit) EditUser(ctx context.Context, id string, edit func(model.User, int) (model.UserChange, error)) (before, after model.User, err error) {
	before, after, err = s.Store.EditUser(ctx, id, edit)
	if after.Disabled {
		close(s.saved)
		<-s.goOn
	}
	return before, after, err
}

// Of two changes at once the stored one counts, whichever is applied last.
func TestEnabledWhileBeingDisabled(t *testing.T) {
	st := &lateEdit{saved: make(chan struct{}), goOn: make(chan struct{})}
	e := newAccessEnv(t, "proxy", func(real *store.SQLiteStore) model.Store { st.Store = real; return st })
	disabled := make(chan struct{})
	go func() {
		defer close(disabled)
		e.do(e.header("boss"), "PUT", "/api/admin/users/u-member", `{"disabled":true}`)
	}()
	<-st.saved
	e.disable("member", false)
	close(st.goOn)
	<-disabled
	_, lines := e.stream(e.header("member"))
	e.publish("after")
	wantEvent(t, lines, "after")
}

// A page that reads slowly has events waiting when its user is disabled.
type slowPage struct {
	*httptest.ResponseRecorder
	writing, goOn chan struct{}
}

func (p *slowPage) Write(b []byte) (int, error) {
	if strings.Contains(string(b), "before") {
		close(p.writing)
		<-p.goOn
	}
	return p.ResponseRecorder.Write(b)
}

func TestDisabledUserGetsNoWaitingEvents(t *testing.T) {
	inBothModes(t, func(t *testing.T, mode string) {
		e := newAccessEnv(t, mode, nil)
		p := &slowPage{httptest.NewRecorder(), make(chan struct{}), make(chan struct{})}
		req := httptest.NewRequest("GET", "/api/events", nil)
		req.Header = e.header("member")
		ended := make(chan struct{})
		go func() { defer close(ended); e.srv.ServeHTTP(p, req) }()
		waitUntil(t, 5*time.Second, func() bool { return e.hub.SubscriberCount() == 1 }, "the stream")
		e.publish("before")
		<-p.writing
		for range 50 {
			e.publish("waiting")
		}
		e.disable("member", true)
		close(p.goOn)
		select {
		case <-ended:
		case <-time.After(5 * time.Second):
			t.Fatal("the stream is still open")
		}
		if strings.Contains(p.Body.String(), "waiting") {
			t.Error("they got events that waited")
		}
	})
}

// Terminals and SSH connections end too, all of them, and can be opened again later.
func TestDisabledUserHasNoTerminalOrSSH(t *testing.T) {
	inBothModes(t, func(t *testing.T, mode string) {
		e := newAccessEnv(t, mode, nil)
		for id, user := range map[string]string{"ws": "u-member", "bossws": "u-boss"} {
			if _, err := e.st.CreateSSHClient(t.Context(), model.SSHClient{ID: id, UserID: user, Name: id, SecretHash: sshTestHash("s"), Status: model.SSHClientStatusActive}); err != nil {
				t.Fatal(err)
			}
		}
		bearer := func(id string) http.Header { return http.Header{"Authorization": {"Bearer " + id + ".s"}} }
		const terminal, ssh = "/api/pods/p1/terminal/ws?mode=start", "/api/ssh/pods/p1/connect"
		dial := func(path string, h http.Header) (*rawTestWS, int) {
			t.Helper()
			ws, code, _ := dialTestWS(t, e.ts.URL+path, h, nil)
			if ws != nil {
				t.Cleanup(ws.close)
				if path == ssh {
					<-e.sb.started
				} else if _, err := ws.readJSON(5 * time.Second); err != nil {
					t.Fatal(err)
				}
			}
			return ws, code
		}
		open := func(path string, h http.Header) *rawTestWS {
			t.Helper()
			ws, code := dial(path, h)
			if code != 101 {
				t.Fatalf("%s: %d", path, code)
			}
			return ws
		}
		theirs := []*rawTestWS{open(terminal, e.header("member")), open(terminal, e.header("member")), open(ssh, bearer("ws")), open(ssh, bearer("ws"))}
		others := []*rawTestWS{open(terminal, e.header("boss")), open(ssh, bearer("bossws"))}

		e.disable("member", true)
		for i, ws := range theirs {
			_ = ws.conn.SetReadDeadline(time.Now().Add(5 * time.Second))
			if _, err := io.Copy(io.Discard, ws.br); err != nil {
				t.Errorf("connection %d: %v", i, err)
			}
		}
		for i, ws := range others {
			_ = ws.conn.SetReadDeadline(time.Now().Add(200 * time.Millisecond))
			if _, err := ws.br.ReadByte(); !isTimeout(err) {
				t.Errorf("another's connection %d: %v", i, err)
			}
		}
		if mode == "fido" {
			e.login("member")
		}
		if _, code := dial(terminal, e.header("member")); code != 403 {
			t.Errorf("a new terminal: %d", code)
		}
		if _, code := dial(ssh, bearer("ws")); code != 403 {
			t.Errorf("a new SSH connection: %d", code)
		}
		for _, r := range [][2]string{{"GET", "/api/ssh/pods"}, {"GET", "/api/ssh/pods/p1/status"}, {"POST", "/api/ssh/pods/p1/unlock/begin"}, {"POST", "/api/ssh/pods/p1/unlock/finish"}} {
			if code, body := e.do(bearer("ws"), r[0], r[1], "{}"); code != 403 || !strings.Contains(body, "account is disabled") {
				t.Errorf("%v: %d %s", r, code, body)
			}
		}

		e.disable("member", false)
		if mode == "fido" {
			e.login("member")
		}
		open(terminal, e.header("member"))
		open(ssh, bearer("ws"))
	})
}

func isTimeout(err error) bool {
	var ne net.Error
	return errors.As(err, &ne) && ne.Timeout()
}

// No part of the API is left, also none that needs no more than the user's name. The page
// loads.
func TestDisabledUserHasNoAPI(t *testing.T) {
	inBothModes(t, func(t *testing.T, mode string) {
		e := newAccessEnv(t, mode, nil)
		requests := [][2]string{
			{"GET", "/api/me"}, {"GET", "/api/config"}, {"GET", "/api/account/profile"}, {"GET", "/api/account/notifications"}, {"GET", "/api/account/tts-pronunciations"},
			{"POST", "/api/push/pair-code"}, {"GET", "/api/push/devices"}, {"POST", "/api/ssh/pair-code"}, {"GET", "/api/ssh/clients"}, {"GET", "/api/ssh/keys"},
			{"GET", "/api/security/status"}, {"GET", "/api/skills"}, {"POST", "/api/presence"}, {"GET", "/api/tts/voices"}, {"POST", "/api/tts/speak"},
			{"GET", "/api/pods"}, {"GET", "/api/pods/p1"}, {"GET", "/api/pods/p1/top"}, {"GET", "/api/pods/p1/vm"}, {"GET", "/api/imports/abcdefghijklmnop"},
			{"GET", "/api/pods/p1/preview"}, {"GET", "/api/pods/p1/workspace/export"},
		}
		ask := func() (codes []int) {
			for _, r := range requests {
				code, _ := e.do(e.header("member"), r[0], r[1], "{}")
				codes = append(codes, code)
			}
			return codes
		}
		before := ask()
		if slices.Contains(before, 403) {
			t.Fatalf("before: %v", before)
		}
		e.disable("member", true)
		if mode == "fido" {
			e.login("member")
		}
		for _, r := range requests {
			if code, body := e.do(e.header("member"), r[0], r[1], "{}"); code != 403 || !strings.Contains(body, "account is disabled") {
				t.Errorf("%v: %d %s", r, code, body)
			}
		}
		if mode == "proxy" {
			if code, _ := e.do(e.header("member"), "GET", "/", ""); code != 200 {
				t.Errorf("the page: %d", code)
			}
		}
		e.disable("member", false)
		if mode == "fido" {
			e.login("member")
		}
		if after := ask(); !slices.Equal(after, before) {
			t.Errorf("enabled again: %v, before %v", after, before)
		}
	})
}

// A proxy can give the username of one whose ID is another, as after a change from logins.
func TestDisabledUserWhomTheProxyNames(t *testing.T) {
	e := newAccessEnv(t, "proxy", nil)
	named := http.Header{"X-Forwarded-User": {"member"}}
	_, lines := e.stream(named)
	e.publish("before")
	wantEvent(t, lines, "before")
	ws, code, _ := dialTestWS(t, e.ts.URL+"/api/pods/p1/terminal/ws?mode=start", named, nil)
	if code != 101 {
		t.Fatalf("terminal: %d", code)
	}
	defer ws.close()
	wantEvent(t, lines, "pod_vm_status") // from the terminal
	e.disable("member", true)
	wantEnd(t, lines)
	_ = ws.conn.SetReadDeadline(time.Now().Add(5 * time.Second))
	if _, err := io.Copy(io.Discard, ws.br); err != nil {
		t.Errorf("the terminal: %v", err)
	}
	if code, body := e.do(named, "GET", "/api/ssh/keys", ""); code != 403 {
		t.Errorf("%d %s", code, body)
	}
	e.disable("member", false)
	if code, body := e.do(named, "GET", "/api/ssh/keys", ""); code != 200 {
		t.Errorf("enabled again: %d %s", code, body)
	}
}

// One who cannot be read is not let in.
type noUsers struct{ model.Store }

func (noUsers) GetUser(context.Context, string) (model.User, error) {
	return model.User{}, errors.New("no store")
}

func TestUserWhoCannotBeRead(t *testing.T) {
	inBothModes(t, func(t *testing.T, mode string) {
		e := newAccessEnv(t, mode, func(real *store.SQLiteStore) model.Store { return noUsers{real} })
		for _, path := range []string{"/api/ssh/keys", "/api/events"} {
			if code, body := e.do(e.header("member"), "GET", path, ""); code != 500 {
				t.Errorf("%s: %d %s", path, code, body)
			}
		}
	})
}

// The app of a disabled user, which has a secret of its own, can only sign off. What was
// paired by a code from before is not.
func TestDisabledUserHasNoDevices(t *testing.T) {
	inBothModes(t, func(t *testing.T, mode string) {
		e := newAccessEnv(t, mode, nil)
		if _, err := e.st.CreatePushDevice(t.Context(), model.PushDevice{ID: "d", User: "u-member", Endpoint: "https://push.example/x", P256DH: "k", AuthSecret: "a", DeviceSecretHash: sshTestHash("s"), Status: model.PushDeviceStatusActive}); err != nil {
			t.Fatal(err)
		}
		if err := e.st.UpdatePushDeviceLatestEvent(t.Context(), "d", "ev", time.Now(), `{"body":"secret"}`); err != nil {
			t.Fatal(err)
		}
		pairCode := func(what string) string {
			t.Helper()
			var pair struct{ Code string }
			_, body := e.do(e.header("member"), "POST", "/api/"+what+"/pair-code", "{}")
			if err := json.Unmarshal([]byte(body), &pair); err != nil || pair.Code == "" {
				t.Fatalf("%s: %v", body, err)
			}
			return pair.Code
		}
		workstation, phone := pairCode("ssh"), pairCode("push")
		p256dh, secret := testDeviceKeys(t)
		device := http.Header{"Authorization": {"Bearer s"}}
		if code, body := e.do(device, "GET", "/api/push/device/d/check", ""); code != 200 || !strings.Contains(body, "secret") {
			t.Fatalf("before: %d %s", code, body)
		}
		e.disable("member", true)
		for _, r := range [][2]string{{"GET", "/check"}, {"PUT", ""}, {"POST", "/tts"}} {
			if code, body := e.do(device, r[0], "/api/push/device/d"+r[1], `{"text":"hi"}`); code != 403 || strings.Contains(body, "secret") {
				t.Errorf("%v: %d %s", r, code, body)
			}
		}
		if code, body := e.do(nil, "POST", "/api/ssh/client/register", `{"name":"n","pair_code":"`+workstation+`"}`); code != 403 {
			t.Errorf("pairing a workstation: %d %s", code, body)
		}
		if code, body := e.do(nil, "POST", "/api/push/device/register", `{"code":"`+phone+`","endpoint":"http://127.0.0.1:1/x","p256dh":"`+p256dh+`","auth":"`+secret+`"}`); code != 403 {
			t.Errorf("pairing a phone: %d %s", code, body)
		}
		e.disable("member", false)
		if code, body := e.do(device, "GET", "/api/push/device/d/check", ""); code != 200 {
			t.Errorf("enabled again: %d %s", code, body)
		}
		e.disable("member", true)
		if code, body := e.do(device, "DELETE", "/api/push/device/d", ""); code != 200 {
			t.Errorf("signing off: %d %s", code, body)
		}
	})
}

// An admin who disables their own account ends their own request with that, but not the rest
// of the change: the login is gone for good.
func TestAdminDisablesThemselves(t *testing.T) {
	e := newAccessEnv(t, "fido", nil)
	if _, err := e.st.UpdateUserAdmin(t.Context(), model.User{ID: "u-member", Username: "member", Role: model.UserRoleAdmin}); err != nil {
		t.Fatal(err)
	}
	if code, body := e.do(e.header("member"), "PUT", "/api/admin/users/u-member", `{"disabled":true}`); code != 200 {
		t.Fatalf("%d %s", code, body)
	}
	e.disable("member", false)
	if code, _ := e.do(e.header("member"), "GET", "/api/me", ""); code != 401 {
		t.Errorf("the login from before: %d", code)
	}
}

// brokenEdit stores the edit of a user, and says that it did not.
type brokenEdit struct {
	model.Store
	edit, read bool // what is broken; read, after an edit
}

func (s *brokenEdit) EditUser(ctx context.Context, id string, edit func(model.User, int) (model.UserChange, error)) (before, after model.User, err error) {
	before, after, err = s.Store.EditUser(ctx, id, edit)
	if s.edit && err == nil {
		s.edit = false
		return model.User{}, model.User{}, errors.New("no store")
	}
	return before, after, err
}

func (s *brokenEdit) GetUser(ctx context.Context, id string) (model.User, error) {
	if s.read && !s.edit && id == "u-member" {
		return model.User{}, errors.New("no store")
	}
	return s.Store.GetUser(ctx, id)
}

// Disabling that is stored although it reports an error takes effect too, also if the store
// cannot say so.
func TestDisabledWithAnError(t *testing.T) {
	for _, read := range []bool{false, true} {
		inBothModes(t, func(t *testing.T, mode string) {
			st := &brokenEdit{}
			e := newAccessEnv(t, mode, func(real *store.SQLiteStore) model.Store { st.Store = real; return st })
			_, lines := e.stream(e.header("member"))
			_, boss := e.stream(e.header("boss"))
			st.edit, st.read = true, read
			if code, body := e.do(e.header("boss"), "PUT", "/api/admin/users/u-member", `{"disabled":true}`); code != 500 {
				t.Fatalf("%d %s", code, body)
			}
			wantEnd(t, lines)
			e.publish("others")
			wantEvent(t, boss, "others")
			st.read = false
			if mode == "fido" && !read {
				if code, _ := e.do(e.header("member"), "GET", "/api/me", ""); code != 401 {
					t.Errorf("the login from before: %d", code)
				}
			}
			e.disable("member", false)
			if mode == "fido" {
				e.login("member")
			}
			_, lines = e.stream(e.header("member"))
			e.publish("after")
			wantEvent(t, lines, "after")
		})
	}
}

// Enabling that is stored although it reports an error gives them their events back, also if
// the store cannot say so.
func TestEnabledWithAnError(t *testing.T) {
	for _, read := range []bool{false, true} {
		st := &brokenEdit{}
		e := newAccessEnv(t, "proxy", func(real *store.SQLiteStore) model.Store { st.Store = real; return st })
		e.disable("member", true)
		st.edit, st.read = true, read
		if code, body := e.do(e.header("boss"), "PUT", "/api/admin/users/u-member", `{"disabled":false}`); code != 500 {
			t.Fatalf("%d %s", code, body)
		}
		st.read = false
		code, lines := e.stream(e.header("member"))
		if code != 200 {
			t.Fatalf("unreadable %v: %d", read, code)
		}
		e.publish("after")
		wantEvent(t, lines, "after")
	}
}

// Another edit with an error, of a user who cannot be read, takes nothing from them.
func TestOtherEditWithAnError(t *testing.T) {
	for _, edit := range []string{`{"max_total_cpus":3}`, `{"role":"admin"}`, `{"disabled":false}`} {
		st := &brokenEdit{}
		e := newAccessEnv(t, "proxy", func(real *store.SQLiteStore) model.Store { st.Store = real; return st })
		_, lines := e.stream(e.header("member"))
		st.edit, st.read = true, true
		if code, body := e.do(e.header("boss"), "PUT", "/api/admin/users/u-member", edit); code != 500 {
			t.Fatalf("%s: %d %s", edit, code, body)
		}
		e.publish("still")
		wantEvent(t, lines, "still")
	}
}

// Matrix is told when a user is disabled or enabled, not of other edits.
func TestMatrixIsToldOfADisabling(t *testing.T) {
	kicks := func(e *accessEnv) int { return reflect.ValueOf(e.matrix).Elem().FieldByName("kick").Len() }
	for _, disabled := range []bool{true, false} {
		e := newAccessEnv(t, "proxy", nil)
		if code, body := e.do(e.header("boss"), "PUT", "/api/admin/users/u-member", `{"max_total_cpus":3}`); code != 200 || kicks(e) != 0 {
			t.Errorf("another edit: %d %s, told %d times", code, body, kicks(e))
		}
		if !disabled {
			if _, err := e.st.UpdateUserAdmin(t.Context(), model.User{ID: "u-member", Username: "member", Role: model.UserRoleUser, Disabled: true}); err != nil {
				t.Fatal(err)
			}
		}
		if e.disable("member", disabled); kicks(e) != 1 {
			t.Errorf("disabled %v: Matrix was not told", disabled)
		}
	}
}

// An edit that failed takes nothing from a user who is enabled, nor does enabling them again.
// Disabling again one who is stored as disabled ends what is open all the same.
func TestDisablingAgain(t *testing.T) {
	e := newAccessEnv(t, "proxy", nil)
	_, lines := e.stream(e.header("member"))
	_, boss := e.stream(e.header("boss"))
	e.disable("member", false)
	if code, _ := e.do(e.header("boss"), "PUT", "/api/admin/users/u-boss", `{"disabled":true}`); code != 400 {
		t.Errorf("the last admin: %d", code)
	}
	e.publish("still")
	wantEvent(t, lines, "account_llm_updated")
	wantEvent(t, lines, "still")
	wantEvent(t, boss, "still")
	if _, err := e.st.UpdateUserAdmin(t.Context(), model.User{ID: "u-member", Username: "member", Role: model.UserRoleUser, Disabled: true}); err != nil {
		t.Fatal(err)
	}
	e.disable("member", true)
	wantEnd(t, lines)
}

// cutOff ends a request of member while its handler works.
type cutOff struct {
	model.Store
	first, during func() // first: before they are read
}

func (s *cutOff) GetUser(ctx context.Context, id string) (model.User, error) {
	if f := s.first; f != nil && id == "u-member" {
		s.first = nil
		f()
	}
	return s.Store.GetUser(ctx, id)
}

func (s *cutOff) ListSSHAuthorizedKeys(ctx context.Context, user string) ([]model.SSHAuthorizedKey, error) {
	s.during()
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	return s.Store.ListSSHAuthorizedKeys(ctx, user)
}

// A request that fails because its user is disabled meanwhile says so.
func TestDisabledDuringARequest(t *testing.T) {
	inBothModes(t, func(t *testing.T, mode string) {
		st := &cutOff{}
		e := newAccessEnv(t, mode, func(real *store.SQLiteStore) model.Store { st.Store = real; return st })
		st.during = func() { e.disable("member", true) }
		if code, body := e.do(e.header("member"), "GET", "/api/ssh/keys", ""); code != 403 || body != "{\"error\":\"account is disabled\"}\n" {
			t.Errorf("%d %s", code, body)
		}
		st.during = func() {}
		e.disable("member", false)
		if mode == "fido" {
			e.login("member")
		}
		st.first = func() { e.disable("member", true) }
		if code, body := e.do(e.header("member"), "GET", "/api/ssh/keys", ""); code != 403 {
			t.Errorf("before they are read: %d %s", code, body)
		}
		if code, _ := e.do(e.header("boss"), "GET", "/api/ssh/keys", ""); code != 200 {
			t.Errorf("another: %d", code)
		}
		if n := e.srv.OpenRequests(); n != 0 {
			t.Errorf("%d users have requests registered that are over", n)
		}
	})
}

// A request that ends for another reason does not say that.
func TestCancelledRequestOfAnEnabledUser(t *testing.T) {
	inBothModes(t, func(t *testing.T, mode string) {
		st := &cutOff{}
		e := newAccessEnv(t, mode, func(real *store.SQLiteStore) model.Store { st.Store = real; return st })
		ctx, cancel := context.WithCancel(t.Context())
		st.during = cancel // the client leaves
		req := httptest.NewRequestWithContext(ctx, "GET", "/api/ssh/keys", nil)
		req.Header = e.header("member")
		rec := httptest.NewRecorder()
		e.srv.ServeHTTP(rec, req)
		if ctx.Err() == nil || rec.Code == 403 || rec.Code < 400 || strings.Contains(rec.Body.String(), "disabled") {
			t.Errorf("%v: %d %s", ctx.Err(), rec.Code, rec.Body)
		}
	})
}

// A device whose user has no row, as of one deleted by hand, is refused.
func TestDeviceOfNobody(t *testing.T) {
	e := newAccessEnv(t, "proxy", nil)
	if _, err := e.st.CreateSSHClient(t.Context(), model.SSHClient{ID: "ws", UserID: "nobody", Name: "n", SecretHash: sshTestHash("s"), Status: model.SSHClientStatusActive}); err != nil {
		t.Fatal(err)
	}
	if _, err := e.st.CreatePushDevice(t.Context(), model.PushDevice{ID: "d", User: "nobody", Endpoint: "https://push.example/x", P256DH: "k", AuthSecret: "a", DeviceSecretHash: sshTestHash("s"), Status: model.PushDeviceStatusActive}); err != nil {
		t.Fatal(err)
	}
	for _, r := range [][3]string{{"GET", "/api/ssh/pods", "ws.s"}, {"GET", "/api/ssh/pods/p1/connect", "ws.s"}, {"GET", "/api/push/device/d/check", "s"}, {"POST", "/api/push/device/d/tts", "s"}} {
		if code, body := e.do(http.Header{"Authorization": {"Bearer " + r[2]}}, r[0], r[1], `{"text":"hi"}`); code != 403 {
			t.Errorf("%v: %d %s", r, code, body)
		}
	}
}
