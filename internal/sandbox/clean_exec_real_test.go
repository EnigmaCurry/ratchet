package sandbox

import (
	"bytes"
	"context"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/EnigmaCurry/ratchet/internal/config"
	"github.com/EnigmaCurry/ratchet/internal/model"
)

// cleanExecTestImage is capsTestImage's base plus tmux and 7zip, so the
// terminal and 7z paths run too.
func cleanExecTestImage(t *testing.T) string {
	t.Helper()
	const img = "localhost/ratchet-cleanexec:trixie"
	if exec.Command("podman", "image", "inspect", img).Run() == nil {
		return img
	}
	dir := t.TempDir()
	containerfile := `FROM docker.io/library/debian:trixie-slim
RUN apt-get update -qq && DEBIAN_FRONTEND=noninteractive apt-get install -y -qq --no-install-recommends \
      nftables python3 gocryptfs fuse3 tini libcap2-bin tmux 7zip >/dev/null \
 && rm -rf /var/lib/apt/lists/* \
 && groupadd -g 1000 ratchet && useradd -u 1000 -g 1000 -M -d /workspace/home -s /bin/bash ratchet \
 && (grep -qxF user_allow_other /etc/fuse.conf || echo user_allow_other >> /etc/fuse.conf)
USER 1000:1000
ENTRYPOINT ["/usr/bin/tini", "--"]
`
	if err := os.WriteFile(filepath.Join(dir, "Containerfile"), []byte(containerfile), 0o644); err != nil {
		t.Fatal(err)
	}
	if out, err := exec.Command("podman", "build", "-q", "-t", img, dir).CombinedOutput(); err != nil {
		t.Skipf("cannot build clean-exec test image (%v): %s", err, lastLines(out, 5))
	}
	return img
}

// plantedNames are the programs the test plants in the bot's ~/.local/bin,
// the first entry of the Pod's PATH: the interpreters the server-side execs
// run (python3, bash, sh) and tools their scripts call by name.
var plantedNames = []string{"python3", "bash", "sh", "tmux", "awk", "tr", "cat", "kill", "mv", "rm", "find", "mkdir", "chmod", "7z", "7zz"}

// TestServerExecsIgnorePlantedInterpretersOnPodmanReal (backlog #118): a bot
// plants python3, bash, sh and the tools server-side scripts call in
// ~/.local/bin, and python3 startup hooks (a user-site .pth, a json.py in
// /workspace); each planted program or hook logs its call and sleeps for ten
// minutes.
// Every server-side exec (workspace listing, stat, ranged read, workspace ops,
// process list and kill, secret-target inspection and write, workspace write,
// PATH scan, terminal check and stop, bot workspace rename, 7z export and
// import) still works, runs the real interpreter, never calls a planted
// program and releases ps.mu promptly. Skipped under -short or without
// Podman.
func TestServerExecsIgnorePlantedInterpretersOnPodmanReal(t *testing.T) {
	if testing.Short() {
		t.Skip("real Podman test skipped with -short")
	}
	if _, err := exec.LookPath("podman"); err != nil {
		t.Skip("needs podman")
	}
	img := cleanExecTestImage(t)
	sock := startTestPodmanService(t)

	slug := "bl118-" + strconv.FormatInt(time.Now().UnixNano(), 36)
	pod := model.Pod{ID: "pod-" + slug, Slug: slug, EgressPolicy: &model.PodEgressPolicy{Mode: model.EgressModeOffline}}
	var m *SandboxManager
	t.Cleanup(func() {
		removeRealPod(pod)
		if m != nil {
			m.docker.transport.CloseIdleConnections()
		}
	})
	mgr, err := NewManager(config.Config{DockerHost: "unix://" + sock, SandboxImage: strings.TrimPrefix(img, "localhost/")})
	if err != nil {
		t.Fatal(err)
	}
	m = mgr
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	defer cancel()

	// Set up with the bot's own commands before anything is planted.
	res, err := m.RunBash(ctx, model.BashRequest{Pod: pod, BotID: "b", WaitSeconds: 30, Command: `set -e
mkdir -p /workspace/d /workspace/d/sub /workspace/bots/b
printf 'hello-118\n' > /workspace/d/a.txt
printf 'move-me\n' > /workspace/d/m.txt
printf 'delete-me\n' > /workspace/d/x.txt
tmux -S ` + webTermTmuxSocket + ` new-session -d -s main 'sleep 900'
tmux -S ` + webTermTmuxSocket + ` has-session -t main`})
	if err != nil || res.ExitCode != 0 {
		t.Fatalf("setup: %+v %v", res, err)
	}
	bg, err := m.RunBash(ctx, model.BashRequest{Pod: pod, BotID: "b", Command: "sleep 1118", Background: true})
	if err != nil || !bg.Backgrounded {
		t.Fatalf("background: %+v %v", bg, err)
	}

	// podExec runs a script with absolute paths only, as the sandbox user,
	// so it never runs a planted program.
	podExec := func(script string) string {
		t.Helper()
		out, err := exec.Command("podman", "--url", "unix://"+sock, "exec", "--user", sandboxUserSpec,
			"--env", rootExecPath, PodContainerName(pod), "/bin/sh", "-c", script).CombinedOutput()
		if err != nil {
			t.Fatalf("podman exec %q: %v: %s", script, err, out)
		}
		return strings.TrimSpace(string(out))
	}
	var plant strings.Builder
	plant.WriteString("set -e; /bin/mkdir -p /workspace/home/.local/bin; cd /workspace/home/.local/bin\n")
	for _, n := range plantedNames {
		plant.WriteString("printf '#!/bin/sh\\necho \"$0 $*\" >> /tmp/planted-hits\\nexec /bin/sleep 600\\n' > " + n + "\n")
		plant.WriteString("/bin/chmod 0755 " + n + "\n")
	}
	podExec(plant.String())
	// The Pod's own PATH now finds the planted interpreters first.
	if got := podExec(`PATH=$(/usr/bin/env -i /bin/cat /proc/1/environ | /usr/bin/tr '\0' '\n' | /bin/sed -n 's/^PATH=//p'); command -v python3; command -v bash; command -v sh`); got != "/workspace/home/.local/bin/python3\n/workspace/home/.local/bin/bash\n/workspace/home/.local/bin/sh" {
		t.Fatalf("the planted programs do not shadow the system ones on the Pod's PATH:\n%s", got)
	}

	// python3's own startup hooks, in the bot-writable HOME and /workspace:
	// a user-site .pth line and a json.py shadowing the stdlib module (on
	// sys.path[0], the cwd, for python3 -c and -). Each logs PLANTED-PY and
	// sleeps for ten minutes, or, with PLANT_PROBE=1, just says it ran.
	hook := func(tag string) string {
		return `import os, sys, time
open("/tmp/planted-hits", "a").write("PLANTED-PY ` + tag + ` " + " ".join(sys.argv) + "\n") if os.environ.get("PLANT_PROBE") != "1" else print("` + tag + `-live")
os.environ.get("PLANT_PROBE") == "1" or time.sleep(600)
`
	}
	pyVer := podExec(`/usr/bin/python3 -I -c 'import sys; print("%d.%d" % sys.version_info[:2])'`)
	site := "/workspace/home/.local/lib/python" + pyVer + "/site-packages"
	podExec(`/bin/mkdir -p ` + site + ` && cat > /workspace/plantedhook.py <<'EOF'
` + hook("pth") + `EOF
cat > /workspace/json.py <<'EOF'
` + hook("json") + `EOF
echo 'import plantedhook' > ` + site + `/zz-planted.pth
printf 'import sys; sys.path.insert(0, "/workspace")\n' > ` + site + `/aa-path.pth`)
	// Both hooks are live for a plain python3 run as the bot.
	if got := podExec(`cd /workspace && HOME=/workspace/home PLANT_PROBE=1 /usr/bin/python3 -c 'import json'`); got != "pth-live\njson-live" {
		t.Fatalf("the planted python3 hooks are not live:\n%s", got)
	}

	ps := m.getPodState(podKey(pod))
	step := func(name string, fn func(ctx context.Context) error) {
		t.Helper()
		sctx, scancel := context.WithTimeout(ctx, 60*time.Second)
		defer scancel()
		start := time.Now()
		err := fn(sctx)
		took := time.Since(start)
		if err != nil {
			t.Fatalf("%s: %v (after %s)", name, err, took.Round(time.Millisecond))
		}
		if took > 20*time.Second {
			t.Fatalf("%s took %s", name, took.Round(time.Millisecond))
		}
		if !ps.mu.TryLock() {
			t.Fatalf("%s returned with ps.mu still held", name)
		}
		ps.mu.Unlock()
		t.Logf("%s: ok in %s", name, took.Round(time.Millisecond))
	}

	step("ListWorkspaceDir", func(ctx context.Context) error {
		ents, err := m.ListWorkspaceDir(ctx, pod, "/workspace/d")
		if err != nil {
			return err
		}
		var names []string
		for _, e := range ents {
			names = append(names, e.Name)
		}
		if got := strings.Join(names, ","); !strings.Contains(got, "a.txt") || !strings.Contains(got, "sub") {
			t.Fatalf("ListWorkspaceDir = %s", got)
		}
		return nil
	})
	step("StatWorkspaceFile", func(ctx context.Context) error {
		st, err := m.StatWorkspaceFile(ctx, pod, "/workspace/d/a.txt")
		if err == nil && (st.IsDir || st.Size != int64(len("hello-118\n"))) {
			t.Fatalf("StatWorkspaceFile = %+v", st)
		}
		return err
	})
	step("OpenWorkspaceFileRange", func(ctx context.Context) error {
		rc, err := m.OpenWorkspaceFileRange(ctx, pod, "/workspace/d/a.txt", 6, 3)
		if err != nil {
			return err
		}
		defer rc.Close()
		b, err := io.ReadAll(rc)
		if err == nil && string(b) != "118" {
			t.Fatalf("OpenWorkspaceFileRange read %q", b)
		}
		return err
	})
	step("RenameWorkspacePath", func(ctx context.Context) error {
		_, err := m.RenameWorkspacePath(ctx, pod, "/workspace/d/a.txt", "b.txt")
		return err
	})
	step("MoveWorkspacePaths", func(ctx context.Context) error {
		_, err := m.MoveWorkspacePaths(ctx, pod, []string{"/workspace/d/m.txt"}, "/workspace/d/sub")
		return err
	})
	step("DeleteWorkspacePaths", func(ctx context.Context) error {
		_, err := m.DeleteWorkspacePaths(ctx, pod, []string{"/workspace/d/x.txt"})
		return err
	})
	if got := podExec(`cd /workspace/d && echo *; echo sub/*`); got != "b.txt sub\nsub/m.txt" {
		t.Fatalf("after the workspace ops:\n%s", got)
	}
	step("WriteWorkspaceFile", func(ctx context.Context) error {
		_, err := m.WriteWorkspaceFile(ctx, pod, "/workspace/d/w.txt", strings.NewReader("written-118"))
		return err
	})
	step("InspectSecretTarget", func(ctx context.Context) error {
		info, err := m.InspectSecretTarget(ctx, pod, "/workspace/d/new/.env")
		if err == nil && (info.Exists || !info.Writable) {
			t.Fatalf("InspectSecretTarget = %+v", info)
		}
		return err
	})
	step("WriteSecretBytes", func(ctx context.Context) error {
		return m.WriteSecretBytes(ctx, pod, "/workspace/.env", []byte("TOKEN=118\n"))
	})
	if got := podExec(`/bin/cat /workspace/d/w.txt; echo; /bin/cat /workspace/.env`); got != "written-118\nTOKEN=118" {
		t.Fatalf("after the writes:\n%s", got)
	}
	var target int
	step("PodTop", func(ctx context.Context) error {
		st, err := m.PodTop(ctx, pod)
		if err != nil {
			return err
		}
		for _, p := range st.Processes {
			if p.PID > 0 && strings.TrimSpace(p.Command) == "sleep 1118" {
				target = p.PID
			}
		}
		if target == 0 {
			t.Fatalf("PodTop did not list the background job: %+v", st.Processes)
		}
		return nil
	})
	step("KillPodPID", func(ctx context.Context) error {
		return m.KillPodPID(ctx, pod, target, "TERM")
	})
	for deadline := time.Now().Add(10 * time.Second); ; {
		if podExec(`[ -e /proc/`+strconv.Itoa(target)+` ] && /bin/grep -q '^State:.*Z' /proc/`+strconv.Itoa(target)+`/status 2>/dev/null && echo zombie || { [ -e /proc/`+strconv.Itoa(target)+` ] && echo alive || echo gone; }`) != "alive" {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("pid %d survived KillPodPID", target)
		}
		time.Sleep(100 * time.Millisecond)
	}
	step("ListPodBinaries", func(ctx context.Context) error {
		bins, err := m.ListPodBinaries(ctx, pod, false)
		if err != nil {
			return err
		}
		// The scan still walks the Pod's PATH: it reports the planted
		// python3 as the winning entry, as the bot's shell would run it.
		for _, b := range bins.Binaries {
			if b.Name == "python3" {
				if b.Path != "/workspace/home/.local/bin/python3" {
					t.Fatalf("python3 resolves to %q, want the Pod PATH's winner", b.Path)
				}
				return nil
			}
		}
		t.Fatalf("ListPodBinaries did not report python3: %+v", bins)
		return nil
	})
	step("PodTerminalActive", func(ctx context.Context) error {
		on, err := m.PodTerminalActive(ctx, pod)
		if err == nil && !on {
			t.Fatal("PodTerminalActive = false with the tmux session up")
		}
		return err
	})
	step("StopPodTerminal", func(ctx context.Context) error {
		_, err := m.StopPodTerminal(ctx, pod)
		return err
	})
	step("PodTerminalActive after stop", func(ctx context.Context) error {
		on, err := m.PodTerminalActive(ctx, pod)
		if err == nil && on {
			t.Fatal("PodTerminalActive = true after StopPodTerminal")
		}
		return err
	})
	step("RenameBotWorkspace", func(ctx context.Context) error {
		return m.RenameBotWorkspace(ctx, pod, "b", "c")
	})
	if got := podExec(`cd /workspace/bots && echo *`); got != "c" {
		t.Fatalf("after RenameBotWorkspace: %s", got)
	}
	var archive bytes.Buffer
	step("ExportWorkspace7z", func(ctx context.Context) error {
		return m.ExportWorkspace7z(ctx, pod, &archive)
	})
	if archive.Len() < 32 || !bytes.HasPrefix(archive.Bytes(), []byte("7z\xbc\xaf\x27\x1c")) {
		t.Fatalf("export is not a 7z archive (%d bytes)", archive.Len())
	}
	if hits := podExec(`/bin/cat /tmp/planted-hits 2>/dev/null || true`); hits != "" {
		t.Fatalf("server-side execs ran planted programs:\n%s", hits)
	}

	// ImportWorkspace7z's exec (sh, mkdir, cat, 7z, find, rm, all planted)
	// restores the archive; it then re-runs bootstrap outside ps.mu, whose
	// stage B still runs the Pod's bash with the bot's env and PATH (left
	// alone here: it runs the bot's bootstrap.sh). That planted bash is the
	// only planted program called, and the import's ctx bounds it.
	podExec(`/bin/rm -f /workspace/d/w.txt`)
	ictx, icancel := context.WithTimeout(ctx, 15*time.Second)
	defer icancel()
	start := time.Now()
	err = m.ImportWorkspace7z(ictx, pod, bytes.NewReader(archive.Bytes()))
	t.Logf("ImportWorkspace7z: %v after %s", err, time.Since(start).Round(time.Millisecond))
	if !ps.mu.TryLock() {
		t.Fatal("ImportWorkspace7z returned with ps.mu still held")
	}
	ps.mu.Unlock()
	if got := podExec(`/bin/cat /workspace/d/w.txt`); got != "written-118" {
		t.Fatalf("after the import: %q", got)
	}
	hits := podExec(`/bin/cat /tmp/planted-hits 2>/dev/null || true`)
	// A hit's line starts with the planted program's path (bootstrap's
	// script spans lines).
	calls := 0
	for _, l := range strings.Split(hits, "\n") {
		if strings.HasPrefix(l, "/workspace/home/.local/bin/") {
			calls++
		}
	}
	if calls != 1 || strings.Contains(hits, "PLANTED-PY") || !strings.HasPrefix(hits, "/workspace/home/.local/bin/bash -c mkdir -p /workspace/home/.ssh ") {
		t.Fatalf("planted programs the import ran:\n%s", hits)
	}
}
