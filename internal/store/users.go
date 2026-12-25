package store

import (
	"context"
	"database/sql"
	"fmt"
	"strings"

	"github.com/EnigmaCurry/ratchet/internal/model"
)

const userColumns = `id, username, display_name, email, role, disabled, allow_private_llm_endpoints, max_pods, max_running_pods, max_total_cpus, max_total_memory_mb, created_at, updated_at`

func scanUser(sc rowScanner, u *model.User) error {
	var disabled, allowPrivateLLM int
	var createdAt, updatedAt int64
	if err := sc.Scan(
		&u.ID, &u.Username, &u.DisplayName, &u.Email, &u.Role, &disabled, &allowPrivateLLM,
		&u.MaxPods, &u.MaxRunningPods, &u.MaxTotalCPUs, &u.MaxTotalMemoryMB,
		&createdAt, &updatedAt,
	); err != nil {
		return err
	}
	u.Disabled = disabled != 0
	u.AllowPrivateLLMEndpoints = allowPrivateLLM != 0
	u.CreatedAt = fromNanos(createdAt)
	u.UpdatedAt = fromNanos(updatedAt)
	return nil
}

func normalizeUsername(raw string) string {
	return strings.ToLower(strings.TrimSpace(raw))
}

func normalizeUserRole(raw string) string {
	if strings.EqualFold(strings.TrimSpace(raw), model.UserRoleAdmin) {
		return model.UserRoleAdmin
	}
	return model.UserRoleUser
}

// CreateUser inserts a new tenant account with an immutable ID and unique
// lowercased username.
func (s *SQLiteStore) CreateUser(ctx context.Context, u model.User) (model.User, error) {
	u.Username = normalizeUsername(u.Username)
	if u.Username == "" {
		return model.User{}, fmt.Errorf("store: username must not be empty")
	}
	if len(u.Username) > 128 {
		return model.User{}, fmt.Errorf("store: username too long")
	}
	if u.ID == "" {
		u.ID = newUUID()
	}
	u.DisplayName = strings.TrimSpace(u.DisplayName)
	if u.DisplayName == "" {
		u.DisplayName = u.Username
	}
	u.Email = strings.TrimSpace(u.Email)
	u.Role = normalizeUserRole(u.Role)
	now := nowUTC()
	if u.CreatedAt.IsZero() {
		u.CreatedAt = now
	}
	if u.UpdatedAt.IsZero() {
		u.UpdatedAt = u.CreatedAt
	}
	_, err := s.db.ExecContext(ctx,
		`INSERT INTO users (`+userColumns+`) VALUES (?,?,?,?,?,?,?,?,?,?,?,?,?)`,
		u.ID, u.Username, u.DisplayName, u.Email, u.Role, boolInt(u.Disabled), boolInt(u.AllowPrivateLLMEndpoints),
		u.MaxPods, u.MaxRunningPods, u.MaxTotalCPUs, u.MaxTotalMemoryMB,
		toNanos(u.CreatedAt), toNanos(u.UpdatedAt),
	)
	if err != nil {
		if isUniqueViolation(err) {
			return model.User{}, fmt.Errorf("store: username %q already exists", u.Username)
		}
		return model.User{}, err
	}
	return u, nil
}

// GetUser looks up a user by immutable ID.
func (s *SQLiteStore) GetUser(ctx context.Context, id string) (model.User, error) {
	row := s.reader(ctx).QueryRowContext(ctx, `SELECT `+userColumns+` FROM users WHERE id = ?`, strings.TrimSpace(id))
	var u model.User
	if err := scanUser(row, &u); err != nil {
		if err == sql.ErrNoRows {
			return model.User{}, ErrNotFound
		}
		return model.User{}, err
	}
	return u, nil
}

// GetUserByUsername looks up a user by lowercased username.
func (s *SQLiteStore) GetUserByUsername(ctx context.Context, username string) (model.User, error) {
	row := s.reader(ctx).QueryRowContext(ctx, `SELECT `+userColumns+` FROM users WHERE username = ?`, normalizeUsername(username))
	var u model.User
	if err := scanUser(row, &u); err != nil {
		if err == sql.ErrNoRows {
			return model.User{}, ErrNotFound
		}
		return model.User{}, err
	}
	return u, nil
}

// EnsureUser returns an existing user by id or username, or creates one if
// absent (promoting the very first user in an empty DB to admin when role is empty).
func (s *SQLiteStore) EnsureUser(ctx context.Context, id, username, role string) (model.User, error) {
	id = strings.TrimSpace(id)
	username = normalizeUsername(username)
	if id == "" {
		id = username
	}
	if username == "" {
		username = normalizeUsername(id)
	}
	if id == "" {
		return model.User{}, fmt.Errorf("store: user id must not be empty")
	}
	if u, err := s.GetUser(ctx, id); err == nil {
		return u, nil
	}
	if u, err := s.GetUserByUsername(ctx, username); err == nil {
		return u, nil
	}
	if strings.TrimSpace(role) == "" {
		if n, err := s.CountUsers(ctx); err == nil && n == 0 {
			role = model.UserRoleAdmin
		} else {
			role = model.UserRoleUser
		}
	}
	u, err := s.CreateUser(ctx, model.User{
		ID:          id,
		Username:    username,
		DisplayName: username,
		Role:        role,
	})
	if err != nil {
		// Handle concurrent race cleanly.
		if existing, gerr := s.GetUser(ctx, id); gerr == nil {
			return existing, nil
		}
		if existing, gerr := s.GetUserByUsername(ctx, username); gerr == nil {
			return existing, nil
		}
		return model.User{}, err
	}
	return u, nil
}

// ListUsers returns all users ordered by creation time ascending.
func (s *SQLiteStore) ListUsers(ctx context.Context) ([]model.User, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT `+userColumns+` FROM users ORDER BY created_at ASC, username ASC`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []model.User{}
	for rows.Next() {
		var u model.User
		if err := scanUser(rows, &u); err != nil {
			return nil, err
		}
		out = append(out, u)
	}
	return out, rows.Err()
}

// EditUser writes the settings of a user that edit names, as model.Store says.
func (s *SQLiteStore) EditUser(ctx context.Context, id string, edit func(current model.User, activeAdmins int) (model.UserChange, error)) (before, after model.User, err error) {
	id = strings.TrimSpace(id)
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return before, after, err
	}
	defer tx.Rollback()
	read := func(u *model.User) error {
		err := scanUser(tx.QueryRowContext(ctx, `SELECT `+userColumns+` FROM users WHERE id = ?`, id), u)
		if err == sql.ErrNoRows {
			return ErrNotFound
		}
		return err
	}
	if err := read(&before); err != nil {
		return before, after, err
	}
	var admins int
	if err := tx.QueryRowContext(ctx, activeAdminsSQL).Scan(&admins); err != nil {
		return before, after, err
	}
	c, err := edit(before, admins)
	if err != nil {
		return before, after, err
	}

	var columns []string
	var args []any
	set := func(column string, value any) { columns, args = append(columns, column), append(args, value) }
	username := before.Username
	if c.Username != nil {
		if username = normalizeUsername(*c.Username); username == "" {
			return before, after, fmt.Errorf("store: username must not be empty")
		} else if len(username) > 128 {
			return before, after, fmt.Errorf("store: username too long")
		}
		set("username", username)
	}
	if c.DisplayName != nil {
		name := strings.TrimSpace(*c.DisplayName)
		if name == "" {
			name = username
		}
		set("display_name", name)
	}
	if c.Email != nil {
		set("email", strings.TrimSpace(*c.Email))
	}
	if c.Role != nil {
		set("role", normalizeUserRole(*c.Role))
	}
	if c.Disabled != nil {
		set("disabled", boolInt(*c.Disabled))
	}
	if c.AllowPrivateLLMEndpoints != nil {
		set("allow_private_llm_endpoints", boolInt(*c.AllowPrivateLLMEndpoints))
	}
	if c.MaxPods != nil {
		set("max_pods", *c.MaxPods)
	}
	if c.MaxRunningPods != nil {
		set("max_running_pods", *c.MaxRunningPods)
	}
	if c.MaxTotalCPUs != nil {
		set("max_total_cpus", *c.MaxTotalCPUs)
	}
	if c.MaxTotalMemoryMB != nil {
		set("max_total_memory_mb", *c.MaxTotalMemoryMB)
	}
	if len(columns) == 0 {
		return before, before, tx.Commit()
	}
	set("updated_at", toNanos(nowUTC()))
	if _, err := tx.ExecContext(ctx, `UPDATE users SET `+strings.Join(columns, " = ?, ")+` = ? WHERE id = ?`, append(args, id)...); err != nil {
		if isUniqueViolation(err) {
			return before, after, fmt.Errorf("store: username %q already exists", username)
		}
		return before, after, err
	}
	if err := read(&after); err != nil {
		return before, after, err
	}
	return before, after, tx.Commit()
}

// UpdateUserProfile writes the three settings of a profile. For tests; see EditUser.
func (s *SQLiteStore) UpdateUserProfile(ctx context.Context, id, username, displayName, email string) (model.User, error) {
	_, u, err := s.EditUser(ctx, id, func(model.User, int) (model.UserChange, error) {
		return model.UserChange{Username: &username, DisplayName: &displayName, Email: &email}, nil
	})
	return u, err
}

// UpdateUserAdmin writes all settings that are an admin's. For tests; see EditUser.
func (s *SQLiteStore) UpdateUserAdmin(ctx context.Context, u model.User) (model.User, error) {
	_, u, err := s.EditUser(ctx, u.ID, func(model.User, int) (model.UserChange, error) {
		return model.UserChange{Role: &u.Role, Disabled: &u.Disabled, AllowPrivateLLMEndpoints: &u.AllowPrivateLLMEndpoints, MaxPods: &u.MaxPods,
			MaxRunningPods: &u.MaxRunningPods, MaxTotalCPUs: &u.MaxTotalCPUs, MaxTotalMemoryMB: &u.MaxTotalMemoryMB}, nil
	})
	return u, err
}

// CountUsers returns the total number of registered user accounts.
func (s *SQLiteStore) CountUsers(ctx context.Context) (int, error) {
	var n int
	if err := s.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM users`).Scan(&n); err != nil {
		return 0, err
	}
	return n, nil
}

const activeAdminsSQL = `SELECT COUNT(*) FROM users WHERE role = 'admin' AND disabled = 0`

// CountActiveAdmins returns the number of enabled admin accounts.
func (s *SQLiteStore) CountActiveAdmins(ctx context.Context) (int, error) {
	var n int
	if err := s.db.QueryRowContext(ctx, activeAdminsSQL).Scan(&n); err != nil {
		return 0, err
	}
	return n, nil
}

// GetFirstActiveAdmin returns the earliest-created enabled admin account.
func (s *SQLiteStore) GetFirstActiveAdmin(ctx context.Context) (model.User, error) {
	row := s.db.QueryRowContext(ctx, `SELECT `+userColumns+` FROM users WHERE role = 'admin' AND disabled = 0 ORDER BY created_at ASC, id ASC LIMIT 1`)
	var u model.User
	if err := scanUser(row, &u); err != nil {
		if err == sql.ErrNoRows {
			return model.User{}, ErrNotFound
		}
		return model.User{}, err
	}
	return u, nil
}

// --- Pod Membership & Tenant-Scoped Pod Queries ----------------------------

// SetPodMember upserts a user's membership role on a Pod.
func (s *SQLiteStore) SetPodMember(ctx context.Context, podID, userID string, role model.PodRole) error {
	podID = strings.TrimSpace(podID)
	userID = strings.TrimSpace(userID)
	if podID == "" || userID == "" {
		return fmt.Errorf("store: pod_id and user_id must not be empty")
	}
	if model.PodRoleRank(role) == 0 {
		return fmt.Errorf("store: invalid pod role %q", role)
	}
	_, err := s.db.ExecContext(ctx,
		`INSERT INTO pod_members (pod_id, user_id, role, created_at) VALUES (?, ?, ?, ?)
		 ON CONFLICT(pod_id, user_id) DO UPDATE SET role = excluded.role`,
		podID, userID, string(role), toNanos(nowUTC()),
	)
	return err
}

// RemovePodMember deletes a user's membership on a Pod.
func (s *SQLiteStore) RemovePodMember(ctx context.Context, podID, userID string) error {
	res, err := s.db.ExecContext(ctx, `DELETE FROM pod_members WHERE pod_id = ? AND user_id = ?`, strings.TrimSpace(podID), strings.TrimSpace(userID))
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return ErrNotFound
	}
	return nil
}

// GetPodMemberRole returns a user's role on podID, or ErrNotFound if not a member.
func (s *SQLiteStore) GetPodMemberRole(ctx context.Context, podID, userID string) (model.PodRole, error) {
	var roleStr string
	err := s.reader(ctx).QueryRowContext(ctx,
		`SELECT role FROM pod_members WHERE pod_id = ? AND user_id = ?`,
		strings.TrimSpace(podID), strings.TrimSpace(userID),
	).Scan(&roleStr)
	if err == sql.ErrNoRows {
		// Backward-compat fallback for any Pod row created before pod_members existed.
		var owner string
		if oerr := s.reader(ctx).QueryRowContext(ctx, `SELECT owner_user_id FROM pods WHERE id = ?`, strings.TrimSpace(podID)).Scan(&owner); oerr == nil && owner != "" && owner == strings.TrimSpace(userID) {
			return model.PodRoleOwner, nil
		}
		return "", ErrNotFound
	}
	if err != nil {
		return "", err
	}
	return model.PodRole(roleStr), nil
}

// ListPodMembers returns all members of podID ordered by creation time.
func (s *SQLiteStore) ListPodMembers(ctx context.Context, podID string) ([]model.PodMember, error) {
	rows, err := s.db.QueryContext(ctx,
		`SELECT pod_id, user_id, role, created_at FROM pod_members WHERE pod_id = ? ORDER BY created_at ASC`,
		strings.TrimSpace(podID),
	)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []model.PodMember{}
	for rows.Next() {
		var m model.PodMember
		var roleStr string
		var createdAt int64
		if err := rows.Scan(&m.PodID, &m.UserID, &roleStr, &createdAt); err != nil {
			return nil, err
		}
		m.Role = model.PodRole(roleStr)
		m.CreatedAt = fromNanos(createdAt)
		out = append(out, m)
	}
	return out, rows.Err()
}

// CheckPodAccess reports whether userID holds at least minRole on podID.
func (s *SQLiteStore) CheckPodAccess(ctx context.Context, userID, podID string, minRole model.PodRole) (bool, error) {
	role, err := s.GetPodMemberRole(ctx, podID, userID)
	if err == ErrNotFound {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	return model.PodRoleAtLeast(role, minRole), nil
}

// unownedPodVisibleSQL matches a legacy Pod with no owner (owner_user_id = ”)
// only for an active admin, bound to the user ID parameter. Unowned Pods are
// never shared with every tenant.
const unownedPodVisibleSQL = `(p.owner_user_id = '' AND EXISTS (SELECT 1 FROM users u WHERE u.id = ? AND u.role = 'admin' AND u.disabled = 0))`

// ListPodsForUser returns all Pods accessible to userID (via pod_members, or
// unowned legacy Pods for active admins), ordered by sort_order, created_at, slug.
func (s *SQLiteStore) ListPodsForUser(ctx context.Context, userID string) ([]model.Pod, error) {
	userID = strings.TrimSpace(userID)
	if userID == "" {
		return []model.Pod{}, nil
	}
	prefixedCols := prefixColumns("p.", podColumns)
	rows, err := s.db.QueryContext(ctx,
		`SELECT `+prefixedCols+` FROM pods p
		 LEFT JOIN pod_members pm ON pm.pod_id = p.id AND pm.user_id = ?
		 WHERE pm.user_id IS NOT NULL OR `+unownedPodVisibleSQL+`
		 ORDER BY p.sort_order ASC, p.created_at ASC, p.slug ASC`,
		userID, userID,
	)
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

// GetPodBySlugForUser returns the Pod with slug accessible to userID.
func (s *SQLiteStore) GetPodBySlugForUser(ctx context.Context, userID, slug string) (model.Pod, error) {
	userID = strings.TrimSpace(userID)
	slug = strings.TrimSpace(slug)
	if userID == "" || slug == "" {
		return model.Pod{}, ErrNotFound
	}
	prefixedCols := prefixColumns("p.", podColumns)
	row := s.db.QueryRowContext(ctx,
		`SELECT `+prefixedCols+` FROM pods p
		 LEFT JOIN pod_members pm ON pm.pod_id = p.id AND pm.user_id = ?
		 WHERE (pm.user_id IS NOT NULL OR `+unownedPodVisibleSQL+`) AND p.slug = ?
		 LIMIT 1`,
		userID, userID, slug,
	)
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

// GetPodBySlugOrIDForUser resolves a Pod accessible to userID by slug first, then by ID.
func (s *SQLiteStore) GetPodBySlugOrIDForUser(ctx context.Context, userID, ref string) (model.Pod, error) {
	ref = strings.TrimSpace(ref)
	if strings.TrimSpace(userID) == "" || ref == "" {
		return model.Pod{}, ErrNotFound
	}
	if pod, err := s.GetPodBySlugForUser(ctx, userID, ref); err == nil {
		return pod, nil
	} else if err != ErrNotFound {
		return model.Pod{}, err
	}
	ok, err := s.CheckPodAccess(ctx, userID, ref, model.PodRoleViewer)
	if err != nil {
		return model.Pod{}, err
	}
	if !ok {
		return model.Pod{}, ErrNotFound
	}
	return s.GetPod(ctx, ref)
}

// CountPodsByOwner returns how many Pods are owned by ownerUserID.
func (s *SQLiteStore) CountPodsByOwner(ctx context.Context, ownerUserID string) (int, error) {
	var n int
	if err := s.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM pods WHERE owner_user_id = ?`, strings.TrimSpace(ownerUserID)).Scan(&n); err != nil {
		return 0, err
	}
	return n, nil
}

// ReorderPodsForUser persists a new drag-and-drop ordering strictly among Pods
// accessible to userID.
func (s *SQLiteStore) ReorderPodsForUser(ctx context.Context, userID string, podIDs []string) error {
	userID = strings.TrimSpace(userID)
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()

	rows, err := tx.QueryContext(ctx,
		`SELECT p.id FROM pods p LEFT JOIN pod_members pm ON pm.pod_id = p.id AND pm.user_id = ? WHERE pm.user_id IS NOT NULL OR `+unownedPodVisibleSQL+` ORDER BY p.sort_order ASC, p.created_at ASC, p.slug ASC`,
		userID, userID,
	)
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

func prefixColumns(prefix, cols string) string {
	parts := strings.Split(cols, ",")
	for i, p := range parts {
		parts[i] = prefix + strings.TrimSpace(p)
	}
	return strings.Join(parts, ", ")
}
