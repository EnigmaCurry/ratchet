package sandbox

import (
	"bytes"
	"context"
	"errors"
	"log"
	"net/http"
	"testing"
	"time"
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
