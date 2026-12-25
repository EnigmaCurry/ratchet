package actor

import (
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/EnigmaCurry/ratchet/internal/imagegen"
	"github.com/EnigmaCurry/ratchet/internal/model"
)

// TestGenerateImageToolSendsEachServerItsKey: a bot's image tool sends the server's key to
// the server's image URL only, and says that a key is needed when another one asks for it.
func TestGenerateImageToolSendsEachServerItsKey(t *testing.T) {
	var got []string
	stub := func(name string) *httptest.Server {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			got = append(got, name+" "+r.Header.Get("Authorization"))
			http.Error(w, "who are you", http.StatusUnauthorized)
		}))
		t.Cleanup(srv.Close)
		return srv
	}
	server, own := stub("server"), stub("own")
	for _, c := range []struct {
		us    model.UserSettings
		want  string
		noKey bool
	}{
		{model.UserSettings{}, "server Bearer server-key", false},
		{model.UserSettings{ImageBaseURL: own.URL}, "own ", true},
		{model.UserSettings{ImageBaseURL: own.URL, ImageAPIKey: "own-key"}, "own Bearer own-key", false},
		{model.UserSettings{ImageAPIKey: "own-key"}, "server Bearer own-key", false},
	} {
		env, ctx := newTestEnv(t)
		cfg := &env.engine.deps.Cfg
		cfg.ImageBaseURL, cfg.ImageAPIKey, cfg.ImageModel = server.URL, "server-key", "gpt-image-1"
		env.engine.deps.ImageGen = imagegen.NewClient(cfg.ImageBaseURL, cfg.ImageAPIKey, cfg.ImageModel, nil)
		pod := model.Pod{ID: "pod-1", Slug: "p1", CreatedBy: "ryan"}
		if _, err := env.store.CreatePod(ctx, pod); err != nil {
			t.Fatal(err)
		}
		c.us.User = "ryan"
		if err := env.store.UpsertUserSettings(ctx, c.us); err != nil {
			t.Fatal(err)
		}
		got = nil
		tc := &toolCtx{engine: env.engine, ctx: ctx, pod: pod, bot: env.addBot("bot-1", "pod-1", "worker"), chainID: "c"}
		_, err := env.engine.toolGenerateImage(tc, map[string]any{"prompt": "p"})
		if err == nil || strings.Contains(err.Error(), imagegen.NoKey) != c.noKey || strings.Contains(err.Error(), "-key") {
			t.Errorf("%+v: %v", c.us, err)
		}
		if len(got) != 1 || got[0] != c.want {
			t.Errorf("%+v: sent %q, want %q", c.us, got, c.want)
		}
	}
}

// TestGenerateImageToolBorrowsNoSettings: a bot whose pod's creator has no image settings
// uses the server's, and without them asks for some, whatever another user has stored.
func TestGenerateImageToolBorrowsNoSettings(t *testing.T) {
	var got []string
	stub := func(name string) string {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			got = append(got, name+" "+r.Header.Get("Authorization"))
			http.Error(w, "no", http.StatusTeapot)
		}))
		t.Cleanup(srv.Close)
		return srv.URL
	}
	server, others := stub("server"), stub("others")
	for _, c := range []struct{ creator, serverURL, serverKey, want string }{
		{"ryan", server, "server-key", "server Bearer server-key"},
		{"ryan", "", "", ""},
		{"", server, "server-key", "server Bearer server-key"},
		{"", "", "", ""},
	} {
		env, ctx := newTestEnv(t)
		cfg := &env.engine.deps.Cfg
		cfg.ImageBaseURL, cfg.ImageAPIKey, cfg.ImageModel = c.serverURL, c.serverKey, "gpt-image-1"
		env.engine.deps.ImageGen = imagegen.NewClient(cfg.ImageBaseURL, cfg.ImageAPIKey, cfg.ImageModel, nil)
		pod := model.Pod{ID: "pod-1", Slug: "p1", CreatedBy: c.creator}
		if _, err := env.store.CreatePod(ctx, pod); err != nil {
			t.Fatal(err)
		}
		if err := env.store.UpsertUserSettings(ctx, model.UserSettings{User: "other", ImageBaseURL: others, ImageAPIKey: "others-key"}); err != nil {
			t.Fatal(err)
		}
		got = nil
		tc := &toolCtx{engine: env.engine, ctx: ctx, pod: pod, bot: env.addBot("bot-1", "pod-1", "worker"), chainID: "c"}
		_, err := env.engine.toolGenerateImage(tc, map[string]any{"prompt": "p"})
		if err == nil || strings.Contains(err.Error(), "menu → Image Generation") != (c.want == "") {
			t.Errorf("%+v: %v", c, err)
		}
		if sent := strings.Join(got, ", "); sent != c.want {
			t.Errorf("%+v: sent %q", c, sent)
		}
	}
}

// TestGenerateImageToolSSHForAdminsOnly: a bot starts ssh for the address of its pod's
// creator only while that is an active admin, whoever talks to it.
func TestGenerateImageToolSSHForAdminsOnly(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "ssh"), []byte("#!/bin/sh\necho \"$*\" >> "+dir+"/log\nexit 255\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
	var got []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		got = append(got, r.Header.Get("Authorization"))
		http.Error(w, "no", http.StatusTeapot)
	}))
	t.Cleanup(srv.Close)
	admin := model.User{ID: "ryan", Role: model.UserRoleAdmin}
	for _, c := range []struct {
		name           string
		users          map[string]model.User
		serverURL, own string
		wantSSH        string // its destination
		wantHTTP       string
	}{
		{"admin", map[string]model.User{"ryan": admin}, srv.URL, "ssh://mine", "mine", ""},
		{"user", map[string]model.User{"ryan": {ID: "ryan", Role: model.UserRoleUser}, "other": {ID: "other", Role: model.UserRoleAdmin}}, srv.URL, "ssh://mine", "", "Bearer server-key"},
		{"disabled admin", map[string]model.User{"ryan": {ID: "ryan", Role: model.UserRoleAdmin, Disabled: true}}, srv.URL, "ssh://mine", "", "Bearer server-key"},
		{"unknown", nil, srv.URL, "ssh://mine", "", "Bearer server-key"},
		{"user, no server", nil, "", "ssh://mine", "", ""},
		{"user, https", nil, "", srv.URL, "", "Bearer own-key"},
		{"user, ssh of the server", nil, "ssh://home", "", "home", ""},
	} {
		t.Run(c.name, func(t *testing.T) {
			env, ctx := newTestEnv(t)
			env.store.users = c.users
			cfg := &env.engine.deps.Cfg
			cfg.ImageBaseURL = c.serverURL
			if c.serverURL != "" {
				cfg.ImageAPIKey = "server-key"
			}
			env.engine.deps.ImageGen = imagegen.NewClient(cfg.ImageBaseURL, cfg.ImageAPIKey, "gpt-image-1", nil)
			pod := model.Pod{ID: "pod-1", Slug: "p1", CreatedBy: "ryan"}
			if _, err := env.store.CreatePod(ctx, pod); err != nil {
				t.Fatal(err)
			}
			if err := env.store.UpsertUserSettings(ctx, model.UserSettings{User: "ryan", ImageBaseURL: c.own, ImageAPIKey: "own-key"}); err != nil {
				t.Fatal(err)
			}
			got = nil
			_ = os.Remove(dir + "/log")
			tc := &toolCtx{engine: env.engine, ctx: ctx, pod: pod, bot: env.addBot("bot-1", "pod-1", "worker"), chainID: "c"}
			_, err := env.engine.toolGenerateImage(tc, map[string]any{"prompt": "p"})
			if err == nil || strings.Contains(err.Error(), "menu → Image Generation") != (c.wantSSH+c.wantHTTP == "") {
				t.Errorf("%v", err)
			}
			log, _ := os.ReadFile(dir + "/log")
			if (len(log) > 0) != (c.wantSSH != "") || !strings.HasSuffix(strings.TrimSpace(string(log)), c.wantSSH) {
				t.Errorf("ssh started with %q, want %q", log, c.wantSSH)
			}
			if sent := strings.Join(got, ", "); sent != c.wantHTTP {
				t.Errorf("sent %q, want %q", sent, c.wantHTTP)
			}
		})
	}
}

// TestGenerateImageToolTunnelError: no bot says why a tunnel failed, also not one of an
// admin's, whose Pod can have other members.
func TestGenerateImageToolTunnelError(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "ssh"), []byte("#!/bin/sh\necho 'tunneler@home: no' >&2\nexit 255\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
	for _, role := range []string{model.UserRoleAdmin, model.UserRoleUser} {
		env, ctx := newTestEnv(t)
		env.store.users = map[string]model.User{"ryan": {ID: "ryan", Role: role}}
		cfg := &env.engine.deps.Cfg
		cfg.ImageBaseURL = "ssh://tunneler@home/secretpath"
		env.engine.deps.ImageGen = imagegen.NewClient(cfg.ImageBaseURL, "", "m", nil)
		pod := model.Pod{ID: "pod-1", Slug: "p1", CreatedBy: "ryan"}
		if _, err := env.store.CreatePod(ctx, pod); err != nil {
			t.Fatal(err)
		}
		tc := &toolCtx{engine: env.engine, ctx: ctx, pod: pod, bot: env.addBot("bot-1", "pod-1", "worker"), chainID: "c"}
		_, err := env.engine.toolGenerateImage(tc, map[string]any{"prompt": "p"})
		if err == nil || strings.Contains(err.Error(), "tunneler") || strings.Contains(err.Error(), "secretpath") || !strings.Contains(err.Error(), "administrator") {
			t.Errorf("%s: %v", role, err)
		}
	}
}

// TestGenerateImageToolLongAddress: a bot whose server answers an error is told only that when
// the address is too long to be taken out of the answer.
func TestGenerateImageToolLongAddress(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "ssh"), []byte("#!/bin/sh\nread -r line\nprintf 'HTTP/1.1 414 URI Too Long\\r\\nConnection: close\\r\\nContent-Length: 8\\r\\n\\r\\ntunneler'\nexec cat >/dev/null\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
	for size, want := range map[int]string{9: "414 URI Too Long: …", 300_000: "administrator"} {
		env, ctx := newTestEnv(t)
		cfg := &env.engine.deps.Cfg
		cfg.ImageBaseURL = "ssh://tunneler@home/" + strings.Repeat("p", size)
		env.engine.deps.ImageGen = imagegen.NewClient(cfg.ImageBaseURL, "", "m", nil)
		pod := model.Pod{ID: "pod-1", Slug: "p1", CreatedBy: "ryan"}
		if _, err := env.store.CreatePod(ctx, pod); err != nil {
			t.Fatal(err)
		}
		tc := &toolCtx{engine: env.engine, ctx: ctx, pod: pod, bot: env.addBot("bot-1", "pod-1", "worker"), chainID: "c"}
		if _, err := env.engine.toolGenerateImage(tc, map[string]any{"prompt": "p"}); err == nil || !strings.Contains(err.Error(), want) || strings.Contains(err.Error(), "tunneler") {
			t.Errorf("path of %d: %.300v", size, err)
		}
	}
}
