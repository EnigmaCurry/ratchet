package server_test

import (
	"context"
	"encoding/base64"
	"net/http"
	"path/filepath"
	"testing"
	"time"

	"github.com/EnigmaCurry/ratchet/internal/auth"
	"github.com/EnigmaCurry/ratchet/internal/model"
	"github.com/EnigmaCurry/ratchet/internal/store"
	"github.com/EnigmaCurry/ratchet/internal/vault"
)

// hookStore runs before() right before the Vault-dependent writes a handler
// makes after it has authorized against the Vault it read, so tests can
// replace or drop the Vault inside that window. Both the Vault-bound methods
// and their unbound counterparts are hooked, so a handler that regresses to an
// unbound write is caught too.
type hookStore struct {
	model.Store
	before func()
}

func (h *hookStore) fire() {
	if f := h.before; f != nil {
		h.before = nil
		f()
	}
}

func (h *hookStore) RotateVaultRecoveryKey(ctx context.Context, user, pub, salt, wrapped string, at time.Time) error {
	h.fire()
	return h.Store.RotateVaultRecoveryKey(ctx, user, pub, salt, wrapped, at)
}

func (h *hookStore) CreateWebAuthnCredential(ctx context.Context, cred model.WebAuthnCredential) (model.WebAuthnCredential, error) {
	h.fire()
	return h.Store.CreateWebAuthnCredential(ctx, cred)
}

func (h *hookStore) CreateWebAuthnCredentialInVault(ctx context.Context, cred model.WebAuthnCredential, pub string) (model.WebAuthnCredential, error) {
	h.fire()
	return h.Store.CreateWebAuthnCredentialInVault(ctx, cred, pub)
}

func (h *hookStore) DeleteWebAuthnCredentialGuarded(ctx context.Context, id, user string, keepLastLogin bool, pub string) (bool, error) {
	h.fire()
	return h.Store.DeleteWebAuthnCredentialGuarded(ctx, id, user, keepLastLogin, pub)
}

func newHookedFidoServer(t *testing.T) (*store.SQLiteStore, *hookStore, http.Handler) {
	t.Helper()
	st, err := store.Open(filepath.Join(t.TempDir(), "ratchet.db"))
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	t.Cleanup(func() { st.Close() })
	hs := &hookStore{Store: st}
	return st, hs, newFidoServer(t, hs, vault.New())
}

// replacementVault is another user's-Vault row (a different keypair) for user.
func replacementVault(t *testing.T, user string) model.VaultConfig {
	t.Helper()
	priv, pub, err := vault.GenerateVaultKeypair()
	if err != nil {
		t.Fatal(err)
	}
	vault.ZeroBytes(priv)
	return model.VaultConfig{User: user, PublicKeyB64: pub, PRFSaltB64: "salt-new", RecoverySaltB64: "rs-new", RecoveryWrappedKey: "rw-new"}
}

func rotateRecovery(t *testing.T, c fidoClient, rk string) (int, model.RotateRecoveryKeyResponse) {
	t.Helper()
	code, body := c.post("/api/security/recovery/rotate", map[string]any{"method": "recovery", "recovery_key": rk})
	var out model.RotateRecoveryKeyResponse
	if code == http.StatusOK {
		mustDecode(t, code, http.StatusOK, body, &out, "rotate")
	}
	return code, out
}

// Rotation works, and the new recovery key opens the same Vault.
func TestRotateRecoveryKey(t *testing.T) {
	st, _, srv := newHookedFidoServer(t)
	key := newFidoKey(t)
	prf := base64.RawURLEncoding.EncodeToString([]byte("ffffffffffffffffffffffffffffffff"))
	fin, cookie := bootstrapEnroll(t, st, srv, key, prf)
	rk, _ := fin["recovery_key"].(string)
	c := fidoClient{t: t, srv: srv, cookie: cookie}
	code, out := rotateRecovery(t, c, rk)
	if code != http.StatusOK || out.RecoveryKey == "" || out.RecoveryKey == rk {
		t.Fatalf("rotate code=%d out=%+v", code, out)
	}
	assertVaultUnlockable(t, st, userIDOf(t, st, "ryan"), key, prf, out.RecoveryKey)
	if code, _ := rotateRecovery(t, c, rk); code == http.StatusOK {
		t.Fatal("the old recovery key still rotates")
	}
}

// The Vault is dropped and re-created (another keypair) while a rotation is
// between unwrapping the old Vault's key and writing: the rotation must not
// overwrite the new Vault with the old key's recovery slot.
func TestRotateRecoveryKeyRaceWithReplacedVault(t *testing.T) {
	st, hs, srv := newHookedFidoServer(t)
	key := newFidoKey(t)
	prf := base64.RawURLEncoding.EncodeToString([]byte("gggggggggggggggggggggggggggggggg"))
	fin, cookie := bootstrapEnroll(t, st, srv, key, prf)
	rk, _ := fin["recovery_key"].(string)
	c := fidoClient{t: t, srv: srv, cookie: cookie}
	user := userIDOf(t, st, "ryan")
	ctx := context.Background()

	repl := replacementVault(t, user)
	hs.before = func() {
		if err := st.DeleteVaultConfig(ctx, user); err != nil {
			t.Error(err)
		}
		if _, err := st.CreateVaultWithCredential(ctx, repl, model.WebAuthnCredential{
			User: user, CredentialIDB64: "new-vault-key", PublicKeyAlg: -7, PublicKeyB64: "pk", WrappedKey: "w-new", CanLogin: true,
		}); err != nil {
			t.Error(err)
		}
	}
	if code, out := rotateRecovery(t, c, rk); code != http.StatusConflict {
		t.Fatalf("rotate across a replaced Vault code=%d out=%+v, want 409", code, out)
	}
	got, _ := st.GetVaultConfig(ctx, user)
	if got == nil || got.PublicKeyB64 != repl.PublicKeyB64 || got.RecoveryWrappedKey != repl.RecoveryWrappedKey || got.RecoverySaltB64 != repl.RecoverySaltB64 {
		t.Fatalf("new Vault was overwritten: %+v", got)
	}
}

// The Vault is dropped (not re-created) mid-rotation: the rotation must not
// resurrect it.
func TestRotateRecoveryKeyRaceWithDroppedVault(t *testing.T) {
	st, hs, srv := newHookedFidoServer(t)
	key := newFidoKey(t)
	prf := base64.RawURLEncoding.EncodeToString([]byte("hhhhhhhhhhhhhhhhhhhhhhhhhhhhhhhh"))
	fin, cookie := bootstrapEnroll(t, st, srv, key, prf)
	rk, _ := fin["recovery_key"].(string)
	c := fidoClient{t: t, srv: srv, cookie: cookie}
	user := userIDOf(t, st, "ryan")
	ctx := context.Background()

	hs.before = func() {
		if err := st.DeleteVaultConfig(ctx, user); err != nil {
			t.Error(err)
		}
	}
	if code, out := rotateRecovery(t, c, rk); code != http.StatusConflict {
		t.Fatalf("rotate across a dropped Vault code=%d out=%+v, want 409", code, out)
	}
	if got, _ := st.GetVaultConfig(ctx, user); got != nil {
		t.Fatalf("dropped Vault was re-created: %+v", got)
	}
}

// A backup enrollment authorized against one Vault must not store its key
// (wrapped for that Vault) once the Vault has been replaced.
func TestBackupEnrollmentAcrossReplacedVaultIsRefused(t *testing.T) {
	st, hs, srv := newHookedFidoServer(t)
	keyA := newFidoKey(t)
	prfA := base64.RawURLEncoding.EncodeToString([]byte("iiiiiiiiiiiiiiiiiiiiiiiiiiiiiiii"))
	fin, cookie := bootstrapEnroll(t, st, srv, keyA, prfA)
	rk, _ := fin["recovery_key"].(string)
	c := fidoClient{t: t, srv: srv, cookie: cookie}
	user := userIDOf(t, st, "ryan")
	ctx := context.Background()
	tok := recoveryStepUp(t, c, rk)

	var rb secBeginResp
	code, body := c.post("/api/security/webauthn/register/begin", map[string]any{"name": "Backup", "step_up_token": tok})
	mustDecode(t, code, http.StatusOK, body, &rb, "register/begin (backup)")
	repl := replacementVault(t, user)
	hs.before = func() {
		if err := st.SaveVaultConfig(ctx, repl); err != nil {
			t.Error(err)
		}
	}
	backup := newFidoKey(t)
	code, body = c.post("/api/security/webauthn/register/finish", map[string]any{
		"challenge_id": rb.ChallengeID, "name": "Backup", "step_up_token": tok,
		"prf_output": base64.RawURLEncoding.EncodeToString([]byte("jjjjjjjjjjjjjjjjjjjjjjjjjjjjjjjj")),
		"credential": backup.registrationPayload(t, rb.challenge()),
	})
	if code != http.StatusConflict {
		t.Fatalf("backup enrollment across a replaced Vault code=%d body=%s, want 409", code, body)
	}
	if _, err := st.GetWebAuthnCredentialByCredID(ctx, backup.credIDB64()); err == nil {
		t.Fatal("backup key wrapped for a replaced Vault was stored")
	}
}

// A delete authorized against one Vault must not remove a key once the Vault
// has been replaced (checked inside the delete's transaction).
func TestDeleteAcrossReplacedVaultIsRefused(t *testing.T) {
	st, hs, srv := newHookedFidoServer(t)
	keyA, loginOnly := newFidoKey(t), newFidoKey(t)
	prfA := base64.RawURLEncoding.EncodeToString([]byte("kkkkkkkkkkkkkkkkkkkkkkkkkkkkkkkk"))
	fin, cookie := bootstrapEnroll(t, st, srv, keyA, prfA)
	rk, _ := fin["recovery_key"].(string)
	enrollWithToken(t, st, srv, loginOnly, "", "enroll", "ryan")
	c := fidoClient{t: t, srv: srv, cookie: cookie}
	user := userIDOf(t, st, "ryan")
	ctx := context.Background()
	tok := recoveryStepUp(t, c, rk)

	repl := replacementVault(t, user)
	hs.before = func() {
		if err := st.SaveVaultConfig(ctx, repl); err != nil {
			t.Error(err)
		}
	}
	if code, body := c.deleteKey(credRowID(t, st, loginOnly), tok); code != http.StatusConflict {
		t.Fatalf("delete across a replaced Vault code=%d body=%s, want 409", code, body)
	}
	if _, err := st.GetWebAuthnCredentialByCredID(ctx, loginOnly.credIDB64()); err != nil {
		t.Fatal("key deleted through a grant for a replaced Vault")
	}
}

func (h *hookStore) DeleteVaultConfigIfOrphan(ctx context.Context, user string) (bool, error) {
	h.fire()
	return h.Store.DeleteVaultConfigIfOrphan(ctx, user)
}

// sessionClient signs user in with a fresh session cookie.
func sessionClient(t *testing.T, st *store.SQLiteStore, srv http.Handler, user string) fidoClient {
	t.Helper()
	raw, hash, _ := auth.GenerateToken()
	now := time.Now().UTC()
	if _, err := st.CreateAuthSession(context.Background(), model.AuthSession{
		TokenHash: hash, User: user, CreatedAt: now, ExpiresAt: now.Add(time.Hour), LastSeenAt: now,
	}); err != nil {
		t.Fatal(err)
	}
	return fidoClient{t: t, srv: srv, cookie: &http.Cookie{Name: "__Host-ratchet_session", Value: raw, Path: "/"}}
}

// effectiveVaultConfig drops an orphan Vault (no Vault key, no encrypted Pod)
// on reads. If a Vault slot is enabled or an encrypted Pod created after its
// Go-side check but before the drop, the drop must not happen: the store
// re-checks both in the same statement.
func TestOrphanVaultDropRechecksAtomically(t *testing.T) {
	for _, tc := range []struct {
		name  string
		race  func(t *testing.T, st *store.SQLiteStore, user, loginKeyID string)
		vault bool // has_unlock_factors afterwards
	}{
		{"vault slot enabled", func(t *testing.T, st *store.SQLiteStore, user, loginKeyID string) {
			if err := st.EnableWebAuthnCredentialVault(context.Background(), loginKeyID, user, "wrapped-slot", "salt", "pub-orphan"); err != nil {
				t.Error(err)
			}
		}, true},
		{"encrypted pod created", func(t *testing.T, st *store.SQLiteStore, user, _ string) {
			if _, err := st.CreatePod(context.Background(), model.Pod{
				OwnerUserID: user, CreatedBy: user, Slug: "secret", DisplayName: "Secret", Encrypted: true, AutoLockSeconds: 3600,
			}); err != nil {
				t.Error(err)
			}
		}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			st, hs, srv := newHookedFidoServer(t)
			ctx := context.Background()
			const user = "owner"
			login, err := st.CreateWebAuthnCredential(ctx, model.WebAuthnCredential{
				User: user, Name: "Login Key", CredentialIDB64: "cred-orphan-login", PublicKeyAlg: -7, PublicKeyB64: "pkix", CanLogin: true,
			})
			if err != nil {
				t.Fatal(err)
			}
			if err := st.SaveVaultConfig(ctx, model.VaultConfig{
				User: user, PublicKeyB64: "pub-orphan", PRFSaltB64: "salt", RecoverySaltB64: "rs", RecoveryWrappedKey: "rw",
			}); err != nil {
				t.Fatal(err)
			}
			c := sessionClient(t, st, srv, user)
			fired := false
			hs.before = func() {
				fired = true
				tc.race(t, st, user, login.ID)
			}
			c.me() // runs effectiveVaultConfig: orphan by its Go-side check
			if !fired {
				t.Fatal("the orphan drop was not attempted")
			}
			if vcfg, _ := st.GetVaultConfig(ctx, user); vcfg == nil {
				t.Fatal("Vault dropped although it gained a Vault key or an encrypted Pod before the drop")
			}
			if me := c.me(); !me.VaultInitialized || me.HasUnlockFactors != tc.vault {
				t.Fatalf("me after = %+v", me)
			}
		})
	}
}

// A real orphan is still dropped on read.
func TestOrphanVaultIsDroppedOnRead(t *testing.T) {
	st, _, srv := newHookedFidoServer(t)
	ctx := context.Background()
	if err := st.SaveVaultConfig(ctx, model.VaultConfig{
		User: "owner", PublicKeyB64: "pub-orphan", PRFSaltB64: "salt", RecoverySaltB64: "rs", RecoveryWrappedKey: "rw",
	}); err != nil {
		t.Fatal(err)
	}
	c := sessionClient(t, st, srv, "owner")
	if me := c.me(); me.VaultInitialized {
		t.Fatalf("orphan Vault reported: %+v", me)
	}
	if vcfg, _ := st.GetVaultConfig(ctx, "owner"); vcfg != nil {
		t.Fatalf("orphan Vault kept: %+v", vcfg)
	}
}
