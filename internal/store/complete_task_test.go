package store

import (
	"context"
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/EnigmaCurry/ratchet/internal/model"
	"github.com/EnigmaCurry/ratchet/internal/vault"
)

// TestCompleteTask: the task is closed, its schedules and its turn's event are over and
// the parent's event is queued; or, if the turn was dropped, nothing of it.
func TestCompleteTask(t *testing.T) {
	for _, dropped := range []bool{false, true} {
		t.Run(fmt.Sprintf("dropped %v", dropped), func(t *testing.T) {
			bothPods(t, func(t *testing.T, s *SQLiteStore, pod model.Pod) {
				ctx := context.Background()
				bot := mustCreateBot(t, s, pod.ID, "b")
				task := mustCreateTask(t, s, bot, "one")
				mustEnqueue(t, s, task.ID, "turn", model.MailboxProcessing)
				if _, err := s.CreateSchedule(ctx, model.Schedule{BotID: task.ID, Kind: "once", NextRunAt: time.Now().Add(time.Hour), Enabled: true}); err != nil {
					t.Fatal(err)
				}
				if dropped {
					setArchived(t, s, bot.ID, true)
					setArchived(t, s, bot.ID, false)
				}
				before := len(logOf(t, s, task.ID))
				completion := model.TaskCompletion{TaskID: task.ID, Result: "RESULT",
					Event: model.MailboxEvent{ID: "wake", BotID: bot.ID, PodID: pod.ID, EventType: model.EventTaskEvent, Status: model.MailboxPending, Payload: []byte(testPayload), CreatedAt: time.Now()},
					Messages: []model.Message{
						{BotID: task.ID, PodID: pod.ID, Role: "user", Content: "card", EndsEvents: []string{"turn"}},
						{BotID: bot.ID, PodID: pod.ID, Role: "user", Content: "told", OfEvent: "wake"},
					}}
				saved, err := s.CompleteTask(model.WithTurnEvent(ctx, "turn"), completion)
				got, gerr := s.GetBot(ctx, task.ID)
				if gerr != nil {
					t.Fatal(gerr)
				}
				schedules := countRows(t, s, `SELECT COUNT(*) FROM schedules`)
				if dropped {
					if !errors.Is(err, model.ErrBotArchived) || got.TaskStatus != model.TaskStatusOpen || got.TaskResult != "" || schedules != 1 ||
						len(logOf(t, s, task.ID)) != before || len(logOf(t, s, bot.ID)) != 0 || countRows(t, s, `SELECT COUNT(*) FROM mailbox_events`) != 1 {
						t.Errorf("err = %v, task = %+v, %d schedules; want ErrBotArchived and nothing changed", err, got, schedules)
					}
					return
				}
				if err != nil || len(saved) != 2 {
					t.Fatalf("CompleteTask = %+v, %v", saved, err)
				}
				if got.TaskStatus != model.TaskStatusClosed || got.TaskClosedAt == nil || got.TaskResult != "RESULT" || schedules != 0 || mailboxStatus(t, s, "turn") != model.MailboxDone {
					t.Errorf("task = %+v, %d schedules, turn %s", got, schedules, mailboxStatus(t, s, "turn"))
				}
				if log := logOf(t, s, bot.ID); len(log) != 1 || log[0].Content != "told" || log[0].Seq != saved[1].Seq {
					t.Errorf("the parent's log = %+v", log)
				}
				checkPayload(t, s, pod, bot.ID, saved[1].Seq)
				completion.Event.ID = "again"
				if _, err := s.CompleteTask(ctx, completion); err == nil || len(logOf(t, s, bot.ID)) != 1 {
					t.Errorf("completing a closed task: %v, want an error and nothing stored", err)
				}
			})
		})
	}
}

// TestCompleteTaskStoresSealed: of an encrypted Pod, the result, the messages and the
// parent's event are sealed in the database and read back as they were. The event is
// one that waits for "resume hops": its message is not stored yet, so nothing has
// rewritten its payload. The tool's answer keeps the ID of its call.
func TestCompleteTaskStoresSealed(t *testing.T) {
	bothPods(t, func(t *testing.T, s *SQLiteStore, pod model.Pod) {
		ctx := context.Background()
		bot := mustCreateBot(t, s, pod.ID, "b")
		task := mustCreateTask(t, s, bot, "one")
		if _, err := s.CompleteTask(ctx, model.TaskCompletion{TaskID: task.ID, Result: "RESULT",
			Event:    model.MailboxEvent{ID: "wake", BotID: bot.ID, PodID: pod.ID, EventType: model.EventTaskEvent, Status: model.MailboxPausedHopLimit, Payload: []byte(testPayload), CreatedAt: time.Now()},
			Messages: []model.Message{{BotID: task.ID, PodID: pod.ID, Role: "tool", Content: "answer", ToolCallID: "call-1"}},
		}); err != nil {
			t.Fatal(err)
		}
		for what, query := range map[string]string{
			"result": `SELECT task_result FROM bots WHERE kind = 'task'`,
			"event":  `SELECT payload_json FROM mailbox_events`,
			"answer": `SELECT content FROM messages`,
		} {
			var raw string
			if err := s.db.QueryRow(query).Scan(&raw); err != nil {
				t.Fatal(err)
			}
			if vault.IsEncryptedPodText(raw) != pod.Encrypted {
				t.Errorf("the %s is stored as %q, encrypted Pod: %v", what, raw, pod.Encrypted)
			}
		}
		if got, err := s.GetBot(ctx, task.ID); err != nil || got.TaskResult != "RESULT" {
			t.Errorf("result read back: %q, %v", got.TaskResult, err)
		}
		if evs, err := s.ListPausedMailbox(ctx, bot.ID); err != nil || len(evs) != 1 || string(evs[0].Payload) != testPayload {
			t.Errorf("event read back: %+v, %v", evs, err)
		}
		if log := logOf(t, s, task.ID); len(log) != 1 || log[0].Content != "answer" || log[0].ToolCallID != "call-1" {
			t.Errorf("answer read back: %+v", log)
		}
	})
}
