package store

import (
	"context"
	"testing"
	"time"

	"github.com/EnigmaCurry/ratchet/internal/model"
)

func TestSSHPairCodeSingleUseAndExpiry(t *testing.T) {
	s := newTestStore(t)
	ctx := context.Background()
	now := time.Now().UTC()

	code := model.SSHPairCode{
		CodeHash:  "ssh-hash-1",
		UserID:    "ryan@rymcg.tech",
		Label:     "macbook",
		ExpiresAt: now.Add(5 * time.Minute),
		CreatedAt: now,
	}
	created, err := s.CreateSSHPairCode(ctx, code)
	if err != nil {
		t.Fatalf("CreateSSHPairCode: %v", err)
	}
	if created.CodeHash != code.CodeHash || created.UserID != code.UserID || created.Label != code.Label {
		t.Fatalf("unexpected created pair code: %+v", created)
	}

	got, err := s.ConsumeSSHPairCode(ctx, code.CodeHash, now.Add(time.Minute))
	if err != nil {
		t.Fatalf("ConsumeSSHPairCode: %v", err)
	}
	if got.UserID != code.UserID || got.Label != code.Label {
		t.Fatalf("unexpected consumed pair code: %+v", got)
	}

	// Second consume must fail (single use).
	if _, err := s.ConsumeSSHPairCode(ctx, code.CodeHash, now.Add(time.Minute)); err != ErrNotFound {
		t.Fatalf("expected ErrNotFound on second consume, got %v", err)
	}

	// Expired code is rejected even without a prior consume.
	expired := model.SSHPairCode{
		CodeHash:  "ssh-hash-expired",
		UserID:    "ryan@rymcg.tech",
		ExpiresAt: now.Add(-time.Second),
		CreatedAt: now,
	}
	if _, err := s.CreateSSHPairCode(ctx, expired); err != nil {
		t.Fatalf("CreateSSHPairCode(expired): %v", err)
	}
	if _, err := s.ConsumeSSHPairCode(ctx, expired.CodeHash, now); err != ErrNotFound {
		t.Fatalf("expected ErrNotFound for expired code, got %v", err)
	}
}

func TestSSHClientCRUDTouchAndDelete(t *testing.T) {
	s := newTestStore(t)
	ctx := context.Background()

	c, err := s.CreateSSHClient(ctx, model.SSHClient{
		ID:         "ssh-client-1",
		UserID:     "ryan@rymcg.tech",
		Name:       "MacBook",
		SecretHash: "hash-of-secret",
	})
	if err != nil {
		t.Fatalf("CreateSSHClient: %v", err)
	}
	if c.CreatedAt.IsZero() || c.UpdatedAt.IsZero() || c.LastUsedAt != nil {
		t.Fatalf("unexpected created client: %+v", c)
	}

	got, err := s.GetSSHClient(ctx, "ssh-client-1")
	if err != nil {
		t.Fatalf("GetSSHClient: %v", err)
	}
	if got.SecretHash != "hash-of-secret" || got.Status != model.SSHClientStatusActive {
		t.Fatalf("unexpected client fields: %+v", got)
	}

	// Other user's client must not appear.
	if _, err := s.CreateSSHClient(ctx, model.SSHClient{
		ID:         "ssh-client-2",
		UserID:     "other@example.com",
		Name:       "Other",
		SecretHash: "x",
	}); err != nil {
		t.Fatalf("CreateSSHClient(other): %v", err)
	}
	byUser, err := s.ListSSHClientsByUser(ctx, "ryan@rymcg.tech")
	if err != nil {
		t.Fatalf("ListSSHClientsByUser: %v", err)
	}
	if len(byUser) != 1 || byUser[0].ID != "ssh-client-1" {
		t.Fatalf("expected only client 1, got %+v", byUser)
	}

	used := time.Now().UTC().Add(-time.Minute)
	if err := s.TouchSSHClient(ctx, "ssh-client-1", used); err != nil {
		t.Fatalf("TouchSSHClient: %v", err)
	}
	got, err = s.GetSSHClient(ctx, "ssh-client-1")
	if err != nil {
		t.Fatalf("GetSSHClient after touch: %v", err)
	}
	if got.LastUsedAt == nil || !got.LastUsedAt.Truncate(time.Second).Equal(used.Truncate(time.Second)) {
		t.Fatalf("unexpected last_used_at: %v (want %v)", got.LastUsedAt, used)
	}

	if err := s.DeleteSSHClient(ctx, "ssh-client-1"); err != nil {
		t.Fatalf("DeleteSSHClient: %v", err)
	}
	if _, err := s.GetSSHClient(ctx, "ssh-client-1"); err != ErrNotFound {
		t.Fatalf("expected ErrNotFound after delete, got %v", err)
	}
	if err := s.DeleteSSHClient(ctx, "ssh-client-1"); err != ErrNotFound {
		t.Fatalf("expected ErrNotFound on second delete, got %v", err)
	}
}

func TestSSHAuthorizedKeyCRUDAndFingerprintLookup(t *testing.T) {
	s := newTestStore(t)
	ctx := context.Background()

	k, err := s.CreateSSHAuthorizedKey(ctx, model.SSHAuthorizedKey{
		ID:          "ssh-key-1",
		UserID:      "ryan@rymcg.tech",
		Name:        "MacBook",
		PublicKey:   "ssh-ed25519 AAAA test",
		Fingerprint: "SHA256:fp1",
	})
	if err != nil {
		t.Fatalf("CreateSSHAuthorizedKey: %v", err)
	}
	if k.CreatedAt.IsZero() {
		t.Fatalf("expected created_at on key: %+v", k)
	}

	if _, err := s.GetSSHAuthorizedKey(ctx, "ssh-key-1"); err != nil {
		t.Fatalf("GetSSHAuthorizedKey: %v", err)
	}
	if _, err := s.GetSSHAuthorizedKeyByFingerprint(ctx, "ryan@rymcg.tech", "SHA256:fp1"); err != nil {
		t.Fatalf("GetSSHAuthorizedKeyByFingerprint: %v", err)
	}
	if _, err := s.GetSSHAuthorizedKeyByFingerprint(ctx, "ryan@rymcg.tech", "SHA256:missing"); err != ErrNotFound {
		t.Fatalf("expected ErrNotFound for unknown fingerprint, got %v", err)
	}

	keys, err := s.ListSSHAuthorizedKeys(ctx, "ryan@rymcg.tech")
	if err != nil {
		t.Fatalf("ListSSHAuthorizedKeys: %v", err)
	}
	if len(keys) != 1 || keys[0].ID != "ssh-key-1" {
		t.Fatalf("unexpected keys: %+v", keys)
	}

	if err := s.DeleteSSHAuthorizedKey(ctx, "ssh-key-1"); err != nil {
		t.Fatalf("DeleteSSHAuthorizedKey: %v", err)
	}
	if _, err := s.GetSSHAuthorizedKey(ctx, "ssh-key-1"); err != ErrNotFound {
		t.Fatalf("expected ErrNotFound after delete, got %v", err)
	}
}

func TestPodSSHEnabledAndSlugOrID(t *testing.T) {
	s := newTestStore(t)
	ctx := context.Background()

	p, err := s.CreatePod(ctx, model.Pod{Slug: "ssh-pod", DisplayName: "ssh-pod", SSHEnabled: true})
	if err != nil {
		t.Fatalf("CreatePod: %v", err)
	}
	if !p.SSHEnabled {
		t.Fatalf("expected ssh_enabled true, got %+v", p)
	}

	bySlug, err := s.GetPodBySlugOrID(ctx, "ssh-pod")
	if err != nil || bySlug.ID != p.ID {
		t.Fatalf("GetPodBySlugOrID(slug): %v %+v", err, bySlug)
	}
	byID, err := s.GetPodBySlugOrID(ctx, p.ID)
	if err != nil || byID.ID != p.ID {
		t.Fatalf("GetPodBySlugOrID(id): %v %+v", err, byID)
	}
	if !byID.SSHEnabled {
		t.Fatalf("expected ssh_enabled true via ID lookup, got %+v", byID)
	}

	// Update toggles ssh_enabled off.
	p.SSHEnabled = false
	updated, err := s.UpdatePod(ctx, p)
	if err != nil {
		t.Fatalf("UpdatePod: %v", err)
	}
	if updated.SSHEnabled {
		t.Fatalf("expected ssh_enabled false after update, got %+v", updated)
	}
}
