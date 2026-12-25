package sandbox

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/EnigmaCurry/ratchet/internal/model"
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
			`t=; command -v timeout >/dev/null && t="timeout -s KILL 7200"`,
			"$t chown -hR --from=0:0 1000:1000 /workspace",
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

// The walk of the root step is killed when it takes too long, and the step fails. An image
// without timeout can do it too.
func TestOwnershipScriptHasALimit(t *testing.T) {
	owner := fmt.Sprintf("%d:%d", os.Getuid(), os.Getgid())
	run := func(t *testing.T, replace ...string) (int, time.Duration) {
		t.Helper()
		script := ownershipScript
		for i := 0; i < len(replace); i += 2 {
			if strings.Count(script, replace[i]) != 1 {
				t.Fatalf("%q is not in the script once", replace[i])
			}
			script = strings.Replace(script, replace[i], replace[i+1], 1)
		}
		ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
		defer cancel()
		cmd := exec.CommandContext(ctx, "/bin/sh", "-c", ownershipTestScript(script, t.TempDir(), owner))
		start := time.Now()
		_ = cmd.Run()
		return cmd.ProcessState.ExitCode(), time.Since(start)
	}
	if code, took := run(t, "KILL 7200", "KILL 1", "chown -hR --from=0:0 1000:1000 /workspace", "sleep 15"); code != 137 || took < time.Second || took > 10*time.Second {
		t.Errorf("exit %d after %s, want 137 after 1 s", code, took)
	}
	if code, _ := run(t, "command -v timeout", "command -v no-such-program"); code != 0 {
		t.Errorf("without timeout: exit %d", code)
	}
}

// The root step took too long. Nothing of the Pod's own starts, and the next try can do it.
// If nothing ended the step, its container is gone.
func TestOwnershipStepTakesTooLong(t *testing.T) {
	defer func(a, b time.Duration) { ownershipTimeout, bootstrapRetryBase = a, b }(ownershipTimeout, bootstrapRetryBase)
	bootstrapRetryBase = 0
	ctx := t.Context()
	const want = "the workspace ownership fixup did not finish within 200ms"
	for name, tc := range map[string]struct {
		killed, imports bool
	}{
		"killed by timeout":                   {killed: true},
		"killed by timeout, in an import":     {killed: true, imports: true},
		"not ended by anything":               {},
		"not ended by anything, in an import": {imports: true},
	} {
		t.Run(name, func(t *testing.T) {
			h := newBootHarness(t)
			h.g.gated = false
			h.write("echo hello")
			start := func() error { return h.m.EnsurePodResources(ctx, h.pod) }
			if tc.imports {
				h.start()
				start = func() error {
					return h.m.ImportWorkspace7z(ctx, h.pod, strings.NewReader("archive"), func(context.Context, model.ArchiveManifest) (model.PodReader, error) {
						return storedAs(h.pod), nil
					})
				}
			}
			h.f.mu.Lock()
			ran := h.f.bootstrapRuns
			h.f.mu.Unlock()

			var statusMu sync.Mutex
			shown, state := "", ""
			h.m.SetVMStatusCallback(func(st model.PodVMStatus) {
				statusMu.Lock()
				defer statusMu.Unlock()
				shown, state = st.Error, st.State
			})
			free := make(chan struct{})
			ownershipTimeout = 200 * time.Millisecond
			h.f.mu.Lock()
			if tc.killed {
				h.f.shHandler = func(cfg ExecConfig) (string, string, int, bool) {
					if !ownershipFixupExec(cfg) {
						return "", "", 0, false
					}
					time.Sleep(250 * time.Millisecond)
					return "", "", 137, true
				}
			} else {
				ownershipTimeout -= svcExecSlack
				h.f.streamHandler = func(cfg ExecConfig, _ io.Reader, _ io.Writer) bool {
					if !ownershipFixupExec(cfg) {
						return false
					}
					<-free
					return true
				}
			}
			h.f.mu.Unlock()
			err := start()
			close(free)
			text := want
			if !tc.killed {
				text = "the workspace ownership fixup did not finish within " + ownershipTimeout.String()
			}
			if err == nil || err.Error() != text || !errors.Is(err, context.DeadlineExceeded) {
				t.Fatalf("%v, want %q", err, text)
			}
			statusMu.Lock()
			if !tc.imports && shown != text || tc.imports && !tc.killed && shown != text {
				t.Errorf("the status shows %q", shown)
			}
			if !tc.killed && state != "reaped" {
				t.Errorf("the container is gone, but the status is %q", state)
			}
			statusMu.Unlock()
			if h.f.has(PodContainerName(h.pod)) != tc.killed {
				t.Errorf("container there %v, want %v", !tc.killed, tc.killed)
			}
			h.f.mu.Lock()
			if h.f.bootstrapRuns != ran {
				t.Error("bootstrap.sh ran although the step before it had failed")
			}
			h.f.shHandler, h.f.streamHandler = nil, nil
			h.f.mu.Unlock()

			if err := start(); err != nil {
				t.Fatalf("the next try: %v", err)
			}
			h.f.mu.Lock()
			runs := 1
			if tc.imports && !tc.killed {
				runs = 2 // the import starts a container first
			}
			if got := h.f.bootstrapRuns - ran; got != runs {
				t.Errorf("bootstrap.sh ran %d times in the next try, want %d", got, runs)
			}
			h.f.mu.Unlock()
			if ps := h.m.getPodState(podKey(h.pod)); ps.bootPending != nil {
				t.Error("the boot is still not finished")
			}
		})
	}
}

// What kills the step early, such as a lack of memory, is a failure like another.
func TestOwnershipStepKilledEarly(t *testing.T) {
	h := newBootHarness(t)
	h.g.gated = false
	h.f.shHandler = func(cfg ExecConfig) (string, string, int, bool) {
		return "", "", 137, ownershipFixupExec(cfg)
	}
	if err := h.m.EnsurePodResources(t.Context(), h.pod); err == nil || !definiteBootFailure(err) || !strings.Contains(err.Error(), "failed (exit 137)") {
		t.Errorf("%v", err)
	}
}
