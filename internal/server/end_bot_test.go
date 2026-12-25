package server_test

import (
	"context"
	"errors"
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
	step          func(string)
	failDeletePod *bool
}

type stepSandbox struct {
	*fakeSandbox
	step     func(string)
	onRemove func()
	busy     bool // the Pod is in use, so that nothing can be removed
}

func (s stepSandbox) RemovePodResources(context.Context, model.Pod, bool) error {
	s.step("remove resources")
	s.onRemove()
	if s.busy {
		return errors.New("still in use")
	}
	return nil
}

func (s stepSandbox) UndoPodRemoval(model.Pod) { s.step("undo removal") }

func (s stepSandbox) RecreatePodWorkspace(ctx context.Context, pod model.Pod) error {
	s.step("wipe workspace")
	return s.fakeSandbox.RecreatePodWorkspace(ctx, pod)
}

func (a stepActor) SubmitSecret(context.Context, string, string, model.SecretSubmitRequest) (model.Message, error) {
	a.step("secret")
	return model.Message{}, model.ErrBotArchived
}

func (a stepActor) SubmitInterviewReply(context.Context, string, string, model.InterviewReplyRequest) (model.Message, error) {
	a.step("answer")
	return model.Message{}, model.ErrBotArchived
}

func (s stepStore) DeletePod(ctx context.Context, podID string) error {
	s.step("delete pod")
	if s.failDeletePod != nil && *s.failDeletePod {
		return errors.New("disk full")
	}
	return s.SQLiteStore.DeletePod(ctx, podID)
}

func (s stepStore) ResetPodHistory(ctx context.Context, podID string) error {
	s.step("wipe history")
	return s.SQLiteStore.ResetPodHistory(ctx, podID)
}

func (s stepStore) DeleteBot(ctx context.Context, botID string) error {
	s.step("delete " + botID)
	return s.SQLiteStore.DeleteBot(ctx, botID)
}

func (s stepStore) EditBot(ctx context.Context, botID string, edit func(model.Bot) (model.BotChange, error)) (before, after model.Bot, err error) {
	before, after, err = s.SQLiteStore.EditBot(ctx, botID, edit)
	s.step(fmt.Sprintf("archived=%v %s", after.Archived, botID))
	return before, after, err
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
		Store:           stepStore{st, step, nil},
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
	do(http.MethodPut, path, `{"archived":false}`, http.StatusOK, "archived=false")
	do(http.MethodPut, path, `{"archived":true}`, http.StatusOK, "end", "archived=true", "release")
	do(http.MethodPut, path, `{"description":"d"}`, http.StatusOK, "archived=true")
	do(http.MethodDelete, path, "", http.StatusNoContent, "end", "delete", "release")
}

// TestPodDeleteAndResetHoldBots: every bot of a Pod is held from before its
// resources go until its row or its history is gone, or that failed.
func TestPodDeleteAndResetHoldBots(t *testing.T) {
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
	for _, id := range []string{"b1", "b2"} {
		if _, err := st.CreateBot(ctx, model.Bot{ID: id, PodID: pod.ID, Name: id, DisplayName: id}); err != nil {
			t.Fatal(err)
		}
	}
	var steps []string
	step := func(s string) { steps = append(steps, s) }
	failDelete := true
	onRemove := func() {}
	cfg := config.Config{AuthMode: "proxy", AuthUserHeader: "X-Forwarded-User", MaxBotHops: 12}
	srv := server.New(server.Deps{
		Cfg:             cfg,
		Store:           stepStore{st, step, &failDelete},
		Sandbox:         &stepSandbox{newFakeSandbox(), step, func() { onRemove() }, false},
		Actor:           stepActor{&fakeActor{st: st}, step},
		AuthMiddleware:  auth.Middleware(cfg.AuthUserHeader, ""),
		UserFromContext: auth.UserFromContext,
		UIHandler:       ui.Handler(),
	})
	do := func(method, path string, wantCode int, want ...string) {
		t.Helper()
		steps = nil
		req := httptest.NewRequest(method, path, nil)
		req.Header.Set("X-Forwarded-User", "ryan@rymcg.tech")
		rec := httptest.NewRecorder()
		srv.ServeHTTP(rec, req)
		if rec.Code != wantCode {
			t.Fatalf("%s %s = %d: %s", method, path, rec.Code, rec.Body.String())
		}
		if i := slices.IndexFunc(steps, func(s string) bool { return strings.HasPrefix(s, "release") }); i >= 0 {
			slices.Sort(steps[i:]) // the bots are released in any order
		}
		if !slices.Equal(steps, want) {
			t.Fatalf("%s %s: steps = %q, want %q", method, path, steps, want)
		}
	}
	path := "/api/pods/" + pod.ID
	do(http.MethodPost, path+"/workspace/reset", http.StatusOK, "end b1", "end b2", "wipe workspace", "wipe history", "release b1", "release b2")
	do(http.MethodDelete, path, http.StatusInternalServerError, "end b1", "end b2", "remove resources", "delete pod", "undo removal", "release b1", "release b2")
	failDelete = false
	onRemove = func() { // a bot created during the delete
		if _, err := st.CreateBot(ctx, model.Bot{ID: "b3", PodID: pod.ID, Name: "b3", DisplayName: "b3"}); err != nil {
			t.Error(err)
		}
	}
	do(http.MethodDelete, path, http.StatusNoContent, "end b1", "end b2", "remove resources", "end b3", "delete pod", "release b1", "release b2", "release b3")
}

// TestPodInUseIsNotDeleted: a Pod whose resources the sandbox could not remove stays, since
// nothing would remove them without it.
func TestPodInUseIsNotDeleted(t *testing.T) {
	st, err := store.Open(filepath.Join(t.TempDir(), "ratchet.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	pod, err := st.CreatePod(t.Context(), model.Pod{Slug: "p", DisplayName: "P"})
	if err != nil {
		t.Fatal(err)
	}
	var steps []string
	step := func(s string) { steps = append(steps, s) }
	cfg := config.Config{AuthMode: "proxy", AuthUserHeader: "X-Forwarded-User", MaxBotHops: 12}
	srv := server.New(server.Deps{
		Cfg:             cfg,
		Store:           st,
		Sandbox:         &stepSandbox{newFakeSandbox(), step, func() {}, true},
		AuthMiddleware:  auth.Middleware(cfg.AuthUserHeader, ""),
		UserFromContext: auth.UserFromContext,
		UIHandler:       ui.Handler(),
	})
	req := httptest.NewRequest(http.MethodDelete, "/api/pods/"+pod.ID, nil)
	req.Header.Set("X-Forwarded-User", "ryan@rymcg.tech")
	rec := httptest.NewRecorder()
	srv.ServeHTTP(rec, req)
	if rec.Code != http.StatusInternalServerError || !strings.Contains(rec.Body.String(), "still in use") {
		t.Errorf("%d: %s", rec.Code, rec.Body)
	}
	if want := []string{"remove resources", "undo removal"}; !slices.Equal(steps, want) {
		t.Errorf("steps = %q, want %q", steps, want)
	}
	if _, err := st.GetPod(t.Context(), pod.ID); err != nil {
		t.Errorf("the Pod is gone: %v", err)
	}
}

// undoStore's DeletePod does what a case of TestPodRemovalIsUndoneUnlessGone wants.
type undoStore struct {
	*store.SQLiteStore
	deletePod func(podID string) error
	getErr    error
}

func (s *undoStore) DeletePod(_ context.Context, podID string) error { return s.deletePod(podID) }

func (s *undoStore) GetPod(ctx context.Context, podID string) (model.Pod, error) {
	if s.getErr != nil {
		return model.Pod{}, s.getErr
	}
	return s.SQLiteStore.GetPod(ctx, podID)
}

// TestPodRemovalIsUndoneUnlessGone: whatever goes wrong in a delete, the sandbox
// takes the Pod again, once; only a Pod known to be gone stays refused.
func TestPodRemovalIsUndoneUnlessGone(t *testing.T) {
	ctx := context.Background()
	for _, tc := range []struct {
		name  string
		undos int
		del   func(st *undoStore, podID string) error
	}{
		{"deleted", 0, func(st *undoStore, id string) error { return st.SQLiteStore.DeletePod(ctx, id) }},
		{"deleted, with an error", 0, func(st *undoStore, id string) error {
			return errors.Join(st.SQLiteStore.DeletePod(ctx, id), errors.New("connection lost"))
		}},
		{"deleted by another request", 0, func(st *undoStore, id string) error {
			_ = st.SQLiteStore.DeletePod(ctx, id)
			return st.SQLiteStore.DeletePod(ctx, id)
		}},
		{"not deleted", 1, func(*undoStore, string) error { return errors.New("disk full") }},
		{"not deleted, nor can it be read", 1, func(st *undoStore, _ string) error {
			st.getErr = errors.New("disk I/O error")
			return errors.New("disk full")
		}},
		{"panic", 1, func(*undoStore, string) error { panic("in the store") }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			sq, err := store.Open(filepath.Join(t.TempDir(), "ratchet.db"))
			if err != nil {
				t.Fatal(err)
			}
			defer sq.Close()
			pod, err := sq.CreatePod(ctx, model.Pod{Slug: "p", DisplayName: "P"})
			if err != nil {
				t.Fatal(err)
			}
			st := &undoStore{SQLiteStore: sq}
			st.deletePod = func(id string) error { return tc.del(st, id) }
			var steps []string
			step := func(s string) { steps = append(steps, s) }
			cfg := config.Config{AuthMode: "proxy", AuthUserHeader: "X-Forwarded-User", MaxBotHops: 12}
			srv := server.New(server.Deps{
				Cfg:             cfg,
				Store:           st,
				Sandbox:         &stepSandbox{newFakeSandbox(), step, func() {}, false},
				AuthMiddleware:  auth.Middleware(cfg.AuthUserHeader, ""),
				UserFromContext: auth.UserFromContext,
				UIHandler:       ui.Handler(),
			})
			func() {
				defer func() { _ = recover() }() // as net/http does
				req := httptest.NewRequest(http.MethodDelete, "/api/pods/"+pod.ID, nil)
				req.Header.Set("X-Forwarded-User", "ryan@rymcg.tech")
				srv.ServeHTTP(httptest.NewRecorder(), req)
			}()
			want := []string{"remove resources"}
			for range tc.undos {
				want = append(want, "undo removal")
			}
			if !slices.Equal(steps, want) {
				t.Errorf("steps %q, want %q", steps, want)
			}
		})
	}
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
