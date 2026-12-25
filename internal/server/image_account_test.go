package server_test

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/EnigmaCurry/ratchet/internal/auth"
	"github.com/EnigmaCurry/ratchet/internal/config"
	"github.com/EnigmaCurry/ratchet/internal/imagegen"
	"github.com/EnigmaCurry/ratchet/internal/model"
	"github.com/EnigmaCurry/ratchet/internal/server"
	"github.com/EnigmaCurry/ratchet/internal/transcribe"
	"github.com/EnigmaCurry/ratchet/internal/tts"
)

const imageSettingsPath = "/api/account/image-settings"

// useImages gives the server of env the image URL and key, and returns a bot of ryan's.
func (e *staleEnv) useImages(t *testing.T, baseURL, key string) model.Bot {
	t.Helper()
	cfg := e.cfg
	cfg.ImageBaseURL, cfg.ImageAPIKey, cfg.ImageModel = baseURL, key, "gpt-image-1"
	e.srv = newImageServer(*e, cfg)
	pod, err := e.st.CreatePod(t.Context(), model.Pod{ID: "pod", Slug: "pod", CreatedBy: "ryan"})
	if err != nil {
		t.Fatal(err)
	}
	bot, err := e.st.CreateBot(t.Context(), model.Bot{PodID: pod.ID, Name: "bot"})
	if err != nil {
		t.Fatal(err)
	}
	return bot
}

func newImageServer(e staleEnv, cfg config.Config) *server.Server {
	return server.New(server.Deps{Cfg: cfg, Store: e.st, Sandbox: e.sb, Hub: e.hub, Actor: e.fa, Secrets: e.sealer,
		ImageGen:       imagegen.NewClient(cfg.ImageBaseURL, cfg.ImageAPIKey, cfg.ImageModel, nil),
		AuthMiddleware: auth.Middleware(cfg.AuthUserHeader, ""), UserFromContext: asRyan})
}

// makeImages has bot's textures painted for ryan.
func (e staleEnv) makeImages(t *testing.T, bot model.Bot) (recs []*httptest.ResponseRecorder) {
	t.Helper()
	for _, kind := range []string{"generate-texture", "generate-torso-texture"} {
		rec := e.do(t, http.MethodPost, "/api/bots/"+bot.ID+"/avatar/"+kind, `{"prompt":"p"}`)
		if rec.Code == http.StatusForbidden || rec.Code == http.StatusNotFound {
			t.Errorf("%s: %d %s", kind, rec.Code, rec.Body)
		}
		recs = append(recs, rec)
	}
	return recs
}

// TestImageSettingsOfOthersAreNotUsed: a user with no image settings has those of the server,
// and none without them, whatever another user, here an admin, has stored.
func TestImageSettingsOfOthersAreNotUsed(t *testing.T) {
	for _, c := range []struct {
		name       string
		withServer bool
		own        *model.UserSettings
	}{
		{"server has them", true, nil},
		{"server has none", false, nil},
		{"server has none, own row is empty", false, &model.UserSettings{User: "ryan", ImageModel: "m"}},
	} {
		t.Run(c.name, func(t *testing.T) {
			env := newStaleEnv(t)
			stubs := newImageStubs(t)
			if _, err := env.st.CreateUser(t.Context(), model.User{ID: "other", Username: "other", Role: model.UserRoleAdmin}); err != nil {
				t.Fatal(err)
			}
			if c.own != nil {
				if err := env.st.UpsertUserSettings(t.Context(), *c.own); err != nil {
					t.Fatal(err)
				}
			}
			if err := env.st.UpsertUserSettings(t.Context(), model.UserSettings{User: "other", ImageBaseURL: stubs.one, ImageAPIKey: stubs.key("other", stubs.one), ImageModel: "others-model"}); err != nil {
				t.Fatal(err)
			}
			home, key := "", ""
			if c.withServer {
				home, key = stubs.home, stubs.key("server", stubs.home)
			}
			bot := env.useImages(t, home, key)

			for _, path := range []string{"/api/me", imageSettingsPath} {
				body := env.do(t, http.MethodGet, path, "").Body.String()
				on := strings.Contains(body, `"image_gen_enabled":true`) || strings.Contains(body, `"enabled":true`)
				if on != c.withServer || strings.Contains(body, "others-model") || strings.Contains(body, stubs.one) {
					t.Errorf("%s: %s", path, body)
				}
			}
			for _, rec := range env.makeImages(t, bot) {
				if told := rec.Code == http.StatusBadRequest && strings.Contains(rec.Body.String(), "Image Generation"); told == c.withServer {
					t.Errorf("image: %d %s", rec.Code, rec.Body)
				}
			}
			u, _ := url.Parse(stubs.home)
			want := u.Host + "/v1/images/edits " + key
			for got := range stubs.got {
				if !c.withServer || got != want {
					t.Errorf("sent %q", got)
				}
			}
			if c.withServer && stubs.got[want] == 0 {
				t.Errorf("not sent: %q", want)
			}
		})
	}
}

// fakeSSH puts a stand-in ssh first on PATH, and returns a function that tells how it was
// started since the last call. It fails, after what it does.
func fakeSSH(t *testing.T, does ...string) (started func() string) {
	t.Helper()
	dir := t.TempDir()
	log := filepath.Join(dir, "log")
	if err := os.WriteFile(filepath.Join(dir, "ssh"), []byte("#!/bin/sh\necho \"$*\" >> "+log+"\n"+strings.Join(does, "\n")+"\nexit 255\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
	return func() string {
		b, _ := os.ReadFile(log)
		_ = os.Remove(log)
		return string(b)
	}
}

func (e staleEnv) setRole(t *testing.T, role string) {
	t.Helper()
	if _, _, err := e.st.EditUser(t.Context(), "ryan", func(model.User, int) (model.UserChange, error) {
		return model.UserChange{Role: &role}, nil
	}); err != nil {
		t.Fatal(err)
	}
}

// TestImageSSHForAdminsOnly: only an admin saves and uses an ssh:// address. One that is left
// from then starts no ssh for an account that is no admin's any more, and its key goes nowhere.
func TestImageSSHForAdminsOnly(t *testing.T) {
	env := newStaleEnv(t)
	stubs := newImageStubs(t)
	started := fakeSSH(t)
	bot := env.useImages(t, stubs.home, stubs.key("server", stubs.home))
	post := func(body string) *httptest.ResponseRecorder {
		return env.do(t, http.MethodPost, imageSettingsPath+"/models", body)
	}
	const mine = `{"image_base_url":"ssh://mine","image_model":"","image_api_key":"secret-own-mine"}`
	stored := func() model.UserSettings {
		us, err := env.st.GetUserSettings(t.Context(), "ryan")
		if err != nil {
			t.Fatal(err)
		}
		if us == nil {
			return model.UserSettings{}
		}
		return *us
	}

	// A user is refused, and can have an http address.
	env.setRole(t, model.UserRoleUser)
	refused := func(when string, recs ...*httptest.ResponseRecorder) {
		t.Helper()
		for i, rec := range recs {
			if rec.Code != http.StatusForbidden || !strings.Contains(rec.Body.String(), imagegen.AdminsOnly) {
				t.Errorf("%s, request %d: %d %s", when, i, rec.Code, rec.Body)
			}
		}
		if s := started(); s != "" {
			t.Errorf("%s: ssh was started: %s", when, s)
		}
	}
	refused("user", env.put(imageSettingsPath, mine), env.put(imageSettingsPath, `{"image_base_url":" ssh://mine/ ","image_model":"m"}`),
		post(`{"image_base_url":"ssh://mine"}`), post(`{"image_base_url":"ssh://mine","image_api_key":"secret-own-mine"}`))
	if us := stored(); us.ImageBaseURL != "" || us.ImageAPIKey != "" {
		t.Errorf("stored although refused: %+v", us)
	}
	if rec := env.put(imageSettingsPath, `{"image_base_url":"`+stubs.one+`","image_model":"m","image_api_key":"`+stubs.key("own", stubs.one)+`"}`); rec.Code != http.StatusOK {
		t.Errorf("http address: %d %s", rec.Code, rec.Body)
	}
	env.makeImages(t, bot)
	if u, _ := url.Parse(stubs.one); stubs.got[u.Host+"/v1/images/edits "+stubs.key("own", stubs.one)] == 0 {
		t.Errorf("own http address not used: %v", stubs.got)
	}

	// An admin saves one, lists its models and has images made there.
	env.setRole(t, model.UserRoleAdmin)
	for i, do := range []func(){
		func() { env.put(imageSettingsPath, mine) }, // lists the models
		func() { post(`{}`) },
		func() { env.makeImages(t, bot) },
	} {
		do()
		if s := started(); !strings.Contains(s, " mine\n") {
			t.Errorf("admin, request %d: ssh started with %q", i, s)
		}
	}
	if us := stored(); us.ImageBaseURL != "ssh://mine" || us.ImageAPIKey != "secret-own-mine" {
		t.Fatalf("admin stored %+v", us)
	}

	// The same account, no longer an admin's.
	env.setRole(t, model.UserRoleUser)
	clear(stubs.got)
	refused("demoted", post(`{}`), post(`{"image_base_url":"ssh://mine"}`), env.put(imageSettingsPath, `{"image_base_url":"ssh://mine","image_model":"m"}`))
	env.makeImages(t, bot)
	refused("demoted, images")
	home, _ := url.Parse(stubs.home)
	want := home.Host + "/v1/images/edits " + stubs.key("server", stubs.home)
	if stubs.got[want] == 0 || len(stubs.got) != 1 || len(stubs.wrong) > 0 {
		t.Errorf("sent %v, wrong %v; want only %q", stubs.got, stubs.wrong, want)
	}
	if body := env.do(t, http.MethodGet, imageSettingsPath, "").Body.String(); !strings.Contains(body, imagegen.AdminsOnly) {
		t.Errorf("the settings do not say that the address is not used: %s", body)
	}
	// The page sends the saved address along when it clears the key.
	refused("demoted, another address with the key cleared", env.put(imageSettingsPath, `{"image_base_url":"ssh://other","image_model":"m","clear_api_key":true}`))
	if rec := env.put(imageSettingsPath, `{"image_base_url":" ssh://mine/ ","image_model":"m","clear_api_key":true}`); rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), imagegen.AdminsOnly) {
		t.Errorf("clearing with the old address: %d %s", rec.Code, rec.Body)
	}
	if us := stored(); us.ImageBaseURL != "ssh://mine" || us.ImageAPIKey != "" {
		t.Errorf("clearing with the old address stored %+v", us)
	}
	if err := env.st.UpsertUserSettings(t.Context(), model.UserSettings{User: "ryan", ImageBaseURL: "ssh://mine", ImageAPIKey: "secret-own-mine"}); err != nil {
		t.Fatal(err)
	}
	if rec := env.put(imageSettingsPath, `{"image_base_url":"","image_model":"m"}`); rec.Code != http.StatusBadRequest {
		t.Errorf("the key of the ssh address was kept for the server's: %d %s", rec.Code, rec.Body)
	}
	if rec := env.put(imageSettingsPath, `{"image_base_url":"","image_model":"m","clear_api_key":true}`); rec.Code != http.StatusOK || strings.Contains(rec.Body.String(), imagegen.AdminsOnly) {
		t.Errorf("clearing: %d %s", rec.Code, rec.Body)
	}
	refused("cleared")
}

// TestServersOwnImageSSHIsForEveryone: a server whose own image address is ssh:// uses it for
// users too, who can save what the page shows them, and get no address of their own by it.
func TestServersOwnImageSSHIsForEveryone(t *testing.T) {
	env := newStaleEnv(t)
	started := fakeSSH(t)
	bot := env.useImages(t, "ssh://tunneler@home:9/v1/", "")
	shown := func() string {
		t.Helper()
		var resp model.AccountImageSettingsResponse
		if err := json.Unmarshal(env.do(t, http.MethodGet, imageSettingsPath, "").Body.Bytes(), &resp); err != nil {
			t.Fatal(err)
		}
		if !resp.Enabled || resp.KeyNotice != "" {
			t.Errorf("settings: %+v", resp)
		}
		return resp.ImageBaseURL
	}
	if got := shown(); got != "ssh://tunneler@home:9/v1/" {
		t.Errorf("an admin is shown %q", got)
	}
	env.setRole(t, model.UserRoleUser)
	if got := shown(); got != "ssh://home" {
		t.Errorf("a user is shown %q", got)
	}
	// Someone may have saved the whole address, when the page still showed it.
	if err := env.st.UpsertUserSettings(t.Context(), model.UserSettings{User: "ryan", ImageBaseURL: "ssh://tunneler@home:9/v1"}); err != nil {
		t.Fatal(err)
	}
	if got := shown(); got != "ssh://home" {
		t.Errorf("a user who saved it is shown %q", got)
	}
	if rec := env.put(imageSettingsPath, `{"image_base_url":"ssh://home","image_model":"m","image_api_key":"secret-own-home"}`); rec.Code != http.StatusOK {
		t.Fatalf("%d %s", rec.Code, rec.Body)
	}
	us, err := env.st.GetUserSettings(t.Context(), "ryan")
	if err != nil || us.ImageBaseURL != "" || us.ImageAPIKey != "secret-own-home" {
		t.Errorf("stored %+v, %v", us, err)
	}
	started()
	if rec := env.do(t, http.MethodPost, imageSettingsPath+"/models", `{"image_base_url":"ssh://home"}`); rec.Code != http.StatusBadGateway {
		t.Errorf("list: %d %s", rec.Code, rec.Body)
	}
	if s := started(); !strings.Contains(s, ":9 -- tunneler@home\n") {
		t.Errorf("list: ssh started with %q", s)
	}
	env.makeImages(t, bot)
	if s := started(); !strings.Contains(s, ":9 -- tunneler@home\n") {
		t.Errorf("image: ssh started with %q", s)
	}
}

// TestImageAddressIsNoSSHOption: an address that ssh could read as an option, or that is
// incomplete, is not saved, not listed, and starts no ssh if it was stored before.
func TestImageAddressIsNoSSHOption(t *testing.T) {
	env := newStaleEnv(t)
	started := fakeSSH(t)
	bot := env.useImages(t, "", "")
	for _, u := range []string{"ssh://-oProxyCommand=x@host:9/v1", "ssh://-Ffile", "ssh://me@-Ffile", "ssh://ho st", "ssh://ho\tst", "ssh://", "ssh:///v1", "ssh://:9", "ssh://host:-L1", "ssh://host:0", "ssh://::1", "https://", "https:///v1", "ssh://host/" + strings.Repeat("x", 2048), "https://host/" + strings.Repeat("x", 2048)} {
		body, err := json.Marshal(map[string]string{"image_base_url": u, "image_model": ""})
		if err != nil {
			t.Fatal(err)
		}
		if rec := env.put(imageSettingsPath, string(body)); rec.Code != http.StatusBadRequest {
			t.Errorf("save %q: %d %s", u, rec.Code, rec.Body)
		}
		if rec := env.do(t, http.MethodPost, imageSettingsPath+"/models", string(body)); rec.Code != http.StatusBadRequest {
			t.Errorf("list %q: %d %s", u, rec.Code, rec.Body)
		}
		if us, err := env.st.GetUserSettings(t.Context(), "ryan"); err != nil || us != nil {
			t.Errorf("%q: stored %+v, %v", u, us, err)
		}
	}
	for _, c := range []struct {
		own bool // stored earlier, or the server's
		bad string
	}{{true, "ssh://-oProxyCommand=x@host:9/v1"}, {false, "ssh://-oProxyCommand=x@host:9/v1"}, {false, "ssh://"}, {false, "ssh://host:-L1"}} {
		own, bad := c.own, c.bad
		if own {
			if err := env.st.UpsertUserSettings(t.Context(), model.UserSettings{User: "ryan", ImageBaseURL: bad}); err != nil {
				t.Fatal(err)
			}
		} else {
			if err := env.st.UpsertUserSettings(t.Context(), model.UserSettings{User: "ryan"}); err != nil {
				t.Fatal(err)
			}
			cfg := env.cfg
			cfg.ImageBaseURL = bad
			env.srv = newImageServer(env, cfg)
		}
		for role, want := range map[string]string{model.UserRoleAdmin: bad, model.UserRoleUser: ""} {
			env.setRole(t, role)
			if body := env.do(t, http.MethodGet, imageSettingsPath, "").Body.String(); !own && !strings.Contains(body, `"image_base_url":"`+want+`"`) {
				t.Errorf("%s is shown %s", role, body)
			}
		}
		env.setRole(t, model.UserRoleAdmin)
		recs := append(env.makeImages(t, bot), env.do(t, http.MethodPost, imageSettingsPath+"/models", `{}`))
		for _, rec := range recs {
			if rec.Code < 400 || !strings.Contains(rec.Body.String(), "ssh:// address") {
				t.Errorf("%+v: %d %s", c, rec.Code, rec.Body)
			}
		}
	}
	if s := started(); s != "" {
		t.Errorf("ssh was started: %s", s)
	}
}

// TestTunnelErrorsShowUsersNoDetails: what fails behind an ssh:// address of the server's
// tells an admin why, and nobody else the user or the path of the address.
func TestTunnelErrorsShowUsersNoDetails(t *testing.T) {
	const address = "ssh://tunneler@home:9/secretpath/v1"
	const said = "echo 'tunneler@home: Permission denied' >&2"
	for name, does := range map[string][]string{
		"no connection": {said},
		"answer with the path": {"read method path version", `text="Cannot serve $path, %2Fsecretpath or secretpath to tunneler"`,
			`printf 'HTTP/1.1 400 Bad\r\nConnection: close\r\nContent-Length: %s\r\n\r\n%s' "${#text}" "$text"`, "exec cat >/dev/null"},
		"broken answer": {"read line", `printf 'HTTP/1.1 200 OK\r\nContent-Length: 999\r\n\r\n{'`, said},
	} {
		t.Run(name, func(t *testing.T) {
			env := newStaleEnv(t)
			fakeSSH(t, does...)
			bot := env.useImages(t, address, "")
			cfg := env.cfg
			cfg.ImageBaseURL, cfg.STTBaseURL, cfg.TTSBaseURL = address, address, address
			env.srv = server.New(server.Deps{Cfg: cfg, Store: env.st, Sandbox: env.sb, Hub: env.hub, Actor: env.fa, Secrets: env.sealer,
				ImageGen: imagegen.NewClient(address, "", "m", nil), Transcriber: transcribe.NewClient(address, "", "", "", "", nil), TTS: tts.NewClient(address, "", "v", nil),
				AuthMiddleware: auth.Middleware(cfg.AuthUserHeader, ""), UserFromContext: asRyan})
			for _, role := range []string{model.UserRoleAdmin, model.UserRoleUser} {
				env.setRole(t, role)
				recs := append(env.makeImages(t, bot), env.do(t, http.MethodPost, imageSettingsPath+"/models", `{}`))
				if name != "broken answer" { // speech of one byte is an answer to these
					recs = append(recs, env.do(t, http.MethodPost, "/api/transcribe", `{"audio_base64":"aGk="}`),
						env.do(t, http.MethodPost, "/api/tts/speak", `{"text":"hi","voice":"v"}`))
				}
				for i, rec := range recs {
					body := rec.Body.String()
					details := strings.Contains(body, "tunneler") || strings.Contains(body, "secretpath")
					if role == model.UserRoleAdmin && name == "broken answer" {
						details = true // what ssh says can come too late to be in the error
					}
					if rec.Code < 400 || details != (role == model.UserRoleAdmin) {
						t.Errorf("%s, request %d: %d %s", role, i, rec.Code, body)
					}
				}
			}
		})
	}
}
