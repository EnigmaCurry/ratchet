package server_test

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"testing"

	"github.com/EnigmaCurry/ratchet/internal/auth"
	"github.com/EnigmaCurry/ratchet/internal/imagegen"
	"github.com/EnigmaCurry/ratchet/internal/model"
	"github.com/EnigmaCurry/ratchet/internal/server"
)

// imageStubs are image servers that record the keys that they get. Each key holds the host
// of the server that it is for.
type imageStubs struct {
	home, one, two string // URLs; home is the one of the server's settings
	mu             sync.Mutex
	got            map[string]int // "path key" by how often
	wrong          []string
}

func newImageStubs(t *testing.T) *imageStubs {
	s := &imageStubs{got: map[string]int{}}
	stub := func() string {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			key := strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")
			s.mu.Lock()
			defer s.mu.Unlock()
			s.got[r.Host+r.URL.Path+" "+key]++
			if key != "" && !strings.HasSuffix(key, r.Host) {
				s.wrong = append(s.wrong, r.Host+r.URL.Path+" got "+key)
			}
			if key == "" {
				http.Error(w, "who are you", http.StatusUnauthorized)
				return
			}
			if strings.HasSuffix(r.URL.Path, "/models") {
				fmt.Fprint(w, `{"data":[{"id":"dall-e-3"}]}`)
				return
			}
			fmt.Fprint(w, `{"data":[{"b64_json":"iVBORw0KGgo="}]}`)
		}))
		t.Cleanup(srv.Close)
		return srv.URL + "/v1"
	}
	s.home, s.one, s.two = stub(), stub(), stub()
	return s
}

// key returns a key for the server at rawURL.
func (s *imageStubs) key(kind, rawURL string) string {
	u, _ := url.Parse(rawURL)
	return "secret-" + kind + "-" + u.Host
}

// TestImageKeysReachTheirOwnServerOnly: whatever two requests save, one between the other's
// read and its write, no image server gets a key that is not for it: neither while they are
// saved, nor when models are listed or images made afterwards.
func TestImageKeysReachTheirOwnServerOnly(t *testing.T) {
	env := newStaleEnv(t)
	stubs := newImageStubs(t)
	cfg := env.cfg
	cfg.ImageBaseURL, cfg.ImageAPIKey, cfg.ImageModel = stubs.home, stubs.key("server", stubs.home), "gpt-image-1"
	env.srv = server.New(server.Deps{Cfg: cfg, Store: env.st, Sandbox: env.sb, Hub: env.hub, Actor: env.fa, Secrets: env.sealer,
		ImageGen:       imagegen.NewClient(cfg.ImageBaseURL, cfg.ImageAPIKey, cfg.ImageModel, nil),
		AuthMiddleware: auth.Middleware(cfg.AuthUserHeader, ""), UserFromContext: asRyan})
	pod := env.makePod(t, "pod")
	bot, err := env.st.CreateBot(t.Context(), model.Bot{PodID: pod.ID, Name: "bot"})
	if err != nil {
		t.Fatal(err)
	}
	const path = "/api/account/image-settings"
	post := func(path, body string) *httptest.ResponseRecorder {
		rec := env.do(t, http.MethodPost, path, body)
		if strings.Contains(rec.Body.String(), "secret-") {
			t.Errorf("%s %s: the answer shows a key: %s", path, body, rec.Body)
		}
		return rec
	}

	var saves []string
	for _, u := range []string{"", stubs.one, stubs.two, stubs.one + "/2"} {
		own := u
		if u == "" {
			own = stubs.home
		}
		// An empty model has the server list them.
		saves = append(saves,
			fmt.Sprintf(`{"image_base_url":%q,"image_model":""}`, u),
			fmt.Sprintf(`{"image_base_url":%q,"image_model":"m"}`, u),
			fmt.Sprintf(`{"image_base_url":%q,"image_model":"m","image_api_key":%q}`, u, stubs.key("own", own)),
			fmt.Sprintf(`{"image_base_url":%q,"image_model":"","image_api_key":%q}`, u, stubs.key("new", own)),
			fmt.Sprintf(`{"image_base_url":%q,"image_model":"m","clear_api_key":true}`, u))
	}
	starts := []model.UserSettings{
		{},
		{ImageBaseURL: stubs.one, ImageAPIKey: stubs.key("first", stubs.one), ImageModel: "m"},
		{ImageAPIKey: stubs.key("first", stubs.home), ImageModel: "m"},
		{ImageBaseURL: stubs.two, ImageModel: "m"},
	}
	codes := map[int]int{}
	used := map[string]bool{}
	for _, start := range starts {
		start.User = "ryan"
		for _, other := range saves {
			for _, body := range saves {
				if err := env.st.UpsertUserSettings(t.Context(), start); err != nil {
					t.Fatal(err)
				}
				ran := false
				codes[env.race(t, path, body, func() { ran = true; env.put(path, other) })]++
				if !ran { // refused for what it found
					env.put(path, other)
				}
				us, err := env.st.GetUserSettings(t.Context(), "ryan")
				if err != nil {
					t.Fatal(err)
				}
				// Lists and images depend on what is stored alone: once for each result.
				if stored := us.ImageBaseURL + " " + us.ImageAPIKey + " " + us.ImageModel; !used[stored] {
					used[stored] = true
					for _, draft := range []string{`{}`, `{"image_base_url":""}`, fmt.Sprintf(`{"image_base_url":%q}`, stubs.one), fmt.Sprintf(`{"image_base_url":%q}`, stubs.two)} {
						post(path+"/models", draft)
					}
					post("/api/bots/"+bot.ID+"/avatar/generate-texture", `{"prompt":"p"}`)
					post("/api/bots/"+bot.ID+"/avatar/generate-torso-texture", `{"prompt":"p"}`)
				}
				if len(stubs.wrong) > 0 {
					t.Fatalf("from %+v, %s while %s is saved: %q", start, body, other, stubs.wrong)
				}
			}
		}
	}
	if codes[200] == 0 || codes[400] == 0 || codes[409] == 0 || len(codes) != 3 {
		t.Errorf("answers: %v", codes)
	}
	// Keys did arrive where they belong, for listing and for images.
	u := func(s string) string { return strings.TrimPrefix(s, "http://") }
	for _, want := range []string{
		u(stubs.home) + "/models " + stubs.key("server", stubs.home), u(stubs.home) + "/images/edits " + stubs.key("server", stubs.home),
		u(stubs.one) + "/models " + stubs.key("own", stubs.one), u(stubs.one) + "/images/edits " + stubs.key("own", stubs.one),
		u(stubs.one) + "/models ", u(stubs.two) + "/images/edits ",
	} {
		if stubs.got[want] == 0 {
			t.Errorf("nothing sent as %q", want)
		}
	}
}

// TestOldPageKeepsImageKeyAway: a page that was loaded before another save changed the URL
// and the key sends the old URL along, and no key.
func TestOldPageKeepsImageKeyAway(t *testing.T) {
	env := newStaleEnv(t)
	stubs := newImageStubs(t)
	const path = "/api/account/image-settings"
	for _, c := range []struct {
		body string
		code int
	}{
		{fmt.Sprintf(`{"image_base_url":%q,"image_model":"m","image_api_key":%q}`, stubs.one, stubs.key("own", stubs.one)), 200},
		{fmt.Sprintf(`{"image_base_url":%q,"image_model":"m","image_api_key":%q}`, stubs.two, stubs.key("own", stubs.two)), 200},
		{fmt.Sprintf(`{"image_base_url":%q,"image_model":""}`, stubs.one), 400},
	} {
		if rec := env.put(path, c.body); rec.Code != c.code {
			t.Fatalf("%s: %d %s", c.body, rec.Code, rec.Body)
		}
	}
	us, err := env.st.GetUserSettings(t.Context(), "ryan")
	if err != nil || us.ImageBaseURL != stubs.two || us.ImageAPIKey != stubs.key("own", stubs.two) {
		t.Errorf("stored %+v, %v", us, err)
	}
	if len(stubs.got) != 0 {
		t.Errorf("sent %v", stubs.got)
	}
}

// TestImageSettingsSayThatAKeyIsNeeded: for an own URL without a key, the settings and the
// list of models say that none is sent.
func TestImageSettingsSayThatAKeyIsNeeded(t *testing.T) {
	env := newStaleEnv(t)
	stubs := newImageStubs(t)
	const path = "/api/account/image-settings"
	rec := env.put(path, fmt.Sprintf(`{"image_base_url":%q}`, stubs.one))
	if rec.Code != 200 || !strings.Contains(rec.Body.String(), imagegen.NoKey) {
		t.Errorf("save: %d %s", rec.Code, rec.Body)
	}
	if rec := env.do(t, http.MethodPost, path+"/models", `{}`); rec.Code != http.StatusBadGateway || !strings.Contains(rec.Body.String(), imagegen.NoKey) {
		t.Errorf("list: %d %s", rec.Code, rec.Body)
	}
	if rec := env.put(path, fmt.Sprintf(`{"image_base_url":%q,"image_api_key":"own"}`, stubs.one)); strings.Contains(rec.Body.String(), "key_notice") {
		t.Errorf("with a key: %s", rec.Body)
	}
}

// TestImageKeyOfTheServersURL: a key saved without a URL is for the server's own.
func TestImageKeyOfTheServersURL(t *testing.T) {
	env := newStaleEnv(t)
	cfg := env.cfg
	cfg.ImageBaseURL = "http://127.0.0.1:1/v1"
	env.srv = server.New(server.Deps{Cfg: cfg, Store: env.st, Sandbox: env.sb, Hub: env.hub, Actor: env.fa,
		AuthMiddleware: auth.Middleware(cfg.AuthUserHeader, ""), UserFromContext: asRyan})
	for _, c := range []struct {
		url  string
		code int
	}{{"https://api.openai.com/v1", 400}, {cfg.ImageBaseURL, 200}} {
		if err := env.st.UpsertUserSettings(t.Context(), model.UserSettings{User: "ryan", ImageAPIKey: "own"}); err != nil {
			t.Fatal(err)
		}
		if rec := env.put("/api/account/image-settings", fmt.Sprintf(`{"image_base_url":%q,"image_model":"m"}`, c.url)); rec.Code != c.code {
			t.Errorf("%s: %d %s", c.url, rec.Code, rec.Body)
		}
	}
}
