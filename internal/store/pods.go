package store

import (
	"context"
	"database/sql"
	"fmt"
	"strings"

	"github.com/EnigmaCurry/ratchet/internal/model"
)

const podColumns = `id, owner_user_id, slug, display_name, created_by, sandbox_image, extra_packages, env_json, disabled_skills_json, privileged, allow_privileged_messages, allowed_privileged_pods_json, idle_reap_seconds, cpu_limit, memory_limit_mb, encrypted, encrypted_dek, ssh_enabled, auto_lock_seconds, sort_order, created_at`

func (s *SQLiteStore) scanPod(sc rowScanner, p *model.Pod) error {
	var extraPackagesJSON sql.NullString
	var envJSON, disabledJSON, allowedJSON string
	var privileged, allowPriv, idleReap int
	var cpuLimit float64
	var memLimitMB int64
	var encrypted, sshEnabled, autoLockS int
	var encryptedDEK string
	var sortOrder int
	var createdAt int64
	if err := sc.Scan(
		&p.ID, &p.OwnerUserID, &p.Slug, &p.DisplayName, &p.CreatedBy, &p.SandboxImage,
		&extraPackagesJSON, &envJSON, &disabledJSON, &privileged, &allowPriv, &allowedJSON, &idleReap,
		&cpuLimit, &memLimitMB, &encrypted, &encryptedDEK, &sshEnabled, &autoLockS, &sortOrder, &createdAt,
	); err != nil {
		return err
	}
	if p.OwnerUserID == "" && p.CreatedBy != "" {
		p.OwnerUserID = p.CreatedBy
	}
	if extraPackagesJSON.Valid {
		p.ExtraPackages = unmarshalOptionalStringSlice(extraPackagesJSON.String)
	} else {
		p.ExtraPackages = nil
	}
	p.Encrypted = encrypted != 0
	p.EncryptedDEK = encryptedDEK
	p.SSHEnabled = sshEnabled != 0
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
	p.SortOrder = sortOrder
	p.CreatedAt = fromNanos(createdAt)
	return nil
}

// CreatePod inserts a new pod, generating an ID and timestamp when absent, and
// registers the owning user in pod_members as 'owner'.
func (s *SQLiteStore) CreatePod(ctx context.Context, pod model.Pod) (model.Pod, error) {
	if err := validateSlugOrName(pod.Slug, "pod slug"); err != nil {
		return model.Pod{}, err
	}
	cleanExtraPkgs, err := model.ValidateAptPackages(pod.ExtraPackages)
	if err != nil {
		return model.Pod{}, fmt.Errorf("store: %w", err)
	}
	pod.ExtraPackages = cleanExtraPkgs
	if pod.ID == "" {
		pod.ID = newUUID()
	}
	pod.OwnerUserID = strings.TrimSpace(pod.OwnerUserID)
	pod.CreatedBy = strings.TrimSpace(pod.CreatedBy)
	if pod.OwnerUserID == "" && pod.CreatedBy != "" {
		pod.OwnerUserID = pod.CreatedBy
	}
	if pod.CreatedBy == "" && pod.OwnerUserID != "" {
		pod.CreatedBy = pod.OwnerUserID
	}
	if pod.CreatedAt.IsZero() {
		pod.CreatedAt = nowUTC()
	}

	var existing string
	err = s.db.QueryRowContext(ctx, `SELECT id FROM pods WHERE owner_user_id = ? AND slug = ?`, pod.OwnerUserID, pod.Slug).Scan(&existing)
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
	if pod.SortOrder == 0 {
		if err := s.db.QueryRowContext(ctx, `SELECT COALESCE(MAX(sort_order), 0) + 1 FROM pods WHERE owner_user_id = ?`, pod.OwnerUserID).Scan(&pod.SortOrder); err != nil {
			return model.Pod{}, err
		}
	}
	_, err = s.db.ExecContext(ctx,
		`INSERT INTO pods (`+podColumns+`) VALUES (?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?)`,
		pod.ID, pod.OwnerUserID, pod.Slug, pod.DisplayName, pod.CreatedBy, pod.SandboxImage,
		marshalStringSlice(pod.ExtraPackages),
		envJSON, marshalStringSlice(pod.DisabledSkills),
		boolInt(pod.Privileged), boolInt(pod.AllowPrivilegedMessages),
		marshalStringSlice(pod.AllowedPrivilegedPods), pod.IdleReapSeconds,
		pod.CPULimit, pod.MemoryLimitMB,
		boolInt(pod.Encrypted), pod.EncryptedDEK, boolInt(pod.SSHEnabled), pod.AutoLockSeconds, pod.SortOrder,
		toNanos(pod.CreatedAt),
	)
	if err != nil {
		if isUniqueViolation(err) {
			return model.Pod{}, fmt.Errorf("store: pod slug %q already exists", pod.Slug)
		}
		return model.Pod{}, err
	}
	if pod.OwnerUserID != "" {
		_, _ = s.db.ExecContext(ctx,
			`INSERT OR IGNORE INTO pod_members (pod_id, user_id, role, created_at) VALUES (?, ?, ?, ?)`,
			pod.ID, pod.OwnerUserID, string(model.PodRoleOwner), toNanos(pod.CreatedAt),
		)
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

// GetPodBySlugOrID resolves a Pod by slug first, then by ID, so both forms work
// interchangeably in user-facing references (e.g. SSH podRef).
func (s *SQLiteStore) GetPodBySlugOrID(ctx context.Context, ref string) (model.Pod, error) {
	if strings.TrimSpace(ref) == "" {
		return model.Pod{}, ErrNotFound
	}
	pod, err := s.GetPodBySlug(ctx, ref)
	if err == nil {
		return pod, nil
	}
	if err != ErrNotFound {
		return model.Pod{}, err
	}
	return s.GetPod(ctx, ref)
}

// ListPods returns all pods ordered by sort_order, then created_at, then slug.
func (s *SQLiteStore) ListPods(ctx context.Context) ([]model.Pod, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT `+podColumns+` FROM pods ORDER BY sort_order ASC, created_at ASC, slug ASC`)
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
	cleanExtraPkgs, err := model.ValidateAptPackages(pod.ExtraPackages)
	if err != nil {
		return model.Pod{}, fmt.Errorf("store: %w", err)
	}
	pod.ExtraPackages = cleanExtraPkgs

	var existingOwner string
	var encInt int
	var existingEnvRaw string
	var existingSortOrder int
	err = s.db.QueryRowContext(ctx, `SELECT owner_user_id, encrypted, env_json, sort_order FROM pods WHERE id = ?`, pod.ID).Scan(&existingOwner, &encInt, &existingEnvRaw, &existingSortOrder)
	if err == sql.ErrNoRows {
		return model.Pod{}, ErrNotFound
	}
	if err != nil {
		return model.Pod{}, err
	}
	ownerForDup := existingOwner
	if ownerForDup == "" {
		ownerForDup = strings.TrimSpace(pod.OwnerUserID)
	}
	var dupID string
	err = s.db.QueryRowContext(ctx, `SELECT id FROM pods WHERE owner_user_id = ? AND slug = ? AND id != ?`, ownerForDup, pod.Slug, pod.ID).Scan(&dupID)
	if err == nil {
		return model.Pod{}, fmt.Errorf("store: pod slug %q already exists", pod.Slug)
	}
	if err != sql.ErrNoRows {
		return model.Pod{}, err
	}
	if pod.SortOrder == 0 {
		pod.SortOrder = existingSortOrder
	}
	envJSON, err := s.encodeEnvForUpdate(pod.ID, encInt != 0, "pods.env", pod.Env, existingEnvRaw)
	if err != nil {
		return model.Pod{}, err
	}

	res, err := s.db.ExecContext(ctx,
		`UPDATE pods SET slug=?, display_name=?, created_by=?, sandbox_image=?, extra_packages=?, env_json=?, disabled_skills_json=?, privileged=?, allow_privileged_messages=?, allowed_privileged_pods_json=?, idle_reap_seconds=?, cpu_limit=?, memory_limit_mb=?, ssh_enabled=?, auto_lock_seconds=?, sort_order=? WHERE id=?`,
		pod.Slug, pod.DisplayName, pod.CreatedBy, pod.SandboxImage,
		marshalStringSlice(pod.ExtraPackages),
		envJSON, marshalStringSlice(pod.DisabledSkills),
		boolInt(pod.Privileged), boolInt(pod.AllowPrivilegedMessages),
		marshalStringSlice(pod.AllowedPrivilegedPods), pod.IdleReapSeconds,
		pod.CPULimit, pod.MemoryLimitMB, boolInt(pod.SSHEnabled), pod.AutoLockSeconds, pod.SortOrder, pod.ID,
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

// UpdatePodExtraPackages updates ONLY the extra_packages column on an existing
// Pod (validating pkgs via model.ValidateAptPackages) without touching env_json
// or any other Pod column, avoiding any encrypted-Pod env_json TOCTOU race.
func (s *SQLiteStore) UpdatePodExtraPackages(ctx context.Context, podID string, pkgs []string) (model.Pod, error) {
	if strings.TrimSpace(podID) == "" {
		return model.Pod{}, fmt.Errorf("store: pod id must not be empty")
	}
	cleanPkgs, err := model.ValidateAptPackages(pkgs)
	if err != nil {
		return model.Pod{}, fmt.Errorf("store: %w", err)
	}
	res, err := s.db.ExecContext(ctx,
		`UPDATE pods SET extra_packages = ? WHERE id = ?`,
		marshalStringSlice(cleanPkgs), podID,
	)
	if err != nil {
		return model.Pod{}, err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return model.Pod{}, ErrNotFound
	}
	return s.GetPod(ctx, podID)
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

// ReorderPods persists a new drag-and-drop ordering for all Pods. podIDs is the
// desired full (or partial) order; every supplied ID must exist (duplicates are
// ignored). Unmentioned Pods keep their relative order and are appended after
// the explicitly ordered ones.
func (s *SQLiteStore) ReorderPods(ctx context.Context, podIDs []string) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()

	rows, err := tx.QueryContext(ctx, `SELECT id FROM pods ORDER BY sort_order ASC, created_at ASC, slug ASC`)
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
	for _, id := range podIDs {
		if !existingSet[id] {
			return ErrNotFound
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
		if _, err := tx.ExecContext(ctx, `UPDATE pods SET sort_order = ? WHERE id = ?`, i+1, id); err != nil {
			return err
		}
	}
	return tx.Commit()
}

func boolInt(b bool) int {
	if b {
		return 1
	}
	return 0
}
