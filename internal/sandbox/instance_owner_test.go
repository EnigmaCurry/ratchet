package sandbox

import (
	"bytes"
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/EnigmaCurry/ratchet/internal/config"
	"github.com/EnigmaCurry/ratchet/internal/model"
)

// TestEnsureRefusesOtherInstancesResources (backlog #135): a Pod resource
// that ensure finds by name (workspace volume, network, Pod container,
// firewall sidecar, crypt helper) is refused when labelled for another
// instance, with an error naming it and both ids, and is neither reused nor
// removed; one labelled for this instance, or not labelled at all (made
// before #129), is reused as before. Each kind is checked with the
// manager's own state warm (reuse by the container ID it keeps) and, for
// containers, from a fresh manager (reuse by name).
func TestEnsureRefusesOtherInstancesResources(t *testing.T) {
	type kind struct {
		name   string
		mode   string
		enc    bool
		res    func(model.Pod) string
		exists func(f *fakeDocker, name string) bool
		label  func(f *fakeDocker, name, value string)
	}
	containerLabel := func(f *fakeDocker, name, value string) {
		c := f.containers[name]
		if c.labels == nil {
			c.labels = map[string]string{}
		}
		setOrDelete(c.labels, value)
	}
	containerExists := func(f *fakeDocker, name string) bool { return f.containers[name] != nil }
	kinds := []kind{
		{name: "volume", mode: model.EgressModeOffline, res: PodVolumeName,
			exists: func(f *fakeDocker, name string) bool { return f.volumes[name] },
			label: func(f *fakeDocker, name, value string) {
				if f.volumeLabels[name] == nil {
					f.volumeLabels[name] = map[string]string{}
				}
				setOrDelete(f.volumeLabels[name], value)
			}},
		{name: "network", mode: model.EgressModeOffline, res: PodNetworkName,
			exists: func(f *fakeDocker, name string) bool { _, ok := f.networks[name]; return ok },
			label: func(f *fakeDocker, name, value string) {
				if f.networks[name] == nil {
					f.networks[name] = map[string]string{}
				}
				setOrDelete(f.networks[name], value)
			}},
		{name: "pod container (offline)", mode: model.EgressModeOffline, res: PodContainerName, exists: containerExists, label: containerLabel},
		{name: "pod container (firewalled)", mode: model.EgressModeStandard, res: PodContainerName, exists: containerExists, label: containerLabel},
		{name: "firewall sidecar", mode: model.EgressModeStandard, res: PodFirewallContainerName, exists: containerExists, label: containerLabel},
		{name: "crypt helper", mode: model.EgressModeOffline, enc: true, res: PodCryptHelperName, exists: containerExists, label: containerLabel},
	}
	for _, k := range kinds {
		for _, st := range []struct{ name, value string }{{"other instance", "inst-b"}, {"same instance", "inst-a"}, {"unlabelled", ""}} {
			t.Run(k.name+"/"+st.name, func(t *testing.T) {
				m, f := newTestManager(t, "", func(c *config.Config) { c.InstanceID = "inst-a" })
				ctx := context.Background()
				pod := testPod("owner")
				pod.EgressPolicy = &model.PodEgressPolicy{Mode: k.mode}
				pod.Encrypted = k.enc
				kr := &fakeKeyring{deks: map[string][]byte{pod.ID: bytes.Repeat([]byte{0xab}, 32)}}
				if k.enc {
					m.SetKeyring(kr)
				}
				if err := m.EnsurePodResources(ctx, pod); err != nil {
					t.Fatalf("first boot: %v", err)
				}
				ps := m.getPodState(podKey(pod))
				cid := ps.containerID
				name := k.res(pod)
				f.mu.Lock()
				k.label(f, name, st.value)
				f.mu.Unlock()

				// A fresh manager of this instance on the same engine reuses
				// (or refuses) by name.
				fresh, err := NewManager(config.Config{DockerHost: m.cfg.DockerHost, SandboxImage: m.cfg.SandboxImage, InstanceID: "inst-a", DefaultIdleReapS: 120, ReaperIntervalS: 30})
				if err != nil {
					t.Fatal(err)
				}
				if k.enc {
					fresh.SetKeyring(kr)
				}
				for _, mm := range []struct {
					what string
					m    *SandboxManager
				}{{"warm", m}, {"fresh", fresh}} {
					err := mm.m.EnsurePodResources(ctx, pod)
					got := mm.m.getPodState(podKey(pod)).containerID
					if st.value == "inst-b" {
						if !errors.Is(err, ErrForeignInstance) {
							t.Fatalf("%s ensure: err = %v, want ErrForeignInstance", mm.what, err)
						}
						for _, want := range []string{name, `"inst-b"`, `"inst-a"`} {
							if !strings.Contains(err.Error(), want) {
								t.Fatalf("%s ensure: error %q does not name %s", mm.what, err, want)
							}
						}
						f.mu.Lock()
						ok := k.exists(f, name)
						f.mu.Unlock()
						if !ok {
							t.Fatalf("%s ensure removed the other instance's %s %q", mm.what, k.name, name)
						}
						continue
					}
					if err != nil {
						t.Fatalf("%s ensure: %v", mm.what, err)
					}
					if got != cid {
						t.Fatalf("%s ensure did not reuse the Pod container: %q -> %q", mm.what, cid, got)
					}
				}
			})
		}
	}
}

func setOrDelete(labels map[string]string, value string) {
	if value == "" {
		delete(labels, InstanceLabel)
		return
	}
	labels[InstanceLabel] = value
}

// TestTeardownLeavesOtherInstancesResources (backlog #135):
// RemovePodResources (with the volume), from a manager that knows the
// Pod's container IDs or from a fresh one that goes by name, never removes
// a container, network or volume labelled for another instance, and still
// removes the rest; ResetPodVM and ApplyPodFirewall never remove another
// instance's network for a firewall mode switch.
func TestTeardownLeavesOtherInstancesResources(t *testing.T) {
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
		{"firewall", PodFirewallContainerName, hasCtr, ctr},
		{"network", PodNetworkName, func(f *fakeDocker, n string) bool { _, ok := f.networks[n]; return ok },
			func(f *fakeDocker, n string) { f.networks[n][InstanceLabel] = "inst-b" }},
		{"volume", PodVolumeName, func(f *fakeDocker, n string) bool { return f.volumes[n] },
			func(f *fakeDocker, n string) { f.volumeLabels[n][InstanceLabel] = "inst-b" }},
	}
	for _, foreign := range all {
		for _, warm := range []bool{true, false} {
			m, f := newTestManager(t, "", func(c *config.Config) { c.InstanceID = "inst-a" })
			pod := testPod("teardown")
			pod.EgressPolicy = &model.PodEgressPolicy{Mode: model.EgressModeStandard}
			if err := m.EnsurePodResources(ctx, pod); err != nil {
				t.Fatalf("boot: %v", err)
			}
			f.mu.Lock()
			foreign.label(f, foreign.of(pod))
			f.mu.Unlock()
			mm := m
			if !warm {
				mm = mustFreshManager(t, m)
			}
			if err := mm.RemovePodResources(ctx, pod, true); err != nil {
				t.Fatalf("RemovePodResources: %v", err)
			}
			f.mu.Lock()
			for _, r := range all {
				there := r.exists(f, r.of(pod))
				// A network still in use by a container left behind cannot
				// go either way.
				if r.name == "network" && (foreign.name == "pod container" || foreign.name == "firewall") {
					continue
				}
				if there != (r.name == foreign.name) {
					t.Errorf("%s foreign (warm %v): %s left = %v", foreign.name, warm, r.name, there)
				}
			}
			f.mu.Unlock()
		}
	}

	// An encrypted Pod's crypt helper of another instance stays too.
	{
		m, f := newTestManager(t, "", func(c *config.Config) { c.InstanceID = "inst-a" })
		pod := testPod("teardownenc")
		pod.Encrypted = true
		pod.EgressPolicy = &model.PodEgressPolicy{Mode: model.EgressModeOffline}
		m.SetKeyring(&fakeKeyring{deks: map[string][]byte{pod.ID: bytes.Repeat([]byte{0xab}, 32)}})
		if err := m.EnsurePodResources(ctx, pod); err != nil {
			t.Fatalf("boot: %v", err)
		}
		f.mu.Lock()
		f.containers[PodCryptHelperName(pod)].labels[InstanceLabel] = "inst-b"
		f.mu.Unlock()
		if err := mustFreshManager(t, m).RemovePodResources(ctx, pod, true); err != nil {
			t.Fatalf("RemovePodResources: %v", err)
		}
		if !f.has(PodCryptHelperName(pod)) {
			t.Error("the other instance's crypt helper was removed")
		}
	}

	// A firewall mode switch on a sleeping Pod drops its network, unless it
	// is another instance's.
	for _, how := range []string{"ResetPodVM", "ApplyPodFirewall"} {
		m, f := newTestManager(t, "", func(c *config.Config) { c.InstanceID = "inst-a" })
		pod := testPod("modeswitch")
		pod.EgressPolicy = &model.PodEgressPolicy{Mode: model.EgressModeOffline}
		if err := m.EnsurePodResources(ctx, pod); err != nil {
			t.Fatalf("boot: %v", err)
		}
		if err := m.ResetPodVM(ctx, pod); err != nil {
			t.Fatalf("ResetPodVM: %v", err)
		}
		f.mu.Lock()
		f.networks[PodNetworkName(pod)][InstanceLabel] = "inst-b"
		f.mu.Unlock()
		pod.EgressPolicy = &model.PodEgressPolicy{Mode: model.EgressModeStandard}
		var err error
		if how == "ResetPodVM" {
			err = m.ResetPodVM(ctx, pod)
		} else {
			_, _, err = m.ApplyPodFirewall(ctx, pod)
		}
		if err != nil {
			t.Fatalf("%s: %v", how, err)
		}
		f.mu.Lock()
		_, ok := f.networks[PodNetworkName(pod)]
		f.mu.Unlock()
		if !ok {
			t.Errorf("%s removed the other instance's network", how)
		}
	}
}

// TestEnsureDoesNotCreateOverOtherInstancesContainer (backlog #135): with
// the firewall sidecar gone, ensure goes straight to removing and
// recreating the Pod's containers by name; a Pod container labelled for
// another instance is then neither removed nor created over, and ensure
// fails naming it.
func TestEnsureDoesNotCreateOverOtherInstancesContainer(t *testing.T) {
	m, f := newTestManager(t, "", func(c *config.Config) { c.InstanceID = "inst-a" })
	ctx := context.Background()
	pod := testPod("nofw")
	pod.EgressPolicy = &model.PodEgressPolicy{Mode: model.EgressModeStandard}
	if err := m.EnsurePodResources(ctx, pod); err != nil {
		t.Fatalf("boot: %v", err)
	}
	f.mu.Lock()
	delete(f.containers, PodFirewallContainerName(pod))
	f.containers[PodContainerName(pod)].labels[InstanceLabel] = "inst-b"
	f.mu.Unlock()
	for _, mm := range []*SandboxManager{m, mustFreshManager(t, m)} {
		err := mm.EnsurePodResources(ctx, pod)
		if !errors.Is(err, ErrForeignInstance) || !strings.Contains(err.Error(), PodContainerName(pod)) {
			t.Fatalf("ensure: err = %v, want ErrForeignInstance naming %s", err, PodContainerName(pod))
		}
		if !f.has(PodContainerName(pod)) {
			t.Fatal("the other instance's Pod container was removed")
		}
	}
}

// TestApplyPodFirewallRefusesOtherInstancesContainers (backlog #135):
// ApplyPodFirewall never loads rules into, or tears down, another
// instance's Pod container or firewall sidecar found by name.
func TestApplyPodFirewallRefusesOtherInstancesContainers(t *testing.T) {
	for _, target := range []func(model.Pod) string{PodContainerName, PodFirewallContainerName} {
		m, f := newTestManager(t, "", func(c *config.Config) { c.InstanceID = "inst-a" })
		ctx := context.Background()
		pod := testPod("applyfw")
		pod.EgressPolicy = &model.PodEgressPolicy{Mode: model.EgressModeStandard}
		if err := m.EnsurePodResources(ctx, pod); err != nil {
			t.Fatalf("boot: %v", err)
		}
		name := target(pod)
		f.mu.Lock()
		f.containers[name].labels[InstanceLabel] = "inst-b"
		f.mu.Unlock()
		pod.EgressPolicy = &model.PodEgressPolicy{Mode: model.EgressModeStrict}
		_, _, err := m.ApplyPodFirewall(ctx, pod)
		if !errors.Is(err, ErrForeignInstance) || !strings.Contains(err.Error(), name) {
			t.Fatalf("ApplyPodFirewall with %s foreign: err = %v", name, err)
		}
		if !f.has(name) {
			t.Fatalf("%s was removed", name)
		}
	}
}

func mustFreshManager(t *testing.T, m *SandboxManager) *SandboxManager {
	t.Helper()
	fresh, err := NewManager(config.Config{DockerHost: m.cfg.DockerHost, SandboxImage: m.cfg.SandboxImage, InstanceID: m.cfg.InstanceID, DefaultIdleReapS: 120, ReaperIntervalS: 30})
	if err != nil {
		t.Fatal(err)
	}
	return fresh
}
