package server_test

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/EnigmaCurry/ratchet/internal/auth"
	"github.com/EnigmaCurry/ratchet/internal/config"
	"github.com/EnigmaCurry/ratchet/internal/imagegen"
	"github.com/EnigmaCurry/ratchet/internal/model"
	"github.com/EnigmaCurry/ratchet/internal/server"
	"github.com/EnigmaCurry/ratchet/internal/store"
	"github.com/EnigmaCurry/ratchet/internal/ui"
)

// beforeBotWrites is a store that calls hook once, before the next write of a bot's
// settings: what a request has read by then is old.
type beforeBotWrites struct {
	*store.SQLiteStore
	hook func()
}

func (s *beforeBotWrites) EditBot(ctx context.Context, id string, edit func(model.Bot) (model.BotChange, error)) (before, after model.Bot, err error) {
	if hook := s.hook; hook != nil {
		s.hook = nil
		hook()
	}
	return s.SQLiteStore.EditBot(ctx, id, edit)
}

type botAPI struct {
	t    *testing.T
	st   *beforeBotWrites
	bot  model.Bot
	srv  *server.Server
	acts []string // of the actor
}

func newBotAPI(t *testing.T) *botAPI {
	t.Helper()
	ctx := context.Background()
	st, err := store.Open(filepath.Join(t.TempDir(), "r.db"))
	if err != nil {
		t.Fatal(err)
	}
	sealWithTestKey(t, st)
	t.Cleanup(func() { st.Close() })
	pod, err := st.CreatePod(ctx, model.Pod{Slug: "p", DisplayName: "P"})
	if err != nil {
		t.Fatal(err)
	}
	b := &botAPI{t: t, st: &beforeBotWrites{SQLiteStore: st}}
	if b.bot, err = st.CreateBot(ctx, model.Bot{PodID: pod.ID, Name: "b", DisplayName: "B", Description: "old", Model: "m", State: model.BotStateSleeping,
		AvatarConfig: `{"shader":"void mainImage(out vec4 c, in vec2 p){}","shaderId":"s1"}`}); err != nil {
		t.Fatal(err)
	}
	if err := st.UpsertUserSettings(ctx, model.UserSettings{User: "ryan", ImageBaseURL: "http://img:8080/v1", ImageAPIKey: "sk-test"}); err != nil {
		t.Fatal(err)
	}
	sandbox := newFakeSandbox()
	face, err := imagegen.RenderGoldeneyeUVTemplatePNG(64)
	if err != nil {
		t.Fatal(err)
	}
	sandbox.bytes = map[string][]byte{"/workspace/tex.png": face}
	cfg := config.Config{AuthMode: "proxy", AuthUserHeader: "X-Forwarded-User", MaxBotHops: 12}
	b.srv = server.New(server.Deps{
		Cfg: cfg, Store: b.st, Sandbox: sandbox,
		Actor:           stepActor{&fakeActor{st: st}, func(s string) { b.acts = append(b.acts, s) }},
		ImageGen:        &fakeImageGen{result: model.ImageGenResult{Data: serverTestPNG, MIME: "image/png"}},
		AuthMiddleware:  auth.Middleware(cfg.AuthUserHeader, ""),
		UserFromContext: auth.UserFromContext, UIHandler: ui.Handler(),
	})
	return b
}

func (b *botAPI) do(method, path, body string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(method, "/api/bots/"+b.bot.ID+path, strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-Forwarded-User", "ryan")
	rec := httptest.NewRecorder()
	b.srv.ServeHTTP(rec, req)
	return rec
}

func (b *botAPI) stored() model.Bot {
	b.t.Helper()
	bot, err := b.st.GetBot(context.Background(), b.bot.ID)
	if err != nil {
		b.t.Fatal(err)
	}
	return bot
}

// change stores a change as another request does.
func (b *botAPI) change(c model.BotChange) {
	b.t.Helper()
	if _, _, err := b.st.SQLiteStore.EditBot(context.Background(), b.bot.ID, func(model.Bot) (model.BotChange, error) { return c, nil }); err != nil {
		b.t.Error(err)
	}
}

// TestBotSettingsKeepWhatOthersStore: a request that changes one setting of a bot leaves
// what someone else has stored since the request read the bot, first of all whether the bot
// is archived.
func TestBotSettingsKeepWhatOthersStore(t *testing.T) {
	avatar := func(key, value string) func(model.Bot) bool {
		return func(bot model.Bot) bool {
			cfg := map[string]any{}
			_ = json.Unmarshal([]byte(bot.AvatarConfig), &cfg)
			return strings.Contains(fmt.Sprint(cfg[key]), value)
		}
	}
	for _, tc := range []struct {
		name, method, path, body string
		stored                   func(model.Bot) bool // what the request itself changes
	}{
		{"settings", http.MethodPut, "", `{"name":"b","display_name":"B","description":"new","model":"m","archived":%v}`, func(b model.Bot) bool { return b.Description == "new" }},
		{"voice", http.MethodPost, "/tts", `{"tts_voice":"nova"}`, func(b model.Bot) bool { return b.TTSVoice == "nova" }},
		{"shader report", http.MethodPost, "/avatar/shader-report", `{"shader_id":"s1","ok":true,"resolution":512}`, avatar(model.AvatarShaderStatusKey, "512")},
		{"texture", http.MethodPost, "/avatar/generate-texture", `{"prompt":"x"}`, avatar("texture", "goldeneye-texture")},
		{"torso", http.MethodPost, "/avatar/generate-torso-texture", `{"prompt":"x"}`, avatar("torsoTexture", "goldeneye-torso")},
		{"align", http.MethodPost, "/avatar/align-texture", `{"path":"/workspace/tex.png"}`, avatar("texture", "goldeneye-texture")},
	} {
		for _, archived := range []bool{true, false} {
			t.Run(fmt.Sprintf("%s, archived %v", tc.name, archived), func(t *testing.T) {
				b := newBotAPI(t)
				b.change(model.BotChange{Archived: new(!archived)})
				b.st.hook = func() {
					b.change(model.BotChange{Archived: new(archived), SystemPrompt: new("OTHER"), State: new(model.BotStateWaitingInput),
						AvatarConfig: new(`{"shader":"void mainImage(out vec4 c, in vec2 p){}","shaderId":"s1","shape":"OTHER"}`)})
				}
				body := tc.body
				if tc.name == "settings" {
					body = fmt.Sprintf(body, !archived) // the page sends it along as it was
				}
				if rec := b.do(tc.method, tc.path, body); rec.Code != http.StatusOK {
					t.Fatalf("%d: %s", rec.Code, rec.Body)
				}
				got := b.stored()
				if got.Archived != archived {
					t.Errorf("archived = %v, want %v as the other request stored it", got.Archived, archived)
				}
				if got.SystemPrompt != "OTHER" || got.State != model.BotStateWaitingInput {
					t.Errorf("prompt %q, state %q: not as the other request stored them", got.SystemPrompt, got.State)
				}
				if !tc.stored(got) {
					t.Errorf("the request's own change is not stored: %+v", got)
				}
				if shape := avatar("shape", "OTHER")(got); !shape && tc.name != "texture" { // which sets the shape
					t.Errorf("the other request's avatar is gone: %s", got.AvatarConfig)
				}
			})
		}
	}
}

// TestArchiveKeepsWhatOthersStore: archiving writes the name and the flag, and names the
// bot after what it is called at that moment.
func TestArchiveKeepsWhatOthersStore(t *testing.T) {
	b := newBotAPI(t)
	b.st.hook = func() { b.change(model.BotChange{Name: new("renamed"), Description: new("OTHER")}) }
	if rec := b.do(http.MethodPost, "/archive", `{"archived":true}`); rec.Code != http.StatusOK {
		t.Fatalf("%d: %s", rec.Code, rec.Body)
	}
	got := b.stored()
	if !got.Archived || got.Description != "OTHER" || !strings.HasPrefix(got.Name, "renamed-archived-") {
		t.Errorf("stored: archived %v, %q, %q", got.Archived, got.Name, got.Description)
	}
	// Two requests to archive: the second one finds it done.
	name := got.Name
	b.change(model.BotChange{Archived: new(false), Name: new("b")})
	b.st.hook = func() { b.change(model.BotChange{Archived: new(true), Name: &name}) }
	if rec := b.do(http.MethodPost, "/archive", `{"archived":true}`); rec.Code != http.StatusOK || b.stored().Name != name {
		t.Errorf("%d, name %q, want %q", rec.Code, b.stored().Name, name)
	}
	b.st.hook = func() { b.change(model.BotChange{Description: new("LATER")}) }
	if rec := b.do(http.MethodPost, "/archive", `{"archived":false}`); rec.Code != http.StatusOK {
		t.Fatalf("%d: %s", rec.Code, rec.Body)
	}
	if got := b.stored(); got.Archived || got.Name != "renamed" || got.Description != "LATER" {
		t.Errorf("unarchived: %v, %q, %q", got.Archived, got.Name, got.Description)
	}
	if want := []string{"end " + b.bot.ID, "release " + b.bot.ID}; !slices.Equal(b.acts, append(want, want...)) {
		t.Errorf("the actor was told %q", b.acts)
	}
}
