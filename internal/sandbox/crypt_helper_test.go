package sandbox

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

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
			old, err := m.docker.InspectContainer(ctx, PodContainerName(pod))
			if err != nil {
				t.Fatal(err)
			}
			if h, err := m.docker.InspectContainer(ctx, PodCryptHelperName(pod)); err != nil || h.HostConfig.PidMode != "container:"+old.ID {
				t.Fatalf("crypt helper %+v, %v", h, err)
			}

			tc.run(t, m, f, kr, pod)

			f.mu.Lock()
			defer f.mu.Unlock()
			if len(f.removeRefused) > 0 {
				t.Fatalf("removals refused for a dependent helper: %v", f.removeRefused)
			}
			if c := f.containers[PodCryptHelperName(pod)]; c != nil && c.pidMode == "container:"+old.ID {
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

// bootEncryptedPod boots an unlocked encrypted Pod on a fake Docker 28.
func bootEncryptedPod(t *testing.T, mod func(*model.Pod)) (*SandboxManager, *fakeDocker, model.Pod, *[]model.PodVMStatus) {
	t.Helper()
	m, f := newTestManager(t, "", nil)
	f.mu.Lock()
	f.infoKind = "docker"
	f.mu.Unlock()
	pod := testPod("secret")
	pod.Encrypted = true
	if mod != nil {
		mod(&pod)
	}
	m.SetKeyring(&fakeKeyring{deks: map[string][]byte{pod.ID: bytes.Repeat([]byte{0xab}, 32)}})
	var sts []model.PodVMStatus
	m.SetVMStatusCallback(func(st model.PodVMStatus) { sts = append(sts, st) })
	return m, f, pod, &sts
}

// TestEncryptedPodBootProfile (backlog #103): the encrypted Pod container
// has exactly the unencrypted profile (no SYS_ADMIN, no /dev/fuse, no
// ciphertext volume, no-new-privileges) plus a read-only placeholder at
// /workspace, and its crypt helper is created exactly as planned, from the
// operator's image even when the Pod runs a custom one.
func TestEncryptedPodBootProfile(t *testing.T) {
	for _, mode := range []string{model.EgressModeOffline, model.EgressModeStandard} {
		t.Run(mode, func(t *testing.T) {
			m, f, pod, _ := bootEncryptedPod(t, func(p *model.Pod) {
				p.EgressPolicy = &model.PodEgressPolicy{Mode: mode}
				p.CPULimit = 1.5
				p.SandboxImage = "registry.example/custom:1"
				p.SandboxImageSetBy = "admin"
			})
			f.mu.Lock()
			f.images["registry.example/custom:1"] = true
			f.mu.Unlock()
			ctx := context.Background()
			if err := m.EnsurePodResources(ctx, pod); err != nil {
				t.Fatalf("ensure: %v", err)
			}
			rt := m.RuntimeInfo(ctx)
			plain := podContainerHardening(rt, false)
			f.mu.Lock()
			defer f.mu.Unlock()
			c, h := f.containers[PodContainerName(pod)], f.containers[PodCryptHelperName(pod)]
			if c == nil || h == nil {
				t.Fatalf("pod %v, helper %v", c, h)
			}
			if c.image != "registry.example/custom:1" || c.user != sandboxUserSpec {
				t.Errorf("pod image %q user %q", c.image, c.user)
			}
			if len(c.capAdd) != 0 || !slices.Equal(c.capDrop, plain.CapDrop) || !slices.Equal(c.securityOpt, []string{"no-new-privileges"}) ||
				len(c.devices) != 0 || len(c.binds) != 0 {
				t.Errorf("encrypted Pod container profile: add=%v drop=%v secopt=%v devices=%v binds=%v", c.capAdd, c.capDrop, c.securityOpt, c.devices, c.binds)
			}
			if got := c.tmpfs[workspaceDir]; got != encryptedWorkspacePlaceholderOpts || !strings.Contains(got, "ro") {
				t.Errorf("workspace placeholder tmpfs = %q", got)
			}
			if lbl := c.labels[podHardeningLabel]; lbl != podContainerHardening(rt, true).Label || !strings.HasSuffix(lbl, ":nnp:encext") {
				t.Errorf("pod hardening label = %q", lbl)
			}
			wantHelper := fakeContainer{
				image: "ratchet-sandbox:latest", user: sandboxRootUserSpec, workingDir: "/",
				entrypoint: []string{cryptmountPath}, cmd: []string{"supervise"},
				pidMode: "container:" + c.id, networkMode: "none", readonlyRootfs: true,
				capDrop: []string{"ALL"}, capAdd: cryptHelperCaps,
				binds:  []string{PodVolumeName(pod) + ":/cipher"},
				memory: 256 << 20, nanoCPUs: 1_500_000_000,
				env: rootExecEnv,
			}
			if h.image != wantHelper.image || h.user != wantHelper.user || h.workingDir != "/" ||
				!slices.Equal(h.entrypoint, wantHelper.entrypoint) || !slices.Equal(h.cmd, wantHelper.cmd) ||
				h.pidMode != wantHelper.pidMode || h.networkMode != "none" || !h.readonlyRootfs || h.init ||
				!slices.Equal(h.capDrop, wantHelper.capDrop) || !slices.Equal(h.capAdd, wantHelper.capAdd) ||
				!slices.Equal(h.binds, wantHelper.binds) || h.memory != wantHelper.memory || h.nanoCPUs != wantHelper.nanoCPUs ||
				!slices.Equal(h.env, wantHelper.env) {
				t.Errorf("crypt helper = %+v", h)
			}
			if len(h.devices) != 1 || h.devices[0].PathOnHost != "/dev/fuse" || h.devices[0].PathInContainer != "/dev/fuse" {
				t.Errorf("helper devices = %v", h.devices)
			}
			if !slices.Contains(h.securityOpt, "no-new-privileges") || !slices.Contains(h.securityOpt, "apparmor:unconfined") {
				t.Errorf("helper security options = %v", h.securityOpt)
			}
			if h.tmpfs["/run/cryptmount"] == "" {
				t.Errorf("helper tmpfs = %v", h.tmpfs)
			}
			if h.labels["ratchet.role"] != cryptHelperRole || h.labels[podHardeningLabel] != cryptHelperHardening || h.labels["ratchet.pod"] != podResourceKey(pod) {
				t.Errorf("helper labels = %v", h.labels)
			}
			// The volume key went in on the mount exec's stdin only.
			hexKey := strings.Repeat("ab", 32)
			var sawMount bool
			for _, ex := range f.cryptExecs {
				if strings.Contains(strings.Join(ex.cmd, " ")+strings.Join(ex.env, " "), hexKey) {
					t.Errorf("key in exec cmd/env: %+v", ex)
				}
				if len(ex.cmd) > 1 && ex.cmd[1] == "mount" {
					sawMount = true
					if strings.TrimSpace(ex.stdin) != hexKey {
						t.Errorf("mount stdin = %q", ex.stdin)
					}
				}
			}
			if !sawMount {
				t.Fatal("no cryptmount mount exec")
			}
			// Every exec in the helper is a rootShellExec running cryptmount
			// (clean environment, sentinel-checked), the mount's with stdin.
			// (f.mu is held.)
			for _, ex := range f.execs {
				if ex.container == nil || ex.container.name != PodCryptHelperName(pod) {
					continue
				}
				if !strings.Contains(rootExecScript(ex.cfg), cryptmountScript) || !slices.Equal(ex.cfg.Env, rootExecEnv) {
					t.Errorf("helper exec not a rootShellExec of cryptmount: %q env %q", ex.cfg.Cmd, ex.cfg.Env)
				}
				if strings.Contains(strings.Join(ex.cfg.Cmd, " ")+strings.Join(ex.cfg.Env, " "), hexKey) {
					t.Errorf("key in helper exec: %q", ex.cfg.Cmd)
				}
				if slices.Contains(ex.cfg.Cmd, "mount") && !ex.cfg.AttachStdin {
					t.Errorf("mount exec without stdin: %q", ex.cfg.Cmd)
				}
			}
			for _, x := range []*fakeContainer{c, h} {
				all := strings.Join(x.env, " ") + strings.Join(x.cmd, " ") + strings.Join(x.entrypoint, " ")
				for k, v := range x.labels {
					all += k + v
				}
				if strings.Contains(all, hexKey) {
					t.Errorf("key in container %s", x.name)
				}
			}
		})
	}
}

// TestEncryptedPodReuseNeedsLiveHelper: a running encrypted Pod is reused
// only with its current profile and a live crypt helper joined to it. An old
// in-Pod-mount (v1) container, a stopped helper or a dead mount recreate
// both, helper first.
func TestEncryptedPodReuseNeedsLiveHelper(t *testing.T) {
	for _, tc := range []struct {
		name   string
		break_ func(f *fakeDocker, pod model.Pod)
	}{
		{"healthy", nil},
		{"v1 label", func(f *fakeDocker, pod model.Pod) {
			f.containers[PodContainerName(pod)].labels[podHardeningLabel] = "v1:caps=CHOWN,DAC_OVERRIDE,FOWNER,SETGID,SETUID,SYS_ADMIN"
		}},
		{"helper stopped", func(f *fakeDocker, pod model.Pod) { f.containers[PodCryptHelperName(pod)].running = false }},
		{"mount dead", func(f *fakeDocker, pod model.Pod) { f.containers[PodContainerName(pod)].gocryptfsMounted = false }},
		{"helper joined elsewhere", func(f *fakeDocker, pod model.Pod) { f.containers[PodCryptHelperName(pod)].pidMode = "container:other" }},
		{"helper from another image", func(f *fakeDocker, pod model.Pod) {
			f.images["evil:1"] = true
			f.containers[PodCryptHelperName(pod)].image = "evil:1"
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			m, f, pod, _ := bootEncryptedPod(t, nil)
			ctx := context.Background()
			if err := m.EnsurePodResources(ctx, pod); err != nil {
				t.Fatal(err)
			}
			f.mu.Lock()
			oldID := f.containers[PodContainerName(pod)].id
			if tc.break_ != nil {
				tc.break_(f, pod)
			}
			f.removedOrder = nil
			f.mu.Unlock()
			if err := m.EnsurePodResources(ctx, pod); err != nil {
				t.Fatalf("second ensure: %v", err)
			}
			f.mu.Lock()
			defer f.mu.Unlock()
			c, h := f.containers[PodContainerName(pod)], f.containers[PodCryptHelperName(pod)]
			if c == nil || h == nil || !h.running || h.pidMode != "container:"+c.id || !c.gocryptfsMounted {
				t.Fatalf("after ensure: pod %+v helper %+v", c, h)
			}
			if recreated := c.id != oldID; recreated != (tc.break_ != nil) {
				t.Fatalf("recreated = %v", recreated)
			}
			if tc.break_ != nil {
				hAt, pAt := slices.Index(f.removedOrder, PodCryptHelperName(pod)), slices.Index(f.removedOrder, PodContainerName(pod))
				if hAt < 0 || pAt < 0 || hAt > pAt || len(f.removeRefused) > 0 {
					t.Fatalf("removal order %v refused %v", f.removedOrder, f.removeRefused)
				}
			}
		})
	}
}

// TestEncryptedPodMountFailureRemovesBoth: a failed cryptmount mount (wrong
// key, ...) removes the helper then the Pod container and reports why.
func TestEncryptedPodMountFailureRemovesBoth(t *testing.T) {
	m, f, pod, sts := bootEncryptedPod(t, nil)
	f.mu.Lock()
	f.cryptMountFail = "volume key check: Password incorrect."
	f.mu.Unlock()
	err := m.EnsurePodResources(context.Background(), pod)
	if err == nil || !strings.Contains(err.Error(), "Password incorrect") {
		t.Fatalf("ensure = %v", err)
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.containers[PodContainerName(pod)] != nil || f.containers[PodCryptHelperName(pod)] != nil {
		t.Fatal("containers left after a failed mount")
	}
	hAt, pAt := slices.Index(f.removedOrder, PodCryptHelperName(pod)), slices.Index(f.removedOrder, PodContainerName(pod))
	if hAt < 0 || pAt < 0 || hAt > pAt || len(f.removeRefused) > 0 {
		t.Fatalf("removal order %v refused %v", f.removedOrder, f.removeRefused)
	}
	if !f.volumes[PodVolumeName(pod)] {
		t.Fatal("volume removed")
	}
	if n := len(*sts); n == 0 || !strings.Contains((*sts)[n-1].Error, "Password incorrect") {
		t.Fatalf("status = %+v", *sts)
	}
}

// TestEncryptedPodOldOperatorImageRefused (backlog #103, decision 1): an
// operator image without cryptmount refuses encrypted boots with a clear
// "rebuild" message, in the error and the VM status.
func TestEncryptedPodOldOperatorImageRefused(t *testing.T) {
	m, f, pod, sts := bootEncryptedPod(t, nil)
	f.mu.Lock()
	f.startHook = func(c *fakeContainer) (int, string) {
		if c.name == PodCryptHelperName(pod) {
			return 500, `crun: executable file "` + cryptmountPath + `" not found in $PATH: No such file or directory: OCI runtime attempted to invoke a command that was not found`
		}
		return 0, ""
	}
	f.mu.Unlock()
	err := m.EnsurePodResources(context.Background(), pod)
	if !errors.Is(err, errCryptHelperMissing) || !strings.Contains(err.Error(), "ratchet sandbox build") {
		t.Fatalf("ensure = %v", err)
	}
	if f.has(PodContainerName(pod)) || f.has(PodCryptHelperName(pod)) {
		t.Fatal("containers left")
	}
	if n := len(*sts); n == 0 || !strings.Contains((*sts)[n-1].Error, "rebuild") {
		t.Fatalf("status = %+v", *sts)
	}
}

// TestEncryptedPodLimitsFollowToHelper: a live CPU limit change reaches the
// crypt helper too; its memory cap stays its own.
func TestEncryptedPodLimitsFollowToHelper(t *testing.T) {
	m, f, pod, _ := bootEncryptedPod(t, func(p *model.Pod) { p.CPULimit = 1 })
	ctx := context.Background()
	if err := m.EnsurePodResources(ctx, pod); err != nil {
		t.Fatal(err)
	}
	m.BeginTurn(pod.ID) // busy: updated live, not reaped
	pod.CPULimit = 2
	if err := m.ApplyPodLimits(ctx, pod); err != nil {
		t.Fatal(err)
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	h := f.containers[PodCryptHelperName(pod)]
	if h == nil || h.nanoCPUs != 2_000_000_000 || h.memory != cryptHelperMemory {
		t.Fatalf("helper after limit change: %+v", h)
	}
}

// TestEncryptedPodHelperDownRebootsPod (backlog #103, decision 3): when the
// crypt helper stops (gocryptfs died: its workspace answers ENOTCONN), the
// monitor removes the helper and the Pod container and reports the Pod
// reaped; the next use boots and mounts afresh.
func TestEncryptedPodHelperDownRebootsPod(t *testing.T) {
	for _, gone := range []bool{false, true} {
		m, f, pod, sts := bootEncryptedPod(t, nil)
		ctx := context.Background()
		if err := m.EnsurePodResources(ctx, pod); err != nil {
			t.Fatal(err)
		}
		m.monitorPass(ctx) // healthy: nothing happens
		if !f.has(PodContainerName(pod)) || !f.has(PodCryptHelperName(pod)) {
			t.Fatal("healthy Pod torn down")
		}
		f.mu.Lock()
		if gone {
			delete(f.containers, PodCryptHelperName(pod))
		} else {
			f.containers[PodCryptHelperName(pod)].running = false
		}
		oldID := f.containers[PodContainerName(pod)].id
		f.mu.Unlock()
		*sts = nil
		m.monitorPass(ctx)
		if f.has(PodContainerName(pod)) || f.has(PodCryptHelperName(pod)) {
			t.Fatalf("gone=%v: Pod or helper left after the helper stopped", gone)
		}
		if n := len(*sts); n == 0 || (*sts)[n-1].State == "active" {
			t.Fatalf("gone=%v: status %+v", gone, *sts)
		}
		if err := m.EnsurePodResources(ctx, pod); err != nil {
			t.Fatal(err)
		}
		f.mu.Lock()
		c := f.containers[PodContainerName(pod)]
		ok := c != nil && c.id != oldID && c.gocryptfsMounted && f.containers[PodCryptHelperName(pod)] != nil
		f.mu.Unlock()
		if !ok {
			t.Fatalf("gone=%v: not rebooted", gone)
		}
	}
}

// TestEncryptedPodLockUnmountsFirst (decision 5): an explicit lock (the
// server's ResetPodVM after Vault.LockPod) and an ensure that finds the DEK
// gone run cryptmount umount in the helper before removing any container.
func TestEncryptedPodLockUnmountsFirst(t *testing.T) {
	for _, path := range []string{"reset", "ensure locked"} {
		m, f, pod, _ := bootEncryptedPod(t, nil)
		ctx := context.Background()
		if err := m.EnsurePodResources(ctx, pod); err != nil {
			t.Fatal(err)
		}
		f.mu.Lock()
		f.removedOrder = nil
		f.cryptExecs = nil
		f.mu.Unlock()
		umountAt := -1
		// Vault.LockPod wiped the DEK first.
		m.SetKeyring(&fakeKeyring{deks: map[string][]byte{}})
		if path == "reset" {
			if err := m.ResetPodVM(ctx, pod); err != nil {
				t.Fatal(err)
			}
		} else {
			if err := m.EnsurePodResources(ctx, pod); !errors.Is(err, model.ErrPodLocked) {
				t.Fatalf("ensure = %v", err)
			}
		}
		f.mu.Lock()
		for i, ex := range f.cryptExecs {
			if len(ex.cmd) > 1 && ex.cmd[1] == "umount" {
				umountAt = i
			}
		}
		order := append([]string(nil), f.removedOrder...)
		f.mu.Unlock()
		if umountAt < 0 {
			t.Fatalf("%s: no cryptmount umount", path)
		}
		if len(order) == 0 || order[0] != PodCryptHelperName(pod) || f.has(PodContainerName(pod)) {
			t.Fatalf("%s: removal order %v", path, order)
		}
	}
}

func TestCryptHelperProcessesAreAnchors(t *testing.T) {
	for _, cmd := range []string{cryptmountPath + " supervise", "cryptmount supervise", "/usr/bin/gocryptfs -fg -q -allow_other -noprealloc /cipher /dev/fd/3"} {
		if !isSystemAnchorProc(77, cmd) {
			t.Errorf("%q is not an anchor", cmd)
		}
	}
	if s := killPodPIDScript(77, "TERM"); !strings.Contains(s, `"`+cryptmountPath+`"*`) {
		t.Errorf("kill guard does not protect cryptmount: %s", s)
	}
}

// mountedFake reports whether the fake Pod container of pod is gocryptfs-mounted.
func mountedFake(f *fakeDocker, pod model.Pod) bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	c := f.containers[PodContainerName(pod)]
	return c != nil && c.gocryptfsMounted
}

// TestEncryptedLockUnmountsWithoutPodLock (#103 review S1): a ps.mu holder
// stuck on the mount (a ReadFile of a FIFO the bot planted) must not delay
// the unmount of a Lock: ResetPodVM detaches the workspace before it waits
// for ps.mu, and tears the containers down once it gets it.
func TestEncryptedLockUnmountsWithoutPodLock(t *testing.T) {
	m, f, pod, _ := bootEncryptedPod(t, nil)
	ctx := context.Background()
	if err := m.EnsurePodResources(ctx, pod); err != nil {
		t.Fatal(err)
	}
	if !mountedFake(f, pod) {
		t.Fatal("not mounted after boot")
	}
	ps := m.getPodState(podKey(pod))
	ps.mu.Lock() // the stuck reader
	m.SetKeyring(&fakeKeyring{deks: map[string][]byte{}})
	done := make(chan error, 1)
	go func() { done <- m.ResetPodVM(ctx, pod) }()
	deadline := time.Now().Add(5 * time.Second)
	for mountedFake(f, pod) {
		if time.Now().After(deadline) {
			ps.mu.Unlock()
			t.Fatal("workspace still mounted while a ps.mu holder is stuck")
		}
		time.Sleep(5 * time.Millisecond)
	}
	select {
	case err := <-done:
		t.Fatalf("ResetPodVM returned (%v) while ps.mu was held", err)
	default:
	}
	ps.mu.Unlock()
	if err := <-done; err != nil {
		t.Fatalf("ResetPodVM: %v", err)
	}
	if f.has(PodContainerName(pod)) || f.has(PodCryptHelperName(pod)) {
		t.Fatal("containers left after Lock")
	}
}

// TestLockAbortsStuckPodLockHolder (backlog #109): a Lock (ResetPodVM)
// returns promptly while a ps.mu holder is stuck in the engine (a ReadFile
// of a FIFO the bot planted, whose exec never ends), instead of when that
// holder's own ctx expires: the teardown cancels the holder's context
// before it waits for ps.mu. The encrypted workspace is still unmounted
// first, and the holder gets an error, never the file.
func TestLockAbortsStuckPodLockHolder(t *testing.T) {
	for _, encrypted := range []bool{true, false} {
		t.Run(fmt.Sprintf("encrypted=%v", encrypted), func(t *testing.T) {
			var (
				m   *SandboxManager
				f   *fakeDocker
				pod model.Pod
			)
			if encrypted {
				m, f, pod, _ = bootEncryptedPod(t, nil)
			} else {
				m, f = newTestManager(t, "", nil)
				pod = testPod("plain")
			}
			ctx := context.Background()
			if err := m.EnsurePodResources(ctx, pod); err != nil {
				t.Fatal(err)
			}
			entered := make(chan struct{}, 1)
			release := make(chan struct{})
			t.Cleanup(func() { close(release) })
			f.mu.Lock()
			f.streamHandler = func(cfg ExecConfig, _ io.Reader, _ io.Writer) bool {
				if len(cfg.Cmd) == 2 && cfg.Cmd[0] == "cat" && cfg.Cmd[1] == "/workspace/fifo" {
					entered <- struct{}{}
					<-release // the FIFO's writer never comes
					return true
				}
				return false
			}
			f.mu.Unlock()

			rctx, rcancel := context.WithTimeout(ctx, 60*time.Second)
			defer rcancel()
			readErr := make(chan error, 1)
			go func() {
				_, err := m.ReadFile(rctx, pod, "/workspace/fifo", 0, 0)
				readErr <- err
			}()
			select {
			case <-entered:
			case <-time.After(5 * time.Second):
				t.Fatal("ReadFile never reached the FIFO")
			}

			start := time.Now()
			done := make(chan error, 1)
			go func() { done <- m.ResetPodVM(ctx, pod) }()
			select {
			case err := <-done:
				if err != nil {
					t.Fatalf("ResetPodVM: %v", err)
				}
			case <-time.After(5 * time.Second):
				t.Fatal("ResetPodVM still waiting for the stuck ps.mu holder")
			}
			t.Logf("Lock with a stuck holder took %s", time.Since(start).Round(time.Millisecond))
			select {
			case err := <-readErr:
				if err == nil {
					t.Fatal("stuck ReadFile succeeded after the Lock")
				}
			case <-time.After(5 * time.Second):
				t.Fatal("stuck ReadFile never returned")
			}
			if encrypted && mountedFake(f, pod) {
				t.Fatal("workspace still mounted after the Lock")
			}
			if f.has(PodContainerName(pod)) || f.has(PodCryptHelperName(pod)) {
				t.Fatal("containers left after the Lock")
			}
			// The abort ends with the teardown: the next holder works.
			if err := m.EnsurePodResources(ctx, pod); err != nil {
				t.Fatalf("boot after the reset: %v", err)
			}
		})
	}
}

// TestLockAbortsStuckServicesEnsure (backlog #109 review F1): the services
// supervisor's boot (ensure) holds ps.mu through the abortable lock too, so
// a Lock does not wait for a boot stuck in bootstrap.sh the bot wrote.
func TestLockAbortsStuckServicesEnsure(t *testing.T) {
	m, f := newTestManager(t, "", nil)
	pod := testPod("svc")
	entered := make(chan struct{}, 1)
	release := make(chan struct{})
	t.Cleanup(func() { close(release) })
	f.mu.Lock()
	f.streamHandler = func(cfg ExecConfig, _ io.Reader, _ io.Writer) bool {
		if strings.Contains(strings.Join(cfg.Cmd, " "), "bootstrap.sh") {
			select {
			case entered <- struct{}{}:
			default:
			}
			<-release // bootstrap.sh never finishes
			return true
		}
		return false
	}
	f.mu.Unlock()
	ectx, ecancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer ecancel()
	ensureErr := make(chan error, 1)
	go func() {
		_, err := m.services().ensure(ectx, pod)
		ensureErr <- err
	}()
	select {
	case <-entered:
	case <-time.After(5 * time.Second):
		t.Fatal("services ensure never reached bootstrap.sh")
	}
	done := make(chan error, 1)
	go func() { done <- m.ResetPodVM(context.Background(), pod) }()
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("ResetPodVM: %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("ResetPodVM still waiting for a services ensure stuck in bootstrap.sh")
	}
	select {
	case <-ensureErr:
	case <-time.After(5 * time.Second):
		t.Fatal("stuck services ensure never returned")
	}
	if f.has(PodContainerName(pod)) {
		t.Fatal("Pod container left after the reset")
	}
}

// TestPodHolderAbortWindow: a holder that takes ps.mu after a teardown
// started aborting, but before the teardown got ps.mu, is aborted too (it
// cannot get stuck in the teardown's way); once the teardown holds ps.mu
// holders get live contexts again; other Pods are never touched.
func TestPodHolderAbortWindow(t *testing.T) {
	ps, other := &podState{}, &podState{}
	ctx, unlock := ps.lock(context.Background())
	octx, ounlock := other.lock(context.Background())
	// context.AfterFunc cancels from its own goroutine.
	aborted := func(ctx context.Context) bool {
		select {
		case <-ctx.Done():
			return true
		case <-time.After(5 * time.Second):
			return false
		}
	}
	doneAborting := ps.abortHolders()
	if !aborted(ctx) {
		t.Fatal("current holder not aborted")
	}
	unlock()
	ctx, unlock = ps.lock(context.Background())
	if !aborted(ctx) {
		t.Fatal("holder that took ps.mu while a teardown waited not aborted")
	}
	unlock()
	ps.mu.Lock() // the teardown
	doneAborting()
	ps.mu.Unlock()
	ctx, unlock = ps.lock(context.Background())
	time.Sleep(10 * time.Millisecond)
	if ctx.Err() != nil {
		t.Fatal("holder after the teardown aborted")
	}
	unlock()
	if ctx.Err() == nil {
		t.Fatal("holder ctx still live after unlock")
	}
	if octx.Err() != nil {
		t.Fatal("another Pod's holder aborted")
	}
	ounlock()
}

// TestEncryptedDetachTimeoutRemovesHelper: an unmount that hangs is given
// up after cryptUmountTimeout and the helper container is removed instead
// (which kills gocryptfs).
func TestEncryptedDetachTimeoutRemovesHelper(t *testing.T) {
	m, f, pod, _ := bootEncryptedPod(t, nil)
	ctx := context.Background()
	if err := m.EnsurePodResources(ctx, pod); err != nil {
		t.Fatal(err)
	}
	prev := cryptUmountTimeout
	cryptUmountTimeout = 200 * time.Millisecond
	defer func() { cryptUmountTimeout = prev }()
	blk := make(chan struct{})
	defer close(blk)
	f.mu.Lock()
	f.cryptUmountBlock = blk
	f.mu.Unlock()
	start := time.Now()
	m.DetachEncryptedWorkspace(ctx, pod)
	if d := time.Since(start); d > 5*time.Second {
		t.Fatalf("detach took %s", d)
	}
	if f.has(PodCryptHelperName(pod)) {
		t.Fatal("helper left after a hung unmount")
	}
	if !f.has(PodContainerName(pod)) {
		t.Fatal("detach removed the Pod container itself (that is ResetPodVM's job, under ps.mu)")
	}
}

// TestEncryptedDetachDuringBootUndoesMount: a lock (or reset) that detaches
// while a boot, already past reading the DEK, mounts the workspace leaves it
// unmounted whichever comes first: the boot sees the detach generation move,
// unmounts and removes both containers.
func TestEncryptedDetachDuringBootUndoesMount(t *testing.T) {
	for _, lock := range []bool{true, false} {
		m, f, pod, _ := bootEncryptedPod(t, nil)
		ctx := context.Background()
		var once sync.Once
		f.mu.Lock()
		f.cryptMountHook = func() {
			once.Do(func() {
				if lock {
					m.SetKeyring(&fakeKeyring{deks: map[string][]byte{}})
				}
				// Before the mount lands: its unmount finds nothing.
				m.DetachEncryptedWorkspace(ctx, pod)
			})
		}
		f.mu.Unlock()
		err := m.EnsurePodResources(ctx, pod)
		if lock && !errors.Is(err, model.ErrPodLocked) {
			t.Fatalf("lock during boot: ensure = %v, want ErrPodLocked", err)
		}
		if !lock && (err == nil || !strings.Contains(err.Error(), "reset while it booted")) {
			t.Fatalf("reset during boot: ensure = %v", err)
		}
		if f.has(PodContainerName(pod)) || f.has(PodCryptHelperName(pod)) || mountedFake(f, pod) {
			t.Fatalf("lock=%v: Pod or helper left mounted after a detach during boot", lock)
		}
		if !lock {
			if err := m.EnsurePodResources(ctx, pod); err != nil || !mountedFake(f, pod) {
				t.Fatalf("next boot: %v", err)
			}
		}
	}
}
