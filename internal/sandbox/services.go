package sandbox

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/EnigmaCurry/ratchet/internal/model"
	"github.com/EnigmaCurry/ratchet/internal/podsvc"
)

// Pod services: commands declared in /workspace/etc/services.toml that the
// control plane starts when a Pod's container boots and keeps running.
//
// A service runs exactly as a bot's background bash does: one exec in the
// Pod's container, as the unprivileged sandbox user, in its own session
// (setsid), with the Pod's cgroup limits and network. Nothing from the file is
// ever pasted into a script: the command, cwd and arguments reach the
// container only as environment variables of the exec, read by fixed scripts.
//
// Run state lives in the container's /tmp/ratchet-services (gone with the
// container): <name>.run holds "<run id> <pid>" and <name>.exit holds
// "<run id> <exit code>". The run id is random per launch and is also in the
// wrapper's command line, so a pid is only trusted while /proc/<pid>/cmdline
// still names that service and run (no pid reuse, no forged files).
//
// Locks: serviceSupervisor.mu (the map) and bootMu are leaves. podServices.mu
// is held while running execs in that Pod; ps.mu is never taken while holding
// it (container ids are looked up first), and podServices.mu is never taken
// while holding ps.mu (the boot hook only records the boot and starts a
// goroutine).

const (
	svcRunDir          = "/tmp/ratchet-services"
	svcPollEvery       = 2 * time.Second
	svcQuickFailWindow = 10 * time.Second
	svcMaxQuickFails   = 5
	svcBackoffBase     = time.Second
	svcBackoffMax      = 30 * time.Second
	svcLogCapBytes     = 1 << 20
	svcMaxLogTail      = 1000
	svcMaxLogBytes     = 256 << 10
	svcStopGrace       = 5 * time.Second
)

// ErrServiceNotFound is returned for a name the services file does not declare.
var ErrServiceNotFound = errors.New("service not found")

// svcObs is one service run observed in the container.
type svcObs struct {
	name  string
	run   string
	pid   int
	alive bool
	exit  *int
}

// svcRuntime is what the supervisor does inside a container. The exec-based
// implementation is below; tests use a fake.
type svcRuntime interface {
	launch(ctx context.Context, cid string, pod model.Pod, s podsvc.Service, run string) (pid int, err error)
	poll(ctx context.Context, cid string) ([]svcObs, error)
	stop(ctx context.Context, cid, name, run string, pid int) error
	readConfig(ctx context.Context, cid string) (data []byte, found bool, err error)
	tail(ctx context.Context, cid, name string, lines int) (string, error)
}

type svcState struct {
	spec      podsvc.Service
	orphan    bool
	state     string
	run       string
	pid       int
	startedAt *time.Time
	exitedAt  *time.Time
	lastExit  *int
	restarts  int
	quick     int
	next      time.Time
	stopping  bool
	msg       string
}

func (s *svcState) live() bool {
	return s.state == podsvc.StateRunning || s.state == podsvc.StateStarting || s.state == podsvc.StateBackoff
}

type podServices struct {
	mu  sync.Mutex
	pod model.Pod
	cid string // container the run states belong to ("" = none)

	reconciled bool

	cfgKnown    bool
	cfg         podsvc.Config
	cfgFound    bool
	cfgErr      string
	cfgLoadedAt *time.Time

	svcs     map[string]*svcState
	lastPoll time.Time
	lastSent string
}

type serviceSupervisor struct {
	rt  svcRuntime
	now func() time.Time

	// running returns the Pod's running container id ("" when none) without
	// booting it.
	running func(ctx context.Context, pod model.Pod) (string, error)
	// ensure boots the Pod (an explicit action) and returns its container.
	ensure func(ctx context.Context, pod model.Pod) (string, error)
	locked func(pod model.Pod) bool
	notify func(ev podsvc.Event)

	mu   sync.Mutex
	pods map[string]*podServices

	bootMu  sync.Mutex
	pending map[string]string // pod key -> container id booted, not yet autostarted
}

func newServiceSupervisor(rt svcRuntime) *serviceSupervisor {
	return &serviceSupervisor{
		rt:      rt,
		now:     time.Now,
		pods:    map[string]*podServices{},
		pending: map[string]string{},
	}
}

func (sv *serviceSupervisor) get(pod model.Pod) *podServices {
	sv.mu.Lock()
	defer sv.mu.Unlock()
	k := podKey(pod)
	p, ok := sv.pods[k]
	if !ok {
		p = &podServices{svcs: map[string]*svcState{}}
		sv.pods[k] = p
	}
	return p
}

func (sv *serviceSupervisor) forget(pod model.Pod) {
	k := podKey(pod)
	sv.mu.Lock()
	delete(sv.pods, k)
	sv.mu.Unlock()
	sv.bootMu.Lock()
	delete(sv.pending, k)
	sv.bootMu.Unlock()
}

// noteBoot records that cid was freshly booted (bootstrap.sh done) and starts
// the autostart in the background. Safe to call while holding ps.mu.
func (sv *serviceSupervisor) noteBoot(pod model.Pod, cid string) {
	sv.bootMu.Lock()
	sv.pending[podKey(pod)] = cid
	sv.bootMu.Unlock()
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
		defer cancel()
		sv.bootNow(ctx, pod, cid)
	}()
}

// bootNow runs the autostart recorded by noteBoot (once per container).
func (sv *serviceSupervisor) bootNow(ctx context.Context, pod model.Pod, cid string) {
	p := sv.get(pod)
	p.mu.Lock()
	p.pod = pod
	sv.syncLocked(ctx, p, cid)
	ev := sv.eventLocked(p)
	p.mu.Unlock()
	sv.send(ev)
}

func (sv *serviceSupervisor) bootPending(pod model.Pod) bool {
	sv.bootMu.Lock()
	defer sv.bootMu.Unlock()
	_, ok := sv.pending[podKey(pod)]
	return ok
}

func (sv *serviceSupervisor) takeBoot(pod model.Pod, cid string) bool {
	sv.bootMu.Lock()
	defer sv.bootMu.Unlock()
	k := podKey(pod)
	if sv.pending[k] == cid && cid != "" {
		delete(sv.pending, k)
		return true
	}
	return false
}

// syncLocked brings p in line with the container now running (cid, or ""):
// a new container resets every service to stopped; a freshly booted one gets
// its autostart services; one found already running (Ratchet restarted) is
// reconciled from its run files without starting anything.
func (sv *serviceSupervisor) syncLocked(ctx context.Context, p *podServices, cid string) {
	if p.cid != cid {
		for _, s := range p.svcs {
			if s.state != podsvc.StateStopped {
				s.state = podsvc.StateStopped
				s.msg = "pod container stopped"
			}
			s.pid = 0
			s.run = ""
			s.stopping = false
			s.restarts, s.quick = 0, 0
			s.next = time.Time{}
		}
		// Drop orphans: they belonged to the old container.
		for n, s := range p.svcs {
			if s.orphan {
				delete(p.svcs, n)
			}
		}
		p.cid = cid
		p.reconciled = false
		p.lastPoll = time.Time{}
		if cid == "" && p.pod.Encrypted {
			// Nothing read from an encrypted workspace is kept once it is
			// gone (locked, reaped or reset).
			p.cfgKnown, p.cfgFound, p.cfgErr, p.cfgLoadedAt = false, false, "", nil
			p.cfg = podsvc.Config{}
			p.svcs = map[string]*svcState{}
		}
	}
	if cid == "" {
		return
	}
	if sv.takeBoot(p.pod, cid) {
		p.reconciled = true
		sv.loadConfigLocked(ctx, p)
		if p.cfgErr == "" {
			for _, s := range p.cfg.Services {
				if s.Autostart {
					sv.startLocked(ctx, p, s.Name, false)
				}
			}
		}
		return
	}
	if !p.reconciled {
		sv.reconcileLocked(ctx, p)
	}
}

// reconcileLocked adopts runs still alive in a container Ratchet did not just
// boot (after a Ratchet restart). It starts nothing.
func (sv *serviceSupervisor) reconcileLocked(ctx context.Context, p *podServices) {
	obs, err := sv.rt.poll(ctx, p.cid)
	if err != nil {
		return
	}
	p.reconciled = true
	p.lastPoll = sv.now()
	if len(obs) == 0 {
		if !p.cfgKnown {
			// Nothing to adopt; read the file so the API can show it.
			sv.loadConfigLocked(ctx, p)
		}
		return
	}
	sv.loadConfigLocked(ctx, p)
	now := sv.now()
	for _, o := range obs {
		if !podsvc.ValidName(o.name) {
			continue
		}
		s := p.svcs[o.name]
		if s == nil {
			if !o.alive {
				continue
			}
			s = &svcState{spec: podsvc.Service{Name: o.name, Restart: podsvc.RestartNo}, orphan: true, state: podsvc.StateStopped}
			p.svcs[o.name] = s
		}
		if o.alive {
			s.state = podsvc.StateRunning
			s.run, s.pid = o.run, o.pid
			t := now
			s.startedAt = &t
			s.msg = "adopted after a Ratchet restart"
		} else if o.exit != nil {
			s.state = podsvc.StateExited
			s.lastExit = o.exit
			s.msg = "exited before Ratchet restarted"
		}
	}
}

// loadConfigLocked reads and parses the services file. On a parse error the
// previous good definitions are kept for services that are running, but the
// error is reported and nothing new is started from the file.
func (sv *serviceSupervisor) loadConfigLocked(ctx context.Context, p *podServices) error {
	data, found, err := sv.rt.readConfig(ctx, p.cid)
	if err != nil {
		p.cfgErr = "could not read " + podsvc.ConfigPath + ": " + err.Error()
		return errors.New(p.cfgErr)
	}
	now := sv.now()
	p.cfgLoadedAt = &now
	p.cfgKnown = true
	p.cfgFound = found
	if !found {
		p.cfgErr = ""
		p.cfg = podsvc.Config{Services: []podsvc.Service{}, Views: []podsvc.View{}}
		sv.applyDefsLocked(p)
		return nil
	}
	cfg, perr := podsvc.Parse(data)
	if perr != nil {
		p.cfgErr = perr.Error()
		return perr
	}
	p.cfgErr = ""
	p.cfg = cfg
	sv.applyDefsLocked(p)
	return nil
}

// applyDefsLocked makes p.svcs hold an entry for every declared service and
// refreshes the definition of services that are not running (a running one
// keeps the definition it was started with until reload or restart).
func (sv *serviceSupervisor) applyDefsLocked(p *podServices) {
	for _, s := range p.cfg.Services {
		st := p.svcs[s.Name]
		if st == nil {
			p.svcs[s.Name] = &svcState{spec: s, state: podsvc.StateStopped}
			continue
		}
		if st.orphan {
			continue // reload decides
		}
		if !st.live() {
			st.spec = s
		}
	}
	for n, st := range p.svcs {
		if _, ok := p.cfg.Service(n); !ok && !st.live() && !st.orphan {
			delete(p.svcs, n)
		}
	}
}

func newRunID() string {
	var b [8]byte
	_, _ = rand.Read(b[:])
	return hex.EncodeToString(b[:])
}

// startLocked launches a service from its current definition. It does
// nothing when the service is already running or starting. explicit resets
// the quick-failure count (a user or bot asked for it).
func (sv *serviceSupervisor) startLocked(ctx context.Context, p *podServices, name string, explicit bool) error {
	s := p.svcs[name]
	if s == nil || s.orphan {
		return fmt.Errorf("%w: %q is not declared in %s", ErrServiceNotFound, name, podsvc.ConfigPath)
	}
	if s.state == podsvc.StateRunning || s.state == podsvc.StateStarting {
		return nil
	}
	if p.cid == "" {
		return ErrPodNotRunning
	}
	if explicit {
		s.quick = 0
	}
	run := newRunID()
	s.state = podsvc.StateStarting
	s.stopping = false
	s.msg = ""
	pid, err := sv.rt.launch(ctx, p.cid, p.pod, s.spec, run)
	if err != nil {
		s.state = podsvc.StateFailed
		s.msg = "launch failed: " + firstLineOf(err.Error())
		s.run, s.pid = "", 0
		return fmt.Errorf("start %s: %s", name, s.msg)
	}
	now := sv.now()
	s.state = podsvc.StateRunning
	s.run, s.pid = run, pid
	s.startedAt = &now
	s.exitedAt = nil
	s.next = time.Time{}
	return nil
}

// stopLocked ends a service (TERM to its process group, KILL after a grace
// period) and leaves it stopped: no restart.
func (sv *serviceSupervisor) stopLocked(ctx context.Context, p *podServices, name string) error {
	s := p.svcs[name]
	if s == nil {
		return fmt.Errorf("%w: %q", ErrServiceNotFound, name)
	}
	if s.state == podsvc.StateBackoff || s.state == podsvc.StateFailed || s.state == podsvc.StateExited {
		s.state = podsvc.StateStopped
		s.msg = "stopped"
		s.next = time.Time{}
		return nil
	}
	if s.state != podsvc.StateRunning || s.run == "" {
		return nil
	}
	s.stopping = true
	if p.cid != "" {
		if err := sv.rt.stop(ctx, p.cid, name, s.run, s.pid); err != nil {
			return fmt.Errorf("stop %s: %v", name, firstLineOf(err.Error()))
		}
		sv.pollLocked(ctx, p)
	}
	if s.state == podsvc.StateRunning && s.stopping {
		// The poll could not confirm the exit; trust the stop.
		now := sv.now()
		s.exitedAt = &now
	}
	s.state = podsvc.StateStopped
	s.stopping = false
	s.msg = "stopped"
	s.run, s.pid = "", 0
	return nil
}

// pollLocked reads the container's run files and applies exits.
func (sv *serviceSupervisor) pollLocked(ctx context.Context, p *podServices) {
	if p.cid == "" {
		return
	}
	obs, err := sv.rt.poll(ctx, p.cid)
	if err != nil {
		return
	}
	p.lastPoll = sv.now()
	byName := map[string]svcObs{}
	for _, o := range obs {
		byName[o.name] = o
	}
	for name, s := range p.svcs {
		if s.state != podsvc.StateRunning || s.run == "" {
			continue
		}
		o, ok := byName[name]
		if ok && o.run == s.run && o.alive && o.exit == nil {
			if o.pid > 0 {
				s.pid = o.pid
			}
			continue
		}
		var code *int
		if ok && o.run == s.run {
			code = o.exit
		}
		sv.exitedLocked(p, s, code)
	}
}

func (sv *serviceSupervisor) exitedLocked(p *podServices, s *svcState, code *int) {
	now := sv.now()
	s.exitedAt = &now
	s.lastExit = code
	s.run, s.pid = "", 0
	if s.stopping || s.orphan {
		s.state = podsvc.StateStopped
		s.stopping = false
		s.msg = "stopped"
		if s.orphan {
			delete(p.svcs, s.spec.Name)
		}
		return
	}
	ran := time.Duration(0)
	if s.startedAt != nil {
		ran = now.Sub(*s.startedAt)
	}
	if ran < svcQuickFailWindow {
		s.quick++
	} else {
		s.quick = 0
	}
	failed := code == nil || *code != 0
	restart := s.spec.Restart == podsvc.RestartAlways || (s.spec.Restart == podsvc.RestartOnFailure && failed)
	desc := "exited"
	if code != nil {
		desc = fmt.Sprintf("exited with code %d", *code)
	} else {
		desc = "was killed"
	}
	switch {
	case !restart:
		s.state = podsvc.StateExited
		s.msg = desc
	case s.quick >= svcMaxQuickFails:
		s.state = podsvc.StateFailed
		s.msg = fmt.Sprintf("%s; gave up after %d quick failures in a row (see %s)", desc, s.quick, podsvc.LogPathFor(s.spec.Name))
	default:
		d := svcBackoffBase << max(s.quick-1, 0)
		if d > svcBackoffMax {
			d = svcBackoffMax
		}
		s.state = podsvc.StateBackoff
		s.next = now.Add(d)
		s.msg = fmt.Sprintf("%s; restarting in %s", desc, d)
	}
}

// tick is the periodic supervision step for one Pod: follow the container,
// poll live services, and restart those whose backoff is over.
func (sv *serviceSupervisor) tick(ctx context.Context, pod model.Pod, cid string) {
	if sv.bootPending(pod) {
		return // noteBoot's goroutine does the autostart
	}
	p := sv.get(pod)
	p.mu.Lock()
	if pod.ID != "" || pod.Slug != "" {
		p.pod = pod
	}
	sv.syncLocked(ctx, p, cid)
	if p.cid != "" {
		anyLive := false
		for _, s := range p.svcs {
			if s.state == podsvc.StateRunning {
				anyLive = true
			}
		}
		if anyLive && sv.now().Sub(p.lastPoll) >= svcPollEvery {
			sv.pollLocked(ctx, p)
		}
		now := sv.now()
		names := make([]string, 0, len(p.svcs))
		for n := range p.svcs {
			names = append(names, n)
		}
		sort.Strings(names)
		for _, n := range names {
			s := p.svcs[n]
			if s.state == podsvc.StateBackoff && !now.Before(s.next) {
				s.restarts++
				_ = sv.startLocked(ctx, p, n, false)
			}
		}
	}
	ev := sv.eventLocked(p)
	p.mu.Unlock()
	sv.send(ev)
}

// eventLocked returns the live-state event when it differs from the last one
// sent for this Pod (nil otherwise).
func (sv *serviceSupervisor) eventLocked(p *podServices) *podsvc.Event {
	ev := podsvc.Event{PodID: p.pod.ID, ContainerRunning: p.cid != "", ConfigInvalid: p.cfgErr != "", Services: []podsvc.LiveService{}}
	for _, n := range sortedSvcNames(p) {
		s := p.svcs[n]
		ls := podsvc.LiveService{Name: n, State: s.state, PID: s.pid, StartedAt: s.startedAt, LastExitCode: s.lastExit, Restarts: s.restarts, Message: s.msg}
		if s.state == podsvc.StateBackoff {
			t := s.next
			ls.NextRestartAt = &t
		}
		ev.Services = append(ev.Services, ls)
	}
	b, _ := json.Marshal(ev)
	if string(b) == p.lastSent {
		return nil
	}
	p.lastSent = string(b)
	return &ev
}

func (sv *serviceSupervisor) send(ev *podsvc.Event) {
	if ev == nil || sv.notify == nil || ev.PodID == "" {
		return
	}
	sv.notify(*ev)
}

func sortedSvcNames(p *podServices) []string {
	names := make([]string, 0, len(p.svcs))
	for n := range p.svcs {
		names = append(names, n)
	}
	// Declared order first, then orphans by name.
	order := map[string]int{}
	for i, s := range p.cfg.Services {
		order[s.Name] = i
	}
	sort.Slice(names, func(i, j int) bool {
		oi, iok := order[names[i]]
		oj, jok := order[names[j]]
		if iok != jok {
			return iok
		}
		if iok && oi != oj {
			return oi < oj
		}
		return names[i] < names[j]
	})
	return names
}

func (sv *serviceSupervisor) statusLocked(p *podServices) podsvc.Status {
	st := podsvc.Status{
		PodID:            p.pod.ID,
		ContainerRunning: p.cid != "",
		Encrypted:        p.pod.Encrypted,
		ConfigPath:       podsvc.ConfigPath,
		ConfigKnown:      p.cfgKnown,
		ConfigFound:      p.cfgFound,
		ConfigError:      p.cfgErr,
		ConfigLoadedAt:   p.cfgLoadedAt,
		Services:         []podsvc.ServiceStatus{},
		Views:            []podsvc.View{},
	}
	if p.cfgKnown && p.cfgErr == "" {
		st.Views = append(st.Views, p.cfg.Views...)
	}
	for _, n := range sortedSvcNames(p) {
		s := p.svcs[n]
		ss := podsvc.ServiceStatus{
			Name: n, State: s.state, PID: s.pid, StartedAt: s.startedAt, ExitedAt: s.exitedAt,
			LastExitCode: s.lastExit, Restarts: s.restarts, Message: s.msg, Orphan: s.orphan,
			LogPath: podsvc.LogPathFor(n),
		}
		if s.state == podsvc.StateBackoff {
			t := s.next
			ss.NextRestartAt = &t
		}
		if !s.orphan {
			ss.Shell, ss.Argv, ss.Cwd = s.spec.Shell, s.spec.Argv, s.spec.Cwd
			ss.EnvNames = s.spec.EnvNames()
			ss.Port, ss.Restart, ss.Autostart = s.spec.Port, s.spec.Restart, s.spec.Autostart
		}
		st.Services = append(st.Services, ss)
	}
	return st
}

// Status reports a Pod's services without booting it.
func (sv *serviceSupervisor) Status(ctx context.Context, pod model.Pod) (podsvc.Status, error) {
	if sv.locked(pod) {
		return podsvc.Status{PodID: pod.ID, Encrypted: true, Locked: true, ConfigPath: podsvc.ConfigPath,
			Services: []podsvc.ServiceStatus{}, Views: []podsvc.View{}}, nil
	}
	cid, err := sv.running(ctx, pod)
	if err != nil {
		return podsvc.Status{}, err
	}
	p := sv.get(pod)
	p.mu.Lock()
	p.pod = pod
	sv.syncLocked(ctx, p, cid)
	st := sv.statusLocked(p)
	ev := sv.eventLocked(p)
	p.mu.Unlock()
	sv.send(ev)
	return st, nil
}

// Reload re-reads the file (booting the Pod) and applies it: removed and
// changed services are stopped, new and changed autostart services are
// started, unchanged running ones are left alone. A file with errors changes
// nothing and returns the error.
func (sv *serviceSupervisor) Reload(ctx context.Context, pod model.Pod) (podsvc.Status, error) {
	if sv.locked(pod) {
		return podsvc.Status{}, model.ErrPodLocked
	}
	cid, err := sv.ensure(ctx, pod)
	if err != nil {
		return podsvc.Status{}, err
	}
	p := sv.get(pod)
	p.mu.Lock()
	p.pod = pod
	sv.syncLocked(ctx, p, cid)
	rerr := sv.reloadLocked(ctx, p)
	st := sv.statusLocked(p)
	ev := sv.eventLocked(p)
	p.mu.Unlock()
	sv.send(ev)
	return st, rerr
}

func (sv *serviceSupervisor) reloadLocked(ctx context.Context, p *podServices) error {
	old := map[string]podsvc.Service{}
	for n, s := range p.svcs {
		if !s.orphan {
			old[n] = s.spec
		}
	}
	data, found, err := sv.rt.readConfig(ctx, p.cid)
	if err != nil {
		p.cfgErr = "could not read " + podsvc.ConfigPath + ": " + err.Error()
		return errors.New(p.cfgErr)
	}
	cfg := podsvc.Config{Services: []podsvc.Service{}, Views: []podsvc.View{}}
	if found {
		c, perr := podsvc.Parse(data)
		if perr != nil {
			now := sv.now()
			p.cfgKnown, p.cfgFound, p.cfgErr, p.cfgLoadedAt = true, true, perr.Error(), &now
			return perr
		}
		cfg = c
	}
	now := sv.now()
	p.cfgKnown, p.cfgFound, p.cfgErr, p.cfgLoadedAt = true, found, "", &now
	p.cfg = cfg

	var errs []string
	changed := map[string]bool{}
	// Stop what is gone or changed.
	for _, n := range sortedSvcNames(p) {
		s := p.svcs[n]
		ns, declared := cfg.Service(n)
		switch {
		case s.orphan || !declared:
			if s.live() {
				if err := sv.stopLocked(ctx, p, n); err != nil {
					errs = append(errs, err.Error())
					continue
				}
			}
			delete(p.svcs, n)
		case s.spec.Equal(ns):
		case s.spec.SameRun(ns):
			s.spec = ns // policy change only: no restart
		default:
			wasLive := s.live()
			if wasLive {
				if err := sv.stopLocked(ctx, p, n); err != nil {
					errs = append(errs, err.Error())
					continue
				}
			}
			s.spec = ns
			s.state = podsvc.StateStopped
			s.msg = "definition changed"
			s.quick = 0
			changed[n] = true
		}
	}
	// Start what is new or changed.
	for _, ns := range cfg.Services {
		s := p.svcs[ns.Name]
		_, existed := old[ns.Name]
		if s == nil {
			s = &svcState{spec: ns, state: podsvc.StateStopped}
			p.svcs[ns.Name] = s
		}
		if (!existed || changed[ns.Name]) && ns.Autostart {
			if err := sv.startLocked(ctx, p, ns.Name, true); err != nil {
				errs = append(errs, err.Error())
			}
		}
	}
	if len(errs) > 0 {
		return errors.New(strings.Join(errs, "; "))
	}
	return nil
}

// Action runs start, stop or restart on one service. start and restart boot
// the Pod; stop never does.
func (sv *serviceSupervisor) Action(ctx context.Context, pod model.Pod, name, action string) (podsvc.Status, error) {
	if !podsvc.ValidName(name) {
		return podsvc.Status{}, fmt.Errorf("%w: invalid service name", ErrServiceNotFound)
	}
	switch action {
	case "start", "stop", "restart":
	default:
		return podsvc.Status{}, fmt.Errorf("unknown service action %q", action)
	}
	if sv.locked(pod) {
		return podsvc.Status{}, model.ErrPodLocked
	}
	var cid string
	var err error
	if action == "stop" {
		cid, err = sv.running(ctx, pod)
	} else {
		cid, err = sv.ensure(ctx, pod)
	}
	if err != nil {
		return podsvc.Status{}, err
	}
	p := sv.get(pod)
	p.mu.Lock()
	p.pod = pod
	sv.syncLocked(ctx, p, cid)
	if cid != "" && action != "stop" && (!p.cfgKnown || p.svcs[name] == nil) {
		_ = sv.loadConfigLocked(ctx, p)
	}
	var aerr error
	if p.svcs[name] == nil {
		aerr = fmt.Errorf("%w: %q is not declared in %s", ErrServiceNotFound, name, podsvc.ConfigPath)
		if p.cfgErr != "" {
			aerr = fmt.Errorf("%w (the file has errors: %s)", aerr, p.cfgErr)
		}
	} else {
		switch action {
		case "start":
			aerr = sv.startLocked(ctx, p, name, true)
		case "stop":
			aerr = sv.stopLocked(ctx, p, name)
		case "restart":
			if aerr = sv.stopLocked(ctx, p, name); aerr == nil {
				aerr = sv.startLocked(ctx, p, name, true)
			}
		}
	}
	st := sv.statusLocked(p)
	ev := sv.eventLocked(p)
	p.mu.Unlock()
	sv.send(ev)
	return st, aerr
}

// Logs returns the last lines of a service's log without booting the Pod.
func (sv *serviceSupervisor) Logs(ctx context.Context, pod model.Pod, name string, lines int) (string, error) {
	if !podsvc.ValidName(name) {
		return "", fmt.Errorf("%w: invalid service name", ErrServiceNotFound)
	}
	if sv.locked(pod) {
		return "", model.ErrPodLocked
	}
	if lines <= 0 {
		lines = 100
	}
	if lines > svcMaxLogTail {
		lines = svcMaxLogTail
	}
	cid, err := sv.running(ctx, pod)
	if err != nil {
		return "", err
	}
	if cid == "" {
		return "", ErrPodNotRunning
	}
	return sv.rt.tail(ctx, cid, name, lines)
}

func firstLineOf(s string) string {
	s = strings.TrimSpace(s)
	if i := strings.IndexByte(s, '\n'); i >= 0 {
		s = s[:i]
	}
	if len(s) > 300 {
		s = s[:300] + "..."
	}
	return s
}

// ---------------------------------------------------------------------------
// Exec-based runtime.

type svcExecFunc func(ctx context.Context, cid string, cfg ExecConfig) (stdout, stderr string, code int, err error)

type execSvcRuntime struct {
	exec svcExecFunc
}

// svcAliveFn is shared by the scripts: alive PID NAME RUN succeeds while PID is
// the wrapper of that service run.
const svcAliveFn = `alive() {
  case "$1" in ''|*[!0-9]*) return 1;; esac
  [ "$1" -gt 1 ] || return 1
  c=$(tr '\0' '\n' < "/proc/$1/cmdline" 2>/dev/null | tail -n 3 | tr '\n' ' ')
  [ "$c" = "ratchet-svc:$2 $2 $3 " ]
}
`

// svcWrapperScript runs inside setsid as: bash -c 'eval "$RATCHET_SVC_WRAPPER"'
// ratchet-svc:NAME NAME RUN. It records its pid, runs the service with its
// output appended to the log, and records the exit code. The trap makes bash
// outlive a TERM to the process group long enough to write the exit file; the
// service itself gets default signal handling.
const svcWrapperScript = `n=$1; run=$2
d=/tmp/ratchet-services
log=/workspace/var/log/services/$n.log
printf '%s %s\n' "$run" "$$" > "$d/$n.run.$$" && mv -f "$d/$n.run.$$" "$d/$n.run"
trap ':' TERM INT HUP
mode=${RATCHET_SVC_MODE-shell}
cmd=${RATCHET_SVC_CMD-}
cwd=${RATCHET_SVC_CWD-/workspace}
argc=${RATCHET_SVC_ARGC-0}
case "$argc" in ''|*[!0-9]*) argc=0;; esac
args=()
i=0
while [ "$i" -lt "$argc" ]; do
  v=RATCHET_SVC_ARG$i
  args+=("${!v}")
  unset "$v"
  i=$((i+1))
done
unset RATCHET_SVC_MODE RATCHET_SVC_CMD RATCHET_SVC_CWD RATCHET_SVC_ARGC RATCHET_SVC_NAME RATCHET_SVC_RUN RATCHET_SVC_WRAPPER
printf '=== ratchet: service %s starting (run %s) at %s ===\n' "$n" "$run" "$(date -u +%Y-%m-%dT%H:%M:%SZ)" >> "$log" 2>/dev/null
if cd -- "$cwd" 2>>"$log"; then
  if [ "$mode" = argv ]; then
    "${args[@]}" >>"$log" 2>&1 </dev/null
  else
    bash -c "$cmd" >>"$log" 2>&1 </dev/null
  fi
  ec=$?
else
  ec=200
fi
printf '=== ratchet: service %s exited with code %s at %s ===\n' "$n" "$ec" "$(date -u +%Y-%m-%dT%H:%M:%SZ)" >> "$log" 2>/dev/null
printf '%s %s\n' "$run" "$ec" > "$d/$n.exit.$$" && mv -f "$d/$n.exit.$$" "$d/$n.exit"
`

// svcLaunchScript starts the wrapper in its own session and prints its pid
// once the wrapper has recorded it.
const svcLaunchScript = `set -u
n=$RATCHET_SVC_NAME
run=$RATCHET_SVC_RUN
case "$n" in ''|*[!a-z0-9_-]*) echo "invalid service name" >&2; exit 90;; esac
case "$run" in ''|*[!a-f0-9]*) echo "invalid run id" >&2; exit 90;; esac
d=/tmp/ratchet-services
(umask 077; mkdir -p "$d") || exit 91
mkdir -p /workspace/var/log/services || { echo "cannot create /workspace/var/log/services" >&2; exit 92; }
rm -f "$d/$n.run" "$d/$n.exit"
setsid bash -c 'eval "$RATCHET_SVC_WRAPPER"' "ratchet-svc:$n" "$n" "$run" </dev/null >/dev/null 2>&1 &
i=0
while [ "$i" -lt 100 ]; do
  if [ -f "$d/$n.run" ]; then
    read -r r p < "$d/$n.run" || true
    if [ "$r" = "$run" ]; then printf '%s\n' "$p"; exit 0; fi
  fi
  sleep 0.05
  i=$((i+1))
done
echo "service wrapper did not start" >&2
exit 93
`

// svcPollScript prints one line per run file: S NAME RUN PID ALIVE EXIT, and
// copy-truncates the logs of live services that grew past the cap.
const svcPollScript = svcAliveFn + `d=/tmp/ratchet-services
[ -d "$d" ] || exit 0
cap=$RATCHET_SVC_LOGCAP
k=0
for f in "$d"/*.run; do
  [ -f "$f" ] || continue
  k=$((k+1)); [ "$k" -le 64 ] || break
  n=${f##*/}; n=${n%.run}
  case "$n" in ''|*[!a-z0-9_-]*) continue;; esac
  run=; pid=
  read -r run pid < "$f" || true
  case "$run" in ''|*[!a-f0-9]*) continue;; esac
  case "$pid" in ''|*[!0-9]*) continue;; esac
  a=0
  alive "$pid" "$n" "$run" && a=1
  ex=-
  if [ -f "$d/$n.exit" ]; then
    erun=; ecode=
    read -r erun ecode < "$d/$n.exit" || true
    if [ "$erun" = "$run" ]; then
      case "$ecode" in ''|*[!0-9]*) ;; *) ex=$ecode;; esac
    fi
  fi
  printf 'S %s %s %s %s %s\n' "$n" "$run" "$pid" "$a" "$ex"
  if [ "$a" = 1 ]; then
    log=/workspace/var/log/services/$n.log
    sz=$(stat -c %s -- "$log" 2>/dev/null || echo 0)
    case "$sz" in ''|*[!0-9]*) sz=0;; esac
    if [ "$sz" -gt "$cap" ]; then
      cp -f -- "$log" "$log.1" 2>/dev/null
      : > "$log"
    fi
  fi
done
exit 0
`

// svcStopScript sends TERM to the service's process group, waits, then KILL.
const svcStopScript = svcAliveFn + `alive "$RATCHET_SVC_PID" "$RATCHET_SVC_NAME" "$RATCHET_SVC_RUN" || exit 0
p=$RATCHET_SVC_PID
kill -TERM -- "-$p" 2>/dev/null || kill -TERM "$p" 2>/dev/null
i=0
while [ "$i" -lt "$RATCHET_SVC_WAIT" ]; do
  alive "$p" "$RATCHET_SVC_NAME" "$RATCHET_SVC_RUN" || exit 0
  sleep 0.1
  i=$((i+1))
done
kill -KILL -- "-$p" 2>/dev/null || kill -KILL "$p" 2>/dev/null
exit 0
`

const svcReadConfigScript = `f=/workspace/etc/services.toml
[ -e "$f" ] || exit 3
[ -f "$f" ] || { echo "not a regular file" >&2; exit 4; }
exec head -c ` + "65537" + ` -- "$f"
`

const svcTailScript = `f=/workspace/var/log/services/$RATCHET_SVC_NAME.log
case "$RATCHET_SVC_NAME" in ''|*[!a-z0-9_-]*) exit 90;; esac
[ -f "$f" ] || exit 3
tail -n "$RATCHET_SVC_LINES" -- "$f" | tail -c ` + "262144" + `
`

func (r execSvcRuntime) launch(ctx context.Context, cid string, pod model.Pod, s podsvc.Service, run string) (int, error) {
	if !podsvc.ValidName(s.Name) {
		return 0, errors.New("invalid service name")
	}
	env := sortedEnv(pod.Env)
	env = append(env, sortedEnv(s.Env)...)
	env = append(env,
		"RATCHET_SVC_NAME="+s.Name,
		"RATCHET_SVC_RUN="+run,
		"RATCHET_SVC_CWD="+s.Cwd,
		"RATCHET_SVC_WRAPPER="+svcWrapperScript,
	)
	if len(s.Argv) > 0 {
		env = append(env, "RATCHET_SVC_MODE=argv", "RATCHET_SVC_ARGC="+strconv.Itoa(len(s.Argv)))
		for i, a := range s.Argv {
			env = append(env, "RATCHET_SVC_ARG"+strconv.Itoa(i)+"="+a)
		}
	} else {
		env = append(env, "RATCHET_SVC_MODE=shell", "RATCHET_SVC_CMD="+s.Shell)
	}
	out, errOut, code, err := r.exec(ctx, cid, ExecConfig{
		AttachStdout: true,
		AttachStderr: true,
		Env:          env,
		WorkingDir:   "/",
		Cmd:          []string{"bash", "-c", svcLaunchScript},
	})
	if err != nil {
		return 0, err
	}
	if code != 0 {
		return 0, fmt.Errorf("exit %d: %s", code, firstLineOf(errOut))
	}
	pid, perr := strconv.Atoi(strings.TrimSpace(out))
	if perr != nil || pid <= 1 {
		return 0, errors.New("launcher returned no pid")
	}
	return pid, nil
}

func (r execSvcRuntime) poll(ctx context.Context, cid string) ([]svcObs, error) {
	out, _, code, err := r.exec(ctx, cid, ExecConfig{
		AttachStdout: true,
		AttachStderr: true,
		Env:          []string{"RATCHET_SVC_LOGCAP=" + strconv.Itoa(svcLogCapBytes)},
		WorkingDir:   "/",
		Cmd:          []string{"bash", "-c", svcPollScript},
	})
	if err != nil {
		return nil, err
	}
	if code != 0 {
		return nil, fmt.Errorf("poll exit %d", code)
	}
	return parseSvcPoll(out), nil
}

// parseSvcPoll parses the poll script's output, which comes from a container
// and is untrusted: malformed lines are skipped.
func parseSvcPoll(out string) []svcObs {
	var obs []svcObs
	seen := map[string]bool{}
	for _, line := range strings.Split(out, "\n") {
		f := strings.Fields(line)
		if len(f) != 6 || f[0] != "S" || !podsvc.ValidName(f[1]) || seen[f[1]] {
			continue
		}
		if len(f[2]) == 0 || len(f[2]) > 32 || strings.Trim(f[2], "0123456789abcdef") != "" {
			continue
		}
		pid, err := strconv.Atoi(f[3])
		if err != nil || pid <= 1 {
			continue
		}
		o := svcObs{name: f[1], run: f[2], pid: pid, alive: f[4] == "1"}
		if f[5] != "-" {
			c, err := strconv.Atoi(f[5])
			if err != nil || c < 0 || c > 255 {
				continue
			}
			o.exit = &c
		}
		seen[o.name] = true
		obs = append(obs, o)
		if len(obs) >= 64 {
			break
		}
	}
	return obs
}

func (r execSvcRuntime) stop(ctx context.Context, cid, name, run string, pid int) error {
	_, errOut, code, err := r.exec(ctx, cid, ExecConfig{
		AttachStdout: true,
		AttachStderr: true,
		Env: []string{
			"RATCHET_SVC_NAME=" + name,
			"RATCHET_SVC_RUN=" + run,
			"RATCHET_SVC_PID=" + strconv.Itoa(pid),
			"RATCHET_SVC_WAIT=" + strconv.Itoa(int(svcStopGrace/(100*time.Millisecond))),
		},
		WorkingDir: "/",
		Cmd:        []string{"bash", "-c", svcStopScript},
	})
	if err != nil {
		return err
	}
	if code != 0 {
		return fmt.Errorf("exit %d: %s", code, firstLineOf(errOut))
	}
	return nil
}

func (r execSvcRuntime) readConfig(ctx context.Context, cid string) ([]byte, bool, error) {
	out, errOut, code, err := r.exec(ctx, cid, ExecConfig{
		AttachStdout: true,
		AttachStderr: true,
		WorkingDir:   "/",
		Cmd:          []string{"bash", "-c", svcReadConfigScript},
	})
	if err != nil {
		return nil, false, err
	}
	switch code {
	case 0:
		return []byte(out), true, nil
	case 3:
		return nil, false, nil
	default:
		return nil, false, fmt.Errorf("%s", firstLineOf(errOut))
	}
}

func (r execSvcRuntime) tail(ctx context.Context, cid, name string, lines int) (string, error) {
	out, _, code, err := r.exec(ctx, cid, ExecConfig{
		AttachStdout: true,
		AttachStderr: true,
		Env:          []string{"RATCHET_SVC_NAME=" + name, "RATCHET_SVC_LINES=" + strconv.Itoa(lines)},
		WorkingDir:   "/",
		Cmd:          []string{"bash", "-c", svcTailScript},
	})
	if err != nil {
		return "", err
	}
	if code == 3 {
		return "", nil
	}
	if code != 0 {
		return "", fmt.Errorf("could not read the log of %s", name)
	}
	return strings.ToValidUTF8(out, "\uFFFD"), nil
}

// ---------------------------------------------------------------------------
// SandboxManager wiring.

func (m *SandboxManager) services() *serviceSupervisor {
	m.svcOnce.Do(func() {
		sv := newServiceSupervisor(execSvcRuntime{exec: func(ctx context.Context, cid string, cfg ExecConfig) (string, string, int, error) {
			return m.execInContainer(ctx, cid, cfg, false)
		}})
		sv.running = m.resolveRunningContainerID
		sv.ensure = func(ctx context.Context, pod model.Pod) (string, error) {
			ps := m.getPodState(podKey(pod))
			ps.mu.Lock()
			defer ps.mu.Unlock()
			ps.pod = pod
			return m.ensureLocked(ctx, ps, pod)
		}
		sv.locked = func(pod model.Pod) bool {
			locked, _ := m.podLockState(pod)
			return locked
		}
		sv.notify = func(ev podsvc.Event) {
			m.svcCbMu.RLock()
			cb := m.svcCb
			m.svcCbMu.RUnlock()
			if cb != nil {
				cb(ev)
			}
		}
		m.svc = sv
	})
	return m.svc
}

// SetServicesCallback registers the receiver of pod_services events, sent when
// a service's live state changes.
func (m *SandboxManager) SetServicesCallback(fn func(podsvc.Event)) {
	m.svcCbMu.Lock()
	m.svcCb = fn
	m.svcCbMu.Unlock()
}

// PodServices reports a Pod's declared services and views and their live
// state. It never boots the Pod; for a sleeping Pod it returns the last file
// read since Ratchet started (none for an encrypted Pod), all stopped.
func (m *SandboxManager) PodServices(ctx context.Context, pod model.Pod) (podsvc.Status, error) {
	return m.services().Status(ctx, pod)
}

// ReloadPodServices re-reads /workspace/etc/services.toml and applies it,
// booting the Pod if it is asleep.
func (m *SandboxManager) ReloadPodServices(ctx context.Context, pod model.Pod) (podsvc.Status, error) {
	return m.services().Reload(ctx, pod)
}

// PodServiceAction starts, stops or restarts one service. start and restart
// boot the Pod; stop never does.
func (m *SandboxManager) PodServiceAction(ctx context.Context, pod model.Pod, name, action string) (podsvc.Status, error) {
	return m.services().Action(ctx, pod, name, action)
}

// PodServiceLogs returns the last lines of a service's log. It never boots
// the Pod (ErrPodNotRunning while it sleeps).
func (m *SandboxManager) PodServiceLogs(ctx context.Context, pod model.Pod, name string, lines int) (string, error) {
	return m.services().Logs(ctx, pod, name, lines)
}

// servicesLoop supervises every Pod's services once a second, apart from the
// reaper loop so slow execs never delay reaping or exit notices.
func (m *SandboxManager) servicesLoop(ctx context.Context) {
	t := time.NewTicker(time.Second)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			m.servicesPass(ctx)
		}
	}
}

func (m *SandboxManager) servicesPass(ctx context.Context) {
	sv := m.services()
	m.mu.Lock()
	states := make([]*podState, 0, len(m.pods))
	for _, ps := range m.pods {
		states = append(states, ps)
	}
	m.mu.Unlock()
	for _, ps := range states {
		// A Pod busy booting (or building) is skipped this round.
		if !ps.mu.TryLock() {
			continue
		}
		pod, cid := ps.pod, ps.containerID
		ps.mu.Unlock()
		if podKey(pod) == "" {
			continue
		}
		if cid == "" && !sv.known(pod) {
			continue
		}
		tctx, cancel := context.WithTimeout(ctx, 30*time.Second)
		sv.tick(tctx, pod, cid)
		cancel()
	}
}

func (sv *serviceSupervisor) known(pod model.Pod) bool {
	sv.mu.Lock()
	p, ok := sv.pods[podKey(pod)]
	sv.mu.Unlock()
	if !ok {
		return false
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.cid != ""
}
