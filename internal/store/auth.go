package store

import (
	"context"
	"database/sql"
	"fmt"
	"strings"
	"time"

	"github.com/EnigmaCurry/ratchet/internal/model"
)

const authSessionColumns = `id, token_hash, user, credential_id, user_agent, ip, created_at, expires_at, last_seen_at`

func scanAuthSession(sc rowScanner, s *model.AuthSession) error {
	var createdAt, expiresAt, lastSeenAt int64
	if err := sc.Scan(
		&s.ID, &s.TokenHash, &s.User, &s.CredentialID, &s.UserAgent, &s.IP,
		&createdAt, &expiresAt, &lastSeenAt,
	); err != nil {
		return err
	}
	s.CreatedAt = fromNanos(createdAt)
	s.ExpiresAt = fromNanos(expiresAt)
	s.LastSeenAt = fromNanos(lastSeenAt)
	return nil
}

// CreateAuthSession inserts a new login session.
func (s *SQLiteStore) CreateAuthSession(ctx context.Context, sess model.AuthSession) (model.AuthSession, error) {
	sess.User = strings.TrimSpace(sess.User)
	if sess.User == "" {
		return model.AuthSession{}, fmt.Errorf("store: auth session user must not be empty")
	}
	if strings.TrimSpace(sess.TokenHash) == "" {
		return model.AuthSession{}, fmt.Errorf("store: auth session token_hash must not be empty")
	}
	if sess.ID == "" {
		sess.ID = newUUID()
	}
	if sess.CreatedAt.IsZero() {
		sess.CreatedAt = nowUTC()
	}
	if sess.ExpiresAt.IsZero() {
		sess.ExpiresAt = sess.CreatedAt.Add(7 * 24 * time.Hour)
	}
	if sess.LastSeenAt.IsZero() {
		sess.LastSeenAt = sess.CreatedAt
	}
	_, err := s.db.ExecContext(ctx,
		`INSERT INTO auth_sessions (`+authSessionColumns+`) VALUES (?,?,?,?,?,?,?,?,?)`,
		sess.ID, sess.TokenHash, sess.User, sess.CredentialID, sess.UserAgent, sess.IP,
		toNanos(sess.CreatedAt), toNanos(sess.ExpiresAt), toNanos(sess.LastSeenAt),
	)
	if err != nil {
		return model.AuthSession{}, err
	}
	return sess, nil
}

// GetAuthSessionByTokenHash looks up an unexpired session by token hash.
func (s *SQLiteStore) GetAuthSessionByTokenHash(ctx context.Context, tokenHash string) (model.AuthSession, error) {
	row := s.reader(ctx).QueryRowContext(ctx,
		`SELECT `+authSessionColumns+` FROM auth_sessions WHERE token_hash = ?`,
		strings.TrimSpace(tokenHash),
	)
	var sess model.AuthSession
	if err := scanAuthSession(row, &sess); err != nil {
		if err == sql.ErrNoRows {
			return model.AuthSession{}, ErrNotFound
		}
		return model.AuthSession{}, err
	}
	return sess, nil
}

// TouchAuthSession updates a session's last-seen timestamp. Not for Stop, which would have
// to wait like any write: the next request does it.
func (s *SQLiteStore) TouchAuthSession(ctx context.Context, id string, at time.Time) error {
	if forStop(ctx) {
		return nil
	}
	if at.IsZero() {
		at = nowUTC()
	}
	res, err := s.db.ExecContext(ctx,
		`UPDATE auth_sessions SET last_seen_at = ? WHERE id = ?`,
		toNanos(at), id,
	)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return ErrNotFound
	}
	return nil
}

// ListAuthSessions returns a user's sessions ordered by last-seen descending.
func (s *SQLiteStore) ListAuthSessions(ctx context.Context, user string) ([]model.AuthSession, error) {
	rows, err := s.db.QueryContext(ctx,
		`SELECT `+authSessionColumns+` FROM auth_sessions WHERE user = ? ORDER BY last_seen_at DESC`,
		strings.TrimSpace(user),
	)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []model.AuthSession{}
	for rows.Next() {
		var sess model.AuthSession
		if err := scanAuthSession(rows, &sess); err != nil {
			return nil, err
		}
		out = append(out, sess)
	}
	return out, rows.Err()
}

// ListAllAuthSessions returns every active session across all users (CLI only).
func (s *SQLiteStore) ListAllAuthSessions(ctx context.Context) ([]model.AuthSession, error) {
	rows, err := s.db.QueryContext(ctx,
		`SELECT `+authSessionColumns+` FROM auth_sessions ORDER BY last_seen_at DESC`,
	)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []model.AuthSession{}
	for rows.Next() {
		var sess model.AuthSession
		if err := scanAuthSession(rows, &sess); err != nil {
			return nil, err
		}
		out = append(out, sess)
	}
	return out, rows.Err()
}

// RevokeAllAuthSessions deletes every session across all users (CLI only).
func (s *SQLiteStore) RevokeAllAuthSessions(ctx context.Context) (int, error) {
	res, err := s.db.ExecContext(ctx, `DELETE FROM auth_sessions`)
	if err != nil {
		return 0, err
	}
	n, _ := res.RowsAffected()
	return int(n), nil
}

// DeleteAuthSession revokes a specific session belonging to user.
func (s *SQLiteStore) DeleteAuthSession(ctx context.Context, id, user string) error {
	res, err := s.db.ExecContext(ctx,
		`DELETE FROM auth_sessions WHERE id = ? AND user = ?`,
		id, strings.TrimSpace(user),
	)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return ErrNotFound
	}
	return nil
}

// DeleteAllAuthSessions revokes every session belonging to user.
func (s *SQLiteStore) DeleteAllAuthSessions(ctx context.Context, user string) error {
	_, err := s.db.ExecContext(ctx,
		`DELETE FROM auth_sessions WHERE user = ?`,
		strings.TrimSpace(user),
	)
	return err
}

// DeleteOtherAuthSessions revokes every session belonging to user except currentID.
func (s *SQLiteStore) DeleteOtherAuthSessions(ctx context.Context, user, currentID string) error {
	_, err := s.db.ExecContext(ctx,
		`DELETE FROM auth_sessions WHERE user = ? AND id <> ?`,
		strings.TrimSpace(user), currentID,
	)
	return err
}

// PruneExpiredAuthSessions deletes expired login sessions and bootstrap tokens,
// returning the total number of rows removed.
func (s *SQLiteStore) PruneExpiredAuthSessions(ctx context.Context) (int, error) {
	now := toNanos(nowUTC())
	total := 0
	res, err := s.db.ExecContext(ctx, `DELETE FROM auth_sessions WHERE expires_at <= ?`, now)
	if err != nil {
		return 0, err
	}
	if n, _ := res.RowsAffected(); n > 0 {
		total += int(n)
	}
	res, err = s.db.ExecContext(ctx, `DELETE FROM auth_bootstrap_tokens WHERE expires_at <= ? OR consumed_at IS NOT NULL`, now)
	if err != nil {
		return total, err
	}
	if n, _ := res.RowsAffected(); n > 0 {
		total += int(n)
	}
	return total, nil
}

const bootstrapTokenColumns = `id, token_hash, user, purpose, role, invited_by, granted_llm_model_id, granted_vision_llm_model_id, max_pods, max_running_pods, max_total_cpus, max_total_memory_mb, created_at, expires_at, consumed_at`

func scanBootstrapToken(sc rowScanner, t *model.AuthBootstrapToken) error {
	var createdAt, expiresAt int64
	var consumedAt sql.NullInt64
	if err := sc.Scan(
		&t.ID, &t.TokenHash, &t.User, &t.Purpose, &t.Role, &t.InvitedBy,
		&t.GrantedLLMModelID, &t.GrantedVisionLLMModelID,
		&t.MaxPods, &t.MaxRunningPods, &t.MaxTotalCPUs, &t.MaxTotalMemoryMB,
		&createdAt, &expiresAt, &consumedAt,
	); err != nil {
		return err
	}
	t.CreatedAt = fromNanos(createdAt)
	t.ExpiresAt = fromNanos(expiresAt)
	if consumedAt.Valid && consumedAt.Int64 > 0 {
		v := fromNanos(consumedAt.Int64)
		t.ConsumedAt = &v
	}
	return nil
}

// CreateBootstrapToken inserts a one-time bootstrap, invite, or enroll token.
func (s *SQLiteStore) CreateBootstrapToken(ctx context.Context, t model.AuthBootstrapToken) (model.AuthBootstrapToken, error) {
	t.User = strings.TrimSpace(t.User)
	if strings.TrimSpace(t.Purpose) == "" {
		t.Purpose = "bootstrap"
	}
	if t.User == "" && t.Purpose != "invite" {
		return model.AuthBootstrapToken{}, fmt.Errorf("store: bootstrap token user must not be empty")
	}
	if strings.TrimSpace(t.TokenHash) == "" {
		return model.AuthBootstrapToken{}, fmt.Errorf("store: bootstrap token token_hash must not be empty")
	}
	if t.ID == "" {
		t.ID = newUUID()
	}
	if t.CreatedAt.IsZero() {
		t.CreatedAt = nowUTC()
	}
	if t.ExpiresAt.IsZero() {
		t.ExpiresAt = t.CreatedAt.Add(15 * time.Minute)
	}
	if t.Role == "" {
		if t.Purpose == "bootstrap" {
			t.Role = model.UserRoleAdmin
		} else if t.Purpose == "invite" {
			t.Role = model.UserRoleUser
		}
	}
	_, err := s.db.ExecContext(ctx,
		`INSERT INTO auth_bootstrap_tokens (`+bootstrapTokenColumns+`) VALUES (?,?,?,?,?,?,?,?,?,?,?,?,?,?,?)`,
		t.ID, t.TokenHash, t.User, t.Purpose, t.Role, strings.TrimSpace(t.InvitedBy),
		strings.TrimSpace(t.GrantedLLMModelID), strings.TrimSpace(t.GrantedVisionLLMModelID),
		t.MaxPods, t.MaxRunningPods, t.MaxTotalCPUs, t.MaxTotalMemoryMB,
		toNanos(t.CreatedAt), toNanos(t.ExpiresAt), nil,
	)
	if err != nil {
		return model.AuthBootstrapToken{}, err
	}
	return t, nil
}

// ListPendingBootstrapTokens returns unconsumed, unexpired bootstrap/invite/enroll
// tokens ordered newest-first (for admin invite management).
func (s *SQLiteStore) ListPendingBootstrapTokens(ctx context.Context, now time.Time) ([]model.AuthBootstrapToken, error) {
	if now.IsZero() {
		now = nowUTC()
	}
	rows, err := s.db.QueryContext(ctx,
		`SELECT `+bootstrapTokenColumns+` FROM auth_bootstrap_tokens WHERE consumed_at IS NULL AND expires_at > ? ORDER BY created_at DESC`,
		toNanos(now),
	)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []model.AuthBootstrapToken{}
	for rows.Next() {
		var t model.AuthBootstrapToken
		if err := scanBootstrapToken(rows, &t); err != nil {
			return nil, err
		}
		out = append(out, t)
	}
	return out, rows.Err()
}

// DeleteBootstrapToken revokes a pending invite/bootstrap token by ID.
func (s *SQLiteStore) DeleteBootstrapToken(ctx context.Context, id string) error {
	res, err := s.db.ExecContext(ctx, `DELETE FROM auth_bootstrap_tokens WHERE id = ?`, strings.TrimSpace(id))
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return ErrNotFound
	}
	return nil
}

// GetBootstrapTokenByHash looks up a bootstrap token by hash.
func (s *SQLiteStore) GetBootstrapTokenByHash(ctx context.Context, tokenHash string) (model.AuthBootstrapToken, error) {
	row := s.db.QueryRowContext(ctx,
		`SELECT `+bootstrapTokenColumns+` FROM auth_bootstrap_tokens WHERE token_hash = ?`,
		strings.TrimSpace(tokenHash),
	)
	var t model.AuthBootstrapToken
	if err := scanBootstrapToken(row, &t); err != nil {
		if err == sql.ErrNoRows {
			return model.AuthBootstrapToken{}, ErrNotFound
		}
		return model.AuthBootstrapToken{}, err
	}
	return t, nil
}

// ConsumeBootstrapToken atomically marks an unconsumed, unexpired token as
// consumed and returns it. The single-row UPDATE guarantees strict single-use
// even under concurrent requests.
func (s *SQLiteStore) ConsumeBootstrapToken(ctx context.Context, tokenHash string, now time.Time) (model.AuthBootstrapToken, error) {
	if now.IsZero() {
		now = nowUTC()
	}
	res, err := s.db.ExecContext(ctx,
		`UPDATE auth_bootstrap_tokens SET consumed_at = ? WHERE token_hash = ? AND consumed_at IS NULL AND expires_at > ?`,
		toNanos(now), strings.TrimSpace(tokenHash), toNanos(now),
	)
	if err != nil {
		return model.AuthBootstrapToken{}, err
	}
	if n, _ := res.RowsAffected(); n != 1 {
		return model.AuthBootstrapToken{}, ErrNotFound
	}
	return s.GetBootstrapTokenByHash(ctx, tokenHash)
}

// ReleaseBootstrapToken undoes ConsumeBootstrapToken when nothing could be
// enrolled with the token (e.g. the invited username was taken meanwhile). It
// only clears the consumption recorded at consumedAt, never a later one.
func (s *SQLiteStore) ReleaseBootstrapToken(ctx context.Context, tokenHash string, consumedAt time.Time) error {
	res, err := s.db.ExecContext(ctx,
		`UPDATE auth_bootstrap_tokens SET consumed_at = NULL WHERE token_hash = ? AND consumed_at = ?`,
		strings.TrimSpace(tokenHash), toNanos(consumedAt),
	)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n != 1 {
		return ErrNotFound
	}
	return nil
}
