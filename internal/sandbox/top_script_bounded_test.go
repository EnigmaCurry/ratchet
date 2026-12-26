package sandbox

import (
	"context"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/EnigmaCurry/ratchet/internal/model"
)

// runTopScript runs procTopScript on this machine with proc as its /proc, as the leader of a
// process group or not. Nobody is to have its output open after it.
func runTopScript(t *testing.T, proc, secs string, leader bool) (out string, cmd *exec.Cmd, err error) {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	cmd = exec.CommandContext(ctx, "bash", "-c", procTopScript)
	cmd.Env = []string{"PATH=" + os.Getenv("PATH"), "RATCHET_TOP_PROC=" + proc, "RATCHET_TOP_SECS=" + secs}
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: leader}
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	cmd.Stdout, cmd.Stderr = w, w // as files, for which Wait does not wait
	err = cmd.Start()
	_ = w.Close()
	if err != nil {
		t.Skip(err)
	}
	all := make(chan []byte, 1)
	go func() { b, _ := io.ReadAll(r); all <- b }()
	if leader {
		t.Cleanup(func() { _ = syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL) })
	}
	err = cmd.Wait()
	if ctx.Err() != nil {
		t.Error("the script did not end")
	}
	select {
	case b := <-all:
		return string(b), cmd, err
	case <-time.After(2 * time.Second):
		t.Error("something still has its output open")
	}
	return "", cmd, err
}

// fakeProcTree is a /proc of two processes, of which the first has a FIFO as file.
func fakeProcTree(t *testing.T, file string) string {
	t.Helper()
	root := t.TempDir()
	for _, pid := range []string{"7", "8"} {
		if err := os.Mkdir(filepath.Join(root, pid), 0o755); err != nil {
			t.Fatal(err)
		}
		for name, body := range map[string]string{
			"stat":    pid + " (work) S 1 7 7 0 -1 0 0 0 0 0 1 1 0 0 20 0 1 0 100 0 0 0\n",
			"status":  "Uid:\t1000\nVmRSS:\t4 kB\n",
			"cmdline": "work\x00" + pid + "\x00",
		} {
			if err := os.WriteFile(filepath.Join(root, pid, name), []byte(body), 0o644); err != nil {
				t.Fatal(err)
			}
		}
	}
	if err := os.WriteFile(filepath.Join(root, "uptime"), []byte("200.00 1.00\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if file == "" {
		return root
	}
	fifo := filepath.Join(root, file)
	if err := os.RemoveAll(fifo); err != nil {
		t.Fatal(err)
	}
	if err := syscall.Mkfifo(fifo, 0o644); err != nil {
		t.Skip(err)
	}
	t.Cleanup(func() { // nobody is left with it
		if fd, err := syscall.Open(fifo, syscall.O_RDWR|syscall.O_NONBLOCK, 0); err == nil {
			_ = syscall.Close(fd)
		}
	})
	return root
}

// TestTopScriptEndsWhenAReadBlocks: whatever it reads, the script ends in its time, with all
// that it runs if it leads a process group, as in an exec, and else alone.
func TestTopScriptEndsWhenAReadBlocks(t *testing.T) {
	for _, file := range []string{"uptime", "7/stat", "7/status", "7/cmdline"} {
		for _, leader := range []bool{true, false} {
			t.Run(file+" "+strconv.FormatBool(leader), func(t *testing.T) {
				began := time.Now()
				out, cmd, err := runTopScript(t, fakeProcTree(t, file), "1", leader)
				if took := time.Since(began); took < 900*time.Millisecond || took > 9*time.Second {
					t.Errorf("it took %v", took)
				}
				if st, _ := cmd.ProcessState.Sys().(syscall.WaitStatus); err == nil || !st.Signaled() || st.Signal() != syscall.SIGKILL {
					t.Errorf("%v: %q", err, out)
				}
				if strings.Contains(out, "work 8") {
					t.Errorf("it went on: %q", out)
				}
				if !leader {
					return
				}
				for syscall.Kill(-cmd.Process.Pid, 0) == nil { // until init has reaped them
					if time.Since(began) > 10*time.Second {
						t.Fatal("what it ran is still there")
					}
					time.Sleep(10 * time.Millisecond)
				}
			})
		}
	}
}

// TestTopScriptEndsWithItsWatch: the watch neither holds up a script that nothing blocks nor
// outlasts it, and is not in its list, no more than the script.
func TestTopScriptEndsWithItsWatch(t *testing.T) {
	out, cmd, err := runTopScript(t, fakeProcTree(t, ""), "30", true)
	if err != nil || !strings.Contains(out, "work 7") || !strings.Contains(out, "work 8") {
		t.Errorf("%v: %q", err, out)
	}
	if syscall.Kill(-cmd.Process.Pid, 0) == nil {
		t.Error("something of it is still there")
	}

	out, cmd, err = runTopScript(t, "/proc", "30", true)
	if err != nil {
		t.Fatalf("%v: %q", err, out)
	}
	own := strconv.Itoa(os.Getpid())
	rows := 0
	for _, line := range strings.Split(out, "\n") {
		row := strings.Split(line, "\t")
		if len(row) < 11 {
			continue
		}
		if row[0] == own {
			rows++
		}
		if pid := strconv.Itoa(cmd.Process.Pid); row[0] == pid || row[1] == pid {
			t.Errorf("it lists itself: %.80q", line)
		}
	}
	if rows != 1 {
		t.Errorf("this process is there %d times", rows)
	}
}

// stuckTop is a Pod whose procTopScript does not end, after the PodTop that began it has given up
// waiting. release ends it. begun counts the scripts.
func stuckTop(t *testing.T) (h *bootHarness, begun func() int, release func()) {
	t.Helper()
	h = newBootHarness(t)
	h.g.gated = false
	h.start()
	running, hold := make(chan struct{}, 100), make(chan struct{})
	slowTopScript(h.f, running, hold)
	old := serverExecTimeout
	t.Cleanup(func() { serverExecTimeout = old })
	released := false
	release = func() {
		if !released {
			released = true
			close(hold)
		}
	}
	t.Cleanup(release)
	serverExecTimeout = 50 * time.Millisecond
	h.listOf(t, true)
	serverExecTimeout = 2 * time.Second // a script that begins all the same is not waited for long
	n := 0
	return h, func() int {
		for {
			select {
			case <-running:
				n++
			default:
				return n
			}
		}
	}, release
}

// listOf has the processes listed, by the engine or by a script, in no long time.
func (h *bootHarness) listOf(t *testing.T, engine bool) model.PodVMStatus {
	t.Helper()
	at := time.Now()
	st, err := h.m.PodTop(context.Background(), h.pod)
	if err != nil || st.State == "reaped" || len(st.Processes) == 0 || st.ProcessesFromEngine != engine {
		t.Errorf("%+v, %v", st, err)
	}
	if d := time.Since(at); d > 5*time.Second {
		t.Errorf("it took %v", d)
	}
	return st
}

// TestNoSecondTopScript: while the script of a Pod is stuck, its processes are those that the
// engine tells, and no other script begins until it has ended.
func TestNoSecondTopScript(t *testing.T) {
	h, begun, release := stuckTop(t)
	for range 5 {
		h.listOf(t, true)
	}
	if n := begun(); n != 1 {
		t.Errorf("%d scripts", n)
	}
	h.f.mu.Lock()
	h.f.execInspectHook = func(*fakeExec) (int, string) { return http.StatusInternalServerError, `{"message":"busy"}` }
	h.f.mu.Unlock()
	h.listOf(t, true)
	h.f.mu.Lock()
	h.f.execInspectHook = nil
	h.f.mu.Unlock()
	if n := begun(); n != 1 {
		t.Errorf("%d scripts while the engine does not say whether it runs", n)
	}
	release()
	for range 500 {
		h.f.mu.Lock()
		runs := false
		for _, ex := range h.f.execs {
			runs = runs || ex.running
		}
		h.f.mu.Unlock()
		if !runs {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	h.listOf(t, false)
	if n := begun(); n != 2 {
		t.Errorf("%d scripts, want another one", n)
	}
}

// TestStuckTopScriptGoesWithItsContainer: a new container has its own script at once.
func TestStuckTopScriptGoesWithItsContainer(t *testing.T) {
	h, begun, _ := stuckTop(t)
	if err := h.m.ResetPodVM(context.Background(), h.pod); err != nil {
		t.Fatal(err)
	}
	if st, err := h.m.PodTop(context.Background(), h.pod); err != nil || st.State != "reaped" {
		t.Errorf("%+v, %v", st, err)
	}
	h.start()
	listsInPod(h.f, topScriptRow)
	h.listOf(t, false)
	if n := begun(); n != 1 {
		t.Errorf("%d scripts in the old container", n)
	}
}

// TestTeardownEndsWaitForTopScript: who waits for the script of a container that is removed
// waits no longer, though the engine does not end its output.
func TestTeardownEndsWaitForTopScript(t *testing.T) {
	for name, remove := range map[string]func(h *bootHarness) error{
		"reset, as by a lock": func(h *bootHarness) error { return h.m.ResetPodVM(context.Background(), h.pod) },
		"delete":              func(h *bootHarness) error { return h.m.RemovePodResources(context.Background(), h.pod, true) },
	} {
		h := newBootHarness(t)
		h.g.gated = false
		h.start()
		running, hold := make(chan struct{}, 1), make(chan struct{})
		slowTopScript(h.f, running, hold)
		top := make(chan string, 1)
		go func() {
			st, err := h.m.PodTop(context.Background(), h.pod)
			if err != nil {
				t.Error(name, err)
			}
			top <- st.State
		}()
		<-running
		if err := remove(h); err != nil {
			t.Error(name, err)
		}
		select {
		case state := <-top:
			if state != "reaped" {
				t.Errorf("%s: %s", name, state)
			}
		case <-time.After(5 * time.Second):
			t.Errorf("%s: it still waits", name)
			close(hold)
			<-top
			continue
		}
		close(hold)
	}
}
