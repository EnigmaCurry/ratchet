package sandbox

import (
	"context"
	"io"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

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

func TestTopScriptIsNoUserProcess(t *testing.T) {
	top := &ContainerTopResponse{
		Titles: []string{"UID", "PID", "PPID", "C", "STIME", "TTY", "TIME", "CMD"},
		Processes: [][]string{
			{"r", "500", "1", "0", "", "?", "", "sleep infinity"},
			{"r", "600", "1", "0", "", "?", "", "bash -c " + strings.ReplaceAll(procTopScript, "\n", " ")},
			{"r", "601", "600", "0", "", "?", "", "bash -c " + strings.ReplaceAll(procTopScript, "\n", " ")},
			{"r", "602", "601", "0", "", "?", "", "awk /^Uid:/"},
			{"r", "700", "500", "0", "", "?", "", "awk mine"},
			{"r", "701", "701", "0", "", "?", "", "its own parent"},
			{"short"},
		},
	}
	var got []int
	for _, p := range processesFromTop(top) {
		got = append(got, p.PID)
	}
	if !slices.Equal(got, []int{500, 700, 701}) || countUserProcs(top) != 2 {
		t.Errorf("%v, %d of the user", got, countUserProcs(top))
	}
}
