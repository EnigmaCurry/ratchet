package server_test

import (
	"context"
	"log"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"

	"github.com/EnigmaCurry/ratchet/internal/actor"
	"github.com/EnigmaCurry/ratchet/internal/auth"
	"github.com/EnigmaCurry/ratchet/internal/config"
	"github.com/EnigmaCurry/ratchet/internal/model"
	"github.com/EnigmaCurry/ratchet/internal/server"
	"github.com/EnigmaCurry/ratchet/internal/store"
	"github.com/EnigmaCurry/ratchet/internal/syncbuf"
)

// meanwhileStore runs a hook, once, right after a task was stored or right before a
// message is appended.
type meanwhileStore struct {
	*store.SQLiteStore
	taskStored, appending func()
}

func once(hook *func()) {
	if h := *hook; h != nil {
		*hook = nil
		h()
	}
}

func (s *meanwhileStore) CreateTask(ctx context.Context, task model.Bot) (model.Bot, error) {
	out, err := s.SQLiteStore.CreateTask(ctx, task)
	once(&s.taskStored)
	return out, err
}

func (s *meanwhileStore) AppendMessage(ctx context.Context, msg model.Message) (model.Message, error) {
	once(&s.appending)
	return s.SQLiteStore.AppendMessage(ctx, msg)
}

// TestWorkForWhatIsDeletedMeanwhile: a task or a message whose bot, task or Pod
// goes away while it is being stored is a conflict or not found, not a server error.
func TestWorkForWhatIsDeletedMeanwhile(t *testing.T) {
	for _, tc := range []struct {
		name, method, path, body string
		want                     int
	}{
		{"a reset, a task", http.MethodPost, "/api/pods/p1/workspace/reset", "tasks", http.StatusConflict},
		{"a delete, a task", http.MethodDelete, "/api/pods/p1", "tasks", http.StatusNotFound},
		{"a delete, a message", http.MethodDelete, "/api/pods/p1", "messages", http.StatusNotFound},
		{"a delete of the bot, a message", http.MethodDelete, "/api/bots/b1", "messages", http.StatusConflict},
	} {
		t.Run(tc.name, func(t *testing.T) {
			b := newBootAPI(t)
			st := &meanwhileStore{SQLiteStore: b.st}
			ctx, cancel := context.WithCancel(context.Background())
			eng := actor.NewEngine(actor.Deps{Cfg: config.Config{MaxBotHops: 12}, Store: st, Sandbox: b.sb, Hub: b.hub})
			if err := eng.Start(ctx); err != nil {
				t.Fatal(err)
			}
			defer func() { cancel(); eng.Wait() }()
			cfg := config.Config{AuthMode: "proxy", AuthUserHeader: "X-Forwarded-User", DataDir: t.TempDir(), SandboxImage: "ratchet-sandbox:latest"}
			b.srv = server.New(server.Deps{Cfg: cfg, Store: st, Sandbox: b.sb, Vault: b.vt, Hub: b.hub, Actor: eng,
				AuthMiddleware: auth.Middleware(cfg.AuthUserHeader, ""), UserFromContext: auth.UserFromContext})
			bot, err := b.st.CreateBot(ctx, model.Bot{ID: "b1", PodID: "p1", Name: "b", DisplayName: "B"})
			if err != nil {
				t.Fatal(err)
			}
			hook := func() {
				if strings.HasPrefix(tc.path, "/api/bots/") {
					b.do("owner", http.MethodPost, tc.path+"/archive", `{"archived":true}`, http.StatusOK)
				}
				req := httptest.NewRequest(tc.method, tc.path, nil)
				req.Header.Set("X-Forwarded-User", "u-owner")
				rec := httptest.NewRecorder()
				b.srv.ServeHTTP(rec, req)
				if rec.Code >= 300 {
					t.Errorf("%s = %d: %s", tc.path, rec.Code, rec.Body.String())
				}
			}
			body := `{"content":"hi"}`
			if tc.body == "tasks" {
				st.taskStored, body = hook, `{"title":"t","prompt":"p"}`
			} else {
				st.appending = hook
			}
			raw := string(b.do("owner", http.MethodPost, "/api/bots/"+bot.ID+"/"+tc.body, body, tc.want))
			if strings.Contains(raw, "FOREIGN") {
				t.Errorf("answer %s", raw)
			}
		})
	}
}

// secretActor stores the secret's message with the store, like the engine, but for a
// bot that is gone by then.
type secretActor struct {
	*fakeActor
	st *store.SQLiteStore
}

func (a secretActor) SubmitSecret(ctx context.Context, _, _ string, _ model.SecretSubmitRequest) (model.Message, error) {
	return a.st.AppendMessage(ctx, model.Message{BotID: "gone", PodID: "p1", Role: "user"})
}

// TestSecretForABotDeletedMeanwhile is the same for a secret, whose handler answers
// errors itself; the refusal is logged, too.
func TestSecretForABotDeletedMeanwhile(t *testing.T) {
	b := newBootAPI(t)
	if _, err := b.st.CreateBot(context.Background(), model.Bot{ID: "b1", PodID: "p1", Name: "b", DisplayName: "B"}); err != nil {
		t.Fatal(err)
	}
	cfg := config.Config{AuthMode: "proxy", AuthUserHeader: "X-Forwarded-User", DataDir: t.TempDir(), SandboxImage: "ratchet-sandbox:latest"}
	b.srv = server.New(server.Deps{Cfg: cfg, Store: b.st, Sandbox: b.sb, Vault: b.vt, Hub: b.hub, Actor: secretActor{&fakeActor{st: b.st}, b.st},
		AuthMiddleware: auth.Middleware(cfg.AuthUserHeader, ""), UserFromContext: auth.UserFromContext})
	var logged syncbuf.Buffer
	log.SetOutput(&logged)
	defer log.SetOutput(os.Stderr)
	raw := string(b.do("owner", http.MethodPost, "/api/bots/b1/secret", `{"secret_id":"s","value":"v"}`, http.StatusConflict))
	if strings.Contains(raw, "FOREIGN") || !strings.Contains(raw, "in the meantime") {
		t.Errorf("answer %s", raw)
	}
	if !strings.Contains(logged.String(), "FOREIGN KEY") {
		t.Errorf("log %q", logged.String())
	}
}
