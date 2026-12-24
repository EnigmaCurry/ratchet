package store

import (
	"context"
	"database/sql"

	"github.com/EnigmaCurry/ratchet/internal/model"
	"github.com/EnigmaCurry/ratchet/internal/vault"
)

// botIsArchivedSQL is true for a bot that is archived, or a task whose parent is.
// It takes the bot's ID.
const botIsArchivedSQL = `EXISTS (SELECT 1 FROM bots b LEFT JOIN bots p ON p.id = b.parent_bot_id
	WHERE b.id = ? AND (b.archived = 1 OR p.archived = 1))`

// dropQueuedEvents marks every unfinished mailbox event of a bot and of its tasks
// as dropped, and puts a note with the count in the log of each that had any. It
// returns the notes.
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
			`UPDATE mailbox_events SET status = ? WHERE bot_id = ? AND status IN (?, ?, ?, ?)`,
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
			`UPDATE mailbox_events SET status = ? WHERE bot_id = ? AND status = ?`,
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
		_, dek, err := s.resolveDEK(bot.PodID, encrypted)
		if err != nil {
			return nil, err
		}
		note, err := insertMessage(ctx, tx, model.ArchiveDropNote(id, bot.PodID, podSlug, int(n), nowUTC()), encrypted, dek)
		vault.ZeroBytes(dek)
		if err != nil {
			return nil, err
		}
		notes = append(notes, note)
	}
	return notes, nil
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
