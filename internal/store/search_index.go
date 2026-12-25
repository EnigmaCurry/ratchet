package store

import (
	"context"
	"database/sql"
	"fmt"
	"log"
)

// searchTriggers keep messages_fts in step with messages, and plaintext of encrypted
// Pods out of it. The SQL is the text that SQLite keeps in sqlite_master, by which
// syncSearchTriggers knows a trigger from another version of Ratchet.
var searchTriggers = []struct{ name, sql string }{
	{"messages_ai", `CREATE TRIGGER messages_ai AFTER INSERT ON messages
	WHEN new.content NOT LIKE 'enc:v1:%' AND COALESCE((SELECT encrypted FROM pods WHERE id = new.pod_id), 0) = 0
	BEGIN
		INSERT INTO messages_fts(rowid, content, bot_id, seq)
		VALUES (new.seq, new.content, new.bot_id, new.seq);
	END`},

	{"messages_ad", `CREATE TRIGGER messages_ad AFTER DELETE ON messages BEGIN
		DELETE FROM messages_fts WHERE rowid = old.seq;
	END`},

	{"messages_au", `CREATE TRIGGER messages_au AFTER UPDATE ON messages BEGIN
		DELETE FROM messages_fts WHERE rowid = old.seq;
		INSERT INTO messages_fts(rowid, content, bot_id, seq)
		SELECT new.seq, new.content, new.bot_id, new.seq
		WHERE new.content NOT LIKE 'enc:v1:%' AND COALESCE((SELECT encrypted FROM pods WHERE id = new.pod_id), 0) = 0;
	END`},
}

// syncSearchTriggers makes the search triggers as searchTriggers has them. Those that
// are so already are not touched, and others are replaced in one transaction: whoever
// writes a message meanwhile, in this process or another, does so with the old
// triggers or with the new ones, never without any.
func (s *SQLiteStore) syncSearchTriggers(ctx context.Context) error {
	if ok, err := searchTriggersInSync(ctx, s.db); ok || err != nil {
		return err
	}
	return s.inTx(ctx, func(tx *sql.Tx) error {
		if ok, err := searchTriggersInSync(ctx, tx); ok || err != nil {
			return err // another process was faster
		}
		for _, t := range searchTriggers {
			if _, err := tx.ExecContext(ctx, `DROP TRIGGER IF EXISTS `+t.name); err != nil {
				return err
			}
			if _, err := tx.ExecContext(ctx, t.sql); err != nil {
				return err
			}
		}
		return nil
	})
}

func searchTriggersInSync(ctx context.Context, db interface {
	QueryRowContext(context.Context, string, ...any) *sql.Row
}) (bool, error) {
	for _, t := range searchTriggers {
		var same bool
		if err := db.QueryRowContext(ctx, `SELECT EXISTS (SELECT 1 FROM sqlite_master WHERE type = 'trigger' AND name = ? AND sql = ?)`, t.name, t.sql).Scan(&same); err != nil || !same {
			return false, err
		}
	}
	return true, nil
}

// repairBatch and repairBatchBytes bound what one statement of repairSearchIndex writes,
// and so how long it keeps a running server from writing. A single message may be larger.
const (
	repairBatch      = 500
	repairBatchBytes = 1 << 20
)

// The rows that repairSearchIndex adds and removes. messages_fts_docsize is FTS5's own
// table with one small row for each in the index; to look there is much faster than in
// messages_fts, which reads the text as well. A message is encrypted by its own Pod or by
// its bot's: the triggers go by the first, and migrate scrubs by both. The left-over
// messages of a deleted bot stay out: no search returns them.
const (
	unindexedMessages = `m.pod_id IN (SELECT id FROM pods WHERE encrypted = 0)
		AND m.bot_id IN (SELECT b.id FROM bots b WHERE b.pod_id NOT IN (SELECT id FROM pods WHERE encrypted = 1))
		AND NOT EXISTS (SELECT 1 FROM messages_fts_docsize d WHERE d.id = m.seq)
		AND m.content NOT LIKE 'enc:v1:%'`
	indexedWithoutMessage = `NOT EXISTS (SELECT 1 FROM messages m WHERE m.seq = d.id AND m.bot_id IN (SELECT id FROM bots))`

	// Their row numbers and sizes, for repairBatchEnd.
	findUnindexed             = `SELECT m.seq, octet_length(m.content) FROM messages m WHERE m.seq > ? AND ` + unindexedMessages + ` ORDER BY m.seq LIMIT ?`
	findIndexedWithoutMessage = `SELECT d.id, (SELECT octet_length(f.content) FROM messages_fts f WHERE f.rowid = d.id)
		FROM messages_fts_docsize d WHERE d.id > ? AND ` + indexedWithoutMessage + ` ORDER BY d.id LIMIT ?`
)

// repairSearchIndex puts the messages into the search index that are missing there, and
// takes those out that were deleted, or whose bot was: up to backlog #215 every Open dropped the triggers
// for a moment, and what a running server wrote then was not followed. It only writes if
// there is something to repair. It returns how many it added and removed.
func (s *SQLiteStore) repairSearchIndex(ctx context.Context) (added, removed int64, err error) {
	each := func(find, fix string) (n int64, err error) {
		for after := int64(-1); ; {
			last, err := s.repairBatchEnd(ctx, find, after)
			if err != nil || last == after {
				return n, err
			}
			res, err := s.db.ExecContext(ctx, fix, after, last)
			if err != nil {
				return n, err
			}
			k, _ := res.RowsAffected()
			n, after = n+k, last
		}
	}
	if added, err = each(findUnindexed,
		`INSERT INTO messages_fts(rowid, content, bot_id, seq)
		 SELECT m.seq, m.content, m.bot_id, m.seq FROM messages m WHERE m.seq > ? AND m.seq <= ? AND `+unindexedMessages); err != nil {
		return added, 0, fmt.Errorf("add missing messages: %w", err)
	}
	if removed, err = each(findIndexedWithoutMessage,
		`DELETE FROM messages_fts WHERE rowid IN (SELECT d.id FROM messages_fts_docsize d WHERE d.id > ? AND d.id <= ? AND `+indexedWithoutMessage+`)`); err != nil {
		return added, removed, fmt.Errorf("remove deleted messages: %w", err)
	}
	if added+removed > 0 {
		log.Printf("ratchet: message search index repaired: %d missing message(s) added, %d deleted one(s) removed", added, removed)
	}
	return added, removed, nil
}

// repairBatchEnd returns the last row of the batch that begins after the row after, or
// after itself if there is none. find gives the rows and their sizes in order, and is
// read only as far as the batch goes.
func (s *SQLiteStore) repairBatchEnd(ctx context.Context, find string, after int64) (int64, error) {
	rows, err := s.db.QueryContext(ctx, find, after, repairBatch)
	if err != nil {
		return 0, err
	}
	defer rows.Close()
	last, total := after, int64(0)
	for total < repairBatchBytes && rows.Next() {
		var id int64
		var size sql.NullInt64
		if err := rows.Scan(&id, &size); err != nil {
			return 0, err
		}
		if total += size.Int64; total > repairBatchBytes && last != after {
			break // it begins the next batch
		}
		last = id
	}
	return last, rows.Err()
}
