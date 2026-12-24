package store

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/EnigmaCurry/ratchet/internal/model"
	"github.com/EnigmaCurry/ratchet/internal/vault"
)

func mustEnqueue(t *testing.T, s *SQLiteStore, botID, id, status string) {
	t.Helper()
	if _, err := s.EnqueueMailbox(context.Background(), model.MailboxEvent{ID: id, BotID: botID, RequestID: "req-" + id, Status: status}); err != nil {
		t.Fatalf("enqueue %s: %v", id, err)
	}
}

func mailboxStatus(t *testing.T, s *SQLiteStore, id string) string {
	t.Helper()
	var status string
	if err := s.db.QueryRow(`SELECT status FROM mailbox_events WHERE id = ?`, id).Scan(&status); err != nil {
		t.Fatalf("status of %s: %v", id, err)
	}
	return status
}

func setArchived(t *testing.T, s *SQLiteStore, botID string, archived bool) model.Bot {
	t.Helper()
	bot, err := s.GetBot(context.Background(), botID)
	if err != nil {
		t.Fatal(err)
	}
	bot.Archived = archived
	if bot, err = s.UpdateBot(context.Background(), bot); err != nil {
		t.Fatalf("archived=%v: %v", archived, err)
	}
	return bot
}

func logOf(t *testing.T, s *SQLiteStore, botID string) []model.Message {
	t.Helper()
	msgs, err := s.ListMessages(context.Background(), botID, 0, 500)
	if err != nil {
		t.Fatal(err)
	}
	return msgs
}

func TestArchiveDropsQueuedEvents(t *testing.T) {
	ctx := context.Background()
	s := newTestStore(t)
	pod := mustCreatePod(t, s, "p")
	bot := mustCreateBot(t, s, pod.ID, "b")
	other := mustCreateBot(t, s, pod.ID, "other")
	task := mustCreateTask(t, s, bot, "one")
	quiet := mustCreateTask(t, s, bot, "two")

	for _, status := range []string{model.MailboxPending, model.MailboxProcessing, model.MailboxPausedHopLimit,
		model.MailboxPausedBudget, model.MailboxAdmitting, model.MailboxDone, model.MailboxFailed} {
		mustEnqueue(t, s, bot.ID, status, status)
	}
	mustEnqueue(t, s, task.ID, "task", model.MailboxPausedHopLimit)
	mustEnqueue(t, s, other.ID, "other", model.MailboxPending)
	if err := s.UpdateBotState(ctx, task.ID, model.BotStatePausedHops); err != nil {
		t.Fatal(err)
	}

	archived := setArchived(t, s, bot.ID, true)

	for id, want := range map[string]string{
		model.MailboxPending: model.MailboxDropped, model.MailboxProcessing: model.MailboxDropped,
		model.MailboxPausedHopLimit: model.MailboxDropped, model.MailboxPausedBudget: model.MailboxDropped,
		model.MailboxAdmitting: model.MailboxDropped,
		model.MailboxDone:      model.MailboxDone, model.MailboxFailed: model.MailboxFailed,
		"task": model.MailboxDropped, "other": model.MailboxPending,
	} {
		if got := mailboxStatus(t, s, id); got != want {
			t.Errorf("event %s is %q after archive, want %q", id, got, want)
		}
	}
	if n := countRows(t, s, `SELECT COUNT(*) FROM mailbox_events WHERE status = 'dropped' AND request_id <> ''`); n != 0 {
		t.Errorf("%d dropped events still hold their request ID", n)
	}
	if len(archived.ArchiveNotes) != 2 {
		t.Fatalf("ArchiveNotes = %+v, want one for the bot and one for its task", archived.ArchiveNotes)
	}
	for i, c := range []struct{ botID, text string }{
		{bot.ID, "Archived: 4 waiting events were dropped and will not be answered."},
		{task.ID, "Archived: 1 waiting event was dropped and will not be answered."},
	} {
		log := logOf(t, s, c.botID)
		if len(log) != 1 || log[0].EventType != model.EventSystemNotice || log[0].Sender != "ratchet" || !strings.Contains(log[0].Content, ">"+c.text+"<") {
			t.Errorf("log of %s = %+v, want the note %q", c.botID, log, c.text)
		} else if n := archived.ArchiveNotes[i]; n.Seq != log[0].Seq || n.BotID != c.botID {
			t.Errorf("note %d = %+v, stored %+v", i, n, log[0])
		}
	}
	for _, id := range []string{quiet.ID, other.ID} {
		if log := logOf(t, s, id); len(log) != 0 {
			t.Errorf("a note in the log of %s, which had nothing dropped: %+v", id, log)
		}
	}
	if b, _ := s.GetBot(ctx, task.ID); b.State != model.BotStateSleeping {
		t.Errorf("task state = %q with no paused event left, want sleeping", b.State)
	}

	if restored := setArchived(t, s, bot.ID, false); len(restored.ArchiveNotes) != 0 {
		t.Errorf("unarchive wrote notes: %+v", restored.ArchiveNotes)
	}
	if ids, _ := s.ListBotsWithPendingMailbox(ctx); len(ids) != 1 || ids[0] != other.ID {
		t.Errorf("bots with pending events after unarchive = %v, want only the other bot", ids)
	}
	if n, _ := s.ResumePausedMailbox(ctx, bot.ID); n != 0 {
		t.Errorf("%d paused events resumed after unarchive", n)
	}
	if n, _ := s.ResumeBudgetPausedMailbox(ctx, bot.ID); n != 0 {
		t.Errorf("%d budget-paused events resumed after unarchive", n)
	}
}

// TestDroppedEventStaysDropped: a turn or an admission that still holds a dropped
// event can not bring it back, not even after unarchiving.
func TestDroppedEventStaysDropped(t *testing.T) {
	ctx := context.Background()
	s := newTestStore(t)
	bot := mustCreateBot(t, s, mustCreatePod(t, s, "p").ID, "b")
	mustEnqueue(t, s, bot.ID, "ev", model.MailboxProcessing)
	setArchived(t, s, bot.ID, true)
	setArchived(t, s, bot.ID, false)

	for status, want := range map[string]error{
		model.MailboxPending: model.ErrBotArchived, model.MailboxPausedBudget: model.ErrBotArchived,
		model.MailboxDone: nil, model.MailboxFailed: nil,
	} {
		if err := s.UpdateMailboxStatus(ctx, "ev", status); !errors.Is(err, want) {
			t.Errorf("UpdateMailboxStatus(%s) = %v, want %v", status, err, want)
		}
		if got := mailboxStatus(t, s, "ev"); got != model.MailboxDropped {
			t.Fatalf("event is %q after %s, want dropped", got, status)
		}
	}
	if err := s.UpdateMailboxStatus(ctx, "gone", model.MailboxPending); !errors.Is(err, ErrNotFound) {
		t.Errorf("unknown event: %v, want ErrNotFound", err)
	}
	// Sent again it runs, once.
	for i, dup := range []bool{false, true} {
		again, err := s.EnqueueMailbox(ctx, model.MailboxEvent{BotID: bot.ID, RequestID: "req-ev"})
		if err != nil || again.Deduplicated != dup || again.Status != model.MailboxPending || again.ID == "ev" {
			t.Errorf("sent again, time %d: %+v, %v; want a new event, duplicate %v", i+1, again, err, dup)
		}
	}
}

func TestArchivedBotTakesNoEvent(t *testing.T) {
	ctx := context.Background()
	s := newTestStore(t)
	bot := mustCreateBot(t, s, mustCreatePod(t, s, "p").ID, "b")
	task := mustCreateTask(t, s, bot, "one")
	setArchived(t, s, bot.ID, true)
	late := mustCreateTask(t, s, bot, "created during the archive")

	for _, id := range []string{bot.ID, task.ID, late.ID} {
		for _, req := range []string{"", "req"} {
			for _, status := range []string{model.MailboxPending, model.MailboxAdmitting, model.MailboxPausedHopLimit, model.MailboxPausedBudget} {
				if _, err := s.EnqueueMailbox(ctx, model.MailboxEvent{BotID: id, RequestID: req, Status: status}); !errors.Is(err, model.ErrBotArchived) {
					t.Errorf("enqueue %s (request %q) for %s: %v, want ErrBotArchived", status, req, id, err)
				}
			}
		}
	}
	if n := countRows(t, s, `SELECT COUNT(*) FROM mailbox_events`); n != 0 {
		t.Errorf("%d events stored for an archived bot", n)
	}
	if _, err := s.EnqueueMailbox(ctx, model.MailboxEvent{BotID: "gone", PodID: bot.PodID}); !IsForeignKeyViolation(err) {
		t.Errorf("enqueue for a deleted bot: %v, want a foreign key error", err)
	}
}

// TestEnqueueRacesArchive: each event is either stored, dropped and counted, or
// refused. None stays queued.
func TestEnqueueRacesArchive(t *testing.T) {
	ctx := context.Background()
	s := newTestStore(t)
	pod := mustCreatePod(t, s, "p")
	for round := 0; round < 10; round++ {
		bot := mustCreateBot(t, s, pod.ID, fmt.Sprintf("b%d", round))
		var wg sync.WaitGroup
		stored := make([]int, 4)
		first := make(chan struct{}, len(stored))
		for w := range stored {
			wg.Add(1)
			go func() {
				defer wg.Done()
				for i := 0; i < 5000; i++ {
					ev := model.MailboxEvent{BotID: bot.ID}
					if w%2 == 0 {
						ev.RequestID = fmt.Sprintf("%d-%d", w, i)
					}
					_, err := s.EnqueueMailbox(ctx, ev)
					if errors.Is(err, model.ErrBotArchived) {
						return
					}
					if err != nil {
						t.Error(err)
						return
					}
					if stored[w]++; i == 0 {
						first <- struct{}{}
					}
				}
			}()
		}
		<-first
		notes := setArchived(t, s, bot.ID, true).ArchiveNotes
		wg.Wait()
		total := 0
		for _, n := range stored {
			total += n
		}
		if n := countRows(t, s, `SELECT COUNT(*) FROM mailbox_events WHERE bot_id = ? AND status = ?`, bot.ID, model.MailboxDropped); n != total {
			t.Fatalf("%d of %d accepted events were dropped", n, total)
		}
		if len(notes) != 1 || !strings.Contains(notes[0].Content, fmt.Sprintf(": %d waiting event", total)) {
			t.Fatalf("notes = %+v, want one that counts %d", notes, total)
		}
	}
}

// TestUnarchiveDropsOldQueue: an older version left the events of an archived bot
// queued.
func TestUnarchiveDropsOldQueue(t *testing.T) {
	s := newTestStore(t)
	bot := mustCreateBot(t, s, mustCreatePod(t, s, "p").ID, "b")
	mustEnqueue(t, s, bot.ID, "e1", model.MailboxPending)
	mustEnqueue(t, s, bot.ID, "e2", model.MailboxPausedHopLimit)
	if _, err := s.db.Exec(`UPDATE bots SET archived = 1 WHERE id = ?`, bot.ID); err != nil {
		t.Fatal(err)
	}
	restored := setArchived(t, s, bot.ID, false)
	if len(restored.ArchiveNotes) != 1 || !strings.Contains(restored.ArchiveNotes[0].Content, "2 waiting events") {
		t.Errorf("notes = %+v, want one that counts 2", restored.ArchiveNotes)
	}
	for _, id := range []string{"e1", "e2"} {
		if got := mailboxStatus(t, s, id); got != model.MailboxDropped {
			t.Errorf("%s is %q after unarchive, want dropped", id, got)
		}
	}
}

// TestArchiveNoteIsSealed: the note of an encrypted Pod is stored sealed, and
// without the key neither the archive nor the drop happens.
func TestArchiveNoteIsSealed(t *testing.T) {
	ctx := context.Background()
	s := newTestStore(t)
	kr := vault.New()
	s.SetKeyring(kr)
	pod, err := s.CreatePod(ctx, model.Pod{Slug: "enc", DisplayName: "Enc", Encrypted: true, EncryptedDEK: "sealed", AutoLockSeconds: 43200})
	if err != nil {
		t.Fatal(err)
	}
	dek := []byte(strings.Repeat("k", 32))
	kr.UnlockPodWithDEK(pod, append([]byte(nil), dek...))
	bot := mustCreateBot(t, s, pod.ID, "b")
	mustEnqueue(t, s, bot.ID, "ev", model.MailboxPending)

	kr.LockPod(pod.ID)
	locked := bot
	locked.Archived = true
	if _, err := s.UpdateBot(ctx, locked); !errors.Is(err, model.ErrPodLocked) {
		t.Fatalf("archive with the Pod locked: %v, want ErrPodLocked", err)
	}
	if got := mailboxStatus(t, s, "ev"); got != model.MailboxPending {
		t.Fatalf("event is %q after a refused archive, want pending", got)
	}

	kr.UnlockPodWithDEK(pod, dek)
	setArchived(t, s, bot.ID, true)
	var raw string
	if err := s.db.QueryRow(`SELECT content FROM messages WHERE bot_id = ?`, bot.ID).Scan(&raw); err != nil {
		t.Fatal(err)
	}
	if !vault.IsEncryptedPodText(raw) {
		t.Errorf("note stored as plain text: %q", raw)
	}
	if log := logOf(t, s, bot.ID); len(log) != 1 || !strings.Contains(log[0].Content, "1 waiting event was") {
		t.Errorf("log = %+v, want the note", log)
	}

	if _, err := s.CreateSchedule(ctx, model.Schedule{BotID: bot.ID, Kind: "once", NextRunAt: time.Now().Add(-time.Hour), Enabled: true}); err != nil {
		t.Fatal(err)
	}
	note := setArchived(t, s, bot.ID, false).ArchiveNotes
	if len(note) != 1 || !strings.Contains(note[0].Content, "Unarchived: 1 timer ") {
		t.Fatalf("notes at unarchive = %+v, want the missed timer", note)
	}
	if err := s.db.QueryRow(`SELECT content FROM messages WHERE seq = ?`, note[0].Seq).Scan(&raw); err != nil {
		t.Fatal(err)
	}
	if !vault.IsEncryptedPodText(raw) {
		t.Errorf("note at unarchive stored as plain text: %q", raw)
	}
}

func TestUnarchiveSkipsMissedSchedules(t *testing.T) {
	ctx := context.Background()
	s := newTestStore(t)
	bot := mustCreateBot(t, s, mustCreatePod(t, s, "p").ID, "b")
	task := mustCreateTask(t, s, bot, "one")
	quiet := mustCreateTask(t, s, bot, "two")
	past, future := time.Now().Add(-time.Hour), time.Now().Add(100*time.Hour)
	ids := map[string]string{}
	for name, sc := range map[string]model.Schedule{
		"missed cron": {BotID: bot.ID, Kind: "cron", Spec: "* * * * *", NextRunAt: past},
		"missed once": {BotID: task.ID, Kind: "once", NextRunAt: past},
		"later once":  {BotID: bot.ID, Kind: "once", NextRunAt: future},
		"bad cron":    {BotID: quiet.ID, Kind: "cron", Spec: "nonsense", NextRunAt: past},
		"never cron":  {BotID: quiet.ID, Kind: "cron", Spec: "0 0 30 2 *", NextRunAt: past},
	} {
		sc.Enabled = true
		got, err := s.CreateSchedule(ctx, sc)
		if err != nil {
			t.Fatal(err)
		}
		ids[name] = got.ID
	}
	setArchived(t, s, bot.ID, true)
	notes := setArchived(t, s, bot.ID, false).ArchiveNotes

	if len(notes) != 3 {
		t.Fatalf("notes = %+v, want one for the bot and one for each task", notes)
	}
	for i, c := range []struct{ botID, text string }{
		{bot.ID, "Unarchived: 1 repeating schedule that came due while archived was skipped."},
		{task.ID, "Unarchived: 1 timer that came due while archived was skipped."},
		{quiet.ID, "Unarchived: 2 timers that came due while archived were skipped."},
	} {
		log := logOf(t, s, c.botID)
		if len(log) != 1 || log[0].Role != "user" || log[0].EventType != model.EventSystemNotice || !strings.Contains(log[0].Content, ">"+c.text+"<") {
			t.Errorf("log of %s = %+v, want the note %q", c.botID, log, c.text)
		} else if notes[i].Seq != log[0].Seq || notes[i].BotID != c.botID {
			t.Errorf("note %d = %+v, stored %+v", i, notes[i], log[0])
		}
	}
	if due, err := s.ListDueSchedules(ctx, time.Now()); err != nil || len(due) != 0 {
		t.Errorf("due right after unarchive: %+v, %v; want none", due, err)
	}
	for name, enabled := range map[string]int{"missed cron": 1, "missed once": 0, "later once": 1, "bad cron": 0, "never cron": 0} {
		if n := countRows(t, s, `SELECT enabled FROM schedules WHERE id = ?`, ids[name]); n != enabled {
			t.Errorf("%s: enabled = %d, want %d", name, n, enabled)
		}
	}
	if due, _ := s.ListDueSchedules(ctx, time.Now().Add(2*time.Minute)); len(due) != 1 || due[0].ID != ids["missed cron"] {
		t.Errorf("due two minutes later: %+v, want the cron schedule", due)
	}

	// Nothing came due this time: no note.
	setArchived(t, s, bot.ID, true)
	if notes := setArchived(t, s, bot.ID, false).ArchiveNotes; len(notes) != 0 || len(logOf(t, s, bot.ID)) != 1 {
		t.Errorf("notes = %+v though nothing was missed", notes)
	}
}

// TestCutTurnWritesNothingAfterArchive: once its event is dropped, a turn puts nothing
// more in a log or a queue, its own or another bot's. The tool calls it left open are
// answered before the note.
func TestCutTurnWritesNothingAfterArchive(t *testing.T) {
	for _, encrypted := range []bool{false, true} {
		t.Run(fmt.Sprintf("encrypted %v", encrypted), func(t *testing.T) {
			s := newTestStore(t)
			kr := vault.New()
			s.SetKeyring(kr)
			pod, err := s.CreatePod(context.Background(), model.Pod{Slug: "p", DisplayName: "P", Encrypted: encrypted, EncryptedDEK: "sealed", AutoLockSeconds: 43200})
			if err != nil {
				t.Fatal(err)
			}
			if encrypted {
				kr.UnlockPodWithDEK(pod, []byte(strings.Repeat("k", 32)))
			}
			bot, other := mustCreateBot(t, s, pod.ID, "b"), mustCreateBot(t, s, pod.ID, "other")
			mustEnqueue(t, s, bot.ID, "ev", model.MailboxProcessing)
			ctx := model.WithTurnEvent(context.Background(), "ev")
			say := func(botID, role string, calls ...model.ToolCall) error {
				_, err := s.AppendMessage(ctx, model.Message{BotID: botID, Role: role, Content: "x", ToolCalls: calls, EndsEvents: []string{"none"}})
				return err
			}
			if err := say(bot.ID, "assistant", model.ToolCall{ID: "c1"}, model.ToolCall{ID: "c2"}); err != nil {
				t.Fatal(err)
			}
			if _, err := s.AppendMessage(ctx, model.Message{BotID: bot.ID, Role: "tool", ToolCallID: "c1", Content: "ok"}); err != nil {
				t.Fatal(err)
			}

			if n := len(setArchived(t, s, bot.ID, true).ArchiveNotes); n != 2 {
				t.Errorf("%d messages to show, want the answer for c2 and the note", n)
			}
			for _, archived := range []bool{true, false} {
				for _, id := range []string{bot.ID, other.ID} {
					if err := say(id, "assistant"); !errors.Is(err, model.ErrBotArchived) {
						t.Errorf("archived %v: the cut turn wrote to a log: %v", archived, err)
					}
					for _, req := range []string{"", "r"} {
						if _, err := s.EnqueueMailbox(ctx, model.MailboxEvent{BotID: id, RequestID: req}); !errors.Is(err, model.ErrBotArchived) {
							t.Errorf("archived %v: the cut turn queued an event (request %q): %v", archived, req, err)
						}
					}
				}
				setArchived(t, s, bot.ID, false)
			}
			log := logOf(t, s, bot.ID)
			if len(log) != 4 || log[2].ToolCallID != "c2" || log[2].Content != model.ArchivedToolResultContent || !strings.Contains(log[3].Content, "1 waiting event was") {
				t.Errorf("log = %+v, want the reply, two answers and the note", log)
			}
			if len(logOf(t, s, other.ID)) != 0 {
				t.Error("the other bot's log has something")
			}
		})
	}
}

// TestFinalAnswerEndsItsEvents: the answer and the end of its events are one step.
func TestFinalAnswerEndsItsEvents(t *testing.T) {
	ctx := context.Background()
	s := newTestStore(t)
	bot := mustCreateBot(t, s, mustCreatePod(t, s, "p").ID, "b")
	mustEnqueue(t, s, bot.ID, "e1", model.MailboxProcessing)
	mustEnqueue(t, s, bot.ID, "e2", model.MailboxProcessing)
	mustEnqueue(t, s, bot.ID, "e3", model.MailboxPending)
	if _, err := s.AppendMessage(ctx, model.Message{BotID: bot.ID, Role: "assistant", Content: "done", EndsEvents: []string{"e1", "e2", "e3"}}); err != nil {
		t.Fatal(err)
	}
	for id, want := range map[string]string{"e1": model.MailboxDone, "e2": model.MailboxDone, "e3": model.MailboxPending} {
		if got := mailboxStatus(t, s, id); got != want {
			t.Errorf("%s is %q, want %q", id, got, want)
		}
	}
}
