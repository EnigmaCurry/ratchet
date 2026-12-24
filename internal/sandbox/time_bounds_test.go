package sandbox

import (
	"context"
	"fmt"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/EnigmaCurry/ratchet/internal/model"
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

// TestRemovalOfAFailedSidecarIsBounded: a firewall sidecar that did not start, or did not
// get its rules, goes in the time that removals have, although the engine does not answer,
// and also if the client left.
func TestRemovalOfAFailedSidecarIsBounded(t *testing.T) {
	shortWaits(t)
	for name, fails := range map[string]string{"start": "/start", "rules": "/exec"} {
		t.Run(name, func(t *testing.T) {
			m, f := newTestManager(t, "", nil)
			f.requestHook = func(_, path string) int {
				if strings.HasSuffix(path, fails) {
					return http.StatusInternalServerError
				}
				return 0
			}
			var asked atomic.Int32
			hang := hangingEngine(t, m, f, func(r *http.Request) bool {
				if removesContainer(r) {
					asked.Add(1)
					return true
				}
				return false
			})
			boot := func(ctx context.Context, pod model.Pod) error {
				ps := m.getPodState(podKey(pod))
				ps.mu.Lock()
				defer ps.mu.Unlock()
				_, err := m.bootFirewallSidecarLocked(ctx, ps, pod, PodNetworkName(pod), DefaultDockerRuntimeInfo(), model.PodEgressPolicy{Mode: model.EgressModeStandard}, "")
				return err
			}
			hang.Store(true)
			endsIn(t, reapRemoveTimeout+5*time.Second, func(ctx context.Context) {
				if err := boot(ctx, testPod("a")); err == nil {
					t.Error("no error")
				}
			})
			if asked.Load() == 0 {
				t.Error("its removal was not asked for")
			}
			hang.Store(false)
			pod := testPod("b")
			client, leave := context.WithCancel(context.Background())
			defer leave()
			fail := f.requestHook
			f.requestHook = func(method, path string) int {
				if status := fail(method, path); status != 0 {
					leave()
					return status
				}
				return 0
			}
			if err := boot(client, pod); err == nil {
				t.Error("no error")
			}
			f.mu.Lock()
			defer f.mu.Unlock()
			if f.containers[PodFirewallContainerName(pod)] != nil {
				t.Error("the client left, and so the sidecar stays")
			}
		})
	}
}
