package store

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/EnigmaCurry/ratchet/internal/model"
)

func addTestCred(t *testing.T, s *SQLiteStore, user, credID, wrapped string, canLogin bool) model.WebAuthnCredential {
	t.Helper()
	c, err := s.CreateWebAuthnCredential(context.Background(), model.WebAuthnCredential{
		User: user, CredentialIDB64: credID, PublicKeyAlg: -7, PublicKeyB64: "pk-" + credID,
		WrappedKey: wrapped, CanLogin: canLogin,
	})
	if err != nil {
		t.Fatal(err)
	}
	return c
}

func TestDeleteWebAuthnCredentialGuarded(t *testing.T) {
	s := newTestStore(t)
	ctx := context.Background()
	const user = "dora"
	if err := s.SaveVaultConfig(ctx, testVaultConfig(user, "1")); err != nil {
		t.Fatal(err)
	}
	vaultKey := addTestCred(t, s, user, "v", "wrapped", true)
	loginOnly := addTestCred(t, s, user, "l", "", true)
	pod, err := s.CreatePod(ctx, model.Pod{
		OwnerUserID: user, CreatedBy: user, Slug: "secret", DisplayName: "Secret", Encrypted: true, AutoLockSeconds: 3600,
	})
	if err != nil {
		t.Fatalf("CreatePod: %v", err)
	}

	if _, err := s.DeleteWebAuthnCredentialGuarded(ctx, "missing", user, false); !errors.Is(err, ErrNotFound) {
		t.Fatalf("missing: %v", err)
	}
	if _, err := s.DeleteWebAuthnCredentialGuarded(ctx, vaultKey.ID, "someone-else", false); !errors.Is(err, ErrNotFound) {
		t.Fatalf("other user's key: %v", err)
	}
	// Last Vault key with an encrypted Pod (a login-only key remains): refused.
	if _, err := s.DeleteWebAuthnCredentialGuarded(ctx, vaultKey.ID, user, false); !errors.Is(err, ErrLastVaultKey) {
		t.Fatalf("last vault key: %v", err)
	}
	// keepLastLogin: with two login keys the login-only one may go, and the Vault stays.
	dropped, err := s.DeleteWebAuthnCredentialGuarded(ctx, loginOnly.ID, user, true)
	if err != nil || dropped {
		t.Fatalf("delete login-only: dropped=%v err=%v", dropped, err)
	}
	// Now the Vault key is also the last login key.
	if err := s.DeletePod(ctx, pod.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := s.DeleteWebAuthnCredentialGuarded(ctx, vaultKey.ID, user, true); !errors.Is(err, ErrLastLoginKey) {
		t.Fatalf("last login key: %v", err)
	}
	// Without the login rule and without encrypted Pods, it goes and the Vault is dropped with it.
	dropped, err = s.DeleteWebAuthnCredentialGuarded(ctx, vaultKey.ID, user, false)
	if err != nil || !dropped {
		t.Fatalf("delete last vault key: dropped=%v err=%v", dropped, err)
	}
	if vcfg, _ := s.GetVaultConfig(ctx, user); vcfg != nil {
		t.Fatalf("vault kept: %+v", vcfg)
	}
}

// Writes bound to a Vault by its public key fail, changing nothing, once that
// Vault is no longer the user's (dropped, or dropped and re-created).
func TestVaultBoundCredentialWrites(t *testing.T) {
	s := newTestStore(t)
	ctx := context.Background()
	const user = "erin"
	cred := model.WebAuthnCredential{User: user, CredentialIDB64: "b", PublicKeyAlg: -7, PublicKeyB64: "pkb", WrappedKey: "w"}

	// No Vault at all.
	if _, err := s.CreateWebAuthnCredentialInVault(ctx, cred, "pub-1"); !errors.Is(err, ErrVaultChanged) {
		t.Fatalf("no vault: %v", err)
	}
	if err := s.SaveVaultConfig(ctx, testVaultConfig(user, "2")); err != nil {
		t.Fatal(err)
	}
	// Another Vault (pub-2) than the one the slot was wrapped for (pub-1).
	if _, err := s.CreateWebAuthnCredentialInVault(ctx, cred, "pub-1"); !errors.Is(err, ErrVaultChanged) {
		t.Fatalf("replaced vault: %v", err)
	}
	if creds, _ := s.ListWebAuthnCredentials(ctx, user); len(creds) != 0 {
		t.Fatalf("credential stored for a replaced vault: %+v", creds)
	}
	if _, err := s.CreateWebAuthnCredentialInVault(ctx, cred, "pub-2"); err != nil {
		t.Fatalf("current vault: %v", err)
	}

	login := addTestCred(t, s, user, "l", "", true)
	if err := s.EnableWebAuthnCredentialVault(ctx, login.ID, user, "w2", "salt-2", "pub-1"); !errors.Is(err, ErrVaultChanged) {
		t.Fatalf("enable for replaced vault: %v", err)
	}
	if err := s.EnableWebAuthnCredentialVault(ctx, "missing", user, "w2", "salt-2", "pub-2"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("enable missing: %v", err)
	}
	if err := s.EnableWebAuthnCredentialVault(ctx, login.ID, user, "w2", "salt-2", "pub-2"); err != nil {
		t.Fatalf("enable for current vault: %v", err)
	}
	if err := s.EnableWebAuthnCredentialVault(ctx, login.ID, user, "w3", "salt-2", "pub-2"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("enable twice: %v", err)
	}
}

// Recovery rotation writes only to the Vault whose key it wrapped.
func TestRotateVaultRecoveryKeyIsVaultBound(t *testing.T) {
	s := newTestStore(t)
	ctx := context.Background()
	const user = "fay"
	now := time.Now().UTC()
	if err := s.RotateVaultRecoveryKey(ctx, user, "pub-1", "rs-x", "rw-x", now); !errors.Is(err, ErrVaultChanged) {
		t.Fatalf("no vault: %v", err)
	}
	if v, _ := s.GetVaultConfig(ctx, user); v != nil {
		t.Fatalf("rotation created a vault: %+v", v)
	}
	if err := s.SaveVaultConfig(ctx, testVaultConfig(user, "2")); err != nil {
		t.Fatal(err)
	}
	if err := s.RotateVaultRecoveryKey(ctx, user, "pub-1", "rs-x", "rw-x", now); !errors.Is(err, ErrVaultChanged) {
		t.Fatalf("replaced vault: %v", err)
	}
	if v, _ := s.GetVaultConfig(ctx, user); v.RecoveryWrappedKey != "rw-2" || v.PublicKeyB64 != "pub-2" {
		t.Fatalf("replaced vault overwritten: %+v", v)
	}
	if err := s.RotateVaultRecoveryKey(ctx, user, "pub-2", "rs-y", "rw-y", now); err != nil {
		t.Fatal(err)
	}
	v, _ := s.GetVaultConfig(ctx, user)
	if v.RecoveryWrappedKey != "rw-y" || v.RecoverySaltB64 != "rs-y" || v.PublicKeyB64 != "pub-2" || v.PRFSaltB64 != "salt-2" || v.RecoveryRotatedAt == nil {
		t.Fatalf("rotation = %+v", v)
	}
}

// Only encrypted Pods keep the last Vault key: with just unencrypted Pods the
// last Vault key may go, and the Vault is dropped with it.
func TestGuardedDeleteIgnoresUnencryptedPods(t *testing.T) {
	s := newTestStore(t)
	ctx := context.Background()
	const user = "gus"
	if err := s.SaveVaultConfig(ctx, testVaultConfig(user, "1")); err != nil {
		t.Fatal(err)
	}
	k := addTestCred(t, s, user, "only", "wrapped", true)
	if _, err := s.CreatePod(ctx, model.Pod{OwnerUserID: user, CreatedBy: user, Slug: "plain", DisplayName: "Plain"}); err != nil {
		t.Fatalf("CreatePod: %v", err)
	}
	dropped, err := s.DeleteWebAuthnCredentialGuarded(ctx, k.ID, user, false)
	if err != nil || !dropped {
		t.Fatalf("delete last vault key with only unencrypted pods: dropped=%v err=%v", dropped, err)
	}
	if v, _ := s.GetVaultConfig(ctx, user); v != nil {
		t.Fatalf("vault kept: %+v", v)
	}
}

// Legacy unowned encrypted Pods are visible to active admins (as in
// ListPodsForUser), so they keep an admin's last Vault key; they do not keep a
// non-admin's.
func TestGuardedDeleteCountsAdminsUnownedEncryptedPods(t *testing.T) {
	s := newTestStore(t)
	ctx := context.Background()
	for _, u := range []model.User{
		{ID: "adm", Username: "adm", Role: model.UserRoleAdmin},
		{ID: "usr", Username: "usr", Role: model.UserRoleUser},
	} {
		if _, err := s.CreateUser(ctx, u); err != nil {
			t.Fatalf("CreateUser %s: %v", u.ID, err)
		}
		if err := s.SaveVaultConfig(ctx, testVaultConfig(u.ID, u.ID)); err != nil {
			t.Fatal(err)
		}
	}
	legacy, err := s.CreatePod(ctx, model.Pod{Slug: "legacy", DisplayName: "Legacy", Encrypted: true, AutoLockSeconds: 3600})
	if err != nil {
		t.Fatalf("CreatePod: %v", err)
	}
	if legacy.OwnerUserID != "" {
		t.Fatalf("legacy pod has an owner: %+v", legacy)
	}
	admKey := addTestCred(t, s, "adm", "adm-key", "wrapped", true)
	usrKey := addTestCred(t, s, "usr", "usr-key", "wrapped", true)

	if _, err := s.DeleteWebAuthnCredentialGuarded(ctx, admKey.ID, "adm", false); !errors.Is(err, ErrLastVaultKey) {
		t.Fatalf("admin's last vault key with a legacy encrypted pod: %v", err)
	}
	if dropped, err := s.DeleteWebAuthnCredentialGuarded(ctx, usrKey.ID, "usr", false); err != nil || !dropped {
		t.Fatalf("non-admin's last vault key: dropped=%v err=%v", dropped, err)
	}
}
