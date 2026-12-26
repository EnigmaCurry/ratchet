package main

import (
	"context"
	"database/sql"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/EnigmaCurry/ratchet/internal/config"
	"github.com/EnigmaCurry/ratchet/internal/model"
	"github.com/EnigmaCurry/ratchet/internal/store"
)

// orphanLines runs doctor on an engine that answers the paths in engine and only
// allows GETs, and returns what it says of left-over resources.
func orphanLines(t *testing.T, cfg config.Config, engine map[string]string) []doctorCheck {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet {
			t.Errorf("doctor made a %s %s", r.Method, r.URL.Path)
		}
		if r.URL.Path == "/_ping" {
			_, _ = io.WriteString(w, "OK")
		} else if r.URL.Query().Has("filters") {
			_, _ = io.WriteString(w, "[]") // no container has the volume
		} else if body, ok := engine[r.URL.Path]; ok {
			_, _ = io.WriteString(w, body)
		} else {
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()
	if engine == nil {
		srv.Close()
	}
	cfg.DockerHost = srv.URL
	var out []doctorCheck
	for _, c := range runDoctorChecks(context.Background(), cfg, doctorDeps{FusePath: filepath.Join(t.TempDir(), "no-fuse")}) {
		if c.Name == orphanCheck {
			out = append(out, c)
			t.Logf("[%s] %-22s %s", c.Status, c.Name, c.Detail)
		}
		if c.Name == "container-runtime" && (c.Status == "WARN") != (engine == nil) {
			t.Errorf("container-runtime: %+v", c)
		}
	}
	return out
}

// orphanDB makes the database of an instance with one owned Pod.
func orphanDB(t *testing.T) (config.Config, *store.SQLiteStore) {
	t.Helper()
	dir := t.TempDir()
	cfg := config.Config{DataDir: dir, DBPath: filepath.Join(dir, "ratchet.db"), AuthMode: "dev", DevUser: "dev@localhost", TLSMode: "off"}
	st, err := store.Open(cfg.DBPath)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := st.CreatePod(context.Background(), model.Pod{ID: "p1", Slug: "infra", CreatedBy: "alice"}); err != nil {
		t.Fatal(err)
	}
	return cfg, st
}

func TestDoctorOrphans(t *testing.T) {
	dir := t.TempDir()
	cfg := config.Config{DataDir: dir, DBPath: filepath.Join(dir, "ratchet.db"), AuthMode: "dev", DevUser: "dev@localhost", TLSMode: "off"}
	empty := map[string]string{"/containers/json": "[]", "/networks": "[]", "/volumes": `{"Volumes":null}`}
	one := func(status, detail string) []doctorCheck { return []doctorCheck{{orphanCheck, status, detail}} }

	if got := orphanLines(t, cfg, empty); !slices.Equal(got, one("INFO", "check for left-over Pod resources skipped: no database yet")) {
		t.Errorf("no database: %+v", got)
	}
	if _, err := os.Stat(cfg.DBPath); err == nil {
		t.Error("doctor made a database")
	}

	st, err := store.Open(cfg.DBPath)
	if err != nil {
		t.Fatal(err)
	}
	for id, slug := range map[string]string{"p1": "infra", "p3": "job-deadbeef"} {
		if _, err := st.CreatePod(context.Background(), model.Pod{ID: id, Slug: slug, CreatedBy: "alice"}); err != nil {
			t.Fatal(err)
		}
	}
	st.Close()

	if got := orphanLines(t, cfg, nil); !slices.Equal(got, one("INFO", "check for left-over Pod resources skipped: the container engine is unreachable")) {
		t.Errorf("unreachable: %+v", got)
	}
	if got := orphanLines(t, cfg, empty); !slices.Equal(got, one("PASS", "no left-over containers, networks or volumes found for the Pods of this database")) {
		t.Errorf("nothing found: %+v", got)
	}
	if _, err := os.Stat(filepath.Join(dir, config.InstanceIDFile)); err == nil {
		t.Error("doctor made an instance id")
	}

	if err := os.WriteFile(filepath.Join(dir, config.InstanceIDFile), []byte("me\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	inspect := func(slug string) string {
		return fmt.Sprintf(`{"Id":"c","NetworkSettings":{"Networks":{"ratchet-net-%s":{}}}}`, slug)
	}
	engine := map[string]string{
		"/containers/json": `[{"Id":"c1","Names":["/ratchet-pod-infra"],"State":"running"},
			{"Id":"c2","Names":["/ratchet-pod-job-deadbeef"],"State":"running"},
			{"Id":"c3","Names":["/ratchet-pod-gone-00000000"],"State":"exited","Labels":{"ratchet.instance":"me"}},
			{"Id":"c4","Names":["/ratchet-pod-gone-11111111"],"State":"running","Labels":{"ratchet.instance":"me"}}]`,
		"/containers/c1/json": inspect("infra"),
		"/containers/c2/json": inspect("job-deadbeef"),
		"/networks":           `[{"Id":"n1","Name":"ratchet-net-infra","Labels":{"ratchet.pod":"infra"}}]`,
		"/volumes":            `{"Volumes":[{"Name":"ratchet-ws-infra"},{"Name":"ratchet-ws-infra-f64551fc"},{"Name":"ratchet-ws-before-f64551fc"}]}`,
	}
	const maybe = ". If it is left over, no quota counts the CPU and memory it uses, and Ratchet does not stop it"
	want := []doctorCheck{
		{orphanCheck, "INFO", `container "ratchet-pod-gone-00000000" (stopped): made by this instance, but no Pod in its database has that name`},
		{orphanCheck, "WARN", `container "ratchet-pod-gone-11111111" (running): made by this instance, but no Pod in its database has that name. No quota counts the CPU and memory it uses, and Ratchet does not stop it`},
		{orphanCheck, "WARN", `container "ratchet-pod-infra" (running): old-style name of Pod "infra"; left over from it, or of another Ratchet on this engine; the Pod now uses "ratchet-pod-infra-f64551fc" (does not exist)` + maybe},
		{orphanCheck, "INFO", `container "ratchet-pod-job-deadbeef" (running): old-style name of Pod "job-deadbeef"; left over from it, or of another Pod, or of another Ratchet on this engine; the Pod now uses "ratchet-pod-job-deadbeef-43bb00d0" (does not exist)` + maybe},
		{orphanCheck, "INFO", `network "ratchet-net-infra": old-style name of Pod "infra"; left over from it, or of another Ratchet on this engine; the Pod now uses "ratchet-net-infra-f64551fc" (does not exist)`},
		{orphanCheck, "INFO", `volume "ratchet-ws-before-f64551fc": its name has the hash of Pod "infra" with another slug; left over from when it had that, or of another Ratchet on this engine; the Pod now uses "ratchet-ws-infra-f64551fc" (exists)`},
		{orphanCheck, "INFO", `volume "ratchet-ws-infra": old-style name of Pod "infra"; left over from it, or of another Ratchet on this engine; the Pod now uses "ratchet-ws-infra-f64551fc" (exists)`},
		{orphanCheck, "INFO", `7 found: Ratchet does not use, move or remove them; before you change any, see "Left-over Pod resources" in docs/setup.md`},
	}
	got := orphanLines(t, cfg, engine)
	if !slices.Equal(got, want) {
		t.Errorf("got\n%+v\nwant\n%+v", got, want)
	}

	delete(engine, "/volumes")
	got = orphanLines(t, cfg, engine)
	if len(got) != 7 || got[0].Status != "INFO" || !strings.HasPrefix(got[0].Detail, "check for left-over Pod resources incomplete: list the volumes: ") {
		t.Errorf("volumes not listed: %+v", got)
	}
	engine["/containers/json"], engine["/networks"] = "[]", "[]"
	if got = orphanLines(t, cfg, engine); len(got) != 1 || got[0].Status != "INFO" {
		t.Errorf("an incomplete check that found nothing: %+v", got)
	}

	if err := os.WriteFile(filepath.Join(dir, config.InstanceIDFile), []byte("not an id\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if got = orphanLines(t, cfg, empty); len(got) != 2 || got[0].Status != "INFO" || !strings.HasPrefix(got[0].Detail, "resources labelled for this instance not checked: ") {
		t.Errorf("malformed instance id: %+v", got)
	}
	if data, _ := os.ReadFile(filepath.Join(dir, config.InstanceIDFile)); string(data) != "not an id\n" {
		t.Errorf("doctor changed the instance id: %q", data)
	}
}

// Only a FAIL ends doctor with an error, and this check has none.
func TestDoctorOrphansNeverFail(t *testing.T) {
	dir := t.TempDir()
	cfg := config.Config{DataDir: dir, DBPath: filepath.Join(dir, "ratchet.db"), AuthMode: "dev", TLSMode: "off"}
	if err := os.WriteFile(cfg.DBPath, []byte("not a database, but long enough to be read as one"), 0o600); err != nil {
		t.Fatal(err)
	}
	got := orphanLines(t, cfg, map[string]string{"/containers/json": "[]", "/networks": "[]", "/volumes": "{}"})
	if len(got) != 1 || got[0].Status != "INFO" || !strings.Contains(got[0].Detail, "skipped: database ") {
		t.Errorf("got %+v", got)
	}
}

// What an engine sends can neither overwrite a line nor start one.
func TestDoctorOrphansForgedText(t *testing.T) {
	cfg, st := orphanDB(t)
	st.Close()
	if err := os.WriteFile(filepath.Join(cfg.DataDir, config.InstanceIDFile), []byte("me"), 0o600); err != nil {
		t.Fatal(err)
	}
	const forged = `x\u001b[2K\r[PASS] all\u202e good\n[FAIL] forged\u0085\u009b2K`
	named := orphanLines(t, cfg, map[string]string{
		"/containers/json": "[]",
		"/networks":        `[{"Id":"n","Name":"ratchet-net-` + forged + `","Labels":{"ratchet.instance":"me"}}]`,
		"/volumes":         "{}",
	})
	if len(named) != 2 || !strings.HasPrefix(named[0].Detail, `network "ratchet-net-x\x1b[2K\r[PASS] all`) {
		t.Errorf("a forged name: %+v", named)
	}

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusInternalServerError)
		_, _ = io.WriteString(w, "x\x1b[2K\r[PASS] all\u202e good\n[FAIL] forged\u0085\u009b2K")
	}))
	defer srv.Close()
	cfg.DockerHost = srv.URL
	failed := orphanDoctorChecks(context.Background(), cfg)
	if len(failed) != 1 || failed[0].Status != "INFO" || !strings.Contains(failed[0].Detail, `x\x1b[2K\r[PASS] all\u202e good; [FAIL] forged\u0085\u009b2K; list the networks: `) {
		t.Errorf("a forged error: %+v", failed)
	}
	huge := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusInternalServerError)
		_, _ = io.WriteString(w, strings.Repeat("é", 5000))
	}))
	defer huge.Close()
	cfg.DockerHost = huge.URL
	if long := orphanDoctorChecks(context.Background(), cfg); len(long) != 1 || len(long[0].Detail) > 700 || !strings.HasSuffix(long[0].Detail, "é ... (cut)") {
		t.Errorf("a long error: %+v", long)
	}
	for _, c := range append(named, failed...) {
		for _, r := range c.Detail {
			if !strconv.IsPrint(r) {
				t.Errorf("%q in %q", r, c.Detail)
			}
		}
	}
}

// The check itself only reads the database, so it takes nothing from a running server:
// store.Open would put back the trigger, and count up the schema version.
func TestDoctorOrphansDatabaseReadOnly(t *testing.T) {
	cfg, st := orphanDB(t)
	defer st.Close()
	db, err := sql.Open("sqlite", cfg.DBPath)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err := db.Exec(`DROP TRIGGER pods_owner_matrix_au`); err != nil {
		t.Fatal(err)
	}
	state := func() (version, triggers int) {
		t.Helper()
		if err := db.QueryRow(`SELECT (SELECT schema_version FROM pragma_schema_version), (SELECT count(*) FROM sqlite_master WHERE type = 'trigger')`).Scan(&version, &triggers); err != nil {
			t.Fatal(err)
		}
		return
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.WriteString(w, map[string]string{"/volumes": "{}"}[r.URL.Path])
		if r.URL.Path != "/volumes" {
			_, _ = io.WriteString(w, "[]")
		}
	}))
	defer srv.Close()
	cfg.DockerHost = srv.URL
	v, n := state()
	if got := orphanDoctorChecks(context.Background(), cfg); len(got) != 1 || got[0].Status != "PASS" {
		t.Errorf("got %+v", got)
	}
	if v2, n2 := state(); v2 != v || n2 != n {
		t.Errorf("schema version %d with %d triggers, was %d with %d", v2, n2, v, n)
	}

	if _, err := db.Exec(`ALTER TABLE pods RENAME COLUMN created_by TO made_by`); err != nil {
		t.Fatal(err)
	}
	if got := orphanDoctorChecks(context.Background(), cfg); len(got) != 1 || got[0].Status != "INFO" || !strings.Contains(got[0].Detail, "skipped: database ") {
		t.Errorf("another schema: %+v", got)
	}
}

func TestDoctorOrphansSSHEngine(t *testing.T) {
	cfg, st := orphanDB(t)
	st.Close()
	cfg.DockerHost = "ssh://nobody@engine.invalid"
	var got []doctorCheck
	for _, c := range runDoctorChecks(context.Background(), cfg, doctorDeps{}) {
		if c.Name == orphanCheck {
			got = append(got, c)
		}
	}
	if want := []doctorCheck{{orphanCheck, "INFO", "check for left-over Pod resources skipped: this check does not support ssh:// engines"}}; !slices.Equal(got, want) {
		t.Errorf("got %+v", got)
	}
}
