package store

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/EnigmaCurry/ratchet/internal/model"
	"github.com/EnigmaCurry/ratchet/internal/vault"
)

// tellFixture has a bot "b" that others wait for, in its own Pod and in another one.
type tellFixture struct {
	*testing.T
	s         *SQLiteStore
	kr        *vault.Vault
	pod, away model.Pod
	bot       model.Bot
}

func newTellFixture(t *testing.T, encrypted bool) *tellFixture {
	t.Helper()
	f := &tellFixture{T: t, s: newTestStore(t), kr: vault.New()}
	f.s.SetKeyring(f.kr)
	for i, slug := range []string{"home", "away"} {
		pod, err := f.s.CreatePod(context.Background(), model.Pod{Slug: slug, Encrypted: encrypted, EncryptedDEK: "sealed", AutoLockSeconds: 43200})
		if err != nil {
			t.Fatal(err)
		}
		if encrypted {
			f.kr.UnlockPodWithDEK(pod, []byte(strings.Repeat(fmt.Sprint(i), 32)))
		}
		if i == 0 {
			f.pod = pod
		} else {
			f.away = pod
		}
	}
	f.bot = mustCreateBot(t, f.s, f.pod.ID, "b")
	return f
}

// queue puts an event in the queue of a bot, with the fields of its payload.
func (f *tellFixture) queue(botID, eventType, status string, payload map[string]any) {
	f.Helper()
	raw, _ := json.Marshal(payload)
	hop := 3
	if status == model.MailboxPausedHopLimit { // the turn that sent it was at the limit
		hop = 4
	}
	if _, err := f.s.EnqueueMailbox(context.Background(), model.MailboxEvent{BotID: botID, EventType: eventType, Status: status, ChainID: "chain", HopCount: hop, Payload: raw}); err != nil {
		f.Fatal(err)
	}
}

func (f *tellFixture) task(parent model.Bot, origin, mode string, requester model.Bot) model.Bot {
	f.Helper()
	task, err := f.s.CreateTask(context.Background(), model.Bot{ParentBotID: parent.ID, TaskTitle: "TITLE", TaskOrigin: origin, TaskMode: mode,
		TaskRequesterBotID: requester.ID, TaskRequesterPodID: requester.PodID, TaskRequesterChainID: "chain-t", TaskRequesterHop: 2})
	if err != nil {
		f.Fatal(err)
	}
	return task
}

// told returns the notes about an archived bot in a log, and how many events wait there.
func (f *tellFixture) told(botID string) (notes []model.Message, events []model.MailboxEvent) {
	f.Helper()
	for _, m := range logOf(f.T, f.s, botID) {
		if strings.Contains(m.Content, "was archived before it was done") && m.EventType == model.EventSystemNotice {
			notes = append(notes, m)
		}
	}
	for {
		ev, err := f.s.ClaimNextMailbox(context.Background(), botID)
		if err != nil {
			f.Fatal(err)
		}
		if ev == nil {
			return notes, events
		}
		events = append(events, *ev)
	}
}

// TestArchiveTellsWhoWaits: whoever a dropped event came from, or was for, gets one note, in
// the log that asked, and an event that has it go on.
func TestArchiveTellsWhoWaits(t *testing.T) {
	for _, encrypted := range []bool{false, true} {
		for _, status := range []string{model.MailboxPending, model.MailboxProcessing, model.MailboxPausedHopLimit, model.MailboxPausedBudget} {
			t.Run(fmt.Sprintf("encrypted %v, %s", encrypted, status), func(t *testing.T) {
				f := newTellFixture(t, encrypted)
				peer, far := mustCreateBot(t, f.s, f.pod.ID, "peer"), mustCreateBot(t, f.s, f.away.ID, "far")
				asker, viaTask := mustCreateBot(t, f.s, f.pod.ID, "asker"), mustCreateBot(t, f.s, f.pod.ID, "via-task")
				waits, approval := mustCreateBot(t, f.s, f.pod.ID, "waits"), mustCreateBot(t, f.s, f.pod.ID, "approval")
				quiet := mustCreateBot(t, f.s, f.pod.ID, "quiet")
				askerTask, closedTask := mustCreateTask(t, f.s, asker, "asks"), mustCreateTask(t, f.s, viaTask, "asked")
				if _, err := f.s.CloseTask(context.Background(), closedTask.ID, ""); err != nil {
					t.Fatal(err)
				}
				f.queue(f.bot.ID, model.EventBotMessage, status, map[string]any{"content": "SECRET", "sender_bot_id": peer.ID})
				f.queue(f.bot.ID, model.EventBotMessage, status, map[string]any{"content": "SECRET 2", "sender_bot_id": peer.ID})
				f.queue(f.bot.ID, model.EventBotMessage, status, map[string]any{"sender_bot_id": far.ID})
				f.queue(f.bot.ID, model.EventBotMessage, status, map[string]any{"sender_bot_id": asker.ID, "sender_task_id": askerTask.ID})
				f.queue(f.bot.ID, model.EventBotMessage, status, map[string]any{"sender_bot_id": viaTask.ID, "sender_task_id": closedTask.ID})
				result, _ := json.Marshal(model.TaskEventPayload{Action: model.TaskActionCompleted, RequesterBotID: waits.ID})
				f.queue(f.bot.ID, model.EventTaskEvent, status, map[string]any{"content": string(result)})
				f.queue(f.bot.ID, model.EventBashApprovalResponse, status, map[string]any{"approval_requester": map[string]any{"bot_id": approval.ID, "chain_id": "chain", "hop": 3}})
				f.queue(f.bot.ID, model.EventBotMessage, status, map[string]any{"sender_bot_id": "gone"})
				f.queue(f.bot.ID, model.EventBotMessage, status, map[string]any{"sender_bot_id": f.bot.ID})
				f.queue(f.bot.ID, model.EventUserMessage, status, map[string]any{"content": "hello"})

				_, after, err := f.s.EditBot(context.Background(), f.bot.ID, func(model.Bot) (model.BotChange, error) {
					return model.BotChange{Archived: new(true), Name: new("b-archived-123456")}, nil
				})
				if err != nil {
					t.Fatal(err)
				}
				for id, address := range map[string]string{peer.ID: `"b"`, far.ID: `"home/b"`, askerTask.ID: `"b"`, viaTask.ID: `"b"`, waits.ID: `"b"`, approval.ID: `"b"`} {
					notes, events := f.told(id)
					if len(notes) != 1 || len(events) != 1 {
						t.Errorf("%d notes and %d events, want one of each", len(notes), len(events))
						continue
					}
					n := notes[0]
					if !strings.Contains(n.Content, "Bot "+address+" was archived") || strings.Contains(n.Content, "SECRET") || n.ChainID != "chain" || n.HopCount != 3 {
						t.Errorf("the note is %+v", n)
					}
					if !slices.ContainsFunc(after.ArchiveNotes, func(m model.Message) bool { return m.Seq == n.Seq && m.BotID == id }) {
						t.Error("the note is not among those to show")
					}
					var p struct {
						Content         string `json:"content"`
						AlreadyAppended bool   `json:"already_appended"`
						MessageSeq      int64  `json:"message_seq"`
					}
					if err := json.Unmarshal(events[0].Payload, &p); err != nil || p.Content != n.Content || !p.AlreadyAppended || p.MessageSeq != n.Seq || events[0].ChainID != "chain" || events[0].HopCount != 3 {
						t.Errorf("the event is %+v", events[0])
					}
				}
				for _, id := range []string{asker.ID, closedTask.ID, quiet.ID, f.bot.ID} {
					if notes, events := f.told(id); len(notes)+len(events) != 0 {
						t.Errorf("a bot that does not wait is told: %+v", notes)
					}
				}
				for table, column := range map[string]string{"messages": "content", "mailbox_events": "payload_json"} {
					n := countRows(t, f.s, `SELECT count(*) FROM `+table+` WHERE `+column+` LIKE '%was archived before%'`)
					if (n == 0) != encrypted {
						t.Errorf("%d notes in plain text in %s, encrypted Pods: %v", n, table, encrypted)
					}
				}
			})
		}
	}
}

// TestArchiveToldLater: who cannot be told is left alone, and does not keep the bot from
// being archived; one whose budget is used up is told, and goes on when it has some.
func TestArchiveToldLater(t *testing.T) {
	ctx := context.Background()
	f := newTellFixture(t, true)
	locked, archived := mustCreateBot(t, f.s, f.away.ID, "locked"), mustCreateBot(t, f.s, f.pod.ID, "archived")
	paused := mustCreateBot(t, f.s, f.pod.ID, "paused")
	setArchived(t, f.s, archived.ID, true)
	if err := f.s.UpsertBotBudgetPause(ctx, model.BotBudgetPause{BotID: paused.ID, PodID: f.pod.ID, PausedAt: time.Now()}); err != nil {
		t.Fatal(err)
	}
	for _, b := range []model.Bot{locked, archived, paused} {
		f.queue(f.bot.ID, model.EventBotMessage, model.MailboxPending, map[string]any{"sender_bot_id": b.ID})
	}
	f.kr.LockPod(f.away.ID)
	if got := setArchived(t, f.s, f.bot.ID, true); !got.Archived {
		t.Fatal("not archived")
	}
	if n := countRows(t, f.s, `SELECT count(*) FROM messages`); n != 2 {
		t.Errorf("%d messages, want the bot's own note and that of the paused one", n)
	}
	if notes, events := f.told(paused.ID); len(notes) != 1 || len(events) != 0 {
		t.Errorf("the paused one: %d notes, %d events that run", len(notes), len(events))
	}
	if evs, err := f.s.ListBudgetPausedMailbox(ctx, paused.ID); err != nil || len(evs) != 1 {
		t.Errorf("%d events wait for the budget, %v", len(evs), err)
	}
	// To unarchive tells nobody again.
	if n := len(setArchived(t, f.s, f.bot.ID, false).ArchiveNotes); n != 0 {
		t.Errorf("%d notes at unarchive", n)
	}
}

// TestArchiveClosesCutTasks: a one-off task that loses its events would wait for ever, so it
// is closed, and who asked for it told. A task that is the user's stays open, and so does
// one that lost nothing.
func TestArchiveClosesCutTasks(t *testing.T) {
	for _, encrypted := range []bool{false, true} {
		t.Run(fmt.Sprintf("encrypted %v", encrypted), func(t *testing.T) {
			ctx := context.Background()
			f := newTellFixture(t, encrypted)
			peer := mustCreateBot(t, f.s, f.pod.ID, "peer")
			cut := f.task(f.bot, model.TaskOriginBot, model.TaskModeOneOff, peer)
			users := f.task(f.bot, model.TaskOriginUser, model.TaskModeOpenEnded, model.Bot{})
			openEnded := f.task(f.bot, model.TaskOriginBot, model.TaskModeOpenEnded, mustCreateBot(t, f.s, f.pod.ID, "told-already"))
			idle := f.task(f.bot, model.TaskOriginBot, model.TaskModeOneOff, model.Bot{})
			closed := f.task(f.bot, model.TaskOriginBot, model.TaskModeOneOff, model.Bot{})
			if _, err := f.s.CloseTask(ctx, closed.ID, "ITS RESULT"); err != nil {
				t.Fatal(err)
			}
			before, err := f.s.GetBot(ctx, closed.ID)
			if err != nil {
				t.Fatal(err)
			}
			for _, task := range []model.Bot{cut, users, openEnded, closed} {
				f.queue(task.ID, model.EventBotMessage, model.MailboxPending, map[string]any{"content": "start", "sender_bot_id": ""})
			}
			timer, err := f.s.CreateSchedule(ctx, model.Schedule{BotID: cut.ID, Kind: "cron", Spec: "0 0 1 1 *", Prompt: "x", Enabled: true})
			if err != nil {
				t.Fatal(err)
			}
			setArchived(t, f.s, f.bot.ID, true)

			for _, task := range []model.Bot{users, openEnded, idle} {
				if got, _ := f.s.GetBot(ctx, task.ID); got.TaskStatus != model.TaskStatusOpen || got.TaskResult != "" {
					t.Errorf("task %d is %s", task.TaskSeq, got.TaskStatus)
				}
			}
			if got, _ := f.s.GetBot(ctx, closed.ID); got.TaskStatus != model.TaskStatusClosed || got.TaskResult != "ITS RESULT" || !got.TaskClosedAt.Equal(*before.TaskClosedAt) {
				t.Errorf("the task that was closed before is %s since %v: %q", got.TaskStatus, got.TaskClosedAt, got.TaskResult)
			}
			for _, id := range []string{closed.ID, f.bot.ID} {
				for _, m := range logOf(t, f.s, id) {
					if m.EventType == model.EventTaskEvent && strings.Contains(m.Content, closed.ID) {
						t.Errorf("it is closed again: %+v", m)
					}
				}
			}
			if got, _ := f.s.GetBot(ctx, cut.ID); got.TaskStatus != model.TaskStatusClosed || got.TaskClosedAt == nil || got.TaskResult != model.ArchivedTaskResult {
				t.Errorf("the cut task is %s since %v: %q", got.TaskStatus, got.TaskClosedAt, got.TaskResult)
			}
			if raw := botRow(t, f.s, cut.ID)["task_result"]; vault.IsEncryptedPodText(raw) != encrypted {
				t.Errorf("its result is stored as %q", raw)
			}
			if left, _ := f.s.ListSchedulesByBot(ctx, cut.ID); len(left) != 0 {
				t.Errorf("its timer is left: %+v", left)
			}
			for _, id := range []string{cut.ID, f.bot.ID} {
				log := logOf(t, f.s, id)
				if len(log) == 0 {
					t.Fatal("a log without a note")
				}
				last := log[len(log)-1]
				var p model.TaskEventPayload
				if err := json.Unmarshal([]byte(last.Content), &p); err != nil || last.EventType != model.EventTaskEvent || p.Action != model.TaskActionClosed ||
					p.TaskID != cut.ID || p.TaskTitle != "TITLE" || p.Summary != model.ArchivedTaskResult || !slices.Equal(p.CancelledTimers, []string{timer.ID}) {
					t.Errorf("the log ends with %+v", last)
				}
			}
			if notes, events := f.told(peer.ID); len(notes) != 1 || len(events) != 1 || notes[0].ChainID != "chain-t" || notes[0].HopCount != 2 {
				t.Errorf("who asked for the task: notes %+v, %d events", notes, len(events))
			}
			if n := countRows(t, f.s, `SELECT count(*) FROM mailbox_events WHERE status <> 'dropped' AND bot_id <> '`+peer.ID+`'`); n != 0 {
				t.Errorf("%d other events", n)
			}
		})
	}
}
