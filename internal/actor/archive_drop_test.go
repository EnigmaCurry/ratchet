package actor

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/EnigmaCurry/ratchet/internal/model"
	"github.com/EnigmaCurry/ratchet/internal/store"
)

func archiveBot(t *testing.T, st *store.SQLiteStore, botID string, archived bool) model.Bot {
	t.Helper()
	bot, err := st.GetBot(context.Background(), botID)
	if err != nil {
		t.Fatal(err)
	}
	bot.Archived = archived
	if bot, err = st.UpdateBot(context.Background(), bot); err != nil {
		t.Fatalf("archived=%v: %v", archived, err)
	}
	return bot
}

func newArchiveHarness(t *testing.T) (*realRecoveryHarness, model.Bot) {
	t.Helper()
	h := newRealRecoveryHarness(t)
	pod, err := h.st.CreatePod(context.Background(), model.Pod{Slug: "p", DisplayName: "P"})
	if err != nil {
		t.Fatal(err)
	}
	bot, err := h.st.CreateBot(context.Background(), model.Bot{PodID: pod.ID, Name: "b", Model: "m", State: model.BotStateSleeping})
	if err != nil {
		t.Fatal(err)
	}
	return h, bot
}

func startEngine(t *testing.T, e *Engine) (stop func()) {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	if err := e.Start(ctx); err != nil {
		t.Fatal(err)
	}
	var once sync.Once
	stop = func() { once.Do(func() { cancel(); e.Wait() }) }
	t.Cleanup(stop)
	return stop
}

func (h *realRecoveryHarness) log(t *testing.T, botID string) []model.Message {
	t.Helper()
	msgs, err := h.st.ListMessagesAfterSeq(context.Background(), botID, 0)
	if err != nil {
		t.Fatal(err)
	}
	return msgs
}

// noQueued fails if botID has an event that some path would still run.
func (h *realRecoveryHarness) noQueued(t *testing.T, botID string) {
	t.Helper()
	ctx := context.Background()
	if ids, err := h.st.ListBotsWithPendingMailbox(ctx); err != nil || containsString(ids, botID) {
		t.Errorf("pending events left (%v)", err)
	}
	if evs, err := h.st.ListProcessingMailboxEvents(ctx); err != nil || hasBotEvent(evs, botID) {
		t.Errorf("processing events left (%v)", err)
	}
	if evs, err := h.st.ListPausedMailbox(ctx, botID); err != nil || len(evs) != 0 {
		t.Errorf("paused events left: %+v (%v)", evs, err)
	}
}

func isArchiveNote(m model.Message, count string) bool {
	return m.EventType == model.EventSystemNotice && strings.Contains(m.Content, "Archived: "+count+" ")
}

// TestArchivedBacklogNeverRuns: what was queued when the bot was archived stays in
// the log, unanswered, with a note. Neither unarchiving nor a restart runs it, and
// the next message starts one turn of its own.
func TestArchivedBacklogNeverRuns(t *testing.T) {
	ctx := context.Background()
	h, bot := newArchiveHarness(t)
	eng := h.newEngine()
	stop := startEngine(t, eng)

	release := eng.EndBot(bot.ID) // as the archive handler does
	for i := 0; i < 3; i++ {
		if _, err := eng.SendUserMessage(ctx, bot.ID, "ryan", fmt.Sprintf("old %d", i)); err != nil {
			t.Fatal(err)
		}
	}
	archiveBot(t, h.st, bot.ID, true)
	release()

	log := h.log(t, bot.ID)
	if len(log) != 4 || !strings.Contains(log[2].Content, "old 2") || !isArchiveNote(log[3], "3") {
		t.Errorf("log has %d messages, want the three and the note", len(log))
	} else if strings.Contains(log[3].Content, "old") {
		t.Errorf("the note repeats an event: %q", log[3].Content)
	}
	if _, err := eng.SendUserMessage(ctx, bot.ID, "ryan", "no"); !errors.Is(err, model.ErrBotArchived) {
		t.Errorf("message to the archived bot: %v, want ErrBotArchived", err)
	}

	archiveBot(t, h.st, bot.ID, false)
	h.noQueued(t, bot.ID)
	stop()
	eng = h.newEngine()
	startEngine(t, eng)
	time.Sleep(100 * time.Millisecond)
	if n := h.llm.requestCount(); n != 0 {
		t.Errorf("the unarchived bot ran %d turns unasked after a restart", n)
	}

	if _, err := eng.SendUserMessage(ctx, bot.ID, "ryan", "new"); err != nil {
		t.Fatal(err)
	}
	waitFor(t, func() bool { l := h.log(t, bot.ID); return l[len(l)-1].Role == "assistant" }, "the answer to the new message")
	h.noQueued(t, bot.ID)
	if n := h.llm.requestCount(); n != 1 {
		t.Errorf("%d turns for one new message", n)
	}
}

// TestArchiveDuringTurnDropsItsEvents: the events of a running turn, also one it took
// in after a tool call, are dropped with it, counted, and do not come back.
func TestArchiveDuringTurnDropsItsEvents(t *testing.T) {
	ctx := context.Background()
	h, bot := newArchiveHarness(t)
	eng := h.newEngine()
	stop := startEngine(t, eng)
	inTurn, goOn := make(chan int, 2), make(chan struct{})
	h.llm.byModel["m"] = []model.ChatResponse{{ToolCalls: []model.ToolCall{toolCall("list_schedules", "{}")}}}
	h.llm.onCall = func(call int, _ model.ChatRequest) { inTurn <- call; <-goOn }
	if _, err := eng.SendUserMessage(ctx, bot.ID, "ryan", "work"); err != nil {
		t.Fatal(err)
	}
	<-inTurn
	if _, err := eng.SendUserMessage(ctx, bot.ID, "ryan", "and this"); err != nil {
		t.Fatal(err)
	}
	goOn <- struct{}{}
	<-inTurn // the turn has both messages now

	release := eng.EndBot(bot.ID)
	notes := archiveBot(t, h.st, bot.ID, true).ArchiveNotes
	archiveBot(t, h.st, bot.ID, false)
	release()
	if len(notes) != 1 || !isArchiveNote(notes[0], "2") {
		t.Errorf("notes = %+v, want one that counts 2", notes)
	}
	goOn <- struct{}{}
	waitFor(t, func() bool { return !h.isRunning(eng, bot.ID) }, "the turn to end")
	if log := h.log(t, bot.ID); !isArchiveNote(log[len(log)-1], "2") {
		t.Errorf("the log ends with %+v, want the note", log[len(log)-1])
	}
	stop()
	startEngine(t, h.newEngine())
	time.Sleep(100 * time.Millisecond)
	h.noQueued(t, bot.ID)
	if n := h.llm.requestCount(); n != 2 {
		t.Errorf("the model was called %d times, want only for the turn that was cut", n)
	}
}

// TestCronThatNeverComes: a cron spec without any date is refused, and one stored by
// an older version runs no more.
func TestCronThatNeverComes(t *testing.T) {
	ctx := context.Background()
	h, bot := newArchiveHarness(t)
	eng := h.newEngine()
	startEngine(t, eng)
	pod, _ := h.st.GetPod(ctx, bot.PodID)
	tc := &toolCtx{engine: eng, ctx: ctx, pod: pod, bot: bot}
	if out := eng.executeTool(tc, toolCall("schedule_wake", `{"action":"create","cron_expr":"0 0 30 2 *","prompt":"x"}`)); !strings.Contains(out, "no date ever matches") {
		t.Errorf("schedule_wake = %q, want a refusal", out)
	}
	sc, err := h.st.CreateSchedule(ctx, model.Schedule{BotID: bot.ID, Kind: "cron", Spec: "0 0 30 2 *", NextRunAt: time.Now().Add(-time.Hour), Enabled: true})
	if err != nil {
		t.Fatal(err)
	}
	eng.tickSchedules(ctx, time.Now())
	if got, _ := h.st.GetSchedule(ctx, sc.ID); got.Enabled {
		t.Error("a cron schedule without a next time stays on")
	}
}

// archivingStore archives the bot right after a message for it is stored.
type archivingStore struct {
	*store.SQLiteStore
	t    *testing.T
	once sync.Once
}

func (s *archivingStore) AppendMessage(ctx context.Context, m model.Message) (model.Message, error) {
	saved, err := s.SQLiteStore.AppendMessage(ctx, m)
	s.once.Do(func() { archiveBot(s.t, s.SQLiteStore, m.BotID, true) })
	return saved, err
}

// TestArchiveBetweenMessageAndEvent: a message stored just before the archive whose
// event comes just after it is refused, and the note says so.
func TestArchiveBetweenMessageAndEvent(t *testing.T) {
	for _, requestID := range []string{"", "req-1"} {
		t.Run("request "+requestID, func(t *testing.T) {
			ctx := context.Background()
			h, bot := newArchiveHarness(t)
			eng := h.newEngine()
			eng.deps.Store = &archivingStore{SQLiteStore: h.st, t: t}
			startEngine(t, eng)

			if _, err := eng.SendUserMessageFrom(ctx, bot.ID, "ryan", "hello", "", requestID); !errors.Is(err, model.ErrBotArchived) {
				t.Errorf("err = %v, want ErrBotArchived", err)
			}
			if log := h.log(t, bot.ID); len(log) != 2 || !strings.Contains(log[0].Content, "hello") || !isArchiveNote(log[1], "1") {
				t.Errorf("log = %+v, want the message and one note", log)
			}
			archiveBot(t, h.st, bot.ID, false)
			eng.wakeIfPending(bot.ID)
			time.Sleep(50 * time.Millisecond)
			h.noQueued(t, bot.ID)
			if n := h.llm.requestCount(); n != 0 {
				t.Errorf("%d turns after unarchive", n)
			}
		})
	}
}

// TestMessagesRaceArchive: messages sent while the bot is archived and unarchived
// again leave nothing queued.
func TestMessagesRaceArchive(t *testing.T) {
	ctx := context.Background()
	h, bot := newArchiveHarness(t)
	eng := h.newEngine()
	startEngine(t, eng)
	for round := 0; round < 15; round++ {
		var wg sync.WaitGroup
		for w := 0; w < 4; w++ {
			wg.Add(1)
			go func() {
				defer wg.Done()
				for i := 0; i < 3; i++ {
					reqID := ""
					if w%2 == 0 {
						reqID = fmt.Sprintf("%d-%d-%d", round, w, i)
					}
					if _, err := eng.SendUserMessageFrom(ctx, bot.ID, "ryan", "hi", "", reqID); err != nil && !errors.Is(err, model.ErrBotArchived) {
						t.Errorf("send: %v", err)
					}
				}
			}()
		}
		time.Sleep(time.Duration(round%5) * time.Millisecond)
		release := eng.EndBot(bot.ID)
		archiveBot(t, h.st, bot.ID, true)
		release()
		wg.Wait()
		waitFor(t, func() bool { return !h.isRunning(eng, bot.ID) }, "the turn to end")
		h.noQueued(t, bot.ID)

		before := h.llm.requestCount()
		archiveBot(t, h.st, bot.ID, false)
		eng.wakeIfPending(bot.ID)
		if h.llm.requestCount() != before || h.isRunning(eng, bot.ID) {
			t.Fatalf("round %d: a turn runs after unarchive", round)
		}
	}
	// It still works.
	if _, err := eng.SendUserMessage(ctx, bot.ID, "ryan", "last"); err != nil {
		t.Fatal(err)
	}
	waitFor(t, func() bool { l := h.log(t, bot.ID); return l[len(l)-1].Role == "assistant" }, "the answer to the last message")
}

func (h *realRecoveryHarness) isRunning(e *Engine, botID string) bool {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.running[botID]
}

// TestExecutedApprovalStillGetsItsTurn: the turn that ran an approved command was cut
// and the archive failed. The command does not run again, but the bot goes on.
func TestExecutedApprovalStillGetsItsTurn(t *testing.T) {
	ctx := context.Background()
	h, bot := newArchiveHarness(t)
	eng := h.newEngine()
	pod, _ := h.st.GetPod(ctx, bot.PodID)
	for status, want := range map[string]bool{model.BashApprovalStatusExecuted: true, model.BashApprovalStatusCancelled: false} {
		apr, err := h.st.CreateBashApproval(ctx, model.BashApproval{PodID: pod.ID, BotID: bot.ID, Status: status,
			Payload: model.BashApprovalPayload{Tool: model.BashApprovalToolBash, Command: "true", Cwd: "/workspace", Mode: model.BashApprovalModeAll}})
		if err != nil {
			t.Fatal(err)
		}
		payload, _ := json.Marshal(inboxPayload{AlreadyAppended: true, ApprovalID: apr.ID, ApprovalDecision: model.BashApprovalStatusApproved})
		proceed, ran, err := eng.executePendingApprovedEvents(ctx, ctx, pod, bot, &model.MailboxEvent{EventType: model.EventBashApprovalResponse, Payload: payload}, nil)
		if proceed != want || ran || err != nil {
			t.Errorf("%s: proceed = %v, ran = %v, %v; want %v, false", status, proceed, ran, err, want)
		}
	}
}

// answerStore archives the bot as soon as its final answer is stored.
type answerStore struct {
	*store.SQLiteStore
	t     *testing.T
	notes chan []model.Message
}

func (s *answerStore) AppendMessage(ctx context.Context, m model.Message) (model.Message, error) {
	saved, err := s.SQLiteStore.AppendMessage(ctx, m)
	if m.Role == "assistant" && len(m.ToolCalls) == 0 {
		s.notes <- archiveBot(s.t, s.SQLiteStore, m.BotID, true).ArchiveNotes
	}
	return saved, err
}

// TestArchiveRightAfterAnswer: a turn that has answered is over, together with every
// message it took in, so an archive in the next moment drops nothing.
func TestArchiveRightAfterAnswer(t *testing.T) {
	ctx := context.Background()
	h, bot := newArchiveHarness(t)
	eng := h.newEngine()
	st := &answerStore{SQLiteStore: h.st, t: t, notes: make(chan []model.Message, 1)}
	eng.deps.Store = st
	startEngine(t, eng)
	h.llm.byModel["m"] = []model.ChatResponse{{ToolCalls: []model.ToolCall{toolCall("list_schedules", "{}")}}}
	h.llm.onCall = func(call int, _ model.ChatRequest) {
		if call == 1 {
			if _, err := eng.SendUserMessage(ctx, bot.ID, "ryan", "and this"); err != nil {
				t.Error(err)
			}
		}
	}
	if _, err := eng.SendUserMessage(ctx, bot.ID, "ryan", "work"); err != nil {
		t.Fatal(err)
	}
	if notes := <-st.notes; len(notes) != 0 {
		t.Errorf("notes = %+v, want none", notes)
	}
	waitFor(t, func() bool { return !h.isRunning(eng, bot.ID) }, "the turn to end")
	h.noQueued(t, bot.ID)
	if n := h.llm.requestCount(); n != 2 {
		t.Errorf("%d calls of the model, want 2: both messages in one turn", n)
	}
}

// TestCutTurnQueuesOnlyForEndBot: closing a task ends the event of its turn; a budget
// pause that meets EndBot puts the event back.
func TestCutTurnQueuesOnlyForEndBot(t *testing.T) {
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
	if _, err := eng.CloseTask(ctx, task.ID); err != nil {
		t.Fatal(err)
	}
	waitFor(t, func() bool { return !h.isRunning(eng, task.ID) }, "the task's turn to end")
	h.noQueued(t, task.ID)

	pod, _ := h.st.GetPod(ctx, bot.PodID)
	release := eng.EndBot(bot.ID)
	defer release()
	var evs []model.MailboxEvent
	for range 2 {
		ev, err := h.st.EnqueueMailbox(ctx, model.MailboxEvent{BotID: bot.ID, Status: model.MailboxProcessing})
		if err != nil {
			t.Fatal(err)
		}
		evs = append(evs, ev)
	}
	eng.pauseBotForBudget(ctx, pod, bot, &evs[0], evs[1:], false, "chat", turnEventContext{}, model.ErrGrantBudgetExceeded)
	if notes := archiveBot(t, h.st, bot.ID, true).ArchiveNotes; len(notes) != 1 || !isArchiveNote(notes[0], "2") {
		t.Errorf("notes = %+v, want one that counts 2", notes)
	}
	if left, _ := h.st.ListBudgetPausedMailbox(ctx, bot.ID); len(left) != 0 {
		t.Errorf("paused events left: %+v", left)
	}
}
