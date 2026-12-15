package store

import (
	"context"
	"database/sql"
	"time"

	"github.com/EnigmaCurry/ratchet/internal/model"
	"github.com/EnigmaCurry/ratchet/internal/vault"
)

const scheduleColumns = `id, bot_id, kind, spec, prompt, next_run_at, enabled, created_at`

func scanSchedule(sc rowScanner, scd *model.Schedule) error {
	var enabled int
	var nextRun, createdAt int64
	if err := sc.Scan(
		&scd.ID, &scd.BotID, &scd.Kind, &scd.Spec, &scd.Prompt, &nextRun, &enabled, &createdAt,
	); err != nil {
		return err
	}
	scd.NextRunAt = fromNanos(nextRun)
	scd.Enabled = enabled != 0
	scd.CreatedAt = fromNanos(createdAt)
	return nil
}

// CreateSchedule inserts a schedule, generating an ID/timestamp when absent.
func (s *SQLiteStore) CreateSchedule(ctx context.Context, sc model.Schedule) (model.Schedule, error) {
	if sc.ID == "" {
		sc.ID = newUUID()
	}
	if sc.CreatedAt.IsZero() {
		sc.CreatedAt = nowUTC()
	}
	podID, encrypted, err := s.botPodEncryption(ctx, sc.BotID)
	if err != nil {
		return model.Schedule{}, err
	}
	encFlag, dek, err := s.resolveDEK(podID, encrypted)
	if err != nil {
		return model.Schedule{}, err
	}
	defer vault.ZeroBytes(dek)

	prompt := sc.Prompt
	if encFlag {
		if prompt, err = vault.SealPodText(dek, podID, "schedules.prompt", prompt); err != nil {
			return model.Schedule{}, err
		}
	}

	_, err = s.db.ExecContext(ctx,
		`INSERT INTO schedules (`+scheduleColumns+`) VALUES (?,?,?,?,?,?,?,?)`,
		sc.ID, sc.BotID, sc.Kind, sc.Spec, prompt, toNanos(sc.NextRunAt), boolInt(sc.Enabled), toNanos(sc.CreatedAt),
	)
	if err != nil {
		return model.Schedule{}, err
	}
	return sc, nil
}

// GetSchedule returns a schedule by ID.
func (s *SQLiteStore) GetSchedule(ctx context.Context, id string) (model.Schedule, error) {
	row := s.db.QueryRowContext(ctx, `SELECT `+scheduleColumns+` FROM schedules WHERE id = ?`, id)
	var sc model.Schedule
	if err := scanSchedule(row, &sc); err != nil {
		if err == sql.ErrNoRows {
			return model.Schedule{}, ErrNotFound
		}
		return model.Schedule{}, err
	}
	// Resolve after the row query closed (MaxOpenConns(1) safety).
	podID, encrypted, err := s.botPodEncryption(ctx, sc.BotID)
	if err != nil {
		return model.Schedule{}, err
	}
	encFlag, dek, err := s.resolveDEK(podID, encrypted)
	if err != nil {
		return model.Schedule{}, err
	}
	defer vault.ZeroBytes(dek)
	if encFlag {
		if sc.Prompt, err = vault.OpenPodText(dek, podID, "schedules.prompt", sc.Prompt); err != nil {
			return model.Schedule{}, err
		}
	}
	return sc, nil
}

// ListSchedulesByBot returns a bot's schedules ordered by next_run_at.
func (s *SQLiteStore) ListSchedulesByBot(ctx context.Context, botID string) ([]model.Schedule, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT `+scheduleColumns+` FROM schedules WHERE bot_id = ? ORDER BY next_run_at ASC`, botID)
	if err != nil {
		return nil, err
	}
	scs := []model.Schedule{}
	for rows.Next() {
		var sc model.Schedule
		if err := scanSchedule(rows, &sc); err != nil {
			rows.Close()
			return nil, err
		}
		scs = append(scs, sc)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, err
	}

	// Resolve pod/encryption after rows have closed (single shared connection).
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
	if encFlag {
		for i := range scs {
			if scs[i].Prompt, err = vault.OpenPodText(dek, podID, "schedules.prompt", scs[i].Prompt); err != nil {
				return nil, err
			}
		}
	}
	return scs, nil
}

// ListDueSchedules returns enabled schedules whose next_run_at is <= now,
// ordered by next_run_at. Locked encrypted Pods' schedules are skipped (left due)
// so other Pods keep firing.
func (s *SQLiteStore) ListDueSchedules(ctx context.Context, now time.Time) ([]model.Schedule, error) {
	rows, err := s.db.QueryContext(ctx,
		`SELECT s.id, s.bot_id, s.kind, s.spec, s.prompt, s.next_run_at, s.enabled, s.created_at, b.pod_id, p.encrypted
		 FROM schedules s
		 JOIN bots b ON b.id = s.bot_id
		 JOIN pods p ON p.id = b.pod_id
		 WHERE s.enabled = 1 AND s.next_run_at <= ? AND b.archived = 0
		 ORDER BY s.next_run_at ASC`,
		toNanos(now),
	)
	if err != nil {
		return nil, err
	}
	type dueRow struct {
		sc        model.Schedule
		podID     string
		encrypted bool
	}
	due := []dueRow{}
	for rows.Next() {
		var enabled, encrypted int
		var nextRun, createdAt int64
		var sc model.Schedule
		var podID string
		if err := rows.Scan(
			&sc.ID, &sc.BotID, &sc.Kind, &sc.Spec, &sc.Prompt, &nextRun, &enabled, &createdAt, &podID, &encrypted,
		); err != nil {
			rows.Close()
			return nil, err
		}
		sc.NextRunAt = fromNanos(nextRun)
		sc.Enabled = enabled != 0
		sc.CreatedAt = fromNanos(createdAt)
		due = append(due, dueRow{sc: sc, podID: podID, encrypted: encrypted != 0})
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, err
	}

	s.krMu.RLock()
	kr := s.keyring
	s.krMu.RUnlock()

	out := []model.Schedule{}
	for _, d := range due {
		if d.encrypted {
			if kr == nil {
				continue
			}
			dek, ok := kr.PeekPodDEK(d.podID)
			if !ok || len(dek) != 32 {
				vault.ZeroBytes(dek)
				continue
			}
			prompt, err := vault.OpenPodText(dek, d.podID, "schedules.prompt", d.sc.Prompt)
			vault.ZeroBytes(dek)
			if err != nil {
				continue
			}
			d.sc.Prompt = prompt
		}
		out = append(out, d.sc)
	}
	return out, nil
}

// UpdateScheduleAfterRun advances next_run_at and toggles enabled.
func (s *SQLiteStore) UpdateScheduleAfterRun(ctx context.Context, id string, nextRun time.Time, enabled bool) error {
	res, err := s.db.ExecContext(ctx,
		`UPDATE schedules SET next_run_at = ?, enabled = ? WHERE id = ?`,
		toNanos(nextRun), boolInt(enabled), id,
	)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return ErrNotFound
	}
	return nil
}

// CancelSchedule deletes a schedule scoped to a bot.
func (s *SQLiteStore) CancelSchedule(ctx context.Context, id, botID string) error {
	res, err := s.db.ExecContext(ctx, `DELETE FROM schedules WHERE id = ? AND bot_id = ?`, id, botID)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return ErrNotFound
	}
	return nil
}

// CancelSchedulesByBot cancels every enabled schedule owned by botID and returns
// the cancelled schedules for downstream reporting. Prompt decryption is
// best-effort: while the Pod is locked the prompts are returned empty (fail
// closed) but the schedules are still cancelled.
func (s *SQLiteStore) CancelSchedulesByBot(ctx context.Context, botID string) ([]model.Schedule, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT `+scheduleColumns+` FROM schedules WHERE bot_id = ? AND enabled = 1 ORDER BY next_run_at ASC`, botID)
	if err != nil {
		return nil, err
	}
	scs := []model.Schedule{}
	for rows.Next() {
		var sc model.Schedule
		if err := scanSchedule(rows, &sc); err != nil {
			rows.Close()
			return nil, err
		}
		scs = append(scs, sc)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, err
	}
	if len(scs) == 0 {
		return scs, nil
	}

	if _, err := s.db.ExecContext(ctx, `DELETE FROM schedules WHERE bot_id = ? AND enabled = 1`, botID); err != nil {
		return nil, err
	}

	podID, encrypted, err := s.botPodEncryption(ctx, botID)
	if err != nil {
		// Bot gone mid-flight: still return the cancelled list with raw prompts.
		return scs, nil
	}
	encFlag, dek, err := s.resolveDEK(podID, encrypted)
	if err != nil {
		// Locked: redact prompts rather than failing the cancel.
		for i := range scs {
			scs[i].Prompt = ""
		}
		return scs, nil
	}
	defer vault.ZeroBytes(dek)
	if encFlag {
		for i := range scs {
			if scs[i].Prompt, err = vault.OpenPodText(dek, podID, "schedules.prompt", scs[i].Prompt); err != nil {
				return nil, err
			}
		}
	}
	return scs, nil
}
