package main

import (
	"context"
	"path/filepath"
	"strings"
	"testing"

	"github.com/EnigmaCurry/ratchet/internal/model"
	"github.com/EnigmaCurry/ratchet/internal/store"
)

func TestResolveBootstrapTarget(t *testing.T) {
	ctx := context.Background()
	st, err := store.Open(filepath.Join(t.TempDir(), "ratchet.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()

	// No passkey yet: a first-run token whose user is only a suggested name.
	purpose, user, _, err := resolveBootstrapTarget(ctx, st, "", false, "owner")
	if err != nil || purpose != "bootstrap" || user != "owner" {
		t.Fatalf("empty instance: %q %q %v", purpose, user, err)
	}

	addKey := func(userID, credID string) {
		t.Helper()
		if _, err := st.CreateWebAuthnCredential(ctx, model.WebAuthnCredential{
			User: userID, Name: "Key", CredentialIDB64: credID, PublicKeyAlg: -7, PublicKeyB64: "pkix", CanLogin: true,
		}); err != nil {
			t.Fatal(err)
		}
	}

	// Legacy database: passkeys but no users table rows yet.
	addKey("ryan", "cred-ryan")
	if purpose, user, _, err := resolveBootstrapTarget(ctx, st, "", false, "owner"); err != nil || purpose != "enroll" || user != "ryan" {
		t.Fatalf("legacy default: %q %q %v", purpose, user, err)
	}
	if purpose, user, _, err := resolveBootstrapTarget(ctx, st, "ryan", true, "owner"); err != nil || purpose != "enroll" || user != "ryan" {
		t.Fatalf("legacy explicit owner: %q %q %v", purpose, user, err)
	}
	if _, _, _, err := resolveBootstrapTarget(ctx, st, "alice", true, "owner"); err == nil {
		t.Fatal("legacy explicit unknown name must fail, not fall back to the owner")
	}

	// Multi-user: admin ryan (id ryan), user bob (opaque id).
	if _, err := st.EnsureUser(ctx, "ryan", "ryan", model.UserRoleAdmin); err != nil {
		t.Fatal(err)
	}
	if _, err := st.CreateUser(ctx, model.User{ID: "u-bob", Username: "bob", Role: model.UserRoleUser}); err != nil {
		t.Fatal(err)
	}
	addKey("u-bob", "cred-bob")

	if _, user, _, err := resolveBootstrapTarget(ctx, st, "", false, "owner"); err != nil || user != "ryan" {
		t.Fatalf("default must target the first active admin: %q %v", user, err)
	}
	if _, user, label, err := resolveBootstrapTarget(ctx, st, "bob", true, "owner"); err != nil || user != "u-bob" || !strings.Contains(label, "bob") {
		t.Fatalf("explicit username: %q %q %v", user, label, err)
	}
	if _, user, _, err := resolveBootstrapTarget(ctx, st, "u-bob", true, "owner"); err != nil || user != "u-bob" {
		t.Fatalf("explicit user ID: %q %v", user, err)
	}
	// The original bug: an unknown explicit name minted an admin recovery token.
	_, user, _, err = resolveBootstrapTarget(ctx, st, "alcie", true, "owner")
	if err == nil || !strings.Contains(err.Error(), "no account named") {
		t.Fatalf("unknown explicit name: user=%q err=%v, want an error", user, err)
	}

	// Disabled accounts are refused.
	bob, _ := st.GetUser(ctx, "u-bob")
	bob.Disabled = true
	if _, err := st.UpdateUserAdmin(ctx, bob); err != nil {
		t.Fatal(err)
	}
	if _, _, _, err := resolveBootstrapTarget(ctx, st, "bob", true, "owner"); err == nil {
		t.Fatal("disabled account must be refused")
	}
}
