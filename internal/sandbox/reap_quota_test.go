package sandbox

import (
	"context"
	"errors"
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
