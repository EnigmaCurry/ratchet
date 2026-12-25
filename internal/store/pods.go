package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"strings"

	"github.com/EnigmaCurry/ratchet/internal/model"
)

const podColumns = `id, owner_user_id, slug, display_name, created_by, sandbox_image, extra_packages, egress_policy, bash_approval_policy, env_json, disabled_skills_json, privileged, allow_privileged_messages, allowed_privileged_pods_json, idle_reap_seconds, cpu_limit, memory_limit_mb, encrypted, encrypted_dek, ssh_enabled, speech_enabled, auto_lock_seconds, sort_order, created_at, sandbox_image_set_by`

func marshalEgressPolicy(p *model.PodEgressPolicy) (string, *model.PodEgressPolicy, error) {
	if p == nil {
		return "", nil, nil
	}
	clean, err := model.NormalizeAndValidateEgressPolicy(p)
	if err != nil {
		return "", nil, err
	}
	b, err := json.Marshal(clean)
	if err != nil {
		return "", nil, err
	}
	return string(b), &clean, nil
}

func decodeEgressPolicyColumn(raw sql.NullString) (*model.PodEgressPolicy, error) {
	if !raw.Valid {
		return nil, nil
	}
	s := strings.TrimSpace(raw.String)
	if s == "" || s == "null" {
		return nil, nil
	}
	var parsed model.PodEgressPolicy
	if err := json.Unmarshal([]byte(s), &parsed); err != nil {
		return nil, fmt.Errorf("store: decode pods.egress_policy: %w", err)
	}
	clean, err := model.NormalizeAndValidateEgressPolicy(&parsed)
	if err != nil {
		return nil, fmt.Errorf("store: invalid pods.egress_policy: %w", err)
	}
	return &clean, nil
}

func (s *SQLiteStore) scanPod(sc rowScanner, p *model.Pod) error {
	var extraPackagesJSON, egressPolicyJSON, bashApprovalPolicyJSON sql.NullString
	var envJSON, disabledJSON, allowedJSON string
	var privileged, allowPriv, idleReap int
	var cpuLimit float64
	var memLimitMB int64
	var encrypted, sshEnabled, speechEnabled, autoLockS int
	var encryptedDEK string
	var sortOrder int
	var createdAt int64
	if err := sc.Scan(
		&p.ID, &p.OwnerUserID, &p.Slug, &p.DisplayName, &p.CreatedBy, &p.SandboxImage,
		&extraPackagesJSON, &egressPolicyJSON, &bashApprovalPolicyJSON, &envJSON, &disabledJSON, &privileged, &allowPriv, &allowedJSON, &idleReap,
		&cpuLimit, &memLimitMB, &encrypted, &encryptedDEK, &sshEnabled, &speechEnabled, &autoLockS, &sortOrder, &createdAt, &p.SandboxImageSetBy,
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
	egressPol, err := decodeEgressPolicyColumn(egressPolicyJSON)
	if err != nil {
		return err
	}
	p.EgressPolicy = egressPol
	p.Encrypted = encrypted != 0
	p.EncryptedDEK = encryptedDEK
	p.SSHEnabled = sshEnabled != 0
	p.SpeechEnabled = speechEnabled != 0
	bashPol, hidden, err := s.decodeBashApprovalPolicyColumn(p.ID, p.Encrypted, bashApprovalPolicyJSON)
	if err != nil {
		return err
	}
	p.BashApprovalPolicy = bashPol
	p.BashApprovalPolicyUnread = hidden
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
	egressPolicyJSON, cleanEgressPol, err := marshalEgressPolicy(pod.EgressPolicy)
	if err != nil {
		return model.Pod{}, fmt.Errorf("store: %w", err)
	}
	pod.EgressPolicy = cleanEgressPol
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
	bashApprovalPolicyJSON, cleanBashPol, err := s.encodeBashApprovalPolicyForCreate(pod.ID, pod.Encrypted, pod.BashApprovalPolicy)
	if err != nil {
		return model.Pod{}, err
	}
	pod.BashApprovalPolicy = cleanBashPol
	if pod.SortOrder == 0 {
		if err := s.db.QueryRowContext(ctx, `SELECT COALESCE(MAX(sort_order), 0) + 1 FROM pods WHERE owner_user_id = ?`, pod.OwnerUserID).Scan(&pod.SortOrder); err != nil {
			return model.Pod{}, err
		}
	}
	_, err = s.db.ExecContext(ctx,
		`INSERT INTO pods (`+podColumns+`) VALUES (?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?)`,
		pod.ID, pod.OwnerUserID, pod.Slug, pod.DisplayName, pod.CreatedBy, pod.SandboxImage,
		marshalStringSlice(pod.ExtraPackages), egressPolicyJSON, bashApprovalPolicyJSON,
		envJSON, marshalStringSlice(pod.DisabledSkills),
		boolInt(pod.Privileged), boolInt(pod.AllowPrivilegedMessages),
		marshalStringSlice(pod.AllowedPrivilegedPods), pod.IdleReapSeconds,
		pod.CPULimit, pod.MemoryLimitMB,
		boolInt(pod.Encrypted), pod.EncryptedDEK, boolInt(pod.SSHEnabled), boolInt(pod.SpeechEnabled), pod.AutoLockSeconds, pod.SortOrder,
		toNanos(pod.CreatedAt), strings.TrimSpace(pod.SandboxImageSetBy),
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
	row := s.reader(ctx).QueryRowContext(ctx, `SELECT `+podColumns+` FROM pods WHERE id = ?`, id)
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

// UpdatePod persists every mutable pod field (identified by ID), less the policy if
// pod.BashApprovalPolicyUnread is set. It is not in model.Store, and for tests only: with a
// Pod that was read before it undoes what was stored since. Use EditPod.
//
// sandbox_image_set_by is kept while sandbox_image is unchanged (so re-saving
// a fetched row never drops an admin's approval) and is replaced by
// pod.SandboxImageSetBy when the image changes (so a changed image is
// quarantined unless the caller records the admin who set it). Approving an
// unchanged image goes through SetPodSandboxImage. The slug cannot be changed
// (model.ErrPodSlugFixed).
func (s *SQLiteStore) UpdatePod(ctx context.Context, pod model.Pod) (model.Pod, error) {
	if pod.ID == "" {
		return model.Pod{}, fmt.Errorf("store: pod id must not be empty")
	}
	cleanExtraPkgs, err := model.ValidateAptPackages(pod.ExtraPackages)
	if err != nil {
		return model.Pod{}, fmt.Errorf("store: %w", err)
	}
	pod.ExtraPackages = cleanExtraPkgs
	egressPolicyJSON, cleanEgressPol, err := marshalEgressPolicy(pod.EgressPolicy)
	if err != nil {
		return model.Pod{}, fmt.Errorf("store: %w", err)
	}
	pod.EgressPolicy = cleanEgressPol

	var existingSlug string
	var encInt int
	var existingEnvRaw string
	var existingBashPolRaw string
	var existingSortOrder int
	err = s.db.QueryRowContext(ctx, `SELECT slug, encrypted, env_json, bash_approval_policy, sort_order FROM pods WHERE id = ?`, pod.ID).Scan(&existingSlug, &encInt, &existingEnvRaw, &existingBashPolRaw, &existingSortOrder)
	if err == sql.ErrNoRows {
		return model.Pod{}, ErrNotFound
	}
	if err != nil {
		return model.Pod{}, err
	}
	if pod.Slug != existingSlug {
		return model.Pod{}, model.ErrPodSlugFixed
	}
	if pod.SortOrder == 0 {
		pod.SortOrder = existingSortOrder
	}
	envJSON, err := s.encodeEnvForUpdate(pod.ID, encInt != 0, "pods.env", pod.Env, existingEnvRaw)
	if err != nil {
		return model.Pod{}, err
	}
	bashApprovalPolicyJSON := existingBashPolRaw
	if !pod.BashApprovalPolicyUnread {
		bashApprovalPolicyJSON, _, err = s.encodeBashApprovalPolicyForUpdate(pod.ID, encInt != 0, pod.BashApprovalPolicy, existingBashPolRaw)
		if err != nil {
			return model.Pod{}, err
		}
	}

	res, err := s.db.ExecContext(ctx,
		`UPDATE pods SET display_name=?, created_by=?, sandbox_image=?, extra_packages=?, egress_policy=?, bash_approval_policy=CASE WHEN ? THEN bash_approval_policy ELSE ? END, env_json=?, disabled_skills_json=?, privileged=?, allow_privileged_messages=?, allowed_privileged_pods_json=?, idle_reap_seconds=?, cpu_limit=?, memory_limit_mb=?, ssh_enabled=?, speech_enabled=?, auto_lock_seconds=?, sort_order=?, sandbox_image_set_by=CASE WHEN sandbox_image = ? THEN sandbox_image_set_by ELSE ? END WHERE id=?`,
		pod.DisplayName, pod.CreatedBy, pod.SandboxImage,
		marshalStringSlice(pod.ExtraPackages), egressPolicyJSON, boolInt(pod.BashApprovalPolicyUnread), bashApprovalPolicyJSON,
		envJSON, marshalStringSlice(pod.DisabledSkills),
		boolInt(pod.Privileged), boolInt(pod.AllowPrivilegedMessages),
		marshalStringSlice(pod.AllowedPrivilegedPods), pod.IdleReapSeconds,
		pod.CPULimit, pod.MemoryLimitMB,
		boolInt(pod.SSHEnabled), boolInt(pod.SpeechEnabled), pod.AutoLockSeconds, pod.SortOrder,
		pod.SandboxImage, strings.TrimSpace(pod.SandboxImageSetBy), pod.ID,
	)
	if err != nil {
		return model.Pod{}, err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return model.Pod{}, ErrNotFound
	}

	// Preserve the persisted created_at on the returned pod.
	return s.GetPod(ctx, pod.ID)
}

// EditPod implements model.Store.
func (s *SQLiteStore) EditPod(ctx context.Context, podID string, edit func(current model.Pod) (model.PodChange, error)) (before, after model.Pod, err error) {
	if strings.TrimSpace(podID) == "" {
		return before, after, fmt.Errorf("store: pod id must not be empty")
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return before, after, err
	}
	defer tx.Rollback()
	// A write first: it locks out other processes, so that the row stays as it is read.
	res, err := tx.ExecContext(ctx, `UPDATE pods SET id = id WHERE id = ?`, podID)
	if err != nil {
		return before, after, err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return before, after, ErrNotFound
	}
	read := func(pod *model.Pod) error {
		if err := s.scanPod(tx.QueryRowContext(ctx, `SELECT `+podColumns+` FROM pods WHERE id = ?`, podID), pod); err != nil {
			return err
		}
		s.applyPrivileged(pod)
		return nil
	}
	var current model.Pod
	if err := read(&current); err != nil {
		return before, after, err
	}
	change, err := edit(current)
	if err != nil {
		return before, after, err
	}
	columns, args, err := s.podChangeColumns(ctx, tx, current, change)
	if err != nil {
		return before, after, err
	}
	changed := current
	if len(columns) > 0 {
		if _, err := tx.ExecContext(ctx, `UPDATE pods SET `+strings.Join(columns, " = ?, ")+` = ? WHERE id = ?`, append(args, podID)...); err != nil {
			return before, after, err
		}
		changed = model.Pod{}
		if err := read(&changed); err != nil {
			return before, after, err
		}
	}
	if err := tx.Commit(); err != nil {
		return before, after, err
	}
	return current, changed, nil
}

// podChangeColumns returns the columns that c changes of the Pod current, and their values.
func (s *SQLiteStore) podChangeColumns(ctx context.Context, tx *sql.Tx, current model.Pod, c model.PodChange) (columns []string, args []any, err error) {
	set := func(column string, value any) {
		columns, args = append(columns, column), append(args, value)
	}
	if c.DisplayName != nil {
		set("display_name", *c.DisplayName)
	}
	if c.SandboxImage != nil && *c.SandboxImage != current.SandboxImage {
		set("sandbox_image", *c.SandboxImage)
		by := ""
		if c.SandboxImageSetBy != nil {
			by = strings.TrimSpace(*c.SandboxImageSetBy)
		}
		set("sandbox_image_set_by", by)
	} else if c.SandboxImage == nil && c.SandboxImageSetBy != nil {
		set("sandbox_image_set_by", strings.TrimSpace(*c.SandboxImageSetBy))
	}
	if c.ExtraPackages != nil {
		clean, err := model.ValidateAptPackages(*c.ExtraPackages)
		if err != nil {
			return nil, nil, fmt.Errorf("store: %w", err)
		}
		set("extra_packages", marshalStringSlice(clean))
	}
	if c.EgressPolicy != nil {
		raw, _, err := marshalEgressPolicy(*c.EgressPolicy)
		if err != nil {
			return nil, nil, fmt.Errorf("store: %w", err)
		}
		set("egress_policy", raw)
	}
	if c.Env != nil || c.BashApprovalPolicy != nil {
		// Sealed, they stay as they are when a locked Pod's are to be emptied.
		var envRaw, policyRaw string
		if err := tx.QueryRowContext(ctx, `SELECT env_json, COALESCE(bash_approval_policy, '') FROM pods WHERE id = ?`, current.ID).Scan(&envRaw, &policyRaw); err != nil {
			return nil, nil, err
		}
		if c.Env != nil {
			raw, err := s.encodeEnvForUpdate(current.ID, current.Encrypted, "pods.env", *c.Env, envRaw)
			if err != nil {
				return nil, nil, err
			}
			set("env_json", raw)
		}
		if c.BashApprovalPolicy != nil {
			raw, _, err := s.encodeBashApprovalPolicyForUpdate(current.ID, current.Encrypted, *c.BashApprovalPolicy, policyRaw)
			if err != nil {
				return nil, nil, err
			}
			set("bash_approval_policy", raw)
		}
	}
	if c.DisabledSkills != nil {
		set("disabled_skills_json", marshalStringSlice(*c.DisabledSkills))
	}
	if c.Privileged != nil {
		set("privileged", boolInt(*c.Privileged))
	}
	if c.AllowPrivilegedMessages != nil {
		set("allow_privileged_messages", boolInt(*c.AllowPrivilegedMessages))
	}
	if c.AllowedPrivilegedPods != nil {
		set("allowed_privileged_pods_json", marshalStringSlice(*c.AllowedPrivilegedPods))
	}
	if c.IdleReapSeconds != nil {
		set("idle_reap_seconds", *c.IdleReapSeconds)
	}
	if c.CPULimit != nil {
		set("cpu_limit", *c.CPULimit)
	}
	if c.MemoryLimitMB != nil {
		set("memory_limit_mb", *c.MemoryLimitMB)
	}
	if c.SSHEnabled != nil {
		set("ssh_enabled", boolInt(*c.SSHEnabled))
	}
	if c.SpeechEnabled != nil {
		set("speech_enabled", boolInt(*c.SpeechEnabled))
	}
	if c.AutoLockSeconds != nil {
		set("auto_lock_seconds", *c.AutoLockSeconds)
	}
	if c.SortOrder != nil {
		set("sort_order", *c.SortOrder)
	}
	return columns, args, nil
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

// ResetPodHistory wipes a Pod's chat transcripts and everything derived from
// them — messages (and their FTS index), speech events, checkpoints, mailbox
// events, task chains, cached memory/skills, one-shot and child-task schedules,
// and every child task — while preserving the Pod's configuration, members,
// webhooks, bookmarks, encryption key, and its surviving parent bots (including
// their settings and sealed env/task columns). Surviving parent bots' runtime
// columns are reset to clean idle defaults. The wipe runs atomically in a
// single transaction and succeeds without unlocking a locked encrypted Pod,
// because it only touches the bots' runtime columns (state,
// active_checkpoint_id, next_task_seq) and never the sealed env_json or the
// encrypted task text fields.
func (s *SQLiteStore) ResetPodHistory(ctx context.Context, podID string) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()

	var one int
	if err := tx.QueryRowContext(ctx, `SELECT 1 FROM pods WHERE id = ?`, podID).Scan(&one); err != nil {
		if err == sql.ErrNoRows {
			return ErrNotFound
		}
		return err
	}

	// Pod-scoped bot IDs, resolved before the child-task rows are removed so the
	// subqueries see every bot (parents and tasks) of the Pod.
	podBots := `SELECT id FROM bots WHERE pod_id = ?`
	stmts := []struct {
		query string
		args  []any
	}{
		{`DELETE FROM messages_fts WHERE bot_id IN (` + podBots + `)`, []any{podID}},
		{`DELETE FROM messages WHERE pod_id = ?`, []any{podID}},
		{`DELETE FROM speech_events WHERE pod_id = ?`, []any{podID}},
		{`DELETE FROM checkpoints WHERE bot_id IN (` + podBots + `)`, []any{podID}},
		{`DELETE FROM mailbox_events WHERE pod_id = ?`, []any{podID}},
		{`DELETE FROM bash_approvals WHERE pod_id = ?`, []any{podID}},
		{`DELETE FROM bot_budget_pauses WHERE pod_id = ?`, []any{podID}},
		// The workspace was recreated: its approved start-up files are gone.
		{`DELETE FROM pod_boot_files WHERE pod_id = ?`, []any{podID}},
		// Advance Matrix bridge_from inside the same transaction so wiping
		// mailbox_events never reopens replay of pre-reset Matrix events.
		{`UPDATE matrix_rooms SET bridge_from = ? WHERE bot_id IN (` + podBots + `)`, []any{toNanos(nowUTC()), podID}},
		{`DELETE FROM task_chains WHERE pod_id = ?`, []any{podID}},
		{`DELETE FROM cached_bot_memory WHERE bot_id IN (` + podBots + `)`, []any{podID}},
		{`DELETE FROM cached_pod_skills WHERE pod_id = ?`, []any{podID}},
		// Child-task schedules and one-shot conversation timers go; parent bots'
		// recurring cron schedules survive.
		{`DELETE FROM schedules WHERE bot_id IN (` + podBots + `) AND (kind = 'once' OR bot_id IN (SELECT id FROM bots WHERE pod_id = ? AND kind = 'task'))`, []any{podID, podID}},
		{`DELETE FROM bots WHERE pod_id = ? AND kind = 'task'`, []any{podID}},
		{`UPDATE bots SET state = 'sleeping', active_checkpoint_id = '', next_task_seq = 0 WHERE pod_id = ?`, []any{podID}},
	}
	for _, st := range stmts {
		if _, err := tx.ExecContext(ctx, st.query, st.args...); err != nil {
			return err
		}
	}
	return tx.Commit()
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

// SetPodSandboxImage sets a Pod's base sandbox image ("" = the server default)
// and who set it (the admin's user id; "" for none) in one write. It is the
// only way to approve an unchanged custom image.
func (s *SQLiteStore) SetPodSandboxImage(ctx context.Context, podID, image, setBy string) (model.Pod, error) {
	if strings.TrimSpace(podID) == "" {
		return model.Pod{}, fmt.Errorf("store: pod id must not be empty")
	}
	res, err := s.db.ExecContext(ctx, `UPDATE pods SET sandbox_image = ?, sandbox_image_set_by = ? WHERE id = ?`,
		strings.TrimSpace(image), strings.TrimSpace(setBy), podID)
	if err != nil {
		return model.Pod{}, err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return model.Pod{}, ErrNotFound
	}
	return s.GetPod(ctx, podID)
}
