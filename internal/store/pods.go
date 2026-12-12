package store

import (
	"context"
	"database/sql"
	"fmt"

	"github.com/EnigmaCurry/ratchet/internal/model"
)

const podColumns = `id, slug, display_name, created_by, sandbox_image, env_json, disabled_skills_json, privileged, allow_privileged_messages, allowed_privileged_pods_json, idle_reap_seconds, cpu_limit, memory_limit_mb, encrypted, encrypted_dek, auto_lock_seconds, created_at`

func (s *SQLiteStore) scanPod(sc rowScanner, p *model.Pod) error {
	var envJSON, disabledJSON, allowedJSON string
	var privileged, allowPriv, idleReap int
	var cpuLimit float64
	var memLimitMB int64
	var encrypted, autoLockS int
	var encryptedDEK string
	var createdAt int64
	if err := sc.Scan(
		&p.ID, &p.Slug, &p.DisplayName, &p.CreatedBy, &p.SandboxImage,
		&envJSON, &disabledJSON, &privileged, &allowPriv, &allowedJSON, &idleReap,
		&cpuLimit, &memLimitMB, &encrypted, &encryptedDEK, &autoLockS, &createdAt,
	); err != nil {
		return err
	}
	p.Encrypted = encrypted != 0
	p.EncryptedDEK = encryptedDEK
	env, err := s.decodeEnvColumn(p.ID, p.Encrypted, "pods.env", envJSON)
	if err != nil {
		return err
	}
	p.Env = env
	p.DisabledSkills = unmarshalStringSlice(disabledJSON)
	p.Privileged = privileged != 0
	p.AllowPrivilegedMessages = allowPriv != 0
	p.AllowedPrivilegedPods = unmarshalStringSlice(allowedJSON)
	p.IdleReapSeconds = idleReap
	p.CPULimit = cpuLimit
	p.MemoryLimitMB = memLimitMB
	p.AutoLockSeconds = autoLockS
	p.CreatedAt = fromNanos(createdAt)
	return nil
}

// CreatePod inserts a new pod, generating an ID and timestamp when absent.
func (s *SQLiteStore) CreatePod(ctx context.Context, pod model.Pod) (model.Pod, error) {
	if err := validateSlugOrName(pod.Slug, "pod slug"); err != nil {
		return model.Pod{}, err
	}
	if pod.ID == "" {
		pod.ID = newUUID()
	}
	if pod.CreatedAt.IsZero() {
		pod.CreatedAt = nowUTC()
	}

	var existing string
	err := s.db.QueryRowContext(ctx, `SELECT id FROM pods WHERE slug = ?`, pod.Slug).Scan(&existing)
	if err == nil {
		return model.Pod{}, fmt.Errorf("store: pod slug %q already exists", pod.Slug)
	}
	if err != sql.ErrNoRows {
		return model.Pod{}, err
	}

	envJSON, err := s.encodeEnvForCreate(pod.ID, pod.Encrypted, "pods.env", pod.Env)
	if err != nil {
		return model.Pod{}, err
	}
	_, err = s.db.ExecContext(ctx,
		`INSERT INTO pods (`+podColumns+`) VALUES (?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?)`,
		pod.ID, pod.Slug, pod.DisplayName, pod.CreatedBy, pod.SandboxImage,
		envJSON, marshalStringSlice(pod.DisabledSkills),
		boolInt(pod.Privileged), boolInt(pod.AllowPrivilegedMessages),
		marshalStringSlice(pod.AllowedPrivilegedPods), pod.IdleReapSeconds,
		pod.CPULimit, pod.MemoryLimitMB,
		boolInt(pod.Encrypted), pod.EncryptedDEK, pod.AutoLockSeconds,
		toNanos(pod.CreatedAt),
	)
	if err != nil {
		if isUniqueViolation(err) {
			return model.Pod{}, fmt.Errorf("store: pod slug %q already exists", pod.Slug)
		}
		return model.Pod{}, err
	}
	s.applyPrivileged(&pod)
	return pod, nil
}

// GetPod returns a pod by ID.
func (s *SQLiteStore) GetPod(ctx context.Context, id string) (model.Pod, error) {
	row := s.db.QueryRowContext(ctx, `SELECT `+podColumns+` FROM pods WHERE id = ?`, id)
	var pod model.Pod
	if err := s.scanPod(row, &pod); err != nil {
		if err == sql.ErrNoRows {
			return model.Pod{}, ErrNotFound
		}
		return model.Pod{}, err
	}
	s.applyPrivileged(&pod)
	return pod, nil
}

// GetPodBySlug returns a pod by its unique slug.
func (s *SQLiteStore) GetPodBySlug(ctx context.Context, slug string) (model.Pod, error) {
	row := s.db.QueryRowContext(ctx, `SELECT `+podColumns+` FROM pods WHERE slug = ?`, slug)
	var pod model.Pod
	if err := s.scanPod(row, &pod); err != nil {
		if err == sql.ErrNoRows {
			return model.Pod{}, ErrNotFound
		}
		return model.Pod{}, err
	}
	s.applyPrivileged(&pod)
	return pod, nil
}

// ListPods returns all pods ordered by slug.
func (s *SQLiteStore) ListPods(ctx context.Context) ([]model.Pod, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT `+podColumns+` FROM pods ORDER BY slug ASC`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	pods := []model.Pod{}
	for rows.Next() {
		var p model.Pod
		if err := s.scanPod(rows, &p); err != nil {
			return nil, err
		}
		s.applyPrivileged(&p)
		pods = append(pods, p)
	}
	return pods, rows.Err()
}

// UpdatePod persists every mutable pod field (identified by ID).
func (s *SQLiteStore) UpdatePod(ctx context.Context, pod model.Pod) (model.Pod, error) {
	if pod.ID == "" {
		return model.Pod{}, fmt.Errorf("store: pod id must not be empty")
	}
	if err := validateSlugOrName(pod.Slug, "pod slug"); err != nil {
		return model.Pod{}, err
	}

	var dupID string
	err := s.db.QueryRowContext(ctx, `SELECT id FROM pods WHERE slug = ? AND id != ?`, pod.Slug, pod.ID).Scan(&dupID)
	if err == nil {
		return model.Pod{}, fmt.Errorf("store: pod slug %q already exists", pod.Slug)
	}
	if err != sql.ErrNoRows {
		return model.Pod{}, err
	}

	var encInt int
	var existingEnvRaw string
	err = s.db.QueryRowContext(ctx, `SELECT encrypted, env_json FROM pods WHERE id = ?`, pod.ID).Scan(&encInt, &existingEnvRaw)
	if err == sql.ErrNoRows {
		return model.Pod{}, ErrNotFound
	}
	if err != nil {
		return model.Pod{}, err
	}
	envJSON, err := s.encodeEnvForUpdate(pod.ID, encInt != 0, "pods.env", pod.Env, existingEnvRaw)
	if err != nil {
		return model.Pod{}, err
	}

	res, err := s.db.ExecContext(ctx,
		`UPDATE pods SET slug=?, display_name=?, created_by=?, sandbox_image=?, env_json=?, disabled_skills_json=?, privileged=?, allow_privileged_messages=?, allowed_privileged_pods_json=?, idle_reap_seconds=?, cpu_limit=?, memory_limit_mb=?, auto_lock_seconds=? WHERE id=?`,
		pod.Slug, pod.DisplayName, pod.CreatedBy, pod.SandboxImage,
		envJSON, marshalStringSlice(pod.DisabledSkills),
		boolInt(pod.Privileged), boolInt(pod.AllowPrivilegedMessages),
		marshalStringSlice(pod.AllowedPrivilegedPods), pod.IdleReapSeconds,
		pod.CPULimit, pod.MemoryLimitMB, pod.AutoLockSeconds, pod.ID,
	)
	if err != nil {
		if isUniqueViolation(err) {
			return model.Pod{}, fmt.Errorf("store: pod slug %q already exists", pod.Slug)
		}
		return model.Pod{}, err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return model.Pod{}, ErrNotFound
	}

	// Preserve the persisted created_at on the returned pod.
	return s.GetPod(ctx, pod.ID)
}

// DeletePod removes a pod (bots, messages, mailbox, checkpoints cascade).
// It also deletes the caches and FTS rows that have no FK to pods/bots.
func (s *SQLiteStore) DeletePod(ctx context.Context, id string) error {
	_, _ = s.db.ExecContext(ctx, `DELETE FROM messages_fts WHERE bot_id IN (SELECT id FROM bots WHERE pod_id = ?)`, id)
	_, _ = s.db.ExecContext(ctx, `DELETE FROM cached_bot_memory WHERE bot_id IN (SELECT id FROM bots WHERE pod_id = ?)`, id)
	_, _ = s.db.ExecContext(ctx, `DELETE FROM cached_pod_skills WHERE pod_id = ?`, id)
	res, err := s.db.ExecContext(ctx, `DELETE FROM pods WHERE id = ?`, id)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return ErrNotFound
	}
	return nil
}

func boolInt(b bool) int {
	if b {
		return 1
	}
	return 0
}
