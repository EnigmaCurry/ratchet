package server_test

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"slices"
	"strings"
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

func (a stepActor) EndBot(botID string) func() {
	a.step("end " + botID)
	return func() { a.step("release " + botID) }
}

type stepStore struct {
	*store.SQLiteStore
	step func(string)
}

func (a stepActor) SubmitSecret(context.Context, string, string, model.SecretSubmitRequest) (model.Message, error) {
	a.step("secret")
	return model.Message{}, model.ErrBotArchived
}

func (a stepActor) SubmitInterviewReply(context.Context, string, string, model.InterviewReplyRequest) (model.Message, error) {
	a.step("answer")
	return model.Message{}, model.ErrBotArchived
}

func (s stepStore) DeleteBot(ctx context.Context, botID string) error {
	s.step("delete " + botID)
	return s.SQLiteStore.DeleteBot(ctx, botID)
}

func (s stepStore) UpdateBot(ctx context.Context, bot model.Bot) (model.Bot, error) {
	s.step(fmt.Sprintf("archived=%v %s", bot.Archived, bot.ID))
	return s.SQLiteStore.UpdateBot(ctx, bot)
}

// TestArchiveAndDeleteHoldBot: the bot is ended before it is stored as archived
// or deleted, and held until that is done. Unarchiving ends nothing.
func TestArchiveAndDeleteHoldBot(t *testing.T) {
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

	var steps []string
	step := func(s string) { steps = append(steps, s) }
	cfg := config.Config{AuthMode: "proxy", AuthUserHeader: "X-Forwarded-User", MaxBotHops: 12}
	srv := server.New(server.Deps{
		Cfg:             cfg,
		Store:           stepStore{st, step},
		Sandbox:         newFakeSandbox(),
		Actor:           stepActor{&fakeActor{st: st}, step},
		AuthMiddleware:  auth.Middleware(cfg.AuthUserHeader, ""),
		UserFromContext: auth.UserFromContext,
		UIHandler:       ui.Handler(),
	})
	do := func(method, path, body string, wantCode int, want ...string) {
		t.Helper()
		steps = nil
		req := httptest.NewRequest(method, path, strings.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("X-Forwarded-User", "ryan@rymcg.tech")
		rec := httptest.NewRecorder()
		srv.ServeHTTP(rec, req)
		if rec.Code != wantCode {
			t.Fatalf("%s %s = %d: %s", method, path, rec.Code, rec.Body.String())
		}
		for i := range want {
			want[i] += " " + bot.ID
		}
		if !slices.Equal(steps, want) {
			t.Fatalf("%s %s %s: steps = %q, want %q", method, path, body, steps, want)
		}
	}
	path := "/api/bots/" + bot.ID
	do(http.MethodPost, path+"/archive", `{"archived":true}`, http.StatusOK, "end", "archived=true", "release")
	do(http.MethodPost, path+"/archive", `{"archived":false}`, http.StatusOK, "archived=false")
	do(http.MethodPost, path+"/archive", `{"archived":true}`, http.StatusOK, "end", "archived=true", "release")
	do(http.MethodDelete, path, "", http.StatusNoContent, "end", "delete", "release")
}

// TestArchivedBotRefusesSecretAndAnswer: 409 with a message that says what to
// do, without reaching the engine; also when the bot is archived only after the
// handler looked.
func TestArchivedBotRefusesSecretAndAnswer(t *testing.T) {
	ctx := context.Background()
	st, err := store.Open(filepath.Join(t.TempDir(), "ratchet.db"))
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	defer st.Close()
	pod, err := st.CreatePod(ctx, model.Pod{Slug: "p", DisplayName: "P"})
	if err != nil {
		t.Fatal(err)
	}
	bot, err := st.CreateBot(ctx, model.Bot{PodID: pod.ID, Name: "b", DisplayName: "B"})
	if err != nil {
		t.Fatal(err)
	}
	var steps []string
	step := func(s string) { steps = append(steps, s) }
	cfg := config.Config{AuthMode: "proxy", AuthUserHeader: "X-Forwarded-User", MaxBotHops: 12}
	srv := server.New(server.Deps{
		Cfg:             cfg,
		Store:           st,
		Sandbox:         newFakeSandbox(),
		Actor:           stepActor{&fakeActor{st: st}, step},
		AuthMiddleware:  auth.Middleware(cfg.AuthUserHeader, ""),
		UserFromContext: auth.UserFromContext,
		UIHandler:       ui.Handler(),
	})
	for _, archived := range []bool{false, true} {
		bot.Archived = archived
		if _, err := st.UpdateBot(ctx, bot); err != nil {
			t.Fatal(err)
		}
		for path, body := range map[string]string{
			"/secret":          `{"secret_id":"s","value":"v"}`,
			"/interview-reply": `{"interview_id":"i"}`,
		} {
			steps = nil
			req := httptest.NewRequest(http.MethodPost, "/api/bots/"+bot.ID+path, strings.NewReader(body))
			req.Header.Set("Content-Type", "application/json")
			req.Header.Set("X-Forwarded-User", "ryan@rymcg.tech")
			rec := httptest.NewRecorder()
			srv.ServeHTTP(rec, req)
			if rec.Code != http.StatusConflict || !strings.Contains(rec.Body.String(), "bot is archived") {
				t.Errorf("archived=%v %s = %d: %s", archived, path, rec.Code, rec.Body.String())
			}
			if archived == (len(steps) != 0) {
				t.Errorf("archived=%v %s: engine calls %q", archived, path, steps)
			}
		}
	}
}
