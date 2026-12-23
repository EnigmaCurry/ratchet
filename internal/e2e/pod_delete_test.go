package e2e_test

import (
	"context"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/EnigmaCurry/ratchet/internal/actor"
	"github.com/EnigmaCurry/ratchet/internal/auth"
	"github.com/EnigmaCurry/ratchet/internal/compaction"
	"github.com/EnigmaCurry/ratchet/internal/config"
	"github.com/EnigmaCurry/ratchet/internal/model"
	"github.com/EnigmaCurry/ratchet/internal/server"
	"github.com/EnigmaCurry/ratchet/internal/skills"
	"github.com/EnigmaCurry/ratchet/internal/store"
	"github.com/EnigmaCurry/ratchet/internal/web"
)

// lateLLM answers every call with one more write_file. Its first answer waits
// for release, also when the call is cancelled: an answer that was under way.
type lateLLM struct {
	mu      sync.Mutex
	calls   int
	started chan struct{}
	release chan struct{}
}

func (l *lateLLM) CompleteStream(context.Context, model.ChatRequest, func(model.StreamDelta)) (model.ChatResponse, error) {
	l.mu.Lock()
	l.calls++
	n := l.calls
	l.mu.Unlock()
	if n == 1 {
		close(l.started)
		<-l.release
	}
	if n > 5 {
		return model.ChatResponse{Content: "done"}, nil
	}
	return model.ChatResponse{ToolCalls: []model.ToolCall{{ID: "c", Type: "function",
		Function: model.ToolCallFunction{Name: "write_file", Arguments: `{"path":"/workspace/f","content":"x"}`}}}}, nil
}

type turnSandbox struct {
	*memSandbox
	ended chan struct{}
}

func (s turnSandbox) EndTurn(string) { s.ended <- struct{}{} }

// TestPodDeleteEndsTaskTurns deletes a Pod while one of its tasks waits for the
// model. When the answer comes, the task does nothing with it.
func TestPodDeleteEndsTaskTurns(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	tmp := t.TempDir()
	cfg := config.Config{DataDir: tmp, BlobsDir: filepath.Join(tmp, "blobs"), AuthMode: "proxy", AuthUserHeader: "X-Forwarded-User", MaxBotHops: 12}
	st, err := store.Open(filepath.Join(tmp, "ratchet.db"))
	if err != nil {
		t.Fatal(err)
	}
	sb := turnSandbox{newMemSandbox(), make(chan struct{}, 8)}
	lm := &lateLLM{started: make(chan struct{}), release: make(chan struct{})}
	sm := skills.NewManager(tmp, st, sb)
	hub := actor.NewEventHub()
	eng := actor.NewEngine(actor.Deps{
		Cfg: cfg, Store: st, Sandbox: sb, LLM: lm, Hub: hub, Skills: sm,
		Searcher:  web.NewSearcher("", "", nil),
		Fetcher:   web.NewFetcher(false),
		Blobs:     compaction.NewBlobStore(cfg.BlobsDir, 12*1024),
		Compactor: compaction.NewCompactor(st, lm, 75, 35, 32768),
	})
	if err := eng.Start(ctx); err != nil {
		t.Fatal(err)
	}
	defer func() {
		cancel()
		eng.Wait()
		_ = st.Close()
	}()
	srv := server.New(server.Deps{
		Cfg: cfg, Store: st, Sandbox: sb, Skills: sm, Hub: hub, Actor: eng,
		AuthMiddleware:  auth.Middleware(cfg.AuthUserHeader, ""),
		UserFromContext: auth.UserFromContext,
	})
	pod, err := st.CreatePod(ctx, model.Pod{Slug: "p", DisplayName: "P"})
	if err != nil {
		t.Fatal(err)
	}
	bot, err := st.CreateBot(ctx, model.Bot{PodID: pod.ID, Name: "b", DisplayName: "B"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := eng.CreateTask(ctx, bot.ID, "t", "d", "do it", 0); err != nil {
		t.Fatal(err)
	}
	<-lm.started

	req := httptest.NewRequest(http.MethodDelete, "/api/pods/"+pod.ID, nil)
	req.Header.Set("X-Forwarded-User", "ryan@rymcg.tech")
	rec := httptest.NewRecorder()
	srv.ServeHTTP(rec, req)
	if rec.Code != http.StatusNoContent {
		t.Fatalf("delete = %d: %s", rec.Code, rec.Body.String())
	}
	close(lm.release)
	select {
	case <-sb.ended:
	case <-time.After(10 * time.Second):
		t.Fatal("the task's turn did not end")
	}
	lm.mu.Lock()
	defer lm.mu.Unlock()
	if lm.calls != 1 {
		t.Errorf("%d LLM calls after the Pod was deleted, want 0", lm.calls-1)
	}
	sb.mu.Lock()
	defer sb.mu.Unlock()
	if len(sb.files) != 0 {
		t.Errorf("files written after the Pod was deleted: %v", sb.files)
	}
}
