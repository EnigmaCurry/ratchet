package sandbox

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/EnigmaCurry/ratchet/internal/model"
	"github.com/EnigmaCurry/ratchet/internal/podsvc"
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

// A Pod deleted during an import, and the paths of start-up file approval: all
// end with ErrPodDeleted and create nothing. The import asks its caller about
// the approval mode while it holds no lock of the Pod, so the delete gets through.
func TestPodDeletedDuringImportAndApproval(t *testing.T) {
	ctx := context.Background()
	left := func(h *bootHarness) int {
		h.f.mu.Lock()
		defer h.f.mu.Unlock()
		return len(h.f.containers) + len(h.f.volumes) + len(h.f.networks)
	}
	remove := func(h *bootHarness) {
		t.Helper()
		done := make(chan error, 1)
		go func() { done <- h.m.RemovePodResources(ctx, h.pod, true) }()
		select {
		case err := <-done:
			if err != nil {
				t.Error(err)
			}
		case <-time.After(10 * time.Second):
			t.Error("the delete does not get the Pod's lock")
		}
	}
	gone := func(h *bootHarness, what string, err error) {
		t.Helper()
		if !errors.Is(err, model.ErrPodDeleted) || left(h) != 0 {
			t.Errorf("%s: %v (want ErrPodDeleted), %d resources left", what, err, left(h))
		}
	}

	h := newBootHarness(t)
	h.write("A")
	h.start()
	h.f.mu.Lock()
	h.f.importManifest, h.f.importBoot = "file 2\n{}", "from the archive"
	h.f.mu.Unlock()
	err := h.m.ImportWorkspace7z(ctx, h.pod, strings.NewReader("archive"), func(context.Context, model.ArchiveManifest) error {
		remove(h)
		return nil
	})
	gone(h, "import", err)
	h.wantRuns()
	gone(h, "a later import", h.m.ImportWorkspace7z(ctx, h.pod, strings.NewReader("archive"), nil))
	gone(h, "export", h.m.ExportWorkspace7z(ctx, h.pod, []byte("{}"), nil))
	_, err = h.m.ReloadPodServicesWithConfig(ctx, h.pod, podsvc.Config{})
	gone(h, "an approved pod_services call", err)

	// The approved bootstrap.sh runs for minutes, without the Pod's lock.
	h = newBootHarness(t)
	h.write("A")
	cid := h.start()
	file := h.g.decide(t, h.g.ask(t, h.pod.ID, model.BootFileBootstrap), true)
	h.f.mu.Lock()
	h.f.approvedHook = func() { remove(h) }
	h.f.bootstrapExit = 137 // it was killed with the container
	h.f.mu.Unlock()
	gone(h, "the approved run", h.m.RunApprovedBoot(ctx, h.pod, cid, file))
	services := model.BootFile{Kind: model.BootFileServices, Content: []byte(webFile("x", "no")), Runs: true}
	for _, f := range []model.BootFile{file, services} {
		gone(h, "a later approval of "+f.Kind, h.m.RunApprovedBoot(ctx, h.pod, cid, f))
	}
	h.wantRuns("A")
}
