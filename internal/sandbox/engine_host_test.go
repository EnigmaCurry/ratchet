package sandbox

import (
	"context"
	"errors"
	"fmt"
	"math"
	"strings"
	"testing"

	"github.com/EnigmaCurry/ratchet/internal/config"
	"github.com/EnigmaCurry/ratchet/internal/model"
)

// hostBench is a bench without a quota whose engine has a host with 8 CPUs and 16 GiB.
func hostBench(t *testing.T, mod func(*config.Config)) *limitsBench {
	b := newLimitsBench(t)
	b.quota = UserQuota{}
	b.m, b.f = newTestManager(t, "", mod)
	b.m.SetUserQuotaLookup(func(context.Context, string) (UserQuota, error) { return b.quota, nil })
	b.f.infoKind, b.f.cpus, b.f.memTotal = "docker", 8, 16<<30
	return b
}

// TestOperatorLimitsAboveTheHost: the operator's maximum and default for a Pod count as at
// most what the engine's host has. A larger number would keep Docker from making the
// container. A limit of the Pod's own is lowered to the operator's maximum only.
func TestOperatorLimitsAboveTheHost(t *testing.T) {
	const max, def = "RATCHET_POD_MAX_CPUS=64 is above the 8 CPUs", "RATCHET_POD_DEFAULT_CPUS=32 is above the 8 CPUs"
	const maxMem, defMem = "RATCHET_POD_MAX_MEMORY_MB=65536 is above the 16384 MiB", "RATCHET_POD_DEFAULT_MEMORY_MB=32768 is above the 16384 MiB"
	for name, tc := range map[string]struct {
		max, def, quota, own, want podCaps
		silent                     bool // the engine does not say what its host has
		warns                      []string
	}{
		"maximum":                     {max: podCaps{64, 65536}, want: podCaps{8, 16384}, warns: []string{max, maxMem}},
		"maximum and default":         {max: podCaps{64, 65536}, def: podCaps{32, 32768}, want: podCaps{8, 16384}, warns: []string{max, maxMem, def, defMem}},
		"default":                     {def: podCaps{32, 32768}, want: podCaps{8, 16384}, warns: []string{def, defMem}},
		"with a quota":                {max: podCaps{64, 65536}, quota: podCaps{100, 100000}, want: podCaps{8, 16384}, warns: []string{max, maxMem}},
		"default and a quota":         {def: podCaps{32, 32768}, quota: podCaps{8, 16384}, want: podCaps{8, 16384}, warns: []string{def, defMem}},
		"what the host has":           {max: podCaps{8, 16384}, def: podCaps{8, 16384}, want: podCaps{8, 16384}},
		"below":                       {max: podCaps{4, 8192}, def: podCaps{2, 1024}, want: podCaps{2, 1024}},
		"none":                        {want: podCaps{0, 0}},
		"own limits":                  {max: podCaps{64, 65536}, own: podCaps{4, 20000}, want: podCaps{4, 20000}, warns: []string{max, maxMem}},
		"own limits over the maximum": {max: podCaps{64, 65536}, own: podCaps{4, 70000}, want: podCaps{4, 65536}, warns: []string{max, maxMem}},
		"the engine does not say":     {max: podCaps{100, 0}, silent: true, want: podCaps{64, 0}, warns: []string{"RATCHET_POD_MAX_CPUS=100 is above the 64 CPUs"}},
	} {
		t.Run(name, func(t *testing.T) {
			logged := captureLog(t)
			b := hostBench(t, func(cfg *config.Config) {
				cfg.MaxPodCPUs, cfg.MaxPodMemoryMB, cfg.DefaultPodCPUs, cfg.DefaultPodMemoryMB = tc.max.cpus, tc.max.memoryMB, tc.def.cpus, tc.def.memoryMB
			})
			b.quota = UserQuota{MaxTotalCPUs: tc.quota.cpus, MaxTotalMemoryMB: tc.quota.memoryMB}
			if tc.silent {
				b.f.infoKind, b.f.cpus = "", 0
			}
			pod := withLimits(b.a, tc.own.cpus, tc.own.memoryMB)
			b.start(pod)
			b.has("started", pod, tc.want.cpus, tc.want.memoryMB)
			nobodys := withLimits(testPod("nobodys"), tc.own.cpus, tc.own.memoryMB)
			b.start(nobodys)
			b.has("without an owner", nobodys, tc.want.cpus, tc.want.memoryMB)
			if err := b.m.ApplyPodLimits(context.Background(), pod); err != nil {
				t.Error(err)
			}
			b.has("applied", pod, tc.want.cpus, tc.want.memoryMB)
			if n := strings.Count(logged(), "of the container host and counts as that"); n != len(tc.warns) {
				t.Errorf("%d warnings, want %d:\n%s", n, len(tc.warns), logged())
			}
			for _, want := range tc.warns {
				if !strings.Contains(logged(), want) {
					t.Errorf("no warning %q:\n%s", want, logged())
				}
			}
		})
	}
}

// TestOwnLimitAboveTheHost: the refusal says how many CPUs there are, not what Docker
// calls it, and new limits that no container can have do not cost the running one.
func TestOwnLimitAboveTheHost(t *testing.T) {
	const says = "limit of 16 CPUs is more than the 8 of the container host; set a lower one"
	check := func(what string, err error) {
		t.Helper()
		if err == nil || !strings.Contains(err.Error(), says) || strings.Contains(err.Error(), "docker:") || strings.Contains(err.Error(), "try again") {
			t.Errorf("%s: %v, want %q", what, err, says)
		}
	}
	for name, engine := range map[string]func(f *fakeDocker){
		"asked before":              func(f *fakeDocker) { f.cpuRefusal = "in other words" },
		"known by its refusal":      func(f *fakeDocker) { f.versionKind = "none" }, // it could be Podman
		"known by its refusal only": func(f *fakeDocker) { f.infoKind = "" },
	} {
		for _, busy := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s, busy %v", name, busy), func(t *testing.T) {
				b := hostBench(t, nil)
				engine(b.f)
				check("start", b.m.EnsurePodResources(context.Background(), withLimits(b.a, 16, 512)))
				b.start(b.a)
				if busy {
					b.m.BeginTurn(b.a.ID)
				}
				stored, err := b.change(b.a, 16, 512)
				check("change", err)
				if !errors.Is(err, model.ErrLimitsNotApplied) || stored {
					t.Errorf("%v, stored %v; want ErrLimitsNotApplied", err, stored)
				}
				b.has("as before", b.a, 1, 512)
				if stored, err := b.change(b.a, 8, 512); err != nil || !stored {
					t.Errorf("as many as there are: %v, stored %v", err, stored)
				}
			})
		}
	}
	other := &DockerError{Status: 400, Message: "invalid CPU set"}
	if err := asHostCPUsError(other, 16); err != error(other) {
		t.Errorf("another refusal became %v", err)
	}
}

// TestOwnLimitAboveTheHostAndTheMaximum: whether it is also above the operator's maximum
// makes no difference to a limit that the host cannot give.
func TestOwnLimitAboveTheHostAndTheMaximum(t *testing.T) {
	for _, kind := range []string{"docker", "docker, known by its refusal", "podman"} {
		for _, own := range []float64{8, 9, 64, 65, 100} {
			t.Run(fmt.Sprint(kind, own), func(t *testing.T) {
				b := hostBench(t, func(cfg *config.Config) { cfg.MaxPodCPUs = 64 })
				b.f.infoKind, b.f.versionKind = kind, kind
				if strings.Contains(kind, "refusal") {
					b.f.infoKind, b.f.versionKind = "docker", "none"
				}
				pod, has := withLimits(b.a, own, 512), min(own, 64)
				err := b.m.EnsurePodResources(context.Background(), pod)
				if kind == "podman" || own <= 8 {
					if err != nil {
						t.Fatal(err)
					}
					b.has("started", pod, has, 512)
					return
				}
				says := fmt.Sprintf("limit of %v CPUs is more than the 8 of the container host", own) // not the maximum
				if err == nil || !strings.Contains(err.Error(), says) {
					t.Errorf("start: %v, want %q", err, says)
				}
				b.start(b.a)
				b.m.BeginTurn(b.a.ID)
				if err := b.m.ApplyPodLimits(context.Background(), pod); err == nil || !strings.Contains(err.Error(), says) {
					t.Errorf("stored while it runs: %v, want %q", err, says)
				}
				b.has("as before", b.a, 1, 512)
			})
		}
	}
}

// TestOwnLimitTheEngineTakes: Podman takes more CPUs than there are, and a host can have got
// more since the engine was asked.
func TestOwnLimitTheEngineTakes(t *testing.T) {
	for name, engine := range map[string]func(f *fakeDocker){
		"Podman":                      func(f *fakeDocker) { f.infoKind, f.versionKind = "podman", "podman" },
		"Podman behind a proxy":       func(f *fakeDocker) { f.infoKind, f.versionKind = "podman-stripped", "podman-components" },
		"Podman that does not say so": func(f *fakeDocker) { f.infoKind, f.versionKind = "podman-stripped", "none" },
		"a larger host": func(f *fakeDocker) {
			f.mu.Lock()
			defer f.mu.Unlock()
			f.cpus = 32
		},
		"a host that is now as large": func(f *fakeDocker) {
			f.mu.Lock()
			defer f.mu.Unlock()
			f.cpus = 16
		},
	} {
		t.Run(name, func(t *testing.T) {
			b := hostBench(t, nil)
			if !strings.HasPrefix(name, "a ") {
				engine(b.f)
			}
			b.start(b.a)
			engine(b.f)
			if stored, err := b.change(b.a, 16, 512); err != nil || !stored {
				t.Errorf("%v, stored %v", err, stored)
			}
			b.has("changed", b.a, 16, 512)
			other := withLimits(b.b, 16, 512)
			b.start(other)
			b.has("started", other, 16, 512)
		})
	}
}

// TestAFailedProbeLowersNoCap: what the engine once said of its host counts until it says
// something else. Ratchet's own host stands for it only until then.
func TestAFailedProbeLowersNoCap(t *testing.T) {
	local := localHost
	t.Cleanup(func() { localHost = local })
	localHost = podCaps{2, 1024}
	b := hostBench(t, nil)
	b.quota = UserQuota{MaxTotalCPUs: 100, MaxTotalMemoryMB: 100000}
	pod := withLimits(b.a, 0, 0)
	engine := func(kind string, cpus int, memory int64) {
		b.f.mu.Lock()
		b.f.infoKind, b.f.cpus, b.f.memTotal = kind, cpus, memory
		b.f.mu.Unlock()
		b.m.rtMu.Lock()
		b.m.rtCached = false
		b.m.rtMu.Unlock()
	}
	startsWith := func(what string, cpus float64, memMB int64) {
		t.Helper()
		b.reset(pod)
		b.start(pod)
		b.has(what, pod, cpus, memMB)
	}
	engine("", 8, 16<<30)
	startsWith("it never said", 2, 1024)
	engine("docker", 8, 16<<30)
	startsWith("it says", 8, 16*1024)
	engine("", 8, 16<<30)
	startsWith("it fails", 8, 16*1024)
	// A limit that is set and cleared again makes the cap anew.
	if _, err := b.change(pod, 1, 512); err != nil {
		t.Fatal(err)
	}
	if _, err := b.change(withLimits(pod, 1, 512), 0, 0); err != nil {
		t.Fatal(err)
	}
	b.has("cleared while it fails", pod, 8, 16*1024)
	engine("docker", 4, 0)
	startsWith("it leaves out the memory", 4, 16*1024)
	engine("docker", 0, 8<<30)
	startsWith("it leaves out the CPUs", 4, 8*1024)
	engine("docker", 0, -5)
	startsWith("a negative memory", 4, 8*1024)
}

// TestHostWithTooLittleMemory: the least a Pod needs must be there, too, and it is not the
// quota that is to blame.
func TestHostWithTooLittleMemory(t *testing.T) {
	for _, quotaMB := range []int64{1024, model.MaxMemoryLimitMB} {
		b := hostBench(t, nil)
		b.quota = UserQuota{MaxTotalMemoryMB: quotaMB}
		b.f.memTotal = (minQuotaMemoryMB - 1) << 20
		b.refused("a host with less", withLimits(b.a, 1, 0), "the container host has too little memory for a Pod without a memory limit (127 MiB, it needs 128): set a memory limit")
		b.start(b.a)
		b.has("with a limit", b.a, 1, 512)

		b = hostBench(t, nil)
		b.quota = UserQuota{MaxTotalMemoryMB: quotaMB}
		b.f.memTotal = minQuotaMemoryMB << 20
		b.start(withLimits(b.a, 1, 0))
		b.has("just enough", b.a, 1, minQuotaMemoryMB)
	}
}

// TestHostAboveTheHighestLimit: no cap is above what a limit may be, whatever the host has.
func TestHostAboveTheHighestLimit(t *testing.T) {
	b := hostBench(t, nil)
	b.quota = UserQuota{MaxTotalCPUs: 1e9, MaxTotalMemoryMB: math.MaxInt64}
	b.f.cpus, b.f.memTotal = 10000, 4*model.MaxMemoryLimitMB<<20
	pod := withLimits(b.a, 0, 0)
	b.start(pod)
	b.has("alone", pod, model.MaxCPULimit, model.MaxMemoryLimitMB)
}
