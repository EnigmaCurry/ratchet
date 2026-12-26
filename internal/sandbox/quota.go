package sandbox

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"log"
	"maps"
	"math"
	"os"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/EnigmaCurry/ratchet/internal/model"
)

// UserQuota describes the aggregate running-container ceilings enforced per
// tenant when booting new Pod sandboxes. Zero values mean unlimited.
type UserQuota struct {
	MaxRunningPods   int
	MaxTotalCPUs     float64
	MaxTotalMemoryMB int64
}

// runningPodUsage is a Pod's entry in runningPods: what it takes of its owner's
// quota. booting is set from the quota check of its start (reservePodQuota) until
// its container runs. seq tells one entry of a Pod from the next. containerID is ""
// while this process has not seen the container. podCaps is what the container really
// has, or gets.
type runningPodUsage struct {
	seq           uint64
	booting       bool
	pod           model.Pod
	ownerUserID   string
	containerName string
	containerID   string
	podCaps
	// unsettled is set while podCaps are only those reserved for a change that failed.
	unsettled bool
	// late are the changes of the container's caps that were given up.
	late []lateUpdate
	// had are the caps that the container had before one of those, or before the change that
	// left it unsettled: it can still get, or has got, others (putBackLocked).
	had *podCaps
	// waits is set while the container is still to get caps back, at a later occasion, and
	// warned once the log says so.
	waits, warned bool
	// copied are the limits that the container was started with if those stored could not be
	// read then: the caller's, which can be older (readLimitsAgainLocked).
	copied *podCaps
}

// lateUpdate is a change of a container's caps that was given up although the engine can
// still carry it out: an inspection that shows the old ones proves nothing until the engine
// is done with it. A cap of 0 is not changed.
type lateUpdate struct {
	*engineAnswer
	caps podCaps
}

// countedCaps are the caps with which u counts against the quota: the largest that its
// container has or can get by itself.
func (u runningPodUsage) countedCaps() podCaps {
	c := u.podCaps
	for _, l := range u.late {
		if l.caps.cpus > 0 {
			c.cpus = largerCap(c.cpus, l.caps.cpus)
		}
		if l.caps.memoryMB > 0 {
			c.memoryMB = largerCap(c.memoryMB, l.caps.memoryMB)
		}
	}
	return c
}

func (m *SandboxManager) addLateUpdate(pod model.Pod, l lateUpdate) {
	m.runningMu.Lock()
	defer m.runningMu.Unlock()
	u, ok := m.runningPods[podKey(pod)]
	if ok {
		u.late = append(slices.Clip(u.late), l)
		m.runningPods[podKey(pod)] = u
	}
	if !ok || m.stopping {
		l.cancel()
	}
}

// updateOpen reports whether the engine can still carry out a change of the caps of the
// Pod's container that was given up. Another one is not sent then: which of the two would
// win is open, and an engine that hangs would collect them.
func (m *SandboxManager) updateOpen(pod model.Pod) bool {
	m.runningMu.Lock()
	defer m.runningMu.Unlock()
	return slices.ContainsFunc(m.runningPods[podKey(pod)].late, func(l lateUpdate) bool { return !l.over() })
}

// forgetRunningPodLocked removes a Pod's entry, and ends the changes of its container's caps
// that are still open: the container is gone. Caller must hold m.runningMu.
func (m *SandboxManager) forgetRunningPodLocked(key string) {
	for _, l := range m.runningPods[key].late {
		l.cancel()
	}
	delete(m.runningPods, key)
}

// endLateUpdates ends the open changes of caps, and those given up from now on, because
// Ratchet stops.
func (m *SandboxManager) endLateUpdates() {
	m.runningMu.Lock()
	defer m.runningMu.Unlock()
	m.stopping = true
	for _, u := range m.runningPods {
		for _, l := range u.late {
			l.cancel()
		}
	}
}

// setHadLocked notes the caps that the Pod's container had before a change that is still
// open. An earlier one counts: had can be what that made of the container. Caller must hold
// m.runningMu.
func (m *SandboxManager) setHadLocked(key string, had podCaps) {
	if u, ok := m.runningPods[key]; ok && u.had == nil && (u.unsettled || len(u.late) > 0) {
		u.had = &had
		m.runningPods[key] = u
	}
}

// openUpdates are those of late that the engine can still carry out.
func openUpdates(late []lateUpdate) []lateUpdate {
	return slices.DeleteFunc(slices.Clone(late), func(l lateUpdate) bool { return l.over() })
}

// settleCapsLocked settles what is open about the caps of the Pod's container: a change of
// them that failed (settleChangeLocked), and a start without the stored limits
// (readLimitsAgainLocked). Caller must hold the Pod's ps.mu.
func (m *SandboxManager) settleCapsLocked(ctx context.Context, ps *podState, pod model.Pod) {
	m.settleChangeLocked(ctx, ps, pod)
	m.readLimitsAgainLocked(ctx, ps, pod)
}

// readLimitsAgainLocked is for a container that was started with the limits of its caller's
// copy of the Pod. Once the stored ones can be read it gets those, if they are others, as by
// a change of the Pod's limits. If they are over the quota or the engine refuses them, it
// goes on with what it has. Caller must hold ps.mu.
func (m *SandboxManager) readLimitsAgainLocked(ctx context.Context, ps *podState, pod model.Pod) {
	key := podKey(pod)
	m.runningMu.Lock()
	u := m.runningPods[key]
	m.runningMu.Unlock()
	if u.copied == nil || len(openUpdates(u.late)) > 0 {
		return
	}
	ctx, cancel := context.WithTimeout(context.WithValue(ctx, noSlotWaitKey{}, true), reapProbeTimeout)
	defer cancel()
	stored, known, err := m.storedLimits(ctx, pod)
	if err != nil || !known {
		return // the start logged it
	}
	started := *u.copied
	if (podCaps{stored.CPULimit, stored.MemoryLimitMB}) != started {
		// Whether the Pod had a limit before is whether the container was started with one.
		m.changeEntry(key, func(u *runningPodUsage) { u.pod.CPULimit, u.pod.MemoryLimitMB = started.cpus, started.memoryMB })
		err = m.applyPodLimitsLocked(ctx, ps, stored)
	}
	if err != nil {
		var refused *DockerError
		var tooMany *hostCPUsError
		if !errors.Is(err, model.ErrUserQuotaExceeded) && !errors.As(err, &refused) && !errors.As(err, &tooMany) {
			return // the next occasion
		}
		log.Printf("ratchet [WARN] Pod %q: give it its stored limits, which could not be read when it started: %v", key, err)
	}
	m.changeEntry(key, func(u *runningPodUsage) { u.copied = nil })
}

// changeEntry changes the entry of the Pod with this key, if there is one.
func (m *SandboxManager) changeEntry(key string, change func(u *runningPodUsage)) {
	m.runningMu.Lock()
	defer m.runningMu.Unlock()
	if u, ok := m.runningPods[key]; ok {
		change(&u)
		m.runningPods[key] = u
	}
}

// settleChangeLocked enters the Pod with the caps that its container has, if a change of them
// failed and the engine is now done with it. If the container has got the new ones, it gets
// those back that it should have (putBackLocked). Caller must hold the Pod's ps.mu.
func (m *SandboxManager) settleChangeLocked(ctx context.Context, ps *podState, pod model.Pod) {
	key := podKey(pod)
	m.runningMu.Lock()
	u := m.runningPods[key]
	m.runningMu.Unlock()
	// First which are over, then the inspection: it shows what those did.
	pending := openUpdates(u.late)
	if u.containerID == "" || (!u.unsettled && !u.waits && len(pending) == len(u.late)) {
		return
	}
	insp, err := m.docker.InspectContainer(ctx, u.containerID)
	if err != nil || !insp.State.Running {
		return // the start, the reaper or the quota check sees to one that is gone
	}
	if len(pending) == 0 && u.had != nil && m.putBackLocked(ctx, ps, pod, insp, *u.had) {
		return
	}
	m.runningMu.Lock()
	defer m.runningMu.Unlock()
	if now, ok := m.runningPods[key]; ok && now.seq == u.seq {
		now.podCaps, now.unsettled, now.late = containerCaps(insp), false, pending
		if len(pending) == 0 {
			now.waits = false
		}
		m.runningPods[key] = now
	}
}

// putBackLocked is for a container that has got other caps than it had, by a change that was
// given up and not stored. Where they differ from had, it gets the limit that is stored now
// or, if the Pod has none, what it had, as by a change of the Pod's limits. A cap that is to
// go altogether needs a new container: an idle one is removed for that, a busy one keeps it
// until it is idle. It reports false if there is nothing to do. If the outcome is open, or
// something else is in the way for now, it is tried again at the next occasion; not if the
// container cannot have the caps, for it is over the quota meanwhile or the engine refuses.
// Caller must hold ps.mu.
func (m *SandboxManager) putBackLocked(ctx context.Context, ps *podState, pod model.Pod, insp *ContainerInspect, had podCaps) bool {
	has := containerCaps(insp)
	if has == had {
		return false // the engine did not make the change, whatever is stored
	}
	ctx, cancel := context.WithTimeout(context.WithValue(ctx, noSlotWaitKey{}, true), reapProbeTimeout)
	defer cancel()
	entry := func(change func(u *runningPodUsage)) { m.changeEntry(podKey(pod), change) }
	warn := func(err error) {
		log.Printf("ratchet [WARN] Pod %q: put its limits back after a change that the engine carried out too late: %v", podKey(pod), err)
	}
	later := func(err error) bool {
		entry(func(u *runningPodUsage) {
			if !u.warned {
				warn(err)
			}
			u.pod, u.had, u.waits, u.warned = pod, &had, true, true
		})
		return true
	}

	stored, known, err := m.storedLimits(ctx, pod)
	if err != nil {
		return later(err)
	}
	if known {
		pod.CPULimit, pod.MemoryLimitMB = stored.CPULimit, stored.MemoryLimitMB
	}
	target := had
	if limits := m.limits(pod); known {
		target = podCaps{cpus: putBackTo(has.cpus, had.cpus, limits.cpus), memoryMB: putBackTo(has.memoryMB, had.memoryMB, limits.memoryMB)}
	}
	uncapCPUs, uncapMemory := target.cpus <= 0 && has.cpus > 0, target.memoryMB <= 0 && has.memoryMB > 0
	uncap := uncapCPUs || uncapMemory
	if uncap && m.idleLocked(ctx, ps, insp.ID) {
		if err := m.removeIdleLocked(ctx, ps, pod, insp.ID); err != nil {
			return later(err)
		}
		return true
	}
	if uncapCPUs {
		target.cpus = has.cpus
	}
	if uncapMemory {
		target.memoryMB = has.memoryMB
	}
	// settled enters the container as it is now: only a cap that is to go is left to do.
	settled := func(has podCaps) bool {
		entry(func(u *runningPodUsage) {
			rest := has
			if uncapCPUs {
				rest.cpus = 0
			}
			if uncapMemory {
				rest.memoryMB = 0
			}
			u.pod, u.podCaps, u.unsettled, u.late, u.had, u.waits = pod, has, false, openUpdates(u.late), &rest, uncap
			if uncap && !u.warned {
				warn(errors.New("it had none, which only a new container can have, so it keeps the late ones until it is idle"))
			}
			u.warned = uncap
		})
		return true
	}
	if target == has {
		return settled(has)
	}

	want := pod
	want.CPULimit, want.MemoryLimitMB = target.cpus, target.memoryMB
	caps, _, err := m.reserveLimits(ctx, want, has)
	if err != nil {
		var tooMany *hostCPUsError
		if !errors.Is(err, model.ErrUserQuotaExceeded) && !errors.As(err, &tooMany) {
			return later(err)
		}
		warn(err)
		return settled(has)
	}
	now, runs, err := m.updateCapsLocked(ctx, ps, pod, insp, caps)
	switch {
	case err == nil && !runs:
		return true // it starts with the right ones
	case errors.Is(err, errUpdateOpen):
		return later(err)
	case err != nil:
		warn(err)
		m.recountLocked(ctx, pod, insp, err)
		open := false
		entry(func(u *runningPodUsage) {
			now = u.podCaps
			if open = u.unsettled; open {
				u.had = &had
			}
		})
		if !open {
			settled(now)
		}
	default:
		settled(now)
	}
	m.fireVMStatus(m.buildRunningStatusLocked(ctx, ps, pod, insp.ID, insp.Config.Image, true))
	return true
}

// putBackTo is the cap that a container gets back which has has and had had, if limit is
// stored. 0 is none.
func putBackTo[T int64 | float64](has, had, limit T) T {
	if has == had || limit <= 0 {
		return had
	}
	return limit
}

// podCaps is the CPUs, in whole steps (cpuSteps), and the memory that a container may
// use at most. 0 is no cap.
type podCaps struct {
	cpus     float64
	memoryMB int64
}

// minQuotaMemoryMB is the least memory a Pod without a limit is started with when a quota
// leaves it no more. An engine takes 6 MiB (Docker), but the bootstrap, git or a package
// installation would then be killed for want of memory.
const minQuotaMemoryMB = 128

// localHost is what the host that Ratchet runs on has. It stands for the engine's host as
// long as the engine does not say what that has.
var localHost = podCaps{cpus: float64(runtime.NumCPU()), memoryMB: localMemoryMB("/proc/meminfo")}

// localMemoryMB reads the host's memory from a file like /proc/meminfo. If it cannot, it
// returns the most that a limit can be.
func localMemoryMB(path string) int64 {
	raw, _ := os.ReadFile(path)
	for line := range strings.Lines(string(raw)) {
		var kB int64
		if n, _ := fmt.Sscanf(line, "MemTotal: %d kB", &kB); n == 1 && kB >= 1024 {
			return min(kB/1024, model.MaxMemoryLimitMB)
		}
	}
	return model.MaxMemoryLimitMB
}

// engineHost is what the engine's host has: the most that a Pod gets of a quota, or of the
// operator's numbers, without a limit of its own. Docker refuses more CPUs. More memory
// would be of no use to the Pod, and would count as taken: a large quota would be used up
// by one Pod.
func (m *SandboxManager) engineHost(ctx context.Context) podCaps {
	m.RuntimeInfo(ctx)
	host := m.knownHost()
	m.warnAboveHost("CPUS", "CPUs", m.cfg.MaxPodCPUs, m.cfg.DefaultPodCPUs, host.cpus)
	m.warnAboveHost("MEMORY_MB", "MiB of memory", float64(m.cfg.MaxPodMemoryMB), float64(m.cfg.DefaultPodMemoryMB), float64(host.memoryMB))
	return host
}

// warnAboveHost logs once that the operator's maximum or default for a Pod is above what
// the engine's host has, and again only if that turns out to be another number.
func (m *SandboxManager) warnAboveHost(suffix, unit string, maximum, def, host float64) {
	for _, v := range []struct {
		name  string
		value float64
	}{{"RATCHET_POD_MAX_", maximum}, {"RATCHET_POD_DEFAULT_", def}} {
		if v.value <= host {
			continue
		}
		if _, warned := m.hostWarned.LoadOrStore(fmt.Sprint(v.name, suffix, host), true); !warned {
			log.Printf("ratchet [WARN] %s%s=%s is above the %s %s of the container host and counts as that; write 0 to set none",
				v.name, suffix, strconv.FormatFloat(v.value, 'f', -1, 64), strconv.FormatFloat(host, 'f', -1, 64), unit)
		}
	}
}

// knownHost is engineHost without asking the engine: what it said last, and what Ratchet's
// own host has only for what it never said. So a probe that fails lowers no cap.
func (m *SandboxManager) knownHost() podCaps {
	m.rtMu.Lock()
	defer m.rtMu.Unlock()
	host := m.rtHost
	if host.cpus <= 0 {
		host.cpus = localHost.cpus
	}
	if host.memoryMB <= 0 {
		host.memoryMB = localHost.memoryMB
	}
	return host
}

// checkHostCPUs returns a *hostCPUsError if the engine will refuse pod's container with these
// CPUs, as Docker does with more than its host has; Podman takes any number. What the engine
// said before can be old, so it is asked again. If it does not say what it is, or has, the
// container is left to it.
func (m *SandboxManager) checkHostCPUs(ctx context.Context, pod model.Pod, cpus float64) error {
	m.rtMu.Lock()
	host := m.rtHost.cpus
	m.rtMu.Unlock()
	if host <= 0 || cpus <= host {
		return nil
	}
	ctx, cancel := context.WithTimeout(ctx, runtimeProbeTimeout)
	defer cancel()
	if kind, err := m.docker.ProbeRuntimeKind(ctx); err != nil || kind != "docker" {
		return nil
	}
	info, err := m.docker.InspectRuntime(ctx)
	if err != nil || info.CPUs <= 0 {
		return nil
	}
	host = float64(info.CPUs)
	m.rtMu.Lock()
	m.rtHost.cpus = host
	m.rtMu.Unlock()
	if cpus <= host {
		return nil
	}
	return &hostCPUsError{cpus: max(cpus, pod.CPULimit), host: strconv.Itoa(info.CPUs)}
}

// limits are the limits of pod's own, or the operator's default for a Pod: what a quota
// must have room for. 0 is none. The operator's maximum is not one, see capAt.
func (m *SandboxManager) limits(pod model.Pod) podCaps {
	caps := m.effectiveCaps(pod)
	if pod.CPULimit <= 0 && m.cfg.DefaultPodCPUs <= 0 {
		caps.cpus = 0
	}
	if pod.MemoryLimitMB <= 0 && m.cfg.DefaultPodMemoryMB <= 0 {
		caps.memoryMB = 0
	}
	return caps
}

// effectiveCaps are the caps of pod's container if no quota leaves less.
func (m *SandboxManager) effectiveCaps(pod model.Pod) podCaps {
	return podCaps{cpus: m.effectiveCPULimit(pod), memoryMB: m.effectiveMemoryLimitMB(pod)}
}

// capAt is c, but not above most. 0 is no cap, and no bound.
func capAt[T int64 | float64](c, most T) T {
	if most > 0 && (c <= 0 || c > most) {
		return most
	}
	return c
}

// runningCaps are the caps pod's container has, or those it is to get at its next start
// if it does not run.
func (m *SandboxManager) runningCaps(pod model.Pod) podCaps {
	m.runningMu.Lock()
	defer m.runningMu.Unlock()
	if u, ok := m.runningPods[podKey(pod)]; ok {
		return u.podCaps
	}
	return m.effectiveCaps(pod)
}

// setQuotaCaps puts into st the caps of a running Pod that it has only because of its
// owner's quota: neither its settings nor the operator's set as little.
func (m *SandboxManager) setQuotaCaps(ctx context.Context, pod model.Pod, st *model.PodVMStatus) {
	caps, want, most := m.runningCaps(pod), m.limits(pod), m.effectiveCaps(pod)
	byCPUs := want.cpus <= 0 && caps.cpus > 0 && caps.cpus != most.cpus
	byMemory := want.memoryMB <= 0 && caps.memoryMB > 0 && caps.memoryMB != most.memoryMB
	if !byCPUs && !byMemory {
		return
	}
	q, err := m.effectiveUserQuota(ctx, quotaOwner(pod))
	if err != nil {
		q = UserQuota{MaxTotalCPUs: 1, MaxTotalMemoryMB: 1} // nothing else caps such a Pod
	}
	if byCPUs && q.MaxTotalCPUs > 0 {
		st.QuotaCPUCap = caps.cpus
	}
	if byMemory && q.MaxTotalMemoryMB > 0 {
		st.QuotaMemoryCapMB = caps.memoryMB
	}
}

// podContainerLabel has a Pod container's podResourceKey, by which it is known although
// someone gave it another name.
const podContainerLabel = "ratchet.pod-container"

// podResourceKey returns the globally unique Docker/Podman resource suffix for
// a Pod. When OwnerUserID is set alongside an ID, an 8-hex hash of pod.ID is
// appended so multiple tenants can use the same Pod slug (e.g. "webapp")
// without colliding on container, volume, or bridge network names.
func podResourceKey(pod model.Pod) string {
	slug := strings.TrimSpace(pod.Slug)
	if strings.TrimSpace(pod.OwnerUserID) != "" && strings.TrimSpace(pod.ID) != "" {
		sum := sha256.Sum256([]byte(pod.ID))
		return slug + "-" + hex.EncodeToString(sum[:4])
	}
	return slug
}

// PodVolumeName returns the Docker/Podman volume name for pod.
func PodVolumeName(pod model.Pod) string { return "ratchet-ws-" + podResourceKey(pod) }

// PodNetworkName returns the isolated Docker/Podman bridge network name for pod.
func PodNetworkName(pod model.Pod) string { return "ratchet-net-" + podResourceKey(pod) }

// PodContainerName returns the Docker/Podman container name for pod.
func PodContainerName(pod model.Pod) string { return "ratchet-pod-" + podResourceKey(pod) }

// PodFirewallContainerName returns the Docker/Podman network-namespace firewall
// sidecar container name for pod (used in standard and strict egress modes).
func PodFirewallContainerName(pod model.Pod) string { return "ratchet-fw-" + podResourceKey(pod) }

// PodCustomImageName returns the derived Docker/Podman image tag built for a
// Pod with ExtraPackages layered on top of its base sandbox image. The slug
// component is sanitized via sanitizeHostnameLabel ([a-z0-9] with single
// internal '-', max 63 chars, fallback "pod") and suffixed with an 8-hex
// SHA-256 digest of pod.ID (or podResourceKey(pod) when ID is unset) so every
// Pod produces a collision-free, valid lowercase OCI image tag (<= 95 chars).
func PodCustomImageName(pod model.Pod) string {
	label := sanitizeHostnameLabel(pod.Slug)
	if label == "" {
		label = "pod"
	}
	digestInput := strings.TrimSpace(pod.ID)
	if digestInput == "" {
		digestInput = podResourceKey(pod)
	}
	sum := sha256.Sum256([]byte(digestInput))
	return "ratchet-pod-img-" + label + "-" + hex.EncodeToString(sum[:4]) + ":latest"
}

// PodHostname returns a valid RFC 1123 container hostname label derived from
// pod.Slug, falling back to pod.DisplayName, pod.ID, and finally "pod".
func PodHostname(pod model.Pod) string {
	for _, candidate := range []string{pod.Slug, pod.DisplayName, pod.ID} {
		if h := sanitizeHostnameLabel(candidate); h != "" {
			return h
		}
	}
	return "pod"
}

func sanitizeHostnameLabel(s string) string {
	var b strings.Builder
	prevHyphen := false
	for _, r := range s {
		if r >= 'A' && r <= 'Z' {
			r += 'a' - 'A'
		}
		if (r >= 'a' && r <= 'z') || (r >= '0' && r <= '9') {
			b.WriteRune(r)
			prevHyphen = false
		} else if b.Len() > 0 && !prevHyphen {
			b.WriteByte('-')
			prevHyphen = true
		}
	}
	res := strings.Trim(b.String(), "-")
	if len(res) > 63 {
		res = strings.TrimRight(res[:63], "-")
	}
	return res
}

// SetUserQuotaLookup registers a callback returning per-user running-Pod, CPU,
// and memory ceilings (falling back to global daemon defaults when 0).
func (m *SandboxManager) SetUserQuotaLookup(fn func(ctx context.Context, userID string) (UserQuota, error)) {
	m.quotaMu.Lock()
	m.userQuotaLookup = fn
	m.quotaMu.Unlock()
}

// SetPodLister registers a callback that lists all Pods. With it, Pods that a
// previous Ratchet process left running count against the quotas from the start.
func (m *SandboxManager) SetPodLister(fn func(ctx context.Context) ([]model.Pod, error)) {
	m.runningMu.Lock()
	defer m.runningMu.Unlock()
	m.podLister = fn
	m.counting = make(chan struct{}, 1)
}

// SetPodLookup registers a callback that returns a Pod as it is stored. What a caller of
// the manager knows of a Pod can be older: a turn has it from its start.
func (m *SandboxManager) SetPodLookup(fn func(ctx context.Context, podID string) (model.Pod, error)) {
	m.quotaMu.Lock()
	defer m.quotaMu.Unlock()
	m.podLookup = fn
}

// storedLimits returns pod with the limits that are stored for it. ok is false if there is
// no SetPodLookup. The settings store new limits under ps.mu (ChangePodLimits), so for its
// holder they stay the same; an import stores the archive's before it takes ps.mu to apply them.
func (m *SandboxManager) storedLimits(ctx context.Context, pod model.Pod) (_ model.Pod, ok bool, err error) {
	m.quotaMu.RLock()
	fn := m.podLookup
	m.quotaMu.RUnlock()
	if fn == nil {
		return pod, false, nil
	}
	stored, err := fn(ctx, pod.ID)
	if err != nil {
		return pod, false, fmt.Errorf("read the Pod's stored limits: %w", err)
	}
	pod.CPULimit, pod.MemoryLimitMB = stored.CPULimit, stored.MemoryLimitMB
	return pod, true, nil
}

// countTimeout bounds one attempt of CountRunningPods.
const countTimeout = 30 * time.Second

// CountRunningPods enters the Pods whose containers already run in runningPods,
// once in the life of the manager. The first start with a quota to check waits for
// it, and fails if it does; the next one tries again. Containers are matched by
// podContainerLabel, or by the exact names of our Pods, so one from before the label
// counts too, less those labelled for another instance. Each counts with the limits it
// really has: one that runs without a cap, from before quotas capped such Pods, takes all
// of its owner's quota until it stops.
func (m *SandboxManager) CountRunningPods(ctx context.Context) error {
	m.runningMu.Lock()
	list, counting := m.podLister, m.counting
	m.runningMu.Unlock()
	if list == nil || m.counted.Load() {
		return nil
	}
	ctx, cancel := context.WithTimeout(ctx, countTimeout)
	defer cancel()
	select {
	case counting <- struct{}{}:
		defer func() { <-counting }()
	case <-ctx.Done():
		return ctx.Err()
	}
	if m.counted.Load() {
		return nil
	}
	pods, err := list(ctx)
	if err != nil {
		return err
	}
	containers, err := m.docker.ListRunningContainers(ctx)
	if err != nil {
		return err
	}
	running := map[string]string{} // ids by the name they have, or were made with
	for _, c := range containers {
		if m.foreignResource(kindPodContainer, c.ID, c.Labels) != nil {
			continue
		}
		for _, name := range c.Names {
			running[strings.TrimPrefix(name, "/")] = c.ID
		}
		if key := c.Labels[podContainerLabel]; key != "" && running["ratchet-pod-"+key] == "" {
			running["ratchet-pod-"+key] = c.ID // someone renamed it
		}
	}
	caps := m.inspectCaps(ctx, pods, running)
	if err := ctx.Err(); err != nil {
		return err
	}
	m.runningMu.Lock()
	defer m.runningMu.Unlock()
	for i, pod := range pods {
		// An entry already there is newer than the lists. One made from them for a
		// Pod that stopped since is pruned like any other (pruneStoppedPods).
		_, known := m.runningPods[podKey(pod)]
		if cid, runs := running[PodContainerName(pod)]; runs && !known {
			m.setRunningPodLocked(pod, false, caps[i])
			m.setRunningIDLocked(podKey(pod), cid)
		}
	}
	m.counted.Store(true)
	return nil
}

// inspectCaps returns the caps of the containers of pods, by the pods' indices. running has
// the containers' ids by name. One that the engine says nothing about counts as uncapped,
// until its Pod is used or looked at (adoptLocked).
func (m *SandboxManager) inspectCaps(ctx context.Context, pods []model.Pod, running map[string]string) []podCaps {
	caps := make([]podCaps, len(pods))
	var wg sync.WaitGroup
	slots := make(chan struct{}, 8)
	for i, pod := range pods {
		cid := running[PodContainerName(pod)]
		if cid == "" {
			continue
		}
		slots <- struct{}{}
		wg.Go(func() {
			defer func() { <-slots }()
			insp, err := m.docker.InspectContainer(ctx, cid)
			switch {
			case err == nil:
				caps[i] = containerCaps(insp)
			case !errors.Is(err, ErrNotFound) && ctx.Err() == nil:
				log.Printf("ratchet [WARN] Pod %q: read the limits of its container: %v", podKey(pod), err)
			}
		})
	}
	wg.Wait()
	return caps
}

// adoptRunningPods gives every Pod in runningPods a podState, so that the reaper's
// passes come to it (adoptLocked) although this process has not used it: a Pod that a
// previous one left running must not hold its place in the quota for ever. Until the
// running Pods were counted, it also has them counted, without waiting for that.
func (m *SandboxManager) adoptRunningPods(ctx context.Context, wg *sync.WaitGroup) {
	if !m.counted.Load() && m.recounting.CompareAndSwap(false, true) {
		wg.Go(func() {
			defer m.recounting.Store(false)
			if err := m.CountRunningPods(ctx); err != nil && ctx.Err() == nil {
				log.Printf("ratchet [WARN] count the running Pods: %v", err)
			}
		})
	}
	m.runningMu.Lock()
	keys := slices.Collect(maps.Keys(m.runningPods))
	m.runningMu.Unlock()
	for _, key := range keys {
		m.getPodState(key)
	}
}

// adoptLocked makes ps know the container of a Pod that counts against the
// quota but was not used, or looked at, since this process started, and settles the caps
// of one that is known. Caller must hold ps.mu.
func (m *SandboxManager) adoptLocked(ctx context.Context, ps *podState) {
	m.runningMu.Lock()
	u, ok := m.runningPods[ps.key]
	m.runningMu.Unlock()
	if !ok {
		return
	}
	if ps.containerID != "" {
		m.settleCapsLocked(ctx, ps, u.pod)
		return
	}
	insp, err := m.inspectPodContainer(ctx, u.pod)
	if errors.Is(err, ErrNotFound) && u.containerID != "" {
		insp, err = m.docker.InspectContainer(ctx, u.containerID) // someone renamed it
	}
	if err == nil {
		ps.seePod(u.pod)
		ps.containerID = insp.ID
		m.recordRunningContainer(ps.pod, insp)
	}
}

// effectiveUserQuota is the user's own quota, and the operator's default for what that
// leaves open. It is an error if the user's cannot be read: they might have less.
func (m *SandboxManager) effectiveUserQuota(ctx context.Context, userID string) (UserQuota, error) {
	q := UserQuota{
		MaxRunningPods:   m.cfg.DefaultUserMaxRunningPods,
		MaxTotalCPUs:     m.cfg.DefaultUserMaxCPUs,
		MaxTotalMemoryMB: m.cfg.DefaultUserMaxMemoryMB,
	}
	m.quotaMu.RLock()
	fn := m.userQuotaLookup
	m.quotaMu.RUnlock()
	if fn != nil && strings.TrimSpace(userID) != "" {
		uq, err := fn(ctx, userID)
		if err != nil {
			return UserQuota{}, fmt.Errorf("read the user's quota: %w", err)
		}
		if uq.MaxRunningPods > 0 {
			q.MaxRunningPods = uq.MaxRunningPods
		}
		if uq.MaxTotalCPUs > 0 {
			q.MaxTotalCPUs = uq.MaxTotalCPUs
		}
		if uq.MaxTotalMemoryMB > 0 {
			q.MaxTotalMemoryMB = uq.MaxTotalMemoryMB
		}
	}
	return q, nil
}

// quotaOwner is the user whose quota pod counts against, or "".
func quotaOwner(pod model.Pod) string {
	if owner := strings.TrimSpace(pod.OwnerUserID); owner != "" {
		return owner
	}
	return strings.TrimSpace(pod.CreatedBy)
}

// recordRunningContainer enters pod's running container with the limits it has, which need
// not be those now stored for the Pod.
func (m *SandboxManager) recordRunningContainer(pod model.Pod, insp *ContainerInspect) {
	m.recordRunningPod(pod, insp.ID, containerCaps(insp))
}

func (m *SandboxManager) recordRunningPod(pod model.Pod, cid string, caps podCaps) {
	m.runningMu.Lock()
	defer m.runningMu.Unlock()
	m.setRunningPodLocked(pod, false, caps)
	m.setRunningIDLocked(podKey(pod), cid)
}

// recordChangedPod is recordRunningPod after a change of pod's limits: what the container
// has now is what it goes back to, not what it had before. A cap that is still to go stays
// so, unless the Pod has a limit now.
func (m *SandboxManager) recordChangedPod(pod model.Pod, cid string, caps podCaps) {
	m.recordRunningPod(pod, cid, caps)
	m.runningMu.Lock()
	defer m.runningMu.Unlock()
	u, ok := m.runningPods[podKey(pod)]
	if !ok {
		return
	}
	if u.copied = nil; u.had == nil {
		m.runningPods[podKey(pod)] = u
		return
	}
	had, limits := caps, m.limits(pod)
	if u.waits && u.had.cpus <= 0 && limits.cpus <= 0 {
		had.cpus = 0
	}
	if u.waits && u.had.memoryMB <= 0 && limits.memoryMB <= 0 {
		had.memoryMB = 0
	}
	u.had, u.waits = &had, had != caps
	m.runningPods[podKey(pod)] = u
}

// setRunningIDLocked notes which container an entry is for, if there is one. Caller must
// hold m.runningMu.
func (m *SandboxManager) setRunningIDLocked(key, cid string) {
	if u, ok := m.runningPods[key]; ok {
		u.containerID = cid
		m.runningPods[key] = u
	}
}

// containerCaps returns the caps that a container has.
func containerCaps(insp *ContainerInspect) podCaps {
	var c podCaps
	if insp.HostConfig.NanoCPUs > 0 {
		c.cpus = wholeCPUSteps(float64(insp.HostConfig.NanoCPUs) / 1e9)
	}
	if insp.HostConfig.Memory > 0 {
		c.memoryMB = max(insp.HostConfig.Memory/(1024*1024), 1)
	}
	return c
}

// setRunningPodLocked replaces pod's entry, except what is known of its container (the id
// and the late updates), and returns its seq. Caller must hold m.runningMu.
func (m *SandboxManager) setRunningPodLocked(pod model.Pod, booting bool, caps podCaps) uint64 {
	if m.runningPods == nil {
		m.runningPods = map[string]runningPodUsage{}
	}
	m.runningSeq++
	old := m.runningPods[podKey(pod)]
	if len(old.late) == 0 && !old.waits {
		old.had, old.warned = nil, false
	}
	m.runningPods[podKey(pod)] = runningPodUsage{
		seq:           m.runningSeq,
		booting:       booting,
		pod:           pod,
		ownerUserID:   quotaOwner(pod),
		containerName: PodContainerName(pod),
		containerID:   old.containerID,
		podCaps:       caps,
		late:          old.late,
		had:           old.had,
		waits:         old.waits,
		warned:        old.warned,
		copied:        old.copied,
	}
	return m.runningSeq
}

// dropRunningPod removes the entry of the Pod with this key, unless it is no longer
// the one with seq.
func (m *SandboxManager) dropRunningPod(key string, seq uint64) {
	m.runningMu.Lock()
	defer m.runningMu.Unlock()
	if m.runningPods[key].seq == seq {
		m.forgetRunningPodLocked(key)
	}
}

// dropContainerLocked removes the Pod's containers (removePodContainersLocked) and
// then forgets the Pod container: its id, and the Pod's place in the quota. As long as
// one that has the Pod's name or an id known to be the Pod's can still run, because the
// engine failed, nothing is forgotten; the error says so. Another instance's container is
// not the Pod's. Caller must hold ps.mu.
func (m *SandboxManager) dropContainerLocked(ctx context.Context, ps *podState, pod model.Pod, ids ...string) error {
	ctx, cancel := removalContext(ctx)
	defer cancel()
	rerr := m.removePodContainersLocked(ctx, ps, pod, ids...)
	if rerr != nil {
		// Podman can answer the removal of a container that is gone with an error
		// (see ResetPodVM). An engine that cannot say so in time has it still.
		for _, id := range m.podContainerIDs(ps, pod, ids...) {
			if !m.containerStopped(ctx, id) {
				ps.containerID = id
				return fmt.Errorf("remove container: %w", rerr)
			}
		}
		if !m.containerStopped(ctx, PodContainerName(pod)) {
			return fmt.Errorf("remove container: %w", rerr)
		}
		// What was left because the engine did not say whose it is can be ours, and there.
		if !errors.Is(rerr, ErrForeignInstance) && (!errors.Is(rerr, errOwnerUnknown) || m.containersGone(ctx, pod, nil)) {
			rerr = nil
		}
	}
	ps.containerID = ""
	m.clearRunningPod(pod)
	return rerr
}

// containersGone reports whether the engine knows no container any more that has pod's
// name or one of these ids, and no crypt helper of the Pod's; another instance's does not
// count.
func (m *SandboxManager) containersGone(ctx context.Context, pod model.Pod, ids []string) bool {
	for _, target := range append(ids, PodContainerName(pod)) {
		insp, err := m.docker.InspectContainer(ctx, target)
		if !errors.Is(err, ErrNotFound) && (err != nil || m.foreignResource(kindPodContainer, target, insp.Config.Labels) == nil) {
			return false
		}
	}
	helper := PodCryptHelperName(pod)
	insp, err := m.docker.InspectContainer(ctx, helper)
	return errors.Is(err, ErrNotFound) || err == nil && m.foreignResource(kindCryptHelper, helper, insp.Config.Labels) != nil
}

// clearRunningPod gives back pod's place in its owner's quota. Call it only for a
// container known not to run.
func (m *SandboxManager) clearRunningPod(pod model.Pod) {
	m.runningMu.Lock()
	m.forgetRunningPodLocked(podKey(pod))
	m.runningMu.Unlock()
}

// reservePodQuota checks that pod fits into its owner's quota next to their other
// Pods, running or on the way to it, and takes its place there at once, so of
// several started together no more pass than the quota allows. It returns the caps to
// start the container with: the Pod's limits or, where it has none and its owner has a
// quota, what the others leave of that, up to the operator's maximum. recordRunningPod makes the place permanent once
// the container runs. Call release when the start is over: it gives the place back if
// that did not happen. runningMu is held only to look at the entries, never while waiting
// for the engine or another lock.
func (m *SandboxManager) reservePodQuota(ctx context.Context, pod model.Pod) (caps podCaps, release func(), err error) {
	host := m.engineHost(ctx)
	if err := m.checkLimits(pod); err != nil {
		return podCaps{}, nil, err
	}
	caps = m.limits(pod)
	if err := m.checkHostCPUs(ctx, pod, caps.cpus); err != nil {
		return podCaps{}, nil, err
	}
	most := m.effectiveCaps(pod)
	owner := quotaOwner(pod)
	if owner == "" {
		return most, func() {}, nil
	}
	selfKey := podKey(pod)
	q, err := m.quotaToCheck(ctx, owner, selfKey)
	if err != nil {
		return podCaps{}, nil, err
	}

	m.runningMu.Lock()
	defer m.runningMu.Unlock()
	used := m.usedByOthersLocked(owner, selfKey)
	if q.MaxRunningPods > 0 && used.pods >= q.MaxRunningPods {
		return podCaps{}, nil, fmt.Errorf("%w: max running pods (%d/%d) reached; wait for an idle Pod to stop or increase user quota",
			model.ErrUserQuotaExceeded, used.pods, q.MaxRunningPods)
	}
	if caps.cpus > 0 {
		err = q.checkCPUs(used, caps.cpus)
	} else if q.MaxTotalCPUs > 0 {
		caps.cpus, err = q.remainingCPUs(used, host.cpus)
	}
	if err != nil {
		return podCaps{}, nil, err
	}
	if caps.memoryMB > 0 {
		err = q.checkMemory(used, caps.memoryMB)
	} else if q.MaxTotalMemoryMB > 0 {
		caps.memoryMB, err = q.remainingMemoryMB(used, host.memoryMB)
	}
	if err != nil {
		return podCaps{}, nil, err
	}
	caps = podCaps{cpus: capAt(caps.cpus, most.cpus), memoryMB: capAt(caps.memoryMB, most.memoryMB)}
	seq := m.setRunningPodLocked(pod, true, caps)
	return caps, func() { m.dropRunningPod(selfKey, seq) }, nil
}

// checkLimits refuses a Pod whose limits are out of range: as numbers for the engine or
// the quota they could overflow and be none at all. The API and an import accept none
// such, so they are from an older version, or the operator's.
func (m *SandboxManager) checkLimits(pod model.Pod) error {
	err := model.CheckPodLimits(min(pod.CPULimit, 0), min(pod.MemoryLimitMB, 0))
	if err == nil {
		limits := m.limits(pod)
		err = model.CheckPodLimits(limits.cpus, limits.memoryMB)
	}
	if err != nil {
		return fmt.Errorf("the limits of this Pod are not valid, set others in its settings: %w", err)
	}
	return nil
}

// quotaToCheck returns owner's quota. If it limits anything, runningPods is made to
// say what runs: all of it, and of owner's Pods other than selfKey no stopped one.
func (m *SandboxManager) quotaToCheck(ctx context.Context, owner, selfKey string) (UserQuota, error) {
	q, err := m.effectiveUserQuota(ctx, owner)
	if err != nil {
		return q, err
	}
	if q.MaxRunningPods > 0 || q.MaxTotalCPUs > 0 || q.MaxTotalMemoryMB > 0 {
		if err := m.CountRunningPods(ctx); err != nil {
			return q, fmt.Errorf("count the running Pods for the quota: %w", err)
		}
		m.pruneStoppedPods(ctx, owner, selfKey)
	}
	return q, nil
}

// quotaUse is what an owner's Pods take of a quota.
type quotaUse struct {
	owner       string
	pods        int
	cpu, memory resourceUse
	podCaps
}

// resourceUse says who uses a resource. One that runs without a cap takes all of a quota,
// for it can use as much; noCap names such a Pod, and most the one that has the most of it.
// mostOpen is whether that one has no limit of its own.
type resourceUse struct {
	noCap, most string
	mostOpen    bool
}

// usedByOthersLocked sums up owner's entries except selfKey. Caller must hold
// m.runningMu.
func (m *SandboxManager) usedByOthersLocked(owner, selfKey string) quotaUse {
	sum := quotaUse{owner: owner}
	var most podCaps
	for k, u := range m.runningPods {
		if k == selfKey || u.ownerUserID != owner {
			continue
		}
		u.podCaps = u.countedCaps()
		sum.pods++
		sum.cpus += u.cpus
		sum.memoryMB += min(u.memoryMB, math.MaxInt64-sum.memoryMB)
		limits := m.limits(u.pod)
		if u.cpus <= 0 {
			sum.cpu.noCap = u.pod.Slug
		} else if u.cpus > most.cpus {
			most.cpus, sum.cpu.most, sum.cpu.mostOpen = u.cpus, u.pod.Slug, limits.cpus <= 0
		}
		if u.memoryMB <= 0 {
			sum.memory.noCap = u.pod.Slug
		} else if u.memoryMB > most.memoryMB {
			most.memoryMB, sum.memory.most, sum.memory.mostOpen = u.memoryMB, u.pod.Slug, limits.memoryMB <= 0
		}
	}
	return sum
}

func (r resourceUse) uncappedError(owner, what string) error {
	return &model.UserQuotaError{OwnerUserID: owner, OtherPod: r.noCap,
		Reason: fmt.Sprintf("%s runs without a %s limit, so it counts as all of the aggregate %s quota", model.OtherPodMark, what, what),
		Advice: "restart it, or set a limit for it, first",
	}
}

// fullError is for a Pod for which the others leave too little. alone is the advice if
// there are no others.
func (r resourceUse) fullError(owner, reason, alone string) error {
	advice := alone
	if r.most != "" {
		advice = "stop " + model.OtherPodMark + " or give it a lower limit"
		if r.mostOpen {
			advice = "stop " + model.OtherPodMark + " or give it a limit"
		}
	}
	return &model.UserQuotaError{OwnerUserID: owner, OtherPod: r.most, Reason: reason, Advice: advice}
}

func (q UserQuota) checkCPUs(used quotaUse, pod float64) error {
	switch {
	case q.MaxTotalCPUs <= 0:
		return nil
	case used.cpu.noCap != "":
		return used.cpu.uncappedError(used.owner, "CPU")
	case cpuSteps(used.cpus+pod) > cpuSteps(q.MaxTotalCPUs):
		return used.cpu.fullError(used.owner, fmt.Sprintf("aggregate CPU quota exceeded (%.2f + %.2f > %.2f cores)",
			used.cpus, pod, q.MaxTotalCPUs), "set a lower limit")
	}
	return nil
}

func (q UserQuota) checkMemory(used quotaUse, podMB int64) error {
	switch {
	case q.MaxTotalMemoryMB <= 0:
		return nil
	case used.memory.noCap != "":
		return used.memory.uncappedError(used.owner, "memory")
	case podMB > q.MaxTotalMemoryMB-used.memoryMB:
		return used.memory.fullError(used.owner, fmt.Sprintf("aggregate memory quota exceeded (%d + %d > %d MiB)",
			used.memoryMB, podMB, q.MaxTotalMemoryMB), "set a lower limit")
	}
	return nil
}

// remainingCPUs is the cap for a Pod without a CPU limit: what used leaves of the quota,
// which must be one, but not more than most. It fails if that is less than an engine
// accepts.
func (q UserQuota) remainingCPUs(used quotaUse, most float64) (float64, error) {
	if used.cpu.noCap != "" {
		return 0, used.cpu.uncappedError(used.owner, "CPU")
	}
	left := cpuSteps(min(q.MaxTotalCPUs-used.cpus, most, model.MaxCPULimit))
	if left < leastCPUSteps {
		return 0, used.cpu.fullError(used.owner, fmt.Sprintf("nothing is left of the aggregate CPU quota for a Pod without a CPU limit (%.2f of %.2f cores in use)",
			used.cpus, q.MaxTotalCPUs), "an admin must raise the quota")
	}
	return left / 1e5, nil
}

// remainingMemoryMB is remainingCPUs for the memory. The host, too, must have the least
// that a Pod needs.
func (q UserQuota) remainingMemoryMB(used quotaUse, most int64) (int64, error) {
	if used.memory.noCap != "" {
		return 0, used.memory.uncappedError(used.owner, "memory")
	}
	left := q.MaxTotalMemoryMB - used.memoryMB
	if left < minQuotaMemoryMB {
		return 0, used.memory.fullError(used.owner, fmt.Sprintf("too little is left of the aggregate memory quota for a Pod without a memory limit (%d of %d MiB in use, it needs %d)",
			used.memoryMB, q.MaxTotalMemoryMB, minQuotaMemoryMB), "set a memory limit, or have an admin raise the quota")
	}
	if most < minQuotaMemoryMB {
		return 0, &model.UserQuotaError{OwnerUserID: used.owner,
			Reason: fmt.Sprintf("the container host has too little memory for a Pod without a memory limit (%d MiB, it needs %d)", most, minQuotaMemoryMB),
			Advice: "set a memory limit"}
	}
	return min(left, most, model.MaxMemoryLimitMB), nil // more can overflow as a number of bytes
}

// capChange is what a change of a running Pod's settings does to one of its caps.
type capChange int

const (
	capSet    capChange = iota // to a limit that takes nothing more of the quota
	capRaise                   // to a higher limit
	capFirst                   // to a limit, from no cap at all, which counts as all of a quota
	capRemain                  // the limit was cleared: to what the quota leaves
	capKeep                    // there was no limit before either: the cap does not change
)

// capChangeOf returns how a cap changes from cur to want, 0 being none. wasOpen is whether
// the Pod had no limit before.
func capChangeOf[T int64 | float64](cur, want T, wasOpen bool) capChange {
	switch {
	case want > 0 && cur > 0 && want > cur:
		return capRaise
	case want > 0 && cur <= 0:
		return capFirst
	case want > 0:
		return capSet
	case wasOpen:
		return capKeep
	}
	return capRemain
}

// reserveLimits is reservePodQuota for a Pod that runs with the caps cur and is to get its
// own limits. It returns the caps for the container. Only what takes more is checked, so
// lowering one is never refused, not even to a value that is still over a quota that became
// smaller. The first one of a container without a cap is refused only if it is above the
// whole quota: two such containers would else keep each other from getting one. A limit that
// is cleared becomes, if there is a quota, a cap of cur and what is
// left; one that was not there before leaves the cap as it is, so it does not grow by
// itself. Neither is above the operator's maximum. The place taken is the larger of old and
// new until the caller records what the container then has. before is the Pod as it was
// counted or, if it was not, with what its container has, for a change that is not made.
// Caller must hold the Pod's ps.mu.
func (m *SandboxManager) reserveLimits(ctx context.Context, pod model.Pod, cur podCaps) (caps podCaps, before model.Pod, err error) {
	host := m.engineHost(ctx)
	if err := m.checkLimits(pod); err != nil {
		return podCaps{}, pod, err
	}
	owner, selfKey := quotaOwner(pod), podKey(pod)
	want := m.limits(pod)
	if want.cpus != cur.cpus {
		if err := m.checkHostCPUs(ctx, pod, want.cpus); err != nil {
			return podCaps{}, pod, err
		}
	}
	changes := func() (cpus, mem capChange, known bool) {
		m.runningMu.Lock()
		defer m.runningMu.Unlock()
		before := podCaps{}
		u, known := m.runningPods[selfKey]
		if known {
			before = m.limits(u.pod)
		}
		return capChangeOf(cur.cpus, want.cpus, before.cpus <= 0), capChangeOf(cur.memoryMB, want.memoryMB, before.memoryMB <= 0), known
	}
	cpus, mem, known := changes()
	var q UserQuota
	takesMore := func(c capChange) bool { return c == capRaise || c == capRemain }
	if owner != "" {
		if takesMore(cpus) || takesMore(mem) || (!known && (want.cpus <= 0 || want.memoryMB <= 0)) {
			if q, err = m.quotaToCheck(ctx, owner, selfKey); err != nil {
				return podCaps{}, pod, err
			}
			cpus, mem, _ = changes() // the count can have found the Pod
		} else if cpus != capSet || mem != capSet {
			if q, err = m.effectiveUserQuota(ctx, owner); err != nil {
				return podCaps{}, pod, err
			}
		}
	}

	m.runningMu.Lock()
	defer m.runningMu.Unlock()
	used := m.usedByOthersLocked(owner, selfKey)
	caps = want
	switch {
	case cpus == capRaise:
		err = q.checkCPUs(used, want.cpus)
	case cpus == capFirst:
		err = q.checkCPUs(quotaUse{owner: owner}, want.cpus)
	case q.MaxTotalCPUs > 0 && cpus == capRemain:
		left, _ := q.remainingCPUs(used, host.cpus)
		caps.cpus = max(cur.cpus, left)
	case q.MaxTotalCPUs > 0 && cpus == capKeep:
		caps.cpus = cur.cpus
	}
	switch {
	case err != nil:
	case mem == capRaise:
		err = q.checkMemory(used, want.memoryMB)
	case mem == capFirst:
		err = q.checkMemory(quotaUse{owner: owner}, want.memoryMB)
	case q.MaxTotalMemoryMB > 0 && mem == capRemain:
		left, _ := q.remainingMemoryMB(used, host.memoryMB)
		caps.memoryMB = max(cur.memoryMB, left)
	case q.MaxTotalMemoryMB > 0 && mem == capKeep:
		caps.memoryMB = cur.memoryMB
	}
	most := m.effectiveCaps(pod)
	caps = podCaps{cpus: capAt(caps.cpus, most.cpus), memoryMB: capAt(caps.memoryMB, most.memoryMB)}
	if err != nil {
		var full *model.UserQuotaError
		if errors.As(err, &full) {
			full.Reason += "; this Pod is running, so its limits were not changed"
		}
		return podCaps{}, pod, err
	}
	before = pod
	before.CPULimit, before.MemoryLimitMB = cur.cpus, cur.memoryMB
	if u, ok := m.runningPods[selfKey]; ok {
		before = u.pod
	}
	m.setRunningPodLocked(pod, false, podCaps{cpus: largerCap(cur.cpus, caps.cpus), memoryMB: largerCap(cur.memoryMB, caps.memoryMB)})
	return caps, before, nil
}

// largerCap is the larger of two caps, of which 0, no cap, is the largest.
func largerCap[T int64 | float64](a, b T) T {
	if a <= 0 || b <= 0 {
		return 0
	}
	return max(a, b)
}

// pruneStoppedPods drops the entries of owner's Pods, except selfKey, whose
// container is gone or stopped for good (containerStopped), so a crashed one does not
// count against the quota for ever. One the engine says nothing about counts as
// running, and so does one that runs under its id but no longer has the Pod's name.
func (m *SandboxManager) pruneStoppedPods(ctx context.Context, owner, selfKey string) {
	m.runningMu.Lock()
	others := map[string]runningPodUsage{}
	for k, u := range m.runningPods {
		if k != selfKey && u.ownerUserID == owner && !u.booting {
			others[k] = u
		}
	}
	m.runningMu.Unlock()
	ctx, cancel := context.WithTimeout(ctx, queryTimeout)
	defer cancel()
	for k, u := range others {
		if m.containerStopped(ctx, u.containerName) && (u.containerID == "" || m.containerStopped(ctx, u.containerID)) {
			m.dropRunningPod(k, u.seq)
		}
	}
}

// containerStopped reports whether the container with this name or id is gone, is
// another instance's and so no Pod's of ours, or does not run and will not by itself: not
// while the engine has yet to answer a start of it that was given up. An engine that
// cannot be asked says none of it.
func (m *SandboxManager) containerStopped(ctx context.Context, name string) bool {
	for range 2 {
		insp, err := m.docker.InspectContainer(ctx, name)
		if errors.Is(err, ErrNotFound) || (err == nil && m.foreignResource(kindPodContainer, name, insp.Config.Labels) != nil) {
			return true
		}
		if err != nil || insp.State.Running || len(m.docker.lateCreates(insp.ID)) > 0 {
			return false
		}
		// Once more: a start answered since the inspection can have run it.
	}
	return true
}

// cpuSteps is the number of whole steps in cpus. A step is what Podman keeps CPU limits
// to (see CPUUpdateFor). All CPU figures are made of whole ones, so a change is either
// none or one that is checked, and what is counted is what the container gets.
func cpuSteps(cpus float64) float64 {
	return math.Floor(cpus*1e5 + 1e-6) // 0.29 * 1e5 is a little less than 29000
}

// leastCPUSteps is the smallest CPU limit an engine accepts, 0.01 CPUs.
const leastCPUSteps = 1000

// wholeCPUSteps rounds cpus down to whole steps, but not below the least that an engine
// accepts.
func wholeCPUSteps(cpus float64) float64 {
	return max(cpuSteps(cpus), leastCPUSteps) / 1e5
}
