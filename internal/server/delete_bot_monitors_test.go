package server_test

import (
	"context"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"slices"
	"testing"

	"github.com/EnigmaCurry/ratchet/internal/auth"
	"github.com/EnigmaCurry/ratchet/internal/config"
	"github.com/EnigmaCurry/ratchet/internal/model"
	"github.com/EnigmaCurry/ratchet/internal/server"
	"github.com/EnigmaCurry/ratchet/internal/store"
	"github.com/EnigmaCurry/ratchet/internal/ui"
)

type stepActor struct {
	*fakeActor
	step func(string)
}

func (a stepActor) StopBot(botID string) bool {
	a.step("stop " + botID)
	return a.fakeActor.StopBot(botID)
}

type stepSandbox struct {
	*fakeSandbox
	step func(string)
}

func (s stepSandbox) AbortPodMonitors(_ model.Pod, botID string) { s.step("abort " + botID) }

type stepStore struct {
	*store.SQLiteStore
	step func(string)
}

func (s stepStore) DeleteBot(ctx context.Context, botID string) error {
	s.step("delete " + botID)
	return s.SQLiteStore.DeleteBot(ctx, botID)
}

// TestDeleteBotAbortsMonitorsAroundStop: a deleted bot's monitors are silenced
// before its turn is stopped, or a notice between the two would wake it again,
// and once more afterwards, for a monitor that turn had just started.
func TestDeleteBotAbortsMonitorsAroundStop(t *testing.T) {
	ctx := context.Background()
	st, err := store.Open(filepath.Join(t.TempDir(), "ratchet.db"))
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	defer st.Close()
	pod, err := st.CreatePod(ctx, model.Pod{Slug: "mon-pod", DisplayName: "Mon"})
	if err != nil {
		t.Fatalf("CreatePod: %v", err)
	}
	bot, err := st.CreateBot(ctx, model.Bot{PodID: pod.ID, Name: "b1", DisplayName: "B1"})
	if err != nil {
		t.Fatalf("CreateBot: %v", err)
	}
	task, err := st.CreateTask(ctx, model.Bot{ParentBotID: bot.ID, TaskDescription: "x"})
	if err != nil {
		t.Fatalf("CreateTask: %v", err)
	}
	if _, err := st.CloseTask(ctx, task.ID, "done"); err != nil {
		t.Fatalf("CloseTask: %v", err)
	}

	var steps []string
	step := func(s string) { steps = append(steps, s) }
	cfg := config.Config{AuthMode: "proxy", AuthUserHeader: "X-Forwarded-User", MaxBotHops: 12}
	srv := server.New(server.Deps{
		Cfg:             cfg,
		Store:           stepStore{st, step},
		Sandbox:         stepSandbox{newFakeSandbox(), step},
		Actor:           stepActor{&fakeActor{st: st}, step},
		AuthMiddleware:  auth.Middleware(cfg.AuthUserHeader, ""),
		UserFromContext: auth.UserFromContext,
		UIHandler:       ui.Handler(),
	})
	req := httptest.NewRequest(http.MethodDelete, "/api/bots/"+task.ID, nil)
	req.Header.Set("X-Forwarded-User", "ryan@rymcg.tech")
	rec := httptest.NewRecorder()
	srv.ServeHTTP(rec, req)
	if rec.Code != http.StatusNoContent {
		t.Fatalf("DELETE = %d: %s", rec.Code, rec.Body.String())
	}
	want := []string{"abort " + task.ID, "stop " + task.ID, "abort " + task.ID, "delete " + task.ID}
	if !slices.Equal(steps, want) {
		t.Fatalf("steps = %q, want %q", steps, want)
	}
}
