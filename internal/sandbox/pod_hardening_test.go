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

	h := podContainerHardening(docker, false)
	if !reflect.DeepEqual(h.CapDrop, []string{"ALL"}) || !reflect.DeepEqual(h.CapAdd, []string{"CHOWN", "DAC_OVERRIDE"}) ||
		!reflect.DeepEqual(h.SecurityOpt, []string{"no-new-privileges"}) {
		t.Errorf("docker unencrypted = %+v", h)
	}
	he := podContainerHardening(docker, true)
	if !reflect.DeepEqual(he.CapDrop, []string{"ALL"}) ||
		!reflect.DeepEqual(he.CapAdd, []string{"CHOWN", "DAC_OVERRIDE", "FOWNER", "SETGID", "SETUID", "SYS_ADMIN"}) ||
		slices.Contains(he.SecurityOpt, "no-new-privileges") || !reflect.DeepEqual(he.SecurityOpt, docker.EncryptedSecurityOpts()) {
		t.Errorf("docker encrypted = %+v", he)
	}
	if h.Label == he.Label || h.Label == "" {
		t.Errorf("labels must differ and be set: %q %q", h.Label, he.Label)
	}

	// Podman grants CapAdd to uid 1000 as ambient capabilities: keep the
	// defaults it needs by dropping everything else, add nothing but
	// SYS_ADMIN for encrypted Pods.
	for _, enc := range []bool{false, true} {
		hp := podContainerHardening(podman, enc)
		for _, c := range podKeptCaps(enc) {
			if slices.Contains(hp.CapDrop, c) {
				t.Errorf("podman enc=%v drops kept %s", enc, c)
			}
		}
		for _, c := range []string{"NET_RAW", "NET_ADMIN", "MKNOD", "SETFCAP", "SETPCAP", "SYS_PTRACE", "AUDIT_WRITE", "KILL", "NET_BIND_SERVICE", "SYS_CHROOT", "FSETID"} {
			if !slices.Contains(hp.CapDrop, c) {
				t.Errorf("podman enc=%v keeps %s", enc, c)
			}
		}
		if !enc && (len(hp.CapAdd) != 0 || !slices.Contains(hp.CapDrop, "SETUID") || !reflect.DeepEqual(hp.SecurityOpt, []string{"no-new-privileges"})) {
			t.Errorf("podman unencrypted = %+v", hp)
		}
		if enc && (!reflect.DeepEqual(hp.CapAdd, []string{"SYS_ADMIN"}) || slices.Contains(hp.SecurityOpt, "no-new-privileges")) {
			t.Errorf("podman encrypted = %+v", hp)
		}
		if want := podContainerHardening(docker, enc).Label; hp.Label != want {
			t.Errorf("podman enc=%v label %q, want the runtime-independent %q", enc, hp.Label, want)
		}
	}
}

// TestPodContainerDropsCapsAndRecreatesUnhardened: a Pod container is created
// with the hardening profile and its label, is reused while it carries it,
// and one made before (no label) or with another profile is recreated, in
// every egress mode, on Docker and Podman.
func TestPodContainerDropsCapsAndRecreatesUnhardened(t *testing.T) {
	for _, rtName := range []string{"docker", "podman"} {
		for _, mode := range []string{model.EgressModeStandard, model.EgressModeStrict, model.EgressModeOffline} {
			t.Run(rtName+"/"+mode, func(t *testing.T) {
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
				if !reflect.DeepEqual(c.capDrop, want.CapDrop) || !reflect.DeepEqual(c.capAdd, want.CapAdd) ||
					!reflect.DeepEqual(c.securityOpt, []string{"no-new-privileges"}) || !reflect.DeepEqual(want.SecurityOpt, c.securityOpt) || c.labels[podHardeningLabel] != want.Label {
					t.Errorf("pod container caps drop=%v add=%v secopt=%v labels=%v, want %+v", c.capDrop, c.capAdd, c.securityOpt, c.labels, want)
				}
				if slices.Contains(c.capAdd, "NET_RAW") || (rtName == "docker" && !slices.Contains(c.capDrop, "ALL")) ||
					(rtName == "podman" && !slices.Contains(c.capDrop, "NET_RAW")) {
					t.Errorf("NET_RAW not dropped: drop=%v add=%v", c.capDrop, c.capAdd)
				}
				f.mu.Unlock()
				first := podID()

				// Reused while it carries the current profile, after a restart too.
				m.mu.Lock()
				m.pods = map[string]*podState{}
				m.mu.Unlock()
				if err := m.EnsurePodResources(ctx, pod); err != nil {
					t.Fatalf("re-ensure: %v", err)
				}
				if got := podID(); got != first {
					t.Fatalf("hardened Pod recreated: %s -> %s", first, got)
				}

				// A container from before the profile (no label, default caps).
				for _, labels := range []map[string]string{nil, {podHardeningLabel: "v0:caps=ALL"}} {
					f.mu.Lock()
					c := f.containers[PodContainerName(pod)]
					c.labels, c.capDrop, c.capAdd, c.securityOpt = labels, nil, nil, nil
					f.mu.Unlock()
					before := podID()
					m.mu.Lock()
					m.pods = map[string]*podState{}
					m.mu.Unlock()
					if err := m.EnsurePodResources(ctx, pod); err != nil {
						t.Fatalf("ensure over unhardened Pod: %v", err)
					}
					if got := podID(); got == before {
						t.Fatalf("unhardened Pod (labels %v) reused", labels)
					}
					f.mu.Lock()
					c = f.containers[PodContainerName(pod)]
					if c.labels[podHardeningLabel] != want.Label || !reflect.DeepEqual(c.capDrop, want.CapDrop) {
						t.Errorf("recreated Pod labels=%v drop=%v", c.labels, c.capDrop)
					}
					f.mu.Unlock()
				}
			})
		}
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
		if got := slices.Contains(h.SecurityOpt, "no-new-privileges"); got != want {
			t.Errorf("docker %q: no-new-privileges = %v, want %v", v, got, want)
		}
		if got := strings.HasSuffix(h.Label, ":nnp"); got != want {
			t.Errorf("docker %q: label %q", v, h.Label)
		}
		if !reflect.DeepEqual(h.CapDrop, []string{"ALL"}) {
			t.Errorf("docker %q: caps not dropped: %v", v, h.CapDrop)
		}
	}
	if !slices.Contains(podContainerHardening(RuntimeInfo{Kind: "podman", ServerVersion: "6.2.1"}, false).SecurityOpt, "no-new-privileges") {
		t.Error("podman: no no-new-privileges")
	}
}
