package sandbox

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"maps"
	"net/http"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/EnigmaCurry/ratchet/internal/config"
	"github.com/EnigmaCurry/ratchet/internal/model"
)

// The tests do not wait as long between the tries of askOwner.
var realOwnerAskWaits = ownerAskWaits

func init() { ownerAskWaits = []time.Duration{time.Millisecond, time.Millisecond} }

// unknownOwner is an encrypted, running Pod on an engine that can fail to inspect.
type unknownOwner struct {
	m    *SandboxManager // inst-a
	f    *fakeDocker
	kr   *fakeKeyring
	pod  model.Pod
	name map[string]string // of the Pod's resources, by kind
	ids  map[string]string // of its containers, by kind
}

// newUnknownOwner boots the Pod by instance owner. All of its kinds are there.
func newUnknownOwner(t *testing.T, owner string) *unknownOwner {
	t.Helper()
	u := &unknownOwner{pod: testPod("unknown"), ids: map[string]string{}}
	u.pod.Encrypted = true
	u.pod.EgressPolicy = &model.PodEgressPolicy{Mode: model.EgressModeStandard}
	u.kr = &fakeKeyring{deks: map[string][]byte{u.pod.ID: bytes.Repeat([]byte{0xab}, 32)}}
	u.m, u.f = newTestManager(t, "", func(c *config.Config) { c.InstanceID = owner })
	u.m.SetKeyring(u.kr)
	if err := u.m.EnsurePodResources(context.Background(), u.pod); err != nil {
		t.Fatalf("boot: %v", err)
	}
	if owner != "inst-a" {
		cfg := u.m.cfg
		cfg.InstanceID = "inst-a"
		var err error
		if u.m, err = NewManager(cfg); err != nil {
			t.Fatal(err)
		}
		u.m.SetKeyring(u.kr)
	}
	u.name = map[string]string{"container": PodContainerName(u.pod), "helper": PodCryptHelperName(u.pod),
		"sidecar": PodFirewallContainerName(u.pod), "network": PodNetworkName(u.pod), "volume": PodVolumeName(u.pod)}
	for _, kind := range []string{"container", "helper", "sidecar"} {
		u.ids[kind] = u.f.getContainer(u.name[kind]).id
	}
	if left := u.left(); len(left) != 5 {
		t.Fatalf("booted with only %v", left)
	}
	return u
}

// left lists the kinds of what is still there.
func (u *unknownOwner) left() (kinds []string) {
	u.f.mu.Lock()
	defer u.f.mu.Unlock()
	for kind, name := range u.name {
		_, network := u.f.networks[name]
		if u.f.containers[name] != nil || network || u.f.volumes[name] {
			kinds = append(kinds, kind)
		}
	}
	slices.Sort(kinds)
	return kinds
}

// blind makes the engine fail to inspect the resources of these kinds, by name and by id.
func (u *unknownOwner) blind(kinds ...string) {
	u.f.mu.Lock()
	defer u.f.mu.Unlock()
	u.f.requestHook = func(method, path string) int {
		for _, kind := range kinds {
			for _, name := range []string{u.name[kind], u.ids[kind]} {
				if name != "" && method == http.MethodGet && slices.Contains([]string{"/containers/" + name + "/json", "/networks/" + name, "/volumes/" + name}, path) {
					return http.StatusInternalServerError
				}
			}
		}
		return 0
	}
}

// destructive has what removes a Pod's resources, and the kinds that it removes.
var destructive = map[string]struct {
	run   func(*SandboxManager, model.Pod) error
	kinds []string
}{
	"delete": {func(m *SandboxManager, pod model.Pod) error {
		err := m.RemovePodResources(context.Background(), pod, true)
		if err != nil {
			m.UndoPodRemoval(pod)
		}
		return err
	}, []string{"container", "helper", "network", "sidecar", "volume"}},
	"reset": {func(m *SandboxManager, pod model.Pod) error {
		return m.ResetPodVM(context.Background(), pod)
	}, []string{"container", "helper", "sidecar"}},
	"new workspace": {func(m *SandboxManager, pod model.Pod) error {
		return m.RecreatePodWorkspace(context.Background(), pod)
	}, []string{"container", "helper", "sidecar", "volume"}},
}

// While the engine does not say whose a resource is, no removal but that of a lock takes it for
// ours: it stays, and what was to remove it fails and names it. All here are another
// instance's.
func TestUnknownOwnerKeepsOtherInstancesResources(t *testing.T) {
	for name, op := range destructive {
		t.Run(name, func(t *testing.T) {
			u := newUnknownOwner(t, "inst-b")
			all := slices.Sorted(maps.Keys(u.name))
			u.blind(all...)
			if err := op.run(u.m, u.pod); err == nil || !strings.Contains(err.Error(), "ratchet-") {
				t.Errorf("error: %v", err)
			}
			if left := u.left(); !slices.Equal(left, all) {
				t.Errorf("left: %v, want all", left)
			}
		})
	}
}

// The same for the Pod's own resources, one at a time: nothing is lost, and the next try, with an
// engine that says whose they are, does it.
func TestUnknownOwnerKeepsAndSucceedsLater(t *testing.T) {
	for name, op := range destructive {
		for _, kind := range op.kinds {
			t.Run(name+", "+kind, func(t *testing.T) {
				u := newUnknownOwner(t, "inst-a")
				u.blind(kind)
				err := op.run(u.m, u.pod)
				if err == nil || !strings.Contains(err.Error(), u.name[kind]) {
					t.Errorf("does not name %s: %v", u.name[kind], err)
				}
				left := u.left()
				if !slices.Contains(left, kind) {
					t.Errorf("the %s was removed", kind)
				}
				if !slices.Contains(left, "volume") {
					t.Error("the volume was removed")
				}
				u.blind()
				if err := op.run(u.m, u.pod); err != nil {
					t.Fatalf("again: %v", err)
				}
				left = u.left()
				for _, k := range op.kinds {
					if there := slices.Contains(left, k); there != (k == "volume" && name == "new workspace") {
						t.Errorf("again: %s left: %v", k, there)
					}
				}
			})
		}
	}
}

// A crypt helper that stays because the engine does not say whose it is, is not passed over in
// silence when nothing else is left, as with a Pod that has no encrypted workspace to unmount.
func TestUnknownOwnerOfLeftOverHelper(t *testing.T) {
	ctx := context.Background()
	for name, run := range map[string]func(*SandboxManager, model.Pod) error{
		"reset":         destructive["reset"].run,
		"new workspace": destructive["new workspace"].run,
		"drop": func(m *SandboxManager, pod model.Pod) error {
			ps := m.getPodState(podKey(pod))
			ps.mu.Lock()
			defer ps.mu.Unlock()
			return m.dropContainerLocked(ctx, ps, pod)
		},
	} {
		t.Run(name, func(t *testing.T) {
			m, f := newTestManager(t, "", func(c *config.Config) { c.InstanceID = "inst-a" })
			u := &unknownOwner{m: m, f: f, pod: testPod("plain")}
			u.name = map[string]string{"container": PodContainerName(u.pod), "helper": PodCryptHelperName(u.pod)}
			if err := m.EnsurePodResources(ctx, u.pod); err != nil {
				t.Fatal(err)
			}
			if _, err := m.docker.CreateContainer(ctx, u.name["helper"], ContainerCreateConfig{Image: m.cfg.SandboxImage}); err != nil {
				t.Fatal(err)
			}
			u.blind("helper")
			if err := run(m, u.pod); !errors.Is(err, errOwnerUnknown) || !strings.Contains(err.Error(), u.name["helper"]) {
				t.Errorf("error: %v", err)
			}
			if left := u.left(); !slices.Equal(left, []string{"helper"}) {
				t.Errorf("left: %v", left)
			}
			u.blind()
			if err := run(m, u.pod); err != nil {
				t.Errorf("again: %v", err)
			}
			if left := u.left(); len(left) > 0 {
				t.Errorf("again, left: %v", left)
			}
		})
	}
}

// An encrypted reset that leaves the helper says so first: that the engine does not remove the Pod
// container then only follows from it.
func TestResetNamesUnknownHelperFirst(t *testing.T) {
	u := newUnknownOwner(t, "inst-a")
	u.blind("helper")
	err := u.m.ResetPodVM(context.Background(), u.pod)
	if err == nil || !strings.HasPrefix(err.Error(), `sandbox: crypt helper container "`+u.name["helper"]+`" was left alone`) || !strings.Contains(err.Error(), "dependent containers") {
		t.Errorf("error: %v", err)
	}
}

// The reaper leaves a container of which the engine does not say whose it is, keeps count of it,
// and removes it at a later pass.
func TestReaperKeepsContainerOfUnknownOwner(t *testing.T) {
	u := newUnknownOwner(t, "inst-a")
	ps := u.m.getPodState(podKey(u.pod))
	idleFor(ps, 24*time.Hour)
	u.blind("container")
	u.m.reapPass(context.Background())
	if !slices.Contains(u.left(), "container") || containerOf(u.m, u.pod) == "" || !u.m.runningPodCounted(u.pod) {
		t.Errorf("left %v, tracked %q", u.left(), containerOf(u.m, u.pod))
	}
	u.blind("sidecar")
	u.m.reapPass(context.Background())
	if left := u.left(); !slices.Equal(left, []string{"network", "sidecar", "volume"}) {
		t.Errorf("left %v, want the sidecar", left)
	}
	u.blind()
	u.m.reapPass(context.Background())
	if left := u.left(); !slices.Equal(left, []string{"network", "volume"}) {
		t.Errorf("left %v", left)
	}
}

// The one exception: a lock removes the crypt helper although the engine does not say whose it is,
// since the helper serves the plaintext. The rest stays, and the lock is not finished until it
// is gone.
func TestLockRemovesCryptHelperOfUnknownOwner(t *testing.T) {
	ctx := context.Background()
	lock := func(u *unknownOwner) {
		u.kr.mu.Lock()
		clear(u.kr.deks)
		u.kr.mu.Unlock()
	}
	t.Run("detach", func(t *testing.T) {
		u := newUnknownOwner(t, "inst-a")
		lock(u)
		u.blind(slices.Collect(maps.Keys(u.name))...)
		if err := u.m.DetachEncryptedWorkspace(ctx, u.pod); err != nil {
			t.Errorf("DetachEncryptedWorkspace: %v", err)
		}
		if left := u.left(); !slices.Equal(left, []string{"container", "network", "sidecar", "volume"}) {
			t.Errorf("left: %v, want all but the helper", left)
		}
	})
	t.Run("reset", func(t *testing.T) {
		u := newUnknownOwner(t, "inst-a")
		lock(u)
		u.blind(slices.Collect(maps.Keys(u.name))...)
		if err := u.m.ResetPodVM(ctx, u.pod); !errors.Is(err, errOwnerUnknown) || !strings.Contains(err.Error(), u.name["container"]) {
			t.Errorf("ResetPodVM: %v", err)
		}
		if left := u.left(); !slices.Equal(left, []string{"container", "network", "sidecar", "volume"}) {
			t.Errorf("left: %v, want all but the helper", left)
		}
		u.blind()
		if err := u.m.ResetPodVM(ctx, u.pod); err != nil {
			t.Errorf("again: %v", err)
		}
		if left := u.left(); !slices.Equal(left, []string{"network", "volume"}) {
			t.Errorf("again, left: %v", left)
		}
	})
	t.Run("use of a locked Pod", func(t *testing.T) {
		u := newUnknownOwner(t, "inst-a")
		lock(u)
		u.blind("helper")
		if err := u.m.EnsurePodResources(ctx, u.pod); !errors.Is(err, model.ErrPodLocked) {
			t.Errorf("EnsurePodResources: %v", err)
		}
		if slices.Contains(u.left(), "helper") {
			t.Error("the helper still serves the plaintext")
		}
	})
	t.Run("lock during a boot", func(t *testing.T) {
		u := newUnknownOwner(t, "inst-a")
		if err := u.m.ResetPodVM(ctx, u.pod); err != nil {
			t.Fatal(err)
		}
		var once sync.Once
		u.f.mu.Lock()
		u.f.cryptMountHook = func() {
			once.Do(func() {
				lock(u)
				u.m.DetachEncryptedWorkspace(ctx, u.pod) // finds nothing mounted yet
				u.blind("helper")
			})
		}
		u.f.mu.Unlock()
		if err := u.m.EnsurePodResources(ctx, u.pod); !errors.Is(err, model.ErrPodLocked) {
			t.Errorf("EnsurePodResources: %v", err)
		}
		if slices.Contains(u.left(), "helper") {
			t.Error("the helper still serves the plaintext")
		}
	})
	// A Pod from before the host was known to have SELinux: its boot is refused, and what runs
	// is removed, also the helper if the Pod is locked.
	for _, locked := range []bool{true, false} {
		t.Run(fmt.Sprintf("SELinux refusal, locked %v", locked), func(t *testing.T) {
			u := newUnknownOwner(t, "inst-a")
			if locked {
				lock(u)
			}
			u.f.mu.Lock()
			u.f.infoKind, u.f.selinux = "docker", true
			u.f.mu.Unlock()
			if err := u.m.EncryptedPodsAvailable(ctx); !errors.Is(err, model.ErrEncryptedPodsUnavailable) || !u.m.selinuxKnownEnabled() {
				t.Fatalf("SELinux not known: %v", err)
			}
			u.blind("helper")
			if err := u.m.EnsurePodResources(ctx, u.pod); !errors.Is(err, model.ErrEncryptedPodsUnavailable) {
				t.Errorf("EnsurePodResources: %v", err)
			}
			if there := slices.Contains(u.left(), "helper"); there == locked {
				t.Errorf("the helper is left: %v", there)
			}
		})
	}
	t.Run("known to be another instance's", func(t *testing.T) {
		u := newUnknownOwner(t, "inst-b")
		lock(u)
		if err := u.m.DetachEncryptedWorkspace(ctx, u.pod); !errors.Is(err, ErrForeignInstance) {
			t.Errorf("DetachEncryptedWorkspace: %v", err)
		}
		if left := u.left(); len(left) != 5 {
			t.Errorf("left: %v", left)
		}
	})
}

// What is made under a name first removes what has it: not if nobody knows whose that is.
func TestUnknownOwnerIsNotReplaced(t *testing.T) {
	ctx := context.Background()
	u := newUnknownOwner(t, "inst-b")
	usage, image := PodVolumeUsageHelperName(u.pod), PodCustomImageName(u.pod)
	u.f.mu.Lock()
	u.f.setFakeImageLocked(image, "theirs", map[string]string{InstanceLabel: "inst-b"})
	u.f.images[image] = true
	u.f.mu.Unlock()
	var changed []string
	u.f.mu.Lock()
	u.f.requestHook = func(method, path string) int {
		if method == http.MethodGet && strings.HasSuffix(path, "/json") {
			return http.StatusInternalServerError
		}
		if method != http.MethodGet {
			changed = append(changed, method+" "+path)
		}
		return 0
	}
	u.f.mu.Unlock()
	if _, err := u.m.createVolumeUsageHelper(ctx, usage, ContainerCreateConfig{Image: u.m.cfg.SandboxImage}); !errors.Is(err, errOwnerUnknown) {
		t.Errorf("volume usage helper: %v", err)
	}
	if err := u.m.startCryptHelperLocked(ctx, DefaultDockerRuntimeInfo(), u.pod, "cid", nil); !errors.Is(err, errOwnerUnknown) {
		t.Errorf("crypt helper: %v", err)
	}
	if _, err := u.m.BuildPodImage(ctx, u.pod, []string{"jq"}, nil); !errors.Is(err, errOwnerUnknown) {
		t.Errorf("image: %v", err)
	}
	if _, err := u.m.BuildPodImage(ctx, u.pod, nil, nil); err != nil {
		t.Errorf("no image: %v", err)
	}
	u.f.mu.Lock()
	defer u.f.mu.Unlock()
	if len(changed) > 0 || !u.f.images[image] {
		t.Errorf("changed on the engine: %v, image left %v", changed, u.f.images[image])
	}
}

// What is not there is nobody's: nothing to keep, and no error.
func TestMissingResourceIsNoUnknownOwner(t *testing.T) {
	ctx := context.Background()
	m, _ := newTestManager(t, "", func(c *config.Config) { c.InstanceID = "inst-a" })
	for name, op := range destructive {
		if err := op.run(m, testPod(strings.ReplaceAll(name, " ", "-"))); err != nil {
			t.Errorf("%s: %v", name, err)
		}
	}
	for name, err := range map[string]error{
		"container": m.foreignContainer(ctx, kindPodContainer, "none"),
		"network":   m.foreignNetwork(ctx, "none"),
		"image":     m.foreignImage(ctx, "none"),
	} {
		if err != nil {
			t.Errorf("%s: %v", name, err)
		}
	}
}
