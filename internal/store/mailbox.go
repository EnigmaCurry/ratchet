package store

import (
	"bytes"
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
//
// An archived bot takes no event: model.ErrBotArchived. The INSERT itself checks
// that, so an event is either stored before the bot is archived, and dropped then,
// or refused. So is what a turn sends whose own event was dropped
// (model.WithTurnEvent).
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
		if err := insertEvent(ctx, s.db, ev, payloadStr); err != nil {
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

	var archived bool
	if err := tx.QueryRowContext(ctx, `SELECT `+botIsArchivedSQL+` OR `+turnIsDroppedSQL, ev.BotID, model.TurnEvent(ctx)).Scan(&archived); err != nil {
		return model.MailboxEvent{}, err
	}
	if archived {
		return model.MailboxEvent{}, model.ErrBotArchived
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

// insertEvent stores ev with the payload as it goes into the database (sealed if need
// be), or refuses with model.ErrBotArchived.
func insertEvent(ctx context.Context, exe dbExecer, ev model.MailboxEvent, payload string) error {
	res, err := exe.ExecContext(ctx,
		`INSERT INTO mailbox_events (`+mailboxColumns+`) SELECT ?,?,?,?,?,?,?,?,?,?,? WHERE NOT `+botIsArchivedSQL+` AND NOT `+turnIsDroppedSQL,
		ev.ID, ev.BotID, ev.PodID, nullableString(ev.SenderPodID), ev.RequestID, ev.EventType,
		payload, ev.ChainID, ev.HopCount, ev.Status, toNanos(ev.CreatedAt), ev.BotID, model.TurnEvent(ctx),
	)
	if err != nil {
		return err
	}
	if n, err := res.RowsAffected(); err != nil {
		return err
	} else if n == 0 {
		return model.ErrBotArchived
	}
	return nil
}

// updateEventPayload gives a stored event that a turn works on another payload (sealed if
// need be), or refuses with model.ErrBotArchived.
func updateEventPayload(ctx context.Context, exe dbExecer, ev model.MailboxEvent, payload string) error {
	res, err := exe.ExecContext(ctx, `UPDATE mailbox_events SET payload_json = ? WHERE id = ? AND status <> ?`, payload, ev.ID, model.MailboxDropped)
	if err != nil {
		return err
	}
	if n, err := res.RowsAffected(); err != nil {
		return err
	} else if n == 0 {
		return model.ErrBotArchived
	}
	return nil
}

// markEventAppended notes in an event's payload that its message is in the log, under
// seq, so that whoever takes the event again does not store the message again.
func markEventAppended(ctx context.Context, tx *sql.Tx, id string, seq int64, encFlag bool, dek []byte) error {
	var ev model.MailboxEvent
	if err := scanMailbox(tx.QueryRowContext(ctx, `SELECT `+mailboxColumns+` FROM mailbox_events WHERE id = ?`, id), &ev); err != nil {
		return err
	}
	if encFlag {
		if err := decryptMailboxPayload(&ev, dek, ev.PodID); err != nil {
			return err
		}
	}
	fields := map[string]any{}
	dec := json.NewDecoder(bytes.NewReader(ev.Payload))
	dec.UseNumber()
	if err := dec.Decode(&fields); err != nil {
		return err
	}
	fields["already_appended"], fields["message_seq"] = true, seq
	raw, err := json.Marshal(fields)
	if err != nil {
		return err
	}
	payload := string(raw)
	if encFlag {
		if payload, err = vault.SealPodText(dek, ev.PodID, "mailbox.payload", payload); err != nil {
			return err
		}
	}
	_, err = tx.ExecContext(ctx, `UPDATE mailbox_events SET payload_json = ? WHERE id = ?`, payload, id)
	return err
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

// UpdateMailboxStatus sets a mailbox event's status. An event dropped at archive
// stays dropped: finishing it changes nothing, and queueing it again is refused with
// model.ErrBotArchived, also when the bot has been unarchived since.
func (s *SQLiteStore) UpdateMailboxStatus(ctx context.Context, id, status string) error {
	res, err := s.db.ExecContext(ctx, `UPDATE mailbox_events SET status = ? WHERE id = ? AND status <> ?`,
		status, id, model.MailboxDropped)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n > 0 {
		return nil
	}
	var one int
	if err := s.db.QueryRowContext(ctx, `SELECT 1 FROM mailbox_events WHERE id = ?`, id).Scan(&one); err != nil {
		if err == sql.ErrNoRows {
			return ErrNotFound
		}
		return err
	}
	if status == model.MailboxDone || status == model.MailboxFailed {
		return nil
	}
	return model.ErrBotArchived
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

// DeleteAbandonedAdmissions removes every MailboxAdmitting reservation and returns how
// many there were. Only a server that starts may call it, before it takes in anything:
// then they are all from one that stopped halfway. Beside a running server it would
// delete what that one is taking in, so Open does not do this: other commands open the
// database too.
func (s *SQLiteStore) DeleteAbandonedAdmissions(ctx context.Context) (int64, error) {
	res, err := s.db.ExecContext(ctx, `DELETE FROM mailbox_events WHERE status = ?`, model.MailboxAdmitting)
	if err != nil {
		return 0, err
	}
	return res.RowsAffected()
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

// ListBudgetPausedMailbox returns a bot's paused_budget events in FIFO order.
func (s *SQLiteStore) ListBudgetPausedMailbox(ctx context.Context, botID string) ([]model.MailboxEvent, error) {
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
		botID, model.MailboxPausedBudget,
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

// ResumeBudgetPausedMailbox moves a bot's paused_budget events back to pending
// (preserving hop_count so budget pauses cannot bypass hop limits), returning
// the number updated.
func (s *SQLiteStore) ResumeBudgetPausedMailbox(ctx context.Context, botID string) (int, error) {
	return resumeBudgetPaused(ctx, s.db, botID)
}

func resumeBudgetPaused(ctx context.Context, exe dbExecer, botID string) (int, error) {
	res, err := exe.ExecContext(ctx,
		`UPDATE mailbox_events SET status = ? WHERE bot_id = ? AND status = ?`,
		model.MailboxPending, botID, model.MailboxPausedBudget,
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

// CountStrandedBudgetEvents counts the events that wait for the end of a budget pause of a
// bot that has none, so that nothing resumes them, and those bots. It leaves out bots that
// are gone.
func (s *SQLiteStore) CountStrandedBudgetEvents(ctx context.Context) (events, bots int, err error) {
	err = s.db.QueryRowContext(ctx,
		`SELECT count(*), count(DISTINCT bot_id) FROM mailbox_events
		 WHERE status = ? AND bot_id IN (SELECT id FROM bots) AND bot_id NOT IN (SELECT bot_id FROM bot_budget_pauses)`,
		model.MailboxPausedBudget).Scan(&events, &bots)
	return events, bots, err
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

// ListProcessingMailboxEvents returns all mailbox events currently in status
// "processing" across all Pods in FIFO order. Rows belonging to a locked
// encrypted Pod never fail the query; their sealed Payload fails closed to "{}"
// while preserving event metadata so startup recovery can defer locked Pods.
func (s *SQLiteStore) ListProcessingMailboxEvents(ctx context.Context) ([]model.MailboxEvent, error) {
	return s.listProcessingMailbox(ctx, "")
}

// ListProcessingMailboxEventsByPod returns all mailbox events currently in
// status "processing" for podID in FIFO order. When podID is an encrypted Pod
// that is currently locked, Payload fails closed to "{}" without error; when
// unlocked, Payload is decrypted in place.
func (s *SQLiteStore) ListProcessingMailboxEventsByPod(ctx context.Context, podID string) ([]model.MailboxEvent, error) {
	return s.listProcessingMailbox(ctx, podID)
}

func (s *SQLiteStore) listProcessingMailbox(ctx context.Context, podID string) ([]model.MailboxEvent, error) {
	const baseSelect = `SELECT m.id, m.bot_id, m.pod_id, m.sender_pod_id, m.request_id, m.event_type, m.payload_json, m.chain_id, m.hop_count, m.status, m.created_at, COALESCE(p.encrypted, 0)
		FROM mailbox_events m
		LEFT JOIN pods p ON p.id = m.pod_id `

	var (
		query string
		args  []any
	)
	if podID == "" {
		query = baseSelect + `WHERE m.status = ? ORDER BY m.created_at ASC, m.rowid ASC`
		args = []any{model.MailboxProcessing}
	} else {
		query = baseSelect + `WHERE m.pod_id = ? AND m.status = ? ORDER BY m.created_at ASC, m.rowid ASC`
		args = []any{podID, model.MailboxProcessing}
	}

	rows, err := s.db.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	type rawRow struct {
		ev        model.MailboxEvent
		encrypted bool
	}
	var scanned []rawRow
	for rows.Next() {
		var r rawRow
		var senderPodID sql.NullString
		var payload string
		var createdAt int64
		var encInt int
		if err := rows.Scan(
			&r.ev.ID, &r.ev.BotID, &r.ev.PodID, &senderPodID, &r.ev.RequestID, &r.ev.EventType, &payload,
			&r.ev.ChainID, &r.ev.HopCount, &r.ev.Status, &createdAt, &encInt,
		); err != nil {
			rows.Close()
			return nil, err
		}
		r.ev.SenderPodID = senderPodID.String
		if payload == "" {
			r.ev.Payload = json.RawMessage("{}")
		} else {
			r.ev.Payload = json.RawMessage(payload)
		}
		r.ev.CreatedAt = fromNanos(createdAt)
		r.ev.Deduplicated = false
		r.encrypted = encInt != 0
		scanned = append(scanned, r)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, err
	}

	events := make([]model.MailboxEvent, 0, len(scanned))
	for _, r := range scanned {
		if r.encrypted {
			_, dek, derr := s.resolveDEK(r.ev.PodID, true)
			if derr != nil {
				if errors.Is(derr, model.ErrPodLocked) {
					r.ev.Payload = json.RawMessage("{}")
					events = append(events, r.ev)
					continue
				}
				return nil, derr
			}
			uerr := decryptMailboxPayload(&r.ev, dek, r.ev.PodID)
			vault.ZeroBytes(dek)
			if uerr != nil {
				return nil, uerr
			}
		}
		events = append(events, r.ev)
	}
	return events, nil
}
