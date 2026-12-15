package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"strings"

	"github.com/EnigmaCurry/ratchet/internal/model"
	"github.com/EnigmaCurry/ratchet/internal/vault"
)

const mailboxColumns = `id, bot_id, pod_id, sender_pod_id, request_id, event_type, payload_json, chain_id, hop_count, status, created_at`

func scanMailbox(sc rowScanner, ev *model.MailboxEvent) error {
	var senderPodID sql.NullString
	var payload string
	var createdAt int64
	if err := sc.Scan(
		&ev.ID, &ev.BotID, &ev.PodID, &senderPodID, &ev.RequestID, &ev.EventType, &payload,
		&ev.ChainID, &ev.HopCount, &ev.Status, &createdAt,
	); err != nil {
		return err
	}
	ev.SenderPodID = senderPodID.String
	if payload == "" {
		ev.Payload = json.RawMessage("{}")
	} else {
		ev.Payload = json.RawMessage(payload)
	}
	ev.CreatedAt = fromNanos(createdAt)
	ev.Deduplicated = false
	return nil
}

// decryptMailboxPayload unseals an encrypted mailbox payload in place.
func decryptMailboxPayload(ev *model.MailboxEvent, dek []byte, podID string) error {
	raw := string(ev.Payload)
	if !vault.IsEncryptedPodText(raw) {
		return nil
	}
	pt, err := vault.OpenPodText(dek, podID, "mailbox.payload", raw)
	if err != nil {
		return err
	}
	ev.Payload = json.RawMessage(pt)
	return nil
}

// EnqueueMailbox appends a mailbox wakeup event. When ev.RequestID is non-empty
// and (ev.BotID, ev.RequestID) already exists in mailbox_events, EnqueueMailbox
// returns the existing event with Deduplicated=true instead of inserting a
// duplicate row. For encrypted Pods the payload is sealed at rest while the
// returned event keeps plaintext.
func (s *SQLiteStore) EnqueueMailbox(ctx context.Context, ev model.MailboxEvent) (model.MailboxEvent, error) {
	if ev.ID == "" {
		ev.ID = newUUID()
	}
	if ev.CreatedAt.IsZero() {
		ev.CreatedAt = nowUTC()
	}
	if ev.Status == "" {
		ev.Status = model.MailboxPending
	}
	ev.RequestID = strings.TrimSpace(ev.RequestID)
	ev.Deduplicated = false

	var encrypted bool
	if ev.PodID == "" {
		podID, enc, err := s.botPodEncryption(ctx, ev.BotID)
		if err != nil {
			return model.MailboxEvent{}, err
		}
		ev.PodID = podID
		encrypted = enc
	} else {
		enc, err := s.podEncrypted(ctx, ev.PodID)
		if err != nil {
			return model.MailboxEvent{}, err
		}
		encrypted = enc
	}

	encFlag, dek, err := s.resolveDEK(ev.PodID, encrypted)
	if err != nil {
		return model.MailboxEvent{}, err
	}
	defer vault.ZeroBytes(dek)

	payload := ev.Payload
	if len(payload) == 0 {
		payload = json.RawMessage("{}")
	}
	ev.Payload = payload
	payloadStr := string(payload)
	if encFlag {
		if payloadStr, err = vault.SealPodText(dek, ev.PodID, "mailbox.payload", payloadStr); err != nil {
			return model.MailboxEvent{}, err
		}
	}

	if ev.RequestID == "" {
		_, err = s.db.ExecContext(ctx,
			`INSERT INTO mailbox_events (`+mailboxColumns+`) VALUES (?,?,?,?,?,?,?,?,?,?,?)`,
			ev.ID, ev.BotID, ev.PodID, nullableString(ev.SenderPodID), ev.RequestID, ev.EventType,
			payloadStr, ev.ChainID, ev.HopCount, ev.Status, toNanos(ev.CreatedAt),
		)
		if err != nil {
			return model.MailboxEvent{}, err
		}
		return ev, nil
	}

	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return model.MailboxEvent{}, err
	}
	defer tx.Rollback()

	var existing model.MailboxEvent
	err = scanMailbox(tx.QueryRowContext(ctx,
		`SELECT `+mailboxColumns+` FROM mailbox_events WHERE bot_id = ? AND request_id = ?`,
		ev.BotID, ev.RequestID,
	), &existing)
	if err == nil {
		if err := tx.Commit(); err != nil {
			return model.MailboxEvent{}, err
		}
		if encFlag {
			if err := decryptMailboxPayload(&existing, dek, existing.PodID); err != nil {
				return model.MailboxEvent{}, err
			}
		}
		existing.Deduplicated = true
		return existing, nil
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return model.MailboxEvent{}, err
	}

	res, err := tx.ExecContext(ctx,
		`INSERT INTO mailbox_events (`+mailboxColumns+`) VALUES (?,?,?,?,?,?,?,?,?,?,?)
		 ON CONFLICT(bot_id, request_id) WHERE request_id != '' DO NOTHING`,
		ev.ID, ev.BotID, ev.PodID, nullableString(ev.SenderPodID), ev.RequestID, ev.EventType,
		payloadStr, ev.ChainID, ev.HopCount, ev.Status, toNanos(ev.CreatedAt),
	)
	if err != nil {
		return model.MailboxEvent{}, err
	}
	n, err := res.RowsAffected()
	if err != nil {
		return model.MailboxEvent{}, err
	}
	if n == 0 {
		if err := scanMailbox(tx.QueryRowContext(ctx,
			`SELECT `+mailboxColumns+` FROM mailbox_events WHERE bot_id = ? AND request_id = ?`,
			ev.BotID, ev.RequestID,
		), &existing); err != nil {
			return model.MailboxEvent{}, err
		}
		if err := tx.Commit(); err != nil {
			return model.MailboxEvent{}, err
		}
		if encFlag {
			if err := decryptMailboxPayload(&existing, dek, existing.PodID); err != nil {
				return model.MailboxEvent{}, err
			}
		}
		existing.Deduplicated = true
		return existing, nil
	}

	if err := tx.Commit(); err != nil {
		return model.MailboxEvent{}, err
	}
	return ev, nil
}

// ClaimNextMailbox atomically claims the oldest pending event for botID,
// marking it processing. Returns (nil, nil) when none are pending.
func (s *SQLiteStore) ClaimNextMailbox(ctx context.Context, botID string) (*model.MailboxEvent, error) {
	podID, encrypted, err := s.botPodEncryption(ctx, botID)
	if err != nil {
		if err == ErrNotFound {
			return nil, nil
		}
		return nil, err
	}
	encFlag, dek, err := s.resolveDEK(podID, encrypted)
	if err != nil {
		return nil, err
	}
	defer vault.ZeroBytes(dek)

	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()

	row := tx.QueryRowContext(ctx,
		`SELECT `+mailboxColumns+` FROM mailbox_events WHERE bot_id = ? AND status = ? ORDER BY created_at ASC, rowid ASC LIMIT 1`,
		botID, model.MailboxPending,
	)
	var ev model.MailboxEvent
	if err := scanMailbox(row, &ev); err != nil {
		if err == sql.ErrNoRows {
			return nil, nil
		}
		return nil, err
	}
	if _, err := tx.ExecContext(ctx, `UPDATE mailbox_events SET status = ? WHERE id = ?`, model.MailboxProcessing, ev.ID); err != nil {
		return nil, err
	}
	if err := tx.Commit(); err != nil {
		return nil, err
	}
	ev.Status = model.MailboxProcessing
	if encFlag {
		if err := decryptMailboxPayload(&ev, dek, podID); err != nil {
			return nil, err
		}
	}
	return &ev, nil
}

// DrainPendingMailbox atomically claims all pending events for botID in FIFO
// order, marking them processing, and returns them.
func (s *SQLiteStore) DrainPendingMailbox(ctx context.Context, botID string) ([]model.MailboxEvent, error) {
	podID, encrypted, err := s.botPodEncryption(ctx, botID)
	if err != nil {
		if err == ErrNotFound {
			return nil, nil
		}
		return nil, err
	}
	encFlag, dek, err := s.resolveDEK(podID, encrypted)
	if err != nil {
		return nil, err
	}
	defer vault.ZeroBytes(dek)

	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()

	rows, err := tx.QueryContext(ctx,
		`SELECT `+mailboxColumns+` FROM mailbox_events WHERE bot_id = ? AND status = ? ORDER BY created_at ASC, rowid ASC`,
		botID, model.MailboxPending,
	)
	if err != nil {
		return nil, err
	}
	events := []model.MailboxEvent{}
	for rows.Next() {
		var ev model.MailboxEvent
		if err := scanMailbox(rows, &ev); err != nil {
			rows.Close()
			return nil, err
		}
		ev.Status = model.MailboxProcessing
		events = append(events, ev)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, err
	}

	if _, err := tx.ExecContext(ctx,
		`UPDATE mailbox_events SET status = ? WHERE bot_id = ? AND status = ?`,
		model.MailboxProcessing, botID, model.MailboxPending,
	); err != nil {
		return nil, err
	}
	if err := tx.Commit(); err != nil {
		return nil, err
	}
	if encFlag {
		for i := range events {
			if err := decryptMailboxPayload(&events[i], dek, podID); err != nil {
				return nil, err
			}
		}
	}
	return events, nil
}

// UpdateMailboxStatus sets a mailbox event's status.
func (s *SQLiteStore) UpdateMailboxStatus(ctx context.Context, id, status string) error {
	res, err := s.db.ExecContext(ctx, `UPDATE mailbox_events SET status = ? WHERE id = ?`, status, id)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return ErrNotFound
	}
	return nil
}

// DeleteAdmittingMailboxEvent removes an uncommitted MailboxAdmitting
// reservation row when timeline message materialization fails, allowing retries
// with the same (bot_id, request_id) to re-admit cleanly. Rows that have
// already transitioned out of MailboxAdmitting are never deleted.
func (s *SQLiteStore) DeleteAdmittingMailboxEvent(ctx context.Context, id string) error {
	_, err := s.db.ExecContext(ctx,
		`DELETE FROM mailbox_events WHERE id = ? AND status = ?`,
		id, model.MailboxAdmitting,
	)
	return err
}

// ListPausedMailbox returns a bot's paused_hop_limit events in FIFO order.
func (s *SQLiteStore) ListPausedMailbox(ctx context.Context, botID string) ([]model.MailboxEvent, error) {
	podID, encrypted, err := s.botPodEncryption(ctx, botID)
	if err != nil {
		if err == ErrNotFound {
			return nil, nil
		}
		return nil, err
	}
	encFlag, dek, err := s.resolveDEK(podID, encrypted)
	if err != nil {
		return nil, err
	}
	defer vault.ZeroBytes(dek)

	rows, err := s.db.QueryContext(ctx,
		`SELECT `+mailboxColumns+` FROM mailbox_events WHERE bot_id = ? AND status = ? ORDER BY created_at ASC, rowid ASC`,
		botID, model.MailboxPausedHopLimit,
	)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	events := []model.MailboxEvent{}
	for rows.Next() {
		var ev model.MailboxEvent
		if err := scanMailbox(rows, &ev); err != nil {
			return nil, err
		}
		if encFlag {
			if err := decryptMailboxPayload(&ev, dek, podID); err != nil {
				return nil, err
			}
		}
		events = append(events, ev)
	}
	return events, rows.Err()
}

// ResumePausedMailbox moves a bot's paused_hop_limit events back to pending and
// resets their hop_count, returning the number updated.
func (s *SQLiteStore) ResumePausedMailbox(ctx context.Context, botID string) (int, error) {
	res, err := s.db.ExecContext(ctx,
		`UPDATE mailbox_events SET status = ?, hop_count = 0 WHERE bot_id = ? AND status = ?`,
		model.MailboxPending, botID, model.MailboxPausedHopLimit,
	)
	if err != nil {
		return 0, err
	}
	n, err := res.RowsAffected()
	if err != nil {
		return 0, err
	}
	return int(n), nil
}

// ListBotsWithPendingMailbox returns distinct bot IDs with pending events.
func (s *SQLiteStore) ListBotsWithPendingMailbox(ctx context.Context) ([]string, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT DISTINCT bot_id FROM mailbox_events WHERE status = ?`, model.MailboxPending)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	ids := []string{}
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		ids = append(ids, id)
	}
	return ids, rows.Err()
}
