package sandbox

import (
	"github.com/EnigmaCurry/ratchet/internal/model"

	"context"
	"errors"
	"fmt"
	"io"
	"syscall"
	"time"
)

// ErrForeignInstance marks a Pod resource (container, network, volume or derived image)
// found by name that is labelled for another Ratchet instance (backlog
// #135): ensureLocked neither reuses nor removes it.
var ErrForeignInstance = errors.New("sandbox: resource belongs to another Ratchet instance")

// foreignResourceError names the resource and both instance ids. It
// matches ErrForeignInstance.
type foreignResourceError struct {
	kind, name, theirs, ours string
}

func (e *foreignResourceError) Error() string {
	return fmt.Sprintf("sandbox: %s %q belongs to Ratchet instance %q, not this instance %q: refusing to reuse or remove it "+
		"(remove it from that instance, or give each instance its own engine or Pod names)", e.kind, e.name, e.theirs, e.ours)
}

func (e *foreignResourceError) Is(target error) bool { return target == ErrForeignInstance }

// errOwnerUnknown marks a resource that was left alone because the engine did not say whose
// it is.
var errOwnerUnknown = errors.New("sandbox: owner unknown")

// ownerUnknownError names the resource and why the engine did not say. It matches
// errOwnerUnknown.
type ownerUnknownError struct {
	kind, name string
	err        error
}

func (e *ownerUnknownError) Error() string {
	return fmt.Sprintf("sandbox: %s %q was left alone, since the container engine did not say whose it is: %v", e.kind, e.name, e.err)
}

func (e *ownerUnknownError) Is(target error) bool { return target == errOwnerUnknown }
func (e *ownerUnknownError) Unwrap() error        { return e.err }

// lookFailed is the verdict on a resource that the engine could not inspect. One that is not
// there is nobody's; of any other nothing is known, and it must not be taken for ours.
func lookFailed(kind, name string, err error) error {
	if errors.Is(err, ErrNotFound) {
		return nil
	}
	return &ownerUnknownError{kind: kind, name: name, err: err}
}

// ownerAskWaits are the pauses before each further try of askOwner. A variable for tests.
var ownerAskWaits = []time.Duration{100 * time.Millisecond, 300 * time.Millisecond}

// askOwner is inspect(ctx, name) for a decision that needs an answer (lookFailed): a hiccup of the
// engine must not make a boot or a delete fail. It tries again after ownerAskWaits, only if the
// engine answered with a server error or dropped the connection. One that did not answer in
// time has had its time, and would keep whoever holds the Pod for as long again. It ends
// with ctx, also during a pause.
func askOwner[T any](ctx context.Context, inspect func(context.Context, string) (T, error), name string) (T, error) {
	v, err := inspect(ctx, name)
	for _, wait := range ownerAskWaits {
		if !engineHiccup(err) {
			break
		}
		timer := time.NewTimer(wait)
		select {
		case <-ctx.Done():
			timer.Stop()
			return v, fmt.Errorf("%w (%v)", ctx.Err(), err)
		case <-timer.C:
		}
		v, err = inspect(ctx, name)
	}
	return v, err
}

// engineHiccup reports whether err is a server error of the engine's that does not say that the
// thing is not there, or a connection that it dropped.
func engineHiccup(err error) bool {
	if errors.Is(err, ErrNotFound) || errors.Is(err, context.DeadlineExceeded) || errors.Is(err, context.Canceled) {
		return false
	}
	var answer *DockerError
	if errors.As(err, &answer) {
		return answer.Status >= 500
	}
	return errors.Is(err, syscall.ECONNRESET) || errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF)
}

// notOurs reports whether err is that a resource is another instance's, or that nobody knows
// whose it is: it was not touched.
func notOurs(err error) bool {
	return errors.Is(err, ErrForeignInstance) || errors.Is(err, errOwnerUnknown)
}

// foreignResource returns a foreignResourceError when labels carry another
// instance's InstanceLabel. A resource without the label (made before it, or
// by an instance without an id) is not foreign, and nothing is when this
// manager has no instance id.
//
// Limits: a workspace volume made before the label (#129) stays unlabelled
// for good (engines cannot relabel a volume), so either instance sharing the
// engine can still reuse or remove it. Containers are recreated, and the
// first instance to boot a Pod labels its new containers: another instance
// with the same Pod key is then refused until that one stops it.
func (m *SandboxManager) foreignResource(kind, name string, labels map[string]string) error {
	ours := m.cfg.InstanceID
	theirs := labels[InstanceLabel]
	if ours == "" || theirs == "" || theirs == ours {
		return nil
	}
	return &foreignResourceError{kind: kind, name: name, theirs: theirs, ours: ours}
}

// ownsLabelled reports whether labels prove a resource is this instance's:
// they carry its InstanceLabel. It is stricter than foreignResource, which
// lets an unlabelled resource through; use it where a resource is found by
// listing the engine rather than by the exact name of one of our Pods.
func (m *SandboxManager) ownsLabelled(labels map[string]string) bool {
	return m.cfg.InstanceID != "" && labels[InstanceLabel] == m.cfg.InstanceID
}

// foreignContainer inspects the container name and returns
// foreignResource's verdict on it. A missing container is not foreign; for one
// the engine cannot inspect it returns an ownerUnknownError, so that the caller
// neither removes nor replaces it. Without an instance id it asks the engine
// nothing.
func (m *SandboxManager) foreignContainer(ctx context.Context, kind, name string) error {
	if m.cfg.InstanceID == "" || name == "" {
		return nil
	}
	insp, err := askOwner(ctx, m.docker.InspectContainer, name)
	if err != nil {
		return lookFailed(kind, name, err)
	}
	return m.foreignResource(kind, name, insp.Config.Labels)
}

// removeOwnedContainer removes the container name (forced) unless it is
// labelled for another instance or the engine does not say (foreignContainer),
// whose error it then returns without removing anything (notOurs). The one
// exception is the crypt helper of a locked Pod (foreignLockedCryptHelper).
func (m *SandboxManager) removeOwnedContainer(ctx context.Context, kind, name string) error {
	if err := m.foreignContainer(ctx, kind, name); err != nil {
		return err
	}
	return m.docker.RemoveContainer(ctx, name, true)
}

// foreignLockedCryptHelper is foreignContainer for the crypt helper of an encrypted Pod that is
// being locked. Its removal is the only one that goes on when the engine does not say whose the
// container is, or not within cryptLookTimeout (nil): the helper serves the Pod's plaintext, and a
// lock must not leave that mounted because an inspection failed. If the helper is another
// instance's after all, that one's workspace is unmounted, and it makes a new helper at the next
// use. One that is known to be another instance's stays.
func (m *SandboxManager) foreignLockedCryptHelper(ctx context.Context, name string) error {
	ctx, cancel := context.WithTimeout(ctx, cryptLookTimeout)
	defer cancel()
	if err := m.foreignContainer(ctx, kindCryptHelper, name); !errors.Is(err, errOwnerUnknown) {
		return err
	}
	return nil
}

const (
	kindPodContainer = "pod container"
	kindFirewall     = "firewall sidecar container"
	kindCryptHelper  = "crypt helper container"
	kindPodNetwork   = "pod network"
	kindPodVolume    = "workspace volume"
	kindPodImage     = "derived pod image"

	kindVolumeUsageHelper = "volume usage helper container"
)

// foreignNetwork is foreignContainer for the network name.
func (m *SandboxManager) foreignNetwork(ctx context.Context, name string) error {
	if m.cfg.InstanceID == "" {
		return nil
	}
	insp, err := askOwner(ctx, m.docker.InspectNetwork, name)
	if err != nil {
		return lookFailed(kindPodNetwork, name, err)
	}
	return m.foreignResource(kindPodNetwork, name, insp.Labels)
}

// removeOwnedNetwork removes the network name unless it is labelled for
// another instance or the engine does not say.
func (m *SandboxManager) removeOwnedNetwork(ctx context.Context, name string) error {
	if err := m.foreignNetwork(ctx, name); err != nil {
		return err
	}
	return m.docker.RemoveNetwork(ctx, name)
}

// removeOwnedVolume removes the volume name unless it is labelled for
// another instance or the engine does not say: never another instance's
// workspace data.
func (m *SandboxManager) removeOwnedVolume(ctx context.Context, name string) error {
	if m.cfg.InstanceID != "" {
		insp, err := askOwner(ctx, m.docker.InspectVolume, name)
		if err != nil {
			err = lookFailed(kindPodVolume, name, err)
		} else {
			err = m.foreignResource(kindPodVolume, name, insp.Labels)
		}
		if err != nil {
			return err
		}
	}
	return m.docker.RemoveVolume(ctx, name)
}

// foreignImage is foreignContainer for the image tag.
func (m *SandboxManager) foreignImage(ctx context.Context, tag string) error {
	if m.cfg.InstanceID == "" {
		return nil
	}
	insp, err := askOwner(ctx, m.docker.InspectImage, tag)
	if err != nil {
		return lookFailed(kindPodImage, tag, err)
	}
	return m.foreignResource(kindPodImage, tag, insp.Config.Labels)
}

// removeOwnedImage removes the image tag (forced) unless it is labelled for
// another instance or the engine does not say.
func (m *SandboxManager) removeOwnedImage(ctx context.Context, tag string) error {
	if err := m.foreignImage(ctx, tag); err != nil {
		return err
	}
	return m.docker.RemoveImage(ctx, tag, true)
}

// inspectPodContainer inspects pod's container by name, as the paths
// outside ensure that act on or read from a running Pod do, and refuses one
// labelled for another instance with its foreignResourceError (so it is
// never exec'd into, read, limited, signalled or kept in ps.containerID).
// Engine errors, ErrNotFound included, come back as they are.
func (m *SandboxManager) inspectPodContainer(ctx context.Context, pod model.Pod) (*ContainerInspect, error) {
	name := PodContainerName(pod)
	insp, err := m.docker.InspectContainer(ctx, name)
	if err != nil {
		return insp, err
	}
	if ferr := m.foreignResource(kindPodContainer, name, insp.Config.Labels); ferr != nil {
		return nil, ferr
	}
	return insp, nil
}
