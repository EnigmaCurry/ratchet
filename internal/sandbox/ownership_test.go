package sandbox

import (
	"bytes"
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// ownershipTestScript is one of the ownership scripts with /workspace moved to
// ws and the sandbox user's 1000:1000 replaced by owner.
func ownershipTestScript(script, ws, owner string) string {
	return strings.NewReplacer("/workspace", ws, "1000:1000", owner).Replace(script)
}

func runOwnershipScript(t *testing.T, script, ws string) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	owner := fmt.Sprintf("%d:%d", os.Getuid(), os.Getgid())
	cmd := exec.CommandContext(ctx, "/bin/sh", "-c", ownershipTestScript(script, ws, owner))
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("script: %v: %s", err, out)
	}
}

// TestOwnershipScriptWritesNothing (backlog #187) runs the root step itself,
// as the test's own user, on workspaces a bot may have prepared. Its write
// through a symlinked .ratchet is what this shows; that root's rights take it
// further than the bot's is TestOwnershipScriptsAsRoot.
func TestOwnershipScriptWritesNothing(t *testing.T) {
	for _, tc := range []struct {
		name string
		link string // .ratchet's target below the test's directory; "" for none
	}{
		{"no .ratchet", ""},
		{"symlink to a directory", "outside"},
		{"dangling symlink", "missing"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			ws, outside := filepath.Join(dir, "ws"), filepath.Join(dir, "outside")
			for _, d := range []string{ws, outside} {
				if err := os.Mkdir(d, 0o755); err != nil {
					t.Fatal(err)
				}
			}
			want := 0
			if tc.link != "" {
				want = 1
				if err := os.Symlink(filepath.Join(dir, tc.link), filepath.Join(ws, ".ratchet")); err != nil {
					t.Fatal(err)
				}
			}
			runOwnershipScript(t, ownershipScript, ws)
			for d, n := range map[string]int{dir: 2, ws: want, outside: 0} {
				ents, err := os.ReadDir(d)
				if err != nil {
					t.Fatal(err)
				}
				if len(ents) != n {
					t.Errorf("%s holds %v after the root step, want %d entries", d, ents, n)
				}
			}
		})
	}
}

// TestOwnershipScriptOnlyChangesOwners: the commands of the root step, by their
// text. Unlike TestOwnershipScriptsAsRoot it needs nothing of the host. It is
// strict: a new command in the step has to be looked at here.
func TestOwnershipScriptOnlyChangesOwners(t *testing.T) {
	const stat = `$(stat -c '%u:%g' `
	for _, line := range strings.Split(strings.TrimSpace(ownershipScript), "\n") {
		line = strings.TrimSpace(line)
		switch line {
		case "set -eu", "PATH=/usr/sbin:/usr/bin:/sbin:/bin", "export PATH", "fi",
			"mkdir -p /workspace", // the mount point itself
			"chown -hR --from=0:0 1000:1000 /workspace",
			"chown -h 1000:1000 /workspace",
			"chown -h 1000:1000 /workspace/.ratchet 2>/dev/null || true",
			`if [ "` + stat + `/workspace 2>/dev/null || true)" != "1000:1000" ] || [ "` + stat + ownershipMarker + ` 2>/dev/null || true)" != "1000:1000" ]; then`:
		default:
			t.Errorf("root runs %q", line)
		}
	}
}

// TestOwnershipMarker: the sandbox user leaves the marker once, and a
// workspace it cannot be written to does not fail the boot.
func TestOwnershipMarker(t *testing.T) {
	ws := t.TempDir()
	marker := filepath.Join(ws, ".ratchet", "uid")
	runOwnershipScript(t, ownershipMarkerScript, ws) // no .ratchet
	if err := os.Mkdir(filepath.Dir(marker), 0o755); err != nil {
		t.Fatal(err)
	}
	runOwnershipScript(t, ownershipMarkerScript, ws)
	if _, err := os.Stat(marker); err != nil {
		t.Fatalf("no marker: %v", err)
	}
	if err := os.WriteFile(marker, []byte("kept"), 0o644); err != nil {
		t.Fatal(err)
	}
	runOwnershipScript(t, ownershipMarkerScript, ws)
	if b, _ := os.ReadFile(marker); string(b) != "kept" {
		t.Errorf("a good marker was rewritten: %q", b)
	}
}

// TestOwnershipScriptsAsRoot runs both scripts with their real ids, as root
// and uid 1000 of a user namespace, on a tmpfs of its own mount namespace.
// Skipped where the host gives the test's user no such namespace.
func TestOwnershipScriptsAsRoot(t *testing.T) {
	unshare := []string{"--user", "--map-root-user", "--map-auto", "--mount", "/bin/sh", "-euc"}
	const asBot = "setpriv --reuid 1000 --regid 1000 --clear-groups "
	if out, err := exec.Command("unshare", append(unshare, "mount -t tmpfs none /mnt; "+asBot+"true")...).CombinedOutput(); err != nil {
		t.Skipf("no user namespace with uid 1000: %v: %s", err, out)
	}
	const ws = "/mnt/ws"
	run := func(t *testing.T, prepare, check string) string {
		t.Helper()
		ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
		defer cancel()
		// /mnt/img stands for the image's root-owned directories.
		script := `mount -t tmpfs -o mode=755 none /mnt
mkdir /mnt/ws /mnt/img
` + prepare + `
/bin/sh -c "$ROOT_STEP"
` + asBot + `/bin/sh -c "$USER_STEP"
` + check
		cmd := exec.CommandContext(ctx, "unshare", append(unshare, script)...)
		cmd.Env = append(os.Environ(),
			"ROOT_STEP="+ownershipTestScript(ownershipScript, ws, "1000:1000"),
			"USER_STEP="+ownershipTestScript(ownershipMarkerScript, ws, "1000:1000"))
		var stderr bytes.Buffer
		cmd.Stderr = &stderr
		out, err := cmd.Output()
		if err != nil {
			t.Fatalf("%v: %s%s", err, out, stderr.String())
		}
		return strings.TrimSpace(string(out))
	}

	t.Run("symlinked .ratchet", func(t *testing.T) {
		got := run(t, `chown 1000:1000 /mnt/ws; `+asBot+`ln -s /mnt/img /mnt/ws/.ratchet`,
			`find /mnt/img -printf '%P %U:%G\n'; stat -c '%u:%g' /mnt/ws/.ratchet`)
		if want := "0:0\n1000:1000"; got != want {
			t.Errorf("image directory (then .ratchet):\n%s\nwant\n%s", got, want)
		}
	})

	t.Run("symlinked marker", func(t *testing.T) {
		got := run(t, `mkdir /mnt/ws/.ratchet; echo kept > /mnt/img/file; ln -s /mnt/img/file /mnt/ws/.ratchet/uid
chown 1000:1000 /mnt/ws /mnt/ws/.ratchet`,
			`cat /mnt/img/file; stat -c '%u:%g' /mnt/img/file`)
		if want := "kept\n0:0"; got != want {
			t.Errorf("file behind the marker:\n%s\nwant\n%s", got, want)
		}
	})

	t.Run("legacy volume", func(t *testing.T) {
		got := run(t, `mkdir -p /mnt/ws/.ratchet /mnt/ws/a/b; echo x > /mnt/ws/a/b/f; echo x > /mnt/img/f
ln -s /mnt/img /mnt/ws/dir; ln -s /mnt/img/f /mnt/ws/a/file
echo x > /mnt/ws/a/other; chown 1234:1234 /mnt/ws/a/other`,
			`find /mnt/ws ! -user 1000 -printf '%P %U\n'; find /mnt/img ! -user 0; stat -c '%u:%g %n' /mnt/ws/.ratchet/uid`)
		if want := "a/other 1234\n1000:1000 /mnt/ws/.ratchet/uid"; got != want {
			t.Errorf("owners after the fixup:\n%s\nwant\n%s", got, want)
		}
	})

	t.Run("other owner", func(t *testing.T) {
		got := run(t, `mkdir /mnt/ws/.ratchet; echo x > /mnt/ws/.ratchet/uid; chown -R 1234:1234 /mnt/ws/.ratchet`,
			`stat -c '%u:%g' /mnt/ws/.ratchet /mnt/ws/.ratchet/uid`)
		if want := "1000:1000\n1000:1000"; got != want {
			t.Errorf(".ratchet and the marker:\n%s\nwant\n%s", got, want)
		}
	})

	t.Run("done before", func(t *testing.T) {
		got := run(t, `mkdir /mnt/ws/.ratchet; echo x > /mnt/ws/.ratchet/uid; chown -R 1000:1000 /mnt/ws; echo x > /mnt/ws/root`,
			`stat -c '%u' /mnt/ws/root; cat /mnt/ws/.ratchet/uid`)
		if want := "0\nx"; got != want {
			t.Errorf("a marked workspace was fixed again: %q, want %q", got, want)
		}
	})
}
