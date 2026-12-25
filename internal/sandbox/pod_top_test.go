package sandbox

import (
	"context"
	"io"
	"slices"
	"strings"
	"sync"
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

// TestTopOfAContainerReplacedMeanwhile: what was listed is not told as of the new container.
func TestTopOfAContainerReplacedMeanwhile(t *testing.T) {
	for _, removed := range []bool{false, true} {
		h := newBootHarness(t)
		h.g.gated = false
		old := h.start()
		running, hold := make(chan struct{}, 2), make(chan struct{})
		slowTopScript(h.f, running, hold)
		top := make(chan model.PodVMStatus, 1)
		go func() {
			st, err := h.m.PodTop(context.Background(), h.pod)
			if err != nil {
				t.Error(err)
			}
			top <- st
		}()
		<-running
		want := ""
		if removed {
			if err := h.m.ResetPodVM(context.Background(), h.pod); err != nil {
				t.Fatal(err)
			}
		} else if want = h.start(); want == old {
			t.Fatal("not replaced")
		}
		var once sync.Once
		release := func() { once.Do(func() { close(hold) }) }
		release()
		st := <-top
		if st.ContainerID != want || (st.State == "reaped") != removed {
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
			{"r", "801", "800", "0", "", "?", "", "work of the copy"},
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
	} {
		top := withoutTopScript(table, c.ours)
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
