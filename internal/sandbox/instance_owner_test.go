package sandbox

import (
	"bytes"
	"context"
	"errors"
	"net/http"
	"strings"
	"sync"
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
		// It has joined our Pod container, which the engine does not remove then: the
		// Pod is not gone, and keeps its volume.
		fresh := mustFreshManager(t, m)
		err := fresh.RemovePodResources(ctx, pod, true)
		if err == nil || !strings.Contains(err.Error(), "container "+PodContainerName(pod)+" is still there") || !errors.Is(err, ErrForeignInstance) {
			t.Errorf("RemovePodResources with our container left: %v", err)
		}
		if !f.has(PodCryptHelperName(pod)) || !f.has(PodContainerName(pod)) || !f.volumes[PodVolumeName(pod)] {
			t.Error("the other instance's crypt helper, our container or our volume was removed")
		}
		// One that has not is not in the way.
		f.mu.Lock()
		f.containers[PodCryptHelperName(pod)].pidMode = ""
		f.mu.Unlock()
		if err := fresh.RemovePodResources(ctx, pod, true); err != nil {
			t.Fatalf("RemovePodResources: %v", err)
		}
		if !f.has(PodCryptHelperName(pod)) {
			t.Error("the other instance's crypt helper was removed")
		}
		if f.has(PodContainerName(pod)) || f.volumes[PodVolumeName(pod)] {
			t.Error("our container or volume was left")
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

// execsIn counts the execs made in the container name whose command line
// holds substr (all of them for "").
func execsIn(f *fakeDocker, name, substr string) int {
	f.mu.Lock()
	defer f.mu.Unlock()
	n := 0
	for _, ex := range f.execs {
		if ex.container != nil && ex.container.name == name && strings.Contains(strings.Join(ex.raw.Cmd, " "), substr) {
			n++
		}
	}
	return n
}

// TestCryptHelperOfOtherInstanceIsNotUnmounted (backlog #135, M1, the
// review's probe 1): a lock (DetachEncryptedWorkspace) or ResetPodVM of a
// Pod whose crypt helper is labelled for another instance runs no
// "cryptmount umount" in it and never removes it; the reset fails with
// ErrForeignInstance before tearing down anything of this Pod.
func TestCryptHelperOfOtherInstanceIsNotUnmounted(t *testing.T) {
	m, f := newTestManager(t, "", func(c *config.Config) { c.InstanceID = "inst-a" })
	ctx := context.Background()
	pod := testPod("enclock")
	pod.Encrypted = true
	pod.EgressPolicy = &model.PodEgressPolicy{Mode: model.EgressModeOffline}
	m.SetKeyring(&fakeKeyring{deks: map[string][]byte{pod.ID: bytes.Repeat([]byte{0xab}, 32)}})
	if err := m.EnsurePodResources(ctx, pod); err != nil {
		t.Fatalf("boot: %v", err)
	}
	helper := PodCryptHelperName(pod)
	f.mu.Lock()
	f.containers[helper].labels[InstanceLabel] = "inst-b"
	f.mu.Unlock()
	before := execsIn(f, helper, "umount")

	m.DetachEncryptedWorkspace(ctx, pod)
	if n := execsIn(f, helper, "umount"); n != before || !f.has(helper) {
		t.Fatalf("DetachEncryptedWorkspace: umount execs %d -> %d, helper there %v", before, n, f.has(helper))
	}
	err := m.ResetPodVM(ctx, pod)
	if !errors.Is(err, ErrForeignInstance) || !strings.Contains(err.Error(), helper) {
		t.Fatalf("ResetPodVM: err = %v, want ErrForeignInstance naming %s", err, helper)
	}
	if n := execsIn(f, helper, "umount"); n != before || !f.has(helper) || !f.has(PodContainerName(pod)) {
		t.Fatalf("ResetPodVM: umount execs %d -> %d, helper there %v, Pod container there %v", before, n, f.has(helper), f.has(PodContainerName(pod)))
	}
}

// TestPathsOutsideEnsureRefuseOtherInstancesContainer (backlog #135, S1,
// the review's probe 2): every path that finds the running Pod container by
// name outside ensure refuses one labelled for another instance with
// ErrForeignInstance: nothing is exec'd in it, read from it, limited,
// signalled or renamed, and its ID never lands in ps.containerID.
func TestPathsOutsideEnsureRefuseOtherInstancesContainer(t *testing.T) {
	ctx := context.Background()
	m, f := newTestManager(t, "", func(c *config.Config) { c.InstanceID = "inst-a" })
	pod := testPod("byname")
	if err := m.EnsurePodResources(ctx, pod); err != nil {
		t.Fatalf("boot: %v", err)
	}
	name := PodContainerName(pod)
	f.mu.Lock()
	f.containers[name].labels[InstanceLabel] = "inst-b"
	f.mu.Unlock()
	fresh := mustFreshManager(t, m)
	ps := fresh.getPodState(podKey(pod))
	execs := execsIn(f, name, "")
	limits := func() (int64, int64) {
		f.mu.Lock()
		defer f.mu.Unlock()
		return f.containers[name].memory, f.containers[name].nanoCPUs
	}
	mem, cpu := limits()
	calls := map[string]func() error{
		"resolveRunningContainerID": func() error { _, err := fresh.resolveRunningContainerID(ctx, pod); return err },
		"ApplyPodLimits": func() error {
			p := pod
			p.CPULimit, p.MemoryLimitMB = 0.5, 256
			return fresh.ApplyPodLimits(ctx, p)
		},
		"StopPodTerminal":           func() error { _, err := fresh.StopPodTerminal(ctx, pod); return err },
		"PodTerminalActive":         func() error { _, err := fresh.PodTerminalActive(ctx, pod); return err },
		"KillPodPID":                func() error { return fresh.KillPodPID(ctx, pod, 42, "TERM") },
		"ReadRawFileIfActive":       func() error { _, _, err := fresh.ReadRawFileIfActive(ctx, pod, "/workspace/x"); return err },
		"ListPodSkillFilesIfActive": func() error { _, _, err := fresh.ListPodSkillFilesIfActive(ctx, pod, "bot"); return err },
		"ListPodBinaries":           func() error { _, err := fresh.ListPodBinaries(ctx, pod, false); return err },
		"PodStatus":                 func() error { _, err := fresh.PodStatus(ctx, pod); return err },
		"PodTop":                    func() error { _, err := fresh.PodTop(ctx, pod); return err },
	}
	for what, call := range calls {
		if err := call(); !errors.Is(err, ErrForeignInstance) || !strings.Contains(err.Error(), name) {
			t.Errorf("%s: err = %v, want ErrForeignInstance naming %s", what, err, name)
		}
	}
	if n := execsIn(f, name, ""); n != execs {
		t.Errorf("execs in the other instance's container: %d -> %d", execs, n)
	}
	if m2, c2 := limits(); m2 != mem || c2 != cpu {
		t.Errorf("limits of the other instance's container changed: %d/%d -> %d/%d", mem, cpu, m2, c2)
	}
	if ps.containerID != "" {
		t.Errorf("ps.containerID = %q, want none", ps.containerID)
	}

	// A bot rename is not run in it but queued for this instance's next
	// boot, with no error (its callers ignore errors: backlog #139).
	if err := fresh.RenameBotWorkspace(ctx, pod, "old", "new"); err != nil {
		t.Errorf("RenameBotWorkspace: %v, want nil (queued)", err)
	}
	ps.mu.Lock()
	queued := append([][2]string(nil), ps.pendingBotRenames...)
	ps.mu.Unlock()
	if len(queued) != 1 || queued[0] != [2]string{"old", "new"} {
		t.Errorf("pending bot renames = %v, want [old new]", queued)
	}
	if n := execsIn(f, name, ""); n != execs {
		t.Errorf("execs in the other instance's container after the rename: %d -> %d", execs, n)
	}
}

// TestVolumeUsageHelperOfOtherInstanceIsLeft (backlog #135, N5): a
// volume-usage helper container labelled for another instance is neither
// removed nor replaced; the measurement fails naming it.
func TestVolumeUsageHelperOfOtherInstanceIsLeft(t *testing.T) {
	ctx := context.Background()
	m, f := newTestManager(t, "", func(c *config.Config) { c.InstanceID = "inst-a" })
	f.mu.Lock()
	f.duHandler = func(c *fakeContainer, cmd []string) (string, string, int) { return "4\t/ratchet-volume\n", "", 0 }
	f.mu.Unlock()
	pod := testPod("duowner")
	if err := m.EnsurePodResources(ctx, pod); err != nil {
		t.Fatalf("boot: %v", err)
	}
	other, err := NewManager(config.Config{DockerHost: m.cfg.DockerHost, SandboxImage: m.cfg.SandboxImage, InstanceID: "inst-b"})
	if err != nil {
		t.Fatal(err)
	}
	helper := PodVolumeUsageHelperName(pod)
	if _, err := other.docker.CreateContainer(ctx, helper, ContainerCreateConfig{Image: m.cfg.SandboxImage}); err != nil {
		t.Fatalf("create the other instance's helper: %v", err)
	}
	// Measurement errors reach the caller as ErrVolumeUsageUnavailable, with
	// the cause in the text.
	if _, err := m.PodVolumeUsage(ctx, pod, "alice", true); !errors.Is(err, ErrVolumeUsageUnavailable) || !strings.Contains(err.Error(), `belongs to Ratchet instance "inst-b"`) {
		t.Fatalf("PodVolumeUsage: err = %v, want the other instance's helper refused", err)
	}
	f.mu.Lock()
	c := f.containers[helper]
	f.mu.Unlock()
	if c == nil || c.labels[InstanceLabel] != "inst-b" {
		t.Fatalf("the other instance's helper was removed or replaced: %+v", c)
	}
}

// TestNoInstanceIDAsksTheEngineNothingMore (backlog #135, N6): without an
// instance id the ownership helpers make no engine call of their own (the
// removals are bare removals), and with or without an id a steady-state
// ensure makes exactly the same engine calls (the checks use the inspects
// it already makes).
func TestNoInstanceIDAsksTheEngineNothingMore(t *testing.T) {
	ctx := context.Background()
	record := func(f *fakeDocker) func() []string {
		var mu sync.Mutex
		var log []string
		f.mu.Lock()
		f.requestHook = func(method, path string) int {
			mu.Lock()
			log = append(log, method+" "+path)
			mu.Unlock()
			return 0
		}
		f.mu.Unlock()
		return func() []string {
			mu.Lock()
			defer mu.Unlock()
			out := log
			log = nil
			return out
		}
	}

	m, f := newTestManager(t, "", nil)
	pod := testPod("noid")
	if err := m.EnsurePodResources(ctx, pod); err != nil {
		t.Fatalf("boot: %v", err)
	}
	take := record(f)
	_ = m.foreignContainer(ctx, kindPodContainer, PodContainerName(pod))
	_ = m.foreignNetwork(ctx, PodNetworkName(pod))
	_ = m.removeOwnedContainer(ctx, kindVolumeUsageHelper, "ratchet-du-nothing")
	_ = m.removeOwnedNetwork(ctx, "ratchet-net-nothing")
	_ = m.removeOwnedVolume(ctx, "ratchet-ws-nothing")
	got := take()
	want := []string{"DELETE /containers/ratchet-du-nothing", "DELETE /networks/ratchet-net-nothing", "DELETE /volumes/ratchet-ws-nothing"}
	if len(got) != len(want) {
		t.Fatalf("engine calls without an instance id = %q, want only %q", got, want)
	}
	for i := range want {
		if !strings.HasPrefix(got[i], want[i]) {
			t.Fatalf("engine calls without an instance id = %q, want only %q", got, want)
		}
	}

	steady := func(id string) []string {
		mm, ff := newTestManager(t, "", func(c *config.Config) { c.InstanceID = id })
		p := testPod("steady")
		if err := mm.EnsurePodResources(ctx, p); err != nil {
			t.Fatalf("boot (id %q): %v", id, err)
		}
		take := record(ff)
		if err := mm.EnsurePodResources(ctx, p); err != nil {
			t.Fatalf("steady ensure (id %q): %v", id, err)
		}
		return take()
	}
	without, with := steady(""), steady("inst-a")
	if strings.Join(without, "\n") != strings.Join(with, "\n") {
		t.Fatalf("steady-state ensure engine calls differ:\nwithout an id:\n%s\nwith one:\n%s", strings.Join(without, "\n"), strings.Join(with, "\n"))
	}
}

// TestOwnershipInspectErrorFailsOpen (backlog #135, N6): when the engine
// cannot inspect a container, the removal guard does not treat it as
// foreign and removes it as before (the documented fail-open).
func TestOwnershipInspectErrorFailsOpen(t *testing.T) {
	ctx := context.Background()
	m, f := newTestManager(t, "", func(c *config.Config) { c.InstanceID = "inst-a" })
	other, err := NewManager(config.Config{DockerHost: m.cfg.DockerHost, SandboxImage: m.cfg.SandboxImage, InstanceID: "inst-b"})
	if err != nil {
		t.Fatal(err)
	}
	const name = "ratchet-du-failopen"
	if _, err := other.docker.CreateContainer(ctx, name, ContainerCreateConfig{Image: m.cfg.SandboxImage}); err != nil {
		t.Fatal(err)
	}
	// With the inspect answered, the guard refuses.
	if err := m.removeOwnedContainer(ctx, kindVolumeUsageHelper, name); !errors.Is(err, ErrForeignInstance) || !f.has(name) {
		t.Fatalf("guard with a working inspect: err %v, still there %v", err, f.has(name))
	}
	f.mu.Lock()
	f.requestHook = func(method, path string) int {
		if method == http.MethodGet && path == "/containers/"+name+"/json" {
			return http.StatusInternalServerError
		}
		return 0
	}
	f.mu.Unlock()
	if err := m.foreignContainer(ctx, kindVolumeUsageHelper, name); err != nil {
		t.Fatalf("foreignContainer on an inspect error = %v, want nil (fail-open)", err)
	}
	if err := m.removeOwnedContainer(ctx, kindVolumeUsageHelper, name); err != nil || f.has(name) {
		t.Fatalf("removal on an inspect error: err %v, still there %v (want removed, fail-open)", err, f.has(name))
	}
}

// TestCryptHelperHealthCheckSkipsOtherInstancesHelper (backlog #135): the
// crypt helper health check (a root "cryptmount check" exec, run e.g. by
// RenameBotWorkspace) never runs in a helper labelled for another instance;
// such a helper counts as not serving this Pod.
func TestCryptHelperHealthCheckSkipsOtherInstancesHelper(t *testing.T) {
	m, f := newTestManager(t, "", func(c *config.Config) { c.InstanceID = "inst-a" })
	ctx := context.Background()
	pod := testPod("enccheck")
	pod.Encrypted = true
	pod.EgressPolicy = &model.PodEgressPolicy{Mode: model.EgressModeOffline}
	m.SetKeyring(&fakeKeyring{deks: map[string][]byte{pod.ID: bytes.Repeat([]byte{0xab}, 32)}})
	if err := m.EnsurePodResources(ctx, pod); err != nil {
		t.Fatalf("boot: %v", err)
	}
	helper := PodCryptHelperName(pod)
	f.mu.Lock()
	f.containers[helper].labels[InstanceLabel] = "inst-b"
	f.mu.Unlock()
	before := execsIn(f, helper, "check")
	if err := m.RenameBotWorkspace(ctx, pod, "old", "new"); err != nil {
		t.Fatalf("RenameBotWorkspace: %v", err)
	}
	if n := execsIn(f, helper, "check"); n != before {
		t.Fatalf("cryptmount check execs in the other instance's helper: %d -> %d", before, n)
	}
}
