package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
)

// LegacyDefaultContextWindow is the context window bots were created with
// before the default was raised.
const LegacyDefaultContextWindow = 32768

const migrationContextWindowDefault = "bots.context_window.legacy_default"

// MigrateLegacyContextWindow moves every bot still on the old default context
// window (exactly LegacyDefaultContextWindow, or unset) to newWindow, leaving
// any other custom value alone. It runs once per database: later calls return
// (0, nil), so a bot later set to 32768 on purpose keeps that value.
func (s *SQLiteStore) MigrateLegacyContextWindow(ctx context.Context, newWindow int) (int64, error) {
	if newWindow <= 0 {
		return 0, nil
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return 0, err
	}
	defer func() { _ = tx.Rollback() }()

	var name string
	err = tx.QueryRowContext(ctx, `SELECT name FROM store_migrations WHERE name = ?`, migrationContextWindowDefault).Scan(&name)
	if err == nil {
		return 0, nil
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return 0, fmt.Errorf("store: read migration marker: %w", err)
	}
	res, err := tx.ExecContext(ctx, `UPDATE bots SET context_window = ? WHERE context_window = ? OR context_window <= 0`, newWindow, LegacyDefaultContextWindow)
	if err != nil {
		return 0, fmt.Errorf("store: migrate bots.context_window: %w", err)
	}
	n, _ := res.RowsAffected()
	if _, err := tx.ExecContext(ctx, `INSERT INTO store_migrations (name, applied_at) VALUES (?, ?)`, migrationContextWindowDefault, toNanos(nowUTC())); err != nil {
		return 0, fmt.Errorf("store: write migration marker: %w", err)
	}
	if err := tx.Commit(); err != nil {
		return 0, err
	}
	return n, nil
}
