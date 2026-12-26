package sandbox

import (
	"bytes"
	"context"
	"errors"
	"maps"
	"net/http"
	"slices"
	"strings"
	"testing"

	"github.com/EnigmaCurry/ratchet/internal/config"
	"github.com/EnigmaCurry/ratchet/internal/model"
)

// collision is an encrypted Pod of inst-a whose containers someone renamed, on an engine
// where inst-b has containers under the names in theirs, and one with the Pod's key under
// another name.
type collision struct {
	m      *SandboxManager
	f      *fakeDocker
	other  *SandboxManager // inst-b
	pod    model.Pod
	own    map[string]string // ids by kind
	theirs []string          // names
}

func newCollision(t *testing.T, kinds ...string) *collision {
	t.Helper()
	ctx := context.Background()
	c := &collision{pod: testPod("shared"), own: map[string]string{}}
	c.m, c.f = newTestManager(t, "", func(c *config.Config) { c.InstanceID = "inst-a" })
	c.pod.Encrypted = true
	c.pod.EgressPolicy = &model.PodEgressPolicy{Mode: model.EgressModeStandard}
	c.m.SetKeyring(&fakeKeyring{deks: map[string][]byte{c.pod.ID: bytes.Repeat([]byte{0xab}, 32)}})
	if err := c.m.EnsurePodResources(ctx, c.pod); err != nil {
		t.Fatalf("boot: %v", err)
	}
	var err error
	if c.other, err = NewManager(config.Config{DockerHost: c.m.cfg.DockerHost, SandboxImage: c.m.cfg.SandboxImage, InstanceID: "inst-b"}); err != nil {
		t.Fatal(err)
	}
	make := func(name string, labels map[string]string) {
		if _, err := c.other.docker.CreateContainer(ctx, name, ContainerCreateConfig{Image: c.m.cfg.SandboxImage, Labels: labels}); err != nil {
			t.Fatal(err)
		}
		c.theirs = append(c.theirs, name)
	}
	for kind, name := range c.names() {
		c.f.mu.Lock()
		ct := c.f.containers[name]
		if ct == nil {
			c.f.mu.Unlock()
			t.Fatalf("the Pod has no %s", kind)
		}
		c.own[kind] = ct.id
		if slices.Contains(kinds, kind) {
			delete(c.f.containers, name)
			ct.name = "renamed-" + kind
			c.f.containers[ct.name] = ct
		}
		c.f.mu.Unlock()
		if slices.Contains(kinds, kind) {
			make(name, map[string]string{podContainerLabel: podResourceKey(c.pod)})
		}
	}
	make("theirs-elsewhere", map[string]string{podContainerLabel: podResourceKey(c.pod), "ratchet.pod": podResourceKey(c.pod), "ratchet.role": cryptHelperRole})
	return c
}

func (c *collision) names() map[string]string {
	return map[string]string{"pod": PodContainerName(c.pod), "helper": PodCryptHelperName(c.pod), "sidecar": PodFirewallContainerName(c.pod)}
}

// check fails the test unless exactly the own containers of these kinds are left, the
// volume is there or not, and all of the other instance's containers are.
func (c *collision) check(t *testing.T, when string, volume bool, kinds ...string) {
	t.Helper()
	c.f.mu.Lock()
	defer c.f.mu.Unlock()
	for kind, id := range c.own {
		if left := c.f.byID[id] != nil; left != slices.Contains(kinds, kind) {
			t.Errorf("%s: our %s left: %v", when, kind, left)
		}
	}
	if left := c.f.volumes[PodVolumeName(c.pod)]; left != volume {
		t.Errorf("%s: our volume left: %v", when, left)
	}
	for _, name := range c.theirs {
		if ct := c.f.containers[name]; ct == nil || ct.labels[InstanceLabel] != "inst-b" {
			t.Errorf("%s: the other instance's %s is gone", when, name)
		}
	}
}

func (c *collision) hook(refuse func(method, path string) int) {
	c.f.mu.Lock()
	defer c.f.mu.Unlock()
	c.f.requestHook = refuse
}

// Pod delete with another instance's container under the name of one of the Pod's (backlog
// #266): the Pod's own containers are found by their labels, or by the ids that are known,
// and go with its volume. The other instance's stay.
func TestDeleteFindsOwnContainersBehindAnotherInstances(t *testing.T) {
	ctx := context.Background()
	for _, kinds := range [][]string{{"pod"}, {"helper"}, {"sidecar"}, {"pod", "helper", "sidecar"}} {
		for _, warm := range []bool{true, false} {
			t.Run(strings.Join(kinds, "+")+map[bool]string{true: " known", false: " after a restart"}[warm], func(t *testing.T) {
				c := newCollision(t, kinds...)
				m := c.m
				if !warm {
					m = mustFreshManager(t, m)
				}
				// What this instance has for other Pods, or for none, stays.
				for name, labels := range map[string]map[string]string{
					"another-pod":   {podContainerLabel: "pod-another"},
					"without-a-pod": nil,
				} {
					if _, err := m.docker.CreateContainer(ctx, name, ContainerCreateConfig{Image: m.cfg.SandboxImage, Labels: labels}); err != nil {
						t.Fatal(err)
					}
				}
				if err := m.RemovePodResources(ctx, c.pod, true); err != nil {
					t.Fatalf("RemovePodResources: %v", err)
				}
				c.check(t, "deleted", false)
				if !c.f.has("another-pod") || !c.f.has("without-a-pod") {
					t.Error("a container that is not the Pod's was removed")
				}
				if m.runningPodCounted(c.pod) {
					t.Error("the Pod still counts against the quota")
				}
			})
		}
	}
}

// runningPodCounted reports whether pod has a place in its owner's quota.
func (m *SandboxManager) runningPodCounted(pod model.Pod) bool {
	m.runningMu.Lock()
	defer m.runningMu.Unlock()
	_, ok := m.runningPods[podKey(pod)]
	return ok
}

// While an own container can still be there, another instance's under the name does not hide
// it: the delete fails, naming it, and the volume is not touched. The next one finishes it.
func TestDeleteKeepsVolumeWhileOwnContainerIsLeft(t *testing.T) {
	ctx := context.Background()
	all := []string{"pod", "helper", "sidecar"}
	for _, stuck := range all {
		for _, warm := range []bool{true, false} {
			t.Run(stuck+map[bool]string{true: " known", false: " after a restart"}[warm], func(t *testing.T) {
				c := newCollision(t, all...)
				m := c.m
				if !warm {
					m = mustFreshManager(t, m)
				}
				c.hook(func(method, path string) int {
					if method == http.MethodDelete && path == "/containers/"+c.own[stuck] {
						return http.StatusInternalServerError
					}
					return 0
				})
				err := m.RemovePodResources(ctx, c.pod, true)
				if err == nil || !strings.Contains(err.Error(), "container renamed-"+stuck+" is still there") {
					t.Errorf("RemovePodResources: %v", err)
				}
				left := []string{stuck}
				if stuck == "helper" { // it has joined the Pod container
					left = append(left, "pod")
				}
				c.check(t, "refused", true, left...)
				c.hook(nil)
				m.UndoPodRemoval(c.pod)
				if err := m.RemovePodResources(ctx, c.pod, true); err != nil {
					t.Errorf("again: %v", err)
				}
				c.check(t, "again", false)
			})
		}
	}
}

// An engine that does not list its containers can have one of the Pod's under any name: the
// Pod is not gone, and keeps its volume.
func TestDeleteKeepsVolumeIfContainersCannotBeListed(t *testing.T) {
	ctx := context.Background()
	c := newCollision(t, "pod")
	m := mustFreshManager(t, c.m)
	c.hook(func(method, path string) int {
		if path == "/containers/json" {
			return http.StatusInternalServerError
		}
		return 0
	})
	if err := m.RemovePodResources(ctx, c.pod, true); err == nil || !strings.Contains(err.Error(), "list the Pod's containers: ") {
		t.Errorf("RemovePodResources: %v", err)
	}
	c.check(t, "not listed", true, "pod")
	c.hook(nil)
	m.UndoPodRemoval(c.pod)
	if err := m.RemovePodResources(ctx, c.pod, true); err != nil {
		t.Errorf("again: %v", err)
	}
	c.check(t, "again", false)
}

// A volume that the engine does not remove is not hidden by another instance's container: one
// labelled as ours keeps the Pod, and the error names the container that has it. One without
// a label can be the other instance's, if that has a container with it: it is left.
func TestDeleteWithVolumeInUse(t *testing.T) {
	ctx := context.Background()
	for name, tc := range map[string]struct {
		label      string
		theirs     bool // a container of the other instance has it
		fails      bool
		namesOther bool
	}{
		"ours, theirs has it":       {"inst-a", true, true, true},
		"ours, engine fails":        {"inst-a", false, true, false},
		"unlabelled, theirs has it": {"", true, false, false},
		"unlabelled, engine fails":  {"", false, true, false},
	} {
		t.Run(name, func(t *testing.T) {
			c := newCollision(t, "pod")
			vol := PodVolumeName(c.pod)
			c.f.mu.Lock()
			setOrDelete(c.f.volumeLabels[vol], tc.label)
			if tc.theirs {
				c.f.containers[PodContainerName(c.pod)].binds = []string{vol + ":/workspace"}
			}
			c.f.mu.Unlock()
			c.hook(func(method, path string) int {
				if method == http.MethodDelete && path == "/volumes/"+vol {
					return http.StatusConflict
				}
				return 0
			})
			err := c.m.RemovePodResources(ctx, c.pod, true)
			if (err != nil) != tc.fails {
				t.Errorf("RemovePodResources: %v", err)
			}
			if err != nil && !strings.Contains(err.Error(), "remove volume: ") {
				t.Errorf("does not say what is left: %v", err)
			}
			if got := errors.Is(err, ErrForeignInstance) && strings.Contains(err.Error(), PodContainerName(c.pod)); got != tc.namesOther {
				t.Errorf("names the container that has it: %v: %v", got, err)
			}
			c.check(t, "refused", true)
		})
	}
}

// The labels by which a delete finds a Pod's containers are on all of them.
func TestPodContainersAreLabelledForTheirPod(t *testing.T) {
	c := newCollision(t)
	own, err := c.m.ownLabelledContainers(context.Background(), c.pod)
	if err != nil {
		t.Fatal(err)
	}
	got := map[string][]string{"pod": own.pods, "helper": own.helpers, "sidecar": own.sidecars}
	want := map[string][]string{}
	for kind, id := range c.own {
		want[kind] = []string{id}
	}
	if !maps.EqualFunc(got, want, slices.Equal[[]string]) {
		t.Errorf("found %v, want %v", got, want)
	}
}

// The volume goes only when the Pod's own containers are known to be gone (#262): one that the
// engine did not remove, and then does not say anything of, is not.
func TestDeleteKeepsVolumeIfRemovedContainerCannotBeInspected(t *testing.T) {
	ctx := context.Background()
	for _, stuck := range []string{"pod", "helper", "sidecar"} {
		t.Run(stuck, func(t *testing.T) {
			c := newCollision(t)
			name, tried := c.names()[stuck], false
			c.hook(func(method, path string) int {
				if !strings.HasPrefix(path, "/containers/"+name) && !strings.HasPrefix(path, "/containers/"+c.own[stuck]) {
					return 0
				}
				// Inspected until the removal, so that its owner is known.
				if tried = tried || method == http.MethodDelete; tried {
					return http.StatusInternalServerError
				}
				return 0
			})
			if err := c.m.RemovePodResources(ctx, c.pod, true); err == nil || !strings.Contains(err.Error(), "inspect "+name+": ") {
				t.Errorf("RemovePodResources: %v", err)
			}
			left := []string{stuck}
			if stuck == "helper" { // it has joined the Pod container
				left = append(left, "pod")
			}
			c.check(t, "not inspected", true, left...)
			c.hook(nil)
			c.m.UndoPodRemoval(c.pod)
			if err := c.m.RemovePodResources(ctx, c.pod, true); err != nil {
				t.Errorf("again: %v", err)
			}
			c.check(t, "again", false)
		})
	}
}

// A sidecar from before it was labelled for its Pod, and renamed since, is known by its id only:
// while that can still be there, the Pod is not gone.
func TestDeleteKeepsVolumeWhileKnownSidecarIsLeft(t *testing.T) {
	ctx := context.Background()
	c := newCollision(t, "sidecar")
	c.f.mu.Lock()
	side := c.f.byID[c.own["sidecar"]]
	delete(side.labels, "ratchet.pod")
	delete(side.labels, "ratchet.role")
	c.f.mu.Unlock()
	c.hook(func(method, path string) int {
		if method == http.MethodDelete && path == "/containers/"+c.own["sidecar"] {
			return http.StatusInternalServerError
		}
		return 0
	})
	for range 2 { // the id is not forgotten
		if err := c.m.RemovePodResources(ctx, c.pod, true); err == nil || !strings.Contains(err.Error(), "container renamed-sidecar is still there") {
			t.Errorf("RemovePodResources: %v", err)
		}
		c.check(t, "refused", true, "sidecar")
		c.m.UndoPodRemoval(c.pod)
	}
	c.hook(nil)
	if err := c.m.RemovePodResources(ctx, c.pod, true); err != nil {
		t.Errorf("again: %v", err)
	}
	c.check(t, "again", false)
}
