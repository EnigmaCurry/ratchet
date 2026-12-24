package sandbox

import (
	"context"
	"errors"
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
			b.f.requestHook = func(_, path string) int {
				if strings.HasSuffix(path, "/update") {
					return http.StatusInternalServerError
				}
				return 0
			}
			if _, err := b.change(pod, 1, 512); !errors.Is(err, model.ErrLimitsNotApplied) {
				b.t.Fatal(err)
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
