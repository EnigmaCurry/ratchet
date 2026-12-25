package store

import (
	"context"
	"database/sql"
	"fmt"
	"log"
	"time"

	"github.com/EnigmaCurry/ratchet/internal/model"
	"github.com/EnigmaCurry/ratchet/internal/secrets"
)

const webhookColumns = `id, slug, pod_id, target_bot_id, secret_mode, secret_value, prompt_template, enabled, last_triggered_at, created_at`

func (s *SQLiteStore) scanWebhook(sc rowScanner, w *model.Webhook) error {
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
	w.SecretUnreadable = !s.unseal(&w.SecretValue, webhookAAD(w.PodID, w.ID))
	return nil
}

// CreateWebhook inserts a webhook, generating an ID/timestamp when absent.
func (s *SQLiteStore) CreateWebhook(ctx context.Context, wh model.Webhook) (model.Webhook, error) {
	if err := validateSlugOrName(wh.Slug, "webhook slug"); err != nil {
		return model.Webhook{}, err
	}
	if model.NoWebhookSecret(wh.SecretValue) {
		return model.Webhook{}, model.ErrWebhookNeedsSecret
	}
	if model.ShortWebhookSecret(wh.SecretValue) {
		return model.Webhook{}, model.ErrWebhookSecretShort
	}
	if !model.KnownWebhookSecretMode(wh.SecretMode) {
		return model.Webhook{}, model.ErrWebhookSecretMode
	}
	if wh.ID == "" {
		wh.ID = newUUID()
	}
	if wh.CreatedAt.IsZero() {
		wh.CreatedAt = nowUTC()
	}

	secret, err := s.sealing()(wh.SecretValue, webhookAAD(wh.PodID, wh.ID))
	if err != nil {
		return model.Webhook{}, err
	}
	var existing string
	err = s.db.QueryRowContext(ctx, `SELECT id FROM webhooks WHERE slug = ?`, wh.Slug).Scan(&existing)
	if err == nil {
		return model.Webhook{}, fmt.Errorf("store: webhook slug %q already exists", wh.Slug)
	}
	if err != sql.ErrNoRows {
		return model.Webhook{}, err
	}

	_, err = s.db.ExecContext(ctx,
		`INSERT INTO webhooks (`+webhookColumns+`) VALUES (?,?,?,?,?,?,?,?,?,?)`,
		wh.ID, wh.Slug, wh.PodID, wh.TargetBotID, wh.SecretMode, secret,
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
	if err := s.scanWebhook(row, &wh); err != nil {
		if err == sql.ErrNoRows {
			return model.Webhook{}, ErrNotFound
		}
		return model.Webhook{}, err
	}
	return wh, nil
}

// GetWebhookBySlug returns a webhook by its unique slug, for a delivery: it fails if the
// secret to check that with cannot be read.
func (s *SQLiteStore) GetWebhookBySlug(ctx context.Context, slug string) (model.Webhook, error) {
	row := s.db.QueryRowContext(ctx, `SELECT `+webhookColumns+` FROM webhooks WHERE slug = ?`, slug)
	var wh model.Webhook
	if err := s.scanWebhook(row, &wh); err != nil {
		if err == sql.ErrNoRows {
			return model.Webhook{}, ErrNotFound
		}
		return model.Webhook{}, err
	}
	if wh.SecretUnreadable {
		log.Printf("ratchet [ERROR] store: a delivery is refused, as the secret of webhook %s does not open with the secrets key file: restore the right file, or enter the secret again", wh.ID)
		return model.Webhook{}, fmt.Errorf("store: the secret of webhook %q cannot be read: %w", wh.ID, secrets.ErrKeyUnavailable)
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
		if err := s.scanWebhook(rows, &wh); err != nil {
			return nil, err
		}
		whs = append(whs, wh)
	}
	return whs, rows.Err()
}

// WebhookFaults are the enabled webhooks of existing Pods that could not be stored like this
// now, each kind by slug. One can be of two kinds.
type WebhookFaults struct {
	NoSecret, UnknownMode []model.Webhook // these accept no delivery
	ShortSecret           []model.Webhook // but not none; these work
	Unreadable            int             // whose secret cannot be read, and so is not judged
}

// WebhookFaults returns those that an older version stored, and how many it cannot judge.
func (s *SQLiteStore) WebhookFaults(ctx context.Context) (faults WebhookFaults, err error) {
	rows, err := s.db.QueryContext(ctx, `SELECT `+webhookColumns+` FROM webhooks WHERE enabled != 0 AND pod_id IN (SELECT id FROM pods) ORDER BY slug`)
	if err != nil {
		return faults, err
	}
	defer rows.Close()
	for rows.Next() {
		var wh model.Webhook
		if err := s.scanWebhook(rows, &wh); err != nil {
			return faults, err
		}
		if wh.SecretUnreadable {
			faults.Unreadable++
		} else if model.NoWebhookSecret(wh.SecretValue) {
			faults.NoSecret = append(faults.NoSecret, wh)
		} else if model.ShortWebhookSecret(wh.SecretValue) {
			faults.ShortSecret = append(faults.ShortSecret, wh)
		}
		if !model.KnownWebhookSecretMode(wh.SecretMode) {
			faults.UnknownMode = append(faults.UnknownMode, wh)
		}
	}
	return faults, rows.Err()
}

// EditWebhook writes the settings of a webhook that edit names, as model.Store says. One
// that has no secret, and gets none, can only be disabled.
func (s *SQLiteStore) EditWebhook(ctx context.Context, id string, edit func(current model.Webhook) (model.WebhookChange, error)) (before, after model.Webhook, err error) {
	seal := s.sealing()
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return before, after, err
	}
	defer tx.Rollback()
	read := func(wh *model.Webhook) error {
		err := s.scanWebhook(tx.QueryRowContext(ctx, `SELECT `+webhookColumns+` FROM webhooks WHERE id = ?`, id), wh)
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
	if err := sealIf(&columns, "secret_value", c.SecretValue, seal, webhookAAD(before.PodID, id)); err != nil {
		return before, after, err
	}
	setIf(&columns, "prompt_template", c.PromptTemplate)
	setBoolIf(&columns, "enabled", c.Enabled)
	none := !before.SecretUnreadable && model.NoWebhookSecret(before.SecretValue)
	if c.SecretValue != nil {
		none = model.NoWebhookSecret(*c.SecretValue)
	}
	if none {
		enabled := before.Enabled
		if c.Enabled != nil {
			enabled = *c.Enabled
		}
		if onlyEnabled := c == (model.WebhookChange{Enabled: c.Enabled}); enabled || !onlyEnabled {
			return before, after, model.ErrWebhookNeedsSecret
		}
	}
	if c.SecretValue != nil && model.ShortWebhookSecret(*c.SecretValue) {
		return before, after, model.ErrWebhookSecretShort
	}
	if c.SecretMode != nil && !model.KnownWebhookSecretMode(*c.SecretMode) {
		return before, after, model.ErrWebhookSecretMode
	}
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
