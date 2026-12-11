package store

import (
	"context"

	"github.com/EnigmaCurry/ratchet/internal/model"
	"github.com/EnigmaCurry/ratchet/internal/vault"
)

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
	return nil
}

// readRows then update inside a tx pattern, honoring the single shared
// connection (rows are fully drained and closed before the tx opens).

func (s *SQLiteStore) migrateMessages(ctx context.Context, podID string, dek []byte) error {
	type row struct {
		seq                    int64
		content, reasoning, tc string
	}
	rows, err := s.db.QueryContext(ctx,
		`SELECT seq, content, reasoning_content, tool_calls_json FROM messages
		 WHERE pod_id = ?
		   AND (content NOT LIKE ? OR reasoning_content NOT LIKE ? OR (tool_calls_json NOT LIKE ? AND tool_calls_json != '[]'))`,
		podID, "enc:v1:%", "enc:v1:%", "enc:v1:%")
	if err != nil {
		return err
	}
	var pending []row
	for rows.Next() {
		var r row
		if err := rows.Scan(&r.seq, &r.content, &r.reasoning, &r.tc); err != nil {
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
		content, reasoning, tc := r.content, r.reasoning, r.tc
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
		if _, err := tx.ExecContext(ctx,
			`UPDATE messages SET content = ?, reasoning_content = ?, tool_calls_json = ? WHERE seq = ?`,
			content, reasoning, tc, r.seq); err != nil {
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
