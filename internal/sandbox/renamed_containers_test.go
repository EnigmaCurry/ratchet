package sandbox

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"testing"

	"github.com/EnigmaCurry/ratchet/internal/model"
)

// lock takes the Pod's key away.
func (c *collision) lock(m *SandboxManager) { m.SetKeyring(&fakeKeyring{deks: map[string][]byte{}}) }

// mounted lists the containers in which gocryptfs serves a workspace.
func (c *collision) mounted() (names []string) {
	c.f.mu.Lock()
	defer c.f.mu.Unlock()
	for name, ct := range c.f.containers {
		if ct.gocryptfsMounted {
			names = append(names, name)
		}
	}
	return names
}

// removeTheirs removes the other instance's containers that have a name of the Pod's.
func (c *collision) removeTheirs() {
	c.f.mu.Lock()
	defer c.f.mu.Unlock()
	c.theirs = slices.DeleteFunc(c.theirs, func(name string) bool {
		if !strings.HasPrefix(name, "ratchet-") {
			return false
		}
		if ct := c.f.containers[name]; ct != nil {
			delete(c.f.byID, ct.id)
			delete(c.f.containers, name)
		}
		return true
	})
}

// ends has what ends a Pod's containers but keeps the Pod.
var ends = map[string]func(context.Context, *SandboxManager, model.Pod) error{
	"reset": func(ctx context.Context, m *SandboxManager, pod model.Pod) error { return m.ResetPodVM(ctx, pod) },
	"new workspace": func(ctx context.Context, m *SandboxManager, pod model.Pod) error {
		return m.RecreatePodWorkspace(ctx, pod)
	},
	"lock": func(ctx context.Context, m *SandboxManager, pod model.Pod) error { // as finishPodLock
		return errors.Join(m.DetachEncryptedWorkspace(ctx, pod), m.ResetPodVM(ctx, pod))
	},
}

// The Pod's own containers that someone renamed go with a reset, a new workspace and a lock
// (backlog #276), also when another instance's have their names now, or if this process has not
// used the Pod yet. The other instance's stay, and are named in the error as before if they are
// in the Pod's way: a lock does not count that, the workspace is not replaced then.
func TestResetsFindRenamedContainers(t *testing.T) {
	ctx := context.Background()
	for op, run := range ends {
		for _, kinds := range [][]string{{"pod"}, {"helper"}, {"sidecar"}, {"pod", "helper", "sidecar"}} {
			for _, warm := range []bool{true, false} {
				for _, taken := range []bool{true, false} {
					t.Run(fmt.Sprintf("%s, %s renamed, known %v, names taken %v", op, strings.Join(kinds, "+"), warm, taken), func(t *testing.T) {
						c := newCollision(t, kinds...)
						if !taken {
							c.removeTheirs()
						}
						m := c.m
						if !warm {
							m = mustFreshManager(t, m)
							m.SetKeyring(c.m.keyring)
						}
						if op == "lock" {
							c.lock(m)
						}
						c.f.setFS("/workspace/file", "keep")
						err := run(ctx, m, c.pod)
						inTheWay := taken && !slices.Equal(kinds, []string{"sidecar"})
						if inTheWay != errors.Is(err, ErrForeignInstance) || err != nil && err.Error() != foreignOnly(err).Error() {
							t.Errorf("error: %v", err)
						}
						c.check(t, op, true)
						if left := c.mounted(); len(left) > 0 {
							t.Errorf("still mounted in %v", left)
						}
						if kept := c.f.getFS("/workspace/file") != ""; kept != (op != "new workspace" || inTheWay) {
							t.Errorf("the files are there: %v", kept)
						}
						if m.runningPodCounted(c.pod) || containerOf(m, c.pod) != "" {
							t.Errorf("the Pod still counts, or tracks %q", containerOf(m, c.pod))
						}
					})
				}
			}
		}
	}
}

// The first step of a lock, which does not wait for whoever uses the Pod, is enough to unmount
// the workspace in a renamed crypt helper.
func TestDetachFindsRenamedCryptHelper(t *testing.T) {
	c := newCollision(t, "helper")
	c.lock(c.m)
	ps := c.m.getPodState(podKey(c.pod))
	ps.mu.Lock()
	defer ps.mu.Unlock()
	if err := c.m.DetachEncryptedWorkspace(context.Background(), c.pod); !errors.Is(err, ErrForeignInstance) || err.Error() != foreignOnly(err).Error() {
		t.Errorf("error: %v", err)
	}
	c.check(t, "detached", true, "pod", "sidecar")
}

// What a renamed container needs to be found or removed fails: nothing is taken for done, the
// error is not only that of the other instance's container (a lock is then tried again), and
// the next try does it.
func TestResetsFailWhileRenamedContainerCanBeLeft(t *testing.T) {
	ctx := context.Background()
	for op, run := range ends {
		for _, stuck := range []string{"list", "pod", "helper"} {
			t.Run(op+", "+stuck, func(t *testing.T) {
				c := newCollision(t, "pod", "helper", "sidecar")
				m := mustFreshManager(t, c.m)
				m.SetKeyring(c.m.keyring)
				if op == "lock" {
					c.lock(m)
				}
				// Docker removes a container that another one has joined.
				c.f.mu.Lock()
				c.f.byID[c.own["helper"]].pidMode = ""
				c.f.mu.Unlock()
				c.f.setFS("/workspace/file", "keep")
				c.hook(func(method, path string) int {
					if stuck == "list" && path == "/containers/json" || method == http.MethodDelete && path == "/containers/"+c.own[stuck] {
						return http.StatusInternalServerError
					}
					return 0
				})
				err := run(ctx, m, c.pod)
				if err == nil || foreignOnly(err) != nil && err.Error() == foreignOnly(err).Error() {
					t.Errorf("error: %v", err)
				}
				if c.f.getFS("/workspace/file") == "" {
					t.Error("the files are gone")
				}
				c.hook(nil)
				if err := run(ctx, m, c.pod); !errors.Is(err, ErrForeignInstance) || err.Error() != foreignOnly(err).Error() {
					t.Errorf("again: %v", err)
				}
				c.check(t, "again", true)
			})
		}
	}
}

// One failed answer to the list of containers fails no reset.
func TestResetAsksAgainForTheList(t *testing.T) {
	c := newCollision(t, "helper")
	c.removeTheirs()
	lists := 0
	c.hook(func(_, path string) int {
		if path != "/containers/json" {
			return 0
		}
		if lists++; lists%2 == 1 {
			return http.StatusServiceUnavailable
		}
		return 0
	})
	if err := c.m.ResetPodVM(context.Background(), c.pod); err != nil {
		t.Error(err)
	}
	c.check(t, "reset", true)
}
