package store

import (
	"context"
	"database/sql"
	"path/filepath"
	"reflect"
	"testing"

	"github.com/EnigmaCurry/ratchet/internal/model"
)

func TestPodEgressPolicyMigrationAndPersistence(t *testing.T) {
	dir := t.TempDir()
	dbPath := filepath.Join(dir, "legacy-egress-policy.db")

	// 1. Seed a legacy SQLite database whose pods table predates egress_policy.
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
		extra_packages              TEXT NOT NULL DEFAULT '[]',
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
	VALUES ('legacy-fw-pod', 'u-1', 'legacyfw', 'Legacy FW Pod', 'u-1', 'ratchet-sandbox:latest', 1000);`)
	if err != nil {
		rawDB.Close()
		t.Fatalf("seed legacy pods table: %v", err)
	}
	rawDB.Close()

	// 2. Open via store.Open — idempotent migration must add egress_policy DEFAULT ''.
	st, err := Open(dbPath)
	if err != nil {
		t.Fatalf("Open migrated store: %v", err)
	}
	defer st.Close()
	ctx := context.Background()

	legacy, err := st.GetPod(ctx, "legacy-fw-pod")
	if err != nil {
		t.Fatalf("GetPod legacy: %v", err)
	}
	if legacy.EgressPolicy != nil {
		t.Fatalf("legacy EgressPolicy = %#v, want nil (normalizes to Standard)", legacy.EgressPolicy)
	}

	// 3. CreatePod & UpdatePod round-trip and canonicalize EgressPolicy.
	allowDNS := false
	created, err := st.CreatePod(ctx, model.Pod{
		OwnerUserID: "u-1",
		Slug:        "strictbox",
		DisplayName: "Strict Box",
		EgressPolicy: &model.PodEgressPolicy{
			Mode:     " STRICT ",
			AllowDNS: &allowDNS,
			AllowRules: []model.EgressRule{
				{CIDR: "10.13.17.11", Protocol: "TCP", Port: 3000, Comment: "Forgejo"},
				{CIDR: "192.168.1.42/24", Protocol: "udp", Port: 8000, PortEnd: 8099},
			},
			DenyRules: []model.EgressRule{
				{Protocol: "tcp", Port: 25, Comment: "SMTP"},
			},
		},
	})
	if err != nil {
		t.Fatalf("CreatePod with EgressPolicy: %v", err)
	}

	wantPol := &model.PodEgressPolicy{
		Mode:     model.EgressModeStrict,
		AllowDNS: &allowDNS,
		AllowRules: []model.EgressRule{
			{CIDR: "10.13.17.11/32", Protocol: model.EgressProtoTCP, Port: 3000, Comment: "Forgejo"},
			{CIDR: "192.168.1.0/24", Protocol: model.EgressProtoUDP, Port: 8000, PortEnd: 8099},
		},
		DenyRules: []model.EgressRule{
			{CIDR: "", Protocol: model.EgressProtoTCP, Port: 25, Comment: "SMTP"},
		},
	}
	if !reflect.DeepEqual(created.EgressPolicy, wantPol) {
		t.Fatalf("created.EgressPolicy =\n%#v\nwant:\n%#v", created.EgressPolicy, wantPol)
	}

	got, err := st.GetPod(ctx, created.ID)
	if err != nil {
		t.Fatalf("GetPod: %v", err)
	}
	if !reflect.DeepEqual(got.EgressPolicy, wantPol) {
		t.Fatalf("got.EgressPolicy =\n%#v\nwant:\n%#v", got.EgressPolicy, wantPol)
	}

	forUser, err := st.ListPodsForUser(ctx, "u-1")
	if err != nil {
		t.Fatalf("ListPodsForUser: %v", err)
	}
	found := false
	for _, p := range forUser {
		if p.ID == created.ID {
			found = true
			if !reflect.DeepEqual(p.EgressPolicy, wantPol) {
				t.Fatalf("ListPodsForUser EgressPolicy = %#v, want %#v", p.EgressPolicy, wantPol)
			}
		}
	}
	if !found {
		t.Fatal("created pod missing from ListPodsForUser")
	}

	// Clearing EgressPolicy to nil writes '' and scans back as nil.
	got.EgressPolicy = nil
	updated, err := st.UpdatePod(ctx, got)
	if err != nil {
		t.Fatalf("UpdatePod clear: %v", err)
	}
	if updated.EgressPolicy != nil {
		t.Fatalf("updated.EgressPolicy = %#v, want nil", updated.EgressPolicy)
	}

	// Invalid policy rejected at Store layer.
	if _, err := st.CreatePod(ctx, model.Pod{
		OwnerUserID:  "u-1",
		Slug:         "bad-fw",
		EgressPolicy: &model.PodEgressPolicy{Mode: "bogus"},
	}); err == nil {
		t.Fatal("expected CreatePod to reject invalid EgressPolicy")
	}

	// 4. EditPod updates ONLY egress_policy without touching encrypted env_json.
	const fakeSealedEnv = "enc:v1:preserved-ciphertext-payload"
	if _, err := st.db.ExecContext(ctx,
		`INSERT INTO pods (id, owner_user_id, slug, display_name, created_by, encrypted, env_json, extra_packages, egress_policy, created_at)
		 VALUES ('enc-fw-pod', 'u-1', 'encfwpod', 'Encrypted FW Pod', 'u-1', 1, ?, '["jq"]', '', 2000)`,
		fakeSealedEnv,
	); err != nil {
		t.Fatalf("seed encrypted pod: %v", err)
	}
	offline := &model.PodEgressPolicy{Mode: model.EgressModeOffline}
	_, updEnc, err := st.EditPod(ctx, "enc-fw-pod", func(model.Pod) (model.PodChange, error) {
		return model.PodChange{EgressPolicy: &offline}, nil
	})
	if err != nil {
		t.Fatalf("EditPod on encrypted pod: %v", err)
	}
	if updEnc.EgressPolicy == nil || updEnc.EgressPolicy.Mode != model.EgressModeOffline {
		t.Fatalf("updEnc.EgressPolicy = %#v, want offline", updEnc.EgressPolicy)
	}
	if !reflect.DeepEqual(updEnc.ExtraPackages, []string{"jq"}) {
		t.Fatalf("updEnc.ExtraPackages = %#v, want [jq]", updEnc.ExtraPackages)
	}
	var preservedEnv string
	if err := st.db.QueryRowContext(ctx, `SELECT env_json FROM pods WHERE id = 'enc-fw-pod'`).Scan(&preservedEnv); err != nil {
		t.Fatalf("query encrypted env_json: %v", err)
	}
	if preservedEnv != fakeSealedEnv {
		t.Fatalf("EditPod modified pods.env_json: got %q, want %q", preservedEnv, fakeSealedEnv)
	}

	// 5. Corrupted non-empty egress_policy JSON in SQLite fails closed rather than silently downgrading to standard.
	if _, err := st.db.ExecContext(ctx, `UPDATE pods SET egress_policy = '{corrupt' WHERE id = 'legacy-fw-pod'`); err != nil {
		t.Fatalf("corrupt egress_policy: %v", err)
	}
	if _, err := st.GetPod(ctx, "legacy-fw-pod"); err == nil {
		t.Fatal("expected GetPod to fail closed on corrupted pods.egress_policy JSON")
	}
}

func TestPodScanToleratesSQLNullEgressPolicy(t *testing.T) {
	dir := t.TempDir()
	dbPath := filepath.Join(dir, "nullable-egress-policy.db")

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
		extra_packages              TEXT NOT NULL DEFAULT '[]',
		egress_policy               TEXT,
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
	INSERT INTO pods (id, owner_user_id, slug, display_name, created_by, egress_policy, created_at)
	VALUES ('null-fw-pod', 'u-1', 'nullfw', 'Null FW', 'u-1', NULL, 1000);`)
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

	got, err := st.GetPod(context.Background(), "null-fw-pod")
	if err != nil {
		t.Fatalf("GetPod with NULL egress_policy failed: %v", err)
	}
	if got.EgressPolicy != nil {
		t.Fatalf("expected nil EgressPolicy for SQL NULL, got %#v", got.EgressPolicy)
	}
}
