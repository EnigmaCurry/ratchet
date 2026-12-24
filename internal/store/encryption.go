package store

import (
	"context"

	"github.com/EnigmaCurry/ratchet/internal/model"
	"github.com/EnigmaCurry/ratchet/internal/vault"
)

// Distinct AAD scopes for encrypted bot task and message resolution fields,
// matching the repo's "pod-text-v1:<podID>:<scope>" AAD convention (see vault.SealPodText).
const (
	taskTitleScope                  = "bots.task_title"
	taskDescriptionScope            = "bots.task_description"
	taskResultScope                 = "bots.task_result"
	taskContextScope                = "bots.task_context_snapshot"
	messageToolErrorResolutionScope = "messages.tool_error_resolution"
	bashApprovalPolicyScope         = "pods.bash_approval_policy"
	bashApprovalPayloadScope        = "bash_approvals.payload"
	podBootPinScope                 = "pod_boot_files.pin"
	podBootAskScope                 = "pod_boot_files.ask"
)

// decodeTaskTextField decodes a stored task TEXT field, decrypting it for
// encrypted Pods. While an encrypted Pod is locked it fails closed by returning
// "" (so task reads still succeed without leaking ciphertext or legacy
// plaintext). It errors only when the Pod is unlocked but the sealed ciphertext
// cannot be opened.
func (s *SQLiteStore) decodeTaskTextField(podID string, encrypted bool, scope, raw string) (string, error) {
	if !encrypted {
		return raw, nil
	}
	_, dek, err := s.resolveDEK(podID, true)
	if err != nil {
		return "", nil
	}
	defer vault.ZeroBytes(dek)
	plain, err := vault.OpenPodText(dek, podID, scope, raw)
	if err != nil {
		return "", err
	}
	return plain, nil
}

// sealTaskTextField seals a single task TEXT field for an encrypted Pod,
// preserving the existing ciphertext while locked and the new value is empty
// (so non-secret updates still succeed), and failing closed with
// model.ErrPodLocked while locked and the new value is non-empty.
func (s *SQLiteStore) sealTaskTextField(podID string, encrypted bool, scope, value, existingRaw string) (string, error) {
	if !encrypted {
		return value, nil
	}
	_, dek, err := s.resolveDEK(podID, true)
	if err == nil {
		defer vault.ZeroBytes(dek)
		return vault.SealPodText(dek, podID, scope, value)
	}
	if value != "" {
		return "", model.ErrPodLocked
	}
	return existingRaw, nil
}

// decodeEnvColumn decodes a stored env_json column into a map, decrypting it for
// encrypted Pods. While an encrypted Pod is locked it fails closed by returning
// an empty non-nil map (so Pod/Bot metadata reads still succeed) and NEVER leaks
// legacy plaintext. It returns an error only when the Pod is unlocked but the
// sealed ciphertext cannot be opened.
func (s *SQLiteStore) decodeEnvColumn(podID string, encrypted bool, scope, raw string) (map[string]string, error) {
	if !encrypted {
		return unmarshalMap(raw), nil
	}
	_, dek, err := s.resolveDEK(podID, true)
	if err != nil {
		// Locked (or no keyring): fail closed on the env field only.
		return map[string]string{}, nil
	}
	defer vault.ZeroBytes(dek)
	plain, err := vault.OpenPodText(dek, podID, scope, raw)
	if err != nil {
		return nil, err
	}
	return unmarshalMap(plain), nil
}

// encodeEnvForCreate seals an env map for a newly inserted Pod/Bot. While the
// Pod is locked at create time it refuses to persist any plaintext secret, but
// an empty env is stored as "" (zero secrets; sealed later by migration).
func (s *SQLiteStore) encodeEnvForCreate(podID string, encrypted bool, scope string, env map[string]string) (string, error) {
	if !encrypted {
		return marshalMap(env), nil
	}
	_, dek, err := s.resolveDEK(podID, true)
	if err == nil {
		defer vault.ZeroBytes(dek)
		return vault.SealPodText(dek, podID, scope, marshalMap(env))
	}
	if len(env) > 0 {
		return "", model.ErrPodLocked
	}
	return "", nil
}

// encodeEnvForUpdate seals an env map for an existing Pod/Bot update. While the
// Pod is locked it refuses to persist plaintext secrets, but an empty env
// preserves the existing sealed ciphertext untouched (so non-secret field
// updates still succeed while locked).
func (s *SQLiteStore) encodeEnvForUpdate(podID string, encrypted bool, scope string, env map[string]string, existingRaw string) (string, error) {
	if !encrypted {
		return marshalMap(env), nil
	}
	_, dek, err := s.resolveDEK(podID, true)
	if err == nil {
		defer vault.ZeroBytes(dek)
		return vault.SealPodText(dek, podID, scope, marshalMap(env))
	}
	if len(env) > 0 {
		return "", model.ErrPodLocked
	}
	return existingRaw, nil
}

// replacePodColumn stores value in the column of the Pod if it still has the value was: one
// that someone else has stored since stays.
func (s *SQLiteStore) replacePodColumn(ctx context.Context, podID, column, was, value string) error {
	_, err := s.db.ExecContext(ctx, `UPDATE pods SET `+column+` = ? WHERE id = ? AND `+column+` = ?`, value, podID, was)
	return err
}

// migrateEnvConfigs seals legacy plaintext pods.env_json and bots.env_json for
// an unlocked encrypted Pod. It drains and closes every cursor before opening a
// transaction on the single shared connection.
func (s *SQLiteStore) migrateEnvConfigs(ctx context.Context, podID string, dek []byte) error {
	var raw string
	if err := s.db.QueryRowContext(ctx, `SELECT env_json FROM pods WHERE id = ?`, podID).Scan(&raw); err != nil {
		return err
	}
	if !vault.IsEncryptedPodText(raw) {
		plain := raw
		if plain == "" {
			plain = "{}"
		}
		sealed, err := vault.SealPodText(dek, podID, "pods.env", plain)
		if err != nil {
			return err
		}
		if err := s.replacePodColumn(ctx, podID, "env_json", raw, sealed); err != nil {
			return err
		}
	}

	type row struct {
		id, raw string
	}
	rows, err := s.db.QueryContext(ctx,
		`SELECT id, env_json FROM bots WHERE pod_id = ? AND env_json NOT LIKE ?`,
		podID, "enc:v1:%")
	if err != nil {
		return err
	}
	var pending []row
	for rows.Next() {
		var r row
		if err := rows.Scan(&r.id, &r.raw); err != nil {
			rows.Close()
			return err
		}
		pending = append(pending, r)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return err
	}
	if len(pending) == 0 {
		return nil
	}

	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	for _, r := range pending {
		plain := r.raw
		if plain == "" {
			plain = "{}"
		}
		sealed, err := vault.SealPodText(dek, podID, "bots.env:"+r.id, plain)
		if err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `UPDATE bots SET env_json = ? WHERE id = ? AND env_json = ?`, sealed, r.id, r.raw); err != nil {
			return err
		}
	}
	return tx.Commit()
}

// migrateTaskFields seals legacy plaintext bot task fields for an unlocked
// encrypted Pod. Empty fields are left empty and already-sealed fields are
// untouched.
func (s *SQLiteStore) migrateTaskFields(ctx context.Context, podID string, dek []byte) error {
	type row struct {
		id, title, desc, result, snapshot string
	}
	rows, err := s.db.QueryContext(ctx,
		`SELECT id, task_title, task_description, task_result, task_context_snapshot FROM bots
		 WHERE pod_id = ?
		   AND (task_title NOT LIKE ? OR task_description NOT LIKE ? OR task_result NOT LIKE ? OR task_context_snapshot NOT LIKE ?)`,
		podID, "enc:v1:%", "enc:v1:%", "enc:v1:%", "enc:v1:%")
	if err != nil {
		return err
	}
	var pending []row
	for rows.Next() {
		var r row
		if err := rows.Scan(&r.id, &r.title, &r.desc, &r.result, &r.snapshot); err != nil {
			rows.Close()
			return err
		}
		pending = append(pending, r)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return err
	}
	if len(pending) == 0 {
		return nil
	}

	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	for _, r := range pending {
		title, desc, result, snapshot := r.title, r.desc, r.result, r.snapshot
		if !vault.IsEncryptedPodText(title) && title != "" {
			if title, err = vault.SealPodText(dek, podID, taskTitleScope, title); err != nil {
				return err
			}
		}
		if !vault.IsEncryptedPodText(desc) && desc != "" {
			if desc, err = vault.SealPodText(dek, podID, taskDescriptionScope, desc); err != nil {
				return err
			}
		}
		if !vault.IsEncryptedPodText(result) && result != "" {
			if result, err = vault.SealPodText(dek, podID, taskResultScope, result); err != nil {
				return err
			}
		}
		if !vault.IsEncryptedPodText(snapshot) && snapshot != "" {
			if snapshot, err = vault.SealPodText(dek, podID, taskContextScope, snapshot); err != nil {
				return err
			}
		}
		// Each only if it is still as it was read: what was stored since stays.
		if _, err := tx.ExecContext(ctx,
			`UPDATE bots SET task_title = CASE WHEN task_title = ? THEN ? ELSE task_title END,
			   task_description = CASE WHEN task_description = ? THEN ? ELSE task_description END,
			   task_result = CASE WHEN task_result = ? THEN ? ELSE task_result END,
			   task_context_snapshot = CASE WHEN task_context_snapshot = ? THEN ? ELSE task_context_snapshot END WHERE id = ?`,
			r.title, title, r.desc, desc, r.result, result, r.snapshot, snapshot, r.id); err != nil {
			return err
		}
	}
	return tx.Commit()
}

// MigrateEncryptedPod re-encrypts any legacy plaintext rows for an encrypted
// Pod and scrubs its FTS entries. It is a no-op for unencrypted Pods and fails
// closed with model.ErrPodLocked while the Pod is locked.
func (s *SQLiteStore) MigrateEncryptedPod(ctx context.Context, podID string) error {
	encrypted, err := s.podEncrypted(ctx, podID)
	if err != nil {
		return err
	}
	if !encrypted {
		return nil
	}
	encFlag, dek, err := s.resolveDEK(podID, encrypted)
	if err != nil {
		return err
	}
	if !encFlag {
		return model.ErrPodLocked
	}
	defer vault.ZeroBytes(dek)

	if err := s.migrateEnvConfigs(ctx, podID, dek); err != nil {
		return err
	}
	if err := s.migrateTaskFields(ctx, podID, dek); err != nil {
		return err
	}
	if _, err := s.db.ExecContext(ctx,
		`DELETE FROM messages_fts WHERE bot_id IN (SELECT id FROM bots WHERE pod_id = ?)`, podID); err != nil {
		return err
	}
	if err := s.migrateMessages(ctx, podID, dek); err != nil {
		return err
	}
	if err := s.migrateCheckpoints(ctx, podID, dek); err != nil {
		return err
	}
	if err := s.migrateMailbox(ctx, podID, dek); err != nil {
		return err
	}
	if err := s.migrateCachedMemory(ctx, podID, dek); err != nil {
		return err
	}
	if err := s.migrateCachedSkills(ctx, podID, dek); err != nil {
		return err
	}
	if err := s.migrateSchedules(ctx, podID, dek); err != nil {
		return err
	}
	if err := s.migrateSpeechEvents(ctx, podID, dek); err != nil {
		return err
	}
	if err := s.migratePreviewBookmarks(ctx, podID, dek); err != nil {
		return err
	}
	if err := s.migrateBashApprovalPolicy(ctx, podID, dek); err != nil {
		return err
	}
	if err := s.migrateBashApprovals(ctx, podID, dek); err != nil {
		return err
	}
	if err := s.migratePodBootFiles(ctx, podID, dek); err != nil {
		return err
	}
	return nil
}

// readRows then update inside a tx pattern, honoring the single shared
// connection (rows are fully drained and closed before the tx opens).

func (s *SQLiteStore) migrateMessages(ctx context.Context, podID string, dek []byte) error {
	type row struct {
		seq                                int64
		content, reasoning, tc, resolution string
	}
	rows, err := s.db.QueryContext(ctx,
		`SELECT seq, content, reasoning_content, tool_calls_json, tool_error_resolution FROM messages
		 WHERE pod_id = ?
		   AND (content NOT LIKE ? OR reasoning_content NOT LIKE ? OR (tool_calls_json NOT LIKE ? AND tool_calls_json != '[]') OR (tool_error_resolution NOT LIKE ? AND tool_error_resolution != ''))`,
		podID, "enc:v1:%", "enc:v1:%", "enc:v1:%", "enc:v1:%")
	if err != nil {
		return err
	}
	var pending []row
	for rows.Next() {
		var r row
		if err := rows.Scan(&r.seq, &r.content, &r.reasoning, &r.tc, &r.resolution); err != nil {
			rows.Close()
			return err
		}
		pending = append(pending, r)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return err
	}
	if len(pending) == 0 {
		return nil
	}

	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	for _, r := range pending {
		content, reasoning, tc, resolution := r.content, r.reasoning, r.tc, r.resolution
		if !vault.IsEncryptedPodText(content) && content != "" {
			if content, err = vault.SealPodText(dek, podID, "messages.content", content); err != nil {
				return err
			}
		}
		if !vault.IsEncryptedPodText(reasoning) && reasoning != "" {
			if reasoning, err = vault.SealPodText(dek, podID, "messages.reasoning", reasoning); err != nil {
				return err
			}
		}
		if !vault.IsEncryptedPodText(tc) && tc != "[]" && tc != "" {
			if tc, err = vault.SealPodText(dek, podID, "messages.tool_calls", tc); err != nil {
				return err
			}
		}
		if !vault.IsEncryptedPodText(resolution) && resolution != "" {
			if resolution, err = vault.SealPodText(dek, podID, messageToolErrorResolutionScope, resolution); err != nil {
				return err
			}
		}
		if _, err := tx.ExecContext(ctx,
			`UPDATE messages SET content = ?, reasoning_content = ?, tool_calls_json = ?, tool_error_resolution = ? WHERE seq = ?`,
			content, reasoning, tc, resolution, r.seq); err != nil {
			return err
		}
	}
	return tx.Commit()
}

func (s *SQLiteStore) migrateCheckpoints(ctx context.Context, podID string, dek []byte) error {
	type row struct {
		id, summary string
	}
	rows, err := s.db.QueryContext(ctx,
		`SELECT id, summary_markdown FROM checkpoints
		 WHERE bot_id IN (SELECT id FROM bots WHERE pod_id = ?) AND summary_markdown NOT LIKE ?`,
		podID, "enc:v1:%")
	if err != nil {
		return err
	}
	var pending []row
	for rows.Next() {
		var r row
		if err := rows.Scan(&r.id, &r.summary); err != nil {
			rows.Close()
			return err
		}
		pending = append(pending, r)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return err
	}
	if len(pending) == 0 {
		return nil
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	for _, r := range pending {
		summary := r.summary
		if !vault.IsEncryptedPodText(summary) && summary != "" {
			if summary, err = vault.SealPodText(dek, podID, "checkpoints.summary", summary); err != nil {
				return err
			}
		}
		if _, err := tx.ExecContext(ctx, `UPDATE checkpoints SET summary_markdown = ? WHERE id = ?`, summary, r.id); err != nil {
			return err
		}
	}
	return tx.Commit()
}

func (s *SQLiteStore) migrateMailbox(ctx context.Context, podID string, dek []byte) error {
	type row struct {
		id, payload string
	}
	rows, err := s.db.QueryContext(ctx,
		`SELECT id, payload_json FROM mailbox_events WHERE pod_id = ? AND payload_json NOT LIKE ?`,
		podID, "enc:v1:%")
	if err != nil {
		return err
	}
	var pending []row
	for rows.Next() {
		var r row
		if err := rows.Scan(&r.id, &r.payload); err != nil {
			rows.Close()
			return err
		}
		pending = append(pending, r)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return err
	}
	if len(pending) == 0 {
		return nil
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	for _, r := range pending {
		payload := r.payload
		if !vault.IsEncryptedPodText(payload) && payload != "" {
			if payload, err = vault.SealPodText(dek, podID, "mailbox.payload", payload); err != nil {
				return err
			}
		}
		if _, err := tx.ExecContext(ctx, `UPDATE mailbox_events SET payload_json = ? WHERE id = ?`, payload, r.id); err != nil {
			return err
		}
	}
	return tx.Commit()
}

func (s *SQLiteStore) migrateCachedMemory(ctx context.Context, podID string, dek []byte) error {
	type row struct {
		botID, content string
	}
	rows, err := s.db.QueryContext(ctx,
		`SELECT bot_id, content FROM cached_bot_memory
		 WHERE bot_id IN (SELECT id FROM bots WHERE pod_id = ?) AND content NOT LIKE ?`,
		podID, "enc:v1:%")
	if err != nil {
		return err
	}
	var pending []row
	for rows.Next() {
		var r row
		if err := rows.Scan(&r.botID, &r.content); err != nil {
			rows.Close()
			return err
		}
		pending = append(pending, r)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return err
	}
	if len(pending) == 0 {
		return nil
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	for _, r := range pending {
		content := r.content
		if !vault.IsEncryptedPodText(content) && content != "" {
			if content, err = vault.SealPodText(dek, podID, "memory.content", content); err != nil {
				return err
			}
		}
		if _, err := tx.ExecContext(ctx, `UPDATE cached_bot_memory SET content = ? WHERE bot_id = ?`, content, r.botID); err != nil {
			return err
		}
	}
	return tx.Commit()
}

func (s *SQLiteStore) migrateCachedSkills(ctx context.Context, podID string, dek []byte) error {
	type row struct {
		botName, skills string
	}
	rows, err := s.db.QueryContext(ctx,
		`SELECT bot_name, skills_json FROM cached_pod_skills WHERE pod_id = ? AND skills_json NOT LIKE ?`,
		podID, "enc:v1:%")
	if err != nil {
		return err
	}
	var pending []row
	for rows.Next() {
		var r row
		if err := rows.Scan(&r.botName, &r.skills); err != nil {
			rows.Close()
			return err
		}
		pending = append(pending, r)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return err
	}
	if len(pending) == 0 {
		return nil
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	for _, r := range pending {
		skills := r.skills
		if !vault.IsEncryptedPodText(skills) && skills != "[]" && skills != "" {
			if skills, err = vault.SealPodText(dek, podID, "skills.cache", skills); err != nil {
				return err
			}
		}
		if _, err := tx.ExecContext(ctx,
			`UPDATE cached_pod_skills SET skills_json = ? WHERE pod_id = ? AND bot_name = ?`,
			skills, podID, r.botName); err != nil {
			return err
		}
	}
	return tx.Commit()
}

func (s *SQLiteStore) migrateSchedules(ctx context.Context, podID string, dek []byte) error {
	type row struct {
		id, prompt string
	}
	rows, err := s.db.QueryContext(ctx,
		`SELECT id, prompt FROM schedules
		 WHERE bot_id IN (SELECT id FROM bots WHERE pod_id = ?) AND prompt NOT LIKE ?`,
		podID, "enc:v1:%")
	if err != nil {
		return err
	}
	var pending []row
	for rows.Next() {
		var r row
		if err := rows.Scan(&r.id, &r.prompt); err != nil {
			rows.Close()
			return err
		}
		pending = append(pending, r)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return err
	}
	if len(pending) == 0 {
		return nil
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	for _, r := range pending {
		prompt := r.prompt
		if !vault.IsEncryptedPodText(prompt) && prompt != "" {
			if prompt, err = vault.SealPodText(dek, podID, "schedules.prompt", prompt); err != nil {
				return err
			}
		}
		if _, err := tx.ExecContext(ctx, `UPDATE schedules SET prompt = ? WHERE id = ?`, prompt, r.id); err != nil {
			return err
		}
	}
	return tx.Commit()
}

func (s *SQLiteStore) migrateSpeechEvents(ctx context.Context, podID string, dek []byte) error {
	type row struct {
		id   int64
		text string
	}
	rows, err := s.db.QueryContext(ctx,
		`SELECT id, text FROM speech_events
		 WHERE pod_id = ? AND text NOT LIKE ?`,
		podID, "enc:v1:%")
	if err != nil {
		return err
	}
	var pending []row
	for rows.Next() {
		var r row
		if err := rows.Scan(&r.id, &r.text); err != nil {
			rows.Close()
			return err
		}
		pending = append(pending, r)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return err
	}
	if len(pending) == 0 {
		return nil
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	for _, r := range pending {
		text := r.text
		if !vault.IsEncryptedPodText(text) && text != "" {
			if text, err = vault.SealPodText(dek, podID, "speech_events.text", text); err != nil {
				return err
			}
		}
		if _, err := tx.ExecContext(ctx, `UPDATE speech_events SET text = ? WHERE id = ?`, text, r.id); err != nil {
			return err
		}
	}
	return tx.Commit()
}
