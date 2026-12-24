package store

import (
	"context"
	"database/sql"
	"time"

	"github.com/robfig/cron/v3"

	"github.com/EnigmaCurry/ratchet/internal/model"
	"github.com/EnigmaCurry/ratchet/internal/vault"
)

// botIsArchivedSQL is true for a bot that is archived, or a task whose parent is.
// It takes the bot's ID.
const botIsArchivedSQL = `EXISTS (SELECT 1 FROM bots b LEFT JOIN bots p ON p.id = b.parent_bot_id
	WHERE b.id = ? AND (b.archived = 1 OR p.archived = 1))`

// dropQueuedEvents marks every unfinished mailbox event of a bot and of its tasks
// as dropped, and puts a note with the count in the log of each that had any. It
// returns the notes. The request IDs of the events count as unseen again, so that
// what is sent once more after unarchiving runs.
//
// An event still being taken in (admitting) is dropped too but not counted: its
// message is not in the log yet. The one who takes it in finds it dropped, and
// writes the note.
func (s *SQLiteStore) dropQueuedEvents(ctx context.Context, tx *sql.Tx, bot model.Bot, podSlug string, encrypted bool) ([]model.Message, error) {
	ids, err := botAndTaskIDs(ctx, tx, bot.ID)
	if err != nil {
		return nil, err
	}
	var notes []model.Message
	for _, id := range ids {
		res, err := tx.ExecContext(ctx,
			`UPDATE mailbox_events SET status = ?, request_id = '' WHERE bot_id = ? AND status IN (?, ?, ?, ?)`,
			model.MailboxDropped, id,
			model.MailboxPending, model.MailboxProcessing, model.MailboxPausedHopLimit, model.MailboxPausedBudget)
		if err != nil {
			return nil, err
		}
		n, err := res.RowsAffected()
		if err != nil {
			return nil, err
		}
		if _, err := tx.ExecContext(ctx,
			`UPDATE mailbox_events SET status = ?, request_id = '' WHERE bot_id = ? AND status = ?`,
			model.MailboxDropped, id, model.MailboxAdmitting); err != nil {
			return nil, err
		}
		if n == 0 {
			continue
		}
		// Nothing is left for "resume hops" to resume.
		if _, err := tx.ExecContext(ctx, `UPDATE bots SET state = ? WHERE id = ? AND state = ?`,
			model.BotStateSleeping, id, model.BotStatePausedHops); err != nil {
			return nil, err
		}
		note, err := s.insertNote(ctx, tx, model.ArchiveDropNote(id, bot.PodID, podSlug, int(n), nowUTC()), encrypted)
		if err != nil {
			return nil, err
		}
		notes = append(notes, note)
	}
	return notes, nil
}

// skipMissedSchedules moves the schedules of a bot and of its tasks that came due
// while it was archived past now, so that unarchiving starts no turn: a cron
// schedule goes on with its next time, a one-shot timer is over. It puts a note with
// the counts in the log of each that had any, and returns the notes.
func (s *SQLiteStore) skipMissedSchedules(ctx context.Context, tx *sql.Tx, bot model.Bot, podSlug string, encrypted bool, now time.Time) ([]model.Message, error) {
	ids, err := botAndTaskIDs(ctx, tx, bot.ID)
	if err != nil {
		return nil, err
	}
	var notes []model.Message
	for _, id := range ids {
		missed, err := missedSchedules(ctx, tx, id, now)
		if err != nil {
			return nil, err
		}
		if len(missed) == 0 {
			continue
		}
		timers, repeating := 0, 0
		for _, sc := range missed {
			if sc.Kind == "cron" {
				if sched, perr := cron.ParseStandard(sc.Spec); perr == nil {
					if next := sched.Next(now); !next.IsZero() { // zero: it never comes, like February 30th
						if _, err := tx.ExecContext(ctx, `UPDATE schedules SET next_run_at = ? WHERE id = ?`, toNanos(next), sc.ID); err != nil {
							return nil, err
						}
						repeating++
						continue
					}
				}
			}
			if _, err := tx.ExecContext(ctx, `UPDATE schedules SET enabled = 0 WHERE id = ?`, sc.ID); err != nil {
				return nil, err
			}
			timers++
		}
		note, err := s.insertNote(ctx, tx, model.MissedSchedulesNote(id, bot.PodID, podSlug, timers, repeating, now), encrypted)
		if err != nil {
			return nil, err
		}
		notes = append(notes, note)
	}
	return notes, nil
}

func missedSchedules(ctx context.Context, tx *sql.Tx, botID string, now time.Time) ([]model.Schedule, error) {
	rows, err := tx.QueryContext(ctx,
		`SELECT id, kind, spec FROM schedules WHERE enabled = 1 AND next_run_at <= ? AND bot_id = ?`, toNanos(now), botID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var missed []model.Schedule
	for rows.Next() {
		var sc model.Schedule
		if err := rows.Scan(&sc.ID, &sc.Kind, &sc.Spec); err != nil {
			return nil, err
		}
		missed = append(missed, sc)
	}
	return missed, rows.Err()
}

// insertNote stores a note in tx, sealed if the Pod is encrypted.
func (s *SQLiteStore) insertNote(ctx context.Context, tx *sql.Tx, note model.Message, encrypted bool) (model.Message, error) {
	_, dek, err := s.resolveDEK(note.PodID, encrypted)
	if err != nil {
		return model.Message{}, err
	}
	defer vault.ZeroBytes(dek)
	return insertMessage(ctx, tx, note, encrypted, dek)
}

func botAndTaskIDs(ctx context.Context, tx *sql.Tx, botID string) ([]string, error) {
	rows, err := tx.QueryContext(ctx, `SELECT id FROM bots WHERE id = ? OR parent_bot_id = ? ORDER BY task_seq`, botID, botID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var ids []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		ids = append(ids, id)
	}
	return ids, rows.Err()
}
