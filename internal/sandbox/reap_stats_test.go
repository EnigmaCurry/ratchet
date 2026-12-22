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
	for _, p := range []model.Pod{stuck, idle} {
		if err := m.EnsurePodResources(ctx, p); err != nil {
			cancel()
			t.Fatal(err)
		}
	}
	var entered atomic.Int32
	release := make(chan struct{})
	var releaseOnce sync.Once
	doRelease := func() { releaseOnce.Do(func() { close(release) }) }
	f.mu.Lock()
	f.topHook = func(n string) {
		if n == PodContainerName(stuck) {
			entered.Add(1)
			<-release
		}
	}
	f.mu.Unlock()

	// Drain reaperLoop (and all reapPod/statsPod passes it started) before
	// setVar's earlier-registered t.Cleanup restores reapProbeTimeout.
	loopDone := make(chan struct{})
	go func() {
		defer close(loopDone)
		m.reaperLoop(ctx)
	}()
	t.Cleanup(func() {
		cancel()
		doRelease()
		<-loopDone
	})

	// Two passes reap an idle Pod (the first marks it idle): about 2s, far
	// below stuck's 1-minute reapProbeTimeout.
	took := waitFor(t, 15*time.Second, "idle Pod reaped while another Pod's top hangs", func() bool { return containerOf(m, idle) == "" })
	t.Logf("idle Pod reaped after %s (two 1s passes) while the other Pod's top hangs", took.Round(time.Millisecond))
	if n := log.count(idle, "reaped"); n != 1 {
		t.Fatalf("idle Pod reaped %d times", n)
	}
	// Run an extra pass directly while stuck is still blocked to verify no
	// second reap pass starts on stuck.
	m.reapPass(ctx)
	if n := entered.Load(); n != 1 {
		t.Fatalf("%d reap passes in flight on the stuck Pod, want 1", n)
	}

	// A reset aborts the stuck probe (the reaper holds the abortable lock)
	// and tears the Pod down; the aborted probe reaps nothing itself.
	start := time.Now()
	if err := m.ResetPodVM(ctx, stuck); err != nil {
		t.Fatal(err)
	}
	if d := time.Since(start); d > 10*time.Second {
		t.Fatalf("ResetPodVM waited %s for the stuck reap pass", d)
	}
	// Unblock the aborted probe and wait for its pass to unwind so we prove
	// it emits no second "reaped" status on top of ResetPodVM's.
	doRelease()
	waitFor(t, 5*time.Second, "aborted reap pass unwinds", func() bool {
		return !m.getPodState(podKey(stuck)).reaping.Load()
	})
	m.reapPass(ctx)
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
	release := make(chan struct{})
	f.mu.Lock()
	f.statsHook = func(n string) {
		if n == PodContainerName(stuck) {
			entered.Add(1)
			<-release
		}
	}
	f.mu.Unlock()
	statting := func(ps *podState) *atomic.Bool { return &ps.statting }
	var wg sync.WaitGroup
	t.Cleanup(func() {
		close(release)
		wg.Wait()
	})
	m.startPodPassesInto(ctx, &wg, statting, m.statsPod)
	took := waitFor(t, 10*time.Second, "other Pod's status while a Pod's stats hang", func() bool { return log.count(other, "") >= 1 })
	t.Logf("other Pod's status after %s", took.Round(time.Millisecond))
	waitFor(t, 10*time.Second, "stuck Pod's stats call", func() bool { return entered.Load() == 1 })
	m.startPodPassesInto(ctx, &wg, statting, m.statsPod)
	waitFor(t, 10*time.Second, "other Pod's second status", func() bool { return log.count(other, "") >= 2 })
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

// TestStatsStatusNotAfterReap (backlog #120): statsPod fires its status
// under ps.mu, so a stats sample whose publish is delayed (here the status
// callback waits for a "reaped" that can only come once ps.mu is free) is
// still published before a reap that follows it, never after the reap's
// "reaped". Firing it after releasing ps.mu lets the reap in first.
func TestStatsStatusNotAfterReap(t *testing.T) {
	m, _ := newTestManager(t, "", func(cfg *config.Config) { cfg.DefaultIdleReapS = 0 })
	pod := testPod("statsreap")
	ctx := context.Background()
	if err := m.EnsurePodResources(ctx, pod); err != nil {
		t.Fatal(err)
	}
	ps := m.getPodState(podKey(pod))

	var (
		mu       sync.Mutex
		states   []string
		armed    atomic.Bool
		reapedMu sync.Once
	)
	statsIn := make(chan struct{})
	reaped := make(chan struct{})
	m.SetVMStatusCallback(func(st model.PodVMStatus) {
		if st.PodID != pod.ID {
			return
		}
		if st.State == "reaped" {
			reapedMu.Do(func() { close(reaped) })
		} else if armed.CompareAndSwap(true, false) {
			close(statsIn)
			select { // the delayed publish
			case <-reaped:
			case <-time.After(500 * time.Millisecond):
			}
		}
		mu.Lock()
		states = append(states, st.State)
		mu.Unlock()
	})
	armed.Store(true)

	statsDone := make(chan struct{})
	go func() { m.statsPod(ctx, ps); close(statsDone) }()
	select {
	case <-statsIn:
	case <-time.After(3 * time.Second):
		t.Fatal("stats pass fired no status")
	}
	// The sample marked the Pod idle (idle reap 0s): this pass reaps it.
	reapDone := make(chan struct{})
	go func() { m.reapPod(ctx, ps); close(reapDone) }()
	for _, ch := range []chan struct{}{statsDone, reapDone} {
		select {
		case <-ch:
		case <-time.After(3 * time.Second):
			t.Fatal("stats or reap pass did not end")
		}
	}
	waitFor(t, 2*time.Second, "both statuses published", func() bool {
		mu.Lock()
		defer mu.Unlock()
		return len(states) >= 2
	})
	mu.Lock()
	defer mu.Unlock()
	t.Logf("statuses in publish order: %v", states)
	seenReaped := false
	for _, s := range states {
		if s == "reaped" {
			seenReaped = true
		} else if seenReaped {
			t.Fatalf("%q status published after \"reaped\": %v", s, states)
		}
	}
	if !seenReaped {
		t.Fatalf("Pod not reaped: %v", states)
	}
}

// TestReapRemovalsSurviveAbort (backlog #120): once a reap pass has decided
// to reap, its removals run on the caller's ctx (bounded by
// reapRemoveTimeout), not on the abortable holder ctx: a ResetPodVM that
// starts waiting for ps.mu while the removals run does not cut them short.
// When the reap fires "reaped" (still under ps.mu, before the reset can
// run), the Pod container is already gone from the engine.
func TestReapRemovalsSurviveAbort(t *testing.T) {
	m, f := newTestManager(t, "", func(cfg *config.Config) { cfg.DefaultIdleReapS = 0 })
	pod := testPod("reapabort")
	ctx := context.Background()
	if err := m.EnsurePodResources(ctx, pod); err != nil {
		t.Fatal(err)
	}
	ps := m.getPodState(podKey(pod))
	m.reapPod(ctx, ps) // marks it idle
	if containerOf(m, pod) == "" {
		t.Fatal("Pod reaped on its first pass")
	}

	podGone := func() bool {
		f.mu.Lock()
		defer f.mu.Unlock()
		return f.lookup(PodContainerName(pod)) == nil
	}
	var (
		once         sync.Once
		goneAtReaped atomic.Int32 // 0 unset, 1 gone, 2 still there
	)
	m.SetVMStatusCallback(func(st model.PodVMStatus) {
		if st.PodID == pod.ID && st.State == "reaped" {
			once.Do(func() {
				if podGone() {
					goneAtReaped.Store(1)
				} else {
					goneAtReaped.Store(2)
				}
			})
		}
	})
	// The first removal is past the reap decision: start a reset there and
	// hold the request until the reset has aborted ps.mu's holder.
	var armed atomic.Bool
	armed.Store(true)
	resetDone := make(chan error, 1)
	f.mu.Lock()
	f.removeHook = func(string) {
		if !armed.CompareAndSwap(true, false) {
			return
		}
		go func() { resetDone <- m.ResetPodVM(ctx, pod) }()
		// (Not waitFor: this runs in the fake engine's handler, where
		// t.Fatal must not be called; a reset that never aborts fails the
		// "reaped" check below instead.)
		for deadline := time.Now().Add(2 * time.Second); time.Now().Before(deadline); time.Sleep(5 * time.Millisecond) {
			ps.abortMu.Lock()
			aborting := ps.aborting > 0
			ps.abortMu.Unlock()
			if aborting {
				break
			}
		}
		time.Sleep(100 * time.Millisecond) // the abort reaches the holder ctx
	}
	f.mu.Unlock()

	m.reapPod(ctx, ps)
	select {
	case err := <-resetDone:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("reset did not end")
	}
	if armed.Load() {
		t.Fatal("the reap removed nothing")
	}
	switch goneAtReaped.Load() {
	case 0:
		t.Fatal("the reap fired no \"reaped\" status")
	case 2:
		t.Fatal("reset aborted the reap's removals: Pod container still there when the reap fired \"reaped\"")
	}
}

// TestStatsPodBoundsLock (backlog #120): a stats call that never ends holds
// the stats pass, and so ps.mu, only up to statsPodTimeout: an ordinary
// operation on the same Pod (ReadFile, which takes ps.mu without aborting
// its holder) gets the lock within that bound.
func TestStatsPodBoundsLock(t *testing.T) {
	setVar(t, &statsPodTimeout, 300*time.Millisecond)
	m, f := newTestManager(t, "", nil)
	pod := testPod("statsbound")
	ctx := context.Background()
	if err := m.EnsurePodResources(ctx, pod); err != nil {
		t.Fatal(err)
	}
	var entered atomic.Int32
	f.mu.Lock()
	f.statsHook = blockHook(t, PodContainerName(pod), &entered)
	f.mu.Unlock()
	go m.statsPod(ctx, m.getPodState(podKey(pod)))
	waitFor(t, 2*time.Second, "stats call blocked", func() bool { return entered.Load() == 1 })

	start := time.Now()
	done := make(chan struct{})
	go func() {
		_, _ = m.ReadFile(ctx, pod, "/workspace/projects/a.txt", 0, 0)
		close(done)
	}()
	select {
	case <-done:
		t.Logf("ReadFile got ps.mu after %s behind a stuck stats call", time.Since(start).Round(time.Millisecond))
	case <-time.After(3 * time.Second):
		t.Fatalf("ReadFile still waiting for ps.mu after 3s behind a stuck stats call (bound %s)", statsPodTimeout)
	}
}
