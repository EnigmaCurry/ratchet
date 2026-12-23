package server_test

import (
	"context"
	"encoding/json"
	"fmt"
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
	"github.com/EnigmaCurry/ratchet/internal/podsvc"
	"github.com/EnigmaCurry/ratchet/internal/sandbox"
	"github.com/EnigmaCurry/ratchet/internal/server"
	"github.com/EnigmaCurry/ratchet/internal/store"
	"github.com/EnigmaCurry/ratchet/internal/vault"
)

// svcSandbox adds the pod services methods to the shared fake sandbox.
type svcSandbox struct {
	*fakeSandbox
	smu     sync.Mutex
	calls   []string
	nextErr error
}

func (f *svcSandbox) record(c string) error {
	f.smu.Lock()
	defer f.smu.Unlock()
	f.calls = append(f.calls, c)
	err := f.nextErr
	f.nextErr = nil
	return err
}

func (f *svcSandbox) callList() []string {
	f.smu.Lock()
	defer f.smu.Unlock()
	return append([]string(nil), f.calls...)
}

var (
	svcTime = time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)
	svcExit = 143
)

// checkMemberBody fails unless raw (or its "status", for an error body) is
// what a member who is not the owner may receive: the Pod's flags, each
// service's name and state only, and each view's name, title, mode and
// service. It returns the decoded event.
func checkMemberBody(t *testing.T, label string, raw []byte) podsvc.Event {
	t.Helper()
	allowTop := map[string]bool{"pod_id": true, "container_running": true, "locked": true, "config_known": true,
		"config_invalid": true, "services": true, "views": true}
	allowSvc := map[string]bool{"name": true, "state": true}
	allowView := map[string]bool{"name": true, "title": true, "mode": true, "service": true}
	var m map[string]json.RawMessage
	if err := json.Unmarshal(raw, &m); err != nil {
		t.Fatalf("%s: %s (%v)", label, raw, err)
	}
	if _, ok := m["error"]; ok {
		delete(m, "code")
		st, ok := m["status"]
		if len(m) > 2 || (len(m) == 2 && !ok) {
			t.Fatalf("%s: error body keys: %s", label, raw)
		}
		if !ok {
			return podsvc.Event{}
		}
		raw = st
		m = nil
		if err := json.Unmarshal(raw, &m); err != nil {
			t.Fatalf("%s: status %s (%v)", label, raw, err)
		}
	}
	keys := func(what string, obj map[string]json.RawMessage, allow map[string]bool) {
		for k := range obj {
			if !allow[k] {
				t.Fatalf("%s: %s key %q in %s", label, what, k, raw)
			}
		}
	}
	keys("top", m, allowTop)
	var lists struct {
		Services []map[string]json.RawMessage `json:"services"`
		Views    []map[string]json.RawMessage `json:"views"`
	}
	_ = json.Unmarshal(raw, &lists)
	for _, sv := range lists.Services {
		keys("service", sv, allowSvc)
	}
	for _, v := range lists.Views {
		keys("view", v, allowView)
	}
	var ev podsvc.Event
	if err := json.Unmarshal(raw, &ev); err != nil {
		t.Fatalf("%s: %s (%v)", label, raw, err)
	}
	return ev
}

func svcStatus(pod model.Pod) podsvc.Status {
	return podsvc.Status{PodID: pod.ID, ContainerRunning: true, ConfigPath: podsvc.ConfigPath, ConfigKnown: true, ConfigFound: true,
		Services: []podsvc.ServiceStatus{{Name: "web", State: podsvc.StateRunning, Port: 8000, PID: 7,
			StartedAt: &svcTime, ExitedAt: &svcTime, LastExitCode: &svcExit, Restarts: 3, NextRestartAt: &svcTime,
			Argv: []string{"SECRET-ARGV"}, Cwd: "/workspace/SECRET-CWD", EnvNames: []string{"SECRET_ENV"}, Message: "SECRET-MSG"}},
		Views: []podsvc.View{{Name: "site", Service: "web", Port: 8000, Path: "/SECRET-PATH", Mode: "iframe", Title: "Site"}}}
}

func (f *svcSandbox) PodServices(_ context.Context, pod model.Pod) (podsvc.Status, error) {
	return svcStatus(pod), f.record("status " + pod.ID)
}

func (f *svcSandbox) ReloadPodServices(_ context.Context, pod model.Pod) (podsvc.Status, error) {
	return svcStatus(pod), f.record("reload " + pod.ID)
}

func (f *svcSandbox) PodServiceAction(_ context.Context, pod model.Pod, name, action string) (podsvc.Status, error) {
	return svcStatus(pod), f.record(action + " " + pod.ID + " " + name)
}

func (f *svcSandbox) PodServiceLogs(_ context.Context, pod model.Pod, name string, lines int) (string, error) {
	return "hello\n", f.record(fmt.Sprintf("logs %s %s %d", pod.ID, name, lines))
}

func TestPodServicesAPI(t *testing.T) {
	st, err := store.Open(filepath.Join(t.TempDir(), "ratchet.db"))
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	defer st.Close()
	cfg := config.Config{AuthMode: "proxy", AuthUserHeader: "X-Forwarded-User", DefaultAutoLockS: 43200, MaxBotHops: 12}
	sb := &svcSandbox{fakeSandbox: newFakeSandbox()}
	srv := server.New(server.Deps{
		Cfg:             cfg,
		Store:           st,
		Sandbox:         sb,
		Vault:           vault.New(),
		AuthMiddleware:  auth.Middleware(cfg.AuthUserHeader, ""),
		UserFromContext: auth.UserFromContext,
	})
	ctx := context.Background()
	mkUser := func(id string) model.User {
		u, err := st.EnsureUser(ctx, id, id, model.UserRoleUser)
		if err != nil {
			t.Fatal(err)
		}
		return u
	}
	owner, editor, viewer, outsider := mkUser("u-owner"), mkUser("u-editor"), mkUser("u-viewer"), mkUser("u-outsider")
	pod, err := st.CreatePod(ctx, model.Pod{OwnerUserID: owner.ID, CreatedBy: owner.ID, Slug: "svc", DisplayName: "Svc"})
	if err != nil {
		t.Fatal(err)
	}
	for _, m := range []struct {
		u    model.User
		role model.PodRole
	}{{owner, model.PodRoleOwner}, {editor, model.PodRoleEditor}, {viewer, model.PodRoleViewer}} {
		if err := st.SetPodMember(ctx, pod.ID, m.u.ID, m.role); err != nil {
			t.Fatal(err)
		}
	}
	otherPod, err := st.CreatePod(ctx, model.Pod{OwnerUserID: outsider.ID, CreatedBy: outsider.ID, Slug: "other", DisplayName: "Other"})
	if err != nil {
		t.Fatal(err)
	}
	encPod, err := st.CreatePod(ctx, model.Pod{OwnerUserID: owner.ID, CreatedBy: owner.ID, Slug: "enc", DisplayName: "Enc", Encrypted: true})
	if err != nil {
		t.Fatal(err)
	}
	for _, m := range []struct {
		u    model.User
		role model.PodRole
	}{{owner, model.PodRoleOwner}, {editor, model.PodRoleEditor}, {viewer, model.PodRoleViewer}} {
		if err := st.SetPodMember(ctx, encPod.ID, m.u.ID, m.role); err != nil {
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
	base := "/api/pods/" + pod.ID + "/services"

	// Roles: GET status and logs are owner-only; actions need editor.
	cases := []struct {
		method, path string
		ok           map[string]bool
	}{
		{"GET", base, map[string]bool{owner.ID: true, editor.ID: true, viewer.ID: true}},
		{"GET", base + "/web/logs?tail=5", map[string]bool{owner.ID: true}},
		{"POST", base + "/reload", map[string]bool{owner.ID: true, editor.ID: true}},
		{"POST", base + "/web/start", map[string]bool{owner.ID: true, editor.ID: true}},
		{"POST", base + "/web/stop", map[string]bool{owner.ID: true, editor.ID: true}},
		{"POST", base + "/web/restart", map[string]bool{owner.ID: true, editor.ID: true}},
	}
	for _, c := range cases {
		for _, u := range []model.User{owner, editor, viewer, outsider} {
			before := len(sb.callList())
			rr := do(c.method, u.ID, c.path, nil)
			reached := len(sb.callList()) > before
			if c.ok[u.ID] {
				if rr.Code != http.StatusOK || !reached {
					t.Fatalf("%s %s as %s: %d %s", c.method, c.path, u.ID, rr.Code, rr.Body.String())
				}
			} else {
				if rr.Code != http.StatusNotFound && rr.Code != http.StatusForbidden {
					t.Fatalf("%s %s as %s: got %d, want 403/404", c.method, c.path, u.ID, rr.Code)
				}
				if reached {
					t.Fatalf("%s %s as %s reached the sandbox", c.method, c.path, u.ID)
				}
			}
		}
	}
	if calls := sb.callList(); !strings.Contains(strings.Join(calls, "|"), "logs "+pod.ID+" web 5") {
		t.Fatalf("calls: %v", calls)
	}

	// A member who is not the owner reads only the live part: states, and the
	// views' names, titles and modes (to open Webview tiles), never commands,
	// cwd, env names, ports, paths, messages or the log path.
	for _, u := range []model.User{editor, viewer} {
		rr := do("GET", u.ID, base, nil)
		body := rr.Body.String()
		for _, bad := range []string{"SECRET", "config_path", "log_path", `"port"`, `"path"`, "argv", "env_names"} {
			if strings.Contains(body, bad) {
				t.Fatalf("GET as %s shows %s: %s", u.ID, bad, body)
			}
		}
		ev := checkMemberBody(t, "GET as "+u.ID, rr.Body.Bytes())
		var err error
		if ev.PodID != pod.ID || !ev.ConfigKnown ||
			len(ev.Views) != 1 || ev.Views[0] != (podsvc.LiveView{Name: "site", Title: "Site", Mode: "iframe", Service: "web"}) ||
			len(ev.Services) != 1 || ev.Services[0].State != podsvc.StateRunning {
			t.Fatalf("GET as %s: %s (%v)", u.ID, body, err)
		}
	}

	// The status body is what the sandbox reported.
	rr := do("GET", owner.ID, base, nil)
	var got podsvc.Status
	if err := json.Unmarshal(rr.Body.Bytes(), &got); err != nil || got.PodID != pod.ID || len(got.Views) != 1 {
		t.Fatalf("status body %s (%v)", rr.Body.String(), err)
	}
	if s := got.Services; len(s) != 1 || s[0].PID != 7 || s[0].Restarts != 3 || s[0].LastExitCode == nil || *s[0].LastExitCode != 143 ||
		s[0].StartedAt == nil || s[0].NextRestartAt == nil {
		t.Fatalf("owner status lost the live details: %s", rr.Body.String())
	}

	// Being an admin is no ownership: an admin who is an editor of an owned Pod
	// reads the live part as any member (the rule of the server's other
	// owner-only reads, packages.go and requirePodAccess). Only a legacy Pod
	// with no owner gives an admin the owner's view.
	admin, err := st.EnsureUser(ctx, "u-admin", "u-admin", model.UserRoleAdmin)
	if err != nil {
		t.Fatal(err)
	}
	if err := st.SetPodMember(ctx, pod.ID, admin.ID, model.PodRoleEditor); err != nil {
		t.Fatal(err)
	}
	rr = do("GET", admin.ID, base, nil)
	if body := rr.Body.String(); rr.Code != http.StatusOK || strings.Contains(body, `"port"`) || strings.Contains(body, "config_path") {
		t.Fatalf("GET as an admin editor of an owned Pod: %d %s", rr.Code, body)
	}
	checkMemberBody(t, "GET as an admin editor", rr.Body.Bytes())
	legacy, err := st.CreatePod(ctx, model.Pod{Slug: "legacy", DisplayName: "Legacy"})
	if err != nil {
		t.Fatal(err)
	}
	if legacy.OwnerUserID != "" {
		t.Fatalf("legacy Pod has an owner: %q", legacy.OwnerUserID)
	}
	rr = do("GET", admin.ID, "/api/pods/"+legacy.ID+"/services", nil)
	if body := rr.Body.String(); rr.Code != http.StatusOK || !strings.Contains(body, "config_path") || !strings.Contains(body, `"port"`) {
		t.Fatalf("GET as an admin on an ownerless Pod: %d %s", rr.Code, body)
	}
	if rr := do("GET", editor.ID, "/api/pods/"+legacy.ID+"/services", nil); rr.Code != http.StatusNotFound {
		t.Fatalf("GET as a non-admin on an ownerless Pod: %d", rr.Code)
	}

	// The GET's error path answers a member who is not the owner with the
	// generic text and the live part only, never the error itself.
	for _, u := range []model.User{editor, viewer} {
		sb.smu.Lock()
		sb.nextErr = fmt.Errorf("docker exec: SECRET-GET-ERROR")
		sb.smu.Unlock()
		rr := do("GET", u.ID, base, nil)
		if rr.Code != http.StatusInternalServerError || strings.Contains(rr.Body.String(), "SECRET") {
			t.Fatalf("GET error as %s: %d %s", u.ID, rr.Code, rr.Body.String())
		}
		checkMemberBody(t, "GET error as "+u.ID, rr.Body.Bytes())
	}
	sb.smu.Lock()
	sb.nextErr = fmt.Errorf("docker exec: SECRET-GET-ERROR")
	sb.smu.Unlock()
	if rr := do("GET", owner.ID, base, nil); rr.Code != http.StatusInternalServerError || !strings.Contains(rr.Body.String(), "SECRET-GET-ERROR") {
		t.Fatalf("GET error as owner: %d %s", rr.Code, rr.Body.String())
	}

	// Another user's Pod: 404 for its owner-to-be-guessed, never reached.
	before := len(sb.callList())
	for _, p := range []string{"/api/pods/" + otherPod.ID + "/services", "/api/pods/" + otherPod.ID + "/services/web/start"} {
		m := "GET"
		if strings.HasSuffix(p, "start") {
			m = "POST"
		}
		if rr := do(m, owner.ID, p, nil); rr.Code != http.StatusNotFound {
			t.Fatalf("%s %s on another user's pod: %d", m, p, rr.Code)
		}
	}
	if len(sb.callList()) != before {
		t.Fatal("another user's pod reached the sandbox")
	}

	// No user at all.
	if rr := do("GET", "", base, nil); rr.Code != http.StatusUnauthorized && rr.Code != http.StatusForbidden {
		t.Fatalf("anonymous: %d", rr.Code)
	}

	// CSRF: a cross-origin or cross-site POST is refused before the handler.
	before = len(sb.callList())
	for _, hdr := range []map[string]string{
		{"Origin": "https://evil.example"},
		{"Sec-Fetch-Site": "cross-site"},
		{"Sec-Fetch-Site": "same-site"},
	} {
		if rr := do("POST", owner.ID, base+"/web/start", hdr); rr.Code != http.StatusForbidden {
			t.Fatalf("CSRF %v: %d", hdr, rr.Code)
		}
		if rr := do("POST", owner.ID, base+"/reload", hdr); rr.Code != http.StatusForbidden {
			t.Fatalf("CSRF reload %v: %d", hdr, rr.Code)
		}
	}
	if len(sb.callList()) != before {
		t.Fatal("a cross-site POST reached the sandbox")
	}

	// Bad names, actions and tail values never reach the sandbox.
	for _, c := range []struct{ m, p string }{
		{"POST", base + "/Web/start"},
		{"POST", base + "/a%2Fb/start"},
		{"POST", base + "/web/kill"},
		{"GET", base + "/web/logs?tail=0"},
		{"GET", base + "/web/logs?tail=100000"},
		{"GET", base + "/web/logs?tail=x"},
		{"GET", base + "/..%2Fetc/logs"},
	} {
		if rr := do(c.m, owner.ID, c.p, nil); rr.Code < 400 {
			t.Fatalf("%s %s: %d", c.m, c.p, rr.Code)
		}
	}
	if len(sb.callList()) != before {
		t.Fatalf("bad input reached the sandbox: %v", sb.callList()[before:])
	}

	// Locked (encrypted, never unlocked) Pod: GET says locked and nothing
	// else; actions and logs are 423; the sandbox is never asked.
	encBase := "/api/pods/" + encPod.ID + "/services"
	rr = do("GET", owner.ID, encBase, nil)
	if rr.Code != http.StatusOK {
		t.Fatalf("locked GET: %d", rr.Code)
	}
	got = podsvc.Status{}
	_ = json.Unmarshal(rr.Body.Bytes(), &got)
	if !got.Locked || len(got.Services) != 0 || len(got.Views) != 0 {
		t.Fatalf("locked status: %s", rr.Body.String())
	}
	for _, u := range []model.User{editor, viewer} {
		rr := do("GET", u.ID, encBase, nil)
		ev := checkMemberBody(t, "locked GET as "+u.ID, rr.Body.Bytes())
		if rr.Code != http.StatusOK || !ev.Locked || ev.ContainerRunning || ev.ConfigKnown || len(ev.Services) != 0 || len(ev.Views) != 0 {
			t.Fatalf("locked GET as %s: %d %s", u.ID, rr.Code, rr.Body.String())
		}
	}
	for _, c := range []struct{ m, p string }{
		{"POST", encBase + "/reload"}, {"POST", encBase + "/web/start"}, {"POST", encBase + "/web/stop"}, {"GET", encBase + "/web/logs"},
	} {
		if rr := do(c.m, owner.ID, c.p, nil); rr.Code != http.StatusLocked {
			t.Fatalf("%s %s on a locked pod: %d", c.m, c.p, rr.Code)
		}
	}
	if len(sb.callList()) != before {
		t.Fatal("a locked pod reached the sandbox")
	}

	// Error mapping.
	for _, c := range []struct {
		err  error
		code int
	}{
		{sandbox.ErrServiceNotFound, http.StatusNotFound},
		{sandbox.ErrPodNotRunning, http.StatusConflict},
		{sandbox.ErrStartupNotApproved, http.StatusConflict},
		{&podsvc.ParseError{Problems: []string{"bad"}}, http.StatusUnprocessableEntity},
		{model.ErrPodLocked, http.StatusLocked},
		{model.ErrPodDeleted, http.StatusConflict},
	} {
		sb.smu.Lock()
		sb.nextErr = c.err
		sb.smu.Unlock()
		if rr := do("POST", owner.ID, base+"/reload", nil); rr.Code != c.code {
			t.Fatalf("%v: %d, want %d", c.err, rr.Code, c.code)
		} else if (c.err == sandbox.ErrStartupNotApproved) != strings.Contains(rr.Body.String(), `"code":"startup_not_approved"`) {
			t.Fatalf("%v: %s", c.err, rr.Body.String())
		}
	}

	// What a POST answers depends on the caller's role: the owner gets the
	// full status, an editor only names and live states, in success and in
	// error bodies alike, and generic error text.
	posts := []string{base + "/reload", base + "/web/start", base + "/web/stop", base + "/web/restart", base + "/nonexistent/stop"}
	errs := []struct {
		err  error
		code int
	}{
		{nil, http.StatusOK},
		{sandbox.ErrServiceNotFound, http.StatusNotFound},
		{sandbox.ErrPodNotRunning, http.StatusConflict},
		{sandbox.ErrStartupNotApproved, http.StatusConflict},
		{&podsvc.ParseError{Problems: []string{"line 3: SECRET-PROBLEM"}}, http.StatusUnprocessableEntity},
		{fmt.Errorf("docker exec: SECRET-INTERNAL"), http.StatusInternalServerError},
		{context.DeadlineExceeded, http.StatusServiceUnavailable},
	}
	for _, path := range posts {
		for _, e := range errs {
			for _, u := range []model.User{owner, editor} {
				sb.smu.Lock()
				sb.nextErr = e.err
				sb.smu.Unlock()
				rr := do("POST", u.ID, path, nil)
				body := rr.Body.String()
				if rr.Code != e.code {
					t.Fatalf("POST %s as %s with %v: %d, want %d (%s)", path, u.ID, e.err, rr.Code, e.code, body)
				}
				leaks := strings.Contains(body, "SECRET")
				if u.ID == owner.ID {
					if !strings.Contains(body, "SECRET-ARGV") {
						t.Fatalf("owner POST %s with %v lost the full status: %s", path, e.err, body)
					}
					continue
				}
				if leaks || strings.Contains(body, "config_path") || strings.Contains(body, `"path"`) || strings.Contains(body, `"port"`) || strings.Contains(body, "log_path") {
					t.Fatalf("editor POST %s with %v sees owner-only data: %s", path, e.err, body)
				}
				raw := rr.Body.Bytes()
				if e.err != nil {
					var wrap struct {
						Error  string        `json:"error"`
						Code   string        `json:"code"`
						Status *podsvc.Event `json:"status"`
					}
					if err := json.Unmarshal(raw, &wrap); err != nil || wrap.Error == "" || wrap.Status == nil {
						t.Fatalf("editor error body %s (%v)", body, err)
					}
				}
				ev := checkMemberBody(t, "editor POST "+path, raw)
				if ev.PodID != pod.ID || len(ev.Services) != 1 || ev.Services[0].Name != "web" || ev.Services[0].State != podsvc.StateRunning {
					t.Fatalf("editor live status: %s", body)
				}
			}
		}
	}
}

// sumSandbox adds cached services summaries (and running containers) to
// svcSandbox for the Pod list's services_summary.
type sumSandbox struct {
	*svcSandbox
	running map[string]string       // pod id -> running container id
	cached  map[string]podsvc.Event // pod id -> cached live part
	cids    map[string]string       // pod id -> container the cache belongs to
	asked   []string
}

func (f *sumSandbox) PodStatus(_ context.Context, pod model.Pod) (model.PodVMStatus, error) {
	if cid := f.running[pod.ID]; cid != "" {
		return model.PodVMStatus{PodID: pod.ID, PodSlug: pod.Slug, State: "active", ContainerID: cid}, nil
	}
	return model.PodVMStatus{PodID: pod.ID, PodSlug: pod.Slug, State: "reaped"}, nil
}

func (f *sumSandbox) CachedPodServices(pod model.Pod, cid string) (podsvc.Event, bool) {
	f.smu.Lock()
	f.asked = append(f.asked, pod.ID)
	f.smu.Unlock()
	ev, ok := f.cached[pod.ID]
	if !ok || cid == "" || f.cids[pod.ID] != cid {
		return podsvc.Event{}, false
	}
	return ev, true
}

func TestPodListServicesSummary(t *testing.T) {
	st, err := store.Open(filepath.Join(t.TempDir(), "ratchet.db"))
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	defer st.Close()
	cfg := config.Config{AuthMode: "proxy", AuthUserHeader: "X-Forwarded-User", DefaultAutoLockS: 43200, MaxBotHops: 12}
	sb := &sumSandbox{svcSandbox: &svcSandbox{fakeSandbox: newFakeSandbox()},
		running: map[string]string{}, cached: map[string]podsvc.Event{}, cids: map[string]string{}}
	srv := server.New(server.Deps{
		Cfg:             cfg,
		Store:           st,
		Sandbox:         sb,
		Vault:           vault.New(),
		AuthMiddleware:  auth.Middleware(cfg.AuthUserHeader, ""),
		UserFromContext: auth.UserFromContext,
	})
	ctx := context.Background()
	mkUser := func(id string) model.User {
		u, err := st.EnsureUser(ctx, id, id, model.UserRoleUser)
		if err != nil {
			t.Fatal(err)
		}
		return u
	}
	owner, viewer, outsider := mkUser("u-owner"), mkUser("u-viewer"), mkUser("u-outsider")
	mkPod := func(slug string, enc bool) model.Pod {
		p, err := st.CreatePod(ctx, model.Pod{OwnerUserID: owner.ID, CreatedBy: owner.ID, Slug: slug, DisplayName: slug, Encrypted: enc})
		if err != nil {
			t.Fatal(err)
		}
		if err := st.SetPodMember(ctx, p.ID, owner.ID, model.PodRoleOwner); err != nil {
			t.Fatal(err)
		}
		if err := st.SetPodMember(ctx, p.ID, viewer.ID, model.PodRoleViewer); err != nil {
			t.Fatal(err)
		}
		return p
	}
	live := mkPod("live", false)         // running, cached: has a summary
	stopped := mkPod("stopped", false)   // asleep (cache from before): none
	uncached := mkPod("uncached", false) // running, nothing cached: none
	stale := mkPod("stale", false)       // cache of an older container: none
	locked := mkPod("locked", true)      // encrypted and locked: none
	other, err := st.CreatePod(ctx, model.Pod{OwnerUserID: outsider.ID, CreatedBy: outsider.ID, Slug: "other", DisplayName: "other"})
	if err != nil {
		t.Fatal(err)
	}
	ev := func(p model.Pod) podsvc.Event {
		return podsvc.Event{PodID: p.ID, ContainerRunning: true, ConfigKnown: true,
			Services: []podsvc.LiveService{{Name: "web", State: podsvc.StateRunning}},
			Views:    []podsvc.LiveView{{Name: "site", Title: "Site", Mode: "iframe", Service: "web"}}}
	}
	for _, p := range []model.Pod{live, uncached, stale, locked, other} {
		sb.running[p.ID] = "cid-" + p.ID
	}
	for _, p := range []model.Pod{live, stopped, stale, locked, other} {
		sb.cached[p.ID] = ev(p)
		sb.cids[p.ID] = "cid-" + p.ID
	}
	sb.cids[stale.ID] = "cid-old"
	sb.cids[stopped.ID] = "cid-gone"

	list := func(user string) map[string]map[string]json.RawMessage {
		t.Helper()
		req := httptest.NewRequest(http.MethodGet, "/api/pods", nil)
		req.Header.Set("X-Forwarded-User", user)
		rr := httptest.NewRecorder()
		srv.ServeHTTP(rr, req)
		if rr.Code != http.StatusOK {
			t.Fatalf("GET /api/pods as %s: %d %s", user, rr.Code, rr.Body.String())
		}
		var pods []map[string]json.RawMessage
		if err := json.Unmarshal(rr.Body.Bytes(), &pods); err != nil {
			t.Fatal(err)
		}
		out := map[string]map[string]json.RawMessage{}
		for _, p := range pods {
			var id string
			_ = json.Unmarshal(p["id"], &id)
			out[id] = p
		}
		return out
	}
	for _, user := range []string{owner.ID, viewer.ID} {
		pods := list(user)
		if _, ok := pods[other.ID]; ok {
			t.Fatalf("%s sees another user's Pod", user)
		}
		raw, ok := pods[live.ID]["services_summary"]
		if !ok {
			t.Fatalf("%s: no services_summary on the live Pod: %v", user, pods[live.ID])
		}
		got := checkMemberBody(t, user+" summary", raw)
		if got.PodID != live.ID || !got.ContainerRunning || len(got.Services) != 1 || len(got.Views) != 1 || got.Views[0].Name != "site" {
			t.Fatalf("%s: summary = %s", user, raw)
		}
		for _, p := range []model.Pod{stopped, uncached, stale, locked} {
			if _, ok := pods[p.ID]; !ok {
				t.Fatalf("%s: Pod %s missing from the list", user, p.Slug)
			}
			if raw, ok := pods[p.ID]["services_summary"]; ok {
				t.Fatalf("%s: Pod %s has services_summary %s", user, p.Slug, raw)
			}
			// The rest of the entry is unchanged.
			for _, k := range []string{"vm_status", "bots"} {
				if _, ok := pods[p.ID][k]; !ok {
					t.Fatalf("%s: Pod %s lost %q", user, p.Slug, k)
				}
			}
		}
	}
	outs := list(outsider.ID)
	if len(outs) != 1 {
		t.Fatalf("outsider sees %d Pods", len(outs))
	}
	if _, ok := outs[other.ID]["services_summary"]; !ok {
		t.Fatal("outsider: no summary on their own running Pod")
	}
	// Listing never asks for the full status (no exec into Pods).
	for _, c := range sb.callList() {
		t.Fatalf("listing called the services API: %s", c)
	}
	// The locked and stopped Pods were never even looked up.
	for _, id := range sb.asked {
		if id == locked.ID || id == stopped.ID {
			t.Fatalf("asked the cache for %s", id)
		}
	}
}
