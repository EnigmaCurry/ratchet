package sandbox

import (
	"context"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/EnigmaCurry/ratchet/internal/model"
)

// containerReads are the calls that inspect the Pod's container and then take ps.mu.
var containerReads = map[string]func(*SandboxManager, model.Pod) (cid string, err error){
	"PodStatus": func(m *SandboxManager, p model.Pod) (string, error) {
		st, err := m.PodStatus(context.Background(), p)
		return st.ContainerID, err
	},
	"PodTop": func(m *SandboxManager, p model.Pod) (string, error) {
		st, err := m.PodTop(context.Background(), p)
		return st.ContainerID, err
	},
	"resolveRunningContainerID": func(m *SandboxManager, p model.Pod) (string, error) {
		return m.resolveRunningContainerID(context.Background(), p)
	},
	"PodTerminalActive": func(m *SandboxManager, p model.Pod) (string, error) {
		_, err := m.PodTerminalActive(context.Background(), p)
		return "", err
	},
	"StopPodTerminal": func(m *SandboxManager, p model.Pod) (string, error) {
		_, err := m.StopPodTerminal(context.Background(), p)
		return "", err
	},
}

// TestReadKeepsAContainerReplacedMeanwhile: the container is replaced, or removed,
// between a read's inspection and its turn at ps.mu. The dead id does not take the
// new one's place, which would have the next write remove the new container.
func TestReadKeepsAContainerReplacedMeanwhile(t *testing.T) {
	ctx := context.Background()
	for what, read := range containerReads {
		for _, replaced := range []bool{true, false} {
			t.Run(what, func(t *testing.T) {
				h := newBootHarness(t)
				h.g.gated = false
				old := h.start()
				stored := h.pod
				stored.Env = map[string]string{"FROM": "archive"}

				ps := h.m.getPodState(podKey(h.pod))
				lctx, unlock := ps.lock(ctx)
				inspected := make(chan struct{})
				var once sync.Once
				h.f.mu.Lock()
				h.f.requestHook = func(_, path string) int {
					if strings.HasSuffix(path, "/containers/"+PodContainerName(h.pod)+"/json") {
						once.Do(func() { close(inspected) })
					}
					return 0
				}
				h.f.mu.Unlock()
				type result struct {
					cid string
					err error
				}
				done := make(chan result, 1)
				go func() {
					cid, err := read(h.m, h.pod)
					done <- result{cid, err}
				}()
				<-inspected
				time.Sleep(100 * time.Millisecond) // it has the answer, and waits
				if err := h.m.removePodContainersLocked(lctx, ps, h.pod); err != nil {
					t.Fatal(err)
				}
				ps.containerID, ps.pod = "", stored
				now := ""
				if replaced {
					cid, err := h.m.ensureLocked(lctx, ps, stored)
					if err != nil || cid == old {
						t.Fatalf("container %q: %v", cid, err)
					}
					now = cid
				}
				unlock()
				r := <-done
				if r.err != nil || (r.cid != "" && r.cid != now) {
					t.Errorf("read %q (%v), the container is %q", r.cid, r.err, now)
				}
				ps.mu.Lock()
				got, env := ps.containerID, ps.pod.Env["FROM"]
				ps.mu.Unlock()
				if got != now || env != "archive" {
					t.Errorf("tracked %q with the env of %q, want %q", got, env, now)
				}
				if ok, err := h.m.WriteFileBytesIfActive(ctx, h.pod, "/workspace/x", []byte("x")); ok != replaced || err != nil {
					t.Errorf("write: %v, %v", ok, err)
				}
				if (h.f.getContainer(PodContainerName(h.pod)) != nil) != replaced {
					t.Error("the new container was removed")
				}
			})
		}
	}
}

// TestDeadIDDoesNotCostTheContainer: an id that the engine no longer knows is no
// reason to remove the running container that has the Pod's name.
func TestDeadIDDoesNotCostTheContainer(t *testing.T) {
	ctx := context.Background()
	for what, use := range map[string]func(*SandboxManager, *podState, model.Pod) error{
		"write": func(m *SandboxManager, _ *podState, p model.Pod) error {
			_, err := m.WriteFileBytesIfActive(ctx, p, "/workspace/x", []byte("x"))
			return err
		},
		"reap":   func(m *SandboxManager, ps *podState, _ model.Pod) error { m.reapPod(ctx, ps); return nil },
		"ensure": func(m *SandboxManager, _ *podState, p model.Pod) error { return m.EnsurePodResources(ctx, p) },
	} {
		h := newBootHarness(t)
		h.g.gated = false
		cid := h.start()
		ps := h.m.getPodState(podKey(h.pod))
		ps.containerID = "dead"
		if err := use(h.m, ps, h.pod); err != nil {
			t.Errorf("%s: %v", what, err)
		}
		if c := h.f.getContainer(PodContainerName(h.pod)); c == nil || ps.containerID != cid {
			t.Errorf("%s: tracked %q, want %q; container there: %v", what, ps.containerID, cid, c != nil)
		}
	}
}

// TestStopTerminalOfAContainerThatGoes: it went after it was found running, and its
// terminal with it.
func TestStopTerminalOfAContainerThatGoes(t *testing.T) {
	h := newBootHarness(t)
	h.g.gated = false
	h.start()
	h.f.mu.Lock()
	h.f.requestHook = func(method, path string) int {
		if method == "POST" && strings.HasSuffix(path, "/exec") {
			return 404
		}
		return 0
	}
	h.f.mu.Unlock()
	if n, err := h.m.StopPodTerminal(context.Background(), h.pod); n != 0 || err != nil {
		t.Errorf("%d, %v", n, err)
	}
}

// TestImportBesideStatusReads: what the server does when an import stores mode "all"
// and an env: a status read and the write that follows it run beside the replacement
// of the container.
func TestImportBesideStatusReads(t *testing.T) {
	ctx := context.Background()
	for i := range 20 {
		h := newImportServices(t)
		h.start()
		h.after.Env = map[string]string{"FROM": "archive"}
		var reads sync.WaitGroup
		err := h.m.ImportWorkspace7z(ctx, h.pod, strings.NewReader("archive"), func(ctx context.Context, _ model.ArchiveManifest) (model.PodReader, error) {
			reads.Go(func() {
				if st, err := h.m.PodStatus(ctx, h.pod); err == nil && st.State != "reaped" {
					_, _ = h.m.WriteFileBytesIfActive(ctx, h.pod, "/workspace/pronunciations", []byte("x"))
				}
			})
			time.Sleep(time.Duration(i%10) * 300 * time.Microsecond)
			return storedAs(h.after), h.m.ResetPodVM(ctx, h.after)
		})
		reads.Wait()
		if err != nil {
			t.Fatalf("import %d: %v", i, err)
		}
		if h.f.getContainer(PodContainerName(h.pod)) == nil {
			t.Fatalf("import %d: the container is gone", i)
		}
	}
}
