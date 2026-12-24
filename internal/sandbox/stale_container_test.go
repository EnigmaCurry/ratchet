package sandbox

import (
	"context"
	"errors"
	"fmt"
	"io"
	"strings"
	"sync"
	"sync/atomic"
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

// TestATeardownDoesNotWaitForARead: the engine hangs on the inspection under ps.mu. A
// delete ends it, and so does its own limit.
func TestATeardownDoesNotWaitForARead(t *testing.T) {
	defer func(d time.Duration) { trackTimeout = d }(trackTimeout)
	for what, read := range containerReads {
		for _, deleted := range []bool{true, false} {
			t.Run(what, func(t *testing.T) {
				trackTimeout = 20 * time.Second
				if !deleted {
					trackTimeout = 300 * time.Millisecond
				}
				h := newBootHarness(t)
				h.g.gated = false
				h.start()
				ps := h.m.getPodState(podKey(h.pod))
				ps.mu.Lock()
				ps.containerID = "other"
				ps.mu.Unlock()
				hung, free := make(chan struct{}), make(chan struct{})
				var n atomic.Int32
				h.f.mu.Lock()
				h.f.requestHook = func(_, path string) int {
					if strings.HasSuffix(path, "/containers/"+PodContainerName(h.pod)+"/json") && n.Add(1) == 2 {
						close(hung)
						<-free
					}
					return 0
				}
				h.f.mu.Unlock()
				var once sync.Once
				release := func() { once.Do(func() { close(free) }) }
				defer release()
				defer time.AfterFunc(5*time.Second, release).Stop() // else a failure hangs
				done := make(chan error, 1)
				go func() { _, err := read(h.m, h.pod); done <- err }()
				<-hung
				start := time.Now()
				if deleted {
					if err := h.m.RemovePodResources(context.Background(), h.pod, true); err != nil {
						t.Error(err)
					}
				}
				err := <-done
				if d := time.Since(start); d > 4*time.Second {
					t.Errorf("it took %v", d)
				}
				if (err == nil) != deleted {
					t.Errorf("read: %v", err)
				}
			})
		}
	}
}

// TestDeadIDAndAnotherInstancesContainer: the container that has the Pod's name is
// neither taken nor removed when it is another Ratchet's.
func TestDeadIDAndAnotherInstancesContainer(t *testing.T) {
	h := newBootHarness(t)
	h.g.gated = false
	h.start()
	h.m.cfg.InstanceID = "ours"
	name := PodContainerName(h.pod)
	h.f.mu.Lock()
	c := h.f.containers[name]
	if c.labels == nil {
		c.labels = map[string]string{}
	}
	c.labels[InstanceLabel] = "theirs"
	h.f.mu.Unlock()
	ps := h.m.getPodState(podKey(h.pod))
	ctx := context.Background()
	calls := map[string]func(){
		"write":  func() { _, _ = h.m.WriteFileBytesIfActive(ctx, h.pod, "/workspace/x", []byte("x")) },
		"ensure": func() { _ = h.m.EnsurePodResources(ctx, h.pod) },
		"reap":   func() { h.m.reapPod(ctx, ps) },
	}
	for what, read := range containerReads {
		calls[what] = func() { _, _ = read(h.m, h.pod) }
	}
	for what, call := range calls {
		ps.mu.Lock()
		ps.containerID = "dead"
		ps.mu.Unlock()
		call()
		if h.f.getContainer(name) == nil {
			t.Fatalf("%s removed it", what)
		}
		ps.mu.Lock()
		if ps.containerID == c.id {
			t.Errorf("%s took it", what)
		}
		ps.mu.Unlock()
	}
}

// TestContainerUseAllAtOnce: reads, writes, reaps, resets and imports, and in every other
// round a delete: no deadlock, nothing left behind, and the tracked id is the container's.
func TestContainerUseAllAtOnce(t *testing.T) {
	ctx := context.Background()
	for round := range 2 {
		h := newImportServices(t)
		h.start()
		stop := make(chan struct{})
		var wg sync.WaitGroup
		loop := func(f func(i int)) {
			wg.Go(func() {
				for i := 0; ; i++ {
					select {
					case <-stop:
						return
					default:
						f(i)
						time.Sleep(time.Millisecond)
					}
				}
			})
		}
		for _, read := range containerReads {
			loop(func(int) { _, _ = read(h.m, h.pod) })
			loop(func(int) { _, _ = read(h.m, h.pod) })
		}
		loop(func(int) { _, _ = h.m.WriteFileBytesIfActive(ctx, h.pod, "/workspace/x", []byte("x")) })
		loop(func(int) { h.m.reapPod(ctx, h.m.getPodState(podKey(h.pod))) })
		loop(func(int) { _ = h.m.EnsurePodResources(ctx, h.pod) })
		loop(func(i int) {
			p := h.pod
			p.Env = map[string]string{"N": fmt.Sprint(i)}
			_ = h.m.ResetPodVM(ctx, p)
			time.Sleep(7 * time.Millisecond)
		})
		var okN, badN int
		var last error
		wg.Go(func() {
			for {
				select {
				case <-stop:
					return
				default:
				}
				err := h.m.ImportWorkspace7z(ctx, h.pod, strings.NewReader("archive"), func(ctx context.Context, _ model.ArchiveManifest) (model.PodReader, error) {
					return storedAs(h.pod), h.m.ResetPodVM(ctx, h.pod)
				})
				if err != nil {
					badN, last = badN+1, err
				} else {
					okN++
				}
			}
		})
		time.Sleep(time.Second)
		count := func() (names []string) {
			h.f.mu.Lock()
			defer h.f.mu.Unlock()
			for _, c := range h.f.byID {
				names = append(names, c.name)
			}
			return names
		}
		if round%2 == 0 { // delete while all of it goes on
			if err := h.m.RemovePodResources(ctx, h.pod, true); err != nil {
				t.Error(err)
			}
			time.Sleep(100 * time.Millisecond)
		}
		close(stop)
		done := make(chan struct{})
		go func() { wg.Wait(); close(done) }()
		select {
		case <-done:
		case <-time.After(15 * time.Second):
			t.Fatal("deadlock")
		}
		left := count()
		ps := h.m.getPodState(podKey(h.pod))
		ps.mu.Lock()
		cid := ps.containerID
		ps.mu.Unlock()
		t.Logf("round %d: imports ok %d, failed %d (%v); left %v; tracked %q", round, okN, badN, last, left, cid)
		if round%2 == 0 {
			if len(left) != 0 || cid != "" {
				t.Errorf("after the delete: %v %q", left, cid)
			}
		} else {
			if len(left) > 2 || (len(left) == 2 && left[0] == left[1]) { // the Pod and its firewall
				t.Errorf("left behind: %v", left)
			}
			if c := h.f.getContainer(PodContainerName(h.pod)); (c == nil) != (cid == "") || (c != nil && c.id != cid) {
				t.Errorf("tracked %q, there %v", cid, c)
			}
		}
	}
}

// TestHungExtractionEndsWithTheLimit: the error is that of the limit, by which the
// server tells that the restore took too long, not that of the closed connection.
func TestHungExtractionEndsWithTheLimit(t *testing.T) {
	defer func(d time.Duration) { importLimit = d }(importLimit)
	importLimit = 300 * time.Millisecond
	h := newBootHarness(t)
	h.g.gated = false
	h.start()
	free := make(chan struct{})
	h.f.mu.Lock()
	h.f.streamHandler = func(cfg ExecConfig, _ io.Reader, _ io.Writer) bool {
		if strings.Contains(strings.Join(cfg.Cmd, " "), "# ratchet-import-extract") {
			<-free
			return true
		}
		return false
	}
	h.f.mu.Unlock()
	defer close(free)
	err := h.m.ImportWorkspace7z(context.Background(), h.pod, strings.NewReader("archive"), func(context.Context, model.ArchiveManifest) (model.PodReader, error) {
		return storedAs(h.pod), nil
	})
	if err != context.DeadlineExceeded {
		t.Errorf("%v", err)
	}
}

// TestImportNamesTheStepThatTookTooLong: a step with a limit of its own, unlike one
// that the limit of the import ends (TestHungExtractionEndsWithTheLimit).
func TestImportNamesTheStepThatTookTooLong(t *testing.T) {
	defer func(a, b, c time.Duration) { bootstrapSetupTimeout, bootstrapScriptTimeout, importLimit = a, b, c }(bootstrapSetupTimeout, bootstrapScriptTimeout, importLimit)
	for _, c := range []struct {
		hangs string // the step's mark
		own   bool   // the step's limit is the shorter one
		want  string
	}{
		{"# ratchet-bootstrap-setup", true, "the setup of the workspace did not finish within 300ms"},
		{"bootstrap.sh", true, "/workspace/etc/bootstrap.sh did not finish within 300ms"},
		{"# ratchet-bootstrap-setup", false, context.DeadlineExceeded.Error()},
		{"bootstrap.sh", false, context.DeadlineExceeded.Error()},
	} {
		bootstrapSetupTimeout, bootstrapScriptTimeout, importLimit = time.Minute, time.Minute, time.Hour
		h := newBootHarness(t)
		h.g.gated = false
		h.start()
		if c.own {
			bootstrapSetupTimeout, bootstrapScriptTimeout = 300*time.Millisecond, 300*time.Millisecond-svcExecSlack
			if c.hangs == "bootstrap.sh" {
				bootstrapSetupTimeout = time.Minute
			}
		} else {
			importLimit = 300 * time.Millisecond
		}
		free := make(chan struct{})
		h.f.mu.Lock()
		h.f.streamHandler = func(cfg ExecConfig, _ io.Reader, _ io.Writer) bool {
			if s := strings.Join(cfg.Cmd, " "); strings.Contains(s, c.hangs) {
				<-free
				return true
			}
			return false
		}
		h.f.mu.Unlock()
		err := h.m.ImportWorkspace7z(context.Background(), h.pod, strings.NewReader("archive"), func(context.Context, model.ArchiveManifest) (model.PodReader, error) {
			return storedAs(h.pod), nil
		})
		close(free)
		if err == nil || err.Error() != c.want || !errors.Is(err, context.DeadlineExceeded) {
			t.Errorf("%s, own limit %v: %v", c.hangs, c.own, err)
		}
	}
}

// TestExecStreamEndsWithItsCause: also after the headers came.
func TestExecStreamEndsWithItsCause(t *testing.T) {
	h := newBootHarness(t)
	h.g.gated = false
	cid := h.start()
	free, started := make(chan struct{}), make(chan struct{})
	h.f.mu.Lock()
	h.f.streamHandler = func(ExecConfig, io.Reader, io.Writer) bool {
		close(started)
		<-free
		return true
	}
	h.f.mu.Unlock()
	defer close(free)
	id, err := h.m.docker.CreateExec(context.Background(), cid, userShellExec("sleep 1000"))
	if err != nil {
		t.Fatal(err)
	}
	cause := errors.New("somebody stopped it")
	ctx, cancel := context.WithCancelCause(context.Background())
	go func() { <-started; time.Sleep(50 * time.Millisecond); cancel(cause) }()
	if _, err := h.m.docker.StartExecStream(ctx, id, nil, nil, nil); !errors.Is(err, context.Canceled) || !errors.Is(err, cause) {
		t.Errorf("%v", err)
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
