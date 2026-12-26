package sandbox

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/EnigmaCurry/ratchet/internal/config"
)

// addHelpers gives the Pod n more running crypt helpers with other names, and returns their ids.
func (c *collision) addHelpers(t *testing.T, n int) (ids []string) {
	t.Helper()
	for i := range n {
		id, err := c.m.docker.CreateContainer(context.Background(), fmt.Sprint("more-helper-", i), ContainerCreateConfig{Image: c.m.cfg.SandboxImage,
			Labels: map[string]string{"ratchet.pod": podResourceKey(c.pod), "ratchet.role": cryptHelperRole}})
		if err != nil {
			t.Fatal(err)
		}
		c.f.mu.Lock()
		c.f.byID[id].running = true
		c.f.mu.Unlock()
		ids = append(ids, id)
	}
	return ids
}

// likeDocker makes the engine remove a container that a crypt helper has joined.
func (c *collision) likeDocker() {
	c.f.mu.Lock()
	defer c.f.mu.Unlock()
	c.f.byID[c.own["helper"]].pidMode = ""
}

// intercept answers the requests of m that answer has an answer or an error for.
func intercept(m *SandboxManager, answer func(r *http.Request, next http.RoundTripper) (*http.Response, error)) (undo func()) {
	next := m.docker.httpc.Transport
	m.docker.httpc.Transport = roundTrip(func(r *http.Request) (*http.Response, error) {
		if resp, err := answer(r, next); resp != nil || err != nil {
			return resp, err
		}
		return next.RoundTrip(r)
	})
	return func() { m.docker.httpc.Transport = next }
}

func serverError(r *http.Request) *http.Response {
	return &http.Response{StatusCode: http.StatusInternalServerError, Body: io.NopCloser(strings.NewReader("busy")), Request: r}
}

func hangs(r *http.Request) (*http.Response, error) {
	<-r.Context().Done()
	return nil, r.Context().Err()
}

// scaleLimits makes all limits of a reset and a lock a twentieth of the real ones.
func scaleLimits(t *testing.T) {
	a, b, c, d, e := queryTimeout, cryptUmountTimeout, cryptLookTimeout, cryptRemoveTimeout, reapRemoveTimeout
	t.Cleanup(func() {
		queryTimeout, cryptUmountTimeout, cryptLookTimeout, cryptRemoveTimeout, reapRemoveTimeout = a, b, c, d, e
	})
	const scale = 20
	queryTimeout, cryptUmountTimeout, cryptLookTimeout, cryptRemoveTimeout, reapRemoveTimeout = a/scale, b/scale, c/scale, d/scale, e/scale
}

// The engine hangs on renamed crypt helpers, however many: the Pod container, in which the plaintext
// is mounted, and its sidecar go all the same. A reset asks for them before it does anything
// about those, and a lock after the 45 s that its first step may take in any case. The error names all
// that is left.
func TestStuckRenamedHelpersDoNotKeepThePod(t *testing.T) {
	scaleLimits(t)
	t.Run("all", func(t *testing.T) { // over before the limits are set back
		for op, run := range ends {
			for _, n := range []int{1, 2, 4} {
				for _, renamedToo := range []bool{false, true} {
					t.Run(fmt.Sprintf("%s, %d helpers, Pod container renamed %v", op, n, renamedToo), func(t *testing.T) {
						t.Parallel()
						kinds := []string{"helper"}
						if renamedToo {
							kinds = append(kinds, "pod", "sidecar")
						}
						c := newCollision(t, kinds...)
						c.removeTheirs()
						c.likeDocker()
						stuck := append(c.addHelpers(t, n-1), c.own["helper"])
						m := mustFreshManager(t, c.m)
						m.SetKeyring(c.m.keyring)
						if op == "lock" {
							c.lock(m)
						}
						var mu sync.Mutex
						var asked, resetHelper time.Duration // for the Pod container's removal; for a helper before that
						began := time.Now()
						intercept(m, func(r *http.Request, _ http.RoundTripper) (*http.Response, error) {
							for _, id := range stuck {
								if strings.HasPrefix(r.URL.Path, "/containers/"+id) && r.Method != http.MethodGet {
									mu.Lock()
									if asked == 0 {
										resetHelper = time.Since(began)
									}
									mu.Unlock()
									return hangs(r)
								}
							}
							if r.Method == http.MethodDelete && (r.URL.Path == "/containers/"+c.own["pod"] || !renamedToo && r.URL.Path == "/containers/"+PodContainerName(c.pod)) {
								mu.Lock()
								defer mu.Unlock()
								if asked == 0 {
									asked = time.Since(began)
								}
							}
							return nil, nil
						})
						err := run(context.Background(), m, c.pod)
						mu.Lock()
						defer mu.Unlock()
						if op != "lock" && resetHelper != 0 {
							t.Errorf("a helper was asked for after %v, before the Pod container", resetHelper)
						}
						if most := cryptLookTimeout + cryptUmountTimeout + cryptRemoveTimeout; op == "lock" && (asked == 0 || asked > most+time.Second) {
							t.Errorf("the Pod container was asked for after %v, want at most %v", asked, most)
						}
						c.check(t, op, true, "helper")
						for _, id := range stuck {
							if err == nil || !strings.Contains(err.Error(), "crypt helper "+id+":") {
								t.Errorf("does not name %s: %v", id, err)
							}
						}
					})
				}
			}
		}
	})
}

// The helper with the Pod's name and the renamed ones do not wait for each other.
func TestDetachUnmountsHelpersAtTheSameTime(t *testing.T) {
	for _, first := range []string{"named", "renamed"} {
		t.Run(first, func(t *testing.T) {
			c := newCollision(t)
			c.lock(c.m)
			other := c.addHelpers(t, 1)[0]
			gone := make(chan struct{})
			intercept(c.m, func(r *http.Request, next http.RoundTripper) (*http.Response, error) {
				named := strings.Contains(r.URL.Path, "/"+PodCryptHelperName(c.pod)) || strings.Contains(r.URL.Path, "/"+c.own["helper"])
				if !named && !strings.Contains(r.URL.Path, "/"+other) || r.Method == http.MethodGet {
					return nil, nil
				}
				if named != (first == "named") { // the one that must wait for the other's removal
					select {
					case <-gone:
						return nil, nil
					case <-time.After(5 * time.Second):
						t.Errorf("%s: the other one waits", r.URL.Path)
						return serverError(r), nil
					}
				}
				if r.Method != http.MethodDelete {
					return serverError(r), nil // no unmount: it is removed
				}
				defer close(gone)
				return next.RoundTrip(r)
			})
			if err := c.m.DetachEncryptedWorkspace(context.Background(), c.pod); err != nil {
				t.Error(err)
			}
		})
	}
}

// What each request about renamed helpers may take, and that the removal has its whole time after an
// unmount that took all of its own.
func TestLimitsForRenamedHelpers(t *testing.T) {
	scaleLimits(t)
	c := newCollision(t, "helper")
	c.removeTheirs()
	c.lock(c.m)
	ids := append(c.addHelpers(t, 3), c.own["helper"]) // in turn, the last would have no time left
	var mu sync.Mutex
	left := map[string]time.Duration{}
	intercept(c.m, func(r *http.Request, _ http.RoundTripper) (*http.Response, error) {
		end, _ := r.Context().Deadline()
		mu.Lock()
		defer mu.Unlock()
		if r.URL.Path == "/containers/json" {
			left["list"] = time.Until(end)
		}
		for _, id := range ids {
			switch r.URL.Path {
			case "/containers/" + id + "/exec":
				left["exec "+id] = time.Until(end)
				mu.Unlock()
				defer mu.Lock()
				return hangs(r)
			case "/containers/" + id:
				left["remove "+id] = time.Until(end)
			}
		}
		return nil, nil
	})
	if err := c.m.DetachEncryptedWorkspace(context.Background(), c.pod); err != nil {
		t.Error(err)
	}
	want := map[string]time.Duration{"list": cryptLookTimeout}
	for _, id := range ids {
		want["exec "+id], want["remove "+id] = cryptUmountTimeout, cryptRemoveTimeout
	}
	for what, limit := range want {
		if got := left[what]; got > limit || got < limit/2 {
			t.Errorf("%s had %v left, want %v", what, got, limit)
		}
	}
}

// One helper that is not removed does not keep the others, and one that is gone although the engine
// says that it failed is not left.
func TestRenamedHelpersFailOneByOne(t *testing.T) {
	c := newCollision(t, "helper")
	c.removeTheirs()
	c.lock(c.m)
	ids := c.addHelpers(t, 3)
	intercept(c.m, func(r *http.Request, next http.RoundTripper) (*http.Response, error) {
		if r.Method == http.MethodDelete && r.URL.Path == "/containers/"+ids[0] {
			return serverError(r), nil
		}
		if r.Method == http.MethodDelete && r.URL.Path == "/containers/"+ids[2] {
			if resp, err := next.RoundTrip(r); err == nil {
				resp.Body.Close()
			}
			return serverError(r), nil
		}
		return nil, nil
	})
	err := c.m.DetachEncryptedWorkspace(context.Background(), c.pod)
	if err == nil || !strings.Contains(err.Error(), ids[0]) || strings.Contains(err.Error(), ids[1]) || strings.Contains(err.Error(), ids[2]) {
		t.Errorf("want an error about %s only: %v", ids[0], err)
	}
	if !c.f.has("more-helper-0") || c.f.has("more-helper-1") || c.f.has("more-helper-2") || c.f.has("renamed-helper") {
		t.Error("not exactly the one that failed is left")
	}
}

// Everything that a reset leaves is in its error, whatever else is.
func TestResetNamesAllThatIsLeft(t *testing.T) {
	ctx := context.Background()
	stuck := func(c *collision, m *SandboxManager, kinds ...string) {
		intercept(m, func(r *http.Request, _ http.RoundTripper) (*http.Response, error) {
			for _, kind := range kinds {
				if kind == "list" && r.URL.Path == "/containers/json" ||
					r.Method != http.MethodGet && (strings.HasPrefix(r.URL.Path, "/containers/"+c.own[kind]) && c.own[kind] != "" || r.URL.Path == "/containers/"+c.names()[kind]) {
					return serverError(r), nil
				}
			}
			return nil, nil
		})
	}
	t.Run("named helper, list", func(t *testing.T) {
		c := newCollision(t)
		c.likeDocker()
		stuck(c, c.m, "helper", "list")
		if err := c.m.ResetPodVM(ctx, c.pod); err == nil || !strings.Contains(err.Error(), "removing its crypt helper") || !strings.Contains(err.Error(), "list the Pod's containers") {
			t.Error(err)
		}
	})
	t.Run("named helper, foreign Pod container", func(t *testing.T) {
		c := newCollision(t, "pod")
		c.likeDocker()
		stuck(c, c.m, "helper")
		if err := c.m.ResetPodVM(ctx, c.pod); !errors.Is(err, ErrForeignInstance) || !strings.Contains(err.Error(), "removing its crypt helper") {
			t.Error(err)
		}
	})
	t.Run("foreign helper and Pod container", func(t *testing.T) {
		c := newCollision(t, "helper", "pod")
		err := c.m.ResetPodVM(ctx, c.pod)
		if foreignOnly(err, kindCryptHelper) == nil || foreignOnly(err, kindPodContainer) == nil {
			t.Error(err)
		}
	})
	t.Run("Pod container, list", func(t *testing.T) {
		c := newCollision(t)
		stuck(c, c.m, "pod", "list")
		if err := c.m.ResetPodVM(ctx, c.pod); err == nil || !strings.Contains(err.Error(), "list the Pod's containers") || strings.Count(err.Error(), "busy") < 2 {
			t.Error(err)
		}
	})
	t.Run("renamed sidecar of unknown owner", func(t *testing.T) {
		c := newCollision(t, "sidecar")
		m := mustFreshManager(t, c.m)
		m.SetKeyring(c.m.keyring)
		c.hook(func(method, path string) int {
			if method == http.MethodGet && path == "/containers/"+c.own["sidecar"]+"/json" {
				return http.StatusInternalServerError
			}
			return 0
		})
		if err := m.ResetPodVM(ctx, c.pod); !errors.Is(err, errOwnerUnknown) || !strings.Contains(err.Error(), c.own["sidecar"]) {
			t.Error(err)
		}
		c.check(t, "reset", true, "sidecar")
	})
	// A plain Pod has no crypt helper, and another instance's under that name is in nobody's way.
	t.Run("plain Pod, foreign helper", func(t *testing.T) {
		m, _ := newTestManager(t, "", func(c *config.Config) { c.InstanceID = "inst-a" })
		pod := testPod("plain")
		if err := m.EnsurePodResources(ctx, pod); err != nil {
			t.Fatal(err)
		}
		other := mustFreshManager(t, m)
		other.docker.instanceLabels = map[string]string{InstanceLabel: "inst-b"}
		if _, err := other.docker.CreateContainer(ctx, PodCryptHelperName(pod), ContainerCreateConfig{Image: m.cfg.SandboxImage}); err != nil {
			t.Fatal(err)
		}
		if err := m.ResetPodVM(ctx, pod); err != nil {
			t.Error(err)
		}
	})
}
