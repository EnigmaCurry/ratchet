package sandbox

import (
	"context"
	"errors"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"github.com/EnigmaCurry/ratchet/internal/model"
)

// storedAs reads the Pod as p.
func storedAs(p model.Pod) model.PodReader {
	return func(context.Context) (model.Pod, error) { return p, nil }
}

// TestImportAppliesTheManifestFirst: the archive's settings are applied before
// anything of it is in the workspace, so its bootstrap.sh meets the archive's
// mode; when they cannot be applied, nothing is extracted.
func TestImportAppliesTheManifestFirst(t *testing.T) {
	ctx := context.Background()
	const manifest = `{"pod":{}}` + "\nx"
	setup := func(archive string) (*bootHarness, func(apply func(context.Context, model.ArchiveManifest) (model.PodReader, error)) error) {
		h := newBootHarness(t)
		h.g.gated = false
		h.start()
		h.f.mu.Lock()
		h.f.importManifest, h.f.importBoot = "file "+strconv.Itoa(len(manifest))+"\n"+manifest, "from the archive"
		h.f.mu.Unlock()
		return h, func(apply func(context.Context, model.ArchiveManifest) (model.PodReader, error)) error {
			return h.m.ImportWorkspace7z(ctx, h.pod, strings.NewReader(archive), apply)
		}
	}
	extracted := func(h *bootHarness) bool { return h.f.getFS("/workspace/restored.txt") != "" }

	h, imp := setup("archive")
	if err := imp(func(_ context.Context, m model.ArchiveManifest) (model.PodReader, error) {
		if string(m.Data) != manifest || m.Problem != "" || extracted(h) {
			t.Errorf("manifest %q (%s), extracted %v", m.Data, m.Problem, extracted(h))
		}
		h.g.gated = true
		return storedAs(h.pod), nil
	}); err != nil {
		t.Fatal(err)
	}
	h.wantRuns()
	if a := h.g.ask(t, h.pod.ID, model.BootFileBootstrap); a == nil || string(a.Content) != "from the archive" || a.ContainerID == "" || a.Status != model.BootHeldPending {
		t.Fatalf("approval = %+v", a)
	}

	// Mode off: as ever.
	h, imp = setup("archive")
	if err := imp(func(context.Context, model.ArchiveManifest) (model.PodReader, error) { return storedAs(h.pod), nil }); err != nil {
		t.Fatal(err)
	}
	h.f.mu.Lock()
	runs := h.f.bootstrapRuns
	h.f.mu.Unlock()
	if runs != 1 {
		t.Fatalf("bootstrap.sh ran %d times", runs)
	}

	// Refused, or cut off while the settings are read: nothing is extracted.
	h, imp = setup("archive")
	refused := errors.New("refused")
	if err := imp(func(context.Context, model.ArchiveManifest) (model.PodReader, error) { return storedAs(h.pod), refused }); !errors.Is(err, refused) || extracted(h) {
		t.Fatalf("err %v, extracted %v", err, extracted(h))
	}
	h.f.mu.Lock()
	last := h.f.rawExecs[len(h.f.rawExecs)-1].Cmd
	if s := strings.Join(last, " "); !strings.Contains(s, `rm -rf "$1" "$1.d"`) || !strings.Contains(s, "/workspace/.ratchet/import-") {
		t.Errorf("the staged archive was left: last exec %q", s)
	}
	h.f.importManifest = "file 99\nshort"
	h.f.mu.Unlock()
	if err := imp(func(context.Context, model.ArchiveManifest) (model.PodReader, error) {
		t.Error("applied")
		return storedAs(h.pod), nil
	}); err == nil || extracted(h) {
		t.Fatalf("err %v, extracted %v", err, extracted(h))
	}
	h.wantRuns()

	// Cut off half way through the extraction: the mode is there already, and
	// the next start holds what was extracted.
	h, imp = setup("CUT OFF")
	if err := imp(func(context.Context, model.ArchiveManifest) (model.PodReader, error) {
		h.g.gated = true
		return storedAs(h.pod), nil
	}); !errors.Is(err, model.ErrInvalidArchive) {
		t.Fatal(err)
	}
	h.start()
	h.wantRuns()
	h.wantHeld(model.BootHeldPending)
}

// TestImportedScriptMeetsTheArchivesSettings: a restored bootstrap.sh first runs
// in a container with the archive's firewall, env and packages, in a new Pod and
// in one that runs already; without the packages it does not run.
func TestImportedScriptMeetsTheArchivesSettings(t *testing.T) {
	ctx := context.Background()
	strict := &model.PodEgressPolicy{Mode: model.EgressModeStrict, AllowRules: []model.EgressRule{{CIDR: "10.13.17.11/32", Protocol: model.EgressProtoTCP, Port: 3000}}}
	offline := &model.PodEgressPolicy{Mode: model.EgressModeOffline}
	for _, running := range []bool{false, true} {
		for _, c := range []struct {
			what      string
			egress    *model.PodEgressPolicy
			env       map[string]string
			packages  []string
			buildFail bool
		}{
			{what: "strict", egress: strict},
			{what: "offline", egress: offline},
			{what: "env", env: map[string]string{"FROM": "archive"}},
			{what: "packages", packages: []string{"jq"}},
			{what: "all", egress: strict, env: map[string]string{"FROM": "archive"}, packages: []string{"jq"}},
			{what: "all, but the packages cannot be installed", egress: strict, env: map[string]string{"FROM": "archive"}, packages: []string{"jq"}, buildFail: true},
		} {
			t.Run(c.what+", running "+strconv.FormatBool(running), func(t *testing.T) {
				h := newBootHarness(t)
				h.g.gated = false
				if running {
					h.start()
				}
				after := h.pod
				after.EgressPolicy, after.Env, after.ExtraPackages = c.egress, c.env, c.packages
				buildError := ""
				if c.buildFail {
					buildError = "no mirror"
				}
				h.f.mu.Lock()
				h.f.importBoot, h.f.buildStreamErr = "from the archive", buildError
				h.f.bootstrapHook = func() {
					pc, fw := h.f.containers[PodContainerName(after)], h.f.containers[PodFirewallContainerName(after)]
					switch c.egress {
					case strict:
						if fw == nil || pc.networkMode != "container:"+fw.id || len(fw.nftScripts) == 0 || !strings.Contains(fw.nftScripts[len(fw.nftScripts)-1], "10.13.17.11/32") {
							t.Error("bootstrap.sh ran without the archive's firewall")
						}
					case offline:
						if fw != nil || !h.f.networkInternal[PodNetworkName(after)] {
							t.Error("bootstrap.sh ran with a network")
						}
					}
					if c.env != nil && !strings.Contains(strings.Join(pc.env, "\n")+"\n", "FROM=archive\n") {
						t.Errorf("bootstrap.sh ran without the archive's env: %q", pc.env)
					}
					if c.packages != nil && pc.image != PodCustomImageName(after) {
						t.Errorf("bootstrap.sh ran without the archive's packages, in %s", pc.image)
					}
				}
				h.f.mu.Unlock()
				runs := func() int { h.f.mu.Lock(); defer h.f.mu.Unlock(); return h.f.bootstrapRuns }

				err := h.m.ImportWorkspace7z(ctx, h.pod, strings.NewReader("archive"), func(ctx context.Context, _ model.ArchiveManifest) (model.PodReader, error) {
					if h.f.getFS("/workspace/restored.txt") != "" {
						t.Error("extracted already")
					}
					return storedAs(after), h.m.ResetPodVM(ctx, after) // as the server does
				})
				var noPackages *model.ImportPackagesError
				if errors.As(err, &noPackages) != c.buildFail || (c.buildFail && !strings.Contains(noPackages.Cause.Error(), "no mirror")) {
					t.Fatalf("err %v", err)
				}
				if (err != nil && !c.buildFail) || h.f.getFS("/workspace/restored.txt") != "archive" {
					t.Fatalf("err %v, restored %q", err, h.f.getFS("/workspace/restored.txt"))
				}
				if !c.buildFail {
					if runs() != 1 {
						t.Fatalf("bootstrap.sh ran %d times", runs())
					}
					return
				}
				if err := h.m.EnsurePodResources(ctx, after); err == nil || !strings.Contains(err.Error(), "no mirror") || runs() != 0 {
					t.Fatalf("a start without the packages: %v, bootstrap.sh ran %d times", err, runs())
				}
				h.f.mu.Lock()
				h.f.buildStreamErr = ""
				h.f.mu.Unlock()
				if err := h.m.EnsurePodResources(ctx, after); err != nil || runs() != 1 {
					t.Fatalf("the next start: %v, bootstrap.sh ran %d times", err, runs())
				}
			})
		}
	}
}

// TestImportTakesTheOwnersFirewall: one the owner saves after the import stored
// the archive's, and before it starts the Pod with it, counts (the behaviour
// checker's order).
func TestImportTakesTheOwnersFirewall(t *testing.T) {
	ctx := context.Background()
	h := newBootHarness(t)
	h.g.gated = false
	h.start()
	archives, stored := h.pod, h.pod
	archives.EgressPolicy = &model.PodEgressPolicy{Mode: model.EgressModeStandard}
	h.f.mu.Lock()
	h.f.importBoot = "x"
	h.f.bootstrapHook = func() {
		if h.f.containers[PodFirewallContainerName(h.pod)] != nil || !h.f.networkInternal[PodNetworkName(h.pod)] {
			t.Error("bootstrap.sh ran with the archive's firewall, though the owner's is offline")
		}
	}
	h.f.mu.Unlock()
	if err := h.m.ImportWorkspace7z(ctx, h.pod, strings.NewReader("archive"), func(ctx context.Context, _ model.ArchiveManifest) (model.PodReader, error) {
		stored = archives
		if err := h.m.ResetPodVM(ctx, archives); err != nil {
			return nil, err
		}
		stored.EgressPolicy = &model.PodEgressPolicy{Mode: model.EgressModeOffline}
		return func(context.Context) (model.Pod, error) { return stored, nil }, h.m.ResetPodVM(ctx, stored)
	}); err != nil {
		t.Fatal(err)
	}
	h.f.mu.Lock()
	defer h.f.mu.Unlock()
	if h.f.bootstrapRuns != 1 {
		t.Errorf("bootstrap.sh ran %d times", h.f.bootstrapRuns)
	}
}

// TestImportOutlivesTheRequest: a client that gives up during the upload ends the
// import; one that does so later, as in a long build, does not.
func TestImportOutlivesTheRequest(t *testing.T) {
	importIt := func(h *bootHarness, ctx context.Context, apply func()) error {
		h.g.gated = false
		return h.m.ImportWorkspace7z(ctx, h.pod, strings.NewReader("archive"), func(ctx context.Context, _ model.ArchiveManifest) (model.PodReader, error) {
			apply()
			after := h.pod
			after.ExtraPackages = []string{"jq"}
			return storedAs(after), h.m.ResetPodVM(ctx, after)
		})
	}
	h := newBootHarness(t)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	if err := importIt(h, ctx, cancel); err != nil {
		t.Fatal(err)
	}
	if c := h.f.getContainer(PodContainerName(h.pod)); c == nil || c.image != PodCustomImageName(h.pod) || h.f.getFS("/workspace/restored.txt") == "" {
		t.Errorf("container %+v", c)
	}

	h = newBootHarness(t)
	ctx, cancel = context.WithCancel(context.Background())
	defer cancel()
	h.f.shHandler = func(c ExecConfig) (string, string, int, bool) {
		if strings.Contains(strings.Join(c.Cmd, " "), "# ratchet-import-stage") {
			cancel()
		}
		return "", "", 0, false
	}
	if err := importIt(h, ctx, func() { t.Error("applied") }); err == nil || h.f.getFS("/workspace/restored.txt") != "" {
		t.Errorf("err %v", err)
	}
}

// sevenZip is a stand-in for 7-Zip that takes the arguments Ratchet's scripts
// give it; its archives are tar files. With RATCHET_TEST_7Z it is a real one.
const sevenZip = `#!/bin/sh
# x|a -t7z ... ARCHIVE [-oDIR] [-siNAME] [NAME|.] [-x'!NAME'...]
op=$1; names= ; ex= ; si= ; out=.
for a; do case "$a" in
  a|x|-t7z|-aoa|-snl|-mx=5|-bd|-bb0|-y) ;;
  -o*) out=${a#-o} ;;
  -si*) si=${a#-si} ;;
  -x!*) ex="$ex --exclude=./${a#-x!}" ;;
  -xr!*) ex="$ex --exclude=${a#-xr!}" ;;
  *.7z) in=$a ;;
  .) names=. ;;
  *) names="./$a" ;;
esac; done
set -f
if [ "$op" = a ]; then
  if [ -n "$si" ]; then
    d=$(mktemp -d) && cat > "$d/$si" && tar -C "$d" -rf "$in" "./$si"; rc=$?; rm -rf "$d"; exit $rc
  fi
  exec tar -rf "$in" --anchored $ex .
fi
tar -tf "$in" >/dev/null 2>&1 || exit 2
if [ -n "$names" ] && ! tar -tf "$in" | grep -qx "$names/\{0,1\}"; then exit 0; fi
exec tar --no-overwrite-dir -xf "$in" -C "$out" $ex $names
`

// scriptRunner runs a script of the sandbox in this machine's shell, with folder
// ws as /workspace.
func scriptRunner(t *testing.T) func(ws, script, stdin string, args ...string) (string, int) {
	t.Helper()
	sevenz := sevenZip
	if real := os.Getenv("RATCHET_TEST_7Z"); real != "" {
		sevenz = "#!/bin/sh\nexec " + real + " \"$@\"\n"
	}
	bin := t.TempDir()
	if err := os.WriteFile(filepath.Join(bin, "7zz"), []byte(sevenz), 0o755); err != nil {
		t.Fatal(err)
	}
	return func(ws, script, stdin string, args ...string) (string, int) {
		t.Helper()
		cmd := exec.Command("sh", append([]string{"-c", strings.ReplaceAll(script, "/workspace", ws), "sh"}, args...)...)
		cmd.Env = []string{"PATH=" + bin + ":" + os.Getenv("PATH"), "TMPDIR=" + t.TempDir()}
		cmd.Stdin = strings.NewReader(stdin)
		var stderr strings.Builder
		cmd.Stderr = &stderr
		out, err := cmd.Output()
		var ee *exec.ExitError
		if err != nil && !errors.As(err, &ee) {
			t.Fatal(err)
		}
		if stderr.Len() != 0 {
			t.Logf("stderr: %s", stderr.String())
		}
		return string(out), cmd.ProcessState.ExitCode()
	}
}

// putFile writes a file of a workspace.
func putFile(t *testing.T, dir, name, body string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(filepath.Join(dir, name)), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, name), []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
}

// TestImportScripts runs the scripts of an import.
func TestImportScripts(t *testing.T) {
	run := scriptRunner(t)
	pack := func(files func(dir string)) string {
		t.Helper()
		dir := t.TempDir()
		files(dir)
		if os.Getenv("RATCHET_TEST_7Z") != "" {
			// As exportWorkspace7zScript does, but with the manifest in dir.
			out, code := run(dir, `cd /workspace; 7zz a -t7z -mx=5 -snl -bd -bb0 -y .ratchet-out.7z . -x'!.ratchet-out*' >/dev/null && cat .ratchet-out.7z`, "")
			if code != 0 {
				t.Fatalf("pack: exit %d", code)
			}
			return out
		}
		out, err := exec.Command("tar", "-C", dir, "-cf", "-", ".").Output()
		if err != nil {
			t.Fatal(err)
		}
		return string(out)
	}
	put := func(dir, name, body string) { t.Helper(); putFile(t, dir, name, body) }
	const name = model.PodArchiveManifestName
	for _, c := range []struct {
		what  string
		files func(dir string)
		limit string
		data  string // of the manifest
		none  bool   // ArchiveManifest.Problem
	}{
		{"manifest", func(d string) { put(d, name, "{\n}\n") }, "100", "{\n}\n", false},
		{"no manifest", func(string) {}, "100", "", true},
		{"manifest in a subfolder", func(d string) { put(d, "sub/"+name, "{}") }, "100", "", true},
		{"manifest is a folder", func(d string) { put(d, name+"/x", "{}") }, "100", "", true},
		{"manifest is a link", func(d string) { _ = os.Symlink("/etc/passwd", filepath.Join(d, name)) }, "100", "", true},
		{"manifest too large", func(d string) { put(d, name, "123456") }, "5", "", true},
	} {
		ws := t.TempDir()
		staged := filepath.Join(ws, ".ratchet", "import-1.7z")
		archive := pack(func(d string) { put(d, "etc/bootstrap.sh", "echo hi\n"); c.files(d) })
		out, code := run(ws, importStageScript, archive, staged, c.limit)
		m, err := parseStagedManifest([]byte(out))
		if code != 0 || err != nil || string(m.Data) != c.data || (m.Problem != "") != c.none || (m.Data == nil) != c.none {
			t.Errorf("%s: exit %d, %v, data %q, problem %q", c.what, code, err, m.Data, m.Problem)
		}
		if there, _ := os.ReadDir(ws); len(there) != 1 {
			t.Errorf("%s: in the workspace before the settings were applied: %v", c.what, there)
		}
		if _, code := run(ws, importExtractScript, "", staged); code != 0 {
			t.Errorf("%s: extract: exit %d", c.what, code)
		}
		if b, _ := os.ReadFile(filepath.Join(ws, "etc/bootstrap.sh")); string(b) != "echo hi\n" {
			t.Errorf("%s: bootstrap.sh %q", c.what, b)
		}
		if _, err := os.Lstat(filepath.Join(ws, name)); err == nil {
			t.Errorf("%s: the manifest is in the workspace", c.what)
		}
		if left, _ := os.ReadDir(filepath.Join(ws, ".ratchet")); len(left) != 0 {
			t.Errorf("%s: staged files left: %v", c.what, left)
		}
	}
	for stdin, want := range map[string]int{"": 47, "not an archive": 46} {
		ws := t.TempDir()
		if out, code := run(ws, importStageScript, stdin, filepath.Join(ws, ".ratchet", "import-1.7z"), "9"); code != want || out != "" {
			t.Errorf("%q: exit %d, output %q", stdin, code, out)
		}
		if left, _ := os.ReadDir(filepath.Join(ws, ".ratchet")); len(left) != 0 {
			t.Errorf("%q: staged files left: %v", stdin, left)
		}
	}
}

// TestExportPacksOnlyTheServersManifest (the security checker's case): a bot
// plants a manifest, and may take away the write permission of the workspace. The
// backup says what the server says, or nothing.
func TestExportPacksOnlyTheServersManifest(t *testing.T) {
	run := scriptRunner(t)
	const planted, server = `{"pod":{"bash_approval_policy":{"mode":"off"}}}`, `{"pod":{"bash_approval_policy":{"mode":"all"}}}`
	for _, c := range []struct {
		what, manifest string
		folder, chmod  bool
	}{
		{what: "manifest", manifest: server},
		{what: "manifest, folder cannot be written", manifest: server, chmod: true},
		{what: "manifest, a folder is planted", manifest: server, folder: true},
		{what: "no manifest"},
		{what: "no manifest, folder cannot be written", chmod: true},
	} {
		src := t.TempDir()
		if err := os.MkdirAll(filepath.Join(src, ".ratchet"), 0o755); err != nil {
			t.Fatal(err)
		}
		putFile(t, src, "etc/bootstrap.sh", "echo hi\n")
		putFile(t, src, "sub/"+model.PodArchiveManifestName, "a file of the bot's")
		if c.folder {
			putFile(t, src, model.PodArchiveManifestName+"/x", planted)
		} else {
			putFile(t, src, model.PodArchiveManifestName, planted)
		}
		if c.chmod {
			if err := os.Chmod(src, 0o555); err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = os.Chmod(src, 0o755) })
		}
		flag := ""
		if c.manifest != "" {
			flag = "manifest"
		}
		backup, code := run(src, exportWorkspace7zScript, c.manifest, filepath.Join(src, ".ratchet", "export-1.7z"), flag)
		if code != 0 {
			t.Fatalf("%s: export: exit %d", c.what, code)
		}
		if left, _ := os.ReadDir(filepath.Join(src, ".ratchet")); len(left) != 0 {
			t.Errorf("%s: left in the Pod: %v", c.what, left)
		}
		dst := t.TempDir()
		staged := filepath.Join(dst, ".ratchet", "import-1.7z")
		out, code := run(dst, importStageScript, backup, staged, "1000")
		m, err := parseStagedManifest([]byte(out))
		if code != 0 || err != nil || string(m.Data) != c.manifest || (m.Problem != "") != (c.manifest == "") {
			t.Errorf("%s: exit %d, %v: the backup says %q (%s)", c.what, code, err, m.Data, m.Problem)
		}
		if _, code := run(dst, importExtractScript, "", staged); code != 0 {
			t.Errorf("%s: extract: exit %d", c.what, code)
		}
		for name, want := range map[string]string{"etc/bootstrap.sh": "echo hi\n", "sub/" + model.PodArchiveManifestName: "a file of the bot's"} {
			if b, _ := os.ReadFile(filepath.Join(dst, name)); string(b) != want {
				t.Errorf("%s: %s = %q", c.what, name, b)
			}
		}
	}

	// A file that is there already is not added to.
	src := t.TempDir()
	putFile(t, src, ".ratchet/export-1.7z", "planted")
	if out, code := run(src, exportWorkspace7zScript, "", filepath.Join(src, ".ratchet", "export-1.7z"), ""); code != 46 || out != "" {
		t.Errorf("over a planted archive: exit %d, output %q", code, out)
	}
}

// TestExportHandsOverTheManifest: the script gets the manifest and the word for
// it, and a Pod start during the export leaves the staged archive alone.
func TestExportHandsOverTheManifest(t *testing.T) {
	m, f := newTestManager(t, "", nil)
	pod := testPod("manifest")
	for _, c := range []struct{ manifest, flag string }{{`{"pod":{}}`, "manifest"}, {"", ""}} {
		during := int32(-1)
		dst := writerFunc(func(p []byte) (int, error) {
			during = m.getPodState(podKey(pod)).staging.Load()
			return len(p), nil
		})
		if err := m.ExportWorkspace7z(context.Background(), pod, []byte(c.manifest), dst); err != nil {
			t.Fatal(err)
		}
		f.mu.Lock()
		args, stdin := f.exportArgs, f.exportStdin
		f.mu.Unlock()
		if len(args) != 2 || !strings.HasPrefix(args[0], "/workspace/.ratchet/export-") || args[1] != c.flag || stdin != c.manifest {
			t.Errorf("manifest %q: arguments %q, stdin %q", c.manifest, args, stdin)
		}
		if during != 1 {
			t.Errorf("staging = %d during the export", during)
		}
	}
}

// TestImportOverAFolderThatStays (the security checker's case): a bot plants a
// folder that cannot be removed where the cleanup of old imports looks.
func TestImportOverAFolderThatStays(t *testing.T) {
	if os.Getuid() == 0 {
		t.Skip("root can remove it")
	}
	run := scriptRunner(t)
	src, dst := t.TempDir(), t.TempDir()
	putFile(t, src, "a.txt", "a")
	backup, _ := run(src, exportWorkspace7zScript, "{}", filepath.Join(src, ".ratchet", "export-1.7z"), "manifest")
	putFile(t, dst, ".ratchet/import-x/file", "x")
	planted := filepath.Join(dst, ".ratchet", "import-x")
	if err := os.Chmod(planted, 0); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(planted, 0o755) })
	staged := filepath.Join(dst, ".ratchet", "import-1.7z")
	if out, code := run(dst, importStageScript, backup, staged, "1000"); code != 0 || out != "file 2\n{}" {
		t.Errorf("stage: exit %d, output %q", code, out)
	}
	if _, code := run(dst, importExtractScript, "", staged); code != 0 {
		t.Errorf("extract: exit %d", code)
	}
}

// TestImportWithAFolderAtTheManifestPath (the security checker's case): it is the
// Pod's own, and stays.
func TestImportWithAFolderAtTheManifestPath(t *testing.T) {
	run := scriptRunner(t)
	src, dst := t.TempDir(), t.TempDir()
	putFile(t, src, "a.txt", "a")
	putFile(t, dst, model.PodArchiveManifestName+"/x", "x")
	backup, _ := run(src, exportWorkspace7zScript, "", filepath.Join(src, ".ratchet", "export-1.7z"), "")
	staged := filepath.Join(dst, ".ratchet", "import-1.7z")
	if _, code := run(dst, importStageScript, backup, staged, "1000"); code != 0 {
		t.Fatalf("stage: exit %d", code)
	}
	if _, code := run(dst, importExtractScript, "", staged); code != 0 {
		t.Errorf("extract: exit %d", code)
	}
	for _, name := range []string{"a.txt", model.PodArchiveManifestName + "/x"} {
		if _, err := os.Stat(filepath.Join(dst, name)); err != nil {
			t.Error(err)
		}
	}
}

// TestStagedArchivesAreRemoved: an archive whose export or import was killed goes
// at the next import and at the next Pod start, not while one is under way.
func TestStagedArchivesAreRemoved(t *testing.T) {
	run := scriptRunner(t)
	ws := t.TempDir()
	left := func() string {
		var names []string
		entries, _ := os.ReadDir(filepath.Join(ws, ".ratchet"))
		for _, e := range entries {
			names = append(names, e.Name())
		}
		return strings.Join(names, " ")
	}
	plant := func() {
		putFile(t, ws, ".ratchet/import-old.7z", "x")
		putFile(t, ws, ".ratchet/import-old.7z.d/"+model.PodArchiveManifestName, "chats")
		putFile(t, ws, ".ratchet/export-old.7z", "x")
		putFile(t, ws, ".ratchet/keep", "x")
	}
	plant()
	run(ws, importStageScript, "not an archive", filepath.Join(ws, ".ratchet", "import-1.7z"), "9")
	if got := left(); got != "export-old.7z keep" { // that export may be running
		t.Errorf("after an import: %q", got)
	}
	plant()
	run(ws, removeStagedScript, "")
	if got := left(); got != "keep" {
		t.Errorf("after a start: %q", got)
	}

	m, f := newTestManager(t, "", nil)
	pod := testPod("left")
	removes := func() (n int) {
		f.mu.Lock()
		defer f.mu.Unlock()
		for _, ex := range f.rawExecs {
			if s := strings.Join(ex.Cmd, " "); strings.Contains(s, "# ratchet-bootstrap-setup") && strings.Contains(s, removeStagedScript) {
				n++
			}
		}
		return n
	}
	ctx := context.Background()
	if err := m.EnsurePodResources(ctx, pod); err != nil {
		t.Fatal(err)
	}
	if n := removes(); n != 1 {
		t.Errorf("a Pod start removed them %d times", n)
	}
	// The bootstrap of an import: it, or an export, is still under way.
	if err := m.ImportWorkspace7z(ctx, pod, strings.NewReader("archive"), nil); err != nil {
		t.Fatal(err)
	}
	if n := removes(); n != 1 {
		t.Errorf("removed during an import: %d", n)
	}
	if n := m.getPodState(podKey(pod)).staging.Load(); n != 0 {
		t.Errorf("staging = %d after it", n)
	}
	if err := m.ExportWorkspace7z(ctx, pod, nil, io.Discard); err != nil {
		t.Fatal(err)
	}
	if n := m.getPodState(podKey(pod)).staging.Load(); n != 0 {
		t.Errorf("staging = %d after an export", n)
	}
}
