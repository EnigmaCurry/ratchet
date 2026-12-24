package actor

import (
	"context"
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

// TestArchiveDuringTurnDropsItsEvent: the event of a running turn is dropped with
// it, and does not come back.
func TestArchiveDuringTurnDropsItsEvent(t *testing.T) {
	ctx := context.Background()
	h, bot := newArchiveHarness(t)
	h.llm.blocking, h.llm.started = true, make(chan struct{}, 1)
	eng := h.newEngine()
	stop := startEngine(t, eng)
	if _, err := eng.SendUserMessage(ctx, bot.ID, "ryan", "work"); err != nil {
		t.Fatal(err)
	}
	<-h.llm.started

	release := eng.EndBot(bot.ID)
	notes := archiveBot(t, h.st, bot.ID, true).ArchiveNotes
	archiveBot(t, h.st, bot.ID, false)
	release()
	// The turn may have ended before the archive: then its event is done, not dropped.
	if len(notes) > 1 || len(notes) == 1 && !isArchiveNote(notes[0], "1") {
		t.Errorf("notes = %+v", notes)
	}
	stop()
	startEngine(t, h.newEngine())
	time.Sleep(100 * time.Millisecond)
	h.noQueued(t, bot.ID)
	if n := h.llm.requestCount(); n != 1 {
		t.Errorf("the model was called %d times, want only for the turn that was cancelled", n)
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
