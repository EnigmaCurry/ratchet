package store

import (
	"context"
	"database/sql"
	"time"

	"github.com/EnigmaCurry/ratchet/internal/model"
	"github.com/EnigmaCurry/ratchet/internal/vault"
)

const skillSourceColumns = `id, scope, pod_id, name, repo_url, ref, local_path, updated_at`

func scanSkillSource(sc rowScanner, src *model.SkillSource) error {
	var podID sql.NullString
	var updatedAt int64
	if err := sc.Scan(
		&src.ID, &src.Scope, &podID, &src.Name, &src.RepoURL, &src.Ref, &src.LocalPath, &updatedAt,
	); err != nil {
		return err
	}
	src.PodID = podID.String
	src.UpdatedAt = fromNanos(updatedAt)
	return nil
}

// CreateSkillSource inserts a Git skill repository source.
func (s *SQLiteStore) CreateSkillSource(ctx context.Context, src model.SkillSource) (model.SkillSource, error) {
	if src.ID == "" {
		src.ID = newUUID()
	}
	if src.UpdatedAt.IsZero() {
		src.UpdatedAt = nowUTC()
	}
	_, err := s.db.ExecContext(ctx,
		`INSERT INTO skill_sources (`+skillSourceColumns+`) VALUES (?,?,?,?,?,?,?,?)`,
		src.ID, src.Scope, nullableString(src.PodID), src.Name, src.RepoURL, src.Ref, src.LocalPath, toNanos(src.UpdatedAt),
	)
	if err != nil {
		return model.SkillSource{}, err
	}
	return src, nil
}

// GetSkillSource returns a skill source by ID.
func (s *SQLiteStore) GetSkillSource(ctx context.Context, id string) (model.SkillSource, error) {
	row := s.db.QueryRowContext(ctx, `SELECT `+skillSourceColumns+` FROM skill_sources WHERE id = ?`, id)
	var src model.SkillSource
	if err := scanSkillSource(row, &src); err != nil {
		if err == sql.ErrNoRows {
			return model.SkillSource{}, ErrNotFound
		}
		return model.SkillSource{}, err
	}
	return src, nil
}

// ListSkillSources returns skill sources filtered by scope (and podID for pod scope).
func (s *SQLiteStore) ListSkillSources(ctx context.Context, scope, podID string) ([]model.SkillSource, error) {
	query := `SELECT ` + skillSourceColumns + ` FROM skill_sources`
	var args []any
	var conds []string
	if scope != "" {
		conds = append(conds, `scope = ?`)
		args = append(args, scope)
	}
	if podID != "" {
		conds = append(conds, `pod_id = ?`)
		args = append(args, podID)
	}
	if len(conds) > 0 {
		query += ` WHERE ` + conds[0]
		for _, c := range conds[1:] {
			query += ` AND ` + c
		}
	}
	query += ` ORDER BY name ASC`

	rows, err := s.db.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	srcs := []model.SkillSource{}
	for rows.Next() {
		var src model.SkillSource
		if err := scanSkillSource(rows, &src); err != nil {
			return nil, err
		}
		srcs = append(srcs, src)
	}
	return srcs, rows.Err()
}

// TouchSkillSource updates a source's last-updated timestamp.
func (s *SQLiteStore) TouchSkillSource(ctx context.Context, id string, at time.Time) error {
	res, err := s.db.ExecContext(ctx, `UPDATE skill_sources SET updated_at = ? WHERE id = ?`, toNanos(at), id)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return ErrNotFound
	}
	return nil
}

// DeleteSkillSource removes a skill source.
func (s *SQLiteStore) DeleteSkillSource(ctx context.Context, id string) error {
	res, err := s.db.ExecContext(ctx, `DELETE FROM skill_sources WHERE id = ?`, id)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return ErrNotFound
	}
	return nil
}

// SaveCachedMemory upserts a bot's pinned MEMORY.md cache. The cache tables
// have no FK to bots/pods, so a missing bot is treated as unencrypted.
func (s *SQLiteStore) SaveCachedMemory(ctx context.Context, botID, content string) error {
	podID, encrypted, err := s.botPodEncryption(ctx, botID)
	if err != nil {
		if err == ErrNotFound {
			encrypted = false
		} else {
			return err
		}
	}
	encFlag, dek, err := s.resolveDEK(podID, encrypted)
	if err != nil {
		return err
	}
	defer vault.ZeroBytes(dek)
	if encFlag {
		if content, err = vault.SealPodText(dek, podID, "memory.content", content); err != nil {
			return err
		}
	}
	_, err = s.db.ExecContext(ctx,
		`INSERT INTO cached_bot_memory (bot_id, content, updated_at) VALUES (?,?,?)
		 ON CONFLICT(bot_id) DO UPDATE SET content = excluded.content, updated_at = excluded.updated_at`,
		botID, content, toNanos(nowUTC()),
	)
	return err
}

// resolveMemoryOwner maps a botID to the ID whose cached_bot_memory should be
// read: a task reads its parent bot's pinned MEMORY.md, so its parent_bot_id is
// resolved here. A missing or regular bot passes through unchanged.
func (s *SQLiteStore) resolveMemoryOwner(ctx context.Context, botID string) (string, error) {
	var kind, parent string
	if err := s.db.QueryRowContext(ctx, `SELECT kind, parent_bot_id FROM bots WHERE id = ?`, botID).Scan(&kind, &parent); err != nil {
		if err == sql.ErrNoRows {
			return botID, nil
		}
		return "", err
	}
	if kind == model.BotKindTask && parent != "" {
		return parent, nil
	}
	return botID, nil
}

// GetCachedMemory returns a bot's cached MEMORY.md (empty on miss). A task
// reads its parent bot's memory via parent_bot_id, preserving locked-pod
// redaction (ErrPodLocked while the parent's Pod is locked).
func (s *SQLiteStore) GetCachedMemory(ctx context.Context, botID string) (string, error) {
	owner, err := s.resolveMemoryOwner(ctx, botID)
	if err != nil {
		return "", err
	}
	podID, encrypted, err := s.botPodEncryption(ctx, owner)
	if err != nil {
		if err == ErrNotFound {
			encrypted = false
		} else {
			return "", err
		}
	}
	encFlag, dek, err := s.resolveDEK(podID, encrypted)
	if err != nil {
		return "", err
	}
	defer vault.ZeroBytes(dek)

	var content string
	err = s.db.QueryRowContext(ctx, `SELECT content FROM cached_bot_memory WHERE bot_id = ?`, owner).Scan(&content)
	if err == sql.ErrNoRows {
		return "", nil
	}
	if err != nil {
		return "", err
	}
	if encFlag {
		if content, err = vault.OpenPodText(dek, podID, "memory.content", content); err != nil {
			return "", err
		}
	}
	return content, nil
}

// SaveCachedPodSkills upserts a bot's resolved skills cache.
func (s *SQLiteStore) SaveCachedPodSkills(ctx context.Context, podID, botName string, skills []model.SkillMeta) error {
	encrypted, err := s.podEncrypted(ctx, podID)
	if err != nil {
		if err == ErrNotFound {
			encrypted = false
		} else {
			return err
		}
	}
	encFlag, dek, err := s.resolveDEK(podID, encrypted)
	if err != nil {
		return err
	}
	defer vault.ZeroBytes(dek)

	skillsJSON := marshalSkills(skills)
	if encFlag {
		if skillsJSON, err = vault.SealPodText(dek, podID, "skills.cache", skillsJSON); err != nil {
			return err
		}
	}
	_, err = s.db.ExecContext(ctx,
		`INSERT INTO cached_pod_skills (pod_id, bot_name, skills_json, updated_at) VALUES (?,?,?,?)
		 ON CONFLICT(pod_id, bot_name) DO UPDATE SET skills_json = excluded.skills_json, updated_at = excluded.updated_at`,
		podID, botName, skillsJSON, toNanos(nowUTC()),
	)
	return err
}

// GetCachedPodSkills returns a bot's cached resolved skills (empty slice on miss).
func (s *SQLiteStore) GetCachedPodSkills(ctx context.Context, podID, botName string) ([]model.SkillMeta, error) {
	encrypted, err := s.podEncrypted(ctx, podID)
	if err != nil {
		if err == ErrNotFound {
			encrypted = false
		} else {
			return nil, err
		}
	}
	encFlag, dek, err := s.resolveDEK(podID, encrypted)
	if err != nil {
		return nil, err
	}
	defer vault.ZeroBytes(dek)

	var skillsJSON string
	err = s.db.QueryRowContext(ctx, `SELECT skills_json FROM cached_pod_skills WHERE pod_id = ? AND bot_name = ?`, podID, botName).Scan(&skillsJSON)
	if err == sql.ErrNoRows {
		return []model.SkillMeta{}, nil
	}
	if err != nil {
		return nil, err
	}
	if encFlag && vault.IsEncryptedPodText(skillsJSON) {
		if skillsJSON, err = vault.OpenPodText(dek, podID, "skills.cache", skillsJSON); err != nil {
			return nil, err
		}
	}
	return unmarshalSkills(skillsJSON), nil
}
