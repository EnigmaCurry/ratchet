package sandbox

import (
	"context"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/EnigmaCurry/ratchet/internal/config"
	"github.com/EnigmaCurry/ratchet/internal/model"
)

func TestPodContainerHardeningProfiles(t *testing.T) {
	docker := DefaultDockerRuntimeInfo()
	docker.ServerVersion = "28.1.1"
	podman := RuntimeInfo{Kind: "podman"}
	unprobed := RuntimeInfo{} // a failed probe: neither engine identified

	for _, enc := range []bool{false, true} {
		h := podContainerHardening(docker, enc)
		// Capabilities are dropped by name, never CapDrop ALL plus CapAdd:
		// Podman would make the added ones ambient for uid 1000. The same
		// on every engine, identified or not.
		for _, rt := range []RuntimeInfo{podman, unprobed} {
			o := podContainerHardening(rt, enc)
			if !reflect.DeepEqual(o.CapDrop, h.CapDrop) || !reflect.DeepEqual(o.CapAdd, h.CapAdd) || strings.TrimSuffix(o.Label, ":nnp") != strings.TrimSuffix(h.Label, ":nnp") {
				t.Errorf("enc=%v: profile for %+v = %+v, differs from docker's %+v", enc, rt, o, h)
			}
		}
		if slices.Contains(h.CapDrop, "ALL") {
			t.Errorf("enc=%v: CapDrop ALL", enc)
		}
		for _, c := range podKeptCaps(enc) {
			if slices.Contains(h.CapDrop, c) {
				t.Errorf("enc=%v drops kept %s", enc, c)
			}
		}
		for _, c := range []string{"NET_RAW", "NET_ADMIN", "MKNOD", "SETFCAP", "SETPCAP", "SYS_PTRACE", "AUDIT_WRITE", "KILL", "NET_BIND_SERVICE", "SYS_CHROOT", "FSETID"} {
			if !slices.Contains(h.CapDrop, c) {
				t.Errorf("enc=%v keeps %s", enc, c)
			}
		}
		if !enc {
			if len(h.CapAdd) != 0 || !slices.Contains(h.CapDrop, "SETUID") || !reflect.DeepEqual(h.SecurityOpt, []string{"no-new-privileges"}) || !h.NoNewPrivileges {
				t.Errorf("unencrypted = %+v", h)
			}
		} else {
			if !reflect.DeepEqual(h.CapAdd, []string{"SYS_ADMIN"}) || h.NoNewPrivileges || slices.Contains(h.SecurityOpt, "no-new-privileges") ||
				!reflect.DeepEqual(h.SecurityOpt, docker.EncryptedSecurityOpts()) {
				t.Errorf("encrypted = %+v", h)
			}
			if !reflect.DeepEqual(podContainerHardening(podman, true).SecurityOpt, podman.EncryptedSecurityOpts()) {
				t.Error("podman encrypted MAC options")
			}
		}
	}
	if a, b := podContainerHardening(docker, false).Label, podContainerHardening(docker, true).Label; a == b || a == "" {
		t.Errorf("labels must differ and be set: %q %q", a, b)
	}
}

// TestPodHardeningNNPOnlyWhereRootExecsKeepCaps: Docker before Engine 25.0
// (or of unknown version) gives a uid-1000 container only a bounding set,
// which no-new-privileges would keep root execs from using.
func TestPodHardeningNNPOnlyWhereRootExecsKeepCaps(t *testing.T) {
	for v, want := range map[string]bool{"25.0.0": true, "28.1.1": true, "100.0": true, "24.0.9": false, "20.10.24": false, "": false, "bogus": false} {
		rt := DefaultDockerRuntimeInfo()
		rt.ServerVersion = v
		h := podContainerHardening(rt, false)
		if got := slices.Contains(h.SecurityOpt, "no-new-privileges"); got != want || h.NoNewPrivileges != want {
			t.Errorf("docker %q: no-new-privileges = %v (%v), want %v", v, got, h.NoNewPrivileges, want)
		}
		if got := strings.HasSuffix(h.Label, ":nnp"); got != want {
			t.Errorf("docker %q: label %q", v, h.Label)
		}
		if !slices.Contains(h.CapDrop, "NET_RAW") {
			t.Errorf("docker %q: NET_RAW kept: %v", v, h.CapDrop)
		}
	}
	if !podContainerHardening(RuntimeInfo{Kind: "podman", ServerVersion: "6.2.1"}, false).NoNewPrivileges {
		t.Error("podman: no no-new-privileges")
	}
}

// TestHasPodHardeningNeedsHostConfigWitness: the label can come from the
// image (forged), so reuse also needs the HostConfig only a create request
// sets: in Docker's form (the list as sent) or Podman's (drops relative to
// its defaults).
func TestHasPodHardeningNeedsHostConfigWitness(t *testing.T) {
	rt := DefaultDockerRuntimeInfo()
	rt.ServerVersion = "28.1.1"
	for _, enc := range []bool{false, true} {
		want := podContainerHardening(rt, enc)
		mk := func(drop, add, secopt []string) *ContainerInspect {
			var ci ContainerInspect
			ci.Config.Labels = map[string]string{podHardeningLabel: want.Label}
			ci.HostConfig.CapDrop, ci.HostConfig.CapAdd, ci.HostConfig.SecurityOpt = drop, add, secopt
			return &ci
		}
		var podmanAdd []string
		if enc {
			podmanAdd = []string{"CAP_SYS_ADMIN"}
		}
		ok := []*ContainerInspect{
			mk(want.CapDrop, want.CapAdd, want.SecurityOpt),
			// Podman: only the drops from its default set, CAP_ prefixed.
			mk([]string{"CAP_FSETID", "CAP_KILL", "CAP_NET_BIND_SERVICE", "CAP_SETFCAP", "CAP_SETPCAP", "CAP_SYS_CHROOT"}, podmanAdd, want.SecurityOpt),
		}
		for i, ci := range ok {
			if !hasPodHardening(ci, want) {
				t.Errorf("enc=%v ok[%d] rejected: %+v", enc, i, ci.HostConfig)
			}
		}
		bad := map[string]*ContainerInspect{
			"forged label, legacy caps": mk(nil, nil, nil),
			"forged label, legacy enc":  mk(nil, []string{"SYS_ADMIN"}, want.SecurityOpt),
			"drop ALL":                  mk([]string{"ALL"}, want.CapAdd, want.SecurityOpt),
			"kept cap dropped":          mk(append([]string{"CHOWN"}, want.CapDrop...), want.CapAdd, want.SecurityOpt),
			"extra cap added":           mk(want.CapDrop, append([]string{"NET_RAW"}, want.CapAdd...), want.SecurityOpt),
			"no label": func() *ContainerInspect {
				c := mk(want.CapDrop, want.CapAdd, want.SecurityOpt)
				c.Config.Labels = nil
				return c
			}(),
		}
		if !enc {
			bad["no nnp"] = mk(want.CapDrop, want.CapAdd, nil)
		} else {
			bad["no SYS_ADMIN"] = mk(want.CapDrop, nil, want.SecurityOpt)
		}
		for name, ci := range bad {
			if hasPodHardening(ci, want) {
				t.Errorf("enc=%v %s accepted", enc, name)
			}
		}
	}
	if hasPodHardening(nil, podContainerHardening(rt, false)) {
		t.Error("nil inspect accepted")
	}
}

// TestPodContainerDropsCapsAndRecreatesUnhardened: a Pod container is created
// with the hardening profile and its label, is reused while it carries it,
// and one made before (no label), with another profile, or with a label but
// no hardened HostConfig (an image's forged label) is recreated, in every
// egress mode, on Docker and Podman, whether or not the manager still holds
// the container's ID (each reuse path).
func TestPodContainerDropsCapsAndRecreatesUnhardened(t *testing.T) {
	for _, rtName := range []string{"docker", "podman"} {
		for _, mode := range []string{model.EgressModeStandard, model.EgressModeStrict, model.EgressModeOffline} {
			for _, restart := range []bool{true, false} {
				name := rtName + "/" + mode + "/kept-state"
				if restart {
					name = rtName + "/" + mode + "/restart"
				}
				t.Run(name, func(t *testing.T) {
					testPodHardeningReuse(t, rtName, mode, restart)
				})
			}
		}
	}
}

func testPodHardeningReuse(t *testing.T, rtName, mode string, restart bool) {
	m, f := newTestManager(t, "", func(c *config.Config) {
		if rtName == "podman" {
			c.ContainerRuntime = "podman"
		}
	})
	f.mu.Lock()
	f.podmanInspect = rtName == "podman"
	f.mu.Unlock()
	if rtName == "docker" {
		// A current Engine (the fake has no GET /info).
		rt := DefaultDockerRuntimeInfo()
		rt.ServerVersion = "28.1.1"
		m.rtMu.Lock()
		m.rtInfo, m.rtCached = rt, true
		m.rtMu.Unlock()
	}
	pod := testPod("caps")
	pod.EgressPolicy = &model.PodEgressPolicy{Mode: mode}
	ctx := context.Background()
	want := podContainerHardening(m.RuntimeInfo(ctx), false)
	if !want.NoNewPrivileges {
		t.Fatalf("profile without no-new-privileges: %+v", want)
	}
	forget := func() {
		if restart {
			m.mu.Lock()
			m.pods = map[string]*podState{}
			m.mu.Unlock()
		}
	}
	podID := func() string {
		f.mu.Lock()
		defer f.mu.Unlock()
		if c := f.containers[PodContainerName(pod)]; c != nil {
			return c.id
		}
		return ""
	}
	if err := m.EnsurePodResources(ctx, pod); err != nil {
		t.Fatalf("EnsurePodResources: %v", err)
	}
	f.mu.Lock()
	c := f.containers[PodContainerName(pod)]
	if !reflect.DeepEqual(c.capDrop, want.CapDrop) || len(c.capAdd) != 0 ||
		!reflect.DeepEqual(c.securityOpt, []string{"no-new-privileges"}) || c.labels[podHardeningLabel] != want.Label {
		t.Errorf("pod container caps drop=%v add=%v secopt=%v labels=%v, want %+v", c.capDrop, c.capAdd, c.securityOpt, c.labels, want)
	}
	if !slices.Contains(c.capDrop, "NET_RAW") {
		t.Errorf("NET_RAW not dropped: drop=%v", c.capDrop)
	}
	f.mu.Unlock()
	first := podID()

	// Reused while it carries the current profile.
	forget()
	if err := m.EnsurePodResources(ctx, pod); err != nil {
		t.Fatalf("re-ensure: %v", err)
	}
	if got := podID(); got != first {
		t.Fatalf("hardened Pod recreated: %s -> %s", first, got)
	}

	for name, mutate := range map[string]func(c *fakeContainer){
		"legacy (no label, default caps)": func(c *fakeContainer) {
			c.labels, c.capDrop, c.capAdd, c.securityOpt = nil, nil, nil, nil
		},
		"another profile": func(c *fakeContainer) { c.labels = map[string]string{podHardeningLabel: "v0:caps=ALL"} },
		"forged label, default caps": func(c *fakeContainer) {
			c.labels = map[string]string{podHardeningLabel: want.Label}
			c.capDrop, c.capAdd, c.securityOpt = nil, nil, nil
		},
		"forged label, caps but no nnp": func(c *fakeContainer) {
			c.labels = map[string]string{podHardeningLabel: want.Label}
			c.securityOpt = nil
		},
	} {
		f.mu.Lock()
		mutate(f.containers[PodContainerName(pod)])
		f.mu.Unlock()
		before := podID()
		forget()
		if err := m.EnsurePodResources(ctx, pod); err != nil {
			t.Fatalf("%s: ensure: %v", name, err)
		}
		if got := podID(); got == before {
			t.Fatalf("%s: unhardened Pod reused", name)
		}
		f.mu.Lock()
		c := f.containers[PodContainerName(pod)]
		if c.labels[podHardeningLabel] != want.Label || !reflect.DeepEqual(c.capDrop, want.CapDrop) || !reflect.DeepEqual(c.securityOpt, want.SecurityOpt) {
			t.Errorf("%s: recreated Pod labels=%v drop=%v secopt=%v", name, c.labels, c.capDrop, c.securityOpt)
		}
		f.mu.Unlock()
	}
}

// TestRuntimeInfoRetriesFailedProbe: a failed GET /info probe's Docker
// fallback is not cached for good.
func TestRuntimeInfoRetriesFailedProbe(t *testing.T) {
	m, _ := newTestManager(t, "", nil) // the fake has no GET /info: the probe fails
	ctx := context.Background()
	if rt := m.RuntimeInfo(ctx); rt.IsPodman() || rt.Probed {
		t.Fatalf("fallback = %+v", rt)
	}
	m.rtMu.Lock()
	retry := m.rtRetryAt
	m.rtMu.Unlock()
	if retry.IsZero() {
		t.Fatal("failed probe cached for good (no retry time)")
	}
	// Once due, the probe runs again; a forced runtime still applies.
	m.cfg.ContainerRuntime = "podman"
	m.rtMu.Lock()
	m.rtRetryAt = retry.Add(-2 * runtimeProbeRetry)
	m.rtMu.Unlock()
	if rt := m.RuntimeInfo(ctx); !rt.IsPodman() {
		t.Fatalf("probe not retried: %+v", rt)
	}
}
