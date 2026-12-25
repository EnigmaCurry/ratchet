package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"strings"
	"time"

	"github.com/EnigmaCurry/ratchet/internal/model"
	"github.com/EnigmaCurry/ratchet/internal/vault"
)

// Compile-time check that SQLiteStore implements model.BashApprovalStore.
var _ model.BashApprovalStore = (*SQLiteStore)(nil)

func marshalBashApprovalPolicy(p *model.PodBashApprovalPolicy) (string, *model.PodBashApprovalPolicy, error) {
	if p == nil {
		return "", nil, nil
	}
	clean, err := model.NormalizeAndValidateBashApprovalPolicy(p)
	if err != nil {
		return "", nil, err
	}
	b, err := json.Marshal(clean)
	if err != nil {
		return "", nil, err
	}
	return string(b), &clean, nil
}

// decodeBashApprovalPolicyColumn reads a stored policy. hidden is true when
// there is one that cannot be read because the Pod is locked.
func (s *SQLiteStore) decodeBashApprovalPolicyColumn(podID string, encrypted bool, raw sql.NullString) (policy *model.PodBashApprovalPolicy, hidden bool, err error) {
	if !raw.Valid {
		return nil, false, nil
	}
	str := strings.TrimSpace(raw.String)
	if str == "" || str == "null" {
		return nil, false, nil
	}
	if encrypted {
		_, dek, err := s.resolveDEK(podID, true)
		if err != nil {
			// Locked encrypted Pod: reading the Pod still works (GET /api/pods),
			// without the rules. hidden tells the approval gate that there may be
			// a policy, so that it does not take the missing one for "off".
			return nil, true, nil
		}
		defer vault.ZeroBytes(dek)
		plain, err := vault.OpenPodText(dek, podID, bashApprovalPolicyScope, str)
		if err != nil {
			return nil, false, fmt.Errorf("store: open pods.bash_approval_policy: %w", err)
		}
		str = strings.TrimSpace(plain)
		if str == "" || str == "null" {
			return nil, false, nil
		}
	}
	var parsed model.PodBashApprovalPolicy
	if err := json.Unmarshal([]byte(str), &parsed); err != nil {
		return nil, false, fmt.Errorf("store: decode pods.bash_approval_policy: %w", err)
	}
	clean, err := model.NormalizeAndValidateBashApprovalPolicy(&parsed)
	if err != nil {
		return nil, false, fmt.Errorf("store: invalid pods.bash_approval_policy: %w", err)
	}
	return &clean, false, nil
}

func (s *SQLiteStore) encodeBashApprovalPolicyForCreate(podID string, encrypted bool, p *model.PodBashApprovalPolicy) (string, *model.PodBashApprovalPolicy, error) {
	raw, clean, err := marshalBashApprovalPolicy(p)
	if err != nil {
		return "", nil, fmt.Errorf("store: %w", err)
	}
	if !encrypted || raw == "" {
		return raw, clean, nil
	}
	_, dek, err := s.resolveDEK(podID, true)
	if err != nil {
		return "", nil, model.ErrPodLocked
	}
	defer vault.ZeroBytes(dek)
	sealed, err := vault.SealPodText(dek, podID, bashApprovalPolicyScope, raw)
	if err != nil {
		return "", nil, err
	}
	return sealed, clean, nil
}

func (s *SQLiteStore) encodeBashApprovalPolicyForUpdate(podID string, encrypted bool, p *model.PodBashApprovalPolicy, existingRaw string) (string, *model.PodBashApprovalPolicy, error) {
	raw, clean, err := marshalBashApprovalPolicy(p)
	if err != nil {
		return "", nil, fmt.Errorf("store: %w", err)
	}
	if !encrypted {
		return raw, clean, nil
	}
	_, dek, err := s.resolveDEK(podID, true)
	if err == nil {
		defer vault.ZeroBytes(dek)
		if raw == "" {
			return "", nil, nil
		}
		sealed, err := vault.SealPodText(dek, podID, bashApprovalPolicyScope, raw)
		if err != nil {
			return "", nil, err
		}
		return sealed, clean, nil
	}
	// Pod is locked: refuse to persist a new policy, preserve existing ciphertext when nil.
	if p != nil {
		return "", nil, model.ErrPodLocked
	}
	return existingRaw, nil, nil
}

// UpdatePodBashApprovalPolicy updates ONLY the bash_approval_policy column on
// an existing Pod without touching env_json or any other Pod column. On
// encrypted Pods it requires the Pod to be unlocked (failing with ErrPodLocked).
func (s *SQLiteStore) UpdatePodBashApprovalPolicy(ctx context.Context, podID string, policy *model.PodBashApprovalPolicy) (model.Pod, error) {
	if strings.TrimSpace(podID) == "" {
		return model.Pod{}, fmt.Errorf("store: pod id must not be empty")
	}
	raw, _, err := marshalBashApprovalPolicy(policy)
	if err != nil {
		return model.Pod{}, fmt.Errorf("store: %w", err)
	}
	encFlag, dek, err := s.podWriteDEK(ctx, podID)
	if err != nil {
		return model.Pod{}, err
	}
	defer vault.ZeroBytes(dek)

	stored := raw
	if encFlag && raw != "" {
		stored, err = vault.SealPodText(dek, podID, bashApprovalPolicyScope, raw)
		if err != nil {
			return model.Pod{}, err
		}
	}
	res, err := s.db.ExecContext(ctx,
		`UPDATE pods SET bash_approval_policy = ? WHERE id = ?`,
		stored, podID,
	)
	if err != nil {
		return model.Pod{}, err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return model.Pod{}, ErrNotFound
	}
	return s.GetPod(ctx, podID)
}

// maxPolicyEditAttempts bounds the retries of EditPodBashApprovalPolicy.
const maxPolicyEditAttempts = 8

// EditPodBashApprovalPolicy implements model.BashApprovalStore. The write only
// succeeds on the exact policy that edit was given.
func (s *SQLiteStore) EditPodBashApprovalPolicy(ctx context.Context, podID string, edit func(current *model.PodBashApprovalPolicy) (model.PodBashApprovalPolicy, error)) (model.Pod, error) {
	for i := 0; i < maxPolicyEditAttempts; i++ {
		done, err := s.tryEditPodBashApprovalPolicy(ctx, podID, edit)
		if err != nil {
			return model.Pod{}, err
		}
		if done {
			return s.GetPod(ctx, podID)
		}
	}
	return model.Pod{}, fmt.Errorf("store: the approval policy of pod %s keeps changing", podID)
}

func (s *SQLiteStore) tryEditPodBashApprovalPolicy(ctx context.Context, podID string, edit func(current *model.PodBashApprovalPolicy) (model.PodBashApprovalPolicy, error)) (bool, error) {
	encrypted, dek, err := s.podWriteDEK(ctx, podID)
	if err != nil {
		return false, err
	}
	defer vault.ZeroBytes(dek)
	var before sql.NullString
	if err := s.db.QueryRowContext(ctx, `SELECT bash_approval_policy FROM pods WHERE id = ?`, podID).Scan(&before); err != nil {
		if err == sql.ErrNoRows {
			return false, ErrNotFound
		}
		return false, err
	}
	current, hidden, err := s.decodeBashApprovalPolicyColumn(podID, encrypted, before)
	if err != nil {
		return false, err
	}
	if hidden {
		return false, model.ErrPodLocked
	}
	next, err := edit(current)
	if err != nil {
		return false, err
	}
	stored, _, err := marshalBashApprovalPolicy(&next)
	if err != nil {
		return false, fmt.Errorf("store: %w", err)
	}
	if encrypted {
		if stored, err = vault.SealPodText(dek, podID, bashApprovalPolicyScope, stored); err != nil {
			return false, err
		}
	}
	res, err := s.db.ExecContext(ctx, `UPDATE pods SET bash_approval_policy = ? WHERE id = ? AND bash_approval_policy IS ?`, stored, podID, before)
	if err != nil {
		return false, err
	}
	n, err := res.RowsAffected()
	return n == 1, err
}

func (s *SQLiteStore) migrateBashApprovalPolicy(ctx context.Context, podID string, dek []byte) error {
	var raw string
	if err := s.db.QueryRowContext(ctx, `SELECT bash_approval_policy FROM pods WHERE id = ?`, podID).Scan(&raw); err != nil {
		return err
	}
	if raw == "" || vault.IsEncryptedPodText(raw) {
		return nil
	}
	sealed, err := vault.SealPodText(dek, podID, bashApprovalPolicyScope, raw)
	if err != nil {
		return err
	}
	return s.replacePodColumn(ctx, podID, "bash_approval_policy", raw, sealed)
}

func (s *SQLiteStore) migrateBashApprovals(ctx context.Context, podID string, dek []byte) error {
	type row struct {
		id, payload string
	}
	rows, err := s.db.QueryContext(ctx,
		`SELECT id, payload_json FROM bash_approvals WHERE pod_id = ? AND payload_json NOT LIKE ?`,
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
			if payload, err = vault.SealPodText(dek, podID, bashApprovalPayloadScope, payload); err != nil {
				return err
			}
		}
		if _, err := tx.ExecContext(ctx, `UPDATE bash_approvals SET payload_json = ? WHERE id = ?`, payload, r.id); err != nil {
			return err
		}
	}
	return tx.Commit()
}

func sealApprovalPayload(encFlag bool, dek []byte, podID string, p model.BashApprovalPayload) (string, error) {
	b, err := json.Marshal(p)
	if err != nil {
		return "", err
	}
	if !encFlag {
		return string(b), nil
	}
	return vault.SealPodText(dek, podID, bashApprovalPayloadScope, string(b))
}

func openApprovalPayload(encFlag bool, dek []byte, podID, raw string) (model.BashApprovalPayload, error) {
	plain := raw
	if encFlag {
		var err error
		plain, err = vault.OpenPodText(dek, podID, bashApprovalPayloadScope, raw)
		if err != nil {
			return model.BashApprovalPayload{}, err
		}
	}
	var p model.BashApprovalPayload
	if err := json.Unmarshal([]byte(plain), &p); err != nil {
		return model.BashApprovalPayload{}, fmt.Errorf("store: decode bash_approvals.payload_json: %w", err)
	}
	return p, nil
}

const bashApprovalColumns = `id, pod_id, bot_id, tool_call_id, status, command_sha256, payload_json, decided_by, decided_at, expires_at, created_at`

type rawBashApprovalRow struct {
	id            string
	podID         string
	botID         string
	toolCallID    string
	status        string
	commandSHA256 string
	payloadRaw    string
	decidedBy     string
	decidedAt     int64
	expiresAt     int64
	createdAt     int64
}

func scanRawBashApproval(sc rowScanner) (rawBashApprovalRow, error) {
	var r rawBashApprovalRow
	err := sc.Scan(
		&r.id, &r.podID, &r.botID, &r.toolCallID, &r.status,
		&r.commandSHA256, &r.payloadRaw, &r.decidedBy,
		&r.decidedAt, &r.expiresAt, &r.createdAt,
	)
	return r, err
}

func (r rawBashApprovalRow) toModel(payload model.BashApprovalPayload) model.BashApproval {
	out := model.BashApproval{
		ID:            r.id,
		PodID:         r.podID,
		BotID:         r.botID,
		ToolCallID:    r.toolCallID,
		Status:        r.status,
		CommandSHA256: r.commandSHA256,
		Payload:       payload,
		DecidedBy:     r.decidedBy,
		CreatedAt:     fromNanos(r.createdAt),
	}
	if r.decidedAt > 0 {
		t := fromNanos(r.decidedAt)
		out.DecidedAt = &t
	}
	if r.expiresAt > 0 {
		t := fromNanos(r.expiresAt)
		out.ExpiresAt = &t
	}
	return out
}

// CreateBashApproval persists a new pending bash approval row, sealing its
// payload on encrypted Pods. At most one pending row per bot is enforced.
func (s *SQLiteStore) CreateBashApproval(ctx context.Context, apr model.BashApproval) (model.BashApproval, error) {
	if strings.TrimSpace(apr.PodID) == "" || strings.TrimSpace(apr.BotID) == "" {
		return model.BashApproval{}, fmt.Errorf("store: bash approval requires pod_id and bot_id")
	}
	if apr.ID == "" {
		apr.ID = "apr-" + newUUID()
	}
	if apr.Status == "" {
		apr.Status = model.BashApprovalStatusPending
	}
	if apr.CreatedAt.IsZero() {
		apr.CreatedAt = nowUTC()
	}
	if apr.Payload.Tool == "" {
		apr.Payload.Tool = model.BashApprovalToolBash
	}
	if apr.CommandSHA256 == "" {
		apr.CommandSHA256 = model.ComputeBashApprovalHash(apr.PodID, apr.BotID, apr.Payload)
	}

	encFlag, dek, err := s.podWriteDEK(ctx, apr.PodID)
	if err != nil {
		return model.BashApproval{}, err
	}
	defer vault.ZeroBytes(dek)

	payloadRaw, err := sealApprovalPayload(encFlag, dek, apr.PodID, apr.Payload)
	if err != nil {
		return model.BashApproval{}, err
	}

	var decidedAtNanos, expiresAtNanos int64
	if apr.DecidedAt != nil && !apr.DecidedAt.IsZero() {
		decidedAtNanos = toNanos(*apr.DecidedAt)
	}
	if apr.ExpiresAt != nil && !apr.ExpiresAt.IsZero() {
		expiresAtNanos = toNanos(*apr.ExpiresAt)
	}

	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return model.BashApproval{}, err
	}
	defer tx.Rollback()

	// Expire any overdue pending row for this bot inside the same transaction
	// so an expired row awaiting the background sweeper can never block a new
	// approval with ErrBashApprovalAlreadyOpen.
	nowNanos := toNanos(apr.CreatedAt)
	if _, err := tx.ExecContext(ctx,
		`UPDATE bash_approvals
		 SET status = ?, decided_by = 'system:timeout', decided_at = ?
		 WHERE bot_id = ? AND status = ? AND expires_at > 0 AND expires_at <= ?`,
		model.BashApprovalStatusExpired, nowNanos,
		apr.BotID, model.BashApprovalStatusPending, nowNanos,
	); err != nil {
		return model.BashApproval{}, err
	}

	_, err = tx.ExecContext(ctx,
		`INSERT INTO bash_approvals (`+bashApprovalColumns+`) VALUES (?,?,?,?,?,?,?,?,?,?,?)`,
		apr.ID, apr.PodID, apr.BotID, apr.ToolCallID, apr.Status,
		apr.CommandSHA256, payloadRaw, apr.DecidedBy,
		decidedAtNanos, expiresAtNanos, nowNanos,
	)
	if err != nil {
		if isUniqueViolation(err) {
			return model.BashApproval{}, model.ErrBashApprovalAlreadyOpen
		}
		return model.BashApproval{}, err
	}
	if err := tx.Commit(); err != nil {
		return model.BashApproval{}, err
	}
	return apr, nil
}

// GetBashApproval loads one approval row by ID and unseals its payload
// (returning model.ErrPodLocked on a locked encrypted Pod).
func (s *SQLiteStore) GetBashApproval(ctx context.Context, id string) (model.BashApproval, error) {
	row := s.db.QueryRowContext(ctx, `SELECT `+bashApprovalColumns+` FROM bash_approvals WHERE id = ?`, id)
	raw, err := scanRawBashApproval(row)
	if err != nil {
		if err == sql.ErrNoRows {
			return model.BashApproval{}, ErrNotFound
		}
		return model.BashApproval{}, err
	}
	encFlag, dek, err := s.podReadDEK(ctx, raw.podID)
	if err != nil {
		return model.BashApproval{}, err
	}
	defer vault.ZeroBytes(dek)

	payload, err := openApprovalPayload(encFlag, dek, raw.podID, raw.payloadRaw)
	if err != nil {
		return model.BashApproval{}, err
	}
	return raw.toModel(payload), nil
}

// ListPendingBashApprovalsByBot returns all pending approval rows for botID.
// Fails closed with model.ErrPodLocked when the bot's encrypted Pod is locked.
func (s *SQLiteStore) ListPendingBashApprovalsByBot(ctx context.Context, botID string) ([]model.BashApproval, error) {
	podID, encrypted, err := s.botPodEncryption(ctx, botID)
	if err != nil {
		return nil, err
	}
	encFlag, dek, err := s.resolveDEK(podID, encrypted)
	if err != nil {
		return nil, err
	}
	defer vault.ZeroBytes(dek)

	rows, err := s.db.QueryContext(ctx,
		`SELECT `+bashApprovalColumns+` FROM bash_approvals WHERE bot_id = ? AND status = ? ORDER BY created_at ASC`,
		botID, model.BashApprovalStatusPending,
	)
	if err != nil {
		return nil, err
	}
	var rawRows []rawBashApprovalRow
	for rows.Next() {
		r, err := scanRawBashApproval(rows)
		if err != nil {
			rows.Close()
			return nil, err
		}
		rawRows = append(rawRows, r)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, err
	}

	out := make([]model.BashApproval, 0, len(rawRows))
	for _, r := range rawRows {
		payload, err := openApprovalPayload(encFlag, dek, r.podID, r.payloadRaw)
		if err != nil {
			return nil, err
		}
		out = append(out, r.toModel(payload))
	}
	return out, nil
}

// ListApprovedBashApprovalsByPod returns all approved-not-yet-run approval rows
// for podID. Fails closed with model.ErrPodLocked when the Pod is locked.
func (s *SQLiteStore) ListApprovedBashApprovalsByPod(ctx context.Context, podID string) ([]model.BashApproval, error) {
	encFlag, dek, err := s.podReadDEK(ctx, podID)
	if err != nil {
		return nil, err
	}
	defer vault.ZeroBytes(dek)

	rows, err := s.db.QueryContext(ctx,
		`SELECT `+bashApprovalColumns+` FROM bash_approvals WHERE pod_id = ? AND status = ? ORDER BY created_at ASC`,
		podID, model.BashApprovalStatusApproved,
	)
	if err != nil {
		return nil, err
	}
	var rawRows []rawBashApprovalRow
	for rows.Next() {
		r, err := scanRawBashApproval(rows)
		if err != nil {
			rows.Close()
			return nil, err
		}
		rawRows = append(rawRows, r)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, err
	}

	out := make([]model.BashApproval, 0, len(rawRows))
	for _, r := range rawRows {
		payload, err := openApprovalPayload(encFlag, dek, r.podID, r.payloadRaw)
		if err != nil {
			return nil, err
		}
		out = append(out, r.toModel(payload))
	}
	return out, nil
}

// HasPendingBashApproval reports whether botID currently has a non-expired
// pending approval. Works without unlocking an encrypted Pod.
func (s *SQLiteStore) HasPendingBashApproval(ctx context.Context, botID string, now time.Time) (bool, error) {
	var count int
	err := s.db.QueryRowContext(ctx,
		`SELECT COUNT(1) FROM bash_approvals WHERE bot_id = ? AND status = ? AND (expires_at = 0 OR expires_at > ?)`,
		botID, model.BashApprovalStatusPending, toNanos(now),
	).Scan(&count)
	if err != nil {
		return false, err
	}
	return count > 0, nil
}

// CountPendingBashApprovalsByPod returns the lock-safe count of non-expired
// pending approvals in podID.
func (s *SQLiteStore) CountPendingBashApprovalsByPod(ctx context.Context, podID string, now time.Time) (int, error) {
	var count int
	err := s.db.QueryRowContext(ctx,
		`SELECT COUNT(1) FROM bash_approvals WHERE pod_id = ? AND status = ? AND (expires_at = 0 OR expires_at > ?)`,
		podID, model.BashApprovalStatusPending, toNanos(now),
	).Scan(&count)
	return count, err
}

// CountPendingBashApprovalsByPodMap returns lock-safe pending approval counts
// grouped by pod_id in a single query.
func (s *SQLiteStore) CountPendingBashApprovalsByPodMap(ctx context.Context, now time.Time) (map[string]int, error) {
	rows, err := s.db.QueryContext(ctx,
		`SELECT pod_id, COUNT(1) FROM bash_approvals WHERE status = ? AND (expires_at = 0 OR expires_at > ?) GROUP BY pod_id`,
		model.BashApprovalStatusPending, toNanos(now),
	)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[string]int{}
	for rows.Next() {
		var podID string
		var cnt int
		if err := rows.Scan(&podID, &cnt); err != nil {
			return nil, err
		}
		out[podID] = cnt
	}
	return out, rows.Err()
}

// ApproveBashApproval atomically transitions a pending, non-expired approval
// belonging to botID to "approved", checking optional expectedHash and
// verifying the unsealed payload's canonical command hash.
func (s *SQLiteStore) ApproveBashApproval(ctx context.Context, id, botID, decidedBy, expectedHash, alwaysAllowPattern string, now time.Time, record model.BashApprovalRecorder) (model.BashApproval, error) {
	return s.decideBashApproval(ctx, id, botID, model.BashApprovalStatusApproved, decidedBy, expectedHash, "", alwaysAllowPattern, now, record)
}

// DenyBashApproval atomically transitions a pending, non-expired approval
// belonging to botID to "denied" and records the optional reason inside the
// (sealed on encrypted Pods) payload.
func (s *SQLiteStore) DenyBashApproval(ctx context.Context, id, botID, decidedBy, reason string, now time.Time, record model.BashApprovalRecorder) (model.BashApproval, error) {
	return s.decideBashApproval(ctx, id, botID, model.BashApprovalStatusDenied, decidedBy, "", reason, "", now, record)
}

func (s *SQLiteStore) decideBashApproval(ctx context.Context, id, botID, targetStatus, decidedBy, expectedHash, denyReason, alwaysAllowPattern string, now time.Time, record model.BashApprovalRecorder) (model.BashApproval, error) {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return model.BashApproval{}, err
	}
	defer tx.Rollback()

	row := tx.QueryRowContext(ctx, `SELECT `+bashApprovalColumns+` FROM bash_approvals WHERE id = ? AND bot_id = ?`, id, botID)
	raw, err := scanRawBashApproval(row)
	if err != nil {
		if err == sql.ErrNoRows {
			return model.BashApproval{}, ErrNotFound
		}
		return model.BashApproval{}, err
	}

	if raw.status != model.BashApprovalStatusPending {
		if raw.status == model.BashApprovalStatusExpired {
			return model.BashApproval{}, model.ErrBashApprovalExpired
		}
		return model.BashApproval{}, model.ErrBashApprovalNotPending
	}
	nowNanos := toNanos(now)
	if raw.expiresAt > 0 && raw.expiresAt <= nowNanos {
		return model.BashApproval{}, model.ErrBashApprovalExpired
	}
	if expectedHash != "" && raw.commandSHA256 != expectedHash {
		return model.BashApproval{}, model.ErrBashApprovalHashMismatch
	}

	var encInt int
	if err := tx.QueryRowContext(ctx, `SELECT encrypted FROM pods WHERE id = ?`, raw.podID).Scan(&encInt); err != nil {
		return model.BashApproval{}, err
	}
	encFlag, dek, err := s.resolveDEK(raw.podID, encInt != 0)
	if err != nil {
		return model.BashApproval{}, err
	}
	defer vault.ZeroBytes(dek)

	payload, err := openApprovalPayload(encFlag, dek, raw.podID, raw.payloadRaw)
	if err != nil {
		return model.BashApproval{}, err
	}
	if model.ComputeBashApprovalHash(raw.podID, raw.botID, payload) != raw.commandSHA256 {
		return model.BashApproval{}, model.ErrBashApprovalHashMismatch
	}

	if targetStatus == model.BashApprovalStatusDenied {
		payload.DecisionReason = denyReason
	} else if targetStatus == model.BashApprovalStatusApproved && alwaysAllowPattern != "" {
		payload.AlwaysAllowPattern = alwaysAllowPattern
	}
	sealedPayload, err := sealApprovalPayload(encFlag, dek, raw.podID, payload)
	if err != nil {
		return model.BashApproval{}, err
	}

	res, err := tx.ExecContext(ctx,
		`UPDATE bash_approvals
		 SET status = ?, decided_by = ?, decided_at = ?, payload_json = ?
		 WHERE id = ? AND bot_id = ? AND status = ? AND (expires_at = 0 OR expires_at > ?)`,
		targetStatus, decidedBy, nowNanos, sealedPayload,
		id, botID, model.BashApprovalStatusPending, nowNanos,
	)
	if err != nil {
		return model.BashApproval{}, err
	}
	if n, _ := res.RowsAffected(); n != 1 {
		return model.BashApproval{}, model.ErrBashApprovalNotPending
	}
	raw.status = targetStatus
	raw.decidedBy = decidedBy
	raw.decidedAt = nowNanos
	apr := raw.toModel(payload)
	if err := writeApprovalRecord(ctx, tx, apr, record, insertEvent, encFlag, dek); err != nil {
		return model.BashApproval{}, err
	}
	if err := tx.Commit(); err != nil {
		return model.BashApproval{}, err
	}
	return apr, nil
}

// writeApprovalRecord writes what record makes of apr, sealed with dek if encFlag is set.
// putEvent stores the event: insertEvent, or updateEventPayload.
func writeApprovalRecord(ctx context.Context, tx *sql.Tx, apr model.BashApproval, record model.BashApprovalRecorder, putEvent func(context.Context, dbExecer, model.MailboxEvent, string) error, encFlag bool, dek []byte) error {
	if record == nil {
		return nil
	}
	rec := record(apr)
	if rec == nil {
		return nil
	}
	if rec.Event != nil {
		payload, err := string(rec.Event.Payload), error(nil)
		if encFlag {
			if payload, err = vault.SealPodText(dek, apr.PodID, "mailbox.payload", payload); err != nil {
				return err
			}
		}
		if err := putEvent(ctx, tx, *rec.Event, payload); err != nil {
			return err
		}
	}
	for i, msg := range rec.Messages {
		saved, err := storeWithEvents(ctx, tx, msg, encFlag, dek)
		if err != nil {
			return err
		}
		rec.Messages[i] = saved
	}
	return nil
}

// ClaimApprovedBashApprovalForRun atomically transitions an "approved" row to
// "running", unseals its payload, and verifies its canonical command hash.
// Guarantees single-use execution even across retries or duplicate wakes.
func (s *SQLiteStore) ClaimApprovedBashApprovalForRun(ctx context.Context, id, botID string) (model.BashApproval, error) {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return model.BashApproval{}, err
	}
	defer tx.Rollback()

	row := tx.QueryRowContext(ctx, `SELECT `+bashApprovalColumns+` FROM bash_approvals WHERE id = ? AND bot_id = ?`, id, botID)
	raw, err := scanRawBashApproval(row)
	if err != nil {
		if err == sql.ErrNoRows {
			return model.BashApproval{}, ErrNotFound
		}
		return model.BashApproval{}, err
	}
	if raw.status != model.BashApprovalStatusApproved {
		return model.BashApproval{}, model.ErrBashApprovalNotApproved
	}

	var encInt int
	if err := tx.QueryRowContext(ctx, `SELECT encrypted FROM pods WHERE id = ?`, raw.podID).Scan(&encInt); err != nil {
		return model.BashApproval{}, err
	}
	encFlag, dek, err := s.resolveDEK(raw.podID, encInt != 0)
	if err != nil {
		return model.BashApproval{}, err
	}
	defer vault.ZeroBytes(dek)

	payload, err := openApprovalPayload(encFlag, dek, raw.podID, raw.payloadRaw)
	if err != nil {
		return model.BashApproval{}, err
	}
	if model.ComputeBashApprovalHash(raw.podID, raw.botID, payload) != raw.commandSHA256 {
		return model.BashApproval{}, model.ErrBashApprovalHashMismatch
	}

	res, err := tx.ExecContext(ctx,
		`UPDATE bash_approvals SET status = ? WHERE id = ? AND bot_id = ? AND status = ?`,
		model.BashApprovalStatusRunning, id, botID, model.BashApprovalStatusApproved,
	)
	if err != nil {
		return model.BashApproval{}, err
	}
	if n, _ := res.RowsAffected(); n != 1 {
		return model.BashApproval{}, model.ErrBashApprovalNotApproved
	}
	if err := tx.Commit(); err != nil {
		return model.BashApproval{}, err
	}

	raw.status = model.BashApprovalStatusRunning
	return raw.toModel(payload), nil
}

// MarkBashApprovalExecuted transitions a running approval to executed.
func (s *SQLiteStore) MarkBashApprovalExecuted(ctx context.Context, id string) error {
	_, err := s.db.ExecContext(ctx,
		`UPDATE bash_approvals SET status = ? WHERE id = ? AND status = ?`,
		model.BashApprovalStatusExecuted, id, model.BashApprovalStatusRunning,
	)
	return err
}

// MarkBashApprovalInterrupted transitions a running approval to interrupted
// during crash recovery (never re-executes). On a locked encrypted Pod it returns
// model.ErrPodLocked and leaves the row, so that this is done at unlock.
func (s *SQLiteStore) MarkBashApprovalInterrupted(ctx context.Context, id string, record model.BashApprovalRecorder) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	raw, err := scanRawBashApproval(tx.QueryRowContext(ctx, `SELECT `+bashApprovalColumns+` FROM bash_approvals WHERE id = ?`, id))
	if err == sql.ErrNoRows {
		return ErrNotFound
	} else if err != nil {
		return err
	}
	if raw.status != model.BashApprovalStatusRunning {
		return model.ErrBashApprovalNotApproved
	}
	var encInt int
	if err := tx.QueryRowContext(ctx, `SELECT encrypted FROM pods WHERE id = ?`, raw.podID).Scan(&encInt); err != nil {
		return err
	}
	encFlag, dek, err := s.resolveDEK(raw.podID, encInt != 0)
	if err != nil {
		return err
	}
	defer vault.ZeroBytes(dek)
	payload, err := openApprovalPayload(encFlag, dek, raw.podID, raw.payloadRaw)
	if err != nil {
		return err
	}
	raw.status = model.BashApprovalStatusInterrupted
	if _, err := tx.ExecContext(ctx, `UPDATE bash_approvals SET status = ? WHERE id = ?`, raw.status, id); err != nil {
		return err
	}
	if err := writeApprovalRecord(ctx, tx, raw.toModel(payload), record, insertEvent, encFlag, dek); err != nil {
		return err
	}
	return tx.Commit()
}

// CancelUnstartedBashApproval cancels an approved command that will not run, together with
// the notice of it: ev, the event that was to run it, becomes the event of that notice. One
// that is cancelled already keeps its DecidedBy. On a locked encrypted Pod it returns
// model.ErrPodLocked.
func (s *SQLiteStore) CancelUnstartedBashApproval(ctx context.Context, id string, ev model.MailboxEvent, cancelledBy string, now time.Time, record model.BashApprovalRecorder) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	var encInt int
	if err := tx.QueryRowContext(ctx, `SELECT encrypted FROM pods WHERE id = ?`, ev.PodID).Scan(&encInt); err != nil {
		return err
	}
	encFlag, dek, err := s.resolveDEK(ev.PodID, encInt != 0)
	if err != nil {
		return err
	}
	defer vault.ZeroBytes(dek)
	apr := model.BashApproval{ID: id}
	raw, err := scanRawBashApproval(tx.QueryRowContext(ctx, `SELECT `+bashApprovalColumns+` FROM bash_approvals WHERE id = ?`, id))
	if err != nil && err != sql.ErrNoRows {
		return err
	} else if err == nil {
		switch raw.status {
		case model.BashApprovalStatusApproved:
			raw.status, raw.decidedBy, raw.decidedAt = model.BashApprovalStatusCancelled, cancelledBy, toNanos(now)
			if _, err := tx.ExecContext(ctx, `UPDATE bash_approvals SET status = ?, decided_by = ?, decided_at = ? WHERE id = ?`,
				raw.status, raw.decidedBy, raw.decidedAt, id); err != nil {
				return err
			}
		case model.BashApprovalStatusCancelled:
		default:
			return model.ErrBashApprovalNotApproved
		}
		if payload, err := openApprovalPayload(encFlag, dek, raw.podID, raw.payloadRaw); err == nil {
			apr = raw.toModel(payload)
		}
	}
	if err := writeApprovalRecord(ctx, tx, apr, record, updateEventPayload, encFlag, dek); err != nil {
		return err
	}
	return tx.Commit()
}

// ExpireBashApproval atomically transitions a pending approval whose
// expires_at <= now to "expired" (decided_by = "system:timeout") and returns
// the unsealed approval. On a locked encrypted Pod it returns model.ErrPodLocked
// without mutating the row so expiry completes on unlock.
func (s *SQLiteStore) ExpireBashApproval(ctx context.Context, id string, now time.Time, record model.BashApprovalRecorder) (model.BashApproval, bool, error) {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return model.BashApproval{}, false, err
	}
	defer tx.Rollback()

	row := tx.QueryRowContext(ctx, `SELECT `+bashApprovalColumns+` FROM bash_approvals WHERE id = ?`, id)
	raw, err := scanRawBashApproval(row)
	if err != nil {
		if err == sql.ErrNoRows {
			return model.BashApproval{}, false, nil
		}
		return model.BashApproval{}, false, err
	}
	nowNanos := toNanos(now)
	if raw.status != model.BashApprovalStatusPending || raw.expiresAt == 0 || raw.expiresAt > nowNanos {
		return model.BashApproval{}, false, nil
	}

	var encInt int
	if err := tx.QueryRowContext(ctx, `SELECT encrypted FROM pods WHERE id = ?`, raw.podID).Scan(&encInt); err != nil {
		return model.BashApproval{}, false, err
	}
	encFlag, dek, err := s.resolveDEK(raw.podID, encInt != 0)
	if err != nil {
		return model.BashApproval{}, false, err
	}
	defer vault.ZeroBytes(dek)

	payload, err := openApprovalPayload(encFlag, dek, raw.podID, raw.payloadRaw)
	if err != nil {
		return model.BashApproval{}, false, err
	}

	res, err := tx.ExecContext(ctx,
		`UPDATE bash_approvals
		 SET status = ?, decided_by = 'system:timeout', decided_at = ?
		 WHERE id = ? AND status = ? AND expires_at > 0 AND expires_at <= ?`,
		model.BashApprovalStatusExpired, nowNanos, id, model.BashApprovalStatusPending, nowNanos,
	)
	if err != nil {
		return model.BashApproval{}, false, err
	}
	if n, _ := res.RowsAffected(); n != 1 {
		return model.BashApproval{}, false, nil
	}
	raw.status = model.BashApprovalStatusExpired
	raw.decidedBy = "system:timeout"
	raw.decidedAt = nowNanos
	apr := raw.toModel(payload)
	if err := writeApprovalRecord(ctx, tx, apr, record, insertEvent, encFlag, dek); err != nil {
		return model.BashApproval{}, false, err
	}
	if err := tx.Commit(); err != nil {
		return model.BashApproval{}, false, err
	}
	return apr, true, nil
}

// ListExpiredPendingBashApprovalRefs returns lock-safe references to pending
// approvals whose expires_at <= now. If podID is non-empty, only that Pod's
// approvals are returned.
func (s *SQLiteStore) ListExpiredPendingBashApprovalRefs(ctx context.Context, podID string, now time.Time) ([]model.BashApprovalRef, error) {
	nowNanos := toNanos(now)
	var (
		rows *sql.Rows
		err  error
	)
	if strings.TrimSpace(podID) != "" {
		rows, err = s.db.QueryContext(ctx,
			`SELECT id, pod_id, bot_id, status, expires_at, created_at
			 FROM bash_approvals
			 WHERE pod_id = ? AND status = ? AND expires_at > 0 AND expires_at <= ?
			 ORDER BY expires_at ASC`,
			podID, model.BashApprovalStatusPending, nowNanos,
		)
	} else {
		rows, err = s.db.QueryContext(ctx,
			`SELECT id, pod_id, bot_id, status, expires_at, created_at
			 FROM bash_approvals
			 WHERE status = ? AND expires_at > 0 AND expires_at <= ?
			 ORDER BY expires_at ASC`,
			model.BashApprovalStatusPending, nowNanos,
		)
	}
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	return scanBashApprovalRefs(rows)
}

// ListRunningBashApprovalRefs returns lock-safe references to approvals stuck
// in "running" (used by crash recovery on startup / unlock).
func (s *SQLiteStore) ListRunningBashApprovalRefs(ctx context.Context, podID string) ([]model.BashApprovalRef, error) {
	var (
		rows *sql.Rows
		err  error
	)
	if strings.TrimSpace(podID) != "" {
		rows, err = s.db.QueryContext(ctx,
			`SELECT id, pod_id, bot_id, status, expires_at, created_at
			 FROM bash_approvals
			 WHERE pod_id = ? AND status = ?
			 ORDER BY created_at ASC`,
			podID, model.BashApprovalStatusRunning,
		)
	} else {
		rows, err = s.db.QueryContext(ctx,
			`SELECT id, pod_id, bot_id, status, expires_at, created_at
			 FROM bash_approvals
			 WHERE status = ?
			 ORDER BY created_at ASC`,
			model.BashApprovalStatusRunning,
		)
	}
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	return scanBashApprovalRefs(rows)
}

func scanBashApprovalRefs(rows *sql.Rows) ([]model.BashApprovalRef, error) {
	out := []model.BashApprovalRef{}
	for rows.Next() {
		var r model.BashApprovalRef
		var expNanos, createdNanos int64
		if err := rows.Scan(&r.ID, &r.PodID, &r.BotID, &r.Status, &expNanos, &createdNanos); err != nil {
			return nil, err
		}
		if expNanos > 0 {
			t := fromNanos(expNanos)
			r.ExpiresAt = &t
		}
		r.CreatedAt = fromNanos(createdNanos)
		out = append(out, r)
	}
	return out, rows.Err()
}

// CancelPendingBashApprovalsByBot cancels all pending or not-yet-started
// approved commands for botID AND its child tasks (used when archiving a bot).
// Lock-safe: does not decrypt payload_json.
func (s *SQLiteStore) CancelPendingBashApprovalsByBot(ctx context.Context, botID, cancelledBy string, now time.Time) (int, error) {
	res, err := s.db.ExecContext(ctx,
		`UPDATE bash_approvals
		 SET status = ?, decided_by = ?, decided_at = ?
		 WHERE (bot_id = ? OR bot_id IN (SELECT id FROM bots WHERE parent_bot_id = ?))
		   AND status IN (?, ?)`,
		model.BashApprovalStatusCancelled, cancelledBy, toNanos(now),
		botID, botID,
		model.BashApprovalStatusPending, model.BashApprovalStatusApproved,
	)
	if err != nil {
		return 0, err
	}
	n, _ := res.RowsAffected()
	return int(n), nil
}

// CancelPendingBashApprovalsForExactBot cancels pending/approved commands for a
// single bot or task ID (used when closing a task). Lock-safe.
func (s *SQLiteStore) CancelPendingBashApprovalsForExactBot(ctx context.Context, botID, cancelledBy string, now time.Time) (int, error) {
	res, err := s.db.ExecContext(ctx,
		`UPDATE bash_approvals
		 SET status = ?, decided_by = ?, decided_at = ?
		 WHERE bot_id = ? AND status IN (?, ?)`,
		model.BashApprovalStatusCancelled, cancelledBy, toNanos(now),
		botID,
		model.BashApprovalStatusPending, model.BashApprovalStatusApproved,
	)
	if err != nil {
		return 0, err
	}
	n, _ := res.RowsAffected()
	return int(n), nil
}

// CancelApprovedBashApprovalsByPod cancels approvals in status='approved'
// (approved-not-yet-run) for podID when an encrypted Pod is locked or
// auto-locked so stale approvals never execute automatically on a future
// unlock. Pending rows remain intact (sealed) across lock/unlock. Lock-safe.
func (s *SQLiteStore) CancelApprovedBashApprovalsByPod(ctx context.Context, podID, cancelledBy string, now time.Time) (int, error) {
	res, err := s.db.ExecContext(ctx,
		`UPDATE bash_approvals
		 SET status = ?, decided_by = ?, decided_at = ?
		 WHERE pod_id = ? AND status = ?`,
		model.BashApprovalStatusCancelled, cancelledBy, toNanos(now),
		podID, model.BashApprovalStatusApproved,
	)
	if err != nil {
		return 0, err
	}
	n, _ := res.RowsAffected()
	return int(n), nil
}
