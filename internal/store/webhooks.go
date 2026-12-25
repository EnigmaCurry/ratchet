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

// EditWebhook writes the settings of a webhook that edit names, as model.Store says.
func (s *SQLiteStore) EditWebhook(ctx context.Context, id string, edit func(current model.Webhook) (model.WebhookChange, error)) (before, after model.Webhook, err error) {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return before, after, err
	}
	defer tx.Rollback()
	read := func(wh *model.Webhook) error {
		err := scanWebhook(tx.QueryRowContext(ctx, `SELECT `+webhookColumns+` FROM webhooks WHERE id = ?`, id), wh)
		if err == sql.ErrNoRows {
			return ErrNotFound
		}
		return err
	}
	if err := read(&before); err != nil {
		return before, after, err
	}
	c, err := edit(before)
	if err != nil {
		return before, after, err
	}

	var columns columnSet
	if c.Slug != nil {
		if err := validateSlugOrName(*c.Slug, "webhook slug"); err != nil {
			return before, after, err
		}
		columns.set("slug", *c.Slug)
	}
	setIf(&columns, "target_bot_id", c.TargetBotID)
	setIf(&columns, "secret_mode", c.SecretMode)
	setIf(&columns, "secret_value", c.SecretValue)
	setIf(&columns, "prompt_template", c.PromptTemplate)
	setBoolIf(&columns, "enabled", c.Enabled)
	if len(columns.names) == 0 {
		return before, before, tx.Commit()
	}
	if err := columns.update(ctx, tx, "webhooks", "id", id); err != nil {
		if isUniqueViolation(err) {
			return before, after, fmt.Errorf("store: webhook slug %q already exists", *c.Slug)
		}
		return before, after, err
	}
	if err := read(&after); err != nil {
		return before, after, err
	}
	return before, after, tx.Commit()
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
