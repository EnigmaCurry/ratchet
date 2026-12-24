package sandbox

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"unicode"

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
// Liveness: each launch has a random run id, which is also in the wrapper's
// command line, and the control plane records the wrapper's pid and its start
// time (field 22 of /proc/<pid>/stat) at launch. A run is alive only while
// that exact process (same pid and start time) exists with that command line,
// so a forged process or a reused pid never counts as the run, and nothing the
// Pod writes can make a live run look dead. The wrapper writes
// "<run id> <exit code>" to /tmp/ratchet-services/<name>.exit, believed only
// for the run it names. After a Ratchet restart (nothing recorded in memory)
// live runs are found by scanning /proc for the command line; that adoption
// is the one step a process forged by the Pod can mislead.
//
// Locks: serviceSupervisor.mu (the map), bootMu and flightMu are leaves.
// podServices.mu is held while running execs in that Pod (requests wait for
// it under their own context); ps.mu is never taken while holding it
// (container ids are looked up first), and podServices.mu is never taken
// while holding ps.mu (the boot hook only records the boot).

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
	svcMaxPollBackoff  = time.Minute
)

// ErrServiceNotFound is returned for a name the services file does not declare.
var ErrServiceNotFound = errors.New("service not found")

// svcObs is one service run, as tracked or as observed in the container.
type svcObs struct {
	name  string
	run   string
	pid   int
	start uint64 // the wrapper's start time in clock ticks (/proc/<pid>/stat)
	alive bool
	exit  *int
}

// svcPollQuery says what one poll looks at: the tracked runs (checked by pid,
// start time and command line), the names whose exit files to read, and
// whether to scan /proc for wrappers to adopt (only after a Ratchet restart).
type svcPollQuery struct {
	track []svcObs
	names []string
	scan  bool
}

// svcRuntime is what the supervisor does inside a container. The exec-based
// implementation is below; tests use a fake.
type svcRuntime interface {
	launch(ctx context.Context, cid string, pod model.Pod, s podsvc.Service, run string) (pid int, start uint64, err error)
	poll(ctx context.Context, cid string, q svcPollQuery) ([]svcObs, error)
	// stop ends a run (TERM, then KILL) if its wrapper is still that exact
	// process, and kills what is left of its session once it is gone.
	stop(ctx context.Context, cid string, run svcObs) error
	readConfig(ctx context.Context, cid string) (data []byte, found bool, err error)
	tail(ctx context.Context, cid, name string, lines int) (string, error)
	// reap kills what is left of a run's session after its wrapper is gone.
	reap(ctx context.Context, cid string, run svcObs) error
}

type svcState struct {
	spec      podsvc.Service
	orphan    bool
	state     string
	run       string
	pid       int
	start     uint64
	startedAt *time.Time
	exitedAt  *time.Time
	lastExit  *int
	restarts  int
	quick     int
	next      time.Time
	stopping  bool
	msg       string
	// approved is the definition the owner approved for this service on the
	// card of a pod_services call, which pins no file. In mode "all" a restart
	// needs spec to equal this, given in the same time of that mode, or the
	// pinned file's (mayRestartLocked).
	approved *approvedDef
	// held: the last Pod start did not start it, because the file was not
	// approved; msg says so.
	held bool
}

func (s *svcState) live() bool {
	return s.state == podsvc.StateRunning || s.state == podsvc.StateStarting || s.state == podsvc.StateBackoff
}

// hasProcess is live without the restart delay (backoff): no process of the old
// definition is left there, and a start launches one at once.
func (s *svcState) hasProcess() bool {
	return s.state == podsvc.StateRunning || s.state == podsvc.StateStarting
}

// dropHeld ends held with the container whose start it was about. The message
// goes too: noteHeld keeps only those of held services up to date.
func (s *svcState) dropHeld() {
	if s.held {
		s.held, s.msg = false, "pod container stopped"
	}
}

// approvedDef is a definition that a card approved, and the podServices.modeGen
// of that time (approvalGen): it counts only until the mode changes.
type approvedDef struct {
	def podsvc.Service
	gen int64
}

// autostarts reports whether the autostart now due starts s.
func (p *podServices) autostarts(s podsvc.Service) bool {
	return s.Autostart && !(p.importBoot && p.ran[s.Name])
}

func (p *podServices) noteRan(name string) {
	if p.ran == nil {
		p.ran = map[string]bool{}
	}
	p.ran[name] = true
}

// podLock is a mutex a request can wait for under its context.
type podLock chan struct{}

func newPodLock() podLock { return make(podLock, 1) }

func (l podLock) Lock() { l <- struct{}{} }

func (l podLock) LockCtx(ctx context.Context) error {
	if l.TryLock() {
		return nil
	}
	select {
	case l <- struct{}{}:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

func (l podLock) TryLock() bool {
	select {
	case l <- struct{}{}:
		return true
	default:
		return false
	}
}

func (l podLock) Unlock() { <-l }

type podServices struct {
	mu podLock
	// modeGen is a new number of serviceSupervisor.modeGens at each change from and
	// to mode "all". Not under mu, which can
	// be busy for long: an approval must end with the mode whatever happens.
	modeGen atomic.Int64
	// modeAt is when that was last, in Unix nanoseconds, or serviceSupervisor.since.
	modeAt atomic.Int64
	pod    model.Pod
	cid    string // container the run states belong to ("" = none)

	reconciled bool

	cfgKnown    bool
	cfg         podsvc.Config
	cfgFound    bool
	cfgErr      string
	cfgLoadedAt *time.Time

	svcs      map[string]*svcState
	lastPoll  time.Time
	pollFails int
	bootFails int
	bootNext  time.Time
	lastSent  string
	// ran has the services started in container cid. importBoot: the autostart
	// now due follows an import into a container that has had its own, so it
	// leaves those alone: one that is not running was stopped by hand or ended.
	ran        map[string]bool
	importBoot bool

	// live is the live part last worked out for the Pod (every eventLocked
	// call, sent or not) and the container it belongs to, read without the
	// Pod's lock by CachedPodServices so the Pod list never waits on a tick
	// or runs an exec.
	live atomic.Pointer[liveSnap]
}

// liveSnap is a podServices' cached live part (podsvc.Event) and the
// container id ("" = none) its states belong to.
type liveSnap struct {
	cid string
	ev  podsvc.Event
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
	// gate returns the start-up approval gate (nil: none; bootgate.go).
	gate func() BootGate

	mu   sync.Mutex
	pods map[string]*podServices
	// since is when Ratchet started or last forgot a Pod, in Unix nanoseconds: the
	// mode of a Pod not in pods may have changed until then. Under mu.
	since int64
	// modeGens is the last podServices.modeGen given out: none comes twice, also
	// not for a Pod that was forgotten.
	modeGens atomic.Int64

	bootMu  sync.Mutex
	pending map[string]string // pod key -> container id booted, not yet autostarted
	// again is the pending container when its autostart ran once already
	// (noteImported); holds counts the imports that keep a boot pending.
	again map[string]string
	holds map[string]int

	flightMu sync.Mutex
	inflight map[string]bool // pod key -> a tick is running
}

func newServiceSupervisor(rt svcRuntime) *serviceSupervisor {
	return &serviceSupervisor{
		rt:       rt,
		now:      time.Now,
		pods:     map[string]*podServices{},
		since:    time.Now().UnixNano(),
		pending:  map[string]string{},
		inflight: map[string]bool{},
	}
}

func (sv *serviceSupervisor) get(pod model.Pod) *podServices {
	sv.mu.Lock()
	defer sv.mu.Unlock()
	k := podKey(pod)
	p, ok := sv.pods[k]
	if !ok {
		p = &podServices{mu: newPodLock(), svcs: map[string]*svcState{}}
		p.modeAt.Store(sv.since)
		p.modeGen.Store(sv.modeGens.Add(1))
		sv.pods[k] = p
	}
	return p
}

func (sv *serviceSupervisor) forget(pod model.Pod) {
	k := podKey(pod)
	sv.mu.Lock()
	delete(sv.pods, k)
	sv.since = max(sv.since, sv.now().UnixNano())
	sv.mu.Unlock()
	sv.bootMu.Lock()
	delete(sv.pending, k)
	delete(sv.again, k)
	sv.bootMu.Unlock()
}

// noteBoot records that cid was freshly booted (bootstrap.sh done). The next
// supervision tick for the Pod, which runs under the manager's own context,
// starts the autostart services. Safe to call while holding ps.mu.
func (sv *serviceSupervisor) noteBoot(pod model.Pod, cid string) {
	sv.bootMu.Lock()
	sv.pending[podKey(pod)] = cid
	sv.bootMu.Unlock()
}

// holdBoot keeps the Pod's autostart pending until release: during an import the
// container can run while its services file is not there yet, or only in part.
func (sv *serviceSupervisor) holdBoot(pod model.Pod) (release func()) {
	k := podKey(pod)
	sv.bootMu.Lock()
	defer sv.bootMu.Unlock()
	if sv.holds == nil {
		sv.holds = map[string]int{}
	}
	sv.holds[k]++
	return func() {
		sv.bootMu.Lock()
		defer sv.bootMu.Unlock()
		if sv.holds[k]--; sv.holds[k] <= 0 {
			delete(sv.holds, k)
		}
	}
}

func (sv *serviceSupervisor) bootHeld(pod model.Pod) bool {
	sv.bootMu.Lock()
	defer sv.bootMu.Unlock()
	return sv.holds[podKey(pod)] > 0
}

// noteImported queues cid's autostart for the services file an import has just
// restored, also when the container ran before and has autostarted already: then
// only the services that never ran in it are started.
func (sv *serviceSupervisor) noteImported(pod model.Pod, cid string) {
	k := podKey(pod)
	sv.bootMu.Lock()
	defer sv.bootMu.Unlock()
	if sv.pending[k] == cid {
		return
	}
	if sv.again == nil {
		sv.again = map[string]string{}
	}
	sv.pending[k], sv.again[k] = cid, cid
}

// ranBefore reports whether the pending boot of cid is noteImported's.
func (sv *serviceSupervisor) ranBefore(pod model.Pod, cid string) bool {
	sv.bootMu.Lock()
	defer sv.bootMu.Unlock()
	k := podKey(pod)
	return cid != "" && sv.again[k] == cid
}

// bootNow runs one supervision step that may consume a pending boot. Only
// the supervision loop (and tests) call it: request handlers never run the
// autostart under a request's context.
func (sv *serviceSupervisor) bootNow(ctx context.Context, pod model.Pod, cid string) {
	sv.tick(ctx, pod, cid)
}

func (sv *serviceSupervisor) pendingFor(pod model.Pod, cid string) bool {
	sv.bootMu.Lock()
	defer sv.bootMu.Unlock()
	return cid != "" && sv.pending[podKey(pod)] == cid
}

func (sv *serviceSupervisor) takeBoot(pod model.Pod, cid string) bool {
	sv.bootMu.Lock()
	defer sv.bootMu.Unlock()
	k := podKey(pod)
	if sv.pending[k] == cid && cid != "" {
		delete(sv.pending, k)
		delete(sv.again, k)
		return true
	}
	return false
}

// syncLocked brings p in line with the container now running (cid, or ""):
// a new container resets every service to stopped; a freshly booted one gets
// its autostart services (only when allowBoot: the supervision loop); one
// found already running (Ratchet restarted) is reconciled from /proc without
// starting anything.
func (sv *serviceSupervisor) syncLocked(ctx context.Context, p *podServices, cid string, allowBoot bool) {
	if p.cid != cid {
		for _, s := range p.svcs {
			if s.state != podsvc.StateStopped {
				s.state = podsvc.StateStopped
				s.msg = "pod container stopped"
			}
			s.pid, s.start = 0, 0
			s.run = ""
			s.stopping = false
			s.dropHeld()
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
		p.pollFails = 0
		p.bootFails = 0
		p.bootNext = time.Time{}
		p.ran, p.importBoot = nil, false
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
	if sv.pendingFor(p.pod, cid) {
		if !allowBoot || sv.bootHeld(p.pod) || sv.now().Before(p.bootNext) {
			return // the supervision loop runs the boot
		}
		if sv.ranBefore(p.pod, cid) {
			p.bootFails, p.importBoot = 0, true
			if !p.reconciled {
				// Ratchet restarted just before the import: find what runs, so as
				// not to start it twice.
				if sv.reconcileLocked(ctx, p); !p.reconciled {
					p.bootNext = sv.now().Add(svcBackoffBase)
					return
				}
			}
		}
		sv.takeBoot(p.pod, cid)
		p.reconciled = true
		file, err := sv.loadBootFileLocked(ctx, p)
		start := false
		if err == nil || isParseError(err) {
			start, err = sv.mayAutostartLocked(ctx, p, file)
		}
		if err != nil {
			// The file could not be read (exec failed or timed out), or not
			// checked for approval: try the boot again with backoff rather
			// than never starting anything.
			p.bootFails++
			if p.bootFails < svcMaxQuickFails {
				p.bootNext = sv.now().Add(backoffFor(p.bootFails))
				sv.noteBoot(p.pod, cid)
			} else {
				log.Printf("ratchet [WARN] pod %s: autostart services not started, gave up after %d attempts: %v", p.pod.Slug, p.bootFails, err)
				p.importBoot = false
			}
			return
		}
		p.bootFails = 0
		if p.cfgErr == "" && start {
			for _, s := range p.cfg.Services {
				if p.autostarts(s) {
					_ = sv.startLocked(ctx, p, s.Name, false)
				}
			}
		}
		p.importBoot = p.importBoot && !start // held: for startApproved
		return
	}
	if !p.reconciled && sv.pollDue(p) {
		sv.reconcileLocked(ctx, p)
	}
}

func isParseError(err error) bool {
	var pe *podsvc.ParseError
	return errors.As(err, &pe)
}

// backoffFor returns the delay before retry n (1-based): 1, 2, 4, ... capped.
func backoffFor(n int) time.Duration {
	d := svcBackoffBase << max(n-1, 0)
	if d > svcBackoffMax || d <= 0 {
		d = svcBackoffMax
	}
	return d
}

// pollDue reports whether the container may be polled now: every
// svcPollEvery, backing off while polls fail so a broken Pod costs little.
func (sv *serviceSupervisor) pollDue(p *podServices) bool {
	if p.lastPoll.IsZero() {
		return true
	}
	every := svcPollEvery
	if p.pollFails > 0 {
		every = svcPollEvery << min(p.pollFails, 5)
		if every > svcMaxPollBackoff {
			every = svcMaxPollBackoff
		}
	}
	return !sv.now().Before(p.lastPoll.Add(every))
}

func (sv *serviceSupervisor) pollFailed(p *podServices) {
	p.lastPoll = sv.now()
	p.pollFails++
}

// reconcileLocked adopts runs still alive in a container Ratchet did not just
// boot (after a Ratchet restart), found from /proc. It starts nothing.
func (sv *serviceSupervisor) reconcileLocked(ctx context.Context, p *podServices) {
	// Read the file first: its names come first in the scan and name the
	// exit files to read.
	_ = sv.loadConfigLocked(ctx, p)
	obs, err := sv.rt.poll(ctx, p.cid, svcPollQuery{names: sortedSvcNames(p), scan: true})
	if err != nil {
		sv.pollFailed(p)
		return
	}
	p.reconciled = true
	p.lastPoll = sv.now()
	p.pollFails = 0
	now := sv.now()
	adopted := map[string]bool{}
	for _, o := range obs {
		if !podsvc.ValidName(o.name) {
			continue
		}
		if o.alive || o.exit != nil {
			p.noteRan(o.name)
		}
		if !o.alive || adopted[o.name] {
			continue
		}
		adopted[o.name] = true
		s := p.svcs[o.name]
		if s == nil {
			s = &svcState{spec: podsvc.Service{Name: o.name, Restart: podsvc.RestartNo}, orphan: true, state: podsvc.StateStopped}
			p.svcs[o.name] = s
		}
		s.state = podsvc.StateRunning
		s.run, s.pid, s.start = o.run, o.pid, o.start
		t := now
		s.startedAt = &t
		s.msg = "adopted after a Ratchet restart"
	}
	for _, o := range obs {
		if o.alive || o.exit == nil || adopted[o.name] {
			continue
		}
		// An exit file is the Pod's to write: it only labels a declared,
		// stopped service, and never starts or stops anything.
		if s := p.svcs[o.name]; s != nil && !s.orphan && s.state == podsvc.StateStopped {
			s.state = podsvc.StateExited
			s.lastExit = o.exit
			s.msg = "exited before Ratchet restarted"
		}
	}
	sv.noteHeldAgainLocked(ctx, p)
}

// loadConfigLocked reads and parses the services file. On a parse error the
// previous good definitions are kept for services that are running, but the
// error is reported and nothing new is started from the file.
func (sv *serviceSupervisor) loadConfigLocked(ctx context.Context, p *podServices) error {
	_, err := sv.loadBootFileLocked(ctx, p)
	return err
}

// loadBootFileLocked is loadConfigLocked that also returns the file, as read
// and parsed, for the start-up approval gate.
func (sv *serviceSupervisor) loadBootFileLocked(ctx context.Context, p *podServices) (model.BootFile, error) {
	none := servicesBootFile(nil, false, podsvc.Config{}, false)
	data, found, err := sv.rt.readConfig(ctx, p.cid)
	if err != nil {
		p.cfgErr = "could not read " + podsvc.ConfigPath + ": " + err.Error()
		return none, errors.New(p.cfgErr)
	}
	now := sv.now()
	p.cfgLoadedAt = &now
	p.cfgKnown = true
	p.cfgFound = found
	if !found {
		p.cfgErr = ""
		p.cfg = podsvc.Config{Services: []podsvc.Service{}, Views: []podsvc.View{}}
		sv.applyDefsLocked(p)
		return none, nil
	}
	cfg, perr := podsvc.ParseContext(ctx, data)
	if perr != nil {
		p.cfgErr = perr.Error()
		return none, perr
	}
	p.cfgErr = ""
	p.cfg = cfg
	sv.applyDefsLocked(p)
	return servicesBootFile(data, true, cfg, true), nil
}

// applyDefsLocked makes p.svcs hold an entry for every declared service and
// refreshes the definition of services without a process (one that runs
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
		if !st.hasProcess() {
			st.spec = s
		}
	}
	for n, st := range p.svcs {
		if _, ok := p.cfg.Service(n); !ok && !st.hasProcess() && !st.orphan {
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
// the quick-failure count (a user or bot asked for it). A launch that fails
// (the exec itself, not the service) is retried with backoff like a quick
// failure, so a transient error does not leave an autostart service failed.
func (sv *serviceSupervisor) startLocked(ctx context.Context, p *podServices, name string, explicit bool) error {
	s := p.svcs[name]
	if s == nil || s.orphan {
		return fmt.Errorf("%w: %q is not declared in %s", ErrServiceNotFound, name, podsvc.ConfigPath)
	}
	if s.hasProcess() {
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
	s.held = false
	s.msg = ""
	p.noteRan(name)
	pid, start, err := sv.rt.launch(ctx, p.cid, p.pod, s.spec, run)
	if err != nil {
		now := sv.now()
		s.run, s.pid, s.start = "", 0, 0
		s.quick++
		reason := "launch failed: " + cleanMsg(err.Error())
		if s.quick >= svcMaxQuickFails {
			s.state = podsvc.StateFailed
			s.msg = reason + fmt.Sprintf("; gave up after %d attempts", s.quick)
		} else {
			d := backoffFor(s.quick)
			s.state = podsvc.StateBackoff
			s.next = now.Add(d)
			s.msg = reason + fmt.Sprintf("; retrying in %s", d)
		}
		return fmt.Errorf("start %s: %s", name, reason)
	}
	now := sv.now()
	s.state = podsvc.StateRunning
	s.run, s.pid, s.start = run, pid, start
	s.startedAt = &now
	s.exitedAt = nil
	s.next = time.Time{}
	return nil
}

// startAsLocked is startLocked, by request, with a definition that was checked:
// whatever state the service is in, only def can be launched.
func (sv *serviceSupervisor) startAsLocked(ctx context.Context, p *podServices, def podsvc.Service) error {
	s := p.svcs[def.Name]
	if s == nil { // new, or an orphan that a stop has just removed
		s = &svcState{state: podsvc.StateStopped}
		p.svcs[def.Name] = s
	}
	if !s.hasProcess() {
		s.spec, s.orphan = def, false
	}
	return sv.startLocked(ctx, p, def.Name, true)
}

// stopLocked ends a service (TERM to its session, KILL after a grace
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
		if err := sv.rt.stop(ctx, p.cid, svcObs{name: name, run: s.run, pid: s.pid, start: s.start}); err != nil {
			s.stopping = false
			return fmt.Errorf("stop %s: %v", name, cleanMsg(err.Error()))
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
	s.run, s.pid, s.start = "", 0, 0
	return nil
}

// pollLocked checks the tracked runs (by pid, start time and command line)
// and reads the exit files, and applies exits.
func (sv *serviceSupervisor) pollLocked(ctx context.Context, p *podServices) {
	if p.cid == "" {
		return
	}
	q := svcPollQuery{names: sortedSvcNames(p)}
	for _, name := range q.names {
		if s := p.svcs[name]; s.state == podsvc.StateRunning && s.run != "" {
			q.track = append(q.track, svcObs{name: name, run: s.run, pid: s.pid, start: s.start})
		}
	}
	obs, err := sv.rt.poll(ctx, p.cid, q)
	if err != nil {
		sv.pollFailed(p)
		return
	}
	p.lastPoll = sv.now()
	p.pollFails = 0
	type key struct {
		name, run string
		pid       int
		start     uint64
	}
	alive := map[key]bool{}
	exits := map[string]*int{} // "name run" -> code
	for _, o := range obs {
		if o.alive {
			alive[key{o.name, o.run, o.pid, o.start}] = true
		} else if o.exit != nil {
			exits[o.name+" "+o.run] = o.exit
		}
	}
	for _, t := range q.track {
		s := p.svcs[t.name]
		if alive[key{t.name, t.run, t.pid, t.start}] {
			continue
		}
		// The wrapper is gone: end whatever it left in its session (children
		// that outlived it would hold the port or pile up across restarts).
		if s.pid > 1 {
			_ = sv.rt.reap(ctx, p.cid, t)
		}
		sv.exitedLocked(p, s, exits[t.name+" "+t.run])
	}
}

func (sv *serviceSupervisor) exitedLocked(p *podServices, s *svcState, code *int) {
	now := sv.now()
	s.exitedAt = &now
	s.lastExit = code
	s.run, s.pid, s.start = "", 0, 0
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
	desc := "was killed"
	if code != nil {
		desc = fmt.Sprintf("exited with code %d", *code)
	}
	switch {
	case !restart:
		s.state = podsvc.StateExited
		s.msg = desc
	case s.quick >= svcMaxQuickFails:
		s.state = podsvc.StateFailed
		s.msg = fmt.Sprintf("%s; gave up after %d quick failures in a row (see %s)", desc, s.quick, podsvc.LogPathFor(s.spec.Name))
	default:
		d := backoffFor(s.quick)
		s.state = podsvc.StateBackoff
		s.next = now.Add(d)
		s.msg = fmt.Sprintf("%s; restarting in %s", desc, d)
	}
}

// tick is the periodic supervision step for one Pod: follow the container,
// run a pending boot's autostart, poll live services, and restart those whose
// backoff is over. Only the supervision loop calls it, under the manager's
// context.
func (sv *serviceSupervisor) tick(ctx context.Context, pod model.Pod, cid string) {
	p := sv.get(pod)
	p.mu.Lock()
	if pod.ID != "" || pod.Slug != "" {
		p.pod = pod
	}
	sv.syncLocked(ctx, p, cid, true)
	if p.cid != "" && p.reconciled {
		anyLive := false
		for _, s := range p.svcs {
			if s.state == podsvc.StateRunning {
				anyLive = true
			}
		}
		if anyLive && sv.pollDue(p) {
			sv.pollLocked(ctx, p)
		}
		now := sv.now()
		for _, n := range sortedSvcNames(p) {
			s := p.svcs[n]
			if s.state == podsvc.StateBackoff && !now.Before(s.next) {
				if !sv.mayRestartLocked(ctx, p, s) {
					continue
				}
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
	ev := podsvc.Event{PodID: p.pod.ID, ContainerRunning: p.cid != "", ConfigKnown: p.cfgKnown, ConfigInvalid: p.cfgErr != "",
		Services: []podsvc.LiveService{}, Views: []podsvc.LiveView{}}
	if p.cfgKnown && p.cfgErr == "" {
		ev.Views = podsvc.LiveViews(p.cfg.Views)
	}
	for _, n := range sortedSvcNames(p) {
		s := p.svcs[n]
		ev.Services = append(ev.Services, podsvc.LiveService{Name: n, State: s.state})
	}
	p.live.Store(&liveSnap{cid: p.cid, ev: ev})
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
	if err := p.mu.LockCtx(ctx); err != nil {
		return podsvc.Status{}, err
	}
	p.pod = pod
	sv.syncLocked(ctx, p, cid, false)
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
	if err := p.mu.LockCtx(ctx); err != nil {
		return podsvc.Status{}, err
	}
	p.pod = pod
	sv.syncLocked(ctx, p, cid, false)
	gated, cfg, found, rerr := sv.checkManualLocked(ctx, p, false)
	switch {
	case rerr != nil:
	case gated:
		rerr = sv.applyConfigLocked(ctx, p, cfg, found)
	default:
		rerr = sv.reloadLocked(ctx, p)
	}
	st := sv.statusLocked(p)
	ev := sv.eventLocked(p)
	p.mu.Unlock()
	sv.send(ev)
	return st, rerr
}

// ReloadWithConfig applies a pre-verified podsvc.Config (parsed and approved
// by the control plane) directly without re-reading /workspace/etc/services.toml
// inside the Pod container, closing the post-verify TOCTOU window in mode "all".
func (sv *serviceSupervisor) ReloadWithConfig(ctx context.Context, pod model.Pod, cfg podsvc.Config) (podsvc.Status, error) {
	if sv.locked(pod) {
		return podsvc.Status{}, model.ErrPodLocked
	}
	gen := sv.approvalGen(ctx, pod)
	cid, err := sv.ensure(ctx, pod)
	if err != nil {
		return podsvc.Status{}, err
	}
	p := sv.get(pod)
	if err := p.mu.LockCtx(ctx); err != nil {
		return podsvc.Status{}, err
	}
	p.pod = pod
	sv.syncWithVerifiedConfigLocked(ctx, p, cid, cfg)
	rerr := sv.applyConfigLocked(ctx, p, cfg, true)
	sv.noteApprovedLocked(p, gen, cfg.Services...)
	st := sv.statusLocked(p)
	ev := sv.eventLocked(p)
	p.mu.Unlock()
	sv.send(ev)
	return st, rerr
}

// syncWithVerifiedConfigLocked synchronizes container state and adopts live
// processes using the already-verified cfg WITHOUT calling sv.rt.readConfig.
func (sv *serviceSupervisor) syncWithVerifiedConfigLocked(ctx context.Context, p *podServices, cid string, cfg podsvc.Config) {
	if p.cid != cid {
		for _, s := range p.svcs {
			if s.live() {
				s.state = podsvc.StateStopped
				s.msg = "pod container stopped"
			}
			s.pid, s.start = 0, 0
			s.run = ""
			s.stopping = false
			s.dropHeld()
			s.restarts, s.quick = 0, 0
			s.next = time.Time{}
		}
		for n, s := range p.svcs {
			if s.orphan {
				delete(p.svcs, n)
			}
		}
		p.cid = cid
		p.reconciled = false
		p.lastPoll = time.Time{}
		p.pollFails = 0
		p.bootFails = 0
		p.bootNext = time.Time{}
		p.ran, p.importBoot = nil, false
	}
	if cid == "" {
		return
	}
	if sv.pendingFor(p.pod, cid) {
		sv.takeBoot(p.pod, cid)
		p.reconciled = true
	}
	if !p.reconciled {
		// Scan live processes using the verified cfg's service names WITHOUT
		// reading /workspace/etc/services.toml and WITHOUT pre-populating p.svcs
		// (so applyConfigLocked still recognizes newly declared autostart services).
		seen := map[string]bool{}
		var names []string
		for _, n := range sortedSvcNames(p) {
			if !seen[n] {
				seen[n] = true
				names = append(names, n)
			}
		}
		for _, s := range cfg.Services {
			if !seen[s.Name] {
				seen[s.Name] = true
				names = append(names, s.Name)
			}
		}
		obs, err := sv.rt.poll(ctx, p.cid, svcPollQuery{names: names, scan: true})
		if err == nil {
			now := sv.now()
			p.reconciled = true
			p.lastPoll = now
			p.pollFails = 0
			adopted := map[string]bool{}
			for _, o := range obs {
				if !podsvc.ValidName(o.name) || !o.alive || adopted[o.name] {
					continue
				}
				adopted[o.name] = true
				p.noteRan(o.name)
				// Never the definition an entry already has: it can come from
				// a file read before this one.
				spec, declared := cfg.Service(o.name)
				if !declared {
					spec = podsvc.Service{Name: o.name, Restart: podsvc.RestartNo}
				}
				s := &svcState{spec: spec, orphan: !declared, state: podsvc.StateStopped}
				p.svcs[o.name] = s
				s.state = podsvc.StateRunning
				s.run, s.pid, s.start = o.run, o.pid, o.start
				t := now
				s.startedAt = &t
				s.msg = "adopted after a Ratchet restart"
			}
		}
	}
}

// readConfigLocked reads and parses the file for a reload or action. It only
// notes errors; the caller applies the config.
func (sv *serviceSupervisor) readConfigLocked(ctx context.Context, p *podServices) (cfg podsvc.Config, data []byte, found bool, err error) {
	cfg = podsvc.Config{Services: []podsvc.Service{}, Views: []podsvc.View{}}
	data, found, err = sv.rt.readConfig(ctx, p.cid)
	if err != nil {
		p.cfgErr = "could not read " + podsvc.ConfigPath + ": " + err.Error()
		return cfg, nil, false, errors.New(p.cfgErr)
	}
	if found {
		c, perr := podsvc.ParseContext(ctx, data)
		if perr != nil {
			now := sv.now()
			p.cfgKnown, p.cfgFound, p.cfgErr, p.cfgLoadedAt = true, true, perr.Error(), &now
			return cfg, nil, true, perr
		}
		cfg = c
	}
	return cfg, data, found, nil
}

func (sv *serviceSupervisor) reloadLocked(ctx context.Context, p *podServices) error {
	cfg, _, found, err := sv.readConfigLocked(ctx, p)
	if err != nil {
		return err
	}
	return sv.applyConfigLocked(ctx, p, cfg, found)
}

func (sv *serviceSupervisor) applyConfigLocked(ctx context.Context, p *podServices, cfg podsvc.Config, found bool) error {
	old := map[string]podsvc.Service{}
	for n, s := range p.svcs {
		if !s.orphan {
			old[n] = s.spec
		}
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
	if err := p.mu.LockCtx(ctx); err != nil {
		return podsvc.Status{}, err
	}
	p.pod = pod
	sv.syncLocked(ctx, p, cid, false)
	var def *podsvc.Service // the checked definition, in mode "all"
	var aerr error
	if cid != "" && action != "stop" {
		var cfg podsvc.Config
		var gated, found bool
		gated, cfg, found, aerr = sv.checkManualLocked(ctx, p, true)
		if aerr == nil && gated {
			now := sv.now()
			p.cfgKnown, p.cfgFound, p.cfgErr, p.cfgLoadedAt = true, found, "", &now
			p.cfg = cfg
			sv.applyDefsLocked(p)
			if d, ok := cfg.Service(name); ok {
				def = &d
			} else {
				aerr = fmt.Errorf("%w: %q is not declared in %s", ErrServiceNotFound, name, podsvc.ConfigPath)
			}
		}
		if aerr == nil && !gated && (!p.cfgKnown || p.svcs[name] == nil) {
			_ = sv.loadConfigLocked(ctx, p)
		}
	}
	if aerr != nil {
	} else if p.svcs[name] == nil {
		aerr = fmt.Errorf("%w: %q is not declared in %s", ErrServiceNotFound, name, podsvc.ConfigPath)
		if p.cfgErr != "" {
			aerr = fmt.Errorf("%w (the file has errors: %s)", aerr, p.cfgErr)
		}
	} else {
		switch action {
		case "start":
			if def != nil {
				aerr = sv.startAsLocked(ctx, p, *def)
			} else {
				aerr = sv.startLocked(ctx, p, name, true)
			}
		case "stop":
			aerr = sv.stopLocked(ctx, p, name)
		case "restart":
			if aerr = sv.stopLocked(ctx, p, name); aerr == nil {
				if def != nil {
					aerr = sv.startAsLocked(ctx, p, *def)
				} else {
					aerr = sv.startLocked(ctx, p, name, true)
				}
			}
		}
	}
	st := sv.statusLocked(p)
	ev := sv.eventLocked(p)
	p.mu.Unlock()
	sv.send(ev)
	return st, aerr
}

// ActionWithConfig starts or restarts one service using the pre-verified
// podsvc.Config (never re-reading /workspace/etc/services.toml and never
// reusing a stale cached spec that drifted from the approved configuration).
func (sv *serviceSupervisor) ActionWithConfig(ctx context.Context, pod model.Pod, name, action string, cfg podsvc.Config) (podsvc.Status, error) {
	if !podsvc.ValidName(name) {
		return podsvc.Status{}, fmt.Errorf("%w: invalid service name", ErrServiceNotFound)
	}
	if action != "start" && action != "restart" {
		return podsvc.Status{}, fmt.Errorf("unsupported verified service action %q", action)
	}
	if sv.locked(pod) {
		return podsvc.Status{}, model.ErrPodLocked
	}
	gen := sv.approvalGen(ctx, pod)
	cid, err := sv.ensure(ctx, pod)
	if err != nil {
		return podsvc.Status{}, err
	}
	p := sv.get(pod)
	if err := p.mu.LockCtx(ctx); err != nil {
		return podsvc.Status{}, err
	}
	p.pod = pod
	sv.syncWithVerifiedConfigLocked(ctx, p, cid, cfg)
	now := sv.now()
	p.cfgKnown, p.cfgFound, p.cfgErr, p.cfgLoadedAt = true, true, "", &now
	p.cfg = cfg

	var aerr error
	ns, declared := cfg.Service(name)
	if !declared {
		aerr = fmt.Errorf("%w: %q is not declared in approved %s", ErrServiceNotFound, name, podsvc.ConfigPath)
	} else {
		s := p.svcs[name]
		if s == nil {
			s = &svcState{spec: ns, state: podsvc.StateStopped}
			p.svcs[name] = s
		}
		switch action {
		case "start":
			s.approved = &approvedDef{ns, gen}
			aerr = sv.startAsLocked(ctx, p, ns)
		case "restart":
			if aerr = sv.stopLocked(ctx, p, name); aerr == nil {
				aerr = sv.startAsLocked(ctx, p, ns)
				p.svcs[name].approved = &approvedDef{ns, gen}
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

// cleanMsg makes text that may come from inside a Pod safe to show: first
// line only, control characters replaced, at most 200 runes, valid UTF-8.
func cleanMsg(s string) string {
	s = strings.ToValidUTF8(firstLineOf(s), "?")
	var b strings.Builder
	n := 0
	for _, r := range s {
		if n >= 200 {
			b.WriteString("...")
			break
		}
		if unicode.Is(unicode.Cf, r) {
			continue // bidi overrides and zero-width marks: dropped
		}
		if r < 0x20 || r == 0x7f || (r >= 0x80 && r < 0xa0) || r == ' ' || r == ' ' {
			r = ' '
		}
		b.WriteRune(r)
		n++
	}
	return b.String()
}

// ---------------------------------------------------------------------------
// Exec-based runtime.
//
// Programs and environment: see run and runLaunch.
//
// Every exec runs as the sandbox user under `timeout -s KILL`, so a helper
// that blocks (on a FIFO, a device, a slow FUSE read) is killed inside the
// container instead of lingering and keeping the Pod awake, and the Go side
// gives up a little later through its context. The scripts never open a
// bot-controlled path in a way that can block: liveness comes from /proc,
// files are read and appended to only with dd iflag/oflag=nonblock,nofollow,
// written only through mktemp (O_EXCL) and renamed into place, and anything
// that is not a regular file is refused or replaced.

type svcExecFunc func(ctx context.Context, cid string, cfg ExecConfig) (stdout, stderr string, code int, err error)

type execSvcRuntime struct {
	exec svcExecFunc
}

// In-container and control-plane time limits per exec.
const (
	svcLaunchLimit = 10 * time.Second
	svcPollLimit   = 10 * time.Second
	svcStopLimit   = 12 * time.Second // > svcStopGrace
	svcReadLimit   = 5 * time.Second
	svcTailLimit   = 8 * time.Second
	svcReapLimit   = 5 * time.Second
	svcExecSlack   = 5 * time.Second
)

// run executes one of the server's own scripts with bash under timeout -s KILL
// limit, and gives up on the exec after limit plus some slack. env is all the
// script gets besides the fixed PATH (cleanUserExec): the first of these runs
// at every start of a Pod, before any approval.
func (r execSvcRuntime) run(ctx context.Context, cid string, limit time.Duration, env []string, script string) (string, string, int, error) {
	return r.exec1(ctx, cid, limit, cleanUserExec(ExecConfig{}, env,
		"timeout", "-s", "KILL", strconv.Itoa(int(limit/time.Second)), "bash", "--noprofile", "--norc", "-c", script))
}

// runLaunch is run for the launch script, which hands the container's
// environment on to the service. The variables go in the exec's Env, not on a
// command line that the engine reports. PATH in it is the fixed one, and bash -p
// takes neither BASH_ENV nor functions from it.
func (r execSvcRuntime) runLaunch(ctx context.Context, cid string, env []string) (string, string, int, error) {
	return r.exec1(ctx, cid, svcLaunchLimit, ExecConfig{
		User:       sandboxUserSpec,
		WorkingDir: "/",
		Env:        append(env, rootExecPath),
		Cmd: []string{"/usr/bin/env", "timeout", "-s", "KILL", strconv.Itoa(int(svcLaunchLimit / time.Second)),
			"bash", "--noprofile", "--norc", "-p", "-c", svcLaunchScript},
	})
}

func (r execSvcRuntime) exec1(ctx context.Context, cid string, limit time.Duration, ec ExecConfig) (string, string, int, error) {
	ctx, cancel := context.WithTimeout(ctx, limit+svcExecSlack)
	defer cancel()
	ec.AttachStdout, ec.AttachStderr = true, true
	return r.exec(ctx, cid, ec)
}

// svcWrapperEval is the wrapper's command string; with its arguments it is
// what /proc/<pid>/cmdline shows for a live service run:
// bash -c <svcWrapperEval> ratchet-svc:NAME NAME RUN.
const svcWrapperEval = `eval "$RATCHET_SVC_WRAPPER"`

// svcProcFns are shared shell functions, reading /proc with builtins only:
// pstart PID prints the process's start time; iswrapper PID NAME RUN succeeds
// when its command line is that run's wrapper; isrun PID NAME RUN START
// succeeds while PID is that exact wrapper process; members SID prints the
// pids in session SID.
const svcProcFns = `W='eval "$RATCHET_SVC_WRAPPER"'
pstart() {
  local line rest
  local -a f
  IFS= read -r line 2>/dev/null < "/proc/$1/stat" || return 1
  rest=${line##*) }
  read -r -a f <<< "$rest"
  case "${f[19]-}" in ''|*[!0-9]*) return 1;; esac
  printf '%s' "${f[19]}"
}
iswrapper() {
  local -a a
  mapfile -d '' -t a 2>/dev/null < "/proc/$1/cmdline" || return 1
  [ "${#a[@]}" -eq 6 ] && [ "${a[1]}" = "-c" ] && [ "${a[2]}" = "$W" ] && [ "${a[3]}" = "ratchet-svc:$2" ] && [ "${a[4]}" = "$2" ] && [ "${a[5]}" = "$3" ]
}
isrun() {
  case "$1" in ''|*[!0-9]*) return 1;; esac
  [ "$1" -gt 1 ] || return 1
  [ "$(pstart "$1")" = "$4" ] && iswrapper "$1" "$2" "$3"
}
members() {
  local p line rest
  local -a f
  for p in /proc/[0-9]*; do
    [ "${p#/proc/}" = "$$" ] && continue
    [ "${p#/proc/}" = "$BASHPID" ] && continue
    IFS= read -r line 2>/dev/null < "$p/stat" || continue
    rest=${line##*) }
    read -r -a f <<< "$rest"
    [ "${f[3]}" = "$1" ] && printf '%s\n' "${p#/proc/}"
  done
}
`

// svcWrapperScript runs inside setsid as: bash -c 'eval "$RATCHET_SVC_WRAPPER"'
// ratchet-svc:NAME NAME RUN. It runs the service in a subshell (its own env,
// cwd and default signal handling) whose output goes, as it arrives, through
// split into chunks appended to the log, which is renamed to .log.1 after each
// RATCHET_SVC_LOGCAP bytes, so a fast writer can never hold more than about twice the cap on
// disk. It records the exit code. The trap makes the wrapper outlive a TERM
// to the session long enough to write the exit file. The log is opened only
// with O_NOFOLLOW|O_NONBLOCK, and replaced when it is not a regular file.
const svcWrapperScript = `n=$1; run=$2
d=/tmp/ratchet-services
log=/workspace/var/log/services/$n.log
trap ':' TERM INT HUP
mode=${RATCHET_SVC_MODE-shell}
cmd=${RATCHET_SVC_CMD-}
cwd=${RATCHET_SVC_CWD-/workspace}
argc=${RATCHET_SVC_ARGC-0}
envc=${RATCHET_SVC_ENVC-0}
cap=${RATCHET_SVC_LOGCAP-1048576}
case "$argc" in ''|*[!0-9]*) argc=0;; esac
case "$envc" in ''|*[!0-9]*) envc=0;; esac
case "$cap" in ''|*[!0-9]*) cap=1048576;; esac
args=()
i=0
while [ "$i" -lt "$argc" ]; do
  v=RATCHET_SVC_ARG$i; args+=("${!v}"); unset "$v"; i=$((i+1))
done
envs=()
i=0
while [ "$i" -lt "$envc" ]; do
  v=RATCHET_SVC_ENV$i; envs+=("${!v}"); unset "$v"; i=$((i+1))
done
# The service's own PATH and BASH_ENV: everything in this script runs with the
# fixed PATH, only the service's command with these.
[ -z "${RATCHET_SVC_BASH_ENV+x}" ] || envs=("BASH_ENV=$RATCHET_SVC_BASH_ENV" "${envs[@]}")
envs=("PATH=${RATCHET_SVC_PATH-$PATH}" "${envs[@]}")
unset RATCHET_SVC_PATH RATCHET_SVC_BASH_ENV RATCHET_SVC_MODE RATCHET_SVC_CMD RATCHET_SVC_CWD RATCHET_SVC_ARGC RATCHET_SVC_ENVC RATCHET_SVC_NAME RATCHET_SVC_RUN RATCHET_SVC_WRAPPER RATCHET_SVC_EVAL RATCHET_SVC_LOGCAP
fixlog() {
  if [ -L "$log" ] || { [ -e "$log" ] && [ ! -f "$log" ]; }; then
    rm -f -- "$log" 2>/dev/null || mv -fT -- "$log" "$log.bad.$$" 2>/dev/null
  fi
}
note() {
  fixlog
  printf '%s\n' "$1" | dd of="$log" oflag=append,nofollow,nonblock conv=notrunc status=none 2>/dev/null
}
# The log sink: split cuts the output into RATCHET_SVC_LOGCAP-byte chunks as
# it arrives; each chunk is appended to the log by dd (nofollow, nonblock),
# and a full chunk then renames the log to .log.1. A log that cannot be
# opened drops that chunk rather than stopping the service.
sinkf='if [ -L "$SVC_LOG" ] || { [ -e "$SVC_LOG" ] && [ ! -f "$SVC_LOG" ]; }; then rm -f -- "$SVC_LOG" 2>/dev/null; fi
r=$(LC_ALL=C dd of="$SVC_LOG" oflag=append,nofollow,nonblock conv=notrunc bs=65536 2>&1) || exec cat >/dev/null
case "$r" in *"
$SVC_CAP bytes"*) mv -fT -- "$SVC_LOG" "$SVC_LOG.1" 2>/dev/null;; esac'
note "=== ratchet: service $n starting (run $run) at $(date -u +%Y-%m-%dT%H:%M:%SZ) ==="
(
  for kv in "${envs[@]}"; do
    k=${kv%%=*}
    case "$k" in ''|[0-9]*|*[!A-Za-z0-9_]*) continue;; esac
    export "$kv"
  done
  cd -- "$cwd" || exit 200
  if [ "$mode" = argv ]; then exec "${args[@]}"; else exec -a bash "$BASH" -c "$cmd"; fi
) </dev/null > >(SHELL=/bin/sh SVC_LOG=$log SVC_CAP=$cap exec split -b "$cap" --filter="$sinkf" - "$d/.split.") 2>&1
ec=$?
sp=$!
# Let the sink drain (briefly: a child that keeps the output open must not
# delay the exit record).
i=0
while [ -n "$sp" ] && kill -0 "$sp" 2>/dev/null && [ "$i" -lt 20 ]; do sleep 0.1; i=$((i+1)); done
note "=== ratchet: service $n exited with code $ec at $(date -u +%Y-%m-%dT%H:%M:%SZ) ==="
t=$(mktemp "$d/.exit.XXXXXX" 2>/dev/null) && printf '%s %s\n' "$run" "$ec" > "$t" && mv -fT -- "$t" "$d/$n.exit"
`

// svcLaunchScript starts the wrapper in its own session and prints its pid
// and start time. (In a non-interactive shell a background job is not a
// process group leader, so setsid execs in place and $! is the wrapper.)
const svcLaunchScript = svcProcFns + `set -u
if [ -n "${BASH_ENV+x}" ]; then export RATCHET_SVC_BASH_ENV="$BASH_ENV"; unset BASH_ENV; fi
n=$RATCHET_SVC_NAME
run=$RATCHET_SVC_RUN
case "$n" in ''|*[!a-z0-9_-]*) echo "invalid service name" >&2; exit 90;; esac
case "$run" in ''|*[!a-f0-9]*) echo "invalid run id" >&2; exit 90;; esac
d=/tmp/ratchet-services
(umask 077; mkdir -p "$d") 2>/dev/null
if [ -L "$d" ] || [ ! -d "$d" ]; then echo "/tmp/ratchet-services is not a directory" >&2; exit 91; fi
mkdir -p /workspace/var/log/services 2>/dev/null || { echo "cannot create /workspace/var/log/services" >&2; exit 92; }
rm -f -- "$d/$n.exit" 2>/dev/null
setsid bash -c "$RATCHET_SVC_EVAL" "ratchet-svc:$n" "$n" "$run" </dev/null >/dev/null 2>&1 &
p=$!
s=$(pstart "$p") || s=0
printf '%s %s\n' "$p" "$s"
`

// svcPollScript prints "L NAME RUN PID START" for each tracked run
// (RATCHET_SVC_TRACK, one "NAME RUN PID START" per line) that is still that
// exact process, and with RATCHET_SVC_SCAN=1 for wrappers found in /proc (at
// most 4 per name in RATCHET_SVC_NAMES, listed first, and 64 others). Then
// "E NAME <first line of NAME.exit>" for each name in RATCHET_SVC_NAMES.
const svcPollScript = svcProcFns + `d=/tmp/ratchet-services
while read -r name run pid start; do
  [ -n "$name" ] || continue
  isrun "$pid" "$name" "$run" "$start" && printf 'L %s %s %s %s\n' "$name" "$run" "$pid" "$start"
done <<< "${RATCHET_SVC_TRACK-}"
if [ "${RATCHET_SVC_SCAN-}" = 1 ]; then
  declare -A want cnt
  for name in ${RATCHET_SVC_NAMES-}; do want[$name]=1; done
  other=()
  for p in /proc/[0-9]*; do
    a=()
    mapfile -d '' -t a 2>/dev/null < "$p/cmdline" || continue
    [ "${#a[@]}" -eq 6 ] && [ "${a[1]}" = "-c" ] && [ "${a[2]}" = "$W" ] || continue
    name=${a[4]}; run=${a[5]}
    [ "${a[3]}" = "ratchet-svc:$name" ] || continue
    case "$name" in ''|*[!a-z0-9_-]*) continue;; esac
    case "$run" in ''|*[!a-f0-9]*) continue;; esac
    st=$(pstart "${p#/proc/}") || continue
    l="L $name $run ${p#/proc/} $st"
    if [ -n "${want[$name]-}" ]; then
      c=${cnt[$name]-0}
      [ "$c" -lt 4 ] || continue
      cnt[$name]=$((c+1))
      printf '%s\n' "$l"
    elif [ "${#other[@]}" -lt 64 ]; then
      other+=("$l")
    fi
  done
  [ "${#other[@]}" -eq 0 ] || printf '%s\n' "${other[@]}"
fi
if [ -d "$d" ] && [ ! -L "$d" ]; then
  for name in ${RATCHET_SVC_NAMES-}; do
    case "$name" in ''|*[!a-z0-9_-]*) continue;; esac
    f=$d/$name.exit
    [ -f "$f" ] && [ ! -L "$f" ] || continue
    line=$(dd if="$f" iflag=nonblock,nofollow bs=80 count=1 status=none 2>/dev/null | head -n 1)
    printf 'E %s %s\n' "$name" "$line"
  done
fi
exit 0
`

// svcStopScript ends a run. While its pid exists it acts only if that is the
// run's exact wrapper (pid, start time, command line): TERM to its group and
// session, a wait, then KILL to what is left. A pid that exists but is
// another process means the session is gone (a pid is not reused while it
// still names a session), so nothing is done. Once the pid is gone, what is
// left in its session is KILLed.
const svcStopScript = svcProcFns + `p=$RATCHET_SVC_PID
case "$p" in ''|*[!0-9]*) exit 0;; esac
[ "$p" -gt 1 ] || exit 0
if [ -e "/proc/$p" ]; then
  isrun "$p" "$RATCHET_SVC_NAME" "$RATCHET_SVC_RUN" "$RATCHET_SVC_START" || exit 0
  kill -TERM -- "-$p" 2>/dev/null
  for q in $(members "$p"); do kill -TERM "$q" 2>/dev/null; done
  i=0
  while [ "$i" -lt "$RATCHET_SVC_WAIT" ]; do
    [ -z "$(members "$p")" ] && exit 0
    sleep 0.1
    i=$((i+1))
  done
fi
for q in $(members "$p"); do kill -KILL "$q" 2>/dev/null; done
exit 0
`

// svcReapScript KILLs what is left in a run's session once its wrapper's
// pid is gone (and does nothing while the pid exists, whoever it is).
// With the pid gone the session is known only by its id: if the Pod's pids
// wrapped around since the poll that saw the wrapper alive and a new session
// leader took that pid and exited, its session would be KILLed instead
// (start times cannot tell the two apart). See docs/design.md section 4.7.
const svcReapScript = svcProcFns + `p=$RATCHET_SVC_PID
case "$p" in ''|*[!0-9]*) exit 0;; esac
[ "$p" -gt 1 ] || exit 0
[ -e "/proc/$p" ] && exit 0
for q in $(members "$p"); do kill -KILL "$q" 2>/dev/null; done
exit 0
`

const svcReadConfigScript = `f=/workspace/etc/services.toml
[ -e "$f" ] || [ -L "$f" ] || exit 3
regular() { case "$(stat -L -c %F -- "$f" 2>/dev/null)" in 'regular file'|'regular empty file') return 0;; esac; return 1; }
regular || { echo "not a regular file" >&2; exit 4; }
dd if="$f" iflag=nonblock,fullblock bs=65537 count=1 status=none || { echo "read failed" >&2; exit 5; }
regular || { echo "changed while it was read" >&2; exit 4; }
`

// svcTailScript prints the last lines of a log from its last 256 KiB, read
// with O_NOFOLLOW|O_NONBLOCK (a FIFO swapped in reads as empty, at once).
const svcTailScript = `case "$RATCHET_SVC_NAME" in ''|*[!a-z0-9_-]*) exit 90;; esac
f=/workspace/var/log/services/$RATCHET_SVC_NAME.log
[ -f "$f" ] && [ ! -L "$f" ] || exit 3
sz=$(stat -c %s -- "$f" 2>/dev/null) || exit 3
case "$sz" in ''|*[!0-9]*) exit 3;; esac
skip=0
[ "$sz" -gt 262144 ] && skip=$((sz - 262144))
dd if="$f" iflag=nonblock,nofollow,skip_bytes skip="$skip" bs=65536 count=5 status=none 2>/dev/null | tail -n "$RATCHET_SVC_LINES" | tail -c 262144
`

func (r execSvcRuntime) launch(ctx context.Context, cid string, pod model.Pod, s podsvc.Service, run string) (int, uint64, error) {
	if !podsvc.ValidName(s.Name) {
		return 0, 0, errors.New("invalid service name")
	}
	// The launcher and the wrapper run with the fixed PATH; the service gets
	// the bot's, and its own env, in its subshell.
	var env []string
	for _, kv := range commandEnv(pod, nil) {
		if v, ok := strings.CutPrefix(kv, "PATH="); ok {
			kv = "RATCHET_SVC_PATH=" + v
		}
		env = append(env, kv)
	}
	env = append(env,
		"RATCHET_SVC_NAME="+s.Name,
		"RATCHET_SVC_RUN="+run,
		"RATCHET_SVC_CWD="+s.Cwd,
		"RATCHET_SVC_EVAL="+svcWrapperEval,
		"RATCHET_SVC_WRAPPER="+svcWrapperScript,
		"RATCHET_SVC_LOGCAP="+strconv.Itoa(svcLogCapBytes),
	)
	if len(s.Argv) > 0 {
		env = append(env, "RATCHET_SVC_MODE=argv", "RATCHET_SVC_ARGC="+strconv.Itoa(len(s.Argv)))
		for i, a := range s.Argv {
			env = append(env, "RATCHET_SVC_ARG"+strconv.Itoa(i)+"="+a)
		}
	} else {
		env = append(env, "RATCHET_SVC_MODE=shell", "RATCHET_SVC_CMD="+s.Shell)
	}
	senv := sortedEnv(s.Env)
	env = append(env, "RATCHET_SVC_ENVC="+strconv.Itoa(len(senv)))
	for i, kv := range senv {
		env = append(env, "RATCHET_SVC_ENV"+strconv.Itoa(i)+"="+kv)
	}
	out, errOut, code, err := r.runLaunch(ctx, cid, env)
	if err != nil {
		return 0, 0, err
	}
	if code != 0 {
		return 0, 0, fmt.Errorf("exit %d: %s", code, cleanMsg(errOut))
	}
	f := strings.Fields(out)
	if len(f) != 2 {
		return 0, 0, errors.New("launcher returned no pid")
	}
	pid, perr := strconv.Atoi(f[0])
	start, serr := strconv.ParseUint(f[1], 10, 64)
	if perr != nil || serr != nil || pid <= 1 {
		return 0, 0, errors.New("launcher returned no pid")
	}
	return pid, start, nil
}

func (r execSvcRuntime) poll(ctx context.Context, cid string, q svcPollQuery) ([]svcObs, error) {
	var track strings.Builder
	for _, t := range q.track {
		if podsvc.ValidName(t.name) && validRunID(t.run) {
			fmt.Fprintf(&track, "%s %s %d %d\n", t.name, t.run, t.pid, t.start)
		}
	}
	var names []string
	for _, n := range q.names {
		if podsvc.ValidName(n) {
			names = append(names, n)
		}
	}
	env := []string{"RATCHET_SVC_TRACK=" + track.String(), "RATCHET_SVC_NAMES=" + strings.Join(names, " ")}
	if q.scan {
		env = append(env, "RATCHET_SVC_SCAN=1")
	}
	out, _, code, err := r.run(ctx, cid, svcPollLimit, env, svcPollScript)
	if err != nil {
		return nil, err
	}
	if code != 0 {
		return nil, fmt.Errorf("poll exit %d", code)
	}
	return parseSvcPoll(out), nil
}

func validRunID(s string) bool {
	return len(s) > 0 && len(s) <= 32 && strings.Trim(s, "0123456789abcdef") == ""
}

// parseSvcPoll parses the poll script's output, which comes from a container
// and is untrusted: malformed lines are skipped. Live runs (L) were checked
// in /proc; exit lines (E) come from files the Pod can write, so they are
// only believed for a run the supervisor launched.
func parseSvcPoll(out string) []svcObs {
	var obs []svcObs
	for _, line := range strings.Split(out, "\n") {
		if len(obs) >= 320 {
			break
		}
		f := strings.Fields(line)
		switch {
		case len(f) == 5 && f[0] == "L":
			if !podsvc.ValidName(f[1]) || !validRunID(f[2]) {
				continue
			}
			pid, err := strconv.Atoi(f[3])
			start, serr := strconv.ParseUint(f[4], 10, 64)
			if err != nil || serr != nil || pid <= 1 {
				continue
			}
			obs = append(obs, svcObs{name: f[1], run: f[2], pid: pid, start: start, alive: true})
		case len(f) == 4 && f[0] == "E":
			if !podsvc.ValidName(f[1]) || !validRunID(f[2]) {
				continue
			}
			c, err := strconv.Atoi(f[3])
			if err != nil || c < 0 || c > 255 {
				continue
			}
			obs = append(obs, svcObs{name: f[1], run: f[2], exit: &c})
		}
	}
	return obs
}

func svcRunEnv(o svcObs) []string {
	return []string{
		"RATCHET_SVC_NAME=" + o.name,
		"RATCHET_SVC_RUN=" + o.run,
		"RATCHET_SVC_PID=" + strconv.Itoa(o.pid),
		"RATCHET_SVC_START=" + strconv.FormatUint(o.start, 10),
	}
}

func (r execSvcRuntime) stop(ctx context.Context, cid string, o svcObs) error {
	env := append(svcRunEnv(o), "RATCHET_SVC_WAIT="+strconv.Itoa(int(svcStopGrace/(100*time.Millisecond))))
	_, errOut, code, err := r.run(ctx, cid, svcStopLimit, env, svcStopScript)
	if err != nil {
		return err
	}
	if code != 0 {
		return fmt.Errorf("exit %d: %s", code, cleanMsg(errOut))
	}
	return nil
}

func (r execSvcRuntime) reap(ctx context.Context, cid string, o svcObs) error {
	_, _, _, err := r.run(ctx, cid, svcReapLimit, svcRunEnv(o), svcReapScript)
	return err
}

func (r execSvcRuntime) readConfig(ctx context.Context, cid string) ([]byte, bool, error) {
	out, errOut, code, err := r.run(ctx, cid, svcReadLimit, nil, svcReadConfigScript)
	if err != nil {
		return nil, false, err
	}
	switch code {
	case 0:
		return []byte(out), true, nil
	case 3:
		return nil, false, nil
	case 137:
		return nil, false, errors.New("timed out")
	default:
		return nil, false, errors.New(cleanMsg(errOut))
	}
}

func (r execSvcRuntime) tail(ctx context.Context, cid, name string, lines int) (string, error) {
	out, _, code, err := r.run(ctx, cid, svcTailLimit, []string{"RATCHET_SVC_NAME=" + name, "RATCHET_SVC_LINES=" + strconv.Itoa(lines)}, svcTailScript)
	if err != nil {
		return "", err
	}
	if code == 3 {
		return "", nil
	}
	if code != 0 {
		return "", fmt.Errorf("could not read the log of %s", name)
	}
	return strings.ToValidUTF8(out, "�"), nil
}

// ---------------------------------------------------------------------------
// SandboxManager wiring.

func (m *SandboxManager) services() *serviceSupervisor {
	m.svcOnce.Do(func() {
		sv := newServiceSupervisor(execSvcRuntime{exec: func(ctx context.Context, cid string, cfg ExecConfig) (string, string, int, error) {
			return m.execInContainer(ctx, cid, cfg, false)
		}})
		sv.running = m.resolveRunningContainerID
		sv.gate = m.getBootGate
		sv.ensure = func(ctx context.Context, pod model.Pod) (string, error) {
			ps := m.getPodState(podKey(pod))
			ctx, unlock := ps.lock(ctx)
			defer unlock()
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

// ReloadPodServicesWithConfig applies an already-verified podsvc.Config
// without re-reading /workspace/etc/services.toml from the Pod container.
func (m *SandboxManager) ReloadPodServicesWithConfig(ctx context.Context, pod model.Pod, cfg podsvc.Config) (podsvc.Status, error) {
	return m.services().ReloadWithConfig(ctx, pod, cfg)
}

// PodServiceAction starts, stops or restarts one service. start and restart
// boot the Pod; stop never does.
func (m *SandboxManager) PodServiceAction(ctx context.Context, pod model.Pod, name, action string) (podsvc.Status, error) {
	return m.services().Action(ctx, pod, name, action)
}

// PodServiceActionWithConfig starts or restarts one service using an
// already-verified podsvc.Config without re-reading services.toml or reusing a
// stale cached service definition.
func (m *SandboxManager) PodServiceActionWithConfig(ctx context.Context, pod model.Pod, name, action string, cfg podsvc.Config) (podsvc.Status, error) {
	return m.services().ActionWithConfig(ctx, pod, name, action, cfg)
}

// PodServiceLogs returns the last lines of a service's log. It never boots
// the Pod (ErrPodNotRunning while it sleeps).
func (m *SandboxManager) PodServiceLogs(ctx context.Context, pod model.Pod, name string, lines int) (string, error) {
	return m.services().Logs(ctx, pod, name, lines)
}

// CachedPodServices returns the live part of a running Pod's services (what
// a pod_services event carries) from the supervisor's last tick or status
// read, when it belongs to containerID, the Pod's running container. It is
// cheap: no exec, no boot, no wait on a busy Pod. ok is false for a stopped
// Pod, a container the supervisor has not seen yet, or no cached state; the
// caller then leaves the summary out (GET /api/pods/{id}/services has it).
func (m *SandboxManager) CachedPodServices(pod model.Pod, containerID string) (podsvc.Event, bool) {
	return m.services().cached(pod, containerID)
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
		sv.tickAsync(ctx, pod, cid)
	}
}

// tickAsync runs one Pod's tick in its own goroutine, unless the previous
// one is still running: a slow or stuck Pod never delays the others.
func (sv *serviceSupervisor) tickAsync(ctx context.Context, pod model.Pod, cid string) {
	k := podKey(pod)
	sv.flightMu.Lock()
	if sv.inflight[k] {
		sv.flightMu.Unlock()
		return
	}
	sv.inflight[k] = true
	sv.flightMu.Unlock()
	go func() {
		defer func() {
			sv.flightMu.Lock()
			delete(sv.inflight, k)
			sv.flightMu.Unlock()
		}()
		tctx, cancel := context.WithTimeout(ctx, 2*time.Minute)
		defer cancel()
		sv.tick(tctx, pod, cid)
	}()
}

// cached returns the Pod's live part as last worked out by the supervisor,
// only while it belongs to the running container cid. It never execs, never
// boots and never waits on the Pod's lock.
func (sv *serviceSupervisor) cached(pod model.Pod, cid string) (podsvc.Event, bool) {
	if cid == "" {
		return podsvc.Event{}, false
	}
	sv.mu.Lock()
	p, ok := sv.pods[podKey(pod)]
	sv.mu.Unlock()
	if !ok {
		return podsvc.Event{}, false
	}
	snap := p.live.Load()
	if snap == nil || snap.cid != cid || !snap.ev.ContainerRunning || snap.ev.PodID != pod.ID {
		return podsvc.Event{}, false
	}
	return snap.ev, true
}

func (sv *serviceSupervisor) known(pod model.Pod) bool {
	sv.mu.Lock()
	p, ok := sv.pods[podKey(pod)]
	sv.mu.Unlock()
	if !ok {
		return false
	}
	// A Pod whose lock is held (a tick or request mid-exec) is reported known:
	// tickAsync then skips it if its tick is still running. The pass itself
	// never waits on one Pod.
	if !p.mu.TryLock() {
		return true
	}
	defer p.mu.Unlock()
	return p.cid != ""
}
