package sandbox

import (
	"context"
	"io"
	"os"
	"os/exec"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/EnigmaCurry/ratchet/internal/config"
	"github.com/EnigmaCurry/ratchet/internal/model"
)

const topScriptRow = "7\t1\troot\tS\t1\t0\t0\t0\t0\t100\ttmux\n"

// slowTopScript has procTopScript wait for hold in the container, once running is told.
func slowTopScript(f *fakeDocker, running chan<- struct{}, hold <-chan struct{}) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.streamHandler = func(cfg ExecConfig, _ io.Reader, stdout io.Writer) bool {
		if len(cfg.Cmd) != 3 || cfg.Cmd[2] != procTopScript {
			return false
		}
		running <- struct{}{}
		<-hold
		_, _ = io.WriteString(stdout, topScriptRow)
		return true
	}
}

// TestSlowTopHoldsUpNothing: a busy Pod's processes take seconds to list. Meanwhile its status
// is told and its tools work, and it is no less idle for it.
func TestSlowTopHoldsUpNothing(t *testing.T) {
	h := newBootHarness(t)
	h.g.gated = false
	cid := h.start()
	running, hold := make(chan struct{}, 1), make(chan struct{})
	slowTopScript(h.f, running, hold)
	h.f.mu.Lock()
	c := h.f.containers[PodContainerName(h.pod)]
	c.procs = append(c.procs, &fakeProc{pid: 900, cmd: "bash -c " + procTopScript, running: true})
	h.f.mu.Unlock()

	type answer struct {
		st  model.PodVMStatus
		err error
	}
	top := make(chan answer, 1)
	go func() {
		st, err := h.m.PodTop(context.Background(), h.pod)
		top <- answer{st, err}
	}()
	<-running
	h.f.setTopExecPID(900)
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	done := make(chan struct{})
	go func() {
		defer close(done)
		if st, err := h.m.PodStatus(ctx, h.pod); err != nil || st.ContainerID != cid || st.UserProcs != 0 || st.State != "idle_grace" {
			t.Errorf("status: %+v, %v", st, err)
		}
		if ok, err := h.m.WriteFileBytesIfActive(ctx, h.pod, "/workspace/x", []byte("x")); !ok || err != nil {
			t.Errorf("write: %v, %v", ok, err)
		}
	}()
	select {
	case <-done:
	case <-time.After(20 * time.Second):
		t.Fatal("they wait for the script")
	}
	close(hold)
	if a := <-top; a.err != nil || len(a.st.Processes) != 1 || a.st.Processes[0].PID != 7 || !a.st.TmuxActive || a.st.ContainerID != cid {
		t.Errorf("top: %+v, %v", a.st, a.err)
	}
}

// TestTopOfAContainerReplacedMeanwhile: what was listed is not told as of the new container. It is
// replaced here without ps.mu being free in between, so the Pod is never seen stopped.
func TestTopOfAContainerReplacedMeanwhile(t *testing.T) {
	ctx := context.Background()
	for _, removed := range []bool{false, true} {
		h := newBootHarness(t)
		h.g.gated = false
		old := h.start()
		running, hold := make(chan struct{}, 2), make(chan struct{})
		slowTopScript(h.f, running, hold)
		top := make(chan model.PodVMStatus, 1)
		go func() {
			st, err := h.m.PodTop(ctx, h.pod)
			if err != nil {
				t.Error(err)
			}
			top <- st
		}()
		<-running
		want := ""
		if removed {
			if err := h.m.ResetPodVM(ctx, h.pod); err != nil {
				t.Fatal(err)
			}
		} else {
			ps := h.m.getPodState(podKey(h.pod))
			lctx, unlock := ps.lock(ctx)
			err := h.m.removePodContainersLocked(lctx, ps, h.pod)
			if err == nil {
				ps.containerID = ""
				want, err = h.m.ensureLocked(lctx, ps, h.pod)
			}
			unlock()
			if err != nil || want == old {
				t.Fatalf("container %q, %v", want, err)
			}
		}
		close(hold)
		if st := <-top; st.ContainerID != want || (st.State == "reaped") != removed {
			t.Errorf("removed %v: %+v, want container %q", removed, st, want)
		}
	}
}

// listsInPod has procTopScript print rows.
func listsInPod(f *fakeDocker, rows ...string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.streamHandler = func(cfg ExecConfig, _ io.Reader, stdout io.Writer) bool {
		if len(cfg.Cmd) != 3 || cfg.Cmd[2] != procTopScript {
			return false
		}
		_, _ = io.WriteString(stdout, strings.Join(rows, ""))
		return true
	}
}

// setTopExecPID gives the running exec of procTopScript the PID that the engine has for it.
func (f *fakeDocker) setTopExecPID(pid int) {
	f.mu.Lock()
	defer f.mu.Unlock()
	for _, ex := range f.execs {
		if ex.running && len(ex.cfg.Cmd) == 3 && ex.cfg.Cmd[2] == procTopScript {
			ex.pid = pid
		}
	}
}

// engineTop and selfTop are the script with a PID known from the engine, or from itself.
func engineTop(pid string) *topExec {
	n, _ := strconv.Atoi(pid)
	return &topExec{pid: n, told: make(chan struct{})}
}

func selfTop(pid string) *topExec {
	ex := &topExec{told: make(chan struct{})}
	for _, part := range []string{"SE", "LF\t" + pid, "\n7\t1\n", "SELF\t900\n"} {
		_, _ = ex.Write([]byte(part))
	}
	return ex
}

func TestTopScriptIsNoUserProcess(t *testing.T) {
	script := "bash -c " + strings.ReplaceAll(procTopScript, "\n", " ")
	table := &ContainerTopResponse{
		Titles: []string{"UID", "PID", "PPID", "C", "STIME", "TTY", "TIME", "CMD"},
		Processes: [][]string{
			{"r", "500", "1", "0", "", "?", "", "sleep infinity"},
			{"r", "600", "1", "0", "", "?", "", script},
			{"r", "601", "600", "0", "", "?", "", script},
			{"r", "602", "601", "0", "", "?", "", "awk /^Uid:/"},
			{"r", "700", "500", "0", "", "?", "", "awk mine"},
			{"r", "701", "701", "0", "", "?", "", "its own parent"},
			{"r", "800", "500", "0", "", "?", "", script}, // a copy
			{"r", "801", "800", "0", "", "?", "", "SELF 600 work of the copy"},
			{"short"},
		},
	}
	for _, c := range []struct {
		ours map[string]bool
		want []int
	}{
		{map[string]bool{"600": true}, []int{500, 700, 701, 800, 801}},
		{map[string]bool{"700": true}, []int{500, 600, 601, 602, 700, 701, 800, 801}}, // another's PID
		{nil, []int{500, 600, 601, 602, 700, 701, 800, 801}},
		{map[string]bool{"801": true}, []int{500, 600, 601, 602, 700, 701, 800, 801}}, // has a copy's PID as its text
	} {
		ours := map[string]bool{}
		for pid := range c.ours {
			for _, ex := range []*topExec{engineTop(pid), selfTop(pid), {pid: 12345, told: selfTop(pid).told, self: selfTop(pid).self}} {
				if in := ex.in(withTopScriptMark(table)); in != "" {
					ours[in] = true
				}
			}
		}
		top := withoutTopScript(table, ours)
		var got []int
		for _, p := range processesFromTop(top) {
			got = append(got, p.PID)
		}
		if !slices.Equal(got, c.want) || countUserProcs(top) != len(c.want)-1 {
			t.Errorf("%v: %v, %d of the user", c.ours, got, countUserProcs(top))
		}
	}
}

// TestCopyOfTopScriptKeepsPod: what a process has as its command does not hide it: it is
// counted, also while the real script runs, and its Pod is not reaped.
func TestCopyOfTopScriptKeepsPod(t *testing.T) {
	for _, cmd := range []string{"bash -c : '" + procTopScriptMark + "'; python train.py", "bash -c " + procTopScript} {
		m, f := newTestManager(t, "", func(c *config.Config) { c.DefaultIdleReapS = 0 })
		pod := testPod("mark")
		ctx := context.Background()
		if err := m.EnsurePodResources(ctx, pod); err != nil {
			t.Fatal(err)
		}
		procs := func(p ...*fakeProc) {
			f.mu.Lock()
			defer f.mu.Unlock()
			c := f.containers[PodContainerName(pod)]
			c.procs = append(slices.DeleteFunc(c.procs, func(p *fakeProc) bool { return p.pid >= 900 }), p...)
		}
		there := func() bool {
			f.mu.Lock()
			defer f.mu.Unlock()
			return f.containers[PodContainerName(pod)] != nil
		}
		running, hold := make(chan struct{}, 1), make(chan struct{})
		slowTopScript(f, running, hold)
		user, script := &fakeProc{pid: 900, cmd: cmd, running: true}, &fakeProc{pid: 901, cmd: "bash -c " + procTopScript, running: true}
		procs(user, script)
		top := make(chan struct{})
		go func() { defer close(top); _, _ = m.PodTop(ctx, pod) }()
		<-running
		f.setTopExecPID(901)
		status := func(want int) {
			t.Helper()
			if st, err := m.PodStatus(ctx, pod); err != nil || st.UserProcs != want {
				t.Errorf("%d user processes, %v, want %d", st.UserProcs, err, want)
			}
		}
		status(1)
		m.reapPass(ctx)
		m.reapPass(ctx)
		if !there() {
			t.Fatal("a busy Pod was reaped")
		}
		procs(script)
		status(0)
		close(hold)
		<-top
		procs(user)
		status(1)
		m.reapPass(ctx)
		m.reapPass(ctx)
		if !there() {
			t.Fatal("a busy Pod was reaped")
		}
		procs()
		m.reapPass(ctx)
		m.reapPass(ctx)
		if there() {
			t.Error("an idle Pod was not reaped")
		}
	}
}

// TestListOfTheEngineCannotBeKilled: without a list from inside the container there is the
// engine's, marked, whose PIDs KillPodPID refuses, as those of an earlier container.
func TestListOfTheEngineCannotBeKilled(t *testing.T) {
	old := serverExecTimeout
	defer func() { serverExecTimeout = old }()
	h := newBootHarness(t)
	h.g.gated = false
	h.start()
	ctx := context.Background()
	refused := func(pid int) {
		t.Helper()
		if err := h.m.KillPodPID(ctx, h.pod, pid, ""); err == nil || !strings.Contains(err.Error(), "wait for a fresh list") {
			t.Errorf("a kill of %d: %v", pid, err)
		}
	}
	list := func(engine bool) model.PodVMStatus {
		t.Helper()
		st, err := h.m.PodTop(ctx, h.pod)
		if err != nil || len(st.Processes) == 0 || st.ProcessesFromEngine != engine {
			t.Errorf("%+v, %v", st, err)
		}
		return st
	}
	add := func() {
		h.f.mu.Lock()
		defer h.f.mu.Unlock()
		c := h.f.containers[PodContainerName(h.pod)]
		c.procs = append(c.procs, &fakeProc{pid: 7, cmd: "sleep 100", running: true})
	}
	add()
	listsInPod(h.f, topScriptRow)
	list(false)
	if err := h.m.KillPodPID(ctx, h.pod, 7, ""); err != nil {
		t.Errorf("a kill from the list: %v", err)
	}
	refused(8)
	h.start()
	add()
	refused(7)
	list(false)

	running, hold := make(chan struct{}, 1), make(chan struct{})
	slowTopScript(h.f, running, hold)
	serverExecTimeout = 50 * time.Millisecond
	st := list(true)
	close(hold)
	serverExecTimeout = old
	for _, p := range st.Processes {
		if p.PID > 1 {
			refused(p.PID)
		}
	}
}

// TestOpenTopLetsIdlePodBeReaped: Podman lists the PIDs in the container, and the exec has one of
// the host. The script tells its own, for which a list that comes before it waits.
func TestOpenTopLetsIdlePodBeReaped(t *testing.T) {
	m, f := newTestManager(t, "", func(c *config.Config) { c.DefaultIdleReapS = 0 })
	pod := testPod("podman")
	ctx := context.Background()
	if err := m.EnsurePodResources(ctx, pod); err != nil {
		t.Fatal(err)
	}
	begun, tell, hold := make(chan struct{}, 1), make(chan struct{}), make(chan struct{})
	f.mu.Lock()
	c := f.containers[PodContainerName(pod)]
	c.procs = append(c.procs, &fakeProc{pid: 40, cmd: "bash -c " + procTopScript, running: true})
	f.streamHandler = func(cfg ExecConfig, _ io.Reader, stdout io.Writer) bool {
		if len(cfg.Cmd) != 3 || cfg.Cmd[2] != procTopScript {
			return false
		}
		begun <- struct{}{}
		<-tell
		_, _ = io.WriteString(stdout, "SELF\t40\n")
		<-hold
		_, _ = io.WriteString(stdout, topScriptRow)
		return true
	}
	f.mu.Unlock()
	done := make(chan struct{})
	go func() { defer close(done); _, _ = m.PodTop(ctx, pod) }()
	defer func() { close(hold); <-done }()
	<-begun
	f.setTopExecPID(345678)
	time.AfterFunc(50*time.Millisecond, func() { close(tell) })
	for range 3 {
		if st, err := m.PodStatus(ctx, pod); err != nil || st.State != "idle_grace" || st.UserProcs != 0 || st.IdleSince == nil {
			t.Fatalf("%+v, %v", st, err)
		}
	}
	user := &fakeProc{pid: 41, cmd: "bash -c 'SELF\t40' 40 " + procTopScriptMark, running: true}
	f.mu.Lock()
	c.procs = append(c.procs, user)
	f.mu.Unlock()
	if st, err := m.PodStatus(ctx, pod); err != nil || st.State != "active" || st.UserProcs != 1 {
		t.Errorf("a process that claims the PID: %+v, %v", st, err)
	}
	f.mu.Lock()
	c.procs = slices.DeleteFunc(c.procs, func(p *fakeProc) bool { return p == user })
	f.mu.Unlock()
	m.reapPass(ctx)
	m.reapPass(ctx)
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.containers[PodContainerName(pod)] != nil {
		t.Error("an idle Pod with an open live top was not reaped")
	}
}

// TestHangingTopDoesNotHoldUpReset: also not while the engine does not answer that the script's
// exec is created.
func TestHangingTopDoesNotHoldUpReset(t *testing.T) {
	m, f := newTestManager(t, "", nil)
	pod := testPod("hang")
	ctx := context.Background()
	if err := m.EnsurePodResources(ctx, pod); err != nil {
		t.Fatal(err)
	}
	asked, hold := make(chan struct{}, 1), make(chan struct{})
	defer close(hold)
	f.mu.Lock()
	f.createExecHook = func(cmd []string) {
		if len(cmd) > 0 && cmd[len(cmd)-1] == procTopScript {
			asked <- struct{}{}
			<-hold
		}
	}
	f.mu.Unlock()
	type answer struct {
		st  model.PodVMStatus
		err error
	}
	top := make(chan answer, 1)
	go func() { st, err := m.PodTop(ctx, pod); top <- answer{st, err} }()
	<-asked
	at := time.Now()
	if err := m.ResetPodVM(ctx, pod); err != nil {
		t.Error(err)
	}
	if d := time.Since(at); d > 5*time.Second {
		t.Errorf("the reset took %v", d)
	}
	select {
	case a := <-top:
		if a.err != nil || a.st.State != "reaped" {
			t.Errorf("%+v, %v", a.st, a.err)
		}
	case <-time.After(5 * time.Second):
		t.Error("the top still waits")
	}
}

// TestTopScriptTellsItsPID runs the script on this machine, with an empty /proc of its own.
func TestTopScriptTellsItsPID(t *testing.T) {
	cmd := exec.Command("bash", "-c", procTopScript)
	cmd.Env = []string{"PATH=" + os.Getenv("PATH"), "RATCHET_TOP_PROC=" + t.TempDir()}
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true} // which it can kill
	out := &topExec{told: make(chan struct{})}
	cmd.Stdout = out
	if err := cmd.Start(); err != nil {
		t.Skip(err)
	}
	pid := cmd.Process.Pid
	_ = cmd.Wait()
	select {
	case <-out.told:
		if out.self != pid {
			t.Errorf("it told %d, not %d", out.self, pid)
		}
	default:
		t.Errorf("it told nothing: %q", out.head)
	}
}

// TestOnlySelfLineTellsPID: another first line is no PID, also if it is a number.
func TestOnlySelfLineTellsPID(t *testing.T) {
	for line, want := range map[string]int{"SELF\t40\n": 40, "40\n": 0, "\t40\n": 0, "SELF 40\n": 0, "PROC\t40\n": 0, "SELF\tx\n": 0} {
		ex := &topExec{told: make(chan struct{})}
		_, _ = ex.Write([]byte(line))
		<-ex.told
		if in := ex.in(map[string]bool{"40": true}); ex.self != want || (in == "40") != (want == 40) {
			t.Errorf("%q: %d, in the list as %q", line, ex.self, in)
		}
	}
}

// TestSilentTopScriptHoldsUpLittle: a status waits only shortly for a script that does not tell
// its PID, while another process has its text.
func TestSilentTopScriptHoldsUpLittle(t *testing.T) {
	m, f := newTestManager(t, "", nil)
	pod := testPod("silent")
	ctx := context.Background()
	if err := m.EnsurePodResources(ctx, pod); err != nil {
		t.Fatal(err)
	}
	f.mu.Lock()
	c := f.containers[PodContainerName(pod)]
	c.procs = append(c.procs, &fakeProc{pid: 41, cmd: "a copy: " + procTopScriptMark, running: true})
	f.mu.Unlock()
	running, hold := make(chan struct{}, 1), make(chan struct{})
	slowTopScript(f, running, hold)
	done := make(chan struct{})
	go func() { defer close(done); _, _ = m.PodTop(ctx, pod) }()
	defer func() { close(hold); <-done }()
	<-running
	at := time.Now()
	if st, err := m.PodStatus(ctx, pod); err != nil || st.UserProcs != 1 {
		t.Errorf("%+v, %v", st, err)
	}
	if d := time.Since(at); d > 800*time.Millisecond {
		t.Errorf("the status took %v", d)
	}
}
