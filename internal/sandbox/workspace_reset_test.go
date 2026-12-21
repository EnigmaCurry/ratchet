package sandbox

import (
	"bytes"
	"context"
	"errors"
	"testing"
	"time"

	"github.com/EnigmaCurry/ratchet/internal/config"
	"github.com/EnigmaCurry/ratchet/internal/model"
)

// TestRecreatePodWorkspace tears down a running Pod's container and firewall,
// removes and recreates its /workspace volume (wiping its files), forgets
// services and jobs, and keeps the derived extra_packages image — then a
// subsequent EnsurePodResources boots and re-seeds the /workspace skeleton
// cleanly.
func TestRecreatePodWorkspace(t *testing.T) {
	m, f := newTestManager(t, "", nil)
	ctx := context.Background()
	pod := testPod("infra")
	pod.Env = map[string]string{"K": "v"}

	// The derived extra_packages image must survive the reset (it is Pod
	// config, not workspace data).
	custom := PodCustomImageName(pod)
	f.mu.Lock()
	f.images[custom] = true
	f.mu.Unlock()

	if err := m.EnsurePodResources(ctx, pod); err != nil {
		t.Fatalf("EnsurePodResources: %v", err)
	}

	// Simulate user files and directories inside the workspace.
	f.setFS("/workspace/keep.txt", "should be wiped")
	f.mu.Lock()
	f.dirs["/workspace/subdir"] = true
	f.mu.Unlock()

	// Seed runtime state that the reset must clear.
	ps := m.getPodState(podKey(pod))
	ps.mu.Lock()
	ps.jobs["job-1"] = &bgJob{ProcID: "job-1"}
	ps.cdpPort = 4242
	now := time.Now()
	ps.idleSince = &now
	ps.mu.Unlock()
	sv := m.services()
	sv.mu.Lock()
	sv.pods[podKey(pod)] = &podServices{mu: newPodLock(), svcs: map[string]*svcState{}}
	sv.pending[podKey(pod)] = "some-cid"
	sv.mu.Unlock()

	vol := PodVolumeName(pod)
	if err := m.RecreatePodWorkspace(ctx, pod); err != nil {
		t.Fatalf("RecreatePodWorkspace: %v", err)
	}

	f.mu.Lock()
	if f.containers[PodContainerName(pod)] != nil {
		t.Error("pod container not removed")
	}
	if f.containers[PodFirewallContainerName(pod)] != nil {
		t.Error("firewall sidecar not removed")
	}
	if !f.volumes[vol] {
		t.Error("workspace volume not recreated")
	}
	if f.volumeLabels[vol]["ratchet.pod"] != podResourceKey(pod) {
		t.Errorf("recreated volume label = %q, want %q", f.volumeLabels[vol]["ratchet.pod"], podResourceKey(pod))
	}
	if _, ok := f.fs["/workspace/keep.txt"]; ok {
		t.Error("workspace file was not wiped")
	}
	if f.dirs["/workspace/subdir"] {
		t.Error("workspace directory was not wiped")
	}
	if !f.images[custom] {
		t.Error("derived extra_packages image was removed")
	}
	f.mu.Unlock()

	ps.mu.Lock()
	jobCount := len(ps.jobs)
	cdp := ps.cdpPort
	idle := ps.idleSince
	cid := ps.containerID
	ps.mu.Unlock()
	if jobCount != 0 {
		t.Errorf("jobs not cleared: %d remain", jobCount)
	}
	if cdp != 0 {
		t.Errorf("cdpPort = %d, want 0", cdp)
	}
	if idle != nil {
		t.Error("idleSince not cleared")
	}
	if cid != "" {
		t.Errorf("containerID = %q, want empty", cid)
	}
	sv.mu.Lock()
	_, stillSvc := sv.pods[podKey(pod)]
	_, stillPending := sv.pending[podKey(pod)]
	sv.mu.Unlock()
	if stillSvc {
		t.Error("services not forgotten")
	}
	if stillPending {
		t.Error("pending service boot not forgotten")
	}

	// A subsequent EnsurePodResources boots and re-seeds /workspace cleanly.
	if err := m.EnsurePodResources(ctx, pod); err != nil {
		t.Fatalf("re-boot after reset: %v", err)
	}
	f.mu.Lock()
	if !f.dirs["/workspace/.ratchet"] {
		t.Error("workspace skeleton not re-seeded after reset")
	}
	f.mu.Unlock()
}

// TestRecreatePodWorkspaceRefusesForeignResources refuses (ErrForeignInstance)
// when the Pod container, crypt helper, or workspace volume belongs to another
// Ratchet instance, without deleting the foreign volume (or its files).
func TestRecreatePodWorkspaceRefusesForeignResources(t *testing.T) {
	ctx := context.Background()
	type res struct {
		name   string
		of     func(model.Pod) string
		exists func(f *fakeDocker, name string) bool
		label  func(f *fakeDocker, name string)
	}
	ctr := func(f *fakeDocker, name string) { f.containers[name].labels[InstanceLabel] = "inst-b" }
	hasCtr := func(f *fakeDocker, name string) bool { return f.containers[name] != nil }
	all := []res{
		{"pod container", PodContainerName, hasCtr, ctr},
		{"volume", PodVolumeName, func(f *fakeDocker, n string) bool { return f.volumes[n] },
			func(f *fakeDocker, n string) { f.volumeLabels[n][InstanceLabel] = "inst-b" }},
	}
	for _, foreign := range all {
		m, f := newTestManager(t, "", func(c *config.Config) { c.InstanceID = "inst-a" })
		pod := testPod("foreign")
		pod.EgressPolicy = &model.PodEgressPolicy{Mode: model.EgressModeStandard}
		if err := m.EnsurePodResources(ctx, pod); err != nil {
			t.Fatalf("%s: boot: %v", foreign.name, err)
		}
		f.setFS("/workspace/foreign-sentinel.txt", "keep")
		f.mu.Lock()
		foreign.label(f, foreign.of(pod))
		f.mu.Unlock()

		err := m.RecreatePodWorkspace(ctx, pod)
		if !errors.Is(err, ErrForeignInstance) {
			t.Fatalf("%s: err = %v, want ErrForeignInstance", foreign.name, err)
		}
		f.mu.Lock()
		if !foreign.exists(f, foreign.of(pod)) {
			t.Errorf("%s: the other instance's resource was removed", foreign.name)
		}
		// The volume is never deleted, and its files stay intact.
		if f.volumes[PodVolumeName(pod)] {
			if _, ok := f.fs["/workspace/foreign-sentinel.txt"]; !ok {
				t.Errorf("%s: workspace contents were wiped", foreign.name)
			}
		} else if foreign.name == "volume" {
			t.Error("foreign volume was removed")
		}
		f.mu.Unlock()
	}

	// An encrypted Pod's crypt helper of another instance stops the reset too.
	m, f := newTestManager(t, "", func(c *config.Config) { c.InstanceID = "inst-a" })
	pod := testPod("foreignenc")
	pod.Encrypted = true
	pod.EgressPolicy = &model.PodEgressPolicy{Mode: model.EgressModeOffline}
	m.SetKeyring(&fakeKeyring{deks: map[string][]byte{pod.ID: bytes.Repeat([]byte{0xab}, 32)}})
	if err := m.EnsurePodResources(ctx, pod); err != nil {
		t.Fatalf("encrypted boot: %v", err)
	}
	f.mu.Lock()
	f.containers[PodCryptHelperName(pod)].labels[InstanceLabel] = "inst-b"
	f.mu.Unlock()
	if err := m.RecreatePodWorkspace(ctx, pod); !errors.Is(err, ErrForeignInstance) {
		t.Fatalf("crypt helper: err = %v, want ErrForeignInstance", err)
	}
	if !f.has(PodCryptHelperName(pod)) {
		t.Error("the other instance's crypt helper was removed")
	}
}
