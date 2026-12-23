package sandbox

import (
	"context"
	"errors"
	"math"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/EnigmaCurry/ratchet/internal/config"
	"github.com/EnigmaCurry/ratchet/internal/model"
)

// limitsBench is an owner with 2 CPUs and 1024 MiB, and two Pods that use half each.
type limitsBench struct {
	t     *testing.T
	m     *SandboxManager
	f     *fakeDocker
	quota UserQuota
	a, b  model.Pod
}

func newLimitsBench(t *testing.T) *limitsBench {
	b := &limitsBench{t: t, quota: UserQuota{MaxTotalCPUs: 2, MaxTotalMemoryMB: 1024}}
	b.m, b.f = newTestManager(t, "", nil)
	b.m.SetUserQuotaLookup(func(context.Context, string) (UserQuota, error) { return b.quota, nil })
	b.a, b.b = withLimits(testPod("a"), 1, 512), withLimits(testPod("b"), 1, 512)
	b.a.OwnerUserID, b.b.OwnerUserID = "u", "u"
	return b
}

func withLimits(pod model.Pod, cpus float64, memMB int64) model.Pod {
	pod.CPULimit, pod.MemoryLimitMB = cpus, memMB
	return pod
}

func (b *limitsBench) start(pods ...model.Pod) {
	b.t.Helper()
	for _, pod := range pods {
		if err := b.m.EnsurePodResources(context.Background(), pod); err != nil {
			b.t.Fatal(err)
		}
	}
}

// change is what a settings request does. stored says whether the limits were.
func (b *limitsBench) change(pod model.Pod, cpus float64, memMB int64) (stored bool, err error) {
	next := withLimits(pod, cpus, memMB)
	_, err = b.m.ChangePodLimits(context.Background(), next, func(context.Context) (model.Pod, error) {
		stored = true
		return next, nil
	})
	return stored, err
}

// has fails unless pod's container and its entry in the quota have these limits.
func (b *limitsBench) has(what string, pod model.Pod, cpus float64, memMB int64) {
	b.t.Helper()
	b.f.mu.Lock()
	var c fakeContainer
	if p := b.f.containers[PodContainerName(pod)]; p != nil {
		c = *p
	}
	b.f.mu.Unlock()
	if c.nanoCPUs != podNanoCPUs(cpus) || c.memory != podMemoryBytes(memMB) {
		b.t.Errorf("%s: the container has %d nano CPUs, %d bytes; want %v CPUs, %d MiB", what, c.nanoCPUs, c.memory, cpus, memMB)
	}
	b.counts(what, pod, cpus, memMB)
}

func (b *limitsBench) counts(what string, pod model.Pod, cpus float64, memMB int64) {
	b.t.Helper()
	b.m.runningMu.Lock()
	defer b.m.runningMu.Unlock()
	if u := b.m.runningPods[podKey(pod)]; u.cpus != cpus || u.memoryMB != memMB {
		b.t.Errorf("%s: counted with %v CPUs, %d MiB; want %v, %d", what, u.cpus, u.memoryMB, cpus, memMB)
	}
}

// TestLimitsOfARunningPodKeepToTheQuota: the limits of a Pod that runs cannot be
// raised past what its owner's other Pods leave, and nothing is stored then.
func TestLimitsOfARunningPodKeepToTheQuota(t *testing.T) {
	ctx := context.Background()
	b := newLimitsBench(t)
	b.start(b.a, b.b)
	for _, l := range []struct {
		cpus  float64
		memMB int64
	}{{8, 8192}, {1.5, 512}, {1, 513}, {0.5, 1024}} {
		stored, err := b.change(b.a, l.cpus, l.memMB)
		if !errors.Is(err, model.ErrUserQuotaExceeded) || stored {
			t.Errorf("%v: %v, stored %v; want ErrUserQuotaExceeded", l, err, stored)
		} else if !strings.Contains(err.Error(), "limits were not raised") {
			t.Errorf("%v: the error does not say what became of the limits: %v", l, err)
		}
		b.has("after a refusal", b.a, 1, 512)
	}
	// However larger limits came to be stored: they are not applied.
	if err := b.m.ApplyPodLimits(ctx, withLimits(b.a, 8, 8192)); !errors.Is(err, model.ErrUserQuotaExceeded) {
		t.Errorf("ApplyPodLimits: %v, want ErrUserQuotaExceeded", err)
	}
	b.start(withLimits(b.a, 8, 8192))
	b.has("used with larger limits stored", b.a, 1, 512)

	// What one Pod gives up, the other can have, until that one wants it back.
	for _, step := range []struct {
		pod     model.Pod
		cpus    float64
		memMB   int64
		refused bool
	}{{b.b, 0.5, 256, false}, {b.a, 1.5, 768, false}, {b.b, 1, 256, true}, {b.b, 0.5, 512, true}, {b.a, 1, 512, false}, {b.b, 1, 512, false}} {
		if _, err := b.change(step.pod, step.cpus, step.memMB); errors.Is(err, model.ErrUserQuotaExceeded) != step.refused {
			t.Errorf("%s to %v, %d: %v, want refused %v", step.pod.Slug, step.cpus, step.memMB, err, step.refused)
		}
		if !step.refused {
			b.has("allowed", step.pod, step.cpus, step.memMB)
		}
	}

	// A quota made smaller stops nothing that runs, nor a change to less, even if it
	// is still too much.
	b.quota = UserQuota{MaxRunningPods: 1, MaxTotalCPUs: 1, MaxTotalMemoryMB: 512}
	if _, err := b.change(b.a, 0.9, 500); err != nil {
		t.Errorf("lowering under a smaller quota: %v", err)
	}
	if _, err := b.change(b.a, 0.9, 501); !errors.Is(err, model.ErrUserQuotaExceeded) {
		t.Errorf("raising under a smaller quota: %v", err)
	}
	b.has("smaller quota", b.a, 0.9, 500)
}

// TestLimitsAreCheckedAfterARestart: Pods that a previous process started count too.
func TestLimitsAreCheckedAfterARestart(t *testing.T) {
	b := newLimitsBench(t)
	b.start(b.a, b.b)
	old := b.m
	m, err := NewManager(old.cfg)
	if err != nil {
		t.Fatal(err)
	}
	m.SetUserQuotaLookup(func(context.Context, string) (UserQuota, error) { return b.quota, nil })
	m.SetPodLister(func(context.Context) ([]model.Pod, error) { return []model.Pod{b.a, b.b}, nil })
	b.m = m
	if stored, err := b.change(b.a, 1.5, 512); !errors.Is(err, model.ErrUserQuotaExceeded) || stored {
		t.Errorf("%v, stored %v; want ErrUserQuotaExceeded", err, stored)
	}
}

// TestRaisedLimitsTakeTheirPlaceAtOnce: another start sees them from the check on, and
// not only once the engine has applied them or the Pod is used again.
func TestRaisedLimitsTakeTheirPlaceAtOnce(t *testing.T) {
	b := newLimitsBench(t)
	b.start(b.a)
	asked := 0
	b.f.requestHook = func(_, path string) int {
		if strings.HasSuffix(path, "/update") {
			asked++
			if err := b.m.EnsurePodResources(context.Background(), b.b); !errors.Is(err, model.ErrUserQuotaExceeded) {
				t.Errorf("a start during the change: %v, want ErrUserQuotaExceeded", err)
			}
		}
		return 0
	}
	if _, err := b.change(b.a, 2, 512); err != nil || asked != 1 {
		t.Fatalf("%v; the engine was asked %d times", err, asked)
	}
	b.f.requestHook = nil
	if err := b.m.EnsurePodResources(context.Background(), b.b); !errors.Is(err, model.ErrUserQuotaExceeded) {
		t.Errorf("a start after the change: %v, want ErrUserQuotaExceeded", err)
	}
}

// TestLimitsOfAStoppedPodAreCheckedAtItsStart: they are stored whatever they are.
func TestLimitsOfAStoppedPodAreCheckedAtItsStart(t *testing.T) {
	ctx := context.Background()
	b := newLimitsBench(t)
	b.start(b.b)
	if stored, err := b.change(b.a, 8, 512); err != nil || !stored {
		t.Fatalf("%v, stored %v", err, stored)
	}
	if err := b.m.EnsurePodResources(ctx, withLimits(b.a, 8, 512)); !errors.Is(err, model.ErrUserQuotaExceeded) {
		t.Errorf("start: %v, want ErrUserQuotaExceeded", err)
	}
	if _, err := b.change(b.a, 1, 512); err != nil {
		t.Error(err)
	}
	b.start(b.a)
}

// TestLimitsNotChangedCountAsTheyAre: a change that was not made, or not as asked for,
// leaves the Pod counted with what its container has or can have.
func TestLimitsNotChangedCountAsTheyAre(t *testing.T) {
	ctx := context.Background()
	fail := func(b *limitsBench, method, suffix string) {
		b.f.requestHook = func(got, path string) int {
			if got == method && strings.HasSuffix(path, suffix) {
				return http.StatusInternalServerError
			}
			return 0
		}
	}
	busy := func(b *limitsBench) { b.m.BeginTurn(b.a.ID) }

	t.Run("not stored", func(t *testing.T) {
		b := newLimitsBench(t)
		b.start(b.a)
		broken := errors.New("the disk is full")
		if _, err := b.m.ChangePodLimits(ctx, withLimits(b.a, 2, 1024), func(context.Context) (model.Pod, error) { return model.Pod{}, broken }); !errors.Is(err, broken) {
			t.Fatal(err)
		}
		b.has("not stored", b.a, 1, 512)
		b.start(b.b)
	})
	t.Run("not applied", func(t *testing.T) {
		b := newLimitsBench(t)
		b.start(b.a)
		busy(b)
		fail(b, http.MethodPost, "/update")
		if stored, err := b.change(b.a, 2, 256); err != nil || !stored {
			t.Fatalf("%v, stored %v", err, stored)
		}
		b.counts("the engine failed", b.a, 2, 512) // it can have done either
		b.f.requestHook = nil
		b.start(b.a)
		b.counts("used again", b.a, 1, 512)
	})
	t.Run("a cap cleared while it works", func(t *testing.T) {
		b := newLimitsBench(t)
		b.start(b.a, b.b)
		busy(b)
		if stored, err := b.change(b.a, 0, 256); err != nil || !stored {
			t.Fatalf("%v, stored %v", err, stored)
		}
		b.has("cleared", b.a, 1, 256)
	})
	t.Run("the engine does not say whether it runs", func(t *testing.T) {
		b := newLimitsBench(t)
		b.start(b.a, b.b)
		fail(b, http.MethodGet, "/json")
		if stored, err := b.change(b.a, 1.5, 512); !errors.Is(err, model.ErrUserQuotaExceeded) || stored {
			t.Errorf("raised: %v, stored %v", err, stored)
		}
		if stored, err := b.change(b.a, 0.5, 512); err != nil || !stored {
			t.Errorf("lowered: %v, stored %v", err, stored)
		}
		b.counts("lowered, not applied", b.a, 1, 512)
	})
	t.Run("the running Pods cannot be counted", func(t *testing.T) {
		b := newLimitsBench(t)
		b.start(b.a)
		b.m.SetPodLister(func(context.Context) ([]model.Pod, error) { return nil, errors.New("no list") })
		if stored, err := b.change(b.a, 1.5, 512); err == nil || stored {
			t.Errorf("raised: %v, stored %v", err, stored)
		}
		if _, err := b.change(b.a, 0.5, 512); err != nil {
			t.Errorf("lowered: %v", err)
		}
	})
}

// TestCPULimitsAreWholeSteps: an engine keeps CPUs in steps (Podman: 1/100000), so the
// limits are made of whole ones. Six Pods with a sixth of one CPU each fit into one, also
// when they are used, saved or started again.
func TestCPULimitsAreWholeSteps(t *testing.T) {
	ctx := context.Background()
	m, f := newTestManager(t, "", func(c *config.Config) { c.DefaultUserMaxCPUs = 1 })
	var pods []model.Pod
	for _, slug := range strings.Split("abcdef", "") {
		pod := withLimits(testPod(slug), 1.0/6, 0)
		pod.OwnerUserID = "u"
		pods = append(pods, pod)
	}
	for range 2 {
		for _, pod := range pods {
			if err := m.EnsurePodResources(ctx, pod); err != nil {
				t.Fatal(err)
			}
			if err := m.ApplyPodLimits(ctx, pod); err != nil {
				t.Fatal(err)
			}
			if nano := f.containers[PodContainerName(pod)].nanoCPUs; nano != 166_660_000 {
				t.Fatalf("the engine was sent %d nano CPUs", nano)
			}
		}
		if err := m.ResetPodVM(ctx, pods[0]); err != nil {
			t.Fatal(err)
		}
	}

	for cpus, want := range map[float64]float64{0.29: 0.29, 1.1: 1.1, 0.000001: 0.01, 0: 0, 0.05: 0.05, 2.999999: 2.99999} {
		if got := m.effectiveCPULimit(model.Pod{CPULimit: cpus}); got != want {
			t.Errorf("%v CPUs become %v, want %v", cpus, got, want)
		}
	}
	// As numbers, three tenths add up to a little more than 0.3.
	tenth, q := 0.1, UserQuota{MaxTotalCPUs: 0.3}
	if err := q.checkCPUs(tenth+tenth, tenth); err != nil {
		t.Error(err)
	}
	if q.checkCPUs(tenth+tenth, tenth+0.00001) == nil {
		t.Error("a step too much is let in")
	}
}

// TestSmallRaisesDoNotAddUp: no row of changes, each of a few steps or less than one, gets
// a Pod past the quota.
func TestSmallRaisesDoNotAddUp(t *testing.T) {
	for _, step := range []float64{0.00009, 0.000009, 0.000004} {
		b := newLimitsBench(t)
		b.start(b.a, b.b)
		cpus := 1.0
		for range 30 {
			cpus += step
			_, _ = b.change(b.a, cpus, 512)
			b.start(withLimits(b.a, cpus, 512))
		}
		b.has("after many small raises", b.a, 1, 512)
	}
}

// TestLimitsOutOfRangeAreRefused: one that overflows, as bytes or in the sum of the quota,
// is no reason to start a Pod without a limit, beside others or alone.
func TestLimitsOutOfRangeAreRefused(t *testing.T) {
	ctx := context.Background()
	for _, l := range []struct {
		cpus  float64
		memMB int64
	}{{1, math.MaxInt64}, {1, math.MaxInt64/(1024*1024) + 1}, {1, model.MaxMemoryLimitMB + 1}, {1, -1}, {1e300, 256}, {model.MaxCPULimit * 1.01, 256}, {-1, 256}} {
		b := newLimitsBench(t)
		b.start(b.b)
		sent := false
		b.f.requestHook = func(_, path string) int {
			sent = sent || path == "/containers/create" || strings.HasSuffix(path, "/update")
			return 0
		}
		if err := b.m.EnsurePodResources(ctx, withLimits(b.a, l.cpus, l.memMB)); err == nil || !strings.Contains(err.Error(), "not valid") {
			t.Errorf("start with %v: %v", l, err)
		}
		if stored, err := b.change(b.b, l.cpus, l.memMB); err == nil || stored {
			t.Errorf("change to %v: %v, stored %v", l, err, stored)
		}
		if err := b.m.ApplyPodLimits(ctx, withLimits(b.b, l.cpus, l.memMB)); err == nil {
			t.Errorf("%v was applied", l)
		}
		if sent {
			t.Errorf("%v: the engine was asked for a container", l)
		}
		b.has("out of range", b.b, 1, 512)
	}

	// Stored by an older version for a Pod that runs: it counts as all there is.
	b := newLimitsBench(t)
	x, y := withLimits(testPod("x"), 0, 1), withLimits(testPod("y"), 0, 1)
	x.OwnerUserID, y.OwnerUserID = "u", "u"
	b.start(x, y)
	b.m.recordRunningPod(withLimits(x, 0, math.MaxInt64))
	b.m.recordRunningPod(withLimits(y, 0, math.MaxInt64))
	if err := b.m.EnsurePodResources(ctx, b.a); !errors.Is(err, model.ErrUserQuotaExceeded) {
		t.Errorf("beside them: %v, want ErrUserQuotaExceeded", err)
	}
}

// TestRenamedPodLeavesNoContainer: the container has the Pod's slug in its name. The old
// one goes when that changes, also if this process has not looked at it since it started,
// and if it cannot be removed it stays counted, and goes later.
func TestRenamedPodLeavesNoContainer(t *testing.T) {
	ctx := context.Background()
	for _, tracked := range []bool{true, false} {
		for _, fails := range []bool{false, true} {
			b := newLimitsBench(t)
			b.a = withLimits(b.a, 2, 512)
			b.start(b.a)
			if !tracked {
				m, err := NewManager(b.m.cfg)
				if err != nil {
					t.Fatal(err)
				}
				m.SetUserQuotaLookup(func(context.Context, string) (UserQuota, error) { return b.quota, nil })
				m.SetPodLister(func(context.Context) ([]model.Pod, error) { return []model.Pod{b.a, b.b}, nil })
				if err := m.CountRunningPods(ctx); err != nil {
					t.Fatal(err)
				}
				b.m = m
			}
			if fails {
				b.f.requestHook = func(method, _ string) int {
					if method == http.MethodDelete {
						return http.StatusInternalServerError
					}
					return 0
				}
			}
			renamed := b.a
			renamed.Slug = "renamed"
			if _, err := b.m.ChangePodLimits(ctx, b.a, func(context.Context) (model.Pod, error) { return renamed, nil }); err != nil {
				t.Fatal(err)
			}
			if b.f.runs(b.a) != fails {
				t.Errorf("tracked %v, removal fails %v: the old container runs %v", tracked, fails, b.f.runs(b.a))
			}
			if err := b.m.EnsurePodResources(ctx, b.b); errors.Is(err, model.ErrUserQuotaExceeded) != fails {
				t.Errorf("tracked %v, removal fails %v: another start: %v", tracked, fails, err)
			}
			if fails {
				if containerOf(b.m, b.a) == "" {
					t.Errorf("tracked %v: the old container is forgotten", tracked)
				}
				b.f.requestHook = nil
				idleFor(b.m.getPodState(podKey(b.a)), 24*time.Hour)
				b.m.reapPass(ctx)
				if b.f.runs(b.a) {
					t.Errorf("tracked %v: the reaper left the old container", tracked)
				}
				continue
			}
			for name := range b.f.containers {
				if name == PodContainerName(b.a) || name == PodFirewallContainerName(b.a) {
					t.Errorf("tracked %v: %s is left", tracked, name)
				}
			}
		}
	}
}
