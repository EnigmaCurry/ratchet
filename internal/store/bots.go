package store

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"fmt"
	"strings"
	"time"

	"github.com/EnigmaCurry/ratchet/internal/model"
	"github.com/EnigmaCurry/ratchet/internal/vault"
)

const botColumns = `id, pod_id, name, display_name, description, system_prompt, model, vision_model, llm_model_id, vision_llm_model_id, task_llm_model_id, task_share_parent_context, reasoning_effort, temperature, tts_enabled, tts_voice, tts_style, tts_style_prompt, avatar_head, avatar_config, context_window, default_cwd, env_json, disabled_skills_json, active_checkpoint_id, state, sort_order, archived, created_at, kind, parent_bot_id, task_title, task_title_manual, task_description, task_status, task_seq, task_closed_at, task_result, task_context_snapshot, task_origin, task_reported_to_parent, task_description_manual, task_mode, disable_auto_tasks, task_requester_bot_id, task_requester_pod_id, task_requester_chain_id, task_requester_hop, task_requester_task_id, task_fallback_noticed_key, holds_parent_context`

// maxTaskNameLen keeps task internal names within the restorable bot slug
// length (63 chars, matching the server's archivedBotName limit).
const maxTaskNameLen = 63

// taskInternalName computes a task's internal slug "<parent>--t<N>", truncated
// to maxTaskNameLen. When the parent prefix is too long, the base is shortened
// and a stable 6-hex hash of the FULL parent name is inserted so two distinct
// long parents sharing a prefix never collide.
func taskInternalName(parentName string, seq int) string {
	suffix := fmt.Sprintf("--t%d", seq)
	if len(parentName)+len(suffix) <= maxTaskNameLen {
		return parentName + suffix
	}
	hash := shortNameHash(parentName)
	keep := maxTaskNameLen - len(suffix) - len(hash) - 1 // "-" separator
	if keep < 0 {
		keep = 0
	}
	base := parentName
	if len(base) > keep {
		base = strings.TrimRight(base[:keep], "-_")
	}
	return base + "-" + hash + suffix
}

func shortNameHash(s string) string {
	sum := sha256.Sum256([]byte(s))
	return hex.EncodeToString(sum[:3])
}

func normalizeTaskMode(mode, origin string) (string, error) {
	mode = strings.TrimSpace(mode)
	if mode == "" {
		if origin == model.TaskOriginBot {
			return model.TaskModeOneOff, nil
		}
		return model.TaskModeOpenEnded, nil
	}
	if mode != model.TaskModeOneOff && mode != model.TaskModeOpenEnded {
		return "", fmt.Errorf("store: invalid task mode %q", mode)
	}
	return mode, nil
}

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
	var taskTitleRaw, taskDescRaw, taskResultRaw, taskSnapshotRaw string
	var taskTitleManualInt, taskDescManualInt int
	var taskSeq int
	var taskClosedAt int64
	var taskOrigin, taskMode string
	var taskReportedToParentInt, disableAutoTasksInt, taskShareParentContextInt, holdsParentContextInt int
	if err := sc.Scan(
		&b.ID, &b.PodID, &b.Name, &b.DisplayName, &b.Description, &b.SystemPrompt,
		&b.Model, &b.VisionModel, &b.LLMModelID, &b.VisionLLMModelID, &b.TaskLLMModelID, &taskShareParentContextInt, &b.ReasoningEffort, &b.Temperature, &b.TTSEnabled, &b.TTSVoice, &b.TTSStyle, &b.TTSStylePrompt, &b.AvatarHead, &b.AvatarConfig, &b.ContextWindow, &b.DefaultCwd,
		&envJSON, &disabledJSON, &b.ActiveCheckpointID, &b.State, &sortOrder, &archivedInt, &createdAt,
		&b.Kind, &b.ParentBotID, &taskTitleRaw, &taskTitleManualInt, &taskDescRaw, &b.TaskStatus, &taskSeq, &taskClosedAt, &taskResultRaw, &taskSnapshotRaw, &taskOrigin, &taskReportedToParentInt, &taskDescManualInt, &taskMode, &disableAutoTasksInt,
		&b.TaskRequesterBotID, &b.TaskRequesterPodID, &b.TaskRequesterChainID, &b.TaskRequesterHop, &b.TaskRequesterTaskID, &b.TaskFallbackNoticedKey, &holdsParentContextInt,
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

	encrypted := podEncrypted != 0
	if b.TaskTitle, err = s.decodeTaskTextField(b.PodID, encrypted, taskTitleScope, taskTitleRaw); err != nil {
		return err
	}
	if b.TaskDescription, err = s.decodeTaskTextField(b.PodID, encrypted, taskDescriptionScope, taskDescRaw); err != nil {
		return err
	}
	if b.TaskResult, err = s.decodeTaskTextField(b.PodID, encrypted, taskResultScope, taskResultRaw); err != nil {
		return err
	}
	if b.TaskContextSnapshot, err = s.decodeTaskTextField(b.PodID, encrypted, taskContextScope, taskSnapshotRaw); err != nil {
		return err
	}
	b.TaskTitleManual = taskTitleManualInt != 0
	b.TaskDescriptionManual = taskDescManualInt != 0
	b.TaskSeq = taskSeq
	b.TaskOrigin = taskOrigin
	b.TaskMode = taskMode
	b.TaskReportedToParent = taskReportedToParentInt != 0
	b.DisableAutoTasks = disableAutoTasksInt != 0
	b.TaskShareParentContext = taskShareParentContextInt != 0
	b.HoldsParentContext = holdsParentContextInt != 0
	if taskClosedAt != 0 {
		t := fromNanos(taskClosedAt)
		b.TaskClosedAt = &t
	}
	return nil
}

// botNameExists reports whether any bot OR task in podID already uses name.
// Tasks are deliberately included so a regular bot can never collide with a
// task's internal "<parent>--t<N>" name.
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
		if err := s.db.QueryRowContext(ctx, `SELECT COALESCE(MAX(sort_order), 0) + 1 FROM bots WHERE pod_id = ? AND kind = ?`, bot.PodID, model.BotKindBot).Scan(&bot.SortOrder); err != nil {
			return model.Bot{}, err
		}
	}

	bot.Kind = model.BotKindBot
	_, err = s.db.ExecContext(ctx,
		`INSERT INTO bots (`+botColumns+`) VALUES (?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?)`,
		bot.ID, bot.PodID, bot.Name, bot.DisplayName, bot.Description, bot.SystemPrompt,
		bot.Model, bot.VisionModel, bot.LLMModelID, bot.VisionLLMModelID, bot.TaskLLMModelID, boolInt(bot.TaskShareParentContext), bot.ReasoningEffort, bot.Temperature, bot.TTSEnabled, bot.TTSVoice, bot.TTSStyle, bot.TTSStylePrompt, bot.AvatarHead, bot.AvatarConfig, bot.ContextWindow, bot.DefaultCwd,
		envJSON, marshalStringSlice(bot.DisabledSkills), bot.ActiveCheckpointID,
		bot.State, bot.SortOrder, boolInt(bot.Archived), toNanos(bot.CreatedAt),
		bot.Kind, "", "", 0, "", "", 0, 0, "", "", "", 0, 0, "", boolInt(bot.DisableAutoTasks),
		"", "", "", 0, "", "", 0,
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
	row := s.reader(ctx).QueryRowContext(ctx, `SELECT `+botSelect()+` FROM bots WHERE bots.id = ?`, id)
	var bot model.Bot
	if err := s.scanBot(row, &bot); err != nil {
		if err == sql.ErrNoRows {
			return model.Bot{}, ErrNotFound
		}
		return model.Bot{}, err
	}
	return bot, nil
}

// GetBotByPodAndName returns a real bot by its (pod_id, name) unique key.
// Tasks are excluded: a task is looked up via LookupTaskByChain or the task
// list methods, never by its internal name.
func (s *SQLiteStore) GetBotByPodAndName(ctx context.Context, podID, name string) (model.Bot, error) {
	row := s.db.QueryRowContext(ctx, `SELECT `+botSelect()+` FROM bots WHERE bots.pod_id = ? AND bots.name = ? AND bots.kind = ?`, podID, name, model.BotKindBot)
	var bot model.Bot
	if err := s.scanBot(row, &bot); err != nil {
		if err == sql.ErrNoRows {
			return model.Bot{}, ErrNotFound
		}
		return model.Bot{}, err
	}
	return bot, nil
}

// ListBotsByPod returns the real bots (excluding tasks) in a pod ordered by
// sort_order, created_at, then name.
func (s *SQLiteStore) ListBotsByPod(ctx context.Context, podID string) ([]model.Bot, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT `+botSelect()+` FROM bots WHERE bots.pod_id = ? AND bots.kind = ? ORDER BY bots.sort_order ASC, bots.created_at ASC, bots.name ASC`, podID, model.BotKindBot)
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

// ListAllBots returns every real bot (excluding tasks) ordered by pod_id,
// sort_order, then name. Both callers (engine startup state healing and the
// allowed cross-pod target roster) operate on real bots only, so tasks are
// deliberately excluded rather than being woken or offered as message targets.
func (s *SQLiteStore) ListAllBots(ctx context.Context) ([]model.Bot, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT `+botSelect()+` FROM bots WHERE bots.kind = ? ORDER BY bots.pod_id ASC, bots.sort_order ASC, bots.created_at ASC, bots.name ASC`, model.BotKindBot)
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

// UpdateBot persists the settings of bot, all of them, and what of them someone else has
// stored since bot was read is lost: a request uses EditBot.
func (s *SQLiteStore) UpdateBot(ctx context.Context, bot model.Bot) (model.Bot, error) {
	if bot.ID == "" {
		return model.Bot{}, fmt.Errorf("store: bot id must not be empty")
	}
	c := model.BotChange{
		Name: &bot.Name, DisplayName: &bot.DisplayName, Description: &bot.Description, SystemPrompt: &bot.SystemPrompt,
		Model: &bot.Model, VisionModel: &bot.VisionModel, LLMModelID: &bot.LLMModelID, VisionLLMModelID: &bot.VisionLLMModelID,
		TaskLLMModelID: &bot.TaskLLMModelID, TaskShareParentContext: &bot.TaskShareParentContext, ReasoningEffort: &bot.ReasoningEffort,
		Temperature: &bot.Temperature, TTSEnabled: &bot.TTSEnabled, TTSVoice: &bot.TTSVoice, TTSStyle: &bot.TTSStyle, TTSStylePrompt: &bot.TTSStylePrompt,
		AvatarHead: &bot.AvatarHead, AvatarConfig: &bot.AvatarConfig, ContextWindow: &bot.ContextWindow, DefaultCwd: &bot.DefaultCwd,
		Env: &bot.Env, DisabledSkills: &bot.DisabledSkills, State: &bot.State, Archived: &bot.Archived, DisableAutoTasks: &bot.DisableAutoTasks,
	}
	if bot.SortOrder != 0 {
		c.SortOrder = &bot.SortOrder
	}
	_, after, err := s.EditBot(ctx, bot.ID, func(model.Bot) (model.BotChange, error) { return c, nil })
	return after, err
}

// EditBot writes the settings that edit names, as model.Store says. Archiving drops the
// queued events of the bot and its tasks in the same transaction, and notes that in
// their logs (Bot.ArchiveNotes). It closes the one-off tasks that lose events, and tells
// the other bots that wait for an answer. Unarchiving drops and notes events that an older
// version left queued; it also skips the schedules that came due meanwhile, and notes
// that too.
func (s *SQLiteStore) EditBot(ctx context.Context, botID string, edit func(current model.Bot) (model.BotChange, error)) (before, after model.Bot, err error) {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return before, after, err
	}
	defer tx.Rollback()
	read := func(bot *model.Bot) error {
		err := s.scanBot(tx.QueryRowContext(ctx, `SELECT `+botSelect()+` FROM bots WHERE bots.id = ?`, botID), bot)
		if err == sql.ErrNoRows {
			return ErrNotFound
		}
		return err
	}
	var current model.Bot
	if err := read(&current); err != nil {
		return before, after, err
	}
	if current.IsTask() {
		return before, after, fmt.Errorf("store: cannot edit task %q as a bot; use UpdateTaskMetadata/UpdateTaskTitle/CloseTask/ReopenTask", botID)
	}
	change, err := edit(current)
	if err != nil {
		return before, after, err
	}
	var envRaw, podSlug string
	var encrypted bool
	if err := tx.QueryRowContext(ctx, `SELECT b.env_json, p.encrypted, p.slug FROM bots b JOIN pods p ON p.id = b.pod_id WHERE b.id = ?`,
		botID).Scan(&envRaw, &encrypted, &podSlug); err != nil {
		return before, after, err
	}
	columns, args, err := s.botChangeColumns(current, change, encrypted, envRaw)
	if err != nil {
		return before, after, err
	}
	if len(columns) == 0 {
		return current, current, tx.Commit()
	}
	if _, err := tx.ExecContext(ctx, `UPDATE bots SET `+strings.Join(columns, " = ?, ")+` = ? WHERE id = ?`, append(args, botID)...); err != nil {
		if isUniqueViolation(err) {
			return before, after, fmt.Errorf("store: bot name %q already exists in pod %q", *change.Name, current.PodID)
		}
		return before, after, err
	}
	var changed model.Bot
	if err := read(&changed); err != nil {
		return before, after, err
	}
	// Cascade a parent rename/archive/unarchive to its child tasks, preserving
	// each task's own open/closed status (only name and archived change). A name
	// collision there rolls back all of it.
	renamed, archiving := current.Name != changed.Name, current.Archived != changed.Archived
	if renamed || archiving {
		if err := cascadeParentNameToTasks(ctx, tx, botID, changed.Name, changed.Archived); err != nil {
			return before, after, err
		}
	}
	var notes []model.Message
	if archiving {
		var cut cutWork
		if changed.Archived {
			if cut, err = s.findCutWork(ctx, tx, changed, encrypted); err != nil {
				return before, after, err
			}
		}
		if notes, err = s.dropQueuedEvents(ctx, tx, changed, podSlug, encrypted); err != nil {
			return before, after, err
		}
		closed, err := s.closeCutTasks(ctx, tx, cut.tasks, encrypted)
		if err != nil {
			return before, after, err
		}
		told, err := s.tellRequesters(ctx, tx, changed, current.Name, podSlug, cut.requests)
		if err != nil {
			return before, after, err
		}
		notes = append(append(notes, closed...), told...)
	}
	if archiving && !changed.Archived {
		missed, err := s.skipMissedSchedules(ctx, tx, changed, podSlug, encrypted, time.Now())
		if err != nil {
			return before, after, err
		}
		notes = append(notes, missed...)
	}
	if archiving {
		if err := read(&changed); err != nil { // its state may be another
			return before, after, err
		}
	}
	if err := tx.Commit(); err != nil {
		return before, after, err
	}
	if renamed {
		if err := s.renameCachedSkills(ctx, current.PodID, current.Name, changed.Name); err != nil {
			return before, after, err
		}
	}
	changed.ArchiveNotes = notes
	return current, changed, nil
}

// botChangeColumns returns the columns that c changes of the bot current, and their
// values. envRaw is its environment as it is stored.
func (s *SQLiteStore) botChangeColumns(current model.Bot, c model.BotChange, encrypted bool, envRaw string) (columns []string, args []any, err error) {
	set := func(column string, value any) {
		columns, args = append(columns, column), append(args, value)
	}
	setString := func(column string, value *string) {
		if value != nil {
			set(column, *value)
		}
	}
	setBool := func(column string, value *bool) {
		if value != nil {
			set(column, boolInt(*value))
		}
	}
	setInt := func(column string, value *int) {
		if value != nil {
			set(column, *value)
		}
	}
	if c.Name != nil {
		if err := validateSlugOrName(*c.Name, "bot name"); err != nil {
			return nil, nil, err
		}
		set("name", *c.Name)
	}
	setString("display_name", c.DisplayName)
	setString("description", c.Description)
	setString("system_prompt", c.SystemPrompt)
	setString("model", c.Model)
	setString("vision_model", c.VisionModel)
	setString("llm_model_id", c.LLMModelID)
	setString("vision_llm_model_id", c.VisionLLMModelID)
	setString("task_llm_model_id", c.TaskLLMModelID)
	setBool("task_share_parent_context", c.TaskShareParentContext)
	setString("reasoning_effort", c.ReasoningEffort)
	if c.Temperature != nil {
		set("temperature", *c.Temperature)
	}
	setBool("tts_enabled", c.TTSEnabled)
	setString("tts_voice", c.TTSVoice)
	setString("tts_style", c.TTSStyle)
	setString("tts_style_prompt", c.TTSStylePrompt)
	setString("avatar_head", c.AvatarHead)
	setString("avatar_config", c.AvatarConfig)
	setInt("context_window", c.ContextWindow)
	setString("default_cwd", c.DefaultCwd)
	if c.Env != nil {
		raw, err := s.encodeEnvForUpdate(current.PodID, encrypted, "bots.env:"+current.ID, *c.Env, envRaw)
		if err != nil {
			return nil, nil, err
		}
		set("env_json", raw)
	}
	if c.DisabledSkills != nil {
		set("disabled_skills_json", marshalStringSlice(*c.DisabledSkills))
	}
	setString("state", c.State)
	setBool("archived", c.Archived)
	setInt("sort_order", c.SortOrder)
	setBool("disable_auto_tasks", c.DisableAutoTasks)
	return columns, args, nil
}

// renameCachedSkills moves the cached skill paths of a renamed bot to its new
// /workspace/bots/<name>.
func (s *SQLiteStore) renameCachedSkills(ctx context.Context, podID, oldName, newName string) error {
	cached, err := s.GetCachedPodSkills(ctx, podID, oldName)
	if err == nil && len(cached) > 0 {
		oldPrefix := "/workspace/bots/" + oldName + "/"
		newPrefix := "/workspace/bots/" + newName + "/"
		for i := range cached {
			if strings.HasPrefix(cached[i].SandboxPath, oldPrefix) {
				cached[i].SandboxPath = newPrefix + strings.TrimPrefix(cached[i].SandboxPath, oldPrefix)
			}
		}
		if err := s.SaveCachedPodSkills(ctx, podID, newName, cached); err != nil {
			return err
		}
	}
	// Always remove the stale row of the old name, even when empty.
	_, err = s.db.ExecContext(ctx, `DELETE FROM cached_pod_skills WHERE pod_id = ? AND bot_name = ?`, podID, oldName)
	return err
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
// caches and FTS rows that have no FK to bots. Deleting a parent bot also
// cascades to its child tasks and their dependent data/caches.
func (s *SQLiteStore) DeleteBot(ctx context.Context, id string) error {
	var podID string
	if err := s.db.QueryRowContext(ctx, `SELECT pod_id FROM bots WHERE id = ?`, id).Scan(&podID); err != nil {
		if err == sql.ErrNoRows {
			return ErrNotFound
		}
		return err
	}
	// Clear caches and FTS rows for the bot and any child tasks (none of these
	// tables has a FK to bots).
	_, _ = s.db.ExecContext(ctx, `DELETE FROM cached_bot_memory WHERE bot_id IN (SELECT id FROM bots WHERE id = ? OR parent_bot_id = ?)`, id, id)
	_, _ = s.db.ExecContext(ctx, `DELETE FROM messages_fts WHERE bot_id IN (SELECT id FROM bots WHERE id = ? OR parent_bot_id = ?)`, id, id)
	_, _ = s.db.ExecContext(ctx, `DELETE FROM cached_pod_skills WHERE pod_id = ? AND bot_name IN (SELECT name FROM bots WHERE id = ? OR parent_bot_id = ?)`, podID, id, id)
	// Child tasks first so their messages/mailbox/task_chains cascade.
	_, _ = s.db.ExecContext(ctx, `DELETE FROM bots WHERE parent_bot_id = ? AND kind = ?`, id, model.BotKindTask)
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

	rows, err := tx.QueryContext(ctx, `SELECT id FROM bots WHERE pod_id = ? AND kind = ? ORDER BY sort_order ASC, created_at ASC, name ASC`, podID, model.BotKindBot)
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

// --- Bot tasks -------------------------------------------------------------

// dbExecer is the subset of *sql.DB and *sql.Tx used by the cascade so it can
// run inside EditBot's transaction.
type dbExecer interface {
	QueryContext(ctx context.Context, query string, args ...any) (*sql.Rows, error)
	ExecContext(ctx context.Context, query string, args ...any) (sql.Result, error)
}

// cascadeParentNameToTasks renames a parent bot's child tasks to follow the
// parent's new name (and mirrors its archived flag), preserving each task's own
// task_status untouched.
func cascadeParentNameToTasks(ctx context.Context, exe dbExecer, parentBotID, newParentName string, archived bool) error {
	rows, err := exe.QueryContext(ctx, `SELECT id, task_seq FROM bots WHERE parent_bot_id = ? AND kind = ?`, parentBotID, model.BotKindTask)
	if err != nil {
		return err
	}
	type child struct {
		id  string
		seq int
	}
	children := []child{}
	for rows.Next() {
		var c child
		if err := rows.Scan(&c.id, &c.seq); err != nil {
			rows.Close()
			return err
		}
		children = append(children, c)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return err
	}
	for _, c := range children {
		name := taskInternalName(newParentName, c.seq)
		if _, err := exe.ExecContext(ctx, `UPDATE bots SET name = ?, archived = ? WHERE id = ?`, name, boolInt(archived), c.id); err != nil {
			return err
		}
	}
	return nil
}

// CreateTask inserts a task child for a parent bot, allocating a monotonic
// task_seq that is never reused even after the highest closed task is deleted.
func (s *SQLiteStore) CreateTask(ctx context.Context, task model.Bot) (model.Bot, error) {
	if task.ParentBotID == "" {
		return model.Bot{}, fmt.Errorf("store: task parent_bot_id must not be empty")
	}
	parent, err := s.GetBot(ctx, task.ParentBotID)
	if err != nil {
		return model.Bot{}, err
	}
	if parent.IsTask() {
		return model.Bot{}, fmt.Errorf("store: task parent %q is not a bot", task.ParentBotID)
	}
	encrypted, err := s.podEncrypted(ctx, parent.PodID)
	if err != nil {
		return model.Bot{}, err
	}
	titleRaw, err := s.sealTaskTextField(parent.PodID, encrypted, taskTitleScope, task.TaskTitle, "")
	if err != nil {
		return model.Bot{}, err
	}
	descRaw, err := s.sealTaskTextField(parent.PodID, encrypted, taskDescriptionScope, task.TaskDescription, "")
	if err != nil {
		return model.Bot{}, err
	}
	// A fresh task starts with no result and no frozen context snapshot.
	resultRaw, err := s.sealTaskTextField(parent.PodID, encrypted, taskResultScope, "", "")
	if err != nil {
		return model.Bot{}, err
	}
	snapshotRaw, err := s.sealTaskTextField(parent.PodID, encrypted, taskContextScope, "", "")
	if err != nil {
		return model.Bot{}, err
	}

	if task.ID == "" {
		task.ID = newUUID()
	}
	if task.CreatedAt.IsZero() {
		task.CreatedAt = nowUTC()
	}
	mode, err := normalizeTaskMode(task.TaskMode, task.TaskOrigin)
	if err != nil {
		return model.Bot{}, err
	}
	task.TaskMode = mode

	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return model.Bot{}, err
	}
	defer tx.Rollback()
	var nextSeq int
	if err := tx.QueryRowContext(ctx, `SELECT next_task_seq FROM bots WHERE id = ?`, task.ParentBotID).Scan(&nextSeq); err != nil {
		return model.Bot{}, err
	}
	seq := nextSeq + 1
	if _, err := tx.ExecContext(ctx, `UPDATE bots SET next_task_seq = ? WHERE id = ?`, seq, task.ParentBotID); err != nil {
		return model.Bot{}, err
	}
	task.LLMModelID = strings.TrimSpace(task.LLMModelID)
	name := taskInternalName(parent.Name, seq)
	if _, err := tx.ExecContext(ctx,
		`INSERT INTO bots (id, pod_id, name, llm_model_id, kind, parent_bot_id, task_title, task_title_manual, task_description, task_status, task_seq, task_closed_at, task_result, task_context_snapshot, task_origin, task_mode, task_reported_to_parent, task_description_manual, task_requester_bot_id, task_requester_pod_id, task_requester_chain_id, task_requester_hop, task_requester_task_id, created_at)
		 VALUES (?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?)`,
		task.ID, parent.PodID, name, task.LLMModelID, model.BotKindTask, task.ParentBotID,
		titleRaw, boolInt(task.TaskTitleManual), descRaw, model.TaskStatusOpen, seq, 0, resultRaw, snapshotRaw, task.TaskOrigin, task.TaskMode, boolInt(task.TaskReportedToParent), boolInt(task.TaskDescriptionManual),
		task.TaskRequesterBotID, task.TaskRequesterPodID, task.TaskRequesterChainID, task.TaskRequesterHop, task.TaskRequesterTaskID, toNanos(task.CreatedAt),
	); err != nil {
		return model.Bot{}, err
	}
	if err := tx.Commit(); err != nil {
		return model.Bot{}, err
	}

	task.PodID = parent.PodID
	task.Name = name
	task.Kind = model.BotKindTask
	task.TaskStatus = model.TaskStatusOpen
	task.TaskSeq = seq
	task.TaskClosedAt = nil
	task.TaskResult = ""
	task.TaskContextSnapshot = ""
	task.State = model.BotStateSleeping
	return task, nil
}

// RestoreTask inserts a fully-populated task row during Pod archive restore,
// preserving the original task_seq, status, closed_at, result and frozen
// snapshot, remapping parent_bot_id, and bumping the parent's next_task_seq so a
// task created after restore never reuses a restored seq. The internal name is
// derived from the parent's CURRENT (already deduped) name.
func (s *SQLiteStore) RestoreTask(ctx context.Context, task model.Bot) (model.Bot, error) {
	if task.ParentBotID == "" {
		return model.Bot{}, fmt.Errorf("store: task parent_bot_id must not be empty")
	}
	parent, err := s.GetBot(ctx, task.ParentBotID)
	if err != nil {
		return model.Bot{}, err
	}
	if parent.IsTask() {
		return model.Bot{}, fmt.Errorf("store: task parent %q is not a bot", task.ParentBotID)
	}
	if task.TaskSeq <= 0 {
		return model.Bot{}, fmt.Errorf("store: restored task must carry a positive task_seq")
	}
	encrypted, err := s.podEncrypted(ctx, parent.PodID)
	if err != nil {
		return model.Bot{}, err
	}
	titleRaw, err := s.sealTaskTextField(parent.PodID, encrypted, taskTitleScope, task.TaskTitle, "")
	if err != nil {
		return model.Bot{}, err
	}
	descRaw, err := s.sealTaskTextField(parent.PodID, encrypted, taskDescriptionScope, task.TaskDescription, "")
	if err != nil {
		return model.Bot{}, err
	}
	resultRaw, err := s.sealTaskTextField(parent.PodID, encrypted, taskResultScope, task.TaskResult, "")
	if err != nil {
		return model.Bot{}, err
	}
	snapshotRaw, err := s.sealTaskTextField(parent.PodID, encrypted, taskContextScope, task.TaskContextSnapshot, "")
	if err != nil {
		return model.Bot{}, err
	}

	if task.ID == "" {
		task.ID = newUUID()
	}
	if task.CreatedAt.IsZero() {
		task.CreatedAt = nowUTC()
	}
	if task.TaskStatus != model.TaskStatusOpen && task.TaskStatus != model.TaskStatusClosed {
		task.TaskStatus = model.TaskStatusOpen
	}
	mode, err := normalizeTaskMode(task.TaskMode, task.TaskOrigin)
	if err != nil {
		// Legacy/corrupt archive mode falls back safely to origin default.
		if task.TaskOrigin == model.TaskOriginBot {
			mode = model.TaskModeOneOff
		} else {
			mode = model.TaskModeOpenEnded
		}
	}
	task.TaskMode = mode

	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return model.Bot{}, err
	}
	defer tx.Rollback()
	task.LLMModelID = strings.TrimSpace(task.LLMModelID)
	name := taskInternalName(parent.Name, task.TaskSeq)
	var closedAt int64
	if task.TaskClosedAt != nil {
		closedAt = toNanos(*task.TaskClosedAt)
	}
	if _, err := tx.ExecContext(ctx,
		`INSERT INTO bots (id, pod_id, name, llm_model_id, kind, parent_bot_id, task_title, task_title_manual, task_description, task_status, task_seq, task_closed_at, task_result, task_context_snapshot, task_origin, task_mode, task_reported_to_parent, task_description_manual, task_requester_bot_id, task_requester_pod_id, task_requester_chain_id, task_requester_hop, task_requester_task_id, holds_parent_context, archived, created_at)
		 VALUES (?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?)`,
		task.ID, parent.PodID, name, task.LLMModelID, model.BotKindTask, task.ParentBotID,
		titleRaw, boolInt(task.TaskTitleManual), descRaw, task.TaskStatus, task.TaskSeq, closedAt, resultRaw, snapshotRaw, task.TaskOrigin, task.TaskMode, boolInt(task.TaskReportedToParent), boolInt(task.TaskDescriptionManual),
		task.TaskRequesterBotID, task.TaskRequesterPodID, task.TaskRequesterChainID, task.TaskRequesterHop, task.TaskRequesterTaskID, boolInt(task.HoldsParentContext), boolInt(parent.Archived), toNanos(task.CreatedAt),
	); err != nil {
		return model.Bot{}, err
	}
	// Keep the parent's next_task_seq ahead of every restored seq.
	if _, err := tx.ExecContext(ctx, `UPDATE bots SET next_task_seq = ? WHERE id = ? AND next_task_seq < ?`, task.TaskSeq, task.ParentBotID, task.TaskSeq); err != nil {
		return model.Bot{}, err
	}
	if err := tx.Commit(); err != nil {
		return model.Bot{}, err
	}

	task.PodID = parent.PodID
	task.Name = name
	task.Kind = model.BotKindTask
	task.Archived = parent.Archived
	task.State = model.BotStateSleeping
	return task, nil
}

// ListTasksByParent returns a parent bot's tasks ordered by task_seq.
func (s *SQLiteStore) ListTasksByParent(ctx context.Context, parentBotID string) ([]model.Bot, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT `+botSelect()+` FROM bots WHERE bots.kind = ? AND bots.parent_bot_id = ? ORDER BY bots.task_seq ASC`, model.BotKindTask, parentBotID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	tasks := []model.Bot{}
	for rows.Next() {
		var b model.Bot
		if err := s.scanBot(rows, &b); err != nil {
			return nil, err
		}
		tasks = append(tasks, b)
	}
	return tasks, rows.Err()
}

// ListTasksByPod returns every task in a pod ordered by task_seq.
func (s *SQLiteStore) ListTasksByPod(ctx context.Context, podID string) ([]model.Bot, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT `+botSelect()+` FROM bots WHERE bots.kind = ? AND bots.pod_id = ? ORDER BY bots.task_seq ASC`, model.BotKindTask, podID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	tasks := []model.Bot{}
	for rows.Next() {
		var b model.Bot
		if err := s.scanBot(rows, &b); err != nil {
			return nil, err
		}
		tasks = append(tasks, b)
	}
	return tasks, rows.Err()
}

// UpdateTaskMetadata sets a task's title and description together with their
// manual (user-pinned) flags.
func (s *SQLiteStore) UpdateTaskMetadata(ctx context.Context, taskID, title string, titleManual bool, description string, descriptionManual bool) (model.Bot, error) {
	podID, encrypted, err := s.botPodEncryption(ctx, taskID)
	if err != nil {
		return model.Bot{}, err
	}
	var kind, titleRaw, descRaw string
	if err := s.db.QueryRowContext(ctx, `SELECT kind, task_title, task_description FROM bots WHERE id = ?`, taskID).Scan(&kind, &titleRaw, &descRaw); err != nil {
		if err == sql.ErrNoRows {
			return model.Bot{}, ErrNotFound
		}
		return model.Bot{}, err
	}
	if kind != model.BotKindTask {
		return model.Bot{}, fmt.Errorf("store: bot %q is not a task", taskID)
	}
	titleRaw, err = s.sealTaskTextField(podID, encrypted, taskTitleScope, title, titleRaw)
	if err != nil {
		return model.Bot{}, err
	}
	descRaw, err = s.sealTaskTextField(podID, encrypted, taskDescriptionScope, description, descRaw)
	if err != nil {
		return model.Bot{}, err
	}
	res, err := s.db.ExecContext(ctx, `UPDATE bots SET task_title = ?, task_title_manual = ?, task_description = ?, task_description_manual = ? WHERE id = ?`, titleRaw, boolInt(titleManual), descRaw, boolInt(descriptionManual), taskID)
	if err != nil {
		return model.Bot{}, err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return model.Bot{}, ErrNotFound
	}
	return s.GetBot(ctx, taskID)
}

// UpdateTaskTitle sets a task's title. Auto-generated titles (manual=false)
// leave a manually-pinned title untouched; manual=true always overrides and
// pins the title.
func (s *SQLiteStore) UpdateTaskTitle(ctx context.Context, taskID, title string, manual bool) (model.Bot, error) {
	podID, encrypted, err := s.botPodEncryption(ctx, taskID)
	if err != nil {
		return model.Bot{}, err
	}
	var kind string
	var manualInt int
	var titleRaw string
	if err := s.db.QueryRowContext(ctx, `SELECT kind, task_title_manual, task_title FROM bots WHERE id = ?`, taskID).Scan(&kind, &manualInt, &titleRaw); err != nil {
		if err == sql.ErrNoRows {
			return model.Bot{}, ErrNotFound
		}
		return model.Bot{}, err
	}
	if kind != model.BotKindTask {
		return model.Bot{}, fmt.Errorf("store: bot %q is not a task", taskID)
	}
	if !manual && manualInt != 0 {
		// A manually-pinned title is left untouched by auto updates.
		return s.GetBot(ctx, taskID)
	}
	titleRaw, err = s.sealTaskTextField(podID, encrypted, taskTitleScope, title, titleRaw)
	if err != nil {
		return model.Bot{}, err
	}
	newManual := manualInt
	if manual {
		newManual = 1
	}
	res, err := s.db.ExecContext(ctx, `UPDATE bots SET task_title = ?, task_title_manual = ? WHERE id = ?`, titleRaw, newManual, taskID)
	if err != nil {
		return model.Bot{}, err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return model.Bot{}, ErrNotFound
	}
	return s.GetBot(ctx, taskID)
}

// UpdateTaskAutoMetadata fills in auto-inferred task metadata inside a single
// transaction: the title is written only when title is non-empty and the
// stored title is blank and not manually pinned; the description likewise. A
// concurrent manual edit (or a value that landed first) always wins. It
// returns the refreshed task and which fields actually changed. Locked
// encrypted Pods fail closed with model.ErrPodLocked.
func (s *SQLiteStore) UpdateTaskAutoMetadata(ctx context.Context, taskID, title, description string) (model.Bot, bool, bool, error) {
	title = strings.TrimSpace(title)
	description = strings.TrimSpace(description)
	podID, encrypted, err := s.botPodEncryption(ctx, taskID)
	if err != nil {
		return model.Bot{}, false, false, err
	}
	// Fail closed while an encrypted Pod is locked: a locked read decodes every
	// sealed field as "" and would otherwise look blank.
	if _, dek, derr := s.resolveDEK(podID, encrypted); derr != nil {
		return model.Bot{}, false, false, derr
	} else {
		vault.ZeroBytes(dek)
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return model.Bot{}, false, false, err
	}
	defer tx.Rollback()
	var kind, titleRaw, descRaw string
	var titleManualInt, descManualInt int
	if err := tx.QueryRowContext(ctx, `SELECT kind, task_title, task_title_manual, task_description, task_description_manual FROM bots WHERE id = ?`, taskID).
		Scan(&kind, &titleRaw, &titleManualInt, &descRaw, &descManualInt); err != nil {
		if err == sql.ErrNoRows {
			return model.Bot{}, false, false, ErrNotFound
		}
		return model.Bot{}, false, false, err
	}
	if kind != model.BotKindTask {
		return model.Bot{}, false, false, fmt.Errorf("store: bot %q is not a task", taskID)
	}
	curTitle, err := s.decodeTaskTextField(podID, encrypted, taskTitleScope, titleRaw)
	if err != nil {
		return model.Bot{}, false, false, err
	}
	curDesc, err := s.decodeTaskTextField(podID, encrypted, taskDescriptionScope, descRaw)
	if err != nil {
		return model.Bot{}, false, false, err
	}
	titleChanged := title != "" && titleManualInt == 0 && strings.TrimSpace(curTitle) == ""
	descChanged := description != "" && descManualInt == 0 && strings.TrimSpace(curDesc) == ""
	if titleChanged {
		if titleRaw, err = s.sealTaskTextField(podID, encrypted, taskTitleScope, title, titleRaw); err != nil {
			return model.Bot{}, false, false, err
		}
	}
	if descChanged {
		if descRaw, err = s.sealTaskTextField(podID, encrypted, taskDescriptionScope, description, descRaw); err != nil {
			return model.Bot{}, false, false, err
		}
	}
	if titleChanged || descChanged {
		if _, err := tx.ExecContext(ctx, `UPDATE bots SET task_title = ?, task_description = ? WHERE id = ?`, titleRaw, descRaw, taskID); err != nil {
			return model.Bot{}, false, false, err
		}
	}
	// Commit (or release the read-only transaction) before re-reading: the
	// store is pinned to a single connection.
	if err := tx.Commit(); err != nil {
		return model.Bot{}, false, false, err
	}
	updated, err := s.GetBot(ctx, taskID)
	if err != nil {
		return model.Bot{}, false, false, err
	}
	return updated, titleChanged, descChanged, nil
}

// PatchTaskMetadata applies a manual task title/description edit inside a
// single transaction, so a field the caller did not send can never clobber a
// value written concurrently (e.g. by first-prompt inference). nil fields keep
// their value and manual flag. A provided field is trimmed and pinned manual
// when it was already pinned, or when either the stored or the new value is
// non-empty (a blank→blank save leaves the field open for inference).
// titleChanged reports a change to a different non-empty title. Locked
// encrypted Pods fail closed with model.ErrPodLocked.
func (s *SQLiteStore) PatchTaskMetadata(ctx context.Context, taskID string, title, description *string) (model.Bot, bool, error) {
	podID, encrypted, err := s.botPodEncryption(ctx, taskID)
	if err != nil {
		return model.Bot{}, false, err
	}
	if _, dek, derr := s.resolveDEK(podID, encrypted); derr != nil {
		return model.Bot{}, false, derr
	} else {
		vault.ZeroBytes(dek)
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return model.Bot{}, false, err
	}
	defer tx.Rollback()
	var kind, titleRaw, descRaw string
	var titleManualInt, descManualInt int
	if err := tx.QueryRowContext(ctx, `SELECT kind, task_title, task_title_manual, task_description, task_description_manual FROM bots WHERE id = ?`, taskID).
		Scan(&kind, &titleRaw, &titleManualInt, &descRaw, &descManualInt); err != nil {
		if err == sql.ErrNoRows {
			return model.Bot{}, false, ErrNotFound
		}
		return model.Bot{}, false, err
	}
	if kind != model.BotKindTask {
		return model.Bot{}, false, fmt.Errorf("store: bot %q is not a task", taskID)
	}
	titleChanged := false
	if title != nil {
		cur, err := s.decodeTaskTextField(podID, encrypted, taskTitleScope, titleRaw)
		if err != nil {
			return model.Bot{}, false, err
		}
		next := strings.TrimSpace(*title)
		if next != "" || cur != "" {
			titleManualInt = 1
		}
		titleChanged = next != cur && next != ""
		if titleRaw, err = s.sealTaskTextField(podID, encrypted, taskTitleScope, next, titleRaw); err != nil {
			return model.Bot{}, false, err
		}
	}
	if description != nil {
		cur, err := s.decodeTaskTextField(podID, encrypted, taskDescriptionScope, descRaw)
		if err != nil {
			return model.Bot{}, false, err
		}
		next := strings.TrimSpace(*description)
		if next != "" || cur != "" {
			descManualInt = 1
		}
		if descRaw, err = s.sealTaskTextField(podID, encrypted, taskDescriptionScope, next, descRaw); err != nil {
			return model.Bot{}, false, err
		}
	}
	if _, err := tx.ExecContext(ctx, `UPDATE bots SET task_title = ?, task_title_manual = ?, task_description = ?, task_description_manual = ? WHERE id = ?`,
		titleRaw, titleManualInt, descRaw, descManualInt, taskID); err != nil {
		return model.Bot{}, false, err
	}
	if err := tx.Commit(); err != nil {
		return model.Bot{}, false, err
	}
	updated, err := s.GetBot(ctx, taskID)
	if err != nil {
		return model.Bot{}, false, err
	}
	return updated, titleChanged, nil
}

// CloseTask marks a task closed, records closed_at, and stores its result.
func (s *SQLiteStore) CloseTask(ctx context.Context, taskID, result string) (model.Bot, error) {
	podID, encrypted, err := s.botPodEncryption(ctx, taskID)
	if err != nil {
		return model.Bot{}, err
	}
	var kind, resultRaw string
	if err := s.db.QueryRowContext(ctx, `SELECT kind, task_result FROM bots WHERE id = ?`, taskID).Scan(&kind, &resultRaw); err != nil {
		if err == sql.ErrNoRows {
			return model.Bot{}, ErrNotFound
		}
		return model.Bot{}, err
	}
	if kind != model.BotKindTask {
		return model.Bot{}, fmt.Errorf("store: bot %q is not a task", taskID)
	}
	resultRaw, err = s.sealTaskTextField(podID, encrypted, taskResultScope, result, resultRaw)
	if err != nil {
		return model.Bot{}, err
	}
	res, err := s.db.ExecContext(ctx, `UPDATE bots SET task_status = ?, task_closed_at = ?, task_result = ? WHERE id = ?`, model.TaskStatusClosed, toNanos(nowUTC()), resultRaw, taskID)
	if err != nil {
		return model.Bot{}, err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return model.Bot{}, ErrNotFound
	}
	return s.GetBot(ctx, taskID)
}

// CompleteTask closes an open task and stores what its parent hears of it in one
// transaction, so that an archive, a cut turn or a crash finds all of it or nothing.
// It refuses with model.ErrBotArchived if the task or its turn was archived before.
func (s *SQLiteStore) CompleteTask(ctx context.Context, c model.TaskCompletion) ([]model.Message, error) {
	podID, encrypted, err := s.botPodEncryption(ctx, c.TaskID)
	if err != nil {
		return nil, err
	}
	encFlag, dek, err := s.resolveDEK(podID, encrypted)
	if err != nil {
		return nil, err
	}
	defer vault.ZeroBytes(dek)
	result, err := s.sealTaskTextField(podID, encrypted, taskResultScope, c.Result, "")
	if err != nil {
		return nil, err
	}
	payload := string(c.Event.Payload)
	if encFlag {
		if payload, err = vault.SealPodText(dek, podID, "mailbox.payload", payload); err != nil {
			return nil, err
		}
	}

	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	res, err := tx.ExecContext(ctx, `UPDATE bots SET task_status = ?, task_closed_at = ?, task_result = ?, task_reported_to_parent = MAX(task_reported_to_parent, ?) WHERE id = ? AND kind = ? AND task_status = ?`,
		model.TaskStatusClosed, toNanos(nowUTC()), result, boolInt(c.Reported), c.TaskID, model.BotKindTask, model.TaskStatusOpen)
	if err != nil {
		return nil, err
	}
	if n, err := res.RowsAffected(); err != nil {
		return nil, err
	} else if n == 0 {
		return nil, fmt.Errorf("store: %q is not an open task", c.TaskID)
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM schedules WHERE bot_id = ? AND enabled = 1`, c.TaskID); err != nil {
		return nil, err
	}
	if c.Event.ID != "" {
		if err := insertEvent(ctx, tx, c.Event, payload); err != nil {
			return nil, err
		}
	}
	saved := make([]model.Message, len(c.Messages))
	for i, msg := range c.Messages {
		if saved[i], err = storeWithEvents(ctx, tx, msg, encFlag, dek); err != nil {
			return nil, err
		}
	}
	return saved, tx.Commit()
}

// MarkTaskReportedToParent flags a task as explicitly reported to its parent by
// the user, authorizing the parent's send_to_task evaluation/send-back loop.
func (s *SQLiteStore) MarkTaskReportedToParent(ctx context.Context, taskID string) error {
	res, err := s.db.ExecContext(ctx, `UPDATE bots SET task_reported_to_parent = 1 WHERE id = ? AND kind = ?`, taskID, model.BotKindTask)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		var kind string
		if err := s.db.QueryRowContext(ctx, `SELECT kind FROM bots WHERE id = ?`, taskID).Scan(&kind); err == sql.ErrNoRows {
			return ErrNotFound
		}
		return fmt.Errorf("store: bot %q is not a task", taskID)
	}
	return nil
}

// ReopenTask marks a task open and clears its closed_at (the prior result is
// retained as history).
func (s *SQLiteStore) ReopenTask(ctx context.Context, taskID string) (model.Bot, error) {
	res, err := s.db.ExecContext(ctx, `UPDATE bots SET task_status = ?, task_closed_at = 0 WHERE id = ? AND kind = ?`, model.TaskStatusOpen, taskID, model.BotKindTask)
	if err != nil {
		return model.Bot{}, err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		var kind string
		if err := s.db.QueryRowContext(ctx, `SELECT kind FROM bots WHERE id = ?`, taskID).Scan(&kind); err == sql.ErrNoRows {
			return model.Bot{}, ErrNotFound
		}
		return model.Bot{}, fmt.Errorf("store: bot %q is not a task", taskID)
	}
	return s.GetBot(ctx, taskID)
}

// SetTaskContextSnapshot stores a task's frozen conversation context.
func (s *SQLiteStore) SetTaskContextSnapshot(ctx context.Context, taskID, snapshot string) (model.Bot, error) {
	podID, encrypted, err := s.botPodEncryption(ctx, taskID)
	if err != nil {
		return model.Bot{}, err
	}
	var kind, raw string
	if err := s.db.QueryRowContext(ctx, `SELECT kind, task_context_snapshot FROM bots WHERE id = ?`, taskID).Scan(&kind, &raw); err != nil {
		if err == sql.ErrNoRows {
			return model.Bot{}, ErrNotFound
		}
		return model.Bot{}, err
	}
	if kind != model.BotKindTask {
		return model.Bot{}, fmt.Errorf("store: bot %q is not a task", taskID)
	}
	raw, err = s.sealTaskTextField(podID, encrypted, taskContextScope, snapshot, raw)
	if err != nil {
		return model.Bot{}, err
	}
	res, err := s.db.ExecContext(ctx, `UPDATE bots SET task_context_snapshot = ? WHERE id = ?`, raw, taskID)
	if err != nil {
		return model.Bot{}, err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return model.Bot{}, ErrNotFound
	}
	return s.GetBot(ctx, taskID)
}

// SetTaskFallbackNoticedKey records (or clears, when key is "") the dedup key
// for a task's model fallback notice so each cause is announced once across
// turns and restarts and re-announces if the model recovers and fails again.
func (s *SQLiteStore) SetTaskFallbackNoticedKey(ctx context.Context, taskID, key string) error {
	res, err := s.db.ExecContext(ctx, `UPDATE bots SET task_fallback_noticed_key = ? WHERE id = ? AND kind = ?`, strings.TrimSpace(key), taskID, model.BotKindTask)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return ErrNotFound
	}
	return nil
}

// SetTaskHoldsParentContext permanently marks a task as holding parent
// conversation context (from a sent frozen snapshot or a parent/sibling
// history tool result) so it will not later send its transcript to a different
// model endpoint while TaskShareParentContext is off.
func (s *SQLiteStore) SetTaskHoldsParentContext(ctx context.Context, taskID string) error {
	res, err := s.db.ExecContext(ctx, `UPDATE bots SET holds_parent_context = 1 WHERE id = ? AND kind = ?`, taskID, model.BotKindTask)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return ErrNotFound
	}
	return nil
}
