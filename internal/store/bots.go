package store

import (
	"context"
	"database/sql"
	"fmt"
	"strings"

	"github.com/EnigmaCurry/ratchet/internal/model"
)

const botColumns = `id, pod_id, name, display_name, description, system_prompt, model, vision_model, reasoning_effort, temperature, tts_enabled, tts_voice, tts_style, tts_style_prompt, avatar_head, avatar_config, context_window, default_cwd, env_json, disabled_skills_json, active_checkpoint_id, state, sort_order, archived, created_at`

// latestReplySeqExpr derives a bot's highest "reply" message seq without
// decrypting anything: even encrypted Pods keep role/event_type, non-empty
// (ciphertext) content, and an empty tool_calls_json on the SQLite row.
const latestReplySeqExpr = `COALESCE((
  SELECT MAX(m.seq)
  FROM messages m
  WHERE m.bot_id = bots.id
    AND (
      (m.role = 'assistant' AND m.event_type IN ('', 'assistant_reply') AND m.content != '' AND m.tool_calls_json IN ('', '[]'))
      OR m.event_type IN ('interview_prompt', 'error_notice', 'secret_prompt', 'user_alert')
    )
), 0)`

// activeScheduleCountExpr derives a bot's number of enabled schedules without a
// second query (single-connection DB safety).
const activeScheduleCountExpr = `COALESCE((SELECT COUNT(*) FROM schedules s WHERE s.bot_id = bots.id AND s.enabled = 1 AND bots.archived = 0), 0)`

// podEncryptedExpr derives a bot's Pod encrypted flag inline so a bot row can be
// decoded without a second query (which the single-connection DB forbids while
// a cursor or tx is open).
const podEncryptedExpr = `COALESCE((SELECT p.encrypted FROM pods p WHERE p.id = bots.pod_id), 0)`

// botSelect returns the SELECT clause for a bot row plus its derived
// latest_reply_seq, active_schedule_count, and pod encrypted flag. It must be
// used with a `FROM bots` table (referenced unqualified by botColumns and by the
// `bots.id` alias in latestReplySeqExpr, activeScheduleCountExpr, and
// podEncryptedExpr).
func botSelect() string {
	return botColumns + `, ` + latestReplySeqExpr + `, ` + activeScheduleCountExpr + `, ` + podEncryptedExpr
}

func (s *SQLiteStore) scanBot(sc rowScanner, b *model.Bot) error {
	var envJSON, disabledJSON string
	var sortOrder int
	var archivedInt int
	var createdAt int64
	var podEncrypted int
	if err := sc.Scan(
		&b.ID, &b.PodID, &b.Name, &b.DisplayName, &b.Description, &b.SystemPrompt,
		&b.Model, &b.VisionModel, &b.ReasoningEffort, &b.Temperature, &b.TTSEnabled, &b.TTSVoice, &b.TTSStyle, &b.TTSStylePrompt, &b.AvatarHead, &b.AvatarConfig, &b.ContextWindow, &b.DefaultCwd,
		&envJSON, &disabledJSON, &b.ActiveCheckpointID, &b.State, &sortOrder, &archivedInt, &createdAt,
		&b.LatestReplySeq,
		&b.ActiveScheduleCount,
		&podEncrypted,
	); err != nil {
		return err
	}
	env, err := s.decodeEnvColumn(b.PodID, podEncrypted != 0, "bots.env:"+b.ID, envJSON)
	if err != nil {
		return err
	}
	b.Env = env
	b.DisabledSkills = unmarshalStringSlice(disabledJSON)
	b.SortOrder = sortOrder
	b.Archived = archivedInt != 0
	b.CreatedAt = fromNanos(createdAt)
	return nil
}

func (s *SQLiteStore) botNameExists(ctx context.Context, podID, name, exceptID string) (bool, error) {
	q := `SELECT id FROM bots WHERE pod_id = ? AND name = ?`
	var args []any = []any{podID, name}
	if exceptID != "" {
		q += ` AND id != ?`
		args = append(args, exceptID)
	}
	var id string
	err := s.db.QueryRowContext(ctx, q, args...).Scan(&id)
	if err == sql.ErrNoRows {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	return true, nil
}

// CreateBot inserts a new bot, generating an ID and timestamp when absent.
func (s *SQLiteStore) CreateBot(ctx context.Context, bot model.Bot) (model.Bot, error) {
	if err := validateSlugOrName(bot.Name, "bot name"); err != nil {
		return model.Bot{}, err
	}
	if bot.ID == "" {
		bot.ID = newUUID()
	}
	if bot.CreatedAt.IsZero() {
		bot.CreatedAt = nowUTC()
	}
	exists, err := s.botNameExists(ctx, bot.PodID, bot.Name, "")
	if err != nil {
		return model.Bot{}, err
	}
	if exists {
		return model.Bot{}, fmt.Errorf("store: bot name %q already exists in pod %q", bot.Name, bot.PodID)
	}

	encrypted, err := s.podEncrypted(ctx, bot.PodID)
	if err == ErrNotFound {
		// Let the INSERT below surface the foreign-key violation for a missing Pod.
		encrypted = false
	} else if err != nil {
		return model.Bot{}, err
	}
	envJSON, err := s.encodeEnvForCreate(bot.PodID, encrypted, "bots.env:"+bot.ID, bot.Env)
	if err != nil {
		return model.Bot{}, err
	}
	if bot.SortOrder == 0 {
		if err := s.db.QueryRowContext(ctx, `SELECT COALESCE(MAX(sort_order), 0) + 1 FROM bots WHERE pod_id = ?`, bot.PodID).Scan(&bot.SortOrder); err != nil {
			return model.Bot{}, err
		}
	}

	_, err = s.db.ExecContext(ctx,
		`INSERT INTO bots (`+botColumns+`) VALUES (?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?)`,
		bot.ID, bot.PodID, bot.Name, bot.DisplayName, bot.Description, bot.SystemPrompt,
		bot.Model, bot.VisionModel, bot.ReasoningEffort, bot.Temperature, bot.TTSEnabled, bot.TTSVoice, bot.TTSStyle, bot.TTSStylePrompt, bot.AvatarHead, bot.AvatarConfig, bot.ContextWindow, bot.DefaultCwd,
		envJSON, marshalStringSlice(bot.DisabledSkills), bot.ActiveCheckpointID,
		bot.State, bot.SortOrder, boolInt(bot.Archived), toNanos(bot.CreatedAt),
	)
	if err != nil {
		if isUniqueViolation(err) {
			return model.Bot{}, fmt.Errorf("store: bot name %q already exists in pod %q", bot.Name, bot.PodID)
		}
		return model.Bot{}, err
	}
	return bot, nil
}

// GetBot returns a bot by ID.
func (s *SQLiteStore) GetBot(ctx context.Context, id string) (model.Bot, error) {
	row := s.db.QueryRowContext(ctx, `SELECT `+botSelect()+` FROM bots WHERE bots.id = ?`, id)
	var bot model.Bot
	if err := s.scanBot(row, &bot); err != nil {
		if err == sql.ErrNoRows {
			return model.Bot{}, ErrNotFound
		}
		return model.Bot{}, err
	}
	return bot, nil
}

// GetBotByPodAndName returns a bot by its (pod_id, name) unique key.
func (s *SQLiteStore) GetBotByPodAndName(ctx context.Context, podID, name string) (model.Bot, error) {
	row := s.db.QueryRowContext(ctx, `SELECT `+botSelect()+` FROM bots WHERE bots.pod_id = ? AND bots.name = ?`, podID, name)
	var bot model.Bot
	if err := s.scanBot(row, &bot); err != nil {
		if err == sql.ErrNoRows {
			return model.Bot{}, ErrNotFound
		}
		return model.Bot{}, err
	}
	return bot, nil
}

// ListBotsByPod returns the bots in a pod ordered by sort_order, created_at, then name.
func (s *SQLiteStore) ListBotsByPod(ctx context.Context, podID string) ([]model.Bot, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT `+botSelect()+` FROM bots WHERE bots.pod_id = ? ORDER BY bots.sort_order ASC, bots.created_at ASC, bots.name ASC`, podID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	bots := []model.Bot{}
	for rows.Next() {
		var b model.Bot
		if err := s.scanBot(rows, &b); err != nil {
			return nil, err
		}
		bots = append(bots, b)
	}
	return bots, rows.Err()
}

// ListAllBots returns every bot ordered by pod_id, sort_order, then name.
func (s *SQLiteStore) ListAllBots(ctx context.Context) ([]model.Bot, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT `+botSelect()+` FROM bots ORDER BY bots.pod_id ASC, bots.sort_order ASC, bots.created_at ASC, bots.name ASC`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	bots := []model.Bot{}
	for rows.Next() {
		var b model.Bot
		if err := s.scanBot(rows, &b); err != nil {
			return nil, err
		}
		bots = append(bots, b)
	}
	return bots, rows.Err()
}

// UpdateBot persists every mutable bot field (identified by ID).
func (s *SQLiteStore) UpdateBot(ctx context.Context, bot model.Bot) (model.Bot, error) {
	if bot.ID == "" {
		return model.Bot{}, fmt.Errorf("store: bot id must not be empty")
	}
	if err := validateSlugOrName(bot.Name, "bot name"); err != nil {
		return model.Bot{}, err
	}

	prev, err := s.GetBot(ctx, bot.ID)
	if err != nil {
		return model.Bot{}, err
	}

	exists, err := s.botNameExists(ctx, bot.PodID, bot.Name, bot.ID)
	if err != nil {
		return model.Bot{}, err
	}
	if exists {
		return model.Bot{}, fmt.Errorf("store: bot name %q already exists in pod %q", bot.Name, bot.PodID)
	}

	var existingEnvRaw string
	var encInt int
	var existingSortOrder int
	err = s.db.QueryRowContext(ctx,
		`SELECT b.env_json, p.encrypted, b.sort_order FROM bots b JOIN pods p ON p.id = b.pod_id WHERE b.id = ?`,
		bot.ID).Scan(&existingEnvRaw, &encInt, &existingSortOrder)
	if err == sql.ErrNoRows {
		return model.Bot{}, ErrNotFound
	}
	if err != nil {
		return model.Bot{}, err
	}
	if bot.SortOrder == 0 {
		bot.SortOrder = existingSortOrder
	}
	envJSON, err := s.encodeEnvForUpdate(bot.PodID, encInt != 0, "bots.env:"+bot.ID, bot.Env, existingEnvRaw)
	if err != nil {
		return model.Bot{}, err
	}

	res, err := s.db.ExecContext(ctx,
		`UPDATE bots SET pod_id=?, name=?, display_name=?, description=?, system_prompt=?, model=?, vision_model=?, reasoning_effort=?, temperature=?, tts_enabled=?, tts_voice=?, tts_style=?, tts_style_prompt=?, avatar_head=?, avatar_config=?, context_window=?, default_cwd=?, env_json=?, disabled_skills_json=?, active_checkpoint_id=?, state=?, archived=?, sort_order=? WHERE id=?`,
		bot.PodID, bot.Name, bot.DisplayName, bot.Description, bot.SystemPrompt,
		bot.Model, bot.VisionModel, bot.ReasoningEffort, bot.Temperature, bot.TTSEnabled, bot.TTSVoice, bot.TTSStyle, bot.TTSStylePrompt, bot.AvatarHead, bot.AvatarConfig, bot.ContextWindow, bot.DefaultCwd,
		envJSON, marshalStringSlice(bot.DisabledSkills), bot.ActiveCheckpointID,
		bot.State, boolInt(bot.Archived), bot.SortOrder, bot.ID,
	)
	if err != nil {
		if isUniqueViolation(err) {
			return model.Bot{}, fmt.Errorf("store: bot name %q already exists in pod %q", bot.Name, bot.PodID)
		}
		return model.Bot{}, err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return model.Bot{}, ErrNotFound
	}

	// A bot rename migrates its cached skill paths to the new /workspace/bots/<name>.
	if prev.Name != bot.Name {
		cached, err := s.GetCachedPodSkills(ctx, bot.PodID, prev.Name)
		if err == nil && len(cached) > 0 {
			oldPrefix := "/workspace/bots/" + prev.Name + "/"
			newPrefix := "/workspace/bots/" + bot.Name + "/"
			for i := range cached {
				if strings.HasPrefix(cached[i].SandboxPath, oldPrefix) {
					cached[i].SandboxPath = newPrefix + strings.TrimPrefix(cached[i].SandboxPath, oldPrefix)
				}
			}
			if err := s.SaveCachedPodSkills(ctx, bot.PodID, bot.Name, cached); err != nil {
				return model.Bot{}, err
			}
		}
		// Always remove the stale (pod_id, prev.Name) row, even when empty.
		if _, err := s.db.ExecContext(ctx,
			`DELETE FROM cached_pod_skills WHERE pod_id = ? AND bot_name = ?`,
			bot.PodID, prev.Name); err != nil {
			return model.Bot{}, err
		}
	}

	return s.GetBot(ctx, bot.ID)
}

// UpdateBotState sets a bot's runtime state.
func (s *SQLiteStore) UpdateBotState(ctx context.Context, botID, state string) error {
	res, err := s.db.ExecContext(ctx, `UPDATE bots SET state = ? WHERE id = ?`, state, botID)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return ErrNotFound
	}
	return nil
}

// SetBotActiveCheckpoint points a bot at its latest compaction checkpoint.
func (s *SQLiteStore) SetBotActiveCheckpoint(ctx context.Context, botID, checkpointID string) error {
	res, err := s.db.ExecContext(ctx, `UPDATE bots SET active_checkpoint_id = ? WHERE id = ?`, checkpointID, botID)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return ErrNotFound
	}
	return nil
}

// DeleteBot removes a bot (messages, mailbox, checkpoints cascade) plus the
// caches and FTS rows that have no FK to bots.
func (s *SQLiteStore) DeleteBot(ctx context.Context, id string) error {
	var podID, name string
	if err := s.db.QueryRowContext(ctx, `SELECT pod_id, name FROM bots WHERE id = ?`, id).Scan(&podID, &name); err != nil {
		if err == sql.ErrNoRows {
			return ErrNotFound
		}
		return err
	}
	_, _ = s.db.ExecContext(ctx, `DELETE FROM cached_bot_memory WHERE bot_id = ?`, id)
	_, _ = s.db.ExecContext(ctx, `DELETE FROM messages_fts WHERE bot_id = ?`, id)
	_, _ = s.db.ExecContext(ctx, `DELETE FROM cached_pod_skills WHERE pod_id = ? AND bot_name = ?`, podID, name)
	res, err := s.db.ExecContext(ctx, `DELETE FROM bots WHERE id = ?`, id)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return ErrNotFound
	}
	return nil
}

// ReorderPodBots persists a new drag-and-drop ordering for a Pod's Bots.
// botIDs is the desired full (or partial) order; every supplied ID must belong
// to podID (duplicates are ignored). Unmentioned Bots keep their relative order
// and are appended after the explicitly ordered ones.
func (s *SQLiteStore) ReorderPodBots(ctx context.Context, podID string, botIDs []string) error {
	var podCheck string
	if err := s.db.QueryRowContext(ctx, `SELECT id FROM pods WHERE id = ?`, podID).Scan(&podCheck); err != nil {
		if err == sql.ErrNoRows {
			return ErrNotFound
		}
		return err
	}

	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()

	rows, err := tx.QueryContext(ctx, `SELECT id FROM bots WHERE pod_id = ? ORDER BY sort_order ASC, created_at ASC, name ASC`, podID)
	if err != nil {
		return err
	}
	existing := []string{}
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			rows.Close()
			return err
		}
		existing = append(existing, id)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return err
	}

	existingSet := map[string]bool{}
	for _, id := range existing {
		existingSet[id] = true
	}
	seen := map[string]bool{}
	final := make([]string, 0, len(existing))
	for _, id := range botIDs {
		if !existingSet[id] {
			return fmt.Errorf("bot %q does not belong to pod %q", id, podID)
		}
		if seen[id] {
			continue
		}
		seen[id] = true
		final = append(final, id)
	}
	for _, id := range existing {
		if !seen[id] {
			final = append(final, id)
		}
	}

	for i, id := range final {
		if _, err := tx.ExecContext(ctx, `UPDATE bots SET sort_order = ? WHERE id = ?`, i+1, id); err != nil {
			return err
		}
	}
	return tx.Commit()
}
