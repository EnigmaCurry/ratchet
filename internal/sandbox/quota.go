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
	"slices"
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
// while this process has not seen the container.
type runningPodUsage struct {
	seq           uint64
	booting       bool
	pod           model.Pod
	ownerUserID   string
	containerName string
	containerID   string
	cpus          float64
	memoryMB      int64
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

// countTimeout bounds one attempt of CountRunningPods.
const countTimeout = 30 * time.Second

// CountRunningPods enters the Pods whose containers already run in runningPods,
// once in the life of the manager. The first start with a quota to check waits for
// it, and fails if it does; the next one tries again. Containers are matched by
// podContainerLabel, or by the exact names of our Pods, so one from before the label
// counts too, less those labelled for another instance.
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
	m.runningMu.Lock()
	defer m.runningMu.Unlock()
	for _, pod := range pods {
		// An entry already there is newer than the lists. One made from them for a
		// Pod that stopped since is pruned like any other (pruneStoppedPods).
		_, known := m.runningPods[podKey(pod)]
		if cid, runs := running[PodContainerName(pod)]; runs && !known {
			m.setRunningPodLocked(pod, false)
			m.setRunningIDLocked(podKey(pod), cid)
		}
	}
	m.counted.Store(true)
	return nil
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
// quota but was not used, or looked at, since this process started. Caller must hold
// ps.mu.
func (m *SandboxManager) adoptLocked(ctx context.Context, ps *podState) {
	m.runningMu.Lock()
	u, ok := m.runningPods[ps.key]
	m.runningMu.Unlock()
	if !ok || ps.containerID != "" {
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

func (m *SandboxManager) effectiveUserQuota(ctx context.Context, userID string) UserQuota {
	q := UserQuota{
		MaxRunningPods:   m.cfg.DefaultUserMaxRunningPods,
		MaxTotalCPUs:     m.cfg.DefaultUserMaxCPUs,
		MaxTotalMemoryMB: m.cfg.DefaultUserMaxMemoryMB,
	}
	m.quotaMu.RLock()
	fn := m.userQuotaLookup
	m.quotaMu.RUnlock()
	if fn != nil && strings.TrimSpace(userID) != "" {
		if uq, err := fn(ctx, userID); err == nil {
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
	}
	return q
}

// quotaOwner is the user whose quota pod counts against, or "".
func quotaOwner(pod model.Pod) string {
	if owner := strings.TrimSpace(pod.OwnerUserID); owner != "" {
		return owner
	}
	return strings.TrimSpace(pod.CreatedBy)
}

func (m *SandboxManager) recordRunningPod(pod model.Pod, cid string) {
	m.recordRunningUsage(pod, cid, m.effectiveCPULimit(pod), m.effectiveMemoryLimitMB(pod))
}

// recordRunningContainer is recordRunningPod for a container that was there already:
// it counts with the limits it has, which need not be those now stored for the Pod.
func (m *SandboxManager) recordRunningContainer(pod model.Pod, insp *ContainerInspect) {
	cpus, memMB := m.containerLimits(pod, insp)
	m.recordRunningUsage(pod, insp.ID, cpus, memMB)
}

func (m *SandboxManager) recordRunningUsage(pod model.Pod, cid string, cpus float64, memMB int64) {
	m.runningMu.Lock()
	defer m.runningMu.Unlock()
	m.setRunningPodLocked(pod, false)
	m.setRunningUsageLocked(podKey(pod), cpus, memMB)
	m.setRunningIDLocked(podKey(pod), cid)
}

// setRunningIDLocked notes which container an entry is for, if there is one. Caller must
// hold m.runningMu.
func (m *SandboxManager) setRunningIDLocked(key, cid string) {
	if u, ok := m.runningPods[key]; ok {
		u.containerID = cid
		m.runningPods[key] = u
	}
}

// setRunningUsageLocked changes the figures of an entry, if there is one. Caller must
// hold m.runningMu.
func (m *SandboxManager) setRunningUsageLocked(key string, cpus float64, memMB int64) {
	if u, ok := m.runningPods[key]; ok {
		u.cpus, u.memoryMB = cpus, memMB
		m.runningPods[key] = u
	}
}

// containerLimits returns the CPU and memory limits of pod's container, the CPUs in
// whole steps (cpuSteps). Of one that has none it returns the Pod's.
func (m *SandboxManager) containerLimits(pod model.Pod, insp *ContainerInspect) (cpus float64, memMB int64) {
	cpus, memMB = m.effectiveCPULimit(pod), m.effectiveMemoryLimitMB(pod)
	if insp.HostConfig.NanoCPUs > 0 {
		cpus = wholeCPUSteps(float64(insp.HostConfig.NanoCPUs) / 1e9)
	}
	if insp.HostConfig.Memory > 0 {
		memMB = insp.HostConfig.Memory / (1024 * 1024)
	}
	return cpus, memMB
}

// setRunningPodLocked replaces pod's entry, except the container's id, and returns its
// seq. Caller must hold m.runningMu.
func (m *SandboxManager) setRunningPodLocked(pod model.Pod, booting bool) uint64 {
	if m.runningPods == nil {
		m.runningPods = map[string]runningPodUsage{}
	}
	m.runningSeq++
	m.runningPods[podKey(pod)] = runningPodUsage{
		seq:           m.runningSeq,
		booting:       booting,
		pod:           pod,
		ownerUserID:   quotaOwner(pod),
		containerName: PodContainerName(pod),
		containerID:   m.runningPods[podKey(pod)].containerID,
		cpus:          m.effectiveCPULimit(pod),
		memoryMB:      m.effectiveMemoryLimitMB(pod),
	}
	return m.runningSeq
}

// dropRunningPod removes the entry of the Pod with this key, unless it is no longer
// the one with seq.
func (m *SandboxManager) dropRunningPod(key string, seq uint64) {
	m.runningMu.Lock()
	defer m.runningMu.Unlock()
	if m.runningPods[key].seq == seq {
		delete(m.runningPods, key)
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
		if !errors.Is(rerr, ErrForeignInstance) {
			rerr = nil
		}
	}
	ps.containerID = ""
	m.clearRunningPod(pod)
	return rerr
}

// containersGone reports whether the engine knows no container any more that has pod's
// name or one of these ids.
func (m *SandboxManager) containersGone(ctx context.Context, pod model.Pod, ids []string) bool {
	for _, target := range append(ids, PodContainerName(pod)) {
		if _, err := m.docker.InspectContainer(ctx, target); !errors.Is(err, ErrNotFound) {
			return false
		}
	}
	return true
}

// clearRunningPod gives back pod's place in its owner's quota. Call it only for a
// container known not to run.
func (m *SandboxManager) clearRunningPod(pod model.Pod) {
	m.runningMu.Lock()
	delete(m.runningPods, podKey(pod))
	m.runningMu.Unlock()
}

// reservePodQuota checks that pod fits into its owner's quota next to their other
// Pods, running or on the way to it, and takes its place there at once, so of
// several started together no more pass than the quota allows. recordRunningPod
// makes the place permanent once the container runs. Call release when the start is
// over: it gives the place back if that did not happen. runningMu is held only to
// look at the entries, never while waiting for the engine or another lock.
func (m *SandboxManager) reservePodQuota(ctx context.Context, pod model.Pod) (release func(), err error) {
	if err := m.checkLimits(pod); err != nil {
		return nil, err
	}
	owner := quotaOwner(pod)
	if owner == "" {
		return func() {}, nil
	}
	selfKey := podKey(pod)
	q, err := m.quotaToCheck(ctx, owner, selfKey)
	if err != nil {
		return nil, err
	}

	m.runningMu.Lock()
	defer m.runningMu.Unlock()
	runningCount, usedCPUs, usedMemMB := m.usedByOthersLocked(owner, selfKey)
	if q.MaxRunningPods > 0 && runningCount >= q.MaxRunningPods {
		return nil, fmt.Errorf("%w: max running pods (%d/%d) reached; wait for an idle Pod to stop or increase user quota",
			model.ErrUserQuotaExceeded, runningCount, q.MaxRunningPods)
	}
	if err := q.checkCPUs(usedCPUs, m.effectiveCPULimit(pod)); err != nil {
		return nil, err
	}
	if err := q.checkMemory(usedMemMB, m.effectiveMemoryLimitMB(pod)); err != nil {
		return nil, err
	}
	seq := m.setRunningPodLocked(pod, true)
	return func() { m.dropRunningPod(selfKey, seq) }, nil
}

// checkLimits refuses a Pod whose limits are out of range: as numbers for the engine or
// the quota they could overflow and be none at all. The API and an import accept none
// such, so they are from an older version, or the operator's.
func (m *SandboxManager) checkLimits(pod model.Pod) error {
	err := model.CheckPodLimits(min(pod.CPULimit, 0), min(pod.MemoryLimitMB, 0))
	if err == nil {
		err = model.CheckPodLimits(m.effectiveCPULimit(pod), m.effectiveMemoryLimitMB(pod))
	}
	if err != nil {
		return fmt.Errorf("the limits of this Pod are not valid, set others in its settings: %w", err)
	}
	return nil
}

// quotaToCheck returns owner's quota. If it limits anything, runningPods is made to
// say what runs: all of it, and of owner's Pods other than selfKey no stopped one.
func (m *SandboxManager) quotaToCheck(ctx context.Context, owner, selfKey string) (UserQuota, error) {
	q := m.effectiveUserQuota(ctx, owner)
	if q.MaxRunningPods > 0 || q.MaxTotalCPUs > 0 || q.MaxTotalMemoryMB > 0 {
		if err := m.CountRunningPods(ctx); err != nil {
			return q, fmt.Errorf("count the running Pods for the quota: %w", err)
		}
		m.pruneStoppedPods(ctx, owner, selfKey)
	}
	return q, nil
}

// usedByOthersLocked sums up owner's entries except selfKey. Caller must hold
// m.runningMu.
func (m *SandboxManager) usedByOthersLocked(owner, selfKey string) (pods int, cpus float64, memMB int64) {
	for k, u := range m.runningPods {
		if k != selfKey && u.ownerUserID == owner {
			pods++
			cpus += u.cpus
			memMB += min(u.memoryMB, math.MaxInt64-memMB)
		}
	}
	return pods, cpus, memMB
}

func (q UserQuota) checkCPUs(used, pod float64) error {
	if q.MaxTotalCPUs > 0 && cpuSteps(used+pod) > cpuSteps(q.MaxTotalCPUs) {
		return fmt.Errorf("%w: aggregate CPU quota exceeded (%.2f + %.2f > %.2f cores)",
			model.ErrUserQuotaExceeded, used, pod, q.MaxTotalCPUs)
	}
	return nil
}

func (q UserQuota) checkMemory(usedMB, podMB int64) error {
	if q.MaxTotalMemoryMB > 0 && podMB > q.MaxTotalMemoryMB-usedMB {
		return fmt.Errorf("%w: aggregate memory quota exceeded (%d + %d > %d MiB)",
			model.ErrUserQuotaExceeded, usedMB, podMB, q.MaxTotalMemoryMB)
	}
	return nil
}

// reserveLimits is reservePodQuota for a Pod that runs with cpus and memMB and is to
// get its own limits. Only what is raised is checked, so lowering one is never refused,
// not even to a value that is still over a quota that became smaller. The place taken
// is the larger of old and new until the caller records what the container then has;
// undo is for a change that is not made. A limit that is cleared takes nothing more: a
// running container keeps it (ApplyPodLimits). Caller must hold the Pod's ps.mu.
func (m *SandboxManager) reserveLimits(ctx context.Context, pod model.Pod, cpus float64, memMB int64) (undo func(), err error) {
	if err := m.checkLimits(pod); err != nil {
		return nil, err
	}
	owner, selfKey := quotaOwner(pod), podKey(pod)
	newCPUs, newMemMB := max(cpus, m.effectiveCPULimit(pod)), max(memMB, m.effectiveMemoryLimitMB(pod))
	raiseCPUs, raiseMem := newCPUs > cpus, newMemMB > memMB
	var q UserQuota
	if owner != "" && (raiseCPUs || raiseMem) {
		if q, err = m.quotaToCheck(ctx, owner, selfKey); err != nil {
			return nil, err
		}
	}
	m.runningMu.Lock()
	defer m.runningMu.Unlock()
	_, usedCPUs, usedMemMB := m.usedByOthersLocked(owner, selfKey)
	if raiseCPUs {
		err = q.checkCPUs(usedCPUs, newCPUs)
	}
	if raiseMem && err == nil {
		err = q.checkMemory(usedMemMB, newMemMB)
	}
	if err != nil {
		return nil, fmt.Errorf("%w; this Pod is running, so its limits were not raised: stop another Pod, or lower its limits, first", err)
	}
	m.setRunningPodLocked(pod, false)
	m.setRunningUsageLocked(selfKey, newCPUs, newMemMB)
	return func() {
		m.runningMu.Lock()
		defer m.runningMu.Unlock()
		m.setRunningUsageLocked(selfKey, cpus, memMB)
	}, nil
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

// wholeCPUSteps rounds cpus down to whole steps, but not below the least that an engine
// accepts.
func wholeCPUSteps(cpus float64) float64 {
	return max(cpuSteps(cpus), 1000) / 1e5
}
