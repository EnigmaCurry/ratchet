package store

import (
	"context"
	"errors"
	"path/filepath"
	"testing"
	"time"

	"github.com/EnigmaCurry/ratchet/internal/model"
)

func TestAuthSessionCRUDAndPrune(t *testing.T) {
	s := newTestStore(t)
	ctx := context.Background()
	now := time.Now().UTC()

	sess, err := s.CreateAuthSession(ctx, model.AuthSession{
		TokenHash:    "hash-1",
		User:         "owner",
		CredentialID: "cred-1",
		IP:           "1.2.3.4",
		CreatedAt:    now,
		ExpiresAt:    now.Add(time.Hour),
		LastSeenAt:   now,
	})
	if err != nil {
		t.Fatalf("CreateAuthSession: %v", err)
	}
	if sess.ID == "" {
		t.Fatal("expected generated session ID")
	}

	got, err := s.GetAuthSessionByTokenHash(ctx, "hash-1")
	if err != nil || got.ID != sess.ID || got.User != "owner" {
		t.Fatalf("GetAuthSessionByTokenHash = %+v %v", got, err)
	}

	if err := s.TouchAuthSession(ctx, sess.ID, now.Add(time.Minute)); err != nil {
		t.Fatalf("TouchAuthSession: %v", err)
	}
	got, _ = s.GetAuthSessionByTokenHash(ctx, "hash-1")
	if !got.LastSeenAt.After(now) {
		t.Fatalf("expected advanced last_seen_at, got %v", got.LastSeenAt)
	}

	if _, err := s.CreateAuthSession(ctx, model.AuthSession{
		TokenHash: "hash-2", User: "owner", ExpiresAt: now.Add(time.Hour), LastSeenAt: now,
	}); err != nil {
		t.Fatalf("CreateAuthSession 2: %v", err)
	}
	list, err := s.ListAuthSessions(ctx, "owner")
	if err != nil || len(list) != 2 {
		t.Fatalf("ListAuthSessions = %+v %v", list, err)
	}

	// Delete all but the current session.
	if err := s.DeleteOtherAuthSessions(ctx, "owner", sess.ID); err != nil {
		t.Fatalf("DeleteOtherAuthSessions: %v", err)
	}
	list, _ = s.ListAuthSessions(ctx, "owner")
	if len(list) != 1 || list[0].ID != sess.ID {
		t.Fatalf("after delete-others = %+v", list)
	}

	// Expired sessions are pruned.
	if _, err := s.CreateAuthSession(ctx, model.AuthSession{
		TokenHash: "hash-3", User: "owner", ExpiresAt: now.Add(-time.Minute), LastSeenAt: now.Add(-time.Minute),
	}); err != nil {
		t.Fatalf("CreateAuthSession expired: %v", err)
	}
	n, err := s.PruneExpiredAuthSessions(ctx)
	if err != nil {
		t.Fatalf("PruneExpiredAuthSessions: %v", err)
	}
	if n != 1 {
		t.Fatalf("pruned = %d, want 1", n)
	}
	if _, err := s.GetAuthSessionByTokenHash(ctx, "hash-3"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("expired session should be gone, got %v", err)
	}

	// Delete all.
	if err := s.DeleteAllAuthSessions(ctx, "owner"); err != nil {
		t.Fatalf("DeleteAllAuthSessions: %v", err)
	}
	list, _ = s.ListAuthSessions(ctx, "owner")
	if len(list) != 0 {
		t.Fatalf("expected empty list, got %+v", list)
	}
	if err := s.DeleteAuthSession(ctx, "nope", "owner"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("DeleteAuthSession missing should be ErrNotFound, got %v", err)
	}
}

func TestBootstrapTokenSingleUse(t *testing.T) {
	s := newTestStore(t)
	ctx := context.Background()
	now := time.Now().UTC()

	tok, err := s.CreateBootstrapToken(ctx, model.AuthBootstrapToken{
		TokenHash: "btok-1", User: "owner", Purpose: "bootstrap", ExpiresAt: now.Add(time.Hour),
	})
	if err != nil {
		t.Fatalf("CreateBootstrapToken: %v", err)
	}
	if tok.ID == "" {
		t.Fatal("expected generated token ID")
	}

	got, err := s.GetBootstrapTokenByHash(ctx, "btok-1")
	if err != nil || got.ConsumedAt != nil {
		t.Fatalf("GetBootstrapTokenByHash = %+v %v", got, err)
	}

	consumed, err := s.ConsumeBootstrapToken(ctx, "btok-1", now.Add(time.Second))
	if err != nil {
		t.Fatalf("first ConsumeBootstrapToken: %v", err)
	}
	if consumed.ConsumedAt == nil {
		t.Fatal("expected consumed_at set")
	}

	// Strictly single-use: the second consume fails even concurrently.
	if _, err := s.ConsumeBootstrapToken(ctx, "btok-1", now.Add(time.Second)); !errors.Is(err, ErrNotFound) {
		t.Fatalf("second consume = %v, want ErrNotFound", err)
	}

	// Expired token cannot be consumed.
	if _, err := s.CreateBootstrapToken(ctx, model.AuthBootstrapToken{
		TokenHash: "btok-2", User: "owner", ExpiresAt: now.Add(-time.Minute),
	}); err != nil {
		t.Fatalf("CreateBootstrapToken expired: %v", err)
	}
	if _, err := s.ConsumeBootstrapToken(ctx, "btok-2", now); !errors.Is(err, ErrNotFound) {
		t.Fatalf("expired consume = %v, want ErrNotFound", err)
	}
}

func TestCanLoginQueries(t *testing.T) {
	s := newTestStore(t)
	ctx := context.Background()

	cred, err := s.CreateWebAuthnCredential(ctx, model.WebAuthnCredential{
		User: "owner", Name: "Login Passkey", CredentialIDB64: "cred-login-1",
		PublicKeyAlg: -7, PublicKeyB64: "pkix", CanLogin: true,
	})
	if err != nil {
		t.Fatalf("CreateWebAuthnCredential login: %v", err)
	}
	if !cred.CanLogin {
		t.Fatal("expected can_login persisted")
	}
	if _, err := s.CreateWebAuthnCredential(ctx, model.WebAuthnCredential{
		User: "owner", Name: "Vault Key", CredentialIDB64: "cred-vault-1",
		PublicKeyAlg: -7, PublicKeyB64: "pkix2", WrappedKey: "wrapped", CanLogin: false,
	}); err != nil {
		t.Fatalf("CreateWebAuthnCredential vault: %v", err)
	}

	if n, err := s.CountLoginCredentials(ctx); err != nil || n != 1 {
		t.Fatalf("CountLoginCredentials = %d, %v", n, err)
	}
	if owner, err := s.GetLoginOwnerUser(ctx); err != nil || owner != "owner" {
		t.Fatalf("GetLoginOwnerUser = %q, %v", owner, err)
	}
	list, err := s.ListLoginCredentials(ctx)
	if err != nil || len(list) != 1 || list[0].CredentialIDB64 != "cred-login-1" || !list[0].CanLogin {
		t.Fatalf("ListLoginCredentials = %+v, %v", list, err)
	}

	if err := s.SetWebAuthnCredentialCanLogin(ctx, cred.ID, false); err != nil {
		t.Fatalf("SetWebAuthnCredentialCanLogin(false): %v", err)
	}
	if n, _ := s.CountLoginCredentials(ctx); n != 0 {
		t.Fatalf("after toggle off count = %d", n)
	}
	if err := s.SetWebAuthnCredentialCanLogin(ctx, cred.ID, true); err != nil {
		t.Fatalf("SetWebAuthnCredentialCanLogin(true): %v", err)
	}
	if n, _ := s.CountLoginCredentials(ctx); n != 1 {
		t.Fatalf("after toggle on count = %d", n)
	}
}

func TestCanLoginMigrationIdempotent(t *testing.T) {
	path := filepath.Join(t.TempDir(), "ratchet.db")
	s, err := Open(path)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	ctx := context.Background()
	if _, err := s.CreateWebAuthnCredential(ctx, model.WebAuthnCredential{
		User: "owner", Name: "Login Passkey", CredentialIDB64: "cred-login-mig",
		PublicKeyAlg: -7, PublicKeyB64: "pkix", CanLogin: true,
	}); err != nil {
		t.Fatalf("CreateWebAuthnCredential: %v", err)
	}
	if err := s.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}

	// Reopening re-runs the idempotent migration.
	s2, err := Open(path)
	if err != nil {
		t.Fatalf("reopen: %v", err)
	}
	defer s2.Close()
	list, err := s2.ListLoginCredentials(ctx)
	if err != nil || len(list) != 1 || !list[0].CanLogin {
		t.Fatalf("after reopen ListLoginCredentials = %+v, %v", list, err)
	}
}
