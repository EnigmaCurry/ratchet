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

	// Removing the containers and not the volume is no delete.
	kept := testPod("kept")
	for _, call := range []func() error{
		func() error { return m.EnsurePodResources(ctx, kept) },
		func() error { return m.RemovePodResources(ctx, kept, false) },
		func() error { return m.EnsurePodResources(ctx, kept) },
	} {
		if err := call(); err != nil {
			t.Fatalf("a Pod that keeps its volume: %v", err)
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
	err := h.m.ImportWorkspace7z(ctx, h.pod, strings.NewReader("archive"), func(context.Context, model.ArchiveManifest) (model.PodReader, error) {
		remove(h)
		return storedAs(h.pod), nil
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

// TestPodDeletedLaterInAnImport: once the archive's settings are stored, in every
// step up to the last: the import ends with ErrPodDeleted, leaves nothing, and
// starts no service.
func TestPodDeletedLaterInAnImport(t *testing.T) {
	ctx := context.Background()
	for _, when := range []string{"read", "build", "extraction", "extraction without the packages", "bootstrap"} {
		h := newImportServices(t)
		h.start()
		removed := make(chan error, 1)
		remove := func() { // it waits for the import to let go of the Pod
			go func() { removed <- h.m.RemovePodResources(ctx, h.pod, true) }()
			waitFor(t, 5*time.Second, "the delete to begin", func() bool { return h.m.getPodState(podKey(h.pod)).removals.Load() > 0 })
		}
		h.after.ExtraPackages = []string{"jq"}
		h.f.mu.Lock()
		h.f.importBoot = "x"
		switch when {
		case "build":
			h.f.requestHook = func(_, path string) int {
				if strings.HasSuffix(path, "/build") {
					remove()
				}
				return 0
			}
		case "extraction without the packages":
			h.f.buildStreamErr = "no mirror"
			fallthrough
		case "extraction":
			h.extracting = func() { remove(); removed <- <-removed }
		case "bootstrap":
			h.f.bootstrapHook = remove
			h.f.bootstrapExit = 1
		}
		h.f.mu.Unlock()
		err := h.m.ImportWorkspace7z(ctx, h.pod, strings.NewReader("archive"), func(ctx context.Context, _ model.ArchiveManifest) (model.PodReader, error) {
			return func(context.Context) (model.Pod, error) {
				if when == "read" {
					remove()
					return model.Pod{}, errors.New("not found")
				}
				return h.after, nil
			}, h.m.ResetPodVM(ctx, h.after)
		})
		if rerr := <-removed; rerr != nil {
			t.Errorf("%s: the delete: %v", when, rerr)
		}
		h.tick()
		h.f.mu.Lock()
		left := len(h.f.containers) + len(h.f.volumes) + len(h.f.networks)
		h.f.mu.Unlock()
		if err != model.ErrPodDeleted || left != 0 || h.launchCount("web") != 0 {
			t.Errorf("%s: %v (want ErrPodDeleted), %d resources left, %d services started", when, err, left, h.launchCount("web"))
		}
	}
}

// DeletePodResources asks whether it may when the wait for the Pod is over, not before. If
// not, nothing is removed, and the Pod runs on once the removal is undone.
func TestDeleteAsksAfterTheWait(t *testing.T) {
	m, f := newTestManager(t, "", nil)
	ctx := context.Background()
	pod := testPod("asked")
	if err := m.EnsurePodResources(ctx, pod); err != nil {
		t.Fatal(err)
	}
	resources := func() [3]int {
		f.mu.Lock()
		defer f.mu.Unlock()
		return [3]int{len(f.containers), len(f.volumes), len(f.networks)}
	}
	before := resources()
	refused := errors.New("not any more")
	ps := m.getPodState(podKey(pod))
	ps.mu.Lock()
	asked := make(chan struct{})
	done := make(chan error, 1)
	go func() {
		done <- m.DeletePodResources(ctx, pod, func(context.Context) error { close(asked); return refused })
	}()
	waitFor(t, 5*time.Second, "the delete to wait for the Pod", ps.tearingDown)
	select {
	case <-asked:
		t.Error("asked before the wait was over")
	case <-time.After(50 * time.Millisecond):
	}
	ps.mu.Unlock()
	if err := <-done; !errors.Is(err, refused) {
		t.Errorf("%v, want %v", err, refused)
	}
	if after := resources(); after != before {
		t.Errorf("containers, volumes, networks %v, want %v", after, before)
	}
	m.UndoPodRemoval(pod)
	if err := m.WriteFile(ctx, pod, "/workspace/f", "x"); err != nil {
		t.Errorf("write afterwards: %v", err)
	}
	if err := m.DeletePodResources(ctx, pod, func(context.Context) error { return nil }); err != nil || resources() != [3]int{} {
		t.Errorf("a delete that may: %v, left %v", err, resources())
	}
}
