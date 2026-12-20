package sandbox

import (
	"context"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/EnigmaCurry/ratchet/internal/config"
	"github.com/EnigmaCurry/ratchet/internal/model"
)

// statusLog records the VM statuses a manager fires.
type statusLog struct {
	mu  sync.Mutex
	sts []model.PodVMStatus
}

func newStatusLog(m *SandboxManager) *statusLog {
	l := &statusLog{}
	m.SetVMStatusCallback(func(st model.PodVMStatus) {
		l.mu.Lock()
		l.sts = append(l.sts, st)
		l.mu.Unlock()
	})
	return l
}

// count returns how many statuses of pod (in state, or any when "") fired.
func (l *statusLog) count(pod model.Pod, state string) int {
	l.mu.Lock()
	defer l.mu.Unlock()
	n := 0
	for _, st := range l.sts {
		if st.PodID == pod.ID && (state == "" || st.State == state) {
			n++
		}
	}
	return n
}

func setVar[T any](t *testing.T, p *T, v T) {
	t.Helper()
	old := *p
	*p = v
	t.Cleanup(func() { *p = old })
}

// blockHook returns a fake engine hook that blocks requests for container
// name until the test ends, counting them in entered.
func blockHook(t *testing.T, name string, entered *atomic.Int32) func(string) {
	release := make(chan struct{})
	t.Cleanup(func() { close(release) })
	return func(n string) {
		if n == name {
			entered.Add(1)
			<-release
		}
	}
}

func waitFor(t *testing.T, d time.Duration, what string, cond func() bool) time.Duration {
	t.Helper()
	start := time.Now()
	for !cond() {
		if time.Since(start) > d {
			t.Fatalf("%s: not after %s", what, d)
		}
		time.Sleep(5 * time.Millisecond)
	}
	return time.Since(start)
}

func containerOf(m *SandboxManager, pod model.Pod) string {
	ps := m.getPodState(podKey(pod))
	ps.mu.Lock()
	defer ps.mu.Unlock()
	return ps.containerID
}

// TestReapStuckPodDoesNotDelayOthers (backlog #117): the reaper starts a
// pass per Pod, so a Pod whose top call hangs (its probe bound set far
// beyond the test) delays no other Pod's reap; the stuck Pod never gets a
// second reap pass; and a reset of the stuck Pod aborts its probe and
// reaps it once, with no reap of the reaper's own on top.
func TestReapStuckPodDoesNotDelayOthers(t *testing.T) {
	setVar(t, &reapProbeTimeout, time.Minute)
	m, f := newTestManager(t, "", func(cfg *config.Config) {
		cfg.DefaultIdleReapS = 0
		cfg.ReaperIntervalS = 1
	})
	log := newStatusLog(m)
	stuck, idle := testPod("stuckreap"), testPod("idlereap")
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	for _, p := range []model.Pod{stuck, idle} {
		if err := m.EnsurePodResources(ctx, p); err != nil {
			t.Fatal(err)
		}
	}
	var entered atomic.Int32
	f.mu.Lock()
	f.topHook = blockHook(t, PodContainerName(stuck), &entered)
	f.mu.Unlock()

	go m.reaperLoop(ctx)
	// Two passes reap an idle Pod (the first marks it idle): about 2s.
	took := waitFor(t, 4*time.Second, "idle Pod reaped while another Pod's top hangs", func() bool { return containerOf(m, idle) == "" })
	t.Logf("idle Pod reaped after %s (two 1s passes) while the other Pod's top hangs", took.Round(time.Millisecond))
	if took > 3*time.Second {
		t.Fatalf("idle Pod reaped only after %s", took)
	}
	if n := log.count(idle, "reaped"); n != 1 {
		t.Fatalf("idle Pod reaped %d times", n)
	}
	time.Sleep(1500 * time.Millisecond) // more ticks
	if n := entered.Load(); n != 1 {
		t.Fatalf("%d reap passes in flight on the stuck Pod, want 1", n)
	}

	// A reset aborts the stuck probe (the reaper holds the abortable lock)
	// and tears the Pod down; the aborted probe reaps nothing itself.
	start := time.Now()
	if err := m.ResetPodVM(ctx, stuck); err != nil {
		t.Fatal(err)
	}
	if d := time.Since(start); d > 2*time.Second {
		t.Fatalf("ResetPodVM waited %s for the stuck reap pass", d)
	}
	time.Sleep(1500 * time.Millisecond)
	if n := log.count(stuck, "reaped"); n != 1 {
		t.Fatalf("stuck Pod: %d reaped statuses, want the reset's 1", n)
	}
}

// TestReapProbeDeadline (backlog #117): a top call that never ends holds the
// reap pass (and ps.mu) only up to reapProbeTimeout, and reaps nothing: a
// Pod is reaped only on the engine's word.
func TestReapProbeDeadline(t *testing.T) {
	setVar(t, &reapProbeTimeout, 200*time.Millisecond)
	m, f := newTestManager(t, "", func(cfg *config.Config) { cfg.DefaultIdleReapS = 0 })
	log := newStatusLog(m)
	pod := testPod("probe")
	ctx := context.Background()
	if err := m.EnsurePodResources(ctx, pod); err != nil {
		t.Fatal(err)
	}
	var entered atomic.Int32
	f.mu.Lock()
	f.topHook = blockHook(t, PodContainerName(pod), &entered)
	f.mu.Unlock()
	done := make(chan struct{})
	go func() { m.reapPass(ctx); m.reapPass(ctx); close(done) }()
	select {
	case <-done:
	case <-time.After(3 * time.Second):
		t.Fatal("two reap passes still running past their probe deadlines")
	}
	if containerOf(m, pod) == "" || log.count(pod, "reaped") != 0 {
		t.Fatal("a Pod whose top timed out was reaped")
	}
}

// TestReapNoDouble (backlog #117): overlapping reap passes on an idle Pod
// reap it once.
func TestReapNoDouble(t *testing.T) {
	m, f := newTestManager(t, "", func(cfg *config.Config) { cfg.DefaultIdleReapS = 0 })
	log := newStatusLog(m)
	pod := testPod("double")
	ctx := context.Background()
	if err := m.EnsurePodResources(ctx, pod); err != nil {
		t.Fatal(err)
	}
	m.reapPass(ctx) // marks it idle
	var gate sync.WaitGroup
	gate.Add(1)
	var tops atomic.Int32
	f.mu.Lock()
	f.topHook = func(string) { tops.Add(1); gate.Wait() }
	f.mu.Unlock()
	var wg sync.WaitGroup
	for i := 0; i < 3; i++ {
		wg.Add(1)
		go func() { defer wg.Done(); m.reapPass(ctx) }()
	}
	waitFor(t, 2*time.Second, "first reap pass in its top call", func() bool { return tops.Load() >= 1 })
	time.Sleep(100 * time.Millisecond)
	gate.Done()
	wg.Wait()
	m.reapPass(ctx)
	if n := log.count(pod, "reaped"); n != 1 {
		t.Fatalf("idle Pod reaped %d times", n)
	}
	if n := tops.Load(); n != 1 {
		t.Fatalf("%d reap probes, want 1 (overlapping passes skipped, then nothing left to reap)", n)
	}
}

// TestStatsStuckPodDoesNotDelayOthers (backlog #117): a Pod whose stats call
// hangs delays no other Pod's status, and never gets a second stats pass.
func TestStatsStuckPodDoesNotDelayOthers(t *testing.T) {
	setVar(t, &statsPodTimeout, time.Minute)
	m, f := newTestManager(t, "", nil)
	stuck, other := testPod("stuckstats"), testPod("okstats")
	ctx := context.Background()
	for _, p := range []model.Pod{stuck, other} {
		if err := m.EnsurePodResources(ctx, p); err != nil {
			t.Fatal(err)
		}
	}
	log := newStatusLog(m)
	var entered atomic.Int32
	f.mu.Lock()
	f.statsHook = blockHook(t, PodContainerName(stuck), &entered)
	f.mu.Unlock()
	statting := func(ps *podState) *atomic.Bool { return &ps.statting }
	m.startPodPasses(ctx, statting, m.statsPod)
	took := waitFor(t, 2*time.Second, "other Pod's status while a Pod's stats hang", func() bool { return log.count(other, "") >= 1 })
	t.Logf("other Pod's status after %s", took.Round(time.Millisecond))
	waitFor(t, 2*time.Second, "stuck Pod's stats call", func() bool { return entered.Load() == 1 })
	m.startPodPasses(ctx, statting, m.statsPod)
	waitFor(t, 2*time.Second, "other Pod's second status", func() bool { return log.count(other, "") >= 2 })
	if n := entered.Load(); n != 1 {
		t.Fatalf("%d stats passes in flight on the stuck Pod, want 1", n)
	}
	if n := log.count(stuck, ""); n != 0 {
		t.Fatalf("stuck Pod fired %d statuses", n)
	}
}

// TestStartPodPassesGuard (backlog #113, #117): a Pod still in a pass of a
// kind gets no second pass of that kind (no goroutine piles up behind its
// lock), other Pods and other kinds are not held back, and the Pod gets a
// pass again once its pass ends.
func TestStartPodPassesGuard(t *testing.T) {
	m, _ := newTestManager(t, "", nil)
	a, b := testPod("guarda"), testPod("guardb")
	psA, psB := m.getPodState(podKey(a)), m.getPodState(podKey(b))
	release := make(chan struct{})
	var calls sync.Map // *podState -> *atomic.Int32
	count := func(ps *podState) *atomic.Int32 {
		v, _ := calls.LoadOrStore(ps, new(atomic.Int32))
		return v.(*atomic.Int32)
	}
	pass := func(_ context.Context, ps *podState) {
		count(ps).Add(1)
		if ps == psA {
			<-release
		}
	}
	reaping := func(ps *podState) *atomic.Bool { return &ps.reaping }
	statting := func(ps *podState) *atomic.Bool { return &ps.statting }
	ctx := context.Background()
	for i := 0; i < 3; i++ {
		m.startPodPasses(ctx, reaping, pass)
		waitFor(t, time.Second, "Pod B's pass", func() bool { return count(psB).Load() == int32(i+1) })
	}
	if n := count(psA).Load(); n != 1 {
		t.Fatalf("Pod A: %d reap passes while its first runs, want 1", n)
	}
	other := m.startPodPasses(ctx, statting, func(_ context.Context, ps *podState) {})
	other.Wait() // another kind is not held back by A's reap pass
	close(release)
	waitFor(t, time.Second, "Pod A's flag cleared", func() bool { return !psA.reaping.Load() })
	m.startPodPasses(ctx, reaping, pass).Wait()
	if n := count(psA).Load(); n != 2 {
		t.Fatalf("Pod A: %d reap passes after its first ended, want 2", n)
	}
}
