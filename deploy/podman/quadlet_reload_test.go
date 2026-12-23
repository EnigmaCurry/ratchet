package podman_test

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// unitValues returns the values of key in the unit text, in order.
func unitValues(unit, key string) []string {
	var vals []string
	for _, line := range strings.Split(unit, "\n") {
		if v, ok := strings.CutPrefix(line, key+"="); ok {
			vals = append(vals, v)
		}
	}
	return vals
}

// TestInstalledUnitReloads (#174): the installed ratchet unit sends SIGHUP to
// its own container on reload, and Podman's generator, where there is one,
// accepts it and keeps the line. The generator only prints with -dryrun.
func TestInstalledUnitReloads(t *testing.T) {
	dir := t.TempDir()
	if _, _, out, err := runInstallIn(t, dir, "RATCHET_TLS_MODE=selfsigned\n"); err != nil {
		t.Fatalf("install.sh: %v\n%s", err, out)
	}
	units := filepath.Join(dir, "home/.config/containers/systemd")
	b, err := os.ReadFile(filepath.Join(units, "ratchet.container"))
	if err != nil {
		t.Fatal(err)
	}
	unit := string(b)
	name := unitValues(unit, "ContainerName")
	if len(name) != 1 {
		t.Fatalf("ContainerName = %v, want one", name)
	}
	want := "/usr/bin/podman kill --signal HUP " + name[0]
	if got := unitValues(unit, "ExecReload"); len(got) != 1 || got[0] != want {
		t.Fatalf("ExecReload = %q, want %q", got, want)
	}

	var generator string
	for _, p := range []string{"/usr/lib/podman/quadlet", "/usr/libexec/podman/quadlet"} {
		if _, err := os.Stat(p); err == nil {
			generator = p
			break
		}
	}
	if generator == "" {
		t.Log("no quadlet generator here; checked the unit file only")
		return
	}
	cmd := exec.Command(generator, "-dryrun", "-user")
	cmd.Env = append(os.Environ(), "QUADLET_UNIT_DIRS="+units)
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("quadlet -dryrun: %v\n%s", err, out)
	}
	if got := unitValues(string(out), "ExecReload"); len(got) != 1 || got[0] != want {
		t.Fatalf("generated ExecReload = %q, want %q\n%s", got, want, out)
	}
}
