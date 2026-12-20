package sandbox

import (
	"bytes"
	"context"
	"io"
	"log"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/EnigmaCurry/ratchet/internal/model"
)

func isProcFileExec(cfg ExecConfig, suffix string) bool {
	return len(cfg.Cmd) == 11 && cfg.Cmd[0] == "/usr/bin/env" && strings.Contains(cfg.Cmd[6], "# ratchet-procfile") && strings.HasSuffix(cfg.Cmd[9], suffix)
}

// captureLog sends the standard logger to a buffer for the test.
func captureLog(t *testing.T) func() string {
	t.Helper()
	var mu sync.Mutex
	var buf bytes.Buffer
	prev := log.Writer()
	log.SetOutput(writerFunc(func(p []byte) (int, error) {
		mu.Lock()
		defer mu.Unlock()
		return buf.Write(p)
	}))
	t.Cleanup(func() { log.SetOutput(prev) })
	return func() string {
		mu.Lock()
		defer mu.Unlock()
		return buf.String()
	}
}

type writerFunc func([]byte) (int, error)

func (f writerFunc) Write(p []byte) (int, error) { return f(p) }

func shortProcTimeouts(t *testing.T, read, monitor time.Duration) {
	t.Helper()
	pr, pm := procFileReadTimeout, monitorPodTimeout
	procFileReadTimeout, monitorPodTimeout = read, monitor
	t.Cleanup(func() { procFileReadTimeout, monitorPodTimeout = pr, pm })
}

// bootPodWithJob boots a fake Pod and tracks an unfinished job p1 in it.
func bootPodWithJob(t *testing.T, notify bool) (*SandboxManager, *fakeDocker, model.Pod, *podState) {
	t.Helper()
	m, f := newTestManager(t, "", nil)
	pod := testPod("procs")
	if err := m.EnsurePodResources(context.Background(), pod); err != nil {
		t.Fatal(err)
	}
	ps := m.getPodState(podKey(pod))
	ps.mu.Lock()
	m.trackJob(ps, &bgJob{ProcID: "p1", PodID: pod.ID, PodSlug: pod.Slug, BotID: "b", Command: "x",
		LogPath: procsDir + "/p1.log", NotifyOnExit: notify, StartedAt: time.Now()})
	ps.mu.Unlock()
	return m, f, pod, ps
}

// TestMonitorPassStuckExitReadBounded (backlog #111): a .exit read that
// never ends (a FIFO the bot planted, whose exec hangs) ends the Pod's
// monitor pass at its per-Pod deadline (the read runs outside ps.mu since
// #113; TestMonitorStuckPodDoesNotDelayOthers checks that); then the Pod's
// other operations run.
func TestMonitorPassStuckExitReadBounded(t *testing.T) {
	shortProcTimeouts(t, 30*time.Second, 300*time.Millisecond)
	logs := captureLog(t)
	m, f, pod, ps := bootPodWithJob(t, false)
	release := make(chan struct{})
	t.Cleanup(func() { close(release) })
	f.mu.Lock()
	f.streamHandler = func(cfg ExecConfig, _ io.Reader, _ io.Writer) bool {
		if isProcFileExec(cfg, "/p1.exit") {
			<-release
			return true
		}
		return false
	}
	f.mu.Unlock()

	done := make(chan struct{})
	start := time.Now()
	go func() { m.monitorPass(context.Background()); close(done) }()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("monitorPass still running past its per-Pod deadline")
	}
	if d := time.Since(start); d < 250*time.Millisecond {
		t.Fatalf("monitorPass returned after %s, before its deadline: the read was not stuck", d)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if _, err := m.ManageProcess(ctx, pod, "list", "", 0); err != nil {
		t.Fatalf("ManageProcess after the monitor: %v", err)
	}
	ps.mu.Lock()
	finished := ps.jobs["p1"].FinishedAt != nil
	ps.mu.Unlock()
	if finished {
		t.Fatal("job finished from an unread .exit")
	}
	if !strings.Contains(logs(), "gave up on this Pod") {
		t.Fatalf("no monitor timeout warning; log:\n%s", logs())
	}
}

// TestReadProcFileCapsOutput: an exec that streams without end (a .exit
// symlinked to /dev/zero, or a shadowed dd) is cut off past maxBytes; the
// file reads as missing and is logged once.
func TestReadProcFileCapsOutput(t *testing.T) {
	logs := captureLog(t)
	m, f, pod, _ := bootPodWithJob(t, false)
	var cut sync.WaitGroup
	cut.Add(1)
	var sent int
	f.mu.Lock()
	f.streamHandler = func(cfg ExecConfig, _ io.Reader, stdout io.Writer) bool {
		if !isProcFileExec(cfg, "/p1.exit") {
			return false
		}
		defer cut.Done()
		chunk := make([]byte, 32<<10)
		for sent < 1<<30 {
			if _, err := stdout.Write(chunk); err != nil {
				return true
			}
			sent += len(chunk)
		}
		return true
	}
	f.mu.Unlock()

	cid := m.getPodState(podKey(pod)).containerID
	start := time.Now()
	content, ok, err := m.readProcFile(context.Background(), pod.Slug, cid, procsDir+"/p1.exit", procFileExitMax, false)
	if err != nil || ok || content != "" {
		t.Fatalf("readProcFile = %q, %v, %v; want missing", content, ok, err)
	}
	cut.Wait()
	t.Logf("cut off after %s; the engine sent %d KiB", time.Since(start).Round(time.Millisecond), sent>>10)
	if sent >= 1<<30 {
		t.Fatal("the stream was never cut off")
	}
	if !strings.Contains(logs(), "gave more than 64 bytes") {
		t.Fatalf("no warning; log:\n%s", logs())
	}
}

// TestReadProcFileOutcomes: the script's exit codes map to missing (logged
// for tampering, a missing tool or a kill), an engine error to err.
func TestReadProcFileOutcomes(t *testing.T) {
	logs := captureLog(t)
	m, f, pod, _ := bootPodWithJob(t, false)
	cid := m.getPodState(podKey(pod)).containerID
	var code int
	f.mu.Lock()
	f.shHandler = func(cfg ExecConfig) (string, string, int, bool) {
		if isProcFileExec(cfg, ".exit") && code != 0 {
			return "", "", code, true
		}
		return "", "", 0, false
	}
	f.mu.Unlock()
	f.setFS(procsDir+"/p1.exit", "7\n")

	for _, tc := range []struct {
		code int
		want string
	}{
		{1, ""},
		{3, "lacks timeout, stat or a dd"},
		{4, "not a regular file"},
		{137, "killed after 5s"},
		{2, "read failed (exit 2)"},
	} {
		f.mu.Lock()
		code = tc.code
		f.mu.Unlock()
		content, ok, err := m.readProcFile(context.Background(), pod.Slug, cid, procsDir+"/p1.exit", procFileExitMax, false)
		if err != nil || ok || content != "" {
			t.Errorf("exit %d: %q, %v, %v; want missing", tc.code, content, ok, err)
		}
		if tc.want != "" && !strings.Contains(logs(), tc.want) {
			t.Errorf("exit %d: no %q warning", tc.code, tc.want)
		}
	}
	f.mu.Lock()
	code = 0
	f.mu.Unlock()
	if content, ok, err := m.readProcFile(context.Background(), pod.Slug, cid, procsDir+"/p1.exit", procFileExitMax, false); err != nil || !ok || content != "7\n" {
		t.Fatalf("regular file: %q, %v, %v", content, ok, err)
	}
	// A tampered file is logged once, not on every monitor tick.
	f.mu.Lock()
	code = 4
	f.mu.Unlock()
	before := strings.Count(logs(), "not a regular file")
	for i := 0; i < 5; i++ {
		_, _, _ = m.readProcFile(context.Background(), pod.Slug, cid, procsDir+"/p1.exit", procFileExitMax, false)
	}
	if n := strings.Count(logs(), "not a regular file"); n != before {
		t.Fatalf("tampering logged %d more times", n-before)
	}
	// The engine failing (the container is gone) is an error, as before.
	if _, _, err := m.readProcFile(context.Background(), pod.Slug, "no-such-container", procsDir+"/p1.exit", procFileExitMax, false); err == nil {
		t.Fatal("no error for a missing container")
	}
	// So is the caller's ctx ending.
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, _, err := m.readProcFile(ctx, pod.Slug, cid, procsDir+"/p1.exit", procFileExitMax, false); err == nil {
		t.Fatal("no error for a cancelled ctx")
	}
}

// TestReadProcFileReadTimeout: a stuck read outside monitorPass (kill's
// .pid read) ends at procFileReadTimeout as missing, without an error.
func TestReadProcFileReadTimeout(t *testing.T) {
	shortProcTimeouts(t, 200*time.Millisecond, 10*time.Second)
	logs := captureLog(t)
	m, f, pod, _ := bootPodWithJob(t, false)
	release := make(chan struct{})
	t.Cleanup(func() { close(release) })
	f.mu.Lock()
	f.streamHandler = func(cfg ExecConfig, _ io.Reader, _ io.Writer) bool {
		if isProcFileExec(cfg, "/p1.pid") {
			<-release
			return true
		}
		return false
	}
	f.mu.Unlock()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	start := time.Now()
	_, err := m.ManageProcess(ctx, pod, "kill", "p1", 0)
	if err == nil || !strings.Contains(err.Error(), "no pid for p1") {
		t.Fatalf("kill = %v; want no pid", err)
	}
	if d := time.Since(start); d > 5*time.Second {
		t.Fatalf("kill took %s", d)
	}
	if !strings.Contains(logs(), "did not end in 200ms") {
		t.Fatalf("no timeout warning; log:\n%s", logs())
	}
}

// TestProcLogTails: ManageProcess logs takes its lines from the log's last
// procFileLogsTail bytes (dropping a cut first line); a NotifyOnExit notice
// carries at most the last procFileNotifyTail bytes.
func TestProcLogTails(t *testing.T) {
	m, f, pod, _ := bootPodWithJob(t, true)
	var b strings.Builder
	for i := 0; b.Len() < 300<<10; i++ {
		b.WriteString(strings.Repeat("x", 90))
		b.WriteString(" line ")
		b.WriteString(time.Duration(i).String())
		b.WriteString("\n")
	}
	logText := b.String()
	f.setFS(procsDir+"/p1.log", logText)
	lines := strings.Split(strings.TrimSuffix(logText, "\n"), "\n")

	ctx := context.Background()
	got, err := m.ManageProcess(ctx, pod, "logs", "p1", 3)
	if err != nil {
		t.Fatal(err)
	}
	if want := strings.Join(lines[len(lines)-3:], "\n") + "\n"; got != want {
		t.Fatalf("logs 3 = %q, want %q", got, want)
	}
	all, err := m.ManageProcess(ctx, pod, "logs", "p1", 1<<20)
	if err != nil {
		t.Fatal(err)
	}
	if len(all) > procFileLogsTail || !strings.HasSuffix(logText, all) || !strings.HasPrefix(all, strings.Repeat("x", 90)) {
		t.Fatalf("logs all: %d bytes, starts %q", len(all), all[:40])
	}
	if _, err := m.ManageProcess(ctx, pod, "logs", "p9", 3); err == nil {
		t.Fatal("no error for a missing log")
	}

	notices := make(chan model.ProcessExitNotice, 2)
	m.SetExitCallback(func(n model.ProcessExitNotice) { notices <- n })
	f.setFS(procsDir+"/p1.exit", "3\n")
	m.monitorPass(ctx)
	select {
	case n := <-notices:
		if n.ExitCode != 3 {
			t.Errorf("exit code %d", n.ExitCode)
		}
		if len(n.TailOutput) > procFileNotifyTail || !strings.HasSuffix(logText, n.TailOutput) {
			t.Errorf("tail: %d bytes, not the log's end", len(n.TailOutput))
		}
		if !strings.HasPrefix(n.TailOutput, strings.Repeat("x", 90)) {
			t.Errorf("tail starts mid-line: %q", n.TailOutput[:40])
		}
	default:
		t.Fatal("no exit notice")
	}
}

// TestProcLogsTailLinesDefault: tail_lines <= 0 returns the last 100 lines,
// as `tail -n 100` did before the bounded reads.
func TestProcLogsTailLinesDefault(t *testing.T) {
	m, f, pod, _ := bootPodWithJob(t, true)
	var b strings.Builder
	for i := 0; i < 150; i++ {
		b.WriteString("line " + time.Duration(i).String() + "\n")
	}
	f.setFS(procsDir+"/p1.log", b.String())
	lines := strings.SplitAfter(b.String(), "\n")
	want := strings.Join(lines[50:150], "")
	for _, n := range []int{0, -1} {
		got, err := m.ManageProcess(context.Background(), pod, "logs", "p1", n)
		if err != nil {
			t.Fatal(err)
		}
		if got != want {
			t.Fatalf("logs %d = %d bytes, want the last 100 lines", n, len(got))
		}
	}
}

// TestProcLogTailExactCap: a log of exactly the cap keeps its first line; one
// byte longer drops the (now partial) first line; a cut at a line boundary
// keeps the whole line after it.
func TestProcLogTailExactCap(t *testing.T) {
	m, f, pod, ps := bootPodWithJob(t, true)
	cid := ps.containerID
	const max = 32
	exact := "first line\n" + strings.Repeat("y", max-len("first line\n")-1) + "\n"
	if len(exact) != max {
		t.Fatalf("setup: %d bytes", len(exact))
	}
	for _, tc := range []struct{ log, want string }{
		{exact, exact},
		{"z" + exact, exact[len("first line\n"):]},
		{"zzz\n" + exact, exact},
		{"short\n", "short\n"},
		{strings.Repeat("q", 3*max), strings.Repeat("q", max)},
	} {
		f.setFS(procsDir+"/p1.log", tc.log)
		got, ok, err := m.readProcLogTail(context.Background(), pod.Slug, cid, procsDir+"/p1.log", max)
		if err != nil || !ok || got != tc.want {
			t.Errorf("tail of %q = %q, %v, %v; want %q", tc.log, got, ok, err, tc.want)
		}
	}
}

func TestProcLogLines(t *testing.T) {
	for _, tc := range []struct {
		s    string
		n    int
		want string
	}{
		{"a\nb\nc\n", 2, "b\nc\n"},
		{"a\nb\nc", 2, "b\nc"},
		{"a\nb\n", 5, "a\nb\n"},
		{"", 3, ""},
		{"\n", 3, "\n"},
		{"a\nb\n", 0, "a\nb\n"},
	} {
		if got := procLogLines(tc.s, tc.n); got != tc.want {
			t.Errorf("procLogLines(%q, %d) = %q, want %q", tc.s, tc.n, got, tc.want)
		}
	}
}

func TestProcWarnLimiter(t *testing.T) {
	logs := captureLog(t)
	now := time.Unix(1000, 0)
	l := &procWarnLimiter{now: func() time.Time { return now }}
	if l.warn("p", "/f", "x") != nil {
		t.Fatal("first warning suppressed")
	}
	if l.warn("p", "/f", "x") == nil {
		t.Fatal("repeat not suppressed")
	}
	if l.warn("p", "/g", "x") != nil || l.warn("q", "/f", "x") != nil {
		t.Fatal("other file or Pod suppressed")
	}
	now = now.Add(procFileWarnEvery)
	if l.warn("p", "/f", "x") != nil {
		t.Fatal("not logged again after the interval")
	}
	for i := 0; i < 2*procFileWarnMax; i++ {
		_ = l.warn("p", "/many/"+time.Duration(i).String(), "x")
	}
	if len(l.last) > procFileWarnMax {
		t.Fatalf("limiter remembers %d keys", len(l.last))
	}
	if !strings.Contains(logs(), `Pod "p": background job file /f treated as missing: x`) {
		t.Fatalf("log: %s", logs())
	}
}

// TestReadProcFileSentinel: the content is what precedes the exec's sentinel
// line, even with no final newline of its own; a script that exits 0 without
// running (no sentinel) reads as missing, logged.
func TestReadProcFileSentinel(t *testing.T) {
	logs := captureLog(t)
	m, f, pod, ps := bootPodWithJob(t, false)
	cid := ps.containerID
	f.setFS(procsDir+"/p1.exit", "7")
	if content, ok, err := m.readProcFile(context.Background(), pod.Slug, cid, procsDir+"/p1.exit", procFileExitMax, false); err != nil || !ok || content != "7" {
		t.Fatalf("no final newline: %q, %v, %v", content, ok, err)
	}
	f.mu.Lock()
	f.rootExecSkip = true
	f.mu.Unlock()
	if content, ok, err := m.readProcFile(context.Background(), pod.Slug, cid, procsDir+"/p1.exit", procFileExitMax, false); err != nil || ok || content != "" {
		t.Fatalf("skipped script: %q, %v, %v; want missing", content, ok, err)
	}
	if !strings.Contains(logs(), "exits 0 without running") {
		t.Fatalf("no warning; log:\n%s", logs())
	}
}
