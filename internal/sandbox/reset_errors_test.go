package sandbox

import (
	"bytes"
	"context"
	"errors"
	"log"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/EnigmaCurry/ratchet/internal/model"
)

// With the engine down a lock is told that the workspace and the container of the Pod may
// still be there, and leaves the logging to its caller. It succeeds once the engine is back.
func TestResetOfEncryptedPodWithEngineDown(t *testing.T) {
	ctx := context.Background()
	m, f, pod, _ := bootEncryptedPod(t, nil)
	if err := m.EnsurePodResources(ctx, pod); err != nil {
		t.Fatal(err)
	}
	set := func(hook func(method, path string) int) {
		f.mu.Lock()
		defer f.mu.Unlock()
		f.requestHook = hook
	}
	set(func(string, string) int { return http.StatusInternalServerError })
	var logged bytes.Buffer
	before := log.Writer()
	log.SetOutput(&logged)
	defer log.SetOutput(before)
	if err := m.DetachEncryptedWorkspace(ctx, pod); err == nil {
		t.Error("the unmount reports no error")
	}
	if err := m.ResetPodVM(ctx, pod); err == nil {
		t.Error("the reset reports no error")
	}
	if logged.Len() > 0 {
		t.Errorf("logged:\n%s", logged.String())
	}
	// Only the helper cannot be removed.
	set(func(method, path string) int {
		if method == http.MethodDelete && path == "/containers/"+PodCryptHelperName(pod) || method == http.MethodPost && len(path) > 5 && path[len(path)-5:] == "/exec" {
			return http.StatusInternalServerError
		}
		return 0
	})
	if err := m.ResetPodVM(ctx, pod); err == nil {
		t.Error("the reset reports no error although the crypt helper is still there")
	}
	f.mu.Lock() // the engine lets the Pod's container go before its helper
	delete(f.byID, f.containers[PodContainerName(pod)].id)
	delete(f.containers, PodContainerName(pod))
	f.mu.Unlock()
	if err := m.ResetPodVM(ctx, pod); err == nil {
		t.Error("the reset reports no error although only the crypt helper is still there")
	}
	set(nil)
	if err := m.DetachEncryptedWorkspace(ctx, pod); err != nil {
		t.Error(err)
	}
	if err := m.ResetPodVM(ctx, pod); err != nil || f.has(PodCryptHelperName(pod)) || f.has(PodContainerName(pod)) {
		t.Errorf("%v, helper there %v, container there %v", err, f.has(PodCryptHelperName(pod)), f.has(PodContainerName(pod)))
	}
}

// Someone has the Pod and does not let go of it. A reset gives up after the time that it has
// for removals, and one after that succeeds.
func TestResetDoesNotWaitForever(t *testing.T) {
	ctx := context.Background()
	m, f, pod, _ := bootEncryptedPod(t, nil)
	if err := m.EnsurePodResources(ctx, pod); err != nil {
		t.Fatal(err)
	}
	limit := reapRemoveTimeout
	defer func() { reapRemoveTimeout = limit }()
	reapRemoveTimeout = 200 * time.Millisecond
	ps := m.getPodState(podKey(pod))
	ps.mu.Lock()
	reset := make(chan error, 1)
	go func() { reset <- m.ResetPodVM(ctx, pod) }()
	select {
	case err := <-reset:
		if !errors.Is(err, context.DeadlineExceeded) {
			t.Errorf("%v, want that its time is over", err)
		}
	case <-time.After(5 * time.Second):
		t.Error("still waiting")
		ps.mu.Unlock()
		<-reset
		return
	}
	if mountedFake(f, pod) {
		t.Error("the workspace is still mounted")
	}
	if ps.tearingDown() {
		t.Error("whoever uses the Pod next is still sent away")
	}
	ps.mu.Unlock()
	reapRemoveTimeout = limit
	if err := m.ResetPodVM(ctx, pod); err != nil || f.has(PodContainerName(pod)) {
		t.Errorf("%v, container there %v", err, f.has(PodContainerName(pod)))
	}
}

// A delete and a new workspace give up too, if whoever uses the Pod does not let go of it.
// Nothing is removed then, and the next one finds the Pod as it was.
func TestRemovalsDoNotWaitForever(t *testing.T) {
	ctx := context.Background()
	for name, remove := range map[string]func(*SandboxManager, model.Pod) error{
		"delete":        func(m *SandboxManager, pod model.Pod) error { return m.RemovePodResources(ctx, pod, true) },
		"new workspace": func(m *SandboxManager, pod model.Pod) error { return m.RecreatePodWorkspace(ctx, pod) },
	} {
		t.Run(name, func(t *testing.T) {
			b := newLimitsBench(t)
			b.start(b.a)
			limit := reapRemoveTimeout
			defer func() { reapRemoveTimeout = limit }()
			reapRemoveTimeout = 200 * time.Millisecond
			ps := b.m.getPodState(podKey(b.a))
			ps.mu.Lock()
			removed := make(chan error, 1)
			go func() { removed <- remove(b.m, b.a) }()
			select {
			case err := <-removed:
				if !errors.Is(err, context.DeadlineExceeded) || !strings.Contains(err.Error(), "still in use, try again later") {
					t.Errorf("%v, want that the Pod is still in use", err)
				}
			case <-time.After(5 * time.Second):
				t.Error("still waiting")
				ps.mu.Unlock()
				<-removed
				return
			}
			if ps.tearingDown() {
				t.Error("whoever uses the Pod next is still sent away")
			}
			if !b.f.has(PodContainerName(b.a)) {
				t.Error("the container was removed while the Pod was in use")
			}
			ps.mu.Unlock()
			reapRemoveTimeout = limit
			if err := remove(b.m, b.a); err != nil || b.f.has(PodContainerName(b.a)) {
				t.Errorf("%v, container there %v", err, b.f.has(PodContainerName(b.a)))
			}
		})
	}
}

// The engine cannot remove something of a Pod that is being deleted: the delete is told so,
// and works once the engine does.
func TestDeleteSaysWhatIsLeft(t *testing.T) {
	ctx := context.Background()
	for name, tc := range map[string]struct {
		refuse func(method, path, firewallID string) bool
		fails  bool // the volume stays then
	}{
		"engine down": {func(string, string, string) bool { return true }, true},
		"container": {func(method, path, _ string) bool {
			return method == http.MethodDelete && strings.Contains(path, "/containers/")
		}, true},
		"volume": {func(method, path, _ string) bool {
			return method == http.MethodDelete && strings.Contains(path, "/volumes/")
		}, true},
		"firewall": {func(method, path, id string) bool {
			return method == http.MethodDelete && (strings.HasSuffix(path, "/"+id) || strings.Contains(path, "/ratchet-fw-"))
		}, true},
		"network": {func(method, path, _ string) bool {
			return method == http.MethodDelete && strings.Contains(path, "/networks/")
		}, false},
	} {
		t.Run(name, func(t *testing.T) {
			b := newLimitsBench(t)
			b.a.EgressPolicy = &model.PodEgressPolicy{Mode: model.EgressModeStandard}
			b.start(b.a)
			b.f.mu.Lock()
			firewallID := b.f.containers[PodFirewallContainerName(b.a)].id
			volume := func() bool {
				b.f.mu.Lock()
				defer b.f.mu.Unlock()
				return b.f.volumes[PodVolumeName(b.a)]
			}
			b.f.requestHook = func(method, path string) int {
				if tc.refuse(method, path, firewallID) {
					return http.StatusInternalServerError
				}
				return 0
			}
			b.f.mu.Unlock()
			err := b.m.RemovePodResources(ctx, b.a, true)
			if (err != nil) != tc.fails || err != nil && !strings.Contains(err.Error(), "could not be removed, try again later") {
				t.Errorf("%v, want an error: %v", err, tc.fails)
			}
			if volume() != tc.fails {
				t.Errorf("the volume is there: %v, want %v", volume(), tc.fails)
			}
			b.f.mu.Lock()
			b.f.requestHook = nil
			b.f.mu.Unlock()
			b.m.UndoPodRemoval(b.a)
			for range 2 { // the second finds nothing
				if err := b.m.RemovePodResources(ctx, b.a, true); err != nil {
					t.Errorf("once the engine works: %v", err)
				}
			}
			for _, c := range []string{PodContainerName(b.a), PodFirewallContainerName(b.a)} {
				if b.f.has(c) {
					t.Errorf("%s is left", c)
				}
			}
			if volume() {
				t.Error("the volume is left")
			}
		})
	}
}

// The same for the crypt helper of an encrypted Pod.
func TestDeleteKeepsTheVolumeOfAPodWithCryptHelper(t *testing.T) {
	ctx := context.Background()
	m, f, pod, _ := bootEncryptedPod(t, nil)
	if err := m.EnsurePodResources(ctx, pod); err != nil {
		t.Fatal(err)
	}
	set := func(hook func(method, path string) int) {
		f.mu.Lock()
		defer f.mu.Unlock()
		f.requestHook = hook
	}
	volume := func() bool {
		f.mu.Lock()
		defer f.mu.Unlock()
		return f.volumes[PodVolumeName(pod)]
	}
	f.mu.Lock()
	id := f.containers[PodCryptHelperName(pod)].id
	f.mu.Unlock()
	set(func(method, path string) int {
		if method == http.MethodDelete && (path == "/containers/"+PodCryptHelperName(pod) || path == "/containers/"+id) {
			return http.StatusInternalServerError
		}
		return 0
	})
	if err := m.RemovePodResources(ctx, pod, true); err == nil || !volume() {
		t.Errorf("%v, the volume is there: %v", err, volume())
	}
	m.UndoPodRemoval(pod)
	set(nil)
	if err := m.RemovePodResources(ctx, pod, true); err != nil || volume() || f.has(PodCryptHelperName(pod)) {
		t.Errorf("once the engine works: %v, the volume is there: %v", err, volume())
	}
}
