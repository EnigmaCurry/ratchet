package podman_test

import (
	"crypto/sha256"
	"encoding/hex"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"
	"testing"
)

// key is podResourceKey for a Pod with an owner.
func key(slug, id string) string {
	sum := sha256.Sum256([]byte(id))
	return slug + "-" + hex.EncodeToString(sum[:4])
}

type res struct{ kind, name, label string }

// cleanRun describes one clean.sh run against the stub podman.
type cleanRun struct {
	resources []res
	uses      map[string][]string // container -> volumes it mounts
	tools     []string
	dataDir   string
	home      string   // $HOME (a fresh temp dir when empty)
	env       []string // extra environment
	args      []string
	// For other scripts than clean.sh (deploy_sh_test.go):
	script    string            // script to run (default clean.sh, relative to this dir)
	dir       string            // working directory (default this dir)
	stdin     string            // fed to the script
	labels    map[string]string // container -> extra labels, KEY=VALUE lines
	mounts    map[string]string // container -> host directory at its /data (default: ratchet -> dataDir)
	stubData  string            // STUB_DATA: the compose stack's /data volume
	noDataEnv bool              // do not set RATCHET_DATA_DIR
	rmHook    string            // shell code run at the start of the first `rm -rf`, before it deletes
}

// runClean runs clean.sh against a stub podman (testdata/podman-stub) holding
// resources, with PATH limited to the given tools, and returns the removed
// and surviving resources as "kind name" lines.
func runClean(t *testing.T, resources []res, tools []string, dataDir string, args ...string) (removed, kept []string, out string) {
	t.Helper()
	removed, kept, out, err := runCleanWith(t, cleanRun{resources: resources, tools: tools, dataDir: dataDir, args: args})
	if err != nil {
		t.Fatalf("clean.sh %v: %v\n%s", args, err, out)
	}
	return removed, kept, out
}

func runCleanWith(t *testing.T, o cleanRun) (removed, kept []string, out string, runErr error) {
	t.Helper()
	resources, tools, dataDir, args := o.resources, o.tools, o.dataDir, o.args
	state := t.TempDir()
	if err := os.MkdirAll(filepath.Join(state, "uses"), 0o755); err != nil {
		t.Fatal(err)
	}
	for c, vols := range o.uses {
		if err := os.WriteFile(filepath.Join(state, "uses", c), []byte(strings.Join(vols, "\n")+"\n"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.MkdirAll(filepath.Join(state, "labels"), 0o755); err != nil {
		t.Fatal(err)
	}
	for c, l := range o.labels {
		if err := os.WriteFile(filepath.Join(state, "labels", c), []byte(l), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.MkdirAll(filepath.Join(state, "mounts"), 0o755); err != nil {
		t.Fatal(err)
	}
	mounts := map[string]string{"ratchet": dataDir}
	for c, dir := range o.mounts {
		mounts[c] = dir
	}
	for c, dir := range mounts {
		if err := os.WriteFile(filepath.Join(state, "mounts", c), []byte(dir), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	for _, r := range resources {
		dir := filepath.Join(state, r.kind)
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, r.name), []byte(r.label), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	bin := t.TempDir()
	stub, _ := filepath.Abs("testdata/podman-stub")
	for _, name := range []string{"podman", "docker", "systemctl"} {
		if err := os.Symlink(stub, filepath.Join(bin, name)); err != nil {
			t.Fatal(err)
		}
	}
	for _, tool := range tools {
		p, err := exec.LookPath(tool)
		if err != nil {
			t.Skipf("needs %s", tool)
		}
		if tool == "rm" && o.rmHook != "" {
			wrapper := "#!/bin/sh\nif [ \"$1\" = -rf ] && [ ! -e '" + state + "/rmhook' ]; then\n: > '" + state + "/rmhook'\n(PATH='" + os.Getenv("PATH") + "'; " + o.rmHook + ")\nfi\nPATH='" + os.Getenv("PATH") + "' exec '" + p + "' \"$@\"\n"
			if err := os.WriteFile(filepath.Join(bin, tool), []byte(wrapper), 0o755); err != nil {
				t.Fatal(err)
			}
			continue
		}
		if err := os.Symlink(p, filepath.Join(bin, tool)); err != nil {
			t.Fatal(err)
		}
	}
	bash, err := exec.LookPath("bash")
	if err != nil {
		t.Skip("needs bash")
	}
	script := o.script
	if script == "" {
		script = "clean.sh"
	}
	script, _ = filepath.Abs(script)
	cmd := exec.Command(bash, append([]string{script}, args...)...)
	cmd.Dir = o.dir
	cmd.Stdin = strings.NewReader(o.stdin)
	home := o.home
	if home == "" {
		home = t.TempDir()
	}
	cmd.Env = append([]string{"PATH=" + bin, "STUB_STATE=" + state, "STUB_DATA=" + o.stubData, "HOME=" + home, "TMPDIR=" + t.TempDir()}, o.env...)
	if !o.noDataEnv {
		cmd.Env = append(cmd.Env, "RATCHET_DATA_DIR="+dataDir)
	}
	b, runErr := cmd.CombinedOutput()
	if r, err := os.ReadFile(filepath.Join(state, "removed")); err == nil {
		removed = strings.Split(strings.TrimSpace(string(r)), "\n")
	}
	for _, kind := range []string{"container", "network", "volume", "image"} {
		ents, _ := os.ReadDir(filepath.Join(state, kind))
		for _, e := range ents {
			kept = append(kept, kind+" "+e.Name())
		}
	}
	sort.Strings(kept)
	return removed, kept, string(b), runErr
}

var baseTools = []string{"bash", "env", "awk", "sha256sum", "cut", "rm", "rmdir", "find", "stat", "cat", "basename", "dirname", "grep", "sed"}

// instance sets up a data dir with an instance id and, when sqlite3 is
// available, a database holding the given Pods (id, owner, slug).
func instance(t *testing.T, id string, pods [][3]string) string {
	t.Helper()
	return instanceSQL(t, id, pods, "")
}

// instanceSQL is instance with extra SQL run after the inserts.
func instanceSQL(t *testing.T, id string, pods [][3]string, extra string) string {
	t.Helper()
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "instance-id"), []byte(id+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if len(pods) > 0 || extra != "" {
		makeDB(t, dir, pods, extra)
	}
	return dir
}

// makeDB writes dir/ratchet.db with a pods table holding pods, then extra SQL.
func makeDB(t *testing.T, dir string, pods [][3]string, extra string) {
	t.Helper()
	sq, err := exec.LookPath("sqlite3")
	if err != nil {
		t.Skip("needs sqlite3")
	}
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	sql := "CREATE TABLE pods (id TEXT PRIMARY KEY, owner_user_id TEXT NOT NULL DEFAULT '', slug TEXT NOT NULL);"
	for _, p := range pods {
		sql += "INSERT INTO pods VALUES ('" + p[0] + "','" + p[1] + "','" + p[2] + "');"
	}
	sql += extra
	if out, err := exec.Command(sq, filepath.Join(dir, "ratchet.db"), sql).CombinedOutput(); err != nil {
		t.Fatalf("sqlite3: %v: %s", err, out)
	}
}

func set(lines []string) map[string]bool {
	m := map[string]bool{}
	for _, l := range lines {
		if l != "" {
			m[l] = true
		}
	}
	return m
}

// TestCleanSelectsOnlyThisInstance (#129): a full clean removes this
// instance's labelled resources, its unlabelled pre-label resources found by
// exact name from its database, and the fixed-name stack; another instance's
// labelled resources (even one whose name collides with a legacy name) and
// unlabelled resources of no known Pod survive. Crypt helpers go before
// their Pods, firewall sidecars after them.
func TestCleanSelectsOnlyThisInstance(t *testing.T) {
	mine, other := "bl129-mine", "bl129-other"
	legacy := key("legacy", "pod-legacy")
	if legacy != "legacy-2b0232aa" { // pinned to podResourceKey by internal/sandbox's TestPodResourceKeyMatchesCleanScript
		t.Fatalf("key = %q", legacy)
	}
	data := instance(t, mine, [][3]string{{"pod-legacy", "u1", "legacy"}, {"pod-plain", "", "plain"}, {"pod-shared", "", "shared"}})
	resources := []res{
		// This instance, labelled.
		{"container", "ratchet-pod-a-1", mine}, {"container", "ratchet-fw-a-1", mine},
		{"container", "ratchet-crypt-a-1", mine}, {"container", "ratchet-du-a-1", mine},
		{"network", "ratchet-net-a-1", mine}, {"volume", "ratchet-ws-a-1", mine},
		// This instance, made before the label.
		{"container", "ratchet-pod-" + legacy, ""}, {"container", "ratchet-crypt-" + legacy, ""},
		{"network", "ratchet-net-" + legacy, ""}, {"volume", "ratchet-ws-" + legacy, ""},
		{"container", "ratchet-pod-plain", ""}, {"volume", "ratchet-ws-plain", ""},
		// Another instance.
		{"container", "ratchet-pod-b-1", other}, {"container", "ratchet-fw-b-1", other},
		{"network", "ratchet-net-b-1", other}, {"volume", "ratchet-ws-drv-x", other},
		{"container", "ratchet-pod-shared", other}, {"volume", "ratchet-ws-shared", other},
		// Nobody's we know of.
		{"volume", "ratchet-ws-stranger", ""}, {"network", "ratchet-net-stranger", ""},
		// The fixed-name stack.
		{"container", "ratchet", ""}, {"container", "ratchet-phonon", ""},
		{"network", "ratchet-net", ""}, {"volume", "ratchet-phonon-cache", ""},
	}
	removed, kept, out := runClean(t, resources, append(baseTools, "sqlite3"), data, "--yes")
	wantRemoved := []string{
		"container ratchet-pod-a-1", "container ratchet-fw-a-1", "container ratchet-crypt-a-1", "container ratchet-du-a-1",
		"network ratchet-net-a-1", "volume ratchet-ws-a-1",
		"container ratchet-pod-" + legacy, "container ratchet-crypt-" + legacy, "network ratchet-net-" + legacy, "volume ratchet-ws-" + legacy,
		"container ratchet-pod-plain", "volume ratchet-ws-plain",
		"container ratchet", "container ratchet-phonon", "network ratchet-net", "volume ratchet-phonon-cache",
	}
	wantKept := []string{
		"container ratchet-fw-b-1", "container ratchet-pod-b-1", "container ratchet-pod-shared",
		"network ratchet-net-b-1", "network ratchet-net-stranger",
		"volume ratchet-ws-drv-x", "volume ratchet-ws-shared", "volume ratchet-ws-stranger",
	}
	got := set(removed)
	for _, w := range wantRemoved {
		if !got[w] {
			t.Errorf("not removed: %s", w)
		}
		delete(got, w)
	}
	for extra := range got {
		t.Errorf("removed something not ours: %s", extra)
	}
	if strings.Join(kept, ",") != strings.Join(wantKept, ",") {
		t.Errorf("kept %v, want %v", kept, wantKept)
	}
	pos := map[string]int{}
	for i, r := range removed {
		pos[r] = i
	}
	for _, k := range []string{"a-1", legacy} {
		if pos["container ratchet-crypt-"+k] > pos["container ratchet-pod-"+k] {
			t.Errorf("crypt helper of %s removed after its Pod: %v", k, removed)
		}
	}
	if pos["container ratchet"] > pos["container ratchet-crypt-a-1"] || pos["container ratchet"] > pos["container ratchet-pod-a-1"] {
		t.Errorf("control plane removed after the Pod containers it could recreate: %v", removed)
	}
	if pos["container ratchet-fw-a-1"] < pos["container ratchet-pod-a-1"] {
		t.Errorf("firewall sidecar removed before the Pod that joins its network namespace: %v", removed)
	}
	if _, err := os.Stat(data); !os.IsNotExist(err) {
		t.Errorf("data dir survived a full clean: %v", err)
	}
	if t.Failed() {
		t.Log(out)
	}
}

// TestCleanKeepDataKeepsVolumes: --keep-data removes this instance's
// containers and networks only, and keeps the data dir.
func TestCleanKeepDataKeepsVolumes(t *testing.T) {
	mine := "bl129-mine"
	data := instance(t, mine, nil)
	removed, kept, _ := runClean(t, []res{
		{"container", "ratchet-pod-a-1", mine}, {"network", "ratchet-net-a-1", mine}, {"volume", "ratchet-ws-a-1", mine},
		{"volume", "ratchet-phonon-cache", ""}, {"container", "ratchet-pod-b-1", "bl129-other"},
	}, baseTools, data, "--keep-data")
	if strings.Join(removed, ",") != "container ratchet-pod-a-1,network ratchet-net-a-1" {
		t.Errorf("removed %v", removed)
	}
	if strings.Join(kept, ",") != "container ratchet-pod-b-1,volume ratchet-phonon-cache,volume ratchet-ws-a-1" {
		t.Errorf("kept %v", kept)
	}
	if _, err := os.Stat(filepath.Join(data, "instance-id")); err != nil {
		t.Errorf("--keep-data removed the data dir: %v", err)
	}
}

// TestCleanWithoutSqliteSkipsLegacyWithNote: with no sqlite3 on PATH the
// labelled resources still go, unlabelled ones stay, and it says why.
func TestCleanWithoutSqliteSkipsLegacyWithNote(t *testing.T) {
	mine := "bl129-mine"
	data := instance(t, mine, nil)
	if err := os.WriteFile(filepath.Join(data, "ratchet.db"), []byte("not read"), 0o600); err != nil {
		t.Fatal(err)
	}
	removed, kept, out := runClean(t, []res{
		{"container", "ratchet-pod-a-1", mine}, {"container", "ratchet-pod-plain", ""},
	}, baseTools, data, "--yes")
	if strings.Join(removed, ",") != "container ratchet-pod-a-1" || strings.Join(kept, ",") != "container ratchet-pod-plain" {
		t.Errorf("removed %v, kept %v", removed, kept)
	}
	if !strings.Contains(out, "sqlite3 not found") {
		t.Errorf("no note about sqlite3:\n%s", out)
	}
}

// TestCleanRefusesMalformedInstanceID: an id that is not label- and
// shell-safe stops the clean before anything is removed.
func TestCleanRefusesMalformedInstanceID(t *testing.T) {
	// An inner space is malformed for Go (which trims only the ends), so it
	// must be for clean.sh too, not squeezed into another id.
	for _, bad := range []string{"x*\n", "bl129 mine\n"} {
		t.Run(strings.TrimSpace(bad), func(t *testing.T) { refusesMalformed(t, bad) })
	}
}

func refusesMalformed(t *testing.T, content string) {
	data := t.TempDir()
	if err := os.WriteFile(filepath.Join(data, "instance-id"), []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
	bin := t.TempDir()
	stub, _ := filepath.Abs("testdata/podman-stub")
	_ = os.Symlink(stub, filepath.Join(bin, "podman"))
	for _, tool := range baseTools {
		if p, err := exec.LookPath(tool); err == nil {
			_ = os.Symlink(p, filepath.Join(bin, tool))
		}
	}
	cmd := exec.Command("bash", "clean.sh", "--yes")
	cmd.Env = []string{"PATH=" + bin, "STUB_STATE=" + t.TempDir(), "RATCHET_DATA_DIR=" + data, "HOME=" + t.TempDir(), "TMPDIR=" + t.TempDir()}
	out, err := cmd.CombinedOutput()
	if err == nil || !strings.Contains(string(out), "malformed instance id") {
		t.Fatalf("err %v, out %s", err, out)
	}
	if _, err := os.Stat(data); err != nil {
		t.Fatalf("data dir removed: %v", err)
	}
}

// TestCleanIgnoresEnvInstanceID (M1): the id comes from this stack's data
// dir only. A RATCHET_INSTANCE_ID in the environment (the Justfile loads the
// shared repo .env) naming another stack selects nothing of that stack's.
func TestCleanIgnoresEnvInstanceID(t *testing.T) {
	mine, other := "bl129-mine", "bl129-other"
	data := instance(t, mine, nil)
	removed, kept, out, err := runCleanWith(t, cleanRun{
		resources: []res{{"container", "ratchet-pod-a-1", mine}, {"container", "ratchet-pod-b-1", other}, {"volume", "ratchet-ws-b-1", other}},
		tools:     baseTools, dataDir: data, env: []string{"RATCHET_INSTANCE_ID=" + other}, args: []string{"--yes"},
	})
	if err != nil {
		t.Fatalf("%v\n%s", err, out)
	}
	if strings.Join(removed, ",") != "container ratchet-pod-a-1" || strings.Join(kept, ",") != "container ratchet-pod-b-1,volume ratchet-ws-b-1" {
		t.Errorf("removed %v, kept %v\n%s", removed, kept, out)
	}
	if !strings.Contains(out, "ignoring RATCHET_INSTANCE_ID") {
		t.Errorf("no note about the ignored variable:\n%s", out)
	}
}

// TestCleanRefusesProdStack (M1, defence in depth): clean.sh stops before
// removing anything when its instance id is the production Quadlet stack's,
// wherever install.sh put that stack's data, or when its data dir is the
// production one.
func TestCleanRefusesProdStack(t *testing.T) {
	mine := "bl129-mine"
	write := func(t *testing.T, path, content string) {
		t.Helper()
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	cases := map[string]func(t *testing.T, home, data string) (env []string, dataDir string){
		"default data dir": func(t *testing.T, home, data string) ([]string, string) {
			write(t, filepath.Join(home, ".local/share/ratchet-podman/data/instance-id"), mine+"\n")
			return nil, data
		},
		"quadlet --data-dir with :Z": func(t *testing.T, home, data string) ([]string, string) {
			write(t, filepath.Join(home, "prod-data/instance-id"), " "+mine+"\n")
			write(t, filepath.Join(home, ".config/containers/systemd/ratchet.container"),
				"[Container]\nVolume=%h/prod-data:/data:Z\nUserNS=keep-id\n")
			return nil, data
		},
		"RATCHET_PODMAN_DATA_DIR": func(t *testing.T, home, data string) ([]string, string) {
			write(t, filepath.Join(home, "elsewhere/instance-id"), mine)
			return []string{"RATCHET_PODMAN_DATA_DIR=" + filepath.Join(home, "elsewhere")}, data
		},
		"prod env file": func(t *testing.T, home, data string) ([]string, string) {
			write(t, filepath.Join(home, ".config/ratchet/ratchet.env"), "RATCHET_AUTH_MODE=fido\nRATCHET_INSTANCE_ID=\""+mine+"\"\n")
			return nil, data
		},
		"data dir is prod's": func(t *testing.T, home, data string) ([]string, string) {
			prod := filepath.Join(home, ".local/share/ratchet-podman/data")
			write(t, filepath.Join(prod, "instance-id"), "prod-id\n")
			return nil, prod
		},
	}
	for name, setup := range cases {
		t.Run(name, func(t *testing.T) {
			home := t.TempDir()
			data := instance(t, mine, nil)
			env, dataDir := setup(t, home, data)
			removed, _, out, err := runCleanWith(t, cleanRun{
				resources: []res{{"container", "ratchet-pod-a-1", mine}, {"volume", "ratchet-ws-a-1", mine}, {"container", "ratchet", ""}},
				tools:     baseTools, dataDir: dataDir, home: home, env: env, args: []string{"--yes"},
			})
			if err == nil || !strings.Contains(out, "refusing to touch the production stack") {
				t.Fatalf("not refused: %v\n%s", err, out)
			}
			if len(removed) != 0 {
				t.Errorf("removed %v before refusing", removed)
			}
			if _, err := os.Stat(filepath.Join(dataDir, "instance-id")); err != nil {
				t.Errorf("data dir touched: %v", err)
			}
		})
	}
	// A different production id is no reason to refuse.
	home := t.TempDir()
	write(t, filepath.Join(home, ".local/share/ratchet-podman/data/instance-id"), "prod-id\n")
	removed, _, out, err := runCleanWith(t, cleanRun{
		resources: []res{{"container", "ratchet-pod-a-1", mine}},
		tools:     baseTools, dataDir: instance(t, mine, nil), home: home, args: []string{"--yes"},
	})
	if err != nil || strings.Join(removed, ",") != "container ratchet-pod-a-1" {
		t.Errorf("distinct prod id: %v, removed %v\n%s", err, removed, out)
	}
}

// TestCleanKeepsLegacyVolumeInUseElsewhere (L1): an unlabelled volume matched
// by name only is kept while a container this run does not remove still
// mounts it (another instance's ownerless Pod with the same slug); one used
// only by containers this run removes goes.
func TestCleanKeepsLegacyVolumeInUseElsewhere(t *testing.T) {
	mine, other := "bl129-mine", "bl129-other"
	data := instance(t, mine, [][3]string{{"pod-plain", "", "plain"}, {"pod-twin", "", "twin"}, {"pod-idle", "", "idle"}})
	removed, kept, out, err := runCleanWith(t, cleanRun{
		resources: []res{
			{"container", "ratchet-pod-plain", ""}, {"volume", "ratchet-ws-plain", ""},
			{"container", "ratchet-pod-elsewhere", other}, {"volume", "ratchet-ws-twin", ""},
			{"volume", "ratchet-ws-idle", ""},
		},
		uses: map[string][]string{
			"ratchet-pod-plain":     {"ratchet-ws-plain"},
			"ratchet-pod-elsewhere": {"ratchet-ws-twin"},
		},
		tools: append(baseTools, "sqlite3"), dataDir: data, args: []string{"--yes"},
	})
	if err != nil {
		t.Fatalf("%v\n%s", err, out)
	}
	got := set(removed)
	for _, w := range []string{"container ratchet-pod-plain", "volume ratchet-ws-plain", "volume ratchet-ws-idle"} {
		if !got[w] {
			t.Errorf("not removed: %s", w)
		}
	}
	if strings.Join(kept, ",") != "container ratchet-pod-elsewhere,volume ratchet-ws-twin" {
		t.Errorf("kept %v\n%s", kept, out)
	}
	if !strings.Contains(out, "keeping unlabelled volume ratchet-ws-twin") {
		t.Errorf("no note about the kept volume:\n%s", out)
	}
}

// TestCleanSkipsInjectedSlug (L2): a slug holding a newline and the field
// separator cannot forge a second record that selects an arbitrary name;
// the row is skipped and reported, and plain rows still work.
func TestCleanSkipsInjectedSlug(t *testing.T) {
	mine := "bl129-mine"
	data := instanceSQL(t, mine, [][3]string{{"pod-plain", "", "plain"}},
		"INSERT INTO pods VALUES ('pod-evil','', 'x' || char(10) || 'ZZ' || char(31) || char(31) || 'victim');"+
			"INSERT INTO pods VALUES ('pod-sp','', ' padded ');")
	removed, kept, out, err := runCleanWith(t, cleanRun{
		resources: []res{
			{"container", "ratchet-pod-plain", ""},
			{"container", "ratchet-pod-victim", ""}, {"volume", "ratchet-ws-victim", ""},
			{"container", "ratchet-pod-x", ""},
		},
		tools: append(baseTools, "sqlite3"), dataDir: data, args: []string{"--yes"},
	})
	if err != nil {
		t.Fatalf("%v\n%s", err, out)
	}
	if strings.Join(removed, ",") != "container ratchet-pod-plain" {
		t.Errorf("removed %v\n%s", removed, out)
	}
	if strings.Join(kept, ",") != "container ratchet-pod-victim,container ratchet-pod-x,volume ratchet-ws-victim" {
		t.Errorf("kept %v", kept)
	}
	if !strings.Contains(out, "skipping 2 Pod(s)") {
		t.Errorf("no note about the skipped rows:\n%s", out)
	}
}

// TestCleanRefusesNestedOrForeignDataDir (F1): the full wipe ends in rm -rf
// of the data dir, so a data dir that contains the production one, sits
// inside it, is $HOME, or is not a Ratchet data dir is refused before
// anything is removed.
func TestCleanRefusesNestedOrForeignDataDir(t *testing.T) {
	cases := map[string]struct {
		dataDir func(home string) string
		want    string
	}{
		"ancestor of prod":   {func(h string) string { return filepath.Join(h, ".local/share/ratchet-podman") }, "contain one another"},
		"descendant of prod": {func(h string) string { return filepath.Join(h, ".local/share/ratchet-podman/data/sub") }, "contain one another"},
		"home":               {func(h string) string { return h }, "contain one another"},
		"home without prod":  {func(h string) string { return h }, "home directory"},
		"not a data dir":     {func(h string) string { return filepath.Join(h, "src") }, "does not look like a Ratchet data dir"},
	}
	for name, c := range cases {
		t.Run(name, func(t *testing.T) {
			home := t.TempDir()
			prod := filepath.Join(home, ".local/share/ratchet-podman/data")
			if name != "home without prod" {
				makeDB(t, prod, [][3]string{{"pod-p", "", "p"}}, "")
				if err := os.WriteFile(filepath.Join(prod, "instance-id"), []byte("prod-id\n"), 0o600); err != nil {
					t.Fatal(err)
				}
			}
			data := c.dataDir(home)
			if err := os.MkdirAll(data, 0o755); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(data, "keep.txt"), []byte("x"), 0o600); err != nil {
				t.Fatal(err)
			}
			removed, _, out, err := runCleanWith(t, cleanRun{
				resources: []res{{"container", "ratchet-pod-p", ""}, {"volume", "ratchet-ws-p", ""}},
				tools:     append(baseTools, "sqlite3"), dataDir: data, home: home, args: []string{"--yes"},
			})
			if err == nil || !strings.Contains(out, c.want) {
				t.Fatalf("not refused (%q): %v\n%s", c.want, err, out)
			}
			if len(removed) != 0 {
				t.Errorf("removed %v before refusing", removed)
			}
			if _, err := os.Stat(filepath.Join(data, "keep.txt")); err != nil {
				t.Errorf("data dir touched: %v", err)
			}
			if name != "home without prod" {
				if _, err := os.Stat(filepath.Join(prod, "ratchet.db")); err != nil {
					t.Errorf("prod database touched: %v", err)
				}
			}
		})
	}
}

// TestCleanKeepsProdLegacyTwins (F2): prod and this instance both have a
// legacy ownerless Pod with the slug "shared", so both derive the unlabelled
// ratchet-*-shared names. Whether prod's Pod was reaped (a volume alone) or
// is still pre-label (its container matches by name), nothing named after a
// prod legacy Pod is taken; this instance's own legacy Pod still goes.
func TestCleanKeepsProdLegacyTwins(t *testing.T) {
	for _, scenario := range []string{"reaped", "pre-label"} {
		t.Run(scenario, func(t *testing.T) {
			home := t.TempDir()
			makeDB(t, filepath.Join(home, ".local/share/ratchet-podman/data"), [][3]string{{"pod-prod-shared", "", "shared"}}, "")
			data := instance(t, "bl129-mine", [][3]string{{"pod-dev-shared", "", "shared"}, {"pod-dev-own", "", "own"}})
			resources := []res{
				{"volume", "ratchet-ws-shared", ""},
				{"container", "ratchet-pod-own", ""}, {"volume", "ratchet-ws-own", ""},
			}
			uses := map[string][]string{"ratchet-pod-own": {"ratchet-ws-own"}}
			if scenario == "pre-label" {
				resources = append(resources, res{"container", "ratchet-pod-shared", ""}, res{"network", "ratchet-net-shared", ""})
				uses["ratchet-pod-shared"] = []string{"ratchet-ws-shared"}
			}
			removed, kept, out, err := runCleanWith(t, cleanRun{
				resources: resources, uses: uses,
				tools: append(baseTools, "sqlite3"), dataDir: data, home: home, args: []string{"--yes"},
			})
			if err != nil {
				t.Fatalf("%v\n%s", err, out)
			}
			if strings.Join(removed, ",") != "container ratchet-pod-own,volume ratchet-ws-own" {
				t.Errorf("removed %v\n%s", removed, out)
			}
			for _, k := range kept {
				if !strings.HasSuffix(k, "-shared") {
					t.Errorf("unexpectedly kept %s", k)
				}
			}
			if !strings.Contains(out, "keeping unlabelled ratchet-ws-shared: the production stack's database derives the same name") {
				t.Errorf("no note for the kept volume:\n%s", out)
			}
			if scenario == "pre-label" && (len(kept) != 3 || !strings.Contains(out, "keeping unlabelled ratchet-pod-shared")) {
				t.Errorf("pre-label twin not kept whole: %v\n%s", kept, out)
			}
		})
	}
}

// TestCleanSkipsLegacyWhenProdDBUnreadable (F2): prod is detected but its
// database cannot be read, so no name-only selection happens at all; the
// labelled resources still go.
func TestCleanSkipsLegacyWhenProdDBUnreadable(t *testing.T) {
	home := t.TempDir()
	prod := filepath.Join(home, ".local/share/ratchet-podman/data")
	if err := os.MkdirAll(prod, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(prod, "ratchet.db"), []byte("not a database"), 0o600); err != nil {
		t.Fatal(err)
	}
	data := instance(t, "bl129-mine", [][3]string{{"pod-dev-own", "", "own"}})
	removed, kept, out, err := runCleanWith(t, cleanRun{
		resources: []res{{"container", "ratchet-pod-a-1", "bl129-mine"}, {"container", "ratchet-pod-own", ""}, {"volume", "ratchet-ws-own", ""}},
		tools:     append(baseTools, "sqlite3"), dataDir: data, home: home, args: []string{"--yes"},
	})
	if err != nil {
		t.Fatalf("%v\n%s", err, out)
	}
	if strings.Join(removed, ",") != "container ratchet-pod-a-1" || strings.Join(kept, ",") != "container ratchet-pod-own,volume ratchet-ws-own" {
		t.Errorf("removed %v, kept %v\n%s", removed, kept, out)
	}
	if !strings.Contains(out, "production stack's database cannot be read") {
		t.Errorf("no note:\n%s", out)
	}
}

// TestCleanProdTwinsWhateverProdID (r3 N1, from the reviewer's probe): prod's
// database is filtered on the slug only, so a prod row with an id outside
// A-Z a-z 0-9 . _ - still protects its ownerless twin, and an owned twin (dev
// restored from a prod backup) is kept through prod's own key hash.
func TestCleanProdTwinsWhateverProdID(t *testing.T) {
	cases := map[string]struct {
		prodPods, devPods [][3]string
		names             []string
	}{
		"prod row odd id":     {[][3]string{{"pod:prod", "", "shared"}}, [][3]string{{"pod-dev", "", "shared"}}, []string{"ratchet-ws-shared"}},
		"owned restored copy": {[][3]string{{"pod-x", "u1", "s"}}, [][3]string{{"pod-x", "u1", "s"}}, []string{"ratchet-ws-" + key("s", "pod-x"), "ratchet-pod-" + key("s", "pod-x")}},
	}
	for name, c := range cases {
		t.Run(name, func(t *testing.T) {
			home := t.TempDir()
			makeDB(t, filepath.Join(home, ".local/share/ratchet-podman/data"), c.prodPods, "")
			data := instance(t, "dev-id", append(c.devPods, [3]string{"pod-own", "", "own"}))
			rs := []res{{"volume", "ratchet-ws-own", ""}}
			for _, n := range c.names {
				k := "volume"
				if strings.HasPrefix(n, "ratchet-pod-") {
					k = "container"
				}
				rs = append(rs, res{k, n, ""})
			}
			removed, _, out, err := runCleanWith(t, cleanRun{resources: rs, tools: append(baseTools, "sqlite3"), dataDir: data, home: home, args: []string{"--yes"}})
			if err != nil {
				t.Fatalf("%v\n%s", err, out)
			}
			if strings.Join(removed, ",") != "volume ratchet-ws-own" {
				t.Errorf("removed %v (want only this instance's own legacy volume)\n%s", removed, out)
			}
		})
	}
}

// TestCleanKeepsQuadletManagedFixedNames (#137): a ratchet / ratchet-phonon
// container carrying Quadlet's PODMAN_SYSTEMD_UNIT label is the production
// stack's and is never removed; with no prod installed the dev network and
// Phonon cache still go.
func TestCleanKeepsQuadletManagedFixedNames(t *testing.T) {
	data := instance(t, "bl137-mine", nil)
	removed, kept, out, err := runCleanWith(t, cleanRun{
		resources: []res{
			{"container", "ratchet", ""}, {"container", "ratchet-phonon", ""},
			{"network", "ratchet-net", ""}, {"volume", "ratchet-phonon-cache", ""},
			{"container", "ratchet-pod-a-1", "bl137-mine"},
		},
		labels: map[string]string{
			"ratchet":        "PODMAN_SYSTEMD_UNIT=ratchet.service\n",
			"ratchet-phonon": "PODMAN_SYSTEMD_UNIT=ratchet-phonon.service\n",
		},
		tools: baseTools, dataDir: data, args: []string{"--yes"},
	})
	if err != nil {
		t.Fatalf("%v\n%s", err, out)
	}
	if strings.Join(removed, ",") != "container ratchet-pod-a-1,network ratchet-net,volume ratchet-phonon-cache" {
		t.Errorf("removed %v\n%s", removed, out)
	}
	if strings.Join(kept, ",") != "container ratchet,container ratchet-phonon" {
		t.Errorf("kept %v", kept)
	}
	for _, note := range []string{"keeping container ratchet: it is the production stack's (Quadlet unit ratchet.service)", "keeping container ratchet-phonon"} {
		if !strings.Contains(out, note) {
			t.Errorf("missing note %q:\n%s", note, out)
		}
	}
}

// TestCleanKeepsProdSharedPiecesWhenInstalled (#137): while a production
// stack is installed (its Quadlet unit or data dir exists), the ratchet-net
// network and ratchet-phonon-cache volume it shares are kept even when its
// containers are down; an unmanaged ratchet container (dev's) still goes.
func TestCleanKeepsProdSharedPiecesWhenInstalled(t *testing.T) {
	for _, how := range []string{"quadlet unit", "data dir"} {
		t.Run(how, func(t *testing.T) {
			home := t.TempDir()
			path := filepath.Join(home, ".config/containers/systemd/ratchet.container")
			content := "[Container]\nVolume=%h/.local/share/ratchet-podman/data:/data\n"
			if how == "data dir" {
				path = filepath.Join(home, ".local/share/ratchet-podman/data/instance-id")
				content = "prod-id\n"
			}
			if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
				t.Fatal(err)
			}
			data := instance(t, "bl137-mine", nil)
			removed, kept, out, err := runCleanWith(t, cleanRun{
				resources: []res{{"container", "ratchet", ""}, {"network", "ratchet-net", ""}, {"volume", "ratchet-phonon-cache", ""}},
				tools:     baseTools, dataDir: data, home: home, args: []string{"--yes"},
			})
			if err != nil {
				t.Fatalf("%v\n%s", err, out)
			}
			if strings.Join(removed, ",") != "container ratchet" || strings.Join(kept, ",") != "network ratchet-net,volume ratchet-phonon-cache" {
				t.Errorf("removed %v, kept %v\n%s", removed, kept, out)
			}
			if !strings.Contains(out, "keeping the ratchet-phonon-cache volume") || !strings.Contains(out, "keeping network ratchet-net") {
				t.Errorf("missing notes:\n%s", out)
			}
			if _, err := os.Stat(data); !os.IsNotExist(err) {
				t.Errorf("dev data dir survived: %v", err)
			}
		})
	}
}

// TestDevRefusesBesideQuadletProd (#137): dev.sh refuses, before replacing
// anything, while a container it would replace belongs to the production
// Quadlet stack; an unmanaged one does not stop it.
func TestDevRefusesBesideQuadletProd(t *testing.T) {
	for _, managed := range []bool{true, false} {
		labels := map[string]string{}
		if managed {
			labels["ratchet"] = "PODMAN_SYSTEMD_UNIT=ratchet.service\n"
		}
		removed, _, out, err := runCleanWith(t, cleanRun{
			script:    "dev.sh",
			resources: []res{{"container", "ratchet", ""}, {"container", "ratchet-socket-proxy", ""}},
			labels:    labels,
			tools:     append(baseTools, "id"), dataDir: t.TempDir(),
		})
		refused := strings.Contains(out, "belongs to the production Quadlet stack")
		if managed && (err == nil || !refused) {
			t.Errorf("managed: not refused: %v\n%s", err, out)
		}
		if !managed && refused {
			t.Errorf("unmanaged: refused:\n%s", out)
		}
		if len(removed) != 0 {
			t.Errorf("managed=%v: removed %v", managed, removed)
		}
	}
}
