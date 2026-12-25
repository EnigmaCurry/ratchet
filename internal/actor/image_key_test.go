package actor

import (
	"net/http"
	"net/http/httptest"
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
