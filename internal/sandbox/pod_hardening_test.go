package sandbox

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"log"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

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
			if !reflect.DeepEqual(o.CapDrop, h.CapDrop) || !reflect.DeepEqual(o.CapAdd, h.CapAdd) || strings.Replace(o.Label, ":nnp", "", 1) != strings.Replace(h.Label, ":nnp", "", 1) {
				t.Errorf("enc=%v: profile for %+v = %+v, differs from docker's %+v", enc, rt, o, h)
			}
		}
		if slices.Contains(h.CapDrop, "ALL") {
			t.Errorf("enc=%v: CapDrop ALL", enc)
		}
		for _, c := range podKeptCaps() {
			if slices.Contains(h.CapDrop, c) {
				t.Errorf("enc=%v drops kept %s", enc, c)
			}
		}
		for _, c := range []string{"NET_RAW", "NET_ADMIN", "MKNOD", "SETFCAP", "SETPCAP", "SYS_PTRACE", "AUDIT_WRITE", "KILL", "NET_BIND_SERVICE", "SYS_CHROOT", "FSETID"} {
			if !slices.Contains(h.CapDrop, c) {
				t.Errorf("enc=%v keeps %s", enc, c)
			}
		}
		// Encrypted or not, the Pod has the same profile (backlog #103: the
		// crypt helper mounts the workspace): nothing added, SETUID, SETGID,
		// FOWNER and SYS_ADMIN dropped, no-new-privileges, no MAC opt-out.
		if len(h.CapAdd) != 0 || !reflect.DeepEqual(h.SecurityOpt, []string{"no-new-privileges"}) || !h.NoNewPrivileges {
			t.Errorf("enc=%v = %+v", enc, h)
		}
		for _, c := range []string{"SETUID", "SETGID", "FOWNER", "SYS_ADMIN"} {
			if !slices.Contains(h.CapDrop, c) {
				t.Errorf("enc=%v keeps %s", enc, c)
			}
		}
	}
	plain, enc := podContainerHardening(docker, false), podContainerHardening(docker, true)
	if !reflect.DeepEqual(plain.CapDrop, enc.CapDrop) || !reflect.DeepEqual(plain.SecurityOpt, enc.SecurityOpt) {
		t.Errorf("encrypted profile %+v differs from unencrypted %+v", enc, plain)
	}
	// The label still tells them apart, and an in-Pod-mount (v1) encrypted
	// container is recreated.
	if plain.Label == enc.Label || plain.Label == "" || !strings.HasPrefix(enc.Label, "v2:") || !strings.HasSuffix(enc.Label, ":encext") {
		t.Errorf("labels: unencrypted %q, encrypted %q", plain.Label, enc.Label)
	}
	if old := "v1:caps=CHOWN,DAC_OVERRIDE,FOWNER,SETGID,SETUID,SYS_ADMIN"; enc.Label == old {
		t.Error("encrypted label unchanged from the in-Pod mount profile")
	}
	// SELinux hosts (untested stop-gap): label=disable on the encrypted Pod
	// only.
	sel := RuntimeInfo{Kind: "podman", SELinux: true}
	if h := podContainerHardening(sel, true); !slices.Contains(h.SecurityOpt, "label=disable") || !slices.Contains(h.SecurityOpt, "no-new-privileges") || !strings.HasSuffix(h.Label, ":nolabel") {
		t.Errorf("selinux encrypted = %+v", h)
	}
	if h := podContainerHardening(sel, false); slices.Contains(h.SecurityOpt, "label=disable") {
		t.Errorf("selinux unencrypted = %+v", h)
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
		bad["no nnp"] = mk(want.CapDrop, want.CapAdd, nil)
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

// TestHasPodHardeningRejectsForgedLegacyWithoutNNP (review W2): on a Docker
// older than 25.0 or of unknown version the profile has no
// no-new-privileges, so a container made before the profile, from an image
// with a forged label, is rejected by the empty CapDrop alone; in unit form
// and through ensure (the fake has no GET /info: version unknown).
func TestHasPodHardeningRejectsForgedLegacyWithoutNNP(t *testing.T) {
	for _, v := range []string{"24.0.9", "20.10.24", ""} {
		rt := DefaultDockerRuntimeInfo()
		rt.ServerVersion = v
		for _, enc := range []bool{false, true} {
			want := podContainerHardening(rt, enc)
			if want.NoNewPrivileges {
				t.Fatalf("docker %q enc=%v: profile sets no-new-privileges", v, enc)
			}
			var legacy ContainerInspect
			legacy.Config.Labels = map[string]string{podHardeningLabel: want.Label}
			legacy.HostConfig.CapAdd = want.CapAdd // a legacy encrypted Pod added SYS_ADMIN too
			legacy.HostConfig.SecurityOpt = want.SecurityOpt
			if hasPodHardening(&legacy, want) {
				t.Errorf("docker %q enc=%v: forged legacy container (empty CapDrop) accepted", v, enc)
			}
			legacy.HostConfig.CapDrop = want.CapDrop
			if !hasPodHardening(&legacy, want) {
				t.Errorf("docker %q enc=%v: hardened container rejected", v, enc)
			}
		}
	}

	m, f := newTestManager(t, "", nil)
	ctx := context.Background()
	pod := testPod("w2")
	pod.EgressPolicy = &model.PodEgressPolicy{Mode: model.EgressModeOffline}
	want := podContainerHardening(m.RuntimeInfo(ctx), false)
	if want.NoNewPrivileges {
		t.Fatalf("unknown Docker version got no-new-privileges: %+v", want)
	}
	if err := m.EnsurePodResources(ctx, pod); err != nil {
		t.Fatal(err)
	}
	f.mu.Lock()
	c := f.containers[PodContainerName(pod)]
	first := c.id
	c.capDrop, c.capAdd, c.securityOpt = nil, nil, nil // label kept: the image's forged one
	f.mu.Unlock()
	if err := m.EnsurePodResources(ctx, pod); err != nil {
		t.Fatal(err)
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if c := f.containers[PodContainerName(pod)]; c.id == first || !reflect.DeepEqual(c.capDrop, want.CapDrop) {
		t.Errorf("forged legacy container reused (id %s -> %s, drop %v)", first, c.id, c.capDrop)
	}
}

// TestHasPodHardeningCapPrefixedNames (review W7): capability names reported
// with a CAP_ prefix, in any case or order, are matched as the bare names.
func TestHasPodHardeningCapPrefixedNames(t *testing.T) {
	rt := RuntimeInfo{Kind: "podman"}
	prefix := func(caps []string) []string {
		out := make([]string, 0, len(caps))
		for i := len(caps) - 1; i >= 0; i-- {
			out = append(out, "cap_"+strings.ToLower(caps[i]))
		}
		return out
	}
	for _, enc := range []bool{false, true} {
		want := podContainerHardening(rt, enc)
		var ci ContainerInspect
		ci.Config.Labels = map[string]string{podHardeningLabel: want.Label}
		ci.HostConfig.CapDrop = prefix(want.CapDrop)
		ci.HostConfig.CapAdd = prefix(want.CapAdd)
		ci.HostConfig.SecurityOpt = want.SecurityOpt
		if !hasPodHardening(&ci, want) {
			t.Errorf("enc=%v: CAP_-prefixed names rejected: %+v", enc, ci.HostConfig)
		}
		ci.HostConfig.CapDrop = append(ci.HostConfig.CapDrop, "CAP_CHOWN")
		if hasPodHardening(&ci, want) {
			t.Errorf("enc=%v: CAP_CHOWN (kept) dropped but accepted", enc)
		}
		ci.HostConfig.CapDrop = prefix(want.CapDrop)
		ci.HostConfig.CapAdd = append(prefix(want.CapAdd), "CAP_NET_RAW")
		if hasPodHardening(&ci, want) {
			t.Errorf("enc=%v: CAP_NET_RAW added but accepted", enc)
		}
	}
}

// TestHardeningMismatchOfNewContainerWarnsOnce: an engine whose default
// capability set makes every new container fail the hardening check (a
// custom Podman default_capabilities: inspect reports no drops) recreates the
// Pod on each ensure; Ratchet says so in the log, once per Pod.
func TestHardeningMismatchOfNewContainerWarnsOnce(t *testing.T) {
	m, f := newTestManager(t, "", func(c *config.Config) { c.ContainerRuntime = "podman" })
	f.mu.Lock()
	f.podmanInspect = true
	f.inspectCaps = func(*fakeContainer) ([]string, []string) { return nil, nil }
	f.mu.Unlock()
	var buf strings.Builder
	prev := log.Writer()
	log.SetOutput(&buf)
	defer log.SetOutput(prev)

	ctx := context.Background()
	pod := testPod("defcaps")
	pod.EgressPolicy = &model.PodEgressPolicy{Mode: model.EgressModeOffline}
	var ids []string
	for i := 0; i < 3; i++ {
		if err := m.EnsurePodResources(ctx, pod); err != nil {
			t.Fatalf("ensure %d: %v", i, err)
		}
		f.mu.Lock()
		ids = append(ids, f.containers[PodContainerName(pod)].id)
		f.mu.Unlock()
	}
	if ids[0] == ids[1] || ids[1] == ids[2] {
		t.Fatalf("container reused despite failing the check: %v", ids)
	}
	if n := strings.Count(buf.String(), "capability-hardening check"); n != 1 {
		t.Errorf("hardening warnings = %d, want 1; log:\n%s", n, buf.String())
	}
	if !strings.Contains(buf.String(), `Pod "defcaps"`) || !strings.Contains(buf.String(), "default_capabilities") {
		t.Errorf("warning lacks the Pod or the hint:\n%s", buf.String())
	}

	// A healthy engine never warns.
	m2, _ := newTestManager(t, "", nil)
	buf.Reset()
	pod2 := testPod("healthy")
	if err := m2.EnsurePodResources(ctx, pod2); err != nil {
		t.Fatal(err)
	}
	if strings.Contains(buf.String(), "capability-hardening check") {
		t.Errorf("healthy engine warned:\n%s", buf.String())
	}
}

// TestEncryptedPodRefusedOnPodman (backlog #102): on Podman (forced or
// identified by GET /version) and on an engine identified by neither probe,
// an unlocked encrypted Pod is never booted: ensure fails with
// model.ErrEncryptedPodsUnavailable, an old container (holding SYS_ADMIN) is
// removed, no container is created, the volume is left alone, and the
// refusal is in the VM status. Docker (identified by /version, or forced
// when both probes fail) boots it with SYS_ADMIN as before.
func TestEncryptedPodRefusedOnPodman(t *testing.T) {
	for _, tc := range []struct {
		name    string
		forced  string // RATCHET_CONTAINER_RUNTIME
		version string // fake GET /version answer
		refused string // substring of the reason; "" = boots
	}{
		{"forced podman", "podman", "", "not available on Podman"},
		{"podman via /version", "", "podman", "not available on Podman"},
		{"unidentified", "", "none", "could not identify the container engine"},
		{"docker via /version", "", "docker", ""},
		{"forced docker, unidentified", "docker", "none", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			m, f := newTestManager(t, "", func(c *config.Config) { c.ContainerRuntime = tc.forced })
			f.mu.Lock()
			f.versionKind = tc.version
			f.mu.Unlock()
			pod := testPod("encrt")
			pod.Encrypted = true
			pod.EgressPolicy = &model.PodEgressPolicy{Mode: model.EgressModeOffline}
			m.SetKeyring(&fakeKeyring{deks: map[string][]byte{pod.ID: bytes.Repeat([]byte{0xab}, 32)}})
			var last model.PodVMStatus
			m.SetVMStatusCallback(func(st model.PodVMStatus) { last = st })
			ctx := context.Background()

			// A container from before the refusal, holding SYS_ADMIN, and
			// the Pod's existing volume.
			f.mu.Lock()
			f.volumes[PodVolumeName(pod)] = true
			f.mu.Unlock()
			if tc.refused != "" {
				f.mu.Lock()
				f.nextCID++
				old := &fakeContainer{id: fmt.Sprintf("old-%d", f.nextCID), name: PodContainerName(pod), running: true, capAdd: []string{"SYS_ADMIN"}}
				f.containers[old.name], f.byID[old.id] = old, old
				f.mu.Unlock()
			}

			err := m.EnsurePodResources(ctx, pod)
			avail := m.EncryptedPodsAvailable(ctx)
			st, serr := m.PodStatus(ctx, pod)
			if serr != nil {
				t.Fatalf("PodStatus: %v", serr)
			}
			f.mu.Lock()
			c := f.containers[PodContainerName(pod)]
			volKept := f.volumes[PodVolumeName(pod)]
			f.mu.Unlock()
			if !volKept {
				t.Fatal("volume removed")
			}
			if tc.refused == "" {
				if err != nil || avail != nil || st.Error != "" {
					t.Fatalf("Docker: ensure=%v available=%v status error=%q", err, avail, st.Error)
				}
				if c == nil || !f.has(PodCryptHelperName(pod)) {
					t.Fatalf("Docker: encrypted Pod container %+v", c)
				}
				return
			}
			if !errors.Is(err, model.ErrEncryptedPodsUnavailable) || !strings.Contains(err.Error(), tc.refused) {
				t.Fatalf("ensure = %v, want refusal %q", err, tc.refused)
			}
			if !errors.Is(avail, model.ErrEncryptedPodsUnavailable) || avail.Error() != err.Error() {
				t.Fatalf("EncryptedPodsAvailable = %v", avail)
			}
			if c != nil {
				t.Fatalf("container left or created: %+v", c)
			}
			if !strings.Contains(st.Error, tc.refused) || !strings.Contains(last.Error, tc.refused) {
				t.Fatalf("status error %q, callback %+v", st.Error, last)
			}
		})
	}
}

// TestRuntimeInfoIdentifiesEngine (#102 review): the engine kind that gates
// encrypted Pods is identified from GET /info and GET /version, each of
// Podman's signals (headers, "Podman Engine" component) counting alone, and
// /info's own success marks the kind known.
func TestRuntimeInfoIdentifiesEngine(t *testing.T) {
	for _, tc := range []struct {
		name, info, version string
		kind                string
		known               bool
	}{
		{"docker /info", "docker", "docker", "docker", true},
		{"docker /info, /version blocked", "docker", "none", "docker", true},
		{"podman /info headers", "podman", "none", "podman", true},
		// Real Podman 6.2.1 /info has no marker in its body: a proxy that
		// strips the headers must not make it Docker.
		{"podman /info stripped, /version components", "podman-stripped", "podman-components", "podman", true},
		{"podman /info stripped, /version headers", "podman-stripped", "podman-headers", "podman", true},
		{"no /info, /version docker", "", "docker", "docker", true},
		{"no /info, /version podman headers only", "", "podman-headers", "podman", true},
		{"no /info, /version podman components only", "", "podman-components", "podman", true},
		{"no /info, /version names no version", "", "empty", "docker", false},
		{"no /info, no /version", "", "none", "docker", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			m, f := newTestManager(t, "", nil)
			f.mu.Lock()
			f.infoKind, f.versionKind = tc.info, tc.version
			f.mu.Unlock()
			rt := m.RuntimeInfo(context.Background())
			if rt.Kind != tc.kind || rt.KindKnown != tc.known {
				t.Fatalf("RuntimeInfo = kind %q known %v, want %q %v (%+v)", rt.Kind, rt.KindKnown, tc.kind, tc.known, rt)
			}
			if want := tc.kind == "docker" && tc.known; (rt.EncryptedPodsUnavailableReason() == "") != want {
				t.Fatalf("encrypted Pods available = %v, want %v", rt.EncryptedPodsUnavailableReason() == "", want)
			}
		})
	}
}

// TestRuntimeInfoSurvivesFailedProbe (#102 review F2): a probe made with a
// cancelled request context still identifies the engine, and a failed
// re-probe keeps the kind last identified instead of turning unknown (which
// would refuse encrypted Pods on Docker).
func TestRuntimeInfoSurvivesFailedProbe(t *testing.T) {
	m, f := newTestManager(t, "", nil) // no /info; /version answers as Docker
	cctx, cancel := context.WithCancel(context.Background())
	cancel()
	if rt := m.RuntimeInfo(cctx); !rt.KindKnown || rt.IsPodman() {
		t.Fatalf("probe with a cancelled context: %+v", rt)
	}
	f.mu.Lock()
	f.versionKind = "none" // e.g. the daemon restarting
	f.mu.Unlock()
	m.rtMu.Lock()
	m.rtRetryAt = time.Now().Add(-time.Second)
	m.rtMu.Unlock()
	rt := m.RuntimeInfo(context.Background())
	if !rt.KindKnown || rt.IsPodman() || rt.EncryptedPodsUnavailableReason() != "" {
		t.Fatalf("failed re-probe lost the identified kind: %+v", rt)
	}
	m.rtMu.Lock()
	retry := m.rtRetryAt
	m.rtMu.Unlock()
	if retry.IsZero() {
		t.Fatal("failed re-probe cached for good")
	}
}

// TestEncryptedPodUnknownEngineKeepsRunningContainer (#102 review F2): when
// the engine cannot be identified, an encrypted Pod's running container
// (created while it was identified) is reused, not torn down; only a new
// container is refused.
func TestEncryptedPodUnknownEngineKeepsRunningContainer(t *testing.T) {
	m, f := newTestManager(t, "", nil)
	pod := testPod("encunk")
	pod.Encrypted = true
	pod.EgressPolicy = &model.PodEgressPolicy{Mode: model.EgressModeOffline}
	m.SetKeyring(&fakeKeyring{deks: map[string][]byte{pod.ID: bytes.Repeat([]byte{0xab}, 32)}})
	ctx := context.Background()
	if err := m.EnsurePodResources(ctx, pod); err != nil {
		t.Fatalf("boot on Docker: %v", err)
	}
	cid := func() string {
		f.mu.Lock()
		defer f.mu.Unlock()
		if c := f.containers[PodContainerName(pod)]; c != nil {
			return c.id
		}
		return ""
	}
	first := cid()
	// The engine turns unidentified (as at a start with the daemon down).
	m.rtMu.Lock()
	m.rtInfo = DefaultDockerRuntimeInfo()
	m.rtRetryAt = time.Now().Add(time.Hour)
	m.rtMu.Unlock()
	if err := m.EnsurePodResources(ctx, pod); err != nil {
		t.Fatalf("ensure with a running container on an unidentified engine: %v", err)
	}
	if got := cid(); got != first {
		t.Fatalf("running container replaced: %s -> %s", first, got)
	}
	// Once it is gone, no new one is created.
	f.mu.Lock()
	delete(f.byID, first)
	delete(f.containers, PodContainerName(pod))
	f.mu.Unlock()
	err := m.EnsurePodResources(ctx, pod)
	if !errors.Is(err, model.ErrEncryptedPodsUnavailable) || !strings.Contains(err.Error(), "could not identify") {
		t.Fatalf("new container on an unidentified engine: %v", err)
	}
	if got := cid(); got != "" {
		t.Fatalf("container created: %s", got)
	}
}

// TestEncryptedPodOnPodmanRefusedBeforeKeyRead: on Podman the refusal comes
// before the Pod's DEK is taken from the keyring.
func TestEncryptedPodOnPodmanRefusedBeforeKeyRead(t *testing.T) {
	m, _ := newTestManager(t, "", func(c *config.Config) { c.ContainerRuntime = "podman" })
	pod := testPod("enckey")
	pod.Encrypted = true
	kr := &fakeKeyring{deks: map[string][]byte{pod.ID: bytes.Repeat([]byte{0xab}, 32)}}
	m.SetKeyring(kr)
	if err := m.EnsurePodResources(context.Background(), pod); !errors.Is(err, model.ErrEncryptedPodsUnavailable) {
		t.Fatalf("ensure = %v", err)
	}
	kr.mu.Lock()
	defer kr.mu.Unlock()
	if kr.gets != 0 {
		t.Fatalf("DEK read %d times before the refusal", kr.gets)
	}
}

// TestDockerOverrideLosesToPodmanProbe: RATCHET_CONTAINER_RUNTIME=docker
// counts for encrypted Pods only while no probe has identified the engine. A
// probe that says Podman (by /info headers or by /version) wins: the
// disagreement is logged once, the refusal does not suggest the override as
// the remedy, an old container is torn down and the DEK is never read.
func TestDockerOverrideLosesToPodmanProbe(t *testing.T) {
	for _, tc := range []struct{ name, info, version string }{
		{"podman /version", "", "podman"},
		{"podman /info headers", "podman", "none"},
		{"podman /info stripped, /version components", "podman-stripped", "podman-components"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var buf bytes.Buffer
			prev := log.Writer()
			log.SetOutput(&buf)
			defer log.SetOutput(prev)

			m, f := newTestManager(t, "", func(c *config.Config) { c.ContainerRuntime = "docker" })
			f.mu.Lock()
			f.infoKind, f.versionKind = tc.info, tc.version
			f.mu.Unlock()
			ctx := context.Background()
			rt := m.RuntimeInfo(ctx)
			if rt.IsPodman() || rt.ProbedKind != "podman" || !rt.PodmanIdentified() {
				t.Fatalf("RuntimeInfo = %+v, want Kind docker (override) probed podman", rt)
			}
			reason := rt.EncryptedPodsUnavailableReason()
			if !strings.Contains(reason, "not available on Podman") || strings.Contains(reason, "set RATCHET_CONTAINER_RUNTIME") {
				t.Fatalf("reason = %q", reason)
			}
			pod := testPod("encovr")
			pod.Encrypted = true
			kr := &fakeKeyring{deks: map[string][]byte{pod.ID: bytes.Repeat([]byte{0xab}, 32)}}
			m.SetKeyring(kr)
			f.mu.Lock()
			old := &fakeContainer{id: "old-ovr", name: PodContainerName(pod), running: true, capAdd: []string{"SYS_ADMIN"}}
			f.containers[old.name], f.byID[old.id] = old, old
			f.mu.Unlock()
			err := m.EnsurePodResources(ctx, pod)
			if !errors.Is(err, model.ErrEncryptedPodsUnavailable) || err.Error() != reason {
				t.Fatalf("ensure = %v", err)
			}
			if aerr := m.EncryptedPodsAvailable(ctx); !errors.Is(aerr, model.ErrEncryptedPodsUnavailable) {
				t.Fatalf("EncryptedPodsAvailable = %v", aerr)
			}
			f.mu.Lock()
			left := f.containers[PodContainerName(pod)]
			f.mu.Unlock()
			kr.mu.Lock()
			gets := kr.gets
			kr.mu.Unlock()
			if left != nil || gets != 0 {
				t.Fatalf("container left %+v, DEK reads %d", left, gets)
			}
			// Asked again after the retry time, it warns only once.
			m.rtMu.Lock()
			m.rtCached = false
			m.rtMu.Unlock()
			_ = m.RuntimeInfo(ctx)
			if n := strings.Count(buf.String(), "RATCHET_CONTAINER_RUNTIME=docker, but the container engine"); n != 1 {
				t.Fatalf("disagreement warnings = %d, log %q", n, buf.String())
			}
		})
	}
}

// TestEncryptedBootFreshProbeRefusesPodman: just before an encrypted Pod's
// container is created the engine is asked afresh; a cached Docker
// identification does not let a container with SYS_ADMIN be created on an
// engine that now says Podman. On Docker the fresh probe lets it boot.
func TestEncryptedBootFreshProbeRefusesPodman(t *testing.T) {
	for _, version := range []string{"podman", "podman-components", "docker", "none"} {
		t.Run(version, func(t *testing.T) {
			m, f := newTestManager(t, "", nil)
			ctx := context.Background()
			if rt := m.RuntimeInfo(ctx); !rt.KindKnown || rt.IsPodman() {
				t.Fatalf("cached kind not Docker: %+v", rt)
			}
			f.mu.Lock()
			f.versionKind = version
			f.mu.Unlock()
			pod := testPod("encfresh")
			pod.Encrypted = true
			pod.EgressPolicy = &model.PodEgressPolicy{Mode: model.EgressModeOffline}
			m.SetKeyring(&fakeKeyring{deks: map[string][]byte{pod.ID: bytes.Repeat([]byte{0xab}, 32)}})
			var last model.PodVMStatus
			m.SetVMStatusCallback(func(st model.PodVMStatus) { last = st })
			err := m.EnsurePodResources(ctx, pod)
			f.mu.Lock()
			c := f.containers[PodContainerName(pod)]
			f.mu.Unlock()
			if strings.HasPrefix(version, "podman") {
				if !errors.Is(err, model.ErrEncryptedPodsUnavailable) || !strings.Contains(err.Error(), "not available on Podman") {
					t.Fatalf("ensure = %v", err)
				}
				if c != nil || !strings.Contains(last.Error, "not available on Podman") {
					t.Fatalf("container %+v, status %+v", c, last)
				}
				return
			}
			// Docker, or a failed fresh probe (the cached kind stands).
			if err != nil || c == nil || !f.has(PodCryptHelperName(pod)) {
				t.Fatalf("ensure = %v, container %+v", err, c)
			}
		})
	}
}
