package sandbox

import (
	"context"
	"fmt"
	"io"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/EnigmaCurry/ratchet/internal/model"
)

// shortMonitorBatch shortens the monitor batch window for a test.
func shortMonitorBatch(t *testing.T, d time.Duration) {
	t.Helper()
	prev := monitorBatchWindow
	monitorBatchWindow = d
	t.Cleanup(func() { monitorBatchWindow = prev })
}

// shortMonitorEventsPerMin lowers the flood threshold for a test.
func shortMonitorEventsPerMin(t *testing.T, n int) {
	t.Helper()
	prev := maxMonitorEventsPerMin
	maxMonitorEventsPerMin = n
	t.Cleanup(func() { maxMonitorEventsPerMin = prev })
}

// isMonitorExec reports whether an exec is one of our background monitor execs.
func isMonitorExec(cfg ExecConfig) bool {
	return len(cfg.Cmd) == 3 && cfg.Cmd[0] == "bash" && cfg.Cmd[1] == "-c" &&
		strings.Contains(cfg.Cmd[2], "$RATCHET_MON_PID") && strings.Contains(cfg.Cmd[2], `eval "$RATCHET_CMD"`)
}

// noticeRecorder collects MonitorNotice events from a monitor callback.
type noticeRecorder struct {
	mu      sync.Mutex
	notices []model.MonitorNotice
}

func (r *noticeRecorder) add(n model.MonitorNotice) {
	r.mu.Lock()
	r.notices = append(r.notices, n)
	r.mu.Unlock()
}

func (r *noticeRecorder) snapshot() []model.MonitorNotice {
	r.mu.Lock()
	defer r.mu.Unlock()
	out := make([]model.MonitorNotice, len(r.notices))
	copy(out, r.notices)
	return out
}

func waitForCond(t *testing.T, timeout time.Duration, cond func() bool, msg string) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if cond() {
			return
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for: %s", msg)
}

// bootMonitorPod boots a fake Pod and returns the manager, fake and a recorder.
func bootMonitorPod(t *testing.T, slug string) (*SandboxManager, *fakeDocker, model.Pod, *noticeRecorder) {
	t.Helper()
	m, f := newTestManager(t, "", nil)
	pod := testPod(slug)
	if err := m.EnsurePodResources(context.Background(), pod); err != nil {
		t.Fatalf("EnsurePodResources: %v", err)
	}
	rec := &noticeRecorder{}
	m.SetMonitorCallback(rec.add)
	return m, f, pod, rec
}

// TestMonitorStreamBatchesStdout: several stdout lines arriving within the
// batch window coalesce into a single non-exit MonitorNotice.
func TestMonitorStreamBatchesStdout(t *testing.T) {
	shortMonitorBatch(t, 30*time.Millisecond)
	m, f, pod, rec := bootMonitorPod(t, "monbatch")

	f.mu.Lock()
	f.streamHandler = func(cfg ExecConfig, _ io.Reader, stdout io.Writer) bool {
		if !isMonitorExec(cfg) {
			return false
		}
		_, _ = stdout.Write([]byte("line1\n"))
		time.Sleep(5 * time.Millisecond)
		_, _ = stdout.Write([]byte("line2\n"))
		time.Sleep(5 * time.Millisecond)
		_, _ = stdout.Write([]byte("line3\n"))
		time.Sleep(80 * time.Millisecond) // let the debounce fire before EOF
		return true
	}
	f.mu.Unlock()

	info, err := m.StartMonitor(context.Background(), model.MonitorRequest{
		Pod: pod, BotID: "b", Command: "printf 'line1\\nline2\\nline3\\n'", Description: "batch", Persistent: true,
	})
	if err != nil {
		t.Fatalf("StartMonitor: %v", err)
	}
	if info.MonitorID != "m1" {
		t.Fatalf("monitor id = %q, want m1", info.MonitorID)
	}

	waitForCond(t, 3*time.Second, func() bool { return len(rec.snapshot()) >= 1 }, "first batch notice")

	got := rec.snapshot()
	if got[0].Output != "line1\nline2\nline3\n" {
		t.Fatalf("batched output = %q, want %q", got[0].Output, "line1\nline2\nline3\n")
	}
	if got[0].Exited {
		t.Fatalf("batch notice must not be an exit notice: %+v", got[0])
	}
	if got[0].BotID != "b" || got[0].Description != "batch" {
		t.Fatalf("batch notice metadata = %+v", got[0])
	}
}

// TestMonitorStreamCoalescesExit: trailing stdout plus a quick exit coalesce
// into a single exit notice.
func TestMonitorStreamCoalescesExit(t *testing.T) {
	shortMonitorBatch(t, 500*time.Millisecond)
	m, f, pod, rec := bootMonitorPod(t, "monexit")

	f.mu.Lock()
	f.streamHandler = func(cfg ExecConfig, _ io.Reader, stdout io.Writer) bool {
		if !isMonitorExec(cfg) {
			return false
		}
		_, _ = stdout.Write([]byte("ready\n"))
		return true // exit before the debounce fires
	}
	f.mu.Unlock()

	if _, err := m.StartMonitor(context.Background(), model.MonitorRequest{
		Pod: pod, BotID: "b", Command: "echo ready", Description: "wait",
	}); err != nil {
		t.Fatalf("StartMonitor: %v", err)
	}

	waitForCond(t, 3*time.Second, func() bool { return len(rec.snapshot()) >= 1 }, "exit notice")

	got := rec.snapshot()
	if len(got) != 1 {
		t.Fatalf("got %d notices, want exactly 1: %+v", len(got), got)
	}
	if got[0].Output != "ready\n" || !got[0].Exited || got[0].ExitCode != 0 {
		t.Fatalf("coalesced exit notice = %+v", got[0])
	}
}

// TestMonitorStreamTimeout: a non-persistent monitor emits a timed-out notice
// once TimeoutSeconds elapses.
func TestMonitorStreamTimeout(t *testing.T) {
	shortMonitorBatch(t, 30*time.Millisecond)
	m, f, pod, rec := bootMonitorPod(t, "montimeout")

	f.mu.Lock()
	f.streamHandler = func(cfg ExecConfig, _ io.Reader, stdout io.Writer) bool {
		if !isMonitorExec(cfg) {
			return false
		}
		_, _ = stdout.Write([]byte("started\n"))
		time.Sleep(3 * time.Second) // outlive the 1s timeout
		return true
	}
	f.mu.Unlock()

	if _, err := m.StartMonitor(context.Background(), model.MonitorRequest{
		Pod: pod, BotID: "b", Command: "sleep 30", Description: "long", TimeoutSeconds: 1,
	}); err != nil {
		t.Fatalf("StartMonitor: %v", err)
	}

	waitForCond(t, 5*time.Second, func() bool {
		for _, n := range rec.snapshot() {
			if n.TimedOut {
				return true
			}
		}
		return false
	}, "timeout notice")

	for _, n := range rec.snapshot() {
		if n.TimedOut && (!n.Exited || n.ExitCode != 0) {
			t.Fatalf("timeout notice = %+v", n)
		}
	}
}

// TestMonitorStreamRateStop: a noisy monitor past the flood threshold is
// auto-stopped with a single rate-stopped notice.
func TestMonitorStreamRateStop(t *testing.T) {
	shortMonitorBatch(t, 10*time.Millisecond)
	shortMonitorEventsPerMin(t, 3)
	m, f, pod, rec := bootMonitorPod(t, "monrate")

	f.mu.Lock()
	f.streamHandler = func(cfg ExecConfig, _ io.Reader, stdout io.Writer) bool {
		if !isMonitorExec(cfg) {
			return false
		}
		for i := 0; i < 20; i++ {
			_, _ = stdout.Write([]byte(fmt.Sprintf("line%d\n", i)))
			time.Sleep(15 * time.Millisecond) // each line becomes its own batch
		}
		return true
	}
	f.mu.Unlock()

	if _, err := m.StartMonitor(context.Background(), model.MonitorRequest{
		Pod: pod, BotID: "b", Command: "yes", Description: "noisy", Persistent: true,
	}); err != nil {
		t.Fatalf("StartMonitor: %v", err)
	}

	waitForCond(t, 3*time.Second, func() bool {
		for _, n := range rec.snapshot() {
			if n.RateStopped {
				return true
			}
		}
		return false
	}, "rate-stopped notice")

	var rateStopped *model.MonitorNotice
	for i := range rec.snapshot() {
		if rec.snapshot()[i].RateStopped {
			rateStopped = &rec.snapshot()[i]
		}
	}
	if rateStopped == nil || !rateStopped.Exited {
		t.Fatalf("rate-stopped notice missing or not marked exited: %+v", rateStopped)
	}
	// The monitor must be gone from the active map.
	ps := m.getPodState(podKey(pod))
	ps.monMu.Lock()
	active := len(ps.monitors)
	ps.monMu.Unlock()
	if active != 0 {
		t.Fatalf("%d active monitors after rate-stop, want 0", active)
	}
}

// TestMonitorStreamSuppressesOnStopAndAbort: StopMonitor and AbortPodMonitors
// suppress the exit notice.
func TestMonitorStreamSuppressesOnStopAndAbort(t *testing.T) {
	for _, tc := range []string{"stop", "abort"} {
		t.Run(tc, func(t *testing.T) {
			shortMonitorBatch(t, time.Second)
			m, f, pod, rec := bootMonitorPod(t, "monsuppress-"+tc)

			f.mu.Lock()
			f.streamHandler = func(cfg ExecConfig, _ io.Reader, stdout io.Writer) bool {
				if !isMonitorExec(cfg) {
					return false
				}
				_, _ = stdout.Write([]byte("partial\n"))
				time.Sleep(2 * time.Second) // keep the stream open past the stop/abort
				return true
			}
			f.mu.Unlock()

			info, err := m.StartMonitor(context.Background(), model.MonitorRequest{
				Pod: pod, BotID: "b", Command: "sleep 5", Description: "watch", Persistent: true,
			})
			if err != nil {
				t.Fatalf("StartMonitor: %v", err)
			}

			waitForCond(t, 3*time.Second, func() bool {
				ps := m.getPodState(podKey(pod))
				ps.monMu.Lock()
				defer ps.monMu.Unlock()
				return len(ps.monitors) == 1
			}, "monitor registered")

			switch tc {
			case "stop":
				if stopped, err := m.StopMonitor(context.Background(), pod, info.MonitorID); err != nil || !stopped {
					t.Fatalf("StopMonitor = (%v, %v)", stopped, err)
				}
			case "abort":
				m.AbortPodMonitors(pod, "b")
			}

			// Give the stream time to unwind; no notice should arrive.
			time.Sleep(150 * time.Millisecond)
			if got := rec.snapshot(); len(got) != 0 {
				t.Fatalf("%s emitted %d notices, want 0: %+v", tc, len(got), got)
			}
		})
	}
}

// TestMonitorBatcherSilentOnceStopped: a monitor stopped or aborted while its
// batcher is about to emit sends nothing more, though its context may not have
// been seen yet. A late notice would wake a bot that has just called
// monitor_stop, is being deleted or had its history reset, or whose Pod is being
// reset, recreated, removed or locked. (Stopping or archiving a bot leaves its
// monitors running.)
func TestMonitorBatcherSilentOnceStopped(t *testing.T) {
	marks := map[string]func(*podMonitor){
		"stop":  func(mon *podMonitor) { mon.stopped.Store(true) },
		"abort": func(mon *podMonitor) { mon.aborted.Store(true) },
	}
	// run feeds the batcher one full batch and returns the notices it sent.
	run := func(t *testing.T, mon *podMonitor, onFlood func()) []model.MonitorNotice {
		t.Helper()
		m := &SandboxManager{}
		rec := &noticeRecorder{}
		m.SetMonitorCallback(rec.add)
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		mon.cancel = cancel
		mon.batchWindow = time.Hour
		r, w := io.Pipe()
		go func() {
			_, _ = w.Write([]byte(strings.Repeat("x", maxMonitorBatchBytes-1) + "\n"))
			_ = w.Close()
		}()
		m.runMonitorBatcher(ctx, mon, r, onFlood)
		return rec.snapshot()
	}

	t.Run("running", func(t *testing.T) {
		if got := run(t, &podMonitor{maxEventsPerMin: 1}, func() {}); len(got) != 1 || got[0].Exited {
			t.Fatalf("got %d notices, want one batch: %+v", len(got), got)
		}
	})
	for name, mark := range marks {
		t.Run(name+" before a batch", func(t *testing.T) {
			mon := &podMonitor{maxEventsPerMin: 1}
			mark(mon)
			if got := run(t, mon, func() {}); len(got) != 0 {
				t.Fatalf("got %d notices after %s, want 0", len(got), name)
			}
		})
		// Killing a noisy monitor's process group can take seconds, and the
		// monitor can be stopped meanwhile.
		t.Run(name+" during the flood kill", func(t *testing.T) {
			mon := &podMonitor{maxEventsPerMin: 0}
			killed := false
			got := run(t, mon, func() { killed = true; mark(mon) })
			if !killed {
				t.Fatal("the flood guard did not trip")
			}
			if len(got) != 0 {
				t.Fatalf("got %d notices after %s, want 0", len(got), name)
			}
		})
	}
}

// TestMonitorKeepsItsSettings: a running monitor keeps the tuning knobs it
// started with. Its goroutines may outlive the test that shortened them, so
// reading the package variables there would be a data race.
func TestMonitorKeepsItsSettings(t *testing.T) {
	shortMonitorBatch(t, 10*time.Millisecond)
	shortMonitorEventsPerMin(t, 2)
	m, f, pod, rec := bootMonitorPod(t, "monknobs")

	changed := make(chan struct{})
	second := make(chan struct{})
	finish := make(chan struct{})
	f.mu.Lock()
	f.streamHandler = func(cfg ExecConfig, _ io.Reader, stdout io.Writer) bool {
		if !isMonitorExec(cfg) {
			return false
		}
		<-changed
		_, _ = stdout.Write([]byte("one\n"))
		<-second
		_, _ = stdout.Write([]byte("two\n"))
		<-finish
		return true
	}
	f.mu.Unlock()
	defer close(finish)

	if _, err := m.StartMonitor(context.Background(), model.MonitorRequest{
		Pod: pod, BotID: "b", Command: "echo line", Description: "knobs", Persistent: true,
	}); err != nil {
		t.Fatalf("StartMonitor: %v", err)
	}
	monitorBatchWindow = time.Hour
	maxMonitorEventsPerMin = 0
	close(changed)

	// The first batch creates the timer, the second one reuses it.
	waitForCond(t, 3*time.Second, func() bool { return len(rec.snapshot()) >= 1 }, "first batch notice")
	close(second)
	waitForCond(t, 3*time.Second, func() bool { return len(rec.snapshot()) >= 2 }, "second batch notice")
	for i, want := range []string{"one\n", "two\n"} {
		if got := rec.snapshot()[i]; got.RateStopped || got.Output != want {
			t.Fatalf("notice %d = %+v, want the plain batch %q", i, got, want)
		}
	}
}

// TestAbortSilencesAllMonitorsBeforeKilling: killing a process group can take
// seconds, so a bot's other monitors must be silent before the first kill.
func TestAbortSilencesAllMonitorsBeforeKilling(t *testing.T) {
	m, f, pod, _ := bootMonitorPod(t, "monabortall")
	finish := make(chan struct{})
	defer close(finish)

	var mons []*podMonitor
	var kills int
	var loud []string
	f.mu.Lock()
	f.streamHandler = func(cfg ExecConfig, _ io.Reader, _ io.Writer) bool {
		if isMonitorExec(cfg) {
			<-finish
			return true
		}
		if !strings.Contains(strings.Join(cfg.Cmd, " "), "kill -TERM") {
			return false
		}
		// AbortPodMonitors waits for each kill, so this runs in its place.
		kills++
		for _, mon := range mons {
			if !mon.aborted.Load() {
				loud = append(loud, mon.ID)
			}
		}
		return true
	}
	f.mu.Unlock()

	for i := 0; i < 3; i++ {
		if _, err := m.StartMonitor(context.Background(), model.MonitorRequest{
			Pod: pod, BotID: "b", Command: "sleep 5", Description: "several", Persistent: true,
		}); err != nil {
			t.Fatalf("StartMonitor: %v", err)
		}
	}
	ps := m.getPodState(podKey(pod))
	ps.monMu.Lock()
	for _, mon := range ps.monitors {
		mons = append(mons, mon)
	}
	ps.monMu.Unlock()

	m.AbortPodMonitors(pod, "b")
	if kills != 3 {
		t.Fatalf("%d kills, want 3", kills)
	}
	if len(loud) != 0 {
		t.Fatalf("monitors still able to deliver during a kill: %v", loud)
	}
}

// TestListMonitorsFiltersAndDoesNotBoot: ListMonitors filters by bot and never
// boots a sleeping Pod.
func TestListMonitorsFiltersAndDoesNotBoot(t *testing.T) {
	m, f, pod, _ := bootMonitorPod(t, "monlist")

	// Keep the monitors running so they stay active while we list them.
	f.mu.Lock()
	f.streamHandler = func(cfg ExecConfig, _ io.Reader, stdout io.Writer) bool {
		if !isMonitorExec(cfg) {
			return false
		}
		time.Sleep(3 * time.Second)
		return true
	}
	f.mu.Unlock()

	start := func(botID, desc string) string {
		info, err := m.StartMonitor(context.Background(), model.MonitorRequest{
			Pod: pod, BotID: botID, Command: "sleep 5", Description: desc,
		})
		if err != nil {
			t.Fatalf("StartMonitor(%s): %v", botID, err)
		}
		return info.MonitorID
	}
	start("b1", "first")
	start("b1", "second")
	start("b2", "third")

	all, err := m.ListMonitors(context.Background(), pod, "")
	if err != nil {
		t.Fatalf("ListMonitors: %v", err)
	}
	if len(all) != 3 {
		t.Fatalf("ListMonitors(all) = %d, want 3", len(all))
	}
	b1, _ := m.ListMonitors(context.Background(), pod, "b1")
	if len(b1) != 2 {
		t.Fatalf("ListMonitors(b1) = %d, want 2", len(b1))
	}
	b2, _ := m.ListMonitors(context.Background(), pod, "b2")
	if len(b2) != 1 {
		t.Fatalf("ListMonitors(b2) = %d, want 1", len(b2))
	}
	if len(b1) == 2 && (b1[0].BotID != "b1" || b1[1].BotID != "b1") {
		t.Fatalf("ListMonitors(b1) returned wrong bots: %+v", b1)
	}

	// A never-booted Pod lists empty and creates no container.
	m2, f2 := newTestManager(t, "", nil)
	sleeping := testPod("monlist-sleeping")
	got, err := m2.ListMonitors(context.Background(), sleeping, "")
	if err != nil {
		t.Fatalf("ListMonitors(sleeping): %v", err)
	}
	if len(got) != 0 {
		t.Fatalf("ListMonitors(sleeping) = %d, want 0", len(got))
	}
	f2.mu.Lock()
	containers := len(f2.containers)
	f2.mu.Unlock()
	if containers != 0 {
		t.Fatalf("ListMonitors booted a sleeping Pod: %d containers", containers)
	}
}
