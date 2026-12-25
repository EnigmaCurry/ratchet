package e2e_test

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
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

// cutLLM is a model that is at work when its bot is archived.
type cutLLM struct {
	mu      sync.Mutex
	mode    string // what the next call does: cancel, late, tool; else it answers
	calls   int
	started chan struct{}
	jobs    func() // called when the background jobs of a task change hands
}

// cutStore tells when a task has been completed, or could not be.
type cutStore struct {
	*store.SQLiteStore
	completed chan error
}

func (s cutStore) CompleteTask(ctx context.Context, c model.TaskCompletion) ([]model.Message, error) {
	saved, err := s.SQLiteStore.CompleteTask(ctx, c)
	s.completed <- err
	return saved, err
}

func (l *cutLLM) set(mode string) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.mode, l.calls = mode, 0
}

func (l *cutLLM) count() int {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.calls
}

func (l *cutLLM) CompleteStream(ctx context.Context, _ model.ChatRequest, _ func(model.StreamDelta)) (model.ChatResponse, error) {
	l.mu.Lock()
	l.calls++
	mode := l.mode
	l.mode = ""
	l.mu.Unlock()
	switch mode {
	case "cancel": // stops at once
		l.started <- struct{}{}
		<-ctx.Done()
		return model.ChatResponse{}, ctx.Err()
	case "late": // the answer was under way
		l.started <- struct{}{}
		<-ctx.Done()
		time.Sleep(15 * time.Millisecond)
		return model.ChatResponse{Content: "LATE REPLY"}, nil
	case "complete":
		return model.ChatResponse{ToolCalls: []model.ToolCall{{ID: "c1", Type: "function", Function: model.ToolCallFunction{Name: "complete_task", Arguments: `{"summary":"THE-RESULT"}`}}}}, nil
	case "tool":
		call := func(id string) model.ToolCall {
			return model.ToolCall{ID: id, Type: "function", Function: model.ToolCallFunction{Name: "bash", Arguments: `{"command":"sleep 9"}`}}
		}
		return model.ChatResponse{ToolCalls: []model.ToolCall{call("c1"), call("c2")}}, nil
	}
	return model.ChatResponse{Content: "fine"}, nil
}

// cutSandbox runs a command until it is cancelled, and a little longer.
type cutSandbox struct {
	*memSandbox
	l *cutLLM
}

func (s cutSandbox) RunBash(ctx context.Context, _ model.BashRequest) (model.BashResult, error) {
	s.l.started <- struct{}{}
	<-ctx.Done()
	time.Sleep(15 * time.Millisecond)
	return model.BashResult{Output: "killed", ExitCode: 137}, nil
}

func (s cutSandbox) ReassignBotJobs(_, _, _ string, _ ...string) []string {
	if s.l.jobs != nil {
		s.l.jobs()
	}
	return []string{"job"}
}

type cutEnv struct {
	t   *testing.T
	st  *store.SQLiteStore
	db  string
	srv http.Handler
	dep server.Deps // of srv
	// completed has the outcome of each complete_task.
	completed chan error
	llm       *cutLLM
	pod       model.Pod
}

func newCutEnv(t *testing.T) *cutEnv {
	t.Helper()
	tmp := t.TempDir()
	cfg := config.Config{DataDir: tmp, BlobsDir: filepath.Join(tmp, "blobs"), AuthMode: "proxy", AuthUserHeader: "X-Forwarded-User", MaxBotHops: 12}
	e := &cutEnv{t: t, db: filepath.Join(tmp, "ratchet.db"), llm: &cutLLM{started: make(chan struct{}, 4)}, completed: make(chan error, 4)}
	st, err := store.Open(e.db)
	if err != nil {
		t.Fatal(err)
	}
	e.st = st
	sb := cutSandbox{newMemSandbox(), e.llm}
	sm := skills.NewManager(tmp, st, sb)
	hub := actor.NewEventHub()
	eng := actor.NewEngine(actor.Deps{
		Cfg: cfg, Store: cutStore{st, e.completed}, Sandbox: sb, LLM: e.llm, Hub: hub, Skills: sm,
		Searcher:  web.NewSearcher("", "", nil),
		Fetcher:   web.NewFetcher(false),
		Blobs:     compaction.NewBlobStore(cfg.BlobsDir, 12*1024),
		Compactor: compaction.NewCompactor(st, e.llm, 75, 35, 32768),
	})
	ctx, cancel := context.WithCancel(context.Background())
	if err := eng.Start(ctx); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		cancel()
		eng.Wait()
		_ = st.Close()
	})
	e.dep = server.Deps{
		Cfg: cfg, Store: st, Sandbox: sb, Skills: sm, Hub: hub, Actor: eng,
		AuthMiddleware:  auth.Middleware(cfg.AuthUserHeader, ""),
		UserFromContext: auth.UserFromContext,
	}
	e.srv = server.New(e.dep)
	if e.pod, err = st.CreatePod(ctx, model.Pod{Slug: "p", DisplayName: "P"}); err != nil {
		t.Fatal(err)
	}
	return e
}

func (e *cutEnv) do(method, path, body string) int {
	e.t.Helper()
	req := httptest.NewRequest(method, path, strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-Forwarded-User", "someone")
	rec := httptest.NewRecorder()
	e.srv.ServeHTTP(rec, req)
	return rec.Code
}

// busyBot returns a new bot that is at work on a message in the given way.
func (e *cutEnv) busyBot(name, mode string) model.Bot {
	e.t.Helper()
	e.llm.set(mode)
	bot, err := e.st.CreateBot(context.Background(), model.Bot{PodID: e.pod.ID, Name: name, DisplayName: name})
	if err != nil {
		e.t.Fatal(err)
	}
	if c := e.do(http.MethodPost, "/api/bots/"+bot.ID+"/messages", `{"content":"OLDWORK"}`); c >= 300 {
		e.t.Fatalf("message = %d", c)
	}
	if mode != "" {
		select {
		case <-e.llm.started:
		case <-time.After(10 * time.Second):
			e.t.Fatal("no turn")
		}
	}
	return bot
}

// archive sets the archived flag by the button or by the settings.
func (e *cutEnv) archive(bot model.Bot, archived, settings bool) int {
	e.t.Helper()
	body, _ := json.Marshal(map[string]bool{"archived": archived})
	if settings {
		return e.do(http.MethodPut, "/api/bots/"+bot.ID, string(body))
	}
	return e.do(http.MethodPost, "/api/bots/"+bot.ID+"/archive", string(body))
}

func (e *cutEnv) log(bot model.Bot) []model.Message {
	e.t.Helper()
	msgs, err := e.st.ListMessagesAfterSeq(context.Background(), bot.ID, 0)
	if err != nil {
		e.t.Fatal(err)
	}
	return msgs
}

func (e *cutEnv) waitForAnswer(bot model.Bot, answer string) {
	e.t.Helper()
	for end := time.Now().Add(10 * time.Second); time.Now().Before(end); time.Sleep(time.Millisecond) {
		if log := e.log(bot); len(log) > 0 && log[len(log)-1].Content == answer {
			return
		}
	}
	e.t.Fatalf("no answer %q in %+v", answer, e.log(bot))
}

func noteIndex(log []model.Message) (at, notes int) {
	at = -1
	for i, m := range log {
		if m.EventType == model.EventSystemNotice && strings.Contains(m.Content, "Archived: 1 waiting event was") {
			at = i
			notes++
		}
	}
	return at, notes
}

// openCalls returns the tool calls in log that do not have exactly one answer.
func openCalls(log []model.Message) (open []string) {
	answers := map[string]int{}
	for _, m := range log {
		if m.Role == "tool" {
			answers[m.ToolCallID]++
		}
	}
	for _, m := range log {
		for _, c := range m.ToolCalls {
			if answers[c.ID] != 1 {
				open = append(open, c.ID)
			}
		}
	}
	return open
}

const archivesPerMode = 40

// TestArchiveCutsTurn archives a bot at work. The log always gets the note, and
// nothing after it; unarchived, the bot does nothing until it is asked again.
func TestArchiveCutsTurn(t *testing.T) {
	for _, mode := range []string{"cancel", "late", "tool"} {
		t.Run(mode, func(t *testing.T) {
			t.Parallel()
			e := newCutEnv(t)
			noted, clean := 0, 0
			for i := range archivesPerMode {
				bot := e.busyBot(fmt.Sprintf("b%d", i), mode)
				if c := e.archive(bot, true, i%2 == 1); c != http.StatusOK {
					t.Fatalf("archive = %d", c)
				}
				if i%4 < 2 { // also when it is unarchived while the turn still ends
					time.Sleep(40 * time.Millisecond)
				}
				if c := e.archive(bot, false, i%2 == 1); c != http.StatusOK {
					t.Fatalf("unarchive = %d", c)
				}
				time.Sleep(40 * time.Millisecond)
				log := e.log(bot)
				at, notes := noteIndex(log)
				if notes == 1 {
					noted++
				}
				if at == len(log)-1 {
					clean++
				}
				if open := openCalls(log); len(open) != 0 {
					t.Errorf("tool calls without one answer: %v", open)
				}
				if n := e.llm.count(); n != 1 {
					t.Errorf("%d calls of the model, want the cut one only", n)
				}
			}
			t.Logf("%s: %d archives, %d with the note, %d with something after it", mode, archivesPerMode, noted, archivesPerMode-clean)
			if noted != archivesPerMode || clean != archivesPerMode {
				t.Errorf("%d of %d have one note, %d have nothing after it", noted, archivesPerMode, clean)
			}
			bot := e.busyBot("again", mode)
			e.archive(bot, true, false)
			e.archive(bot, false, false)
			if c := e.do(http.MethodPost, "/api/bots/"+bot.ID+"/messages", `{"content":"NEW"}`); c >= 300 {
				t.Fatalf("new message = %d", c)
			}
			e.waitForAnswer(bot, "fine")
		})
	}
}

// TestFailedArchiveLosesNothing: the archive cut the turn but could not be stored. The
// bot goes on with its message.
func TestFailedArchiveLosesNothing(t *testing.T) {
	for _, mode := range []string{"cancel", "late", "tool"} {
		t.Run(mode, func(t *testing.T) {
			e := newCutEnv(t)
			db, err := sql.Open("sqlite", e.db)
			if err != nil {
				t.Fatal(err)
			}
			defer db.Close()
			if _, err := db.Exec(`CREATE TRIGGER no_archive BEFORE UPDATE OF archived ON bots WHEN new.archived = 1 BEGIN SELECT RAISE(ABORT, 'no'); END`); err != nil {
				t.Fatal(err)
			}
			for i := range 6 {
				bot := e.busyBot(fmt.Sprintf("b%d", i), mode)
				if c := e.archive(bot, true, i%2 == 1); c < 400 {
					t.Fatalf("archive = %d, want a failure", c)
				}
				e.waitForAnswer(bot, "fine")
				log := e.log(bot)
				if _, notes := noteIndex(log); notes != 0 {
					t.Error("a note about an archive that failed")
				}
				if open := openCalls(log); len(open) != 0 {
					t.Errorf("tool calls without one answer: %v", open)
				}
				if n := e.llm.count(); n != 2 {
					t.Errorf("%d calls of the model, want the cut one and one more", n)
				}
			}
		})
	}
}

// TestArchiveAfterTurnHasNoNote: the bot had answered; archived in that moment, there
// is nothing to note.
func TestArchiveAfterTurnHasNoNote(t *testing.T) {
	e := newCutEnv(t)
	for i := range archivesPerMode {
		bot := e.busyBot(fmt.Sprintf("b%d", i), "")
		e.waitForAnswer(bot, "fine")
		if c := e.archive(bot, true, i%2 == 1); c != http.StatusOK {
			t.Fatalf("archive = %d", c)
		}
		if log := e.log(bot); len(log) != 2 {
			t.Fatalf("log = %+v, want the message and its answer", log)
		}
	}
}

// useSessions has srv take login sessions, as cmd/ratchet sets it up.
func (e *cutEnv) useSessions() {
	e.dep.AuthMiddleware = auth.SessionMiddleware(auth.SessionMiddlewareOptions{
		LookupSession: e.st.GetAuthSessionByTokenHash,
		TouchSession:  e.st.TouchAuthSession,
		CheckUserActive: func(ctx context.Context, id string) bool {
			u, err := e.st.GetUser(ctx, id)
			return err != nil || !u.Disabled
		},
	})
	e.srv = server.New(e.dep)
}

// login returns the cookie of a new session that was last used at the given time.
func (e *cutEnv) login(user string, seen time.Time) *http.Cookie {
	e.t.Helper()
	raw, hash, err := auth.GenerateToken()
	if err == nil {
		_, err = e.st.CreateAuthSession(context.Background(), model.AuthSession{TokenHash: hash, User: user, ExpiresAt: time.Now().Add(time.Hour), LastSeenAt: seen})
	}
	if err != nil {
		e.t.Fatal(err)
	}
	return &http.Cookie{Name: auth.SessionCookieName(false), Value: raw}
}

// holdDatabase has another connection write to the database, as another process does,
// until free is called.
func (e *cutEnv) holdDatabase() (free func()) {
	e.t.Helper()
	db, err := sql.Open("sqlite", e.db+"?_txlock=immediate&_pragma=busy_timeout(10000)")
	if err != nil {
		e.t.Fatal(err)
	}
	e.t.Cleanup(func() { db.Close() })
	tx, err := db.Begin()
	if err != nil {
		e.t.Fatal(err)
	}
	return func() {
		if err := tx.Rollback(); err != nil {
			e.t.Error(err)
		}
	}
}
