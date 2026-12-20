package store

import (
	"context"
	"errors"
	"testing"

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
