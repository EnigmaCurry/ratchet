package store

import (
	"context"
	"path/filepath"
	"testing"
	"time"

	"github.com/EnigmaCurry/ratchet/internal/model"
)

func TestUsersAndPodMembersMultiTenant(t *testing.T) {
	st, err := Open(filepath.Join(t.TempDir(), "mt.db"))
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer st.Close()
	ctx := context.Background()

	// 1. Create admin + regular user; verify unique normalized username and immutable ID.
	admin, err := st.CreateUser(ctx, model.User{
		Username: "Alice", DisplayName: "Alice Admin", Role: model.UserRoleAdmin,
		MaxPods: 10, MaxRunningPods: 3, MaxTotalCPUs: 4.0, MaxTotalMemoryMB: 4096,
	})
	if err != nil {
		t.Fatalf("CreateUser admin: %v", err)
	}
	if admin.Username != "alice" || !admin.IsAdmin() || admin.MaxPods != 10 {
		t.Fatalf("unexpected admin: %+v", admin)
	}
	if _, err := st.CreateUser(ctx, model.User{Username: "ALICE"}); err == nil {
		t.Fatalf("expected duplicate username error")
	}

	bob, err := st.CreateUser(ctx, model.User{Username: "bob", Role: model.UserRoleUser, MaxPods: 2})
	if err != nil {
		t.Fatalf("CreateUser bob: %v", err)
	}
	if bob.IsAdmin() {
		t.Fatalf("bob should not be admin")
	}

	// Self-service profile customization keeps immutable ID intact.
	bob2, err := st.UpdateUserProfile(ctx, bob.ID, "bobby", "Bob Builder", "bob@example.com")
	if err != nil {
		t.Fatalf("UpdateUserProfile: %v", err)
	}
	if bob2.ID != bob.ID || bob2.Username != "bobby" || bob2.DisplayName != "Bob Builder" || bob2.Email != "bob@example.com" {
		t.Fatalf("unexpected updated bob: %+v", bob2)
	}

	// 2. Both Alice and Bob can create a Pod with the SAME slug "webapp"!
	pAlice, err := st.CreatePod(ctx, model.Pod{Slug: "webapp", DisplayName: "Alice Web", OwnerUserID: admin.ID})
	if err != nil {
		t.Fatalf("CreatePod alice: %v", err)
	}
	pBob, err := st.CreatePod(ctx, model.Pod{Slug: "webapp", DisplayName: "Bob Web", OwnerUserID: bob.ID})
	if err != nil {
		t.Fatalf("CreatePod bob same slug: %v", err)
	}
	if pAlice.ID == pBob.ID {
		t.Fatalf("expected distinct Pod IDs")
	}
	// Duplicate slug for the same owner is still rejected.
	if _, err := st.CreatePod(ctx, model.Pod{Slug: "webapp", OwnerUserID: admin.ID}); err == nil {
		t.Fatalf("expected duplicate slug error for same owner")
	}

	// 3. Tenant-scoped Pod queries & pod_members ACL checks.
	alicePods, err := st.ListPodsForUser(ctx, admin.ID)
	if err != nil || len(alicePods) != 1 || alicePods[0].ID != pAlice.ID {
		t.Fatalf("ListPodsForUser alice = %+v, err=%v", alicePods, err)
	}
	bobPods, err := st.ListPodsForUser(ctx, bob.ID)
	if err != nil || len(bobPods) != 1 || bobPods[0].ID != pBob.ID {
		t.Fatalf("ListPodsForUser bob = %+v, err=%v", bobPods, err)
	}

	if ok, _ := st.CheckPodAccess(ctx, admin.ID, pBob.ID, model.PodRoleViewer); ok {
		t.Fatalf("alice must not have access to bob's pod by default")
	}
	if ok, _ := st.CheckPodAccess(ctx, bob.ID, pBob.ID, model.PodRoleOwner); !ok {
		t.Fatalf("bob must have owner access to own pod")
	}

	// 4. Future multi-user pod_members role hierarchy check.
	if err := st.SetPodMember(ctx, pBob.ID, admin.ID, model.PodRoleViewer); err != nil {
		t.Fatalf("SetPodMember: %v", err)
	}
	if ok, _ := st.CheckPodAccess(ctx, admin.ID, pBob.ID, model.PodRoleViewer); !ok {
		t.Fatalf("expected viewer access")
	}
	if ok, _ := st.CheckPodAccess(ctx, admin.ID, pBob.ID, model.PodRoleEditor); ok {
		t.Fatalf("viewer must not satisfy editor access")
	}
	if err := st.RemovePodMember(ctx, pBob.ID, admin.ID); err != nil {
		t.Fatalf("RemovePodMember: %v", err)
	}

	// 5. Invite token metadata round-trip + pending list + delete.
	tok, err := st.CreateBootstrapToken(ctx, model.AuthBootstrapToken{
		TokenHash:        "hash-invite-1",
		User:             "carol",
		Purpose:          "invite",
		Role:             model.UserRoleUser,
		InvitedBy:        admin.ID,
		MaxPods:          5,
		MaxRunningPods:   2,
		MaxTotalCPUs:     2.5,
		MaxTotalMemoryMB: 2048,
		ExpiresAt:        time.Now().UTC().Add(time.Hour),
	})
	if err != nil {
		t.Fatalf("CreateBootstrapToken invite: %v", err)
	}
	pending, err := st.ListPendingBootstrapTokens(ctx, time.Now().UTC())
	if err != nil || len(pending) != 1 || pending[0].ID != tok.ID || pending[0].MaxPods != 5 || pending[0].InvitedBy != admin.ID {
		t.Fatalf("ListPendingBootstrapTokens = %+v, err=%v", pending, err)
	}
	if err := st.DeleteBootstrapToken(ctx, tok.ID); err != nil {
		t.Fatalf("DeleteBootstrapToken: %v", err)
	}
}

func TestReleaseBootstrapToken(t *testing.T) {
	st, err := Open(filepath.Join(t.TempDir(), "ratchet.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	ctx := context.Background()
	now := time.Now().UTC()
	if _, err := st.CreateBootstrapToken(ctx, model.AuthBootstrapToken{
		TokenHash: "h1", User: "", Purpose: "invite", CreatedAt: now, ExpiresAt: now.Add(time.Hour),
	}); err != nil {
		t.Fatal(err)
	}
	tok, err := st.ConsumeBootstrapToken(ctx, "h1", now)
	if err != nil || tok.ConsumedAt == nil {
		t.Fatalf("consume: %+v %v", tok, err)
	}
	// Only the recorded consumption can be released.
	if err := st.ReleaseBootstrapToken(ctx, "h1", tok.ConsumedAt.Add(time.Second)); err == nil {
		t.Fatal("released a consumption with the wrong timestamp")
	}
	if err := st.ReleaseBootstrapToken(ctx, "h1", *tok.ConsumedAt); err != nil {
		t.Fatalf("release: %v", err)
	}
	if _, err := st.ConsumeBootstrapToken(ctx, "h1", now.Add(time.Second)); err != nil {
		t.Fatalf("consume after release: %v", err)
	}
}
