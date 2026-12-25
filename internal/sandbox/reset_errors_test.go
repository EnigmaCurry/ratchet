package sandbox

import (
	"bytes"
	"context"
	"log"
	"net/http"
	"testing"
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
	set(nil)
	if err := m.DetachEncryptedWorkspace(ctx, pod); err != nil {
		t.Error(err)
	}
	if err := m.ResetPodVM(ctx, pod); err != nil || f.has(PodCryptHelperName(pod)) || f.has(PodContainerName(pod)) {
		t.Errorf("%v, helper there %v, container there %v", err, f.has(PodCryptHelperName(pod)), f.has(PodContainerName(pod)))
	}
}
