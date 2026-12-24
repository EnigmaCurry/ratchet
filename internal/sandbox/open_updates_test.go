package sandbox

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/EnigmaCurry/ratchet/internal/model"
)

// stuckUpdates is the bench's engine if it answers no update of a container.
type stuckUpdates struct {
	t     *testing.T
	mu    sync.Mutex
	sent  int
	open  int
	moved chan struct{} // gets an element when open changes
}

func (b *limitsBench) stuckUpdates(stuck func(path string) bool) *stuckUpdates {
	s := &stuckUpdates{t: b.t, moved: make(chan struct{}, 1000)}
	count := func(n int) {
		s.mu.Lock()
		s.open += n
		s.sent += max(n, 0)
		s.mu.Unlock()
		select {
		case s.moved <- struct{}{}:
		default: // it has enough to be looked at
		}
	}
	over := make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, "/update") && stuck(r.URL.Path) {
			_, _ = io.Copy(io.Discard, r.Body) // to its end, or a lost client goes unnoticed
			count(1)
			select {
			case <-r.Context().Done():
			case <-over:
			}
			count(-1)
			return
		}
		b.f.ServeHTTP(w, r)
	}))
	b.t.Cleanup(func() { close(over); srv.Close() })
	dc, err := NewDockerClient(srv.URL)
	if err != nil {
		b.t.Fatal(err)
	}
	b.m.docker = dc
	return s
}

// becomes waits until the engine has n open updates.
func (s *stuckUpdates) becomes(what string, n int) {
	s.t.Helper()
	timeout := time.After(10 * time.Second)
	for {
		s.mu.Lock()
		open := s.open
		s.mu.Unlock()
		if open == n {
			return
		}
		select {
		case <-s.moved:
		case <-timeout:
			s.t.Fatalf("%s: %d updates are open at the engine, want %d", what, open, n)
		}
	}
}

func (s *stuckUpdates) count() (sent, open int) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.sent, s.open
}

func anyUpdate(string) bool { return true }

// giveUp makes a change of pod's limits whose client leaves as soon as the engine has it.
func (b *limitsBench) giveUp(s *stuckUpdates, pod model.Pod, cpus float64, memMB int64) {
	b.t.Helper()
	client, leave := context.WithCancel(context.Background())
	defer leave()
	_, before := s.count()
	done := make(chan error, 1)
	go func() {
		_, err := b.m.ChangePodLimits(client, withLimits(pod, cpus, memMB), func(context.Context) (model.Pod, error) {
			b.t.Error("stored")
			return pod, nil
		})
		done <- err
	}()
	s.becomes("the change", before+1)
	leave()
	if err := <-done; !errors.Is(err, model.ErrLimitsNotApplied) {
		b.t.Fatal(err)
	}
}

// TestOneOpenUpdateForAPod: as long as the engine has not answered a change of a Pod's
// limits, no other one is sent, and the answer to that says so at once. The place in the
// quota that it would have needed is free. An idle container is replaced instead.
func TestOneOpenUpdateForAPod(t *testing.T) {
	b := newLimitsBench(t)
	b.start(b.a)
	b.m.BeginTurn(b.a.ID)
	s := b.stuckUpdates(anyUpdate)
	b.giveUp(s, b.a, 1.25, 512)
	limit := reapRemoveTimeout
	t.Cleanup(func() { reapRemoveTimeout = limit })
	reapRemoveTimeout = 2 * time.Second // for one that is sent all the same
	for i := range 200 {
		stored, err := b.change(b.a, 1.5, 600+int64(i))
		if !errors.Is(err, model.ErrLimitsNotApplied) || !errors.Is(limitsReason(err), errUpdateOpen) || stored {
			t.Fatalf("%v, stored %v", err, stored)
		}
		if strings.Contains(err.Error(), "try again, or") || !strings.Contains(err.Error(), "try again later") {
			t.Fatalf("the advice is wrong: %v", err)
		}
	}
	b.has("refused", b.a, 1, 512)
	if sent, open := s.count(); sent != 1 || open != 1 {
		t.Errorf("%d updates were sent, %d are open; want 1", sent, open)
	}
	if stored, err := b.change(b.a, 1, 512); err != nil || !stored {
		t.Errorf("limits that it has: %v, stored %v", err, stored)
	}
	b.start(withLimits(b.b, 0.75, 512))
	b.reset(b.b)

	b.m.EndTurn(b.a.ID)
	if stored, err := b.change(b.a, 1.5, 600); err != nil || !stored {
		t.Errorf("idle: %v, stored %v", err, stored)
	}
	s.becomes("the container is gone", 0)
	b.start(withLimits(b.a, 1.5, 600))
	b.has("started again", b.a, 1.5, 600)
}

func limitsReason(err error) error {
	var refused *limitsRefusedError
	if errors.As(err, &refused) {
		return refused.reason
	}
	return nil
}

// TestOpenUpdateEndsWithTheContainer: whatever takes the container away, and the end of
// Ratchet, end the request.
func TestOpenUpdateEndsWithTheContainer(t *testing.T) {
	ctx := context.Background()
	for name, end := range map[string]func(b *limitsBench) error{
		"reset":         func(b *limitsBench) error { return b.m.ResetPodVM(ctx, b.a) },
		"delete":        func(b *limitsBench) error { return b.m.RemovePodResources(ctx, b.a, true) },
		"new workspace": func(b *limitsBench) error { return b.m.RecreatePodWorkspace(ctx, b.a) },
		"it stopped, seen by the start of another Pod": func(b *limitsBench) error {
			b.f.mu.Lock()
			b.f.containers[PodContainerName(b.a)].running = false
			b.f.mu.Unlock()
			return b.m.EnsurePodResources(ctx, b.b)
		},
		"Ratchet stops": func(b *limitsBench) error {
			run, stop := context.WithCancel(ctx)
			b.m.StartReaper(run)
			stop()
			return nil
		},
	} {
		t.Run(name, func(t *testing.T) {
			b := newLimitsBench(t)
			b.start(b.a)
			b.m.BeginTurn(b.a.ID)
			s := b.stuckUpdates(anyUpdate)
			b.giveUp(s, b.a, 2, 1024)
			if err := end(b); err != nil {
				t.Fatal(err)
			}
			s.becomes(name, 0)
			b.answered(b.a)
		})
	}
	t.Run("given up while Ratchet stops", func(t *testing.T) {
		b := newLimitsBench(t)
		b.start(b.a)
		b.m.BeginTurn(b.a.ID)
		s := b.stuckUpdates(anyUpdate)
		b.m.endLateUpdates()
		b.giveUp(s, b.a, 2, 1024)
		s.becomes("given up", 0)
	})
}

// TestOpenUpdateOfACryptHelper: it is one, too.
func TestOpenUpdateOfACryptHelper(t *testing.T) {
	limit := reapRemoveTimeout
	t.Cleanup(func() { reapRemoveTimeout = limit })
	b := newLimitsBench(t)
	b.start(b.a)
	b.m.BeginTurn(b.a.ID)
	s := b.stuckUpdates(func(path string) bool { return strings.Contains(path, "/ratchet-crypt-") })
	b.a.Encrypted = true
	reapRemoveTimeout = 200 * time.Millisecond
	if stored, err := b.change(b.a, 1.25, 512); err != nil || !stored { // the container has them
		t.Fatalf("%v, stored %v", err, stored)
	}
	reapRemoveTimeout = 2 * time.Second // for one that is sent all the same
	s.becomes("the helper's", 1)
	if _, err := b.change(b.a, 1.5, 512); !errors.Is(limitsReason(err), errUpdateOpen) {
		t.Fatalf("the next one: %v", err)
	}
	b.has("as before", b.a, 1.25, 512)
	b.start(withLimits(b.b, 0.75, 512))
}

// TestOpenUpdatesHaveABound: for all Pods together. An update that finds no room is
// refused after a moment, and sent once there is some.
func TestOpenUpdatesHaveABound(t *testing.T) {
	wait, limit := updateSlotWait, reapRemoveTimeout
	t.Cleanup(func() { updateSlotWait, reapRemoveTimeout = wait, limit })
	const most = 16 // as in design.md
	b := newLimitsBench(t)
	b.quota = UserQuota{}
	pods := make([]model.Pod, most+1)
	for i := range pods {
		pods[i] = withLimits(testPod(fmt.Sprint("p", i)), 1, 512)
		b.start(pods[i])
		b.m.BeginTurn(pods[i].ID)
	}
	s := b.stuckUpdates(anyUpdate)
	for _, pod := range pods[:most] {
		b.giveUp(s, pod, 2, 1024)
	}
	last := pods[most]
	updateSlotWait, reapRemoveTimeout = 20*time.Millisecond, 2*time.Second
	if _, err := b.change(last, 2, 1024); !errors.Is(limitsReason(err), errUpdateOpen) {
		t.Fatalf("one too many: %v", err)
	}
	b.has("refused", last, 1, 512)
	if sent, _ := s.count(); sent != most {
		t.Errorf("%d updates were sent, want %d", sent, most)
	}
	updateSlotWait, reapRemoveTimeout = time.Hour, limit
	done := make(chan struct{})
	go func() {
		defer close(done)
		client, leave := context.WithTimeout(context.Background(), time.Minute)
		defer leave()
		go func() { s.sentMore(most); leave() }()
		_, _ = b.m.ChangePodLimits(client, withLimits(last, 2, 1024), func(context.Context) (model.Pod, error) { return last, nil })
	}()
	b.reset(pods[0])
	<-done
	if sent, _ := s.count(); sent != most+1 {
		t.Errorf("%d updates were sent, want one more than %d", sent, most)
	}
}

// sentMore waits until more than n updates were sent.
func (s *stuckUpdates) sentMore(n int) {
	timeout := time.After(10 * time.Second)
	for {
		if sent, _ := s.count(); sent > n {
			return
		}
		select {
		case <-s.moved:
		case <-timeout:
			return
		}
	}
}
