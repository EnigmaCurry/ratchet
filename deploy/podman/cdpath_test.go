package podman_test

import (
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
)

// TestScriptsUnsetCDPATH (#181): every shell script under scripts/ and deploy/
// that changes directory unsets CDPATH first.
func TestScriptsUnsetCDPATH(t *testing.T) {
	cd := regexp.MustCompile(`(?m)^[^#\n]*\bcd\s+["$./-]`)
	seen := 0
	for _, root := range []string{"../../scripts", "../../deploy"} {
		err := filepath.WalkDir(root, func(p string, d fs.DirEntry, err error) error {
			if err != nil || d.IsDir() {
				if d != nil && d.Name() == "testdata" {
					return filepath.SkipDir
				}
				return err
			}
			b, err := os.ReadFile(p)
			if err != nil {
				return err
			}
			shebang, _, _ := strings.Cut(string(b), "\n")
			if !strings.HasSuffix(p, ".sh") && !(strings.HasPrefix(shebang, "#!") && strings.HasSuffix(shebang, "sh")) {
				return nil
			}
			first := cd.FindIndex(b)
			if first == nil {
				return nil
			}
			seen++
			if unset := strings.Index(string(b), "\nunset CDPATH"); unset < 0 || unset > first[0] {
				t.Errorf("%s changes directory without unsetting CDPATH first", p)
			}
			return nil
		})
		if err != nil {
			t.Fatal(err)
		}
	}
	if seen < 6 {
		t.Errorf("only %d scripts with a cd found", seen)
	}
}

// TestMatrixTestIgnoresCDPATH (#181): run by a relative path, matrix-test.sh
// works in its own checkout, not in one an exported CDPATH leads to. It stops
// at the stub go.
func TestMatrixTestIgnoresCDPATH(t *testing.T) {
	script, err := os.ReadFile("../../scripts/matrix-test.sh")
	if err != nil {
		t.Fatal(err)
	}
	checkout, decoy, bin := t.TempDir(), t.TempDir(), t.TempDir()
	for _, d := range []string{checkout, decoy} {
		if err := os.Mkdir(filepath.Join(d, "scripts"), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	for p, s := range map[string]string{
		filepath.Join(checkout, "scripts/matrix-test.sh"): string(script),
		filepath.Join(bin, "go"):                          "#!/bin/sh\npwd -P > \"$PWD_LOG\"\nexit 1\n",
		filepath.Join(bin, "podman"):                      "#!/bin/sh\nexit 1\n",
	} {
		if err := os.WriteFile(p, []byte(s), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	log := filepath.Join(t.TempDir(), "pwd")
	cmd := exec.Command("bash", "scripts/matrix-test.sh")
	cmd.Dir = checkout
	cmd.Env = []string{"PATH=" + bin + ":" + os.Getenv("PATH"), "HOME=" + t.TempDir(), "TMPDIR=" + t.TempDir(), "CDPATH=" + decoy, "PWD_LOG=" + log}
	out, _ := cmd.CombinedOutput()
	got, _ := os.ReadFile(log)
	want, _ := filepath.EvalSymlinks(checkout)
	if strings.TrimSpace(string(got)) != want {
		t.Errorf("ran in %q, want %s\n%s", got, want, out)
	}
}
