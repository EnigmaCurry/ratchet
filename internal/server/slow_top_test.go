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
	"github.com/EnigmaCurry/ratchet/internal/server"
)

// slowTop is a sandbox with a busy Pod: its status is told at once, its processes after a while.
type slowTop struct {
	*fakeSandbox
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
}

func (s *slowTop) PodTop(ctx context.Context, pod model.Pod) (model.PodVMStatus, error) {
	s.mu.Lock()
	s.begun++
	s.running++
	s.most = max(s.most, s.running)
	n, takes, hang, cid, fails := s.begun, s.takes, s.hang, s.cid, s.fails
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
	s.mu.Unlock()
	if fails != nil {
		return model.PodVMStatus{}, fails
	}
	return model.PodVMStatus{PodID: pod.ID, State: "active", ContainerID: cid, UserProcs: 1, Processes: []model.ProcessInfo{{PID: n, Command: "work"}}}, nil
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

func newSlowTop(t *testing.T, limit time.Duration) (*slowTop, func(method, path string) (int, model.PodVMStatus)) {
	old := actor.PodStatusTimeout
	actor.PodStatusTimeout = limit
	t.Cleanup(func() { actor.PodStatusTimeout = old })
	env := newStaleEnv(t)
	if _, err := env.st.CreatePod(t.Context(), model.Pod{ID: "p", Slug: "p", CreatedBy: "ryan"}); err != nil {
		t.Fatal(err)
	}
	sb := &slowTop{fakeSandbox: env.sb, cid: "c1"}
	srv := server.New(server.Deps{Cfg: env.cfg, Store: env.st, Sandbox: sb, Hub: env.hub, Actor: env.fa, AuthMiddleware: auth.Middleware(env.cfg.AuthUserHeader, ""), UserFromContext: asRyan})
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
