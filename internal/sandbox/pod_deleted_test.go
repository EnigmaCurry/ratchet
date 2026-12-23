package sandbox

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/EnigmaCurry/ratchet/internal/model"
)

// Nothing is created again for a deleted Pod, whatever comes in late.
func TestDeletedPodIsNotRebuilt(t *testing.T) {
	m, f := newTestManager(t, "", nil)
	ctx := context.Background()
	pod := testPod("gone")
	resources := func() [4]int {
		f.mu.Lock()
		defer f.mu.Unlock()
		return [4]int{len(f.containers), len(f.volumes), len(f.networks), len(f.images)}
	}
	if err := m.EnsurePodResources(ctx, pod); err != nil {
		t.Fatal(err)
	}
	if err := m.RemovePodResources(ctx, pod, true); err != nil {
		t.Fatal(err)
	}
	before := resources()
	for name, call := range map[string]func() error{
		"write": func() error { return m.WriteFile(ctx, pod, "/workspace/f", "x") },
		"bash": func() error {
			_, err := m.RunBash(ctx, model.BashRequest{Pod: pod, BotID: "b", Command: "x"})
			return err
		},
		"monitor": func() error {
			_, err := m.StartMonitor(ctx, model.MonitorRequest{Pod: pod, BotID: "b", Command: "x", Description: "d"})
			return err
		},
		"boot":  func() error { return m.EnsurePodResources(ctx, pod) },
		"reset": func() error { return m.RecreatePodWorkspace(ctx, pod) },
		"image": func() error { _, err := m.BuildPodImage(ctx, pod, []string{"jq"}, nil); return err },
	} {
		if err := call(); !errors.Is(err, model.ErrPodDeleted) {
			t.Errorf("%s after the delete: %v, want ErrPodDeleted", name, err)
		}
		if after := resources(); after != before {
			t.Fatalf("%s after the delete: containers, volumes, networks, images %v, want %v", name, after, before)
		}
	}

	// A new Pod that takes over the slug is another Pod.
	again := pod
	again.ID = "pod-again"
	if err := m.EnsurePodResources(ctx, again); err != nil {
		t.Fatalf("a new Pod with the old slug: %v", err)
	}
	// The Pod could not be deleted after all.
	m.UndoPodRemoval(pod)
	if err := m.WriteFile(ctx, pod, "/workspace/f", "x"); err != nil {
		t.Fatalf("write after UndoPodRemoval: %v", err)
	}
}

// A call that gets the Pod's lock before the delete that is waiting for it
// boots nothing either.
func TestPodBeingDeletedIsNotBooted(t *testing.T) {
	m, f := newTestManager(t, "", nil)
	ctx := context.Background()
	pod := testPod("going")
	ps := m.getPodState(podKey(pod))
	ps.mu.Lock()
	removed := make(chan error, 1)
	go func() { removed <- m.RemovePodResources(ctx, pod, true) }()
	waitFor(t, 5*time.Second, "the delete to wait for the Pod", ps.tearingDown)
	_, err := m.ensureLocked(ctx, ps, pod)
	ps.mu.Unlock()
	if rerr := <-removed; rerr != nil {
		t.Fatal(rerr)
	}
	if !errors.Is(err, model.ErrPodDeleted) {
		t.Fatalf("boot during the delete: %v, want ErrPodDeleted", err)
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if len(f.containers)+len(f.volumes)+len(f.networks) != 0 {
		t.Fatalf("left: containers %v, volumes %v, networks %v", f.containers, f.volumes, f.networks)
	}
}
