package sandbox

import (
	"context"
	"errors"
	"fmt"
	"log"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/EnigmaCurry/ratchet/internal/model"
)

// Volume usage is measured with `du` in a throwaway helper container that
// mounts the Pod's volume read-only. It does not use the Pod's own container,
// so it works while that container is reaped or reset and while an encrypted
// Pod is locked (it measures the gocryptfs ciphertext and never needs the
// key). It uses only the container, exec and volume endpoints, which Docker,
// Podman and a docker-socket-proxy without SYSTEM all allow; GET /system/df
// would need SYSTEM and sizes every volume on the host.
//
// The helper is deliberately powerless: it runs the operator's configured
// sandbox image only (never a Pod's own SandboxImage or derived image, which
// a Pod owner or editor chooses), with its ENTRYPOINT replaced, as the
// unprivileged sandbox user with every capability dropped and
// no-new-privileges, no network, a read-only root, tiny noexec tmpfs, and the
// volume mounted read-only. The Pod's files (and an encrypted Pod's
// ciphertext) are owned by that same uid, so du sees them; anything a Pod made
// unreadable to it is reported as Partial (a lower bound).
const (
	volumeUsageMount    = "/ratchet-volume"
	volumeUsageMemory   = 64 * 1024 * 1024
	volumeUsageNanoCPUs = 500_000_000 // half a core
	// volumeUsageOutputCap bounds what is kept of du's stdout (stderr is
	// only counted).
	volumeUsageOutputCap = 4096
	// volumeUsageGlobalLimit bounds helpers running at once on the host;
	// volumeUsageUserLimit bounds them per requesting user.
	volumeUsageGlobalLimit = 3
	volumeUsageUserLimit   = 1
	volumeUsageTmpfsOpts   = "rw,noexec,nosuid,nodev,size=65536"
	volumeUsageShmSize     = 65536
)

var (
	// volumeUsageTTL is how long a measurement is served from cache.
	volumeUsageTTL = 60 * time.Second
	// volumeUsageMinInterval is the minimum age of a cached result before an
	// explicit refresh measures again, how long a failure is cached, and the
	// minimum spacing of one user's refreshes across all Pods.
	volumeUsageMinInterval = 10 * time.Second
	// volumeUsageTimeout bounds one whole measurement.
	volumeUsageTimeout = 2 * time.Minute
	// volumeUsageHelperGrace is how much longer than the timeout the helper's
	// own sleep lasts; it then exits and is auto-removed even if every
	// cleanup failed.
	volumeUsageHelperGrace = 30 * time.Second
	// volumeUsageQueueWait bounds how long a caller waits for a free slot.
	volumeUsageQueueWait = 15 * time.Second
	// volumeUsageNoVolumeTTL is how long a "no volume" result is cached.
	volumeUsageNoVolumeTTL = 5 * time.Second
	// volumeUsageRemovalWait bounds how long Pod removal waits for an
	// in-flight (cancelled) measurement to finish.
	volumeUsageRemovalWait = 30 * time.Second
	volumeUsageNow         = time.Now
)

var (
	// ErrVolumeUsageUnavailable wraps every measurement failure.
	ErrVolumeUsageUnavailable = errors.New("sandbox: volume usage unavailable")
	// ErrVolumeUsageBusy is returned when no measurement slot freed up in
	// time and there is no earlier result to serve.
	ErrVolumeUsageBusy = errors.New("sandbox: volume usage busy")
)

// PodVolumeUsageHelperName returns the name of the short-lived container used
// to measure pod's volume.
func PodVolumeUsageHelperName(pod model.Pod) string { return "ratchet-du-" + podResourceKey(pod) }

// Locking and waiting (deadlock-free by construction):
//
//   - m.volUsageMu guards the maps; st.mu guards one Pod's cache, flight and
//     removing flag. Both are short and never held across a blocking call.
//     When both are taken, the order is m.volUsageMu then st.mu, never the
//     reverse.
//   - Blocking waits: a flight (the goroutine doing one Pod's measurement)
//     waits for a per-user slot, then for the global slot, always in that
//     order; it never waits for another flight, a caller, or a mutex. Callers
//     wait only on a flight's done channel (bounded by their context); they
//     hold no slot or lock while waiting. Pod removal (which runs under the
//     Pod's ps.mu) waits only on a flight's done channel, bounded; flights
//     never take ps.mu.
//
// A fresh cached result is served without waiting for anything. Callers
// asking for the same Pod join its single flight and need no slot of their
// own; while the flight is still queued they may lend it their own free user
// slot, so one busy user cannot hold back the others.

type volumeUsageUserSlot struct {
	ch   chan struct{} // capacity volumeUsageUserLimit
	refs int           // guarded by m.volUsageMu
}

type volumeUsageFlight struct {
	done   chan struct{}
	cancel context.CancelFunc
	// offers receives user slots lent by joiners (each already holds one
	// unit of its slot's ch); only sent to while queued.
	offers chan *volumeUsageUserSlot
	queued bool // guarded by st.mu
	res    model.PodVolumeUsage
	err    error // set before done is closed
}

type volumeUsageState struct {
	mu  sync.Mutex
	res model.PodVolumeUsage // last good measurement of an existing volume
	err error
	at  time.Time // when res/err was recorded; zero = nothing cached
	// noVol is the last "no volume" result, cached volumeUsageNoVolumeTTL
	// (by its MeasuredAt) so looks at a never-booted Pod do not each
	// inspect the engine.
	noVol    model.PodVolumeUsage
	inflight *volumeUsageFlight
	// removing is set once Pod removal begins; no new flight starts and a
	// queued or running one stops before creating its helper.
	removing bool
}

// lockVolumeUsageState returns pod's state, creating it if needed, with
// st.mu held. Look-up and lock are one step under m.volUsageMu (the
// documented order), so the state cannot be swept from the map between the
// two: every state a caller works on is the map's, and there is never more
// than one flight per Pod.
func (m *SandboxManager) lockVolumeUsageState(pod model.Pod) *volumeUsageState {
	m.volUsageMu.Lock()
	defer m.volUsageMu.Unlock()
	if m.volUsage == nil {
		m.volUsage = map[string]*volumeUsageState{}
	}
	key := podKey(pod)
	st := m.volUsage[key]
	if st == nil {
		m.sweepVolumeUsageLocked()
		st = &volumeUsageState{}
		m.volUsage[key] = st
	}
	st.mu.Lock()
	return st
}

// sweepVolumeUsageLocked forgets states that hold nothing worth keeping: no
// flight, no measurement or error, and no unexpired "no volume" result (a
// never-booted Pod, or a request that raced Pod removal). Run whenever a
// state is created, so such states cannot accumulate. Caller holds
// m.volUsageMu.
func (m *SandboxManager) sweepVolumeUsageLocked() {
	now := volumeUsageNow()
	for key, st := range m.volUsage {
		st.mu.Lock()
		// A state being removed is kept until removal releases it: dropping
		// it would let a new request measure (and bind) the volume.
		idle := st.inflight == nil && !st.removing && st.at.IsZero() &&
			(st.noVol.MeasuredAt.IsZero() || now.Sub(st.noVol.MeasuredAt) >= volumeUsageNoVolumeTTL)
		st.mu.Unlock()
		if idle {
			delete(m.volUsage, key)
		}
	}
}

func (m *SandboxManager) refUserSlot(user string) *volumeUsageUserSlot {
	m.volUsageMu.Lock()
	defer m.volUsageMu.Unlock()
	if m.volUsageUser == nil {
		m.volUsageUser = map[string]*volumeUsageUserSlot{}
	}
	s := m.volUsageUser[user]
	if s == nil {
		s = &volumeUsageUserSlot{ch: make(chan struct{}, volumeUsageUserLimit)}
		m.volUsageUser[user] = s
	}
	s.refs++
	return s
}

func (m *SandboxManager) unrefUserSlot(user string, s *volumeUsageUserSlot) {
	m.volUsageMu.Lock()
	defer m.volUsageMu.Unlock()
	s.refs--
	if s.refs <= 0 && m.volUsageUser[user] == s {
		delete(m.volUsageUser, user)
	}
}

func (m *SandboxManager) globalVolumeUsageSlot() chan struct{} {
	m.volUsageMu.Lock()
	defer m.volUsageMu.Unlock()
	if m.volUsageGlobal == nil {
		m.volUsageGlobal = make(chan struct{}, volumeUsageGlobalLimit)
	}
	return m.volUsageGlobal
}

// userRefreshedRecently reports whether user started a measurement less than
// volumeUsageMinInterval ago (on any Pod).
func (m *SandboxManager) userRefreshedRecently(user string) bool {
	m.volUsageMu.Lock()
	defer m.volUsageMu.Unlock()
	last, ok := m.volUsageUserLast[user]
	return ok && volumeUsageNow().Sub(last) < volumeUsageMinInterval
}

func (m *SandboxManager) recordUserMeasurement(user string) {
	m.volUsageMu.Lock()
	defer m.volUsageMu.Unlock()
	now := volumeUsageNow()
	if m.volUsageUserLast == nil {
		m.volUsageUserLast = map[string]time.Time{}
	}
	for u, t := range m.volUsageUserLast {
		if now.Sub(t) >= volumeUsageMinInterval {
			delete(m.volUsageUserLast, u)
		}
	}
	m.volUsageUserLast[user] = now
}

func acquireSlot(ctx context.Context, sem chan struct{}) bool {
	select {
	case sem <- struct{}{}:
		return true
	case <-ctx.Done():
		return false
	}
}

// lockVolumeUsageForRemoval marks pod as being removed, cancels its
// measurement whether queued or running, waits (bounded) for it to end, and
// removes its helper. ctx is a removalContext, and ends the waits. A queued measurement ends at once; a running one stops
// before creating its helper or, if the create request is already sent,
// after the engine answers it or the client gives up on it (30 s, which ends
// before this wait does). Only an engine still processing a create the
// client gave up on could bind (re-create) the volume after the caller has
// removed it. The caller removes the volume and then calls the returned
// release.
func (m *SandboxManager) lockVolumeUsageForRemoval(ctx context.Context, pod model.Pod) (release func()) {
	st := m.lockVolumeUsageState(pod)
	st.removing = true
	fl := st.inflight
	st.mu.Unlock()
	if fl != nil {
		fl.cancel()
		t := time.NewTimer(volumeUsageRemovalWait)
		select {
		case <-fl.done:
		case <-ctx.Done():
		case <-t.C:
			log.Printf("ratchet [WARN] pod %s: volume usage measurement did not stop in time; removing its volume anyway", podKey(pod))
		}
		t.Stop()
	}
	rctx, rcancel := context.WithTimeout(ctx, 15*time.Second)
	_ = m.removeOwnedContainer(rctx, kindVolumeUsageHelper, PodVolumeUsageHelperName(pod))
	rcancel()
	return func() {
		m.volUsageMu.Lock()
		if m.volUsage[podKey(pod)] == st {
			delete(m.volUsage, podKey(pod))
		}
		m.volUsageMu.Unlock()
	}
}

// cachedLocked returns the cached result if it is younger than limit
// (failures are kept at most volumeUsageMinInterval). Caller holds st.mu.
func (st *volumeUsageState) cachedLocked(limit time.Duration) (model.PodVolumeUsage, error, bool) {
	if !st.noVol.MeasuredAt.IsZero() {
		nl := limit
		if nl > volumeUsageNoVolumeTTL {
			nl = volumeUsageNoVolumeTTL
		}
		if age := volumeUsageNow().Sub(st.noVol.MeasuredAt); age >= 0 && age < nl {
			res := st.noVol
			res.Cached = true
			return res, nil, true
		}
	}
	if st.at.IsZero() {
		return model.PodVolumeUsage{}, nil, false
	}
	if st.err != nil && limit > volumeUsageMinInterval {
		limit = volumeUsageMinInterval
	}
	age := volumeUsageNow().Sub(st.at)
	if age < 0 || age >= limit {
		return model.PodVolumeUsage{}, nil, false
	}
	if st.err != nil {
		return model.PodVolumeUsage{}, st.err, true
	}
	res := st.res
	res.Cached = true
	return res, nil, true
}

// lastGoodLocked returns the last successful result, however old, marked
// cached and stale (a newer one was wanted but not made). Caller holds st.mu.
func (st *volumeUsageState) lastGoodLocked() (model.PodVolumeUsage, bool) {
	if st.res.MeasuredAt.IsZero() {
		return model.PodVolumeUsage{}, false
	}
	res := st.res
	res.Cached, res.Stale = true, true
	return res, true
}

// PodVolumeUsage returns the disk space used by pod's persistent workspace
// volume, as asked for by user (the requester, for fair limits).
//
// Results are cached for volumeUsageTTL and failures for
// volumeUsageMinInterval, and a fresh cached result is returned without
// waiting. refresh asks for a new measurement unless the cached one is
// younger than volumeUsageMinInterval or user started a measurement (of any
// Pod) less than that long ago; then the last result comes back marked Stale.
// Callers for one Pod share a single measurement; at most
// volumeUsageGlobalLimit helpers run on the host and volumeUsageUserLimit per
// user. A measurement that cannot get a slot within volumeUsageQueueWait, or
// a caller whose context ends first, gets the last result (Stale) or
// ErrVolumeUsageBusy. It never boots, touches or unlocks the Pod.
func (m *SandboxManager) PodVolumeUsage(ctx context.Context, pod model.Pod, user string, refresh bool) (model.PodVolumeUsage, error) {
	user = strings.TrimSpace(user)
	if user == "" {
		user = strings.TrimSpace(pod.OwnerUserID)
	}
	limit := volumeUsageTTL
	if refresh {
		limit = volumeUsageMinInterval
	}
	throttled := refresh && m.userRefreshedRecently(user)
	slot := m.refUserSlot(user) // lent to a queued flight, or used by a new one
	slotHandedOff := false
	defer func() {
		if !slotHandedOff {
			m.unrefUserSlot(user, slot)
		}
	}()

	st := m.lockVolumeUsageState(pod)
	if st.removing {
		st.mu.Unlock()
		return model.PodVolumeUsage{}, fmt.Errorf("%w: pod removed", ErrVolumeUsageUnavailable)
	}
	if res, err, ok := st.cachedLocked(limit); ok {
		st.mu.Unlock()
		return res, err
	}
	fl := st.inflight
	if fl == nil {
		if throttled {
			if res, ok := st.lastGoodLocked(); ok {
				st.mu.Unlock()
				return res, nil
			}
		}
		mctx, cancel := context.WithTimeout(context.Background(), volumeUsageQueueWait+volumeUsageTimeout)
		fl = &volumeUsageFlight{
			done:   make(chan struct{}),
			cancel: cancel,
			offers: make(chan *volumeUsageUserSlot, 8),
			queued: true,
		}
		st.inflight = fl
		slotHandedOff = true
		go m.runVolumeUsageFlight(mctx, pod, st, fl, user, slot)
	} else if fl.queued {
		// Lend our free user slot so this Pod need not wait for the
		// leader's (whose user may be busy elsewhere).
		select {
		case slot.ch <- struct{}{}:
			select {
			case fl.offers <- slot:
				slotHandedOff = true
			default:
				<-slot.ch
			}
		default:
		}
	}
	st.mu.Unlock()

	select {
	case <-fl.done:
	case <-ctx.Done():
		return m.volumeUsageFallback(st, ctx.Err())
	}
	if errors.Is(fl.err, ErrVolumeUsageBusy) {
		return m.volumeUsageFallback(st, ErrVolumeUsageBusy)
	}
	return fl.res, fl.err
}

// volumeUsageFallback serves the last good result (Stale) or err.
func (m *SandboxManager) volumeUsageFallback(st *volumeUsageState, err error) (model.PodVolumeUsage, error) {
	st.mu.Lock()
	defer st.mu.Unlock()
	if res, ok := st.lastGoodLocked(); ok {
		return res, nil
	}
	return model.PodVolumeUsage{}, err
}

// runVolumeUsageFlight performs one measurement of pod for every caller
// waiting on fl. It owns one reference to leaderSlot (and to any lent slot).
func (m *SandboxManager) runVolumeUsageFlight(ctx context.Context, pod model.Pod, st *volumeUsageState, fl *volumeUsageFlight, user string, leaderSlot *volumeUsageUserSlot) {
	defer fl.cancel()
	res, err := m.flightMeasure(ctx, pod, st, fl, user, leaderSlot)
	if err != nil && !errors.Is(err, ErrVolumeUsageBusy) {
		err = fmt.Errorf("%w: %v", ErrVolumeUsageUnavailable, err)
	}
	st.mu.Lock()
	if st.inflight == fl {
		st.inflight = nil
	}
	switch {
	case st.removing || errors.Is(err, ErrVolumeUsageBusy):
		// Not a result about this volume: keep the cache as it was.
	case err == nil && !res.Exists:
		// No volume: forget any earlier measurement; remember this briefly.
		st.res, st.err, st.at = model.PodVolumeUsage{}, nil, time.Time{}
		st.noVol = res
	default:
		if err == nil {
			st.res = res
			st.noVol = model.PodVolumeUsage{}
		}
		st.err, st.at = err, volumeUsageNow()
	}
	fl.res, fl.err = res, err
	st.mu.Unlock()
	close(fl.done)
}

func (m *SandboxManager) flightMeasure(ctx context.Context, pod model.Pod, st *volumeUsageState, fl *volumeUsageFlight, user string, leaderSlot *volumeUsageUserSlot) (model.PodVolumeUsage, error) {
	vol := PodVolumeName(pod)
	res := model.PodVolumeUsage{PodID: pod.ID, VolumeName: vol, Encrypted: pod.Encrypted}
	notRemoving := func() bool {
		st.mu.Lock()
		defer st.mu.Unlock()
		return !st.removing
	}
	defer m.unrefUserSlot(user, leaderSlot)
	// Until it starts waiting for slots, the flight takes no lent slot.
	defer func() {
		st.mu.Lock()
		fl.queued = false
		st.mu.Unlock()
		m.returnLentSlots(fl)
	}()

	// A missing volume needs no slot: the engines auto-create a named volume
	// on bind and offer no way to refuse, so never bind one that is absent.
	if _, err := m.docker.InspectVolume(ctx, vol); err != nil {
		if errors.Is(err, ErrNotFound) {
			res.MeasuredAt = volumeUsageNow().UTC()
			return res, nil
		}
		if ctx.Err() != nil && !notRemoving() {
			return res, errors.New("pod removed")
		}
		return res, fmt.Errorf("inspect volume: %w", err)
	}
	res.Exists = true

	// Slots: per-user first, then global (see the locking note above).
	wctx, wcancel := context.WithTimeout(ctx, volumeUsageQueueWait)
	defer wcancel()
	// held is the user slot unit this flight runs on; heldLent records how it
	// was obtained, which decides how it is given back. A lent slot can be
	// the leader's own slot object (the same user joined its own queued
	// flight), so pointer comparison cannot tell them apart.
	var held *volumeUsageUserSlot
	heldLent := false
	select {
	case leaderSlot.ch <- struct{}{}:
		held = leaderSlot
	case s := <-fl.offers:
		held, heldLent = s, true
	case <-wctx.Done():
	}
	st.mu.Lock()
	fl.queued = false
	st.mu.Unlock()
	m.returnLentSlots(fl) // no offer can arrive now
	defer func() {
		if held != nil && heldLent {
			<-held.ch
			m.unrefUserSlotByPtr(held) // the lender's reference
		}
	}()
	if held == nil {
		return res, m.slotWaitError(ctx, notRemoving)
	}
	if !heldLent {
		defer func() { <-leaderSlot.ch }()
	}
	global := m.globalVolumeUsageSlot()
	if !acquireSlot(wctx, global) {
		return res, m.slotWaitError(ctx, notRemoving)
	}
	defer func() { <-global }()
	if !notRemoving() || ctx.Err() != nil {
		return res, errors.New("pod removed or measurement cancelled")
	}
	m.recordUserMeasurement(user)
	mctx, cancel := context.WithTimeout(ctx, volumeUsageTimeout)
	defer cancel()
	return m.measureVolumeUsage(mctx, pod, res, notRemoving)
}

// returnLentSlots gives back slots lent to fl that it did not use. Call only
// after fl.queued was cleared (under st.mu), so no more can arrive.
func (m *SandboxManager) returnLentSlots(fl *volumeUsageFlight) {
	for {
		select {
		case s := <-fl.offers:
			<-s.ch
			m.unrefUserSlotByPtr(s)
		default:
			return
		}
	}
}

func (m *SandboxManager) slotWaitError(ctx context.Context, notRemoving func() bool) error {
	if ctx.Err() != nil || !notRemoving() {
		return errors.New("pod removed or measurement cancelled")
	}
	return ErrVolumeUsageBusy
}

// unrefUserSlotByPtr drops a reference to s, whichever user it belongs to.
func (m *SandboxManager) unrefUserSlotByPtr(s *volumeUsageUserSlot) {
	m.volUsageMu.Lock()
	defer m.volUsageMu.Unlock()
	s.refs--
	if s.refs <= 0 {
		for u, v := range m.volUsageUser {
			if v == s {
				delete(m.volUsageUser, u)
			}
		}
	}
}

// volumeUsageImage is the operator-configured sandbox image the helper runs.
func (m *SandboxManager) volumeUsageImage() string {
	return m.operatorSandboxImage()
}

// measureVolumeUsage runs du on pod's existing volume in the helper.
// proceed is checked immediately before the helper is created.
func (m *SandboxManager) measureVolumeUsage(ctx context.Context, pod model.Pod, res model.PodVolumeUsage, proceed func() bool) (model.PodVolumeUsage, error) {
	vol := PodVolumeName(pod)

	// Engine calls up to the start of du are bounded but not cut short by
	// cancellation: a create the client abandoned could still complete on
	// the engine after Pod removal went ahead. Removal instead waits for
	// this measurement (longer than this bound) and cancels ctx, which
	// stops it before the create (proceed) or at du.
	sctx, scancel := context.WithTimeout(context.WithoutCancel(ctx), 30*time.Second)
	defer scancel()

	rt := m.RuntimeInfo(sctx)
	name := PodVolumeUsageHelperName(pod)
	sleepSec := int((volumeUsageTimeout + volumeUsageHelperGrace + time.Second - 1) / time.Second)
	cfg := ContainerCreateConfig{
		Image:      m.volumeUsageImage(),
		WorkingDir: "/",
		Env:        append([]string(nil), rootExecEnv...),
		Entrypoint: []string{"sleep"},
		Cmd:        []string{strconv.Itoa(sleepSec)},
		User:       sandboxUserSpec,
		HostConfig: HostConfig{
			Init:           rt.UseInit(),
			NetworkMode:    "none",
			Binds:          []string{vol + ":" + volumeUsageMount + ":ro"},
			CapDrop:        []string{"ALL"},
			ReadonlyRootfs: true,
			// No label=disable on Podman+SELinux: Podman labels named volumes
			// with the shared container_file_t type, readable by any
			// container, so the helper keeps its SELinux confinement. Should
			// a host relabel them privately, du reports what it can read
			// (Partial) or fails; it is never given more access.
			SecurityOpt: []string{"no-new-privileges"},
			// Podman mounts writable tmpfs on /tmp, /var/tmp and /run of a
			// read-only container; pin them tiny and noexec on both engines.
			Tmpfs: map[string]string{
				"/tmp":     volumeUsageTmpfsOpts,
				"/var/tmp": volumeUsageTmpfsOpts,
				"/run":     volumeUsageTmpfsOpts,
			},
			ShmSize:    volumeUsageShmSize,
			Memory:     volumeUsageMemory,
			MemorySwap: rt.MemorySwapFor(volumeUsageMemory),
			NanoCPUs:   volumeUsageNanoCPUs,
			PidsLimit:  256,
			AutoRemove: true,
		},
	}

	if ctx.Err() != nil || !proceed() {
		return res, errors.New("pod removed or measurement cancelled")
	}
	// Registered before create: a create that times out after the engine
	// made the container must not leave it behind.
	defer func() {
		cctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
		defer cancel()
		_ = m.removeOwnedContainer(cctx, kindVolumeUsageHelper, name)
	}()
	cid, err := m.createVolumeUsageHelper(sctx, name, cfg)
	if err != nil {
		if errors.Is(err, ErrNotFound) {
			return res, fmt.Errorf("sandbox image %q is not present on the container host", cfg.Image)
		}
		return res, fmt.Errorf("create helper: %w", err)
	}
	if err := m.docker.StartContainer(sctx, cid); err != nil {
		return res, fmt.Errorf("start helper: %w", err)
	}
	eid, err := m.docker.CreateExec(sctx, cid, cleanUserExec(ExecConfig{
		AttachStdout: true,
		AttachStderr: true,
	}, nil, "du", "-s", "-x", "-k", volumeUsageMount))
	if err != nil {
		return res, fmt.Errorf("create du exec: %w", err)
	}
	if err := ctx.Err(); err != nil {
		return res, err
	}
	stdout := &cappedBuffer{cap: volumeUsageOutputCap}
	stderr := &countingWriter{}
	code, err := m.docker.StartExecStream(ctx, eid, nil, stdout, stderr)
	if err != nil {
		return res, fmt.Errorf("run du: %w", err)
	}
	kib, ok := parseDuKiB(stdout.String())
	if !ok {
		// du's stderr names the Pod's files: report only its size.
		return res, fmt.Errorf("du exited %d without a total (%d bytes on stderr)", code, stderr.total)
	}
	res.UsedBytes = kib * 1024
	// du exits 1 but still prints the total when some entries are unreadable.
	res.Partial = code != 0
	res.MeasuredAt = volumeUsageNow().UTC()
	return res, nil
}

// createVolumeUsageHelper removes any leftover helper and creates a new one,
// retrying once on a name conflict (an AutoRemove still in progress).
func (m *SandboxManager) createVolumeUsageHelper(ctx context.Context, name string, cfg ContainerCreateConfig) (string, error) {
	for attempt := 0; ; attempt++ {
		// Not another instance's measurement (backlog #135).
		if err := m.removeOwnedContainer(ctx, kindVolumeUsageHelper, name); errors.Is(err, ErrForeignInstance) {
			return "", err
		}
		cid, err := m.docker.CreateContainer(ctx, name, cfg)
		if !errors.Is(err, ErrConflict) || attempt >= 1 {
			return cid, err
		}
		select {
		case <-time.After(500 * time.Millisecond):
		case <-ctx.Done():
			return "", ctx.Err()
		}
	}
}

// countingWriter discards what is written to it and counts the bytes.
type countingWriter struct{ total int64 }

func (w *countingWriter) Write(p []byte) (int, error) {
	w.total += int64(len(p))
	return len(p), nil
}

// parseDuKiB reads the total from `du -s -k PATH` output ("<kib>\t<path>").
func parseDuKiB(out string) (int64, bool) {
	lines := strings.Split(strings.TrimSpace(out), "\n")
	last := strings.TrimSpace(lines[len(lines)-1])
	fields := strings.Fields(last)
	if len(fields) < 2 || fields[len(fields)-1] != volumeUsageMount {
		return 0, false
	}
	n, err := strconv.ParseInt(fields[0], 10, 64)
	if err != nil || n < 0 {
		return 0, false
	}
	return n, true
}
