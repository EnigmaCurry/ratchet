package sandbox

import (
	"context"
	"os/exec"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/EnigmaCurry/ratchet/internal/config"
	"github.com/EnigmaCurry/ratchet/internal/model"
)

// podmanCgroupValue reads /sys/fs/cgroup/<file> inside a container via the
// private podman service socket, returning the trimmed value and whether the
// read succeeded (a missing file or a failed exec reports false).
func podmanCgroupValue(sock, cid, file string) (string, bool) {
	out, err := exec.Command("podman", "--url", "unix://"+sock, "exec", cid, "cat", "/sys/fs/cgroup/"+file).Output()
	if err != nil {
		return "", false
	}
	return strings.TrimSpace(string(out)), true
}

// TestApplyPodLimitsOnPodmanReal boots a Pod with initial CPU and memory
// limits, then applies new limits live and verifies BOTH took effect — the
// CPU via CpuPeriod/CpuQuota on Podman (which silently ignores NanoCpus on
// /update) and the memory via Memory. It is skipped under -short, without
// Podman, or when the host user's cgroup v2 does not delegate the cpu and
// memory controllers (rootless Podman needs that to enforce live limits).
func TestApplyPodLimitsOnPodmanReal(t *testing.T) {
	if testing.Short() {
		t.Skip("real Podman test skipped with -short")
	}
	tb := newTmuxBox(t) // skips without a runtime; prepares tmuxTestImage
	if tb.rt != "podman" {
		t.Skip("needs podman system service")
	}
	sock := startTestPodmanService(t)

	slug := "bl77-" + strconv.FormatInt(time.Now().UnixNano(), 36)
	pod := model.Pod{
		ID:            "pod-" + slug,
		Slug:          slug,
		EgressPolicy:  &model.PodEgressPolicy{Mode: model.EgressModeOffline},
		CPULimit:      1.0,
		MemoryLimitMB: 1024,
	}
	var m *SandboxManager
	t.Cleanup(func() {
		removeRealPod(pod)
		if m != nil {
			m.docker.transport.CloseIdleConnections()
		}
	})

	mgr, err := NewManager(config.Config{
		DockerHost:   "unix://" + sock,
		SandboxImage: strings.TrimPrefix(tmuxTestImage, "localhost/"),
	})
	if err != nil {
		t.Fatal(err)
	}
	m = mgr
	ctx, cancel := context.WithTimeout(context.Background(), 4*time.Minute)
	defer cancel()

	// Boot with the initial limits.
	ps := mgr.getPodState(podKey(pod))
	ps.mu.Lock()
	ps.pod = pod
	cid, err := mgr.ensureLocked(ctx, ps, pod)
	ps.mu.Unlock()
	if cid == "" {
		t.Fatalf("ensure: %v", err)
	}

	// The test is meaningful only where the initial limits actually landed in
	// the container's cgroup; otherwise the host user's cgroup v2 does not
	// delegate the controllers and a live-update assertion would be vacuous.
	cpuMax, cpuOK := podmanCgroupValue(sock, cid, "cpu.max")
	memMax, memOK := podmanCgroupValue(sock, cid, "memory.max")
	if !cpuOK || !memOK || cpuMax == "max" || memMax == "max" || cpuMax == "" || memMax == "" {
		t.Skipf("host user's cgroup v2 does not delegate cpu/memory controllers (cpu.max=%q ok=%v, memory.max=%q ok=%v)",
			cpuMax, cpuOK, memMax, memOK)
	}

	// Apply new limits live: CPU goes through CpuPeriod/CpuQuota on Podman.
	pod.CPULimit = 2.0
	pod.MemoryLimitMB = 2048
	if err := mgr.ApplyPodLimits(ctx, pod); err != nil {
		t.Fatalf("ApplyPodLimits: %v", err)
	}

	insp, err := mgr.docker.InspectContainer(ctx, PodContainerName(pod))
	if err != nil {
		t.Fatalf("InspectContainer: %v", err)
	}
	if insp.HostConfig.NanoCPUs != 2_000_000_000 {
		t.Errorf("HostConfig.NanoCpus = %d, want 2000000000 (live CPU update not applied)", insp.HostConfig.NanoCPUs)
	}
	if insp.HostConfig.Memory != 2048*1024*1024 {
		t.Errorf("HostConfig.Memory = %d, want %d (live memory update not applied)", insp.HostConfig.Memory, 2048*1024*1024)
	}

	// Cross-check the container's own cgroup files.
	if got, ok := podmanCgroupValue(sock, cid, "cpu.max"); !ok || got != "200000 100000" {
		t.Errorf("cpu.max = %q (ok=%v), want %q", got, ok, "200000 100000")
	}
	if got, ok := podmanCgroupValue(sock, cid, "memory.max"); !ok || got != strconv.FormatInt(2048*1024*1024, 10) {
		t.Errorf("memory.max = %q (ok=%v), want %q", got, ok, strconv.FormatInt(2048*1024*1024, 10))
	}
}
