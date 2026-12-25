package server_test

import (
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"

	"github.com/EnigmaCurry/ratchet/internal/auth"
	"github.com/EnigmaCurry/ratchet/internal/config"
	"github.com/EnigmaCurry/ratchet/internal/imagegen"
	"github.com/EnigmaCurry/ratchet/internal/model"
	"github.com/EnigmaCurry/ratchet/internal/server"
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
