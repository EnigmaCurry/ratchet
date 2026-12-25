package actor

import (
	"context"
	"math/rand"
	"strings"
	"testing"
	"time"

	"github.com/EnigmaCurry/ratchet/internal/model"
	"github.com/EnigmaCurry/ratchet/internal/store"
)

func countMessages(msgs []model.Message, text string) (n int) {
	for _, m := range msgs {
		n += strings.Count(m.Content, text)
	}
	return n
}

// TestResumedMessageStoredOnce: a message that waited for "resume hops" is put in the
// log by the turn that takes it in. If that turn is cut, by a restart or by an archive
// that fails, the message is not put there again, and the bot acts on it once more
// only.
func TestResumedMessageStoredOnce(t *testing.T) {
	const text = "PLEASE-DO-IT"
	for _, how := range []string{"restart", "failed archive"} {
		for _, when := range []string{"starts the turn", "comes midway"} {
			t.Run(how+", "+when, func(t *testing.T) {
				ctx := context.Background()
				h, bot := newArchiveHarness(t)
				pod, _ := h.st.GetPod(ctx, bot.PodID)
				eng := h.newEngine()
				stop := startEngine(t, eng)
				resume := func() {
					if err := eng.pauseHop(ctx, pod, bot, deliverSpec{eventType: model.EventBotMessage, content: text, sender: "peer", chainID: newChainID()}, 13); err != nil {
						t.Error(err)
					}
					if _, err := eng.ResumeBotHops(ctx, bot.ID); err != nil {
						t.Error(err)
					}
				}
				seen, goOn := make(chan struct{}), make(chan struct{})
				h.llm.onCall = func(call int, req model.ChatRequest) {
					switch {
					case when == "comes midway" && call == 1:
						resume()
					case call == 1 || when == "comes midway" && call == 2:
						close(seen)
						<-goOn
					}
				}
				if when == "comes midway" {
					h.llm.byModel["m"] = []model.ChatResponse{{ToolCalls: []model.ToolCall{toolCall("list_schedules", "{}")}}}
					if _, err := eng.SendUserMessage(ctx, bot.ID, "ryan", "work"); err != nil {
						t.Fatal(err)
					}
				} else {
					resume()
				}
				<-seen
				if n := countMessages(h.log(t, bot.ID), text); n != 1 {
					t.Fatalf("the message is %d times in the log of the turn that has it", n)
				}
				before := h.llm.requestCount()
				if how == "restart" {
					time.AfterFunc(20*time.Millisecond, func() { close(goOn) })
					stop()
					eng = h.newEngine()
					startEngine(t, eng)
				} else {
					release := eng.EndBot(bot.ID)
					close(goOn)
					release() // the archive was not stored
				}
				waitFor(t, func() bool { l := h.log(t, bot.ID); return l[len(l)-1].Content == "done" }, "the answer")
				waitFor(t, func() bool { return !h.isRunning(eng, bot.ID) }, "the turn to end")
				h.noQueued(t, bot.ID)
				if n := countMessages(h.log(t, bot.ID), text); n != 1 {
					t.Errorf("the message is %d times in the log, want once", n)
				}
				reqs := h.llm.requestsFor("m")[before:]
				if len(reqs) != 1 {
					t.Fatalf("%d calls of the model after the cut, want 1", len(reqs))
				}
				n := 0
				for _, m := range reqs[0].Messages {
					n += strings.Count(m.Content, text)
				}
				if n != 1 {
					t.Errorf("the model gets the message %d times, want once", n)
				}
			})
		}
	}
}

// completingStore tells when a task has been completed, or could not be.
type completingStore struct {
	*store.SQLiteStore
	done chan error
}

func (s *completingStore) CompleteTask(ctx context.Context, c model.TaskCompletion) ([]model.Message, error) {
	saved, err := s.SQLiteStore.CompleteTask(ctx, c)
	s.done <- err
	return saved, err
}

// TestCompleteTaskIsAllOrNothing cuts complete_task at a random moment between the
// call and its end. Either the task has its result and its parent is told, or neither; then
// the task goes on, or is closed as cut off by the archive.
func TestCompleteTaskIsAllOrNothing(t *testing.T) {
	tries := 300
	if testing.Short() {
		tries = 40
	}
	const rehearsals = 5 // uncut, to see how long it takes
	for _, how := range []string{"archive", "failed archive", "restart"} {
		t.Run(how, func(t *testing.T) {
			t.Parallel()
			ctx := context.Background()
			h, first := newArchiveHarness(t)
			st := &completingStore{SQLiteStore: h.st, done: make(chan error, 4)}
			start := func() (*Engine, func()) {
				eng := h.newEngine()
				eng.deps.Store = st
				return eng, startEngine(t, eng)
			}
			eng, stop := start()
			called := make(chan struct{}, 4)
			h.llm.respond = func(req model.ChatRequest) (model.ChatResponse, bool) {
				if req.TaskID == "" {
					return model.ChatResponse{Content: "thanks"}, true
				}
				called <- struct{}{}
				return model.ChatResponse{ToolCalls: []model.ToolCall{toolCall("complete_task", `{"summary":"THE-RESULT"}`)}}, true
			}
			r := rand.New(rand.NewSource(1))
			var takes time.Duration
			before, after := 0, 0
			for i := range rehearsals + tries {
				bot, err := h.st.CreateBot(ctx, model.Bot{PodID: first.PodID, Name: "b" + newChainID(), Model: "m"})
				if err != nil {
					t.Fatal(err)
				}
				task, err := eng.CreateTaskWithMode(ctx, bot.ID, "t", "d", "do it", model.TaskModeOneOff, 1)
				if err != nil {
					t.Fatal(err)
				}
				<-called
				began := time.Now()
				if i < rehearsals {
					<-st.done
					takes = max(takes, time.Since(began))
				} else {
					time.Sleep(time.Duration(r.Int63n(int64(takes))))
				}
				if how == "restart" {
					stop()
					eng, stop = start()
				} else {
					release := eng.EndBot(bot.ID)
					if how == "archive" {
						archiveBot(t, h.st, bot.ID, true)
					}
					release()
				}
				completed := func() bool { b, _ := h.st.GetBot(ctx, task.ID); return strings.Contains(b.TaskResult, "THE-RESULT") }
				waitUntil(t, 30*time.Second, "the turns to end", func() bool {
					if how != "archive" { // an open task goes on, and the parent answers
						if l := h.log(t, bot.ID); l[len(l)-1].Content != "thanks" {
							return false
						}
					}
					return !h.isRunning(eng, task.ID) && !h.isRunning(eng, bot.ID)
				})
				h.noQueued(t, task.ID)
				h.noQueued(t, bot.ID)
				if len(called) > 0 || !completed() {
					before++
				} else if i >= rehearsals {
					after++
				}
				for len(called) > 0 {
					<-called
				}
				for len(st.done) > 0 {
					<-st.done
				}

				taskLog, parentLog := h.log(t, task.ID), h.log(t, bot.ID)
				told, notes := 0, 0
				for _, m := range parentLog {
					if m.EventType == model.EventTaskEvent && strings.Contains(m.Content, "THE-RESULT") {
						told++
					}
					if isArchiveNote(m, "1") {
						notes++
					}
				}
				last := taskLog[len(taskLog)-1]
				if completed() {
					if told != 1 {
						t.Fatalf("try %d: the task is closed and its parent told %d times", i, told)
					}
					if last.Role != "tool" || !strings.Contains(last.Content, "Task completed") {
						t.Fatalf("try %d: the closed task's log ends with %+v", i, last)
					}
					if answered := parentLog[len(parentLog)-1].Content == "thanks"; answered == (notes == 1) {
						t.Fatalf("try %d: the parent answered: %v, notes: %d; want one of both", i, answered, notes)
					}
				} else if told != 0 || last.EventType != model.EventTaskEvent || !strings.Contains(last.Content, model.ArchivedTaskResult) || !isArchiveNote(taskLog[len(taskLog)-2], "1") {
					t.Fatalf("try %d: the archive cut the task, its parent is told %d times, its log ends with %+v", i, told, last)
				}
				if how != "archive" && notes != 0 {
					t.Fatalf("try %d: a note without an archive", i)
				}
			}
			t.Logf("%d tries within %v: %d cut before the task was closed, %d after; 0 lost", tries, takes, before, after)
			if !testing.Short() && (before == 0 || after == 0) {
				t.Error("the cut always came on the same side")
			}
		})
	}
}

// completedStore archives the parent as soon as the task has completed.
type completedStore struct {
	*store.SQLiteStore
	t     *testing.T
	notes chan []model.Message
}

func (s *completedStore) CompleteTask(ctx context.Context, c model.TaskCompletion) ([]model.Message, error) {
	saved, err := s.SQLiteStore.CompleteTask(ctx, c)
	s.notes <- archiveBot(s.t, s.SQLiteStore, c.Event.BotID, true).ArchiveNotes
	return saved, err
}

// TestArchiveRightAfterCompletion: the turn that completed its task is over, so an
// archive in the next moment drops only the parent's event, and says so there.
func TestArchiveRightAfterCompletion(t *testing.T) {
	ctx := context.Background()
	h, bot := newArchiveHarness(t)
	eng := h.newEngine()
	st := &completedStore{SQLiteStore: h.st, t: t, notes: make(chan []model.Message, 1)}
	eng.deps.Store = st
	h.llm.byModel["m"] = []model.ChatResponse{{ToolCalls: []model.ToolCall{toolCall("complete_task", `{"summary":"ok"}`)}}}
	startEngine(t, eng)
	task, err := eng.CreateTaskWithMode(ctx, bot.ID, "t", "d", "do it", model.TaskModeOneOff, 1)
	if err != nil {
		t.Fatal(err)
	}
	if notes := <-st.notes; len(notes) != 1 || notes[0].BotID != bot.ID || !isArchiveNote(notes[0], "1") {
		t.Errorf("notes = %+v, want one in the parent's log", notes)
	}
	waitFor(t, func() bool { return !h.isRunning(eng, task.ID) }, "the turn to end")
	h.noQueued(t, task.ID)
	h.noQueued(t, bot.ID)
	log := h.log(t, task.ID)
	answers := 0
	for _, m := range log {
		if m.Role == "tool" {
			answers++
		}
	}
	if calls, _, _ := model.UnansweredToolCalls(log); answers != 1 || len(calls) != 0 {
		t.Errorf("%d answers to the one tool call, open: %+v", answers, calls)
	}
}

// TestCompletionWaitsForBudget: the result for a parent whose budget is used up waits
// until the pause is over.
func TestCompletionWaitsForBudget(t *testing.T) {
	ctx := context.Background()
	h, bot := newArchiveHarness(t)
	if err := h.st.UpsertBotBudgetPause(ctx, model.BotBudgetPause{BotID: bot.ID, PodID: bot.PodID, Purpose: "chat", PauseReason: model.BudgetPauseReasonExhausted, PausedAt: time.Now()}); err != nil {
		t.Fatal(err)
	}
	eng := h.newEngine()
	startEngine(t, eng)
	h.llm.byModel["m"] = []model.ChatResponse{{ToolCalls: []model.ToolCall{toolCall("complete_task", `{"summary":"ok"}`)}}}
	if _, err := eng.CreateTaskWithMode(ctx, bot.ID, "t", "d", "do it", model.TaskModeOneOff, 1); err != nil {
		t.Fatal(err)
	}
	waitFor(t, func() bool { evs, _ := h.st.ListBudgetPausedMailbox(ctx, bot.ID); return len(evs) == 1 }, "the result to wait")
}

// lateListStore runs hook when a turn or a recovery reads the log.
type lateListStore struct {
	*store.SQLiteStore
	hook func()
}

func (s *lateListStore) ListMessagesAfterSeq(ctx context.Context, botID string, seq int64) ([]model.Message, error) {
	msgs, err := s.SQLiteStore.ListMessagesAfterSeq(ctx, botID, seq)
	if hook := s.hook; hook != nil {
		s.hook = nil
		hook()
	}
	return msgs, err
}

// TestRecoveryWritesNothingAfterArchive: a bot archived, and unarchived, while the turn
// that a restart cut is being recovered. The note stays the last word.
func TestRecoveryWritesNothingAfterArchive(t *testing.T) {
	ctx := context.Background()
	h, bot := newArchiveHarness(t)
	ev, err := h.st.EnqueueMailbox(ctx, model.MailboxEvent{BotID: bot.ID, EventType: model.EventUserMessage, Status: model.MailboxProcessing, Payload: []byte(`{"content":"old","already_appended":true}`)})
	if err != nil {
		t.Fatal(err)
	}
	eng := h.newEngine()
	eng.deps.Store = &lateListStore{SQLiteStore: h.st, hook: func() {
		archiveBot(t, h.st, bot.ID, true)
		archiveBot(t, h.st, bot.ID, false)
	}}
	eng.recoverClaimedBotLocked(ctx, bot.ID, []model.MailboxEvent{ev})
	if log := h.log(t, bot.ID); len(log) != 1 || !isArchiveNote(log[0], "1") {
		t.Errorf("log = %+v, want the note only", log)
	}
	h.noQueued(t, bot.ID)
}

// TestEndBotCutsTasks: the message a task was working on is dropped and noted when its
// parent is archived, also if the task's turn has ended before the archive is stored.
func TestEndBotCutsTasks(t *testing.T) {
	ctx := context.Background()
	h, bot := newArchiveHarness(t)
	h.llm.blocking, h.llm.started = true, make(chan struct{}, 1)
	eng := h.newEngine()
	startEngine(t, eng)
	task, err := eng.CreateTask(ctx, bot.ID, "t", "d", "do it", 0)
	if err != nil {
		t.Fatal(err)
	}
	<-h.llm.started
	release := eng.EndBot(bot.ID)
	defer release()
	waitFor(t, func() bool { return !h.isRunning(eng, task.ID) }, "the task's turn to end")
	archiveBot(t, h.st, bot.ID, true)
	if log := h.log(t, task.ID); !isArchiveNote(log[len(log)-1], "1") {
		t.Errorf("the task's log ends with %+v, want the note", log[len(log)-1])
	}
}

// TestCutTurnTakesInNothingMore: a turn cut during its last tool call takes no further
// message out of the queue.
func TestCutTurnTakesInNothingMore(t *testing.T) {
	ctx := context.Background()
	h, bot := newArchiveHarness(t)
	pod, _ := h.st.GetPod(ctx, bot.PodID)
	eng := h.newEngine()
	started, goOn := make(chan struct{}), make(chan struct{})
	h.sandbox.onBash = func(model.BashRequest) (model.BashResult, error) {
		close(started)
		<-goOn
		return model.BashResult{}, nil
	}
	h.llm.byModel["m"] = []model.ChatResponse{{ToolCalls: []model.ToolCall{toolCall("bash", `{"command":"sleep 9"}`)}}}
	startEngine(t, eng)
	if _, err := eng.SendUserMessage(ctx, bot.ID, "ryan", "work"); err != nil {
		t.Fatal(err)
	}
	<-started
	if err := eng.pauseHop(ctx, pod, bot, deliverSpec{eventType: model.EventBotMessage, content: "NEXT", sender: "peer", chainID: newChainID()}, 13); err != nil {
		t.Fatal(err)
	}
	if _, err := eng.ResumeBotHops(ctx, bot.ID); err != nil {
		t.Fatal(err)
	}
	release := eng.EndBot(bot.ID)
	close(goOn)
	waitFor(t, func() bool { return !h.isRunning(eng, bot.ID) }, "the turn to end")
	if n := countMessages(h.log(t, bot.ID), "NEXT"); n != 0 {
		t.Error("the cut turn took in one more message")
	}
	release()
	waitFor(t, func() bool { l := h.log(t, bot.ID); return l[len(l)-1].Content == "done" }, "the answer")
	if n := countMessages(h.log(t, bot.ID), "NEXT"); n != 1 {
		t.Errorf("the next message is %d times in the log", n)
	}
}

// resolvingLLM lets a test step in while the model is resolved.
type resolvingLLM struct {
	*fakeLLM
	resolve func(ctx context.Context) error
}

func (l resolvingLLM) ResolveBotModel(ctx context.Context, _ model.Pod, bot model.Bot, _ string) (*model.LLMTarget, error) {
	return &model.LLMTarget{ModelID: bot.Model, ContextWindow: 32768, MaxTokens: 1000, SupportsTools: true}, l.resolve(ctx)
}

// TestCutWhileModelIsResolved: a turn cut there leaves no error in the log, and its
// message waits.
func TestCutWhileModelIsResolved(t *testing.T) {
	ctx := context.Background()
	h, bot := newArchiveHarness(t)
	eng := h.newEngine()
	started := make(chan struct{})
	eng.deps.LLM = resolvingLLM{h.llm, func(ctx context.Context) error {
		close(started)
		<-ctx.Done()
		return ctx.Err()
	}}
	startEngine(t, eng)
	if _, err := eng.SendUserMessage(ctx, bot.ID, "ryan", "work"); err != nil {
		t.Fatal(err)
	}
	<-started
	defer eng.EndBot(bot.ID)()
	waitFor(t, func() bool { return !h.isRunning(eng, bot.ID) }, "the turn to end")
	if log := h.log(t, bot.ID); len(log) != 1 {
		t.Errorf("log = %+v, want the message only", log)
	}
	if ids, _ := h.st.ListBotsWithPendingMailbox(ctx); !containsString(ids, bot.ID) {
		t.Error("the message of the cut turn does not wait")
	}
}

// TestAnswerWhileBotEnds: the model answers without an error, the bot is ending, and
// the turn is not cancelled yet. The answer is thrown away and the message waits.
func TestAnswerWhileBotEnds(t *testing.T) {
	ctx := context.Background()
	h, bot := newArchiveHarness(t)
	eng := h.newEngine()
	h.llm.onCall = func(int, model.ChatRequest) {
		eng.mu.Lock()
		eng.ending[bot.ID] = true
		eng.holds[bot.ID]++
		eng.mu.Unlock()
	}
	startEngine(t, eng)
	if _, err := eng.SendUserMessage(ctx, bot.ID, "ryan", "work"); err != nil {
		t.Fatal(err)
	}
	waitFor(t, func() bool { return h.llm.requestCount() == 1 && !h.isRunning(eng, bot.ID) }, "the turn to end")
	if log := h.log(t, bot.ID); len(log) != 1 {
		t.Errorf("log = %+v, want the message only", log)
	}
	if ids, _ := h.st.ListBotsWithPendingMailbox(ctx); !containsString(ids, bot.ID) {
		t.Error("the message does not wait")
	}
}

// toolArchiveStore archives the bot just before the result of a tool call is stored.
type toolArchiveStore struct {
	*store.SQLiteStore
	t *testing.T
}

func (s *toolArchiveStore) AppendMessage(ctx context.Context, m model.Message) (model.Message, error) {
	if m.Role == "tool" {
		archiveBot(s.t, s.SQLiteStore, m.BotID, true)
	}
	return s.SQLiteStore.AppendMessage(ctx, m)
}

// TestRefusedResultIsNotShown: a tool result that the store refused is not sent to the
// browser either.
func TestRefusedResultIsNotShown(t *testing.T) {
	ctx := context.Background()
	h, bot := newArchiveHarness(t)
	events, unsubscribe := h.hub.Subscribe()
	defer unsubscribe()
	eng := h.newEngine()
	eng.deps.Store = &toolArchiveStore{SQLiteStore: h.st, t: t}
	h.llm.byModel["m"] = []model.ChatResponse{{ToolCalls: []model.ToolCall{toolCall("list_schedules", "{}")}}}
	startEngine(t, eng)
	if _, err := eng.SendUserMessage(ctx, bot.ID, "ryan", "work"); err != nil {
		t.Fatal(err)
	}
	waitFor(t, func() bool { return !h.isRunning(eng, bot.ID) }, "the turn to end")
	for len(events) > 0 {
		if m, ok := (<-events).Payload.(model.Message); ok && (m.Role == "tool" || m.Seq == 0) {
			t.Errorf("sent to the browser: %+v", m)
		}
	}
}
