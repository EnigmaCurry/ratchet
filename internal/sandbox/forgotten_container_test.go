package sandbox

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/EnigmaCurry/ratchet/internal/config"
	"github.com/EnigmaCurry/ratchet/internal/model"
)

// deletesAt makes m's engine hand every removal of a container to at, with the client's
// context, and do it only if at says so.
func deletesAt(t *testing.T, m *SandboxManager, f *fakeDocker, at func(client context.Context, target string) bool) {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if _, target, _ := strings.Cut(r.URL.Path, "/containers/"); r.Method == http.MethodDelete && target != "" && !at(r.Context(), target) {
			w.WriteHeader(http.StatusInternalServerError)
			return
		}
		f.ServeHTTP(w, r)
	}))
	t.Cleanup(srv.Close)
	dc, err := NewDockerClient(srv.URL)
	if err != nil {
		t.Fatal(err)
	}
	m.docker = dc
}

// refuseDeletes makes the engine answer the removal of a container that it has with an
// error.
func refuseDeletes(f *fakeDocker, refuse bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.requestHook = nil
	if refuse {
		f.requestHook = func(method, path string) int {
			_, target, _ := strings.Cut(path, "/containers/")
			f.mu.Lock()
			defer f.mu.Unlock()
			if method == http.MethodDelete && target != "" && f.lookup(target) != nil {
				return http.StatusInternalServerError
			}
			return 0
		}
	}
}

// podContainers counts the running containers that are not firewalls.
func podContainers(f *fakeDocker) (n int) {
	f.mu.Lock()
	defer f.mu.Unlock()
	for name, c := range f.containers {
		if c.running && !strings.HasPrefix(name, "ratchet-fw-") {
			n++
		}
	}
	return n
}

// renameOutside gives pod's container another name, as someone at the engine can.
func renameOutside(f *fakeDocker, pod model.Pod, name string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	c := f.containers[PodContainerName(pod)]
	delete(f.containers, c.name)
	c.name = name
	f.containers[name] = c
}

func (b *limitsBench) counted(pod model.Pod) (runningPodUsage, bool) {
	b.m.runningMu.Lock()
	defer b.m.runningMu.Unlock()
	u, ok := b.m.runningPods[podKey(pod)]
	return u, ok
}

// TestRemovalOutlivesTheClient: the client leaves while the engine removes the first of
// the Pod's containers, and the engine drops the request of a client that is gone. All
// of them go nevertheless, and the Pod gives its place back. Podman can remove one and
// still answer with an error.
func TestRemovalOutlivesTheClient(t *testing.T) {
	for name, call := range map[string]func(context.Context, *limitsBench) error{
		"reset": func(ctx context.Context, b *limitsBench) error { return b.m.ResetPodVM(ctx, b.a) },
		"cap cleared": func(ctx context.Context, b *limitsBench) error {
			b.quota.MaxTotalCPUs = 0 // else the container goes on, with another cap
			return b.m.ApplyPodLimits(ctx, withLimits(b.a, 0, 512))
		},
		"new workspace": func(ctx context.Context, b *limitsBench) error {
			// The client is gone, so the volume is not replaced.
			if err := b.m.RecreatePodWorkspace(ctx, b.a); !errors.Is(err, context.Canceled) {
				return errors.Join(errors.New("want context.Canceled"), err)
			}
			return nil
		},
	} {
		for _, podman := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s, answered with an error %v", name, podman), func(t *testing.T) {
				b := newLimitsBench(t)
				b.start(b.a)
				ctx, gone := context.WithCancel(context.Background())
				defer gone()
				deletesAt(t, b.m, b.f, func(client context.Context, target string) bool {
					gone()
					select {
					case <-client.Done():
						return false
					case <-time.After(100 * time.Millisecond):
					}
					b.f.mu.Lock()
					defer b.f.mu.Unlock()
					c := b.f.lookup(target)
					if podman && c != nil {
						delete(b.f.byID, c.id)
						delete(b.f.containers, c.name)
						return false
					}
					return true
				})
				if err := call(ctx, b); err != nil {
					t.Error(err)
				}
				if _, ok := b.counted(b.a); ok || containerOf(b.m, b.a) != "" {
					t.Errorf("counted %v, tracked %q", ok, containerOf(b.m, b.a))
				}
				b.f.mu.Lock()
				defer b.f.mu.Unlock()
				if _, ok := b.f.volumes[PodVolumeName(b.a)]; !ok {
					t.Error("the workspace is gone")
				}
				if len(b.f.containers) != 0 {
					t.Errorf("left: %v", b.f.containers)
				}
			})
		}
	}
}

// TestHungRemovalLetsTheClientGo: an engine that never answers a removal does not keep
// the Pod of a client that left for longer than createGrace, and the Pod stays counted.
func TestHungRemovalLetsTheClientGo(t *testing.T) {
	defer func(d time.Duration) { createGrace = d }(createGrace)
	createGrace = 20 * time.Millisecond
	b := newLimitsBench(t)
	b.quota.MaxTotalCPUs = 0 // or a cleared cap is no reason to remove the container
	b.start(b.a)
	cid := containerOf(b.m, b.a)
	ctx, gone := context.WithCancel(context.Background())
	defer gone()
	deletesAt(t, b.m, b.f, func(client context.Context, _ string) bool {
		gone()
		<-client.Done()
		return false
	})
	done := make(chan error, 1)
	go func() { done <- b.m.ApplyPodLimits(ctx, withLimits(b.a, 0, 512)) }()
	select {
	case err := <-done:
		if err == nil {
			t.Error("a removal without an answer passed for one")
		}
	case <-time.After(10 * time.Second):
		t.Fatal("still waiting for the engine")
	}
	if _, ok := b.counted(b.a); !ok || containerOf(b.m, b.a) != cid {
		t.Errorf("counted %v, tracked %q, want %q", ok, containerOf(b.m, b.a), cid)
	}
}

// TestContainerIsKnownByItsID: a Pod's container runs on, but nothing has the Pod's name
// any more. The API cannot bring that about since slugs are fixed; `docker rename` can,
// and so could a Pod that is passed in with another slug. The container counts until it
// is gone, and is not forgotten while the engine does not remove it. The Pod's next use
// takes it, or replaces it.
func TestContainerIsKnownByItsID(t *testing.T) {
	ctx := context.Background()
	outside := func(b *limitsBench) model.Pod { renameOutside(b.f, b.a, "mine"); return b.a }
	otherSlug := func(b *limitsBench) model.Pod { next := b.a; next.Slug = "renamed"; return next }
	restarted := func(b *limitsBench) model.Pod {
		m := b.restartedManager()
		if err := m.CountRunningPods(ctx); err != nil {
			t.Fatal(err)
		}
		b.m = m
		return outside(b)
	}
	use := func(b *limitsBench, pod model.Pod) error { return b.m.EnsurePodResources(ctx, pod) }
	for _, tc := range []struct {
		name string
		lose func(b *limitsBench) model.Pod
		then func(b *limitsBench, pod model.Pod) error
		// reused has the egress modes with which then finds nothing wrong with the
		// container.
		reused string
	}{
		{"renamed outside, used", outside, use, model.EgressModeStandard + model.EgressModeOffline},
		{"renamed outside, reset", outside, func(b *limitsBench, pod model.Pod) error { return b.m.ResetPodVM(ctx, pod) }, ""},
		{"renamed outside, new workspace", outside, func(b *limitsBench, pod model.Pod) error { return b.m.RecreatePodWorkspace(ctx, pod) }, ""},
		{"renamed outside before a restart, used", restarted, use, model.EgressModeOffline},
		{"other slug, used", otherSlug, use, ""},
		{"other slug, new limits, used", otherSlug, func(b *limitsBench, pod model.Pod) error {
			_, _ = b.change(pod, 1.5, 512)
			_, _ = b.change(pod, 2, 512)
			return use(b, pod)
		}, ""},
		{"other slug, its client leaves while the engine is asked, used", otherSlug, func(b *limitsBench, pod model.Pod) error {
			cut, gone := context.WithCancel(ctx)
			defer gone()
			_, _ = b.m.ChangePodLimits(cut, withLimits(pod, 1.5, 512), func(context.Context) (model.Pod, error) {
				gone()
				return pod, nil
			})
			return use(b, pod)
		}, ""},
	} {
		for _, mode := range []string{model.EgressModeStandard, model.EgressModeOffline} {
			t.Run(tc.name+", "+mode, func(t *testing.T) {
				b := newLimitsBench(t)
				b.a.CPULimit, b.b.CPULimit = 2, 2
				b.a.EgressPolicy = &model.PodEgressPolicy{Mode: mode}
				b.start(b.a)
				c := b.f.getContainer(PodContainerName(b.a))
				pod := tc.lose(b)
				alone := func(when string) {
					t.Helper()
					if err := use(b, b.b); !errors.Is(err, model.ErrUserQuotaExceeded) {
						t.Errorf("%s: another start: %v, want ErrUserQuotaExceeded", when, err)
					}
					if n := podContainers(b.f); n != 1 {
						t.Errorf("%s: %d containers run, want 1", when, n)
					}
				}
				alone("at first")
				refuseDeletes(b.f, true)
				if err := tc.then(b, pod); (err == nil) != strings.Contains(tc.reused, mode) {
					t.Errorf("while the container cannot be removed: %v", err)
				}
				alone("the engine does not remove it")
				if u, _ := b.counted(b.a); u.containerID != c.id {
					t.Errorf("counted for container %q, want %q", u.containerID, c.id)
				}
				refuseDeletes(b.f, false)
				if err := use(b, pod); err != nil {
					t.Fatal(err)
				}
				now := containerOf(b.m, b.a)
				b.f.mu.Lock()
				if used := b.f.byID[now]; used == nil || !used.running {
					t.Errorf("tracked %q, which does not run", now)
				}
				b.f.mu.Unlock()
				alone("used again")
			})
		}
	}
}

// TestDropLeavesNoneOfOursBehindAForeignOne: the Pod's name is taken by another
// instance's container, while the Pod's own runs under its id.
func TestDropLeavesNoneOfOursBehindAForeignOne(t *testing.T) {
	ctx := context.Background()
	m, f := newTestManager(t, "", func(c *config.Config) { c.InstanceID = "ours" })
	pod := testPod("a")
	pod.OwnerUserID = "u"
	if err := m.EnsurePodResources(ctx, pod); err != nil {
		t.Fatal(err)
	}
	c := f.getContainer(PodContainerName(pod))
	renameOutside(f, pod, "mine")
	f.mu.Lock()
	theirs := *c
	theirs.id, theirs.name, theirs.labels = "theirs", PodContainerName(pod), map[string]string{InstanceLabel: "theirs"}
	f.containers[theirs.name], f.byID[theirs.id] = &theirs, &theirs
	f.mu.Unlock()
	ps := m.getPodState(podKey(pod))
	ps.mu.Lock()
	defer ps.mu.Unlock()
	for _, refused := range []bool{true, false} {
		refuseDeletes(f, refused)
		err := m.dropContainerLocked(ctx, ps, pod)
		_, counted := m.runningPods[podKey(pod)]
		if !errors.Is(err, ErrForeignInstance) || counted != refused || (ps.containerID == c.id) != refused || f.has("mine") != refused || !f.has(theirs.name) {
			t.Errorf("refused %v: %v, counted %v, tracked %q, ours is there %v, theirs %v", refused, err, counted, ps.containerID, f.has("mine"), f.has(theirs.name))
		}
	}
}

// restartedManager is a manager of a new process, with the same engine and quota.
func (b *limitsBench) restartedManager() *SandboxManager {
	b.t.Helper()
	m, err := NewManager(b.m.cfg)
	if err != nil {
		b.t.Fatal(err)
	}
	m.SetUserQuotaLookup(func(context.Context, string) (UserQuota, error) { return b.quota, nil })
	m.SetPodLister(func(context.Context) ([]model.Pod, error) { return []model.Pod{b.a, b.b}, nil })
	return m
}

// TestFailedDropOfAnUntrackedContainer: a process that has not used the Pod since its start
// knows its container by the name only. If that is not removed it is not forgotten.
func TestFailedDropOfAnUntrackedContainer(t *testing.T) {
	ctx := context.Background()
	for _, counted := range []bool{true, false} {
		b := newLimitsBench(t)
		b.start(b.a)
		cid := containerOf(b.m, b.a)
		b.m = b.restartedManager()
		if counted {
			if err := b.m.CountRunningPods(ctx); err != nil {
				t.Fatal(err)
			}
		}
		refuseDeletes(b.f, true)
		ps := b.m.getPodState(podKey(b.a))
		ps.mu.Lock()
		err := b.m.dropContainerLocked(ctx, ps, b.a)
		tracked := ps.containerID
		ps.mu.Unlock()
		if err == nil || (counted && tracked != cid) {
			t.Errorf("counted %v: %v, tracked %q, want %q", counted, err, tracked, cid)
		}
		b.quota = UserQuota{MaxRunningPods: 1}
		if err := b.m.EnsurePodResources(ctx, b.b); !errors.Is(err, model.ErrUserQuotaExceeded) {
			t.Errorf("counted %v: another start: %v, want ErrUserQuotaExceeded", counted, err)
		}
	}
}

// TestContainerRenamedBeforeTheCount: someone gave a Pod's container another name while
// Ratchet did not run. It is found by its label, counts, and is reaped when idle.
func TestContainerRenamedBeforeTheCount(t *testing.T) {
	ctx := context.Background()
	b := newLimitsBench(t)
	b.quota = UserQuota{MaxRunningPods: 1}
	b.start(b.a)
	renameOutside(b.f, b.a, "mine")
	b.m = b.restartedManager()
	if err := b.m.EnsurePodResources(ctx, b.b); !errors.Is(err, model.ErrUserQuotaExceeded) {
		t.Errorf("another start: %v, want ErrUserQuotaExceeded", err)
	}
	b.m.reapPass(ctx) // sees it idle
	idleFor(b.m.getPodState(podKey(b.a)), time.Hour)
	b.m.reapPass(ctx)
	if n := podContainers(b.f); n != 0 {
		t.Errorf("%d containers run after the reaper, want 0", n)
	}
	b.start(b.b)
}

// TestLabelledContainerOfAnotherInstanceIsNotCounted: the label alone makes none ours.
func TestLabelledContainerOfAnotherInstanceIsNotCounted(t *testing.T) {
	m, f := newTestManager(t, "", func(c *config.Config) { c.InstanceID = "ours" })
	pod := testPod("a")
	if err := m.EnsurePodResources(context.Background(), pod); err != nil {
		t.Fatal(err)
	}
	f.mu.Lock()
	f.containers[PodContainerName(pod)].labels[InstanceLabel] = "theirs"
	f.mu.Unlock()
	renameOutside(f, pod, "mine")
	next, err := NewManager(m.cfg)
	if err != nil {
		t.Fatal(err)
	}
	next.SetPodLister(func(context.Context) ([]model.Pod, error) { return []model.Pod{pod}, nil })
	if err := next.CountRunningPods(context.Background()); err != nil {
		t.Fatal(err)
	}
	if len(next.runningPods) != 0 {
		t.Errorf("counted: %v", next.runningPods)
	}
}

// TestHelperIsNotTakenForAPod: an image can carry the label of a Pod's container, and what
// is made of it has it too unless the request says otherwise.
func TestHelperIsNotTakenForAPod(t *testing.T) {
	m, f, pod, _ := bootEncryptedPod(t, nil)
	if err := m.EnsurePodResources(context.Background(), pod); err != nil {
		t.Fatal(err)
	}
	_, _ = m.PodVolumeUsage(context.Background(), pod, "u", true)
	f.mu.Lock()
	defer f.mu.Unlock()
	kinds := map[string]bool{}
	for what, labels := range f.createdLabels {
		name, ok := strings.CutPrefix(what, "container:")
		if !ok {
			continue
		}
		kinds[strings.Join(strings.SplitN(name, "-", 3)[:2], "-")] = true
		want := ""
		if name == PodContainerName(pod) {
			want = podResourceKey(pod)
		}
		if key, set := labels[podContainerLabel]; !set || key != want {
			t.Errorf("%s is made with the label %q (set %v), want %q", name, key, set, want)
		}
	}
	if len(kinds) != 4 {
		t.Errorf("made only %v; want the Pod's container, its firewall, crypt helper and volume helper", kinds)
	}
}

// TestNameCountsBeforeLabel: someone renamed the Pod's container and gave its name to
// another one. The Pod uses the one with its name, so that is counted.
func TestNameCountsBeforeLabel(t *testing.T) {
	b := newLimitsBench(t)
	b.start(b.a)
	renameOutside(b.f, b.a, "mine")
	b.f.mu.Lock()
	other := *b.f.containers["mine"]
	other.id, other.name, other.nanoCPUs = "other", PodContainerName(b.a), 5e8
	b.f.containers[other.name], b.f.byID[other.id] = &other, &other
	b.f.mu.Unlock()
	for range 20 { // the engine lists them in any order
		b.m = b.restartedManager()
		if err := b.m.CountRunningPods(context.Background()); err != nil {
			t.Fatal(err)
		}
		if u, _ := b.counted(b.a); u.containerID != "other" || u.cpus != 0.5 {
			t.Fatalf("counted %q with %v CPUs", u.containerID, u.cpus)
		}
	}
}
