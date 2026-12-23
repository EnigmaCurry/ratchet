package sandbox

import (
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
	// BootApproved is the comparison alone.
	BootApproved(ctx context.Context, pod model.Pod, f model.BootFile) (bool, error)
}

// SetBootGate installs the gate. Set it before any Pod can start; without one
// start-up files always run.
func (m *SandboxManager) SetBootGate(g BootGate) {
	m.bootGateMu.Lock()
	m.bootGate = g
	m.bootGateMu.Unlock()
}

func (m *SandboxManager) getBootGate() BootGate {
	m.bootGateMu.RLock()
	defer m.bootGateMu.RUnlock()
	return m.bootGate
}

// setBootHeld records why container cid did not run a start-up file, or with
// state "" that nothing is held back.
func (m *SandboxManager) setBootHeld(cid, kind, state, detail string) {
	m.bootHeldMu.Lock()
	defer m.bootHeldMu.Unlock()
	if state == "" {
		delete(m.bootHeld[cid], kind)
		return
	}
	if m.bootHeld == nil {
		m.bootHeld = map[string]map[string]model.BootHeld{}
	}
	if m.bootHeld[cid] == nil {
		m.bootHeld[cid] = map[string]model.BootHeld{}
	}
	m.bootHeld[cid][kind] = model.BootHeld{Kind: kind, Path: model.BootFilePath(kind), State: state, Detail: detail}
}

// bootHeldFor lists the start-up files container cid did not run.
func (m *SandboxManager) bootHeldFor(cid string) []model.BootHeld {
	m.bootHeldMu.Lock()
	defer m.bootHeldMu.Unlock()
	var out []model.BootHeld
	for _, kind := range []string{model.BootFileBootstrap, model.BootFileServices} {
		if h, ok := m.bootHeld[cid][kind]; ok {
			out = append(out, h)
		}
	}
	return out
}

// NoteBootDenied updates the status of a held start-up file the owner denied.
func (m *SandboxManager) NoteBootDenied(cid, kind string) {
	m.bootHeldMu.Lock()
	_, held := m.bootHeld[cid][kind]
	m.bootHeldMu.Unlock()
	if held {
		m.setBootHeld(cid, kind, model.BootHeldDenied, "")
	}
}

func (m *SandboxManager) forgetBootHeld(ids map[string]bool) {
	m.bootHeldMu.Lock()
	defer m.bootHeldMu.Unlock()
	for id := range ids {
		delete(m.bootHeld, id)
	}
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

// bootInstallDir holds the copies of approved bootstrap.sh contents that run.
// Root owns it, on the container's own disk, so the bot cannot change a copy.
const bootInstallDir = "/var/lib/ratchet-boot"

// bootstrapInstallScript writes the approved bootstrap.sh ($2, base64) to
// bootInstallDir/<its SHA-256, $1>/bootstrap.sh, refusing any other content,
// and a directory that root does not own alone.
const bootstrapInstallScript = `# ratchet-bootstrap-install
set -eu
umask 022
d=` + bootInstallDir + `
mkdir -p "$d/$1"
for x in "$d" "$d/$1"; do
  [ ! -L "$x" ] && [ "$(stat -c %u:%a "$x")" = 0:755 ] || { echo "$x is not a directory of root's own" >&2; exit 1; }
done
t=$(mktemp "$d/$1/.new.XXXXXX")
printf %s "$2" | base64 -d > "$t"
h=$(sha256sum < "$t")
[ "${h%% *}" = "$1" ] || { rm -f "$t"; echo "the copy does not have the approved hash" >&2; exit 1; }
chmod 0555 "$t"
mv -f "$t" "$d/$1/bootstrap.sh"`

// installBootstrap puts the approved content in place and returns its path.
func (m *SandboxManager) installBootstrap(ctx context.Context, cid string, f model.BootFile) (string, error) {
	sha := f.SHA256()
	ec := rootShellExec(bootstrapInstallScript, sha, base64.StdEncoding.EncodeToString(f.Content))
	ec.AttachStdout, ec.AttachStderr = true, true
	ictx, cancel := context.WithTimeout(ctx, serverExecTimeout)
	defer cancel()
	stdout, stderr, code, err := m.execInContainer(ictx, cid, ec, false)
	if err != nil {
		return "", fmt.Errorf("install the approved bootstrap.sh: %w", err)
	}
	if code != 0 {
		return "", fmt.Errorf("install the approved bootstrap.sh: exit %d: %s", code, cleanMsg(stderr))
	}
	if err := checkRootExec(ec, []byte(stdout), "bootstrap.sh install"); err != nil {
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

// bootstrapStageC picks the command of bootstrap's stage C: today's launcher,
// or in mode "all" the approved copy, or nil when nothing may run (which is
// not a failure: the Pod starts without it). Caller holds ps.mu.
func (m *SandboxManager) bootstrapStageC(ctx context.Context, pod model.Pod, cid string) ([]string, error) {
	gate := m.getBootGate()
	if gate != nil {
		gated, err := gate.BootGated(ctx, pod)
		if err != nil {
			return nil, fmt.Errorf("bootstrap: cannot tell whether bootstrap.sh needs approval: %w", err)
		}
		if gated {
			f, err := m.readBootstrapFile(ctx, cid)
			if err != nil {
				return nil, err
			}
			v, err := gate.CheckBoot(ctx, pod, cid, f)
			if err != nil {
				return nil, fmt.Errorf("bootstrap: check approval of bootstrap.sh: %w", err)
			}
			m.setBootHeld(cid, f.Kind, v.Held, f.Problem)
			if !v.Run {
				return nil, nil
			}
			path, err := m.installBootstrap(ctx, cid, f)
			if err != nil {
				return nil, err
			}
			return approvedBootstrapCmd(bootstrapScriptTimeout, path), nil
		}
	}
	m.setBootHeld(cid, model.BootFileBootstrap, "", "")
	return bootstrapScriptCmd(bootstrapScriptTimeout), nil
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
// would. It never boots the Pod: running is false when it is asleep.
func (m *SandboxManager) ReadBootFiles(ctx context.Context, pod model.Pod) (files []model.BootFile, running bool, err error) {
	cid, err := m.runningContainer(ctx, pod)
	if err != nil || cid == "" {
		return nil, false, err
	}
	b, err := m.readBootstrapFile(ctx, cid)
	if err != nil {
		return nil, true, err
	}
	data, found, err := m.services().rt.readConfig(ctx, cid)
	if err != nil {
		return nil, true, fmt.Errorf("read %s: %w", podsvc.ConfigPath, err)
	}
	cfg, perr := podsvc.ParseContext(ctx, data)
	return []model.BootFile{b, servicesBootFile(data, found, cfg, perr == nil)}, true, nil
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
	if errors.Is(err, errBootContainerGone) {
		return err
	}
	if err != nil {
		m.setBootHeld(cid, f.Kind, model.BootHeldFailed, "")
		return err
	}
	m.setBootHeld(cid, f.Kind, "", "")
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
		sv.noteHeld(p.cid, "", "")
		return true, nil
	}
	v, err := g.CheckBoot(ctx, p.pod, p.cid, f)
	if err != nil {
		return false, err
	}
	sv.noteHeld(p.cid, v.Held, f.Problem)
	if v.Held != "" {
		msg := "not started: " + podsvc.ConfigPath + " is not approved yet; the Pod owner has to approve it"
		if v.Held == model.BootHeldDenied {
			msg = "not started: the Pod owner denied this " + podsvc.ConfigPath
		}
		for _, s := range p.cfg.Services {
			if st := p.svcs[s.Name]; s.Autostart && st != nil && !st.live() {
				st.msg = msg
			}
		}
	}
	return v.Run, nil
}

func (sv *serviceSupervisor) noteHeld(cid, state, detail string) {
	if sv.held != nil {
		sv.held(cid, state, detail)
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
		if st := p.svcs[s.Name]; s.Autostart && st != nil && st.state == podsvc.StateStopped {
			errs = append(errs, sv.startLocked(ctx, p, s.Name, true))
		}
	}
	ev := sv.eventLocked(p)
	p.mu.Unlock()
	sv.send(ev)
	return errors.Join(errs...)
}
