package actor

import (
	"context"
	"database/sql"
	"errors"
	"slices"
	"strings"
	"testing"

	"github.com/EnigmaCurry/ratchet/internal/model"
	"github.com/EnigmaCurry/ratchet/internal/store"
)

// refuseEvents makes the database refuse new events of botID until allow is called.
func (h *realRecoveryHarness) refuseEvents(t *testing.T, botID string) (allow func()) {
	t.Helper()
	h.exec(t, `CREATE TRIGGER refuse BEFORE INSERT ON mailbox_events WHEN new.bot_id = '`+botID+`' BEGIN SELECT RAISE(ABORT, 'refused'); END`)
	return func() { h.exec(t, `DROP TRIGGER refuse`) }
}

// taskWithTimerAndJob is an open task that waits for nothing now.
func (h *realRecoveryHarness) taskWithTimerAndJob(t *testing.T, bot model.Bot, origin string) model.Bot {
	t.Helper()
	ctx := context.Background()
	mode := model.TaskModeOpenEnded
	if origin == model.TaskOriginBot {
		mode = model.TaskModeOneOff
	}
	task, err := h.st.CreateTask(ctx, model.Bot{ParentBotID: bot.ID, TaskTitle: "T", TaskMode: mode, TaskOrigin: origin})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := h.st.CreateSchedule(ctx, model.Schedule{BotID: task.ID, Kind: "cron", Spec: "0 0 1 1 *", Prompt: "x", Enabled: true}); err != nil {
		t.Fatal(err)
	}
	h.sandbox.reassignedProcs = []string{"proc-1"}
	return task
}

// checkEnd fails unless the task is closed, its timer gone, its job with the parent and the
// parent told once, or nothing of that.
func (h *realRecoveryHarness) checkEnd(t *testing.T, when string, bot, task model.Bot, ended, told bool) {
	t.Helper()
	ctx := context.Background()
	got, err := h.st.GetBot(ctx, task.ID)
	if err != nil {
		t.Fatal(err)
	}
	if closed := got.TaskStatus == model.TaskStatusClosed; closed != ended {
		t.Errorf("%s: closed: %v, want %v", when, closed, ended)
	}
	if timers, err := h.st.ListSchedulesByBot(ctx, task.ID); err != nil || (len(timers) == 0) != ended {
		t.Errorf("%s: timers %+v, %v", when, timers, err)
	}
	h.sandbox.mu.Lock()
	jobs := slices.Clone(h.sandbox.reassignedCalls)
	h.sandbox.mu.Unlock()
	if last := jobs[len(jobs)-1]; (last.toBotID == bot.ID) != ended || !ended && !slices.Equal(last.only, []string{"proc-1"}) {
		t.Errorf("%s: the job went last by %+v", when, last)
	}
	want := 0
	if told {
		want = 1
	}
	if n := countMessages(h.log(t, bot.ID), "THE-RESULT"); n != want {
		t.Errorf("%s: the parent is told %d times, want %d", when, n, want)
	}
}

// TestReportClosesAndTellsInOne: a user who closes a task with a report to its parent gets
// both, or an error and neither.
func TestReportClosesAndTellsInOne(t *testing.T) {
	ctx := context.Background()
	h, bot := newArchiveHarness(t)
	eng := h.newEngine()
	startEngine(t, eng)
	task := h.taskWithTimerAndJob(t, bot, model.TaskOriginUser)
	opts := model.TaskCloseOptions{NotifyParent: true, Summary: "THE-RESULT"}

	allow := h.refuseEvents(t, bot.ID)
	if closed, err := eng.CloseTaskWithOptions(ctx, task.ID, opts); err == nil {
		t.Errorf("closed without telling the parent: %+v", closed)
	}
	h.checkEnd(t, "refused", bot, task, false, false)
	if got, _ := h.st.GetBot(ctx, task.ID); got.TaskReportedToParent || got.TaskResult != "" {
		t.Errorf("refused, but reported: %v, result %q", got.TaskReportedToParent, got.TaskResult)
	}
	allow()

	closed, err := eng.CloseTaskWithOptions(ctx, task.ID, opts)
	if err != nil || closed.TaskStatus != model.TaskStatusClosed || !closed.TaskReportedToParent || closed.TaskResult != "THE-RESULT" {
		t.Fatalf("%+v, %v", closed, err)
	}
	h.checkEnd(t, "then", bot, task, true, true)
	waitFor(t, func() bool { l := h.log(t, bot.ID); return l[len(l)-1].Content == "done" }, "the parent to go on")
	h.noQueued(t, bot.ID)

	// A parent that takes no event: the task closes all the same.
	task = h.taskWithTimerAndJob(t, bot, model.TaskOriginUser)
	h.exec(t, `UPDATE bots SET archived = 1 WHERE id = ?`, bot.ID)
	if closed, err := eng.CloseTaskWithOptions(ctx, task.ID, opts); err != nil || closed.TaskStatus != model.TaskStatusClosed || !closed.TaskReportedToParent {
		t.Errorf("archived parent: %+v, %v", closed, err)
	}
	h.checkEnd(t, "archived parent", bot, task, true, true) // once, by the first
	h.noQueued(t, bot.ID)
}

// taskCompletes has the task call complete_task once, and everything else answered "done".
func taskCompletes(h *realRecoveryHarness) {
	called := false
	h.llm.respond = func(req model.ChatRequest) (model.ChatResponse, bool) {
		if req.TaskID == "" || called {
			return model.ChatResponse{Content: "done"}, true
		}
		called = true
		return model.ChatResponse{ToolCalls: []model.ToolCall{toolCall("complete_task", `{"summary":"THE-RESULT"}`)}}, true
	}
}

// TestFailedCompletionKeepsJobs: a task whose completion cannot be stored stays open, with
// its timer and its background job.
func TestFailedCompletionKeepsJobs(t *testing.T) {
	h, bot := newArchiveHarness(t)
	eng := h.newEngine()
	startEngine(t, eng)
	task := h.taskWithTimerAndJob(t, bot, model.TaskOriginBot)
	taskCompletes(h)
	defer h.refuseEvents(t, bot.ID)()
	if _, err := eng.SendUserMessage(context.Background(), task.ID, "ryan", "work"); err != nil {
		t.Fatal(err)
	}
	waitFor(t, func() bool { l := h.log(t, task.ID); return l[len(l)-1].Content == "done" }, "the task to go on")
	h.checkEnd(t, "refused", bot, task, false, false)
}

// busyStore has another process write while a task is being completed.
type busyStore struct {
	*store.SQLiteStore
	enter func()
	done  chan error
}

func (s *busyStore) CompleteTask(ctx context.Context, c model.TaskCompletion) ([]model.Message, error) {
	s.enter()
	saved, err := s.SQLiteStore.CompleteTask(ctx, c)
	s.done <- err
	return saved, err
}

// TestStopWhileCompletionWaits: Stop ends the wait of complete_task for a busy database,
// and the task stays open.
func TestStopWhileCompletionWaits(t *testing.T) {
	ctx := context.Background()
	h, bot := newArchiveHarness(t)
	eng := h.newEngine()
	db, err := sql.Open("sqlite", h.dbPath+"?_pragma=busy_timeout(10000)")
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	other, err := db.Conn(ctx)
	if err != nil {
		t.Fatal(err)
	}
	busy := make(chan struct{})
	st := &busyStore{SQLiteStore: h.st, done: make(chan error, 1), enter: func() {
		if _, err := other.ExecContext(ctx, `BEGIN IMMEDIATE`); err != nil {
			t.Error(err)
		}
		close(busy)
	}}
	eng.deps.Store = st
	startEngine(t, eng)
	task := h.taskWithTimerAndJob(t, bot, model.TaskOriginBot)
	taskCompletes(h)
	if _, err := eng.SendUserMessage(ctx, task.ID, "ryan", "work"); err != nil {
		t.Fatal(err)
	}
	<-busy
	stopped := make(chan struct{})
	go func() {
		defer close(stopped)
		eng.StopBot(task.ID)
	}()
	var cut error
	waitFor(t, func() bool {
		select {
		case cut = <-st.done:
			return true
		default:
			return false
		}
	}, "the completion to give up while the database is busy")
	if !errors.Is(cut, context.Canceled) {
		t.Errorf("the completion ended with %v", cut)
	}
	if _, err := other.ExecContext(ctx, `ROLLBACK`); err != nil {
		t.Fatal(err)
	}
	<-stopped
	waitFor(t, func() bool { return !h.isRunning(eng, task.ID) }, "the turn to end")
	h.checkEnd(t, "stopped", bot, task, false, false)
	h.noQueued(t, task.ID)
	if l := h.log(t, task.ID); !strings.HasPrefix(l[len(l)-1].Content, "error: ") {
		t.Errorf("the call is answered by %+v", l[len(l)-1])
	}
}

// TestMessageToTaskThatCloses: a message that reaches a task during its last step is
// answered, also if the parent's archive then cuts the task's loop and fails.
func TestMessageToTaskThatCloses(t *testing.T) {
	ctx := context.Background()
	for _, how := range []string{"nothing", "failed archive", "failed archive, released first"} {
		t.Run(how, func(t *testing.T) {
			h, bot := newArchiveHarness(t)
			eng := h.newEngine()
			release := func() {}
			finish := make(chan struct{})
			st := &completingStore{SQLiteStore: h.st, done: make(chan error)}
			eng.deps.Store = st
			startEngine(t, eng)
			task := h.taskWithTimerAndJob(t, bot, model.TaskOriginBot)
			old := h.taskWithTimerAndJob(t, bot, model.TaskOriginBot) // closed long ago
			if _, err := h.st.CloseTask(ctx, old.ID, ""); err != nil {
				t.Fatal(err)
			}
			if _, err := h.st.EnqueueMailbox(ctx, model.MailboxEvent{BotID: old.ID, Payload: []byte(`{}`)}); err != nil {
				t.Fatal(err)
			}
			taskCompletes(h)
			h.llm.onCall = func(call int, req model.ChatRequest) {
				if call == 1 {
					if _, err := eng.SendUserMessage(ctx, task.ID, "ryan", "FURTHER"); err != nil {
						t.Error(err)
					}
				}
			}
			if _, err := eng.SendUserMessage(ctx, task.ID, "ryan", "work"); err != nil {
				t.Fatal(err)
			}
			// CompleteTask has stored all, and the turn waits here.
			go func() {
				<-finish
				if err := <-st.done; err != nil {
					t.Error(err)
				}
			}()
			waitFor(t, func() bool { got, _ := h.st.GetBot(ctx, task.ID); return got.TaskStatus == model.TaskStatusClosed }, "the task to close")
			if how != "nothing" {
				release = eng.EndBot(bot.ID)
			}
			if strings.HasSuffix(how, "first") {
				release()
				release = func() {}
			}
			close(finish)
			if how != "nothing" && !strings.HasSuffix(how, "first") {
				waitFor(t, func() bool { return !h.isRunning(eng, task.ID) }, "the task's loop to end")
			}
			release()
			waitFor(t, func() bool { l := h.log(t, task.ID); return l[len(l)-1].Content == "done" }, "the answer")
			waitFor(t, func() bool { return !h.isRunning(eng, task.ID) }, "the turn to end")
			h.noQueued(t, task.ID)
			if got, _ := h.st.GetBot(ctx, task.ID); got.TaskStatus != model.TaskStatusClosed {
				t.Errorf("the task is %s", got.TaskStatus)
			}
			if h.isRunning(eng, old.ID) || len(h.log(t, old.ID)) != 0 {
				t.Error("a task closed long ago runs")
			}
		})
	}
}
