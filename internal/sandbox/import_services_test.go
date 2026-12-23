package sandbox

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/EnigmaCurry/ratchet/internal/model"
)

// importServices is a Pod whose services.toml comes with an import: volume is
// the file in every container of the Pod, archived the one in the archive.
type importServices struct {
	*bootHarness
	*fakeSvcRuntime
	after            model.Pod // the stored Pod once the archive's settings are applied
	volume, archived string
	extracting       func()
	lateTick         bool // no round of the loop falls before the file is out
	failRead         bool // the services file cannot be read
}

func (h *importServices) readConfig(context.Context, string) ([]byte, bool, error) {
	if h.failRead {
		return nil, false, errors.New("exec hiccup")
	}
	return []byte(h.volume), h.volume != "", nil
}

func newImportServices(t *testing.T) *importServices {
	h := &importServices{bootHarness: newBootHarness(t), fakeSvcRuntime: newFakeSvcRuntime(), archived: "[[service]]\nname = \"web\"\ncommand = \"x\"\n"}
	h.g.gated = false
	h.m.services().rt = h
	h.after = h.pod
	h.f.shHandler = func(c ExecConfig) (string, string, int, bool) {
		if strings.Contains(strings.Join(c.Cmd, " "), "# ratchet-import-extract") {
			if !h.lateTick {
				h.tick() // before the file is out
			}
			h.volume = h.archived
			h.tick() // when it is, but not all the others
			if h.extracting != nil {
				h.extracting()
			}
		}
		return "", "", 0, false
	}
	return h
}

// tick is one round of the supervision loop.
func (h *importServices) tick() {
	ps := h.m.getPodState(podKey(h.pod))
	ps.mu.Lock()
	pod, cid := ps.pod, ps.containerID
	ps.mu.Unlock()
	if cid != "" {
		h.m.services().tick(context.Background(), pod, cid)
	}
}

func (h *importServices) importIt(ctx context.Context, body string) error {
	return h.m.ImportWorkspace7z(ctx, h.pod, strings.NewReader(body), func(ctx context.Context, _ model.ArchiveManifest) (model.PodReader, error) {
		return func(context.Context) (model.Pod, error) { return h.after, nil }, h.m.ResetPodVM(ctx, h.after)
	})
}

// TestRestoredServicesStart: the autostart services of a backup start once, when
// the import is done, whether or not the archive has settings that replace the
// container, and in a Pod that runs already; in mode "all" they are asked about.
func TestRestoredServicesStart(t *testing.T) {
	ctx := context.Background()
	for _, c := range []struct {
		what               string
		running, replaced  bool
		gated, ownServices bool
	}{
		{what: "new Pod"},
		{what: "new Pod, settings", replaced: true},
		{what: "running Pod", running: true},
		{what: "running Pod, settings", running: true, replaced: true},
		{what: "running Pod with a service of that name", running: true, ownServices: true},
		{what: "mode all", gated: true},
		{what: "mode all, running Pod, settings", gated: true, running: true, replaced: true},
	} {
		t.Run(c.what, func(t *testing.T) {
			h := newImportServices(t)
			h.g.gated = c.gated
			if c.ownServices {
				h.volume = h.archived
			}
			if c.running {
				h.start()
				h.tick()
			}
			before := h.launchCount("web")
			if c.replaced {
				h.after.EgressPolicy = &model.PodEgressPolicy{Mode: model.EgressModeStrict}
			}
			h.extracting = func() {
				if n := h.launchCount("web"); n != before {
					t.Errorf("%d launches during the import", n-before)
				}
			}
			err := h.m.ImportWorkspace7z(ctx, h.pod, strings.NewReader("archive"), func(ctx context.Context, _ model.ArchiveManifest) (model.PodReader, error) {
				if c.replaced {
					return storedAs(h.after), h.m.ResetPodVM(ctx, h.after)
				}
				return storedAs(h.after), nil
			})
			if err != nil {
				t.Fatal(err)
			}
			for range 3 {
				h.tick()
			}
			want := 1
			if c.gated {
				want = 0
			}
			if n := h.launchCount("web"); n != want {
				t.Errorf("launched %d times, want %d", n, want)
			}
			if a := h.g.ask(t, h.pod.ID, model.BootFileServices); (a != nil) != c.gated {
				t.Errorf("asked %+v", a)
			}
		})
	}
}

// TestImportAfterARatchetRestart: a service that Ratchet has not found again yet
// is not started a second time.
func TestImportAfterARatchetRestart(t *testing.T) {
	h := newImportServices(t)
	h.volume = h.archived
	h.start()
	h.tick()
	sv := h.m.services()
	sv.forget(h.pod)
	h.f.shHandler = nil // no round of the loop before the import is done
	if err := h.m.ImportWorkspace7z(context.Background(), h.pod, strings.NewReader("archive"), nil); err != nil {
		t.Fatal(err)
	}
	for range 3 {
		h.tick()
	}
	if n := h.launchCount("web"); n != 1 {
		t.Errorf("launched %d times", n)
	}
}

// TestNoServiceWithoutThePackages: none of the backup runs in the container made
// without the packages, which goes however the import ends.
func TestNoServiceWithoutThePackages(t *testing.T) {
	ctx := context.Background()
	for _, body := range []string{"archive", "CUT OFF"} {
		h := newImportServices(t)
		h.lateTick = true
		h.start()
		h.after.ExtraPackages = []string{"jq"}
		h.f.mu.Lock()
		h.f.buildStreamErr = "no mirror"
		h.f.mu.Unlock()
		err := h.importIt(ctx, body)
		var noPackages *model.ImportPackagesError
		if errors.As(err, &noPackages) != (body == "archive") || (body == "CUT OFF" && !errors.Is(err, model.ErrInvalidArchive)) {
			t.Fatal(err)
		}
		h.tick()
		if n := h.launchCount("web"); n != 0 || h.f.getContainer(PodContainerName(h.pod)) != nil {
			t.Errorf("%s: %d launches, container left: %v", body, n, h.f.getContainer(PodContainerName(h.pod)) != nil)
		}
		h.f.mu.Lock()
		h.f.buildStreamErr = ""
		h.f.mu.Unlock()
		if err := h.m.EnsurePodResources(ctx, h.after); err != nil {
			t.Fatal(err)
		}
		h.tick()
		if n := h.launchCount("web"); n != 1 {
			t.Errorf("%s: %d launches at the next start", body, n)
		}
	}
}

// TestImportLeavesServicesThatRan: in a container that goes on, an import starts
// the services that never ran in it, and not one stopped by hand or that ended,
// also when Ratchet was restarted since, the first try to read the file fails, or
// the file waits for approval. In a new container all of them start.
func TestImportLeavesServicesThatRan(t *testing.T) {
	const web, other = "[[service]]\nname = \"web\"\ncommand = \"x\"\n", "[[service]]\nname = \"new\"\ncommand = \"x\"\n"
	for _, c := range []struct {
		what                          string
		ended, restarted, retry, held bool
		replaced, noFile              bool
		web, new                      int // launches after the import
	}{
		{what: "stopped by hand", new: 1},
		{what: "no services.toml in the archive", noFile: true},
		{what: "ended", ended: true, new: 1},
		{what: "Ratchet restarted", restarted: true, new: 1},
		{what: "second try", retry: true, new: 1},
		{what: "mode all", held: true, new: 1},
		{what: "new container", replaced: true, web: 1, new: 1},
	} {
		t.Run(c.what, func(t *testing.T) {
			ctx := context.Background()
			h := newImportServices(t)
			h.volume, h.archived = web, web+other
			if c.noFile {
				h.archived = web
			}
			h.start()
			h.tick()
			sv := h.m.services()
			cid := h.m.getPodState(podKey(h.pod)).containerID
			if c.ended {
				h.exitSvc(cid, "web", 0)
			} else {
				if _, err := h.m.PodServiceAction(ctx, h.pod, "web", "stop"); err != nil {
					t.Fatal(err)
				}
			}
			h.tick()
			if c.restarted {
				h.fakeSvcRuntime.mu.Lock()
				code := 143
				h.ctr(cid).runs["web"].exit = &code // as its wrapper leaves behind
				h.fakeSvcRuntime.mu.Unlock()
				sv.forget(h.pod)
			}
			if c.replaced {
				h.after.EgressPolicy = &model.PodEgressPolicy{Mode: model.EgressModeStrict}
			}
			h.g.gated = c.held
			err := h.m.ImportWorkspace7z(ctx, h.pod, strings.NewReader("archive"), func(ctx context.Context, _ model.ArchiveManifest) (model.PodReader, error) {
				if c.replaced {
					return storedAs(h.after), h.m.ResetPodVM(ctx, h.after)
				}
				return storedAs(h.after), nil
			})
			if err != nil {
				t.Fatal(err)
			}
			now := time.Now()
			sv.now = func() time.Time { return now }
			h.failRead = c.retry
			for range 3 {
				h.tick()
				h.failRead = false
				now = now.Add(time.Minute)
			}
			if c.held {
				if n := h.launchCount("new"); n != 0 {
					t.Fatalf("%d launches before the approval", n)
				}
				st, err := h.m.PodServices(ctx, h.after)
				if err != nil {
					t.Fatal(err)
				}
				for _, s := range st.Services {
					if held := strings.Contains(s.Message, "not approved"); held != (s.Name == "new") {
						t.Errorf("%s: %q", s.Name, s.Message)
					}
				}
				if err := sv.startApproved(ctx, h.after, cid, []byte(h.volume)); err != nil {
					t.Fatal(err)
				}
			}
			if w, n := h.launchCount("web")-1, h.launchCount("new"); w != c.web || n != c.new {
				t.Errorf("web launched %d times, new %d; want %d, %d", w, n, c.web, c.new)
			}
		})
	}
}

// TestNoRestoredServiceAfterAFailedBootstrap: they wait for the next start, as
// after a start whose bootstrap failed.
func TestNoRestoredServiceAfterAFailedBootstrap(t *testing.T) {
	h := newImportServices(t)
	h.lateTick = true
	h.extracting = func() {
		h.write("exit 7")
		h.f.mu.Lock()
		h.f.bootstrapExit = 7
		h.f.mu.Unlock()
	}
	if err := h.m.ImportWorkspace7z(context.Background(), h.pod, strings.NewReader("archive"), nil); err == nil || !strings.Contains(err.Error(), "exit 7") {
		t.Fatal(err)
	}
	for range 3 {
		h.tick()
	}
	if n := h.launchCount("web"); n != 0 {
		t.Errorf("launched %d times", n)
	}
}
