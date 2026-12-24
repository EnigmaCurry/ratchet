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
	conn, err := s.db.Conn(ctx)
	if err != nil {
		return err
	}
	defer conn.Close()
	// IMMEDIATE: a transaction that begins by reading is refused at its first write
	// if someone else has written meanwhile.
	if _, err := conn.ExecContext(ctx, `BEGIN IMMEDIATE`); err != nil {
		return err
	}
	err = func() error {
		if ok, err := searchTriggersInSync(ctx, conn); ok || err != nil {
			return err // another process was faster
		}
		for _, t := range searchTriggers {
			if _, err := conn.ExecContext(ctx, `DROP TRIGGER IF EXISTS `+t.name); err != nil {
				return err
			}
			if _, err := conn.ExecContext(ctx, t.sql); err != nil {
				return err
			}
		}
		_, err := conn.ExecContext(ctx, `COMMIT`)
		return err
	}()
	// After a COMMIT there is nothing to roll back, and this only says so.
	_, _ = conn.ExecContext(context.WithoutCancel(ctx), `ROLLBACK`)
	return err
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

// repairBatch bounds how many messages one statement of repairSearchIndex writes, and
// so how long it keeps a running server from writing.
const repairBatch = 500

// The rows that repairSearchIndex adds and removes. messages_fts_docsize is FTS5's own
// table with one small row for each in the index; to look there is much faster than in
// messages_fts, which reads the text as well.
const (
	unindexedMessages = `m.pod_id IN (SELECT id FROM pods WHERE encrypted = 0)
		AND NOT EXISTS (SELECT 1 FROM messages_fts_docsize d WHERE d.id = m.seq)
		AND m.content NOT LIKE 'enc:v1:%'`
	indexedWithoutMessage = `NOT EXISTS (SELECT 1 FROM messages m WHERE m.seq = d.id)`
)

// repairSearchIndex puts the messages into the search index that are missing there, and
// takes those out that were deleted: up to backlog #215 every Open dropped the triggers
// for a moment, and what a running server wrote then was not followed. It only writes if
// there is something to repair. It returns how many it added and removed.
func (s *SQLiteStore) repairSearchIndex(ctx context.Context) (added, removed int64, err error) {
	each := func(find, fix string) (n int64, err error) {
		for after := int64(-1); ; {
			var last sql.NullInt64
			if err := s.db.QueryRowContext(ctx, find, after, repairBatch).Scan(&last); err != nil || !last.Valid {
				return n, err
			}
			res, err := s.db.ExecContext(ctx, fix, after, last.Int64)
			if err != nil {
				return n, err
			}
			k, _ := res.RowsAffected()
			n, after = n+k, last.Int64
		}
	}
	if added, err = each(
		`SELECT max(seq) FROM (SELECT m.seq FROM messages m WHERE m.seq > ? AND `+unindexedMessages+` ORDER BY m.seq LIMIT ?)`,
		`INSERT INTO messages_fts(rowid, content, bot_id, seq)
		 SELECT m.seq, m.content, m.bot_id, m.seq FROM messages m WHERE m.seq > ? AND m.seq <= ? AND `+unindexedMessages); err != nil {
		return added, 0, fmt.Errorf("add missing messages: %w", err)
	}
	if removed, err = each(
		`SELECT max(id) FROM (SELECT d.id FROM messages_fts_docsize d WHERE d.id > ? AND `+indexedWithoutMessage+` ORDER BY d.id LIMIT ?)`,
		`DELETE FROM messages_fts WHERE rowid IN (SELECT d.id FROM messages_fts_docsize d WHERE d.id > ? AND d.id <= ? AND `+indexedWithoutMessage+`)`); err != nil {
		return added, removed, fmt.Errorf("remove deleted messages: %w", err)
	}
	if added+removed > 0 {
		log.Printf("ratchet: message search index repaired: %d missing message(s) added, %d deleted one(s) removed", added, removed)
	}
	return added, removed, nil
}
