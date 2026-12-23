package sandbox

import (
	"context"
	"errors"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/EnigmaCurry/ratchet/internal/config"
	"github.com/EnigmaCurry/ratchet/internal/model"
)

// idleFor makes ps look as if it had been idle for d.
func idleFor(ps *podState, d time.Duration) {
	ps.mu.Lock()
	defer ps.mu.Unlock()
	since := time.Now().Add(-d)
	ps.idleSince = &since
}

func (f *fakeDocker) runs(pod model.Pod) bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	c := f.containers[PodContainerName(pod)]
	return c != nil && c.running
}

// TestReaperStopsPodsOfAnEarlierProcess: a Pod that ran when Ratchet restarted, and that
// nothing has used or looked at since, is stopped when idle like any other, so it does
// not hold its place for ever. That needs no quota, and the engine or the database may
// have failed at the start.
func TestReaperStopsPodsOfAnEarlierProcess(t *testing.T) {
	ctx := context.Background()
	for _, limit := range []int{0, 1} {
		old, f := newTestManager(t, "", func(c *config.Config) { c.DefaultUserMaxRunningPods = limit })
		a, b, busy, stopped := testPod("a"), testPod("b"), testPod("busy"), testPod("stopped")
		a.OwnerUserID, b.OwnerUserID, busy.OwnerUserID, stopped.OwnerUserID = "u", "u", "v", "w"
		for _, pod := range []model.Pod{a, busy, stopped} {
			if err := old.EnsurePodResources(ctx, pod); err != nil {
				t.Fatal(err)
			}
		}
		f.mu.Lock()
		f.containers[PodContainerName(stopped)].running = false
		f.mu.Unlock()

		m, err := NewManager(old.cfg)
		if err != nil {
			t.Fatal(err)
		}
		lists, broken := 0, errors.New("no list")
		m.SetPodLister(func(context.Context) ([]model.Pod, error) {
			if lists++; lists == 1 {
				return nil, broken
			}
			return []model.Pod{a, b, busy, stopped}, nil
		})
		if err := m.CountRunningPods(ctx); !errors.Is(err, broken) {
			t.Fatal(err)
		}
		m.BeginTurn(busy.ID)
		m.reapPass(ctx) // counts them
		if limit == 1 {
			if err := m.EnsurePodResources(ctx, b); !errors.Is(err, model.ErrUserQuotaExceeded) {
				t.Fatalf("limit %d: a start before the idle Pod is stopped: %v, want ErrUserQuotaExceeded", limit, err)
			}
		}
		m.reapPass(ctx) // sees that they are idle
		if !f.runs(a) {
			t.Fatalf("limit %d: stopped before its time", limit)
		}
		if id := containerOf(m, stopped); id != "" {
			t.Errorf("limit %d: a container that does not run is tracked: %s", limit, id)
		}
		for _, pod := range []model.Pod{a, busy} {
			if ps := m.getPodState(podKey(pod)); containerOf(m, pod) == "" || ps.pod.Slug != pod.Slug {
				t.Errorf("limit %d: the reaper does not know Pod %s", limit, pod.Slug)
			} else if pod.ID == a.ID {
				idleFor(ps, 24*time.Hour)
			}
		}
		m.reapPass(ctx)
		if f.runs(a) || !f.runs(busy) {
			t.Errorf("limit %d: the idle Pod runs %v, the busy one %v", limit, f.runs(a), f.runs(busy))
		}
		if err := m.EnsurePodResources(ctx, b); err != nil {
			t.Errorf("limit %d: a start after the idle Pod was stopped: %v", limit, err)
		}
		if lists != 2 {
			t.Errorf("limit %d: listed %d times, want 2", limit, lists)
		}
	}
}

// TestReaperDoesNotWaitForTheCount: a database or engine that hangs when the running
// Pods are to be counted does not keep the reaper from the Pods it knows.
func TestReaperDoesNotWaitForTheCount(t *testing.T) {
	m, f := newTestManager(t, "", func(c *config.Config) { c.ReaperIntervalS = 1 })
	pod := testPod("a")
	if err := m.EnsurePodResources(context.Background(), pod); err != nil {
		t.Fatal(err)
	}
	var lists atomic.Int32
	m.SetPodLister(func(ctx context.Context) ([]model.Pod, error) {
		lists.Add(1)
		<-ctx.Done()
		return nil, ctx.Err()
	})
	idleFor(m.getPodState(podKey(pod)), 24*time.Hour)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	m.StartReaper(ctx)
	waitFor(t, 10*time.Second, "the idle Pod to stop", func() bool { return !f.runs(pod) })
	if n := lists.Load(); n != 1 {
		t.Errorf("%d counts at once", n)
	}
}

// TestReaperCountsOneAtATime: passes that come while a count is under way do not queue up
// others, which would all run once that one failed.
func TestReaperCountsOneAtATime(t *testing.T) {
	ctx := context.Background()
	m, _ := newTestManager(t, "", nil)
	var lists atomic.Int32
	answer := make(chan struct{})
	m.SetPodLister(func(context.Context) ([]model.Pod, error) {
		if lists.Add(1); lists.Load() < 3 {
			<-answer
			return nil, errors.New("no list")
		}
		return nil, nil
	})
	var counts sync.WaitGroup
	for range 5 {
		m.adoptRunningPods(ctx, &counts)
	}
	close(answer)
	counts.Wait()
	if n := lists.Load(); n != 1 {
		t.Errorf("%d counts for passes during one, want 1", n)
	}
	for want := int32(2); want <= 3; want++ {
		m.reapPass(ctx)
		if n := lists.Load(); n != want {
			t.Errorf("%d counts after another pass, want %d", n, want)
		}
	}
	if m.reapPass(ctx); lists.Load() != 3 {
		t.Error("counted again after it succeeded")
	}
}

// TestReaperTriesAgain: a container that the engine does not remove, idle or taken for
// dead, stays known, counted, and with its firewall, until a later pass removes it.
func TestReaperTriesAgain(t *testing.T) {
	ctx := context.Background()
	for _, dead := range []bool{true, false} {
		m, f := newTestManager(t, "", func(c *config.Config) { c.DefaultUserMaxRunningPods = 1 })
		pod, other := testPod("a"), testPod("b")
		pod.OwnerUserID, other.OwnerUserID = "u", "u"
		if err := m.EnsurePodResources(ctx, pod); err != nil {
			t.Fatal(err)
		}
		statuses, ps := newStatusLog(m), m.getPodState(podKey(pod))
		idleFor(ps, 24*time.Hour)
		f.requestHook = func(method, path string) int {
			switch {
			case method == http.MethodDelete:
				return http.StatusInternalServerError
			case dead && strings.HasSuffix(path, "/top"):
				return http.StatusConflict
			}
			return 0
		}
		for range 2 {
			m.reapPass(ctx)
			if containerOf(m, pod) == "" || ps.fwContainerID == "" || ps.idleSince == nil {
				t.Fatalf("dead %v: tracked %q, firewall %q, idle since %v", dead, containerOf(m, pod), ps.fwContainerID, ps.idleSince)
			}
			if n := statuses.count(pod, "reaped"); n != 0 {
				t.Errorf("dead %v: said to be stopped while it runs", dead)
			}
			if err := m.EnsurePodResources(ctx, other); !errors.Is(err, model.ErrUserQuotaExceeded) {
				t.Errorf("dead %v: another start: %v, want ErrUserQuotaExceeded", dead, err)
			}
		}
		f.requestHook = nil
		m.reapPass(ctx)
		if f.runs(pod) || containerOf(m, pod) != "" || statuses.count(pod, "reaped") != 1 {
			t.Errorf("dead %v: the next pass did not remove it", dead)
		}
		if err := m.EnsurePodResources(ctx, other); err != nil {
			t.Errorf("dead %v: another start after that: %v", dead, err)
		}
	}
}

// TestDropForgetsAnotherInstancesContainer: the container with the Pod's name now belongs
// to another instance. It is left alone, and is neither tracked nor counted as the Pod's.
func TestDropForgetsAnotherInstancesContainer(t *testing.T) {
	ctx := context.Background()
	m, f := newTestManager(t, "", func(c *config.Config) { c.InstanceID = "ours" })
	pod := testPod("a")
	pod.OwnerUserID = "u"
	if err := m.EnsurePodResources(ctx, pod); err != nil {
		t.Fatal(err)
	}
	f.mu.Lock()
	f.containers[PodContainerName(pod)].labels = map[string]string{InstanceLabel: "theirs"}
	f.mu.Unlock()
	ps := m.getPodState(podKey(pod))
	ps.mu.Lock()
	defer ps.mu.Unlock()
	err := m.dropContainerLocked(ctx, ps, pod)
	_, counted := m.runningPods[podKey(pod)]
	if !errors.Is(err, ErrForeignInstance) || counted || ps.containerID != "" || !f.runs(pod) {
		t.Errorf("%v, counted %v, tracked %q, still runs %v", err, counted, ps.containerID, f.runs(pod))
	}
}

// TestRunningPodsAreCountedOnce: and what this process knows of a Pod by then is newer
// than the list.
func TestRunningPodsAreCountedOnce(t *testing.T) {
	ctx := context.Background()
	m, f := newTestManager(t, "", nil)
	lists, asked := 0, 0
	a := withLimits(testPod("a"), 1, 512)
	m.SetPodLister(func(context.Context) ([]model.Pod, error) {
		lists++
		return []model.Pod{withLimits(a, 4, 4096)}, nil
	})
	if err := m.EnsurePodResources(ctx, a); err != nil {
		t.Fatal(err)
	}
	f.requestHook = func(_, path string) int {
		if path == "/containers/json" {
			asked++
		}
		return 0
	}
	for range 2 {
		if err := m.CountRunningPods(ctx); err != nil {
			t.Fatal(err)
		}
	}
	if u := m.runningPods[podKey(a)]; u.cpus != 1 || u.memoryMB != 512 {
		t.Errorf("counted with %v CPUs, %d MiB, want 1, 512", u.cpus, u.memoryMB)
	}
	if lists != 1 || asked != 1 {
		t.Errorf("%d lists, the engine was asked %d times; want 1, 1", lists, asked)
	}
}
