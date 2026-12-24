package sandbox

import (
	"bytes"
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/EnigmaCurry/ratchet/internal/model"
	"github.com/EnigmaCurry/ratchet/internal/podsvc"
)

// Start-up files in bash approval mode "all" (backlog #167).
//
// A Pod starts two things by itself: /workspace/etc/bootstrap.sh and the
// autostart services of /workspace/etc/services.toml. A bot can write both, so
// in mode "all" each runs only with content the owner approved. The rule that
// makes this hold: a file is read once, and the copy that was read is the one
// that is hashed, shown to the owner, and run. bootstrap.sh is run from a
// root-owned file the server writes from its copy (installBootstrap), and
// services from the parsed copy.

// BootGate decides whether a Pod's start-up files may run. The manager calls
// it with the Pod's lock held, so it must not call the manager back.
type BootGate interface {
	// BootGated reports whether the Pod is in bash approval mode "all" now.
	BootGated(ctx context.Context, pod model.Pod) (bool, error)
	// CheckBoot compares f, read in containerID, with what the owner
	// approved, and asks the owner about new content.
	CheckBoot(ctx context.Context, pod model.Pod, containerID string, f model.BootFile) (model.BootVerdict, error)
	// ApprovedBootContent returns the content the owner last approved for a
	// kind of file, nil for none.
	ApprovedBootContent(ctx context.Context, pod model.Pod, kind string) ([]byte, error)
	// HeldBoot lists the files containerID did not run (locked Pods too).
	HeldBoot(ctx context.Context, pod model.Pod, containerID string) []model.BootHeld
}

// SetBootGate installs the gate. Set it before any Pod can start; without one
// start-up files always run.
func (m *SandboxManager) SetBootGate(g BootGate) {
	m.bootGateMu.Lock()
	m.bootGate = g
	m.bootGateMu.Unlock()
}

// HasBootGate reports whether a gate is installed.
func (m *SandboxManager) HasBootGate() bool { return m.getBootGate() != nil }

func (m *SandboxManager) getBootGate() BootGate {
	m.bootGateMu.RLock()
	defer m.bootGateMu.RUnlock()
	return m.bootGate
}

// bootGateFor returns the gate when the Pod is in mode "all", else nil. An
// error means that nothing of the Pod's own may run by itself.
func (m *SandboxManager) bootGateFor(ctx context.Context, pod model.Pod) (BootGate, error) {
	gate := m.getBootGate()
	if gate == nil {
		return nil, nil
	}
	gated, err := gate.BootGated(ctx, pod)
	if err != nil {
		return nil, fmt.Errorf("cannot tell whether startup files need approval: %w", err)
	}
	if !gated {
		return nil, nil
	}
	return gate, nil
}

// setBootFailed records whether an approved start-up file failed to run in
// container cid.
func (m *SandboxManager) setBootFailed(cid, kind string, failed bool) {
	m.bootFailedMu.Lock()
	defer m.bootFailedMu.Unlock()
	if !failed {
		delete(m.bootFailed[cid], kind)
		return
	}
	if m.bootFailed == nil {
		m.bootFailed = map[string]map[string]bool{}
	}
	if m.bootFailed[cid] == nil {
		m.bootFailed[cid] = map[string]bool{}
	}
	m.bootFailed[cid][kind] = true
}

func (m *SandboxManager) forgetBootFailed(ids map[string]bool) {
	m.bootFailedMu.Lock()
	defer m.bootFailedMu.Unlock()
	for id := range ids {
		delete(m.bootFailed, id)
	}
}

func (m *SandboxManager) forgetBootUnrun(ids map[string]bool) {
	m.bootFailedMu.Lock()
	defer m.bootFailedMu.Unlock()
	for pod, cid := range m.bootUnrun {
		if ids[cid] {
			delete(m.bootUnrun, pod)
		}
	}
}

// KeepBootUnrun remembers whether the running container started without its
// bootstrap.sh. Call it when mode "all" is turned off, before the approvals are
// dropped: should the mode come back while that container runs, BootFileUnrun
// answers from it. Without an answer from the engine nothing is remembered, and a
// Ratchet restart in between forgets it: the file then waits for the next start.
func (m *SandboxManager) KeepBootUnrun(ctx context.Context, pod model.Pod) {
	unrun := false
	cid, err := m.runningContainer(ctx, pod)
	if g := m.getBootGate(); g != nil && err == nil && cid != "" {
		for _, h := range g.HeldBoot(ctx, pod, cid) {
			unrun = unrun || h.Kind == model.BootFileBootstrap
		}
	}
	m.bootFailedMu.Lock()
	defer m.bootFailedMu.Unlock()
	if !unrun {
		delete(m.bootUnrun, podKey(pod))
		return
	}
	if m.bootUnrun == nil {
		m.bootUnrun = map[string]string{}
	}
	m.bootUnrun[podKey(pod)] = cid
}

// BootFileUnrun reports whether container cid started without a start-up file
// that was held back, in an earlier time of mode "all", and has not run it since.
func (m *SandboxManager) BootFileUnrun(ctx context.Context, pod model.Pod, cid, kind string) bool {
	if kind == model.BootFileServices {
		return m.services().anyHeld(ctx, pod, cid)
	}
	m.bootFailedMu.Lock()
	defer m.bootFailedMu.Unlock()
	return cid != "" && m.bootUnrun[podKey(pod)] == cid
}

// bootHeldFor lists the start-up files container cid did not run: those the
// gate holds, which it remembers across a Ratchet restart, and the approved
// ones that failed.
func (m *SandboxManager) bootHeldFor(ctx context.Context, pod model.Pod, cid string) []model.BootHeld {
	var out []model.BootHeld
	held := map[string]bool{}
	if g := m.getBootGate(); g != nil && cid != "" {
		out = g.HeldBoot(ctx, pod, cid)
		for _, h := range out {
			held[h.Kind] = true
		}
	}
	m.bootFailedMu.Lock()
	defer m.bootFailedMu.Unlock()
	for _, kind := range []string{model.BootFileBootstrap, model.BootFileServices} {
		if m.bootFailed[cid][kind] && !held[kind] {
			out = append(out, model.BootHeld{Kind: kind, Path: model.BootFilePath(kind), State: model.BootHeldFailed})
		}
	}
	return out
}

// NoteBootDecision brings the messages of the services that a start held back
// up to date: after the owner denied the file (model.BootHeldDenied), after
// mode "all" was turned on (model.BootHeldPending) or off (""). The latter two
// also end what is known of failed approved runs, and the approvals that
// pod_services cards gave.
func (m *SandboxManager) NoteBootDecision(ctx context.Context, pod model.Pod, state string) {
	if state != model.BootHeldDenied {
		if cid, err := m.runningContainer(ctx, pod); err == nil && cid != "" {
			m.forgetBootFailed(map[string]bool{cid: true})
		}
	}
	m.services().noteHeld(ctx, pod, state)
}

// bootstrapReadScript prints the state of /workspace/etc/bootstrap.sh and, for
// a runnable one, its content in base64: "none" (absent or not executable, so
// a start would not run it), "bad" (not a readable regular file) or "file SIZE"
// and the base64 lines, at most $1 bytes of the file. The kind is tested before
// the file is opened, and a FIFO swapped in between is cut off by timeout; SIZE
// tells a read that was cut off from a whole one.
const bootstrapReadScript = `# ratchet-bootstrap-read
f=/workspace/etc/bootstrap.sh
[ -x "$f" ] || { echo none; exit 0; }
[ -f "$f" ] && [ -r "$f" ] || { echo bad; exit 0; }
t=; command -v timeout >/dev/null && t="timeout -s KILL 5"
s=$(stat -L -c %s "$f") && b=$($t head -c "$1" "$f" | base64) || exit 1
echo "file $s"
printf '%s\n' "$b"`

// readBootstrapFile reads bootstrap.sh once.
func (m *SandboxManager) readBootstrapFile(ctx context.Context, cid string) (model.BootFile, error) {
	f := model.BootFile{Kind: model.BootFileBootstrap}
	ec := userShellExec(bootstrapReadScript, strconv.Itoa(model.MaxBootFileBytes+1))
	ec.AttachStdout, ec.AttachStderr = true, true
	rctx, cancel := context.WithTimeout(ctx, bootstrapFingerprintTimeout)
	defer cancel()
	stdout, stderr, code, err := m.execInContainer(rctx, cid, ec, false)
	if err != nil {
		return f, fmt.Errorf("read /workspace/etc/bootstrap.sh: %w", err)
	}
	if code != 0 {
		return f, fmt.Errorf("read /workspace/etc/bootstrap.sh: exit %d: %s", code, cleanMsg(stderr))
	}
	if err := checkRootExec(ec, []byte(stdout), "bootstrap.sh read"); err != nil {
		return f, err
	}
	first, rest, _ := strings.Cut(stdout, "\n")
	state, sizeText, _ := strings.Cut(strings.TrimSpace(first), " ")
	switch state {
	case "none":
		return f, nil
	case "bad":
		f.Runs, f.Problem = true, "it is not a regular file the bot user can read"
		return f, nil
	case "file":
	default:
		return f, errors.New("read /workspace/etc/bootstrap.sh: unexpected answer")
	}
	var b64 strings.Builder
	for _, line := range strings.Split(rest, "\n") {
		line = strings.TrimSpace(line)
		if line == ec.rootSentinel {
			break
		}
		b64.WriteString(line)
	}
	data, err := base64.StdEncoding.DecodeString(b64.String())
	if err != nil {
		return f, fmt.Errorf("read /workspace/etc/bootstrap.sh: %w", err)
	}
	size, err := strconv.Atoi(sizeText)
	if err != nil || len(data) != min(size, model.MaxBootFileBytes+1) {
		return f, errors.New("read /workspace/etc/bootstrap.sh: it changed or was cut off while it was read")
	}
	f.Runs = true
	if len(data) > model.MaxBootFileBytes {
		f.Problem = bootTooLarge
		return f, nil
	}
	f.Content = data
	return f, nil
}

var bootTooLarge = fmt.Sprintf("it is larger than %d KiB, the most that can be approved", model.MaxBootFileBytes>>10)

// servicesBootFile is services.toml, as read, for the gate. A file that does
// not parse, or that starts nothing by itself, is not asked about.
func servicesBootFile(data []byte, found bool, cfg podsvc.Config, parsed bool) model.BootFile {
	f := model.BootFile{Kind: model.BootFileServices}
	if !found || !parsed {
		return f
	}
	f.Content = data
	for _, s := range cfg.Services {
		f.Runs = f.Runs || s.Autostart
	}
	return f
}

// bootInstallDir holds the copy of the approved bootstrap.sh that runs: a tmpfs
// of the container's own that root owns, so the bot cannot change the copy and
// it is never written to the container's disk.
const (
	bootInstallDir       = "/run/ratchet-boot"
	bootInstallTmpfsOpts = "rw,exec,nosuid,nodev,mode=0755,size=1m"
)

// bootstrapInstallScript writes the approved bootstrap.sh (stdin) to
// bootInstallDir/<its SHA-256, $1>/bootstrap.sh, refusing any other content, a
// bootInstallDir that is not the tmpfs, and a directory that root does not own
// alone. Copies of earlier contents go; one that still runs keeps its file open.
const bootstrapInstallScript = `# ratchet-bootstrap-install
set -eu
umask 022
d=` + bootInstallDir + `
grep -qs " $d tmpfs " /proc/mounts || { echo "$d is not mounted in this container; restart the Pod" >&2; exit 1; }
for o in "$d"/*; do [ "$o" = "$d/$1" ] || rm -rf "$o"; done
[ -L "$d/$1" ] || mkdir -p "$d/$1"
for x in "$d" "$d/$1"; do
  [ ! -L "$x" ] && [ "$(stat -c %u:%a "$x")" = 0:755 ] || { echo "$x is not a directory of root's own" >&2; exit 1; }
done
t=$(mktemp "$d/$1/.new.XXXXXX")
cat > "$t"
h=$(sha256sum < "$t")
[ "${h%% *}" = "$1" ] || { rm -f "$t"; echo "the copy does not have the approved hash" >&2; exit 1; }
chmod 0555 "$t"
mv -f "$t" "$d/$1/bootstrap.sh"`

// installBootstrap puts the approved content in place and returns its path. The
// content goes over stdin, so that it is not in the exec's configuration, which
// the engine keeps.
func (m *SandboxManager) installBootstrap(ctx context.Context, cid string, f model.BootFile) (string, error) {
	sha := f.SHA256()
	ec := rootShellExec(bootstrapInstallScript, sha)
	ec.AttachStdin, ec.AttachStdout, ec.AttachStderr = true, true, true
	ictx, cancel := context.WithTimeout(ctx, serverExecTimeout)
	defer cancel()
	execID, err := m.docker.CreateExec(ictx, cid, ec)
	if err != nil {
		return "", fmt.Errorf("install the approved bootstrap.sh: %w", err)
	}
	stdout, stderr, code, err := m.docker.StartExecAttached(ictx, execID, bytes.NewReader(f.Content))
	if err != nil {
		return "", fmt.Errorf("install the approved bootstrap.sh: %w", err)
	}
	if code != 0 {
		return "", fmt.Errorf("install the approved bootstrap.sh: exit %d: %s", code, cleanMsg(string(stderr)))
	}
	if err := checkRootExec(ec, stdout, "bootstrap.sh install"); err != nil {
		return "", err
	}
	return bootInstallDir + "/" + sha + "/bootstrap.sh", nil
}

// approvedBootstrapLauncher runs the installed copy $1 like
// bootstrapScriptLauncher runs the original.
const approvedBootstrapLauncher = `# ratchet-bootstrap-approved
if [ -x /usr/bin/timeout ]; then exec /usr/bin/timeout -s KILL "$0" "$1"; fi
exec "$1"`

func approvedBootstrapCmd(limit time.Duration, path string) []string {
	return []string{"/bin/sh", "-c", approvedBootstrapLauncher, strconv.Itoa(int(limit / time.Second)), path}
}

// bootstrapStageC picks the command of bootstrap's stage C: the plain launcher,
// or in mode "all" (gate is not nil) the approved copy, or nil when nothing may run (which is
// not a failure: the Pod starts without it). Caller holds ps.mu.
func (m *SandboxManager) bootstrapStageC(ctx context.Context, gate BootGate, pod model.Pod, cid string) ([]string, error) {
	if gate == nil {
		return bootstrapScriptCmd(bootstrapScriptTimeout), nil
	}
	f, err := m.readBootstrapFile(ctx, cid)
	if err != nil {
		return nil, err
	}
	v, err := gate.CheckBoot(ctx, pod, cid, f)
	if err != nil {
		return nil, fmt.Errorf("bootstrap: check approval of bootstrap.sh: %w", err)
	}
	m.setBootFailed(cid, f.Kind, false)
	if !v.Run {
		return nil, nil
	}
	path, err := m.installBootstrap(ctx, cid, f)
	if err != nil {
		return nil, err
	}
	return approvedBootstrapCmd(bootstrapScriptTimeout, path), nil
}

// runningContainer is resolveRunningContainerID without ps.mu, which a running
// bootstrap.sh can hold for minutes.
func (m *SandboxManager) runningContainer(ctx context.Context, pod model.Pod) (string, error) {
	insp, err := m.inspectPodContainer(ctx, pod)
	if errors.Is(err, ErrNotFound) || (err == nil && !insp.State.Running) {
		return "", nil
	}
	if err != nil {
		return "", err
	}
	return insp.ID, nil
}

// ReadBootFiles reads the start-up files of a running Pod as its next start
// would. It never boots the Pod: containerID is "" when it is asleep.
func (m *SandboxManager) ReadBootFiles(ctx context.Context, pod model.Pod) (files []model.BootFile, containerID string, err error) {
	cid, err := m.runningContainer(ctx, pod)
	if err != nil || cid == "" {
		return nil, "", err
	}
	b, err := m.readBootstrapFile(ctx, cid)
	if err != nil {
		return nil, cid, err
	}
	data, found, err := m.services().rt.readConfig(ctx, cid)
	if err != nil {
		return nil, cid, fmt.Errorf("read %s: %w", podsvc.ConfigPath, err)
	}
	cfg, perr := podsvc.ParseContext(ctx, data)
	return []model.BootFile{b, servicesBootFile(data, found, cfg, perr == nil)}, cid, nil
}

// BootContainerRunning reports whether containerID is still the Pod's running
// container.
func (m *SandboxManager) BootContainerRunning(ctx context.Context, pod model.Pod, containerID string) bool {
	cid, err := m.runningContainer(ctx, pod)
	return err == nil && cid != "" && cid == containerID
}

// RunApprovedBoot runs a start-up file the owner has just approved in the
// container that held it back. The bytes in f run, whatever is in the Pod's
// file now. It waits for bootstrap.sh to end, so give it a context of its own.
func (m *SandboxManager) RunApprovedBoot(ctx context.Context, pod model.Pod, cid string, f model.BootFile) error {
	var err error
	if f.Kind == model.BootFileServices {
		err = m.services().startApproved(ctx, pod, cid, f.Content)
	} else {
		err = m.runApprovedBootstrap(ctx, pod, cid, f)
	}
	if err != nil && m.getPodState(podKey(pod)).checkNotDeleted() != nil {
		return model.ErrPodDeleted // whatever went wrong, there is no next start
	}
	if errors.Is(err, errBootContainerGone) {
		return err
	}
	if err != nil {
		m.setBootFailed(cid, f.Kind, true)
		return err
	}
	m.setBootFailed(cid, f.Kind, false)
	return nil
}

// errBootContainerGone: the next start runs the approved file.
var errBootContainerGone = errors.New("the Pod's container was replaced meanwhile; the file runs at the next start")

func (m *SandboxManager) runApprovedBootstrap(ctx context.Context, pod model.Pod, cid string, f model.BootFile) error {
	ps := m.getPodState(podKey(pod))
	path, err := func() (string, error) {
		lctx, unlock := ps.lock(ctx)
		defer unlock()
		// Asked of the engine: after a Ratchet restart ps may not know the
		// container yet.
		if now, err := m.runningContainer(lctx, pod); err != nil {
			return "", err
		} else if now != cid {
			return "", errBootContainerGone
		}
		if err := m.checkPrevBootstrap(lctx, cid); err != nil {
			return "", err
		}
		path, err := m.installBootstrap(lctx, cid, f)
		if err == nil {
			// Not under ps.mu for the script's minutes: the Pod is in use.
			// checkPrevBootstrap keeps another bootstrap.sh out meanwhile.
			m.bootExecMu.Lock()
			if m.bootApproved == nil {
				m.bootApproved = map[string]bool{}
			}
			m.bootApproved[cid] = true
			m.bootExecMu.Unlock()
		}
		return path, err
	}()
	if err != nil {
		return err
	}
	defer func() {
		m.bootExecMu.Lock()
		delete(m.bootApproved, cid)
		m.bootExecMu.Unlock()
	}()
	m.forgetBootUnrun(map[string]bool{cid: true}) // it runs now
	return m.runBootstrapScript(ctx, pod, cid, approvedBootstrapCmd(bootstrapScriptTimeout, path))
}

// gatedServices reports whether the Pod's services.toml needs approval.
func (sv *serviceSupervisor) gatedServices(ctx context.Context, pod model.Pod) (BootGate, error) {
	if sv.gate == nil {
		return nil, nil
	}
	g := sv.gate()
	if g == nil {
		return nil, nil
	}
	gated, err := g.BootGated(ctx, pod)
	if err != nil || !gated {
		return nil, err
	}
	return g, nil
}

// mayAutostartLocked reports whether the services file just loaded (f) may
// start its services at this boot, and notes on each why not.
func (sv *serviceSupervisor) mayAutostartLocked(ctx context.Context, p *podServices, f model.BootFile) (bool, error) {
	g, err := sv.gatedServices(ctx, p.pod)
	if err != nil {
		return false, err
	}
	if g == nil {
		return true, nil
	}
	v, err := g.CheckBoot(ctx, p.pod, p.cid, f)
	if err != nil {
		return false, err
	}
	if v.Held != "" {
		for _, s := range p.cfg.Services {
			if st := p.svcs[s.Name]; p.autostarts(s) && st != nil && !st.live() {
				st.held, st.msg = true, svcHeldMsg(v.Held)
			}
		}
	}
	return v.Run, nil
}

func svcHeldMsg(state string) string {
	switch state {
	case "":
		return "not started with the Pod, because " + podsvc.ConfigPath + " was not approved then; it starts at the next Pod start"
	case model.BootHeldDenied:
		return "not started: the Pod owner denied this " + podsvc.ConfigPath
	}
	return "not started: " + podsvc.ConfigPath + " is not approved yet; the Pod owner has to approve it"
}

// noteHeld is NoteBootDecision for the services.
func (sv *serviceSupervisor) noteHeld(ctx context.Context, pod model.Pod, state string) {
	p := sv.get(pod)
	if state != model.BootHeldDenied {
		p.modeAt.Store(sv.now().UnixNano())
		p.modeGen.Store(sv.modeGens.Add(1)) // ends the approvals of cards
	}
	if err := p.mu.LockCtx(ctx); err != nil {
		return
	}
	changed := p.setHeldMsgLocked(state)
	ev := sv.eventLocked(p)
	p.mu.Unlock()
	if changed {
		sv.send(ev)
	}
}

// setHeldMsgLocked gives the held services the message for state.
func (p *podServices) setHeldMsgLocked(state string) (changed bool) {
	for _, s := range p.svcs {
		if s.held && !s.live() {
			s.msg, changed = svcHeldMsg(state), true
		}
	}
	return changed
}

// anyHeld reports whether a service still waits that a start of container cid
// held back.
func (sv *serviceSupervisor) anyHeld(ctx context.Context, pod model.Pod, cid string) bool {
	p := sv.get(pod)
	if err := p.mu.LockCtx(ctx); err != nil {
		return false
	}
	defer p.mu.Unlock()
	if p.cid != cid {
		return false
	}
	for _, s := range p.svcs {
		if s.held && !s.live() {
			return true
		}
	}
	return false
}

// noteHeldAgainLocked marks, after a Ratchet restart, the services that the
// container's start held back: the gate remembers the file.
func (sv *serviceSupervisor) noteHeldAgainLocked(ctx context.Context, p *podServices) {
	g, err := sv.gatedServices(ctx, p.pod)
	if err != nil || g == nil {
		return
	}
	for _, h := range g.HeldBoot(ctx, p.pod, p.cid) {
		if h.Kind != model.BootFileServices {
			continue
		}
		for _, s := range p.svcs {
			if s.spec.Autostart && !s.orphan && s.state == podsvc.StateStopped {
				s.held, s.msg = true, svcHeldMsg(h.State)
			}
		}
	}
}

// ErrStartupNotApproved: in mode "all", the services file is not the one the
// owner approved, so a person cannot start or reload services from it either.
var ErrStartupNotApproved = errors.New(podsvc.ConfigPath + " is not approved: the Pod owner has to approve it first (Startup files)")

// checkManualLocked is the gate of a start, restart or reload that a person
// asked for. In mode "all" it reads the file once, asks the owner about content
// that is not approved, and returns ErrStartupNotApproved for it, else the
// approved content. one is set for a single service, which the file need not
// autostart.
func (sv *serviceSupervisor) checkManualLocked(ctx context.Context, p *podServices, one bool) (gated bool, cfg podsvc.Config, found bool, err error) {
	g, err := sv.gatedServices(ctx, p.pod)
	if err != nil {
		return true, cfg, false, err
	}
	if g == nil {
		return false, cfg, false, nil
	}
	cfg, data, found, err := sv.readConfigLocked(ctx, p)
	if err != nil {
		return true, cfg, found, err
	}
	f := servicesBootFile(data, found, cfg, true)
	if one {
		f.Runs = len(cfg.Services) > 0
	}
	v, err := g.CheckBoot(ctx, p.pod, p.cid, f)
	if err != nil {
		return true, cfg, found, err
	}
	if v.Held != "" {
		p.setHeldMsgLocked(v.Held) // a denied file can have changed since
		return true, cfg, found, ErrStartupNotApproved
	}
	return true, cfg, found, nil
}

// mayRestartLocked reports whether s, whose restart is due, may start again. In
// mode "all" its definition has to be one the owner approved, checked now: it
// may come from a file that was changed since, or from before the mode was
// turned on. While that cannot be told, the restart waits.
func (sv *serviceSupervisor) mayRestartLocked(ctx context.Context, p *podServices, s *svcState) bool {
	g, err := sv.gatedServices(ctx, p.pod)
	if err == nil && g == nil {
		return true
	}
	if err == nil {
		if a := s.approved; a != nil && a.gen == p.modeGen.Load() && a.def.Equal(s.spec) {
			return true
		}
		var data []byte
		if data, err = g.ApprovedBootContent(ctx, p.pod, model.BootFileServices); err == nil {
			var cfg podsvc.Config
			if cfg, err = podsvc.ParseContext(ctx, data); err == nil || isParseError(err) {
				if def, ok := cfg.Service(s.spec.Name); err == nil && ok && def.Equal(s.spec) {
					return true
				}
				s.state = podsvc.StateExited
				s.next = time.Time{}
				s.msg = "not restarted: its definition is not in the approved " + podsvc.ConfigPath
				return false
			}
		}
	}
	s.next = sv.now().Add(svcBackoffMax)
	s.msg = "restart waits: cannot tell whether it is approved: " + cleanMsg(err.Error())
	return false
}

// approvalGen is the modeGen for which the approval of a verified call counts:
// call it first, before anything that waits. An approval that was given before
// the last change of the mode, and only now gets its turn, counts for none. When
// that change was is not kept: an approval from before Ratchet started, or before
// the workspace was made anew, is taken for one from before it. So is one from the
// future: the clock was set back since.
func (sv *serviceSupervisor) approvalGen(ctx context.Context, pod model.Pod) int64 {
	p := sv.get(pod)
	gen := p.modeGen.Load()
	if t, ok := podsvc.ApprovalTime(ctx); ok && (t.UnixNano() <= p.modeAt.Load() || t.After(sv.now())) {
		return -1
	}
	return gen
}

// noteApprovedLocked records the definitions of a call the owner approved when
// modeGen was gen.
func (sv *serviceSupervisor) noteApprovedLocked(p *podServices, gen int64, defs ...podsvc.Service) {
	for _, d := range defs {
		if s := p.svcs[d.Name]; s != nil {
			s.approved = &approvedDef{d, gen}
		}
	}
}

// startApproved applies the approved services file and starts its autostart
// services in container cid.
func (sv *serviceSupervisor) startApproved(ctx context.Context, pod model.Pod, cid string, data []byte) error {
	cfg, err := podsvc.ParseContext(ctx, data)
	if err != nil {
		return err
	}
	now, err := sv.running(ctx, pod)
	if err != nil {
		return err
	}
	if now != cid {
		return errBootContainerGone
	}
	p := sv.get(pod)
	if err := p.mu.LockCtx(ctx); err != nil {
		return err
	}
	p.pod = pod
	sv.syncWithVerifiedConfigLocked(ctx, p, cid, cfg)
	errs := []error{sv.applyConfigLocked(ctx, p, cfg, true)}
	for _, s := range cfg.Services {
		// Those the held start left stopped; applyConfigLocked started only
		// new and changed ones.
		if st := p.svcs[s.Name]; p.autostarts(s) && st != nil && st.state == podsvc.StateStopped {
			errs = append(errs, sv.startLocked(ctx, p, s.Name, true))
		}
	}
	p.importBoot = false
	ev := sv.eventLocked(p)
	p.mu.Unlock()
	sv.send(ev)
	return errors.Join(errs...)
}
