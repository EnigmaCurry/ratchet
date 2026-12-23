package sandbox

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"github.com/EnigmaCurry/ratchet/internal/model"
)

// TestImportAppliesTheManifestFirst: the archive's settings are applied before
// anything of it is in the workspace, so its bootstrap.sh meets the archive's
// mode; when they cannot be applied, nothing is extracted.
func TestImportAppliesTheManifestFirst(t *testing.T) {
	ctx := context.Background()
	const manifest = `{"pod":{}}` + "\nx"
	setup := func(archive string) (*bootHarness, func(apply func(context.Context, model.ArchiveManifest) error) error) {
		h := newBootHarness(t)
		h.g.gated = false
		h.start()
		h.f.mu.Lock()
		h.f.importManifest, h.f.importBoot = "file "+strconv.Itoa(len(manifest))+"\n"+manifest, "from the archive"
		h.f.mu.Unlock()
		return h, func(apply func(context.Context, model.ArchiveManifest) error) error {
			return h.m.ImportWorkspace7z(ctx, h.pod, strings.NewReader(archive), apply)
		}
	}
	extracted := func(h *bootHarness) bool { return h.f.getFS("/workspace/restored.txt") != "" }

	h, imp := setup("archive")
	if err := imp(func(_ context.Context, m model.ArchiveManifest) error {
		if string(m.Data) != manifest || m.Problem != "" || extracted(h) {
			t.Errorf("manifest %q (%s), extracted %v", m.Data, m.Problem, extracted(h))
		}
		h.g.gated = true
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	h.wantRuns()
	if a := h.g.ask(t, h.pod.ID, model.BootFileBootstrap); a == nil || string(a.Content) != "from the archive" || a.ContainerID == "" || a.Status != model.BootHeldPending {
		t.Fatalf("approval = %+v", a)
	}

	// Mode off: as ever.
	h, imp = setup("archive")
	if err := imp(func(context.Context, model.ArchiveManifest) error { return nil }); err != nil {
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
	if err := imp(func(context.Context, model.ArchiveManifest) error { return refused }); !errors.Is(err, refused) || extracted(h) {
		t.Fatalf("err %v, extracted %v", err, extracted(h))
	}
	h.f.mu.Lock()
	last := h.f.rawExecs[len(h.f.rawExecs)-1].Cmd
	if s := strings.Join(last, " "); !strings.Contains(s, `rm -rf "$1" "$1.d"`) || !strings.Contains(s, "/workspace/.ratchet/import-") {
		t.Errorf("the staged archive was left: last exec %q", s)
	}
	h.f.importManifest = "file 99\nshort"
	h.f.mu.Unlock()
	if err := imp(func(context.Context, model.ArchiveManifest) error { t.Error("applied"); return nil }); err == nil || extracted(h) {
		t.Fatalf("err %v, extracted %v", err, extracted(h))
	}
	h.wantRuns()

	// Cut off half way through the extraction: the mode is there already, and
	// the next start holds what was extracted.
	h, imp = setup("CUT OFF")
	if err := imp(func(context.Context, model.ArchiveManifest) error { h.g.gated = true; return nil }); !errors.Is(err, model.ErrInvalidArchive) {
		t.Fatal(err)
	}
	h.start()
	h.wantRuns()
	h.wantHeld(model.BootHeldPending)
}

// TestImportScripts runs the scripts of an import with a stand-in for 7-Zip that
// takes the same arguments.
func TestImportScripts(t *testing.T) {
	sevenz := `#!/bin/sh
# x -t7z -aoa -bd -bb0 -y ARCHIVE -oDIR [NAME] [-x'!NAME'...], the archive is a tar
names= ; ex=
for a; do case "$a" in
  x|-t7z|-aoa|-bd|-bb0|-y) ;;
  -o*) out=${a#-o} ;;
  -x!*) ex="$ex --exclude=./${a#-x!}" ;;
  -xr!*) ex="$ex --exclude=${a#-xr!}" ;;
  *.7z) in=$a ;;
  *) names="./$a" ;;
esac; done
tar -tf "$in" >/dev/null 2>&1 || exit 2
if [ -n "$names" ] && ! tar -tf "$in" | grep -qx "$names/\{0,1\}"; then exit 0; fi
set -f
exec tar -xf "$in" -C "$out" $ex $names
`
	if real := os.Getenv("RATCHET_TEST_7Z"); real != "" { // a real 7-Zip, which then also packs
		sevenz = "#!/bin/sh\nexec " + real + " \"$@\"\n"
	}
	bin := t.TempDir()
	if err := os.WriteFile(filepath.Join(bin, "7zz"), []byte(sevenz), 0o755); err != nil {
		t.Fatal(err)
	}
	run := func(ws, script, stdin string, args ...string) (string, int) {
		t.Helper()
		cmd := exec.Command("sh", append([]string{"-c", strings.ReplaceAll(script, "/workspace", ws), "sh"}, args...)...)
		cmd.Env = []string{"PATH=" + bin + ":" + os.Getenv("PATH")}
		cmd.Stdin = strings.NewReader(stdin)
		out, err := cmd.Output()
		var ee *exec.ExitError
		if err != nil && !errors.As(err, &ee) {
			t.Fatal(err)
		}
		return string(out), cmd.ProcessState.ExitCode()
	}
	pack := func(files func(dir string)) string {
		t.Helper()
		dir := t.TempDir()
		files(dir)
		if os.Getenv("RATCHET_TEST_7Z") != "" {
			// As exportWorkspace7zScript does.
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
	put := func(dir, name, body string) {
		t.Helper()
		if err := os.MkdirAll(filepath.Dir(filepath.Join(dir, name)), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, name), []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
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
