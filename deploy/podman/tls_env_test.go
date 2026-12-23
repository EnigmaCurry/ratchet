package podman_test

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// installTools are what install.sh needs beyond the stubbed commands.
var installTools = append(append([]string{}, baseTools...), "id", "mkdir", "mktemp", "chmod", "mv", "install")

// runInstall runs install.sh with the given .env content, against a scratch
// $HOME and stubs for podman, systemctl and loginctl, and returns the
// ratchet.env it wrote ("" when none).
func runInstall(t *testing.T, envFile string, args ...string) (ratchetEnv, stubLog, out string, err error) {
	t.Helper()
	bash, lerr := exec.LookPath("bash")
	if lerr != nil {
		t.Skip("needs bash")
	}
	dir := t.TempDir()
	bin, home := filepath.Join(dir, "bin"), filepath.Join(dir, "home")
	for _, d := range []string{bin, home} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	write := func(name, content string, mode os.FileMode) string {
		p := filepath.Join(dir, name)
		if err := os.WriteFile(p, []byte(content), mode); err != nil {
			t.Fatal(err)
		}
		return p
	}
	for _, name := range []string{"podman", "systemctl", "loginctl"} {
		write("bin/"+name, "#!"+bash+"\necho \"${0##*/} $*\" >>\"$STUB_LOG\"\n", 0o755)
	}
	for _, tool := range installTools {
		p, err := exec.LookPath(tool)
		if err != nil {
			t.Skipf("needs %s", tool)
		}
		if err := os.Symlink(p, filepath.Join(bin, tool)); err != nil {
			t.Fatal(err)
		}
	}
	idOut, ierr := exec.Command("id", "-un").Output()
	if ierr != nil {
		t.Skipf("id -un: %v", ierr)
	}
	user := strings.TrimSpace(string(idOut))
	subids := write("subids", user+":100000:65536\n", 0o644)
	log := filepath.Join(dir, "stub.log")
	script, _ := filepath.Abs("install.sh")
	cmd := exec.Command(bash, append([]string{script, "install", "--port", "8443"}, args...)...)
	cmd.Dir = dir
	cmd.Env = []string{
		"PATH=" + bin, "HOME=" + home, "USER=" + user, "STUB_LOG=" + log,
		"ENV_FILE=" + write(".env", envFile, 0o600),
		"RATCHET_SUBUID_FILE=" + subids, "RATCHET_SUBGID_FILE=" + subids,
		"RATCHET_CGROUP_V2_FILE=" + filepath.Join(dir, "none"),
	}
	b, err := cmd.CombinedOutput()
	env, _ := os.ReadFile(filepath.Join(home, ".config/ratchet/ratchet.env"))
	logged, _ := os.ReadFile(log)
	return string(env), string(logged), string(b), err
}

// TestInstallRefusesFilesModeWithoutPaths (#171): --tls-mode files with either
// path empty stops before anything is built, written or started.
func TestInstallRefusesFilesModeWithoutPaths(t *testing.T) {
	const cert, key = "RATCHET_TLS_CERT_FILE=/data/tls/fullchain.pem\n", "RATCHET_TLS_KEY_FILE=/data/tls/privkey.pem\n"
	for name, tc := range map[string]struct{ env, missing string }{
		"neither":    {"", "RATCHET_TLS_CERT_FILE"},
		"no key":     {cert, "RATCHET_TLS_KEY_FILE"},
		"no cert":    {key, "RATCHET_TLS_CERT_FILE"},
		"blank cert": {"RATCHET_TLS_CERT_FILE=\"  \"\n" + key, "RATCHET_TLS_CERT_FILE"},
	} {
		t.Run(name, func(t *testing.T) {
			got, stubLog, out, err := runInstall(t, tc.env, "--tls-mode", "files", "--domain", "ratchet.example.com")
			if err == nil || !strings.Contains(out, "--tls-mode files needs "+tc.missing) {
				t.Fatalf("not refused: %v\n%s", err, out)
			}
			if got != "" || stubLog != "" {
				t.Errorf("acted before refusing: ran %q, wrote %q", stubLog, got)
			}
		})
	}
	// Other modes do not need them.
	if _, _, out, err := runInstall(t, "", "--domain", "ratchet.example.com"); err != nil {
		t.Errorf("acme-alpn install: %v\n%s", err, out)
	}
}
