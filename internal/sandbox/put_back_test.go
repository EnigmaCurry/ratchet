package sandbox

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/EnigmaCurry/ratchet/internal/model"
)

// landsLate gives up a change of pod's limits, which are those stored, that the engine then
// carries out. The Pod is busy.
func (b *limitsBench) landsLate(pod model.Pod, cpus float64, memMB int64) {
	b.t.Helper()
	b.m.BeginTurn(pod.ID)
	b.late(func() error {
		_, err := b.change(pod, cpus, memMB)
		return err
	})
}

// late runs change, whose update the engine carries out only after it was given up.
func (b *limitsBench) late(change func() error) {
	b.t.Helper()
	limit := reapRemoveTimeout
	defer func() { reapRemoveTimeout = limit }()
	reapRemoveTimeout = 100 * time.Millisecond
	_, land := b.lateEngine(false)
	if err := change(); err == nil {
		b.t.Fatal("the change was not given up")
	}
	land()
	b.answered(b.a)
}

// stored gives the manager a store that has pod.
func (b *limitsBench) stored(pod model.Pod) {
	b.m.SetPodLookup(func(_ context.Context, id string) (model.Pod, error) {
		if id != pod.ID {
			return model.Pod{}, model.ErrNotFound
		}
		return pod, nil
	})
}

func (b *limitsBench) reap(pod model.Pod) {
	b.m.reapPod(context.Background(), b.m.getPodState(podKey(pod)))
}

// TestSameLimitsSavedAgain: they are applied to a container that got others too late, at
// once and not only at the next look at it.
func TestSameLimitsSavedAgain(t *testing.T) {
	b := newLimitsBench(t)
	b.start(b.a)
	b.landsLate(b.a, 2, 1024)
	if err := b.m.ApplyPodLimits(context.Background(), b.a); err != nil {
		t.Fatal(err)
	}
	b.has("saved again", b.a, 1, 512)
	b.reap(b.a)
	b.has("looked at", b.a, 1, 512)
	b.start(b.b)
}

// TestCapsArePutBack: what a Pod without a limit gets back is what it had, a limit of its
// own is the one that is stored, and a change made since counts, not what was before it.
func TestCapsArePutBack(t *testing.T) {
	for name, c := range map[string]struct {
		pod, had podCaps
		then     func(b *limitsBench, pod model.Pod) // after the change that came too late
		want     podCaps
	}{
		"no limits":        {had: podCaps{2, 1024}, want: podCaps{2, 1024}},
		"no CPU limit":     {pod: podCaps{0, 512}, had: podCaps{2, 512}, want: podCaps{2, 512}},
		"looked at before": {pod: podCaps{1, 512}, had: podCaps{1, 512}, want: podCaps{1, 512}, then: func(b *limitsBench, pod model.Pod) { b.reap(pod) }},
		"changed since": {pod: podCaps{1, 512}, had: podCaps{1, 512}, want: podCaps{1.5, 700}, then: func(b *limitsBench, pod model.Pod) {
			if _, err := b.change(pod, 1.5, 700); err != nil {
				b.t.Fatal(err)
			}
		}},
		"refused since": {had: podCaps{2, 1024}, want: podCaps{2, 1024}, then: func(b *limitsBench, pod model.Pod) {
			updates := 0
			b.f.requestHook = func(_, path string) int {
				if strings.HasSuffix(path, "/update") {
					if updates++; updates > 1 { // the first puts the caps back
						return http.StatusInternalServerError
					}
				}
				return 0
			}
			if _, err := b.change(pod, 1, 512); !errors.Is(err, model.ErrLimitsNotApplied) || updates != 2 {
				b.t.Fatal(err, updates)
			}
			b.f.mu.Lock()
			b.f.requestHook = nil
			b.f.mu.Unlock()
		}},
		"cleared since": {pod: podCaps{0.75, 512}, had: podCaps{0.75, 512}, want: podCaps{2, 1024}, then: func(b *limitsBench, pod model.Pod) {
			if _, err := b.change(pod, 0, 0); err != nil {
				b.t.Fatal(err)
			}
		}},
	} {
		t.Run(name, func(t *testing.T) {
			b := newLimitsBench(t)
			b.a = withLimits(b.a, c.pod.cpus, c.pod.memoryMB)
			b.start(b.a)
			b.has("at first", b.a, c.had.cpus, c.had.memoryMB)
			b.landsLate(b.a, 0.5, 256)
			if c.then != nil {
				c.then(b, b.a)
			}
			for range 2 {
				b.reap(b.a)
				b.has("settled", b.a, c.want.cpus, c.want.memoryMB)
			}
		})
	}
	t.Run("a second time", func(t *testing.T) {
		b := newLimitsBench(t)
		b.a = withLimits(b.a, 0, 0)
		b.start(b.a)
		b.landsLate(b.a, 0.5, 256)
		b.reap(b.a)
		b.has("the first time", b.a, 2, 1024)
		if _, err := b.change(b.a, 1, 512); err != nil {
			t.Fatal(err)
		}
		b.start(b.b)
		if _, err := b.change(b.a, 0, 0); err != nil {
			t.Fatal(err)
		}
		b.landsLate(b.a, 0.5, 256)
		b.reap(b.a)
		b.has("the second time", b.a, 1, 512)
	})
	t.Run("stored although given up", func(t *testing.T) {
		b := newLimitsBench(t)
		b.start(b.a)
		b.m.BeginTurn(b.a.ID)
		b.stored(withLimits(b.a, 2, 1024))
		b.late(func() error { return b.m.ApplyPodLimits(context.Background(), withLimits(b.a, 2, 1024)) })
		b.start(b.a) // by a turn that has the Pod as it was
		b.has("settled", b.a, 2, 1024)
	})
	t.Run("refused, and then not known", func(t *testing.T) {
		b := newLimitsBench(t)
		b.start(b.a)
		b.m = b.restartedManager() // which has not seen the Pod
		b.failedChangeIsSettled()
		b.has("settled", b.a, 1, 512)
	})
}

// TestCapsThatCannotBePutBack: the container goes on with what it has, and counts with it.
func TestCapsThatCannotBePutBack(t *testing.T) {
	t.Run("over the quota", func(t *testing.T) {
		logged := captureLog(t)
		b := newLimitsBench(t)
		b.start(b.a)
		b.landsLate(b.a, 0.5, 256)
		b.quota = UserQuota{MaxTotalCPUs: 0.75, MaxTotalMemoryMB: 1024}
		b.reap(b.a)
		b.reap(b.a)
		b.has("settled", b.a, 0.5, 256)
		if n := strings.Count(logged(), "put its limits back"); n != 1 {
			t.Errorf("logged %d times, want once:\n%s", n, logged())
		}
	})
	t.Run("refused", func(t *testing.T) {
		b := newLimitsBench(t)
		b.start(b.a)
		b.landsLate(b.a, 2, 1024)
		updates := 0
		b.f.requestHook = func(_, path string) int {
			if strings.HasSuffix(path, "/update") {
				updates++
				return http.StatusInternalServerError
			}
			return 0
		}
		b.reap(b.a)
		b.reap(b.a)
		b.has("settled", b.a, 2, 1024)
		if updates != 1 {
			t.Errorf("asked %d times, want once", updates)
		}
		b.refused("beside it", b.b, "CPU quota exceeded")
	})
	t.Run("the quota cannot be read", func(t *testing.T) {
		b := newLimitsBench(t)
		b.start(b.a)
		b.landsLate(b.a, 0.5, 256)
		broken := errors.New("the disk is full")
		b.m.SetUserQuotaLookup(func(context.Context, string) (UserQuota, error) { return b.quota, broken })
		b.reap(b.a)
		broken = nil
		b.reap(b.a)
		b.has("once it can", b.a, 1, 512)
	})
}

// TestPutBackIsGivenUp: the engine does not answer this either. The Pod counts with the
// larger, one request is open, and once the engine is done the caps are right.
func TestPutBackIsGivenUp(t *testing.T) {
	probe := reapProbeTimeout
	t.Cleanup(func() { reapProbeTimeout = probe })
	b := newLimitsBench(t)
	b.start(b.a)
	b.landsLate(b.a, 1.5, 700)
	logged := captureLog(t)
	asked, land := b.lateEngine(false)
	reapProbeTimeout = 100 * time.Millisecond
	client, leave := context.WithTimeout(context.Background(), 10*time.Second)
	defer leave()
	if err := b.m.EnsurePodResources(client, b.a); err != nil { // which does not wait for it
		t.Fatal(err)
	}
	<-asked
	reapProbeTimeout = probe
	b.reap(b.a)
	b.refused("beside it", b.b, "CPU quota exceeded")
	if n := strings.Count(logged(), "put its limits back"); n != 1 {
		t.Errorf("logged %d times, want once:\n%s", n, logged())
	}
	land()
	b.answered(b.a)
	b.reap(b.a)
	b.has("settled", b.a, 1, 512)
	b.start(b.b)
}

// TestPutBackWaitsForRoom: if too many changes are open at the engine, it is made later.
func TestPutBackWaitsForRoom(t *testing.T) {
	wait := updateSlotWait
	t.Cleanup(func() { updateSlotWait = wait })
	b := newLimitsBench(t)
	b.start(b.a)
	b.landsLate(b.a, 2, 1024)
	updateSlotWait = time.Millisecond
	for range maxOpenUpdates {
		b.m.docker.updates <- struct{}{}
	}
	b.reap(b.a)
	b.has("no room", b.a, 2, 1024)
	for range maxOpenUpdates {
		<-b.m.docker.updates
	}
	b.reap(b.a)
	b.has("room", b.a, 1, 512)
}

// TestPutBackKeepsThePodsLimits: while a Pod without limits waits for the caps that the
// quota gave it, those do not count as limits of its own.
func TestPutBackKeepsThePodsLimits(t *testing.T) {
	b := newLimitsBench(t)
	b.a = withLimits(b.a, 0, 0)
	b.start(b.a)
	b.landsLate(b.a, 0.5, 256)
	for range maxOpenUpdates {
		b.m.docker.updates <- struct{}{}
	}
	b.reap(b.a)
	b.counts("no room", b.a, 2, 1024) // the larger of what it has and is to get
	if u, _ := b.counted(b.a); u.pod.CPULimit != 0 || u.pod.MemoryLimitMB != 0 {
		t.Errorf("entered with limits of %v CPUs, %d MiB", u.pod.CPULimit, u.pod.MemoryLimitMB)
	}
	for range maxOpenUpdates {
		<-b.m.docker.updates
	}
	b.reap(b.a)
	b.has("room", b.a, 2, 1024)
}

// TestBusyUnlessKnown: a container of which the engine does not say what runs in it is not
// removed because its limits cannot be changed.
func TestBusyUnlessKnown(t *testing.T) {
	b := newLimitsBench(t)
	b.start(b.a)
	b.f.requestHook = func(_, path string) int {
		if strings.HasSuffix(path, "/top") || strings.HasSuffix(path, "/update") {
			return http.StatusInternalServerError
		}
		return 0
	}
	if stored, err := b.change(b.a, 2, 1024); !errors.Is(err, model.ErrLimitsNotApplied) || stored {
		t.Errorf("%v, stored %v", err, stored)
	}
	b.has("not removed", b.a, 1, 512)
}

// TestPutBackKnowsWhatIsStored: a turn uses the Pod with its limits from before they were
// changed. That does not bring them back: not when a later change is carried out too late,
// and even less when it never is.
func TestPutBackKnowsWhatIsStored(t *testing.T) {
	settle := brokenSettle
	t.Cleanup(func() { brokenSettle = settle })
	for _, lookup := range []bool{true, false} {
		begin := func(t *testing.T) (b *limitsBench, old, now model.Pod) {
			b = newLimitsBench(t)
			b.quota = UserQuota{MaxTotalCPUs: 8, MaxTotalMemoryMB: 8192}
			old, now = withLimits(b.a, 2, 1024), withLimits(b.a, 0.5, 256)
			b.start(old)
			b.m.BeginTurn(b.a.ID)
			if _, err := b.change(old, 0.5, 256); err != nil {
				t.Fatal(err)
			}
			if lookup {
				b.stored(now)
			}
			b.start(old) // the turn's next call
			return b, old, now
		}
		t.Run(fmt.Sprintf("too late, lookup %v", lookup), func(t *testing.T) {
			b, old, now := begin(t)
			b.landsLate(now, 3, 3072)
			b.start(old)
			b.reap(now)
			b.has("settled", now, 0.5, 256)
		})
		t.Run(fmt.Sprintf("never, lookup %v", lookup), func(t *testing.T) {
			b, _, now := begin(t)
			brokenSettle = 0
			lost := hangingEngine(t, b.m, b.f, func(r *http.Request) bool {
				if strings.HasSuffix(r.URL.Path, "/update") {
					panic(http.ErrAbortHandler)
				}
				return false
			})
			lost.Store(true)
			if _, err := b.change(now, 1, 512); !errors.Is(err, model.ErrLimitsNotApplied) {
				t.Fatal(err)
			}
			lost.Store(false)
			b.reap(now)
			b.has("settled", now, 0.5, 256)
		})
	}
	t.Run("never, and other limits are stored", func(t *testing.T) {
		brokenSettle = 0
		b := newLimitsBench(t)
		b.start(b.a)
		b.m.BeginTurn(b.a.ID)
		b.stored(withLimits(b.a, 2, 1024))
		b.m.runningMu.Lock()
		u := b.m.runningPods[podKey(b.a)]
		u.unsettled, u.had = true, &podCaps{1, 512}
		b.m.runningPods[podKey(b.a)] = u
		b.m.runningMu.Unlock()
		broken := func(context.Context, string) (model.Pod, error) { return b.a, errors.New("the disk is full") }
		lookup := b.m.podLookup
		b.m.SetPodLookup(broken) // which does not matter then
		logged := captureLog(t)
		b.reap(b.a)
		b.has("settled", b.a, 1, 512)
		if strings.Contains(logged(), "put its limits back") {
			t.Errorf("logged:\n%s", logged())
		}
		b.m.SetPodLookup(lookup)
		b.reap(b.a)
		b.has("looked at again", b.a, 1, 512)

		// Only the memory got another value.
		b.m.runningMu.Lock()
		u = b.m.runningPods[podKey(b.a)]
		u.unsettled, u.had = true, &podCaps{1, 256}
		b.m.runningPods[podKey(b.a)] = u
		b.m.runningMu.Unlock()
		b.reap(b.a)
		b.has("the memory", b.a, 1, 1024)
	})
	t.Run("landed, but not known to be over", func(t *testing.T) {
		brokenSettle = time.Hour
		b := newLimitsBench(t)
		b.a = withLimits(b.a, 0, 0) // so what it had is all there is
		b.start(b.a)
		b.m.BeginTurn(b.a.ID)
		_, land := b.lateEngine(true)
		if _, err := b.change(b.a, 0.5, 256); err == nil {
			t.Fatal("not lost")
		}
		land()
		if _, err := b.change(b.a, 1, 512); !errors.Is(limitsReason(err), errUpdateOpen) {
			t.Fatal(err)
		}
		brokenSettle = 0
		b.reap(b.a)
		b.has("settled", b.a, 2, 1024)
	})
	t.Run("changed by someone else since the last time", func(t *testing.T) {
		b := newLimitsBench(t)
		b.start(b.a)
		b.landsLate(b.a, 2, 1024)
		b.reap(b.a)
		b.has("put back", b.a, 1, 512)
		b.f.mu.Lock()
		c := b.f.containers[PodContainerName(b.a)]
		c.nanoCPUs, c.memory = podNanoCPUs(1.5), podMemoryBytes(700)
		b.f.mu.Unlock()
		b.start(b.a)
		b.landsLate(b.a, 2, 1024)
		b.reap(b.a)
		b.has("as before the change", b.a, 1.5, 700)
	})
	t.Run("the store cannot be read, and it is settled without that", func(t *testing.T) {
		logged := captureLog(t)
		b := newLimitsBench(t)
		b.start(b.a)
		b.m.SetPodLookup(func(context.Context, string) (model.Pod, error) { return b.a, errors.New("the disk is full") })
		set := func(cpus float64, memMB int64) {
			b.f.mu.Lock()
			defer b.f.mu.Unlock()
			c := b.f.containers[PodContainerName(b.a)]
			c.nanoCPUs, c.memory = podNanoCPUs(cpus), podMemoryBytes(memMB)
		}
		for n := 1; n <= 2; n++ { // the second time is as new as the first
			b.landsLate(b.a, 0.5, 256)
			b.reap(b.a)
			b.reap(b.a)
			if got := strings.Count(logged(), "put its limits back"); got != n {
				t.Errorf("logged %d times, want %d:\n%s", got, n, logged())
			}
			set(1, 512)
			b.reap(b.a)
			b.has("as it was", b.a, 1, 512)
		}
		// So nothing waits any more, and this is not looked at.
		b.m.SetPodLookup(nil)
		set(0.75, 300)
		b.reap(b.a)
		b.f.mu.Lock()
		defer b.f.mu.Unlock()
		if c := b.f.containers[PodContainerName(b.a)]; c.nanoCPUs != podNanoCPUs(0.75) {
			t.Errorf("put back once more, to %d nano CPUs", c.nanoCPUs)
		}
	})
	t.Run("the store cannot be read", func(t *testing.T) {
		logged := captureLog(t)
		b := newLimitsBench(t)
		b.start(b.a)
		b.landsLate(b.a, 0.5, 256)
		broken := errors.New("the disk is full")
		b.m.SetPodLookup(func(context.Context, string) (model.Pod, error) { return b.a, broken })
		b.reap(b.a)
		b.start(b.a)
		b.has("not known", b.a, 0.5, 256)
		if n := strings.Count(logged(), "put its limits back"); n != 1 {
			t.Errorf("logged %d times, want once:\n%s", n, logged())
		}
		broken = nil
		b.reap(b.a)
		b.has("once it can", b.a, 1, 512)
	})
}

// TestStoredLimitsAreApplied: a save that changes no limits applies them after it, when
// another one can have stored others.
func TestStoredLimitsAreApplied(t *testing.T) {
	b := newLimitsBench(t)
	b.start(b.a)
	if _, err := b.change(b.a, 2, 1024); err != nil {
		t.Fatal(err)
	}
	b.stored(withLimits(b.a, 2, 1024))
	if err := b.m.ApplyPodLimits(context.Background(), b.a); err != nil {
		t.Fatal(err)
	}
	b.has("applied", b.a, 2, 1024)
	broken := errors.New("the disk is full")
	b.m.SetPodLookup(func(context.Context, string) (model.Pod, error) { return b.a, broken })
	if err := b.m.ApplyPodLimits(context.Background(), b.a); !errors.Is(err, broken) {
		t.Error(err)
	}
	b.has("not known", b.a, 2, 1024)
}

// TestLateCapOfAnUncappedContainer: the engine cannot take one away. The container is
// replaced as soon as it is idle, and the log says once that it waits for that.
func TestLateCapOfAnUncappedContainer(t *testing.T) {
	begin := func(t *testing.T, pod podCaps) *limitsBench {
		b := newLimitsBench(t)
		b.quota = UserQuota{}
		b.a = withLimits(b.a, pod.cpus, pod.memoryMB)
		b.start(b.a)
		b.landsLate(b.a, 0.25, 128)
		return b
	}
	t.Run("no limits", func(t *testing.T) {
		logged := captureLog(t)
		b := begin(t, podCaps{})
		for range 3 {
			b.reap(b.a)
			b.start(b.a)
			b.has("busy", b.a, 0.25, 128)
		}
		if n := strings.Count(logged(), "until it is idle"); n != 1 {
			t.Errorf("logged %d times, want once:\n%s", n, logged())
		}
		b.m.EndTurn(b.a.ID)
		b.reap(b.a)
		if containerOf(b.m, b.a) != "" {
			t.Error("idle, but not removed")
		}
		b.start(b.a)
		b.has("replaced", b.a, 0, 0)
	})
	t.Run("one limit", func(t *testing.T) {
		b := begin(t, podCaps{1, 0})
		b.reap(b.a)
		b.has("the other is put back at once", b.a, 1, 128)
		b.m.EndTurn(b.a.ID)
		b.start(b.a)
		b.has("replaced", b.a, 1, 0)
	})
	t.Run("the other one changed meanwhile", func(t *testing.T) {
		b := begin(t, podCaps{1, 0})
		b.reap(b.a)
		if _, err := b.change(b.a, 1.5, 0); err != nil {
			t.Fatal(err)
		}
		b.reap(b.a)
		b.has("still busy", b.a, 1.5, 128)
	})
	t.Run("changed meanwhile", func(t *testing.T) {
		b := begin(t, podCaps{})
		b.reap(b.a)
		if _, err := b.change(b.a, 1.5, 0); err != nil {
			t.Fatal(err)
		}
		now := withLimits(b.a, 1.5, 0)
		b.has("still busy", now, 1.5, 128)
		b.m.EndTurn(b.a.ID)
		b.start(now)
		b.has("replaced", now, 1.5, 0)
	})
	t.Run("both set meanwhile", func(t *testing.T) {
		b := begin(t, podCaps{})
		b.reap(b.a)
		if _, err := b.change(b.a, 1.5, 700); err != nil {
			t.Fatal(err)
		}
		cid := containerOf(b.m, b.a)
		b.m.EndTurn(b.a.ID)
		b.reap(b.a)
		b.has("it has them", b.a, 1.5, 700)
		if containerOf(b.m, b.a) != cid {
			t.Error("replaced")
		}
	})
}

// TestOpenUpdateOfAPutBack: that of the crypt helper is given up in it, and ends with the
// container like another.
func TestOpenUpdateOfAPutBack(t *testing.T) {
	probe := reapProbeTimeout
	t.Cleanup(func() { reapProbeTimeout = probe })
	b := newLimitsBench(t)
	b.start(b.a)
	b.landsLate(b.a, 1.5, 700)
	s := b.stuckUpdates(func(path string) bool { return strings.Contains(path, "/ratchet-crypt-") })
	b.a.Encrypted = true
	reapProbeTimeout = 100 * time.Millisecond
	client, leave := context.WithTimeout(context.Background(), 5*time.Second)
	defer leave()
	ps := b.m.getPodState(podKey(b.a))
	ps.mu.Lock()
	b.m.settleCapsLocked(client, ps, b.a)
	ps.mu.Unlock()
	reapProbeTimeout = probe
	if client.Err() != nil {
		t.Fatal("it has no time limit of its own")
	}
	b.has("put back", b.a, 1, 512)
	s.becomes("the helper's", 1)
	b.a.Encrypted = false
	b.reset(b.a)
	s.becomes("after a reset", 0)
}

// TestPutBackDoesNotWait: a Pod whose caps are to be put back can be used at once although
// the engine has too many changes open.
func TestPutBackDoesNotWait(t *testing.T) {
	wait := updateSlotWait
	t.Cleanup(func() { updateSlotWait = wait })
	updateSlotWait = time.Hour
	b := newLimitsBench(t)
	b.start(b.a)
	b.landsLate(b.a, 1.5, 700)
	for range maxOpenUpdates {
		b.m.docker.updates <- struct{}{}
	}
	endsIn(t, 5*time.Second, func(ctx context.Context) {
		for range 3 {
			if err := b.m.EnsurePodResources(ctx, b.a); err != nil {
				t.Error(err)
			}
		}
	})
	for range maxOpenUpdates {
		<-b.m.docker.updates
	}
	b.start(b.a)
	b.has("room", b.a, 1, 512)
}

// TestStartWithStoredLimits: a turn starts the container again with its copy of the Pod,
// which has the limits from before they were changed.
func TestStartWithStoredLimits(t *testing.T) {
	begin := func(t *testing.T) (b *limitsBench, old, now model.Pod) {
		b = newLimitsBench(t)
		old, now = withLimits(b.a, 1, 512), withLimits(b.a, 0.5, 256)
		b.start(old)
		b.m.BeginTurn(b.a.ID)
		if _, err := b.change(old, 0.5, 256); err != nil {
			t.Fatal(err)
		}
		b.reset(now)
		return b, old, now
	}
	broken := func(context.Context, string) (model.Pod, error) {
		return model.Pod{}, errors.New("the disk is full")
	}
	t.Run("known", func(t *testing.T) {
		b, old, now := begin(t)
		b.stored(now)
		b.start(old)
		b.has("started", now, 0.5, 256)
		if ps := b.m.getPodState(podKey(now)); ps.pod.CPULimit != 0.5 || ps.pod.MemoryLimitMB != 256 {
			t.Errorf("known with %v, %d", ps.pod.CPULimit, ps.pod.MemoryLimitMB)
		}
		b.start(withLimits(b.b, 1.5, 768))
	})
	t.Run("known later", func(t *testing.T) {
		for _, by := range []string{"use", "reaper"} {
			logged := captureLog(t)
			b, old, now := begin(t)
			b.m.SetPodLookup(broken)
			b.start(old)
			b.start(old)
			b.reap(old)
			b.has("not known", now, 1, 512)
			b.refused("beside it", withLimits(b.b, 1.5, 512), "CPU quota exceeded")
			if n := strings.Count(logged(), "out of date"); n != 1+1 { // that of b.b, which was refused
				t.Errorf("logged %d times:\n%s", n, logged())
			}
			b.stored(now)
			if by == "use" {
				b.start(old)
			} else {
				b.reap(old)
			}
			b.has("known", now, 0.5, 256)
			// That was all: what happens to the container now is not undone.
			b.stored(withLimits(b.a, 1, 512))
			b.reap(old)
			b.has("looked at again", now, 0.5, 256)
		}
	})
	t.Run("the copy was right", func(t *testing.T) {
		b, _, now := begin(t)
		b.m.SetPodLookup(broken)
		b.start(now)
		b.stored(now)
		b.reap(now)
		b.stored(withLimits(b.a, 1, 512))
		b.reap(now)
		b.has("looked at again", now, 0.5, 256)
	})
	t.Run("changed before it is known", func(t *testing.T) {
		b, old, now := begin(t)
		b.m.SetPodLookup(broken)
		b.start(old)
		if _, err := b.change(now, 0.75, 300); err != nil {
			t.Fatal(err)
		}
		b.stored(now) // so this would show
		b.reap(old)
		b.has("as changed", now, 0.75, 300)
	})
	t.Run("a late change is open", func(t *testing.T) {
		b, old, now := begin(t)
		b.m.SetPodLookup(broken)
		b.start(old)
		limit := reapRemoveTimeout
		t.Cleanup(func() { reapRemoveTimeout = limit })
		reapRemoveTimeout = 100 * time.Millisecond
		_, land := b.lateEngine(false)
		if _, err := b.change(old, 0.75, 300); err == nil {
			t.Fatal("the change was not given up")
		}
		reapRemoveTimeout = limit
		b.stored(now)
		cid := containerOf(b.m, b.a)
		b.m.EndTurn(b.a.ID)
		b.reap(old)
		if got := containerOf(b.m, b.a); got == "" || got != cid {
			t.Errorf("container %q was replaced by %q while the engine works on it", cid, got)
		}
		land()
		b.answered(b.a)
		b.reap(old)
		b.has("answered", now, 0.5, 256)
	})
	t.Run("the start fails and leaves the container", func(t *testing.T) {
		b, old, now := begin(t)
		b.m.SetPodLookup(broken)
		b.f.mu.Lock()
		b.f.requestHook = func(method, path string) int {
			b.f.mu.Lock()
			defer b.f.mu.Unlock()
			c := b.f.containers[PodContainerName(b.a)]
			if c == nil || (method != http.MethodDelete && path != "/containers/"+c.id+"/start") {
				return 0
			}
			c.running = true
			return http.StatusInternalServerError
		}
		b.f.mu.Unlock()
		if err := b.m.EnsurePodResources(context.Background(), old); err == nil {
			t.Fatal("the start did not fail")
		}
		b.f.mu.Lock()
		b.f.requestHook = nil
		b.f.mu.Unlock()
		b.has("left", now, 1, 512)
		b.stored(now)
		b.reap(old)
		b.has("known", now, 0.5, 256)
	})
	t.Run("the limit is gone", func(t *testing.T) {
		b, old, _ := begin(t)
		b.m.SetPodLookup(broken)
		b.start(old)
		b.start(withLimits(b.a, 0, 0)) // by a turn that knows that
		b.stored(withLimits(b.a, 0, 0))
		b.reap(old)
		b.has("what the quota leaves", b.a, 2, 1024)
	})
	t.Run("over the quota", func(t *testing.T) {
		logged := captureLog(t)
		b, old, _ := begin(t)
		b.m.SetPodLookup(broken)
		b.start(old)
		b.stored(withLimits(b.a, 3, 512))
		b.reap(old)
		b.reap(old)
		b.has("as started", b.a, 1, 512)
		if n := strings.Count(logged(), "give it its stored limits"); n != 1 {
			t.Errorf("logged %d times, want once:\n%s", n, logged())
		}
	})
	t.Run("no room at the engine", func(t *testing.T) {
		b, old, now := begin(t)
		b.m.SetPodLookup(broken)
		b.start(old)
		b.stored(now)
		for range maxOpenUpdates {
			b.m.docker.updates <- struct{}{}
		}
		endsIn(t, updateSlotWait/2, func(context.Context) { b.reap(old) })
		b.has("no room", now, 1, 512)
		for range maxOpenUpdates {
			<-b.m.docker.updates
		}
		b.reap(old)
		b.has("room", now, 0.5, 256)
	})
}

// TestOldLimitsArePutBackLater: new limits are applied and then cannot be stored, and the
// container cannot get its old ones back at that moment.
func TestOldLimitsArePutBackLater(t *testing.T) {
	broken := errors.New("the disk is full")
	// notStored changes the limits of b.a, which is busy, to 1.5 CPUs and 700 MiB. meanwhile
	// runs when the container has them.
	notStored := func(t *testing.T, b *limitsBench, meanwhile func()) {
		t.Helper()
		b.m.BeginTurn(b.a.ID)
		if _, err := b.m.ChangePodLimits(context.Background(), withLimits(b.a, 1.5, 700), func(context.Context) (model.Pod, error) {
			meanwhile()
			return model.Pod{}, broken
		}); !errors.Is(err, broken) {
			t.Fatal(err)
		}
	}
	t.Run("no room at the engine", func(t *testing.T) {
		wait := updateSlotWait
		t.Cleanup(func() { updateSlotWait = wait })
		updateSlotWait = time.Millisecond
		for _, lookup := range []bool{true, false} {
			logged := captureLog(t)
			b := newLimitsBench(t)
			if lookup {
				b.stored(b.a)
			}
			b.start(b.a)
			notStored(t, b, func() {
				for range maxOpenUpdates {
					b.m.docker.updates <- struct{}{}
				}
			})
			b.reap(b.a)
			b.has("no room", b.a, 1.5, 700)
			b.refused("beside it", b.b, "CPU quota exceeded")
			for range maxOpenUpdates {
				<-b.m.docker.updates
			}
			b.start(b.a)
			b.has("room", b.a, 1, 512)
			b.start(b.b)
			if n := strings.Count(logged(), "limits back"); n != 1 {
				t.Errorf("logged %d times, want once:\n%s", n, logged())
			}
		}
	})
	t.Run("the engine does not show the container", func(t *testing.T) {
		b := newLimitsBench(t)
		b.start(b.a)
		fails := 0
		notStored(t, b, func() {
			fails = 1 // once, so it is seen again after that
			b.f.requestHook = func(method, path string) int {
				if method == http.MethodGet && strings.HasSuffix(path, "/json") && fails > 0 {
					fails--
					return http.StatusInternalServerError
				}
				return 0
			}
		})
		if fails != 0 {
			t.Fatal("not asked")
		}
		b.reap(b.a)
		b.has("shown", b.a, 1, 512)
	})
	t.Run("refused", func(t *testing.T) {
		b := newLimitsBench(t)
		b.start(b.a)
		updates := 0
		notStored(t, b, func() {
			b.f.requestHook = func(_, path string) int {
				if strings.HasSuffix(path, "/update") {
					updates++
					return http.StatusInternalServerError
				}
				return 0
			}
		})
		b.reap(b.a)
		b.has("settled", b.a, 1.5, 700)
		if updates != 1 {
			t.Errorf("asked %d times, want once", updates)
		}
	})
	t.Run("others were to be put back before", func(t *testing.T) {
		b := newLimitsBench(t)
		b.quota = UserQuota{}
		b.a = withLimits(b.a, 0, 0)
		b.start(b.a)
		b.landsLate(b.a, 0.25, 128)
		b.reap(b.a)
		wait := updateSlotWait
		t.Cleanup(func() { updateSlotWait = wait })
		updateSlotWait = time.Millisecond
		notStored(t, b, func() {
			for range maxOpenUpdates {
				b.m.docker.updates <- struct{}{}
			}
		})
		for range maxOpenUpdates {
			<-b.m.docker.updates
		}
		b.has("not put back yet", b.a, 1.5, 700)
		b.m.EndTurn(b.a.ID)
		b.m.EndTurn(b.a.ID)
		b.start(b.a)
		b.has("what it had at first", b.a, 0, 0)
	})
	t.Run("it had none", func(t *testing.T) {
		logged := captureLog(t)
		b := newLimitsBench(t)
		b.quota = UserQuota{}
		b.a = withLimits(b.a, 0, 0)
		b.start(b.a)
		notStored(t, b, func() {})
		b.reap(b.a)
		b.reap(b.a)
		b.has("busy", b.a, 1.5, 700)
		if n := strings.Count(logged(), "until it is idle"); n != 1 {
			t.Errorf("logged %d times, want once:\n%s", n, logged())
		}
		b.m.EndTurn(b.a.ID)
		b.start(b.a)
		b.has("replaced", b.a, 0, 0)
	})
}
