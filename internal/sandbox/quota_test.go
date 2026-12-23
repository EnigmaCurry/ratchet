package sandbox

import (
	"context"
	"errors"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/EnigmaCurry/ratchet/internal/config"
	"github.com/EnigmaCurry/ratchet/internal/model"
)

func TestTenantIsolatedResourceNamesAndUserQuotas(t *testing.T) {
	pAlice := model.Pod{ID: "pod-alice-1", OwnerUserID: "u-alice", Slug: "webapp"}
	pBob := model.Pod{ID: "pod-bob-1", OwnerUserID: "u-bob", Slug: "webapp"}
	if PodContainerName(pAlice) == PodContainerName(pBob) {
		t.Fatalf("expected distinct container names for different tenants with same slug: %q", PodContainerName(pAlice))
	}
	if PodVolumeName(pAlice) == PodVolumeName(pBob) {
		t.Fatalf("expected distinct volume names for different tenants with same slug")
	}
	if PodNetworkName(pAlice) == PodNetworkName(pBob) {
		t.Fatalf("expected distinct network names for different tenants with same slug")
	}

	// Enforce per-user max_running_pods = 1 without blocking other tenants.
	mgr, _ := newTestManager(t, "", nil)
	mgr.SetUserQuotaLookup(func(_ context.Context, userID string) (UserQuota, error) {
		if userID == "u-alice" {
			return UserQuota{MaxRunningPods: 1, MaxTotalCPUs: 2.0, MaxTotalMemoryMB: 2048}, nil
		}
		return UserQuota{}, nil
	})
	ctx := context.Background()

	if err := mgr.EnsurePodResources(ctx, pAlice); err != nil {
		t.Fatalf("EnsurePodResources alice #1: %v", err)
	}
	// Second Pod for Alice exceeds MaxRunningPods=1.
	pAlice2 := model.Pod{ID: "pod-alice-2", OwnerUserID: "u-alice", Slug: "api"}
	if err := mgr.EnsurePodResources(ctx, pAlice2); !errors.Is(err, model.ErrUserQuotaExceeded) {
		t.Fatalf("expected ErrUserQuotaExceeded for alice #2, got %v", err)
	}
	// Bob is unaffected by Alice's quota!
	if err := mgr.EnsurePodResources(ctx, pBob); err != nil {
		t.Fatalf("EnsurePodResources bob should succeed: %v", err)
	}
	// Resetting Alice #1 frees her running slot so Alice #2 can boot.
	if err := mgr.ResetPodVM(ctx, pAlice); err != nil {
		t.Fatalf("ResetPodVM alice #1: %v", err)
	}
	if err := mgr.EnsurePodResources(ctx, pAlice2); err != nil {
		t.Fatalf("EnsurePodResources alice #2 after reset: %v", err)
	}
}

// TestRunningPodLimitUnderConcurrency starts three Pods of one user at once with
// a limit of one. Each waits, at the create of its first container, until all have come
// that far or been refused: only one may run, and the limit is free again
// however its start or its run ends.
func TestRunningPodLimitUnderConcurrency(t *testing.T) {
	ctx := context.Background()
	importPod := func(m *SandboxManager, pod model.Pod) error {
		return m.ImportWorkspace7z(ctx, pod, strings.NewReader("a"), nil)
	}
	start := func(m *SandboxManager, pod model.Pod) error { return m.EnsurePodResources(ctx, pod) }
	for name, call := range map[string]func(*SandboxManager, model.Pod) error{"starts": start, "imports": importPod} {
		for _, by := range []string{"pods", "cpus", "memory"} {
			t.Run(name+" by "+by, func(t *testing.T) {
				m, f := newTestManager(t, "", func(c *config.Config) {
					switch by {
					case "pods":
						c.DefaultUserMaxRunningPods = 1
					case "cpus":
						c.DefaultUserMaxCPUs = 1.5
					case "memory":
						c.DefaultUserMaxMemoryMB = 600
					}
				})
				var pods []model.Pod
				for _, s := range []string{"a", "b", "c"} {
					pod := testPod(s)
					pod.OwnerUserID, pod.CPULimit, pod.MemoryLimitMB = "u", 1, 512
					pods = append(pods, pod)
				}
				var here atomic.Int32
				all := make(chan struct{})
				arrive := func() {
					if here.Add(1) == int32(len(pods)) {
						close(all)
					}
				}
				f.requestHook = func(_, path string) int {
					if path == "/containers/create" {
						arrive()
						<-all
					}
					return 0
				}
				errs := make([]error, len(pods))
				var wg sync.WaitGroup
				for i, pod := range pods {
					wg.Go(func() {
						if errs[i] = call(m, pod); errs[i] != nil {
							arrive()
						}
					})
				}
				wg.Wait()
				running := 0
				for i, err := range errs {
					if err == nil {
						running++
						if err := m.RemovePodResources(ctx, pods[i], true); err != nil {
							t.Fatal(err)
						}
						pods[i].ID += "-new"
					} else if !errors.Is(err, model.ErrUserQuotaExceeded) {
						t.Errorf("Pod %s: %v", pods[i].Slug, err)
					}
				}
				if running != 1 {
					t.Fatalf("%d Pods ran at once, want 1", running)
				}
				// The delete, a stop and a start that fails give the place back.
				for _, pod := range pods {
					f.requestHook = func(_, path string) int {
						if path == "/containers/create" {
							return http.StatusInternalServerError
						}
						return 0
					}
					if err := m.EnsurePodResources(ctx, pod); err == nil || errors.Is(err, model.ErrUserQuotaExceeded) {
						t.Fatalf("Pod %s: %v, want the engine's error", pod.Slug, err)
					}
					f.requestHook = nil
				}
				for _, pod := range pods {
					if err := m.EnsurePodResources(ctx, pod); err != nil {
						t.Fatalf("Pod %s: %v", pod.Slug, err)
					}
					if err := m.ResetPodVM(ctx, pod); err != nil {
						t.Fatal(err)
					}
				}
			})
		}
	}
}

// TestRunningPodCountsWhileTheEngineIsSilent: a Pod is not taken for a stopped one
// because the engine could not be asked, and one that did stop is.
func TestRunningPodCountsWhileTheEngineIsSilent(t *testing.T) {
	ctx := context.Background()
	m, f := newTestManager(t, "", func(c *config.Config) { c.DefaultUserMaxRunningPods = 1 })
	a, b := testPod("a"), testPod("b")
	a.OwnerUserID, b.OwnerUserID = "u", "u"
	if err := m.EnsurePodResources(ctx, a); err != nil {
		t.Fatal(err)
	}
	f.requestHook = func(_, path string) int {
		if path == "/containers/"+PodContainerName(a)+"/json" {
			return http.StatusInternalServerError
		}
		return 0
	}
	if err := m.EnsurePodResources(ctx, b); !errors.Is(err, model.ErrUserQuotaExceeded) {
		t.Fatalf("second Pod: %v, want ErrUserQuotaExceeded", err)
	}
	f.requestHook = nil
	f.mu.Lock()
	f.containers[PodContainerName(a)].running = false
	f.mu.Unlock()
	if err := m.EnsurePodResources(ctx, b); err != nil {
		t.Fatalf("second Pod once the first crashed: %v", err)
	}
}

// TestRunningPodKeepsItsPlace: a use of a running Pod goes wrong at each of its
// engine calls in turn: it is cancelled, or the engine fails, once or from then on.
// As long as its container runs, it counts, and is known to the
// idle reaper.
func TestRunningPodKeepsItsPlace(t *testing.T) {
	bg := context.Background()
	for _, mode := range []string{model.EgressModeOffline, model.EgressModeStandard} {
		for _, how := range []string{"cancel", "engine error", "engine fails from here on"} {
			t.Run(mode+", "+how, func(t *testing.T) {
				for at := int32(1); ; at++ {
					m, f := newTestManager(t, "", func(c *config.Config) { c.DefaultUserMaxRunningPods = 1 })
					a, b := testPod("a"), testPod("b")
					a.OwnerUserID, b.OwnerUserID = "u", "u"
					a.EgressPolicy = &model.PodEgressPolicy{Mode: mode}
					if err := m.EnsurePodResources(bg, a); err != nil {
						t.Fatal(err)
					}
					was := f.getContainer(PodContainerName(a))
					ctx, cancel := context.WithCancel(bg)
					var n atomic.Int32
					hook := func(_, path string) int {
						if i := n.Add(1); i == at || (i > at && how == "engine fails from here on") {
							if how != "cancel" {
								return http.StatusInternalServerError
							}
							cancel()
						}
						return 0
					}
					setHook := func(h func(method, path string) int) {
						f.mu.Lock()
						defer f.mu.Unlock()
						f.requestHook = h
					}
					setHook(hook)
					uerr := m.EnsurePodResources(ctx, a)
					cancel()
					setHook(nil)
					if n.Load() < at {
						if at < 4 {
							t.Fatalf("only %d engine calls", at-1)
						}
						return
					}
					runs := func(p model.Pod) bool {
						c := f.getContainer(PodContainerName(p))
						f.mu.Lock()
						defer f.mu.Unlock()
						return c != nil && c.running
					}
					if f.getContainer(PodContainerName(a)) != was {
						t.Errorf("call %d (%v): that cost the Pod its container", at, uerr)
					}
					tracked := m.getPodState(podKey(a)).containerID != ""
					if runs(a) && !tracked {
						t.Errorf("call %d (%v): the running container is not tracked", at, uerr)
					}
					berr := m.EnsurePodResources(bg, b)
					if runs(a) && runs(b) {
						t.Errorf("call %d (%v): 2 Pods run with a limit of 1", at, uerr)
					} else if runs(a) && !errors.Is(berr, model.ErrUserQuotaExceeded) {
						t.Errorf("call %d: second Pod: %v", at, berr)
					}
				}
			})
		}
	}
}

// TestRunningPodsCountAfterARestart: a new manager, as after a restart of Ratchet,
// counts the Pods that the old one left running before it admits the first start:
// not a stopped one, nor another instance's. Until it can ask the engine, a start
// with a quota to check fails.
func TestRunningPodsCountAfterARestart(t *testing.T) {
	ctx := context.Background()
	old, f := newTestManager(t, "", func(c *config.Config) { c.DefaultUserMaxRunningPods, c.InstanceID = 3, "ours" })
	pods := map[string]model.Pod{}
	var all []model.Pod
	for _, s := range []string{"running", "unlabelled", "stopped", "foreign", "new", "newer"} {
		p := testPod(s)
		p.OwnerUserID = "u"
		pods[s], all = p, append(all, p)
	}
	for _, s := range []string{"running", "unlabelled", "stopped"} {
		if err := old.EnsurePodResources(ctx, pods[s]); err != nil {
			t.Fatal(err)
		}
	}
	f.mu.Lock()
	f.containers[PodContainerName(pods["unlabelled"])].labels = nil
	f.containers[PodContainerName(pods["stopped"])].running = false
	theirs := *f.containers[PodContainerName(pods["running"])]
	theirs.id, theirs.name, theirs.labels = "theirs", PodContainerName(pods["foreign"]), map[string]string{InstanceLabel: "theirs"}
	f.containers[theirs.name], f.byID[theirs.id] = &theirs, &theirs
	f.mu.Unlock()

	m, err := NewManager(old.cfg)
	if err != nil {
		t.Fatal(err)
	}
	m.SetPodLister(func(context.Context) ([]model.Pod, error) { return all, nil })
	down := true
	f.mu.Lock()
	f.requestHook = func(_, path string) int {
		if down && path == "/containers/json" {
			return http.StatusInternalServerError
		}
		return 0
	}
	f.mu.Unlock()
	if err := m.EnsurePodResources(ctx, pods["new"]); err == nil || errors.Is(err, model.ErrUserQuotaExceeded) {
		t.Fatalf("a start before the running Pods are known: %v, want the engine's error", err)
	}
	f.mu.Lock()
	down = false
	f.mu.Unlock()
	// 2 of 3 run, and of two started at once one fits.
	errs := make(chan error, 2)
	for _, s := range []string{"new", "newer"} {
		go func() { errs <- m.EnsurePodResources(ctx, pods[s]) }()
	}
	refused := 0
	for range 2 {
		if err := <-errs; errors.Is(err, model.ErrUserQuotaExceeded) {
			refused++
		} else if err != nil {
			t.Fatal(err)
		}
	}
	if refused != 1 {
		t.Errorf("%d of 2 starts refused, want 1", refused)
	}
	if err := m.EnsurePodResources(ctx, pods["running"]); err != nil {
		t.Errorf("use of a Pod that ran all along: %v", err)
	}
}

// TestDropContainerForgetsOnlyWhatIsGone: a container whose removal failed is
// forgotten if the engine says that it does not run, and only then.
func TestDropContainerForgetsOnlyWhatIsGone(t *testing.T) {
	ctx := context.Background()
	vanish := func(f *fakeDocker, name string) {
		delete(f.byID, f.containers[name].id)
		delete(f.containers, name)
	}
	for _, tc := range []struct {
		name   string
		then   func(f *fakeDocker, name string) // what the engine did, although it answers 500
		silent bool
		kept   bool
	}{
		{"still runs", func(*fakeDocker, string) {}, false, true},
		{"cannot be asked", vanish, true, true},
		{"stopped", func(f *fakeDocker, name string) { f.containers[name].running = false }, false, false},
		{"gone", vanish, false, false},
	} {
		m, f := newTestManager(t, "", nil)
		pod := testPod("a")
		pod.OwnerUserID = "u"
		if err := m.EnsurePodResources(ctx, pod); err != nil {
			t.Fatal(err)
		}
		f.mu.Lock()
		tc.then(f, PodContainerName(pod))
		f.requestHook = func(method, _ string) int {
			if method == http.MethodDelete || tc.silent {
				return http.StatusInternalServerError
			}
			return 0
		}
		f.mu.Unlock()
		ps := m.getPodState(podKey(pod))
		ps.mu.Lock()
		err := m.dropContainerLocked(ctx, ps, pod)
		_, counted := m.runningPods[podKey(pod)]
		if (err != nil) != tc.kept || counted != tc.kept || (ps.containerID != "") != tc.kept {
			t.Errorf("%s: %v, counted %v, tracked %q", tc.name, err, counted, ps.containerID)
		}
		ps.mu.Unlock()
	}
}

// TestStartThatFailedButRunsIsCounted: the engine answers a start with an error, runs
// the container all the same, and does not remove it.
func TestStartThatFailedButRunsIsCounted(t *testing.T) {
	ctx := context.Background()
	m, f := newTestManager(t, "", func(c *config.Config) { c.DefaultUserMaxRunningPods = 1 })
	a, b := testPod("a"), testPod("b")
	a.OwnerUserID, b.OwnerUserID = "u", "u"
	f.requestHook = func(method, path string) int {
		f.mu.Lock()
		defer f.mu.Unlock()
		c := f.containers[PodContainerName(a)]
		if c == nil || (method != http.MethodDelete && path != "/containers/"+c.id+"/start") {
			return 0
		}
		c.running = true
		return http.StatusInternalServerError
	}
	if err := m.EnsurePodResources(ctx, a); err == nil {
		t.Fatal("the start did not fail")
	}
	if m.getPodState(podKey(a)).containerID == "" {
		t.Error("not tracked")
	}
	if err := m.EnsurePodResources(ctx, b); !errors.Is(err, model.ErrUserQuotaExceeded) {
		t.Errorf("second Pod: %v, want ErrUserQuotaExceeded", err)
	}
}

// TestStoppedIDDoesNotCostTheContainer: the tracked id is that of a stopped container,
// and another one with the Pod's name runs. That one is used.
func TestStoppedIDDoesNotCostTheContainer(t *testing.T) {
	ctx := context.Background()
	m, f := newTestManager(t, "", nil)
	pod := testPod("a")
	pod.EgressPolicy = &model.PodEgressPolicy{Mode: model.EgressModeOffline}
	if err := m.EnsurePodResources(ctx, pod); err != nil {
		t.Fatal(err)
	}
	c := f.getContainer(PodContainerName(pod))
	f.mu.Lock()
	stopped := *c
	stopped.id, stopped.name, stopped.running = "stopped", "renamed", false
	f.containers[stopped.name], f.byID[stopped.id] = &stopped, &stopped
	f.mu.Unlock()
	ps := m.getPodState(podKey(pod))
	ps.containerID = stopped.id
	if err := m.EnsurePodResources(ctx, pod); err != nil {
		t.Fatal(err)
	}
	if f.getContainer(PodContainerName(pod)) != c || ps.containerID != c.id {
		t.Errorf("tracked %q, want %q", ps.containerID, c.id)
	}
}
