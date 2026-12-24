package sandbox

import (
	"context"
	"fmt"
	"net/http"
	"strings"
	"testing"
	"time"
)

// endsIn fails unless f, which waits for an engine that does not answer, ends in time. ctx
// is done only long after.
func endsIn(t *testing.T, limit time.Duration, f func(ctx context.Context)) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), limit+10*time.Second)
	defer cancel()
	began := time.Now()
	f(ctx)
	if took := time.Since(began); took > limit {
		t.Errorf("took %v, want at most %v", took, limit)
	}
}

// TestLookAtOtherPodsIsBounded: a start under a quota looks at the owner's other Pods. If
// the engine does not answer it waits once, not once for each of them.
func TestLookAtOtherPodsIsBounded(t *testing.T) {
	shortWaits(t)
	b := newLimitsBench(t)
	b.quota = UserQuota{MaxRunningPods: 100}
	const n = 10
	for i := range n {
		pod := testPod(fmt.Sprint("other", i))
		pod.OwnerUserID = "u"
		b.start(pod)
	}
	hangingEngine(t, b.m, b.f, func(r *http.Request) bool { return strings.HasPrefix(r.URL.Path, "/containers/") }).Store(true)
	endsIn(t, n/2*queryTimeout, func(ctx context.Context) { b.m.pruneStoppedPods(ctx, "u", podKey(b.a)) })
	b.m.runningMu.Lock()
	defer b.m.runningMu.Unlock()
	if len(b.m.runningPods) != n {
		t.Errorf("%d Pods are counted, want all %d", len(b.m.runningPods), n)
	}
}

func TestImageInspectionIsBounded(t *testing.T) {
	shortWaits(t)
	m, f := newTestManager(t, "", nil)
	hangingEngine(t, m, f, func(r *http.Request) bool { return strings.HasPrefix(r.URL.Path, "/images/") }).Store(true)
	endsIn(t, queryTimeout+5*time.Second, func(ctx context.Context) {
		if _, err := m.docker.InspectImage(ctx, "some/image:latest"); err == nil {
			t.Error("no error")
		}
	})
}

// TestNewVolumeIsBounded: a client that stays does not wait for ever for the volume of a new
// workspace.
func TestNewVolumeIsBounded(t *testing.T) {
	shortWaits(t)
	m, f := newTestManager(t, "", nil)
	pod := testPod("a")
	if err := m.EnsurePodResources(context.Background(), pod); err != nil {
		t.Fatal(err)
	}
	asked := make(chan struct{}, 1)
	hangingEngine(t, m, f, func(r *http.Request) bool {
		create := strings.HasSuffix(r.URL.Path, "/volumes/create")
		if create {
			asked <- struct{}{}
		}
		return create
	}).Store(true)
	endsIn(t, reapRemoveTimeout+createGrace+5*time.Second, func(ctx context.Context) {
		if err := m.RecreatePodWorkspace(ctx, pod); err == nil {
			t.Error("no error")
		}
	})
	if len(asked) == 0 {
		t.Error("the volume was not asked for")
	}
}

// TestRemovalWaitsForAMeasurementOnlyInItsTime: one that does not end keeps a removal no
// longer than its time.
func TestRemovalWaitsForAMeasurementOnlyInItsTime(t *testing.T) {
	m, _ := newTestManager(t, "", nil)
	pod := testPod("a")
	st := m.lockVolumeUsageState(pod)
	cancelled := false
	st.inflight = &volumeUsageFlight{done: make(chan struct{}), cancel: func() { cancelled = true }}
	st.mu.Unlock()
	over, end := context.WithCancel(context.Background())
	end()
	endsIn(t, volumeUsageRemovalWait/2, func(context.Context) { m.lockVolumeUsageForRemoval(over, pod)() })
	if !cancelled {
		t.Error("the measurement was not cancelled")
	}
}
