package sandbox

import (
	"bytes"
	"context"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"log"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/EnigmaCurry/ratchet/internal/model"
)

// cryptmountPath is where the operator sandbox image carries the cryptmount
// helper binary (internal/sandbox/cryptmount), which mounts an encrypted
// Pod's gocryptfs workspace from its helper container (backlog #103).
const cryptmountPath = "/usr/local/libexec/ratchet/cryptmount"

// An encrypted Pod's workspace (backlog #103). The Pod container has the
// profile of an unencrypted Pod (pod_hardening.go) and only a read-only
// placeholder tmpfs at /workspace. Its crypt helper container,
// ratchet-crypt-<pod>, runs the operator's sandbox image as root, joins only
// the Pod container's PID namespace, and has the ciphertext volume and
// /dev/fuse. cryptmount (internal/sandbox/cryptmount) mounts the FUSE
// filesystem at /workspace inside the Pod's mount namespace and serves it
// with gocryptfs from the helper: the plaintext mount exists in the Pod's
// mount namespace only, the bot never sees the ciphertext, and gocryptfs
// runs non-dumpable with no capabilities. The helper's main process
// (cryptmount supervise) exits when gocryptfs does, so a running helper
// means a serving workspace.
const (
	// cryptHelperRole is the helper's ratchet.role label.
	cryptHelperRole = "cryptmount"
	// cryptHelperHardening is the helper's ratchet.hardening label; bump it
	// when cryptHelperConfig changes in a way that must recreate helpers.
	cryptHelperHardening = "crypt-v1"
	// cryptHelperCipherDir is where the helper mounts the ciphertext volume.
	cryptHelperCipherDir = "/cipher"
	// cryptHelperMemory caps the helper (gocryptfs's page cache and buffers),
	// outside the user's quota; its CPU limit is the Pod's.
	cryptHelperMemory = 256 << 20
	// encryptedWorkspacePlaceholderOpts is the Pod's /workspace before the
	// mount (and if it ever goes): read-only, so nothing written there lands
	// as plaintext in the container's layer.
	encryptedWorkspacePlaceholderOpts = "ro,nosuid,nodev,noexec,mode=0555,size=4k"
	cryptHelperRunTmpfsOpts           = "rw,nosuid,nodev,noexec,size=1m,mode=0700"
	cryptHelperTmpTmpfsOpts           = "rw,nosuid,nodev,noexec,size=64k,mode=0700"
)

// cryptHelperCaps are the helper's capabilities (all else dropped): setns()
// into the Pod's mount namespace needs SYS_ADMIN and SYS_CHROOT, opening
// another uid's /proc/1/ns/mnt SYS_PTRACE, the FUSE mount SYS_ADMIN, starting
// gocryptfs as 1001/1000 SETUID and SETGID, re-owning an old root-owned
// volume CHOWN, DAC_OVERRIDE and FOWNER, and stopping gocryptfs on an
// explicit lock KILL. Root keeps them under no-new-privileges; gocryptfs (non
// root) gets none.
var cryptHelperCaps = []string{"CHOWN", "DAC_OVERRIDE", "FOWNER", "KILL", "SETGID", "SETUID", "SYS_ADMIN", "SYS_CHROOT", "SYS_PTRACE"}

// cryptmountScript runs cryptmount with the exec's arguments as the last
// command of a rootShellExec script (not exec'd, so rootShellExec's EXIT
// trap prints the sentinel only when it exits 0). Its stdin (the key, for
// mount) is the script's.
const cryptmountScript = `"` + cryptmountPath + `" "$@"`

// cryptmountInHelper runs `cryptmount args...` as root in the crypt helper
// helperID through rootShellExec (an empty environment but rootExecEnv's
// PATH and HOME, never the Pod's Env or the image's ENV), with stdin (nil
// for none). It succeeds only when the exec exits 0 and its stdout holds the
// per-call sentinel (checkRootExec): never on an exit code alone.
func (m *SandboxManager) cryptmountInHelper(ctx context.Context, helperID string, stdin []byte, what string, args ...string) error {
	ec := rootShellExec(cryptmountScript, args...)
	ec.AttachStdout, ec.AttachStderr = true, true
	ec.AttachStdin = stdin != nil
	execID, err := m.docker.CreateExec(ctx, helperID, ec)
	if err != nil {
		return fmt.Errorf("%s: create exec: %w", what, err)
	}
	var in io.Reader
	if stdin != nil {
		in = bytes.NewReader(stdin)
	}
	stdout, stderr, code, err := m.docker.StartExecAttached(ctx, execID, in)
	if err != nil {
		return fmt.Errorf("%s: %w", what, err)
	}
	if code != 0 {
		return fmt.Errorf("%s failed (exit %d): %s", what, code, strings.TrimSpace(string(stdout)+string(stderr)))
	}
	return checkRootExec(ec, stdout, what)
}

// cryptHelperConfig returns the create request for pod's crypt helper,
// joined to the Pod container podCID.
func (m *SandboxManager) cryptHelperConfig(rt RuntimeInfo, pod model.Pod, podCID string) ContainerCreateConfig {
	return ContainerCreateConfig{
		// Always the operator's image, never the Pod's (custom or derived):
		// this container is root with SYS_ADMIN and gets the volume key.
		Image:      m.operatorSandboxImage(),
		Env:        append([]string(nil), rootExecEnv...),
		WorkingDir: "/",
		Entrypoint: []string{cryptmountPath},
		Cmd:        []string{"supervise"},
		User:       sandboxRootUserSpec,
		Labels: map[string]string{
			"ratchet.pod":     podResourceKey(pod),
			"ratchet.role":    cryptHelperRole,
			podHardeningLabel: cryptHelperHardening,
		},
		HostConfig: HostConfig{
			// The Pod's /proc/1/ns/mnt is all it needs from the Pod; with
			// Init its own init would be PID 1 of nothing.
			Init:           false,
			PidMode:        "container:" + podCID,
			NetworkMode:    "none",
			ReadonlyRootfs: true,
			Binds:          []string{PodVolumeName(pod) + ":" + cryptHelperCipherDir},
			CapDrop:        []string{"ALL"},
			CapAdd:         append([]string(nil), cryptHelperCaps...),
			Devices: []DeviceMapping{{
				PathOnHost:        "/dev/fuse",
				PathInContainer:   "/dev/fuse",
				CgroupPermissions: "rwm",
			}},
			SecurityOpt: append([]string{"no-new-privileges"}, rt.EncryptedSecurityOpts()...),
			Tmpfs: map[string]string{
				"/run/cryptmount": cryptHelperRunTmpfsOpts,
				"/tmp":            cryptHelperTmpTmpfsOpts,
				"/var/tmp":        cryptHelperTmpTmpfsOpts,
			},
			Memory:     cryptHelperMemory,
			MemorySwap: rt.MemorySwapFor(cryptHelperMemory),
			NanoCPUs:   podNanoCPUs(m.runningCaps(pod).cpus),
			PidsLimit:  256,
		},
	}
}

// cryptHelperHealthy reports whether pod's crypt helper serves the workspace
// of the Pod container podCID: it runs from the operator's image with the
// current profile, joined to podCID, and cryptmount check finds a live
// gocryptfs mount at /workspace in the Pod (a mount whose gocryptfs died
// stays listed but answers ENOTCONN; check stats it, with a timeout).
func (m *SandboxManager) cryptHelperHealthy(ctx context.Context, pod model.Pod, podCID string) bool {
	insp, err := m.docker.InspectContainer(ctx, PodCryptHelperName(pod))
	if err != nil || m.foreignResource(kindCryptHelper, PodCryptHelperName(pod), insp.Config.Labels) != nil ||
		!insp.State.Running || insp.HostConfig.PidMode != "container:"+podCID ||
		!sameImageRef(insp.Config.Image, m.operatorSandboxImage()) ||
		insp.Config.Labels[podHardeningLabel] != cryptHelperHardening {
		return false
	}
	return m.cryptmountInHelper(ctx, insp.ID, nil, "crypt helper check", "check", "-pid", "1", "-target", workspaceDir) == nil
}

// errCryptHelperMissing marks a helper that could not start because the
// operator's sandbox image predates cryptmount.
var errCryptHelperMissing = errors.New("the operator sandbox image has no cryptmount helper")

// startCryptHelperLocked creates and starts pod's crypt helper joined to the
// running Pod container podCID, then mounts and serves the encrypted
// workspace in it: the hex DEK goes on the exec's stdin only, never in a
// command line, the environment, a label or a file. On error the caller
// removes the helper and the Pod container. Caller must hold ps.mu.
func (m *SandboxManager) startCryptHelperLocked(ctx context.Context, rt RuntimeInfo, pod model.Pod, podCID string, dek []byte) error {
	name := PodCryptHelperName(pod)
	if err := m.removeOwnedContainer(ctx, kindCryptHelper, name); notOurs(err) {
		return err
	}
	cfg := m.cryptHelperConfig(rt, pod, podCID)
	hid, err := m.docker.CreateContainer(ctx, name, cfg)
	if errors.Is(err, ErrNotFound) {
		if perr := m.docker.PullImage(ctx, cfg.Image); perr != nil {
			return fmt.Errorf("encrypted workspace: pull operator sandbox image %q: %w", cfg.Image, perr)
		}
		hid, err = m.docker.CreateContainer(ctx, name, cfg)
	}
	if err != nil {
		return fmt.Errorf("encrypted workspace: create helper: %w", err)
	}
	if err := m.docker.StartContainer(ctx, hid); err != nil {
		if looksLikeMissingExecutable(err) {
			return fmt.Errorf("encrypted workspace: %w %s (%v): rebuild it with `ratchet sandbox build` (or `just build-sandbox`) and try again", errCryptHelperMissing, cryptmountPath, err)
		}
		return fmt.Errorf("encrypted workspace: start helper: %w", err)
	}
	hexKey := make([]byte, hex.EncodedLen(len(dek))+1)
	hex.Encode(hexKey, dek)
	hexKey[len(hexKey)-1] = '\n'
	defer zeroKey(hexKey)
	if err := m.cryptmountInHelper(ctx, hid, hexKey, "gocryptfs mount", "mount", "-pid", "1", "-target", workspaceDir,
		"-cipher", cryptHelperCipherDir, "-uid", "1000", "-ruid", "1001"); err != nil {
		return fmt.Errorf("encrypted workspace: %w", err)
	}
	// Fail closed: never run an encrypted Pod on a plaintext /workspace. The
	// Pod itself is asked (a clean probe, token-checked), not the helper.
	if !m.isEncryptedMounted(ctx, podCID) {
		return errors.New("encrypted workspace: sandbox: gocryptfs mount reported success but /workspace is not a gocryptfs mount")
	}
	return nil
}

// looksLikeMissingExecutable reports whether a container start failed
// because its entrypoint does not exist in the image.
func looksLikeMissingExecutable(err error) bool {
	msg := strings.ToLower(err.Error())
	return strings.Contains(msg, cryptmountPath) && (strings.Contains(msg, "no such file") || strings.Contains(msg, "not found")) ||
		strings.Contains(msg, "executable file not found")
}

// cryptUmountTimeout bounds the "cryptmount umount" exec of an unmount; when
// it runs out (or the exec fails) the helper container is removed instead,
// which kills gocryptfs just as surely. A variable for tests.
var cryptUmountTimeout = 10 * time.Second

// cryptLookTimeout bounds the question whose the crypt helper of a locked Pod is, all its
// tries together, and cryptRemoveTimeout the removal of a crypt helper that could not
// unmount. Variables for tests.
var (
	cryptLookTimeout   = 5 * time.Second
	cryptRemoveTimeout = 30 * time.Second
)

// DetachEncryptedWorkspace stops pod's gocryptfs and detaches its plaintext
// workspace at once, without taking the Pod's lock: a lock holder stuck on
// the mount (a read of a FIFO the bot planted, a slow file listing) must not
// keep the plaintext served after the Vault wiped the key. It bumps the
// Pod's detach generation first, so a boot already past reading the DEK
// undoes its own mount (ensureLocked), whichever of the two comes first.
// Callers (ResetPodVM, the lock paths) then tear the containers down under
// the lock as usual. Safe to call for any Pod; a no-op if it is not
// encrypted or its helper does not run. It returns an error if the workspace
// can still be mounted. It is for a lock (foreignLockedCryptHelper).
func (m *SandboxManager) DetachEncryptedWorkspace(ctx context.Context, pod model.Pod) error {
	if !m.detaching(pod) {
		return nil
	}
	return m.unmountCryptHelper(ctx, pod, true)
}

// detaching notes that pod's workspace is about to be unmounted without the Pod's lock. It
// reports false for a Pod that has no encrypted one.
func (m *SandboxManager) detaching(pod model.Pod) bool {
	m.AbortPodMonitors(pod, "")
	if !pod.Encrypted || strings.TrimSpace(podResourceKey(pod)) == "" {
		return false
	}
	m.getPodState(podKey(pod)).detachGen.Add(1)
	return true
}

// stopCryptHelperLocked is unmountCryptHelper for a caller holding ps.mu. It logs an error.
func (m *SandboxManager) stopCryptHelperLocked(ctx context.Context, pod model.Pod, locking bool) error {
	err := m.unmountCryptHelper(ctx, pod, locking)
	if err != nil && !errors.Is(err, ErrForeignInstance) { // that one is logged
		log.Printf("ratchet [WARN] %v", err)
	}
	return err
}

// cryptHelperGone reports whether the engine knows no container any more that has the name of
// pod's crypt helper.
func (m *SandboxManager) cryptHelperGone(ctx context.Context, pod model.Pod) bool {
	return m.containerGone(ctx, PodCryptHelperName(pod))
}

// anothersHelperJoined reports whether the container that has the name of pod's crypt helper has
// joined a container of this instance. One of another instance then keeps the engine from
// removing that. err is that the engine does not say (askOwner).
func (m *SandboxManager) anothersHelperJoined(ctx context.Context, pod model.Pod) (joined bool, err error) {
	name := PodCryptHelperName(pod)
	helper, err := askOwner(ctx, m.docker.InspectContainer, name)
	if err != nil {
		return false, lookFailed(kindCryptHelper, name, err)
	}
	id, joined := strings.CutPrefix(helper.HostConfig.PidMode, "container:")
	if !joined {
		return false, nil
	}
	insp, err := askOwner(ctx, m.docker.InspectContainer, id)
	if err != nil {
		return false, lookFailed("container", id, err)
	}
	return m.foreignResource(kindPodContainer, id, insp.Config.Labels) == nil, nil
}

// containerGone reports whether the engine says that it has no container with this name or id.
func (m *SandboxManager) containerGone(ctx context.Context, name string) bool {
	_, err := m.docker.InspectContainer(ctx, name)
	return errors.Is(err, ErrNotFound)
}

// unmountCryptHelper unmounts pod's encrypted workspace: in the container that has the name of
// its crypt helper (unmountNamedCryptHelper), and in those that are labelled as its
// helpers but that someone gave another name, which it also removes
// (removeRenamedCryptHelpers). Both at the same time, so that neither waits for the other. An
// engine that does not list its containers, within cryptLookTimeout, can have a renamed one:
// that is an error. Needs no lock.
func (m *SandboxManager) unmountCryptHelper(ctx context.Context, pod model.Pod, locking bool) error {
	if strings.TrimSpace(podResourceKey(pod)) == "" {
		return nil
	}
	if !inRemoval(ctx) {
		ctx = context.WithoutCancel(ctx)
	}
	renamed := make(chan error, 1)
	go func() {
		lctx, cancel := context.WithTimeout(ctx, cryptLookTimeout)
		defer cancel()
		own, err := m.ownLabelledContainers(lctx, pod)
		if err != nil {
			renamed <- fmt.Errorf("Pod %q: looking for a renamed crypt helper: %w", podKey(pod), err)
			return
		}
		renamed <- m.removeRenamedCryptHelpers(ctx, pod, own.renamedHelpers)
	}()
	named := m.unmountNamedCryptHelper(ctx, pod, locking)
	err := <-renamed
	if err != nil && errors.Is(named, ErrForeignInstance) { // callers do not log that
		log.Printf("ratchet [WARN] %v", err)
	}
	return errors.Join(named, err)
}

// removeRenamedCryptHelpers stops gocryptfs in these crypt helpers of pod's, which have another
// name than theirs, and removes them. Their labels prove whose they are, so no other look is
// needed. All of them together have cryptUmountTimeout, and then cryptRemoveTimeout for the
// removals: none waits for another, since the engine can hang on one. The error names
// those that can still be there. ctx is as in unmountNamedCryptHelper.
func (m *SandboxManager) removeRenamedCryptHelpers(ctx context.Context, pod model.Pod, ids []string) error {
	ctx, cancel := context.WithTimeout(ctx, cryptUmountTimeout+cryptRemoveTimeout)
	defer cancel()
	failed := make([]error, len(ids))
	var wg sync.WaitGroup
	for i, id := range ids {
		wg.Go(func() {
			uctx, ucancel := context.WithTimeout(ctx, cryptUmountTimeout)
			defer ucancel()
			if err := m.cryptmountInHelper(uctx, id, nil, "crypt helper umount", "umount", "-pid", "1", "-target", workspaceDir); err != nil {
				log.Printf("ratchet [WARN] Pod %q: unmounting its encrypted workspace in its renamed crypt helper %s failed (%v); removing that", podKey(pod), id, err)
			}
			if err := m.docker.RemoveContainer(ctx, id, true); err != nil && !m.containerGone(ctx, id) {
				failed[i] = fmt.Errorf("Pod %q: removing its renamed crypt helper %s: %w", podKey(pod), id, err)
			}
		})
	}
	wg.Wait()
	return errors.Join(failed...)
}

// unmountNamedCryptHelper stops gocryptfs and detaches pod's workspace
// (cryptmount umount), before the helper and the Pod container are removed:
// on a lock the plaintext disappears in milliseconds, however long the
// engine takes to remove containers. The exec is bounded by
// cryptUmountTimeout (ctx is a removalContext, which has its own end, or does not
// end with the caller); if it fails or
// times out the helper container is removed. A helper labelled for another
// instance gets neither the exec nor the removal: it serves that
// instance's workspace, not this one's (backlog #135); its
// foreignResourceError is logged and returned. If neither the unmount nor the
// removal succeeds, that is returned. If the engine does not say whose the
// helper is, it is removed only with locking, that is when the Pod is locked
// (foreignLockedCryptHelper).
func (m *SandboxManager) unmountNamedCryptHelper(ctx context.Context, pod model.Pod, locking bool) error {
	uctx, cancel := context.WithTimeout(ctx, cryptUmountTimeout)
	defer cancel()
	name := PodCryptHelperName(pod)
	insp, err := m.docker.InspectContainer(uctx, name)
	if err == nil {
		if ferr := m.foreignResource(kindCryptHelper, name, insp.Config.Labels); ferr != nil {
			log.Printf("ratchet [WARN] Pod %q: not unmounting or removing its crypt helper: %v", podKey(pod), ferr)
			return ferr
		}
	}
	if errors.Is(err, ErrNotFound) || (err == nil && !insp.State.Running) {
		return nil
	}
	if err == nil {
		err = m.cryptmountInHelper(uctx, insp.ID, nil, "crypt helper umount", "umount", "-pid", "1", "-target", workspaceDir)
		if err == nil {
			return nil
		}
	}
	// Of a locked Pod's helper only what is known to be another instance's stays. The look has
	// its own time, so that the removal has all of its own, however slowly the engine fails.
	var rerr error
	if locking {
		rerr = m.foreignLockedCryptHelper(ctx, name)
	}
	rctx, rcancel := context.WithTimeout(ctx, cryptRemoveTimeout)
	defer rcancel()
	switch {
	case rerr != nil:
	case locking:
		rerr = m.docker.RemoveContainer(rctx, name, true)
	default:
		rerr = m.removeOwnedContainer(rctx, kindCryptHelper, name)
	}
	if rerr != nil && !errors.Is(rerr, ErrNotFound) && !m.cryptHelperGone(rctx, pod) {
		return fmt.Errorf("Pod %q: unmounting its encrypted workspace: %w; removing its crypt helper: %w", podKey(pod), err, rerr)
	}
	log.Printf("ratchet [WARN] Pod %q: unmounting its encrypted workspace failed (%v); its crypt helper was removed", podKey(pod), err)
	return nil
}

// PodCryptHelperName returns the name of an encrypted Pod's helper
// container, which joins the Pod container's PID namespace and serves its
// gocryptfs workspace.
func PodCryptHelperName(pod model.Pod) string { return "ratchet-crypt-" + podResourceKey(pod) }

// removePodContainersLocked removes a Pod's containers, its crypt helper
// first: the helper serves the Pod's plaintext (once it is gone, /workspace
// answers ENOTCONN), and Podman refuses to remove a container while another
// one (the helper) has joined its PID namespace. The Pod container is then
// removed by each id known (podContainerIDs) and by name. It returns the
// error of removing the Pod container. Every removal of a Pod container goes
// through here, and under a removalContext: a client that leaves does not cut
// it short. A helper or Pod container that is labelled for another instance, or
// of which the engine does not say, is left alone, and the error of that
// returned (notOurs; backlog #135). Caller must hold ps.mu.
func (m *SandboxManager) removePodContainersLocked(ctx context.Context, ps *podState, pod model.Pod, ids ...string) error {
	ctx, cancel := removalContext(ctx)
	defer cancel()
	var helper, foreign, failed error
	if strings.TrimSpace(podResourceKey(pod)) != "" {
		if err := m.removeOwnedContainer(ctx, kindCryptHelper, PodCryptHelperName(pod)); notOurs(err) {
			helper = err
		}
	}
	seen := map[string]bool{}
	for _, id := range m.podContainerIDs(ps, pod, ids...) {
		seen[id] = true
		if err := m.removeOwnedContainer(ctx, kindPodContainer, id); errors.Is(err, ErrForeignInstance) {
			foreign = err
		} else if err != nil {
			failed = err
		}
	}
	m.forgetBootExecs(seen)
	m.forgetBootFailed(seen)
	m.forgetBootUnrun(seen)
	// By name only if it is not another instance's (backlog #135).
	if err := m.removeOwnedContainer(ctx, kindPodContainer, PodContainerName(pod)); errors.Is(err, ErrForeignInstance) {
		foreign = err
	} else if err != nil {
		failed = err
	}
	// The helper first: while it is there, Podman does not remove the Pod container either.
	return errors.Join(helper, failed, foreign)
}

// podContainerIDs returns every id by which this process knows a container of pod's:
// those given, ps.containerID, the one whose boot is unfinished and the one that counts
// against the quota. Usually they are all the same. Caller must hold ps.mu.
func (m *SandboxManager) podContainerIDs(ps *podState, pod model.Pod, ids ...string) []string {
	all := []string{ps.containerID}
	if ps.bootPending != nil {
		all = append(all, ps.bootPending.cid)
	}
	m.runningMu.Lock()
	all = append(all, m.runningPods[podKey(pod)].containerID)
	m.runningMu.Unlock()
	var known []string
	for _, id := range append(all, ids...) {
		if id != "" && !slices.Contains(known, id) {
			known = append(known, id)
		}
	}
	return known
}

// removalTime is what one operation on a Pod may wait for the engine to remove things, in
// all its steps together.
type removalTime struct {
	ctx  context.Context // ends createGrace after the operation's
	left time.Duration   // used by the operation's goroutine only
}

type (
	removalTimeKey struct{} // the operation's *removalTime
	inRemovalKey   struct{} // set in a removalContext
)

// withRemovalTime returns ctx for one operation, whose removalContexts share one
// removalTime. Call done when the operation is over.
func withRemovalTime(ctx context.Context) (_ context.Context, done func()) {
	late, cancel := context.WithCancel(context.WithoutCancel(ctx))
	grace := createGrace
	stop := context.AfterFunc(ctx, func() {
		timer := time.NewTimer(grace)
		defer timer.Stop()
		select {
		case <-timer.C:
			cancel()
		case <-late.Done():
		}
	})
	return context.WithValue(ctx, removalTimeKey{}, &removalTime{ctx: late, left: reapRemoveTimeout}), func() { stop(); cancel() }
}

// removalContext is ctx for removing what a Pod runs. That must not stop half way because
// the client left or another teardown wants the Pod: what is left runs on. It ends
// createGrace after ctx, and when the operation (podState.lock, or else this call) has
// spent reapRemoveTimeout in removals. Within a removalContext it is that one.
func removalContext(ctx context.Context) (context.Context, context.CancelFunc) {
	if inRemoval(ctx) {
		return ctx, func() {}
	}
	done := func() {}
	t, ok := ctx.Value(removalTimeKey{}).(*removalTime)
	if !ok {
		ctx, done = withRemovalTime(ctx)
		t = ctx.Value(removalTimeKey{}).(*removalTime)
	}
	began := time.Now()
	rctx, cancel := context.WithTimeout(context.WithValue(t.ctx, inRemovalKey{}, true), t.left)
	return rctx, sync.OnceFunc(func() {
		cancel()
		t.left -= time.Since(began)
		done()
	})
}

func inRemoval(ctx context.Context) bool { return ctx.Value(inRemovalKey{}) != nil }

// cryptHelperRunning reports whether pod's crypt helper still runs joined to
// the Pod container podCID. An engine error other than "not found" counts
// as running: a hiccup must not tear a Pod down.
func (m *SandboxManager) cryptHelperRunning(ctx context.Context, pod model.Pod, podCID string) bool {
	insp, err := m.docker.InspectContainer(ctx, PodCryptHelperName(pod))
	if err != nil {
		return !errors.Is(err, ErrNotFound)
	}
	return insp.State.Running && insp.HostConfig.PidMode == "container:"+podCID
}
