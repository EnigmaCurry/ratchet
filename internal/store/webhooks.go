package store

import (
	"context"
	"database/sql"
	"fmt"
	"time"

	"github.com/EnigmaCurry/ratchet/internal/model"
)

const webhookColumns = `id, slug, pod_id, target_bot_id, secret_mode, secret_value, prompt_template, enabled, last_triggered_at, created_at`

func scanWebhook(sc rowScanner, w *model.Webhook) error {
	var lastTriggered sql.NullInt64
	var enabled int
	var createdAt int64
	if err := sc.Scan(
		&w.ID, &w.Slug, &w.PodID, &w.TargetBotID, &w.SecretMode, &w.SecretValue,
		&w.PromptTemplate, &enabled, &lastTriggered, &createdAt,
	); err != nil {
		return err
	}
	w.Enabled = enabled != 0
	if lastTriggered.Valid {
		t := fromNanos(lastTriggered.Int64)
		w.LastTriggeredAt = &t
	}
	w.CreatedAt = fromNanos(createdAt)
	return nil
}

// CreateWebhook inserts a webhook, generating an ID/timestamp when absent.
func (s *SQLiteStore) CreateWebhook(ctx context.Context, wh model.Webhook) (model.Webhook, error) {
	if err := validateSlugOrName(wh.Slug, "webhook slug"); err != nil {
		return model.Webhook{}, err
	}
	if wh.ID == "" {
		wh.ID = newUUID()
	}
	if wh.CreatedAt.IsZero() {
		wh.CreatedAt = nowUTC()
	}

	var existing string
	err := s.db.QueryRowContext(ctx, `SELECT id FROM webhooks WHERE slug = ?`, wh.Slug).Scan(&existing)
	if err == nil {
		return model.Webhook{}, fmt.Errorf("store: webhook slug %q already exists", wh.Slug)
	}
	if err != sql.ErrNoRows {
		return model.Webhook{}, err
	}

	_, err = s.db.ExecContext(ctx,
		`INSERT INTO webhooks (`+webhookColumns+`) VALUES (?,?,?,?,?,?,?,?,?,?)`,
		wh.ID, wh.Slug, wh.PodID, wh.TargetBotID, wh.SecretMode, wh.SecretValue,
		wh.PromptTemplate, boolInt(wh.Enabled), nil, toNanos(wh.CreatedAt),
	)
	if err != nil {
		if isUniqueViolation(err) {
			return model.Webhook{}, fmt.Errorf("store: webhook slug %q already exists", wh.Slug)
		}
		return model.Webhook{}, err
	}
	return wh, nil
}

// GetWebhook returns a webhook by ID.
func (s *SQLiteStore) GetWebhook(ctx context.Context, id string) (model.Webhook, error) {
	row := s.db.QueryRowContext(ctx, `SELECT `+webhookColumns+` FROM webhooks WHERE id = ?`, id)
	var wh model.Webhook
	if err := scanWebhook(row, &wh); err != nil {
		if err == sql.ErrNoRows {
			return model.Webhook{}, ErrNotFound
		}
		return model.Webhook{}, err
	}
	return wh, nil
}

// GetWebhookBySlug returns a webhook by its unique slug.
func (s *SQLiteStore) GetWebhookBySlug(ctx context.Context, slug string) (model.Webhook, error) {
	row := s.db.QueryRowContext(ctx, `SELECT `+webhookColumns+` FROM webhooks WHERE slug = ?`, slug)
	var wh model.Webhook
	if err := scanWebhook(row, &wh); err != nil {
		if err == sql.ErrNoRows {
			return model.Webhook{}, ErrNotFound
		}
		return model.Webhook{}, err
	}
	return wh, nil
}

// ListWebhooksByPod returns a pod's webhooks ordered by slug.
func (s *SQLiteStore) ListWebhooksByPod(ctx context.Context, podID string) ([]model.Webhook, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT `+webhookColumns+` FROM webhooks WHERE pod_id = ? ORDER BY slug ASC`, podID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	whs := []model.Webhook{}
	for rows.Next() {
		var wh model.Webhook
		if err := scanWebhook(rows, &wh); err != nil {
			return nil, err
		}
		whs = append(whs, wh)
	}
	return whs, rows.Err()
}

// UpdateWebhook persists mutable webhook fields (identified by ID).
func (s *SQLiteStore) UpdateWebhook(ctx context.Context, wh model.Webhook) (model.Webhook, error) {
	if wh.ID == "" {
		return model.Webhook{}, fmt.Errorf("store: webhook id must not be empty")
	}
	if err := validateSlugOrName(wh.Slug, "webhook slug"); err != nil {
		return model.Webhook{}, err
	}

	var dupID string
	err := s.db.QueryRowContext(ctx, `SELECT id FROM webhooks WHERE slug = ? AND id != ?`, wh.Slug, wh.ID).Scan(&dupID)
	if err == nil {
		return model.Webhook{}, fmt.Errorf("store: webhook slug %q already exists", wh.Slug)
	}
	if err != sql.ErrNoRows {
		return model.Webhook{}, err
	}

	res, err := s.db.ExecContext(ctx,
		`UPDATE webhooks SET slug=?, pod_id=?, target_bot_id=?, secret_mode=?, secret_value=?, prompt_template=?, enabled=? WHERE id=?`,
		wh.Slug, wh.PodID, wh.TargetBotID, wh.SecretMode, wh.SecretValue,
		wh.PromptTemplate, boolInt(wh.Enabled), wh.ID,
	)
	if err != nil {
		if isUniqueViolation(err) {
			return model.Webhook{}, fmt.Errorf("store: webhook slug %q already exists", wh.Slug)
		}
		return model.Webhook{}, err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return model.Webhook{}, ErrNotFound
	}
	return s.GetWebhook(ctx, wh.ID)
}

// TouchWebhookTriggered records the last time a webhook fired.
func (s *SQLiteStore) TouchWebhookTriggered(ctx context.Context, id string, at time.Time) error {
	res, err := s.db.ExecContext(ctx, `UPDATE webhooks SET last_triggered_at = ? WHERE id = ?`, toNanos(at), id)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return ErrNotFound
	}
	return nil
}

// DeleteWebhook removes a webhook.
func (s *SQLiteStore) DeleteWebhook(ctx context.Context, id string) error {
	res, err := s.db.ExecContext(ctx, `DELETE FROM webhooks WHERE id = ?`, id)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return ErrNotFound
	}
	return nil
}
