package server_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/EnigmaCurry/ratchet/internal/actor"
	"github.com/EnigmaCurry/ratchet/internal/auth"
	"github.com/EnigmaCurry/ratchet/internal/model"
	"github.com/EnigmaCurry/ratchet/internal/sandbox"
	"github.com/EnigmaCurry/ratchet/internal/server"
)

// slowTop is a sandbox with a busy Pod: its status is told at once, its processes after a while.
type slowTop struct {
	*fakeSandbox
	hub            *fakeHub
	logs           *fakeLogs
	statusFails    error
	mu             sync.Mutex
	takes          time.Duration
	hang           chan struct{} // both wait for it, if not nil
	cid            string
	fails          error
	running, most  int
	begun, killed  int // tops begun, and how many of them before the last kill
	statusRunning  int
	statusMost     int
	statusOfReaped bool
	locked         bool
	empty          bool
	fromEngine     bool
}

func (s *slowTop) PodTop(ctx context.Context, pod model.Pod) (model.PodVMStatus, error) {
	s.mu.Lock()
	s.begun++
	s.running++
	s.most = max(s.most, s.running)
	n, takes, hang, cid, fails, empty, engine := s.begun, s.takes, s.hang, s.cid, s.fails, s.empty, s.fromEngine
	s.mu.Unlock()
	if hang != nil {
		<-hang
	}
	select {
	case <-time.After(takes):
	case <-ctx.Done():
	}
	s.mu.Lock()
	s.running--
	locked := s.locked
	s.mu.Unlock()
	if fails != nil {
		return model.PodVMStatus{}, fails
	}
	st := model.PodVMStatus{PodID: pod.ID, State: "active", ContainerID: cid, Locked: locked}
	if !empty {
		st.UserProcs, st.Processes, st.ProcessesFromEngine = 1, []model.ProcessInfo{{PID: n, Command: "work"}}, engine
	}
	return st, nil
}

func (s *slowTop) PodStatus(_ context.Context, pod model.Pod) (model.PodVMStatus, error) {
	s.mu.Lock()
	s.statusRunning++
	s.statusMost = max(s.statusMost, s.statusRunning)
	hang := s.hang
	s.mu.Unlock()
	if hang != nil {
		<-hang
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.statusRunning--
	if s.statusFails != nil {
		return model.PodVMStatus{}, s.statusFails
	}
	if s.statusOfReaped {
		return model.PodVMStatus{PodID: pod.ID, State: "reaped"}, nil
	}
	return model.PodVMStatus{PodID: pod.ID, State: "active", ContainerID: s.cid, UserProcs: 3, Processes: []model.ProcessInfo{{PID: 99999, Command: "with the engine's PID"}}}, nil
}

func (s *slowTop) KillPodPID(context.Context, model.Pod, int, string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.killed = s.begun
	return nil
}

func (s *slowTop) set(f func()) {
	s.mu.Lock()
	defer s.mu.Unlock()
	f()
}

// waitIdle waits until no top runs.
func (s *slowTop) waitIdle() {
	for running := 1; running > 0; {
		time.Sleep(time.Millisecond)
		s.set(func() { running = s.running })
	}
	time.Sleep(20 * time.Millisecond) // its answer is kept
}

func newSlowTop(t *testing.T, limit time.Duration) (*slowTop, func(method, path string) (int, model.PodVMStatus)) {
	old := actor.PodStatusTimeout
	actor.PodStatusTimeout = limit
	t.Cleanup(func() { actor.PodStatusTimeout = old })
	env := newStaleEnv(t)
	if _, err := env.st.CreatePod(t.Context(), model.Pod{ID: "p", Slug: "p", CreatedBy: "ryan"}); err != nil {
		t.Fatal(err)
	}
	sb := &slowTop{fakeSandbox: env.sb, hub: env.hub, logs: &fakeLogs{}, cid: "c1"}
	srv := server.New(server.Deps{Cfg: env.cfg, Store: env.st, Sandbox: sb, Hub: env.hub, Logs: sb.logs, Actor: env.fa, AuthMiddleware: auth.Middleware(env.cfg.AuthUserHeader, ""), UserFromContext: asRyan})
	return sb, func(method, path string) (int, model.PodVMStatus) {
		req := httptest.NewRequest(method, "/api/pods/p"+path, strings.NewReader(""))
		req.Header.Set("X-Forwarded-User", taskTestUser)
		rec := httptest.NewRecorder()
		srv.ServeHTTP(rec, req)
		var st model.PodVMStatus
		if err := json.Unmarshal(rec.Body.Bytes(), &st); err != nil {
			t.Errorf("%s: %s", path, rec.Body)
		}
		return rec.Code, st
	}
}

const topPath, killPath = "/top", "/processes/7/kill"

// TestSlowTopKeepsItsList: tops of 2.5 and 5.5 s, at a tenth of the time, with pages that ask
// every 2 s, one request at a time each. Once there was a list every answer has one.
func TestSlowTopKeepsItsList(t *testing.T) {
	const limit = 200 * time.Millisecond
	for _, takes := range []time.Duration{120 * time.Millisecond, 250 * time.Millisecond, 550 * time.Millisecond} {
		for _, pages := range []int{1, 2, 4} {
			t.Run(fmt.Sprint(takes, pages), func(t *testing.T) {
				sb, ask := newSlowTop(t, limit)
				sb.takes = takes
				var wg sync.WaitGroup
				for page := range pages {
					wg.Go(func() {
						time.Sleep(time.Duration(page) * limit / 5)
						tick := time.NewTicker(limit)
						defer tick.Stop()
						had, newest, fresh := false, 0, 0
						for range 14 {
							at := time.Now()
							code, st := ask(http.MethodGet, topPath)
							if d := time.Since(at); d > limit+time.Second {
								t.Errorf("an answer took %v", d)
							}
							if code != http.StatusOK || st.State != "active" || st.Error != "" {
								t.Errorf("%d %+v", code, st)
							}
							if len(st.Processes) == 0 && (had || !st.ProcessesPending) {
								t.Errorf("no list, after one: %v, %+v", had, st)
							}
							if len(st.Processes) > 0 {
								if had = true; st.Processes[0].PID < newest || st.Processes[0].PID == 99999 {
									t.Errorf("list %d after %d", st.Processes[0].PID, newest)
								} else if st.Processes[0].PID > newest {
									newest, fresh = st.Processes[0].PID, fresh+1
								}
								if st.ProcessesPending != (st.ProcessesAgeSec > 0) || st.UserProcs != 1 {
									t.Errorf("%+v", st)
								}
							}
							<-tick.C
						}
						if fresh < 3 {
							t.Errorf("only %d lists", fresh)
						}
					})
				}
				wg.Wait()
				if sb.most != 1 {
					t.Errorf("%d tops at a time", sb.most)
				}
			})
		}
	}
}

// TestTopAfterKillIsNewer: only a list that was begun after the kill is told as the new one.
func TestTopAfterKillIsNewer(t *testing.T) {
	sb, ask := newSlowTop(t, time.Minute)
	ask(http.MethodGet, topPath)
	sb.set(func() { sb.takes = 150 * time.Millisecond })
	first := make(chan struct{})
	go func() { defer close(first); ask(http.MethodGet, topPath) }()
	for running := 0; running == 0; {
		sb.set(func() { running = sb.running })
	}
	_, st := ask(http.MethodPost, killPath)
	if st.ProcessesPending || len(st.Processes) != 1 || st.Processes[0].PID <= sb.killed || sb.killed != 2 {
		t.Errorf("after a kill at top %d: %+v", sb.killed, st)
	}
	<-first
	if sb.most != 1 {
		t.Errorf("%d tops at a time", sb.most)
	}
}

// TestLastTopIsNotOfAnother: the kept list is not shown for a new container, nor for a Pod
// that stopped, and a top that fails is reported.
func TestLastTopIsNotOfAnother(t *testing.T) {
	sb, ask := newSlowTop(t, time.Minute)
	ask(http.MethodGet, topPath)
	actor.PodStatusTimeout = 50 * time.Millisecond
	sb.set(func() { sb.takes = time.Hour })
	if _, st := ask(http.MethodGet, topPath); len(st.Processes) != 1 || !st.ProcessesPending || st.ProcessesAgeSec <= 0 {
		t.Errorf("the same container: %+v", st)
	}
	sb.set(func() { sb.cid = "c2" })
	if _, st := ask(http.MethodGet, topPath); len(st.Processes) != 0 || !st.ProcessesPending || st.State != "active" {
		t.Errorf("a new container: %+v", st)
	}
	sb.set(func() { sb.cid, sb.statusOfReaped = "c1", true })
	if _, st := ask(http.MethodGet, topPath); len(st.Processes) != 0 || st.ProcessesPending || st.State != "reaped" {
		t.Errorf("stopped: %+v", st)
	}

	sb, ask = newSlowTop(t, time.Minute)
	sb.fails = errors.New("no such exec")
	if code, _ := ask(http.MethodGet, topPath); code != http.StatusInternalServerError {
		t.Errorf("a failed top: %d", code)
	}
	defer func(d time.Duration) { actor.PodTopTimeout = d }(actor.PodTopTimeout)
	actor.PodTopTimeout = 30 * time.Millisecond
	sb.set(func() { sb.fails, sb.takes = nil, time.Hour })
	if code, _ := ask(http.MethodGet, topPath); code != http.StatusInternalServerError {
		t.Errorf("a top that took too long: %d", code)
	}
}

// TestHungTopIsUnknown: a sandbox that does not even tell the status does not answer. Each
// request is answered in time, one question of a kind waits, and nothing of it stays.
func TestHungTopIsUnknown(t *testing.T) {
	sb, ask := newSlowTop(t, time.Minute)
	ask(http.MethodGet, topPath)
	actor.PodStatusTimeout = 100 * time.Millisecond
	hang := make(chan struct{})
	sb.set(func() { sb.hang, sb.most, sb.statusMost = hang, 0, 0 })
	goroutines := runtime.NumGoroutine()
	var wg sync.WaitGroup
	for range 4 {
		wg.Go(func() {
			for range 4 {
				for _, r := range [][2]string{{http.MethodGet, topPath}, {http.MethodPost, killPath}} {
					at := time.Now()
					code, st := ask(r[0], r[1])
					if d := time.Since(at); code != http.StatusOK || st.State != model.PodStateUnknown || st.Error == "" || len(st.Processes) != 0 || st.ProcessesPending || d > time.Second {
						t.Errorf("%s: %v, %d %+v", r[1], d, code, st)
					}
				}
			}
		})
	}
	wg.Wait()
	sb.set(func() {
		if sb.most != 1 || sb.statusMost != 1 {
			t.Errorf("%d tops and %d statuses at a time", sb.most, sb.statusMost)
		}
		sb.hang = nil
	})
	close(hang)
	actor.PodStatusTimeout = time.Minute
	if _, st := ask(http.MethodGet, topPath); st.State != "active" || len(st.Processes) != 1 {
		t.Errorf("after it answers: %+v", st)
	}
	for wait := 0; runtime.NumGoroutine() > goroutines; wait++ {
		if wait > 200 {
			t.Fatalf("%d more goroutines", runtime.NumGoroutine()-goroutines)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// TestFailureOfSlowTopIsTold: a gathering that fails after the request was answered is told
// with the next answers, beside the last list, until one succeeds.
func TestFailureOfSlowTopIsTold(t *testing.T) {
	sb, ask := newSlowTop(t, 30*time.Millisecond)
	for _, had := range []bool{false, true} {
		if had {
			sb.set(func() { sb.takes, sb.fails = 0, nil })
			if _, st := ask(http.MethodGet, topPath); len(st.Processes) != 1 || st.ProcessesError != "" {
				t.Fatalf("one that succeeds: %+v", st)
			}
		}
		sb.set(func() { sb.takes, sb.fails = 60*time.Millisecond, errors.New("cannot start the script") })
		if _, st := ask(http.MethodGet, topPath); !st.ProcessesPending || st.ProcessesError != "" {
			t.Errorf("before it failed: %+v", st)
		}
		for range 3 {
			sb.waitIdle()
			begun := sb.begun
			code, st := ask(http.MethodGet, topPath)
			if code != http.StatusOK || !st.ProcessesPending || st.ProcessesError != "cannot start the script" || st.ProcessesErrorAgeSec <= 0 || (len(st.Processes) == 1) != had {
				t.Errorf("after it failed: %d %+v", code, st)
			}
			sb.set(func() {
				if sb.begun != begun+1 {
					t.Errorf("%d tops for a request", sb.begun-begun)
				}
			})
		}
		sb.waitIdle()
	}
	sb.set(func() { sb.fails = nil })
	ask(http.MethodGet, topPath)
	sb.waitIdle()
	if _, st := ask(http.MethodGet, topPath); st.ProcessesError != "" || len(st.Processes) != 1 {
		t.Errorf("after one succeeded: %+v", st)
	}
	sb.waitIdle()
}

// TestListFromBeforeKill: such a list is marked for every page, also when its gathering ends
// after the kill, and the event of the kill has none.
func TestListFromBeforeKill(t *testing.T) {
	const limit = 40 * time.Millisecond
	sb, ask := newSlowTop(t, limit)
	ask(http.MethodGet, topPath)
	sb.set(func() { sb.takes = 5 * limit / 2 })
	ask(http.MethodGet, topPath) // the second top runs
	_, st := ask(http.MethodPost, killPath)
	for range 30 {
		if len(st.Processes) != 1 {
			t.Fatalf("no list: %+v", st)
		}
		if old := st.Processes[0].PID <= sb.killed; old != st.ProcessesBeforeKill || (old && !st.ProcessesPending) {
			t.Errorf("killed at top %d: %+v", sb.killed, st)
		}
		if !st.ProcessesBeforeKill {
			break
		}
		time.Sleep(limit / 4)
		_, st = ask(http.MethodGet, topPath)
	}
	if st.ProcessesBeforeKill {
		t.Error("no list from after the kill")
	}
	events := 0
	for _, ev := range sb.hub.events() {
		if ev.Type != "pod_vm_status" {
			continue
		}
		events++
		if told, ok := ev.Payload.(model.PodVMStatus); !ok || len(told.Processes) != 0 || told.ProcessesPending || told.ProcessesBeforeKill || told.ProcessesAgeSec != 0 {
			t.Errorf("the event: %+v", ev.Payload)
		}
	}
	if events != 1 {
		t.Errorf("%d events", events)
	}
	sb.waitIdle()
}

// TestEmptyAndEngineList: a list without processes is one too, and the engine's stays marked.
func TestEmptyAndEngineList(t *testing.T) {
	sb, ask := newSlowTop(t, 30*time.Millisecond)
	for _, engine := range []bool{false, true} {
		sb.set(func() { sb.takes, sb.empty, sb.fromEngine = 0, !engine, engine })
		if _, st := ask(http.MethodGet, topPath); st.ProcessesPending || (len(st.Processes) == 1) != engine || st.ProcessesFromEngine != engine {
			t.Errorf("%+v", st)
		}
		sb.set(func() { sb.takes = 60 * time.Millisecond })
		if _, st := ask(http.MethodGet, topPath); !st.ProcessesPending || st.ProcessesAgeSec <= 0 || (len(st.Processes) == 1) != engine || st.ProcessesFromEngine != engine {
			t.Errorf("while a newer one is gathered: %+v", st)
		}
		sb.waitIdle()
	}
}

// TestLockedPodTellsNoProcesses: also not what was gathered before it was locked.
func TestLockedPodTellsNoProcesses(t *testing.T) {
	sb, ask := newSlowTop(t, time.Minute)
	sb.locked = true
	for _, r := range [][2]string{{http.MethodGet, topPath}, {http.MethodPost, killPath}} {
		if _, st := ask(r[0], r[1]); !st.Locked || len(st.Processes) != 0 {
			t.Errorf("%s: %+v", r[1], st)
		}
	}
}

// TestLockAndDeletionForgetTheTop: what is kept, and what a gathering that began before answers.
func TestLockAndDeletionForgetTheTop(t *testing.T) {
	for _, encrypted := range []bool{true, false} { // the first is locked, the other deleted
		h := newLockHarness(t)
		sb, pod := lockFaultSandbox{h.sb, h.lockFaults}, h.pod
		if !encrypted {
			var err error
			if pod, err = h.st.CreatePod(t.Context(), model.Pod{ID: "q", Slug: "q", CreatedBy: "u@example.com"}); err != nil {
				t.Fatal(err)
			}
		}
		h.sb.topStatus = model.PodVMStatus{State: "active", ContainerID: "c", Processes: []model.ProcessInfo{{PID: 7}}}
		<-actor.AskPodTop(t.Context(), sb, pod, false).Done()
		if !actor.KeptPodTop(sb, pod.ID).Has {
			t.Fatal("not kept")
		}
		running, hold := make(chan struct{}, 1), make(chan struct{})
		h.sb.onTop = func() { running <- struct{}{}; <-hold }
		call := actor.AskPodTop(t.Context(), sb, pod, false)
		<-running
		var rec *httptest.ResponseRecorder
		if encrypted {
			rec = h.api(http.MethodPost, "/api/pods/p/lock", "")
		} else {
			rec = h.api(http.MethodDelete, "/api/pods/q", "")
		}
		if rec.Code >= 300 {
			t.Fatalf("%s: %d %s", pod.ID, rec.Code, rec.Body)
		}
		if actor.KeptPodTop(sb, pod.ID).Has {
			t.Errorf("%s: still kept", pod.ID)
		}
		close(hold)
		<-call.Done()
		if call.Current() || actor.KeptPodTop(sb, pod.ID).Has {
			t.Errorf("%s: what was gathered before it is kept", pod.ID)
		}
	}
}

// TestKillIsToldAlsoWithoutList: a kill that was sent is not answered as one that failed because
// there is no list after it.
func TestKillIsToldAlsoWithoutList(t *testing.T) {
	defer func(d time.Duration) { actor.PodTopTimeout = d }(actor.PodTopTimeout)
	refused := errors.New("the engine refused")
	for what, c := range map[string]struct {
		top, status error
		slow, had   bool
		state, says string
	}{
		"at once":              {top: refused, state: "active", says: "the engine refused"},
		"with a list before":   {top: refused, had: true, state: "active", says: "the engine refused"},
		"foreign":              {top: sandbox.ErrForeignInstance, state: "active", says: sandbox.ErrForeignInstance.Error()},
		"not found":            {top: model.ErrNotFound, state: "active", says: model.ErrNotFound.Error()},
		"too long":             {slow: true, state: "active", says: "the processes could not be listed in time"},
		"and no status either": {top: refused, status: refused, state: model.PodStateUnknown, says: "the engine refused"},
	} {
		t.Run(what, func(t *testing.T) {
			sb, ask := newSlowTop(t, time.Minute)
			if c.had {
				ask(http.MethodGet, topPath)
			}
			actor.PodTopTimeout = time.Minute
			if c.slow {
				actor.PodTopTimeout = 20 * time.Millisecond
				sb.takes = time.Hour
			}
			sb.set(func() { sb.fails, sb.statusFails = c.top, c.status })
			code, st := ask(http.MethodPost, killPath)
			if code != http.StatusOK || st.State != c.state || st.ProcessesError != c.says || (len(st.Processes) == 1) != c.had || st.ProcessesBeforeKill != c.had {
				t.Errorf("%d %+v", code, st)
			}
			for _, ev := range sb.hub.events() {
				if told, ok := ev.Payload.(model.PodVMStatus); ok && (told.ProcessesError != "" || len(told.Processes) != 0 || told.State != "active") {
					t.Errorf("the event: %+v", told)
				}
			}
		})
	}
}

// TestFailureOfTopIsLoggedOnce: however many ask, and however it is answered.
func TestFailureOfTopIsLoggedOnce(t *testing.T) {
	sb, ask := newSlowTop(t, 30*time.Millisecond)
	entries := func(want int) {
		t.Helper()
		if got := len(sb.logs.List()); got != want {
			t.Errorf("%d entries, want %d", got, want)
		}
	}
	for _, takes := range []time.Duration{0, 45 * time.Millisecond} {
		sb.set(func() { sb.takes, sb.fails = takes, errors.New("exec 0123456789abcdef: refused") })
		var wg sync.WaitGroup
		for range 4 {
			wg.Go(func() {
				for range 5 {
					ask(http.MethodGet, topPath)
				}
			})
		}
		wg.Wait()
		ask(http.MethodPost, killPath)
		sb.waitIdle()
		entries(1)
	}
	sb.set(func() { sb.takes, sb.fails = 0, errors.New("another") })
	ask(http.MethodGet, topPath)
	entries(2)
}

// TestStatusThatSaysWhyNoneRuns: that the container is another instance's, or that the host runs
// no encrypted Pods, is an answer: no container of the Pod runs, and the reason is told.
func TestStatusThatSaysWhyNoneRuns(t *testing.T) {
	for _, err := range []error{foreignErr(), fmt.Errorf("SELinux is on: %w", model.ErrEncryptedPodsUnavailable)} {
		sb, ask := newSlowTop(t, 40*time.Millisecond)
		sb.set(func() { sb.takes, sb.statusFails = 100*time.Millisecond, err })
		for _, r := range [][2]string{{http.MethodPost, killPath}, {http.MethodGet, topPath}} {
			if code, st := ask(r[0], r[1]); code != http.StatusOK || st.State != "reaped" || st.Error != err.Error() {
				t.Errorf("%s: %d %+v, want %q", r[1], code, st, err)
			}
		}
		sb.waitIdle()
	}
}

// TestFailedStatusIsNotStopped: while a list is gathered, a status that fails at once tells
// nothing: the Pod is not said to be stopped, in the answer or to the other pages.
func TestFailedStatusIsNotStopped(t *testing.T) {
	sb, ask := newSlowTop(t, 40*time.Millisecond)
	sb.set(func() { sb.takes, sb.statusFails = 100*time.Millisecond, errors.New("the engine refused") })
	for _, r := range [][2]string{{http.MethodPost, killPath}, {http.MethodGet, topPath}} {
		if code, st := ask(r[0], r[1]); code != http.StatusOK || st.State != model.PodStateUnknown {
			t.Errorf("%s: %d %+v", r[1], code, st)
		}
	}
	for _, ev := range sb.hub.events() {
		if ev.Type == "pod_vm_status" {
			t.Errorf("the event: %+v", ev.Payload)
		}
	}
	sb.waitIdle()
}
