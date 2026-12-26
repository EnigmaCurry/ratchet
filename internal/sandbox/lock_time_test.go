package sandbox

import (
	"context"
	"io"
	"net/http"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"
)

// slowInspector lets no inspection of a crypt helper succeed: it ends in a server error after wait, or
// with the request. It notes when each removal of the helper is sent and how much time that has.
type slowInspector struct {
	next     http.RoundTripper
	helper   string // its name
	id       string
	wait     time.Duration
	failures int // of the first removals of helper

	mu       sync.Mutex
	removals []time.Time
	left     []time.Duration
}

func (s *slowInspector) RoundTrip(r *http.Request) (*http.Response, error) {
	failed := &http.Response{StatusCode: http.StatusInternalServerError, Body: io.NopCloser(strings.NewReader("busy")), Request: r}
	switch {
	case r.Method == http.MethodGet && (r.URL.Path == "/containers/"+s.helper+"/json" || r.URL.Path == "/containers/"+s.id+"/json"):
		select {
		case <-time.After(s.wait):
			return failed, nil
		case <-r.Context().Done():
			return nil, r.Context().Err()
		}
	case r.Method == http.MethodDelete && r.URL.Path == "/containers/"+s.helper:
		s.mu.Lock()
		defer s.mu.Unlock()
		end, ok := r.Context().Deadline()
		if !ok {
			end = time.Now().Add(time.Hour)
		}
		s.removals, s.left = append(s.removals, time.Now()), append(s.left, time.Until(end))
		if len(s.removals) <= s.failures {
			return failed, nil
		}
	}
	return s.next.RoundTrip(r)
}

// However slowly the engine fails to inspect, a lock has the crypt helper removed: soon, and with
// the removal's whole time. The limits are a twentieth of the real ones.
func TestLockRemovesCryptHelperOnSlowEngine(t *testing.T) {
	if cryptUmountTimeout != 10*time.Second || cryptLookTimeout != 5*time.Second || cryptRemoveTimeout != 30*time.Second || queryTimeout != 30*time.Second {
		t.Errorf("limits %v, %v, %v, %v: docs/design.md has the sum", cryptUmountTimeout, cryptLookTimeout, cryptRemoveTimeout, queryTimeout)
	}
	umount, look, remove, query := cryptUmountTimeout, cryptLookTimeout, cryptRemoveTimeout, queryTimeout
	t.Cleanup(func() {
		cryptUmountTimeout, cryptLookTimeout, cryptRemoveTimeout, queryTimeout = umount, look, remove, query
	})
	const scale = 20
	cryptUmountTimeout, cryptLookTimeout, cryptRemoveTimeout, queryTimeout = umount/scale, look/scale, remove/scale, query/scale

	ctx := context.Background()
	detach := func(u *unknownOwner) error { return u.m.DetachEncryptedWorkspace(ctx, u.pod) }
	reset := func(u *unknownOwner) error { return u.m.ResetPodVM(ctx, u.pod) }
	t.Run("all", func(t *testing.T) { // over before the limits are set back
		for engine, wait := range map[string]time.Duration{"at once": 0, "after 4 s": 4 * time.Second / scale, "after 11 s": 11 * time.Second / scale, "never": time.Hour} {
			for name, tc := range map[string]struct {
				failures int
				steps    []func(*unknownOwner) error // the last one removes the helper
			}{
				"detach":             {0, []func(*unknownOwner) error{detach}},
				"reset":              {0, []func(*unknownOwner) error{reset}},
				"auto-lock, again":   {1, []func(*unknownOwner) error{detach, detach}},
				"reset that follows": {1, []func(*unknownOwner) error{detach, reset}},
			} {
				t.Run(name+", inspections fail "+engine, func(t *testing.T) {
					t.Parallel()
					u := newUnknownOwner(t, "inst-a")
					u.kr.mu.Lock()
					clear(u.kr.deks)
					u.kr.mu.Unlock()
					s := &slowInspector{next: u.m.docker.httpc.Transport, helper: u.name["helper"], id: u.ids["helper"], wait: wait, failures: tc.failures}
					u.m.docker.httpc.Transport = s
					for i, step := range tc.steps {
						began := time.Now()
						err := step(u)
						s.mu.Lock()
						if len(s.removals) <= i {
							t.Fatalf("step %d: the helper was not removed: %v", i, err)
						}
						if took, most := s.removals[i].Sub(began), cryptUmountTimeout+cryptLookTimeout; took > most+time.Second {
							t.Errorf("step %d: removed after %v, want at most %v", i, took, most)
						}
						if s.left[i] < cryptRemoveTimeout-cryptLookTimeout/2 {
							t.Errorf("step %d: the removal had only %v, want %v", i, s.left[i], cryptRemoveTimeout)
						}
						s.mu.Unlock()
						if there := slices.Contains(u.left(), "helper"); there != (i < tc.failures) {
							t.Errorf("step %d: the helper is there: %v", i, there)
						}
						if i < tc.failures && err == nil {
							t.Errorf("step %d: no error although the helper is still there", i)
						}
					}
				})
			}
		}
	})
}
