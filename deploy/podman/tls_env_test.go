package podman_test

import (
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"testing"

	"gopkg.in/yaml.v3"
)

// installTools are what install.sh needs beyond the stubbed commands.
var installTools = append(append([]string{}, baseTools...), "id", "mkdir", "mktemp", "chmod", "mv", "install")

// runInstall runs install.sh with the given .env content, against a scratch
// $HOME and stubs for podman, systemctl and loginctl, and returns the
// ratchet.env it wrote ("" when none).
func runInstall(t *testing.T, envFile string, args ...string) (ratchetEnv, stubLog, out string, err error) {
	t.Helper()
	return runInstallIn(t, t.TempDir(), envFile, args...)
}

// runInstallIn is runInstall with its scratch directory, which has $HOME at
// dir/home.
func runInstallIn(t *testing.T, dir, envFile string, args ...string) (ratchetEnv, stubLog, out string, err error) {
	t.Helper()
	bash, lerr := exec.LookPath("bash")
	if lerr != nil {
		t.Skip("needs bash")
	}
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
		if err := os.Symlink(p, filepath.Join(bin, tool)); err != nil && !os.IsExist(err) {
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
		"PATH=" + bin, "HOME=" + home, "TMPDIR=" + dir, "USER=" + user, "STUB_LOG=" + log,
		"ENV_FILE=" + write(".env", envFile, 0o600),
		"RATCHET_SUBUID_FILE=" + subids, "RATCHET_SUBGID_FILE=" + subids,
		"RATCHET_CGROUP_V2_FILE=" + filepath.Join(dir, "none"),
	}
	b, err := cmd.CombinedOutput()
	env, _ := os.ReadFile(filepath.Join(home, ".config/ratchet/ratchet.env"))
	logged, _ := os.ReadFile(log)
	return string(env), string(logged), string(b), err
}

// notForwarded are the RATCHET_TLS_* variables deliberately kept out of the
// containers.
var notForwarded = map[string]bool{
	// Where ACME keeps its account and certificates. An .env that sets it (for
	// `just run`, say, with a host path) would move that storage inside the
	// container: a path outside the /data volume loses the certificates each
	// time the container is recreated, and one the container user cannot create
	// keeps it restarting. The default, /data/tls/certmagic, is right there.
	"RATCHET_TLS_STORAGE_DIR": true,
}

// serverTLSKeys are the RATCHET_TLS_* variables the server's Go code names.
func serverTLSKeys(t *testing.T) []string {
	t.Helper()
	re := regexp.MustCompile(`"(RATCHET_TLS_[A-Z0-9_]+)"`)
	found := map[string]bool{}
	for _, root := range []string{"../../internal", "../../cmd"} {
		err := filepath.WalkDir(root, func(p string, d fs.DirEntry, err error) error {
			if err != nil || d.IsDir() || !strings.HasSuffix(p, ".go") || strings.HasSuffix(p, "_test.go") {
				return err
			}
			src, err := os.ReadFile(p)
			for _, m := range re.FindAllStringSubmatch(string(src), -1) {
				found[m[1]] = true
			}
			return err
		})
		if err != nil {
			t.Fatal(err)
		}
	}
	for _, k := range []string{"RATCHET_TLS_MODE", "RATCHET_TLS_DOMAIN", "RATCHET_TLS_CERT_FILE", "RATCHET_TLS_KEY_FILE"} {
		if !found[k] {
			t.Fatalf("%s not found in the server's source; is the scan still right?", k)
		}
	}
	var keys []string
	for k := range found {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys
}

// TestTLSEnvForwarded (#171): every RATCHET_TLS_* variable the server reads
// is passed on by the Compose file and the Podman installer, except those in
// notForwarded, which neither passes on.
func TestTLSEnvForwarded(t *testing.T) {
	keys := serverTLSKeys(t)
	for k := range notForwarded {
		if !set(keys)[k] {
			t.Errorf("notForwarded lists %s, which the server does not read", k)
		}
	}

	t.Run("compose", func(t *testing.T) {
		raw, err := os.ReadFile("../docker-compose.yml")
		if err != nil {
			t.Fatal(err)
		}
		var file struct {
			Services map[string]struct {
				Environment map[string]string `yaml:"environment"`
			} `yaml:"services"`
		}
		if err := yaml.Unmarshal(raw, &file); err != nil {
			t.Fatal(err)
		}
		env := file.Services["ratchet"].Environment
		for _, k := range keys {
			if notForwarded[k] {
				if v, ok := env[k]; ok {
					t.Errorf("docker-compose.yml: the ratchet service sets %s=%q; see notForwarded", k, v)
				}
				continue
			}
			if !strings.HasPrefix(env[k], "${"+k+":-") {
				t.Errorf("docker-compose.yml: the ratchet service does not forward %s (got %q)", k, env[k])
			}
		}
	})

	t.Run("podman", func(t *testing.T) {
		vals := map[string]string{"RATCHET_TLS_MODE": "files"}
		envFile := "RATCHET_TLS_MODE=files\n"
		for _, k := range keys {
			if k == "RATCHET_TLS_MODE" {
				continue
			}
			vals[k] = "/data/" + strings.ToLower(k)
			if k == "RATCHET_TLS_DOMAIN" {
				// The installer sets this one from the public hostname.
				vals[k] = "ratchet.example.com"
				envFile += "RATCHET_TRAEFIK_HOST=ratchet.example.com\n"
				continue
			}
			envFile += k + "=" + vals[k] + "\n"
		}
		got, _, out, err := runInstall(t, envFile)
		if err != nil {
			t.Fatalf("%v\n%s", err, out)
		}
		lines := set(strings.Split(got, "\n"))
		for _, k := range keys {
			if notForwarded[k] {
				if strings.Contains(got, k) {
					t.Errorf("install.sh writes %s to ratchet.env; see notForwarded:\n%s", k, got)
				}
				continue
			}
			if !lines[k+"="+vals[k]] {
				t.Errorf("install.sh does not write %s=%s to ratchet.env:\n%s", k, vals[k], got)
			}
		}
	})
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

// TestConfigAsksForTLSFiles (#171): `just config` writes both paths in files
// mode, keeping earlier values, and leaves them out of the other modes.
func TestConfigAsksForTLSFiles(t *testing.T) {
	run := func(t *testing.T, env string) string {
		t.Helper()
		dir := t.TempDir()
		envPath := filepath.Join(dir, ".env")
		if err := os.WriteFile(envPath, []byte(env), 0o600); err != nil {
			t.Fatal(err)
		}
		script, _ := filepath.Abs("../../scripts/config.sh")
		cmd := exec.Command("bash", script, "--defaults")
		cmd.Dir = dir
		for _, name := range []string{"docker", "podman", "systemctl"} {
			if err := os.WriteFile(filepath.Join(dir, name), []byte("#!/bin/sh\nexit 1\n"), 0o755); err != nil {
				t.Fatal(err)
			}
		}
		cmd.Env = []string{"PATH=" + dir + ":" + os.Getenv("PATH"), "HOME=" + dir, "TMPDIR=" + dir, "ENV_FILE=" + envPath,
			"DOCKER_CONTEXT=default", "RATCHET_SKIP_PROBE=1"}
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("config.sh: %v\n%s", err, out)
		}
		got, err := os.ReadFile(envPath)
		if err != nil {
			t.Fatal(err)
		}
		return string(got)
	}
	got := run(t, "RATCHET_RUNTIME=podman\nRATCHET_TLS_MODE=files\nRATCHET_TLS_KEY_FILE=/data/tls/mine.key\n")
	for _, want := range []string{"RATCHET_TLS_CERT_FILE=/data/tls/fullchain.pem\n", "RATCHET_TLS_KEY_FILE=/data/tls/mine.key\n"} {
		if !strings.Contains(got, want) {
			t.Errorf(".env missing %q:\n%s", want, got)
		}
	}
	if got := run(t, "RATCHET_RUNTIME=podman\nRATCHET_TLS_MODE=acme-dns\n"); strings.Contains(got, "RATCHET_TLS_CERT_FILE") {
		t.Errorf("acme-dns wrote a certificate path:\n%s", got)
	}
}
