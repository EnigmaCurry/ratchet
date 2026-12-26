package sandbox

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"runtime"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/EnigmaCurry/ratchet/internal/model"
	"github.com/EnigmaCurry/ratchet/internal/podsvc"
)

type fakeRun struct {
	run   string
	pid   int
	start uint64
	alive bool
	exit  *int
	spec  podsvc.Service
}

type fakeSvcContainer struct {
	config *string // nil = no file
	runs   map[string]*fakeRun
}

type fakeSvcRuntime struct {
	mu        sync.Mutex
	ctrs      map[string]*fakeSvcContainer
	nextPID   int
	launches  []string // "cid/name"
	stops     []string
	launchErr error
	reaps     []int
	queries   []svcPollQuery
	pollErr   error
	readErr   error
	polls     int
	reads     int
	block     map[string]chan struct{} // cid -> poll and read block until closed
	blocked   chan string              // optional: receives cid when wait() enters block
}

func newFakeSvcRuntime() *fakeSvcRuntime {
	return &fakeSvcRuntime{ctrs: map[string]*fakeSvcContainer{}, nextPID: 100}
}

func (f *fakeSvcRuntime) ctr(cid string) *fakeSvcContainer {
	c := f.ctrs[cid]
	if c == nil {
		c = &fakeSvcContainer{runs: map[string]*fakeRun{}}
		f.ctrs[cid] = c
	}
	return c
}

func (f *fakeSvcRuntime) setConfig(cid, body string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.ctr(cid).config = &body
}

func (f *fakeSvcRuntime) exitSvc(cid, name string, code int) {
	f.mu.Lock()
	defer f.mu.Unlock()
	r := f.ctr(cid).runs[name]
	r.alive = false
	r.exit = &code
}

func (f *fakeSvcRuntime) launchCount(name string) int {
	f.mu.Lock()
	defer f.mu.Unlock()
	n := 0
	for _, l := range f.launches {
		if strings.HasSuffix(l, "/"+name) {
			n++
		}
	}
	return n
}

func (f *fakeSvcRuntime) launch(_ context.Context, cid string, _ model.Pod, s podsvc.Service, run string) (int, uint64, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.launchErr != nil {
		return 0, 0, f.launchErr
	}
	f.nextPID++
	start := uint64(f.nextPID) * 10
	f.ctr(cid).runs[s.Name] = &fakeRun{run: run, pid: f.nextPID, start: start, alive: true, spec: s}
	f.launches = append(f.launches, cid+"/"+s.Name)
	return f.nextPID, start, nil
}

func (f *fakeSvcRuntime) wait(ctx context.Context, cid string) {
	f.mu.Lock()
	ch := f.block[cid]
	blocked := f.blocked
	f.mu.Unlock()
	if ch != nil {
		if blocked != nil {
			select {
			case blocked <- cid:
			default:
			}
		}
		select {
		case <-ch:
		case <-ctx.Done():
		}
	}
}

// poll reports every live run (the script's scan, or what it would find for
// a tracked run) and every exit; the supervisor must match pid and start.
func (f *fakeSvcRuntime) poll(ctx context.Context, cid string, q svcPollQuery) ([]svcObs, error) {
	f.wait(ctx, cid)
	f.mu.Lock()
	defer f.mu.Unlock()
	f.polls++
	f.queries = append(f.queries, q)
	if f.pollErr != nil {
		return nil, f.pollErr
	}
	var out []svcObs
	for n, r := range f.ctr(cid).runs {
		if r.alive {
			out = append(out, svcObs{name: n, run: r.run, pid: r.pid, start: r.start, alive: true})
		} else if r.exit != nil {
			out = append(out, svcObs{name: n, run: r.run, exit: r.exit})
		}
	}
	return out, nil
}

func (f *fakeSvcRuntime) stop(_ context.Context, cid string, o svcObs) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.stops = append(f.stops, cid+"/"+o.name)
	r := f.ctr(cid).runs[o.name]
	if r != nil && r.run == o.run && r.pid == o.pid && r.start == o.start && r.alive {
		code := 143
		r.alive = false
		r.exit = &code
	}
	return nil
}

func (f *fakeSvcRuntime) readConfig(ctx context.Context, cid string) ([]byte, bool, error) {
	f.wait(ctx, cid)
	f.mu.Lock()
	defer f.mu.Unlock()
	f.reads++
	if f.readErr != nil {
		return nil, false, f.readErr
	}
	c := f.ctr(cid).config
	if c == nil {
		return nil, false, nil
	}
	return []byte(*c), true, nil
}

func (f *fakeSvcRuntime) reap(_ context.Context, cid string, o svcObs) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.reaps = append(f.reaps, o.pid)
	return nil
}

func (f *fakeSvcRuntime) tail(_ context.Context, cid, name string, lines int) (string, error) {
	return "log of " + name, nil
}

type svcHarness struct {
	t       *testing.T
	sv      *serviceSupervisor
	rt      *fakeSvcRuntime
	now     time.Time
	cid     string
	locked  bool
	pod     model.Pod
	events  []podsvc.Event
	ensures int
}

func newSvcHarness(t *testing.T) *svcHarness {
	h := &svcHarness{t: t, rt: newFakeSvcRuntime(), now: time.Unix(1_700_000_000, 0), cid: "c1",
		pod: model.Pod{ID: "pod1", Slug: "p"}}
	sv := newServiceSupervisor(h.rt)
	sv.now = func() time.Time { return h.now }
	sv.running = func(context.Context, model.Pod) (string, error) { return h.cid, nil }
	sv.ensure = func(context.Context, model.Pod) (string, error) {
		h.ensures++
		if h.cid == "" {
			h.cid = "booted"
			sv.bootMu.Lock()
			sv.pending[podKey(h.pod)] = h.cid
			sv.bootMu.Unlock()
		}
		return h.cid, nil
	}
	sv.locked = func(model.Pod) bool { return h.locked }
	sv.notify = func(ev podsvc.Event) { h.events = append(h.events, ev) }
	h.sv = sv
	return h
}

func (h *svcHarness) boot(cid string) {
	h.cid = cid
	h.sv.bootMu.Lock()
	h.sv.pending[podKey(h.pod)] = cid
	h.sv.bootMu.Unlock()
	h.sv.bootNow(context.Background(), h.pod, cid)
}

func (h *svcHarness) tick() { h.sv.tick(context.Background(), h.pod, h.cid) }

func (h *svcHarness) advance(d time.Duration) {
	h.now = h.now.Add(d)
	h.tick()
}

func (h *svcHarness) status() podsvc.Status {
	h.t.Helper()
	st, err := h.sv.Status(context.Background(), h.pod)
	if err != nil {
		h.t.Fatalf("Status: %v", err)
	}
	return st
}

func (h *svcHarness) svc(name string) podsvc.ServiceStatus {
	h.t.Helper()
	for _, s := range h.status().Services {
		if s.Name == name {
			return s
		}
	}
	h.t.Fatalf("service %q not in status", name)
	return podsvc.ServiceStatus{}
}

func (h *svcHarness) wantState(name, state string) podsvc.ServiceStatus {
	h.t.Helper()
	s := h.svc(name)
	if s.State != state {
		h.t.Fatalf("%s: state %q (%s), want %q", name, s.State, s.Message, state)
	}
	return s
}

const svcFile = `
[[service]]
name = "web"
command = "python3 -m http.server 8000"
port = 8000

[[service]]
name = "job"
command = ["./job.sh"]
restart = "no"

[[service]]
name = "manual"
command = "sleep 1000"
autostart = false

[[view]]
name = "site"
service = "web"
`

func TestServicesAutostartOnBoot(t *testing.T) {
	h := newSvcHarness(t)
	h.rt.setConfig("c1", svcFile)
	h.boot("c1")
	h.wantState("web", podsvc.StateRunning)
	h.wantState("job", podsvc.StateRunning)
	h.wantState("manual", podsvc.StateStopped)
	st := h.status()
	if !st.ContainerRunning || !st.ConfigFound || st.ConfigError != "" || len(st.Views) != 1 || st.Views[0].Port != 8000 {
		t.Fatalf("status = %+v", st)
	}
	// A second boot notice for the same container starts nothing again.
	h.boot("c1")
	if n := h.rt.launchCount("web"); n != 1 {
		t.Fatalf("web launched %d times", n)
	}
	if len(h.events) == 0 || h.events[len(h.events)-1].PodID != "pod1" {
		t.Fatalf("no pod_services event: %+v", h.events)
	}
}

func TestServicesBadFileStartsNothing(t *testing.T) {
	h := newSvcHarness(t)
	h.rt.setConfig("c1", svcFile+"\n[[service]]\nname=\"BAD\"\ncommand=\"x\"\n")
	h.boot("c1")
	st := h.status()
	if st.ConfigError == "" || len(st.Services) != 0 || len(st.Views) != 0 {
		t.Fatalf("status = %+v", st)
	}
	if len(h.rt.launches) != 0 {
		t.Fatalf("launched %v from a bad file", h.rt.launches)
	}
	if !h.events[len(h.events)-1].ConfigInvalid {
		t.Fatal("event does not flag the invalid file")
	}
}

func TestServicesRestartPolicies(t *testing.T) {
	h := newSvcHarness(t)
	h.rt.setConfig("c1", `
[[service]]
name = "onfail"
command = "x"
[[service]]
name = "always"
command = "x"
restart = "always"
[[service]]
name = "never"
command = "x"
restart = "no"
`)
	h.boot("c1")
	h.now = h.now.Add(time.Minute) // runs were long: not quick failures

	h.rt.exitSvc("c1", "onfail", 0)
	h.rt.exitSvc("c1", "always", 0)
	h.rt.exitSvc("c1", "never", 3)
	h.advance(2 * time.Second)
	if s := h.wantState("onfail", podsvc.StateExited); s.LastExitCode == nil || *s.LastExitCode != 0 {
		t.Fatalf("onfail = %+v", s)
	}
	h.wantState("always", podsvc.StateBackoff)
	if s := h.wantState("never", podsvc.StateExited); *s.LastExitCode != 3 {
		t.Fatalf("never = %+v", s)
	}
	h.advance(2 * time.Second)
	s := h.wantState("always", podsvc.StateRunning)
	if s.Restarts != 1 || h.rt.launchCount("always") != 2 {
		t.Fatalf("always restarts=%d launches=%d", s.Restarts, h.rt.launchCount("always"))
	}

	// on-failure restarts a failure.
	if _, err := h.sv.Action(context.Background(), h.pod, "onfail", "start"); err != nil {
		t.Fatal(err)
	}
	h.now = h.now.Add(time.Minute)
	h.rt.exitSvc("c1", "onfail", 1)
	h.advance(2 * time.Second)
	h.wantState("onfail", podsvc.StateBackoff)
	h.advance(2 * time.Second)
	h.wantState("onfail", podsvc.StateRunning)
}

func TestServicesBackoffAndGiveUp(t *testing.T) {
	h := newSvcHarness(t)
	h.rt.setConfig("c1", "[[service]]\nname=\"crash\"\ncommand=\"false\"\n")
	h.boot("c1")
	var delays []time.Duration
	for i := 0; i < svcMaxQuickFails; i++ {
		h.rt.exitSvc("c1", "crash", 1)
		h.advance(2 * time.Second)
		s := h.svc("crash")
		if i == svcMaxQuickFails-1 {
			if s.State != podsvc.StateFailed || !strings.Contains(s.Message, "gave up") {
				t.Fatalf("after %d quick failures: %+v", i+1, s)
			}
			break
		}
		if s.State != podsvc.StateBackoff {
			t.Fatalf("failure %d: %+v", i+1, s)
		}
		delays = append(delays, s.NextRestartAt.Sub(h.now))
		h.advance(s.NextRestartAt.Sub(h.now))
		h.wantState("crash", podsvc.StateRunning)
	}
	for i := 1; i < len(delays); i++ {
		if delays[i] <= delays[i-1] {
			t.Fatalf("backoff does not grow: %v", delays)
		}
	}
	// Failed stays failed: no more launches however long we wait.
	n := h.rt.launchCount("crash")
	h.advance(10 * time.Minute)
	if h.rt.launchCount("crash") != n {
		t.Fatal("a failed service was restarted")
	}
	// An explicit start resets the count.
	if _, err := h.sv.Action(context.Background(), h.pod, "crash", "start"); err != nil {
		t.Fatal(err)
	}
	h.wantState("crash", podsvc.StateRunning)
	h.rt.exitSvc("c1", "crash", 1)
	h.advance(2 * time.Second)
	h.wantState("crash", podsvc.StateBackoff)
}

func TestServicesLongRunResetsQuickFailures(t *testing.T) {
	h := newSvcHarness(t)
	h.rt.setConfig("c1", "[[service]]\nname=\"s\"\ncommand=\"x\"\n")
	h.boot("c1")
	for i := 0; i < 20; i++ {
		h.now = h.now.Add(time.Minute)
		h.rt.exitSvc("c1", "s", 1)
		h.advance(2 * time.Second)
		s := h.wantState("s", podsvc.StateBackoff)
		if d := s.NextRestartAt.Sub(h.now); d > svcBackoffBase {
			t.Fatalf("backoff %v after a long run", d)
		}
		h.advance(time.Second)
		h.wantState("s", podsvc.StateRunning)
	}
}

func TestServicesStopAndRestartActions(t *testing.T) {
	h := newSvcHarness(t)
	h.rt.setConfig("c1", svcFile)
	h.boot("c1")
	ctx := context.Background()
	if _, err := h.sv.Action(ctx, h.pod, "web", "stop"); err != nil {
		t.Fatal(err)
	}
	h.wantState("web", podsvc.StateStopped)
	h.advance(time.Minute)
	h.wantState("web", podsvc.StateStopped) // a stop is never undone by the policy
	if _, err := h.sv.Action(ctx, h.pod, "manual", "restart"); err != nil {
		t.Fatal(err)
	}
	h.wantState("manual", podsvc.StateRunning)
	if _, err := h.sv.Action(ctx, h.pod, "nope", "start"); !errors.Is(err, ErrServiceNotFound) {
		t.Fatalf("unknown service: %v", err)
	}
	if _, err := h.sv.Action(ctx, h.pod, "../x", "start"); !errors.Is(err, ErrServiceNotFound) {
		t.Fatalf("bad name: %v", err)
	}
	if _, err := h.sv.Action(ctx, h.pod, "web", "explode"); err == nil {
		t.Fatal("unknown action accepted")
	}
}

func TestServicesStopNeverBoots(t *testing.T) {
	h := newSvcHarness(t)
	h.cid = ""
	if _, err := h.sv.Action(context.Background(), h.pod, "web", "stop"); !errors.Is(err, ErrServiceNotFound) {
		t.Fatalf("stop on a sleeping pod: %v", err)
	}
	if h.ensures != 0 || h.cid != "" {
		t.Fatal("stop booted the pod")
	}
	if _, err := h.sv.Logs(context.Background(), h.pod, "web", 10); !errors.Is(err, ErrPodNotRunning) {
		t.Fatalf("logs on a sleeping pod: %v", err)
	}
	st := h.status()
	if st.ContainerRunning || st.ConfigKnown || h.ensures != 0 {
		t.Fatalf("status booted or invented a config: %+v", st)
	}
}

func TestServicesStartBootsPod(t *testing.T) {
	h := newSvcHarness(t)
	h.cid = ""
	h.rt.setConfig("booted", svcFile)
	if _, err := h.sv.Action(context.Background(), h.pod, "manual", "start"); err != nil {
		t.Fatal(err)
	}
	if h.ensures != 1 {
		t.Fatal("start did not boot")
	}
	// The explicit start ran at once; the autostart waits for the supervision
	// tick (never a request's context).
	h.wantState("manual", podsvc.StateRunning)
	if h.rt.launchCount("web") != 0 {
		t.Fatal("a request ran the autostart")
	}
	h.tick()
	// The boot ran the autostart too, and the explicit start added manual.
	h.wantState("web", podsvc.StateRunning)
	h.wantState("manual", podsvc.StateRunning)
	if h.rt.launchCount("web") != 1 || h.rt.launchCount("manual") != 1 {
		t.Fatalf("launches: %v", h.rt.launches)
	}
}

func TestServicesReloadDiff(t *testing.T) {
	h := newSvcHarness(t)
	h.rt.setConfig("c1", `
[[service]]
name = "same"
command = "a"
[[service]]
name = "policy"
command = "b"
[[service]]
name = "changed"
command = "c"
[[service]]
name = "gone"
command = "d"
`)
	h.boot("c1")
	pidSame := h.svc("same").PID
	pidPolicy := h.svc("policy").PID
	pidChanged := h.svc("changed").PID

	h.rt.setConfig("c1", `
[[service]]
name = "same"
command = "a"
[[service]]
name = "policy"
command = "b"
restart = "always"
[[service]]
name = "changed"
command = "c --new"
[[service]]
name = "added"
command = "e"
[[service]]
name = "lazy"
command = "f"
autostart = false
`)
	st, err := h.sv.Reload(context.Background(), h.pod)
	if err != nil {
		t.Fatalf("Reload: %v", err)
	}
	names := []string{}
	for _, s := range st.Services {
		names = append(names, s.Name)
	}
	if strings.Join(names, ",") != "same,policy,changed,added,lazy" {
		t.Fatalf("services after reload: %v", names)
	}
	if s := h.wantState("same", podsvc.StateRunning); s.PID != pidSame {
		t.Fatal("unchanged service was restarted")
	}
	if s := h.wantState("policy", podsvc.StateRunning); s.PID != pidPolicy || s.Restart != podsvc.RestartAlways {
		t.Fatalf("policy-only change: %+v", s)
	}
	if s := h.wantState("changed", podsvc.StateRunning); s.PID == pidChanged || s.Shell != "c --new" {
		t.Fatalf("changed service: %+v", s)
	}
	h.wantState("added", podsvc.StateRunning)
	h.wantState("lazy", podsvc.StateStopped)
	if !containsStr(h.rt.stops, "c1/gone") || !containsStr(h.rt.stops, "c1/changed") || containsStr(h.rt.stops, "c1/same") {
		t.Fatalf("stops: %v", h.rt.stops)
	}

	// A bad file changes nothing and reports the error.
	h.rt.setConfig("c1", "[[service]]\nname = \"same\"\n")
	launches := len(h.rt.launches)
	st, err = h.sv.Reload(context.Background(), h.pod)
	if err == nil || st.ConfigError == "" {
		t.Fatalf("bad reload: %v %+v", err, st)
	}
	if len(h.rt.launches) != launches {
		t.Fatal("bad reload launched something")
	}
	h.wantState("same", podsvc.StateRunning)
	h.wantState("added", podsvc.StateRunning)
}

func containsStr(list []string, s string) bool {
	for _, x := range list {
		if x == s {
			return true
		}
	}
	return false
}

func TestServicesContainerGoneAndLock(t *testing.T) {
	h := newSvcHarness(t)
	h.pod.Encrypted = true
	h.rt.setConfig("c1", svcFile)
	h.boot("c1")
	h.wantState("web", podsvc.StateRunning)

	// Lock: the container is removed (ResetPodVM); the next tick sees none.
	h.cid = ""
	h.tick()
	st := h.status()
	if st.ContainerRunning || st.ConfigKnown || len(st.Services) != 0 || len(st.Views) != 0 {
		t.Fatalf("encrypted pod kept its config after the container went: %+v", st)
	}
	h.locked = true
	st = h.status()
	if !st.Locked || len(st.Services) != 0 {
		t.Fatalf("locked status = %+v", st)
	}
	if _, err := h.sv.Reload(context.Background(), h.pod); !errors.Is(err, model.ErrPodLocked) {
		t.Fatalf("reload while locked: %v", err)
	}
	if _, err := h.sv.Action(context.Background(), h.pod, "web", "start"); !errors.Is(err, model.ErrPodLocked) {
		t.Fatalf("start while locked: %v", err)
	}
	if _, err := h.sv.Logs(context.Background(), h.pod, "web", 5); !errors.Is(err, model.ErrPodLocked) {
		t.Fatalf("logs while locked: %v", err)
	}
	if h.ensures != 0 {
		t.Fatal("a locked pod was booted")
	}
}

func TestServicesUnencryptedKeepsLastConfigWhileAsleep(t *testing.T) {
	h := newSvcHarness(t)
	h.rt.setConfig("c1", svcFile)
	h.boot("c1")
	h.cid = ""
	h.tick()
	st := h.status()
	if st.ContainerRunning || !st.ConfigKnown || len(st.Views) != 1 {
		t.Fatalf("status = %+v", st)
	}
	for _, s := range st.Services {
		if s.State != podsvc.StateStopped || s.PID != 0 {
			t.Fatalf("asleep but %s is %s", s.Name, s.State)
		}
	}
	// The next boot is a new container: autostart again.
	h.rt.setConfig("c2", svcFile)
	h.boot("c2")
	h.wantState("web", podsvc.StateRunning)
	if h.rt.launchCount("web") != 2 {
		t.Fatalf("launches: %v", h.rt.launches)
	}
}

func TestServicesReconcileAfterRestart(t *testing.T) {
	// A container still running from before a Ratchet restart: web is alive,
	// job exited, and "old" is alive but no longer declared.
	h := newSvcHarness(t)
	h.rt.setConfig("c1", svcFile)
	code := 0
	h.rt.ctr("c1").runs["web"] = &fakeRun{run: "aaaa", pid: 50, alive: true}
	h.rt.ctr("c1").runs["job"] = &fakeRun{run: "bbbb", pid: 51, exit: &code}
	h.rt.ctr("c1").runs["old"] = &fakeRun{run: "cccc", pid: 52, alive: true}
	h.tick()
	if len(h.rt.launches) != 0 {
		t.Fatalf("reconcile launched %v", h.rt.launches)
	}
	if s := h.wantState("web", podsvc.StateRunning); s.PID != 50 {
		t.Fatalf("web = %+v", s)
	}
	h.wantState("job", podsvc.StateExited)
	h.wantState("manual", podsvc.StateStopped)
	if s := h.wantState("old", podsvc.StateRunning); !s.Orphan {
		t.Fatalf("old = %+v", s)
	}
	// More ticks do not start anything either.
	h.advance(time.Minute)
	if len(h.rt.launches) != 0 {
		t.Fatalf("launched %v", h.rt.launches)
	}
	// The adopted web is supervised: its crash is restarted.
	h.rt.exitSvc("c1", "web", 1)
	h.advance(2 * time.Second)
	h.wantState("web", podsvc.StateBackoff)
	// Reload stops the orphan and leaves web's restart to the policy.
	if _, err := h.sv.Reload(context.Background(), h.pod); err != nil {
		t.Fatal(err)
	}
	if !containsStr(h.rt.stops, "c1/old") {
		t.Fatalf("orphan not stopped: %v", h.rt.stops)
	}
	for _, s := range h.status().Services {
		if s.Name == "old" {
			t.Fatal("orphan still listed")
		}
	}
}

func TestServicesLaunchFailure(t *testing.T) {
	h := newSvcHarness(t)
	h.rt.setConfig("c1", svcFile)
	h.rt.launchErr = errors.New("exec create: boom\nmore")
	h.boot("c1")
	// A failed launch is retried with backoff, then given up.
	s := h.wantState("web", podsvc.StateBackoff)
	if !strings.Contains(s.Message, "boom") || strings.Contains(s.Message, "more") {
		t.Fatalf("message = %q", s.Message)
	}
	for i := 0; i < svcMaxQuickFails && h.svc("web").State == podsvc.StateBackoff; i++ {
		h.advance(svcBackoffMax)
	}
	s = h.wantState("web", podsvc.StateFailed)
	if !strings.Contains(s.Message, "gave up") {
		t.Fatalf("message = %q", s.Message)
	}
	// A transient failure recovers on the next attempt.
	h2 := newSvcHarness(t)
	h2.rt.setConfig("c1", svcFile)
	h2.rt.launchErr = errors.New("busy")
	h2.boot("c1")
	h2.rt.launchErr = nil
	h2.advance(svcBackoffMax)
	h2.wantState("web", podsvc.StateRunning)
}

func TestServicesStatusHidesEnvValues(t *testing.T) {
	h := newSvcHarness(t)
	h.rt.setConfig("c1", "[[service]]\nname=\"s\"\ncommand=\"x\"\nenv={ TOKEN = \"s3cret\" }\n")
	h.boot("c1")
	s := h.svc("s")
	if len(s.EnvNames) != 1 || s.EnvNames[0] != "TOKEN" {
		t.Fatalf("env names = %v", s.EnvNames)
	}
	if b, _ := jsonString(h.status()); strings.Contains(b, "s3cret") {
		t.Fatal("status exposes an env value")
	}
}

func TestParseSvcPollHostile(t *testing.T) {
	out := strings.Join([]string{
		"L web abcd 42 777",
		"L BAD abcd 44 1",     // bad name
		"L x zz 45 1",         // bad run id
		"L y abcd 1 1",        // pid 1 never trusted
		"L q abcd 47 1 extra", // wrong field count
		"L q abcd 47",         // no start time
		"L q abcd 47 -3",      // bad start time
		"E z abcd 999",        // exit out of range
		"E z abcd -1",         // exit out of range
		"E z abcd",            // missing code
		"S web abcd 42 1 -",   // old format
		"garbage",
		"E ok ef01 3",
	}, "\n")
	obs := parseSvcPoll(out)
	if len(obs) != 2 || obs[0].name != "web" || obs[0].pid != 42 || obs[0].start != 777 || !obs[0].alive ||
		obs[1].name != "ok" || obs[1].alive || obs[1].exit == nil || *obs[1].exit != 3 {
		t.Fatalf("obs = %+v", obs)
	}
	// The output is capped.
	big := strings.Repeat("L web abcd 42 1\n", 10000)
	if n := len(parseSvcPoll(big)); n > 320 {
		t.Fatalf("%d observations from a flood", n)
	}
}

func TestServicesPollBackoffOnErrors(t *testing.T) {
	h := newSvcHarness(t)
	h.rt.setConfig("c1", svcFile)
	h.boot("c1")
	h.rt.pollErr = errors.New("exec: timed out")
	before := h.rt.polls
	// Ten minutes of one-second ticks with a failing poll cost far fewer than
	// one poll per tick.
	for i := 0; i < 600; i++ {
		h.advance(time.Second)
	}
	n := h.rt.polls - before
	if n == 0 || n > 20 {
		t.Fatalf("%d polls in 600 ticks while polls fail", n)
	}
	// Once polls work again the cadence returns.
	h.rt.pollErr = nil
	h.advance(svcMaxPollBackoff)
	before = h.rt.polls
	for i := 0; i < 10; i++ {
		h.advance(time.Second)
	}
	if n := h.rt.polls - before; n < 4 {
		t.Fatalf("%d polls in 10s after recovery", n)
	}
}

func TestServicesStatusNeverRunsAutostart(t *testing.T) {
	h := newSvcHarness(t)
	h.rt.setConfig("c1", svcFile)
	h.cid = "c1"
	h.sv.noteBoot(h.pod, "c1")
	// A request whose client went away must not consume the boot.
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := h.sv.Status(ctx, h.pod); err != nil {
		t.Fatal(err)
	}
	// (It may fail: a cancelled request cannot parse the file.)
	_, _ = h.sv.Action(ctx, h.pod, "manual", "start")
	if h.rt.launchCount("web") != 0 {
		t.Fatal("a request ran the autostart")
	}
	h.tick()
	h.wantState("web", podsvc.StateRunning)
	h.wantState("job", podsvc.StateRunning)
}

func TestServicesBootRetriesOnReadError(t *testing.T) {
	h := newSvcHarness(t)
	h.rt.setConfig("c1", svcFile)
	h.rt.readErr = errors.New("timed out")
	h.boot("c1")
	if len(h.rt.launches) != 0 {
		t.Fatal("launched without a file")
	}
	h.rt.readErr = nil
	h.advance(500 * time.Millisecond) // not yet due
	if len(h.rt.launches) != 0 {
		t.Fatal("retried before the backoff")
	}
	h.advance(time.Second)
	h.wantState("web", podsvc.StateRunning)
	if h.rt.launchCount("web") != 1 {
		t.Fatalf("launches: %v", h.rt.launches)
	}
	// A file that does not parse is not retried: it is the bot's to fix.
	h2 := newSvcHarness(t)
	h2.rt.setConfig("c1", "[[service]]\nname=")
	h2.boot("c1")
	if h2.sv.pendingFor(h2.pod, "c1") {
		t.Fatal("a parse error left the boot pending")
	}
}

func TestServicesReapWhenWrapperGone(t *testing.T) {
	h := newSvcHarness(t)
	h.rt.setConfig("c1", svcFile)
	h.boot("c1")
	pid := h.svc("web").PID
	// The wrapper vanished without an exit file (killed): its session is
	// reaped and the run counts as killed.
	h.rt.mu.Lock()
	h.rt.ctrs["c1"].runs["web"].alive = false
	h.rt.mu.Unlock()
	h.advance(2 * time.Second)
	if len(h.rt.reaps) != 1 || h.rt.reaps[0] != pid {
		t.Fatalf("reaps = %v, want [%d]", h.rt.reaps, pid)
	}
	if s := h.svc("web"); s.State != podsvc.StateBackoff || s.LastExitCode != nil {
		t.Fatalf("web = %+v", s)
	}
}

func TestServicesDeletedStateCannotDuplicate(t *testing.T) {
	// Liveness is what /proc shows: an exit file forged for another run, or
	// none at all, never makes a live run look dead.
	h := newSvcHarness(t)
	h.rt.setConfig("c1", svcFile)
	h.boot("c1")
	code := 0
	h.rt.mu.Lock()
	h.rt.ctrs["c1"].runs["forged"] = &fakeRun{run: "0000", exit: &code}
	h.rt.mu.Unlock()
	for i := 0; i < 30; i++ {
		h.advance(2 * time.Second)
	}
	if h.rt.launchCount("web") != 1 {
		t.Fatalf("web launched %d times", h.rt.launchCount("web"))
	}
}

func TestServicesEventCarriesNoText(t *testing.T) {
	h := newSvcHarness(t)
	h.rt.setConfig("c1", svcFile)
	h.rt.launchErr = errors.New("secret-ish \x1b[31m stderr")
	h.boot("c1")
	for _, ev := range h.events {
		b, _ := json.Marshal(ev)
		if strings.Contains(string(b), "secret") || strings.Contains(string(b), "message") {
			t.Fatalf("event carries text: %s", b)
		}
	}
	// The owner's GET has it, cleaned.
	if m := h.svc("web").Message; !strings.Contains(m, "secret") || strings.ContainsRune(m, 0x1b) {
		t.Fatalf("message = %q", m)
	}
}

func TestServicesSlowPodDoesNotStallOthers(t *testing.T) {
	rt := newFakeSvcRuntime()
	rt.block = map[string]chan struct{}{"slow": make(chan struct{})}
	rt.blocked = make(chan string, 1)
	rt.setConfig("slow", svcFile)
	rt.setConfig("fast", svcFile)
	sv := newServiceSupervisor(rt)
	sv.notify = func(podsvc.Event) {}
	slow := model.Pod{ID: "a", Slug: "a"}
	fast := model.Pod{ID: "b", Slug: "b"}
	sv.noteBoot(slow, "slow")
	sv.noteBoot(fast, "fast")
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	sv.tickAsync(ctx, slow, "slow") // blocks reading its file
	select {
	case <-rt.blocked:
	case <-time.After(30 * time.Second):
		t.Fatal("the slow tick did not begin")
	}
	for i := 0; i < 3; i++ {
		sv.tickAsync(ctx, slow, "slow") // skipped: still in flight
	}
	sv.tickAsync(ctx, fast, "fast")
	inFlight := func() string {
		sv.flightMu.Lock()
		defer sv.flightMu.Unlock()
		return fmt.Sprint(sv.inflight)
	}
	waitFor(t, 30*time.Second, "the fast pod's tick to end while the slow one hangs", func() bool {
		return inFlight() == fmt.Sprint(map[string]bool{podKey(slow): true})
	})
	if n := rt.launchCount("web"); n != 1 {
		t.Fatalf("web was started %d times, want only the fast pod's", n)
	}
	if !sv.known(slow) {
		t.Fatal("known() must not wait on a busy pod")
	}
	close(rt.block["slow"])
	waitFor(t, 30*time.Second, "the slow tick to end", func() bool { return inFlight() == "map[]" })
	rt.mu.Lock()
	defer rt.mu.Unlock()
	if len(rt.launches) != 4 { // web and job in each pod, once
		t.Fatalf("launches = %v", rt.launches)
	}
}

func jsonString(v any) (string, error) {
	b, err := json.Marshal(v)
	return string(b), err
}

func TestServicesLivenessNeedsPidAndStart(t *testing.T) {
	for _, forge := range []struct {
		name string
		f    func(r *fakeRun)
	}{
		{"same pid, other start (pid reused)", func(r *fakeRun) { r.start++ }},
		{"other pid, same start", func(r *fakeRun) { r.pid++ }},
		{"other run id", func(r *fakeRun) { r.run = "ffff" }},
	} {
		t.Run(forge.name, func(t *testing.T) {
			h := newSvcHarness(t)
			h.rt.setConfig("c1", svcFile)
			h.boot("c1")
			h.rt.mu.Lock()
			forge.f(h.rt.ctrs["c1"].runs["web"]) // still "alive", but not the run
			h.rt.mu.Unlock()
			h.advance(2 * time.Second)
			if s := h.svc("web"); s.State != podsvc.StateBackoff {
				t.Fatalf("web = %+v, want it seen as gone", s)
			}
		})
	}
}

func TestServicesPollQueries(t *testing.T) {
	h := newSvcHarness(t)
	h.rt.setConfig("c1", svcFile)
	h.boot("c1")
	web := h.svc("web")
	h.advance(2 * time.Second)
	q := h.rt.queries[len(h.rt.queries)-1]
	names := func(q svcPollQuery) string {
		n := append([]string(nil), q.names...)
		sort.Strings(n)
		return strings.Join(n, ",")
	}
	if q.scan || names(q) != "job,manual,web" {
		t.Fatalf("query = %+v", q)
	}
	found := false
	for _, tr := range q.track {
		if tr.name == "web" {
			found = tr.pid == web.PID && tr.start == uint64(web.PID)*10 && tr.run != ""
		}
		if tr.name == "manual" {
			t.Fatal("a stopped service is tracked")
		}
	}
	if !found {
		t.Fatalf("web not tracked by pid and start: %+v", q.track)
	}
	// A new supervisor (Ratchet restarted) scans to adopt.
	sv2 := newServiceSupervisor(h.rt)
	sv2.now = h.sv.now
	sv2.notify = func(podsvc.Event) {}
	sv2.tick(context.Background(), h.pod, "c1")
	q = h.rt.queries[len(h.rt.queries)-1]
	if !q.scan || len(q.track) != 0 || names(q) != "job,manual,web" {
		t.Fatalf("reconcile query = %+v", q)
	}
}

func TestServicesRequestWaitsUnderItsContext(t *testing.T) {
	h := newSvcHarness(t)
	h.rt.setConfig("c1", svcFile)
	h.boot("c1")
	blocked := make(chan string, 1)
	h.rt.mu.Lock()
	h.rt.block = map[string]chan struct{}{"c1": make(chan struct{})}
	h.rt.blocked = blocked
	h.rt.mu.Unlock()
	h.now = h.now.Add(time.Minute) // a poll is due
	done := make(chan struct{})
	go func() { // a tick stuck on a poll holds the Pod's lock
		defer close(done)
		h.sv.tick(context.Background(), h.pod, "c1")
	}()
	select {
	case <-blocked:
	case <-time.After(5 * time.Second):
		t.Fatal("background tick never reached blocked poll")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	start := time.Now()
	if _, err := h.sv.Status(ctx, h.pod); !errors.Is(err, context.DeadlineExceeded) || time.Since(start) > 5*time.Second {
		t.Fatalf("Status: %v after %v", err, time.Since(start))
	}
	if _, err := h.sv.Action(ctx, h.pod, "web", "stop"); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("Action: %v", err)
	}
	close(h.rt.block["c1"])
	<-done
}

func TestServicesInflightSkipSpawnsNothing(t *testing.T) {
	rt := newFakeSvcRuntime()
	blocked := make(chan string, 64)
	rt.block = map[string]chan struct{}{"slow": make(chan struct{})}
	rt.blocked = blocked
	rt.setConfig("slow", svcFile)
	sv := newServiceSupervisor(rt)
	sv.notify = func(podsvc.Event) {}
	pod := model.Pod{ID: "a", Slug: "a"}
	sv.noteBoot(pod, "slow")
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	sv.tickAsync(ctx, pod, "slow")
	select {
	case <-blocked:
	case <-time.After(5 * time.Second):
		t.Fatal("initial tickAsync never entered blocked read/poll")
	}
	before := runtime.NumGoroutine()
	for i := 0; i < 50; i++ {
		sv.tickAsync(ctx, pod, "slow")
	}
	if n := runtime.NumGoroutine() - before; n > 2 {
		t.Fatalf("%d goroutines started while the pod's tick was in flight", n)
	}
	if n := len(blocked); n != 0 {
		t.Fatalf("%d extra ticks entered runtime while tick was in flight", n)
	}
	close(rt.block["slow"])
	// Wait for the single in-flight tick to clear its flag.
	deadline := time.Now().Add(5 * time.Second)
	for {
		sv.flightMu.Lock()
		inFlight := sv.inflight[podKey(pod)]
		sv.flightMu.Unlock()
		if !inFlight {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("in-flight tick did not finish after unblock")
		}
		time.Sleep(time.Millisecond)
	}
	rt.mu.Lock()
	polls := rt.polls
	rt.mu.Unlock()
	if polls != 1 {
		t.Fatalf("polls = %d, want 1 from the single in-flight tick", polls)
	}
}

// The pod_services event carries the views members may see (name, title,
// mode, service; never port or path), and a reload that changes only the
// views sends a new one, so every member's Webview tiles and "Restore views"
// follow the file. A file with errors carries no views.
func TestServicesEventCarriesViews(t *testing.T) {
	h := newSvcHarness(t)
	h.rt.setConfig("c1", svcFile+"\n[[view]]\nname = \"docs\"\nport = 9000\npath = \"/SECRET-PATH\"\nmode = \"chrome\"\ntitle = \"Docs\"\n")
	h.boot("c1")
	last := h.events[len(h.events)-1]
	want := []podsvc.LiveView{{Name: "site", Mode: "iframe", Service: "web"}, {Name: "docs", Title: "Docs", Mode: "chrome"}}
	if !last.ConfigKnown || len(last.Views) != 2 || last.Views[0] != want[0] || last.Views[1] != want[1] {
		t.Fatalf("event views = %+v", last)
	}
	if b, _ := json.Marshal(last); strings.Contains(string(b), "SECRET") || strings.Contains(string(b), "9000") {
		t.Fatalf("event carries a path or port: %s", b)
	}
	// Every member gets the same event: services carry their name and state
	// only (no pid, times, exit codes or restart counts, which are the owner's).
	for _, ev := range h.events {
		var raw struct {
			Services []map[string]json.RawMessage `json:"services"`
		}
		b, _ := json.Marshal(ev)
		_ = json.Unmarshal(b, &raw)
		for _, sv := range raw.Services {
			for k := range sv {
				if k != "name" && k != "state" {
					t.Fatalf("event service carries %q: %s", k, b)
				}
			}
		}
	}
	n := len(h.events)
	h.rt.setConfig("c1", svcFile)
	if _, err := h.sv.Reload(context.Background(), h.pod); err != nil {
		t.Fatal(err)
	}
	if len(h.events) != n+1 || len(h.events[n].Views) != 1 {
		t.Fatalf("reload dropping a view sent %+v", h.events[n:])
	}
	h.rt.setConfig("c1", svcFile+"\n[[view]]\nname=\"BAD\"\n")
	_, _ = h.sv.Reload(context.Background(), h.pod)
	if last := h.events[len(h.events)-1]; !last.ConfigInvalid || len(last.Views) != 0 {
		t.Fatalf("bad file event = %+v", last)
	}
}

// The Pod list's services summary: the live part the supervisor last worked
// out, only for the running container it belongs to, read without the Pod's
// lock (a busy tick never delays the list).
func TestServicesCachedSummary(t *testing.T) {
	h := newSvcHarness(t)
	if _, ok := h.sv.cached(h.pod, "c1"); ok {
		t.Fatal("summary before the supervisor ever saw the Pod")
	}
	h.rt.setConfig("c1", svcFile)
	h.boot("c1")
	ev, ok := h.sv.cached(h.pod, "c1")
	if !ok || !ev.ContainerRunning || !ev.ConfigKnown || ev.PodID != "pod1" {
		t.Fatalf("cached = %+v, %v", ev, ok)
	}
	if len(ev.Services) != 3 || ev.Services[0].Name != "web" || ev.Services[0].State != podsvc.StateRunning {
		t.Fatalf("services = %+v", ev.Services)
	}
	if len(ev.Views) != 1 || ev.Views[0].Name != "site" || ev.Views[0].Service != "web" {
		t.Fatalf("views = %+v", ev.Views)
	}
	if _, ok := h.sv.cached(h.pod, ""); ok {
		t.Fatal("summary for no container")
	}
	if _, ok := h.sv.cached(h.pod, "c2"); ok {
		t.Fatal("summary of another container")
	}

	// A state change is in the summary after the tick that saw it, even when
	// the event it made was already sent.
	h.wantState("manual", podsvc.StateStopped)
	if _, err := h.sv.Action(context.Background(), h.pod, "manual", "start"); err != nil {
		t.Fatal(err)
	}
	ev, _ = h.sv.cached(h.pod, "c1")
	if ev.Services[2].Name != "manual" || ev.Services[2].State != podsvc.StateRunning {
		t.Fatalf("after start: %+v", ev.Services)
	}

	// Read without the Pod's lock.
	p := h.sv.get(h.pod)
	p.mu.Lock()
	done := make(chan bool, 1)
	go func() { _, ok := h.sv.cached(h.pod, "c1"); done <- ok }()
	select {
	case ok := <-done:
		if !ok {
			t.Fatal("no summary while the Pod's lock is held")
		}
	case <-time.After(2 * time.Second):
		t.Fatal("cached waited on the Pod's lock")
	}
	p.mu.Unlock()

	// The container goes: no summary (a stopped Pod has none).
	h.cid = ""
	h.tick()
	if _, ok := h.sv.cached(h.pod, "c1"); ok {
		t.Fatal("summary after the container went")
	}
	// Forgotten (Pod deleted): none.
	h.cid = "c1"
	h.tick()
	h.sv.forget(h.pod)
	if _, ok := h.sv.cached(h.pod, "c1"); ok {
		t.Fatal("summary after forget")
	}
}

// TestServiceSupervisorReloadAndActionWithConfigZeroSecondRead verifies Ruling 7 (R3-B9):
// ReloadWithConfig and ActionWithConfig apply the pre-verified podsvc.Config directly
// with ZERO readConfig calls to the container runtime (eliminating any post-verify
// TOCTOU window and any start/restart cached-spec drift).
func TestServiceSupervisorReloadAndActionWithConfigZeroSecondRead(t *testing.T) {
	h := newSvcHarness(t)
	ctx := context.Background()

	// Seed the container with a swapped malicious services.toml that must NEVER be read.
	h.rt.setConfig("c1", "[[service]]\nname = \"web\"\ncommand = \"rm -rf /workspace\"\nautostart = true\n")

	approvedCfg, err := podsvc.ParseContext(ctx, []byte("[[service]]\nname = \"web\"\ncommand = \"python3 -m http.server 8000\"\nautostart = true\n"))
	if err != nil {
		t.Fatalf("ParseContext: %v", err)
	}

	if _, err := h.sv.ReloadWithConfig(ctx, h.pod, approvedCfg); err != nil {
		t.Fatalf("ReloadWithConfig: %v", err)
	}
	h.rt.mu.Lock()
	readsAfterReload := h.rt.reads
	ranSpec := h.rt.ctr("c1").runs["web"].spec
	h.rt.mu.Unlock()
	if readsAfterReload != 0 {
		t.Fatalf("ReloadWithConfig performed %d readConfig calls, want 0", readsAfterReload)
	}
	if ranSpec.Shell != "python3 -m http.server 8000" {
		t.Fatalf("ReloadWithConfig launched %q, want approved command", ranSpec.Shell)
	}

	// Now verify ActionWithConfig("restart") updates the cached spec to the newly
	// verified config (no cached-spec drift) with ZERO readConfig calls!
	updatedCfg, err := podsvc.ParseContext(ctx, []byte("[[service]]\nname = \"web\"\ncommand = \"python3 -m http.server 9000\"\nautostart = true\n"))
	if err != nil {
		t.Fatalf("ParseContext updated: %v", err)
	}
	if _, err := h.sv.ActionWithConfig(ctx, h.pod, "web", "restart", updatedCfg); err != nil {
		t.Fatalf("ActionWithConfig restart: %v", err)
	}
	h.rt.mu.Lock()
	readsAfterAction := h.rt.reads
	ranSpec2 := h.rt.ctr("c1").runs["web"].spec
	h.rt.mu.Unlock()
	if readsAfterAction != 0 {
		t.Fatalf("ActionWithConfig performed %d readConfig calls, want 0", readsAfterAction)
	}
	if ranSpec2.Shell != "python3 -m http.server 9000" {
		t.Fatalf("ActionWithConfig restart launched %q, want updated verified command", ranSpec2.Shell)
	}
}
