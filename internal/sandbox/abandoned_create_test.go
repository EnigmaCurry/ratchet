package sandbox

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/EnigmaCurry/ratchet/internal/config"
	"github.com/EnigmaCurry/ratchet/internal/model"
)

// slowEngine is f behind an engine that takes its time over the first create
// whose URL contains what, and finishes it even if the client is gone by then.
func slowEngine(t *testing.T, m *SandboxManager, f *fakeDocker, what string, slow func(ctx context.Context)) (finished <-chan struct{}) {
	t.Helper()
	done := make(chan struct{})
	var first atomic.Bool
	first.Store(true)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPost && strings.Contains(r.URL.String(), what) && first.CompareAndSwap(true, false) {
			defer close(done)
			body, _ := io.ReadAll(r.Body) // to its end, or a lost client goes unnoticed
			slow(r.Context())
			r = r.WithContext(context.WithoutCancel(r.Context()))
			r.Body = io.NopCloser(bytes.NewReader(body))
		}
		f.ServeHTTP(w, r)
	}))
	t.Cleanup(srv.Close)
	dc, err := NewDockerClient(srv.URL)
	if err != nil {
		t.Fatal(err)
	}
	m.docker = dc
	return done
}

// TestPodDeleteLeavesNoAbandonedCreate deletes a Pod while the engine is at a
// create for it. An engine finishes a create that its client gave up, so the
// delete has to come after it.
func TestPodDeleteLeavesNoAbandonedCreate(t *testing.T) {
	boot := func(ctx context.Context, m *SandboxManager, pod model.Pod) error {
		return m.EnsurePodResources(ctx, pod)
	}
	reset := func(ctx context.Context, m *SandboxManager, pod model.Pod) error {
		return m.RecreatePodWorkspace(ctx, pod)
	}
	for _, tc := range []struct {
		name, what string
		call       func(context.Context, *SandboxManager, model.Pod) error
	}{
		{"volume", "/volumes/create", boot},
		{"network", "/networks/create", boot},
		{"firewall", "/containers/create?name=ratchet-fw-", boot},
		{"container", "/containers/create?name=ratchet-pod-", boot},
		{"volume of a reset whose client is gone", "/volumes/create", reset},
	} {
		t.Run(tc.name, func(t *testing.T) {
			m, f := newTestManager(t, "", nil)
			pod := testPod("late")
			ps := m.getPodState(podKey(pod))
			arrived, deleted := make(chan struct{}), make(chan struct{})
			finished := slowEngine(t, m, f, tc.what, func(client context.Context) {
				close(arrived)
				select {
				case <-client.Done(): // given up: the engine is done after the delete
					<-deleted
				case <-time.After(300 * time.Millisecond):
				}
			})
			ctx, gone := context.WithCancel(context.Background())
			defer gone()
			called := make(chan error, 1)
			go func() { called <- tc.call(ctx, m, pod) }()
			<-arrived
			gone()
			err := m.RemovePodResources(context.Background(), pod, true)
			close(deleted)
			if err != nil {
				t.Fatal(err)
			}
			<-called
			<-finished
			if ps.checkNotDeleted() == nil {
				t.Error("the Pod is not marked as deleted")
			}
			f.mu.Lock()
			defer f.mu.Unlock()
			if len(f.containers)+len(f.volumes)+len(f.networks) != 0 {
				t.Errorf("left: containers %v, volumes %v, networks %v", f.containers, f.volumes, f.networks)
			}
		})
	}
}

// TestAbandonedStartIsCounted: the client of a first command goes away while the
// engine starts the container. It runs, so it counts against the owner's quota.
func TestAbandonedStartIsCounted(t *testing.T) {
	m, f := newTestManager(t, "", func(c *config.Config) { c.DefaultUserMaxRunningPods = 1 })
	a, b := testPod("a"), testPod("b")
	a.OwnerUserID, b.OwnerUserID = "u", "u"
	a.EgressPolicy = &model.PodEgressPolicy{Mode: model.EgressModeOffline} // no firewall container starts first
	ctx, gone := context.WithCancel(context.Background())
	finished := slowEngine(t, m, f, "/start", func(client context.Context) {
		gone()
		select {
		case <-client.Done():
		case <-time.After(300 * time.Millisecond):
		}
	})
	if err := m.EnsurePodResources(ctx, a); err == nil {
		t.Fatal("the start of a client that is gone went on to its end")
	}
	<-finished
	running := func() (n int) {
		f.mu.Lock()
		defer f.mu.Unlock()
		for _, p := range []model.Pod{a, b} {
			if c := f.containers[PodContainerName(p)]; c != nil && c.running {
				n++
			}
		}
		return n
	}
	err := m.EnsurePodResources(context.Background(), b)
	if n := running(); n != 1 {
		t.Fatalf("%d Pods run with a limit of 1 (second start: %v)", n, err)
	}
	if err := m.EnsurePodResources(context.Background(), a); err != nil {
		t.Fatalf("the first Pod's next use: %v", err)
	}
}

// TestAbandonedCreateHasABound: a create that the engine never finishes does not
// hold its Pod for ever once it is given up, and one that is given up before it
// began is not sent.
func TestAbandonedCreateHasABound(t *testing.T) {
	defer func(d time.Duration) { createGrace = d }(createGrace)
	createGrace = 50 * time.Millisecond
	m, f := newTestManager(t, "", nil)
	arrived, end := make(chan struct{}), make(chan struct{})
	slowEngine(t, m, f, "/volumes/create", func(context.Context) { close(arrived); <-end })
	defer close(end)
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- m.docker.CreateVolume(ctx, "v", nil) }()
	<-arrived
	select {
	case err := <-done:
		t.Fatalf("ended before it was given up: %v", err)
	case <-time.After(4 * createGrace):
	}
	cancel()
	select {
	case err := <-done:
		if !errors.Is(err, context.Canceled) {
			t.Errorf("error %v, want context.Canceled", err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("a create that hangs is waited for without a bound")
	}
	if err := m.docker.CreateVolume(ctx, "w", nil); !errors.Is(err, context.Canceled) {
		t.Errorf("a create after the cancel: %v", err)
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if len(f.volumes) != 0 {
		t.Errorf("volumes %v", f.volumes)
	}
}

// TestLateCreateOfADeletedPodIsSwept: the engine takes longer than the delete waits.
// What it makes after that goes once it has answered, but not if the Pod stays, nor
// if its names can be those of another Pod by then.
func TestLateCreateOfADeletedPodIsSwept(t *testing.T) {
	defer func(d time.Duration) { createGrace = d }(createGrace)
	createGrace = 20 * time.Millisecond
	for _, tc := range []struct {
		name, what string
		undo, slug bool
		left       int
	}{
		{"volume", "/volumes/create", false, false, 0},
		{"network", "/networks/create", false, false, 0},
		{"firewall", "/containers/create?name=ratchet-fw-", false, false, 0},
		{"container", "/containers/create?name=ratchet-pod-", false, false, 0},
		{"the Pod stays", "/volumes/create", true, false, 1},
		{"named by its slug alone", "/volumes/create", false, true, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			m, f := newTestManager(t, "", nil)
			pod := testPod("late")
			if !tc.slug {
				pod.OwnerUserID = "u"
			}
			arrived, answer := make(chan struct{}), make(chan struct{})
			finished := slowEngine(t, m, f, tc.what, func(context.Context) { close(arrived); <-answer })
			release := sync.OnceFunc(func() { close(answer) })
			defer release()
			called := make(chan error, 1)
			go func() { called <- m.EnsurePodResources(context.Background(), pod) }()
			<-arrived
			if err := m.RemovePodResources(context.Background(), pod, true); err != nil {
				t.Fatal(err)
			}
			if err := <-called; !errors.Is(err, context.Canceled) {
				t.Errorf("start: %v", err)
			}
			if tc.undo {
				m.UndoPodRemoval(pod)
			}
			late := m.docker.lateCreates(PodContainerName(pod), PodFirewallContainerName(pod), PodNetworkName(pod), PodVolumeName(pod))
			if len(late) != 1 {
				t.Fatalf("%d creates unanswered, want 1", len(late))
			}
			left := func() int {
				f.mu.Lock()
				defer f.mu.Unlock()
				return len(f.containers) + len(f.volumes) + len(f.networks)
			}
			if n := left(); n != 0 {
				t.Fatalf("%d resources before the engine answered", n)
			}
			swept := make(chan struct{})
			f.mu.Lock()
			f.requestHook = func(method, path string) int {
				if method == http.MethodDelete && strings.HasPrefix(path, "/volumes/") {
					close(swept) // the last step of a sweep
				}
				return 0
			}
			f.mu.Unlock()
			release()
			<-finished
			<-late[0]
			if tc.left == 0 {
				select {
				case <-swept:
				case <-time.After(10 * time.Second):
					t.Fatal("no sweep")
				}
				waitFor(t, 5*time.Second, "the sweep to end", func() bool { return left() == 0 })
				return
			}
			select {
			case <-swept:
				t.Error("swept")
			case <-time.After(100 * time.Millisecond):
			}
			if n := left(); n != tc.left {
				t.Errorf("%d resources left, want %d", n, tc.left)
			}
		})
	}
}

// TestStartGivenUpKeepsItsPlace: the engine takes longer over a container's start than
// its caller waits. The container can run at any moment, so the Pod keeps its place in
// the quota, also when the engine refuses to remove it, until the engine has answered.
// Then the place depends on whether it runs.
func TestStartGivenUpKeepsItsPlace(t *testing.T) {
	defer func(d time.Duration) { createGrace = d }(createGrace)
	createGrace = 20 * time.Millisecond
	for _, runs := range []bool{true, false} {
		m, f := newTestManager(t, "", func(c *config.Config) { c.DefaultUserMaxRunningPods = 1 })
		a, b := testPod("a"), testPod("b")
		a.OwnerUserID, b.OwnerUserID = "u", "u"
		a.EgressPolicy = &model.PodEgressPolicy{Mode: model.EgressModeOffline} // no firewall container starts first
		ctx, gone := context.WithCancel(context.Background())
		answer := make(chan struct{})
		finished := slowEngine(t, m, f, "/start", func(context.Context) { gone(); <-answer })
		release := sync.OnceFunc(func() { close(answer) })
		defer release()
		if err := m.EnsurePodResources(ctx, a); !errors.Is(err, context.Canceled) {
			t.Fatalf("the start that was given up: %v", err)
		}
		ps := m.getPodState(podKey(a))
		late := m.docker.lateCreates(ps.containerID)
		if len(late) != 1 {
			t.Fatalf("%d starts unanswered, want 1", len(late))
		}
		if err := m.EnsurePodResources(context.Background(), b); !errors.Is(err, model.ErrUserQuotaExceeded) {
			t.Errorf("another start while the engine is at the first: %v, want ErrUserQuotaExceeded", err)
		}
		refuse := func(method, path string) int {
			if method == http.MethodDelete || (!runs && strings.HasSuffix(path, "/start")) {
				return http.StatusInternalServerError
			}
			return 0
		}
		f.mu.Lock()
		f.requestHook = refuse
		f.mu.Unlock()
		m.reapPod(context.Background(), ps)
		if err := m.EnsurePodResources(context.Background(), b); !errors.Is(err, model.ErrUserQuotaExceeded) {
			t.Errorf("another start after the reaper could not remove the first: %v, want ErrUserQuotaExceeded", err)
		}
		release()
		<-finished
		<-late[0]
		f.mu.Lock()
		f.requestHook = nil
		running := f.containers[PodContainerName(a)].running
		f.mu.Unlock()
		if running != runs {
			t.Fatalf("the first container runs: %v, want %v", running, runs)
		}
		if err := m.EnsurePodResources(context.Background(), b); errors.Is(err, model.ErrUserQuotaExceeded) != runs {
			t.Errorf("another start once the engine has answered, the first runs %v: %v", runs, err)
		}
	}
}

// TestStartAnsweredDuringTheCheckKeepsItsPlace: the engine finishes the start after it
// said that the container does not run, and before that is looked at.
func TestStartAnsweredDuringTheCheckKeepsItsPlace(t *testing.T) {
	m, f := newTestManager(t, "", nil)
	pod := testPod("a")
	if err := m.EnsurePodResources(context.Background(), pod); err != nil {
		t.Fatal(err)
	}
	name, asked := PodContainerName(pod), 0
	c := f.containers[name]
	c.running = false
	f.requestHook = func(_, path string) int {
		if path == "/containers/"+name+"/json" {
			if asked++; asked == 2 {
				f.mu.Lock()
				c.running = true
				f.mu.Unlock()
			}
		}
		return 0
	}
	if m.containerStopped(context.Background(), name) {
		t.Error("taken for stopped")
	}
}

// TestLateCreateEnds: a create that was given up is known until the engine has answered
// it, and is cut off after lateCreateLimit if it does not.
func TestLateCreateEnds(t *testing.T) {
	defer func(grace, limit time.Duration) { createGrace, lateCreateLimit = grace, limit }(createGrace, lateCreateLimit)
	createGrace = 20 * time.Millisecond
	for _, answered := range []bool{true, false} {
		lateCreateLimit = time.Hour
		if !answered {
			lateCreateLimit = 50 * time.Millisecond
		}
		m, f := newTestManager(t, "", nil)
		ctx, gone := context.WithCancel(context.Background())
		answer := make(chan struct{})
		cut := make(chan bool, 1)
		slowEngine(t, m, f, "/volumes/create", func(client context.Context) {
			gone()
			select {
			case <-client.Done():
				cut <- true
			case <-answer:
				cut <- false
			}
		})
		release := sync.OnceFunc(func() { close(answer) })
		defer release()
		if err := m.docker.CreateVolume(ctx, "v", nil); !errors.Is(err, context.Canceled) {
			t.Fatal(err)
		}
		if answered {
			if len(m.docker.lateCreates("v")) != 1 || len(m.docker.lateCreates("w")) != 0 {
				t.Error("the create is not known as late")
			}
			release()
		}
		select {
		case got := <-cut:
			if got == answered {
				t.Errorf("answered %v: cut off %v", answered, got)
			}
		case <-time.After(10 * time.Second):
			t.Error("a create that is never answered goes on without a bound")
		}
		waitFor(t, 10*time.Second, "the create to be forgotten", func() bool { return len(m.docker.lateCreates("v")) == 0 })
	}
}
