package sandbox

import (
	"context"
	"io"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/EnigmaCurry/ratchet/internal/model"
)

// trackTestJob adds a background job procID (notify on exit) to pod.
func trackTestJob(t *testing.T, m *SandboxManager, pod model.Pod, procID string) *bgJob {
	t.Helper()
	ps := m.getPodState(podKey(pod))
	job := &bgJob{ProcID: procID, PodID: pod.ID, PodSlug: pod.Slug, BotID: "b", Command: "x",
		LogPath: procsDir + "/" + procID + ".log", NotifyOnExit: true, StartedAt: time.Now()}
	ps.mu.Lock()
	m.trackJob(ps, job)
	ps.mu.Unlock()
	return job
}

// lockWithin takes ps.mu or fails the test after d (the monitor must not
// hold it while it reads).
func lockWithin(t *testing.T, ps *podState, d time.Duration) {
	t.Helper()
	deadline := time.Now().Add(d)
	for !ps.mu.TryLock() {
		if time.Now().After(deadline) {
			t.Error("ps.mu held during the monitor's read")
			return
		}
		time.Sleep(time.Millisecond)
	}
}

// TestMonitorStuckPodDoesNotDelayOthers (backlog #113): the job monitor has
// its own loop and a pass per Pod, so a Pod whose proc-file reads hang
// (here past the test, with a per-Pod bound far longer) delays neither
// another Pod's exit notice nor its own other operations (the reads run
// without ps.mu), and never runs two passes at once.
func TestMonitorStuckPodDoesNotDelayOthers(t *testing.T) {
	shortProcTimeouts(t, time.Minute, time.Minute)
	m, f := newTestManager(t, "", nil)
	stuck, healthy := testPod("stuck"), testPod("healthy")
	ctx, cancel := context.WithCancel(context.Background())
	for _, p := range []model.Pod{stuck, healthy} {
		if err := m.EnsurePodResources(ctx, p); err != nil {
			cancel()
			t.Fatal(err)
		}
	}
	// The fake's file system is shared: distinct proc ids per Pod.
	trackTestJob(t, m, stuck, "p1")
	trackTestJob(t, m, healthy, "p2")
	var entered atomic.Int32
	release := make(chan struct{})
	f.mu.Lock()
	f.streamHandler = func(cfg ExecConfig, _ io.Reader, _ io.Writer) bool {
		if isProcFileExec(cfg, "/p1.exit") {
			entered.Add(1)
			<-release
			return true
		}
		return false
	}
	f.mu.Unlock()
	notices := make(chan model.ProcessExitNotice, 4)
	m.SetExitCallback(func(n model.ProcessExitNotice) { notices <- n })

	// Drain monitorLoop (and every monitorPod pass it started) before
	// shortProcTimeouts's earlier-registered t.Cleanup restores the package
	// timeout globals.
	loopDone := make(chan struct{})
	go func() {
		defer close(loopDone)
		m.monitorLoop(ctx)
	}()
	t.Cleanup(func() {
		cancel()
		close(release)
		<-loopDone
	})

	deadline := time.Now().Add(15 * time.Second)
	for entered.Load() == 0 {
		if time.Now().After(deadline) {
			t.Fatal("the stuck Pod's read never started")
		}
		time.Sleep(5 * time.Millisecond)
	}
	f.setFS(procsDir+"/p2.exit", "7\n")
	start := time.Now()
	select {
	case n := <-notices:
		if n.ProcID != "p2" || n.ExitCode != 7 {
			t.Fatalf("notice %+v", n)
		}
		if d := time.Since(start); d > 15*time.Second {
			t.Fatalf("healthy Pod's notice took %s", d)
		}
		t.Logf("healthy Pod's notice after %s while the other Pod's read hangs", time.Since(start).Round(time.Millisecond))
	case <-time.After(15 * time.Second):
		t.Fatal("no exit notice for the healthy Pod while another Pod's read hangs")
	}
	// The stuck Pod's own operations are not blocked by its monitor.
	ps := m.getPodState(podKey(stuck))
	lockWithin(t, ps, 5*time.Second)
	ps.mu.Unlock()
	octx, ocancel := context.WithTimeout(ctx, 5*time.Second)
	defer ocancel()
	if _, err := m.ManageProcess(octx, stuck, "list", "", 0); err != nil {
		t.Fatalf("ManageProcess on the stuck Pod: %v", err)
	}
	// Confirm subsequent monitor ticks (and a direct monitorPass) run while
	// stuck is still blocked without starting a second pass on stuck.
	trackTestJob(t, m, healthy, "p3")
	f.setFS(procsDir+"/p3.exit", "0\n")
	select {
	case n := <-notices:
		if n.ProcID != "p3" || n.ExitCode != 0 {
			t.Fatalf("second tick notice %+v", n)
		}
	case <-time.After(15 * time.Second):
		t.Fatal("no exit notice on subsequent monitor tick")
	}
	m.monitorPass(ctx)
	if n := entered.Load(); n != 1 {
		t.Fatalf("%d passes in flight on the stuck Pod, want 1", n)
	}
}

// TestMonitorDiscardsStaleSnapshot (backlog #113): what the monitor read
// outside ps.mu is applied only if the container and the job are unchanged.
// A reset meanwhile (jobs marked killed), a new container, or a replaced
// job each discard it: no notice, and the job keeps its new state.
func TestMonitorDiscardsStaleSnapshot(t *testing.T) {
	for _, tc := range []string{"reset", "new container", "job replaced", "unchanged"} {
		t.Run(tc, func(t *testing.T) {
			m, f := newTestManager(t, "", nil)
			pod := testPod("stale")
			ctx := context.Background()
			if err := m.EnsurePodResources(ctx, pod); err != nil {
				t.Fatal(err)
			}
			ps := m.getPodState(podKey(pod))
			job := trackTestJob(t, m, pod, "p1")
			f.setFS(procsDir+"/p1.exit", "0\n")
			var replacement *bgJob
			var once sync.Once
			f.mu.Lock()
			f.streamHandler = func(cfg ExecConfig, _ io.Reader, _ io.Writer) bool {
				if !isProcFileExec(cfg, "/p1.exit") {
					return false
				}
				once.Do(func() {
					switch tc {
					case "reset":
						if err := m.ResetPodVM(ctx, pod); err != nil {
							t.Errorf("ResetPodVM: %v", err)
						}
					case "new container":
						lockWithin(t, ps, time.Second)
						ps.containerID = "another-container"
						ps.mu.Unlock()
					case "job replaced":
						lockWithin(t, ps, time.Second)
						replacement = &bgJob{ProcID: "p1", PodID: pod.ID, PodSlug: pod.Slug, LogPath: job.LogPath, NotifyOnExit: true}
						ps.jobs["p1"] = replacement
						ps.mu.Unlock()
					}
				})
				return false // the read itself goes on
			}
			f.mu.Unlock()
			var got []model.ProcessExitNotice
			m.SetExitCallback(func(n model.ProcessExitNotice) { got = append(got, n) })
			m.monitorPass(ctx)

			ps.mu.Lock()
			defer ps.mu.Unlock()
			switch tc {
			case "unchanged":
				if len(got) != 1 || job.FinishedAt == nil || *job.ExitCode != 0 {
					t.Fatalf("unchanged: notices %d, job %+v", len(got), job)
				}
				return
			case "reset":
				if job.ExitCode == nil || *job.ExitCode != 137 {
					t.Fatalf("reset: job exit %v, want the reset's 137", job.ExitCode)
				}
			case "new container":
				if job.FinishedAt != nil {
					t.Fatal("new container: job of the old one marked finished")
				}
			case "job replaced":
				if job.FinishedAt != nil || replacement.FinishedAt != nil {
					t.Fatal("job replaced: a job marked finished from the old snapshot")
				}
			}
			if len(got) != 0 {
				t.Fatalf("%s: %d notices from a stale snapshot", tc, len(got))
			}
		})
	}
}

// TestMonitorNoticeOnce (backlog #113): passes that overlap on one Pod (two
// monitorPod calls, past the per-Pod guard) still fire one exit notice: the
// first to mark the job finished under ps.mu wins.
func TestMonitorNoticeOnce(t *testing.T) {
	m, f := newTestManager(t, "", nil)
	pod := testPod("once")
	ctx := context.Background()
	if err := m.EnsurePodResources(ctx, pod); err != nil {
		t.Fatal(err)
	}
	trackTestJob(t, m, pod, "p1")
	f.setFS(procsDir+"/p1.exit", "0\n")
	var gate sync.WaitGroup
	gate.Add(2)
	f.mu.Lock()
	f.streamHandler = func(cfg ExecConfig, _ io.Reader, _ io.Writer) bool {
		if isProcFileExec(cfg, "/p1.exit") {
			gate.Done()
			gate.Wait() // both passes have read the snapshot
		}
		return false
	}
	f.mu.Unlock()
	var n atomic.Int32
	m.SetExitCallback(func(model.ProcessExitNotice) { n.Add(1) })
	ps := m.getPodState(podKey(pod))
	var wg sync.WaitGroup
	for i := 0; i < 2; i++ {
		wg.Add(1)
		go func() { defer wg.Done(); m.monitorPod(ctx, ps) }()
	}
	wg.Wait()
	if got := n.Load(); got != 1 {
		t.Fatalf("%d exit notices, want 1", got)
	}
}
