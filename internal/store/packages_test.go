package store

import (
	"context"
	"database/sql"
	"path/filepath"
	"reflect"
	"testing"

	"github.com/EnigmaCurry/ratchet/internal/model"
)

func TestPodExtraPackagesMigrationAndPersistence(t *testing.T) {
	dir := t.TempDir()
	dbPath := filepath.Join(dir, "legacy-extra-packages.db")

	// 1. Seed a legacy SQLite database whose pods table predates extra_packages.
	rawDB, err := sql.Open("sqlite", dbPath)
	if err != nil {
		t.Fatalf("sql.Open legacy: %v", err)
	}
	_, err = rawDB.Exec(`CREATE TABLE pods (
		id                          TEXT PRIMARY KEY,
		owner_user_id               TEXT NOT NULL DEFAULT '',
		slug                        TEXT NOT NULL,
		display_name                TEXT NOT NULL DEFAULT '',
		created_by                  TEXT NOT NULL DEFAULT '',
		sandbox_image               TEXT NOT NULL DEFAULT '',
		env_json                    TEXT NOT NULL DEFAULT '{}',
		disabled_skills_json        TEXT NOT NULL DEFAULT '[]',
		privileged                  INTEGER NOT NULL DEFAULT 0,
		allow_privileged_messages   INTEGER NOT NULL DEFAULT 0,
		allowed_privileged_pods_json TEXT NOT NULL DEFAULT '[]',
		idle_reap_seconds           INTEGER NOT NULL DEFAULT 0,
		cpu_limit                   REAL NOT NULL DEFAULT 0,
		memory_limit_mb             INTEGER NOT NULL DEFAULT 0,
		encrypted                   INTEGER NOT NULL DEFAULT 0,
		encrypted_dek               TEXT NOT NULL DEFAULT '',
		ssh_enabled                 INTEGER NOT NULL DEFAULT 0,
		auto_lock_seconds           INTEGER NOT NULL DEFAULT 0,
		sort_order                  INTEGER NOT NULL DEFAULT 0,
		preview_key                 TEXT NOT NULL DEFAULT '',
		created_at                  INTEGER NOT NULL DEFAULT 0,
		UNIQUE(owner_user_id, slug)
	);
	INSERT INTO pods (id, owner_user_id, slug, display_name, created_by, sandbox_image, created_at)
	VALUES ('legacy-pod-1', 'u-1', 'legacy', 'Legacy Pod', 'u-1', 'ratchet-sandbox:latest', 1000);`)
	if err != nil {
		rawDB.Close()
		t.Fatalf("seed legacy pods table: %v", err)
	}
	rawDB.Close()

	// 2. Open via store.Open — idempotent migration must add extra_packages DEFAULT '[]'.
	st, err := Open(dbPath)
	if err != nil {
		t.Fatalf("Open migrated store: %v", err)
	}
	defer st.Close()
	ctx := context.Background()

	legacy, err := st.GetPod(ctx, "legacy-pod-1")
	if err != nil {
		t.Fatalf("GetPod legacy: %v", err)
	}
	if len(legacy.ExtraPackages) != 0 {
		t.Fatalf("legacy ExtraPackages = %#v, want empty/nil", legacy.ExtraPackages)
	}

	// Tolerate empty string '' in extra_packages as nil.
	if _, err := st.db.ExecContext(ctx, `UPDATE pods SET extra_packages = '' WHERE id = 'legacy-pod-1'`); err != nil {
		t.Fatalf("force empty extra_packages: %v", err)
	}
	legacyEmpty, err := st.GetPod(ctx, "legacy-pod-1")
	if err != nil {
		t.Fatalf("GetPod empty extra_packages: %v", err)
	}
	if legacyEmpty.ExtraPackages != nil {
		t.Fatalf("expected nil ExtraPackages when column is empty string, got %#v", legacyEmpty.ExtraPackages)
	}

	// 3. CreatePod & UpdatePod round-trip ExtraPackages as JSON.
	created, err := st.CreatePod(ctx, model.Pod{
		OwnerUserID:   "u-1",
		Slug:          "builder",
		DisplayName:   "Builder",
		ExtraPackages: []string{"  emacs-nox ", "ffmpeg", "emacs-nox"},
	})
	if err != nil {
		t.Fatalf("CreatePod with ExtraPackages: %v", err)
	}
	wantPkgs := []string{"emacs-nox", "ffmpeg"}
	if !reflect.DeepEqual(created.ExtraPackages, wantPkgs) {
		t.Fatalf("created.ExtraPackages = %#v, want %#v", created.ExtraPackages, wantPkgs)
	}

	got, err := st.GetPod(ctx, created.ID)
	if err != nil {
		t.Fatalf("GetPod: %v", err)
	}
	if !reflect.DeepEqual(got.ExtraPackages, wantPkgs) {
		t.Fatalf("got.ExtraPackages = %#v, want %#v", got.ExtraPackages, wantPkgs)
	}

	forUser, err := st.ListPodsForUser(ctx, "u-1")
	if err != nil {
		t.Fatalf("ListPodsForUser: %v", err)
	}
	found := false
	for _, p := range forUser {
		if p.ID == created.ID {
			found = true
			if !reflect.DeepEqual(p.ExtraPackages, wantPkgs) {
				t.Fatalf("ListPodsForUser ExtraPackages = %#v, want %#v", p.ExtraPackages, wantPkgs)
			}
		}
	}
	if !found {
		t.Fatal("created pod missing from ListPodsForUser")
	}

	// Clearing ExtraPackages writes '[]' to SQLite and scans back as nil.
	got.ExtraPackages = nil
	updated, err := st.UpdatePod(ctx, got)
	if err != nil {
		t.Fatalf("UpdatePod clear: %v", err)
	}
	if updated.ExtraPackages != nil {
		t.Fatalf("updated.ExtraPackages = %#v, want nil", updated.ExtraPackages)
	}
	var rawCol string
	if err := st.db.QueryRowContext(ctx, `SELECT extra_packages FROM pods WHERE id = ?`, got.ID).Scan(&rawCol); err != nil {
		t.Fatalf("query raw extra_packages: %v", err)
	}
	if rawCol != "[]" {
		t.Fatalf("raw extra_packages = %q, want %q", rawCol, "[]")
	}

	// Invalid package names are rejected even at the Store layer.
	if _, err := st.CreatePod(ctx, model.Pod{
		OwnerUserID:   "u-1",
		Slug:          "bad-pkgs",
		ExtraPackages: []string{"emacs-nox; rm -rf /"},
	}); err == nil {
		t.Fatal("expected CreatePod to reject invalid ExtraPackages")
	}

	// 4. EditPod updates ONLY extra_packages without touching env_json
	//    (even on an encrypted Pod whose DEK is currently locked/absent!).
	const fakeSealedEnv = "enc:v1:preserved-ciphertext-payload"
	if _, err := st.db.ExecContext(ctx,
		`INSERT INTO pods (id, owner_user_id, slug, display_name, created_by, encrypted, env_json, extra_packages, created_at)
		 VALUES ('enc-pod-1', 'u-1', 'encpod', 'Encrypted Pod', 'u-1', 1, ?, '[]', 2000)`,
		fakeSealedEnv,
	); err != nil {
		t.Fatalf("seed encrypted pod: %v", err)
	}
	_, updEnc, err := st.EditPod(ctx, "enc-pod-1", func(model.Pod) (model.PodChange, error) {
		return model.PodChange{ExtraPackages: &[]string{"ripgrep", "jq"}}, nil
	})
	if err != nil {
		t.Fatalf("EditPod on locked encrypted pod: %v", err)
	}
	if !reflect.DeepEqual(updEnc.ExtraPackages, []string{"ripgrep", "jq"}) {
		t.Fatalf("updEnc.ExtraPackages = %#v", updEnc.ExtraPackages)
	}
	var preservedEnv string
	if err := st.db.QueryRowContext(ctx, `SELECT env_json FROM pods WHERE id = 'enc-pod-1'`).Scan(&preservedEnv); err != nil {
		t.Fatalf("query encrypted env_json: %v", err)
	}
	if preservedEnv != fakeSealedEnv {
		t.Fatalf("EditPod modified pods.env_json: got %q, want %q", preservedEnv, fakeSealedEnv)
	}
}

func TestPodScanToleratesSQLNullExtraPackages(t *testing.T) {
	dir := t.TempDir()
	dbPath := filepath.Join(dir, "nullable-extra-packages.db")

	// Externally altered/migrated DB where extra_packages is nullable and holds SQL NULL.
	rawDB, err := sql.Open("sqlite", dbPath)
	if err != nil {
		t.Fatalf("sql.Open: %v", err)
	}
	_, err = rawDB.Exec(`CREATE TABLE pods (
		id                          TEXT PRIMARY KEY,
		owner_user_id               TEXT NOT NULL DEFAULT '',
		slug                        TEXT NOT NULL,
		display_name                TEXT NOT NULL DEFAULT '',
		created_by                  TEXT NOT NULL DEFAULT '',
		sandbox_image               TEXT NOT NULL DEFAULT '',
		extra_packages              TEXT,
		env_json                    TEXT NOT NULL DEFAULT '{}',
		disabled_skills_json        TEXT NOT NULL DEFAULT '[]',
		privileged                  INTEGER NOT NULL DEFAULT 0,
		allow_privileged_messages   INTEGER NOT NULL DEFAULT 0,
		allowed_privileged_pods_json TEXT NOT NULL DEFAULT '[]',
		idle_reap_seconds           INTEGER NOT NULL DEFAULT 0,
		cpu_limit                   REAL NOT NULL DEFAULT 0,
		memory_limit_mb             INTEGER NOT NULL DEFAULT 0,
		encrypted                   INTEGER NOT NULL DEFAULT 0,
		encrypted_dek               TEXT NOT NULL DEFAULT '',
		ssh_enabled                 INTEGER NOT NULL DEFAULT 0,
		auto_lock_seconds           INTEGER NOT NULL DEFAULT 0,
		sort_order                  INTEGER NOT NULL DEFAULT 0,
		preview_key                 TEXT NOT NULL DEFAULT '',
		created_at                  INTEGER NOT NULL DEFAULT 0,
		UNIQUE(owner_user_id, slug)
	);
	INSERT INTO pods (id, owner_user_id, slug, display_name, created_by, extra_packages, created_at)
	VALUES ('null-pkg-pod', 'u-1', 'nullpkg', 'Null Pkg', 'u-1', NULL, 1000);`)
	if err != nil {
		rawDB.Close()
		t.Fatalf("seed nullable pods table: %v", err)
	}
	rawDB.Close()

	st, err := Open(dbPath)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer st.Close()

	got, err := st.GetPod(context.Background(), "null-pkg-pod")
	if err != nil {
		t.Fatalf("GetPod with NULL extra_packages failed: %v", err)
	}
	if got.ExtraPackages != nil {
		t.Fatalf("expected nil ExtraPackages for SQL NULL, got %#v", got.ExtraPackages)
	}
}
