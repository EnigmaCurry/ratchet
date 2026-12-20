package sandbox

import (
	"bytes"
	"context"
	"errors"
	"slices"
	"strings"
	"testing"

	"github.com/EnigmaCurry/ratchet/internal/config"
	"github.com/EnigmaCurry/ratchet/internal/model"
)

// TestDockerClientPidMode: HostConfig.PidMode reaches the engine on create
// (only when set) and comes back from inspect, which the encrypted-Pod
// helper's reuse check reads.
func TestDockerClientPidMode(t *testing.T) {
	m, f := newTestManager(t, "", nil)
	ctx := context.Background()
	id, err := m.docker.CreateContainer(ctx, "joined", ContainerCreateConfig{
		Image:      "ratchet-sandbox:latest",
		HostConfig: HostConfig{PidMode: "container:cid-target"},
	})
	if err != nil {
		t.Fatal(err)
	}
	insp, err := m.docker.InspectContainer(ctx, id)
	if err != nil || insp.HostConfig.PidMode != "container:cid-target" {
		t.Fatalf("inspect PidMode = %q, %v", insp.HostConfig.PidMode, err)
	}
	if _, err := m.docker.CreateContainer(ctx, "plain", ContainerCreateConfig{Image: "ratchet-sandbox:latest"}); err != nil {
		t.Fatal(err)
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if pm := f.containers["plain"].pidMode; pm != "" {
		t.Fatalf("unset PidMode sent as %q", pm)
	}
}

// TestRemovePodContainersHelperFirst (backlog #103): every path that removes
// an encrypted Pod's container removes its crypt helper first. The fake
// engine refuses, as Podman does, to remove a container whose PID namespace
// another container has joined.
func TestRemovePodContainersHelperFirst(t *testing.T) {
	paths := []struct {
		name string
		run  func(t *testing.T, m *SandboxManager, f *fakeDocker, kr *fakeKeyring, pod model.Pod)
		// podStays: the path recreates the Pod container (ensure mismatch).
		podStays bool
	}{
		{name: "lock", run: func(t *testing.T, m *SandboxManager, f *fakeDocker, kr *fakeKeyring, pod model.Pod) {
			kr.mu.Lock()
			delete(kr.deks, pod.ID)
			kr.mu.Unlock()
			if err := m.EnsurePodResources(context.Background(), pod); !errors.Is(err, model.ErrPodLocked) {
				t.Fatalf("ensure after lock = %v", err)
			}
		}},
		{name: "reap idle", run: func(t *testing.T, m *SandboxManager, f *fakeDocker, kr *fakeKeyring, pod model.Pod) {
			for i := 0; i < 3; i++ {
				m.reapPass(context.Background())
			}
		}},
		{name: "reap dead", run: func(t *testing.T, m *SandboxManager, f *fakeDocker, kr *fakeKeyring, pod model.Pod) {
			f.mu.Lock()
			f.containers[PodContainerName(pod)].running = false
			f.mu.Unlock()
			m.reapPass(context.Background())
		}},
		{name: "ensure mismatch", podStays: true, run: func(t *testing.T, m *SandboxManager, f *fakeDocker, kr *fakeKeyring, pod model.Pod) {
			f.mu.Lock()
			f.containers[PodContainerName(pod)].labels[podHardeningLabel] = "v0:stale"
			f.mu.Unlock()
			if err := m.EnsurePodResources(context.Background(), pod); err != nil {
				t.Fatalf("ensure: %v", err)
			}
		}},
		{name: "reset", run: func(t *testing.T, m *SandboxManager, f *fakeDocker, kr *fakeKeyring, pod model.Pod) {
			if err := m.ResetPodVM(context.Background(), pod); err != nil {
				t.Fatalf("ResetPodVM: %v", err)
			}
		}},
		{name: "remove resources", run: func(t *testing.T, m *SandboxManager, f *fakeDocker, kr *fakeKeyring, pod model.Pod) {
			if err := m.RemovePodResources(context.Background(), pod, false); err != nil {
				t.Fatalf("RemovePodResources: %v", err)
			}
		}},
		{name: "remove resources and volume", run: func(t *testing.T, m *SandboxManager, f *fakeDocker, kr *fakeKeyring, pod model.Pod) {
			if err := m.RemovePodResources(context.Background(), pod, true); err != nil {
				t.Fatalf("RemovePodResources: %v", err)
			}
			f.mu.Lock()
			defer f.mu.Unlock()
			if f.volumes[PodVolumeName(pod)] {
				t.Fatal("volume not removed")
			}
		}},
	}
	for _, tc := range paths {
		t.Run(tc.name, func(t *testing.T) {
			m, f := newTestManager(t, "", func(cfg *config.Config) { cfg.DefaultIdleReapS = 0 })
			kr := &fakeKeyring{deks: map[string][]byte{}}
			m.SetKeyring(kr)
			pod := testPod("secret")
			pod.Encrypted = true
			kr.deks[pod.ID] = bytes.Repeat([]byte{0xab}, 32)
			ctx := context.Background()
			if err := m.EnsurePodResources(ctx, pod); err != nil {
				t.Fatalf("boot: %v", err)
			}
			addFakeCryptHelper(t, m, f, pod)

			tc.run(t, m, f, kr, pod)

			f.mu.Lock()
			defer f.mu.Unlock()
			if len(f.removeRefused) > 0 {
				t.Fatalf("removals refused for a dependent helper: %v", f.removeRefused)
			}
			if c := f.containers[PodCryptHelperName(pod)]; c != nil && c.pidMode != "" && strings.HasSuffix(c.pidMode, "cid-0") {
				t.Fatal("the old crypt helper was left behind")
			}
			helperAt, podAt := slices.Index(f.removedOrder, PodCryptHelperName(pod)), slices.Index(f.removedOrder, PodContainerName(pod))
			if helperAt < 0 || podAt < 0 || helperAt > podAt {
				t.Fatalf("removal order = %v, want the helper before the Pod", f.removedOrder)
			}
			if _, ok := f.containers[PodContainerName(pod)]; ok != tc.podStays {
				t.Fatalf("Pod container present = %v, want %v", ok, tc.podStays)
			}
		})
	}
}

// addFakeCryptHelper starts a container joined to pod's container's PID
// namespace under the crypt helper's name.
func addFakeCryptHelper(t *testing.T, m *SandboxManager, f *fakeDocker, pod model.Pod) {
	t.Helper()
	ctx := context.Background()
	insp, err := m.docker.InspectContainer(ctx, PodContainerName(pod))
	if err != nil {
		t.Fatal(err)
	}
	id, err := m.docker.CreateContainer(ctx, PodCryptHelperName(pod), ContainerCreateConfig{
		Image:      "ratchet-sandbox:latest",
		HostConfig: HostConfig{PidMode: "container:" + insp.ID},
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := m.docker.StartContainer(ctx, id); err != nil {
		t.Fatal(err)
	}
}
