package sandbox

import (
	"context"
	"errors"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/EnigmaCurry/ratchet/internal/model"
)

// TestFailedBootstrapIsRetriedWhenBootstrapShChanges (backlog #126): when
// bootstrap.sh fails on a fresh boot, the caller and the Pod's VM status get
// the error and the container keeps running without its autostart services.
// Later ensures reuse it as it is while bootstrap.sh is unchanged (no
// re-run), and re-run bootstrap once it changes; a success then finishes
// the boot (the services are queued).
func TestFailedBootstrapIsRetriedWhenBootstrapShChanges(t *testing.T) {
	m, f := newTestManager(t, "", nil)
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	var mu sync.Mutex
	var statuses []model.PodVMStatus
	m.SetVMStatusCallback(func(st model.PodVMStatus) {
		mu.Lock()
		statuses = append(statuses, st)
		mu.Unlock()
	})
	pod := model.Pod{ID: "pod-bootfail", Slug: "bootfail"}
	f.mu.Lock()
	f.fs["/workspace/etc/bootstrap.sh"] = "#!/bin/sh\nexit 7\n"
	f.executable["/workspace/etc/bootstrap.sh"] = true
	f.bootstrapExit = 7
	f.mu.Unlock()

	err := m.EnsurePodResources(ctx, pod)
	if err == nil || !strings.Contains(err.Error(), "bootstrap failed (exit 7)") {
		t.Fatalf("first boot: err = %v, want bootstrap failed (exit 7)", err)
	}
	ps := m.getPodState(podKey(pod))
	cid := ps.containerID
	if cid == "" || ps.bootPending == nil {
		t.Fatalf("container %q, pending %v", cid, ps.bootPending)
	}
	if m.services().pendingFor(pod, cid) {
		t.Fatal("autostart services queued after a failed bootstrap")
	}
	mu.Lock()
	last := statuses[len(statuses)-1]
	mu.Unlock()
	if last.State != "active" || !strings.Contains(last.Error, "bootstrap failed (exit 7)") {
		t.Fatalf("VM status after the failed boot = %+v", last)
	}

	// Unchanged bootstrap.sh: the container is used as it is.
	runs := func() int { f.mu.Lock(); defer f.mu.Unlock(); return f.bootstrapRuns }
	before := runs()
	if err := m.EnsurePodResources(ctx, pod); err != nil {
		t.Fatalf("ensure with bootstrap.sh unchanged: %v", err)
	}
	if runs() != before || ps.containerID != cid || ps.bootPending == nil {
		t.Fatalf("unchanged bootstrap.sh: runs %d -> %d, container %q -> %q", before, runs(), cid, ps.containerID)
	}

	// A still-failing edit: re-run once, the error again.
	f.mu.Lock()
	f.fs["/workspace/etc/bootstrap.sh"] = "#!/bin/sh\nexit 7 # still\n"
	f.mu.Unlock()
	if err := m.EnsurePodResources(ctx, pod); err == nil || runs() != before+1 {
		t.Fatalf("failing edit: err %v, runs %d", err, runs()-before)
	}

	// Another edit inside the backoff after that failed re-run: nothing
	// runs, the container is used as it is and the status keeps the error
	// (backlog #126, M2).
	f.mu.Lock()
	f.fs["/workspace/etc/bootstrap.sh"] = "#!/bin/sh\necho fixed\n"
	f.bootstrapExit = 0
	f.mu.Unlock()
	if err := m.EnsurePodResources(ctx, pod); err != nil || runs() != before+1 {
		t.Fatalf("edit inside the backoff: err %v, runs %d", err, runs()-before)
	}
	if st, err := m.PodStatus(ctx, pod); err != nil || !strings.Contains(st.Error, "bootstrap failed (exit 7)") {
		t.Fatalf("status inside the backoff: error %q %v", st.Error, err)
	}

	// The fix, once the backoff is over: bootstrap re-runs and the boot
	// finishes.
	ps.mu.Lock()
	ps.bootPending.retryAt = time.Now()
	ps.mu.Unlock()
	if err := m.EnsurePodResources(ctx, pod); err != nil {
		t.Fatalf("ensure after the fix: %v", err)
	}
	if runs() != before+2 || ps.containerID != cid || ps.bootPending != nil {
		t.Fatalf("after the fix: runs %d, container %q, pending %v", runs()-before, ps.containerID, ps.bootPending)
	}
	if !m.services().pendingFor(pod, cid) {
		t.Fatal("autostart services not queued after the fixed bootstrap")
	}
	mu.Lock()
	last = statuses[len(statuses)-1]
	mu.Unlock()
	if last.State != "active" || last.Error != "" {
		t.Fatalf("VM status after the fix = %+v", last)
	}
}

// TestBootstrapNeverOverlapsAStillRunningOne (backlog #126, M1): while the
// stage C exec of an earlier bootstrap whose wait ended early still runs,
// bootstrap starts nothing and fails with errBootstrapStillRunning; the boot
// stays pending as interrupted, so it is retried with bootstrap.sh unchanged
// once the backoff after that failed re-run is over and the exec has ended.
func TestBootstrapNeverOverlapsAStillRunningOne(t *testing.T) {
	m, f := newTestManager(t, "", nil)
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	pod := model.Pod{ID: "pod-bootbusy", Slug: "bootbusy"}
	f.mu.Lock()
	f.fs["/workspace/etc/bootstrap.sh"] = "#!/bin/sh\nexit 7\n"
	f.executable["/workspace/etc/bootstrap.sh"] = true
	f.bootstrapExit = 7
	f.mu.Unlock()
	runs := func() int { f.mu.Lock(); defer f.mu.Unlock(); return f.bootstrapRuns }

	if err := m.EnsurePodResources(ctx, pod); err == nil {
		t.Fatal("first boot succeeded")
	}
	ps := m.getPodState(podKey(pod))
	cid := ps.containerID
	// Pretend that run's wait ended early and its exec still runs.
	f.mu.Lock()
	var stageC *fakeExec
	for _, ex := range f.execs {
		if len(ex.cfg.Cmd) == 4 && ex.cfg.Cmd[2] == bootstrapScriptLauncher {
			stageC = ex
		}
	}
	stageC.running = true
	f.mu.Unlock()
	m.bootExecMu.Lock()
	m.bootExecs = map[string]string{cid: stageC.id}
	m.bootExecMu.Unlock()

	// A changed bootstrap.sh is due for a re-run, but nothing starts.
	f.mu.Lock()
	f.fs["/workspace/etc/bootstrap.sh"] = "#!/bin/sh\necho fixed\n"
	f.bootstrapExit = 0
	f.mu.Unlock()
	if err := m.EnsurePodResources(ctx, pod); !errors.Is(err, errBootstrapStillRunning) || runs() != 1 {
		t.Fatalf("ensure while the previous runs: err %v, runs %d", err, runs())
	}
	pb := ps.bootPending
	if pb == nil || !pb.interrupted || pb.failures != 1 || time.Until(pb.retryAt) <= 0 {
		t.Fatalf("after the refused re-run: %+v", pb)
	}
	// The previous one ends; inside the backoff nothing runs yet.
	f.mu.Lock()
	stageC.running = false
	f.mu.Unlock()
	if err := m.EnsurePodResources(ctx, pod); err != nil || runs() != 1 {
		t.Fatalf("inside the backoff: err %v, runs %d", err, runs())
	}
	if st, err := m.PodStatus(ctx, pod); err != nil || !strings.Contains(st.Error, "still running") {
		t.Fatalf("status inside the backoff: error %q %v", st.Error, err)
	}
	// After it, bootstrap.sh unchanged since the refused run: retried anyway.
	ps.mu.Lock()
	ps.bootPending.retryAt = time.Now()
	ps.mu.Unlock()
	if err := m.EnsurePodResources(ctx, pod); err != nil {
		t.Fatalf("after the backoff: %v", err)
	}
	if runs() != 2 || ps.bootPending != nil || ps.containerID != cid || !m.services().pendingFor(pod, cid) {
		t.Fatalf("after the backoff: runs %d, pending %+v", runs(), ps.bootPending)
	}
	m.bootExecMu.Lock()
	left := len(m.bootExecs)
	m.bootExecMu.Unlock()
	if left != 0 {
		t.Fatalf("bootExecs keeps %d finished execs", left)
	}
}

func TestBootstrapRetryDelay(t *testing.T) {
	want := []time.Duration{30 * time.Second, time.Minute, 2 * time.Minute, 4 * time.Minute, 8 * time.Minute, 10 * time.Minute, 10 * time.Minute}
	for i, w := range want {
		if got := bootstrapRetryDelay(i + 1); got != w {
			t.Errorf("bootstrapRetryDelay(%d) = %s, want %s", i+1, got, w)
		}
	}
	if got := bootstrapRetryDelay(1000); got != bootstrapRetryMax {
		t.Errorf("bootstrapRetryDelay(1000) = %s", got)
	}
}

// TestBootstrapUnknownOutcomeIsRetried (backlog #126, L1 and N2, the
// review's fake repro a): bootstrap.sh exits 0 but the final inspect of its
// exec hits one transient engine error (ctx alive). The outcome is unknown,
// so the boot is pending as interrupted; the next ensure finds the recorded
// exec finished with exit code 0 and finishes the boot without running
// bootstrap.sh again. A reset then drops the record (N1).
func TestBootstrapUnknownOutcomeIsRetried(t *testing.T) {
	m, f := newTestManager(t, "", nil)
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	pod := model.Pod{ID: "pod-boottr", Slug: "boottr"}
	f.mu.Lock()
	f.fs["/workspace/etc/bootstrap.sh"] = "#!/bin/sh\necho ok\n"
	f.executable["/workspace/etc/bootstrap.sh"] = true
	fired := false
	f.execInspectHook = func(ex *fakeExec) (int, string) {
		if !fired && len(ex.cfg.Cmd) == 4 && ex.cfg.Cmd[2] == bootstrapScriptLauncher && !ex.running {
			fired = true
			return 500, `{"message":"transient engine error"}`
		}
		return 0, ""
	}
	f.mu.Unlock()
	runs := func() int { f.mu.Lock(); defer f.mu.Unlock(); return f.bootstrapRuns }
	bootExecs := func() int { m.bootExecMu.Lock(); defer m.bootExecMu.Unlock(); return len(m.bootExecs) }

	if err := m.EnsurePodResources(ctx, pod); err == nil || !strings.Contains(err.Error(), "transient engine error") {
		t.Fatalf("boot: err = %v, want the transient engine error", err)
	}
	ps := m.getPodState(podKey(pod))
	cid := ps.containerID
	if pb := ps.bootPending; pb == nil || !pb.interrupted || runs() != 1 || bootExecs() != 1 {
		t.Fatalf("after the boot: pending %+v, runs %d, bootExecs %d", pb, runs(), bootExecs())
	}
	if err := m.EnsurePodResources(ctx, pod); err != nil {
		t.Fatalf("next ensure: %v", err)
	}
	if ps.bootPending != nil || runs() != 1 || bootExecs() != 0 || !m.services().pendingFor(pod, cid) {
		t.Fatalf("next ensure: pending %+v, runs %d, bootExecs %d, services queued %v", ps.bootPending, runs(), bootExecs(), m.services().pendingFor(pod, cid))
	}
	if st, err := m.PodStatus(ctx, pod); err != nil || st.Error != "" {
		t.Fatalf("status after the finished boot: error %q %v", st.Error, err)
	}

	// N1: a record left for a container that is then removed goes with it.
	m.bootExecMu.Lock()
	m.bootExecs[cid] = "exec-of-a-removed-container"
	m.bootExecMu.Unlock()
	if err := m.ResetPodVM(ctx, pod); err != nil {
		t.Fatalf("ResetPodVM: %v", err)
	}
	if n := bootExecs(); n != 0 {
		t.Fatalf("bootExecs keeps %d entries after the reset", n)
	}
}

// TestBootstrapCannotTellIsRetried (backlog #126, L1, the review's fake
// repro b): the bot has fixed bootstrap.sh, but checkPrevBootstrap cannot
// tell whether the recorded run still runs (one transient engine error).
// The boot stays pending as interrupted and, after the backoff, the fixed
// bootstrap.sh runs and finishes the boot, with bootstrap.sh unchanged
// since the failed attempt.
func TestBootstrapCannotTellIsRetried(t *testing.T) {
	m, f := newTestManager(t, "", nil)
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	pod := model.Pod{ID: "pod-boottr2", Slug: "boottr2"}
	f.mu.Lock()
	f.fs["/workspace/etc/bootstrap.sh"] = "#!/bin/sh\nexit 7\n"
	f.executable["/workspace/etc/bootstrap.sh"] = true
	f.bootstrapExit = 7
	f.mu.Unlock()
	runs := func() int { f.mu.Lock(); defer f.mu.Unlock(); return f.bootstrapRuns }
	if err := m.EnsurePodResources(ctx, pod); err == nil {
		t.Fatal("boot succeeded")
	}
	ps := m.getPodState(podKey(pod))
	cid := ps.containerID
	if pb := ps.bootPending; pb == nil || pb.interrupted {
		t.Fatalf("an exit 7 must be a definite failure: %+v", pb)
	}
	f.mu.Lock()
	var stageC *fakeExec
	for _, ex := range f.execs {
		if len(ex.cfg.Cmd) == 4 && ex.cfg.Cmd[2] == bootstrapScriptLauncher {
			stageC = ex
		}
	}
	// Two errors: prevBootstrapSucceeded's inspect, then checkPrevBootstrap's.
	fails := 2
	f.execInspectHook = func(ex *fakeExec) (int, string) {
		if ex == stageC && fails > 0 {
			fails--
			return 500, `{"message":"transient engine error"}`
		}
		return 0, ""
	}
	f.fs["/workspace/etc/bootstrap.sh"] = "#!/bin/sh\necho fixed\n"
	f.bootstrapExit = 0
	f.mu.Unlock()
	m.bootExecMu.Lock()
	m.bootExecs = map[string]string{cid: stageC.id}
	m.bootExecMu.Unlock()

	err := m.EnsurePodResources(ctx, pod)
	if err == nil || !strings.Contains(err.Error(), "cannot tell") || runs() != 1 {
		t.Fatalf("ensure with the fixed script: err %v, runs %d", err, runs())
	}
	if pb := ps.bootPending; pb == nil || !pb.interrupted || pb.failures != 1 {
		t.Fatalf("after cannot tell: %+v", pb)
	}
	ps.mu.Lock()
	ps.bootPending.retryAt = time.Now()
	ps.mu.Unlock()
	if err := m.EnsurePodResources(ctx, pod); err != nil {
		t.Fatalf("ensure after the backoff: %v", err)
	}
	if ps.bootPending != nil || runs() != 2 || !m.services().pendingFor(pod, cid) {
		t.Fatalf("after the backoff: pending %+v, runs %d", ps.bootPending, runs())
	}
}
