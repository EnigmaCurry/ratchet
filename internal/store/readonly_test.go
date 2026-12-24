package store

import (
	"bytes"
	"context"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/EnigmaCurry/ratchet/internal/model"
)

func TestReadPodNames(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "a b#1%20.db") // all of it is the file's name
	if _, err := ReadPodNames(ctx, path); err == nil {
		t.Error("no database: no error")
	}
	if _, err := os.Stat(path); err == nil {
		t.Fatal("it made a database")
	}
	st, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { st.Close() }()
	for _, p := range []model.Pod{{ID: "p1", Slug: "infra", CreatedBy: "alice"}, {ID: "p2", Slug: "nobody"}, {ID: "p3", Slug: "old", CreatedBy: "bob"}} {
		if _, err := st.CreatePod(ctx, p); err != nil {
			t.Fatal(err)
		}
	}
	// What Open would change: a Pod whose owner is only in created_by, a missing trigger.
	var trigger string
	if err := st.db.QueryRow(`SELECT name FROM sqlite_master WHERE type = 'trigger' AND tbl_name = 'messages' LIMIT 1`).Scan(&trigger); err != nil {
		t.Fatal(err)
	}
	for _, q := range []string{`UPDATE pods SET owner_user_id = '' WHERE id = 'p3'`, `DROP TRIGGER ` + trigger} {
		if _, err := st.db.Exec(q); err != nil {
			t.Fatal(err)
		}
	}
	state := func() (version, triggers, owned int) {
		t.Helper()
		if err := st.db.QueryRow(`SELECT (SELECT schema_version FROM pragma_schema_version), (SELECT count(*) FROM sqlite_master WHERE type = 'trigger'), (SELECT count(*) FROM pods WHERE owner_user_id != '')`).Scan(&version, &triggers, &owned); err != nil {
			t.Fatal(err)
		}
		return
	}
	want := []model.Pod{{ID: "p1", Slug: "infra", OwnerUserID: "alice", CreatedBy: "alice"}, {ID: "p2", Slug: "nobody"}, {ID: "p3", Slug: "old", OwnerUserID: "bob", CreatedBy: "bob"}}
	read := func(when string) {
		t.Helper()
		if got, err := ReadPodNames(ctx, path); err != nil || !reflect.DeepEqual(got, want) {
			t.Errorf("%s: got %+v, %v", when, got, err)
		}
	}

	// Beside a server that has it open.
	v, n, o := state()
	read("open elsewhere")
	if v2, n2, o2 := state(); v2 != v || n2 != n || o2 != o {
		t.Errorf("schema version %d, %d triggers, %d owned: were %d, %d, %d", v2, n2, o2, v, n, o)
	}

	// Alone.
	st.Close()
	before, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	read("alone")
	if after, _ := os.ReadFile(path); !bytes.Equal(before, after) {
		t.Error("it changed the database")
	}

	// Another schema.
	if st, err = Open(path); err != nil {
		t.Fatal(err)
	}
	if _, err := st.db.Exec(`ALTER TABLE pods RENAME COLUMN created_by TO made_by`); err != nil {
		t.Fatal(err)
	}
	if got, err := ReadPodNames(ctx, path); got != nil || err == nil || !strings.Contains(err.Error(), "created_by") {
		t.Errorf("another schema: got %+v, %v", got, err)
	}
}

// The connection refuses to write, by the open mode and by query_only.
func TestOpenReadOnly(t *testing.T) {
	path := filepath.Join(t.TempDir(), "r.db")
	st, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	db, err := openReadOnly(path)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	db.SetMaxOpenConns(1)
	var queryOnly int
	if err := db.QueryRow(`PRAGMA query_only`).Scan(&queryOnly); err != nil || queryOnly != 1 {
		t.Errorf("query_only %d, %v", queryOnly, err)
	}
	for _, off := range []string{`SELECT 1`, `PRAGMA query_only = 0`} {
		if _, err := db.Exec(off); err != nil {
			t.Fatal(err)
		}
		if _, err := db.Exec(`CREATE TABLE x (y)`); err == nil || !strings.Contains(err.Error(), "readonly") {
			t.Errorf("after %s: it can write: %v", off, err)
		}
	}
}

func TestOpenReadOnlyStore(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "r.db")
	if _, err := OpenReadOnly(path); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("no database: %v", err)
	}
	if _, err := os.Stat(path); err == nil {
		t.Fatal("it made a database")
	}
	s, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	pod, err := s.CreatePod(ctx, model.Pod{Slug: "p", Privileged: true})
	if err != nil {
		t.Fatal(err)
	}
	version := schemaVersion(t, s)
	ro, err := OpenReadOnly(path)
	if err != nil {
		t.Fatal(err)
	}
	if got, err := ro.GetPod(ctx, pod.ID); err != nil || got.Slug != "p" || !got.PrivilegedActive {
		t.Errorf("got %+v, %v", got, err)
	}
	if _, err := ro.CreatePod(ctx, model.Pod{Slug: "q"}); err == nil {
		t.Error("it can write")
	}
	ro.Close()
	if v := schemaVersion(t, s); v != version {
		t.Errorf("schema version %d, was %d", v, version)
	}

	if _, err := s.db.Exec(`ALTER TABLE pods DROP COLUMN speech_enabled`); err != nil {
		t.Fatal(err)
	}
	if _, err := OpenReadOnly(path); !errors.Is(err, ErrOtherSchema) || !strings.Contains(err.Error(), "pods.speech_enabled") {
		t.Errorf("a schema without a column: %v", err)
	}
	if n := countRows(t, s, `SELECT count(*) FROM pragma_table_info('pods') WHERE name = 'speech_enabled'`); n != 0 {
		t.Error("it migrated")
	}
}
