package store

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"testing"

	"github.com/EnigmaCurry/ratchet/internal/model"
)

func testVaultConfig(user, tag string) model.VaultConfig {
	return model.VaultConfig{
		User: user, PublicKeyB64: "pub-" + tag, PRFSaltB64: "salt-" + tag,
		RecoverySaltB64: "rs-" + tag, RecoveryWrappedKey: "rw-" + tag,
	}
}

// Concurrent first-key enrollments for the same user: exactly one creates the
// Vault (with its credential); every other one gets ErrVaultExists and stores
// nothing, so the winner's vault_config is never overwritten.
func TestCreateVaultWithCredentialConcurrentFirstKey(t *testing.T) {
	s := newTestStore(t)
	ctx := context.Background()
	const n = 16
	var wg sync.WaitGroup
	start := make(chan struct{})
	errs := make([]error, n)
	for i := 0; i < n; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			<-start
			tag := fmt.Sprint(i)
			_, errs[i] = s.CreateVaultWithCredential(ctx, testVaultConfig("alice", tag), model.WebAuthnCredential{
				User: "alice", Name: "Key " + tag, CredentialIDB64: "cred-" + tag,
				PublicKeyAlg: -7, PublicKeyB64: "pk-" + tag, PRFSaltB64: "salt-" + tag,
				WrappedKey: "wrapped-" + tag, CanLogin: true,
			})
		}(i)
	}
	close(start)
	wg.Wait()

	winner := -1
	for i, err := range errs {
		switch {
		case err == nil:
			if winner >= 0 {
				t.Fatalf("both %d and %d created the Vault", winner, i)
			}
			winner = i
		case errors.Is(err, ErrVaultExists):
		default:
			t.Fatalf("enrollment %d: unexpected error %v", i, err)
		}
	}
	if winner < 0 {
		t.Fatal("no enrollment created the Vault")
	}
	vcfg, err := s.GetVaultConfig(ctx, "alice")
	if err != nil || vcfg == nil {
		t.Fatalf("GetVaultConfig: %v %v", vcfg, err)
	}
	if want := testVaultConfig("alice", fmt.Sprint(winner)); vcfg.PublicKeyB64 != want.PublicKeyB64 || vcfg.RecoveryWrappedKey != want.RecoveryWrappedKey {
		t.Fatalf("vault_config = %+v, want the winner's (%d)", vcfg, winner)
	}
	creds, err := s.ListWebAuthnCredentials(ctx, "alice")
	if err != nil {
		t.Fatal(err)
	}
	if len(creds) != 1 || creds[0].CredentialIDB64 != fmt.Sprint("cred-", winner) {
		t.Fatalf("credentials = %+v, want only the winner's", creds)
	}
}

func TestCreateVaultWithCredentialRollsBackOnCredentialError(t *testing.T) {
	s := newTestStore(t)
	ctx := context.Background()
	if _, err := s.CreateWebAuthnCredential(ctx, model.WebAuthnCredential{
		User: "bob", CredentialIDB64: "dup", PublicKeyAlg: -7, PublicKeyB64: "pk", CanLogin: true,
	}); err != nil {
		t.Fatal(err)
	}
	// Same credential id again: the insert fails, and the Vault must not be left behind.
	if _, err := s.CreateVaultWithCredential(ctx, testVaultConfig("bob", "x"), model.WebAuthnCredential{
		User: "bob", CredentialIDB64: "dup", PublicKeyAlg: -7, PublicKeyB64: "pk", WrappedKey: "w",
	}); err == nil {
		t.Fatal("duplicate credential accepted")
	}
	if vcfg, _ := s.GetVaultConfig(ctx, "bob"); vcfg != nil {
		t.Fatalf("vault_config left behind: %+v", vcfg)
	}
}

func TestCreateVaultForCredential(t *testing.T) {
	s := newTestStore(t)
	ctx := context.Background()
	a, err := s.CreateWebAuthnCredential(ctx, model.WebAuthnCredential{
		User: "carol", CredentialIDB64: "a", PublicKeyAlg: -7, PublicKeyB64: "pka", CanLogin: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	b, err := s.CreateWebAuthnCredential(ctx, model.WebAuthnCredential{
		User: "carol", CredentialIDB64: "b", PublicKeyAlg: -7, PublicKeyB64: "pkb", CanLogin: true,
	})
	if err != nil {
		t.Fatal(err)
	}

	// Unknown credential: nothing is created.
	if err := s.CreateVaultForCredential(ctx, testVaultConfig("carol", "0"), "nope", "w0", "salt-0"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("unknown credential err = %v, want ErrNotFound", err)
	}
	if vcfg, _ := s.GetVaultConfig(ctx, "carol"); vcfg != nil {
		t.Fatalf("vault_config created for an unknown credential: %+v", vcfg)
	}

	if err := s.CreateVaultForCredential(ctx, testVaultConfig("carol", "1"), a.ID, "w1", "salt-1"); err != nil {
		t.Fatal(err)
	}
	// A second first-key init (e.g. a concurrent enable-vault on key b) loses.
	if err := s.CreateVaultForCredential(ctx, testVaultConfig("carol", "2"), b.ID, "w2", "salt-2"); !errors.Is(err, ErrVaultExists) {
		t.Fatalf("second init err = %v, want ErrVaultExists", err)
	}
	vcfg, _ := s.GetVaultConfig(ctx, "carol")
	if vcfg == nil || vcfg.PublicKeyB64 != "pub-1" {
		t.Fatalf("vault_config = %+v, want the first init's", vcfg)
	}
	creds, _ := s.ListWebAuthnCredentials(ctx, "carol")
	for _, c := range creds {
		switch c.ID {
		case a.ID:
			if c.WrappedKey != "w1" || c.PRFSaltB64 != "salt-1" {
				t.Fatalf("key a = %+v", c)
			}
		case b.ID:
			if c.WrappedKey != "" {
				t.Fatalf("key b got a slot from the losing init: %+v", c)
			}
		}
	}
}
