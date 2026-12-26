package sandbox

import (
	"context"
	"fmt"
	"io"
	"maps"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/EnigmaCurry/ratchet/internal/model"
)

// runTopScript runs procTopScript on this machine with proc as its /proc: as the leader of its
// process group, as an exec is, or as the child of a shell that leads it and then prints "status "
// and its exit code. The script can kill its group, so it is never that of the tests. Nobody is
// to have its output open after it.
func runTopScript(t *testing.T, proc, secs string, leader bool) (out string, cmd *exec.Cmd, err error) {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	args := []string{"-c", procTopScript}
	if !leader {
		args = []string{"-c", `bash -c "$1"; echo "status $?"`, "bash", procTopScript}
	}
	cmd = exec.CommandContext(ctx, "bash", args...)
	cmd.Env = []string{"PATH=" + os.Getenv("PATH"), "RATCHET_TOP_PROC=" + proc, "RATCHET_TOP_SECS=" + secs}
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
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
	t.Cleanup(func() { _ = syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL) })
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
				if strings.Contains(out, "work 8") {
					t.Errorf("it went on: %q", out)
				}
				if !leader {
					if err != nil || !strings.HasSuffix(out, "status 137\n") {
						t.Errorf("%v: %q, want only the script killed", err, out)
					}
					return
				}
				if st, _ := cmd.ProcessState.Sys().(syscall.WaitStatus); err == nil || !st.Signaled() || st.Signal() != syscall.SIGKILL {
					t.Errorf("%v: %q", err, out)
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

// TestTopScriptHasTheTimeOfItsExec: the watch waits as long as the server does.
func TestTopScriptHasTheTimeOfItsExec(t *testing.T) {
	if want := fmt.Sprintf(`-t "${RATCHET_TOP_SECS:-%d}"`, int(serverExecTimeout.Seconds())); !strings.Contains(procTopScript, want) {
		t.Errorf("no %s in the script", want)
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

// noExecRuns waits until every exec has ended.
func (h *bootHarness) noExecRuns(t *testing.T) {
	t.Helper()
	for range 500 {
		h.f.mu.Lock()
		runs := false
		for _, ex := range h.f.execs {
			runs = runs || ex.running
		}
		h.f.mu.Unlock()
		if !runs {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatal("an exec still runs")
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
	h.noExecRuns(t)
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

// hangTopInspect has the engine not answer about the exec of procTopScript until release. asked
// gets each question.
func hangTopInspect(t *testing.T, h *bootHarness) (asked chan struct{}, release func()) {
	t.Helper()
	asked = make(chan struct{}, 100)
	hang := make(chan struct{})
	h.f.mu.Lock()
	h.f.execInspectHook = func(ex *fakeExec) (int, string) {
		if ex.cfg.Cmd[len(ex.cfg.Cmd)-1] == procTopScript {
			asked <- struct{}{}
			<-hang
		}
		return 0, ""
	}
	h.f.mu.Unlock()
	released := false
	release = func() {
		if !released {
			released = true
			close(hang)
		}
	}
	t.Cleanup(release)
	return asked, release
}

// questionsBegan has what the engine is being asked about the scripts begun ago. Nobody may wait.
func (h *bootHarness) questionsBegan(ago time.Duration) {
	ps := h.m.getPodState(podKey(h.pod))
	ps.mu.Lock()
	defer ps.mu.Unlock()
	for _, ex := range ps.topExecs {
		if ex.asking != nil {
			ex.asking.began = time.Now().Add(-ago)
		}
	}
}

// listGivenUp is a list whose caller does not wait for the engine to tell of the script.
func (h *bootHarness) listGivenUp(t *testing.T, asked <-chan struct{}) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	go func() {
		select {
		case <-asked:
		case <-ctx.Done():
			t.Error("the list did not ask")
		}
		cancel()
	}()
	_, _ = h.m.PodTop(ctx, h.pod)
}

// TestHangingTopInspectHoldsUpLittle: while the engine does not tell whether an earlier script still
// runs, a list asks it once, and does not hold up the Pod's other work. A status, which does, waits
// shortly for it, and again only after a while.
func TestHangingTopInspectHoldsUpLittle(t *testing.T) {
	h, begun, _ := stuckTop(t)
	asked, _ := hangTopInspect(t, h)
	ps := h.m.getPodState(podKey(h.pod))
	forget := func() {
		ps.mu.Lock()
		defer ps.mu.Unlock()
		for _, ex := range ps.topExecs {
			ex.known = time.Time{}
		}
	}
	write := func(when string, most time.Duration) {
		t.Helper()
		at := time.Now()
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		if ok, err := h.m.WriteFileBytesIfActive(ctx, h.pod, "/workspace/x", []byte("x")); !ok || err != nil {
			t.Errorf("%s: %v %v", when, ok, err)
		}
		if d := time.Since(at); d > most {
			t.Errorf("%s: a write waited %v", when, d)
		}
	}

	forget()
	list := make(chan model.PodVMStatus, 1)
	at := time.Now()
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
		defer cancel()
		st, err := h.m.PodTop(ctx, h.pod)
		if err != nil {
			t.Error(err)
		}
		list <- st
	}()
	select {
	case <-asked:
	case <-time.After(5 * time.Second):
		t.Fatal("the list did not ask")
	}
	write("a list asks", 500*time.Millisecond)
	if st := <-list; !st.ProcessesFromEngine || len(st.Processes) == 0 {
		t.Errorf("%+v", st)
	}
	if d := time.Since(at); d > 8*time.Second {
		t.Errorf("the list took %v", d)
	}
	at = time.Now()
	h.listOf(t, true)
	if _, err := h.m.PodStatus(context.Background(), h.pod); err != nil {
		t.Error(err)
	}
	if d := time.Since(at); d > 900*time.Millisecond {
		t.Errorf("another list and a status waited for the same question again: %v", d)
	}
	if n := len(asked); n != 0 {
		t.Errorf("%d more questions while the first is open", n)
	}

	// Two questions later: the first status waits, the second does not.
	ps.mu.Lock()
	for _, ex := range ps.topExecs {
		ex.vain = time.Time{}
	}
	ps.mu.Unlock()
	for i, most := range []time.Duration{2 * time.Second, 500 * time.Millisecond} {
		h.questionsBegan(20 * time.Second)
		status := make(chan struct{})
		go func() {
			defer close(status)
			ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			defer cancel()
			_, _ = h.m.PodStatus(ctx, h.pod)
		}()
		select {
		case <-asked:
		case <-time.After(5 * time.Second):
			t.Fatal("the status did not ask")
		}
		write(fmt.Sprintf("status %d asks", i+1), most)
		<-status
		if n := len(asked); n != 0 {
			t.Errorf("status %d asked %d times more", i+1, n)
		}
	}
	if n := begun(); n != 1 {
		t.Errorf("%d scripts", n)
	}
}

// TestTopScriptIsBackAfterItEnded: once an earlier script has ended, the list is a script's again,
// with Kill, however the engine was slow to tell.
func TestTopScriptIsBackAfterItEnded(t *testing.T) {
	const pid = 7 // in topScriptRow
	// earlier has the engine answer with f about the execs there are, and as ever about new ones.
	earlier := func(h *bootHarness, f func() (int, string)) {
		h.f.mu.Lock()
		defer h.f.mu.Unlock()
		execs := maps.Clone(h.f.execs)
		h.f.execInspectHook = func(ex *fakeExec) (int, string) {
			if execs[ex.id] != nil {
				return f()
			}
			return 0, ""
		}
	}
	for name, engine := range map[string]func(t *testing.T, h *bootHarness){
		"it takes 2 s": func(_ *testing.T, h *bootHarness) {
			earlier(h, func() (int, string) {
				time.Sleep(2 * time.Second)
				return 0, ""
			})
		},
		"it answers when nobody waits": func(t *testing.T, h *bootHarness) {
			asked, answer := hangTopInspect(t, h)
			h.listGivenUp(t, asked)
			ps := h.m.getPodState(podKey(h.pod))
			ps.mu.Lock()
			var q *topQuestion
			for _, ex := range ps.topExecs {
				q = ex.asking
			}
			ps.mu.Unlock()
			if q == nil {
				t.Fatal("the question ended with the list")
			}
			answer()
			<-q.done
			earlier(h, func() (int, string) { return http.StatusInternalServerError, `{"message":"busy"}` })
		},
		"it never answers, but the next question": func(t *testing.T, h *bootHarness) {
			asked, _ := hangTopInspect(t, h)
			h.listGivenUp(t, asked)
			h.f.mu.Lock()
			h.f.execInspectHook = nil
			h.f.mu.Unlock()
			h.questionsBegan(20 * time.Second)
		},
	} {
		t.Run(name, func(t *testing.T) {
			h, begun, release := stuckTop(t)
			release()
			h.noExecRuns(t)
			ps := h.m.getPodState(podKey(h.pod))
			ps.mu.Lock()
			for _, ex := range ps.topExecs {
				ex.known = time.Time{}
			}
			ps.mu.Unlock()
			engine(t, h)
			h.listOf(t, false)
			if n := begun(); n != 2 {
				t.Errorf("%d scripts, want another one", n)
			}
			if err := h.m.KillPodPID(context.Background(), h.pod, pid, "TERM"); err != nil {
				t.Error(err)
			}
		})
	}
}

// TestTopQuestions: which scripts the engine is asked about, and which are forgotten for its answer.
func TestTopQuestions(t *testing.T) {
	h := newBootHarness(t)
	h.g.gated = false
	cid := h.start()
	ctx := context.Background()
	id, err := h.m.docker.CreateExec(ctx, cid, cleanUserExec(ExecConfig{User: sandboxUserSpec}, nil, "bash", "-c", procTopScript))
	if err != nil {
		t.Fatal(err)
	}
	h.f.mu.Lock()
	h.f.execs[id].running = false // not yet
	h.f.mu.Unlock()
	ps := h.m.getPodState(podKey(h.pod))
	ps.mu.Lock()
	defer ps.mu.Unlock()
	ask := func(want bool, when string) {
		t.Helper()
		qs := h.m.askWhetherTopRunsLocked(ps, cid)
		if got := len(qs) == 1; got != want {
			t.Errorf("%s: asked %v", when, got)
		}
		for _, q := range qs {
			if !q.wait(ctx, 5*time.Second) {
				t.Errorf("%s: no answer", when)
			}
		}
		ps.takeTopAnswers()
	}
	ex := &topExec{cid: cid, told: make(chan struct{})}
	ps.topExecs[id] = ex
	ask(false, "somebody waits for it")
	h.m.findTopPIDsLocked(ctx, ps, cid)
	if ex.asking != nil || ps.topExecs[id] != ex {
		t.Error("a script that has not begun yet is forgotten")
	}
	// It is left only after the engine was asked, which then says nothing of its end.
	q := h.m.askTopExecLocked(id, ex)
	ex.left = true
	<-q.done
	ps.takeTopAnswers()
	if ps.topExecs[id] != ex {
		t.Error("a script is forgotten for an answer from before it was left")
	}
	ex.known = time.Now()
	ask(false, "it ran just now")
	ex.known, ex.cid = time.Time{}, "another"
	ask(false, "it is in another container")
	h.m.findTopPIDsLocked(ctx, ps, cid)
	if ex.asking != nil {
		t.Error("asked for the PID of one in another container")
	}
	ex.cid = cid
	ask(true, "it was left")
	if len(ps.topExecs) != 0 {
		t.Error("a script that has ended is kept")
	}
}

// TestTeardownWhileEarlierTopScriptRuns: a list that asks about an earlier script holds up no
// teardown, and then tells that the Pod is stopped.
func TestTeardownWhileEarlierTopScriptRuns(t *testing.T) {
	h, _, _ := stuckTop(t)
	asked, release := hangTopInspect(t, h)
	list := make(chan string, 1)
	go func() {
		st, err := h.m.PodTop(context.Background(), h.pod)
		list <- fmt.Sprint(st.State, " ", err)
	}()
	<-asked
	at := time.Now()
	if err := h.m.ResetPodVM(context.Background(), h.pod); err != nil {
		t.Error(err)
	}
	if d := time.Since(at); d > 500*time.Millisecond {
		t.Errorf("the reset waited %v", d)
	}
	h.f.mu.Lock()
	h.f.createExecHook = func(cmd []string) {
		if cmd[len(cmd)-1] == procTopScript {
			t.Error("another script is begun in the container that is gone")
		}
	}
	h.f.mu.Unlock()
	select {
	case got := <-list:
		if got != "reaped <nil>" {
			t.Error(got)
		}
	case <-time.After(2 * time.Second):
		t.Error("the list still waits for the engine")
		release()
		<-list
	}
	ps := h.m.getPodState(podKey(h.pod))
	ps.mu.Lock()
	defer ps.mu.Unlock()
	if n := len(ps.topExecs); n != 0 {
		t.Errorf("%d scripts of the old container are kept", n)
	}
}

// countedCtx counts who waits for its end by context.AfterFunc.
type countedCtx struct {
	context.Context
	done chan struct{}
	n    *atomic.Int32
}

func (c countedCtx) Done() <-chan struct{} { return c.done }

func (c countedCtx) AfterFunc(func()) (stop func() bool) {
	c.n.Add(1)
	return func() bool { c.n.Add(-1); return true }
}

// TestOnTeardown: the next teardown calls it, also if one gave up waiting before, and nothing
// stays of a list that is done.
func TestOnTeardown(t *testing.T) {
	h := newBootHarness(t)
	h.g.gated = false
	h.start()
	ps := h.m.getPodState(podKey(h.pod))
	_, unlock := ps.lock(context.Background())
	ps.abortHolders()() // gave up
	called := make(chan struct{})
	ps.onTeardown(func() { close(called) })
	done := ps.abortHolders()
	select {
	case <-called:
	case <-time.After(5 * time.Second):
		t.Error("it is not called")
	}
	unlock()
	done()

	listsInPod(h.f, topScriptRow)
	waiting := countedCtx{context.Background(), make(chan struct{}), &atomic.Int32{}}
	ps.abortMu.Lock()
	ps.abortCtx, ps.abortCancel = waiting, func() {}
	ps.abortMu.Unlock()
	h.listOf(t, false)
	if n := waiting.n.Load(); n != 0 {
		t.Errorf("%d still wait for a teardown", n)
	}
}
