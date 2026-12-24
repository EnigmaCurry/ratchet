package sandbox

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"math"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/EnigmaCurry/ratchet/internal/config"
	"github.com/EnigmaCurry/ratchet/internal/model"
)

// refused fails unless pod cannot start for want of quota, with an error that says so, and
// nothing of it is left.
func (b *limitsBench) refused(what string, pod model.Pod, says string) {
	b.t.Helper()
	err := b.m.EnsurePodResources(context.Background(), pod)
	if !errors.Is(err, model.ErrUserQuotaExceeded) || !strings.Contains(err.Error(), says) {
		b.t.Errorf("%s: %v, want ErrUserQuotaExceeded with %q", what, err, says)
	}
	if _, ok := b.counted(pod); ok || b.f.runs(pod) {
		b.t.Errorf("%s: counted %v, runs %v", what, ok, b.f.runs(pod))
	}
}

func (b *limitsBench) reset(pods ...model.Pod) {
	b.t.Helper()
	for _, pod := range pods {
		if err := b.m.ResetPodVM(context.Background(), pod); err != nil {
			b.t.Fatal(err)
		}
	}
}

// TestPodWithoutLimitGetsWhatIsLeft: each of CPU and memory by itself. The cap is that of
// the start: it does not grow when another Pod stops.
func TestPodWithoutLimitGetsWhatIsLeft(t *testing.T) {
	for _, tc := range []struct {
		name           string
		cpus, wantCPUs float64
		memMB, wantMem int64
		laterCPUs      float64
		laterMem       int64
	}{
		{name: "no limits", wantCPUs: 1.5, wantMem: 768, laterCPUs: 2, laterMem: 1024},
		{name: "a CPU limit", cpus: 0.3, wantCPUs: 0.3, wantMem: 768, laterCPUs: 0.3, laterMem: 1024},
		{name: "a memory limit", memMB: 64, wantCPUs: 1.5, wantMem: 64, laterCPUs: 2, laterMem: 64},
	} {
		t.Run(tc.name, func(t *testing.T) {
			b := newLimitsBench(t)
			other, pod := withLimits(b.b, 0.5, 256), withLimits(b.a, tc.cpus, tc.memMB)
			b.start(other, pod)
			b.has("beside another", pod, tc.wantCPUs, tc.wantMem)
			b.reset(other)
			b.start(pod)
			b.has("when the other stopped", pod, tc.wantCPUs, tc.wantMem)
			b.reset(pod)
			b.start(pod)
			b.has("started again", pod, tc.laterCPUs, tc.laterMem)
		})
	}
}

// TestPodWithoutLimitNeedsRoom: with too little left it does not start, until another stops.
func TestPodWithoutLimitNeedsRoom(t *testing.T) {
	for _, tc := range []struct {
		cpus  float64
		memMB int64
		says  string
	}{
		{2, 256, "aggregate CPU quota"},
		{1.99001, 256, "aggregate CPU quota"},
		{1, 1024, "aggregate memory quota"},
		{1, 1024 - minQuotaMemoryMB + 1, "aggregate memory quota"},
	} {
		b := newLimitsBench(t)
		other, pod := withLimits(b.b, tc.cpus, tc.memMB), withLimits(b.a, 0, 0)
		b.start(other)
		b.refused("no room", pod, tc.says)
		b.reset(other)
		b.start(pod)
		b.has("alone", pod, 2, 1024)
		b.refused("beside one that has all", other, tc.says[:len("aggregate")])
	}
	b := newLimitsBench(t)
	other, pod := withLimits(b.b, 1.99, 1024-minQuotaMemoryMB), withLimits(b.a, 0, 0)
	b.start(other, pod)
	b.has("the least", pod, 0.01, minQuotaMemoryMB)
}

// TestPodsWithoutLimitsStartedTogether: the second asks while the engine makes the first.
func TestPodsWithoutLimitsStartedTogether(t *testing.T) {
	b := newLimitsBench(t)
	first, second := withLimits(b.a, 0, 0), withLimits(b.b, 0, 0)
	making, goOn := make(chan struct{}), make(chan struct{})
	var once sync.Once
	b.f.createHook = func(name string) int {
		if name == PodContainerName(first) {
			once.Do(func() { close(making) })
			<-goOn
		}
		return 0
	}
	done := make(chan error, 1)
	go func() { done <- b.m.EnsurePodResources(context.Background(), first) }()
	<-making
	b.refused("while the first starts", second, "aggregate CPU quota")
	close(goOn)
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	b.has("the first", first, 2, 1024)
}

// TestPodWithoutLimitWithoutQuota: only a quota caps it, and the operator's limits come
// before that.
func TestPodWithoutLimitWithoutQuota(t *testing.T) {
	b := newLimitsBench(t)
	pod := withLimits(b.a, 0, 0)
	b.quota = UserQuota{MaxRunningPods: 5}
	b.start(b.b, pod)
	b.has("no quota", pod, 0, 0)
	b.reset(pod)
	b.quota = UserQuota{MaxTotalMemoryMB: 1024}
	b.start(pod)
	b.has("a memory quota", pod, 0, 512)
	b.reset(pod)
	b.quota = UserQuota{MaxTotalCPUs: 2}
	b.start(pod)
	b.has("a CPU quota", pod, 1, 0)

	m, f := newTestManager(t, "", func(cfg *config.Config) {
		cfg.DefaultPodCPUs, cfg.MaxPodMemoryMB = 0.5, 300
		cfg.DefaultUserMaxCPUs, cfg.DefaultUserMaxMemoryMB = 2, 1024
	})
	b.m, b.f = m, f
	b.start(pod)
	b.has("the operator's limits", pod, 0.5, 300)
	if st, err := m.PodStatus(context.Background(), pod); err != nil || st.QuotaCPUCap != 0 || st.QuotaMemoryCapMB != 0 {
		t.Errorf("the operator's limits are called the quota's: %+v, %v", st, err)
	}
}

// TestQuotaThatCannotBeRead: a user whose quota is unknown is not taken for one without.
func TestQuotaThatCannotBeRead(t *testing.T) {
	b := newLimitsBench(t)
	broken := errors.New("the database is locked")
	b.m.SetUserQuotaLookup(func(context.Context, string) (UserQuota, error) { return UserQuota{}, broken })
	if err := b.m.EnsurePodResources(context.Background(), withLimits(b.a, 0, 0)); !errors.Is(err, broken) || b.f.runs(b.a) {
		t.Errorf("%v, runs %v", err, b.f.runs(b.a))
	}
}

// TestCapIsNotAboveTheEnginesCPUs: Docker refuses a container with more.
func TestCapIsNotAboveTheEnginesCPUs(t *testing.T) {
	b := newLimitsBench(t)
	b.quota.MaxTotalCPUs = 16
	b.f.infoKind, b.f.cpus = "docker", 4
	one, two := withLimits(b.a, 0, 256), withLimits(b.b, 0, 256)
	// What the first does not get is there for the second at once.
	b.f.createHook = func(name string) int {
		if name == PodContainerName(one) {
			b.f.createHook = nil
			if err := b.m.EnsurePodResources(context.Background(), two); err != nil {
				t.Errorf("while the first starts: %v", err)
			}
		}
		return 0
	}
	b.start(one)
	b.has("the first", one, 4, 256)
	b.has("the second", two, 4, 256)
	if _, err := b.change(one, 3, 256); err != nil {
		t.Fatal(err)
	}
	if _, err := b.change(withLimits(one, 3, 256), 0, 256); err != nil {
		t.Fatal(err)
	}
	b.has("limit cleared", one, 4, 256)
}

// TestCapsAfterARestart: a container counts with what it really has. One without a cap,
// from before there were caps, is left alone but takes all of the quota, until its Pod gets
// a limit or stops.
func TestCapsAfterARestart(t *testing.T) {
	ctx := context.Background()
	restart := func(b *limitsBench) {
		m := b.restartedManager()
		m.SetPodLister(func(context.Context) ([]model.Pod, error) {
			return []model.Pod{withLimits(b.a, 0, 0), b.b}, nil
		})
		b.m = m
		if err := m.CountRunningPods(ctx); err != nil {
			b.t.Fatal(err)
		}
	}
	t.Run("capped", func(t *testing.T) {
		b := newLimitsBench(t)
		pod, small := withLimits(b.a, 0, 0), withLimits(b.b, 0.5, 256)
		b.start(small, pod)
		restart(b)
		b.has("counted", pod, 1.5, 768)
		b.has("the other", small, 0.5, 256)
		b.start(pod, small)
		b.has("used", pod, 1.5, 768)
	})
	t.Run("not capped", func(t *testing.T) {
		b := newLimitsBench(t)
		pod, small := withLimits(b.a, 0, 0), withLimits(b.b, 0.5, 256)
		quota := b.quota
		b.quota = UserQuota{}
		b.start(pod)
		b.quota = quota
		restart(b)
		b.has("counted", pod, 0, 0)
		b.refused("another Pod", small, `another Pod of its owner runs without a CPU limit`)
		b.start(pod)
		b.has("used", pod, 0, 0)
		if err := b.m.ApplyPodLimits(ctx, pod); err != nil {
			t.Error(err)
		}
		b.has("other settings saved", pod, 0, 0)

		if stored, err := b.change(pod, 1.5, 0); err != nil || !stored {
			t.Errorf("a first limit: %v, stored %v", err, stored)
		}
		b.has("a CPU limit", pod, 1.5, 0)
		b.refused("another Pod", small, `another Pod of its owner runs without a memory limit`)
		b.reset(pod)
		b.start(small, pod)
		b.has("started again", pod, 1.5, 768)
	})
	t.Run("two not capped", func(t *testing.T) {
		b := newLimitsBench(t)
		one, two := withLimits(b.a, 0, 0), withLimits(b.b, 0, 0)
		quota := b.quota
		b.quota = UserQuota{}
		b.start(one, two)
		b.quota = quota
		next := withLimits(one, 1, 512)
		if _, err := b.m.ChangePodLimits(ctx, next, func(context.Context) (model.Pod, error) {
			b.counts("not done yet", one, 0, 0)
			return next, nil
		}); err != nil {
			t.Errorf("a limit where there was none: %v", err)
		}
		b.has("the first", next, 1, 512)
		for _, l := range []podCaps{{2.00001, 0}, {0, 1025}, {1, 1025}} {
			if stored, err := b.change(two, l.cpus, l.memoryMB); !errors.Is(err, model.ErrUserQuotaExceeded) || stored {
				t.Errorf("%v, more than the whole quota: %v, stored %v", l, err, stored)
			}
			b.has("refused", two, 0, 0)
		}
		if _, err := b.change(two, 1, 0); err != nil {
			t.Error(err)
		}
		b.has("the second", two, 1, 0)
	})
	t.Run("the engine does not say", func(t *testing.T) {
		b := newLimitsBench(t)
		pod, small := withLimits(b.a, 0, 0), withLimits(b.b, 0.5, 256)
		b.start(small, pod)
		b.reset(small)
		b.f.requestHook = func(method, path string) int {
			if method == http.MethodGet && strings.HasSuffix(path, "/json") && !strings.HasSuffix(path, "/containers/json") {
				return http.StatusInternalServerError
			}
			return 0
		}
		restart(b)
		b.f.requestHook = nil
		b.counts("not known", pod, 0, 0)
		b.m.reapPass(ctx)
		waitFor(t, 10*time.Second, "the reaper looks at it", func() bool { u, _ := b.counted(pod); return u.cpus == 1.5 })
		b.has("looked at", pod, 1.5, 768)
	})
}

// TestLimitsOfARunningPodWithoutThem: its cap is changed, never removed.
func TestLimitsOfARunningPodWithoutThem(t *testing.T) {
	ctx := context.Background()
	start := func(t *testing.T, cpus float64, memMB int64) (*limitsBench, model.Pod, model.Pod) {
		b := newLimitsBench(t)
		pod, other := withLimits(b.a, cpus, memMB), withLimits(b.b, 0.5, 256)
		b.start(other, pod)
		return b, pod, other
	}
	t.Run("other settings", func(t *testing.T) {
		b, pod, other := start(t, 0, 0)
		b.reset(other)
		if err := b.m.ApplyPodLimits(ctx, pod); err != nil {
			t.Error(err)
		}
		b.has("applied again", pod, 1.5, 768)
		if _, err := b.change(pod, 0, 512); err != nil {
			t.Error(err)
		}
		b.has("a memory limit", pod, 1.5, 512)
		b.start(withLimits(b.b, 0.5, 512))
	})
	t.Run("limits", func(t *testing.T) {
		b, pod, other := start(t, 0, 0)
		if stored, err := b.change(pod, 1.6, 0); !errors.Is(err, model.ErrUserQuotaExceeded) || stored {
			t.Errorf("more than its cap: %v, stored %v", err, stored)
		}
		b.has("refused", pod, 1.5, 768)
		// The settings are as before too: without limits, so the cap does not grow.
		b.reset(other)
		if err := b.m.ApplyPodLimits(ctx, pod); err != nil {
			t.Error(err)
		}
		b.has("applied again", pod, 1.5, 768)
		if _, err := b.change(pod, 2, 0); err != nil {
			t.Errorf("what the other left: %v", err)
		}
		b.has("raised", pod, 2, 768)
	})
	t.Run("not stored", func(t *testing.T) {
		b, pod, other := start(t, 0, 0)
		broken := errors.New("the disk is full")
		if _, err := b.m.ChangePodLimits(ctx, withLimits(pod, 1, 512), func(context.Context) (model.Pod, error) { return model.Pod{}, broken }); !errors.Is(err, broken) {
			t.Error(err)
		}
		b.has("not stored", pod, 1.5, 768)
		b.reset(other)
		if err := b.m.ApplyPodLimits(ctx, pod); err != nil {
			t.Error(err)
		}
		b.has("applied again", pod, 1.5, 768)
	})
	t.Run("cleared", func(t *testing.T) {
		b, pod, other := start(t, 0.5, 256)
		if _, err := b.change(pod, 0, 0); err != nil {
			t.Error(err)
		}
		b.has("cleared", pod, 1.5, 768)
		b.refused("a third", withLimits(testPodOf("c", "u"), 0.01, 8), "aggregate CPU quota")
		b.reset(other)
		if _, err := b.change(pod, 0, 0); err != nil {
			t.Error(err)
		}
		b.has("cleared again", pod, 1.5, 768)
	})
	t.Run("cleared under a smaller quota", func(t *testing.T) {
		b, pod, _ := start(t, 1, 512)
		b.quota = UserQuota{MaxTotalCPUs: 1, MaxTotalMemoryMB: 512}
		if _, err := b.change(pod, 0, 0); err != nil {
			t.Error(err)
		}
		b.has("cleared", pod, 1, 512)
	})
	t.Run("cleared while another starts", func(t *testing.T) {
		b := newLimitsBench(t)
		pod, other := withLimits(b.a, 0.5, 256), withLimits(b.b, 1, 512)
		b.start(pod)
		making, goOn := make(chan struct{}), make(chan struct{})
		var once sync.Once
		b.f.createHook = func(name string) int {
			if name == PodContainerName(other) {
				once.Do(func() { close(making) })
				<-goOn
			}
			return 0
		}
		done := make(chan error, 1)
		go func() { done <- b.m.EnsurePodResources(ctx, other) }()
		<-making
		if _, err := b.change(pod, 0, 0); err != nil {
			t.Error(err)
		}
		close(goOn)
		if err := <-done; err != nil {
			t.Error(err)
		}
		b.has("cleared", pod, 1, 512)
		b.has("the other", other, 1, 512)
	})
	t.Run("the running Pods cannot be counted", func(t *testing.T) {
		b, pod, _ := start(t, 1, 0)
		b.m.SetPodLister(func(context.Context) ([]model.Pod, error) { return nil, errors.New("no list") })
		if stored, err := b.change(pod, 0, 0); err == nil || stored {
			t.Errorf("cleared: %v, stored %v", err, stored)
		}
		if _, err := b.change(pod, 0.5, 0); err != nil {
			t.Errorf("lowered: %v", err)
		}
		b.has("lowered", pod, 0.5, 768)
	})
}

func testPodOf(slug, owner string) model.Pod {
	pod := testPod(slug)
	pod.OwnerUserID = owner
	return pod
}

// TestStatusShowsTheCaps: what the container has, and whether that is because of the quota.
func TestStatusShowsTheCaps(t *testing.T) {
	ctx := context.Background()
	b := newLimitsBench(t)
	pod := withLimits(b.a, 0, 256)
	status := func(what string, cpus float64, memMB int64, byQuotaCPUs float64, byQuotaMem int64) {
		t.Helper()
		st, err := b.m.PodStatus(ctx, pod)
		if err != nil || st.CPULimit != cpus || st.MemoryLimitMB != memMB || st.QuotaCPUCap != byQuotaCPUs || st.QuotaMemoryCapMB != byQuotaMem {
			t.Errorf("%s: %v CPUs, %d MiB, by quota %v, %d (%v)", what, st.CPULimit, st.MemoryLimitMB, st.QuotaCPUCap, st.QuotaMemoryCapMB, err)
		}
	}
	status("stopped", 0, 256, 0, 0)
	b.start(b.b, pod)
	status("runs", 1, 256, 1, 0)
	if _, err := b.change(pod, 0, 0); err != nil {
		t.Fatal(err)
	}
	pod.MemoryLimitMB = 0
	status("memory limit cleared", 1, 512, 1, 512)
	if top, err := b.m.PodTop(ctx, pod); err != nil || top.CPULimit != 1 || top.QuotaMemoryCapMB != 512 {
		t.Errorf("top: %+v, %v", top, err)
	}
	if nano := b.m.cryptHelperConfig(b.m.RuntimeInfo(ctx), pod, "x").HostConfig.NanoCPUs; nano != podNanoCPUs(1) {
		t.Errorf("a crypt helper beside it would get %d nano CPUs", nano)
	}
	b.quota = UserQuota{} // the caps stay until the Pod stops, but no quota asks for them
	status("quota removed", 1, 512, 0, 0)
	b.reset(pod)
	status("reset", 0, 0, 0, 0)
}

// TestSmallestMemoryLimitIsOne: a container made outside can have less than 1 MiB.
func TestSmallestMemoryLimitIsOne(t *testing.T) {
	insp := &ContainerInspect{}
	if caps := containerCaps(insp); caps != (podCaps{}) {
		t.Errorf("no limits count as %+v", caps)
	}
	insp.HostConfig.Memory, insp.HostConfig.NanoCPUs = 4096, 1
	if caps := containerCaps(insp); caps != (podCaps{0.01, 1}) {
		t.Errorf("4096 bytes and a nano CPU count as %+v, want the least there is", caps)
	}
}

// TestOperatorMaximumBoundsTheCap: a Pod without a limit gets the smaller of the maximum
// and what is left. Only a limit, its own or the operator's default, must fit whole.
func TestOperatorMaximumBoundsTheCap(t *testing.T) {
	ctx := context.Background()
	bench := func(t *testing.T, mod func(*config.Config)) *limitsBench {
		b := newLimitsBench(t)
		b.m, b.f = newTestManager(t, "", mod)
		b.m.SetUserQuotaLookup(func(context.Context, string) (UserQuota, error) { return b.quota, nil })
		return b
	}
	maximum := func(cpus float64, memMB int64) func(*config.Config) {
		return func(cfg *config.Config) { cfg.MaxPodCPUs, cfg.MaxPodMemoryMB = cpus, memMB }
	}
	byQuota := func(b *limitsBench, pod model.Pod, cpus float64, memMB int64) {
		b.t.Helper()
		st, err := b.m.PodStatus(ctx, pod)
		if err != nil || st.QuotaCPUCap != cpus || st.QuotaMemoryCapMB != memMB {
			b.t.Errorf("shown as the quota's: %v CPUs, %d MiB (%v), want %v, %d", st.QuotaCPUCap, st.QuotaMemoryCapMB, err, cpus, memMB)
		}
	}
	t.Run("above the quota", func(t *testing.T) {
		b := bench(t, maximum(4, 4096))
		pod := withLimits(b.a, 0, 0)
		b.start(pod)
		b.has("alone", pod, 2, 1024)
		byQuota(b, pod, 2, 1024)
	})
	t.Run("part of the quota", func(t *testing.T) {
		b := bench(t, maximum(1.5, 768))
		one, two := withLimits(b.a, 0, 0), withLimits(b.b, 0, 0)
		b.start(one, two)
		b.has("the first", one, 1.5, 768)
		byQuota(b, one, 0, 0)
		b.has("the second", two, 0.5, 256)
		byQuota(b, two, 0.5, 256)
		if _, err := b.change(withLimits(one, 0, 0), 1, 512); err != nil {
			t.Error(err)
		}
		if _, err := b.change(withLimits(one, 1, 512), 0, 0); err != nil {
			t.Error(err)
		}
		b.has("limits cleared", one, 1.5, 768)
		b.reset(two)
		b.start(withLimits(two, 0.5, 128))
		if err := b.m.ApplyPodLimits(ctx, one); err != nil {
			t.Error(err)
		}
		b.has("applied again", one, 1.5, 768)
	})
	t.Run("without a quota", func(t *testing.T) {
		b := bench(t, maximum(1.5, 768))
		b.quota = UserQuota{}
		pod := withLimits(b.a, 0, 0)
		b.start(pod)
		b.has("started", pod, 1.5, 768)
		byQuota(b, pod, 0, 0)
	})
	t.Run("set while a Pod runs without a cap", func(t *testing.T) {
		b := bench(t, nil)
		pod := withLimits(b.a, 0, 0)
		b.quota = UserQuota{}
		b.start(pod)
		b.quota = UserQuota{MaxTotalCPUs: 2, MaxTotalMemoryMB: 1024}
		b.m.cfg.MaxPodCPUs, b.m.cfg.MaxPodMemoryMB = 1.5, 768
		if err := b.m.ApplyPodLimits(ctx, pod); err != nil {
			t.Error(err)
		}
		b.has("applied", pod, 1.5, 768)
	})
	t.Run("the operator's default", func(t *testing.T) {
		b := bench(t, func(cfg *config.Config) { cfg.DefaultPodCPUs, cfg.DefaultPodMemoryMB, cfg.MaxPodCPUs = 1.5, 512, 1.8 })
		one, two := withLimits(b.a, 0, 0), withLimits(b.b, 0, 0)
		b.start(one)
		b.has("the first", one, 1.5, 512)
		b.refused("the second", two, "aggregate CPU quota exceeded")
	})
}

// TestNoCapIsLostOnTheWayToTheEngine: whatever the quota, each container made for its user
// has a CPU and a memory limit in the request, and those it is counted with.
func TestNoCapIsLostOnTheWayToTheEngine(t *testing.T) {
	ctx := context.Background()
	if got := podMemoryBytes(math.MaxInt64); got != model.MaxMemoryLimitMB<<20 { // an operator's maximum
		t.Errorf("the highest limit is %d bytes", got)
	}
	for _, quota := range []UserQuota{
		{MaxTotalCPUs: 0.01, MaxTotalMemoryMB: minQuotaMemoryMB},
		{MaxTotalCPUs: 2, MaxTotalMemoryMB: 1024},
		{MaxTotalCPUs: 1e9, MaxTotalMemoryMB: model.MaxMemoryLimitMB + 1},
		{MaxTotalCPUs: 1e300, MaxTotalMemoryMB: 1 << 42},
		{MaxTotalCPUs: math.Inf(1), MaxTotalMemoryMB: 1 << 43},
		{MaxTotalCPUs: math.MaxFloat64, MaxTotalMemoryMB: 1 << 44},
		{MaxTotalCPUs: math.MaxFloat64, MaxTotalMemoryMB: math.MaxInt64},
	} {
		for _, maxMemMB := range []int64{0, 512, math.MaxInt64} {
			b := newLimitsBench(t)
			b.m, b.f = newTestManager(t, "", func(cfg *config.Config) { cfg.MaxPodMemoryMB = maxMemMB })
			b.quota = quota
			b.m.SetUserQuotaLookup(func(context.Context, string) (UserQuota, error) { return b.quota, nil })
			made := 0
			front := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				raw, _ := io.ReadAll(r.Body)
				r.Body = io.NopCloser(bytes.NewReader(raw))
				var limits struct{ Memory, MemorySwap, NanoCpus int64 }
				create := r.URL.Path == "/containers/create" && strings.HasPrefix(r.URL.Query().Get("name"), "ratchet-pod-")
				if create {
					made++
					body := struct{ HostConfig any }{&limits}
					_ = json.Unmarshal(raw, &body)
				} else if strings.HasSuffix(r.URL.Path, "/update") {
					_ = json.Unmarshal(raw, &limits)
				}
				if (create && (limits.Memory <= 0 || limits.NanoCpus <= 0)) || limits.Memory < 0 || limits.NanoCpus < 0 || limits.MemorySwap < limits.Memory {
					t.Errorf("quota %v, maximum %d: the engine is sent %+v by %s", quota, maxMemMB, limits, r.URL.Path)
				}
				b.f.ServeHTTP(w, r)
			}))
			dc, err := NewDockerClient(front.URL)
			if err != nil {
				t.Fatal(err)
			}
			b.m.docker = dc
			counted := func(what string) {
				t.Helper()
				b.f.mu.Lock()
				c := *b.f.containers[PodContainerName(b.a)]
				b.f.mu.Unlock()
				if u, _ := b.counted(b.a); u.cpus <= 0 || u.memoryMB <= 0 || podNanoCPUs(u.cpus) != c.nanoCPUs || u.memoryMB != c.memory>>20 {
					t.Errorf("quota %v, maximum %d, %s: counted %+v, has %d nano CPUs, %d bytes", quota, maxMemMB, what, u.podCaps, c.nanoCPUs, c.memory)
				}
			}
			pod := withLimits(b.a, 0, 0)
			b.start(pod)
			counted("started")
			if _, err := b.change(pod, 0.01, 64); err != nil {
				t.Error(err)
			}
			if _, err := b.change(withLimits(pod, 0.01, 64), 0, 0); err != nil {
				t.Error(err)
			}
			counted("limits cleared")
			if err := b.m.ApplyPodLimits(ctx, pod); err != nil {
				t.Error(err)
			}
			counted("applied again")
			if made != 1 {
				t.Errorf("made %d containers", made)
			}
			front.Close()
		}
	}
}

// TestOperatorLimitsOutOfRange: whatever the operator writes, a Pod without limits starts,
// and the engine is sent what is counted.
func TestOperatorLimitsOutOfRange(t *testing.T) {
	for _, key := range []string{"RATCHET_POD_MAX", "RATCHET_POD_DEFAULT"} {
		for _, value := range []string{"9999999999", "9223372036854775807", "99999999999999999999"} {
			for _, k := range []string{"RATCHET_POD_MAX", "RATCHET_POD_DEFAULT"} {
				t.Setenv(k+"_CPUS", "")
				t.Setenv(k+"_MEMORY_MB", "")
			}
			t.Setenv(key+"_CPUS", value)
			t.Setenv(key+"_MEMORY_MB", value)
			env := config.FromEnv()
			b := newLimitsBench(t)
			b.m, b.f = newTestManager(t, "", func(cfg *config.Config) {
				cfg.MaxPodCPUs, cfg.MaxPodMemoryMB, cfg.DefaultPodCPUs, cfg.DefaultPodMemoryMB = env.MaxPodCPUs, env.MaxPodMemoryMB, env.DefaultPodCPUs, env.DefaultPodMemoryMB
			})
			pod := withLimits(b.a, 0, 0)
			if err := b.m.EnsurePodResources(context.Background(), pod); err != nil {
				t.Errorf("%s_*=%s: %v", key, value, err)
				continue
			}
			b.has(key+"_*="+value, pod, localHost.cpus, localHost.memoryMB)
		}
	}
}

// TestCapIsNotAboveTheEnginesMemory: a quota above the memory of the host, such as a large
// number that means no limit, is not used up by the first Pod without a limit.
func TestCapIsNotAboveTheEnginesMemory(t *testing.T) {
	ctx := context.Background()
	const host = 16 * 1024 // MiB
	for _, tc := range []struct {
		name             string
		quota, max       int64
		infoKind         string // "": the engine does not say, and Ratchet's own host counts; "negative": nor is that a size
		wantOne, wantTwo int64  // 0: refused
	}{
		{"64 TiB", model.MaxMemoryLimitMB, 0, "docker", host, host},
		{"64 TiB, no info", model.MaxMemoryLimitMB, 0, "", host, host},
		{"64 TiB, negative info", model.MaxMemoryLimitMB, 0, "negative", host, host},
		{"below the host's, negative info", 1024, 0, "negative", 1024, 0},
		{"stored out of range", math.MaxInt64, 0, "docker", host, host},
		{"the host's and more", host + 1024, 0, "docker", host, 1024},
		{"the host's and too little", host + minQuotaMemoryMB - 1, 0, "docker", host, 0},
		{"the host's", host, 0, "docker", host, 0},
		{"below the host's", 1024, 0, "docker", 1024, 0},
		{"below the host's, no info", 1024, 0, "", 1024, 0},
		{"a maximum below the host's", model.MaxMemoryLimitMB, 512, "docker", 512, 512},
		{"a maximum above the host's", model.MaxMemoryLimitMB, 2 * host, "docker", host, host},
	} {
		t.Run(tc.name, func(t *testing.T) {
			b := newLimitsBench(t)
			b.m, b.f = newTestManager(t, "", func(cfg *config.Config) { cfg.MaxPodMemoryMB = tc.max })
			b.quota = UserQuota{MaxTotalMemoryMB: tc.quota}
			b.m.SetUserQuotaLookup(func(context.Context, string) (UserQuota, error) { return b.quota, nil })
			b.f.infoKind, b.f.memTotal = tc.infoKind, host<<20+4096
			if tc.infoKind == "negative" {
				b.f.infoKind, b.f.memTotal = "docker", -(2*host)<<20
			}
			if tc.infoKind != "docker" {
				local := localHost
				t.Cleanup(func() { localHost = local })
				localHost.memoryMB = host
			}
			one, two := withLimits(b.a, 1, 0), withLimits(b.b, 1, 0)
			b.start(one)
			b.has("the first", one, 1, tc.wantOne)
			if tc.wantTwo == 0 {
				b.refused("the second", two, "aggregate memory quota")
			} else {
				b.start(two)
				b.has("the second", two, 1, tc.wantTwo)
			}
			byQuota := tc.wantOne
			if tc.max > 0 {
				byQuota = 0 // here it is the maximum, at most the host's
			}
			if st, err := b.m.PodStatus(ctx, one); err != nil || st.QuotaMemoryCapMB != byQuota || st.MemoryLimitMB != tc.wantOne {
				t.Errorf("status %+v, %v; want a cap of %d MiB, %d for the quota", st, err, tc.wantOne, byQuota)
			}
			// A restart counts what the container has.
			b.m = b.restartedManager()
			if err := b.m.CountRunningPods(ctx); err != nil {
				t.Fatal(err)
			}
			b.has("after a restart", one, 1, tc.wantOne)
			// Clearing a limit makes the cap anew.
			if _, err := b.change(one, 1, 256); err != nil {
				t.Fatal(err)
			}
			if _, err := b.change(withLimits(one, 1, 256), 1, 0); err != nil {
				t.Fatal(err)
			}
			b.has("limit cleared", one, 1, tc.wantOne)
		})
	}
}

// TestSwapFollowsTheHostsMemory: it is twice the memory, as with any limit.
func TestSwapFollowsTheHostsMemory(t *testing.T) {
	b := newLimitsBench(t)
	b.quota.MaxTotalMemoryMB = model.MaxMemoryLimitMB
	b.f.infoKind, b.f.memTotal = "docker", 16<<30
	var sent struct {
		HostConfig struct{ Memory, MemorySwap int64 }
	}
	front := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/containers/create" && r.URL.Query().Get("name") == PodContainerName(b.a) {
			raw, _ := io.ReadAll(r.Body)
			r.Body = io.NopCloser(bytes.NewReader(raw))
			_ = json.Unmarshal(raw, &sent)
		}
		b.f.ServeHTTP(w, r)
	}))
	t.Cleanup(front.Close)
	dc, err := NewDockerClient(front.URL)
	if err != nil {
		t.Fatal(err)
	}
	b.m.docker = dc
	b.start(withLimits(b.a, 1, 0))
	if sent.HostConfig.Memory != 16<<30 || sent.HostConfig.MemorySwap != 32<<30 {
		t.Errorf("sent %+v", sent)
	}
}

// TestLocalMemory: what cannot be read bounds nothing, but is still a cap.
func TestLocalMemory(t *testing.T) {
	path := filepath.Join(t.TempDir(), "meminfo")
	if got := localMemoryMB(path); got != model.MaxMemoryLimitMB {
		t.Errorf("no file: %d MiB", got)
	}
	for text, want := range map[string]int64{
		"MemTotal:       16384000 kB\nMemFree:         1024 kB\n": 16000,
		"MemFree: 2048 kB\nMemTotal: 4096 kB\n":                   4,
		"MemTotal: 9223372036854775807 kB\n":                      model.MaxMemoryLimitMB,
		"MemTotal: 0 kB\n":                                        model.MaxMemoryLimitMB,
		"MemTotal: many\n":                                        model.MaxMemoryLimitMB,
		"":                                                        model.MaxMemoryLimitMB,
	} {
		if err := os.WriteFile(path, []byte(text), 0o600); err != nil {
			t.Fatal(err)
		}
		if got := localMemoryMB(path); got != want {
			t.Errorf("%q: %d MiB, want %d", text, got, want)
		}
	}
}
