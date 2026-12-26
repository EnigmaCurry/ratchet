package sandbox

import (
	"archive/tar"
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"math"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/EnigmaCurry/ratchet/internal/config"
	"github.com/EnigmaCurry/ratchet/internal/model"
	"github.com/EnigmaCurry/ratchet/internal/podsvc"
	"github.com/google/uuid"
)

const (
	workspaceDir  = "/workspace"
	cipherDir     = "/var/lib/ratchet-cipher"
	globalSkills  = "/opt/ratchet/skills"
	builtinSkills = "/opt/ratchet/builtin-skills"
	procsDir      = "/workspace/.ratchet/procs"

	// webTermTmuxSocket is the dedicated pod-wide tmux socket inside the
	// container used by the interactive web terminal.
	webTermTmuxSocket = "/tmp/ratchet-webterm.sock"

	// sandboxUserSpec is the unprivileged uid:gid every Pod container and its
	// bot/file/terminal execs run as. sandboxRootUserSpec is reserved for the
	// two hardened root setup execs: the gocryptfs mount and the one-time
	// unencrypted-volume ownership migration.
	sandboxUserSpec     = "1000:1000"
	sandboxRootUserSpec = "0:0"
)

// PodKeyring provides zero-knowledge in-memory DEK lookup (refreshing sliding
// activity) and non-touching lock-state inspection for encrypted Pods.
type PodKeyring interface {
	GetPodDEK(podID string) ([]byte, bool)
	TouchPod(podID string)
	PodLockState(pod model.Pod) (locked bool, unlockedUntil *time.Time)
}

var safeProcID = regexp.MustCompile(`^[a-zA-Z0-9_-]+$`)

// Compile-time assertion that SandboxManager satisfies the model interface.
var _ model.SandboxManager = (*SandboxManager)(nil)

// Compile-time assertion that SandboxManager also exposes zero-exposure secret
// preflight/write capabilities without widening model.SandboxManager.
var _ model.SecretWorkspaceAccessor = (*SandboxManager)(nil)

// SandboxManager implements model.SandboxManager over a pure-Go Docker client.
type SandboxManager struct {
	docker *DockerClient
	cfg    config.Config

	mu   sync.Mutex
	pods map[string]*podState

	// bootExecs maps a container ID to the exec ID of its bootstrap.sh run
	// (bootstrap's stage C) whose wait ended before the exec did (the
	// caller's ctx ended, the attach broke): bootstrap never starts another
	// while that one still runs (backlog #126). In memory only: after a
	// control-plane restart a bootstrap.sh still running is not known, and
	// a later bootstrap of that container may start beside it.
	bootExecMu sync.Mutex
	bootExecs  map[string]string
	// bootApproved marks the containers in which runApprovedBootstrap is
	// running a bootstrap.sh. Guarded by bootExecMu.
	bootApproved map[string]bool

	// Approval of start-up files (bootgate.go). bootFailed lists, by
	// container, the approved ones that failed; its mutex is a leaf lock.
	bootGateMu   sync.RWMutex
	bootGate     BootGate
	bootFailedMu sync.Mutex
	bootFailed   map[string]map[string]bool
	// bootUnrun is, by Pod key, the container that held bootstrap.sh back when
	// mode "all" was turned off (KeepBootUnrun). Guarded by bootFailedMu.
	bootUnrun map[string]string

	exitCbMu sync.RWMutex
	exitCb   func(model.ProcessExitNotice)

	// monSeq numbers background shell monitors (m1, m2, ...).
	monSeq atomic.Uint64
	// monitorCb receives MonitorNotice events from streaming monitors.
	monitorCbMu sync.RWMutex
	monitorCb   func(model.MonitorNotice)

	// procWarn rate-limits the warnings for tampered or unreadable proc
	// files (procfile.go).
	procWarn procWarnLimiter

	vmCbMu sync.RWMutex
	vmCb   func(model.PodVMStatus)

	keyringMu sync.RWMutex
	keyring   PodKeyring

	procSeq atomic.Int64

	reapOnce sync.Once

	rtMu     sync.Mutex
	rtCached bool
	rtInfo   RuntimeInfo
	// rtRetryAt, when set, is when a failed GET /info probe (whose Docker
	// fallback is in rtInfo) may be tried again; a failure is never cached
	// for good.
	rtRetryAt time.Time
	// rtLastKind is the engine kind last identified by a probe (not by the
	// RATCHET_CONTAINER_RUNTIME override), kept when a later probe fails.
	rtLastKind string
	// rtHost is what the engine last said that its host has, 0 for what it never said.
	rtHost         podCaps
	hostWarned     sync.Map // of warnAboveHost
	podmanWarnOnce sync.Once
	// overrideWarnOnce logs once that RATCHET_CONTAINER_RUNTIME=docker
	// disagrees with a probe that identified Podman.
	overrideWarnOnce sync.Once

	// derivedMu guards derivedPurged and derivedBuilt (derivedImageTrusted).
	derivedMu     sync.Mutex
	derivedPurged bool
	derivedBuilt  map[string]bool

	// selinuxMu guards the last SELinux probe of the engine host
	// (encrypted_selinux.go).
	selinuxMu      sync.Mutex
	selinuxAt      time.Time
	selinuxEnabled bool
	selinuxErr     error

	quotaMu         sync.RWMutex
	userQuotaLookup func(ctx context.Context, userID string) (UserQuota, error)
	podLookup       func(ctx context.Context, podID string) (model.Pod, error) // under quotaMu
	runningMu       sync.Mutex
	runningPods     map[string]runningPodUsage
	runningSeq      uint64
	stopping        bool // endLateUpdates was called
	podLister       func(ctx context.Context) ([]model.Pod, error)
	counting        chan struct{} // held by the one call that counts (countRunningPods)
	counted         atomic.Bool
	recounting      atomic.Bool // the reaper has them counted (adoptRunningPods)

	// Volume usage measurement state (volume_usage.go), guarded by volUsageMu.
	volUsageMu       sync.Mutex
	volUsage         map[string]*volumeUsageState
	volUsageGlobal   chan struct{}
	volUsageUser     map[string]*volumeUsageUserSlot
	volUsageUserLast map[string]time.Time

	// Pod services supervisor (services.go), created on first use.
	svcOnce sync.Once
	svc     *serviceSupervisor
	svcCbMu sync.RWMutex
	svcCb   func(podsvc.Event)
}

// runtimeProbeRetry is how long a failed GET /info probe's Docker fallback
// is served before the probe is tried again.
const runtimeProbeRetry = 30 * time.Second

// runtimeProbeTimeout bounds one engine probe (GET /info plus GET /version).
const runtimeProbeTimeout = 10 * time.Second

// RuntimeInfo returns cached container engine metadata probed from GET /info,
// honoring any explicit RATCHET_CONTAINER_RUNTIME override and gracefully
// falling back to Docker defaults when /info is blocked by docker-socket-proxy.
//
// The engine's kind shapes containers (UseInit, the crypt helper's MAC
// options, no-new-privileges on Pods), so it is identified with care:
//
//   - Podman's /info body carries no marker of its own (ServerVersion is a
//     bare "6.2.1"); only its Server and Libpod-API-Version headers do, and a
//     proxy may strip them. So when /info looks like Docker, GET /version is
//     asked too, and its "Podman Engine" component is believed.
//   - When /info fails, GET /version alone identifies the engine.
//   - The probe runs on the caller's context values without its
//     cancellation, bounded by runtimeProbeTimeout, so a request whose client
//     went away does not record a failed probe.
//   - A failed re-probe keeps the kind last identified (the engine does not
//     change under a running daemon) rather than falling back to unknown.
func (m *SandboxManager) RuntimeInfo(ctx context.Context) RuntimeInfo {
	m.rtMu.Lock()
	if m.rtCached && (m.rtRetryAt.IsZero() || time.Now().Before(m.rtRetryAt)) {
		info := m.rtInfo
		m.rtMu.Unlock()
		return info
	}
	m.rtMu.Unlock()

	pctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), runtimeProbeTimeout)
	defer cancel()
	info, err := m.docker.InspectRuntime(pctx)
	var retryAt time.Time
	if err != nil {
		info = DefaultDockerRuntimeInfo()
		retryAt = time.Now().Add(runtimeProbeRetry)
		// GET /info is blocked or failed: identify the engine from GET
		// /version so a Podman behind a proxy is not taken for Docker.
		if kind, kerr := m.docker.ProbeRuntimeKind(pctx); kerr == nil {
			info.Kind = kind
			info.KindKnown = true
		}
	} else if !info.IsPodman() {
		// /info named no Podman, which a header-stripping proxy would hide.
		if kind, kerr := m.docker.ProbeRuntimeKind(pctx); kerr == nil && kind == "podman" {
			info.Kind = "podman"
		}
	}

	m.rtMu.Lock()
	if !info.KindKnown && m.rtLastKind != "" {
		info.Kind = m.rtLastKind
		info.KindKnown = true
	}
	if info.KindKnown {
		m.rtLastKind = info.Kind
	}
	m.rtMu.Unlock()

	if info.KindKnown {
		info.ProbedKind = info.Kind
	}
	switch strings.ToLower(strings.TrimSpace(m.cfg.ContainerRuntime)) {
	case "podman":
		info.Kind = "podman"
		info.KindKnown = true
	case "docker":
		if info.ProbedKind == "podman" {
			m.overrideWarnOnce.Do(func() {
				log.Printf("ratchet [WARN] RATCHET_CONTAINER_RUNTIME=docker, but the container engine at %s identifies itself as Podman; containers are shaped for Docker as configured", m.cfg.DockerHost)
			})
		}
		info.Kind = "docker"
		info.KindKnown = true
	}

	m.rtMu.Lock()
	if info.CPUs > 0 {
		m.rtHost.cpus = float64(info.CPUs)
	}
	if mb := info.MemoryBytes >> 20; mb > 0 {
		m.rtHost.memoryMB = mb
	}
	m.rtInfo = info
	m.rtCached = true
	m.rtRetryAt = retryAt
	m.rtMu.Unlock()

	if info.IsPodman() {
		m.podmanWarnOnce.Do(func() {
			log.Printf("ratchet [WARN] Podman container backend is EXPERIMENTAL (host=%s, rootless=%v); Docker is the primary supported backend and cgroup limits may behave differently", m.cfg.DockerHost, info.Rootless)
		})
	}
	return info
}

// refuseEncryptedBootLocked removes an encrypted Pod's containers (helper
// first) and firewall sidecar, leaving its volume alone, and reports the
// refusal in its VM status. Caller must hold ps.mu.
func (m *SandboxManager) refuseEncryptedBootLocked(ctx context.Context, ps *podState, pod model.Pod, uerr error) {
	locked, _ := m.podLockState(pod)
	m.stopCryptHelperLocked(ctx, pod, locked)
	_ = m.dropContainerLocked(ctx, ps, pod)
	m.removePodFirewallLocked(ctx, ps, pod)
	ps.idleSince = nil
	resetStatsLocked(ps)
	m.fireBootErrorLocked(pod, uerr)
}

// fireBootErrorLocked reports why a Pod could not boot (e.g. its encrypted
// workspace's helper failed) in its VM status. Caller must hold ps.mu.
func (m *SandboxManager) fireBootErrorLocked(pod model.Pod, uerr error) {
	st := m.reapedStatus(pod)
	st.Error = uerr.Error()
	m.fireVMStatus(st)
}

type podState struct {
	key string // podKey, also before pod is known
	mu  waitMutex
	// buildMu serializes per-Pod derived image builds without holding ps.mu
	// across long network apt builds. Lock hierarchy: ps.mu (optional) -> ps.buildMu;
	// never acquire ps.mu while holding ps.buildMu.
	buildMu sync.Mutex
	cdpMu   waitMutex
	// shaderSlot is a one-slot semaphore serializing shader renders
	// (RenderShaderPage) per Pod, so a waiter can give up when its ctx ends.
	// Created by getPodState; never held while waiting for ps.mu.
	shaderSlot  chan struct{}
	cdpPort     int
	pod         model.Pod
	containerID string
	// bootPending is set when bootstrap failed on a fresh boot of
	// containerID (backlog #126), which is kept running so the bot can
	// still fix /workspace/etc/bootstrap.sh; see resumePendingBootLocked.
	bootPending *pendingBoot
	// staging counts the exports and imports whose archive can be in
	// /workspace/.ratchet; without one, bootstrap removes what is there.
	staging atomic.Int32
	// The rules fwPolicyJSON were loaded into the sidecar fwContainerID in its run that
	// started at fwStartedAt: another one has none.
	fwContainerID string
	fwStartedAt   string
	fwPolicyJSON  string
	// fwGivenUp are the loads into the sidecar fwGivenUpIn that it can still carry out.
	fwGivenUp   []string
	fwGivenUpIn string
	// firewall is the Pod's firewall policy as it was read from the store last, nil before
	// that (withStoredFirewallLocked).
	firewall    **model.PodEgressPolicy
	activeTurns int
	idleSince   *time.Time
	jobs        map[string]*bgJob

	// monMu guards monitors (background shell monitors). It is a leaf lock,
	// never held while ps.mu is held, so listing/stopping/cancelling a monitor
	// never deadlocks with a holder of ps.mu. monitors is keyed by monitor ID.
	monMu    sync.Mutex
	monitors map[string]*podMonitor

	// pendingBotRenames holds queued /workspace/bots/<old> -> <new> directory
	// renames to replay on the next boot (when the container is reaped/stopped
	// or the encrypted workspace is locked). Each entry is [oldName, newName].
	pendingBotRenames [][2]string

	// hardeningWarned records that a freshly created Pod container already
	// failed its own hardening check once (warnHardeningMismatchLocked).
	hardeningWarned bool

	// monitoring, reaping and statting are set while a monitorPod, reapPod
	// or statsPod pass runs for this Pod (startPodPasses).
	monitoring atomic.Bool
	reaping    atomic.Bool
	statting   atomic.Bool

	// removals counts RemovePodResources calls that delete the Pod for good.
	// While it is not 0, nothing is created for the Pod (checkNotDeleted).
	removals atomic.Int32

	// detachGen counts DetachEncryptedWorkspace calls, made without ps.mu:
	// a boot that read the DEK before one undoes its own mount.
	detachGen atomic.Uint64

	// Holder aborts (see lock and abortHolders), guarded by abortMu, a leaf
	// lock: abortCtx is the context every ps.mu holder's ctx also ends with;
	// it stays cancelled while aborting > 0 (a teardown waits for ps.mu).
	abortMu     sync.Mutex
	abortCtx    context.Context
	abortCancel context.CancelFunc
	aborting    int

	// Container stats delta state (last sample) for CPU percent computation.
	lastCPUTotal   uint64
	lastCPUSystem  uint64
	lastStatsAt    time.Time
	lastCPUPercent float64
	lastCPUCores   int
	lastMemBytes   uint64
	lastMemLimit   uint64
	lastSampledAt  *time.Time

	// Per-process CPU delta samples keyed by "<pid>:<starttime>".
	procSamples map[string]procCPUSample

	// The execs of procTopScript that may still run, by their id.
	topExecs map[string]*topExec
	// What the last list of procTopScript had, nil if it could not make one: only these
	// can be killed by their PID (KillPodPID). Not guarded by mu.
	listed atomic.Pointer[listedProcs]
}

// listedProcs are the PIDs, as in the container, of a list of its processes.
type listedProcs struct {
	containerID string
	pids        map[int]bool
}

// lock takes ps.mu and returns ctx bound to the Pod's holder aborts: the
// returned context also ends when a teardown (ResetPodVM, as on a Lock, or
// RemovePodResources) starts waiting for ps.mu, so a holder stuck in the
// engine (a ReadFile of a FIFO the bot planted) gives up at once instead of
// when its own ctx expires. unlock cancels that context and releases ps.mu.
// Use the returned context only while holding ps.mu. What is removed with it has the
// time of one operation (removalContext).
func (ps *podState) lock(ctx context.Context) (context.Context, func()) {
	ps.mu.Lock()
	ps.abortMu.Lock()
	if ps.abortCtx == nil {
		ps.abortCtx, ps.abortCancel = context.WithCancel(context.Background())
	}
	abort := ps.abortCtx
	ps.abortMu.Unlock()
	hctx, cancel := context.WithCancel(ctx)
	stop := context.AfterFunc(abort, cancel)
	hctx, done := withRemovalTime(hctx)
	return hctx, func() {
		done()
		stop()
		cancel()
		ps.mu.Unlock()
	}
}

// abortHolders cancels the contexts of the Pod's current ps.mu holders (and
// of any that take ps.mu before done is called), then returns done, to be
// called once the caller holds ps.mu. Call it before waiting for ps.mu.
func (ps *podState) abortHolders() (done func()) {
	ps.abortMu.Lock()
	ps.aborting++
	if ps.abortCtx == nil {
		ps.abortCtx, ps.abortCancel = context.WithCancel(context.Background())
	}
	ps.abortCancel()
	ps.abortMu.Unlock()
	return func() {
		ps.abortMu.Lock()
		defer ps.abortMu.Unlock()
		if ps.aborting--; ps.aborting == 0 {
			ps.abortCtx, ps.abortCancel = nil, nil
		}
	}
}

// onTeardown has the next teardown, or one that waits already, call f. stop ends that. Caller
// must hold ps.mu, by ps.lock.
func (ps *podState) onTeardown(f func()) (stop func() bool) {
	ps.abortMu.Lock()
	defer ps.abortMu.Unlock()
	if ps.abortCtx == nil { // one gave up waiting meanwhile
		ps.abortCtx, ps.abortCancel = context.WithCancel(context.Background())
	}
	return context.AfterFunc(ps.abortCtx, f)
}

// lockForTeardown takes ps.mu for a teardown of pod, whose holders give up now. One who
// does not let go of it until ctx, a removalContext, ends is not waited for.
func (ps *podState) lockForTeardown(ctx context.Context, pod model.Pod) error {
	doneAborting := ps.abortHolders()
	defer doneAborting()
	if err := ps.mu.lockWithin(ctx); err != nil {
		return fmt.Errorf("sandbox: Pod %q is still in use, try again later: %w", podKey(pod), err)
	}
	return nil
}

// tearingDown reports whether a teardown is aborting the Pod's ps.mu
// holders (abortHolders).
func (ps *podState) tearingDown() bool {
	ps.abortMu.Lock()
	defer ps.abortMu.Unlock()
	return ps.aborting > 0
}

// procCPUSample is one per-process cumulative CPU observation.
type procCPUSample struct {
	cpuSec float64
	at     time.Time
}

type bgJob struct {
	ProcID       string
	PodID        string
	PodSlug      string
	BotID        string
	Command      string
	LogPath      string
	NotifyOnExit bool
	StartedAt    time.Time
	FinishedAt   *time.Time
	ExitCode     *int
}

// NewManager builds a SandboxManager for the given daemon config.
func NewManager(cfg config.Config) (*SandboxManager, error) {
	dc, err := NewDockerClient(cfg.DockerHost)
	if err != nil {
		return nil, err
	}
	if cfg.InstanceID != "" {
		dc.instanceLabels = map[string]string{InstanceLabel: cfg.InstanceID}
	}
	return &SandboxManager{docker: dc, cfg: cfg, pods: map[string]*podState{}}, nil
}

// InstanceLabel is the label every container, volume, network and derived
// per-Pod image the manager creates carries, set to config.Config.InstanceID (when one is configured),
// so a host's resources can be told apart by instance.
const InstanceLabel = "ratchet.instance"

// SetKeyring attaches the zero-knowledge in-memory Pod keyring used to mount
// gocryptfs encrypted Pod workspaces.
func (m *SandboxManager) SetKeyring(kr PodKeyring) {
	m.keyringMu.Lock()
	m.keyring = kr
	m.keyringMu.Unlock()
}

func (m *SandboxManager) getKeyring() PodKeyring {
	m.keyringMu.RLock()
	kr := m.keyring
	m.keyringMu.RUnlock()
	return kr
}

func (m *SandboxManager) getPodDEK(pod model.Pod) ([]byte, error) {
	if !pod.Encrypted {
		return nil, nil
	}
	kr := m.getKeyring()
	if kr == nil {
		return nil, model.ErrPodLocked
	}
	dek, ok := kr.GetPodDEK(pod.ID)
	if !ok || len(dek) == 0 {
		return nil, model.ErrPodLocked
	}
	return dek, nil
}

func (m *SandboxManager) podLockState(pod model.Pod) (bool, *time.Time) {
	if !pod.Encrypted {
		return false, nil
	}
	kr := m.getKeyring()
	if kr == nil {
		return true, nil
	}
	return kr.PodLockState(pod)
}

func (m *SandboxManager) touchPod(pod model.Pod) {
	if !pod.Encrypted {
		return
	}
	if kr := m.getKeyring(); kr != nil {
		kr.TouchPod(pod.ID)
	}
}

func (m *SandboxManager) applyLockMeta(pod model.Pod, st *model.PodVMStatus) {
	if !pod.Encrypted {
		return
	}
	locked, until := m.podLockState(pod)
	st.Encrypted = true
	st.Locked = locked
	st.UnlockedUntil = until
	if kr := m.getKeyring(); kr != nil {
		if w, ok := kr.(interface{ PodAutoLockSeconds(model.Pod) int }); ok {
			st.AutoLockSeconds = w.PodAutoLockSeconds(pod)
		}
	}
	if st.AutoLockSeconds <= 0 {
		if pod.AutoLockSeconds > 0 {
			st.AutoLockSeconds = pod.AutoLockSeconds
		} else {
			st.AutoLockSeconds = model.DefaultAutoLockSeconds
		}
	}
	if locked && st.State == "reaped" {
		st.State = "locked"
	}
}

func zeroKey(b []byte) {
	for i := range b {
		b[i] = 0
	}
}

func podKey(pod model.Pod) string {
	if pod.ID != "" {
		return pod.ID
	}
	return pod.Slug
}

func (m *SandboxManager) getPodState(key string) *podState {
	m.mu.Lock()
	defer m.mu.Unlock()
	ps, ok := m.pods[key]
	if !ok {
		ps = &podState{key: key, jobs: map[string]*bgJob{}, procSamples: map[string]procCPUSample{}, topExecs: map[string]*topExec{}, shaderSlot: make(chan struct{}, 1), monitors: map[string]*podMonitor{}}
		m.pods[key] = ps
	}
	return ps
}

// checkNotDeleted refuses to create anything for a Pod that is being or has been
// deleted: a late write or command would leave containers and a volume behind
// that belong to no Pod. Call it holding ps.mu or ps.buildMu, which
// RemovePodResources takes after it marked the Pod.
func (ps *podState) checkNotDeleted() error {
	if ps.removals.Load() > 0 {
		return model.ErrPodDeleted
	}
	return nil
}

// EnsurePodResources boots the pod's volume, network and container on demand.
func (m *SandboxManager) EnsurePodResources(ctx context.Context, pod model.Pod) error {
	ps := m.getPodState(podKey(pod))
	ctx, unlock := ps.lock(ctx)
	defer unlock()
	ps.pod = pod
	_, err := m.ensureLocked(ctx, ps, pod)
	return err
}

// ensureLocked performs the idempotent boot sequence. Caller must hold ps.mu.
func (m *SandboxManager) ensureLocked(ctx context.Context, ps *podState, pod model.Pod) (string, error) {
	if err := ps.checkNotDeleted(); err != nil {
		return "", err
	}
	pod = m.withStoredFirewallLocked(ctx, ps, pod)
	ps.pod.EgressPolicy = pod.EgressPolicy
	policy, err := model.NormalizeAndValidateEgressPolicy(pod.EgressPolicy)
	if err != nil {
		return "", fmt.Errorf("invalid pod egress policy: %w", err)
	}
	isOffline := policy.Mode == model.EgressModeOffline

	vol := PodVolumeName(pod)
	netName := PodNetworkName(pod)
	cname := PodContainerName(pod)
	fwName := PodFirewallContainerName(pod)

	// A custom base image no admin set or approved is never pulled, built on
	// or run, whatever the API allowed or the database says. A container
	// already running from it (started before the rule) is torn down.
	if m.podImageQuarantined(pod) {
		_ = m.dropContainerLocked(ctx, ps, pod)
		m.removePodFirewallLocked(ctx, ps, pod)
		ps.idleSince = nil
		resetStatsLocked(ps)
		m.fireVMStatus(m.reapedStatus(pod))
		return "", model.ErrPodImageNotApproved
	}

	// An encrypted Pod on a host known to have SELinux enabled is refused
	// (and any container of it left from before is removed) before its DEK
	// is read.
	if pod.Encrypted && m.selinuxKnownEnabled() {
		uerr := &encryptedPodsUnavailableError{reason: selinuxEncryptedRefusal}
		m.refuseEncryptedBootLocked(ctx, ps, pod, uerr)
		return "", uerr
	}

	var dek []byte
	// Read before the DEK: a DetachEncryptedWorkspace (a lock) after this
	// point makes the boot below undo its mount.
	detachGen := ps.detachGen.Load()
	if pod.Encrypted {
		dek, err = m.getPodDEK(pod)
		if err != nil {
			m.stopCryptHelperLocked(ctx, pod, true)
			_ = m.dropContainerLocked(ctx, ps, pod)
			m.removePodFirewallLocked(ctx, ps, pod)
			ps.idleSince = nil
			resetStatsLocked(ps)
			m.fireVMStatus(m.reapedStatus(pod))
			return "", model.ErrPodLocked
		}
		defer zeroKey(dek)
	}

	// 1. Ensure the persistent workspace volume. One found by name is
	// reused only if it is not labelled for another instance (backlog #135;
	// as for the network and containers below).
	if vinsp, verr := m.docker.InspectVolume(ctx, vol); verr == nil {
		if err := m.foreignResource(kindPodVolume, vol, vinsp.Labels); err != nil {
			return "", err
		}
	} else if !errors.Is(verr, ErrNotFound) {
		return "", fmt.Errorf("ensure volume: %w", verr)
	} else if err := m.docker.CreateVolume(ctx, vol, map[string]string{"ratchet.pod": podResourceKey(pod)}); err != nil {
		return "", fmt.Errorf("ensure volume: %w", err)
	}

	// 2. Ensure the isolated per-pod bridge network with matching Internal mode.
	wantInternal := isOffline
	if netInsp, nerr := m.docker.InspectNetwork(ctx, netName); nerr != nil {
		if !errors.Is(nerr, ErrNotFound) {
			return "", fmt.Errorf("inspect network: %w", nerr)
		}
		if err := m.docker.CreateNetworkWithOptions(ctx, netName, "bridge", wantInternal, map[string]string{"ratchet.pod": podResourceKey(pod)}); err != nil {
			return "", fmt.Errorf("create network: %w", err)
		}
	} else if err := m.foreignResource(kindPodNetwork, netName, netInsp.Labels); err != nil {
		return "", err
	} else if netInsp.Internal != wantInternal {
		if err := m.dropContainerLocked(ctx, ps, pod); err != nil {
			return "", err
		}
		m.removePodFirewallLocked(ctx, ps, pod)
		if err := m.docker.RemoveNetwork(ctx, netName); err != nil && !errors.Is(err, ErrNotFound) {
			return "", fmt.Errorf("remove network for firewall mode switch: %w", err)
		}
		if err := m.docker.CreateNetworkWithOptions(ctx, netName, "bridge", wantInternal, map[string]string{"ratchet.pod": podResourceKey(pod)}); err != nil {
			return "", fmt.Errorf("recreate network: %w", err)
		}
	}

	// Compute the base and target sandbox image up-front so an existing running
	// container built from a different image (e.g. a pre-manifest base-image
	// container spun up during workspace archive import before extra_packages
	// were restored) is never mistakenly reused.
	baseImage := m.podBaseSandboxImage(pod)
	hasExtraPkgs := len(pod.ExtraPackages) > 0
	image := baseImage
	if hasExtraPkgs {
		image = PodCustomImageName(pod)
	}
	// A derived extra-packages image is used only if it was built FROM the
	// current base, by image ID. One built on another base (one the Pod no
	// longer names, e.g. an unapproved custom image since reset, or an older
	// image under the base's tag), or with no record of its base, is never
	// reused: it is rebuilt first, and only then are the old image and any
	// container from it removed. The engine moves the tag to the new image
	// when a build succeeds, so a failed one (say the apt mirrors are down)
	// leaves the old image, from which nothing is booted, and a container
	// still running. That container is refused for new bash commands, new
	// terminals and new SSH sessions (they come through here), but paths that
	// only look up the running container still reach it: attaching to a web
	// terminal already running, Pod Preview and browser connections, service
	// supervision, uploads, and memory and skill reads. SSH sessions, monitors
	// and jobs already open go on. This is accepted: the container predates
	// the failure and gains no rights by staying, and the next successful
	// build or a reset replaces it.
	derivedID := ""
	if hasExtraPkgs {
		id, current, derr := m.derivedImageCurrent(ctx, pod, baseImage)
		if derr != nil {
			return "", derr
		}
		if !current {
			oldID := ""
			if insp, ierr := m.docker.InspectImage(ctx, image); ierr == nil {
				oldID = insp.ID
			}
			if _, berr := m.BuildPodImage(ctx, pod, pod.ExtraPackages, nil); berr != nil {
				m.settleAfterFailedBuildLocked(ctx, ps, pod)
				return "", podImageBuildError(image, berr)
			}
			if err := m.dropContainerLocked(ctx, ps, pod); err != nil {
				return "", err
			}
			m.removeReplacedImage(ctx, oldID)
			id, current, derr = m.derivedImageCurrent(ctx, pod, baseImage)
			if derr != nil {
				return "", derr
			}
			if !current {
				return "", fmt.Errorf("build pod custom image %q: the rebuilt image does not record base %s", image, baseImage)
			}
		}
		derivedID = id
	}
	// imageMatches reports whether a container runs the target image and, for
	// a derived image, exactly its current build.
	imageMatches := func(insp *ContainerInspect) bool {
		if !sameImageRef(insp.Config.Image, image) {
			return false
		}
		return !hasExtraPkgs || normImageID(insp.Image) == normImageID(derivedID)
	}

	// The capability profile is part of the spec too: a container created
	// with another one (or before profiles were labelled) is recreated.
	rt := m.RuntimeInfo(ctx)
	hardening := podContainerHardening(rt, pod.Encrypted)

	// An encrypted Pod's crypt helper, reused below when it serves the Pod
	// (cryptHelperHealthy) or replaced, must not be another instance's.
	if pod.Encrypted {
		if err := m.foreignContainer(ctx, kindCryptHelper, PodCryptHelperName(pod)); err != nil {
			return "", err
		}
	}

	m.dropStaleIDLocked(ctx, ps, pod)
	m.settleCapsLocked(ctx, ps, pod)

	// 3. Reuse the running container (and sidecar firewall in standard/strict)
	// if it is alive, runs as the unprivileged user, matches the target image
	// and expected NetworkMode, and is FUSE-mounted when encrypted.
	if isOffline {
		m.removePodFirewallLocked(ctx, ps, pod)
		for _, target := range append(m.podContainerIDs(ps, pod), cname) {
			insp, err := m.docker.InspectContainer(ctx, target)
			if errors.Is(err, ErrNotFound) {
				continue
			}
			if err != nil {
				return "", fmt.Errorf("inspect container: %w", err)
			}
			if ferr := m.foreignResource(kindPodContainer, cname, insp.Config.Labels); ferr != nil {
				return "", ferr
			}
			if !insp.State.Running && target != cname {
				continue // a stopped id says nothing of the container of the Pod's name
			}
			if insp.State.Running && insp.Config.User == sandboxUserSpec && imageMatches(insp) && hasPodHardening(insp, hardening) && onNetwork(insp, netName) && (!pod.Encrypted || m.cryptHelperHealthy(ctx, pod, insp.ID)) {
				ps.containerID = insp.ID
				m.recordRunningContainer(pod, insp)
				return insp.ID, m.resumePendingBootLocked(ctx, ps, pod, insp.ID)
			}
			if err := m.dropContainerLocked(ctx, ps, pod, insp.ID); err != nil {
				return "", err
			}
		}
		// The engine knows neither an id nor the name.
		ps.containerID = ""
		m.clearRunningPod(pod)
	} else {
		fwInsp, fwErr := m.docker.InspectContainer(ctx, fwName)
		if fwErr != nil && !errors.Is(fwErr, ErrNotFound) {
			return "", fmt.Errorf("inspect firewall container: %w", fwErr)
		}
		if fwErr == nil {
			if ferr := m.foreignResource(kindFirewall, fwName, fwInsp.Config.Labels); ferr != nil {
				return "", ferr
			}
		}
		fwHealthy := fwErr == nil && fwInsp.State.Running && sameImageRef(fwInsp.Config.Image, m.firewallSidecarImage()) && onNetwork(fwInsp, netName)
		if fwHealthy {
			wantNetMode := "container:" + fwInsp.ID
			tryReuse := func(target string) (string, bool, error) {
				insp, ierr := m.docker.InspectContainer(ctx, target)
				if errors.Is(ierr, ErrNotFound) {
					return "", false, nil
				}
				if ierr != nil {
					return "", false, fmt.Errorf("inspect container: %w", ierr)
				}
				if ferr := m.foreignResource(kindPodContainer, cname, insp.Config.Labels); ferr != nil {
					return "", false, ferr
				}
				if !insp.State.Running {
					return "", false, nil
				}
				if insp.Config.User != sandboxUserSpec || !imageMatches(insp) || !hasPodHardening(insp, hardening) || insp.HostConfig.NetworkMode != wantNetMode || (pod.Encrypted && !m.cryptHelperHealthy(ctx, pod, insp.ID)) {
					return "", false, nil
				}
				if !ps.hasFirewall(fwInsp, policy) {
					if ps.firewallSpentLocked(pod, fwInsp) {
						return "", false, nil // both are replaced
					}
					if lerr := m.loadFirewallLocked(ctx, ps, fwInsp, policy); lerr != nil {
						_ = m.dropContainerLocked(ctx, ps, pod, insp.ID)
						m.removePodFirewallLocked(ctx, ps, pod)
						return "", false, lerr
					}
				}
				ps.containerID = insp.ID
				m.recordRunningContainer(pod, insp)
				return insp.ID, true, m.resumePendingBootLocked(ctx, ps, pod, insp.ID)
			}
			if ps.containerID != "" {
				cid, ok, rerr := tryReuse(ps.containerID)
				if rerr != nil {
					return cid, rerr
				}
				if ok {
					return cid, nil
				}
				if err := m.dropContainerLocked(ctx, ps, pod); err != nil {
					return "", err
				}
			}
			cid, ok, rerr := tryReuse(cname)
			if rerr != nil {
				return cid, rerr
			}
			if ok {
				return cid, nil
			}
		}
		if err := m.dropContainerLocked(ctx, ps, pod); err != nil {
			return "", err
		}
		m.removePodFirewallLocked(ctx, ps, pod)
	}

	// No new encrypted Pod container on an SELinux host, or on one that
	// could not be checked (the engine is asked afresh, one probe per
	// encrypted boot). A running one is reused above even when the probe
	// fails; one known to be on an SELinux host is refused before its DEK.
	if pod.Encrypted {
		if uerr := m.EncryptedPodsAvailable(ctx); uerr != nil {
			m.refuseEncryptedBootLocked(ctx, ps, pod, uerr)
			return "", uerr
		}
	}

	// The caller's copy of the Pod can have limits from before they were changed: a turn has
	// it from its start. If those stored cannot be read, the Pod starts with the copy's all
	// the same, within the quota as any, and gets the others later (readLimitsAgainLocked).
	pod, limitsKnown, err := m.storedLimits(ctx, pod)
	var copied *podCaps
	if err != nil {
		log.Printf("ratchet [WARN] Pod %q: started with limits that can be out of date: %v", podKey(pod), err)
		copied = &podCaps{pod.CPULimit, pod.MemoryLimitMB}
	} else if limitsKnown {
		ps.pod.CPULimit, ps.pod.MemoryLimitMB = pod.CPULimit, pod.MemoryLimitMB
	}

	// Enforce per-user running-Pod, aggregate CPU, and aggregate memory quotas
	// before creating any new containers. From here on this start holds its place.
	caps, releaseQuota, err := m.reservePodQuota(ctx, pod)
	if err != nil {
		return "", err
	}
	defer releaseQuota()

	// 4. Create (building custom Pod image or pulling base image on 404) and
	// start a fresh container (plus ratchet-fw sidecar in standard/strict).
	// Not over another instance's containers of these names (backlog #135):
	// the removals above left them alone.
	if err := m.foreignContainer(ctx, kindPodContainer, cname); err != nil {
		return "", err
	}
	if !isOffline {
		if err := m.foreignContainer(ctx, kindFirewall, fwName); err != nil {
			return "", err
		}
	}

	podNetMode := netName
	podHostname := PodHostname(pod)
	if !isOffline {
		fwID, ferr := m.bootFirewallSidecarLocked(ctx, ps, pod, netName, rt, policy)
		if ferr != nil {
			return "", ferr
		}
		podNetMode = "container:" + fwID
		podHostname = ""
	}

	var binds []string
	tmpfs := map[string]string{bootInstallDir: bootInstallTmpfsOpts}
	workDir := workspaceDir
	if pod.Encrypted {
		// No volume, no /dev/fuse and no capability of its own: the crypt
		// helper mounts the workspace over this read-only placeholder.
		tmpfs[workspaceDir] = encryptedWorkspacePlaceholderOpts
		workDir = "/"
	} else {
		binds = []string{vol + ":/workspace"}
	}
	if m.cfg.GlobalSkillsHostPath != "" {
		binds = append(binds, globalSkillsBind(m.cfg.GlobalSkillsHostPath, rt.SELinux))
	}

	memBytes := podMemoryBytes(caps.memoryMB)
	nanoCPUs := podNanoCPUs(caps.cpus)
	memSwap := rt.MemorySwapFor(memBytes)

	logDroppedPodEnv(pod)
	cc := ContainerCreateConfig{
		Image:      image,
		Hostname:   podHostname,
		Env:        containerEnv(pod),
		WorkingDir: workDir,
		Cmd:        podIdleCmd(),
		User:       sandboxUserSpec,
		Labels:     map[string]string{podHardeningLabel: hardening.Label, podContainerLabel: podResourceKey(pod)},
		HostConfig: HostConfig{
			Init:        rt.UseInit(),
			NetworkMode: podNetMode,
			Binds:       binds,
			CapAdd:      hardening.CapAdd,
			CapDrop:     hardening.CapDrop,
			Tmpfs:       tmpfs,
			SecurityOpt: hardening.SecurityOpt,
			Memory:      memBytes,
			MemorySwap:  memSwap,
			NanoCPUs:    nanoCPUs,
			PidsLimit:   4096,
		},
	}

	cid, err := m.docker.CreateContainer(ctx, cname, cc)
	if errors.Is(err, ErrNotFound) {
		if hasExtraPkgs {
			if _, berr := m.BuildPodImage(ctx, pod, pod.ExtraPackages, nil); berr != nil {
				m.removePodFirewallLocked(ctx, ps, pod)
				return "", podImageBuildError(image, berr)
			}
		} else {
			if perr := m.docker.PullImage(ctx, image); perr != nil {
				m.removePodFirewallLocked(ctx, ps, pod)
				return "", fmt.Errorf("pull image %q: %w", image, perr)
			}
		}
		cid, err = m.docker.CreateContainer(ctx, cname, cc)
	}
	if err != nil {
		m.removePodFirewallLocked(ctx, ps, pod)
		return "", fmt.Errorf("create container: %w", asHostCPUsError(err, max(caps.cpus, pod.CPULimit)))
	}
	record := func() {
		m.recordRunningPod(pod, cid, caps)
		m.changeEntry(podKey(pod), func(u *runningPodUsage) { u.copied = copied })
	}
	if err := m.docker.StartContainer(ctx, cid); err != nil {
		if derr := m.dropContainerLocked(ctx, ps, pod, cid); derr != nil {
			// It can run all the same, so it is tracked and counted.
			ps.containerID = cid
			record()
			return "", fmt.Errorf("start container: %w", err)
		}
		m.removePodFirewallLocked(ctx, ps, pod)
		return "", fmt.Errorf("start container: %w", err)
	}
	ps.containerID = cid
	record()
	m.warnHardeningMismatchLocked(ctx, ps, pod, cid, hardening)

	// 5. If encrypted, start the crypt helper, which mounts and serves the
	// workspace (the 256-bit DEK goes over its exec's stdin).
	if pod.Encrypted {
		if err := m.startCryptHelperLocked(ctx, rt, pod, cid, dek); err != nil {
			_ = m.dropContainerLocked(ctx, ps, pod, cid)
			m.removePodFirewallLocked(ctx, ps, pod)
			m.fireBootErrorLocked(pod, err)
			return "", err
		}
		// A lock (or reset) detached the workspace while this boot mounted
		// it: its unmount may have come before the mount, so undo it here.
		if ps.detachGen.Load() != detachGen {
			locked, _ := m.podLockState(pod)
			m.stopCryptHelperLocked(ctx, pod, locked)
			_ = m.dropContainerLocked(ctx, ps, pod, cid)
			m.removePodFirewallLocked(ctx, ps, pod)
			ps.idleSince = nil
			resetStatsLocked(ps)
			m.fireVMStatus(m.reapedStatus(pod))
			if _, derr := m.getPodDEK(pod); derr != nil {
				return "", model.ErrPodLocked
			}
			return "", errors.New("sandbox: the encrypted workspace was reset while it booted; try again")
		}
	}

	// 6. Bootstrap the workspace on a fresh boot, then 7. finish it.
	bootSt := model.PodVMStatus{
		PodID:            pod.ID,
		PodSlug:          pod.Slug,
		State:            "active",
		ContainerName:    cname,
		ContainerID:      cid,
		Image:            image,
		ActiveTurns:      ps.activeTurns,
		CPULimit:         caps.cpus,
		MemoryLimitMB:    caps.memoryMB,
		MemoryLimitBytes: uint64(memBytes),
	}
	m.setQuotaCaps(ctx, pod, &bootSt)
	m.applyLockMeta(pod, &bootSt)
	if err := m.bootstrap(ctx, pod, cid); err != nil {
		m.failBootLocked(ctx, ps, cid, bootSt, nil, err)
		return cid, err
	}
	m.finishBootLocked(ctx, ps, pod, cid, bootSt)
	return cid, nil
}

// podIdleCmd is the container's main command. It names no program by a bare
// name: the runtime (or the image's ENTRYPOINT) would look it up on the
// container's PATH.
func podIdleCmd() []string {
	return []string{"/usr/bin/env", "-i", rootExecPath, "sleep", "infinity"}
}

// pendingBoot is a fresh boot whose bootstrap failed (podState.bootPending).
type pendingBoot struct {
	cid string
	// fingerprint is bootstrapScriptFingerprint after the failed run.
	fingerprint string
	// interrupted: the run's outcome is unknown (not a bootstrapExitError:
	// the caller's ctx ended, the engine or the attach failed, or the
	// previous bootstrap.sh still runs or its state is unknown), so it is
	// retried even with bootstrap.sh unchanged; a recorded stage C exec
	// that has since exited 0 then finishes the boot without a re-run.
	interrupted bool
	// failures counts failed re-runs; retryAt is when the next may start
	// (bootstrapRetryDelay), whatever bootstrap.sh does meanwhile.
	failures int
	retryAt  time.Time
	status   model.PodVMStatus
	err      string
}

// bootstrapRetryBase and bootstrapRetryMax bound re-runs of a pending boot:
// after the nth failed re-run the next waits base<<(n-1), at most max.
// Variables so tests can shorten them.
var (
	bootstrapRetryBase = 30 * time.Second
	bootstrapRetryMax  = 10 * time.Minute
)

// bootstrapRetryDelay is the wait after the nth failed re-run (n >= 1).
func bootstrapRetryDelay(n int) time.Duration {
	d := bootstrapRetryBase
	for i := 1; i < n && d < bootstrapRetryMax; i++ {
		d *= 2
	}
	return min(d, bootstrapRetryMax)
}

// bootPendingError is the bootstrap error of a pending boot of cid, or "";
// running-container statuses carry it while the boot is pending. Caller
// holds ps.mu.
func (ps *podState) bootPendingError(cid string) string {
	if ps.bootPending != nil && ps.bootPending.cid == cid {
		return ps.bootPending.err
	}
	return ""
}

// failBootLocked records that bootstrap failed on cid (backlog #126): on its
// fresh boot (prev nil) or on a re-run of a pending boot (prev). The
// container keeps running, so the Pod's files stay reachable and the bot
// can fix /workspace/etc/bootstrap.sh, but the boot is not finished: no
// autostart services, no replayed bot renames. The error goes to the caller
// and into the Pod's VM status; resumePendingBootLocked re-runs bootstrap
// once bootstrap.sh changes (or the run was interrupted), at most as often
// as bootstrapRetryDelay allows. Without a container (fixOwnership) the next use of the Pod
// starts a new one instead. Caller holds ps.mu.
func (m *SandboxManager) failBootLocked(ctx context.Context, ps *podState, cid string, st model.PodVMStatus, prev *pendingBoot, err error) {
	if ps.containerID == "" {
		return
	}
	pb := &pendingBoot{
		cid:         cid,
		interrupted: ctx.Err() != nil || !definiteBootFailure(err),
		status:      st,
		err:         err.Error(),
	}
	// A ctx that ended must not record "" (which never matches), so the
	// fingerprint is read on a ctx of its own; but not when a teardown
	// aborted the run: the container is about to go, and the teardown is
	// waiting for ps.mu.
	if ctx.Err() == nil || !ps.tearingDown() {
		pb.fingerprint = m.bootstrapScriptFingerprint(context.WithoutCancel(ctx), cid)
	}
	if prev != nil {
		pb.failures = prev.failures + 1
		pb.retryAt = time.Now().Add(bootstrapRetryDelay(pb.failures))
	}
	ps.bootPending = pb
	st.Error = pb.err
	st.BootHeld = m.bootHeldFor(context.WithoutCancel(ctx), ps.pod, cid)
	m.fireVMStatus(st)
}

// finishBootLocked completes a fresh boot of cid after bootstrap: it queues
// the Pod's autostart services (services.go), replays queued bot workspace
// renames onto the volume and publishes the container's status. Caller
// holds ps.mu.
func (m *SandboxManager) finishBootLocked(ctx context.Context, ps *podState, pod model.Pod, cid string, st model.PodVMStatus) {
	ps.bootPending = nil
	m.services().noteBoot(pod, cid)
	if len(ps.pendingBotRenames) > 0 {
		for _, r := range ps.pendingBotRenames {
			_ = m.renameBotWorkspaceLocked(ctx, cid, r[0], r[1])
		}
		ps.pendingBotRenames = nil
	}
	st.ActiveTurns = ps.activeTurns
	st.BootHeld = m.bootHeldFor(ctx, pod, cid)
	m.fireVMStatus(st)
}

// resumePendingBootLocked is called when ensure reuses the running
// container cid. If bootstrap failed on it (failBootLocked) and
// /workspace/etc/bootstrap.sh's content has changed since (or is gone), or
// that run was interrupted, bootstrap runs again: on success the boot is
// finished (services, renames); on failure its error is returned again.
// While bootstrap.sh is unchanged nothing is re-run (a bootstrap.sh that
// hangs until bootstrapScriptTimeout would hold ps.mu on every call) and
// the container is used as it is. After a failed re-run the next waits
// bootstrapRetryDelay: until then nothing re-runs and the container is used
// as it is too (the bot must be able to fix bootstrap.sh through Files or
// the terminal), the error staying in the Pod's status. Caller holds ps.mu.
func (m *SandboxManager) resumePendingBootLocked(ctx context.Context, ps *podState, pod model.Pod, cid string) error {
	pb := ps.bootPending
	if pb == nil {
		return nil
	}
	if pb.cid != cid {
		ps.bootPending = nil
		return nil
	}
	if time.Now().Before(pb.retryAt) {
		return nil
	}
	if !pb.interrupted && m.bootstrapScriptFingerprint(ctx, cid) == pb.fingerprint {
		return nil
	}
	if m.prevBootstrapSucceeded(ctx, cid) {
		m.finishBootLocked(ctx, ps, pod, cid, pb.status)
		return nil
	}
	if err := m.bootstrap(ctx, pod, cid); err != nil {
		m.failBootLocked(ctx, ps, cid, pb.status, pb, err)
		return err
	}
	m.finishBootLocked(ctx, ps, pod, cid, pb.status)
	return nil
}

// bootstrapFingerprintScript prints /workspace/etc/bootstrap.sh's size,
// whether it is executable and a SHA-256 of its first MiB (following a
// symlink; never opening anything but a regular file), or "none", "other"
// or "unreadable". Metadata alone (a touch, an editor saving the same
// bytes) never changes it.
const bootstrapFingerprintScript = `# ratchet-bootstrap-fingerprint
f=/workspace/etc/bootstrap.sh
if [ -f "$f" ]; then
  [ -r "$f" ] || { echo unreadable; exit 0; }
  x=-; [ -x "$f" ] && x=x
  t=; command -v timeout >/dev/null && t="timeout -s KILL 5"
  s=$(stat -L -c %s "$f") && h=$($t head -c 1048576 "$f" | sha256sum) && echo "$s $x ${h%% *}" || echo unreadable
elif [ -e "$f" ] || [ -L "$f" ]; then echo other
else echo none; fi`

// bootstrapFingerprintTimeout bounds bootstrapScriptFingerprint's exec.
const bootstrapFingerprintTimeout = 10 * time.Second

// bootstrapScriptFingerprint identifies the current bootstrap.sh in cid, or
// returns "" if it cannot be read (which never equals a recorded one, so a
// pending boot is then retried).
func (m *SandboxManager) bootstrapScriptFingerprint(ctx context.Context, cid string) string {
	ec := userShellExec(bootstrapFingerprintScript)
	ec.AttachStdout = true
	fctx, cancel := context.WithTimeout(ctx, bootstrapFingerprintTimeout)
	defer cancel()
	stdout, _, code, err := m.execInContainer(fctx, cid, ec, false)
	if err != nil || code != 0 || checkRootExec(ec, []byte(stdout), "bootstrap fingerprint") != nil {
		return ""
	}
	line, _, _ := strings.Cut(stdout, "\n")
	return strings.TrimSpace(line)
}

// isEncryptedMounted reports whether /workspace in containerID is a gocryptfs
// mount. It gates booting and reusing encrypted Pod containers, so it runs
// through probeShellExec: the Pod's Env and the image's ENV cannot answer
// for it, and only the per-call token on stdout counts as yes.
func (m *SandboxManager) isEncryptedMounted(ctx context.Context, containerID string) bool {
	ec := probeShellExec(`grep -qs ' /workspace fuse\.gocryptfs ' /proc/mounts`)
	ec.AttachStdout, ec.AttachStderr = true, true
	stdout, _, code, err := m.execInContainer(ctx, containerID, ec, false)
	return err == nil && code == 0 && probeSucceeded(ec, []byte(stdout))
}

// effectiveCPULimit is the most CPUs a Pod may have by its settings and the operator's,
// 0 if they set no bound. For a Pod without a limit (limits) that is the operator's maximum,
// which its container gets only if no quota leaves less. The operator's numbers count as at
// most what the engine's host has (knownHost). A limit of the Pod's own is lowered to the
// operator's maximum, but not to that: checkHostCPUs refuses it, whatever the maximum is.
func (m *SandboxManager) effectiveCPULimit(pod model.Pod) float64 {
	cpu := pod.CPULimit
	if cpu <= 0 && m.cfg.DefaultPodCPUs > 0 {
		cpu = m.cfg.DefaultPodCPUs
	}
	if m.cfg.MaxPodCPUs > 0 && (cpu <= 0 || cpu > m.cfg.MaxPodCPUs) {
		cpu = m.cfg.MaxPodCPUs
	}
	if cpu <= 0 {
		return 0
	}
	if pod.CPULimit <= 0 {
		cpu = min(cpu, m.knownHost().cpus)
	}
	return wholeCPUSteps(cpu)
}

func (m *SandboxManager) effectiveMemoryLimitMB(pod model.Pod) int64 {
	mem := pod.MemoryLimitMB
	if mem <= 0 && m.cfg.DefaultPodMemoryMB > 0 {
		mem = m.cfg.DefaultPodMemoryMB
	}
	if m.cfg.MaxPodMemoryMB > 0 && (mem <= 0 || mem > m.cfg.MaxPodMemoryMB) {
		mem = m.cfg.MaxPodMemoryMB
	}
	if mem <= 0 {
		return 0
	}
	if pod.MemoryLimitMB <= 0 {
		mem = min(mem, m.knownHost().memoryMB)
	}
	return mem
}

func podNanoCPUs(cpus float64) int64 {
	if cpus <= 0 {
		return 0
	}
	return int64(math.Round(cpus * 1e9))
}

func podMemoryBytes(memMB int64) int64 {
	if memMB <= 0 {
		return 0
	}
	return min(memMB, model.MaxMemoryLimitMB) * 1024 * 1024 // never 0, which is no limit
}

// globalSkillsBind returns the bind spec for the operator's global skills
// host path, read-only, shared read-only SELinux content-labeled (,z) when the
// host has SELinux enabled so the mount carries a type every Pod can read.
func globalSkillsBind(hostPath string, selinux bool) string {
	if selinux {
		return hostPath + ":/opt/ratchet/skills:ro,z"
	}
	return hostPath + ":/opt/ratchet/skills:ro"
}

// containerEnv is the environment of the Pod's container, which every exec
// inherits. An exec of the bot's own commands adds commandEnv.
func containerEnv(pod model.Pod) []string {
	env := []string{
		"HOME=" + model.PodPathVars["HOME"],
		"USER=ratchet",
		"LOGNAME=ratchet",
		sshAgentEnv,
		"MISE_DATA_DIR=" + model.PodPathVars["MISE_DATA_DIR"],
		"MISE_CONFIG_DIR=" + model.PodPathVars["MISE_CONFIG_DIR"],
		"MISE_CACHE_DIR=/workspace/home/.cache/mise",
		"MISE_TRUSTED_CONFIG_PATHS=/workspace",
		"MISE_YES=1",
		"NPM_CONFIG_PREFIX=" + model.PodPathVars["NPM_CONFIG_PREFIX"],
		"GOPATH=" + model.PodPathVars["GOPATH"],
		"CARGO_HOME=" + model.PodPathVars["CARGO_HOME"],
		"DRT_ENV_DIR=/workspace/home/.local/share/d.rymcg.tech/env",
		// Not the bot's PATH: see shellEnvKeys.
		rootExecPath,
	}
	return append(env, containerPodEnv(pod)...)
}

func sortedEnv(m map[string]string) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	out := make([]string, 0, len(keys))
	for _, k := range keys {
		out = append(out, k+"="+m[k])
	}
	return out
}

// ownershipScript is the hardened root one-time fixup for unencrypted Pods: it
// relabels a legacy root-owned /workspace volume to the unprivileged 1000:1000
// user, and skips that when ownershipMarker says an earlier boot did it.
//
// Everything below /workspace is the bot's, which may have made any of it a
// symlink, so root creates and writes nothing there (backlog #187): it
// only changes owners, of what is there and not of what a symlink points to.
// `chown -hR --from=0:0` never follows symlinks out of /workspace and only
// touches root-owned inodes; `chown -h` changes a symlinked .ratchet itself.
// The marker is only looked at: a bot that fakes it leaves its own volume
// unrepaired. The sandbox user writes it (ownershipMarkerScript).
//
// It is never run for encrypted Pods: their mount script gives the ciphertext
// directory to 1000:1000 instead.
//
// One that takes longer than ownershipTimeout is killed. The next start walks everything
// again, so the limit is only a guard against a hang.
var ownershipScript = `set -eu
PATH=/usr/sbin:/usr/bin:/sbin:/bin
export PATH
mkdir -p /workspace
if [ "$(stat -c '%u:%g' /workspace 2>/dev/null || true)" != "1000:1000" ] || [ "$(stat -c '%u:%g' ` + ownershipMarker + ` 2>/dev/null || true)" != "1000:1000" ]; then
  t=; command -v timeout >/dev/null && t="timeout -s KILL ` + strconv.Itoa(int(ownershipTimeout/time.Second)) + `"
  $t chown -hR --from=0:0 1000:1000 /workspace
  chown -h 1000:1000 /workspace
  chown -h 1000:1000 /workspace/.ratchet 2>/dev/null || true
fi
`

// ownershipMarker, owned by 1000:1000, records that ownershipScript is done.
const ownershipMarker = "/workspace/.ratchet/uid"

// ownershipMarkerScript leaves ownershipMarker at the end of an unencrypted
// Pod's stage B, so after a successful ownershipScript. It runs as the sandbox
// user, so a redirected .ratchet leads it nowhere the bot cannot write itself;
// a failure only makes the next boot repeat the fixup.
const ownershipMarkerScript = `if [ "$(stat -c '%u:%g' ` + ownershipMarker + ` 2>/dev/null)" != "1000:1000" ]; then ` +
	`( rm -f ` + ownershipMarker + ` && printf '1000:1000\n' > ` + ownershipMarker + ` ) 2>/dev/null; fi; true`

// loginProfileLines are what a seeded ~/.profile holds, in the manner of
// Debian's skel: tmux starts login shells, which read the first of
// ~/.bash_profile, ~/.bash_login and ~/.profile that exists and not ~/.bashrc,
// so it sources ~/.bashrc (under bash only) and one file configures login and
// non-login shells alike. Seeding ~/.profile rather than ~/.bash_profile keeps
// it open to tools that append to ~/.profile and lets a later ~/.bash_profile
// (a workspace import, bootstrap.sh) take over.
var loginProfileLines = []string{
	`# ~/.profile: seeded by ratchet for login shells (tmux starts login shells).`,
	`if [ -n "$BASH_VERSION" ] && [ -f "$HOME/.bashrc" ]; then . "$HOME/.bashrc"; fi`,
}

// loginProfileScript seeds $HOME/.profile with loginProfileLines, mode 0644
// whatever the umask, at every container start (HOME is on the persistent
// workspace volume, not the image) when bash would find none of its login
// files. An existing ~/.bash_profile, ~/.bash_login or ~/.profile (a dangling
// symlink included) is the user's and is never touched or appended to;
// noclobber keeps a file made concurrently, and a failure never fails Stage B.
var loginProfileScript = `if ! { [ -e "$HOME/.bash_profile" ] || [ -L "$HOME/.bash_profile" ] || ` +
	`[ -e "$HOME/.bash_login" ] || [ -L "$HOME/.bash_login" ] || ` +
	`[ -e "$HOME/.profile" ] || [ -L "$HOME/.profile" ]; }; then ` +
	`( set -C; printf '%s\n' '` + strings.Join(loginProfileLines, `' '`) + `' > "$HOME/.profile" ) 2>/dev/null && ` +
	`chmod 0644 "$HOME/.profile" 2>/dev/null ; true; fi`

func (m *SandboxManager) bootstrap(ctx context.Context, pod model.Pod, containerID string) error {
	if err := m.checkPrevBootstrap(ctx, containerID); err != nil {
		return err
	}
	// Before anything runs: in mode "all" the stages differ.
	gate, err := m.bootGateFor(ctx, pod)
	if err != nil {
		return err
	}
	if !pod.Encrypted {
		// Stage A — hardened root volume ownership fixup.
		if err := m.fixOwnership(ctx, pod, containerID); err != nil {
			return err
		}
	}

	// Stage B — unprivileged workspace skeleton, login profile, the Pod's
	// ssh-agent (ssh_agent.go) and mise reshim, through userShellExec: a
	// server-side script under ps.mu, so its sh, mkdir, chmod, ssh-agent,
	// mise... resolve through the fixed PATH, never the bot's ~/.local/bin
	// (backlog #121).
	setup := bootstrapSetup(gate != nil)
	if !pod.Encrypted {
		setup += " ; " + ownershipMarkerScript
	}
	if m.getPodState(podKey(pod)).staging.Load() == 0 {
		setup = removeStagedScript + setup
	}
	ec := userShellExec(setup)
	ec.AttachStdout, ec.AttachStderr = true, true
	sctx, scancel := context.WithTimeout(ctx, bootstrapSetupTimeout)
	stdout, stderr, code, err := m.execInContainer(sctx, containerID, ec, false)
	scancel()
	if err != nil {
		return ownLimit(ctx, err, "the setup of the workspace", bootstrapSetupTimeout)
	}
	if code != 0 {
		return &bootstrapExitError{fmt.Errorf("bootstrap failed (exit %d): %s%s", code, stdout, stderr)}
	}
	if err := checkRootExec(ec, []byte(stdout), "bootstrap"); err != nil {
		return &bootstrapExitError{err}
	}

	// Stage C — the user's own /workspace/etc/bootstrap.sh, with the Pod's
	// env and PATH (it is the bot's script), started from the absolute
	// /bin/sh and killed after bootstrapScriptTimeout: it runs under ps.mu.
	// Without /usr/bin/timeout in the image, the exec's ctx still ends the
	// wait (and frees ps.mu), but bootstrap.sh keeps running in the Pod.
	// It may print without limit: only the end of its output is kept (for
	// the error), never the whole of it, and it never meets
	// StartExecAttached's cap (backlog #112). In bash approval mode "all" it
	// is the approved copy, or nothing (bootgate.go).
	cmd, err := m.bootstrapStageC(ctx, gate, pod, containerID)
	if err != nil || cmd == nil {
		return err
	}
	return m.runBootstrapScript(ctx, pod, containerID, cmd)
}

// fixOwnership runs ownershipScript. If that takes longer than ownershipTimeout, the boot
// fails like one whose engine failed, and is retried. If nothing ended the script then (an
// image without timeout, an engine that hangs), it can still run as root, so the container
// is removed. Caller must hold ps.mu.
func (m *SandboxManager) fixOwnership(ctx context.Context, pod model.Pod, containerID string) error {
	const step = "workspace ownership fixup"
	limit, start := ownershipTimeout, time.Now()
	ec := rootShellExec(ownershipScript)
	ec.AttachStdout, ec.AttachStderr = true, true
	sctx, cancel := context.WithTimeout(ctx, limit+svcExecSlack)
	stdout, stderr, code, err := m.execInContainer(sctx, containerID, ec, false)
	cancel()
	var over *stepLimitError
	if err = ownLimit(ctx, err, "the "+step, limit); errors.As(err, &over) {
		ps := m.getPodState(podKey(pod))
		if derr := m.dropContainerLocked(ctx, ps, pod, containerID); derr != nil {
			return fmt.Errorf("%w, and its container could not be removed: %w", err, derr)
		}
		m.removePodFirewallLocked(ctx, ps, pod)
		ps.bootPending, ps.idleSince = nil, nil
		resetStatsLocked(ps)
		markJobsKilledLocked(ps)
		m.fireBootErrorLocked(pod, err)
		return err
	}
	if err != nil {
		return err
	}
	if code == 137 && time.Since(start) >= limit { // killed by timeout
		return &stepLimitError{"the " + step, limit}
	}
	if code != 0 {
		return &bootstrapExitError{fmt.Errorf("%s failed (exit %d): %s%s", step, code, stdout, stderr)}
	}
	if err := checkRootExec(ec, []byte(stdout), step); err != nil {
		return &bootstrapExitError{err}
	}
	return nil
}

// runBootstrapScript runs stage C's command and waits for it.
func (m *SandboxManager) runBootstrapScript(ctx context.Context, pod model.Pod, containerID string, cmd []string) error {
	execID, err := m.docker.CreateExec(ctx, containerID, ExecConfig{
		User:         sandboxUserSpec,
		AttachStdout: true,
		AttachStderr: true,
		Env:          commandEnv(pod, nil),
		Cmd:          cmd,
	})
	if err != nil {
		return err
	}
	limit := bootstrapScriptTimeout + svcExecSlack
	bctx, bcancel := context.WithTimeout(ctx, limit)
	defer bcancel()
	so, se := &tailBuffer{max: bootstrapOutputTail}, &tailBuffer{max: bootstrapOutputTail}
	code, err := m.docker.StartExecStream(bctx, execID, nil, so, se)
	if err != nil {
		// bootstrap.sh may still be running: only timeout ends it.
		m.bootExecMu.Lock()
		if m.bootExecs == nil {
			m.bootExecs = map[string]string{}
		}
		m.bootExecs[containerID] = execID
		m.bootExecMu.Unlock()
		return ownLimit(ctx, err, "/workspace/etc/bootstrap.sh", limit)
	}
	if code != 0 {
		return &bootstrapExitError{fmt.Errorf("bootstrap failed (exit %d): %s%s", code, so.buf, se.buf)}
	}
	return nil
}

// stepLimitError is the context.DeadlineExceeded of a step's own limit.
type stepLimitError struct {
	step  string
	limit time.Duration
}

func (e *stepLimitError) Error() string {
	return fmt.Sprintf("%s did not finish within %s", e.step, e.limit)
}
func (e *stepLimitError) Unwrap() error { return context.DeadlineExceeded }

// ownLimit names the step in err when its own limit ended it, and not ctx, the
// context it was given.
func ownLimit(ctx context.Context, err error, step string, limit time.Duration) error {
	if ctx.Err() == nil && errors.Is(err, context.DeadlineExceeded) {
		return &stepLimitError{step, limit}
	}
	return err
}

// bootstrapExitError is a definite bootstrap failure: a stage that ran to an
// exit code (or failed its sentinel check). Every other bootstrap error (the
// engine failed, the attach broke, the ctx ended, the previous run's state
// is unknown) leaves the outcome unknown: failBootLocked marks such a boot
// interrupted, so it is retried after the backoff with bootstrap.sh
// unchanged.
type bootstrapExitError struct{ err error }

func (e *bootstrapExitError) Error() string { return e.err.Error() }
func (e *bootstrapExitError) Unwrap() error { return e.err }

// definiteBootFailure reports whether err is a bootstrapExitError.
func definiteBootFailure(err error) bool {
	var ee *bootstrapExitError
	return errors.As(err, &ee)
}

// forgetBootExecs drops the bootExecs entries of the containers in ids
// (removePodContainersLocked: they are gone).
func (m *SandboxManager) forgetBootExecs(ids map[string]bool) {
	m.bootExecMu.Lock()
	defer m.bootExecMu.Unlock()
	for id := range ids {
		delete(m.bootExecs, id)
	}
}

// prevBootstrapSucceeded reports whether the stage C exec recorded in
// bootExecs for containerID has since finished with exit code 0: its
// bootstrap then succeeded after all (its wait only ended early), and the
// entry is dropped. Any doubt (no entry, still running, another exit code,
// an engine error) is false.
func (m *SandboxManager) prevBootstrapSucceeded(ctx context.Context, containerID string) bool {
	m.bootExecMu.Lock()
	execID := m.bootExecs[containerID]
	m.bootExecMu.Unlock()
	if execID == "" {
		return false
	}
	ictx, cancel := context.WithTimeout(ctx, bootstrapFingerprintTimeout)
	defer cancel()
	insp, err := m.docker.InspectExec(ictx, execID)
	if err != nil || insp.Running || insp.ExitCode != 0 {
		return false
	}
	m.bootExecMu.Lock()
	if m.bootExecs[containerID] == execID {
		delete(m.bootExecs, containerID)
	}
	m.bootExecMu.Unlock()
	return true
}

// errBootstrapStillRunning: bootstrap.sh from an earlier bootstrap of the
// container (whose wait ended early) is still running.
var errBootstrapStillRunning = errors.New("a previous /workspace/etc/bootstrap.sh is still running in the Pod; not starting another")

// checkPrevBootstrap returns errBootstrapStillRunning while the stage C
// exec recorded in bootExecs for containerID still runs, so two
// bootstrap.sh never run at once (backlog #126). It asks the engine
// (InspectExec), which the bot cannot influence; a finished or unknown
// exec is forgotten.
func (m *SandboxManager) checkPrevBootstrap(ctx context.Context, containerID string) error {
	m.bootExecMu.Lock()
	execID := m.bootExecs[containerID]
	approved := m.bootApproved[containerID]
	m.bootExecMu.Unlock()
	if approved {
		return fmt.Errorf("bootstrap failed: %w", errBootstrapStillRunning)
	}
	if execID == "" {
		return nil
	}
	ictx, cancel := context.WithTimeout(ctx, bootstrapFingerprintTimeout)
	defer cancel()
	insp, err := m.docker.InspectExec(ictx, execID)
	switch {
	case err != nil && !errors.Is(err, ErrNotFound):
		return fmt.Errorf("bootstrap: cannot tell whether the previous bootstrap.sh still runs: %w", err)
	case err == nil && insp.Running:
		return fmt.Errorf("bootstrap failed: %w", errBootstrapStillRunning)
	}
	m.bootExecMu.Lock()
	if m.bootExecs[containerID] == execID {
		delete(m.bootExecs, containerID)
	}
	m.bootExecMu.Unlock()
	return nil
}

// bootstrapSetupScript is bootstrap's stage B (see bootstrap). Its mise
// reshim runs with an empty throwaway MISE_CONFIG_DIR: mise always trusts
// its global config, ~/.config/mise/config.toml in the bot's home, whose
// exec() and _.source templates would run the bot's code under ps.mu;
// reshim needs only what is installed in MISE_DATA_DIR, not the config.
// Its working directory is /, so no project config is read either.
//
// Accepted residual in modes "off" and "rules" (backlog #121, L3): reshim
// still runs the bot's own asdf and vfox plugin code in MISE_DATA_DIR. That
// is at most 20 s of the bot's own code, as the bot, under ps.mu, per boot,
// bounded by the timeout -s KILL, small next to stage C's bootstrap.sh.
// Rejected: MISE_DISABLE_BACKENDS=asdf,vfox, because reshim then deletes
// those tools' shims on every boot. In mode "all" it would run code nobody
// approved, so there it is left out (bootstrapSetup).
var bootstrapSetupScript = bootstrapSetup(false)

// bootstrapSetup is stage B's script; gated leaves out mise reshim.
func bootstrapSetup(gated bool) string {
	if gated {
		return bootstrapSkeletonScript + " ; true"
	}
	return bootstrapSkeletonScript + " ; " + bootstrapReshimScript + " ; true"
}

var bootstrapSkeletonScript = "# ratchet-bootstrap-setup\n" +
	"mkdir -p /workspace/home/.ssh /workspace/home/.docker/contexts /workspace/home/.config/mise " +
	"/workspace/home/.local/bin /workspace/home/.local/share/mise/shims " +
	"/workspace/home/.local/share/d.rymcg.tech/env " +
	"/workspace/projects /workspace/skills /workspace/bots /workspace/etc " +
	"/workspace/.ratchet/procs && chmod 700 /workspace/home/.ssh ; " +
	loginProfileScript + " ; " +
	sshAgentScript

// removeStagedScript removes the archives that an export or import left when
// Ratchet or the container was killed: they hold the Pod's chats and settings.
const removeStagedScript = "rm -rf /workspace/.ratchet/import-* /workspace/.ratchet/export-* 2>/dev/null ; "

const bootstrapReshimScript = "if command -v mise >/dev/null 2>&1 && test -f /workspace/home/.config/mise/config.toml && c=$(mktemp -d); then " +
	"t=; command -v timeout >/dev/null && t=\"timeout -s KILL 20\"; " +
	"MISE_CONFIG_DIR=\"$c\" MISE_GLOBAL_CONFIG_FILE=\"$c/config.toml\" MISE_YES=1 $t mise reshim >/dev/null 2>&1 || true; " +
	"rm -rf \"$c\"; fi"

// bootstrapScriptLauncher starts /workspace/etc/bootstrap.sh, if there is
// one, under timeout -s KILL $0 seconds when /usr/bin/timeout exists.
const bootstrapScriptLauncher = `# ratchet-bootstrap-script
[ -x /workspace/etc/bootstrap.sh ] || exit 0
if [ -x /usr/bin/timeout ]; then exec /usr/bin/timeout -s KILL "$0" /workspace/etc/bootstrap.sh; fi
exec /workspace/etc/bootstrap.sh`

// bootstrapScriptCmd is bootstrap's stage C exec command.
func bootstrapScriptCmd(limit time.Duration) []string {
	return []string{"/bin/sh", "-c", bootstrapScriptLauncher, strconv.Itoa(int(limit / time.Second))}
}

// ownershipTimeout bounds the walk of bootstrap's stage A (ownershipScript),
// bootstrapSetupTimeout stage B and bootstrapScriptTimeout the user's
// bootstrap.sh (stage C); all run under ps.mu on a fresh boot.
// Variables so tests can shorten them.
var (
	ownershipTimeout       = 2 * time.Hour
	bootstrapSetupTimeout  = 60 * time.Second
	bootstrapScriptTimeout = 15 * time.Minute
)

// bootstrapOutputTail is how much of the end of bootstrap's stdout and of
// its stderr is kept.
const bootstrapOutputTail = 16 << 10

// execInContainer creates and starts an exec. When detach is false the stdout,
// stderr and exit code of the (attached) process are returned. Every exec
// defaults to the unprivileged sandbox user unless the caller explicitly sets
// a (hardened root) User.
func (m *SandboxManager) execInContainer(ctx context.Context, containerID string, cfg ExecConfig, detach bool) (stdout, stderr string, exitCode int, err error) {
	if cfg.User == "" {
		cfg.User = sandboxUserSpec
	}
	execID, err := m.docker.CreateExec(ctx, containerID, cfg)
	if err != nil {
		return "", "", 0, err
	}
	if detach {
		return "", "", 0, m.docker.StartExecDetached(ctx, execID)
	}
	so, se, code, err := m.docker.StartExecAttached(ctx, execID, nil)
	return string(so), string(se), code, err
}

// RunBash executes a command in the pod, foregrounding fast commands and
// auto-backgrounding those that exceed wait_seconds (or background: true).
//
// The per-pod mutex ps.mu is held only for the pod-state transitions (ensure,
// detached-wrapper launch, and background job tracking). It is released during
// the foreground exit-receipt polling loop so other same-pod operations
// (RunBash, ReadFile, WriteFile, ManageProcess, ...) can run concurrently while
// a foreground command is still executing. readProcFile/cleanupProcs/exec only
// need the already-captured containerID, never ps itself, so polling without
// ps.mu is safe; if the container disappears mid-poll the exec returns an error
// and RunBash exits cleanly.
func (m *SandboxManager) RunBash(ctx context.Context, req model.BashRequest) (model.BashResult, error) {
	if podKey(req.Pod) == "" {
		return model.BashResult{}, errors.New("sandbox: pod id/slug required")
	}
	ps := m.getPodState(podKey(req.Pod))
	lctx, unlock := ps.lock(ctx)
	ps.pod = req.Pod

	containerID, err := m.ensureLocked(lctx, ps, req.Pod)
	if err != nil {
		unlock()
		return model.BashResult{}, err
	}

	cwd := req.Cwd
	if cwd == "" {
		cwd = workspaceDir
	}
	waitSecs := req.WaitSeconds
	if waitSecs <= 0 {
		waitSecs = 30
	}

	procID := fmt.Sprintf("p%d", m.procSeq.Add(1))
	logPath := procsDir + "/" + procID + ".log"
	pidPath := procsDir + "/" + procID + ".pid"
	exitPath := procsDir + "/" + procID + ".exit"

	// SSH_AUTH_SOCK first, so a Pod or bot env can override it, and also for
	// containers created before containerEnv carried it.
	env := []string{sshAgentEnv}
	env = append(env, commandEnv(req.Pod, req.BotEnv)...)
	if botName := strings.TrimSpace(req.BotName); botName != "" {
		env = append(env, "RATCHET_BOT="+botName)
	}
	env = append(env,
		"RATCHET_CMD="+req.Command,
		"RATCHET_LOG="+logPath,
		"RATCHET_PID="+pidPath,
		"RATCHET_EXIT="+exitPath,
	)

	// The Pod's ssh-agent is started first if it is not up (an agent that died,
	// or a container created before it existed), so keys added with ssh-add in
	// one call are there in the next.
	// Its own programs (bash, setsid) are found on the fixed PATH, the
	// command's on the bot's.
	wrapper := sshAgentScript + `; setsid=$(` + serverPathSh + `; command -v setsid); $setsid "$BASH" -c '( eval "$RATCHET_CMD" ) > "$RATCHET_LOG" 2>&1; ec=$?; echo $ec > "$RATCHET_EXIT"' bash & echo $! > "$RATCHET_PID"`

	if _, _, _, err := m.execInContainer(lctx, containerID, ExecConfig{
		Env:        env,
		WorkingDir: cwd,
		Cmd:        botShellCmd(wrapper),
	}, true); err != nil {
		unlock()
		return model.BashResult{}, err
	}

	newJob := func() *bgJob {
		return &bgJob{
			ProcID:       procID,
			PodID:        req.Pod.ID,
			PodSlug:      req.Pod.Slug,
			BotID:        req.BotID,
			Command:      req.Command,
			LogPath:      logPath,
			NotifyOnExit: req.NotifyOnExit,
			StartedAt:    time.Now(),
		}
	}

	if req.Background {
		m.trackJob(ps, newJob())
		unlock()
		return model.BashResult{Backgrounded: true, ProcID: procID, LogPath: logPath}, nil
	}

	// Foreground: release ps.mu and poll for the exit receipt up to wait_seconds.
	// Concurrent same-pod operations are free to run while we wait.
	unlock()

	deadline := time.Now().Add(time.Duration(waitSecs) * time.Second)
	for {
		exitContent, _, err := m.readProcFile(ctx, req.Pod.Slug, containerID, exitPath, procFileExitMax, false)
		if err != nil {
			return model.BashResult{}, err
		}
		if strings.TrimSpace(exitContent) != "" {
			code, _ := strconv.Atoi(strings.TrimSpace(exitContent))
			logContent := m.bashOutput(ctx, req.Pod.Slug, containerID, logPath)
			m.cleanupProcs(ctx, containerID, logPath, pidPath, exitPath)
			return model.BashResult{Backgrounded: false, Output: logContent, ExitCode: code}, nil
		}
		if time.Now().After(deadline) {
			partial := m.bashOutput(ctx, req.Pod.Slug, containerID, logPath)
			// Promote to a tracked background job. Re-acquire ps.mu briefly and
			// guard against the pod (or its jobs map) having been torn down while
			// we polled without the lock.
			ps.mu.Lock()
			if ps.jobs == nil {
				ps.jobs = map[string]*bgJob{}
			}
			m.trackJob(ps, newJob())
			ps.mu.Unlock()
			return model.BashResult{Backgrounded: true, ProcID: procID, LogPath: logPath, Output: partial}, nil
		}
		select {
		case <-ctx.Done():
			return model.BashResult{}, ctx.Err()
		case <-time.After(100 * time.Millisecond):
		}
	}
}

// trackJob records a background job in the pod state. Caller must hold ps.mu.
func (m *SandboxManager) trackJob(ps *podState, job *bgJob) {
	if ps.jobs == nil {
		ps.jobs = map[string]*bgJob{}
	}
	ps.jobs[job.ProcID] = job
}

// ReassignBotJobs reassigns every active background job in the given pod from
// fromBotID to toBotID, so a bot's still-running processes can follow it across
// a task close handover. With only given, it reassigns no other job than these ProcIDs.
// It returns the sorted ProcIDs of the reassigned jobs.
// The pod argument is the pod key (its ID, or its slug when the ID is empty),
// matching the podKey convention used by the rest of SandboxManager.
func (m *SandboxManager) ReassignBotJobs(podKeyOrID, fromBotID, toBotID string, only ...string) []string {
	ps := m.getPodState(podKeyOrID)
	ps.mu.Lock()
	defer ps.mu.Unlock()

	var reassigned []string
	for _, job := range ps.jobs {
		if job.BotID != fromBotID || len(only) > 0 && !slices.Contains(only, job.ProcID) {
			continue
		}
		job.BotID = toBotID
		reassigned = append(reassigned, job.ProcID)
	}
	sort.Strings(reassigned)
	return reassigned
}

func (m *SandboxManager) cleanupProcs(ctx context.Context, containerID string, paths ...string) {
	_, _, _, _ = m.execInContainer(ctx, containerID, cleanUserExec(ExecConfig{
		AttachStdout: true,
		AttachStderr: true,
	}, nil, append([]string{"rm", "-f"}, paths...)...), false)
}

// ManageProcess lists, tails, or kills tracked background processes.
func (m *SandboxManager) ManageProcess(ctx context.Context, pod model.Pod, action, procID string, tailLines int) (string, error) {
	ps := m.getPodState(podKey(pod))
	ctx, unlock := ps.lock(ctx)
	defer unlock()
	ps.pod = pod

	switch action {
	case "list":
		return m.listProcessesLocked(ctx, ps)
	case "logs":
		return m.logsLocked(ctx, ps, pod, procID, tailLines)
	case "kill":
		return "", m.killLocked(ctx, ps, pod, procID)
	default:
		return "", fmt.Errorf("sandbox: unknown manage_process action %q", action)
	}
}

func (m *SandboxManager) listProcessesLocked(ctx context.Context, ps *podState) (string, error) {
	var lines []string
	procIDs := make([]string, 0, len(ps.jobs))
	for id := range ps.jobs {
		procIDs = append(procIDs, id)
	}
	sort.Strings(procIDs)
	for _, id := range procIDs {
		j := ps.jobs[id]
		state := "running"
		if j.FinishedAt != nil {
			code := -1
			if j.ExitCode != nil {
				code = *j.ExitCode
			}
			state = fmt.Sprintf("exited(%d)", code)
		}
		lines = append(lines, fmt.Sprintf("%s\t%s\t%s\t%s", j.ProcID, j.Command, state, j.LogPath))
	}
	if ps.containerID != "" {
		if top, err := m.containerTopLocked(ctx, ps, ps.containerID); err == nil {
			for _, p := range userProcesses(top) {
				lines = append(lines, fmt.Sprintf("pid\t%d\t%s", p.PID, p.Command))
			}
		}
	}
	return strings.Join(lines, "\n"), nil
}

func (m *SandboxManager) logsLocked(ctx context.Context, ps *podState, pod model.Pod, procID string, tailLines int) (string, error) {
	if procID == "" || !safeProcID.MatchString(procID) {
		return "", fmt.Errorf("sandbox: invalid proc_id %q", procID)
	}
	if tailLines <= 0 {
		tailLines = 100
	}
	containerID, err := m.ensureLocked(ctx, ps, pod)
	if err != nil {
		return "", err
	}
	logPath := procsDir + "/" + procID + ".log"
	content, ok, err := m.readProcLogTail(ctx, pod.Slug, containerID, logPath, procFileLogsTail)
	if err != nil {
		return "", err
	}
	if !ok {
		return "", fmt.Errorf("sandbox: no log for %s", procID)
	}
	return procLogLines(content, tailLines), nil
}

func (m *SandboxManager) killLocked(ctx context.Context, ps *podState, pod model.Pod, procID string) error {
	if procID == "" || !safeProcID.MatchString(procID) {
		return fmt.Errorf("sandbox: invalid proc_id %q", procID)
	}
	if ps.containerID == "" {
		return errors.New("sandbox: pod container is not running")
	}
	insp, err := m.docker.InspectContainer(ctx, ps.containerID)
	if err != nil || !insp.State.Running {
		return errors.New("sandbox: pod container is not running")
	}
	pidPath := procsDir + "/" + procID + ".pid"
	pidStr, _, err := m.readProcFile(ctx, pod.Slug, ps.containerID, pidPath, procFileExitMax, false)
	if err != nil {
		return err
	}
	pid, err := strconv.Atoi(strings.TrimSpace(pidStr))
	if err != nil || pid <= 0 {
		return fmt.Errorf("sandbox: no pid for %s", procID)
	}
	cmd := fmt.Sprintf("kill -TERM -%d 2>/dev/null || kill -TERM %d 2>/dev/null", pid, pid)
	kctx, cancel := context.WithTimeout(ctx, serverExecTimeout)
	defer cancel()
	_, _, _, err = m.execInContainer(kctx, ps.containerID, cleanUserExec(ExecConfig{
		AttachStdout: true,
		AttachStderr: true,
	}, nil, "sh", "-c", cmd), false)
	return err
}

// ReadFile returns line-numbered text from /workspace, /opt/ratchet/skills, or
// /opt/ratchet/builtin-skills.
func (m *SandboxManager) ReadFile(ctx context.Context, pod model.Pod, path string, startLine, endLine int) (string, error) {
	clean, err := validatePath(path, workspaceDir, globalSkills, builtinSkills)
	if err != nil {
		return "", err
	}
	ps := m.getPodState(podKey(pod))
	ctx, unlock := ps.lock(ctx)
	defer unlock()
	ps.pod = pod
	containerID, err := m.ensureLocked(ctx, ps, pod)
	if err != nil {
		return "", err
	}
	// Bounded (backlog #112); a missing file reads as empty, as before.
	rd, err := m.readUserFile(ctx, containerID, clean, userFileEditMax, true, false)
	if errors.Is(err, errUserFileMissing) {
		return "", nil
	}
	if err != nil {
		return "", err
	}
	return lineRange(string(rd.data), startLine, endLine), nil
}

// ReadFileBytes reads raw bytes (e.g. PNG/JPEG) from a /workspace file without
// trimming or newline conversion. It requests maxBytes+1 bytes so an oversized
// file is detected and rejected rather than silently truncated.
func (m *SandboxManager) ReadFileBytes(ctx context.Context, pod model.Pod, path string, maxBytes int) ([]byte, error) {
	clean, err := validatePath(path, workspaceDir)
	if err != nil {
		return nil, err
	}
	if maxBytes <= 0 {
		maxBytes = 16 << 20
	}
	ps := m.getPodState(podKey(pod))
	ctx, unlock := ps.lock(ctx)
	defer unlock()
	ps.pod = pod
	containerID, err := m.ensureLocked(ctx, ps, pod)
	if err != nil {
		return nil, err
	}
	// Bounded (backlog #112): a missing file, or one that is not a regular
	// file (a FIFO, a device, a directory), is "not found" so HTTP callers
	// answer 404 instead of logging a server error for a stale image link.
	// The checks and the read are one exec, so the file cannot be swapped
	// between them.
	rd, err := m.readUserFile(ctx, containerID, clean, maxBytes, true, false)
	if errors.Is(err, errUserFileNotRegular) || errors.Is(err, errUserFileIsDir) {
		return nil, fmt.Errorf("sandbox: file %s: %w: %w", path, model.ErrWorkspaceNotFound, os.ErrNotExist)
	}
	var tooLarge *userFileTooLargeError
	if errors.As(err, &tooLarge) {
		return nil, fmt.Errorf("sandbox: file %s exceeds %d bytes", path, maxBytes)
	}
	if err != nil {
		return nil, err
	}
	return rd.data, nil
}

// workspaceListPy is the Python 3 listing script used by ListWorkspaceDir.
// It emits a compact JSON array of {"n","d","s","m"} objects for the immediate
// children of the directory named by argv[1], skipping "." / "..", broken
// symlinks, and symlinks whose resolved target escapes /workspace.
const workspaceListPy = `
import os, sys, json
root = sys.argv[1]
if not os.path.exists(root):
    sys.exit(44)
if not os.path.isdir(root):
    sys.exit(45)

def is_empty_dir(p):
    try:
        with os.scandir(p) as it:
            for entry in it:
                if p == '/workspace' and entry.name == '.ratchet':
                    continue
                if entry.is_symlink():
                    try:
                        os.stat(entry.path)
                    except OSError:
                        continue
                    real = os.path.realpath(entry.path)
                    if not (real == '/workspace' or real.startswith('/workspace/')):
                        continue
                return False
        return True
    except OSError:
        return False

out = []
for name in os.listdir(root):
    if name in ('.', '..'):
        continue
    full = os.path.join(root, name)
    try:
        st = os.stat(full)
    except OSError:
        continue
    if os.path.islink(full):
        real = os.path.realpath(full)
        if not (real == '/workspace' or real.startswith('/workspace/')):
            continue
    is_dir = os.path.isdir(full)
    empty = is_empty_dir(full) if is_dir else False
    out.append({"n": name, "d": is_dir, "e": empty, "s": 0 if is_dir else st.st_size, "m": int(st.st_mtime)})
json.dump(out, sys.stdout)
`

// workspaceListSh is the POSIX sh + stat fallback listing script, emitting the
// same compact JSON array when python3 is unavailable in the sandbox image.
const workspaceListSh = `
d="$1"
[ -e "$d" ] || exit 44
[ -d "$d" ] || exit 45
printf '['
first=1
for e in "$d"/* "$d"/.[!.]* "$d"/..?*; do
  [ -e "$e" ] || continue
  name=${e##*/}
  if [ -L "$e" ]; then
    t=$(readlink -f "$e" 2>/dev/null) || continue
    case "$t" in
      /workspace|/workspace/*) ;;
      *) continue ;;
    esac
  fi
  empty=false
  if [ -d "$e" ]; then
    isd=true; sz=0; empty=true
    for ce in "$e"/* "$e"/.[!.]* "$e"/..?*; do
      [ -e "$ce" ] || continue
      [ "$e" = "/workspace" ] && [ "${ce##*/}" = ".ratchet" ] && continue
      if [ -L "$ce" ]; then
        ct=$(readlink -f "$ce" 2>/dev/null) || continue
        case "$ct" in
          /workspace|/workspace/*) ;;
          *) continue ;;
        esac
      fi
      empty=false
      break
    done
  else
    isd=false; sz=$(stat -c '%s' "$e" 2>/dev/null || printf 0)
  fi
  mt=$(stat -c '%Y' "$e" 2>/dev/null || printf 0)
  n=$(printf '%s' "$name" | sed -e 's/\\/\\\\/g' -e 's/"/\\"/g')
  [ "$first" = 1 ] || printf ','
  first=0
  printf '{"n":"%s","d":%s,"e":%s,"s":%s,"m":%s}' "$n" "$isd" "$empty" "$sz" "$mt"
done
printf ']'
`

// workspaceListEntry is one JSON object emitted by the listing scripts.
type workspaceListEntry struct {
	Name  string `json:"n"`
	IsDir bool   `json:"d"`
	Empty bool   `json:"e"`
	Size  int64  `json:"s"`
	MTime int64  `json:"m"`
}

// ListWorkspaceDir lists the immediate children of dirPath under /workspace,
// sorting directories before files and then by case-insensitive name.
func (m *SandboxManager) ListWorkspaceDir(ctx context.Context, pod model.Pod, dirPath string) ([]model.WorkspaceEntry, error) {
	if dirPath == "" {
		dirPath = workspaceDir
	}
	clean, err := validatePath(dirPath, workspaceDir)
	if err != nil {
		return nil, err
	}
	ps := m.getPodState(podKey(pod))
	ctx, unlock := ps.lock(ctx)
	defer unlock()
	ps.pod = pod
	containerID, err := m.ensureLocked(ctx, ps, pod)
	if err != nil {
		return nil, err
	}
	return m.listWorkspaceDirInContainer(ctx, containerID, clean)
}

func (m *SandboxManager) listWorkspaceDirInContainer(ctx context.Context, containerID, clean string) ([]model.WorkspaceEntry, error) {
	ctx, cancel := context.WithTimeout(ctx, serverExecTimeout)
	defer cancel()
	stdout, stderr, code, err := m.execInContainer(ctx, containerID, cleanUserExec(ExecConfig{
		AttachStdout: true,
		AttachStderr: true,
	}, nil, "python3", "-I", "-c", workspaceListPy, clean), false)
	if code == 44 {
		return nil, fmt.Errorf("sandbox: directory %s: %w: %w", clean, model.ErrWorkspaceNotFound, os.ErrNotExist)
	}
	if code == 45 {
		return nil, fmt.Errorf("sandbox: %s is not a directory", clean)
	}
	if errors.Is(err, errExecOutputTooLarge) {
		// The listing is past StartExecAttached's cap (some 400k entries):
		// the fallback would be cut off too.
		return nil, fmt.Errorf("sandbox: directory %s has too many entries to list", clean)
	}
	if err != nil || code != 0 {
		// python3 unavailable (or script failed): fall back to POSIX sh + stat.
		stdout, stderr, code, err = m.execInContainer(ctx, containerID, cleanUserExec(ExecConfig{
			AttachStdout: true,
			AttachStderr: true,
		}, nil, "sh", "-c", workspaceListSh, "sh", clean), false)
		if code == 44 {
			return nil, fmt.Errorf("sandbox: directory %s: %w: %w", clean, model.ErrWorkspaceNotFound, os.ErrNotExist)
		}
		if code == 45 {
			return nil, fmt.Errorf("sandbox: %s is not a directory", clean)
		}
		if errors.Is(err, errExecOutputTooLarge) {
			return nil, fmt.Errorf("sandbox: directory %s has too many entries to list", clean)
		}
		if err != nil {
			return nil, fmt.Errorf("sandbox: list %s failed: %w", clean, err)
		}
		if code != 0 {
			return nil, fmt.Errorf("sandbox: list %s failed (exit %d): %s", clean, code, strings.TrimSpace(stderr))
		}
	}

	var items []workspaceListEntry
	if err := json.Unmarshal([]byte(stdout), &items); err != nil {
		return nil, fmt.Errorf("sandbox: parse listing of %s: %w", clean, err)
	}
	entries := make([]model.WorkspaceEntry, 0, len(items))
	for _, it := range items {
		entries = append(entries, model.WorkspaceEntry{
			Name:    it.Name,
			Path:    filepath.Join(clean, it.Name),
			IsDir:   it.IsDir,
			Empty:   it.IsDir && it.Empty,
			Size:    it.Size,
			ModTime: time.Unix(it.MTime, 0).UTC(),
		})
	}
	sortWorkspaceEntries(entries)
	return entries, nil
}

// sortWorkspaceEntries orders directories before files, then by case-insensitive
// name ascending, breaking ties with the exact (case-sensitive) name.
func sortWorkspaceEntries(entries []model.WorkspaceEntry) {
	sort.Slice(entries, func(i, j int) bool {
		if entries[i].IsDir != entries[j].IsDir {
			return entries[i].IsDir
		}
		li, lj := strings.ToLower(entries[i].Name), strings.ToLower(entries[j].Name)
		if li != lj {
			return li < lj
		}
		return entries[i].Name < entries[j].Name
	})
}

// podBinariesPy scans a Pod container's effective PATH and installed mise tools,
// emitting compact raw JSON to stdout. It is preferred over the POSIX sh fallback
// (podBinariesSh) whenever python3 is available in the sandbox image.
const podBinariesPy = `import os, json, shutil, subprocess, sys

path = os.environ.get("RATCHET_SCAN_PATH", os.environ.get("PATH", ""))
mise_data = os.environ.get("MISE_DATA_DIR") or "/workspace/home/.local/share/mise"

def collect_bins(root):
    bins = {}
    root = root.rstrip("/")
    if not root or not os.path.isdir(root):
        return bins
    def add_bins(p):
        try:
            names = os.listdir(p)
        except OSError:
            return
        for name in names:
            full = os.path.join(p, name)
            try:
                if os.path.isfile(full) and os.access(full, os.X_OK):
                    st = os.stat(full)
                    bins[name] = {"real_path": os.path.realpath(full), "size": st.st_size, "mtime": int(st.st_mtime)}
            except OSError:
                continue
    bin_dirs = []
    def find_bins(p, depth):
        if depth > 3:
            return
        try:
            it = os.scandir(p)
        except OSError:
            return
        with it:
            for e in it:
                try:
                    isdir = e.is_dir(follow_symlinks=True)
                except OSError:
                    continue
                if not isdir:
                    continue
                if e.name == "bin":
                    bin_dirs.append(e.path)
                elif depth < 3:
                    find_bins(e.path, depth + 1)
    find_bins(root, 1)
    if bin_dirs:
        for bd in bin_dirs:
            add_bins(bd)
    else:
        add_bins(root)
    return bins

path_dirs = []
binaries = []
seen_paths = set()
seen_real = set()
for d in path.split(":"):
    if not d or not os.path.isabs(d):
        continue
    if d in seen_paths:
        continue
    seen_paths.add(d)
    exists = os.path.isdir(d)
    real_d = ""
    try:
        real_d = os.path.realpath(d)
    except OSError:
        real_d = d
    path_dirs.append({"path": d, "real_path": real_d, "exists": exists})
    if not exists or real_d in seen_real:
        continue
    seen_real.add(real_d)
    try:
        it = os.scandir(d)
    except OSError:
        continue
    with it:
        for e in it:
            full = e.path
            try:
                if not os.path.isfile(full) or not os.access(full, os.X_OK):
                    continue
                rp = os.path.realpath(full)
                st = os.stat(full)
            except OSError:
                continue
            binaries.append({"name": e.name, "dir": d, "path": full, "real_path": rp, "size": st.st_size, "mtime": int(st.st_mtime)})

mise_tools = []
if shutil.which("mise") and not os.environ.get("RATCHET_SCAN_NO_MISE"):
    try:
        p = subprocess.run(["mise", "ls", "--json"], capture_output=True, text=True, timeout=10)
        if p.returncode == 0 and p.stdout.strip():
            data = json.loads(p.stdout)
            if isinstance(data, dict):
                for tool, versions in data.items():
                    if not isinstance(versions, list):
                        continue
                    for v in versions:
                        if not isinstance(v, dict) or not v.get("installed"):
                            continue
                        install_path = v.get("install_path", "")
                        src_obj = v.get("source")
                        if isinstance(src_obj, dict):
                            src = src_obj.get("path") or src_obj.get("type") or ""
                        else:
                            src = ""
                        mise_tools.append({
                            "name": tool,
                            "version": v.get("version", ""),
                            "requested_version": v.get("requested_version", ""),
                            "active": bool(v.get("active")),
                            "install_path": install_path,
                            "source": src,
                            "bin_paths": collect_bins(install_path),
                        })
    except Exception:
        pass

json.dump({"path": path, "mise_data_dir": mise_data, "path_dirs": path_dirs, "binaries": binaries, "mise_tools": mise_tools}, sys.stdout)
`

// podBinariesSh is the POSIX sh + stat fallback emitted when python3 is missing.
// It scans the same PATH entries (best effort) but reports no mise tools.
const podBinariesSh = `PATHVAR=${RATCHET_SCAN_PATH-${PATH:-}}
esc() {
  printf '%s' "$1" | sed -e 's/\\/\\\\/g' -e 's/"/\\"/g'
}
IFS=:
set -- $PATHVAR
unset IFS
printf '{"path_dirs":['
first=1
seen=""
seen_real=""
for d in "$@"; do
  [ -n "$d" ] || continue
  case "$d" in /*) ;; *) continue ;; esac
  case "
$seen
" in *"
$d
"*) continue ;; esac
  seen="$seen
$d"
  exists=false
  [ -d "$d" ] && exists=true
  real_d=$(readlink -f "$d" 2>/dev/null || printf '%s' "$d")
  [ "$first" = 1 ] || printf ','
  first=0
  printf '{"path":"%s","real_path":"%s","exists":%s}' "$(esc "$d")" "$(esc "$real_d")" "$exists"
done
printf '],"binaries":['
first=1
for d in "$@"; do
  [ -n "$d" ] || continue
  case "$d" in /*) ;; *) continue ;; esac
  [ -d "$d" ] || continue
  real_d=$(readlink -f "$d" 2>/dev/null || printf '%s' "$d")
  case "
$seen_real
" in *"
$real_d
"*) continue ;; esac
  seen_real="$seen_real
$real_d"
  for f in "$d"/* "$d"/.[!.]* "$d"/..?*; do
    [ -e "$f" ] || continue
    [ -f "$f" ] || continue
    [ -x "$f" ] || continue
    rp=$(readlink -f "$f" 2>/dev/null || printf '%s' "$f")
    sz=$(stat -c '%s' "$f" 2>/dev/null || printf 0)
    mt=$(stat -c '%Y' "$f" 2>/dev/null || printf 0)
    name=${f##*/}
    [ "$first" = 1 ] || printf ','
    first=0
    printf '{"name":"%s","dir":"%s","path":"%s","real_path":"%s","size":%s,"mtime":%s}' "$(esc "$name")" "$(esc "$d")" "$(esc "$f")" "$(esc "$rp")" "$sz" "$mt"
  done
done
printf '],"mise_tools":[]}'
`

// podBinariesCmd runs the scan inside the container, preferring python3 and
// falling back to POSIX sh. The leading marker comment lets the fake Docker in
// sandbox_test.go recognize (and stub) this exact script.
const podBinariesCmd = `# ratchet-pod-binaries-scan
if command -v python3 >/dev/null 2>&1; then
python3 -I - <<'PYEOF'
` + podBinariesPy + `
PYEOF
exit $?
fi
` + podBinariesSh

// podScanEnv returns the variables the binaries scan runs with: the PATH it
// lists (RATCHET_SCAN_PATH), MISE_DATA_DIR and, when set, MISE_CONFIG_DIR,
// each the container's (its Config.Env: the image's ENV and containerEnv),
// overridden by the Pod's own Env.
func podScanEnv(containerEnv, podEnv []string) []string {
	var path, miseData, miseConfig string
	for _, list := range [][]string{containerEnv, podEnv} {
		for _, kv := range list {
			if v, ok := strings.CutPrefix(kv, "PATH="); ok {
				path = v
			} else if v, ok := strings.CutPrefix(kv, "MISE_DATA_DIR="); ok {
				miseData = v
			} else if v, ok := strings.CutPrefix(kv, "MISE_CONFIG_DIR="); ok {
				miseConfig = v
			}
		}
	}
	if miseData == "" {
		miseData = "/workspace/home/.local/share/mise"
	}
	env := []string{"RATCHET_SCAN_PATH=" + path, "MISE_DATA_DIR=" + miseData}
	if miseConfig != "" {
		env = append(env, "MISE_CONFIG_DIR="+miseConfig)
	}
	return env
}

// rawPodBinariesScan is the raw JSON emitted by podBinariesCmd.
type rawPodBinariesScan struct {
	Path        string           `json:"path"`
	MiseDataDir string           `json:"mise_data_dir"`
	PathDirs    []rawPodPathDir  `json:"path_dirs"`
	Binaries    []rawPodBinary   `json:"binaries"`
	MiseTools   []rawPodMiseTool `json:"mise_tools"`
}

type rawPodPathDir struct {
	Path     string `json:"path"`
	RealPath string `json:"real_path"`
	Exists   bool   `json:"exists"`
}

type rawPodBinary struct {
	Name     string `json:"name"`
	Dir      string `json:"dir"`
	Path     string `json:"path"`
	RealPath string `json:"real_path"`
	Size     int64  `json:"size"`
	MTime    int64  `json:"mtime"`
}

type rawPodMiseTool struct {
	Name             string                       `json:"name"`
	Version          string                       `json:"version"`
	RequestedVersion string                       `json:"requested_version"`
	Active           bool                         `json:"active"`
	InstallPath      string                       `json:"install_path"`
	Source           string                       `json:"source"`
	BinPaths         map[string]rawPodMiseBinPath `json:"bin_paths"`
}

type rawPodMiseBinPath struct {
	RealPath string `json:"real_path"`
	Size     int64  `json:"size"`
	MTime    int64  `json:"mtime"`
}

// ListPodBinaries inspects the executables and installed mise tools on a Pod
// container's effective PATH. It never touches the encrypted-Pod auto-lock timer
// and never holds the per-pod mutex across the container exec.
func (m *SandboxManager) ListPodBinaries(ctx context.Context, pod model.Pod, wake bool) (model.PodBinariesResponse, error) {
	empty := func() model.PodBinariesResponse {
		return model.PodBinariesResponse{
			PathDirs:  []model.PodPathDir{},
			MiseTools: []model.PodMiseTool{},
			Binaries:  []model.PodBinary{},
		}
	}

	locked, _ := m.podLockState(pod)
	if locked {
		if wake {
			return model.PodBinariesResponse{}, model.ErrPodLocked
		}
		res := empty()
		res.PodID = pod.ID
		res.Active = false
		res.State = "locked"
		res.Encrypted = pod.Encrypted
		res.Locked = true
		return res, nil
	}

	if wake {
		if err := m.EnsurePodResources(ctx, pod); err != nil {
			return model.PodBinariesResponse{}, err
		}
	}

	insp, err := m.inspectPodContainer(ctx, pod)
	if errors.Is(err, ErrNotFound) || (err == nil && !insp.State.Running) {
		res := empty()
		res.PodID = pod.ID
		res.Active = false
		res.State = "reaped"
		res.Encrypted = pod.Encrypted
		return res, nil
	}
	if err != nil {
		return model.PodBinariesResponse{}, err
	}

	scanCtx, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()

	// The scan lists the Pod's own PATH, but runs with a clean env and the
	// fixed PATH (cleanUserExec): the PATH and mise data dir to scan are
	// handed over as RATCHET_SCAN_PATH and MISE_DATA_DIR. In mode "all" (or
	// when the mode cannot be read) mise itself, which runs code from its
	// config and plugins in the bot's folders, is not asked for its tools.
	scanEnv := podScanEnv(insp.Config.Env, commandEnv(pod, nil))
	if gate, gerr := m.bootGateFor(ctx, pod); gate != nil || gerr != nil {
		scanEnv = append(scanEnv, "RATCHET_SCAN_NO_MISE=1")
	}
	stdout, stderr, code, err := m.execInContainer(scanCtx, insp.ID, cleanUserExec(ExecConfig{
		AttachStdout: true,
		AttachStderr: true,
		WorkingDir:   "/workspace",
	}, scanEnv, "sh", "-c", podBinariesCmd), false)
	if err != nil {
		return model.PodBinariesResponse{}, err
	}
	if code != 0 {
		return model.PodBinariesResponse{}, fmt.Errorf("sandbox: pod binaries scan failed (exit %d): %s", code, strings.TrimSpace(stderr))
	}

	var raw rawPodBinariesScan
	if err := json.Unmarshal([]byte(stdout), &raw); err != nil {
		return model.PodBinariesResponse{}, fmt.Errorf("sandbox: parse pod binaries scan: %w", err)
	}

	res := buildPodBinariesResponse(pod, raw)
	res.PodID = pod.ID
	res.Active = true
	res.State = "active"
	res.Encrypted = pod.Encrypted
	res.Locked = false
	return res, nil
}

// hasPathPrefix reports whether p equals prefix or lies beneath it (segment-aware).
func hasPathPrefix(p, prefix string) bool {
	if p == "" || prefix == "" {
		return false
	}
	cp := filepath.Clean(p)
	cpre := filepath.Clean(prefix)
	if cp == cpre {
		return true
	}
	return strings.HasPrefix(cp, cpre+"/")
}

// classifyPodBinaryOrigin buckets a PATH entry (or its resolved target) into
// "mise", "workspace", "system", or "local".
func classifyPodBinaryOrigin(dir, realPath, miseDataDir string) string {
	miseDataDir = filepath.Clean(miseDataDir)
	if miseDataDir == "" || miseDataDir == "." || miseDataDir == "/" {
		miseDataDir = "/workspace/home/.local/share/mise"
	}
	if hasPathPrefix(dir, miseDataDir) || hasPathPrefix(realPath, miseDataDir) {
		return "mise"
	}
	if hasPathPrefix(dir, "/workspace") || hasPathPrefix(realPath, "/workspace") {
		return "workspace"
	}
	switch dir {
	case "/usr/bin", "/usr/sbin", "/bin", "/sbin":
		return "system"
	}
	return "local"
}

// miseBinary finds the installed mise tool that provides a shim named `name`
// (preferring an active version) and returns the resolved target binary's real
// path/size/mtime inside that tool's install_path.
func (raw rawPodBinariesScan) miseBinary(name string) (toolName, version, realPath string, size, mtime int64, ok bool) {
	var fallback *rawPodMiseTool
	var fallbackBP rawPodMiseBinPath
	for i := range raw.MiseTools {
		bp, found := raw.MiseTools[i].BinPaths[name]
		if !found {
			continue
		}
		if raw.MiseTools[i].Active {
			return raw.MiseTools[i].Name, raw.MiseTools[i].Version, bp.RealPath, bp.Size, bp.MTime, true
		}
		if fallback == nil {
			mt := raw.MiseTools[i]
			fallback = &mt
			fallbackBP = bp
		}
	}
	if fallback != nil {
		return fallback.Name, fallback.Version, fallbackBP.RealPath, fallbackBP.Size, fallbackBP.MTime, true
	}
	return "", "", "", 0, 0, false
}

// buildPodBinariesResponse finalizes the raw scan: it classifies origins,
// attributes mise shims to their tools, dedupes PATH precedence (recording
// shadowed entries), sorts, and caps the winning binary list at 5000.
func buildPodBinariesResponse(pod model.Pod, raw rawPodBinariesScan) model.PodBinariesResponse {
	miseDataDir := raw.MiseDataDir
	if miseDataDir == "" && pod.Env != nil {
		miseDataDir = pod.Env["MISE_DATA_DIR"]
	}
	if miseDataDir == "" {
		miseDataDir = "/workspace/home/.local/share/mise"
	}

	pathDirs := make([]model.PodPathDir, 0, len(raw.PathDirs))
	dirIndex := make(map[string]int, len(raw.PathDirs))
	for _, d := range raw.PathDirs {
		dirIndex[d.Path] = len(pathDirs)
		pathDirs = append(pathDirs, model.PodPathDir{
			Path:     d.Path,
			RealPath: d.RealPath,
			Origin:   classifyPodBinaryOrigin(d.Path, d.RealPath, miseDataDir),
			Exists:   d.Exists,
		})
	}

	miseTools := make([]model.PodMiseTool, 0, len(raw.MiseTools))
	for _, mt := range raw.MiseTools {
		tool := model.PodMiseTool{
			Name:             mt.Name,
			Version:          mt.Version,
			RequestedVersion: mt.RequestedVersion,
			Active:           mt.Active,
			InstallPath:      mt.InstallPath,
			Source:           mt.Source,
			Binaries:         make([]string, 0, len(mt.BinPaths)),
		}
		for exe := range mt.BinPaths {
			tool.Binaries = append(tool.Binaries, exe)
		}
		sort.Strings(tool.Binaries)
		miseTools = append(miseTools, tool)
	}
	sort.Slice(miseTools, func(i, j int) bool {
		if miseTools[i].Name != miseTools[j].Name {
			return miseTools[i].Name < miseTools[j].Name
		}
		if miseTools[i].Active != miseTools[j].Active {
			return miseTools[i].Active
		}
		return miseTools[i].Version < miseTools[j].Version
	})

	binaries := make([]model.PodBinary, 0, len(raw.Binaries))
	winner := make(map[string]int, len(raw.Binaries))
	for _, b := range raw.Binaries {
		if b.Name == "" {
			continue
		}
		origin := classifyPodBinaryOrigin(b.Dir, b.RealPath, miseDataDir)
		bin := model.PodBinary{
			Name:     b.Name,
			Path:     b.Path,
			Dir:      b.Dir,
			RealPath: b.RealPath,
			Origin:   origin,
			Size:     b.Size,
			ModTime:  b.MTime,
		}
		if origin == "mise" {
			if toolName, version, rp, size, mtime, ok := raw.miseBinary(b.Name); ok {
				bin.Tool = toolName
				bin.Version = version
				bin.RealPath = rp
				bin.Size = size
				bin.ModTime = mtime
			} else {
				// A mise shim resolves to /usr/local/bin/mise; never surface that.
				bin.RealPath = ""
				bin.Size = 0
				bin.ModTime = 0
			}
		}
		if idx, ok := winner[b.Name]; ok {
			binaries[idx].Shadowed = append(binaries[idx].Shadowed, b.Path)
		} else {
			winner[b.Name] = len(binaries)
			binaries = append(binaries, bin)
			if di, ok := dirIndex[b.Dir]; ok {
				pathDirs[di].Count++
			}
		}
	}

	sort.Slice(binaries, func(i, j int) bool {
		li, lj := strings.ToLower(binaries[i].Name), strings.ToLower(binaries[j].Name)
		if li != lj {
			return li < lj
		}
		return binaries[i].Name < binaries[j].Name
	})

	truncated := false
	if len(binaries) > 5000 {
		binaries = binaries[:5000]
		truncated = true
	}

	return model.PodBinariesResponse{
		PodID:     pod.ID,
		Active:    true,
		State:     "active",
		Path:      raw.Path,
		PathDirs:  pathDirs,
		MiseTools: miseTools,
		Binaries:  binaries,
		Truncated: truncated,
	}
}

// TrimIncompleteUTF8 removes a trailing partial UTF-8 multi-byte rune (at most
// utf8.UTFMax-1 continuation bytes) when truncated is true, so a max-bytes cut
// never yields invalid UTF-8. It returns the (possibly trimmed) byte slice.
func TrimIncompleteUTF8(data []byte, truncated bool) []byte {
	if !truncated || utf8.Valid(data) {
		return data
	}
	for i := 1; i <= utf8.UTFMax-1 && i <= len(data); i++ {
		if utf8.Valid(data[:len(data)-i]) {
			return data[:len(data)-i]
		}
	}
	return data
}

// ReadWorkspaceFile returns a bounded preview of a /workspace file (or marks it
// a directory), preserving raw bytes 1:1 after the size header.
func (m *SandboxManager) ReadWorkspaceFile(ctx context.Context, pod model.Pod, path string, maxBytes int) (model.WorkspaceFilePreview, error) {
	clean, err := validatePath(path, workspaceDir)
	if err != nil {
		return model.WorkspaceFilePreview{}, err
	}
	if maxBytes <= 0 {
		maxBytes = 1 << 20
	}
	ps := m.getPodState(podKey(pod))
	ctx, unlock := ps.lock(ctx)
	defer unlock()
	ps.pod = pod
	containerID, err := m.ensureLocked(ctx, ps, pod)
	if err != nil {
		return model.WorkspaceFilePreview{}, err
	}

	// Bounded (backlog #112): the size comes from stat (a FIFO or a device
	// is refused, never read to its end), the read is capped at maxBytes and
	// runs through userShellExec.
	rd, err := m.readUserFile(ctx, containerID, clean, maxBytes, false, true)
	switch {
	case errors.Is(err, errUserFileIsDir):
		return model.WorkspaceFilePreview{Path: clean, IsDir: true}, nil
	case errors.Is(err, errUserFileOutside):
		return model.WorkspaceFilePreview{}, fmt.Errorf("sandbox: path %s resolves outside /workspace", clean)
	case errors.Is(err, errUserFileMissing):
		return model.WorkspaceFilePreview{}, fmt.Errorf("%w: sandbox: file %s: %w", model.ErrWorkspaceNotFound, clean, os.ErrNotExist)
	case err != nil:
		return model.WorkspaceFilePreview{}, err
	}
	return model.WorkspaceFilePreview{
		Path:      clean,
		IsDir:     false,
		Data:      rd.data,
		TotalSize: rd.size,
		Truncated: rd.size > int64(len(rd.data)),
	}, nil
}

// find7zSh starts the scripts of an export and an import: it finds 7-Zip and
// takes the path of the staged archive, $1. That is inside /workspace/.ratchet, so
// encrypted Pods keep every staged byte inside the encrypted gocryptfs mount
// (never host /tmp).
const find7zSh = `set -eu
if command -v 7zz >/dev/null 2>&1; then
  SEVENZ=7zz
elif command -v 7z >/dev/null 2>&1; then
  SEVENZ=7z
else
  echo "7zip (7zz/7z) is not installed in this Pod container; restart the Pod VM or rebuild the sandbox image" >&2
  exit 45
fi
tmp="$1"
`

// exportWorkspace7zScript archives the Pod's /workspace into a single .7z file.
// 7z cannot stream to stdout with -so (the 7z format seeks back to offset 0 to
// write its 32-byte Start Header), so the archive is written to a temp file
// first, and then `cat` to stdout only after the archive is fully written. This
// guarantees 0 bytes reach dst when 7zip is missing (exit 45) or fails (exit 46).
//
// The Pod's manifest comes over stdin when $2 is "manifest", and goes into the
// archive without being a file in the workspace. A file at its path there is
// never packed: a bot could have written it, and choose what the backup says of
// the approval mode.
const exportWorkspace7zScript = `# ratchet-export
` + find7zSh + `mkdir -p /workspace/.ratchet
find /workspace/.ratchet -maxdepth 1 -name 'export-*' -mmin +60 -delete 2>/dev/null || true
trap 'rm -f "$tmp" "$tmp.tmp"' EXIT INT TERM
if [ -e "$tmp" ] || [ -L "$tmp" ]; then
  echo "$tmp exists" >&2
  exit 46
fi
cd /workspace
if [ "$2" = manifest ]; then
  "$SEVENZ" a -t7z -mx=5 -bd -bb0 -y "$tmp" -si` + model.PodArchiveManifestName + ` >/dev/null 2>&1 || {
    echo "7z archive creation failed (Pod settings)" >&2
    exit 46
  }
fi
rc=0
"$SEVENZ" a -t7z -mx=5 -snl -bd -bb0 -y "$tmp" . -x'!.ratchet' -x'!` + model.PodArchiveManifestName + `' -xr'!*.ratchet-tmp-*' </dev/null >/dev/null 2>&1 || rc=$?
if [ "$rc" -gt 1 ] || [ ! -s "$tmp" ]; then
  echo "7z archive creation failed (exit $rc)" >&2
  exit 46
fi
cat "$tmp"
`

// cappedBuffer is a small io.Writer that keeps at most `cap` bytes of stderr.
type cappedBuffer struct {
	buf bytes.Buffer
	cap int
}

func (c *cappedBuffer) Write(p []byte) (int, error) {
	n := len(p)
	if c.buf.Len() < c.cap {
		remaining := c.cap - c.buf.Len()
		if len(p) > remaining {
			p = p[:remaining]
		}
		_, _ = c.buf.Write(p)
	}
	return n, nil
}

func (c *cappedBuffer) String() string { return c.buf.String() }

// ExportWorkspace7z streams a `.7z` archive of the Pod's /workspace into dst.
// Locked encrypted Pods return ErrPodLocked without booting a container. The
// container ID is resolved under the per-pod lock but the lock is released
// before the long-running StartExecStream call. manifest is the Pod's manifest
// (model.PodArchiveManifestName); without one the archive has none.
func (m *SandboxManager) ExportWorkspace7z(ctx context.Context, pod model.Pod, manifest []byte, dst io.Writer) error {
	if dst == nil {
		dst = io.Discard
	}
	ps := m.getPodState(podKey(pod))
	lctx, unlock := ps.lock(ctx)
	ps.pod = pod
	containerID, err := m.ensureLocked(lctx, ps, pod)
	ps.staging.Add(1)
	unlock()
	defer ps.staging.Add(-1)
	if err != nil {
		return err
	}

	args := []string{"sh", "-c", exportWorkspace7zScript, "sh", "/workspace/.ratchet/export-" + uuid.NewString() + ".7z", ""}
	var stdin io.Reader
	if len(manifest) > 0 {
		args[len(args)-1], stdin = "manifest", bytes.NewReader(manifest)
	}
	execID, err := m.docker.CreateExec(ctx, containerID, cleanUserExec(ExecConfig{
		AttachStdin:  stdin != nil,
		AttachStdout: true,
		AttachStderr: true,
	}, nil, args...))
	if err != nil {
		return err
	}

	stderr := &cappedBuffer{cap: 8 << 10}
	code, err := m.docker.StartExecStream(ctx, execID, stdin, dst, stderr)
	if err != nil {
		return err
	}
	if code != 0 {
		msg := strings.TrimSpace(stderr.String())
		return fmt.Errorf("sandbox: 7z export failed (exit %d): %s", code, msg)
	}
	return nil
}

// The import of a `.7z` archive takes two scripts, so that the server can apply
// the approval mode the archive was made with before any of its files is in the
// workspace (ImportWorkspace7z). Errors go to stderr only.
//
// Exit codes: 45 = no 7zz/7z binary, 47 = empty archive, 46 = extraction failed
// (7-Zip exit 0 = OK, 1 = non-fatal warning, >1 = error).

// importStageScript stages the archive from stdin and prints what it says of the
// Pod's settings: "none" (no manifest), "bad" (it is not a regular file), "big"
// (more than $2 bytes), or "file SIZE" and the manifest. What an import that was
// killed left is removed first: the server runs one at a time per Pod. Nothing is
// written to stdout while `cat > "$tmp"` is reading stdin, so full-duplex socket
// backpressure cannot deadlock the upload. The staged archive stays only when
// this succeeds.
const importStageScript = `# ratchet-import-stage
` + find7zSh + `mkdir -p /workspace/.ratchet
rm -rf /workspace/.ratchet/import-* 2>/dev/null || true # a bot can plant what does not go
find /workspace/.ratchet -maxdepth 1 -name 'export-*' -mmin +60 -delete 2>/dev/null || true
trap 'rm -rf "$tmp" "$tmp.d"' EXIT INT TERM
cat > "$tmp"
if [ ! -s "$tmp" ]; then
  echo "uploaded archive is empty" >&2
  exit 47
fi
mkdir "$tmp.d"
rc=0
"$SEVENZ" x -t7z -aoa -bd -bb0 -y "$tmp" -o"$tmp.d" ` + model.PodArchiveManifestName + ` </dev/null >/dev/null 2>&1 || rc=$?
if [ "$rc" -gt 1 ]; then
  echo "7z archive extraction failed (exit $rc)" >&2
  exit 46
fi
f="$tmp.d/` + model.PodArchiveManifestName + `"
if [ -L "$f" ]; then
  echo bad
elif [ ! -e "$f" ]; then
  echo none
elif [ ! -f "$f" ] || [ ! -r "$f" ]; then
  echo bad
else
  size=$(stat -c %s "$f")
  if [ "$size" -gt "$2" ]; then
    echo big
  else
    echo "file $size"
    cat "$f"
  fi
fi
rm -rf "$tmp.d"
trap - EXIT INT TERM
`

// importExtractScript extracts the staged archive into /workspace, without the
// manifest, which the server already has.
const importExtractScript = `# ratchet-import-extract
` + find7zSh + `trap 'rm -f "$tmp"' EXIT INT TERM
rc=0
"$SEVENZ" x -t7z -aoa -bd -bb0 -y "$tmp" -o/workspace -x'!.ratchet' -x'!.ratchet/*' -x'!` + model.PodArchiveManifestName + `' -xr'!*.ratchet-tmp-*' </dev/null >/dev/null 2>&1 || rc=$?
rm -f "$tmp"
rm -f "/workspace/` + model.PodArchiveManifestName + `" 2>/dev/null || true # can be a folder of the Pod's
if [ "$rc" -gt 1 ]; then
  echo "7z archive extraction failed (exit $rc)" >&2
  exit 46
fi
`

// maxArchiveManifestBytes bounds the manifest of an imported archive, which is
// held in memory.
const maxArchiveManifestBytes = 256 << 20

// parseStagedManifest reads the output of importStageScript.
func parseStagedManifest(out []byte) (model.ArchiveManifest, error) {
	first, data, _ := bytes.Cut(out, []byte("\n"))
	switch line := string(first); line {
	case "none":
		return model.ArchiveManifest{Problem: "it has no Pod settings"}, nil
	case "bad":
		return model.ArchiveManifest{Problem: "its Pod settings are not a readable file"}, nil
	case "big":
		return model.ArchiveManifest{Problem: fmt.Sprintf("its Pod settings are larger than %d MiB", maxArchiveManifestBytes>>20)}, nil
	default:
		size, ok := strings.CutPrefix(line, "file ")
		if n, err := strconv.Atoi(size); !ok || err != nil || n != len(data) {
			return model.ArchiveManifest{}, errors.New("sandbox: 7z import: the archive's Pod settings were cut off while they were read")
		}
		return model.ArchiveManifest{Data: data}, nil
	}
}

// importLimit is model.PodImportLimit (a variable so tests can lower it).
var importLimit = model.PodImportLimit

// ImportWorkspace7z streams a `.7z` archive from src into the Pod's /workspace.
// Locked encrypted Pods return ErrPodLocked without booting a container. The
// container ID is resolved under the per-pod lock but the lock is released
// before the long-running StartExecStream calls.
//
// apply gets the archive's Pod manifest while nothing of the archive is in the
// workspace yet, and no lock is held. Its error ends the import there. The Pod is
// then read again under the per-pod lock, so that a setting its owner saved
// meanwhile counts, and its container is brought in line with it before the
// extraction. So a Pod has the archive's approval mode, firewall,
// env and packages before it has the archive's start-up files, however the import
// ends and whatever starts the Pod meanwhile. When the image with the packages
// cannot be built the files are restored all the same, but no restored script or
// service runs (the error is a *model.ImportPackagesError): the next start, which
// builds the image again, runs them.
//
// The upload ends with ctx, and the import with it; what follows does not: with
// the build and the bootstrap it can take longer than a client or proxy waits. It
// gets model.PodImportLimit; apply's ctx has that deadline, for what its caller has
// to do after the import.
//
// After a successful extraction bootstrap is re-run so restored standard
// directories, `chmod 700 .ssh`, `mise reshim`, and a restored
// `etc/bootstrap.sh` (in mode "all": once approved) apply immediately. The
// autostart services wait for that: none starts during the import.
func (m *SandboxManager) ImportWorkspace7z(ctx context.Context, pod model.Pod, src io.Reader, apply func(ctx context.Context, manifest model.ArchiveManifest) (model.PodReader, error)) (err error) {
	if src == nil {
		return fmt.Errorf("%w: nil archive stream", model.ErrInvalidArchive)
	}
	ps := m.getPodState(podKey(pod))
	defer m.services().holdBoot(pod)()
	defer func() {
		// The upload or the extraction ended with the container of a Pod that
		// was deleted meanwhile: say that, not what the engine said.
		if err != nil && ps.checkNotDeleted() != nil {
			err = model.ErrPodDeleted
		}
	}()
	lctx, unlock := ps.lock(ctx)
	ps.pod = pod
	containerID, err := m.ensureLocked(lctx, ps, pod)
	ps.staging.Add(1)
	unlock()
	defer ps.staging.Add(-1)
	if err != nil {
		return err
	}
	var noPackages *model.ImportPackagesError
	defer func() {
		if noPackages == nil {
			return
		}
		// However it ended: this container is not one of the Pod's.
		cctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), serverExecTimeout)
		defer cancel()
		cctx, unlock := ps.lock(cctx)
		defer unlock()
		if ps.containerID != containerID {
			return
		}
		_ = m.dropContainerLocked(cctx, ps, pod, containerID)
		m.removePodFirewallLocked(cctx, ps, pod)
		m.fireVMStatus(m.reapedStatus(pod))
	}()

	run := func(src io.Reader, dst io.Writer, args ...string) error {
		execID, err := m.docker.CreateExec(ctx, containerID, cleanUserExec(ExecConfig{
			AttachStdin:  src != nil,
			AttachStdout: true,
			AttachStderr: true,
		}, nil, append([]string{"sh", "-c"}, args...)...))
		if err != nil {
			return err
		}
		stderr := &cappedBuffer{cap: 8 << 10}
		code, err := m.docker.StartExecStream(ctx, execID, src, dst, stderr)
		if err != nil {
			return err
		}
		if code == 46 || code == 47 {
			return fmt.Errorf("%w: %s", model.ErrInvalidArchive, strings.TrimSpace(stderr.String()))
		}
		if code != 0 {
			return fmt.Errorf("sandbox: 7z import failed (exit %d): %s", code, strings.TrimSpace(stderr.String()))
		}
		return nil
	}

	staged := "/workspace/.ratchet/import-" + uuid.NewString() + ".7z"
	extracted := false
	defer func() {
		if extracted {
			return
		}
		// The scripts clean up after themselves, but not when the upload was cut
		// off or apply failed.
		cctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), serverExecTimeout)
		defer cancel()
		ec := userShellExec(`rm -rf "$1" "$1.d"`, staged)
		ec.AttachStdout, ec.AttachStderr = true, true
		_, _, _, _ = m.execInContainer(cctx, containerID, ec, false)
	}()
	out := &limitedBuffer{max: maxArchiveManifestBytes + 64}
	if err := run(src, out, importStageScript, "sh", staged, strconv.Itoa(maxArchiveManifestBytes)); err != nil {
		return err
	}
	manifest, err := parseStagedManifest(out.buf)
	if err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), importLimit)
	defer cancel()
	if apply != nil {
		read, err := apply(ctx, manifest)
		if err != nil {
			return err
		}
		lctx, unlock := ps.lock(ctx)
		if pod, err = read(lctx); err != nil {
			unlock()
			return err
		}
		ps.pod = pod
		cid, err := m.ensureLocked(lctx, ps, pod)
		var berr *podImageBuildErr
		if errors.As(err, &berr) {
			log.Printf("ratchet [WARN] import into Pod %q: its startup files wait for the next start: %v", podKey(pod), err)
			noPackages = &model.ImportPackagesError{Cause: berr.cause}
			base := pod
			base.ExtraPackages = nil
			cid, err = m.ensureLocked(lctx, ps, base)
		}
		unlock()
		if cid != "" {
			containerID = cid
		}
		if err != nil {
			return err
		}
	}
	if err := run(nil, io.Discard, importExtractScript, "sh", staged); err != nil {
		return err
	}
	extracted = true
	if noPackages != nil {
		return noPackages
	}

	// Re-bootstrap under ps.mu, so a boot still pending on this container
	// (failBootLocked) is finished by a successful run, or keeps the new
	// error, as resumePendingBootLocked would.
	lctx, unlock = ps.lock(ctx)
	defer unlock()
	if err := lctx.Err(); err != nil {
		return err
	}
	pb := ps.bootPending
	if pb != nil && pb.cid != containerID {
		pb = nil
	}
	if err := m.bootstrap(lctx, pod, containerID); err != nil {
		if pb != nil {
			m.failBootLocked(lctx, ps, containerID, pb.status, pb, err)
		}
		m.services().takeBoot(pod, containerID) // as after a start that failed
		return err
	}
	if pb != nil {
		m.finishBootLocked(lctx, ps, pod, containerID, pb.status)
	} else {
		m.services().noteImported(pod, containerID)
	}
	return nil
}

// writeWorkspaceFileScript streams one file over exec stdin into /workspace.
// The destination is written to a sibling temp file first (so a partial stream
// never leaves a truncated file at dst) and atomically moved into place. The
// temp file lives inside the destination directory (and therefore inside the
// encrypted gocryptfs mount for encrypted Pods). It also re-checks the resolved
// destination directory against /workspace and refuses to overwrite a directory.
//
// Exit codes: 43 = destination resolves outside /workspace, 48 = existing directory.
const writeWorkspaceFileScript = `set -eu
dst="$1"
dir="$(dirname "$dst")"
mkdir -p "$dir"
real_ws="$(cd /workspace && pwd -P)"
real_dir="$(cd "$dir" && pwd -P)"
case "$real_dir" in
  "$real_ws"|"$real_ws"/*) ;;
  *) echo "path escapes /workspace" >&2; exit 43 ;;
esac
if [ -d "$dst" ] && [ ! -L "$dst" ]; then
  echo "destination is an existing directory" >&2
  exit 48
fi
tmp="$dir/.$(basename "$dst").ratchet-tmp-$$"
trap 'rm -f "$tmp"' EXIT
cat > "$tmp"
mv -f "$tmp" "$dst"
trap - EXIT
`

// inspectSecretTargetScript is the quiet POSIX preflight run as UID 1000:1000
// for a secret target path. It emits one line to stdout: KIND|writable|size,
// where KIND is MISSING, DIR, SPECIAL or FILE. Exit codes: 43 = path resolves
// outside /workspace (or reserved .ratchet), 44 = an intermediate parent is an
// existing non-directory, 45 = nearest existing ancestor is not writable.
//
// The ancestor walk starts at dst's parent, never at dst itself: dst is the
// leaf that is classified below, so an existing regular file (or FIFO) there
// is FILE (or SPECIAL), not a non-directory parent component; a dangling
// symlink among the ancestors stops the walk as a non-directory (44). Any
// symlink at dst, dangling or not, is refused (DIR or SPECIAL) because
// writeSecretFileScript will not write through one; a symlink resolving
// outside /workspace (or that cannot be resolved) is exit 43.
const inspectSecretTargetScript = `# ratchet-secret-inspect
dst="$1"
anc="$(dirname "$dst")"
while [ ! -e "$anc" ] && [ ! -L "$anc" ]; do
  anc="$(dirname "$anc")"
done
if [ ! -d "$anc" ]; then
  echo "ERR:parent component $anc is an existing non-directory" >&2
  exit 44
fi
real_ws="$(cd /workspace && pwd -P)"
real_anc="$(cd "$anc" && pwd -P)"
case "$real_anc" in
  "$real_ws"|"$real_ws"/*) ;;
  *) echo "path escapes /workspace" >&2; exit 43 ;;
esac
if [ ! -e "$dst" ] && [ ! -L "$dst" ]; then
  if ! { [ -w "$anc" ] && [ -x "$anc" ]; }; then
    echo "ERR:parent directory $anc is not writable" >&2
    exit 45
  fi
  if command -v realpath >/dev/null 2>&1; then
    rm="$(realpath -m "$dst" 2>/dev/null || true)"
    if [ -n "$rm" ]; then
      case "$rm" in
        "$real_ws"/.ratchet|"$real_ws"/.ratchet/*) echo "path escapes /workspace" >&2; exit 43 ;;
        "$real_ws"/*) ;;
        *) echo "path escapes /workspace" >&2; exit 43 ;;
      esac
    fi
  fi
  printf 'MISSING|1|0\n'
  exit 0
fi
if [ -L "$dst" ]; then
  real_dst="$(readlink -f "$dst" 2>/dev/null || true)"
  if [ -z "$real_dst" ]; then
    echo "path escapes /workspace" >&2
    exit 43
  fi
  case "$real_dst" in
    "$real_ws"/.ratchet|"$real_ws"/.ratchet/*) echo "path escapes /workspace" >&2; exit 43 ;;
    "$real_ws"/*) ;;
    *) echo "path escapes /workspace" >&2; exit 43 ;;
  esac
fi
if [ -d "$dst" ]; then
  printf 'DIR|0|0\n'
  exit 0
fi
if [ -L "$dst" ] || [ ! -f "$dst" ]; then
  printf 'SPECIAL|0|0\n'
  exit 0
fi
real_dir="$(cd "$(dirname "$dst")" && pwd -P)"
case "$real_dir" in
  "$real_ws"/.ratchet|"$real_ws"/.ratchet/*) echo "path escapes /workspace" >&2; exit 43 ;;
  "$real_ws"|"$real_ws"/*) ;;
  *) echo "path escapes /workspace" >&2; exit 43 ;;
esac
if [ -w "$real_dir" ] && [ -x "$real_dir" ] && [ -w "$dst" ]; then
  writable=1
else
  writable=0
fi
sz="$(wc -c < "$dst" 2>/dev/null | tr -d ' ' || echo 0)"
printf 'FILE|%s|%s\n' "$writable" "$sz"
exit 0
`

// writeSecretFileScript atomically writes secret bytes (streamed over exec
// stdin, never in Cmd/Env) to dst with mode 0600, refusing directories and
// symlinks. Exit codes: 43 = reserved .ratchet / escapes /workspace / symlink,
// 48 = existing directory.
//
// It holds against a bot (the same UID) that swaps path components while it
// runs. It cds into dst's directory once with -P and checks that directory's
// physical path, then works only relative to that held working directory, so
// a later swap of any ancestor for a symlink cannot redirect the write (a
// rename of the directory itself stays on the same filesystem; a cross-device
// move removes it, so the create fails).
//
// The temp file is opened once, under noclobber, on fd 3, made 0600 by an
// explicit chmod (a default ACL on the directory overrides umask) before any
// secret byte is written, and the bytes go through that same fd. Noclobber
// is not O_EXCL for every name: the shell opens a name that does not exist
// with O_CREAT|O_EXCL and refuses an existing regular file or a symlink to one
// (or a dangling one), but it still opens an existing symlink to a FIFO or a
// device. So the safety rests on the name being unguessable before that one
// open: 64 bits from /dev/urandom, in the held cwd. (mktemp would create the
// file O_EXCL but then leave a named, listable file for a second open to
// follow after a swap.) This also assumes the tools run here are the image's
// own, not ones the bot planted on PATH, which the exec's clean environment
// provides. The final rename is mv -T, which replaces whatever is at dst's
// name (a symlink swapped in after the check included) instead of moving the
// temp file into the directory it points to; an mv without -T fails the
// write. The temp name is short and fixed-length so a NAME_MAX basename still
// fits.
const writeSecretFileScript = `# ratchet-secret-write
set -eu
umask 077
dst="$1"
dir="$(dirname "$dst")"
base="$(basename "$dst")"
mkdir -p "$dir"
real_ws="$(cd -P /workspace && pwd -P)"
cd -P "$dir"
real_dir="$(pwd -P)"
case "$real_dir" in
  "$real_ws/.ratchet"|"$real_ws/.ratchet"/*) echo "reserved .ratchet path" >&2; exit 43 ;;
  "$real_ws"|"$real_ws"/*) ;;
  *) echo "path escapes /workspace" >&2; exit 43 ;;
esac
if [ -d "./$base" ]; then
  echo "destination is an existing directory" >&2
  exit 48
fi
if [ -L "./$base" ]; then
  echo "refusing to overwrite symlink with secret" >&2
  exit 43
fi
tmp="./.ratchet-secret-$$-$(od -An -N8 -tx1 /dev/urandom | tr -d ' \n')"
trap 'rm -f "$tmp"' EXIT INT TERM
set -C
exec 3> "$tmp"
set +C
chmod 0600 "$tmp"
cat >&3
exec 3>&-
mv -f -T "$tmp" "./$base"
trap - EXIT INT TERM
`

// validateSecretPath performs the Go-side safety checks shared by secret
// preflight and write: the cleaned path must be strictly inside /workspace,
// must not touch the reserved /workspace/.ratchet tree, and must contain no NUL
// byte or other control character (< 0x20, 0x7f): the scripts' $(dirname) and
// $(basename) strip trailing newlines, so "/workspace/f\n" would be inspected
// as missing and then overwrite /workspace/f.
func validateSecretPath(p string) (string, error) {
	if strings.IndexByte(p, 0) >= 0 {
		return "", errors.New("sandbox: path contains NUL byte")
	}
	if strings.IndexFunc(p, func(r rune) bool { return r < 0x20 || r == 0x7f }) >= 0 {
		return "", errors.New("sandbox: path contains a control character")
	}
	c := filepath.Clean(p)
	if c == workspaceDir {
		return "", errors.New("sandbox: path must be inside /workspace (not the root)")
	}
	if !strings.HasPrefix(c, workspaceDir+"/") {
		return "", fmt.Errorf("sandbox: path %q escapes /workspace", p)
	}
	if c == "/workspace/.ratchet" || strings.HasPrefix(c, "/workspace/.ratchet/") {
		return "", errors.New("sandbox: invalid destination path")
	}
	return c, nil
}

// InspectSecretTarget runs the zero-exposure preflight for a secret target path
// without booting a locked encrypted Pod and without ever placing the secret (or
// the path) in a shell's argv beyond the validated $1 positional parameter.
func (m *SandboxManager) InspectSecretTarget(ctx context.Context, pod model.Pod, path string) (model.SecretTargetInfo, error) {
	clean, err := validateSecretPath(path)
	if err != nil {
		return model.SecretTargetInfo{}, err
	}
	if pod.Encrypted {
		if locked, _ := m.podLockState(pod); locked {
			return model.SecretTargetInfo{}, model.ErrPodLocked
		}
	}
	ps := m.getPodState(podKey(pod))
	ctx, unlock := ps.lock(ctx)
	defer unlock()
	ps.pod = pod
	containerID, err := m.ensureLocked(ctx, ps, pod)
	if err != nil {
		return model.SecretTargetInfo{}, err
	}
	ictx, cancel := context.WithTimeout(ctx, serverExecTimeout)
	defer cancel()
	stdout, stderr, code, err := m.execInContainer(ictx, containerID, cleanUserExec(ExecConfig{
		AttachStdout: true,
		AttachStderr: true,
	}, nil, "sh", "-c", inspectSecretTargetScript, "sh", clean), false)
	if err != nil {
		return model.SecretTargetInfo{}, err
	}
	switch code {
	case 0:
		return parseSecretTargetInfo(clean, stdout)
	case 43:
		return model.SecretTargetInfo{}, fmt.Errorf("sandbox: path %s resolves outside /workspace", clean)
	case 44, 45:
		return model.SecretTargetInfo{}, fmt.Errorf("sandbox: %s", strings.TrimSpace(stderr))
	default:
		return model.SecretTargetInfo{}, fmt.Errorf("sandbox: inspect %s failed (exit %d): %s", clean, code, strings.TrimSpace(stderr))
	}
}

// parseSecretTargetInfo decodes the single stdout line emitted by
// inspectSecretTargetScript.
func parseSecretTargetInfo(clean, stdout string) (model.SecretTargetInfo, error) {
	line := strings.TrimSpace(stdout)
	parts := strings.Split(line, "|")
	if len(parts) < 3 {
		return model.SecretTargetInfo{}, fmt.Errorf("sandbox: malformed inspect output for %s", clean)
	}
	writable := parts[1] == "1"
	size, _ := strconv.ParseInt(strings.TrimSpace(parts[2]), 10, 64)
	info := model.SecretTargetInfo{ResolvedPath: clean}
	switch parts[0] {
	case "MISSING":
		info.Writable = writable
	case "DIR":
		info.Exists = true
		info.IsDir = true
	case "SPECIAL":
		info.Exists = true
	case "FILE":
		info.Exists = true
		info.IsRegular = true
		info.Writable = writable
		info.Size = size
	default:
		return model.SecretTargetInfo{}, fmt.Errorf("sandbox: unknown inspect kind %q for %s", parts[0], clean)
	}
	return info, nil
}

// WriteSecretBytes atomically writes secret bytes to a /workspace file with mode
// 0600, streaming the bytes over exec stdin so they never appear in ps(1),
// /proc/<pid>/cmdline, container env, or any CLI argument.
func (m *SandboxManager) WriteSecretBytes(ctx context.Context, pod model.Pod, path string, data []byte) error {
	clean, err := validateSecretPath(path)
	if err != nil {
		return err
	}
	if pod.Encrypted {
		if locked, _ := m.podLockState(pod); locked {
			return model.ErrPodLocked
		}
	}
	ps := m.getPodState(podKey(pod))
	lctx, unlock := ps.lock(ctx)
	ps.pod = pod
	containerID, err := m.ensureLocked(lctx, ps, pod)
	if err != nil {
		unlock()
		return err
	}
	m.touchPod(pod)
	unlock()

	execID, err := m.docker.CreateExec(ctx, containerID, cleanUserExec(ExecConfig{
		AttachStdin:  true,
		AttachStdout: false,
		AttachStderr: true,
	}, nil, "sh", "-c", writeSecretFileScript, "sh", clean))
	if err != nil {
		return err
	}
	stderr := &cappedBuffer{cap: 8 << 10}
	code, err := m.docker.StartExecStream(ctx, execID, bytes.NewReader(data), io.Discard, stderr)
	if err != nil {
		return err
	}
	switch code {
	case 0:
		return nil
	case 43:
		return fmt.Errorf("sandbox: secret write rejected: %s", strings.TrimSpace(stderr.String()))
	case 48:
		return fmt.Errorf("%w: %s", model.ErrPathIsDirectory, clean)
	default:
		return fmt.Errorf("sandbox: secret write %s failed (exit %d): %s", clean, code, strings.TrimSpace(stderr.String()))
	}
}

// countingReader wraps an io.Reader and counts the total bytes read from it.
type countingReader struct {
	r io.Reader
	n int64
}

func (cr *countingReader) Read(p []byte) (int, error) {
	n, err := cr.r.Read(p)
	cr.n += int64(n)
	return n, err
}

// WriteWorkspaceFile streams src into a single /workspace file, returning the
// number of bytes written. A nil src writes a 0-byte file. Locked encrypted
// Pods return ErrPodLocked without booting a container. The container ID is
// resolved under the per-pod lock, but the lock is released before streaming
// src so a large upload never blocks other operations on the same Pod.
func (m *SandboxManager) WriteWorkspaceFile(ctx context.Context, pod model.Pod, path string, src io.Reader) (int64, error) {
	if src == nil {
		src = bytes.NewReader(nil)
	}
	clean, err := validatePath(path, workspaceDir)
	if err != nil {
		return 0, err
	}
	if clean == workspaceDir || clean == "/workspace/.ratchet" || strings.HasPrefix(clean, "/workspace/.ratchet/") {
		return 0, errors.New("sandbox: invalid destination path")
	}

	ps := m.getPodState(podKey(pod))
	lctx, unlock := ps.lock(ctx)
	ps.pod = pod
	containerID, err := m.ensureLocked(lctx, ps, pod)
	if err != nil {
		unlock()
		return 0, err
	}
	m.touchPod(pod)
	unlock()

	execID, err := m.docker.CreateExec(ctx, containerID, cleanUserExec(ExecConfig{
		AttachStdin:  true,
		AttachStdout: false,
		AttachStderr: true,
	}, nil, "sh", "-c", writeWorkspaceFileScript, "sh", clean))
	if err != nil {
		return 0, err
	}

	cr := &countingReader{r: src}
	stderr := &cappedBuffer{cap: 8 << 10}
	code, err := m.docker.StartExecStream(ctx, execID, cr, io.Discard, stderr)
	if err != nil {
		return 0, err
	}
	switch {
	case code == 43:
		return 0, fmt.Errorf("sandbox: path escapes /workspace: %s", strings.TrimSpace(stderr.String()))
	case code == 48:
		return 0, fmt.Errorf("%w: %s", model.ErrPathIsDirectory, clean)
	case code != 0:
		return 0, fmt.Errorf("sandbox: write %s failed (exit %d): %s", clean, code, strings.TrimSpace(stderr.String()))
	}

	m.touchPod(pod)
	return cr.n, nil
}

// WriteFile writes content under /workspace, streaming it over exec stdin.
func (m *SandboxManager) WriteFile(ctx context.Context, pod model.Pod, path, content string) error {
	return m.writeFile(ctx, pod, path, content, pathFollow)
}

// WriteFileExact is WriteFile for a path that was decided on: it writes to exactly that
// path, or fails and changes nothing when a link is in it.
func (m *SandboxManager) WriteFileExact(ctx context.Context, pod model.Pod, path, content string) error {
	return m.writeFile(ctx, pod, path, content, pathExact)
}

func (m *SandboxManager) writeFile(ctx context.Context, pod model.Pod, path, content, links string) error {
	clean, err := validatePath(path, workspaceDir)
	if err != nil {
		return err
	}
	ps := m.getPodState(podKey(pod))
	ctx, unlock := ps.lock(ctx)
	defer unlock()
	ps.pod = pod
	containerID, err := m.ensureLocked(ctx, ps, pod)
	if err != nil {
		return err
	}
	return m.writeFileAtomic(ctx, containerID, clean, strings.NewReader(content), len(content), links)
}

// WriteFileBytesIfActive writes raw bytes to a /workspace file only when the
// pod container is already running (never booting a reaped container). It
// returns false when the pod is inactive or locked.
func (m *SandboxManager) WriteFileBytesIfActive(ctx context.Context, pod model.Pod, path string, data []byte) (bool, error) {
	if locked, _ := m.podLockState(pod); locked {
		return false, nil
	}
	clean, err := validatePath(path, workspaceDir)
	if err != nil {
		return false, err
	}
	ps := m.getPodState(podKey(pod))
	ctx, unlock := ps.lock(ctx)
	defer unlock()
	if ps.containerID == "" {
		return false, nil
	}
	m.dropStaleIDLocked(ctx, ps, pod)
	insp, err := m.docker.InspectContainer(ctx, ps.containerID)
	if errors.Is(err, ErrNotFound) || (err == nil && !insp.State.Running) {
		var stale string
		if err == nil && insp != nil {
			stale = insp.ID
		}
		_ = m.dropContainerLocked(ctx, ps, pod, stale)
		m.removePodFirewallLocked(ctx, ps, pod)
		ps.idleSince = nil
		resetStatsLocked(ps)
		m.fireVMStatus(m.reapedStatus(pod))
		return false, nil
	}
	if err != nil {
		return false, err
	}
	m.touchPod(pod)
	if err := m.writeFileAtomic(ctx, ps.containerID, clean, bytes.NewReader(data), len(data), pathFollow); err != nil {
		return false, err
	}
	return true, nil
}

// EditFile replaces all occurrences of target in a /workspace file.
func (m *SandboxManager) EditFile(ctx context.Context, pod model.Pod, path, target, replacement string) error {
	return m.editFile(ctx, pod, path, target, replacement, pathFollow)
}

// EditFileExact is to EditFile what WriteFileExact is to WriteFile.
func (m *SandboxManager) EditFileExact(ctx context.Context, pod model.Pod, path, target, replacement string) error {
	return m.editFile(ctx, pod, path, target, replacement, pathExact)
}

func (m *SandboxManager) editFile(ctx context.Context, pod model.Pod, path, target, replacement, links string) error {
	if target == "" {
		return errors.New("sandbox: edit_file target is empty")
	}
	clean, err := validatePath(path, workspaceDir)
	if err != nil {
		return err
	}
	ps := m.getPodState(podKey(pod))
	ctx, unlock := ps.lock(ctx)
	defer unlock()
	ps.pod = pod
	containerID, err := m.ensureLocked(ctx, ps, pod)
	if err != nil {
		return err
	}
	if links == pathExact { // so that the error is not one about the text behind a link
		if err := m.writeFileAtomic(ctx, containerID, clean, strings.NewReader(""), 0, pathCheck); err != nil {
			return err
		}
	}
	// Bounded (backlog #112); a missing file has no target, as before.
	rd, err := m.readUserFile(ctx, containerID, clean, userFileEditMax, true, false)
	if err != nil && !errors.Is(err, errUserFileMissing) {
		return err
	}
	current := string(rd.data)
	if !strings.Contains(current, target) {
		return fmt.Errorf("sandbox: edit_file target not found in %s", path)
	}
	updated := strings.ReplaceAll(current, target, replacement)
	return m.writeFileAtomic(ctx, containerID, clean, strings.NewReader(updated), len(updated), links)
}

// How atomicWriteScript treats links in the path.
const (
	pathFollow = ""      // writes through them
	pathExact  = "exact" // refuses them
	pathCheck  = "check" // as pathExact, but only looks
)

// atomicWriteScript (args PATH SIZE NONCE LINKS, data on stdin, run through
// userShellExec) replaces a file so that no abort or cancel can leave it
// truncated or half-written: the data goes to a temporary file next to the
// target first, is checked to be exactly SIZE bytes (a stdin cut short by a
// cancelled client is refused, and the target left as it was), and is then
// renamed over the target. It keeps what an in-place `cat > PATH` kept: a
// symlink is written through (its target is replaced), an existing file's
// mode is kept, and a file the sandbox user does not own, or one with other
// hard links, is rewritten in place from the complete temporary copy so its
// owner and links stay. Anything but a regular file (a FIFO, a directory)
// is refused rather than opened. The temporary file is
// DIR/.NAME.ratchet-tmp-PID-NONCE (NONCE: 16 hex digits), or
// DIR/.ratchet-tmp-PID-NONCE when NAME is over 200 bytes (so it stays within
// NAME_MAX); one a killed write left behind is swept by a later write to the same directory. For
// a DIR without write access it is /tmp/ratchet-write-PID-NONCE, which any later write sweeps. It
// sets no EXIT trap (userShellExec's
// prints the success sentinel): every failure goes through fail, which
// removes what stands under the temporary name once the file was ours, also what another
// process put there, except a folder (the name is random and private, and rm does not follow
// links).
// The new content is read through descriptors opened at the start: on an encrypted Pod
// gocryptfs does not open a file, also not through /proc/self/fd, once its name is gone.
// So a rewrite in place empties the target only when the new content is open and was read
// once in full, and it goes on if the temporary file is replaced. Otherwise the write then
// fails; when that happens in the rename itself, only one with LINKS=exact notices.
// If a rewrite in place breaks off midway (a full disk), the target holds only the start of
// the new content; the error says so and the temporary file stays, with all of it, until swept.
// A SIGKILL during that copy leaves the same, without an error text.
//
// With LINKS=exact the data lands at PATH or nowhere. The script goes down to the folder
// one step at a time, refusing links, and from then on names files relative to it, so that
// a folder swapped later does not lead it elsewhere. It looks again just before the rename,
// which replaces a link rather than following it (-T: also one to a folder). Nothing is
// rewritten in place, as opening the file would follow a link and reach other hard links:
// the latter are cut, and a file of another owner or in a folder without write access is
// refused. This is against links only: a process of the bot that moves real folders, so that
// another one is at PATH when the script looks, steers the write (docs/design.md, *Card*).
const atomicWriteScript = `# ratchet-atomic-write
t=$1 n=$2 links=$4
fail() { printf '%s\n' "$*" >&2; exit 1; }
leads() {
	r=$(readlink -f -- "$1") || r=
	fail "$1 is not a plain path now, it leads to ${r:-another place}: only $1 itself was allowed, so nothing was written. To write there, ask for that path"
}
# readlink, not pwd -P: dash remembers what that said. The x keeps newlines at the end.
in_dir() { [ "$(readlink -f -- . && echo x)" = "$1
x" ]; }
if [ -n "$links" ]; then
	cd / || fail "cannot enter /"
	at= rest=${t#/}
	while :; do
		c=${rest%%/*}
		[ ! -L "./$c" ] || leads "$1"
		[ "$c" != "$rest" ] || break
		rest=${rest#*/}
		if [ ! -e "./$c" ]; then
			[ "$links" != check ] || exit 0
			mkdir -- "./$c" || fail "cannot create $at/$c"
		fi
		cd -P "./$c" || fail "cannot enter $at/$c"
		at=$at/$c
		in_dir "$at" || leads "$1"
	done
	[ "$links" != check ] || exit 0
	t=./$c # not resolved below: a link that comes from now on is refused at the end
elif [ -L "$t" ]; then
	r=$(readlink -f -- "$t") || r=
	[ -n "$r" ] || fail "cannot resolve symlink $t"
	t=$r
fi
if [ -e "$t" ] && [ ! -f "$t" ]; then fail "$t is not a regular file"; fi
d=$(dirname -- "$t") || fail "bad path $t"
mkdir -p -- "$d" || fail "cannot create $d"
# Sweep the temporary files a write killed mid-stream (SIGKILL, as when a
# reset removes the container) left in $d, or in /tmp for a folder without
# write access: only an exact match of our patterns that is a regular file of
# ours, untouched for an hour. One find for each folder, whatever it holds.
h=[0-9a-f][0-9a-f][0-9a-f][0-9a-f]
h=$h$h$h$h u=$(stat -L -c %u /proc/self 2>/dev/null)
sweep() {
	f=$1
	shift
	find "$f/." ! -name . -prune -type f \( "$@" \) -user "$u" -mmin +60 -exec rm -f -- {} + 2>/dev/null
}
if [ -n "$u" ]; then
	sweep "$d" \( -name ".?*.ratchet-tmp-[0-9]*-$h" -o -name ".ratchet-tmp-[0-9]*-$h" \) ! -name "*.ratchet-tmp-*[!0-9]*-$h"
	sweep "${TMPDIR:-/tmp}" -name "ratchet-write-[0-9]*-$h" ! -name "ratchet-write-*[!0-9]*-$h"
fi
inplace=
b=${t##*/}
# A name too long to take the suffix within NAME_MAX (255 bytes) gets the
# short form, which the sweep accepts too. Bytes, not characters: wc -c.
if [ $(($(printf '%s' "$b" | wc -c))) -gt 200 ]; then b=; else b=.$b; fi
if [ -w "$d" ]; then t1=$d/$b.ratchet-tmp-$$-$3; elif [ -n "$links" ]; then fail "no write access to the folder of $1"
else t1=${TMPDIR:-/tmp}/ratchet-write-$$-$3; inplace=1; fi
# The staged file is created here and kept open: 3 to write, 4 and 5 to read it once each.
# All that is done to it goes through these, never through its name, which a process of the
# bot could make a link meanwhile. They are opened at once: when the name is gone, gocryptfs
# opens the file no more, not even through /proc, and does not change its mode.
# (fail exits with 9: any other status is a file that could not be created, so not ours. It
# removes whatever has the name of the staged file then, but no folder: nobody else has a use for that name.)
staged() { [ "$(stat -c %d:%i -- "$1")" = "$i" ]; } # is it still the file with the name $1, and no link?
gone() { fail "the temporary file for $1 was replaced by another process, so nothing was written"; }
(
fail() { rm -f -- "$t1"; printf '%s\n' "$*" >&2; exit 9; }
set -C
{
	set +C
	open=
	{
		open=1
		i=$(stat -L -c %d:%i /proc/self/fd/3) && [ -n "$i" ] ||
			fail "cannot check the temporary file for $1, so nothing was written: the image needs a stat that knows -c and -L, and /proc, or another process removed the file"
		cat >&3 || fail "cannot stage $t"
		got=$(cat <&4 | wc -c) # reads all of it: what cannot be read is found out here
		case $got in '' | *[!0-9\ ]*) fail "cannot size the temporary file for $1, so nothing was written" ;; esac
		got=$((got))
		[ "$got" -eq "$n" ] || fail "short write to $t: $got of $n bytes"
		if [ -e "$t" ]; then
			if [ -n "$links" ]; then
				[ -O "$t" ] || fail "$1 belongs to another user"
			elif [ ! -O "$t" ] || [ "$(stat -c %h -- "$t")" -gt 1 ]; then inplace=1; fi
			if [ -z "$inplace" ]; then
				if m=$(stat -c %a -- "$t") && chmod "$m" /proc/self/fd/3; then :; else
					staged "$t1" || gone "$1"
					fail "cannot copy the mode of $t"
				fi
			fi
		fi
		if [ -n "$inplace" ]; then
			# The target is emptied only when it opens, and 5 is open by then.
			cut=
			{ cut=1; cat <&5; } > "$t" || {
				[ -n "$cut" ] || fail "cannot write $t"
				staged "$t1" || fail "the write to $t broke off, so it may hold only the start of the new content"
				printf '%s\n' "the write to $t broke off, so it may hold only the start of the new content: all of it is in $t1 for now" >&2
				exit 9
			}
			rm -f -- "$t1"
			exit 0
		fi
		if [ -n "$links" ]; then
			[ ! -L "$t" ] && in_dir "$at" || leads "$1"
		fi
		staged "$t1" || gone "$1"
		if [ -n "$links" ]; then
			mv -fT -- "$t1" "$t" || fail "cannot rename over $1"
			staged "$t" || fail "another process replaced $1 during the write, so it may not hold what was to be written: look at it before you go on"
		else
			mv -f -- "$t1" "$t" || fail "cannot rename over $t"
		fi
	} 4< /proc/self/fd/3 5< /proc/self/fd/3
	st=$?
	[ -n "$open" ] || fail "cannot open the temporary file for $1 to read it, so nothing was written: another process removed it, or there is no /proc"
	exit "$st"
} 3> "$t1"
)
case $? in
0) ;;
9) exit 1 ;;
*) fail "cannot create a temporary file for $t" ;;
esac
`

// writeFileExec is the exec of one atomicWriteScript run for path and size
// bytes on stdin: a userShellExec (an empty environment, so neither the
// image's ENV nor the Pod's Env reaches the shell, and a per-call sentinel)
// with a random 16-hex-digit nonce in the temporary file's name.
func writeFileExec(path string, size int, links string) ExecConfig {
	ec := userShellExec(atomicWriteScript, path, strconv.Itoa(size), randomHex(8), links)
	ec.AttachStdin, ec.AttachStdout, ec.AttachStderr = true, true, true
	return ec
}

// writeFileAtomic writes size bytes from data to path in the container
// (atomicWriteScript): an aborted or cancelled write leaves the old file. It
// succeeds only when the script exits 0 and its sentinel is on stdout: an
// image ENV such as LD_TRACE_LOADED_OBJECTS makes sh exit 0 without running.
func (m *SandboxManager) writeFileAtomic(ctx context.Context, containerID, path string, data io.Reader, size int, links string) error {
	ec := writeFileExec(path, size, links)
	execID, err := m.docker.CreateExec(ctx, containerID, ec)
	if err != nil {
		return err
	}
	stdout, stderr, code, err := m.docker.StartExecAttached(ctx, execID, data)
	if err != nil {
		return err
	}
	if code != 0 {
		return fmt.Errorf("sandbox: write %s failed (exit %d): %s", path, code, strings.TrimSpace(string(stderr)))
	}
	return checkRootExec(ec, stdout, "write "+path)
}

// ReadRawFileIfActive reads a raw file only when the pod container is running.
func (m *SandboxManager) ReadRawFileIfActive(ctx context.Context, pod model.Pod, path string) (string, bool, error) {
	if locked, _ := m.podLockState(pod); locked {
		return "", false, nil
	}
	clean, err := validatePath(path, workspaceDir, globalSkills)
	if err != nil {
		return "", false, err
	}
	insp, err := m.inspectPodContainer(ctx, pod)
	if errors.Is(err, ErrNotFound) {
		return "", false, nil
	}
	if err != nil {
		return "", false, err
	}
	if !insp.State.Running {
		return "", false, nil
	}
	// Bounded (backlog #112); a missing file reads as empty, as before.
	rd, err := m.readUserFile(ctx, insp.ID, clean, userFileMemoryMax, true, false)
	if errors.Is(err, errUserFileMissing) {
		return "", true, nil
	}
	if err != nil {
		return "", false, err
	}
	return string(rd.data), true, nil
}

// ListPodSkillFilesIfActive lists pod/bot SKILL.md files without booting a reaped pod.
func (m *SandboxManager) ListPodSkillFilesIfActive(ctx context.Context, pod model.Pod, botName string) ([]model.SkillFileEntry, bool, error) {
	if locked, _ := m.podLockState(pod); locked {
		return nil, false, nil
	}
	insp, err := m.inspectPodContainer(ctx, pod)
	if errors.Is(err, ErrNotFound) {
		return nil, false, nil
	}
	if err != nil {
		return nil, false, err
	}
	if !insp.State.Running {
		return nil, false, nil
	}

	// The listing and each file are bounded (backlog #112): at most
	// userFileSkillCount files, each read up to userFileSkillMax bytes (a
	// larger one, or one that is not a regular file, reads as empty), and
	// find runs through userShellExec, so a planted find cannot answer.
	roots := []string{"/workspace/skills", "/workspace/bots/" + botName + "/skills"}
	lctx, lcancel := context.WithTimeout(ctx, userFileReadTimeout)
	defer lcancel()
	ec := userShellExec(skillFindScript, roots[0], roots[1], strconv.Itoa(userFileSkillCount))
	ec.AttachStdout, ec.AttachStderr = true, true
	execID, err := m.docker.CreateExec(lctx, insp.ID, ec)
	if err != nil {
		return nil, true, err
	}
	listing := &capBuffer{max: userFileSkillCount*4096 + len(ec.rootSentinel) + 1, cut: lcancel}
	code, err := m.docker.StartExecStream(lctx, execID, nil, listing, &capBuffer{max: 4 << 10})
	if listing.over {
		return nil, true, errors.New("sandbox: the SKILL.md listing is too long")
	}
	if err != nil {
		return nil, true, err
	}
	stdout, ran := procFileContent(ec, listing.buf)
	if code != 0 || !ran {
		return nil, true, nil
	}

	var entries []model.SkillFileEntry
	for _, p := range strings.Split(strings.TrimSpace(stdout), "\n") {
		p = strings.TrimSpace(p)
		if p == "" {
			continue
		}
		var content string
		if rd, err := m.readUserFile(ctx, insp.ID, p, userFileSkillMax, true, false); err == nil {
			content = string(rd.data)
		} else if ctx.Err() != nil {
			return nil, true, ctx.Err()
		}
		scope := "pod"
		if strings.HasPrefix(p, "/workspace/bots/") {
			scope = "bot"
		}
		entries = append(entries, model.SkillFileEntry{Scope: scope, SandboxPath: p, Content: content})
	}
	return entries, true, nil
}

// PodStatus reports the live container state of a pod without booting it,
// seeding cached CPU/RAM stats with a single one-shot sample when first called.
func (m *SandboxManager) PodStatus(ctx context.Context, pod model.Pod) (model.PodVMStatus, error) {
	reaped := m.reapedStatus(pod)
	if reaped.Locked {
		return reaped, nil
	}

	insp, err := m.inspectPodContainer(ctx, pod)
	if errors.Is(err, ErrNotFound) {
		return reaped, nil
	}
	if err != nil {
		return reaped, err
	}
	if !insp.State.Running {
		return reaped, nil
	}

	ps := m.getPodState(podKey(pod))
	ctx, unlock := ps.lock(ctx)
	defer unlock()
	if insp, err = m.trackLocked(ctx, ps, pod, insp); err != nil || insp == nil {
		return reaped, err
	}
	ps.seePod(pod)
	return m.buildRunningStatusLocked(ctx, ps, pod, insp.ID, insp.Config.Image, false), nil
}

// trackTimeout bounds the inspections of a call that only looks the container up.
var trackTimeout = 10 * time.Second

// trackLocked records in ps the Pod's running container and returns it, or nil when
// none runs. seen was inspected before the wait for ps.mu, whose holder can have
// replaced it since: it is inspected again unless ps knows it, so that a dead id
// never takes the place of the container's. Caller must hold ps.mu, by ps.lock with
// its ctx: a teardown ends the inspection, and the container goes.
func (m *SandboxManager) trackLocked(ctx context.Context, ps *podState, pod model.Pod, seen *ContainerInspect) (*ContainerInspect, error) {
	if ps.containerID == seen.ID {
		return seen, nil
	}
	ctx, cancel := context.WithTimeout(ctx, trackTimeout)
	defer cancel()
	insp, err := m.inspectPodContainer(ctx, pod)
	if errors.Is(err, ErrNotFound) || (err == nil && !insp.State.Running) || (err != nil && ps.tearingDown()) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	ps.containerID = insp.ID
	return insp, nil
}

// dropStaleIDLocked makes ps.containerID the Pod's running container when the engine
// no longer knows the one it named: that id being gone says nothing of the container
// that has the Pod's name now, which must not be removed for it. Caller must hold
// ps.mu.
func (m *SandboxManager) dropStaleIDLocked(ctx context.Context, ps *podState, pod model.Pod) {
	if ps.containerID == "" {
		return
	}
	if _, err := m.docker.InspectContainer(ctx, ps.containerID); !errors.Is(err, ErrNotFound) {
		return
	}
	if insp, err := m.inspectPodContainer(ctx, pod); err == nil && insp.State.Running {
		ps.containerID = insp.ID
	}
}

// seePod is for a caller that only reads the Pod's state: its copy of the Pod can be
// older than the one the container was started with, whose env the services get.
// Caller must hold ps.mu.
func (ps *podState) seePod(pod model.Pod) {
	if podKey(ps.pod) == "" {
		ps.pod = pod
	}
}

// buildRunningStatusLocked assembles a full PodVMStatus for a running
// container. When sample is true it takes a fresh one-shot stats sample;
// otherwise it only seeds stats if never sampled. Caller must hold ps.mu.
func (m *SandboxManager) buildRunningStatusLocked(ctx context.Context, ps *podState, pod model.Pod, cid, runningImage string, sample bool) model.PodVMStatus {
	image := strings.TrimSpace(runningImage)
	if image == "" {
		image = m.sandboxImage(pod)
	}
	st := model.PodVMStatus{
		PodID:         pod.ID,
		PodSlug:       pod.Slug,
		State:         "active",
		ContainerName: PodContainerName(pod),
		ContainerID:   cid,
		Image:         image,
	}
	st.ImageQuarantined = m.podImageQuarantined(pod)

	userProcs := 0
	var procs []model.ProcessInfo
	if top, err := m.containerTopLocked(ctx, ps, cid); err == nil {
		userProcs = countUserProcs(top)
		procs = processesFromTop(top)
	}
	st.UserProcs = userProcs
	st.Processes = procs
	st.TmuxActive = hasTmuxProcess(procs)

	if sample {
		m.updateStatsLocked(ctx, ps, cid)
	} else {
		m.ensureStatsSeededLocked(ctx, ps, cid)
	}
	st.CPUPercent = ps.lastCPUPercent
	st.CPUCores = ps.lastCPUCores
	caps := m.runningCaps(pod)
	st.CPULimit = caps.cpus
	st.MemoryBytes = ps.lastMemBytes
	st.MemoryLimitBytes = ps.lastMemLimit
	st.MemoryLimitMB = caps.memoryMB
	m.setQuotaCaps(ctx, pod, &st)
	if cfgMem := uint64(podMemoryBytes(st.MemoryLimitMB)); cfgMem > 0 && (st.MemoryLimitBytes == 0 || st.MemoryLimitBytes > cfgMem) {
		st.MemoryLimitBytes = cfgMem
	}
	st.SampledAt = ps.lastSampledAt
	st.ActiveTurns = ps.activeTurns

	if ps.activeTurns > 0 || userProcs > 0 {
		st.State = "active"
		ps.idleSince = nil
	} else if ps.idleSince == nil {
		now := time.Now()
		ps.idleSince = &now
		st.State = "idle_grace"
	} else {
		st.State = "idle_grace"
	}
	st.IdleSince = ps.idleSince
	st.Error = ps.bootPendingError(st.ContainerID)
	st.BootHeld = m.bootHeldFor(ctx, pod, st.ContainerID)
	m.applyLockMeta(pod, &st)
	return st
}

// updateStatsLocked samples one-shot container stats and computes the CPU delta
// percent. Caller must hold ps.mu.
func (m *SandboxManager) updateStatsLocked(ctx context.Context, ps *podState, cid string) {
	st, err := m.docker.ContainerStatsOneShot(ctx, cid)
	if err != nil {
		return
	}
	now := time.Now()
	curTotal := st.CPUStats.CPUUsage.TotalUsage
	curSys := st.CPUStats.SystemCPUUsage
	cores := st.CPUStats.OnlineCPUs
	if cores <= 0 {
		cores = len(st.CPUStats.CPUUsage.PercpuUsage)
	}
	if cores <= 0 {
		cores = 1
	}

	memLimit := st.MemoryStats.Limit
	if cfgMem := uint64(podMemoryBytes(m.runningCaps(ps.pod).memoryMB)); cfgMem > 0 && (memLimit == 0 || memLimit > cfgMem) {
		memLimit = cfgMem
	}
	memUsage := st.MemoryStats.Usage
	if inactive, ok := st.MemoryStats.Stats["inactive_file"]; ok && memUsage > inactive {
		memUsage -= inactive
	}

	var pct float64
	if !ps.lastStatsAt.IsZero() && curTotal >= ps.lastCPUTotal {
		if curSys > ps.lastCPUSystem && cores > 0 {
			pct = (float64(curTotal-ps.lastCPUTotal) / float64(curSys-ps.lastCPUSystem)) * float64(cores) * 100.0
		} else if wallNs := now.Sub(ps.lastStatsAt).Nanoseconds(); wallNs > 0 {
			pct = (float64(curTotal-ps.lastCPUTotal) / float64(wallNs)) * 100.0
		}
	}

	ps.lastCPUTotal = curTotal
	ps.lastCPUSystem = curSys
	ps.lastStatsAt = now
	ps.lastCPUPercent = pct
	ps.lastCPUCores = cores
	ps.lastMemBytes = memUsage
	ps.lastMemLimit = memLimit
	ps.lastSampledAt = &now
}

// ensureStatsSeededLocked takes one non-blocking one-shot sample to seed
// MemoryBytes/MemoryLimitBytes/CPUCores and baseline lastCPUTotal when stats
// have never been sampled. Caller must hold ps.mu.
func (m *SandboxManager) ensureStatsSeededLocked(ctx context.Context, ps *podState, cid string) {
	if ps.lastStatsAt.IsZero() {
		m.updateStatsLocked(ctx, ps, cid)
	}
}

// resetStatsLocked clears cached container/per-process stats. Caller holds ps.mu.
func resetStatsLocked(ps *podState) {
	for id, ex := range ps.topExecs {
		if ex.cid != ps.containerID {
			ps.dropTopExec(id)
		}
	}
	ps.lastStatsAt = time.Time{}
	ps.lastCPUTotal = 0
	ps.lastCPUSystem = 0
	ps.lastCPUPercent = 0
	ps.lastCPUCores = 0
	ps.lastMemBytes = 0
	ps.lastMemLimit = 0
	ps.lastSampledAt = nil
	ps.procSamples = map[string]procCPUSample{}
}

func (m *SandboxManager) reapedStatus(pod model.Pod) model.PodVMStatus {
	image := m.sandboxImage(pod)
	memMB := m.effectiveMemoryLimitMB(pod)
	st := model.PodVMStatus{
		PodID:            pod.ID,
		PodSlug:          pod.Slug,
		State:            "reaped",
		ContainerName:    PodContainerName(pod),
		Image:            image,
		CPULimit:         m.effectiveCPULimit(pod),
		MemoryLimitMB:    memMB,
		MemoryLimitBytes: uint64(podMemoryBytes(memMB)),
		ImageQuarantined: m.podImageQuarantined(pod),
	}
	m.applyLockMeta(pod, &st)
	return st
}

// procTopScript gathers rich per-process telemetry from /proc. It skips its own
// shell ($$) so the probe never appears in `top`, and emits tab-separated rows:
// pid, ppid, user, state, threads, utime, stime, starttime, rss_kb, uptime
// (centiseconds), cmdline — plus "PROC\t<procID>\t<pid>" rows for tracked jobs.
// The first line is "SELF\t<pid>", its own (topExec).
//
// A read can block for as long as a process of the Pod wants: the .pid files are the bot's
// (a FIFO in the place of one that was a file a moment ago), and the kernel reads a cmdline
// from the memory of its process, for which it waits. So a second shell, the watch, ends the
// script and what it runs after 30 s (serverExecTimeout) with a SIGKILL, for the whole process
// group: the engines begin an exec as the leader of one. Where it is not, only the script is
// ended. The watch reads from a pipe that only the script has open, and so ends with it. What
// blocks holds nothing of the exec open: its stdout is a pipe of the script's, its stderr null.
// A process of the Pod's user can still stop both (SIGSTOP): see podState.topRuns.
//
// It reads /proc, or $RATCHET_TOP_PROC in tests, for up to $RATCHET_TOP_SECS there (the exec's
// env is empty).
const procTopScript = `set -u
exec 2>/dev/null
printf 'SELF\t%s\n' "$$"
P=${RATCHET_TOP_PROC:-/proc}
me= group=
read -r me < "/proc/$$/stat"
read -r _ _ group _ <<< "${me##*\) }"
coproc WATCH {
  read -r -t "${RATCHET_TOP_SECS:-30}" _
  [ "$?" -gt 128 ] || exit 0 # the script has ended
  [ "$group" != "$$" ] || kill -KILL 0
  kill -KILL "$$"
}
watch=$WATCH_PID watchfd=${WATCH[1]}
uptime=$(awk '{printf "%.0f", $1 * 100}' "$P/uptime" 2>/dev/null || echo 0)
mypid=$$
for pf in /workspace/.ratchet/procs/*.pid; do
  [ -f "$pf" ] || continue
  procid=${pf##*/}; procid=${procid%.pid}
  jpid=$(cat "$pf" 2>/dev/null)
  # The bot names and fills these files: nothing in a row may hold a tab
  # or a line break (a forged row).
  case $procid in *[$'\t\n\r']*) continue ;; esac
  case $jpid in ''|*[!0-9]*) continue ;; esac
  printf 'PROC\t%s\t%s\n' "$procid" "$jpid"
done
for p in "$P"/[0-9]*; do
  pid=${p##*/}
  [ "$pid" = "$mypid" ] || [ "$pid" = "$watch" ] && continue
  stat=$(cat "$p/stat" 2>/dev/null) || continue
  # comm is between the first "(" and the last ") "; it may hold spaces,
  # parentheses or newlines, so it is cut by the shell, never split.
  comm=${stat#*\(}; comm=${comm%\) *}
  rest=${stat##*\) }
  # Fields 3 on: state ppid pgrp session tty_nr tpgid flags minflt cminflt
  # majflt cmajflt utime stime cutime cstime priority nice num_threads
  # itrealvalue starttime ...
  read -r state ppid _ _ _ _ _ _ _ _ _ utime stime _ _ _ _ threads _ start _ <<< "$rest" || continue
  [ -n "$state" ] || continue
  # RSS in kB from status (VmRSS; none for a kernel thread), so the page
  # size does not matter.
  read -r uid rss <<< "$(awk '/^Uid:/{u=$2} /^VmRSS:/{r=$2} END{print (u==""?"?":u), (r==""?0:r)}' "$p/status" 2>/dev/null)"
  [ "$uid" = "?" ] && uid=
  user=$(awk -F: -v u="$uid" '$3 == u {print $1}' /etc/passwd 2>/dev/null)
  [ -n "$user" ] || user="uid-${uid:-?}"
  # cmdline and comm are the process's own: tabs and line breaks become
  # spaces, so they cannot split the row or forge one.
  cmd=$(tr '\0\t\n\r' '    ' < "$p/cmdline" 2>/dev/null)
  [ -n "$cmd" ] || cmd="[${comm//[$'\t\n\r']/ }]"
  printf '%s\t%s\t%s\t%s\t%s\t%s\t%s\t%s\t%s\t%s\t%s\n' "$pid" "$ppid" "$user" "$state" "$threads" "$utime" "$stime" "$start" "$rss" "$uptime" "$cmd"
done
# The watch ends first: without its parent it would count as a process of the user.
eval "exec $watchfd>&-"
wait "$watch"
exit 0`

// procTopScriptMark is in the command line of procTopScript. Another process can have it too:
// see topExec.in.
const procTopScriptMark = "P=${RATCHET_TOP_PROC:-/proc}"

// parseProcTopOutput parses procTopScript output into ProcessInfo with
// instantaneous per-process CPU deltas against ps.procSamples. Returns the
// processes and a pid -> procID map for tracked background jobs.
func parseProcTopOutput(out string, now time.Time, memLimit uint64, ps *podState) ([]model.ProcessInfo, map[int]string) {
	pidToProc := map[int]string{}
	var procs []model.ProcessInfo
	for _, line := range strings.Split(out, "\n") {
		line = strings.TrimRight(line, "\r")
		if line == "" {
			continue
		}
		parts := strings.Split(line, "\t")
		if parts[0] == "PROC" && len(parts) >= 3 {
			if pid, err := strconv.Atoi(parts[2]); err == nil {
				pidToProc[pid] = parts[1]
			}
			continue
		}
		if len(parts) < 11 {
			continue
		}
		pid, _ := strconv.Atoi(parts[0])
		ppid, _ := strconv.Atoi(parts[1])
		threads, _ := strconv.Atoi(parts[4])
		utime, _ := strconv.ParseUint(parts[5], 10, 64)
		stime, _ := strconv.ParseUint(parts[6], 10, 64)
		start, _ := strconv.ParseUint(parts[7], 10, 64)
		rssKB, _ := strconv.ParseUint(parts[8], 10, 64)
		uptimeTicks, _ := strconv.ParseUint(parts[9], 10, 64)

		cpuSec := float64(utime+stime) / 100.0
		elapsedSec := int64(0)
		if uptimeTicks >= start {
			elapsedSec = int64((uptimeTicks - start) / 100)
		}
		rssBytes := rssKB * 1024

		key := fmt.Sprintf("%d:%d", pid, start)
		cpuPct := 0.0
		if prev, ok := ps.procSamples[key]; ok {
			dt := now.Sub(prev.at).Seconds()
			if dt >= 0.1 && cpuSec >= prev.cpuSec {
				cpuPct = ((cpuSec - prev.cpuSec) / dt) * 100.0
			} else {
				cpuPct = (cpuSec / maxFloat(elapsedFloat(elapsedSec), 0.5)) * 100.0
			}
		} else {
			cpuPct = (cpuSec / maxFloat(elapsedFloat(elapsedSec), 0.5)) * 100.0
		}
		ps.procSamples[key] = procCPUSample{cpuSec: cpuSec, at: now}

		memPct := 0.0
		if memLimit > 0 {
			memPct = (float64(rssBytes) / float64(memLimit)) * 100.0
		}
		state := parts[3]
		cmd := strings.TrimSpace(parts[10])
		procs = append(procs, model.ProcessInfo{
			PID:        pid,
			PPID:       ppid,
			User:       parts[2],
			State:      state,
			Threads:    threads,
			CPUPercent: cpuPct,
			MemPercent: memPct,
			RSSBytes:   rssBytes,
			CPUTimeSec: cpuSec,
			ElapsedSec: elapsedSec,
			Command:    cmd,
			Running:    !isDefunctProc(state, cmd),
		})
	}
	return procs, pidToProc
}

func elapsedFloat(sec int64) float64 { return float64(sec) }
func maxFloat(a, b float64) float64 {
	if a > b {
		return a
	}
	return b
}

// isGocryptfsLoggerArgs reports whether args passed to logger(1) belong to the
// background syslog pipe helper spawned by gocryptfs (e.g. `logger -t gocryptfs-29-logger`),
// while leaving user-launched logger invocations (e.g. `logger -t myapp`) visible.
func isGocryptfsLoggerArgs(args []string) bool {
	for i := 0; i < len(args); i++ {
		a := args[i]
		var tag string
		switch {
		case (a == "-t" || a == "--tag") && i+1 < len(args):
			tag = args[i+1]
			i++
		case strings.HasPrefix(a, "-t") && len(a) > 2:
			tag = a[2:]
		case strings.HasPrefix(a, "--tag="):
			tag = strings.TrimPrefix(a, "--tag=")
		}
		if tag == "gocryptfs" || strings.HasPrefix(tag, "gocryptfs-") {
			return true
		}
	}
	return false
}

// isSystemAnchorProc reports whether a process entry (from either /proc inside
// the container or Docker's host-PID ContainerTop) belongs to the container's
// init/idle anchor chain (docker-init, tini, sleep infinity, gocryptfs,
// gocryptfs's sidecar logger, an encrypted Pod's crypt helper (cryptmount,
// visible through the shared PID namespace), or the Pod's own ssh-agent)
// rather than a user workload.
func isSystemAnchorProc(pid int, cmd string) bool {
	if pid == 1 {
		return true
	}
	fields := strings.Fields(cmd)
	if len(fields) == 0 {
		return false
	}
	norm := strings.Join(fields, " ")
	// Ratchet's own helpers (StartPodHelper) are plumbing, not the Pod's work.
	if len(fields) > 1 && fields[len(fields)-1] == PodHelperMarker && strings.HasPrefix(filepath.Base(fields[0]), "python") {
		return true
	}
	switch norm {
	case "sleep infinity", "/bin/sleep infinity", "/usr/bin/sleep infinity",
		"[docker-init]", "[tini]", "[catatonit]", "[sleep]", "[gocryptfs]":
		return true
	}
	bin := fields[0]
	base := filepath.Base(bin)
	if base == "docker-init" || base == "catatonit" || bin == "/dev/init" || base == "gocryptfs" || strings.Contains(norm, cipherDir) ||
		bin == cryptmountPath || base == "cryptmount" {
		return true
	}
	if base == "logger" && isGocryptfsLoggerArgs(fields[1:]) {
		return true
	}
	if isPodSSHAgentCmd(norm) {
		return true
	}
	if base == "tini" {
		if len(fields) == 1 ||
			strings.HasSuffix(norm, " --") ||
			strings.HasSuffix(norm, " sleep infinity") ||
			strings.HasSuffix(norm, "/sleep infinity") {
			return true
		}
	}
	return false
}

// isDefunctProc reports whether a process entry is a dead zombie awaiting
// reaping: when a process state is present (from /proc/<pid>/stat or a ps
// STAT/STATE/S column), it is authoritative (defunct iff state starts with Z);
// otherwise (as in `ps -ef`) it requires procps's bracketed zombie form
// `[<comm>] <defunct>`.
func isDefunctProc(state, cmd string) bool {
	if s := strings.TrimSpace(state); s != "" {
		return strings.HasPrefix(s, "Z") || strings.HasPrefix(s, "z")
	}
	norm := strings.Join(strings.Fields(cmd), " ")
	return strings.HasPrefix(norm, "[") && strings.HasSuffix(norm, "] <defunct>")
}

// sortProcesses orders user processes first (CPU desc, RSS desc, PID asc) and
// init/anchor processes last. It returns the sorted slice and the live
// user-process count (excluding defunct zombies).
func sortProcesses(procs []model.ProcessInfo) ([]model.ProcessInfo, int) {
	var users, anchors []model.ProcessInfo
	liveUsers := 0
	for _, p := range procs {
		if isSystemAnchorProc(p.PID, p.Command) {
			anchors = append(anchors, p)
		} else {
			users = append(users, p)
			if !isDefunctProc(p.State, p.Command) {
				liveUsers++
			}
		}
	}
	sort.Slice(users, func(i, j int) bool {
		if users[i].CPUPercent != users[j].CPUPercent {
			return users[i].CPUPercent > users[j].CPUPercent
		}
		if users[i].RSSBytes != users[j].RSSBytes {
			return users[i].RSSBytes > users[j].RSSBytes
		}
		return users[i].PID < users[j].PID
	})
	sort.Slice(anchors, func(i, j int) bool { return anchors[i].PID < anchors[j].PID })
	return append(users, anchors...), liveUsers
}

// PodTop gathers fresh container + per-process telemetry without booting a
// reaped container.
//
// ps.mu is not held while the script runs: it takes seconds in a busy Pod, for which
// neither its status nor its bots' tools are to wait.
func (m *SandboxManager) PodTop(ctx context.Context, pod model.Pod) (model.PodVMStatus, error) {
	for {
		st, again, err := m.podTop(ctx, pod)
		if !again {
			return st, err
		}
		if err := ctx.Err(); err != nil {
			return model.PodVMStatus{}, err
		}
	}
}

// podTop is one try of PodTop. again: the container was replaced or removed meanwhile.
func (m *SandboxManager) podTop(callCtx context.Context, pod model.Pod) (st model.PodVMStatus, again bool, err error) {
	ctx := callCtx
	if reaped := m.reapedStatus(pod); reaped.Locked {
		return reaped, false, nil
	}
	insp, err := m.inspectPodContainer(ctx, pod)
	if errors.Is(err, ErrNotFound) {
		return m.reapedStatus(pod), false, nil
	}
	if err != nil {
		return model.PodVMStatus{}, false, err
	}
	if !insp.State.Running {
		return m.reapedStatus(pod), false, nil
	}

	ps := m.getPodState(podKey(pod))
	ctx, unlock := ps.lock(callCtx)
	defer func() { unlock() }()
	if insp, err = m.trackLocked(ctx, ps, pod, insp); err != nil {
		return model.PodVMStatus{}, false, err
	}
	if insp == nil {
		return m.reapedStatus(pod), false, nil
	}
	ps.seePod(pod)

	// Whether an earlier script still runs. The engine is asked without ps.mu, as it can hang.
	if questions := m.askWhetherTopRunsLocked(ps, insp.ID); len(questions) > 0 {
		unlock()
		for _, q := range questions {
			q.wait(callCtx, topAskLimit)
		}
		ctx, unlock = ps.lock(callCtx)
		if ps.containerID != insp.ID {
			return model.PodVMStatus{}, true, nil
		}
		ps.takeTopAnswers()
	}
	runs := ps.topRuns(insp.ID)

	m.updateStatsLocked(ctx, ps, insp.ID)
	now := time.Now()

	var procs []model.ProcessInfo
	pidToProc := map[int]string{}
	topCtx, topCancel := context.WithTimeout(callCtx, serverExecTimeout)
	defer topCancel()
	cfg := cleanUserExec(ExecConfig{
		AttachStdout: true,
		AttachStderr: true,
	}, nil, "bash", "-c", procTopScript)
	if cfg.User == "" {
		cfg.User = sandboxUserSpec
	}
	var stdout []byte
	code := 0
	execID := ""
	if !runs {
		createCtx, createCancel := context.WithTimeout(ctx, serverExecTimeout) // a teardown ends it
		execID, err = m.docker.CreateExec(createCtx, insp.ID, cfg)
		createCancel()
	}
	if err != nil && ctx.Err() != nil && callCtx.Err() == nil {
		return model.PodVMStatus{}, true, nil
	}
	if !runs && err == nil {
		script := &topExec{cid: insp.ID, told: make(chan struct{})}
		ps.topExecs[execID] = script
		stopWaiting := ps.onTeardown(topCancel) // which ends the container, and would wait for nothing
		defer stopWaiting()
		unlock()
		stdout, _, code, err = m.docker.startExecWatched(topCtx, execID, nil, script)
		ctx, unlock = ps.lock(callCtx)
		if script.left = err != nil; !script.left {
			ps.dropTopExec(execID)
		}
	}
	if ps.containerID != insp.ID {
		return model.PodVMStatus{}, true, nil
	}
	if !runs && err == nil && code == 0 {
		procs, pidToProc = parseProcTopOutput(string(stdout), now, ps.lastMemLimit, ps)
	}
	fromEngine := len(procs) == 0
	if fromEngine {
		// The engine's list has its own PIDs, which are not to be taken for those in the
		// container.
		ps.listed.Store(nil)
		top, terr := m.containerTopLocked(ctx, ps, insp.ID)
		if terr != nil && ctx.Err() != nil && callCtx.Err() == nil {
			return model.PodVMStatus{}, true, nil // a teardown waits for ps.mu
		}
		if terr != nil {
			return model.PodVMStatus{}, false, errors.Join(err, terr)
		}
		procs = processesFromTop(top)
	} else {
		listed := &listedProcs{containerID: insp.ID, pids: map[int]bool{}}
		for _, p := range procs {
			listed.pids[p.PID] = true
		}
		ps.listed.Store(listed)
	}

	for i := range procs {
		if procID, ok := pidToProc[procs[i].PID]; ok {
			if j, ok := ps.jobs[procID]; ok && j.FinishedAt == nil {
				procs[i].ProcID = j.ProcID
				procs[i].BotID = j.BotID
				procs[i].LogPath = j.LogPath
				procs[i].StartedAt = j.StartedAt
			}
		}
	}
	procs, userProcs := sortProcesses(procs)

	caps := m.runningCaps(pod)
	memLimitBytes := ps.lastMemLimit
	if cfgMem := uint64(podMemoryBytes(caps.memoryMB)); cfgMem > 0 && (memLimitBytes == 0 || memLimitBytes > cfgMem) {
		memLimitBytes = cfgMem
	}
	runningImage := strings.TrimSpace(insp.Config.Image)
	if runningImage == "" {
		runningImage = m.sandboxImage(pod)
	}
	st = model.PodVMStatus{
		PodID:            pod.ID,
		PodSlug:          pod.Slug,
		State:            "active",
		ContainerName:    PodContainerName(pod),
		ContainerID:      insp.ID,
		Image:            runningImage,
		ActiveTurns:      ps.activeTurns,
		UserProcs:        userProcs,
		CPUPercent:       ps.lastCPUPercent,
		CPUCores:         ps.lastCPUCores,
		CPULimit:         caps.cpus,
		MemoryBytes:      ps.lastMemBytes,
		MemoryLimitBytes: memLimitBytes,
		MemoryLimitMB:    caps.memoryMB,
		Processes:        procs,
		TmuxActive:       hasTmuxProcess(procs),
		SampledAt:        ps.lastSampledAt,

		ProcessesFromEngine: fromEngine && len(procs) > 0,
	}
	m.setQuotaCaps(ctx, pod, &st)
	if ps.activeTurns > 0 || userProcs > 0 {
		ps.idleSince = nil
	} else if ps.idleSince == nil {
		t := time.Now()
		ps.idleSince = &t
		st.State = "idle_grace"
	} else {
		st.State = "idle_grace"
	}
	st.IdleSince = ps.idleSince
	st.Error = ps.bootPendingError(st.ContainerID)
	st.BootHeld = m.bootHeldFor(ctx, pod, st.ContainerID)
	m.applyLockMeta(pod, &st)
	return st, false, nil
}

// operatorSandboxImage is the operator-configured sandbox image
// (RATCHET_SANDBOX_IMAGE), never a Pod's own choice. Helpers that run with
// more rights than the Pod (the ratchet-fw sidecar) or outside its sandbox
// (the volume-usage helper) run this image only.
func (m *SandboxManager) operatorSandboxImage() string {
	if img := strings.TrimSpace(m.cfg.SandboxImage); img != "" {
		return img
	}
	return "ratchet-sandbox:latest"
}

// podBaseSandboxImage returns the underlying base sandbox image for pod (never
// returning the derived PodCustomImageName tag).
func (m *SandboxManager) podBaseSandboxImage(pod model.Pod) string {
	custom := PodCustomImageName(pod)
	if img := strings.TrimSpace(pod.SandboxImage); img != "" && img != custom {
		return img
	}
	if img := strings.TrimSpace(m.cfg.SandboxImage); img != "" {
		return img
	}
	return "ratchet-sandbox:latest"
}

// podImageQuarantined reports whether pod names a custom base image (not the
// operator's) that no admin set or approved. Such a Pod must not start.
func (m *SandboxManager) podImageQuarantined(pod model.Pod) bool {
	if m.podBaseSandboxImage(pod) == m.operatorSandboxImage() {
		return false
	}
	return strings.TrimSpace(pod.SandboxImageSetBy) == ""
}

// sandboxImage returns the effective container image for pod (the derived
// PodCustomImageName when ExtraPackages are configured, otherwise the base
// sandbox image).
func (m *SandboxManager) sandboxImage(pod model.Pod) string {
	if len(pod.ExtraPackages) > 0 {
		return PodCustomImageName(pod)
	}
	return m.podBaseSandboxImage(pod)
}

var strictBaseImageRefRe = regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9._:/@-]{0,254}$`)

func validateBaseSandboxImage(raw string) (string, error) {
	for _, r := range raw {
		if r < 0x20 || r >= 0x7f || unicode.IsControl(r) {
			return "", fmt.Errorf("sandbox: invalid base sandbox image %q: non-ASCII, control characters, or newlines are not allowed", raw)
		}
	}
	img := strings.TrimSpace(raw)
	if img == "" {
		return "", errors.New("sandbox: base sandbox image must not be empty")
	}
	if !strictBaseImageRefRe.MatchString(img) ||
		strings.Contains(img, "..") ||
		strings.Contains(img, "//") ||
		strings.HasSuffix(img, ":") ||
		strings.HasSuffix(img, "/") ||
		strings.HasSuffix(img, "@") {
		return "", fmt.Errorf("sandbox: invalid base sandbox image %q: must be a valid OCI image reference", raw)
	}
	return img, nil
}

// Labels on a derived per-Pod image naming the exact base it was built FROM:
// the base reference and its image ID at build time. ensureLocked rebuilds a
// derived image whose recorded base ID is not the current base's.
const (
	labelDerivedBaseImage   = "ratchet.base-image"
	labelDerivedBaseImageID = "ratchet.base-image-id"
)

var imageIDRe = regexp.MustCompile(`^(sha256:)?[0-9a-f]{12,64}$`)

// buildPodImageContextTar returns the build context of a derived image. With
// an instanceID the image is labelled for that instance (InstanceLabel),
// overriding any such label inherited from the base.
func buildPodImageContextTar(baseImage, baseImageID, instanceID string, pkgs []string) ([]byte, error) {
	if !imageIDRe.MatchString(baseImageID) {
		return nil, fmt.Errorf("sandbox: invalid base image id %q", baseImageID)
	}
	instanceLabel := ""
	if instanceID != "" {
		if !config.ValidInstanceID(instanceID) {
			return nil, fmt.Errorf("sandbox: invalid instance id %q", instanceID)
		}
		instanceLabel = fmt.Sprintf(" %s=%q", InstanceLabel, instanceID)
	}
	dockerfile := fmt.Sprintf(
		"FROM %s\nLABEL %s=%q %s=%q%s\nUSER 0\nENV DEBIAN_FRONTEND=noninteractive\nRUN apt-get update && apt-get install -y --no-install-recommends %s && rm -rf /var/lib/apt/lists/*\nUSER 1000:1000\n",
		baseImage,
		labelDerivedBaseImage, baseImage, labelDerivedBaseImageID, baseImageID, instanceLabel,
		strings.Join(pkgs, " "),
	)
	var buf bytes.Buffer
	tw := tar.NewWriter(&buf)
	hdr := &tar.Header{
		Name:     "Dockerfile",
		Mode:     0o644,
		Size:     int64(len(dockerfile)),
		Typeflag: tar.TypeReg,
		ModTime:  time.Unix(0, 0).UTC(),
	}
	if err := tw.WriteHeader(hdr); err != nil {
		return nil, fmt.Errorf("sandbox: write Dockerfile tar header: %w", err)
	}
	if _, err := tw.Write([]byte(dockerfile)); err != nil {
		return nil, fmt.Errorf("sandbox: write Dockerfile tar body: %w", err)
	}
	if err := tw.Close(); err != nil {
		return nil, fmt.Errorf("sandbox: close Dockerfile tar: %w", err)
	}
	return buf.Bytes(), nil
}

func isMissingBaseImageErr(err error, baseImage string) bool {
	if err == nil {
		return false
	}
	if errors.Is(err, ErrNotFound) {
		return true
	}
	msg := err.Error()
	low := strings.ToLower(msg)
	if strings.Contains(low, "no such image") || strings.Contains(low, "reference does not exist") {
		return true
	}
	if baseImage != "" && strings.Contains(msg, baseImage) && (strings.Contains(low, "not found") || strings.Contains(low, "manifest unknown")) {
		return true
	}
	return false
}

// BuildPodImage builds (or removes, when pkgs is empty) the derived per-Pod
// Docker image layering extra Debian/Ubuntu apt packages onto the Pod's base
// sandbox image while preserving UID 1000:1000 runtime isolation.
func (m *SandboxManager) BuildPodImage(ctx context.Context, pod model.Pod, pkgs []string, onLog func(line string)) (string, error) {
	if podKey(pod) == "" {
		return "", errors.New("sandbox: pod id/slug required")
	}
	cleanPkgs, err := model.ValidateAptPackages(pkgs)
	if err != nil {
		return "", err
	}
	customTag := PodCustomImageName(pod)

	ps := m.getPodState(podKey(pod))
	ps.buildMu.Lock()
	defer ps.buildMu.Unlock()
	if err := ps.checkNotDeleted(); err != nil {
		return "", err
	}

	if len(cleanPkgs) == 0 {
		baseImg := m.podBaseSandboxImage(pod)
		// Clearing needs no image, so another instance's under this tag, or
		// one of which the engine does not say, is left there without failing.
		if err := m.removeOwnedImage(ctx, customTag); notOurs(err) {
			log.Printf("ratchet [WARN] clearing extra packages of Pod %q: left in place: %v", podKey(pod), err)
		}
		if onLog != nil {
			onLog(fmt.Sprintf("Cleared extra apt packages; reverted to base image %s", baseImg))
		}
		return "", nil
	}

	// Do not take over the tag of another instance's image, or of one that can be.
	if err := m.foreignImage(ctx, customTag); err != nil {
		return "", err
	}
	if m.podImageQuarantined(pod) {
		return "", model.ErrPodImageNotApproved
	}
	baseImage, err := validateBaseSandboxImage(m.podBaseSandboxImage(pod))
	if err != nil {
		return "", err
	}
	baseID, err := m.resolveBaseImageID(ctx, baseImage, onLog)
	if err != nil {
		return "", err
	}
	tarBytes, err := buildPodImageContextTar(baseImage, baseID, m.cfg.InstanceID, cleanPkgs)
	if err != nil {
		return "", err
	}

	if err := m.docker.BuildImage(ctx, customTag, bytes.NewReader(tarBytes), onLog); err != nil {
		if isMissingBaseImageErr(err, baseImage) {
			if onLog != nil {
				onLog(fmt.Sprintf("Base image %s not present locally; pulling...", baseImage))
			}
			if perr := m.docker.PullImage(ctx, baseImage); perr == nil {
				if rerr := m.docker.BuildImage(ctx, customTag, bytes.NewReader(tarBytes), onLog); rerr == nil {
					m.noteDerivedBuilt(ctx, customTag)
					return customTag, nil
				} else {
					return "", rerr
				}
			}
		}
		return "", err
	}
	m.noteDerivedBuilt(ctx, customTag)
	return customTag, nil
}

// failedBuildSettleTimeout bounds settleAfterFailedBuildLocked's engine calls.
const failedBuildSettleTimeout = 15 * time.Second

// settleAfterFailedBuildLocked makes ps match the engine after pod's derived
// image could not be rebuilt. A Pod container still running is kept and
// tracked (also one this process knew only by name, after a restart), so the
// idle reaper and the quotas see it. One that is gone or stopped is cleared
// away with its sidecar. After any other inspect error ps stays as it was.
// ctx may be the reason the build failed, so its cancellation is ignored.
// Caller must hold ps.mu.
func (m *SandboxManager) settleAfterFailedBuildLocked(ctx context.Context, ps *podState, pod model.Pod) {
	sctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), failedBuildSettleTimeout)
	defer cancel()
	insp, err := m.inspectPodContainer(sctx, pod)
	if err == nil && insp.State.Running {
		ps.containerID = insp.ID
		m.recordRunningContainer(pod, insp)
		return
	}
	// Another instance's container is not tracked; the removals leave it.
	if err != nil && !errors.Is(err, ErrNotFound) && !errors.Is(err, ErrForeignInstance) {
		log.Printf("ratchet [WARN] Pod %q: inspect container after a failed image build: %v", podKey(pod), err)
		return
	}
	_ = m.dropContainerLocked(sctx, ps, pod)
	m.removePodFirewallLocked(sctx, ps, pod)
}

// podImageBuildError is the error a boot returns when the derived image could
// not be built.
func podImageBuildError(image string, err error) error {
	return &podImageBuildErr{image: image, cause: err}
}

type podImageBuildErr struct {
	image string
	cause error
}

func (e *podImageBuildErr) Error() string {
	return fmt.Sprintf("building the Pod's extra packages image %q failed, so the Pod cannot be used yet; the build is retried at its next use: %v", e.image, e.cause)
}

func (e *podImageBuildErr) Unwrap() error { return e.cause }

// removeReplacedImage removes the image id after a rebuild took its tag. An
// image that still has a tag (another Pod's or instance's, or the rebuild gave
// the same image) stays, and the removal is not forced, so the engine refuses
// it while any container uses the image.
func (m *SandboxManager) removeReplacedImage(ctx context.Context, id string) {
	if id = normImageID(id); id == "" {
		return
	}
	ref := "sha256:" + id
	insp, err := m.docker.InspectImage(ctx, ref)
	if err != nil {
		return
	}
	for _, tag := range insp.RepoTags {
		if tag != "<none>:<none>" {
			return
		}
	}
	if err := m.docker.RemoveImage(ctx, ref, false); err != nil {
		log.Printf("ratchet [WARN] replaced derived image %s left in place: %v", ref, err)
	}
}

// resolveBaseImageID returns the image ID of baseImage, pulling it first when
// it is not on the engine.
func (m *SandboxManager) resolveBaseImageID(ctx context.Context, baseImage string, onLog func(line string)) (string, error) {
	insp, err := m.docker.InspectImage(ctx, baseImage)
	if errors.Is(err, ErrNotFound) {
		if onLog != nil {
			onLog(fmt.Sprintf("Base image %s not present locally; pulling...", baseImage))
		}
		if perr := m.docker.PullImage(ctx, baseImage); perr != nil {
			return "", fmt.Errorf("pull base image %q: %w", baseImage, perr)
		}
		insp, err = m.docker.InspectImage(ctx, baseImage)
	}
	if err != nil {
		return "", fmt.Errorf("inspect base image %q: %w", baseImage, err)
	}
	if strings.TrimSpace(insp.ID) == "" {
		return "", fmt.Errorf("inspect base image %q: no image id", baseImage)
	}
	return insp.ID, nil
}

func normImageID(id string) string {
	return strings.TrimPrefix(strings.ToLower(strings.TrimSpace(id)), "sha256:")
}

// derivedImageCurrent reports whether pod's derived extra-packages image
// exists and was built FROM the current base image, by image ID (so neither a
// base the Pod no longer names nor an older image under the base's tag
// counts). It returns the derived image's ID when current. An image labelled
// for another instance is an error (ErrForeignInstance). One without the
// instance label is not current: PurgeDerivedPodImages leaves such an image
// alone, so nothing vouches for what it was built on.
func (m *SandboxManager) derivedImageCurrent(ctx context.Context, pod model.Pod, baseImage string) (string, bool, error) {
	di, err := m.docker.InspectImage(ctx, PodCustomImageName(pod))
	if errors.Is(err, ErrNotFound) {
		return "", false, nil
	}
	if err != nil {
		return "", false, fmt.Errorf("inspect pod image: %w", err)
	}
	if ferr := m.foreignResource(kindPodImage, PodCustomImageName(pod), di.Config.Labels); ferr != nil {
		return "", false, ferr
	}
	if m.cfg.InstanceID != "" && !m.ownsLabelled(di.Config.Labels) {
		return "", false, nil
	}
	want := normImageID(di.Config.Labels[labelDerivedBaseImageID])
	if want == "" || strings.TrimSpace(di.Config.Labels[labelDerivedBaseImage]) != baseImage {
		return "", false, nil
	}
	bi, err := m.docker.InspectImage(ctx, baseImage)
	if errors.Is(err, ErrNotFound) {
		return "", false, nil
	}
	if err != nil {
		return "", false, fmt.Errorf("inspect base image: %w", err)
	}
	if normImageID(bi.ID) != want {
		return "", false, nil
	}
	// Labels are inherited from the FROM image, so a derived image built FROM
	// another image that carries forged labels could pass the check above.
	// Ratchet's build adds at most one layer (the apt RUN) on the base: the
	// derived image's layers must be the base's, or those plus one.
	if !derivedLayersOnBase(bi.RootFS.Layers, di.RootFS.Layers) {
		return "", false, nil
	}
	if !m.derivedImageTrusted(di.ID) {
		return "", false, nil
	}
	return di.ID, true, nil
}

// SetDerivedPodImagesPurged records that the one-time purge of derived per-Pod
// images built before custom images became admin-only has run
// (store.MigrationDerivedPodImagesPurged). Until then only derived images
// built by this process count as current (derivedImageCurrent): a legacy one
// may sit on a tenant base that forged the operator base's labels and added
// only metadata (ENV, ENTRYPOINT), which the label, ID and layer checks
// cannot tell apart.
func (m *SandboxManager) SetDerivedPodImagesPurged() {
	m.derivedMu.Lock()
	m.derivedPurged = true
	m.derivedMu.Unlock()
}

func (m *SandboxManager) derivedImageTrusted(id string) bool {
	m.derivedMu.Lock()
	defer m.derivedMu.Unlock()
	return m.derivedPurged || m.derivedBuilt[normImageID(id)]
}

// noteDerivedBuilt records the image now under tag as built by this process.
func (m *SandboxManager) noteDerivedBuilt(ctx context.Context, tag string) {
	insp, err := m.docker.InspectImage(ctx, tag)
	if err != nil || normImageID(insp.ID) == "" {
		return
	}
	m.derivedMu.Lock()
	if m.derivedBuilt == nil {
		m.derivedBuilt = map[string]bool{}
	}
	m.derivedBuilt[normImageID(insp.ID)] = true
	m.derivedMu.Unlock()
}

// derivedLayersOnBase reports whether derived is base's layers, in order, plus
// at most one: Docker adds none for a RUN that changes no file, as when the base
// has the packages already. Without one the image has the base's files and no
// others. An engine that reports no layers for either image cannot be checked;
// that passes (the label and ID checks still apply).
func derivedLayersOnBase(base, derived []string) bool {
	if len(base) == 0 && len(derived) == 0 {
		return true
	}
	if added := len(derived) - len(base); len(base) == 0 || added < 0 || added > 1 {
		return false
	}
	for i := range base {
		if base[i] != derived[i] {
			return false
		}
	}
	return true
}

// derivedPodImagePrefix starts the repository name of every derived per-Pod
// image (PodCustomImageName).
const derivedPodImagePrefix = "ratchet-pod-img-"

func isDerivedPodImageTag(tag string) bool {
	repo := tag
	if i := strings.LastIndex(repo, "@"); i >= 0 {
		repo = repo[:i]
	}
	if i := strings.LastIndex(repo, ":"); i > strings.LastIndex(repo, "/") {
		repo = repo[:i]
	}
	if i := strings.LastIndex(repo, "/"); i >= 0 {
		repo = repo[i+1:]
	}
	return strings.HasPrefix(repo, derivedPodImagePrefix)
}

// PurgeDerivedPodImages removes this instance's derived per-Pod images
// ("ratchet-pod-img-*" labelled with its instance id; all are rebuilt on
// demand) and first stops the containers of pods that run a derived image.
// The engine may be shared: an image labelled for another instance, or
// without the label (built before it existed, by any instance), is left
// alone; derivedImageCurrent never reuses either. Without an instance id no
// image is provably this instance's, and it fails. It is run once, when custom images became
// admin-only: a derived image built before then may sit on a tenant base whose
// inherited labels name the operator's base. It returns how many images it
// removed; on error the caller retries at a later start.
func (m *SandboxManager) PurgeDerivedPodImages(ctx context.Context, pods []model.Pod) (int, error) {
	return m.purgeDerivedPodImages(ctx, pods, isDerivedPodImageTag)
}

// purgeDerivedPodImages is PurgeDerivedPodImages for the tags isDerived
// accepts (tests narrow it to their own images on a shared engine).
func (m *SandboxManager) purgeDerivedPodImages(ctx context.Context, pods []model.Pod, isDerived func(tag string) bool) (int, error) {
	if m.cfg.InstanceID == "" {
		return 0, errors.New("sandbox: no instance id: cannot tell which derived images are this instance's")
	}
	imgs, err := m.docker.ListImages(ctx)
	if err != nil {
		return 0, fmt.Errorf("list images: %w", err)
	}
	purgeIDs := map[string]bool{}
	var refs []string
	var errs []error
	for _, img := range imgs {
		var derived []string
		for _, tag := range img.RepoTags {
			if isDerived(tag) {
				derived = append(derived, tag)
			}
		}
		id := normImageID(img.ID)
		if len(derived) == 0 {
			continue
		}
		insp, ierr := m.docker.InspectImage(ctx, derived[0])
		if errors.Is(ierr, ErrNotFound) {
			continue
		}
		if ierr != nil {
			errs = append(errs, fmt.Errorf("inspect image %s: %w", derived[0], ierr))
			continue
		}
		// The tag must still name the listed image, and that image must be
		// labelled for this instance.
		if normImageID(insp.ID) != id || !m.ownsLabelled(insp.Config.Labels) {
			continue
		}
		if id != "" {
			purgeIDs[id] = true
		}
		if id != "" && len(derived) == len(img.RepoTags) {
			// Only derived tags: remove the image itself, by ID.
			refs = append(refs, "sha256:"+id)
		} else {
			refs = append(refs, derived...)
		}
	}
	for _, pod := range pods {
		insp, ierr := m.inspectPodContainer(ctx, pod)
		// Another instance's container of that name is not this one's to stop.
		if errors.Is(ierr, ErrNotFound) || errors.Is(ierr, ErrForeignInstance) {
			continue
		}
		if ierr != nil {
			errs = append(errs, fmt.Errorf("inspect container of pod %s: %w", pod.Slug, ierr))
			continue
		}
		if !purgeIDs[normImageID(insp.Image)] && !isDerived(insp.Config.Image) {
			continue
		}
		if rerr := m.ResetPodVM(ctx, pod); rerr != nil && !errors.Is(rerr, ErrNotFound) {
			errs = append(errs, fmt.Errorf("stop pod %s: %w", pod.Slug, rerr))
		}
	}
	removed := 0
	for _, ref := range refs {
		if rerr := m.docker.RemoveImage(ctx, ref, true); rerr != nil {
			errs = append(errs, fmt.Errorf("remove image %s: %w", ref, rerr))
			continue
		}
		removed++
	}
	return removed, errors.Join(errs...)
}

// normalizeSignal maps a user signal name to a kill(1) signal name.
func normalizeSignal(signal string) (string, error) {
	s := strings.ToUpper(strings.TrimSpace(signal))
	if s == "" {
		return "TERM", nil
	}
	s = strings.TrimPrefix(s, "SIG")
	switch s {
	case "TERM", "KILL", "INT", "HUP":
		return s, nil
	default:
		return "", fmt.Errorf("sandbox: unsupported signal %q", signal)
	}
}

// killPodPIDScript is the in-container script KillPodPID runs: it refuses the
// init/idle anchors and the Pod's own ssh-agent (isSystemAnchorProc's list),
// else signals the process group of pid, or pid alone.
func killPodPIDScript(pid int, sig string) string {
	return fmt.Sprintf(`c=$(tr '\0' ' ' < /proc/%d/cmdline 2>/dev/null | awk '{$1=$1;print}'); case "$c" in "sleep infinity"|"/bin/sleep infinity"|"/usr/bin/sleep infinity"|tini|"tini --"|"tini "*"sleep infinity"|"/usr/bin/tini"|"/usr/bin/tini --"|"/usr/bin/tini "*"sleep infinity"|docker-init*|"/sbin/docker-init"*|catatonit*|"/usr/libexec/podman/catatonit"*|"/usr/bin/catatonit"*|"/dev/init"*|gocryptfs*|"/usr/bin/gocryptfs"*|"`+cryptmountPath+`"*|cryptmount*|*"/var/lib/ratchet-cipher"*|logger*"gocryptfs"*|"/usr/bin/logger"*"gocryptfs"*|"/bin/logger"*"gocryptfs"*|"ssh-agent -a `+podSSHAgentSock+`"|*"/ssh-agent -a `+podSSHAgentSock+`") echo "cannot kill container init/anchor process" >&2; exit 1 ;; esac; kill -s %s -%d 2>/dev/null || kill -s %s %d 2>/dev/null`, pid, sig, pid, sig, pid)
}

// KillPodPID signals a single process (or its process group) inside a running
// container, guarding the `sleep infinity` anchor. pid has to be in the last list that PodTop
// made in this container: one from elsewhere (an engine's, or of an earlier container) could be
// that of another process.
func (m *SandboxManager) KillPodPID(ctx context.Context, pod model.Pod, pid int, signal string) error {
	if pid <= 1 {
		return fmt.Errorf("sandbox: cannot kill pid %d (pid must be > 1)", pid)
	}
	sig, err := normalizeSignal(signal)
	if err != nil {
		return err
	}

	insp, err := m.inspectPodContainer(ctx, pod)
	if errors.Is(err, ErrNotFound) {
		return errors.New("sandbox: pod container is not running")
	}
	if err != nil {
		return err
	}
	if !insp.State.Running {
		return errors.New("sandbox: pod container is not running")
	}

	if l := m.getPodState(podKey(pod)).listed.Load(); l == nil || l.containerID != insp.ID || !l.pids[pid] {
		return fmt.Errorf("sandbox: PID %d is not in the last list of the processes in this container; wait for a fresh list", pid)
	}

	script := killPodPIDScript(pid, sig)
	kctx, cancel := context.WithTimeout(ctx, serverExecTimeout)
	defer cancel()
	_, stderr, code, err := m.execInContainer(kctx, insp.ID, cleanUserExec(ExecConfig{
		AttachStdout: true,
		AttachStderr: true,
	}, nil, "sh", "-c", script), false)
	if err != nil {
		return err
	}
	if code != 0 {
		return fmt.Errorf("sandbox: kill pid %d failed: %s", pid, strings.TrimSpace(stderr))
	}
	return nil
}

// ApplyPodLimits updates the cached Pod definition and applies CPU/memory
// cgroup limits live to an active container when possible (or reaps an idle
// container when a previously set limit is cleared back to unlimited, unless the
// owner's quota then caps it: see reserveLimits). Limits that would take the owner
// over their quota are not applied (model.ErrUserQuotaExceeded).
func (m *SandboxManager) ApplyPodLimits(ctx context.Context, pod model.Pod) error {
	ps := m.getPodState(podKey(pod))
	ctx, unlock := ps.lock(ctx)
	defer unlock()
	ctx, cancel := limitsTime(ctx)
	defer cancel()
	// Others can have been stored since the caller did.
	pod, _, err := m.storedLimits(ctx, pod)
	if err != nil {
		return err
	}
	m.settleFirstLocked(ctx, ps, pod)
	return m.applyPodLimitsLocked(ctx, ps, pod)
}

// settleFirstLocked settles what an earlier change of the Pod's limits left open, as far as
// the engine is done with it, before another one. Caller must hold ps.mu.
func (m *SandboxManager) settleFirstLocked(ctx context.Context, ps *podState, pod model.Pod) {
	m.runningMu.Lock()
	u, ok := m.runningPods[podKey(pod)]
	m.runningMu.Unlock()
	if ok {
		m.settleCapsLocked(ctx, ps, u.pod)
	}
}

// limitsTime bounds a change of limits, removals included, once the Pod is locked for it:
// the start that it waited for can have taken longer.
func limitsTime(ctx context.Context) (context.Context, context.CancelFunc) {
	ctx, cancel := context.WithTimeout(ctx, reapRemoveTimeout)
	ctx, done := withRemovalTime(ctx)
	return ctx, func() { done(); cancel() }
}

// ChangePodLimits applies new limits to the Pod's container, if it runs, and then stores
// them with save, which returns the Pod as stored. pod is the Pod as it is, with the new
// limits. On an error nothing is stored, and the container goes on with what it had: if the
// limits would take the Pod's owner over their quota (a model.ErrUserQuotaExceeded), or the
// engine does not apply them. If save fails, the container gets its old limits back. If it
// stores other limits than pod's, these are applied too, and an error of that comes with the
// stored Pod. Those
// of a stopped Pod are stored as they are and checked when it starts. No start of the Pod
// comes between the check and the end of the change.
func (m *SandboxManager) ChangePodLimits(ctx context.Context, pod model.Pod, save func(ctx context.Context) (model.Pod, error)) (model.Pod, error) {
	ps := m.getPodState(podKey(pod))
	lctx, unlock := ps.lock(ctx)
	defer unlock()
	lctx, cancel := limitsTime(lctx)
	defer cancel()
	m.settleFirstLocked(lctx, ps, pod)
	insp, err := m.inspectPodContainer(lctx, pod)
	if errors.Is(err, ErrNotFound) || errors.Is(err, ErrForeignInstance) || (err == nil && !insp.State.Running) {
		updated, err := save(ctx)
		if err != nil {
			return updated, err
		}
		if err := m.applyPodLimitsLocked(lctx, ps, updated); err != nil {
			log.Printf("ratchet [WARN] Pod %q: look at its container after a change of limits: %v", podKey(pod), err)
		}
		return updated, nil
	}
	if err != nil {
		return model.Pod{}, limitsNotChanged(err)
	}

	caps, before, err := m.reserveLimits(lctx, pod, containerCaps(insp))
	var tooMany *hostCPUsError
	if errors.As(err, &tooMany) {
		err = limitsNotChanged(err)
	}
	if err != nil {
		return model.Pod{}, err
	}
	ps.containerID = insp.ID
	has, runs, err := m.updateCapsLocked(lctx, ps, pod, insp, caps)
	if err != nil {
		m.recountLocked(lctx, before, insp, err)
		return model.Pod{}, limitsNotChanged(err)
	}
	// Its place in the quota is still the larger of old and new, so it can go back.
	updated, err := save(ctx)
	if err != nil {
		if runs {
			m.restoreCapsLocked(lctx, ps, before, insp)
		}
		return updated, err
	}
	ps.pod = updated
	if m.limits(updated) != m.limits(pod) {
		return updated, m.applyPodLimitsLocked(lctx, ps, updated)
	}
	if runs {
		m.recordChangedPod(updated, insp.ID, has)
		m.fireVMStatus(m.buildRunningStatusLocked(lctx, ps, updated, insp.ID, insp.Config.Image, true))
	}
	return updated, nil
}

// limitsNotChanged is the answer to a change of limits that the engine did not apply. The
// engine's error is not wrapped: that it does not know a container says nothing of the Pod.
func limitsNotChanged(err error) error {
	var tooMany *hostCPUsError
	if errors.As(err, &tooMany) { // to try again, or to stop the Pod, does not help
		return &limitsRefusedError{tooMany}
	}
	if errors.Is(err, errUpdateOpen) { // to try again at once does not help
		return &limitsRefusedError{errUpdateOpen}
	}
	return fmt.Errorf("%w (%v)", model.ErrLimitsNotApplied, err)
}

// limitsRefusedError is an ErrLimitsNotApplied for which there is other advice than that
// one's, which reason has.
type limitsRefusedError struct{ reason error }

func (e *limitsRefusedError) Error() string {
	return "the new limits were not saved: " + e.reason.Error()
}

func (e *limitsRefusedError) Unwrap() error { return model.ErrLimitsNotApplied }

// restoreCapsLocked gives the container of insp the caps back that it had then, after pod's
// new limits were not stored. What it does not get back now is put back later
// (putBackLocked), unless the engine refused it. Caller must hold ps.mu.
func (m *SandboxManager) restoreCapsLocked(ctx context.Context, ps *podState, pod model.Pod, insp *ContainerInspect) {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), queryTimeout)
	defer cancel()
	had, refused := containerCaps(insp), false
	now, err := m.docker.InspectContainer(ctx, insp.ID)
	if err == nil {
		if upd, any := m.capsUpdate(ctx, now, had); any {
			err = m.sendCapsUpdate(ctx, pod, insp.ID, upd, had)
			var answered *DockerError
			refused = errors.As(err, &answered)
		}
	}
	if err != nil {
		log.Printf("ratchet [WARN] Pod %q: put its old limits back: %v", podKey(pod), err)
	}
	m.recountLocked(ctx, pod, insp, err)
	m.changeEntry(podKey(pod), func(u *runningPodUsage) {
		// Without an error it can still have a cap where it had none: that takes a new container.
		if refused || (err == nil && u.podCaps == had) {
			return
		}
		if u.waits, u.warned = true, err != nil; u.had == nil {
			u.had = &had
		}
	})
	m.fireVMStatus(m.buildRunningStatusLocked(ctx, ps, pod, insp.ID, insp.Config.Image, true))
}

// recountLocked enters pod with the caps its container has after a change of them, which
// ended with err; before is the container as it was then. While that leaves open what the
// engine did, or will do, its place in the quota stays as reserved, until settleCapsLocked.
// Caller must hold ps.mu.
func (m *SandboxManager) recountLocked(ctx context.Context, pod model.Pod, before *ContainerInspect, err error) {
	defer func() {
		m.runningMu.Lock()
		defer m.runningMu.Unlock()
		m.setHadLocked(podKey(pod), containerCaps(before))
	}()
	var answered *DockerError
	if err == nil || errors.As(err, &answered) || errors.Is(err, errUpdateOpen) {
		if insp, ierr := m.docker.InspectContainer(ctx, before.ID); ierr == nil && insp.State.Running {
			m.recordRunningContainer(pod, insp)
			return
		}
	}
	m.runningMu.Lock()
	defer m.runningMu.Unlock()
	m.setRunningIDLocked(podKey(pod), before.ID)
	if u, ok := m.runningPods[podKey(pod)]; ok {
		u.pod, u.unsettled = pod, true
		m.runningPods[podKey(pod)] = u
	}
}

// applyPodLimitsLocked is ApplyPodLimits. Caller must hold ps.mu.
func (m *SandboxManager) applyPodLimitsLocked(ctx context.Context, ps *podState, pod model.Pod) error {
	ps.pod = pod

	insp, err := m.inspectPodContainer(ctx, pod)
	if errors.Is(err, ErrNotFound) || (err == nil && !insp.State.Running) {
		var stale string
		if err == nil && insp != nil {
			stale = insp.ID
		}
		_ = m.dropContainerLocked(ctx, ps, pod, stale)
		m.removePodFirewallLocked(ctx, ps, pod)
		ps.idleSince = nil
		resetStatsLocked(ps)
		m.fireVMStatus(m.reapedStatus(pod))
		return nil
	}
	if err != nil {
		return err
	}
	ps.containerID = insp.ID

	caps, _, err := m.reserveLimits(ctx, pod, containerCaps(insp))
	if err != nil {
		return err
	}
	has, runs, err := m.updateCapsLocked(ctx, ps, pod, insp, caps)
	if err != nil {
		m.recountLocked(ctx, pod, insp, err)
		return err
	}
	if runs {
		m.recordChangedPod(pod, insp.ID, has)
		m.fireVMStatus(m.buildRunningStatusLocked(ctx, ps, pod, insp.ID, insp.Config.Image, has != containerCaps(insp)))
	}
	return nil
}

// idleLocked reports whether nothing uses the Pod's container cid. One of which the engine
// cannot say what runs in it is not taken for idle. Caller must hold ps.mu.
func (m *SandboxManager) idleLocked(ctx context.Context, ps *podState, cid string) bool {
	if ps.activeTurns > 0 {
		return false
	}
	top, err := m.containerTopLocked(ctx, ps, cid)
	return err == nil && countUserProcs(top) == 0
}

// removeIdleLocked removes pod's container cid, so that the next one starts with the right
// caps. Caller must hold ps.mu.
func (m *SandboxManager) removeIdleLocked(ctx context.Context, ps *podState, pod model.Pod, cid string) error {
	if err := m.dropContainerLocked(ctx, ps, pod, cid); err != nil {
		return err
	}
	m.removePodFirewallLocked(ctx, ps, pod)
	ps.idleSince = nil
	resetStatsLocked(ps)
	m.fireVMStatus(m.reapedStatus(pod))
	return nil
}

// updateCapsLocked gives pod's running container the caps that reserveLimits allowed, and
// returns those it then has. An idle one that cannot get them while it runs is removed, so
// that it starts with them: runs is false then. Caller must hold ps.mu.
func (m *SandboxManager) updateCapsLocked(ctx context.Context, ps *podState, pod model.Pod, insp *ContainerInspect, caps podCaps) (has podCaps, runs bool, err error) {
	has = containerCaps(insp)
	if caps == has {
		return has, true, nil
	}
	idle := m.idleLocked(ctx, ps, insp.ID)
	remove := func() error { return m.removeIdleLocked(ctx, ps, pod, insp.ID) }

	// Docker's `/containers/{id}/update` ignores 0 values (cannot remove an
	// existing cgroup cap back to unlimited). If a cap was cleared to 0 while
	// the container is idle, reap it now so the next boot starts uncapped.
	clearedCap := (caps.memoryMB == 0 && has.memoryMB > 0) || (caps.cpus == 0 && has.cpus > 0)
	if clearedCap && idle {
		return podCaps{}, false, remove()
	}
	if upd, any := m.capsUpdate(ctx, insp, caps); any {
		if err := m.sendCapsUpdate(ctx, pod, insp.ID, upd, caps); err != nil {
			err = asHostCPUsError(err, max(caps.cpus, pod.CPULimit))
			var tooMany *hostCPUsError
			if idle && !errors.As(err, &tooMany) { // a new container could not have them either
				return podCaps{}, false, remove()
			}
			return has, true, err
		}
	}
	// It has the new limits now, except that a cleared one stays until it stops.
	if caps.cpus > 0 {
		has.cpus = caps.cpus
	}
	if caps.memoryMB > 0 {
		has.memoryMB = caps.memoryMB
	}
	return has, true, nil
}

// capsUpdate returns the update that gives the container of insp these caps, and whether
// there is anything in it.
func (m *SandboxManager) capsUpdate(ctx context.Context, insp *ContainerInspect, caps podCaps) (upd ContainerResourcesUpdate, any bool) {
	rt := m.RuntimeInfo(ctx)
	if mem := podMemoryBytes(caps.memoryMB); mem > 0 && mem != insp.HostConfig.Memory {
		upd.Memory = mem
		upd.MemorySwap = rt.MemorySwapFor(mem)
	}
	if nano := podNanoCPUs(caps.cpus); nano > 0 && nano != insp.HostConfig.NanoCPUs {
		cpus := rt.CPUUpdateFor(nano)
		upd.NanoCPUs, upd.CPUPeriod, upd.CPUQuota = cpus.NanoCPUs, cpus.CPUPeriod, cpus.CPUQuota
	}
	return upd, upd != ContainerResourcesUpdate{}
}

// sendCapsUpdate sends upd, which gives the container the caps. If it is given up, the Pod
// counts with them until it is known what the engine did (lateUpdate); as long as an
// earlier one is open, it is not sent (errUpdateOpen). Caller must hold the Pod's ps.mu.
func (m *SandboxManager) sendCapsUpdate(ctx context.Context, pod model.Pod, cid string, upd ContainerResourcesUpdate, caps podCaps) error {
	if m.updateOpen(pod) {
		return errUpdateOpen
	}
	late, err := m.docker.UpdateContainerResources(ctx, cid, upd)
	if late != nil {
		if upd.Memory <= 0 {
			caps.memoryMB = 0
		}
		if upd.NanoCPUs <= 0 && upd.CPUQuota <= 0 {
			caps.cpus = 0
		}
		m.addLateUpdate(pod, lateUpdate{engineAnswer: late, caps: caps})
	}
	if err != nil {
		return err
	}
	// An encrypted Pod's crypt helper (gocryptfs) has the Pod's CPU limit
	// too, so a bot cannot use the FUSE server to get around its own.
	if pod.Encrypted && (upd.NanoCPUs > 0 || upd.CPUQuota > 0) {
		// Given up, it changes nothing that counts, but is open like another.
		if late, _ := m.docker.UpdateContainerResources(ctx, PodCryptHelperName(pod), ContainerResourcesUpdate{NanoCPUs: upd.NanoCPUs, CPUPeriod: upd.CPUPeriod, CPUQuota: upd.CPUQuota}); late != nil {
			m.addLateUpdate(pod, lateUpdate{engineAnswer: late})
		}
	}
	return nil
}

// ResetPodVM removes the stateless container (and its ratchet-fw sidecar),
// preserving the workspace volume. It goes on without its client, but the wait
// for the Pod counts as part of it (removalContext): requests that their clients
// gave up do not hold the Pod one after the other. If whoever uses the Pod does not let go
// of it in that time, it gives up. It returns an error if the container or the workspace of
// an encrypted Pod may still be there.
func (m *SandboxManager) ResetPodVM(ctx context.Context, pod model.Pod) error {
	ctx, cancel := removalContext(ctx)
	defer cancel()
	// A lock (or reset) of an encrypted Pod stops its gocryptfs and
	// detaches the workspace first, before waiting for ps.mu (whose holder
	// may be stuck on the mount), so the plaintext is gone at once.
	// Only for a Pod that is locked that goes on if the engine does not say
	// whose the helper is.
	locked, _ := m.podLockState(pod)
	// Renamed helpers wait for removeOwnContainersLocked: a lock has asked for
	// them before (DetachEncryptedWorkspace), and nothing may wait for them here.
	if m.detaching(pod) {
		_ = m.unmountNamedCryptHelper(ctx, pod, locked)
	}
	ps := m.getPodState(podKey(pod))
	m.AbortPodMonitors(pod, "")
	// Holders stuck on this Pod (a FIFO read) give up now, not when
	// their own ctx ends, so the teardown gets ps.mu promptly.
	if err := ps.lockForTeardown(ctx, pod); err != nil {
		return err
	}
	defer ps.mu.Unlock()
	ps.pod = pod

	// Again under the lock, for a boot that mounted it meanwhile. A helper
	// of another instance that has joined the Pod's container stops the reset
	// before anything of this Pod's state is torn down (backlog #135). One that
	// only has the name does not: the Pod's own containers go (backlog #276),
	// and the error of that is returned.
	var mounted error
	if pod.Encrypted {
		if mounted = m.unmountNamedCryptHelper(ctx, pod, locked); errors.Is(mounted, ErrForeignInstance) {
			if joined, jerr := m.anothersHelperJoined(ctx, pod); joined || jerr != nil {
				return errors.Join(mounted, jerr) // jerr is not only another instance's: a lock is tried again
			}
		}
	}
	foreign, left, err := m.removeOwnContainersLocked(ctx, ps, pod)
	if err != nil {
		if mounted != nil && !m.cryptHelperGone(ctx, pod) {
			err = errors.Join(err, mounted)
		}
		return err
	}
	foreign = foreignOnly(foreign, kindPodContainer) // a crypt helper's is in mounted, or in nobody's way
	if pol, perr := model.NormalizeAndValidateEgressPolicy(pod.EgressPolicy); perr == nil {
		netName := PodNetworkName(pod)
		wantInternal := pol.Mode == model.EgressModeOffline
		if netInsp, nerr := m.docker.InspectNetwork(ctx, netName); nerr == nil && netInsp.Internal != wantInternal && m.foreignResource(kindPodNetwork, netName, netInsp.Labels) == nil {
			_ = m.docker.RemoveNetwork(ctx, netName)
		}
	}
	ps.cdpPort = 0
	ps.idleSince = nil
	resetStatsLocked(ps)
	markJobsKilledLocked(ps)
	m.fireVMStatus(m.reapedStatus(pod))
	if mounted != nil && !m.cryptHelperGone(ctx, pod) { // not removed with the container either
		return errors.Join(mounted, foreign, left)
	}
	return errors.Join(foreign, left)
}

// removeOwnContainersLocked removes the containers of a Pod that is reset: those that
// removePodContainersLocked and removePodFirewallLocked know, and those that are labelled as
// the Pod's and this instance's, whatever their names are (ownLabelledContainers, as for a
// delete). It forgets the Pod container, unless that can still be there, which is err. left is
// that another of the Pod's containers can be: a renamed crypt helper, a sidecar if nobody
// knows whose it is, or any, because the engine does not list them. foreign is that another
// instance's container has a name of the Pod's, though the Pod's own container is gone.
//
// What is known without the labels goes first, then renamed Pod containers, then renamed
// helpers: the engine can hang on those, and that must not keep the Pod container running.
// An engine that does not remove a container that another one has joined (Podman) is asked again
// after them. ctx is a removalContext. Caller must hold ps.mu.
func (m *SandboxManager) removeOwnContainersLocked(ctx context.Context, ps *podState, pod model.Pod) (foreign, left, err error) {
	var ids []string // of Pod containers
	var rerr, sidecar error
	remove := func(own labelledContainers) {
		ids = m.podContainerIDs(ps, pod, slices.Concat(ids, own.pods)...)
		rerr = m.removePodContainersLocked(ctx, ps, pod, own.pods...)
		sidecar = m.sidecarLeftLocked(ctx, pod, m.removePodFirewallLocked(ctx, ps, pod))
		for _, id := range own.sidecars {
			if serr := m.removeOwnedContainer(ctx, kindFirewall, id); errors.Is(serr, errOwnerUnknown) && !m.containerGone(ctx, id) {
				sidecar = errors.Join(sidecar, serr)
			}
		}
	}
	remove(labelledContainers{})
	own, lerr := m.ownLabelledContainers(ctx, pod)
	if lerr != nil {
		left = fmt.Errorf("sandbox: list the Pod's containers: %w", lerr)
	}
	if len(own.pods)+len(own.sidecars) > 0 {
		remove(own)
	}
	if len(own.renamedHelpers) > 0 {
		left = errors.Join(left, m.removeRenamedCryptHelpers(ctx, pod, own.renamedHelpers))
		if rerr != nil {
			remove(own)
		}
	}
	// A container removal racing an exec session can make Podman
	// answer the removal with an error even though the container is
	// gone, sometimes with a body that does not name the missing
	// container (DockerError.Is only classifies the variants that
	// do). If the Pod container is really gone the reset succeeded;
	// carry on with the rest of the teardown.
	if rerr == nil || m.containersGone(ctx, pod, ids) {
		ps.containerID = ""
		m.clearRunningPod(pod)
		foreign = foreignOnly(rerr)
	} else {
		err = errors.Join(left, rerr)
	}
	return foreign, errors.Join(left, sidecar), err
}

// foreignOnly is what of err, or of the errors joined in it, only says that a resource, of these
// kinds if any are given, is another instance's.
func foreignOnly(err error, kinds ...string) error {
	if joined, ok := err.(interface{ Unwrap() []error }); ok {
		var foreign []error
		for _, e := range joined.Unwrap() {
			foreign = append(foreign, foreignOnly(e, kinds...))
		}
		return errors.Join(foreign...)
	}
	var theirs *foreignResourceError
	if errors.As(err, &theirs) && (len(kinds) == 0 || slices.Contains(kinds, theirs.kind)) {
		return err
	}
	return nil
}

// sidecarLeftLocked is err, of removePodFirewallLocked, if that left the sidecar because the
// engine did not say whose it is, and the Pod's can still be there; else nil.
func (m *SandboxManager) sidecarLeftLocked(ctx context.Context, pod model.Pod, err error) error {
	if !errors.Is(err, errOwnerUnknown) {
		return nil
	}
	name := PodFirewallContainerName(pod)
	insp, ierr := m.docker.InspectContainer(ctx, name)
	if errors.Is(ierr, ErrNotFound) || ierr == nil && m.foreignResource(kindFirewall, name, insp.Config.Labels) != nil {
		return nil
	}
	return err
}

// markJobsKilledLocked records every unfinished background job of ps as
// killed (exit 137) with its container. Caller must hold ps.mu.
func markJobsKilledLocked(ps *podState) {
	for _, j := range ps.jobs {
		if j.FinishedAt == nil {
			code := 137
			j.ExitCode = &code
			now := time.Now()
			j.FinishedAt = &now
		}
	}
}

// RemovePodResources tears down a pod's container, firewall sidecar, and network (and optionally volume).
// With removeVolume the Pod is being deleted: from the call on, nothing is
// created for it again (ErrPodDeleted), unless UndoPodRemoval is called. Its time is
// bounded like ResetPodVM's. It returns an error if the Pod was in use all that time, or if
// a container or the volume of the Pod can still be there, as when the engine is down.
func (m *SandboxManager) RemovePodResources(ctx context.Context, pod model.Pod, removeVolume bool) error {
	return m.removePodResources(ctx, pod, removeVolume, nil)
}

// DeletePodResources is RemovePodResources for a Pod that is being deleted, volume included.
// When the wait for the Pod is over, it asks may; on an error of that it returns it and
// removes nothing.
func (m *SandboxManager) DeletePodResources(ctx context.Context, pod model.Pod, may func(context.Context) error) error {
	return m.removePodResources(ctx, pod, true, may)
}

func (m *SandboxManager) removePodResources(ctx context.Context, pod model.Pod, removeVolume bool, may func(context.Context) error) error {
	ctx, cancel := removalContext(ctx)
	defer cancel()
	ps := m.getPodState(podKey(pod))
	if removeVolume {
		ps.removals.Add(1) // before waiting for ps.mu, so no waiter boots the Pod again
	}
	m.AbortPodMonitors(pod, "")
	// Holders stuck on this Pod (a FIFO read) give up now, not when
	// their own ctx ends, so the teardown gets ps.mu promptly.
	if err := ps.lockForTeardown(ctx, pod); err != nil {
		return err
	}
	defer ps.mu.Unlock()
	if may != nil {
		if err := may(ctx); err != nil {
			return err
		}
	}
	ps.pod = pod

	if err := m.removeResourcesLocked(ctx, ps, pod, removeVolume); err != nil {
		if ps.containerID == "" {
			ps.cdpPort, ps.idleSince = 0, nil
			markJobsKilledLocked(ps)
			resetStatsLocked(ps)
		}
		return fmt.Errorf("sandbox: Pod %q could not be removed, try again later: %w", podKey(pod), err)
	}
	if removeVolume {
		m.sweepLateCreatesLocked(ps, pod)
	}
	// Serialize with any in-flight BuildPodImage (respecting ps.mu -> ps.buildMu
	// lock order) so a concurrent build cannot finish after RemoveImage and
	// leave an orphaned derived image tag. A build that takes longer than this
	// removal may is not waited for: the image goes when it ends.
	imageGone, limit := make(chan struct{}), reapRemoveTimeout
	go func() {
		defer close(imageGone)
		ps.buildMu.Lock()
		defer ps.buildMu.Unlock()
		ictx := ctx
		if ctx.Err() != nil {
			var cancel context.CancelFunc
			ictx, cancel = context.WithTimeout(context.WithoutCancel(ctx), limit)
			defer cancel()
		}
		warnForeignLeft(pod, m.removeOwnedImage(ictx, PodCustomImageName(pod)))
	}()
	select {
	case <-imageGone:
	case <-ctx.Done():
	}
	ps.cdpPort = 0
	ps.idleSince = nil
	ps.jobs = map[string]*bgJob{}
	resetStatsLocked(ps)
	m.services().forget(pod)
	return nil
}

// warnForeignLeft logs an err that says that a resource is another instance's, or can be.
func warnForeignLeft(pod model.Pod, err error) {
	if notOurs(err) {
		log.Printf("ratchet [WARN] removing Pod %q: left in place: %s", podKey(pod), strings.ReplaceAll(err.Error(), "\n", "; "))
	}
}

// removeResourcesLocked removes pod's containers, network and, if asked, volume.
// The Pod's containers are those that this process knows, those labelled as the Pod's and
// this instance's, whatever their names are (ownLabelledContainers), and those with the Pod's
// names. Resources labelled for another instance are left, with a warning (backlog #135), and
// change nothing about the rest. It returns an error if a container or the volume of the Pod
// can still be there; the volume is not touched before the containers are known to be gone, so
// that a Pod which is not removed keeps its files. A network alone runs and holds nothing, so
// one that the engine does not remove is no error; but one of which it does not say whose it is
// is left, like a container or volume of that kind, and an error.
// ctx is a removalContext. Caller must hold ps.mu.
func (m *SandboxManager) removeResourcesLocked(ctx context.Context, ps *podState, pod model.Pod, removeVolume bool) error {
	targets := []string{PodContainerName(pod), PodCryptHelperName(pod), PodFirewallContainerName(pod)}
	targets = append(targets, m.podContainerIDs(ps, pod)...)
	if ps.fwContainerID != "" {
		targets = append(targets, ps.fwContainerID)
	}
	var left []error
	labelled, err := m.ownLabelledContainers(ctx, pod)
	if err != nil {
		left = append(left, fmt.Errorf("list the Pod's containers: %w", err))
	}
	targets = slices.Concat(targets, labelled.helpers, labelled.pods, labelled.sidecars)

	// In the order of removePodContainersLocked: the helpers first. What stays because the
	// engine does not say whose it is, is found below; this is only the reason.
	var unknown []error
	remove := func(kind string, ids []string) {
		for _, id := range ids {
			if err := m.removeOwnedContainer(ctx, kind, id); errors.Is(err, errOwnerUnknown) {
				unknown = append(unknown, err)
			}
		}
	}
	remove(kindCryptHelper, labelled.helpers)
	cerr := m.dropContainerLocked(ctx, ps, pod, labelled.pods...)
	warnForeignLeft(pod, cerr)
	ferr := m.removePodFirewallLocked(ctx, ps, pod)
	warnForeignLeft(pod, ferr)
	remove(kindFirewall, labelled.sidecars)

	if cerr != nil && ps.containerID != "" { // perhaps under another name than the Pod's
		left = append(left, cerr)
	} else if errors.Is(cerr, errOwnerUnknown) {
		unknown = append(unknown, cerr)
	}
	if errors.Is(ferr, errOwnerUnknown) {
		unknown = append(unknown, ferr)
	}
	there := map[string]bool{} // by id: a container can be in targets by its name too
	for _, target := range targets {
		insp, err := m.docker.InspectContainer(ctx, target)
		switch {
		case errors.Is(err, ErrNotFound):
		case err != nil:
			left = append(left, fmt.Errorf("inspect %s: %w", target, err))
		case m.foreignResource(kindPodContainer, target, insp.Config.Labels) == nil && !there[insp.ID]:
			there[insp.ID] = true
			name := cmp.Or(strings.TrimPrefix(insp.Name, "/"), target)
			left = append(left, fmt.Errorf("container %s is still there", name))
		}
	}
	if len(left) > 0 {
		left = append(left, unknown...)
	}
	nerr := m.removeOwnedNetwork(ctx, PodNetworkName(pod))
	warnForeignLeft(pod, nerr)
	if errors.Is(nerr, errOwnerUnknown) {
		left = append(left, nerr)
	}
	if removeVolume && len(left) == 0 {
		// Exclude volume-usage measurements (cancelling one in flight) so a
		// helper's bind cannot re-create the volume after it is removed.
		release := m.lockVolumeUsageForRemoval(ctx, pod)
		err := m.removeOwnedVolume(ctx, PodVolumeName(pod))
		release()
		if err != nil && !errors.Is(err, ErrNotFound) && !errors.Is(err, ErrForeignInstance) {
			user, ours := m.foreignVolumeUser(ctx, PodVolumeName(pod))
			if user != nil && !ours {
				err = fmt.Errorf("volume %s, which has no instance label, is in use: %w", PodVolumeName(pod), user)
			} else {
				left = append(left, errors.Join(fmt.Errorf("remove volume: %w", err), user))
			}
		}
		warnForeignLeft(pod, err)
	}
	return errors.Join(left...)
}

// labelledContainers are ids of containers, by what they are to their Pod.
type labelledContainers struct {
	pods, helpers, sidecars []string
	renamedHelpers          []string // of helpers, those that have another name than the Pod's helper
}

// ownLabelledContainers lists the containers, stopped ones too, that are labelled as this
// instance's and pod's: unlike their names, which someone can change and another instance's
// container can have then, that proves whose they are. Without an instance id nothing does,
// and it asks the engine nothing. A hiccup of the engine is asked again after (askOwner).
func (m *SandboxManager) ownLabelledContainers(ctx context.Context, pod model.Pod) (own labelledContainers, err error) {
	key := podResourceKey(pod)
	if m.cfg.InstanceID == "" || key == "" {
		return own, nil
	}
	list, err := askOwner(ctx, func(ctx context.Context, label string) ([]ContainerSummary, error) {
		return m.docker.containersWith(ctx, "label", label)
	}, InstanceLabel+"="+m.cfg.InstanceID)
	if err != nil {
		return own, err
	}
	for _, c := range list {
		switch {
		case !m.ownsLabelled(c.Labels):
		case c.Labels[podContainerLabel] == key:
			own.pods = append(own.pods, c.ID)
		case c.Labels["ratchet.pod"] != key:
		case c.Labels["ratchet.role"] == cryptHelperRole:
			own.helpers = append(own.helpers, c.ID)
			if !slices.Contains(c.Names, "/"+PodCryptHelperName(pod)) {
				own.renamedHelpers = append(own.renamedHelpers, c.ID)
			}
		case c.Labels["ratchet.role"] == firewallSidecarRole:
			own.sidecars = append(own.sidecars, c.ID)
		}
	}
	return own, nil
}

// foreignVolumeUser returns the foreignResourceError of a container of another instance that
// has the volume, or nil if none is known to. ours reports whether the volume is labelled as
// this instance's.
func (m *SandboxManager) foreignVolumeUser(ctx context.Context, volume string) (user error, ours bool) {
	if m.cfg.InstanceID == "" {
		return nil, false
	}
	insp, err := m.docker.InspectVolume(ctx, volume)
	if err != nil {
		return nil, false
	}
	users, _ := m.docker.containersWith(ctx, "volume", volume)
	for _, c := range users {
		name := c.ID
		if len(c.Names) > 0 {
			name = strings.TrimPrefix(c.Names[0], "/")
		}
		if user = m.foreignResource("container", name, c.Labels); user != nil {
			break
		}
	}
	return user, m.ownsLabelled(insp.Labels)
}

// sweepLateCreatesLocked is for a Pod whose resources a delete just removed: if the
// engine still has creates for it to answer (lateCreates), what they made is removed
// once it has, unless the delete was undone. Caller must hold ps.mu.
func (m *SandboxManager) sweepLateCreatesLocked(ps *podState, pod model.Pod) {
	late := m.docker.lateCreates(PodContainerName(pod), PodFirewallContainerName(pod), PodCryptHelperName(pod),
		PodVolumeUsageHelperName(pod), PodNetworkName(pod), PodVolumeName(pod))
	if len(late) == 0 {
		return
	}
	if podResourceKey(pod) == strings.TrimSpace(pod.Slug) {
		// By then these can be the resources of a new Pod with the same slug.
		log.Printf("ratchet [WARN] removing Pod %q: the engine has not answered a create for it; what it still makes is left", podKey(pod))
		return
	}
	go func() {
		for _, answered := range late {
			<-answered
		}
		ps.mu.Lock()
		defer ps.mu.Unlock()
		if ps.checkNotDeleted() == nil {
			return
		}
		ctx, cancel := removalContext(context.Background())
		defer cancel()
		if err := m.removeResourcesLocked(ctx, ps, pod, true); err != nil {
			log.Printf("ratchet [WARN] removing Pod %q: what the engine made late can still be there: %v", podKey(pod), err)
		}
	}()
}

// UndoPodRemoval lets pod be booted again after RemovePodResources: the Pod
// itself could not be deleted.
func (m *SandboxManager) UndoPodRemoval(pod model.Pod) {
	m.getPodState(podKey(pod)).removals.Add(-1)
}

// RecreatePodWorkspace deletes a Pod's /workspace volume and immediately
// recreates it fresh and empty, while keeping every other piece of Pod state
// — the Pod row, bots, chat transcripts, schedules, webhooks, access members
// and the encryption key — intact. The derived extra_packages image
// (PodCustomImageName) is likewise preserved because it is Pod config, not
// workspace data. An unlocked encrypted Pod keeps its DEK in memory so the
// next EnsurePodResources / cryptmount runs gocryptfs -init on the fresh
// volume seamlessly; a locked one stays locked until unlocked, when the
// cryptmount will initialize the fresh volume the same way. Its time is
// bounded like ResetPodVM's, but it replaces no volume for a client that left.
func (m *SandboxManager) RecreatePodWorkspace(client context.Context, pod model.Pod) error {
	ctx, cancel := removalContext(client)
	defer cancel()
	if end, ok := ctx.Deadline(); ok {
		var stop context.CancelFunc
		client, stop = context.WithDeadline(client, end)
		defer stop()
	}
	// A reset of an encrypted Pod stops its gocryptfs and detaches the
	// workspace first, before waiting for ps.mu (whose holder may be stuck
	// on the mount), so the plaintext is gone at once.
	if m.detaching(pod) {
		_ = m.unmountNamedCryptHelper(ctx, pod, false)
	}
	ps := m.getPodState(podKey(pod))
	m.AbortPodMonitors(pod, "")
	// Holders stuck on this Pod (a FIFO read) give up now, not when their
	// own ctx ends, so the teardown gets ps.mu promptly.
	if err := ps.lockForTeardown(ctx, pod); err != nil {
		return err
	}
	defer ps.mu.Unlock()
	if err := ps.checkNotDeleted(); err != nil {
		return err
	}
	ps.pod = pod

	// Foreign-instance pre-checks, matching ResetPodVM (backlog #135): a
	// resource of another instance stops the reset before anything of this
	// Pod's is torn down, or, if it only has a name of the Pod's, before the
	// volume is.
	if pod.Encrypted {
		if err := m.unmountNamedCryptHelper(ctx, pod, false); errors.Is(err, ErrForeignInstance) {
			if joined, jerr := m.anothersHelperJoined(ctx, pod); joined || jerr != nil {
				return errors.Join(err, jerr)
			}
		} else if err != nil {
			log.Printf("ratchet [WARN] %v", err)
		}
	}
	vol := PodVolumeName(pod)
	if vinsp, verr := m.docker.InspectVolume(client, vol); verr == nil {
		if err := m.foreignResource(kindPodVolume, vol, vinsp.Labels); err != nil {
			return err
		}
	} else if err := lookFailed(kindPodVolume, vol, verr); err != nil {
		return err
	}
	// Another instance's container under a name of the Pod's stops it here, as before:
	// the volume is only replaced for a Pod that can run on the new one.
	foreign, left, err := m.removeOwnContainersLocked(ctx, ps, pod)
	if err := cmp.Or(err, errors.Join(foreign, left)); err != nil {
		return err
	}
	// Remove the network only if its Internal flag differs from the Pod's
	// egress policy (as ResetPodVM does), never touching another instance's.
	if pol, perr := model.NormalizeAndValidateEgressPolicy(pod.EgressPolicy); perr == nil {
		netName := PodNetworkName(pod)
		wantInternal := pol.Mode == model.EgressModeOffline
		if netInsp, nerr := m.docker.InspectNetwork(ctx, netName); nerr == nil && netInsp.Internal != wantInternal && m.foreignResource(kindPodNetwork, netName, netInsp.Labels) == nil {
			_ = m.docker.RemoveNetwork(ctx, netName)
		}
	}

	// Remove the volume and recreate it fresh. Lock volume usage so a
	// helper's bind cannot re-create the volume after it is removed; the
	// returned release also clears cached volume usage.
	release := m.lockVolumeUsageForRemoval(ctx, pod)
	if err := m.removeOwnedVolume(client, vol); err != nil {
		release()
		return err
	}
	if err := m.docker.CreateVolume(client, vol, map[string]string{"ratchet.pod": podResourceKey(pod)}); err != nil {
		release()
		return err
	}
	release()

	ps.cdpPort = 0
	ps.idleSince = nil
	resetStatsLocked(ps)
	ps.jobs = map[string]*bgJob{}
	m.services().forget(pod)
	m.fireVMStatus(m.reapedStatus(pod))
	return nil
}

// stopTmuxScript surgically kills the pod-wide tmux server and its entire
// descendant process tree (server, panes, and their children) so countUserProcs
// drops to 0 and the container can be reaped again. It prefers python3 and falls
// back to a POSIX /proc sh implementation.
const stopTmuxScript = `set -u
SOCK=/tmp/ratchet-webterm.sock
if command -v python3 >/dev/null 2>&1; then
python3 - "$SOCK" <<'PYEOF'
import os, signal, subprocess, sys, time

sock = sys.argv[1]
mypid = os.getpid()
mypgid = os.getpgrp()

def read_cmdline(pid):
    try:
        with open("/proc/%d/cmdline" % pid, "rb") as f:
            return f.read().replace(b"\0", b" ").decode("utf-8", "replace").strip()
    except Exception:
        return ""

def read_stat(pid):
    try:
        with open("/proc/%d/stat" % pid, "rb") as f:
            return f.read()
    except Exception:
        return b""

def stat_fields(pid):
    data = read_stat(pid)
    close = data.rfind(b")")
    if close < 0:
        return None
    return data[close + 2:].split()

def tmux_out(*args):
    try:
        p = subprocess.run(["tmux", "-S", sock] + list(args), capture_output=True, timeout=3)
        return (p.stdout or b"").decode("utf-8", "replace")
    except Exception:
        return ""

roots = set()
if os.path.exists(sock):
    for line in tmux_out("list-panes", "-a", "-F", "#{pane_pid}").splitlines():
        line = line.strip()
        if line.isdigit():
            roots.add(int(line))
    srv = tmux_out("display-message", "-p", "#{pid}").strip()
    if srv.isdigit():
        roots.add(int(srv))

children = {}
ppid_of = {}
pgid_of = {}
pid_cmd = {}
for name in os.listdir("/proc"):
    if not name.isdigit():
        continue
    pid = int(name)
    cmd = read_cmdline(pid)
    pid_cmd[pid] = cmd
    if "tmux" in cmd and sock in cmd:
        roots.add(pid)
    fields = stat_fields(pid)
    if fields is None or len(fields) < 3:
        continue
    ppid_of[pid] = int(fields[1])
    pgid_of[pid] = int(fields[2])
    children.setdefault(int(fields[1]), []).append(pid)

ancestors = set()
p = ppid_of.get(mypid, 0)
guard = 0
while p > 0 and p not in ancestors and guard < 256:
    ancestors.add(p)
    p = ppid_of.get(p, 0)
    guard += 1

victims = set()
for r in roots:
    if r == 1 or r == mypid or r in ancestors:
        continue
    if "gocryptfs" in pid_cmd.get(r, ""):
        continue
    stack = [r]
    while stack:
        pid = stack.pop()
        if pid in victims or pid == 1 or pid == mypid or pid in ancestors:
            continue
        if "gocryptfs" in pid_cmd.get(pid, ""):
            continue
        victims.add(pid)
        for ch in children.get(pid, []):
            if ch not in victims:
                stack.append(ch)

pgroups = set()
for pid in victims:
    pg = pgid_of.get(pid, 0)
    if pg > 1 and pg != mypgid:
        pgroups.add(pg)

try:
    subprocess.run(["tmux", "-S", sock, "kill-server"], capture_output=True, timeout=3)
except Exception:
    pass
try:
    os.remove(sock)
except Exception:
    pass

def signal_all(sig):
    for pg in sorted(pgroups):
        try:
            os.killpg(pg, sig)
        except Exception:
            pass
    for pid in sorted(victims):
        try:
            os.kill(pid, sig)
        except Exception:
            pass

signal_all(signal.SIGTERM)
deadline = time.time() + 0.35
while time.time() < deadline:
    alive = 0
    for pid in victims:
        try:
            os.kill(pid, 0)
            alive += 1
        except Exception:
            pass
    if alive == 0:
        break
    time.sleep(0.05)
signal_all(signal.SIGKILL)

print(len(victims))
PYEOF
exit $?
fi

count=0
pids=""
for p in /proc/[0-9]*; do
  pid=${p##*/}
  cmd=$(tr '\0' ' ' < "$p/cmdline" 2>/dev/null || true)
  case "$cmd" in
    *tmux*"$SOCK"*|*"$SOCK"*"tmux"*) pids="$pids $pid" ;;
  esac
done
if [ -S "$SOCK" ]; then
  for t in $(tmux -S "$SOCK" list-panes -a -F '#{pane_pid}' 2>/dev/null) $(tmux -S "$SOCK" display-message -p '#{pid}' 2>/dev/null); do
    case " $pids " in
      *" $t "*) ;;
      *) pids="$pids $t" ;;
    esac
  done
  tmux -S "$SOCK" kill-server 2>/dev/null || true
  rm -f "$SOCK"
fi
for pid in $pids; do
  [ "$pid" = "1" ] && continue
  [ "$pid" = "$$" ] && continue
  kill -TERM "$pid" 2>/dev/null || true
  count=$((count + 1))
done
sleep 1
for pid in $pids; do
  [ "$pid" = "1" ] && continue
  [ "$pid" = "$$" ] && continue
  if kill -0 "$pid" 2>/dev/null; then
    kill -KILL "$pid" 2>/dev/null || true
  fi
done
echo "$count"
`

// resolveRunningContainerID returns the running container ID for pod (or "" if
// reaped/stopped), recording it on ps so the reaper knows about it.
func (m *SandboxManager) resolveRunningContainerID(ctx context.Context, pod model.Pod) (string, error) {
	ictx, cancel := context.WithTimeout(ctx, trackTimeout)
	defer cancel()
	insp, err := m.inspectPodContainer(ictx, pod)
	if errors.Is(err, ErrNotFound) {
		return "", nil
	}
	if err != nil {
		return "", err
	}
	if !insp.State.Running {
		return "", nil
	}
	ps := m.getPodState(podKey(pod))
	ctx, unlock := ps.lock(ctx)
	defer unlock()
	if insp, err = m.trackLocked(ctx, ps, pod, insp); err != nil || insp == nil {
		return "", err
	}
	return insp.ID, nil
}

// PodTerminalActive reports whether the pod-wide tmux terminal session is
// running. It never boots a stopped container and never touches the Vault.
func (m *SandboxManager) PodTerminalActive(ctx context.Context, pod model.Pod) (bool, error) {
	if pod.Encrypted {
		if locked, _ := m.podLockState(pod); locked {
			return false, nil
		}
	}
	cid, err := m.resolveRunningContainerID(ctx, pod)
	if err != nil || cid == "" {
		return false, err
	}

	tctx, cancel := context.WithTimeout(ctx, serverExecTimeout)
	defer cancel()
	_, _, code, err := m.execInContainer(tctx, cid, cleanUserExec(ExecConfig{
		AttachStdout: true,
		AttachStderr: true,
	}, nil, "sh", "-c", `tmux -S `+webTermTmuxSocket+` has-session -t main 2>/dev/null`), false)
	if err != nil {
		return false, err
	}
	return code == 0, nil
}

// ServePodTerminal attaches to (or starts) the pod-wide tmux terminal and
// streams raw PTY bytes. It never calls touchPod (strict encrypted-Pod lockout
// enforcement) and never boots a sleeping container when mode=attach.
//
// view selects the terminal tile's own grouped view session (v-<view>, see
// terminal_views.go); an empty view attaches to main directly, as clients did
// before views existed. A non-empty view must pass ValidTerminalViewID.
func (m *SandboxManager) ServePodTerminal(ctx context.Context, pod model.Pod, start bool, view string, rows, cols int, stdin io.Reader, stdout io.Writer, onStarted func(resize func(r, c int))) (bool, int, error) {
	if view != "" && !ValidTerminalViewID(view) {
		return false, 0, ErrInvalidTerminalView
	}
	if rows <= 0 {
		rows = 24
	}
	if cols <= 0 {
		cols = 80
	}

	if pod.Encrypted {
		if locked, _ := m.podLockState(pod); locked {
			return false, 0, model.ErrPodLocked
		}
	}

	var containerID string
	var err error
	if !start {
		active, aerr := m.PodTerminalActive(ctx, pod)
		if aerr != nil {
			return false, 0, aerr
		}
		if !active {
			return false, 0, model.ErrTerminalNotRunning
		}
		containerID, err = m.resolveRunningContainerID(ctx, pod)
		if err != nil {
			return false, 0, err
		}
		if containerID == "" {
			return false, 0, model.ErrTerminalNotRunning
		}
	} else {
		ps := m.getPodState(podKey(pod))
		lctx, unlock := ps.lock(ctx)
		ps.pod = pod
		containerID, err = m.ensureLocked(lctx, ps, pod)
		unlock()
		if err != nil {
			return false, 0, err
		}
	}

	env := []string{"TERM=xterm-256color", "LANG=C.UTF-8", "HOME=/workspace/home", "USER=ratchet", "LOGNAME=ratchet", sshAgentEnv}
	env = append(env, commandEnv(pod, nil)...)

	script := sshAgentScript + "; " + podTerminalScript(start, view, rows, cols)
	if view != "" {
		env = append(env, terminalViewEnv+"="+view)
	}
	// Tag this attach's tmux client so it can be found and detached when the
	// client goes (detachTerminalClient). The script hands the tag to the
	// final tmux client only (terminalClientTagScript).
	clientTag := randomHex(16)
	env = append(env, terminalClientEnv+"="+clientTag)

	execID, err := m.docker.CreateExec(ctx, containerID, ExecConfig{
		AttachStdin:  true,
		AttachStdout: true,
		AttachStderr: true,
		Tty:          true,
		Env:          env,
		WorkingDir:   "/workspace",
		User:         sandboxUserSpec,
		Cmd:          []string{"/bin/sh", "-c", script},
	})
	if err != nil {
		return false, 0, err
	}

	resizeFn := func(r, c int) {
		_ = m.docker.ResizeExec(ctx, execID, r, c)
	}
	onReady := func() {
		_ = m.docker.ResizeExec(ctx, execID, rows, cols)
		if onStarted != nil {
			onStarted(resizeFn)
		}
	}

	exitCode, err := m.docker.StartExecTTY(ctx, execID, onReady, stdin, stdout)
	if ctx.Err() != nil {
		// The client went (the WebSocket closed) while tmux was attached.
		// Closing the attach connection does not end a TTY exec: the engine
		// keeps the PTY open, so the tmux client would stay attached in the
		// Pod, still counted by the view scripts and still sizing windows.
		m.detachTerminalClient(containerID, clientTag)
	}

	if !start && exitCode == 44 {
		return false, 44, model.ErrTerminalNotRunning
	}
	if view != "" && err == nil {
		switch exitCode {
		case terminalExitViewLimit:
			err = ErrTerminalViewLimit
		case terminalExitViewHeld:
			err = ErrTerminalViewHeld
		}
	}

	// A container removed under the terminal (a reset, an idle reap) makes
	// its exec operations fail; Podman can answer the removal race with a
	// 500 that DockerError.Is classifies as ErrNotFound. The terminal died
	// with its container: report it as not running, not as an engine error.
	if err != nil && errors.Is(err, ErrNotFound) {
		err = model.ErrTerminalNotRunning
	}

	bctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	stillActive, _ := m.PodTerminalActive(bctx, pod)
	cancel()
	_, _ = m.PublishPodStatus(context.Background(), pod)
	return stillActive, exitCode, err
}

// StopPodTerminal idempotently kills the pod-wide tmux server and its entire
// descendant process tree so the container can be reaped again. It never boots
// a stopped container.
func (m *SandboxManager) StopPodTerminal(ctx context.Context, pod model.Pod) (int, error) {
	if pod.Encrypted {
		if locked, _ := m.podLockState(pod); locked {
			return 0, nil
		}
	}
	cid, err := m.resolveRunningContainerID(ctx, pod)
	if err != nil || cid == "" {
		return 0, err
	}

	sctx, cancel := context.WithTimeout(ctx, serverExecTimeout)
	defer cancel()
	stdout, _, _, err := m.execInContainer(sctx, cid, cleanUserExec(ExecConfig{
		AttachStdout: true,
		AttachStderr: true,
	}, nil, "sh", "-c", stopTmuxScript), false)
	if err != nil {
		_, _ = m.PublishPodStatus(context.Background(), pod)
		if errors.Is(err, ErrNotFound) {
			return 0, nil // the container is gone, and its terminal with it
		}
		return 0, err
	}
	killed := 0
	if n, e := strconv.Atoi(strings.TrimSpace(stdout)); e == nil && n > 0 {
		killed = n
	}
	_, _ = m.PublishPodStatus(context.Background(), pod)
	return killed, nil
}

// botRenameScript moves /workspace/bots/$1 to /workspace/bots/$2 only when the
// old directory exists and the destination does not already exist (safe against
// double-renames and collisions). Arguments are validated against safeProcID.
const botRenameScript = `if [ -d "/workspace/bots/$1" ] && [ ! -e "/workspace/bots/$2" ]; then mv "/workspace/bots/$1" "/workspace/bots/$2"; fi`

// renameBotWorkspaceLocked executes the safe mv command in a running container.
// Caller must hold ps.mu.
func (m *SandboxManager) renameBotWorkspaceLocked(ctx context.Context, containerID, oldName, newName string) error {
	ctx, cancel := context.WithTimeout(ctx, serverExecTimeout)
	defer cancel()
	_, _, _, err := m.execInContainer(ctx, containerID, cleanUserExec(ExecConfig{
		AttachStdout: true,
		AttachStderr: true,
	}, nil, "sh", "-c", botRenameScript, "sh", oldName, newName), false)
	return err
}

// coalesceBotRenames merges an incoming rename onto the pending queue, chaining
// it onto an existing entry whose destination equals this rename's source, and
// dropping any entries that become self-canceling (old == new).
func coalesceBotRenames(pending [][2]string, oldName, newName string) [][2]string {
	chained := false
	for i := range pending {
		if pending[i][1] == oldName {
			pending[i][1] = newName
			chained = true
			break
		}
	}
	if !chained {
		pending = append(pending, [2]string{oldName, newName})
	}
	out := pending[:0]
	for _, e := range pending {
		if e[0] != e[1] {
			out = append(out, e)
		}
	}
	return out
}

// RenameBotWorkspace migrates a bot's /workspace/bots/<oldName> directory to
// /workspace/bots/<newName>. When the container is already running (and, for
// encrypted pods, mounted) the rename happens in place immediately; otherwise it
// is queued on the pod state to be replayed after the next boot.
func (m *SandboxManager) RenameBotWorkspace(ctx context.Context, pod model.Pod, oldName, newName string) error {
	if oldName == "" || newName == "" || oldName == newName {
		return nil
	}
	if !safeProcID.MatchString(oldName) || !safeProcID.MatchString(newName) {
		return fmt.Errorf("sandbox: invalid bot workspace name %q -> %q", oldName, newName)
	}

	ps := m.getPodState(podKey(pod))
	ctx, unlock := ps.lock(ctx)
	defer unlock()
	ps.pod = pod

	insp, err := m.inspectPodContainer(ctx, pod)
	if err == nil && insp.State.Running && (!pod.Encrypted || m.cryptHelperHealthy(ctx, pod, insp.ID)) {
		return m.renameBotWorkspaceLocked(ctx, insp.ID, oldName, newName)
	}

	// Container is reaped/stopped, the encrypted workspace is locked, or the
	// container under the Pod's name is another instance's (backlog #135,
	// #139: never renamed in it; the callers ignore errors, so returning one
	// would lose the rename): queue the rename so this instance's next boot
	// applies it to the volume.
	ps.pendingBotRenames = coalesceBotRenames(ps.pendingBotRenames, oldName, newName)
	return nil
}

func (m *SandboxManager) BeginTurn(podID string) {
	ps := m.getPodState(podID)
	ps.mu.Lock()
	ps.activeTurns++
	ps.idleSince = nil
	ps.mu.Unlock()
}

func (m *SandboxManager) EndTurn(podID string) {
	ps := m.getPodState(podID)
	ps.mu.Lock()
	if ps.activeTurns > 0 {
		ps.activeTurns--
	}
	ps.mu.Unlock()
}

func (m *SandboxManager) SetExitCallback(fn func(model.ProcessExitNotice)) {
	m.exitCbMu.Lock()
	m.exitCb = fn
	m.exitCbMu.Unlock()
}

func (m *SandboxManager) fireExit(n model.ProcessExitNotice) {
	m.exitCbMu.RLock()
	cb := m.exitCb
	m.exitCbMu.RUnlock()
	if cb != nil {
		cb(n)
	}
}

// SetVMStatusCallback registers a callback for live pod_vm_status updates
// (fired every 2s while a Pod is active/idle_grace, and on boot/reset/reap).
func (m *SandboxManager) SetVMStatusCallback(fn func(model.PodVMStatus)) {
	m.vmCbMu.Lock()
	m.vmCb = fn
	m.vmCbMu.Unlock()
}

func (m *SandboxManager) fireVMStatus(st model.PodVMStatus) {
	m.vmCbMu.RLock()
	cb := m.vmCb
	m.vmCbMu.RUnlock()
	if cb != nil {
		cb(st)
	}
}

// StartReaper launches the background job monitor and per-pod reaper loops.
func (m *SandboxManager) StartReaper(ctx context.Context) {
	m.reapOnce.Do(func() {
		context.AfterFunc(ctx, m.endLateUpdates)
		go m.reaperLoop(ctx)
		go m.monitorLoop(ctx)
		go m.servicesLoop(ctx)
	})
}

// Per-Pod bounds of the reap and stats passes (variables so tests can
// shorten them).
var (
	// reapProbeTimeout bounds one reapPod pass's probes (top, inspect).
	reapProbeTimeout = 10 * time.Second
	// reapRemoveTimeout bounds what one operation on a Pod, such as a reset, a
	// delete, new limits or a reapPod pass, waits for removals (removalContext).
	reapRemoveTimeout = 2 * time.Minute
	// statsPodTimeout bounds one statsPod pass's engine calls.
	statsPodTimeout = 10 * time.Second
)

// reaperLoop runs the reap and stats passes. Like monitorLoop, each tick
// starts a pass per Pod not already in one of that kind (startPodPasses)
// without waiting, so a Pod whose engine calls are slow or stuck delays no
// other Pod's reaping or stats; each pass also bounds its own engine calls.
func (m *SandboxManager) reaperLoop(ctx context.Context) {
	reapInterval := time.Duration(m.cfg.ReaperIntervalS) * time.Second
	if reapInterval <= 0 {
		reapInterval = 30 * time.Second
	}
	reapT := time.NewTicker(reapInterval)
	statsT := time.NewTicker(2 * time.Second)
	defer reapT.Stop()
	defer statsT.Stop()
	var wg sync.WaitGroup
	defer wg.Wait()
	for {
		select {
		case <-ctx.Done():
			return
		case <-reapT.C:
			m.startReapPasses(ctx, &wg)
		case <-statsT.C:
			m.startPodPassesInto(ctx, &wg, func(ps *podState) *atomic.Bool { return &ps.statting }, m.statsPod)
		}
	}
}

// statsPass samples live container stats for known pods and broadcasts
// pod_vm_status every 2 seconds while a Pod is active or idle_grace: one
// statsPod per Pod, concurrently; it waits for the passes it started.
func (m *SandboxManager) statsPass(ctx context.Context) {
	m.startPodPasses(ctx, func(ps *podState) *atomic.Bool { return &ps.statting }, m.statsPod).Wait()
}

// statsPod samples ps's container stats and fires its status. Its engine
// calls share one deadline (statsPodTimeout) and the lock is the abortable
// one (a reset cancels them). The status is fired under ps.mu, as the reap
// and reset statuses are, so a sample taken before a reap can never be
// published after the reap's "reaped" status.
func (m *SandboxManager) statsPod(ctx context.Context, ps *podState) {
	pctx, unlock := ps.lock(ctx)
	defer unlock()
	if ps.containerID == "" {
		return
	}
	sctx, cancel := context.WithTimeout(pctx, statsPodTimeout)
	defer cancel()
	if insp, err := m.docker.InspectContainer(sctx, ps.containerID); err == nil && insp.State.Running {
		m.fireVMStatus(m.buildRunningStatusLocked(sctx, ps, ps.pod, insp.ID, insp.Config.Image, true))
	}
}

// monitorLoop runs the background-job monitor on its own, apart from the
// reaper and stats passes: every second it starts a pass for each Pod that
// is not still in one (startMonitorPasses), without waiting for them, so a
// slow or stuck Pod delays nobody else's exit notices, reaping or stats.
func (m *SandboxManager) monitorLoop(ctx context.Context) {
	t := time.NewTicker(time.Second)
	defer t.Stop()
	var wg sync.WaitGroup
	defer wg.Wait()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			m.startPodPassesInto(ctx, &wg, func(ps *podState) *atomic.Bool { return &ps.monitoring }, m.monitorPod)
		}
	}
}

// monitorPass runs one monitor pass over every Pod, concurrently, and waits
// for the passes it started (a Pod still in an earlier pass is skipped).
func (m *SandboxManager) monitorPass(ctx context.Context) {
	m.startMonitorPasses(ctx).Wait()
}

// startMonitorPasses starts monitorPod for every known Pod not already in a
// monitor pass (ps.monitoring).
func (m *SandboxManager) startMonitorPasses(ctx context.Context) *sync.WaitGroup {
	return m.startPodPasses(ctx, func(ps *podState) *atomic.Bool { return &ps.monitoring }, m.monitorPod)
}

// startPodPasses runs pass for every known Pod whose flag (one per kind of
// pass) is not already set, each in its own goroutine that holds the flag
// while it runs: one Pod never runs two passes of a kind at once, and the
// passes in flight are at most the number of Pods. It returns at once; the
// WaitGroup counts the passes it started.
func (m *SandboxManager) startPodPasses(ctx context.Context, flag func(*podState) *atomic.Bool, pass func(context.Context, *podState)) *sync.WaitGroup {
	var wg sync.WaitGroup
	m.startPodPassesInto(ctx, &wg, flag, pass)
	return &wg
}

// startPodPassesInto is startPodPasses accounting spawned passes into wg so
// long-running loops (monitorLoop, reaperLoop) can drain them on shutdown.
func (m *SandboxManager) startPodPassesInto(ctx context.Context, wg *sync.WaitGroup, flag func(*podState) *atomic.Bool, pass func(context.Context, *podState)) {
	m.mu.Lock()
	states := make([]*podState, 0, len(m.pods))
	for _, ps := range m.pods {
		states = append(states, ps)
	}
	m.mu.Unlock()

	for _, ps := range states {
		f := flag(ps)
		if !f.CompareAndSwap(false, true) {
			continue
		}
		wg.Add(1)
		go func() {
			defer wg.Done()
			defer f.Store(false)
			pass(ctx, ps)
		}()
	}
}

// monitorJobResult is what monitorPod read, outside ps.mu, for one job.
type monitorJobResult struct {
	job  *bgJob
	code int
	tail string
}

// monitorPod polls ps's unfinished background jobs and fires each exit
// notice once. The proc-file reads (bounded together by monitorPodTimeout)
// run outside ps.mu, on a snapshot of the container id and the jobs taken
// under it; a result is applied, under ps.mu again, only if the container id
// is unchanged and the job is still that Pod's same, unfinished job. A reset
// (which marks jobs killed), a reboot, a removal or a job finished meanwhile
// discards it, and marking a job finished under ps.mu is what decides the
// one notice.
func (m *SandboxManager) monitorPod(ctx context.Context, ps *podState) {
	pctx, unlock := ps.lock(ctx)
	if ps.containerID == "" {
		unlock()
		return
	}
	cid := ps.containerID
	pod := ps.pod
	// An encrypted Pod whose crypt helper stopped (gocryptfs crashed or
	// was killed: the helper's main process exits with it) has a dead
	// workspace (ENOTCONN): tear both down; the next use boots afresh.
	hctx, hcancel := context.WithTimeout(pctx, monitorPodTimeout)
	helperDead := pod.Encrypted && !m.cryptHelperRunning(hctx, pod, cid)
	hcancel()
	if helperDead {
		log.Printf("ratchet [WARN] Pod %q: its encrypted workspace's helper stopped; removing the Pod container (it restarts on next use)", pod.Slug)
		if err := m.dropContainerLocked(ctx, ps, pod, cid); err != nil {
			unlock()
			return // the next pass tries again
		}
		m.removePodFirewallLocked(ctx, ps, pod)
		ps.idleSince = nil
		resetStatsLocked(ps)
		markJobsKilledLocked(ps)
		m.fireVMStatus(m.reapedStatus(pod))
		unlock()
		return
	}
	var jobs []*bgJob
	for _, job := range ps.jobs {
		if job.FinishedAt == nil {
			jobs = append(jobs, job)
		}
	}
	notify := make(map[*bgJob]bool, len(jobs))
	for _, job := range jobs {
		notify[job] = job.NotifyOnExit
	}
	unlock()
	if len(jobs) == 0 {
		return
	}
	sort.Slice(jobs, func(i, j int) bool { return jobs[i].ProcID < jobs[j].ProcID })

	// Read without ps.mu. All of this Pod's reads share one deadline.
	mctx, mcancel := context.WithTimeout(ctx, monitorPodTimeout)
	defer mcancel()
	var results []monitorJobResult
	for _, job := range jobs {
		exitContent, _, err := m.readProcFile(mctx, pod.Slug, cid, procsDir+"/"+job.ProcID+".exit", procFileExitMax, false)
		if err != nil || strings.TrimSpace(exitContent) == "" {
			continue
		}
		r := monitorJobResult{job: job}
		r.code, _ = strconv.Atoi(strings.TrimSpace(exitContent))
		if notify[job] {
			r.tail, _, _ = m.readProcLogTail(mctx, pod.Slug, cid, job.LogPath, procFileNotifyTail)
		}
		results = append(results, r)
	}
	if errors.Is(mctx.Err(), context.DeadlineExceeded) && ctx.Err() == nil {
		m.procWarn.warn(pod.Slug, "", "the job monitor gave up on this Pod after "+monitorPodTimeout.String())
	}
	if len(results) == 0 {
		return
	}

	var notices []model.ProcessExitNotice
	ps.mu.Lock()
	if ps.containerID == cid {
		for _, r := range results {
			job := r.job
			if ps.jobs[job.ProcID] != job || job.FinishedAt != nil {
				continue
			}
			code := r.code
			now := time.Now()
			job.ExitCode = &code
			job.FinishedAt = &now
			if job.NotifyOnExit {
				notices = append(notices, model.ProcessExitNotice{
					PodID:      job.PodID,
					PodSlug:    job.PodSlug,
					BotID:      job.BotID,
					ProcID:     job.ProcID,
					Command:    job.Command,
					ExitCode:   code,
					LogPath:    job.LogPath,
					TailOutput: r.tail,
					FinishedAt: now,
				})
			}
		}
	}
	ps.mu.Unlock()

	for _, n := range notices {
		m.fireExit(n)
	}
}

// reapPass evaluates each known pod and reaps idle containers: one reapPod
// per Pod, concurrently; it waits for the passes it started.
func (m *SandboxManager) reapPass(ctx context.Context) {
	var wg sync.WaitGroup
	m.startReapPasses(ctx, &wg)
	wg.Wait()
}

func (m *SandboxManager) startReapPasses(ctx context.Context, wg *sync.WaitGroup) {
	m.adoptRunningPods(ctx, wg)
	m.startPodPassesInto(ctx, wg, func(ps *podState) *atomic.Bool { return &ps.reaping }, m.reapPod)
}

// reapPod reaps ps's container when it is dead or idle past its grace. It
// holds ps.mu (the abortable lock) throughout, so it never races a boot or
// a reset. Its probes (top, inspect) share a reapProbeTimeout deadline and
// end when a reset aborts the holder: a probe that fails that way reaps
// nothing (only a container the engine reports gone, stopped or idle is
// reaped). The removals, once decided, run on one removalContext of the
// caller's ctx, so a reset waiting for ps.mu does not cut them short.
func (m *SandboxManager) reapPod(ctx context.Context, ps *podState) {
	pctx, unlock := ps.lock(ctx)
	defer unlock()
	rctx, rcancel := removalContext(ctx)
	defer rcancel()
	probe, pcancel := context.WithTimeout(pctx, reapProbeTimeout)
	defer pcancel()
	m.adoptLocked(probe, ps)
	if ps.containerID == "" {
		if ps.fwContainerID != "" {
			m.removePodFirewallLocked(rctx, ps, ps.pod)
		}
		return
	}
	m.dropStaleIDLocked(probe, ps, ps.pod)
	cid := ps.containerID
	top, err := m.containerTopLocked(probe, ps, cid)
	if err != nil {
		dead := errors.Is(err, ErrNotFound) || errors.Is(err, ErrConflict)
		if !dead {
			if insp, ierr := m.docker.InspectContainer(probe, cid); errors.Is(ierr, ErrNotFound) || (ierr == nil && !insp.State.Running) {
				dead = true
			}
		}
		if dead {
			if m.dropContainerLocked(rctx, ps, ps.pod, cid) != nil {
				return // the next pass tries again
			}
			m.removePodFirewallLocked(rctx, ps, ps.pod)
			ps.idleSince = nil
			resetStatsLocked(ps)
			m.fireVMStatus(m.reapedStatus(ps.pod))
		}
		return
	}
	userProcs := countUserProcs(top)
	if ps.activeTurns > 0 || userProcs > 0 {
		ps.idleSince = nil
		return
	}
	if ps.idleSince == nil {
		now := time.Now()
		ps.idleSince = &now
		return
	}
	dur := time.Duration(ps.pod.IdleReapSeconds) * time.Second
	if ps.pod.IdleReapSeconds <= 0 {
		dur = time.Duration(m.cfg.DefaultIdleReapS) * time.Second
	}
	if time.Since(*ps.idleSince) >= dur {
		if m.dropContainerLocked(rctx, ps, ps.pod, cid) != nil {
			return // the next pass tries again
		}
		m.removePodFirewallLocked(rctx, ps, ps.pod)
		ps.idleSince = nil
		resetStatsLocked(ps)
		m.fireVMStatus(m.reapedStatus(ps.pod))
	}
}

func topColumnIndices(titles []string) (pidIdx, cmdIdx, stateIdx int) {
	pidIdx, cmdIdx, stateIdx = -1, -1, -1
	for i, t := range titles {
		switch strings.ToUpper(strings.TrimSpace(t)) {
		case "PID":
			pidIdx = i
		case "CMD", "COMMAND", "ARGS":
			cmdIdx = i
		case "STAT", "STATE", "S":
			stateIdx = i
		}
	}
	return pidIdx, cmdIdx, stateIdx
}

// countUserProcs counts live processes other than the container init/idle
// anchor chain (docker-init, tini, sleep infinity) and defunct zombies,
// including when ContainerTop reports host PIDs rather than container
// namespace PID 1.
func countUserProcs(top *ContainerTopResponse) int {
	return len(userProcesses(top))
}

// topExec is an exec of procTopScript.
type topExec struct {
	cid  string        // its container
	pid  int           // the engine's PID of its shell, 0 while not known
	told chan struct{} // closed once the script told self, its own PID in the container
	self int
	left bool // nobody waits for it any more, but it may still run
	head []byte

	asking *topQuestion // not taken yet, or nil
	known  time.Time    // when the engine last told that it runs, and its PID
	vain   time.Time    // when somebody with ps.mu last waited in vain for the engine to tell
}

// topAskLimit is how long a list of processes waits for the engine to tell of the exec of an
// earlier procTopScript, topAskLockedLimit how long one waits who holds ps.mu, and that not
// again within topAskEnd. The question itself goes on until topAskEnd: whoever comes next has
// the answer. Only then the engine is asked anew.
const (
	topAskLimit       = 5 * time.Second
	topAskLockedLimit = time.Second
	topAskEnd         = 15 * time.Second
	topKnownFor       = time.Second // how long it is not asked again
)

// topQuestion is a question to the engine about an exec of procTopScript.
type topQuestion struct {
	began  time.Time
	left   bool // the script was left by then; if not, it may only not have begun yet
	cancel context.CancelFunc

	done chan struct{} // closed once there is what follows
	at   time.Time
	insp *ExecInspect
	err  error
}

// wait reports whether the question has ended, at the latest limit after it began.
func (q *topQuestion) wait(ctx context.Context, limit time.Duration) bool {
	ctx, cancel := context.WithDeadline(ctx, q.began.Add(limit))
	defer cancel()
	select {
	case <-q.done:
	case <-ctx.Done():
	}
	return q.ended()
}

func (q *topQuestion) ended() bool {
	select {
	case <-q.done:
		return true
	default:
		return false
	}
}

// askTopExecLocked asks the engine about ex, unless it is being asked already. Caller must hold
// ps.mu.
func (m *SandboxManager) askTopExecLocked(id string, ex *topExec) *topQuestion {
	if q := ex.asking; q != nil {
		if time.Since(q.began) < topAskEnd {
			return q
		}
		q.cancel()
	}
	ctx, cancel := context.WithTimeout(context.Background(), topAskEnd)
	q := &topQuestion{began: time.Now(), left: ex.left, cancel: cancel, done: make(chan struct{})}
	ex.asking = q
	go func() {
		defer cancel()
		q.insp, q.err = m.docker.InspectExec(ctx, id)
		q.at = time.Now()
		close(q.done)
	}()
	return q
}

// askWhetherTopRunsLocked asks about the scripts in container cid for which nobody waits any
// more. Caller must hold ps.mu.
func (m *SandboxManager) askWhetherTopRunsLocked(ps *podState, cid string) (questions []*topQuestion) {
	ps.takeTopAnswers()
	for id, ex := range ps.topExecs {
		if ex.cid == cid && ex.left && time.Since(ex.known) >= topKnownFor {
			questions = append(questions, m.askTopExecLocked(id, ex))
		}
	}
	return questions
}

// findTopPIDsLocked asks for the PIDs of the scripts in container cid, and waits for those not
// known. Caller must hold ps.mu.
func (m *SandboxManager) findTopPIDsLocked(ctx context.Context, ps *podState, cid string) {
	m.askWhetherTopRunsLocked(ps, cid)
	for id, ex := range ps.topExecs {
		if ex.cid != cid || ex.pid > 0 {
			continue
		}
		q := m.askTopExecLocked(id, ex)
		if time.Since(ex.vain) >= topAskEnd && !q.wait(ctx, topAskLockedLimit) && ctx.Err() == nil {
			ex.vain = time.Now()
		}
	}
	ps.takeTopAnswers()
}

// takeTopAnswers keeps the PIDs that the engine told, and forgets the scripts that were left and
// have ended. Caller must hold ps.mu.
func (ps *podState) takeTopAnswers() {
	for id, ex := range ps.topExecs {
		q := ex.asking
		if q == nil || !q.ended() {
			continue
		}
		ex.asking = nil
		switch {
		case q.left && (errors.Is(q.err, ErrNotFound) || (q.err == nil && !q.insp.Running)):
			ps.dropTopExec(id)
		case q.err == nil && q.insp.Running:
			if ex.pid = q.insp.Pid; ex.pid > 0 {
				ex.known = q.at
			}
		}
	}
}

// dropTopExec forgets the script, and what the engine is asked about it. Caller must hold ps.mu.
func (ps *podState) dropTopExec(id string) {
	if ex := ps.topExecs[id]; ex != nil && ex.asking != nil {
		ex.asking.cancel()
	}
	delete(ps.topExecs, id)
}

// topSelfWait is how long a list of processes waits for a script that has just begun to tell
// its PID. ps.mu is held meanwhile, and PodStatus is to answer within 2 s also behind another.
const topSelfWait = 300 * time.Millisecond

// Write gets the output of the script, whose first line has its PID.
func (ex *topExec) Write(p []byte) (int, error) {
	if ex.head == nil {
		ex.head = make([]byte, 0, 32)
	}
	select {
	case <-ex.told:
	default:
		ex.head = append(ex.head, p[:min(len(p), cap(ex.head)-len(ex.head))]...)
		if line, _, ok := bytes.Cut(ex.head, []byte("\n")); ok {
			if pid, ok := strings.CutPrefix(string(line), "SELF\t"); ok {
				ex.self, _ = strconv.Atoi(pid)
			}
			close(ex.told)
		}
	}
	return len(p), nil
}

// topRuns reports whether a procTopScript still runs in container cid: one that did not end in
// its time, as it cannot be ended from outside. Another one would do no better, and they would
// pile up. While the engine does not tell, it runs. Caller must hold ps.mu.
func (ps *podState) topRuns(cid string) bool {
	for _, ex := range ps.topExecs {
		if ex.cid == cid {
			return true
		}
	}
	return false
}

// in is the PID that the script has in a list of the engine's, "" if it is not there. An engine
// lists its own PIDs, or like Podman those in the container. The PID decides; that it also
// has the script as its command only tells it from another with the same number.
func (ex *topExec) in(script map[string]bool) string {
	if pid := strconv.Itoa(ex.pid); ex.pid > 0 && script[pid] {
		return pid
	}
	select {
	case <-ex.told:
		if pid := strconv.Itoa(ex.self); ex.self > 0 && script[pid] {
			return pid
		}
	default:
	}
	return ""
}

// containerTopLocked is the engine's list of the processes in container cid, without those of
// procTopScript: a Pod is not busy because somebody looks at its processes. Which they are is
// known by the PID of the exec, from the engine and from the script's own output; a process
// cannot make itself one of them. Caller must hold ps.mu.
func (m *SandboxManager) containerTopLocked(ctx context.Context, ps *podState, cid string) (*ContainerTopResponse, error) {
	m.findTopPIDsLocked(ctx, ps, cid)
	top, err := m.docker.ContainerTop(ctx, cid)
	if err != nil {
		return nil, err
	}
	if len(ps.topExecs) == 0 {
		return top, nil
	}
	m.findTopPIDsLocked(ctx, ps, cid) // one that began in between
	script := withTopScriptMark(top)
	ours := map[string]bool{}
	var wait <-chan time.Time
	for _, ex := range ps.topExecs {
		pid := ex.in(script)
		if pid == "" && !ex.left && len(script) > len(ours) {
			if wait == nil {
				wait = time.After(topSelfWait)
			}
			select {
			case <-ex.told:
				pid = ex.in(script)
			case <-wait:
			case <-ctx.Done():
			}
		}
		if pid != "" {
			ours[pid] = true
		}
	}
	return withoutTopScript(top, ours), nil
}

// withTopScriptMark are the PIDs in top of what looks like procTopScript.
func withTopScriptMark(top *ContainerTopResponse) map[string]bool {
	pids := map[string]bool{}
	pidIdx, cmdIdx, _ := topColumnIndices(top.Titles)
	if pidIdx < 0 || cmdIdx < 0 {
		return pids
	}
	for _, p := range top.Processes {
		if len(p) > max(pidIdx, cmdIdx) && strings.Contains(p[cmdIdx], procTopScriptMark) {
			pids[strings.TrimSpace(p[pidIdx])] = true
		}
	}
	return pids
}

// withoutTopScript leaves out the processes with a PID of ours and their descendants.
func withoutTopScript(top *ContainerTopResponse, ours map[string]bool) *ContainerTopResponse {
	pidIdx, _, _ := topColumnIndices(top.Titles)
	ppidIdx := slices.IndexFunc(top.Titles, func(t string) bool { return strings.EqualFold(strings.TrimSpace(t), "PPID") })
	if len(ours) == 0 || pidIdx < 0 {
		return top
	}
	parent := map[string]string{}
	for _, p := range top.Processes {
		if ppidIdx >= 0 && len(p) > max(pidIdx, ppidIdx) {
			parent[strings.TrimSpace(p[pidIdx])] = strings.TrimSpace(p[ppidIdx])
		}
	}
	out := *top
	out.Processes = slices.DeleteFunc(slices.Clone(top.Processes), func(p []string) bool {
		if len(p) <= pidIdx {
			return false
		}
		pid := strings.TrimSpace(p[pidIdx])
		for range len(parent) + 1 { // ends also if the table goes round in a circle
			if ours[pid] {
				return true
			}
			if pid = parent[pid]; pid == "" {
				break
			}
		}
		return false
	})
	return &out
}

func userProcesses(top *ContainerTopResponse) []model.ProcessInfo {
	if top == nil {
		return nil
	}
	pidIdx, cmdIdx, stateIdx := topColumnIndices(top.Titles)
	if pidIdx < 0 || cmdIdx < 0 {
		return nil
	}
	need := pidIdx
	if cmdIdx > need {
		need = cmdIdx
	}
	var out []model.ProcessInfo
	for _, p := range top.Processes {
		if len(p) <= need {
			continue
		}
		pid := strings.TrimSpace(p[pidIdx])
		cmd := strings.TrimSpace(p[cmdIdx])
		state := ""
		if stateIdx >= 0 && stateIdx < len(p) {
			state = strings.TrimSpace(p[stateIdx])
		}
		pi := 0
		if n, err := strconv.Atoi(pid); err == nil {
			pi = n
		}
		if isSystemAnchorProc(pi, cmd) || isDefunctProc(state, cmd) {
			continue
		}
		out = append(out, model.ProcessInfo{PID: pi, State: state, Command: cmd, Running: true})
	}
	return out
}

func processesFromTop(top *ContainerTopResponse) []model.ProcessInfo {
	if top == nil {
		return nil
	}
	pidIdx, cmdIdx, stateIdx := topColumnIndices(top.Titles)
	if pidIdx < 0 || cmdIdx < 0 {
		return nil
	}
	need := pidIdx
	if cmdIdx > need {
		need = cmdIdx
	}
	var out []model.ProcessInfo
	for _, p := range top.Processes {
		if len(p) <= need {
			continue
		}
		pid := strings.TrimSpace(p[pidIdx])
		cmd := strings.TrimSpace(p[cmdIdx])
		state := ""
		if stateIdx >= 0 && stateIdx < len(p) {
			state = strings.TrimSpace(p[stateIdx])
		}
		defunct := isDefunctProc(state, cmd)
		if defunct && state == "" {
			state = "Z"
		}
		pi := 0
		if n, err := strconv.Atoi(pid); err == nil {
			pi = n
		}
		out = append(out, model.ProcessInfo{PID: pi, State: state, Command: cmd, Running: !defunct})
	}
	return out
}

// hasTmuxProcess reports whether any live process in procs has tmux as its
// executable basename (the first token of its command).
func hasTmuxProcess(procs []model.ProcessInfo) bool {
	for _, p := range procs {
		if isDefunctProc(p.State, p.Command) {
			continue
		}
		fields := strings.Fields(p.Command)
		if len(fields) == 0 {
			continue
		}
		if filepath.Base(fields[0]) == "tmux" {
			return true
		}
	}
	return false
}

// PublishPodStatus samples the Pod's live VM status and broadcasts it through
// the registered vmStatusCb so SSE pod_vm_status subscribers update at once.
func (m *SandboxManager) PublishPodStatus(ctx context.Context, pod model.Pod) (model.PodVMStatus, error) {
	st, err := m.PodStatus(ctx, pod)
	if err != nil {
		return st, err
	}
	m.fireVMStatus(st)
	return st, nil
}

// validatePath cleans p and requires it to stay inside one of roots.
func validatePath(p string, roots ...string) (string, error) {
	c := filepath.Clean(p)
	if !filepath.IsAbs(c) {
		return "", fmt.Errorf("sandbox: path must be absolute: %q", p)
	}
	for _, root := range roots {
		if pathWithin(c, root) {
			return c, nil
		}
	}
	return "", fmt.Errorf("sandbox: path %q escapes allowed roots", p)
}

func pathWithin(p, root string) bool {
	rp := filepath.Clean(root)
	if p == rp {
		return true
	}
	rel, err := filepath.Rel(rp, p)
	if err != nil {
		return false
	}
	return rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator))
}

func lineRange(content string, startLine, endLine int) string {
	if content == "" {
		return ""
	}
	lines := strings.Split(content, "\n")
	if len(lines) > 0 && lines[len(lines)-1] == "" {
		lines = lines[:len(lines)-1]
	}
	if len(lines) == 0 {
		return ""
	}
	start := startLine
	if start <= 0 {
		start = 1
	}
	end := endLine
	if end <= 0 {
		end = len(lines)
	}
	if start > len(lines) {
		return ""
	}
	if end > len(lines) {
		end = len(lines)
	}
	if start > end {
		return ""
	}
	var sb strings.Builder
	for i := start; i <= end; i++ {
		if i > start {
			sb.WriteByte('\n')
		}
		fmt.Fprintf(&sb, "%d: %s", i, lines[i-1])
	}
	return sb.String()
}

// ValidateBaseSandboxImage checks that raw is a plain OCI image reference fit
// to be a Pod's base sandbox image, and returns it trimmed.
func ValidateBaseSandboxImage(raw string) (string, error) {
	return validateBaseSandboxImage(raw)
}
