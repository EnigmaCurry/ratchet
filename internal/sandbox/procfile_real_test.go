package sandbox

import (
	"context"
	"os/exec"
	"runtime"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/EnigmaCurry/ratchet/internal/config"
	"github.com/EnigmaCurry/ratchet/internal/model"
)

// removeRealPod removes what a real-Podman test's Pod left: its container,
// firewall sidecar, network and volume. Each podman call is time-bounded so
// cleanup cannot hang indefinitely.
func removeRealPod(pod model.Pod) {
	run := func(args ...string) {
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		_ = exec.CommandContext(ctx, "podman", args...).Run()
	}
	run("rm", "-f", "-t", "0", PodContainerName(pod))
	run("rm", "-f", "-t", "0", PodFirewallContainerName(pod))
	run("network", "rm", "-f", PodNetworkName(pod))
	run("volume", "rm", "-f", PodVolumeName(pod))
}

// testDeadlineContext returns a context bounded by maxDur and, when go test
// set a -timeout deadline, at least cleanupMargin before that deadline so
// t.Cleanup (container removal and podman service teardown) always executes
// before go test aborts the test binary.
func testDeadlineContext(t *testing.T, maxDur, cleanupMargin time.Duration) (context.Context, context.CancelFunc) {
	t.Helper()
	dur := maxDur
	if dl, ok := t.Deadline(); ok {
		rem := time.Until(dl) - cleanupMargin
		if rem <= 0 {
			t.Fatalf("insufficient time remaining before test deadline (%s) for %s cleanup margin", time.Until(dl).Round(time.Millisecond), cleanupMargin)
		}
		if rem < dur {
			dur = rem
		}
	}
	return context.WithTimeout(context.Background(), dur)
}

// TestProcFilesTamperedOnPodmanReal (backlog #111): a bot swaps a running
// background job's .exit file for a FIFO, a symlink to a FIFO, a symlink to
// /dev/zero or a FIFO with an endless trickling writer. monitorPass, which
// reads it holding the Pod's ps.mu, still returns within its per-Pod bound,
// frees the lock for the Pod's other operations, keeps the server's heap
// bounded and leaves the job running. A job that really exits is still
// reported, with its log's tail. Skipped under -short or without Podman.
func TestProcFilesTamperedOnPodmanReal(t *testing.T) {
	if testing.Short() {
		t.Skip("real Podman test skipped with -short")
	}
	if _, err := exec.LookPath("podman"); err != nil {
		t.Skip("needs podman")
	}
	img := capsTestImage(t)
	sock := startTestPodmanService(t)

	slug := "bl111-" + strconv.FormatInt(time.Now().UnixNano(), 36)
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
	notices := make(chan model.ProcessExitNotice, 8)
	m.SetExitCallback(func(n model.ProcessExitNotice) { notices <- n })

	bash := func(cmd string) string {
		t.Helper()
		res, err := m.RunBash(ctx, model.BashRequest{Pod: pod, BotID: "b", Command: cmd, WaitSeconds: 30})
		if err != nil || res.Backgrounded || res.ExitCode != 0 {
			t.Fatalf("%s: %+v %v", cmd, res, err)
		}
		return res.Output
	}

	// A real exit is still read, with the log's tail.
	bg, err := m.RunBash(ctx, model.BashRequest{Pod: pod, BotID: "b", Command: "echo hello-111; exit 3", Background: true, NotifyOnExit: true})
	if err != nil || !bg.Backgrounded {
		t.Fatalf("background: %+v %v", bg, err)
	}
	var got *model.ProcessExitNotice
	for deadline := time.Now().Add(30 * time.Second); got == nil && time.Now().Before(deadline); {
		m.monitorPass(ctx)
		select {
		case n := <-notices:
			got = &n
		case <-time.After(200 * time.Millisecond):
		}
	}
	if got == nil || got.ExitCode != 3 || strings.TrimSpace(got.TailOutput) != "hello-111" {
		t.Fatalf("exit notice = %+v", got)
	}

	// dd with O_NONBLOCK never waits on a FIFO, even one with a live writer
	// (the race the script's own checks cannot close).
	podExec := func(script string) (string, error) {
		out, err := exec.Command("podman", "--url", "unix://"+sock, "exec", "--user", sandboxUserSpec, PodContainerName(pod), "sh", "-c", script).CombinedOutput()
		return strings.TrimSpace(string(out)), err
	}
	start := time.Now()
	out, _ := podExec(`mkfifo /tmp/q111 && (sleep 60 > /tmp/q111 &) && sleep 0.2; dd if=/tmp/q111 iflag=nofollow,nonblock,skip_bytes,count_bytes count=64 status=none; echo "rc=$?"`)
	if d := time.Since(start); d > 10*time.Second || !strings.Contains(out, "rc=") {
		t.Fatalf("dd on a FIFO with a writer: %q after %s", out, d)
	}
	t.Logf("dd on a FIFO with a writer: %q in %s", out, time.Since(start).Round(time.Millisecond))
	// And O_NOFOLLOW refuses a symlink swapped in after the checks.
	// dd's stderr goes to its own file, printed after wc's count, so the
	// count's line does not depend on how the two streams interleave.
	out, _ = podExec(`ln -sf /dev/zero /tmp/z111 && n=$(dd if=/tmp/z111 iflag=nofollow,nonblock,skip_bytes,count_bytes count=64 status=none 2>/tmp/z111.err | wc -c) && echo "bytes=$n" && cat /tmp/z111.err`)
	if lines := strings.Split(out, "\n"); len(lines) < 2 || strings.TrimSpace(lines[0]) != "bytes=0" ||
		!strings.Contains(strings.Join(lines[1:], "\n"), "Too many levels of symbolic links") {
		t.Fatalf("dd of a symlink to /dev/zero: %q", out)
	}
	t.Logf("dd of a symlink to /dev/zero: %q", out)

	cases := []struct{ name, plant string }{
		{"fifo", `rm -f "$X" && mkfifo "$X"`},
		{"symlink-to-fifo", `mkfifo /workspace/f111 && rm -f "$X" && ln -s /workspace/f111 "$X"`},
		{"symlink-to-devzero", `rm -f "$X" && ln -s /dev/zero "$X"`},
		{"trickle-writer", `rm -f "$X" && mkfifo "$X" && (setsid sh -c 'while :; do printf 1; sleep 1; done > "$0"' "$X" >/dev/null 2>&1 &)`},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			bg, err := m.RunBash(ctx, model.BashRequest{Pod: pod, BotID: "b", Command: "sleep infinity", Background: true, NotifyOnExit: true})
			if err != nil || !bg.Backgrounded {
				t.Fatalf("background: %+v %v", bg, err)
			}
			exitPath := procsDir + "/" + bg.ProcID + ".exit"
			t.Logf("planted:\n%s", bash("X="+exitPath+"; "+tc.plant+" && ls -l "+exitPath))

			var ms0, ms1 runtime.MemStats
			runtime.GC()
			runtime.ReadMemStats(&ms0)
			start := time.Now()
			done := make(chan struct{})
			go func() { m.monitorPass(ctx); close(done) }()
			select {
			case <-done:
			case <-time.After(monitorPodTimeout + 10*time.Second):
				t.Fatal("monitorPass still holds ps.mu past its bound")
			}
			took := time.Since(start)
			runtime.ReadMemStats(&ms1)
			t.Logf("monitorPass took %s; heap %d -> %d MiB, TotalAlloc +%d MiB", took.Round(time.Millisecond), ms0.HeapAlloc>>20, ms1.HeapAlloc>>20, (ms1.TotalAlloc-ms0.TotalAlloc)>>20)
			if grew := ms1.TotalAlloc - ms0.TotalAlloc; grew > 64<<20 {
				t.Fatalf("monitorPass allocated %d MiB", grew>>20)
			}

			// The Pod's lock is free: a call with a short deadline gets it.
			octx, ocancel := context.WithTimeout(ctx, 5*time.Second)
			defer ocancel()
			list, err := m.ManageProcess(octx, pod, "list", "", 0)
			if err != nil {
				t.Fatalf("ManageProcess: %v", err)
			}
			if !strings.Contains(list, bg.ProcID+"\tsleep infinity\trunning") {
				t.Fatalf("job not running after the tampered read:\n%s", list)
			}
			// logs and kill read the same kind of files, bounded too.
			bash("X=" + procsDir + "/" + bg.ProcID + ".log; " + strings.ReplaceAll(tc.plant, "/workspace/f111", "/workspace/f111l"))
			lctx, lcancel := context.WithTimeout(ctx, procFileReadTimeout+10*time.Second)
			defer lcancel()
			if _, err := m.ManageProcess(lctx, pod, "logs", bg.ProcID, 10); err == nil || !strings.Contains(err.Error(), "no log") {
				t.Fatalf("logs of a tampered log: %v", err)
			}
			bash("X=" + procsDir + "/" + bg.ProcID + ".pid; " + strings.ReplaceAll(tc.plant, "/workspace/f111", "/workspace/f111p"))
			if _, err := m.ManageProcess(lctx, pod, "kill", bg.ProcID, 0); err == nil || !strings.Contains(err.Error(), "no pid") {
				t.Fatalf("kill with a tampered pid: %v", err)
			}
			bash("pkill -f 'sleep infinity'; pkill -f 'printf 1'; rm -f /workspace/f111*; true")
			m.monitorPass(ctx) // marks nothing: the .exit stays tampered
			ps := m.getPodState(podKey(pod))
			ps.mu.Lock()
			for _, j := range ps.jobs {
				if j.FinishedAt == nil {
					now := time.Now()
					j.FinishedAt = &now // the next case starts clean
				}
			}
			ps.mu.Unlock()
		})
	}

	// A job that tampers with its own log, then exits for real: the exit is
	// reported, within the bound, with an empty tail.
	logCases := []struct{ name, plant string }{
		{"log-symlink-to-devzero", `ln -sf /dev/zero "$RATCHET_LOG.z" && mv -f "$RATCHET_LOG.z" "$RATCHET_LOG"`},
		{"log-fifo", `rm -f "$RATCHET_LOG" && mkfifo "$RATCHET_LOG"`},
		{"log-symlink-to-fifo", `mkfifo "$RATCHET_LOG.f" && ln -sf "$RATCHET_LOG.f" "$RATCHET_LOG.z" && mv -f "$RATCHET_LOG.z" "$RATCHET_LOG"`},
	}
	for _, tc := range logCases {
		t.Run(tc.name, func(t *testing.T) {
			bg, err := m.RunBash(ctx, model.BashRequest{Pod: pod, BotID: "b", Command: "echo before; " + tc.plant + "; exit 5", Background: true, NotifyOnExit: true})
			if err != nil || !bg.Backgrounded {
				t.Fatalf("background: %+v %v", bg, err)
			}
			var got *model.ProcessExitNotice
			for deadline := time.Now().Add(30 * time.Second); got == nil && time.Now().Before(deadline); {
				var ms0, ms1 runtime.MemStats
				runtime.GC()
				runtime.ReadMemStats(&ms0)
				start := time.Now()
				m.monitorPass(ctx)
				took := time.Since(start)
				runtime.ReadMemStats(&ms1)
				if took > 3*time.Second {
					t.Fatalf("monitorPass took %s", took)
				}
				if grew := ms1.TotalAlloc - ms0.TotalAlloc; grew > 64<<20 {
					t.Fatalf("monitorPass allocated %d MiB", grew>>20)
				}
				select {
				case n := <-notices:
					t.Logf("notice after a %s pass", took.Round(time.Millisecond))
					got = &n
				case <-time.After(200 * time.Millisecond):
				}
			}
			if got == nil || got.ProcID != bg.ProcID || got.ExitCode != 5 || got.TailOutput != "" {
				t.Fatalf("exit notice = %+v", got)
			}
		})
	}
}

// TestProcFilePlantedToolsOnPodmanReal (backlog #111, review F1): a bot
// plants sh, timeout, dd and stat in ~/.local/bin, which leads the
// container's default PATH; they never end when run the way procFileScript
// runs them (and pass through otherwise, so the bot's own commands work). readProcFile runs the image's own
// /bin/sh with PATH=/usr/bin:/bin, so monitorPass stays fast (far under
// monitorPodTimeout) and real reads still work. Skipped under -short or
// without Podman.
func TestProcFilePlantedToolsOnPodmanReal(t *testing.T) {
	if testing.Short() {
		t.Skip("real Podman test skipped with -short")
	}
	if _, err := exec.LookPath("podman"); err != nil {
		t.Skip("needs podman")
	}
	img := capsTestImage(t)
	sock := startTestPodmanService(t)

	slug := "bl111t-" + strconv.FormatInt(time.Now().UnixNano(), 36)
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
	notices := make(chan model.ProcessExitNotice, 8)
	m.SetExitCallback(func(n model.ProcessExitNotice) { notices <- n })

	res, err := m.RunBash(ctx, model.BashRequest{Pod: pod, BotID: "b", WaitSeconds: 30, Command: `set -e
d="$HOME/.local/bin"; mkdir -p "$d"
for t in sh timeout dd stat; do
  printf '#!/bin/bash\ncase "$*" in *ratchet-procfile*|"-s KILL "*|*iflag=nofollow*|"-c %%s "*) exec /bin/sleep 1000;; esac\nexec /usr/bin/%s "$@"\n' "$t" > "$d/$t"
  chmod +x "$d/$t"
done
command -v sh timeout dd stat`})
	if err != nil || res.ExitCode != 0 {
		t.Fatalf("plant: %+v %v", res, err)
	}
	// The planted tools lead the container's PATH (as the reviewer's probe
	// found), so a relative sh would run them.
	for _, tool := range []string{"sh", "timeout", "dd", "stat"} {
		if !strings.Contains(res.Output, "/workspace/home/.local/bin/"+tool) {
			t.Fatalf("planted %s does not lead PATH:\n%s", tool, res.Output)
		}
	}

	bg, err := m.RunBash(ctx, model.BashRequest{Pod: pod, BotID: "b", Command: "sleep 2; echo planted-ok; exit 4", Background: true, NotifyOnExit: true})
	if err != nil || !bg.Backgrounded {
		t.Fatalf("background: %+v %v", bg, err)
	}
	var got *model.ProcessExitNotice
	var slowest time.Duration
	passes := 0
	for deadline := time.Now().Add(30 * time.Second); got == nil && time.Now().Before(deadline); {
		start := time.Now()
		m.monitorPass(ctx)
		took := time.Since(start)
		passes++
		if took > slowest {
			slowest = took
		}
		if took > 2*time.Second {
			t.Fatalf("monitorPass took %s with planted tools", took)
		}
		select {
		case n := <-notices:
			got = &n
		case <-time.After(200 * time.Millisecond):
		}
	}
	t.Logf("%d monitorPass runs, slowest %s", passes, slowest.Round(time.Millisecond))
	if got == nil || got.ExitCode != 4 || got.TailOutput != "planted-ok\n" {
		dbg, derr := m.RunBash(ctx, model.BashRequest{Pod: pod, BotID: "b", WaitSeconds: 10, Command: "ls -la " + procsDir + "; head -c 300 " + procsDir + "/*; ps auxww | head -30"})
		t.Fatalf("exit notice = %+v\n%+v %v", got, dbg, derr)
	}
	lctx, lcancel := context.WithTimeout(ctx, 5*time.Second)
	defer lcancel()
	start := time.Now()
	logs, err := m.ManageProcess(lctx, pod, "logs", bg.ProcID, 10)
	if err != nil || logs != "planted-ok\n" {
		t.Fatalf("logs = %q, %v", logs, err)
	}
	if d := time.Since(start); d > 2*time.Second {
		t.Fatalf("logs took %s", d)
	}
}

// TestProcFileScriptFailsSafeWithoutGNUTools: in an image whose dd lacks
// iflag=nofollow,nonblock (busybox), the script refuses (exit 3) instead of
// reading the file some unbounded way.
func TestProcFileScriptFailsSafeWithoutGNUTools(t *testing.T) {
	if testing.Short() {
		t.Skip("real Podman test skipped with -short")
	}
	if _, err := exec.LookPath("podman"); err != nil {
		t.Skip("needs podman")
	}
	const img = "docker.io/library/alpine:latest"
	if exec.Command("podman", "image", "inspect", img).Run() != nil {
		t.Skip("needs a local " + img)
	}
	cmd := exec.Command("podman", "run", "--rm", "--entrypoint", "sh", img, "-c",
		"echo 5 > /tmp/f.exit && sh -c \"$0\" sh head /tmp/f.exit 64; echo rc=$?", procFileScript)
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("podman run: %v: %s", err, out)
	}
	if got := strings.TrimSpace(string(out)); got != "rc=3" {
		t.Fatalf("busybox image: %q, want rc=3 and no content", got)
	}
}
