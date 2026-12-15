package store

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/EnigmaCurry/ratchet/internal/model"
	"github.com/EnigmaCurry/ratchet/internal/vault"
)

func TestPreviewBookmarksCRUD(t *testing.T) {
	s := newTestStore(t)
	ctx := context.Background()
	a := mustCreatePod(t, s, "alpha")
	b := mustCreatePod(t, s, "beta")

	first, err := s.CreatePreviewBookmark(ctx, model.PreviewBookmark{PodID: a.ID, Name: "App", Port: 3000, Path: "/"})
	if err != nil {
		t.Fatalf("create: %v", err)
	}
	second, err := s.CreatePreviewBookmark(ctx, model.PreviewBookmark{PodID: a.ID, Name: "Docs", Port: 8000, Path: "/docs/?q=1"})
	if err != nil {
		t.Fatalf("create second: %v", err)
	}
	if _, err := s.CreatePreviewBookmark(ctx, model.PreviewBookmark{PodID: b.ID, Name: "Other", Port: 5000, Path: "/"}); err != nil {
		t.Fatalf("create in beta: %v", err)
	}
	if first.ID == "" || first.ID == second.ID || first.CreatedAt.IsZero() || second.SortOrder <= first.SortOrder {
		t.Fatalf("created = %+v, %+v", first, second)
	}

	list, err := s.ListPreviewBookmarks(ctx, a.ID)
	if err != nil {
		t.Fatalf("list: %v", err)
	}
	if len(list) != 2 || list[0].Name != "App" || list[1].Name != "Docs" || list[1].Port != 8000 || list[1].Path != "/docs/?q=1" {
		t.Fatalf("list = %+v", list)
	}

	// A bookmark is only reachable through its own Pod.
	if err := s.UpdatePreviewBookmark(ctx, model.PreviewBookmark{ID: first.ID, PodID: b.ID, Name: "x", Port: 1, Path: "/"}); !errors.Is(err, ErrNotFound) {
		t.Fatalf("update through another pod: %v, want ErrNotFound", err)
	}
	if err := s.DeletePreviewBookmark(ctx, b.ID, first.ID); !errors.Is(err, ErrNotFound) {
		t.Fatalf("delete through another pod: %v, want ErrNotFound", err)
	}

	if err := s.UpdatePreviewBookmark(ctx, model.PreviewBookmark{ID: first.ID, PodID: a.ID, Name: "App v2", Port: 3001, Path: "/v2"}); err != nil {
		t.Fatalf("update: %v", err)
	}
	if err := s.DeletePreviewBookmark(ctx, a.ID, second.ID); err != nil {
		t.Fatalf("delete: %v", err)
	}
	list, _ = s.ListPreviewBookmarks(ctx, a.ID)
	if len(list) != 1 || list[0].Name != "App v2" || list[0].Port != 3001 || list[0].Path != "/v2" || list[0].SortOrder != first.SortOrder {
		t.Fatalf("after update and delete = %+v", list)
	}

	// Deleting a Pod deletes its bookmarks and nobody else's.
	if err := s.DeletePod(ctx, a.ID); err != nil {
		t.Fatalf("delete pod: %v", err)
	}
	var n int
	if err := s.db.QueryRow(`SELECT COUNT(*) FROM pod_preview_bookmarks`).Scan(&n); err != nil || n != 1 {
		t.Fatalf("bookmarks left after deleting the pod = %d, %v; want beta's 1", n, err)
	}
}

func TestPreviewBookmarksAreSealedForEncryptedPods(t *testing.T) {
	s := newTestStore(t)
	ctx := context.Background()
	pod, err := s.CreatePod(ctx, model.Pod{Slug: "secret", Encrypted: true, EncryptedDEK: "sealed-dek", AutoLockSeconds: 43200})
	if err != nil {
		t.Fatalf("create pod: %v", err)
	}
	vt := vault.New()
	dek, _ := vault.GenerateDEK()
	vt.UnlockPodWithDEK(pod, dek)
	s.SetKeyring(vt)

	bm, err := s.CreatePreviewBookmark(ctx, model.PreviewBookmark{PodID: pod.ID, Name: "Project Nightjar", Port: 3000, Path: "/admin/nightjar"})
	if err != nil {
		t.Fatalf("create: %v", err)
	}
	raw := func() (name, path string) {
		t.Helper()
		if err := s.db.QueryRow(`SELECT name, path FROM pod_preview_bookmarks WHERE id = ?`, bm.ID).Scan(&name, &path); err != nil {
			t.Fatalf("raw read: %v", err)
		}
		return
	}
	name, path := raw()
	if !vault.IsEncryptedPodText(name) || !vault.IsEncryptedPodText(path) || strings.Contains(name+path, "ightjar") {
		t.Fatalf("stored in the clear: name=%q path=%q", name, path)
	}
	// The two fields use different AAD scopes, so one cannot stand in for the other.
	if _, err := vault.OpenPodText(dek, pod.ID, previewBookmarkPathScope, name); err == nil {
		t.Fatal("name ciphertext opened under the path scope")
	}
	if list, err := s.ListPreviewBookmarks(ctx, pod.ID); err != nil || len(list) != 1 || list[0].Name != "Project Nightjar" || list[0].Path != "/admin/nightjar" {
		t.Fatalf("unlocked list = %+v, %v", list, err)
	}

	// Locked: reads and writes fail closed; the row is untouched.
	vt.LockPod(pod.ID)
	if _, err := s.ListPreviewBookmarks(ctx, pod.ID); !errors.Is(err, model.ErrPodLocked) {
		t.Fatalf("locked list: %v, want ErrPodLocked", err)
	}
	if _, err := s.CreatePreviewBookmark(ctx, model.PreviewBookmark{PodID: pod.ID, Name: "x", Port: 1, Path: "/"}); !errors.Is(err, model.ErrPodLocked) {
		t.Fatalf("locked create: %v, want ErrPodLocked", err)
	}
	if err := s.UpdatePreviewBookmark(ctx, model.PreviewBookmark{ID: bm.ID, PodID: pod.ID, Name: "x", Port: 1, Path: "/"}); !errors.Is(err, model.ErrPodLocked) {
		t.Fatalf("locked update: %v, want ErrPodLocked", err)
	}
	if n2, p2 := raw(); n2 != name || p2 != path {
		t.Fatal("a locked write changed the stored row")
	}

	// A row written in the clear (before the Pod was encrypted) is sealed by
	// the migration that runs on unlock.
	if _, err := s.db.Exec(`UPDATE pod_preview_bookmarks SET name = ?, path = ? WHERE id = ?`, "legacy name", "/legacy", bm.ID); err != nil {
		t.Fatalf("write legacy row: %v", err)
	}
	vt.UnlockPodWithDEK(pod, dek)
	if err := s.MigrateEncryptedPod(ctx, pod.ID); err != nil {
		t.Fatalf("MigrateEncryptedPod: %v", err)
	}
	if n3, p3 := raw(); !vault.IsEncryptedPodText(n3) || !vault.IsEncryptedPodText(p3) {
		t.Fatalf("legacy row not sealed: name=%q path=%q", n3, p3)
	}
	if list, err := s.ListPreviewBookmarks(ctx, pod.ID); err != nil || len(list) != 1 || list[0].Name != "legacy name" || list[0].Path != "/legacy" {
		t.Fatalf("after migration = %+v, %v", list, err)
	}
}
