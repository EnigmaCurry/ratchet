package main

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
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
		return fmt.Sprintf(`{"NetworkSettings":{"Networks":{"ratchet-net-%s":{}}}}`, slug)
	}
	engine := map[string]string{
		"/containers/json": `[{"Id":"c1","Names":["/ratchet-pod-infra"],"State":"running"},
			{"Id":"c2","Names":["/ratchet-pod-job-deadbeef"],"State":"running"},
			{"Id":"c3","Names":["/ratchet-pod-gone-00000000"],"State":"exited","Labels":{"ratchet.instance":"me"}}]`,
		"/containers/c1/json": inspect("infra"),
		"/containers/c2/json": inspect("job-deadbeef"),
		"/networks":           `[{"Id":"n1","Name":"ratchet-net-infra","Labels":{"ratchet.pod":"infra"}}]`,
		"/volumes":            `{"Volumes":[{"Name":"ratchet-ws-infra"},{"Name":"ratchet-ws-infra-f64551fc"},{"Name":"ratchet-ws-before-f64551fc"}]}`,
	}
	const quota = ". It uses CPU and memory that no quota counts, and Ratchet does not stop it"
	want := []doctorCheck{
		{orphanCheck, "INFO", "container ratchet-pod-gone-00000000 (stopped): made by this instance, but no Pod in its database has that name"},
		{orphanCheck, "WARN", `container ratchet-pod-infra (running): old-style name of Pod "infra"; now ratchet-pod-infra-f64551fc (does not exist)` + quota},
		{orphanCheck, "INFO", `container ratchet-pod-job-deadbeef (running): old-style name of Pod "job-deadbeef", or the resource of a deleted Pod or of another Ratchet on this engine; now ratchet-pod-job-deadbeef-43bb00d0 (does not exist)`},
		{orphanCheck, "INFO", `network ratchet-net-infra: old-style name of Pod "infra"; now ratchet-net-infra-f64551fc (does not exist)`},
		{orphanCheck, "INFO", `volume ratchet-ws-before-f64551fc: made for Pod "infra" when it had another slug; now ratchet-ws-infra-f64551fc (exists)`},
		{orphanCheck, "INFO", `volume ratchet-ws-infra: old-style name of Pod "infra"; now ratchet-ws-infra-f64551fc (exists)`},
		{orphanCheck, "INFO", `6 left over: Ratchet does not use, move or remove them; see "Left-over Pod resources" in docs/setup.md`},
	}
	got := orphanLines(t, cfg, engine)
	if !slices.Equal(got, want) {
		t.Errorf("got\n%+v\nwant\n%+v", got, want)
	}

	delete(engine, "/volumes")
	got = orphanLines(t, cfg, engine)
	if len(got) != 6 || got[0].Status != "INFO" || !strings.HasPrefix(got[0].Detail, "check for left-over Pod resources incomplete: list the volumes: ") {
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
	got := orphanLines(t, cfg, map[string]string{})
	if len(got) != 1 || got[0].Status != "INFO" || !strings.Contains(got[0].Detail, "skipped: open db") {
		t.Errorf("got %+v", got)
	}
}
