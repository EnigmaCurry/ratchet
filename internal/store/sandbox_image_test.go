package store

import (
	"context"
	"path/filepath"
	"testing"

	"github.com/EnigmaCurry/ratchet/internal/model"
)

func TestMigrateSandboxImagesOnce(t *testing.T) {
	path := filepath.Join(t.TempDir(), "ratchet.db")
	s, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	admin, err := s.EnsureUser(ctx, "u-admin", "admin", model.UserRoleAdmin)
	if err != nil {
		t.Fatal(err)
	}
	alice, err := s.EnsureUser(ctx, "u-alice", "alice", model.UserRoleUser)
	if err != nil {
		t.Fatal(err)
	}
	disabledAdmin, err := s.EnsureUser(ctx, "u-gone", "gone", model.UserRoleAdmin)
	if err != nil {
		t.Fatal(err)
	}
	disabledAdmin.Disabled = true
	if _, err := s.UpdateUserAdmin(ctx, disabledAdmin); err != nil {
		t.Fatal(err)
	}
	const op = "registry.local/ratchet-sandbox:v9"
	mk := func(owner, slug, img string) string {
		t.Helper()
		p, err := s.CreatePod(ctx, model.Pod{OwnerUserID: owner, CreatedBy: owner, Slug: slug, SandboxImage: img})
		if err != nil {
			t.Fatal(err)
		}
		return p.ID
	}
	ids := map[string]string{
		"op":        mk(alice.ID, "op", op),
		"builtin":   mk(alice.ID, "builtin", model.DefaultSandboxImage),
		"derived":   mk(alice.ID, "derived", "ratchet-pod-img-derived-0011aabb:latest"),
		"empty":     mk(alice.ID, "empty", ""),
		"admincust": mk(admin.ID, "admincust", "registry.example/tools:2"),
		"usercust":  mk(alice.ID, "usercust", "attacker/img:1"),
		"gonecust":  mk(disabledAdmin.ID, "gonecust", "other/img:3"),
	}

	// Simulate a database from before the column existed: drop it and reopen,
	// so Open adds it back (empty) before the migration runs.
	if _, err := s.db.Exec(`ALTER TABLE pods DROP COLUMN sandbox_image_set_by`); err != nil {
		t.Fatalf("drop column: %v", err)
	}
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	s, err = Open(path)
	if err != nil {
		t.Fatalf("reopen: %v", err)
	}
	t.Cleanup(func() { s.Close() })

	res, err := s.MigrateSandboxImages(ctx, op)
	if err != nil {
		t.Fatalf("migrate: %v", err)
	}
	if res.Defaulted != 3 || len(res.DefaultedPodIDs) != 3 || res.Approved != 1 || len(res.Quarantined) != 2 {
		t.Fatalf("migration result = %+v, want 3 defaulted, 1 approved, 2 quarantined", res)
	}
	want := map[string]struct{ image, setBy, status string }{
		"op":        {"", "", model.SandboxImageStatusDefault},
		"builtin":   {"", "", model.SandboxImageStatusDefault},
		"derived":   {"", "", model.SandboxImageStatusDefault},
		"empty":     {"", "", model.SandboxImageStatusDefault},
		"admincust": {"registry.example/tools:2", admin.ID, model.SandboxImageStatusApproved},
		"usercust":  {"attacker/img:1", "", model.SandboxImageStatusQuarantined},
		"gonecust":  {"other/img:3", "", model.SandboxImageStatusQuarantined},
	}
	for k, id := range ids {
		p, err := s.GetPod(ctx, id)
		if err != nil {
			t.Fatal(err)
		}
		w := want[k]
		if p.SandboxImage != w.image || p.SandboxImageSetBy != w.setBy || p.SandboxImageStatusFor(op) != w.status {
			t.Fatalf("%s: image=%q set_by=%q status=%q, want %+v", k, p.SandboxImage, p.SandboxImageSetBy, p.SandboxImageStatusFor(op), w)
		}
	}

	// Runs once: a Pod an admin later sets to the (then) operator image keeps it.
	if _, err := s.SetPodSandboxImage(ctx, ids["op"], op, admin.ID); err != nil {
		t.Fatal(err)
	}
	res, err = s.MigrateSandboxImages(ctx, op)
	if err != nil || res.Defaulted != 0 || res.Approved != 0 || len(res.Quarantined) != 0 {
		t.Fatalf("second migrate = %+v err=%v, want no-op", res, err)
	}
	if p, _ := s.GetPod(ctx, ids["op"]); p.SandboxImage != op {
		t.Fatalf("second migrate rewrote %q", p.SandboxImage)
	}
}

func TestUpdatePodKeepsSandboxImageSetterOnlyWhileImageUnchanged(t *testing.T) {
	s := newTestStore(t)
	ctx := context.Background()
	p, err := s.CreatePod(ctx, model.Pod{Slug: "box", SandboxImage: "registry.example/tools:2", SandboxImageSetBy: "u-admin"})
	if err != nil {
		t.Fatal(err)
	}
	if p.SandboxImageSetBy != "u-admin" {
		t.Fatalf("create set_by = %q", p.SandboxImageSetBy)
	}
	// Re-saving with the same image and no setter (e.g. a fetched row with
	// the field lost) keeps the approval.
	p.DisplayName = "Box 2"
	p.SandboxImageSetBy = ""
	p, err = s.UpdatePod(ctx, p)
	if err != nil {
		t.Fatal(err)
	}
	if p.SandboxImageSetBy != "u-admin" {
		t.Fatalf("re-save dropped setter: %q", p.SandboxImageSetBy)
	}
	// Changing the image without a setter leaves it unapproved.
	p.SandboxImage = "attacker/img:1"
	p.SandboxImageSetBy = ""
	p, err = s.UpdatePod(ctx, p)
	if err != nil {
		t.Fatal(err)
	}
	if p.SandboxImageSetBy != "" || p.SandboxImageStatusFor("") != model.SandboxImageStatusQuarantined {
		t.Fatalf("changed image kept old setter: %q", p.SandboxImageSetBy)
	}
	// SetPodSandboxImage approves in place.
	p, err = s.SetPodSandboxImage(ctx, p.ID, "attacker/img:1", "u-admin2")
	if err != nil {
		t.Fatal(err)
	}
	if p.SandboxImageSetBy != "u-admin2" || p.SandboxImageStatusFor("") != model.SandboxImageStatusApproved {
		t.Fatalf("approve: %q", p.SandboxImageSetBy)
	}
	if _, err := s.SetPodSandboxImage(ctx, "nope", "", ""); err == nil {
		t.Fatal("SetPodSandboxImage on a missing Pod should fail")
	}
}

func TestRecordMigrationMarker(t *testing.T) {
	s := newTestStore(t)
	ctx := context.Background()
	if done, err := s.HasMigration(ctx, MigrationDerivedPodImagesPurged); err != nil || done {
		t.Fatalf("fresh store: done=%v err=%v", done, err)
	}
	for i := 0; i < 2; i++ {
		if err := s.RecordMigration(ctx, MigrationDerivedPodImagesPurged); err != nil {
			t.Fatalf("record %d: %v", i, err)
		}
	}
	if done, err := s.HasMigration(ctx, MigrationDerivedPodImagesPurged); err != nil || !done {
		t.Fatalf("after record: done=%v err=%v", done, err)
	}
	if done, _ := s.HasMigration(ctx, "other"); done {
		t.Fatal("unrelated marker reported done")
	}
}
