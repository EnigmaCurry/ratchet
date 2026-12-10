package store

import (
	"context"
	"database/sql"
	"time"

	"github.com/EnigmaCurry/ratchet/internal/model"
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
	_, err := s.db.ExecContext(ctx,
		`INSERT INTO schedules (`+scheduleColumns+`) VALUES (?,?,?,?,?,?,?,?)`,
		sc.ID, sc.BotID, sc.Kind, sc.Spec, sc.Prompt, toNanos(sc.NextRunAt), boolInt(sc.Enabled), toNanos(sc.CreatedAt),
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
	return sc, nil
}

// ListSchedulesByBot returns a bot's schedules ordered by next_run_at.
func (s *SQLiteStore) ListSchedulesByBot(ctx context.Context, botID string) ([]model.Schedule, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT `+scheduleColumns+` FROM schedules WHERE bot_id = ? ORDER BY next_run_at ASC`, botID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	scs := []model.Schedule{}
	for rows.Next() {
		var sc model.Schedule
		if err := scanSchedule(rows, &sc); err != nil {
			return nil, err
		}
		scs = append(scs, sc)
	}
	return scs, rows.Err()
}

// ListDueSchedules returns enabled schedules whose next_run_at is <= now,
// ordered by next_run_at.
func (s *SQLiteStore) ListDueSchedules(ctx context.Context, now time.Time) ([]model.Schedule, error) {
	rows, err := s.db.QueryContext(ctx,
		`SELECT `+scheduleColumns+` FROM schedules WHERE enabled = 1 AND next_run_at <= ? ORDER BY next_run_at ASC`,
		toNanos(now),
	)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	scs := []model.Schedule{}
	for rows.Next() {
		var sc model.Schedule
		if err := scanSchedule(rows, &sc); err != nil {
			return nil, err
		}
		scs = append(scs, sc)
	}
	return scs, rows.Err()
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
