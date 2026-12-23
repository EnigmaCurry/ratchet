package sandbox

import (
	"context"
	"errors"
	"os/exec"
	"runtime"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/EnigmaCurry/ratchet/internal/config"
	"github.com/EnigmaCurry/ratchet/internal/model"
)

// TestUserFilesTamperedOnPodmanReal (backlog #112): the server's reads of
// workspace files (read_file, edit_file, ReadFileBytes, the file preview,
// MEMORY.md, SKILL.md files) and of a foreground command's log stay bounded
// in time and memory, and free the Pod's ps.mu, when the bot plants a
// symlink to /dev/zero, a FIFO (with or without a writer), a symlink to a
// FIFO, or a huge file; a legitimate symlink still reads. Skipped under
// -short or without Podman.
func TestUserFilesTamperedOnPodmanReal(t *testing.T) {
	if testing.Short() {
		t.Skip("real Podman test skipped with -short")
	}
	if _, err := exec.LookPath("podman"); err != nil {
		t.Skip("needs podman")
	}
	img := capsTestImage(t)
	sock := startTestPodmanService(t)

	slug := "bl112-" + strconv.FormatInt(time.Now().UnixNano(), 36)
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
	ctx, cancel := testDeadlineContext(t, 5*time.Minute, 30*time.Second)
	defer cancel()

	bash := func(cmd string) string {
		t.Helper()
		res, err := m.RunBash(ctx, model.BashRequest{Pod: pod, BotID: "b", Command: cmd, WaitSeconds: 60})
		if err != nil || res.Backgrounded || res.ExitCode != 0 {
			t.Fatalf("%s: %+v %v", cmd, res, err)
		}
		return res.Output
	}
	t.Logf("planted:\n%s", bash(`set -e
cd /workspace
printf 'line one\nline two\n' > real.txt
ln -s real.txt link.txt
mkdir -p sub && ln -s ../real.txt sub/up.txt
ln -s /dev/zero zero
mkfifo fifo
mkfifo fifo-w && (setsid sh -c 'while :; do printf 1; sleep 1; done > /workspace/fifo-w' >/dev/null 2>&1 &)
ln -s /workspace/fifo fifo-link
truncate -s 12M big.txt
truncate -s 40G sparse
mkdir -p bots/b && ln -s /dev/zero bots/b/MEMORY.md
mkdir -p bots/c && truncate -s 2M bots/c/MEMORY.md
ls -l /workspace /workspace/bots/b`))

	// Calibrate a single healthy podman exec round-trip on this host so
	// per-operation bounds stay resilient under parallel load while remaining
	// strictly below userFileKillAfter / userFileReadTimeout.
	calStart := time.Now()
	if got, cerr := m.ReadFile(ctx, pod, "/workspace/real.txt", 0, 0); cerr != nil || !strings.Contains(got, "line two") {
		t.Fatalf("baseline ReadFile: %q, %v", got, cerr)
	}
	execUnit := time.Since(calStart)
	if execUnit < 250*time.Millisecond {
		execUnit = 250 * time.Millisecond
	}
	singleOpLimit := min(max(15*execUnit, 5*time.Second), 25*time.Second)
	longLogLimit := max(30*execUnit, 15*time.Second)
	t.Logf("calibrated execUnit=%s (singleOpLimit=%s, longLogLimit=%s)",
		execUnit.Round(time.Millisecond), singleOpLimit.Round(time.Millisecond), longLogLimit.Round(time.Millisecond))

	// bounded runs op and checks it ended within limit, allocated at most
	// 64 MiB and left the Pod's lock free.
	bounded := func(t *testing.T, name string, limit time.Duration, op func(context.Context) error) error {
		t.Helper()
		var ms0, ms1 runtime.MemStats
		runtime.GC()
		runtime.ReadMemStats(&ms0)
		start := time.Now()
		opCtx, opCancel := context.WithTimeout(ctx, limit+30*time.Second)
		defer opCancel()
		done := make(chan error, 1)
		go func() { done <- op(opCtx) }()
		var err error
		select {
		case err = <-done:
		case <-opCtx.Done():
			t.Fatalf("%s still running after %s (%v)", name, time.Since(start).Round(time.Millisecond), opCtx.Err())
		}
		took := time.Since(start)
		runtime.ReadMemStats(&ms1)
		grew := ms1.TotalAlloc - ms0.TotalAlloc
		t.Logf("%s: %s, TotalAlloc +%d MiB, err=%v", name, took.Round(time.Millisecond), grew>>20, err)
		if took > limit {
			t.Errorf("%s took %s (limit %s)", name, took, limit)
		}
		if grew > 64<<20 {
			t.Errorf("%s allocated %d MiB", name, grew>>20)
		}
		lctx, lcancel := context.WithTimeout(ctx, max(10*execUnit, 5*time.Second))
		defer lcancel()
		if _, err := m.ManageProcess(lctx, pod, "list", "", 0); err != nil {
			t.Errorf("after %s the Pod's lock is not free: %v", name, err)
		}
		return err
	}

	// A legitimate symlink reads through, on every path.
	t.Run("legit-symlinks", func(t *testing.T) {
		for _, p := range []string{"/workspace/link.txt", "/workspace/sub/up.txt"} {
			got, err := m.ReadFile(ctx, pod, p, 0, 0)
			if err != nil || !strings.Contains(got, "line two") {
				t.Fatalf("ReadFile %s = %q, %v", p, got, err)
			}
			b, err := m.ReadFileBytes(ctx, pod, p, 1<<20)
			if err != nil || string(b) != "line one\nline two\n" {
				t.Fatalf("ReadFileBytes %s = %q, %v", p, b, err)
			}
			pv, err := m.ReadWorkspaceFile(ctx, pod, p, 1<<20)
			if err != nil || pv.TotalSize != 18 || pv.Truncated || string(pv.Data) != "line one\nline two\n" {
				t.Fatalf("ReadWorkspaceFile %s = %+v, %v", p, pv, err)
			}
		}
		if err := m.EditFile(ctx, pod, "/workspace/link.txt", "line two", "line 2"); err != nil {
			t.Fatal(err)
		}
		if got := bash("cat /workspace/real.txt; test -L /workspace/link.txt && echo still-a-link"); got != "line one\nline 2\nstill-a-link\n" {
			t.Fatalf("after the edit through a symlink: %q", got)
		}
		pv, err := m.ReadWorkspaceFile(ctx, pod, "/workspace/sparse", 64)
		if err != nil || pv.TotalSize != 40<<30 || !pv.Truncated || len(pv.Data) != 64 {
			t.Fatalf("preview of a 40 GiB sparse file: size %d truncated %v len %d, %v", pv.TotalSize, pv.Truncated, len(pv.Data), err)
		}
	})

	tampered := []string{"/workspace/zero", "/workspace/fifo", "/workspace/fifo-w", "/workspace/fifo-link"}
	for _, p := range tampered {
		name := strings.TrimPrefix(p, "/workspace/")
		t.Run(name, func(t *testing.T) {
			err := bounded(t, "ReadFile", singleOpLimit, func(opCtx context.Context) error { _, err := m.ReadFile(opCtx, pod, p, 0, 0); return err })
			if err == nil {
				t.Error("ReadFile gave no error")
			}
			err = bounded(t, "EditFile", singleOpLimit, func(opCtx context.Context) error { return m.EditFile(opCtx, pod, p, "x", "y") })
			if err == nil {
				t.Error("EditFile gave no error")
			}
			err = bounded(t, "ReadFileBytes", singleOpLimit, func(opCtx context.Context) error { _, err := m.ReadFileBytes(opCtx, pod, p, 1<<20); return err })
			if !errors.Is(err, model.ErrWorkspaceNotFound) {
				t.Errorf("ReadFileBytes: %v, want not found", err)
			}
			err = bounded(t, "ReadWorkspaceFile", singleOpLimit, func(opCtx context.Context) error { _, err := m.ReadWorkspaceFile(opCtx, pod, p, 1<<20); return err })
			if err == nil {
				t.Error("ReadWorkspaceFile gave no error")
			}
			err = bounded(t, "ReadRawFileIfActive", singleOpLimit, func(opCtx context.Context) error { _, _, err := m.ReadRawFileIfActive(opCtx, pod, p); return err })
			if err == nil {
				t.Error("ReadRawFileIfActive gave no error")
			}
		})
	}

	t.Run("huge", func(t *testing.T) {
		err := bounded(t, "ReadFile", singleOpLimit, func(opCtx context.Context) error {
			_, err := m.ReadFile(opCtx, pod, "/workspace/big.txt", 0, 0)
			return err
		})
		var tl *userFileTooLargeError
		if !errors.As(err, &tl) || !strings.Contains(err.Error(), "too large") {
			t.Errorf("ReadFile of 12 MiB: %v, want too large", err)
		}
		err = bounded(t, "EditFile", singleOpLimit, func(opCtx context.Context) error { return m.EditFile(opCtx, pod, "/workspace/sparse", "x", "y") })
		if !errors.As(err, &tl) {
			t.Errorf("EditFile of 40 GiB: %v, want too large", err)
		}
		err = bounded(t, "ReadFileBytes", singleOpLimit, func(opCtx context.Context) error {
			_, err := m.ReadFileBytes(opCtx, pod, "/workspace/sparse", 1<<20)
			return err
		})
		if err == nil || !strings.Contains(err.Error(), "exceeds") {
			t.Errorf("ReadFileBytes of 40 GiB: %v", err)
		}
		_, _, err = m.ReadRawFileIfActive(ctx, pod, "/workspace/bots/c/MEMORY.md")
		if !errors.As(err, &tl) {
			t.Errorf("ReadRawFileIfActive of a 2 MiB MEMORY.md: %v, want too large", err)
		}
		_, active, err := m.ReadRawFileIfActive(ctx, pod, "/workspace/bots/b/MEMORY.md")
		if err == nil || active {
			t.Errorf("MEMORY.md symlinked to /dev/zero: active=%v err=%v", active, err)
		}
	})

	t.Run("skills", func(t *testing.T) {
		// Calibrate the 64-skill healthy batch latency first on this container
		// and load level, then plant huge/fifo/zero and require the hostile
		// run to finish within baseline + [10s..20s] (strictly < userFileKillAfter
		// 30s, so even a single hung FIFO or /dev/zero skill read fails).
		bash(`set -e
cd /workspace && for i in $(seq 1 100); do mkdir -p skills/many/s$i && echo "s$i" > skills/many/s$i/SKILL.md; done`)
		baseStart := time.Now()
		baseEntries, _, berr := m.ListPodSkillFilesIfActive(ctx, pod, "b")
		if berr != nil || len(baseEntries) != userFileSkillCount {
			t.Fatalf("baseline healthy skills = %d entries, err=%v; want %d", len(baseEntries), berr, userFileSkillCount)
		}
		healthySkillsDur := time.Since(baseStart)
		extra := max(healthySkillsDur/2, 10*time.Second)
		if extra > 20*time.Second {
			extra = 20 * time.Second
		}
		skillsOpLimit := healthySkillsDur + extra
		t.Logf("healthy %d-skill baseline=%s -> skillsOpLimit=%s (headroom=%s < %ds kill)",
			userFileSkillCount, healthySkillsDur.Round(time.Millisecond), skillsOpLimit.Round(time.Millisecond), extra.Round(time.Millisecond), userFileKillAfter)

		bash(`set -e
cd /workspace && mkdir -p skills/good && printf -- '---\nname: good\n---\nhello\n' > skills/good/SKILL.md
mkdir -p skills/huge && truncate -s 1G skills/huge/SKILL.md
mkdir -p skills/fifo && mkfifo skills/fifo/SKILL.md
mkdir -p skills/zero && ln -s /dev/zero skills/zero/SKILL.md`)
		var entries []model.SkillFileEntry
		err := bounded(t, "ListPodSkillFilesIfActive", skillsOpLimit, func(opCtx context.Context) error {
			var err error
			entries, _, err = m.ListPodSkillFilesIfActive(opCtx, pod, "b")
			return err
		})
		if err != nil {
			t.Fatal(err)
		}
		if len(entries) == 0 || len(entries) > userFileSkillCount {
			t.Fatalf("%d entries, want 1..%d", len(entries), userFileSkillCount)
		}
		for _, e := range entries {
			if strings.Contains(e.SandboxPath, "/fifo/") || strings.Contains(e.SandboxPath, "/zero/") {
				t.Errorf("listed %s", e.SandboxPath)
			}
			if strings.Contains(e.SandboxPath, "/huge/") && e.Content != "" {
				t.Errorf("huge SKILL.md read: %d bytes", len(e.Content))
			}
		}
		bash("rm -rf /workspace/skills")
		entries, _, err = m.ListPodSkillFilesIfActive(ctx, pod, "b")
		if err != nil || len(entries) != 0 {
			t.Fatalf("no skills: %v %v", entries, err)
		}
		bash(`mkdir -p /workspace/skills/good && printf 'hello\n' > /workspace/skills/good/SKILL.md`)
		entries, _, err = m.ListPodSkillFilesIfActive(ctx, pod, "b")
		if err != nil || len(entries) != 1 || entries[0].Content != "hello\n" {
			t.Fatalf("one skill (the bot's skill folder missing): %+v %v", entries, err)
		}
	})

	// A foreground command that swaps its own log: the reviewer's probe
	// OOM-killed the server before (backlog #112).
	logCases := []struct{ name, cmd string }{
		{"log-devzero", `echo before; ln -sf /dev/zero "$RATCHET_LOG.z" && mv -f "$RATCHET_LOG.z" "$RATCHET_LOG"`},
		{"log-fifo", `echo before; rm -f "$RATCHET_LOG" && mkfifo "$RATCHET_LOG"`},
		{"log-fifo-link", `echo before; mkfifo "$RATCHET_LOG.f" && ln -sf "$RATCHET_LOG.f" "$RATCHET_LOG.z" && mv -f "$RATCHET_LOG.z" "$RATCHET_LOG"`},
	}
	for _, tc := range logCases {
		t.Run(tc.name, func(t *testing.T) {
			var res model.BashResult
			err := bounded(t, "RunBash", singleOpLimit, func(opCtx context.Context) error {
				rctx, rcancel := context.WithTimeout(opCtx, max(singleOpLimit+10*time.Second, 20*time.Second))
				defer rcancel()
				var err error
				res, err = m.RunBash(rctx, model.BashRequest{Pod: pod, BotID: "b", WaitSeconds: 10, Command: tc.cmd})
				return err
			})
			if err != nil || res.Backgrounded || res.ExitCode != 0 || res.Output != "" {
				t.Fatalf("RunBash = %+v, %v; want exit 0 with no output", res, err)
			}
		})
	}
	t.Run("log-long", func(t *testing.T) {
		var res model.BashResult
		err := bounded(t, "RunBash", longLogLimit, func(opCtx context.Context) error {
			var err error
			res, err = m.RunBash(opCtx, model.BashRequest{Pod: pod, BotID: "b", WaitSeconds: 30,
				Command: `for i in $(seq 1 40000); do printf 'line %05d %s\n' "$i" xxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxx; done`})
			return err
		})
		if err != nil || res.ExitCode != 0 {
			t.Fatalf("RunBash = %v, %v", res.ExitCode, err)
		}
		note := "[output truncated: showing its last 1024 KiB]\n"
		if !strings.HasPrefix(res.Output, note) || len(res.Output) > len(note)+procFileBashTail || !strings.HasSuffix(res.Output, "line 40000 "+strings.Repeat("x", 70)+"\n") {
			t.Fatalf("output: %d bytes, starts %q", len(res.Output), res.Output[:min(80, len(res.Output))])
		}
		if body := strings.TrimPrefix(res.Output, note); !strings.HasPrefix(body, "line ") {
			t.Fatalf("output starts mid-line: %q", body[:40])
		}
	})
	bash("pkill -f 'printf 1' || true")
}

// TestUserFileScriptOnBusyBox: in an image whose dd lacks
// iflag=nonblock,count_bytes (BusyBox), userFileScript still reads a regular
// file (with head -c, under timeout) and still refuses a FIFO and a symlink
// to /dev/zero.
func TestUserFileScriptOnBusyBox(t *testing.T) {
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
	ctx, cancel := testDeadlineContext(t, 2*time.Minute, 20*time.Second)
	defer cancel()
	cname := "ratchet-userfile-busybox-" + strconv.FormatInt(time.Now().UnixNano(), 36)
	t.Cleanup(func() {
		cctx, ccancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer ccancel()
		_ = exec.CommandContext(cctx, "podman", "rm", "-f", "-t", "0", cname).Run()
	})
	cmd := exec.CommandContext(ctx, "podman", "run", "--rm", "--name", cname, "-e", "S", "--entrypoint", "sh", img, "-c", `
printf 'abc\n' > /tmp/f; mkfifo /tmp/q; ln -s /dev/zero /tmp/z
for a in "head /tmp/f 64" "exact /tmp/f 3" "exact /tmp/f 4" "head /tmp/q 64" "head /tmp/z 64"; do
  set -- $a; sh -c "$S" sh "$1" "$2" "$3" 0; echo "rc=$?"
done`)
	cmd.Env = append(cmd.Environ(), "S="+userFileScript)
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("podman run: %v: %s", err, out)
	}
	want := "4\nabc\nrc=0\n4\nrc=6\n4\nabc\nrc=0\nrc=4\nrc=4\n"
	if string(out) != want {
		t.Fatalf("busybox image:\n%s\nwant:\n%s", out, want)
	}
}

// TestUserFileBusyBoxFallbackRaceIsShort (backlog #112, review M1): on
// BusyBox the read falls back to head -c, which a FIFO swapped in after the
// checks blocks. Its kill is userFileFallbackKillAfter, so even when the bot
// wins that race on every read, each read ends within a few seconds.
func TestUserFileBusyBoxFallbackRaceIsShort(t *testing.T) {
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
	const reads = 15
	ctx, cancel := testDeadlineContext(t, 3*time.Minute, 20*time.Second)
	defer cancel()
	cname := "ratchet-userfile-race-" + strconv.FormatInt(time.Now().UnixNano(), 36)
	t.Cleanup(func() {
		cctx, ccancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer ccancel()
		_ = exec.CommandContext(cctx, "podman", "rm", "-f", "-t", "0", cname).Run()
	})
	start := time.Now()
	cmd := exec.CommandContext(ctx, "podman", "run", "--rm", "--name", cname, "-e", "S", "--entrypoint", "sh", img, "-c", `
printf 'abc\n' > /tmp/r
(while :; do cp /tmp/r /tmp/s.n; mv -f /tmp/s.n /tmp/s; mkfifo /tmp/s.f; mv -f /tmp/s.f /tmp/s; done) &
sleep 0.2
i=0; while [ $i -lt `+strconv.Itoa(reads)+` ]; do sh -c "$S" sh head /tmp/s 64 0 >/dev/null 2>&1; echo "rc=$?"; i=$((i+1)); done
kill $! 2>/dev/null; true`)
	cmd.Env = append(cmd.Environ(), "S="+userFileScript)
	out, err := cmd.CombinedOutput()
	took := time.Since(start)
	if err != nil {
		t.Fatalf("podman run: %v: %s", err, out)
	}
	counts := map[string]int{}
	for _, l := range strings.Fields(string(out)) {
		counts[l]++
	}
	t.Logf("%d reads in %s: %v", reads, took.Round(time.Millisecond), counts)
	if counts["rc=137"] == 0 {
		t.Log("the race was not won this run; the bound still holds")
	}
	if limit := time.Duration(counts["rc=137"]*(userFileFallbackKillAfter+1))*time.Second + 15*time.Second; took > limit {
		t.Fatalf("took %s, over %s", took, limit)
	}
	for l := range counts {
		switch l {
		case "rc=0", "rc=1", "rc=4", "rc=5", "rc=137":
		default:
			t.Errorf("unexpected %q", l)
		}
	}
}
