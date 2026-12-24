package sandbox

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/EnigmaCurry/ratchet/internal/model"
)

// hangingEngine makes m use an engine that, once hang is set, answers no request that
// hangs selects.
func hangingEngine(t *testing.T, m *SandboxManager, f *fakeDocker, hangs func(r *http.Request) bool) (hang *atomic.Bool) {
	t.Helper()
	hang = &atomic.Bool{}
	over := make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if hang.Load() && hangs(r) {
			_, _ = io.Copy(io.Discard, r.Body) // to its end, or a lost client goes unnoticed
			select {
			case <-r.Context().Done():
			case <-over: // an update goes on without its caller
			}
			return
		}
		f.ServeHTTP(w, r)
	}))
	t.Cleanup(func() { close(over); srv.Close() })
	dc, err := NewDockerClient(srv.URL)
	if err != nil {
		t.Fatal(err)
	}
	m.docker = dc
	return hang
}

func removesContainer(r *http.Request) bool {
	return r.Method == http.MethodDelete && strings.Contains(r.URL.Path, "/containers/")
}

// shortWaits makes the waits for the engine short: 0.4 s for a client that left and 0.8 s
// in any case.
func shortWaits(t *testing.T) {
	grace, limit, query := createGrace, reapRemoveTimeout, queryTimeout
	t.Cleanup(func() { createGrace, reapRemoveTimeout, queryTimeout = grace, limit, query })
	createGrace, reapRemoveTimeout, queryTimeout = 400*time.Millisecond, 800*time.Millisecond, 400*time.Millisecond
}

// TestOperationsOnAPodEndInTime: whatever steps an operation has, a client that left does
// not wait for longer than createGrace, and none for longer than reapRemoveTimeout and
// createGrace, although the engine does not answer.
func TestOperationsOnAPodEndInTime(t *testing.T) {
	shortWaits(t)
	ops := map[string]func(context.Context, *SandboxManager, model.Pod) error{
		"reset": func(ctx context.Context, m *SandboxManager, p model.Pod) error { return m.ResetPodVM(ctx, p) },
		"delete": func(ctx context.Context, m *SandboxManager, p model.Pod) error {
			return m.RemovePodResources(ctx, p, true)
		},
		"new workspace": func(ctx context.Context, m *SandboxManager, p model.Pod) error { return m.RecreatePodWorkspace(ctx, p) },
		"cleared limit": func(ctx context.Context, m *SandboxManager, p model.Pod) error {
			return m.ApplyPodLimits(ctx, withLimits(p, 0, 0))
		},
		"raised limit": func(ctx context.Context, m *SandboxManager, p model.Pod) error {
			return m.ApplyPodLimits(ctx, withLimits(p, 2, 512))
		},
		"changed limit": func(ctx context.Context, m *SandboxManager, p model.Pod) error {
			_, err := m.ChangePodLimits(ctx, withLimits(p, 0, 0), func(context.Context) (model.Pod, error) { return withLimits(p, 0, 0), nil })
			return err
		},
		"use": func(ctx context.Context, m *SandboxManager, p model.Pod) error {
			p.EgressPolicy = &model.PodEgressPolicy{Mode: model.EgressModeOffline}
			return m.EnsurePodResources(ctx, p)
		},
	}
	hangs := map[string]func(*http.Request) bool{
		"removals":   removesContainer,
		"changes":    func(r *http.Request) bool { return r.Method != http.MethodGet },
		"everything": func(*http.Request) bool { return true },
	}
	t.Run("all", func(t *testing.T) {
		for op, call := range ops {
			for what, hanging := range hangs {
				for _, leaves := range []bool{true, false} {
					name := op + ", hung " + what + ", client stays"
					limit := reapRemoveTimeout + createGrace
					if leaves {
						name, limit = op+", hung "+what+", client leaves", createGrace
					}
					t.Run(name, func(t *testing.T) {
						t.Parallel()
						m, f := newTestManager(t, "", nil)
						pod := withLimits(testPod("a"), 1, 512)
						pod.OwnerUserID = "u"
						hang := hangingEngine(t, m, f, hanging)
						if err := m.EnsurePodResources(context.Background(), pod); err != nil {
							t.Fatal(err)
						}
						ctx, leave := context.WithCancel(context.Background())
						defer leave()
						hang.Store(true)
						if leaves {
							leave()
						}
						began := time.Now()
						_ = call(ctx, m, pod)
						if took := time.Since(began); took > limit+300*time.Millisecond {
							t.Errorf("took %v, want at most %v", took, limit)
						}
						if _, ok := (&limitsBench{m: m}).counted(pod); !ok || !f.runs(pod) {
							t.Errorf("counted %v, runs %v", ok, f.runs(pod))
						}
					})
				}
			}
		}
	})
}

// TestRemovalsOfOneOperationShareTheirTime: the container and the firewall of a Pod that
// stopped are removed one after the other.
func TestRemovalsOfOneOperationShareTheirTime(t *testing.T) {
	shortWaits(t)
	m, f := newTestManager(t, "", nil)
	pod := testPod("a")
	hang := hangingEngine(t, m, f, removesContainer)
	if err := m.EnsurePodResources(context.Background(), pod); err != nil {
		t.Fatal(err)
	}
	f.mu.Lock()
	f.containers[PodContainerName(pod)].running = false
	f.mu.Unlock()
	hang.Store(true)
	began := time.Now()
	_, _, _ = m.ApplyPodFirewall(context.Background(), pod)
	if took := time.Since(began); took < reapRemoveTimeout || took > reapRemoveTimeout+400*time.Millisecond {
		t.Errorf("took %v, want about %v", took, reapRemoveTimeout)
	}
}

// TestAbandonedRequestsDoNotAddUp: resets and deletes of one Pod wait for each other. The
// time that one waits is part of its own, so all have ended createGrace after their
// clients left.
func TestAbandonedRequestsDoNotAddUp(t *testing.T) {
	shortWaits(t)
	m, f := newTestManager(t, "", nil)
	pod := testPod("a")
	hang := hangingEngine(t, m, f, removesContainer)
	if err := m.EnsurePodResources(context.Background(), pod); err != nil {
		t.Fatal(err)
	}
	hang.Store(true)
	gone, leave := context.WithCancel(context.Background())
	leave()
	began := time.Now()
	done := make(chan struct{})
	const n = 12
	for i := range n {
		go func() {
			defer func() { done <- struct{}{} }()
			switch i % 3 {
			case 0:
				_ = m.ResetPodVM(gone, pod)
			case 1:
				_ = m.RemovePodResources(gone, pod, true)
				m.UndoPodRemoval(pod)
			case 2:
				_ = m.RecreatePodWorkspace(gone, pod)
			}
		}()
	}
	for range n {
		<-done
	}
	if took := time.Since(began); took > 2*createGrace {
		t.Errorf("%d abandoned requests took %v, want about %v", n, took, createGrace)
	}
	hang.Store(false)
	if err := m.ResetPodVM(context.Background(), pod); err != nil || f.runs(pod) {
		t.Errorf("a reset once the engine answers again: %v, runs %v", err, f.runs(pod))
	}
}

// TestDeleteDoesNotWaitForABuild: nor is the image that the build makes left behind.
func TestDeleteDoesNotWaitForABuild(t *testing.T) {
	shortWaits(t)
	m, f := newTestManager(t, "", nil)
	pod := testPod("a")
	image := PodCustomImageName(pod)
	f.mu.Lock()
	f.images[image] = true
	f.mu.Unlock()
	there := func() bool {
		f.mu.Lock()
		defer f.mu.Unlock()
		return f.images[image]
	}
	ps := m.getPodState(podKey(pod))
	ps.buildMu.Lock()
	began := time.Now()
	if err := m.RemovePodResources(context.Background(), pod, true); err != nil {
		t.Error(err)
	}
	if took := time.Since(began); took > reapRemoveTimeout+createGrace {
		t.Errorf("took %v", took)
	}
	if !there() {
		t.Error("removed under the build")
	}
	ps.buildMu.Unlock()
	waitFor(t, 10*time.Second, "the image to go", func() bool { return !there() })
}

// TestResetIsFinishedWithoutItsClient: also the steps after the removal of the container.
func TestResetIsFinishedWithoutItsClient(t *testing.T) {
	m, f := newTestManager(t, "", nil)
	pod := testPod("a")
	if err := m.EnsurePodResources(context.Background(), pod); err != nil {
		t.Fatal(err)
	}
	ctx, leave := context.WithCancel(context.Background())
	defer leave()
	deletesAt(t, m, f, func(context.Context, string) bool { leave(); return true })
	pod.EgressPolicy = &model.PodEgressPolicy{Mode: model.EgressModeOffline}
	if err := m.ResetPodVM(ctx, pod); err != nil {
		t.Fatal(err)
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if _, ok := f.networks[PodNetworkName(pod)]; ok {
		t.Error("the network with the other mode is still there")
	}
}
