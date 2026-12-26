package sandbox

import (
	"context"
	"errors"
	"io"
	"net"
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
	reset := func(w http.ResponseWriter, _ *http.Request) { // of the connection
		conn, _, err := w.(http.Hijacker).Hijack()
		if err != nil {
			t.Error(err)
			return
		}
		_ = conn.(*net.TCPConn).SetLinger(0)
		_ = conn.Close()
	}
	cutOff := status(200, `{"Id":"x","Name":"x"`)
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
		"a reset connection":   {[]http.HandlerFunc{reset, nil}, 2, false},
		"reset connections":    {[]http.HandlerFunc{reset}, 3, true},
		"a cut-off answer":     {[]http.HandlerFunc{cutOff, nil}, 2, false},
		"cut-off answers":      {[]http.HandlerFunc{cutOff}, 3, true},
		"an empty answer":      {[]http.HandlerFunc{status(200, ""), nil}, 1, true},
		"an answer without id": {[]http.HandlerFunc{status(200, "{}"), nil}, 1, true},
		"another is not there": {[]http.HandlerFunc{status(500, "getting dependency: no container with ID 0123abcd found in database: no such container")}, 3, true},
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
				_, _ = w.Write([]byte(`{"Id":"x","Name":"x"}`))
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

// Podman says with a 500 that a container is not there. That counts only for the container that was
// asked for, and never for what is no container.
func TestOnlyTheAskedContainerIsNotThere(t *testing.T) {
	const id = "862f2b69cf7800dfb6a414f1d8b4fcc46ee834252062a9d233ac8e53e59d79da"
	for _, tc := range []struct {
		status        int
		message, name string
		missing       bool
	}{
		{404, ``, "ratchet-pod-x", true},
		{500, `{"cause":"no such container","message":"no container with name or ID \"ratchet-pod-x\" found: no such container","response":500}`, "ratchet-pod-x", true},
		{500, `{"cause":"no such container","message":"no container with ID ` + id + ` found in database: no such container","response":500}`, id, true},
		{500, `{"message":"No Such Container: ratchet-pod-x"}`, "ratchet-pod-x", true},
		{500, `{"message":"no such container"}`, "ratchet-pod-x", false},
		{500, `{"message":"getting dependency: no container with ID ` + id + ` found in database: no such container"}`, "ratchet-pod-x", false},
		{500, `{"message":"getting dependency of ratchet-pod-x: no container with ID ` + id + ` found in database: no such container"}`, "ratchet-pod-x", false},
		{500, `{"message":"no container with name or ID \"ratchet-pod-x\" is of use: no container with ID ` + id + ` found in database: no such container"}`, "ratchet-pod-x", false},
		{500, `{"message":"no container with ID ` + id + ` is of use: no container with name or ID \"ratchet-pod-x\" found: no such container"}`, "ratchet-pod-x", true},
		{500, `{"message":"no container with name or ID \"ratchet-pod-x-2\" found: no such container"}`, "ratchet-pod-x", false},
		{500, `{"message":"no container with name or ID \"my.ratchet-pod-x\" found: no such container"}`, "ratchet-pod-x", false},
		{500, `{"message":"ratchet-pod-x: internal engine error"}`, "ratchet-pod-x", false},
		{503, `{"message":"No such container: ratchet-pod-x"}`, "ratchet-pod-x", false},
	} {
		engine := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { http.Error(w, tc.message, tc.status) }))
		dc, err := NewDockerClient(engine.URL)
		if err != nil {
			t.Fatal(err)
		}
		ctx := t.Context()
		if _, err := dc.InspectContainer(ctx, tc.name); errors.Is(err, ErrNotFound) != tc.missing || err == nil {
			t.Errorf("container %s, %d %s: %v, want missing %v", tc.name, tc.status, tc.message, err, tc.missing)
		}
		_, network := dc.InspectNetwork(ctx, tc.name)
		_, volume := dc.InspectVolume(ctx, tc.name)
		_, image := dc.InspectImage(ctx, tc.name)
		for kind, err := range map[string]error{"network": network, "volume": volume, "image": image} {
			if errors.Is(err, ErrNotFound) != (tc.status == 404) || err == nil {
				t.Errorf("%s %s, %d %s: %v", kind, tc.name, tc.status, tc.message, err)
			}
		}
		engine.Close()
	}
}

// Podman's 500 "no such container" to a removal is only taken for done when a look confirms that
// the container is gone: the message can name its id, or another container (backlog #279).
func TestRemovedContainerIsLookedFor(t *testing.T) {
	limit := goneLookTimeout
	t.Cleanup(func() { goneLookTimeout = limit })
	goneLookTimeout = 100 * time.Millisecond
	const race = `{"cause":"no such container","message":"retrieving exec session 818b from container 862f: no container with ID 862f found in database: no such container","response":500}`
	for name, tc := range map[string]struct {
		status, looks int
		look          http.HandlerFunc
		gone          bool
	}{
		"404":               {404, 0, nil, true},
		"500, gone":         {500, 1, func(w http.ResponseWriter, r *http.Request) { http.NotFound(w, r) }, true},
		"500, there":        {500, 1, func(w http.ResponseWriter, _ *http.Request) { _, _ = io.WriteString(w, `{"Id":"0123"}`) }, false},
		"500, look fails":   {500, 1, func(w http.ResponseWriter, _ *http.Request) { http.Error(w, "busy", 500) }, false},
		"500, look hangs":   {500, 1, func(_ http.ResponseWriter, r *http.Request) { <-r.Context().Done() }, false},
		"500, another gone": {500, 1, func(w http.ResponseWriter, _ *http.Request) { http.Error(w, race, 500) }, false},
	} {
		t.Run(name, func(t *testing.T) {
			var looks atomic.Int32
			engine := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Method == http.MethodDelete {
					http.Error(w, race, tc.status)
					return
				}
				looks.Add(1)
				tc.look(w, r)
			}))
			defer engine.Close()
			dc, err := NewDockerClient(engine.URL)
			if err != nil {
				t.Fatal(err)
			}
			began := time.Now()
			err = dc.RemoveContainer(t.Context(), "ratchet-pod-x", true)
			if took := time.Since(began); took > 10*time.Second {
				t.Errorf("took %v", took)
			}
			if (err == nil) != tc.gone || errors.Is(err, ErrNotFound) || int(looks.Load()) != tc.looks {
				t.Errorf("%v after %d looks, want gone %v after %d", err, looks.Load(), tc.gone, tc.looks)
			}
			if err != nil && !strings.Contains(err.Error(), "HTTP 500") || err != nil && !strings.Contains(err.Error(), "862f") {
				t.Errorf("the answer to the removal is lost: %v", err)
			}
		})
	}
}

// A lock whose removal of the crypt helper is answered with that another container is missing has
// not removed it, and says so.
func TestLockIsNotDoneWhenAnotherContainerIsMissing(t *testing.T) {
	u := newUnknownOwner(t, "inst-a")
	u.kr.mu.Lock()
	clear(u.kr.deks)
	u.kr.mu.Unlock()
	next := u.m.docker.httpc.Transport
	u.m.docker.httpc.Transport = roundTrip(func(r *http.Request) (*http.Response, error) {
		// The unmount fails, too.
		if r.Method == http.MethodDelete || r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/exec") {
			return &http.Response{StatusCode: http.StatusInternalServerError, Body: io.NopCloser(strings.NewReader(`{"message":"getting dependency: no container with ID 0123abcd found in database: no such container"}`)), Request: r}, nil
		}
		return next.RoundTrip(r)
	})
	if err := u.m.DetachEncryptedWorkspace(t.Context(), u.pod); err == nil || !strings.Contains(err.Error(), "0123abcd") {
		t.Errorf("error: %v", err)
	}
	if !slices.Contains(u.left(), "helper") {
		t.Fatal("the helper is gone, so this shows nothing")
	}
	u.m.docker.httpc.Transport = next
	if err := u.m.DetachEncryptedWorkspace(t.Context(), u.pod); err != nil {
		t.Errorf("again: %v", err)
	}
}

type roundTrip func(*http.Request) (*http.Response, error)

func (f roundTrip) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

// The first look at the crypt helper of a locked Pod fails, and the second says that it is another
// instance's: it stays.
func TestLockKeepsHelperThatASecondLookSaysIsAnothers(t *testing.T) {
	u := newUnknownOwner(t, "inst-b")
	u.kr.mu.Lock()
	clear(u.kr.deks)
	u.kr.mu.Unlock()
	looks := 0
	u.f.mu.Lock()
	u.f.requestHook = func(method, path string) int {
		if method == http.MethodGet && path == "/containers/"+u.name["helper"]+"/json" {
			if looks++; looks == 1 {
				return http.StatusInternalServerError
			}
		}
		return 0
	}
	u.f.mu.Unlock()
	if err := u.m.DetachEncryptedWorkspace(t.Context(), u.pod); !errors.Is(err, ErrForeignInstance) || looks < 2 {
		t.Errorf("error after %d looks: %v", looks, err)
	}
	if !slices.Contains(u.left(), "helper") {
		t.Error("the other instance's helper was removed")
	}
}

// An answer that does not describe the crypt helper is not one that it does not run: a lock then
// removes it.
func TestLockRemovesCryptHelperThatIsNotDescribed(t *testing.T) {
	u := newUnknownOwner(t, "inst-a")
	u.kr.mu.Lock()
	clear(u.kr.deks)
	u.kr.mu.Unlock()
	u.m.docker.httpc.Transport = notDescribed{u.m.docker.httpc.Transport, "/containers/" + u.name["helper"] + "/json"}
	if err := u.m.DetachEncryptedWorkspace(t.Context(), u.pod); err != nil {
		t.Error(err)
	}
	if left := u.left(); slices.Contains(left, "helper") {
		t.Errorf("left: %v", left)
	}
}

// notDescribed answers {} to a request for path.
type notDescribed struct {
	http.RoundTripper
	path string
}

func (n notDescribed) RoundTrip(r *http.Request) (*http.Response, error) {
	if r.URL.Path != n.path {
		return n.RoundTripper.RoundTrip(r)
	}
	return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader("{}")), Request: r}, nil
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
