package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/EnigmaCurry/ratchet/internal/model"
)

const webAuthnColumns = `id, user, name, credential_id, public_key_alg, public_key_b64, prf_salt_b64, wrapped_key, can_login, user_verification, sign_count, transports_json, created_at, last_used_at`

func normalizeStoredUV(uv string) string {
	switch strings.ToLower(strings.TrimSpace(uv)) {
	case "required":
		return "required"
	case "discouraged":
		return "discouraged"
	default:
		return "preferred"
	}
}

func scanWebAuthnCred(sc rowScanner, c *model.WebAuthnCredential) error {
	var signCount int64
	var canLogin int64
	var transportsJSON string
	var createdAt int64
	var lastUsed sql.NullInt64
	if err := sc.Scan(
		&c.ID, &c.User, &c.Name, &c.CredentialIDB64,
		&c.PublicKeyAlg, &c.PublicKeyB64, &c.PRFSaltB64, &c.WrappedKey, &canLogin, &c.UserVerification, &signCount,
		&transportsJSON, &createdAt, &lastUsed,
	); err != nil {
		return err
	}
	c.UserVerification = normalizeStoredUV(c.UserVerification)
	c.CanLogin = canLogin != 0
	c.VaultEnabled = strings.TrimSpace(c.WrappedKey) != ""
	if signCount >= 0 {
		c.SignCount = uint32(signCount)
	}
	c.Transports = unmarshalStringSlice(transportsJSON)
	c.CreatedAt = fromNanos(createdAt)
	if lastUsed.Valid && lastUsed.Int64 > 0 {
		t := fromNanos(lastUsed.Int64)
		c.LastUsedAt = &t
	}
	return nil
}

// ErrVaultExists is returned by the Vault-creating methods when the user
// already has a Vault configuration (e.g. a concurrent first-key enrollment won
// the race). The existing configuration is left untouched.
var ErrVaultExists = errors.New("store: vault already initialized")

// normalizeVaultConfig validates cfg and returns the column values for an
// INSERT into vault_config.
func normalizeVaultConfig(cfg model.VaultConfig) (model.VaultConfig, any, error) {
	cfg.User = strings.TrimSpace(cfg.User)
	if cfg.User == "" || strings.TrimSpace(cfg.PublicKeyB64) == "" || strings.TrimSpace(cfg.PRFSaltB64) == "" {
		return cfg, nil, fmt.Errorf("store: vault_config user, public_key_b64, and prf_salt_b64 are required")
	}
	if cfg.CreatedAt.IsZero() {
		cfg.CreatedAt = nowUTC()
	}
	var rotatedAt any
	if cfg.RecoveryRotatedAt != nil && !cfg.RecoveryRotatedAt.IsZero() {
		rotatedAt = toNanos(*cfg.RecoveryRotatedAt)
	}
	return cfg, rotatedAt, nil
}

// SaveVaultConfig inserts or overwrites a user's Vault configuration
// unconditionally. Tests only (seeding a Vault): it is deliberately not part of
// model.Store, whose Vault writes are all atomic and Vault-bound (creating a
// Vault goes through CreateVaultWithCredential or CreateVaultForCredential,
// rotation through RotateVaultRecoveryKey).
func (s *SQLiteStore) SaveVaultConfig(ctx context.Context, cfg model.VaultConfig) error {
	cfg, rotatedAt, err := normalizeVaultConfig(cfg)
	if err != nil {
		return err
	}
	_, err = s.db.ExecContext(ctx,
		`INSERT INTO vault_config (user, public_key_b64, prf_salt_b64, recovery_salt_b64, recovery_wrapped_key, recovery_rotated_at, created_at)
		 VALUES (?,?,?,?,?,?,?)
		 ON CONFLICT(user) DO UPDATE SET
		   public_key_b64       = excluded.public_key_b64,
		   prf_salt_b64         = excluded.prf_salt_b64,
		   recovery_salt_b64    = excluded.recovery_salt_b64,
		   recovery_wrapped_key = excluded.recovery_wrapped_key,
		   recovery_rotated_at  = excluded.recovery_rotated_at`,
		cfg.User, cfg.PublicKeyB64, cfg.PRFSaltB64,
		cfg.RecoverySaltB64, cfg.RecoveryWrappedKey, rotatedAt,
		toNanos(cfg.CreatedAt),
	)
	return err
}

// insertNewVaultConfig inserts cfg only if the user has no Vault yet, returning
// ErrVaultExists (and writing nothing) otherwise.
func insertNewVaultConfig(ctx context.Context, exe dbExecer, cfg model.VaultConfig) error {
	cfg, rotatedAt, err := normalizeVaultConfig(cfg)
	if err != nil {
		return err
	}
	res, err := exe.ExecContext(ctx,
		`INSERT INTO vault_config (user, public_key_b64, prf_salt_b64, recovery_salt_b64, recovery_wrapped_key, recovery_rotated_at, created_at)
		 VALUES (?,?,?,?,?,?,?)
		 ON CONFLICT(user) DO NOTHING`,
		cfg.User, cfg.PublicKeyB64, cfg.PRFSaltB64,
		cfg.RecoverySaltB64, cfg.RecoveryWrappedKey, rotatedAt,
		toNanos(cfg.CreatedAt),
	)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return ErrVaultExists
	}
	return nil
}

// CreateVaultWithCredential atomically creates the user's Vault configuration
// and stores cred (whose WrappedKey is the new Vault key's first PRF slot). If
// the user already has a Vault it returns ErrVaultExists and stores neither, so
// two concurrent first-key enrollments can never overwrite each other's Vault.
func (s *SQLiteStore) CreateVaultWithCredential(ctx context.Context, cfg model.VaultConfig, cred model.WebAuthnCredential) (model.WebAuthnCredential, error) {
	if strings.TrimSpace(cfg.User) != strings.TrimSpace(cred.User) {
		return model.WebAuthnCredential{}, fmt.Errorf("store: vault_config and credential belong to different users")
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return model.WebAuthnCredential{}, err
	}
	defer tx.Rollback()
	if err := insertNewVaultConfig(ctx, tx, cfg); err != nil {
		return model.WebAuthnCredential{}, err
	}
	saved, err := insertWebAuthnCredential(ctx, tx, cred)
	if err != nil {
		return model.WebAuthnCredential{}, err
	}
	if err := tx.Commit(); err != nil {
		return model.WebAuthnCredential{}, err
	}
	return saved, nil
}

// CreateVaultForCredential atomically creates the user's Vault configuration
// and gives the existing login-only credential id its first PRF Vault slot. It
// returns ErrVaultExists if the user already has a Vault, or ErrNotFound if the
// credential is unknown or already Vault-wrapped; in both cases nothing changes.
func (s *SQLiteStore) CreateVaultForCredential(ctx context.Context, cfg model.VaultConfig, id, wrappedKey, prfSaltB64 string) error {
	if strings.TrimSpace(wrappedKey) == "" || strings.TrimSpace(prfSaltB64) == "" {
		return fmt.Errorf("store: wrapped_key and prf_salt_b64 must not be empty")
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if err := insertNewVaultConfig(ctx, tx, cfg); err != nil {
		return err
	}
	res, err := tx.ExecContext(ctx,
		`UPDATE webauthn_credentials SET wrapped_key = ?, prf_salt_b64 = ? WHERE id = ? AND user = ? AND wrapped_key = ''`,
		strings.TrimSpace(wrappedKey), strings.TrimSpace(prfSaltB64), id, strings.TrimSpace(cfg.User),
	)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return ErrNotFound
	}
	return tx.Commit()
}

// GetVaultConfig returns a user's zero-knowledge Vault configuration, or (nil, nil) if uninitialized.
func (s *SQLiteStore) GetVaultConfig(ctx context.Context, user string) (*model.VaultConfig, error) {
	var cfg model.VaultConfig
	var rotatedAt sql.NullInt64
	var createdAt int64
	err := s.db.QueryRowContext(ctx,
		`SELECT user, public_key_b64, prf_salt_b64, recovery_salt_b64, recovery_wrapped_key, recovery_rotated_at, created_at
		 FROM vault_config WHERE user = ?`,
		strings.TrimSpace(user),
	).Scan(
		&cfg.User, &cfg.PublicKeyB64, &cfg.PRFSaltB64,
		&cfg.RecoverySaltB64, &cfg.RecoveryWrappedKey, &rotatedAt, &createdAt,
	)
	if err == sql.ErrNoRows {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	cfg.CreatedAt = fromNanos(createdAt)
	if rotatedAt.Valid && rotatedAt.Int64 > 0 {
		t := fromNanos(rotatedAt.Int64)
		cfg.RecoveryRotatedAt = &t
	}
	return &cfg, nil
}

// RotateVaultRecoveryKey replaces the Offline Recovery Key slot of user's
// Vault, but only while that Vault is the one with public key vaultPubB64 (the
// key the new slot wraps). If the Vault was dropped, or dropped and re-created,
// meanwhile it changes nothing and returns ErrVaultChanged: it never re-creates
// a dropped Vault row nor overwrites a newer Vault.
func (s *SQLiteStore) RotateVaultRecoveryKey(ctx context.Context, user, vaultPubB64, recoverySaltB64, recoveryWrappedKey string, rotatedAt time.Time) error {
	if strings.TrimSpace(vaultPubB64) == "" || strings.TrimSpace(recoverySaltB64) == "" || strings.TrimSpace(recoveryWrappedKey) == "" {
		return fmt.Errorf("store: vault public key and recovery slot are required")
	}
	res, err := s.db.ExecContext(ctx,
		`UPDATE vault_config SET recovery_salt_b64 = ?, recovery_wrapped_key = ?, recovery_rotated_at = ?
		 WHERE user = ? AND public_key_b64 = ?`,
		recoverySaltB64, recoveryWrappedKey, toNanos(rotatedAt), strings.TrimSpace(user), strings.TrimSpace(vaultPubB64),
	)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return ErrVaultChanged
	}
	return nil
}

// DeleteVaultConfigIfOrphan drops user's Vault configuration only if, at that
// moment, no credential holds a slot of it and no encrypted Pod visible to the
// user (as in ListPodsForUser) exists. One statement, so a concurrent Enable
// Vault or Pod creation cannot be orphaned by it. Reports whether it dropped.
func (s *SQLiteStore) DeleteVaultConfigIfOrphan(ctx context.Context, user string) (bool, error) {
	user = strings.TrimSpace(user)
	res, err := s.db.ExecContext(ctx,
		`DELETE FROM vault_config WHERE user = ?
		   AND NOT EXISTS (SELECT 1 FROM webauthn_credentials WHERE user = ? AND TRIM(wrapped_key) <> '')
		   AND NOT `+encryptedPodsForUserSQL,
		user, user, user, user,
	)
	if err != nil {
		return false, err
	}
	n, _ := res.RowsAffected()
	return n > 0, nil
}

// DeleteVaultConfig removes a user's Vault configuration unconditionally.
// Tests only: it is deliberately not part of model.Store (the server drops a
// Vault through DeleteVaultConfigIfOrphan or DeleteWebAuthnCredentialGuarded,
// which re-check that nothing needs it; the vault-reset CLI uses
// AdminResetVault).
func (s *SQLiteStore) DeleteVaultConfig(ctx context.Context, user string) error {
	_, err := s.db.ExecContext(ctx, `DELETE FROM vault_config WHERE user = ?`, strings.TrimSpace(user))
	return err
}

// AdminResetVault wipes WebAuthn credentials and Vault configuration for a
// specific user (or for all users when user is empty). Used by the host-level
// `ratchet vault-reset` break-glass CLI subcommand.
func (s *SQLiteStore) AdminResetVault(ctx context.Context, user string) (credsDeleted int64, vaultsDeleted int64, err error) {
	user = strings.TrimSpace(user)
	var r1, r2 sql.Result
	if user == "" {
		r1, err = s.db.ExecContext(ctx, `DELETE FROM webauthn_credentials`)
		if err != nil {
			return 0, 0, err
		}
		r2, err = s.db.ExecContext(ctx, `DELETE FROM vault_config`)
		if err != nil {
			return 0, 0, err
		}
	} else {
		r1, err = s.db.ExecContext(ctx, `DELETE FROM webauthn_credentials WHERE user = ?`, user)
		if err != nil {
			return 0, 0, err
		}
		r2, err = s.db.ExecContext(ctx, `DELETE FROM vault_config WHERE user = ?`, user)
		if err != nil {
			return 0, 0, err
		}
	}
	c, _ := r1.RowsAffected()
	v, _ := r2.RowsAffected()
	return c, v, nil
}

// CreateWebAuthnCredential enrolls a hardware security key for a user. A
// credential with an empty WrappedKey is a login-only passkey (can_login); one
// with a non-empty WrappedKey also serves as a Vault-unlock factor.
func (s *SQLiteStore) CreateWebAuthnCredential(ctx context.Context, cred model.WebAuthnCredential) (model.WebAuthnCredential, error) {
	return insertWebAuthnCredential(ctx, s.db, cred)
}

func insertWebAuthnCredential(ctx context.Context, exe dbExecer, cred model.WebAuthnCredential) (model.WebAuthnCredential, error) {
	cred.User = strings.TrimSpace(cred.User)
	if cred.User == "" {
		return model.WebAuthnCredential{}, fmt.Errorf("store: webauthn user must not be empty")
	}
	if strings.TrimSpace(cred.CredentialIDB64) == "" || strings.TrimSpace(cred.PublicKeyB64) == "" {
		return model.WebAuthnCredential{}, fmt.Errorf("store: webauthn credential_id and public_key are required")
	}
	if cred.ID == "" {
		cred.ID = newUUID()
	}
	if strings.TrimSpace(cred.Name) == "" {
		cred.Name = "Security Key"
	}
	if cred.CreatedAt.IsZero() {
		cred.CreatedAt = nowUTC()
	}
	cred.UserVerification = normalizeStoredUV(cred.UserVerification)
	canLogin := 0
	if cred.CanLogin {
		canLogin = 1
	}
	var lastUsed any
	if cred.LastUsedAt != nil && !cred.LastUsedAt.IsZero() {
		lastUsed = toNanos(*cred.LastUsedAt)
	}
	_, err := exe.ExecContext(ctx,
		`INSERT INTO webauthn_credentials (`+webAuthnColumns+`) VALUES (?,?,?,?,?,?,?,?,?,?,?,?,?,?)`,
		cred.ID, cred.User, cred.Name, cred.CredentialIDB64,
		cred.PublicKeyAlg, cred.PublicKeyB64, cred.PRFSaltB64, cred.WrappedKey, canLogin, cred.UserVerification, int64(cred.SignCount),
		marshalStringSlice(cred.Transports), toNanos(cred.CreatedAt), lastUsed,
	)
	if err != nil {
		if isUniqueViolation(err) {
			return model.WebAuthnCredential{}, fmt.Errorf("store: security key is already registered")
		}
		return model.WebAuthnCredential{}, err
	}
	if cred.Transports == nil {
		cred.Transports = []string{}
	}
	return cred, nil
}

// ListWebAuthnCredentials returns all hardware security keys enrolled by user.
func (s *SQLiteStore) ListWebAuthnCredentials(ctx context.Context, user string) ([]model.WebAuthnCredential, error) {
	rows, err := s.db.QueryContext(ctx,
		`SELECT `+webAuthnColumns+` FROM webauthn_credentials WHERE user = ? ORDER BY created_at ASC`,
		strings.TrimSpace(user),
	)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []model.WebAuthnCredential{}
	for rows.Next() {
		var c model.WebAuthnCredential
		if err := scanWebAuthnCred(rows, &c); err != nil {
			return nil, err
		}
		out = append(out, c)
	}
	return out, rows.Err()
}

// GetWebAuthnCredentialByCredID looks up an enrolled credential by base64url raw ID.
func (s *SQLiteStore) GetWebAuthnCredentialByCredID(ctx context.Context, credIDB64 string) (model.WebAuthnCredential, error) {
	row := s.db.QueryRowContext(ctx,
		`SELECT `+webAuthnColumns+` FROM webauthn_credentials WHERE credential_id = ?`,
		strings.TrimSpace(credIDB64),
	)
	var c model.WebAuthnCredential
	if err := scanWebAuthnCred(row, &c); err != nil {
		if err == sql.ErrNoRows {
			return model.WebAuthnCredential{}, ErrNotFound
		}
		return model.WebAuthnCredential{}, err
	}
	return c, nil
}

// UpdateWebAuthnCredentialUsage updates sign_count and last_used_at after an assertion.
func (s *SQLiteStore) UpdateWebAuthnCredentialUsage(ctx context.Context, id string, signCount uint32, usedAt time.Time) error {
	if usedAt.IsZero() {
		usedAt = nowUTC()
	}
	res, err := s.db.ExecContext(ctx,
		`UPDATE webauthn_credentials SET sign_count = ?, last_used_at = ? WHERE id = ?`,
		int64(signCount), toNanos(usedAt), id,
	)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return ErrNotFound
	}
	return nil
}

// UpdateWebAuthnCredentialSlot replaces wrapped_key and user_verification on an
// enrolled credential (used when migrating a legacy PIN-wrapped slot to touch-only).
func (s *SQLiteStore) UpdateWebAuthnCredentialSlot(ctx context.Context, id, wrappedKey, userVerification string) error {
	if strings.TrimSpace(wrappedKey) == "" {
		return fmt.Errorf("store: wrapped_key must not be empty")
	}
	res, err := s.db.ExecContext(ctx,
		`UPDATE webauthn_credentials SET wrapped_key = ?, user_verification = ? WHERE id = ?`,
		strings.TrimSpace(wrappedKey), normalizeStoredUV(userVerification), id,
	)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return ErrNotFound
	}
	return nil
}

// vaultIs reports whether user's current Vault has public key vaultPubB64.
func vaultIs(ctx context.Context, exe dbExecer, user, vaultPubB64 string) (bool, error) {
	rows, err := exe.QueryContext(ctx, `SELECT 1 FROM vault_config WHERE user = ? AND public_key_b64 = ?`, user, strings.TrimSpace(vaultPubB64))
	if err != nil {
		return false, err
	}
	defer rows.Close()
	return rows.Next(), rows.Err()
}

// EnableWebAuthnCredentialVault adds a PRF Vault slot (wrapped under the
// Vault whose public key is vaultPubB64) to the login-only credential id of
// user. In one transaction it checks that this is still the user's Vault
// (ErrVaultChanged otherwise, e.g. the Vault was dropped concurrently) and that
// the credential exists without a slot (ErrNotFound otherwise).
func (s *SQLiteStore) EnableWebAuthnCredentialVault(ctx context.Context, id, user, wrappedKey, prfSaltB64, vaultPubB64 string) error {
	if strings.TrimSpace(wrappedKey) == "" || strings.TrimSpace(prfSaltB64) == "" {
		return fmt.Errorf("store: wrapped_key and prf_salt_b64 must not be empty")
	}
	user = strings.TrimSpace(user)
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if ok, err := vaultIs(ctx, tx, user, vaultPubB64); err != nil {
		return err
	} else if !ok {
		return ErrVaultChanged
	}
	res, err := tx.ExecContext(ctx,
		`UPDATE webauthn_credentials SET wrapped_key = ?, prf_salt_b64 = ? WHERE id = ? AND user = ? AND wrapped_key = ''`,
		strings.TrimSpace(wrappedKey), strings.TrimSpace(prfSaltB64), id, user,
	)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return ErrNotFound
	}
	return tx.Commit()
}

// CreateWebAuthnCredentialInVault stores cred, whose WrappedKey is a slot of
// the Vault with public key vaultPubB64, only if that is still the user's
// Vault (ErrVaultChanged otherwise), in one transaction. A backup enrollment
// racing a deletion that drops the Vault so cannot leave a key wrapped for a
// Vault that no longer exists.
func (s *SQLiteStore) CreateWebAuthnCredentialInVault(ctx context.Context, cred model.WebAuthnCredential, vaultPubB64 string) (model.WebAuthnCredential, error) {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return model.WebAuthnCredential{}, err
	}
	defer tx.Rollback()
	if ok, err := vaultIs(ctx, tx, strings.TrimSpace(cred.User), vaultPubB64); err != nil {
		return model.WebAuthnCredential{}, err
	} else if !ok {
		return model.WebAuthnCredential{}, ErrVaultChanged
	}
	saved, err := insertWebAuthnCredential(ctx, tx, cred)
	if err != nil {
		return model.WebAuthnCredential{}, err
	}
	if err := tx.Commit(); err != nil {
		return model.WebAuthnCredential{}, err
	}
	return saved, nil
}

// DeleteWebAuthnCredential removes a hardware security key owned by user.
func (s *SQLiteStore) DeleteWebAuthnCredential(ctx context.Context, id, user string) error {
	res, err := s.db.ExecContext(ctx,
		`DELETE FROM webauthn_credentials WHERE id = ? AND user = ?`,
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

// ErrLastVaultKey is returned by DeleteWebAuthnCredentialGuarded when the
// credential is the user's last Vault-wrapped key and encrypted Pods exist.
var ErrLastVaultKey = errors.New("store: cannot remove the last vault key while encrypted pods exist")

// ErrLastLoginKey is returned by DeleteWebAuthnCredentialGuarded with
// keepLastLogin when the credential is the user's last login passkey.
var ErrLastLoginKey = errors.New("store: cannot remove the last login passkey")

// ErrVaultChanged is returned when a write is bound to a Vault (by its public
// key) that is no longer the user's current Vault.
var ErrVaultChanged = errors.New("store: the vault changed")

// encryptedPodsForUserSQL matches the Pods ListPodsForUser returns for a user
// (two ? placeholders, both the user id), restricted to encrypted ones.
const encryptedPodsForUserSQL = `EXISTS (SELECT 1 FROM pods p
	LEFT JOIN pod_members pm ON pm.pod_id = p.id AND pm.user_id = ?
	WHERE p.encrypted <> 0 AND (pm.user_id IS NOT NULL OR ` + unownedPodVisibleSQL + `))`

// DeleteWebAuthnCredentialGuarded removes credential id of user in one
// transaction that also enforces the Vault invariants, so concurrent requests
// cannot race past them:
//   - with keepLastLogin, the user's last login passkey is never removed
//     (ErrLastLoginKey);
//   - the user's last Vault-wrapped key is never removed while encrypted Pods
//     exist (ErrLastVaultKey);
//   - when no Vault-wrapped key remains and no encrypted Pods exist, the Vault
//     configuration is dropped in the same transaction (vaultDropped).
//
// vaultPubB64 is the public key of the Vault the caller authorized the delete
// against ("" if there was none); if the user's Vault differs now it returns
// ErrVaultChanged and deletes nothing. It returns ErrNotFound if the credential
// does not exist.
func (s *SQLiteStore) DeleteWebAuthnCredentialGuarded(ctx context.Context, id, user string, keepLastLogin bool, vaultPubB64 string) (vaultDropped bool, err error) {
	user = strings.TrimSpace(user)
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return false, err
	}
	defer tx.Rollback()

	// The caller authorized this delete against the Vault it read (by public
	// key, or "" for no Vault); refuse if that is no longer the user's Vault.
	if vaultPubB64 != "" {
		if ok, err := vaultIs(ctx, tx, user, vaultPubB64); err != nil {
			return false, err
		} else if !ok {
			return false, ErrVaultChanged
		}
	} else {
		var n int
		if err := tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM vault_config WHERE user = ?`, user).Scan(&n); err != nil {
			return false, err
		}
		if n > 0 {
			return false, ErrVaultChanged
		}
	}

	var wrapped string
	var canLogin bool
	err = tx.QueryRowContext(ctx, `SELECT wrapped_key, can_login <> 0 FROM webauthn_credentials WHERE id = ? AND user = ?`, id, user).Scan(&wrapped, &canLogin)
	if err == sql.ErrNoRows {
		return false, ErrNotFound
	}
	if err != nil {
		return false, err
	}
	var vaultKeys, loginKeys int
	var encrypted bool
	if err := tx.QueryRowContext(ctx,
		`SELECT (SELECT COUNT(*) FROM webauthn_credentials WHERE user = ? AND TRIM(wrapped_key) <> ''),
		        (SELECT COUNT(*) FROM webauthn_credentials WHERE user = ? AND can_login <> 0), `+encryptedPodsForUserSQL,
		user, user, user, user,
	).Scan(&vaultKeys, &loginKeys, &encrypted); err != nil {
		return false, err
	}
	if keepLastLogin && canLogin && loginKeys <= 1 {
		return false, ErrLastLoginKey
	}
	isVaultKey := strings.TrimSpace(wrapped) != ""
	if isVaultKey && vaultKeys <= 1 && encrypted {
		return false, ErrLastVaultKey
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM webauthn_credentials WHERE id = ? AND user = ?`, id, user); err != nil {
		return false, err
	}
	remaining := vaultKeys
	if isVaultKey {
		remaining--
	}
	if remaining <= 0 && !encrypted {
		res, err := tx.ExecContext(ctx, `DELETE FROM vault_config WHERE user = ?`, user)
		if err != nil {
			return false, err
		}
		n, _ := res.RowsAffected()
		vaultDropped = n > 0
	}
	if err := tx.Commit(); err != nil {
		return false, err
	}
	return vaultDropped, nil
}

// SetWebAuthnCredentialCanLogin toggles whether an enrolled credential may
// authenticate the built-in FIDO2 login session.
func (s *SQLiteStore) SetWebAuthnCredentialCanLogin(ctx context.Context, credID string, canLogin bool) error {
	v := 0
	if canLogin {
		v = 1
	}
	res, err := s.db.ExecContext(ctx,
		`UPDATE webauthn_credentials SET can_login = ? WHERE id = ?`,
		v, credID,
	)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return ErrNotFound
	}
	return nil
}

// ListLoginCredentials returns every credential that may authenticate the
// built-in FIDO2 login session across all users.
func (s *SQLiteStore) ListLoginCredentials(ctx context.Context) ([]model.WebAuthnCredential, error) {
	rows, err := s.db.QueryContext(ctx,
		`SELECT `+webAuthnColumns+` FROM webauthn_credentials WHERE can_login = 1 ORDER BY created_at ASC`,
	)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []model.WebAuthnCredential{}
	for rows.Next() {
		var c model.WebAuthnCredential
		if err := scanWebAuthnCred(rows, &c); err != nil {
			return nil, err
		}
		out = append(out, c)
	}
	return out, rows.Err()
}

// ListLoginCredentialsForUser returns a specific user's login-enabled FIDO2 credentials.
func (s *SQLiteStore) ListLoginCredentialsForUser(ctx context.Context, user string) ([]model.WebAuthnCredential, error) {
	rows, err := s.db.QueryContext(ctx,
		`SELECT `+webAuthnColumns+` FROM webauthn_credentials WHERE user = ? AND can_login = 1 ORDER BY created_at ASC`,
		strings.TrimSpace(user),
	)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []model.WebAuthnCredential{}
	for rows.Next() {
		var c model.WebAuthnCredential
		if err := scanWebAuthnCred(rows, &c); err != nil {
			return nil, err
		}
		out = append(out, c)
	}
	return out, rows.Err()
}

// CountLoginCredentials returns the number of login-enabled credentials.
func (s *SQLiteStore) CountLoginCredentials(ctx context.Context) (int, error) {
	var n int
	if err := s.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM webauthn_credentials WHERE can_login = 1`).Scan(&n); err != nil {
		return 0, err
	}
	return n, nil
}

// GetLoginOwnerUser returns the owning user of the first login credential ("" if
// none are enrolled yet), enforcing the single-owner rule.
func (s *SQLiteStore) GetLoginOwnerUser(ctx context.Context) (string, error) {
	var user string
	err := s.db.QueryRowContext(ctx,
		`SELECT user FROM webauthn_credentials WHERE can_login = 1 ORDER BY created_at ASC LIMIT 1`,
	).Scan(&user)
	if err == sql.ErrNoRows {
		return "", nil
	}
	if err != nil {
		return "", err
	}
	return user, nil
}
