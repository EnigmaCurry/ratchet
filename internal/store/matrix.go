package store

import (
	"context"
	"database/sql"
	"log"
	"strings"
	"time"

	"github.com/EnigmaCurry/ratchet/internal/model"
)

func canonicalMXID(mxid string) string {
	return strings.ToLower(strings.TrimSpace(mxid))
}

func matrixNotFound(err error) error {
	if err == sql.ErrNoRows {
		return ErrNotFound
	}
	return err
}

// GetMatrixLink returns userID's verified Matrix account, or ErrNotFound.
func (s *SQLiteStore) GetMatrixLink(ctx context.Context, userID string) (model.MatrixLink, error) {
	l := model.MatrixLink{UserID: userID}
	var at int64
	err := s.db.QueryRowContext(ctx, `SELECT mxid, dm_room_id, verified_at FROM matrix_links WHERE user_id = ?`, userID).Scan(&l.MXID, &l.DMRoomID, &at)
	l.VerifiedAt = fromNanos(at)
	return l, matrixNotFound(err)
}

// MatrixIDLinkedTo returns the user a Matrix account is linked to, or "".
func (s *SQLiteStore) MatrixIDLinkedTo(ctx context.Context, mxid string) (string, error) {
	var user string
	err := s.db.QueryRowContext(ctx, `SELECT user_id FROM matrix_links WHERE LOWER(mxid) = LOWER(?)`, mxid).Scan(&user)
	if err == sql.ErrNoRows {
		return "", nil
	}
	return user, err
}

// GetMatrixLinkCode returns userID's pending link request, or ErrNotFound.
func (s *SQLiteStore) GetMatrixLinkCode(ctx context.Context, userID string) (model.MatrixLinkCode, error) {
	c := model.MatrixLinkCode{UserID: userID}
	var exp int64
	err := s.db.QueryRowContext(ctx, `SELECT mxid, dm_room_id, code_hash, attempts, expires_at FROM matrix_link_codes WHERE user_id = ?`, userID).
		Scan(&c.MXID, &c.DMRoomID, &c.CodeHash, &c.Attempts, &exp)
	c.ExpiresAt = fromNanos(exp)
	return c, matrixNotFound(err)
}

// PutMatrixLinkCode stores a pending link request, replacing any earlier one.
func (s *SQLiteStore) PutMatrixLinkCode(ctx context.Context, c model.MatrixLinkCode) error {
	_, err := s.db.ExecContext(ctx,
		`INSERT OR REPLACE INTO matrix_link_codes (user_id, mxid, dm_room_id, code_hash, attempts, expires_at) VALUES (?,?,?,?,0,?)`,
		c.UserID, canonicalMXID(c.MXID), c.DMRoomID, c.CodeHash, toNanos(c.ExpiresAt))
	return err
}

// CountMatrixLinkAttempt records one guess at userID's code, and reports false
// once maxAttempts guesses have been made. It counts before the guess is
// compared, so parallel requests cannot exceed the limit.
func (s *SQLiteStore) CountMatrixLinkAttempt(ctx context.Context, userID string, maxAttempts int) (bool, error) {
	res, err := s.db.ExecContext(ctx, `UPDATE matrix_link_codes SET attempts = attempts + 1 WHERE user_id = ? AND attempts < ?`, userID, maxAttempts)
	if err != nil {
		return false, err
	}
	n, err := res.RowsAffected()
	return n == 1, err
}

// DeleteMatrixLinkCode drops userID's pending request. leaveRoom also queues
// its direct room for cleanup.
func (s *SQLiteStore) DeleteMatrixLinkCode(ctx context.Context, userID string, leaveRoom bool) error {
	return s.inTx(ctx, func(tx *sql.Tx) error {
		if leaveRoom {
			if _, err := tx.ExecContext(ctx,
				`INSERT OR IGNORE INTO matrix_cleanup (room_id, kind, ref_id, mxid)
				 SELECT dm_room_id, 'dm', user_id, mxid FROM matrix_link_codes WHERE user_id = ? AND dm_room_id != ''`, userID); err != nil {
				return err
			}
		}
		_, err := tx.ExecContext(ctx, `DELETE FROM matrix_link_codes WHERE user_id = ?`, userID)
		return err
	})
}

// CompleteMatrixLink turns a verified code into a link. It fails when the
// Matrix account is already linked to someone else.
func (s *SQLiteStore) CompleteMatrixLink(ctx context.Context, l model.MatrixLink) error {
	mxid := canonicalMXID(l.MXID)
	return s.inTx(ctx, func(tx *sql.Tx) error {
		if _, err := tx.ExecContext(ctx, `INSERT INTO matrix_links (user_id, mxid, dm_room_id, verified_at) VALUES (?,?,?,?)`,
			l.UserID, mxid, l.DMRoomID, toNanos(l.VerifiedAt)); err != nil {
			return err
		}
		_, err := tx.ExecContext(ctx, `DELETE FROM matrix_link_codes WHERE user_id = ?`, l.UserID)
		return err
	})
}

// DeleteMatrixLink unlinks userID's Matrix account and switches bridging off
// for every Pod they own, so linking another account never resumes silently.
func (s *SQLiteStore) DeleteMatrixLink(ctx context.Context, userID string) error {
	return s.inTx(ctx, func(tx *sql.Tx) error {
		for _, q := range []string{
			`UPDATE matrix_rooms SET state = 'idle' WHERE state IN ('active','left') AND bot_id IN
			   (SELECT b.id FROM bots b JOIN pods p ON p.id = b.pod_id WHERE p.owner_user_id = ?)`,
			`UPDATE matrix_pods SET enabled = 0, last_error = '' WHERE pod_id IN (SELECT id FROM pods WHERE owner_user_id = ?)`,
			`INSERT OR IGNORE INTO matrix_cleanup (room_id, kind, ref_id, mxid)
			   SELECT dm_room_id, 'dm', user_id, mxid FROM matrix_links WHERE user_id = ? AND dm_room_id != ''`,
			`DELETE FROM matrix_links WHERE user_id = ?`,
		} {
			if _, err := tx.ExecContext(ctx, q, userID); err != nil {
				return err
			}
		}
		return nil
	})
}

const matrixPodCols = `SELECT pod_id, enabled, space_room_id, mxid, synced_name, last_error FROM matrix_pods `

func scanMatrixPod(sc rowScanner) (model.MatrixPod, error) {
	var p model.MatrixPod
	var enabled int
	err := sc.Scan(&p.PodID, &enabled, &p.SpaceRoomID, &p.MXID, &p.SyncedName, &p.LastError)
	p.Enabled = enabled != 0
	return p, err
}

// GetMatrixPod returns a Pod's bridge settings. A Pod that never opted in
// yields a disabled record, not an error.
func (s *SQLiteStore) GetMatrixPod(ctx context.Context, podID string) (model.MatrixPod, error) {
	p, err := scanMatrixPod(s.db.QueryRowContext(ctx, matrixPodCols+`WHERE pod_id = ?`, podID))
	if err == sql.ErrNoRows {
		return model.MatrixPod{PodID: podID}, nil
	}
	return p, err
}

// ListEnabledMatrixPods returns every opted-in Pod.
func (s *SQLiteStore) ListEnabledMatrixPods(ctx context.Context) ([]model.MatrixPod, error) {
	rows, err := s.db.QueryContext(ctx, matrixPodCols+`WHERE enabled = 1 ORDER BY pod_id`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []model.MatrixPod
	for rows.Next() {
		p, err := scanMatrixPod(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, p)
	}
	return out, rows.Err()
}

// SetMatrixPodEnabled opts a Pod in or out. Opting out stops its rooms in the
// same transaction. Encrypted Pods are never enabled: ErrNotFound.
func (s *SQLiteStore) SetMatrixPodEnabled(ctx context.Context, podID string, enabled bool) error {
	return s.inTx(ctx, func(tx *sql.Tx) error {
		if enabled {
			res, err := tx.ExecContext(ctx,
				`INSERT INTO matrix_pods (pod_id, enabled) SELECT id, 1 FROM pods WHERE id = ? AND encrypted = 0
				 ON CONFLICT(pod_id) DO UPDATE SET enabled = 1, last_error = ''`, podID)
			if err != nil {
				return err
			}
			if n, _ := res.RowsAffected(); n == 0 {
				return ErrNotFound
			}
			return nil
		}
		if _, err := tx.ExecContext(ctx, `UPDATE matrix_pods SET enabled = 0, last_error = '' WHERE pod_id = ?`, podID); err != nil {
			return err
		}
		_, err := tx.ExecContext(ctx,
			`UPDATE matrix_rooms SET state = 'idle', last_error = '' WHERE state IN ('active','left') AND bot_id IN (SELECT id FROM bots WHERE pod_id = ?)`, podID)
		return err
	})
}

// SetMatrixPodSpace records a Pod's Space and who was invited to it. If the
// bridge was removed from the Pod meanwhile, it queues the Space for cleanup
// and returns ErrNotFound.
func (s *SQLiteStore) SetMatrixPodSpace(ctx context.Context, podID, roomID, mxid string) error {
	mxid = canonicalMXID(mxid)
	return s.saveMatrixRoomID(ctx, model.MatrixCleanup{RoomID: roomID, Kind: model.MatrixCleanupPod, RefID: podID, MXID: mxid},
		`UPDATE matrix_pods SET space_room_id = ?1, mxid = ?2 WHERE pod_id = ?3
		   AND NOT EXISTS (SELECT 1 FROM matrix_cleanup WHERE room_id = ?1)`, roomID, mxid, podID)
}

// saveMatrixRoomID runs a statement that records a new room. If the statement
// matches nothing, the room is unwanted: it is queued for cleanup instead, so
// it is never left behind or adopted while being left.
func (s *SQLiteStore) saveMatrixRoomID(ctx context.Context, c model.MatrixCleanup, query string, args ...any) error {
	saved := false
	err := s.inTx(ctx, func(tx *sql.Tx) error {
		res, err := tx.ExecContext(ctx, query, args...)
		if err != nil {
			return err
		}
		if n, _ := res.RowsAffected(); n > 0 {
			saved = true
			return nil
		}
		_, err = tx.ExecContext(ctx, `INSERT OR IGNORE INTO matrix_cleanup (room_id, kind, ref_id, mxid) VALUES (?,?,?,?)`, c.RoomID, c.Kind, c.RefID, c.MXID)
		return err
	})
	if err == nil && !saved {
		return ErrNotFound
	}
	return err
}

// SetMatrixPodSynced records the Pod name last sent to the homeserver.
func (s *SQLiteStore) SetMatrixPodSynced(ctx context.Context, podID, name string) error {
	_, err := s.db.ExecContext(ctx, `UPDATE matrix_pods SET synced_name = ? WHERE pod_id = ?`, name, podID)
	return err
}

// SetMatrixPodError records (or with "" clears) a Pod's provisioning error.
func (s *SQLiteStore) SetMatrixPodError(ctx context.Context, podID, msg string) error {
	_, err := s.db.ExecContext(ctx, `UPDATE matrix_pods SET last_error = ? WHERE pod_id = ? AND last_error != ?`, msg, podID, msg)
	return err
}

// RemoveMatrixPod forgets a Pod's rooms and Space. Triggers queue each one for
// cleanup.
func (s *SQLiteStore) RemoveMatrixPod(ctx context.Context, podID string) error {
	return s.inTx(ctx, func(tx *sql.Tx) error {
		if _, err := tx.ExecContext(ctx, `DELETE FROM matrix_rooms WHERE bot_id IN (SELECT id FROM bots WHERE pod_id = ?)`, podID); err != nil {
			return err
		}
		_, err := tx.ExecContext(ctx, `DELETE FROM matrix_pods WHERE pod_id = ?`, podID)
		return err
	})
}

const matrixRoomCols = `SELECT r.bot_id, r.room_id, r.mxid, r.state, r.bridge_from, r.last_bridged_seq, r.synced_name, r.synced_avatar, r.last_error FROM matrix_rooms r `

func scanMatrixRoom(sc rowScanner) (model.MatrixRoom, error) {
	var r model.MatrixRoom
	var from int64
	err := sc.Scan(&r.BotID, &r.RoomID, &r.MXID, &r.State, &from, &r.LastBridgedSeq, &r.SyncedName, &r.SyncedAvatar, &r.LastError)
	r.BridgeFrom = fromNanos(from)
	return r, err
}

// GetMatrixRoom returns a bot's room, or ErrNotFound.
func (s *SQLiteStore) GetMatrixRoom(ctx context.Context, botID string) (model.MatrixRoom, error) {
	r, err := scanMatrixRoom(s.db.QueryRowContext(ctx, matrixRoomCols+`WHERE r.bot_id = ?`, botID))
	return r, matrixNotFound(err)
}

// GetMatrixRoomByID returns the bot room with a Matrix room ID, or ErrNotFound.
func (s *SQLiteStore) GetMatrixRoomByID(ctx context.Context, roomID string) (model.MatrixRoom, error) {
	r, err := scanMatrixRoom(s.db.QueryRowContext(ctx, matrixRoomCols+`WHERE r.room_id = ?`, roomID))
	return r, matrixNotFound(err)
}

// ListMatrixRooms returns a Pod's bot rooms, or every room when podID is "".
func (s *SQLiteStore) ListMatrixRooms(ctx context.Context, podID string) ([]model.MatrixRoom, error) {
	rows, err := s.db.QueryContext(ctx, matrixRoomCols+`JOIN bots b ON b.id = r.bot_id WHERE ? = '' OR b.pod_id = ? ORDER BY r.bot_id`, podID, podID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []model.MatrixRoom
	for rows.Next() {
		r, err := scanMatrixRoom(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

// CreateMatrixRoom records a bot's new room.
func (s *SQLiteStore) CreateMatrixRoom(ctx context.Context, r model.MatrixRoom) error {
	from := r.BridgeFrom
	if from.IsZero() {
		from = nowUTC()
	}
	mxid := canonicalMXID(r.MXID)
	return s.saveMatrixRoomID(ctx, model.MatrixCleanup{RoomID: r.RoomID, Kind: model.MatrixCleanupBot, RefID: r.BotID, MXID: mxid},
		`INSERT INTO matrix_rooms (bot_id, room_id, mxid, state, bridge_from, last_error)
		 SELECT b.id, ?2, ?3, ?4, ?5, ?6 FROM bots b JOIN matrix_pods mp ON mp.pod_id = b.pod_id
		 WHERE b.id = ?1 AND NOT EXISTS (SELECT 1 FROM matrix_cleanup WHERE room_id = ?2)`,
		r.BotID, r.RoomID, mxid, r.State, toNanos(from), r.LastError)
}

// ResumeMatrixRoom starts bridging a room from now on: Matrix events before
// from, and Ratchet messages that already exist, are skipped. It does nothing
// (and returns false) if the Pod has been switched off, the owner disabled or
// unlinked, the bot archived, or the linked MXID changed in the meantime.
func (s *SQLiteStore) ResumeMatrixRoom(ctx context.Context, botID string, from time.Time) (bool, error) {
	res, err := s.db.ExecContext(ctx,
		`UPDATE matrix_rooms SET state = 'active', last_error = '', bridge_from = ?,
		   last_bridged_seq = (SELECT COALESCE(MAX(seq), 0) FROM messages)
		 WHERE bot_id = ? AND state != 'unusable' AND mxid != '' AND EXISTS
		   (SELECT 1 FROM bots b
		    JOIN matrix_pods mp ON mp.pod_id = b.pod_id
		    JOIN pods p ON p.id = b.pod_id
		    JOIN users u ON u.id = p.owner_user_id
		    JOIN matrix_links ml ON ml.user_id = p.owner_user_id
		    WHERE b.id = matrix_rooms.bot_id
		      AND b.archived = 0
		      AND mp.enabled = 1
		      AND p.encrypted = 0
		      AND u.disabled = 0
		      AND ml.mxid = matrix_rooms.mxid)`,
		toNanos(from), botID)
	if err != nil {
		return false, err
	}
	n, err := res.RowsAffected()
	return n == 1, err
}

// SetMatrixRoomState moves a room to state if it is currently in from.
func (s *SQLiteStore) SetMatrixRoomState(ctx context.Context, botID, from, state string) (bool, error) {
	res, err := s.db.ExecContext(ctx, `UPDATE matrix_rooms SET state = ? WHERE bot_id = ? AND state = ?`, state, botID, from)
	if err != nil {
		return false, err
	}
	n, err := res.RowsAffected()
	return n == 1, err
}

// SetMatrixRoomMXID records the account invited to a room.
func (s *SQLiteStore) SetMatrixRoomMXID(ctx context.Context, botID, mxid string) error {
	_, err := s.db.ExecContext(ctx, `UPDATE matrix_rooms SET mxid = ? WHERE bot_id = ?`, canonicalMXID(mxid), botID)
	return err
}

// SetMatrixRoomSynced records the profile last sent to the homeserver.
func (s *SQLiteStore) SetMatrixRoomSynced(ctx context.Context, botID, name, avatar string) error {
	_, err := s.db.ExecContext(ctx, `UPDATE matrix_rooms SET synced_name = ?, synced_avatar = ? WHERE bot_id = ?`, name, avatar, botID)
	return err
}

// SetMatrixRoomError records (or with "" clears) a room's delivery error.
func (s *SQLiteStore) SetMatrixRoomError(ctx context.Context, botID, msg string) error {
	_, err := s.db.ExecContext(ctx, `UPDATE matrix_rooms SET last_error = ? WHERE bot_id = ? AND last_error != ?`, msg, botID, msg)
	return err
}

// AdvanceMatrixCursor records that every message up to seq has been posted.
func (s *SQLiteStore) AdvanceMatrixCursor(ctx context.Context, botID string, seq int64) error {
	_, err := s.db.ExecContext(ctx, `UPDATE matrix_rooms SET last_bridged_seq = ? WHERE bot_id = ? AND last_bridged_seq < ?`, seq, botID, seq)
	return err
}

// SuspendMatrixRooms marks every active room idle. Ratchet calls it when it
// starts with the bridge switched off, so switching it back on later resumes
// from that moment, while an ordinary restart catches up.
func (s *SQLiteStore) SuspendMatrixRooms(ctx context.Context) error {
	_, err := s.db.ExecContext(ctx, `UPDATE matrix_rooms SET state = 'idle' WHERE state = 'active'`)
	return err
}

// ListMatrixCleanup returns the rooms the bridge still has to leave.
func (s *SQLiteStore) ListMatrixCleanup(ctx context.Context) ([]model.MatrixCleanup, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT room_id, kind, ref_id, mxid FROM matrix_cleanup ORDER BY rowid`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []model.MatrixCleanup
	for rows.Next() {
		var c model.MatrixCleanup
		if err := rows.Scan(&c.RoomID, &c.Kind, &c.RefID, &c.MXID); err != nil {
			return nil, err
		}
		out = append(out, c)
	}
	return out, rows.Err()
}

// AddMatrixCleanup queues a room for the bridge to leave.
func (s *SQLiteStore) AddMatrixCleanup(ctx context.Context, c model.MatrixCleanup) error {
	_, err := s.db.ExecContext(ctx, `INSERT OR IGNORE INTO matrix_cleanup (room_id, kind, ref_id, mxid) VALUES (?,?,?,?)`, c.RoomID, c.Kind, c.RefID, canonicalMXID(c.MXID))
	return err
}

// DeleteMatrixCleanup drops a finished cleanup.
func (s *SQLiteStore) DeleteMatrixCleanup(ctx context.Context, roomID string) error {
	_, err := s.db.ExecContext(ctx, `DELETE FROM matrix_cleanup WHERE room_id = ?`, roomID)
	return err
}

const matrixDedupRetention = 7 * 24 * time.Hour

// HasMatrixSeenEvent reports whether an inbound Matrix event ID has already
// been handled.
func (s *SQLiteStore) HasMatrixSeenEvent(ctx context.Context, eventID string) (bool, error) {
	if eventID == "" {
		return false, nil
	}
	var one int
	err := s.db.QueryRowContext(ctx, `SELECT 1 FROM matrix_seen_events WHERE event_id = ?`, eventID).Scan(&one)
	if err == sql.ErrNoRows {
		return false, nil
	}
	return err == nil, err
}

// RecordMatrixSeenEvent persists an inbound Matrix event ID so retried batches
// or history resets never reprocess it, pruning rows older than the retention
// window.
func (s *SQLiteStore) RecordMatrixSeenEvent(ctx context.Context, eventID string, at time.Time) error {
	if eventID == "" {
		return nil
	}
	if at.IsZero() {
		at = nowUTC()
	}
	cutoff := toNanos(at.Add(-matrixDedupRetention))
	return s.inTx(ctx, func(tx *sql.Tx) error {
		if _, err := tx.ExecContext(ctx, `INSERT OR IGNORE INTO matrix_seen_events (event_id, seen_at) VALUES (?, ?)`, eventID, toNanos(at)); err != nil {
			return err
		}
		_, err := tx.ExecContext(ctx, `DELETE FROM matrix_seen_events WHERE seen_at < ?`, cutoff)
		return err
	})
}

// HasMatrixTransaction reports whether an appservice transaction ID has
// already been acknowledged.
func (s *SQLiteStore) HasMatrixTransaction(ctx context.Context, txnID string) (bool, error) {
	if txnID == "" {
		return false, nil
	}
	var one int
	err := s.db.QueryRowContext(ctx, `SELECT 1 FROM matrix_transactions WHERE txn_id = ?`, txnID).Scan(&one)
	if err == sql.ErrNoRows {
		return false, nil
	}
	return err == nil, err
}

// RecordMatrixTransaction persists an acknowledged appservice transaction ID
// across restarts and prunes entries older than the retention window.
func (s *SQLiteStore) RecordMatrixTransaction(ctx context.Context, txnID string, at time.Time) error {
	if txnID == "" {
		return nil
	}
	if at.IsZero() {
		at = nowUTC()
	}
	cutoff := toNanos(at.Add(-matrixDedupRetention))
	return s.inTx(ctx, func(tx *sql.Tx) error {
		if _, err := tx.ExecContext(ctx, `INSERT OR IGNORE INTO matrix_transactions (txn_id, seen_at) VALUES (?, ?)`, txnID, toNanos(at)); err != nil {
			return err
		}
		_, err := tx.ExecContext(ctx, `DELETE FROM matrix_transactions WHERE seen_at < ?`, cutoff)
		return err
	})
}

func (s *SQLiteStore) inTx(ctx context.Context, fn func(*sql.Tx) error) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if err := fn(tx); err != nil {
		return err
	}
	return tx.Commit()
}

// migrateMatrixMXIDs canonically lowercases existing MXIDs across all Matrix
// tables, resolves any pre-existing case-variant collisions in matrix_links
// deterministically (keeping the oldest verified link, removing losing links
// and idling/disabling their Pods/rooms without transferring ownership), and
// creates a case-insensitive UNIQUE index on matrix_links(LOWER(mxid)).
// It is idempotent and safe to run on every Open.
func (s *SQLiteStore) migrateMatrixMXIDs() error {
	ctx := context.Background()
	if ok, err := s.matrixMXIDsCanonical(ctx); err != nil {
		return err
	} else if ok {
		return s.indexMatrixMXIDs(ctx)
	}
	err := s.inTx(ctx, func(tx *sql.Tx) error {
		// 1. Find any LOWER(mxid) groups with more than one row in matrix_links.
		dupRows, err := tx.QueryContext(ctx, `SELECT LOWER(mxid) FROM matrix_links GROUP BY LOWER(mxid) HAVING COUNT(*) > 1 ORDER BY LOWER(mxid)`)
		if err != nil {
			return err
		}
		var dupMXIDs []string
		for dupRows.Next() {
			var m string
			if err := dupRows.Scan(&m); err != nil {
				dupRows.Close()
				return err
			}
			dupMXIDs = append(dupMXIDs, m)
		}
		dupRows.Close()
		if err := dupRows.Err(); err != nil {
			return err
		}

		for _, lowerMXID := range dupMXIDs {
			type linkRow struct {
				userID   string
				dmRoomID string
			}
			rows, err := tx.QueryContext(ctx, `SELECT user_id, dm_room_id FROM matrix_links WHERE LOWER(mxid) = ? ORDER BY verified_at ASC, user_id ASC`, lowerMXID)
			if err != nil {
				return err
			}
			var group []linkRow
			for rows.Next() {
				var r linkRow
				if err := rows.Scan(&r.userID, &r.dmRoomID); err != nil {
					rows.Close()
					return err
				}
				group = append(group, r)
			}
			rows.Close()
			if err := rows.Err(); err != nil {
				return err
			}
			// Keep group[0] (oldest verified link); unlink and idle all later colliding rows.
			for _, loser := range group[1:] {
				log.Printf("ratchet [WARN] store: removing colliding Matrix link for user %s during lowercase MXID migration (oldest verified link kept)", loser.userID)
				if _, err := tx.ExecContext(ctx,
					`UPDATE matrix_rooms SET state = 'idle' WHERE state IN ('active','left') AND bot_id IN
					   (SELECT b.id FROM bots b JOIN pods p ON p.id = b.pod_id WHERE p.owner_user_id = ?)`, loser.userID); err != nil {
					return err
				}
				if _, err := tx.ExecContext(ctx,
					`UPDATE matrix_pods SET enabled = 0, last_error = '' WHERE pod_id IN (SELECT id FROM pods WHERE owner_user_id = ?)`, loser.userID); err != nil {
					return err
				}
				if loser.dmRoomID != "" {
					if _, err := tx.ExecContext(ctx,
						`INSERT OR IGNORE INTO matrix_cleanup (room_id, kind, ref_id, mxid) VALUES (?, 'dm', ?, ?)`,
						loser.dmRoomID, loser.userID, lowerMXID); err != nil {
						return err
					}
				}
				if _, err := tx.ExecContext(ctx, `DELETE FROM matrix_links WHERE user_id = ?`, loser.userID); err != nil {
					return err
				}
			}
		}

		// 2. Canonicalize MXIDs to lowercase across all tables holding MXIDs.
		for _, table := range mxidTables {
			if _, err := tx.ExecContext(ctx, `UPDATE `+table+` SET mxid = LOWER(TRIM(mxid)) WHERE mxid != LOWER(TRIM(mxid))`); err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		return err
	}
	return s.indexMatrixMXIDs(ctx)
}

// indexMatrixMXIDs enforces case-insensitive uniqueness at the schema level.
func (s *SQLiteStore) indexMatrixMXIDs(ctx context.Context) error {
	_, err := s.db.ExecContext(ctx, `CREATE UNIQUE INDEX IF NOT EXISTS idx_matrix_links_mxid_lower ON matrix_links(LOWER(mxid))`)
	return err
}

// mxidTables are the tables with a column mxid.
var mxidTables = []string{"matrix_links", "matrix_link_codes", "matrix_pods", "matrix_rooms", "matrix_cleanup"}

// matrixMXIDsCanonical tells whether migrateMatrixMXIDs has nothing to change, so that
// Open takes no write lock for it.
func (s *SQLiteStore) matrixMXIDsCanonical(ctx context.Context) (bool, error) {
	q := `SELECT NOT EXISTS (SELECT 1 FROM matrix_links GROUP BY LOWER(mxid) HAVING COUNT(*) > 1)`
	for _, table := range mxidTables {
		q += ` AND NOT EXISTS (SELECT 1 FROM ` + table + ` WHERE mxid != LOWER(TRIM(mxid)))`
	}
	var ok bool
	err := s.db.QueryRowContext(ctx, q).Scan(&ok)
	return ok, err
}
