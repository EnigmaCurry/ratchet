package sandbox

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/EnigmaCurry/ratchet/internal/config"
)

// A delete passes although the engine fails to say whose a resource is once or twice in a row;
// after the third time the resource stays, and the error names it.
func TestOwnerIsAskedAgain(t *testing.T) {
	for _, kind := range destructive["delete"].kinds {
		for fails := 1; fails <= 3; fails++ {
			u := newUnknownOwner(t, "inst-a")
			asked := 0
			u.f.mu.Lock()
			u.f.requestHook = func(method, path string) int {
				if method != http.MethodGet || !slices.Contains([]string{"/containers/" + u.name[kind] + "/json", "/containers/" + u.ids[kind] + "/json", "/networks/" + u.name[kind], "/volumes/" + u.name[kind]}, path) {
					return 0
				}
				u.f.mu.Lock()
				defer u.f.mu.Unlock()
				if asked++; asked <= fails || fails == 3 {
					return http.StatusServiceUnavailable
				}
				return 0
			}
			u.f.mu.Unlock()
			err := destructive["delete"].run(u.m, u.pod)
			left := u.left()
			if fails < 3 && (err != nil || len(left) > 0) {
				t.Errorf("%s, %d errors: %v, left %v", kind, fails, err, left)
			}
			if fails == 3 && (err == nil || !strings.Contains(err.Error(), u.name[kind]) || !slices.Contains(left, kind) || !slices.Contains(left, "volume")) {
				t.Errorf("%s, only errors: %v, left %v", kind, err, left)
			}
		}
	}
}

// What is asked again, and how often, for each kind of resource.
func TestWhatOwnerIsAskedAgainAfter(t *testing.T) {
	if want := []time.Duration{100 * time.Millisecond, 300 * time.Millisecond}; !slices.Equal(realOwnerAskWaits, want) {
		t.Errorf("pauses %v, want %v", realOwnerAskWaits, want)
	}
	timeout := queryTimeout
	t.Cleanup(func() { queryTimeout = timeout })
	status := func(code int, body string) http.HandlerFunc {
		return func(w http.ResponseWriter, _ *http.Request) { http.Error(w, body, code) }
	}
	hang := func(_ http.ResponseWriter, r *http.Request) { <-r.Context().Done() }
	drop := func(http.ResponseWriter, *http.Request) { panic(http.ErrAbortHandler) }
	for name, tc := range map[string]struct {
		answers []http.HandlerFunc // the last one repeats
		tries   int32
		unknown bool
	}{
		"one server error":     {[]http.HandlerFunc{status(500, "busy"), nil}, 2, false},
		"two server errors":    {[]http.HandlerFunc{status(503, "busy"), status(500, "busy"), nil}, 3, false},
		"server errors":        {[]http.HandlerFunc{status(500, "busy")}, 3, true},
		"a dropped connection": {[]http.HandlerFunc{drop, nil}, 2, false},
		"dropped connections":  {[]http.HandlerFunc{drop}, 3, true},
		"not there":            {[]http.HandlerFunc{status(404, "")}, 1, false},
		"not there, as Podman": {[]http.HandlerFunc{status(500, "no such container")}, 1, false},
		"a refusal":            {[]http.HandlerFunc{status(403, "no")}, 1, true},
		"a timeout":            {[]http.HandlerFunc{hang, nil}, 1, true},
		"error, then timeout":  {[]http.HandlerFunc{status(500, "busy"), hang, nil}, 2, true},
	} {
		t.Run(name, func(t *testing.T) {
			if queryTimeout = timeout; strings.Contains(name, "timeout") {
				queryTimeout = 100 * time.Millisecond
			}
			var tries atomic.Int32
			engine := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Method == http.MethodDelete {
					w.WriteHeader(http.StatusNoContent)
					return
				}
				n := int(tries.Add(1))
				if answer := tc.answers[min(n, len(tc.answers))-1]; answer != nil {
					answer(w, r)
					return
				}
				_, _ = w.Write([]byte(`{}`))
			}))
			// Else Go sends a request again by itself when a used connection was dropped.
			engine.Config.SetKeepAlivesEnabled(false)
			engine.Start()
			defer engine.Close()
			m, err := NewManager(config.Config{DockerHost: engine.URL, InstanceID: "inst-a"})
			if err != nil {
				t.Fatal(err)
			}
			for kind, ask := range map[string]func() error{
				"container": func() error { return m.foreignContainer(t.Context(), kindPodContainer, "x") },
				"network":   func() error { return m.foreignNetwork(t.Context(), "x") },
				"image":     func() error { return m.foreignImage(t.Context(), "x") },
				"volume":    func() error { return m.removeOwnedVolume(t.Context(), "x") },
			} {
				tries.Store(0)
				if err := ask(); errors.Is(err, errOwnerUnknown) != tc.unknown || !tc.unknown && err != nil || tries.Load() != tc.tries {
					t.Errorf("%s: %v after %d tries, want %d", kind, err, tries.Load(), tc.tries)
				}
			}
		})
	}
}

// A teardown or a client that ends the operation in a pause does not wait for that to pass.
func TestOwnerIsNotAskedAgainOnceCancelled(t *testing.T) {
	waits := ownerAskWaits
	ownerAskWaits = []time.Duration{time.Hour}
	t.Cleanup(func() { ownerAskWaits = waits })
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	asked := 0
	got := make(chan error, 1)
	go func() {
		_, err := askOwner(ctx, func(context.Context, string) (int, error) {
			asked++
			time.AfterFunc(10*time.Millisecond, cancel) // most likely in the pause; before it is as good
			return 0, &DockerError{Status: http.StatusInternalServerError, Message: "busy"}
		}, "x")
		got <- err
	}()
	select {
	case err := <-got:
		if !errors.Is(err, context.Canceled) || !strings.Contains(err.Error(), "busy") || asked != 1 {
			t.Errorf("%v after %d tries", err, asked)
		}
		if err := lookFailed(kindPodContainer, "x", err); !errors.Is(err, errOwnerUnknown) {
			t.Errorf("not left alone: %v", err)
		}
	case <-time.After(30 * time.Second):
		t.Fatal("still waits")
	}
}
