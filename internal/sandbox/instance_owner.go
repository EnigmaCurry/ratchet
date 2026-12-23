package sandbox

import (
	"github.com/EnigmaCurry/ratchet/internal/model"

	"context"
	"errors"
	"fmt"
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
// foreignResource's verdict on it. A missing container, or one the engine
// cannot inspect, is not foreign: the caller goes on as it did before
// (a later create by that name fails on its own if one is there). Without
// an instance id it asks the engine nothing.
func (m *SandboxManager) foreignContainer(ctx context.Context, kind, name string) error {
	if m.cfg.InstanceID == "" || name == "" {
		return nil
	}
	insp, err := m.docker.InspectContainer(ctx, name)
	if err != nil {
		return nil
	}
	return m.foreignResource(kind, name, insp.Config.Labels)
}

// removeOwnedContainer removes the container name (forced) unless it is
// labelled for another instance (foreignContainer), whose error it then
// returns without removing anything.
func (m *SandboxManager) removeOwnedContainer(ctx context.Context, kind, name string) error {
	if err := m.foreignContainer(ctx, kind, name); err != nil {
		return err
	}
	return m.docker.RemoveContainer(ctx, name, true)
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
	insp, err := m.docker.InspectNetwork(ctx, name)
	if err != nil {
		return nil
	}
	return m.foreignResource(kindPodNetwork, name, insp.Labels)
}

// removeOwnedNetwork removes the network name unless it is labelled for
// another instance.
func (m *SandboxManager) removeOwnedNetwork(ctx context.Context, name string) error {
	if err := m.foreignNetwork(ctx, name); err != nil {
		return err
	}
	return m.docker.RemoveNetwork(ctx, name)
}

// removeOwnedVolume removes the volume name unless it is labelled for
// another instance: never another instance's workspace data.
func (m *SandboxManager) removeOwnedVolume(ctx context.Context, name string) error {
	if m.cfg.InstanceID != "" {
		if insp, err := m.docker.InspectVolume(ctx, name); err == nil {
			if ferr := m.foreignResource(kindPodVolume, name, insp.Labels); ferr != nil {
				return ferr
			}
		}
	}
	return m.docker.RemoveVolume(ctx, name)
}

// foreignImage is foreignContainer for the image tag.
func (m *SandboxManager) foreignImage(ctx context.Context, tag string) error {
	if m.cfg.InstanceID == "" {
		return nil
	}
	insp, err := m.docker.InspectImage(ctx, tag)
	if err != nil {
		return nil
	}
	return m.foreignResource(kindPodImage, tag, insp.Config.Labels)
}

// removeOwnedImage removes the image tag (forced) unless it is labelled for
// another instance.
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
