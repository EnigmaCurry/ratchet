package sandbox

import (
	"context"
	"strings"

	"github.com/EnigmaCurry/ratchet/internal/model"
)

// cryptmountPath is where the operator sandbox image carries the cryptmount
// helper binary (internal/sandbox/cryptmount), which mounts an encrypted
// Pod's gocryptfs workspace from its helper container (backlog #103).
const cryptmountPath = "/usr/local/libexec/ratchet/cryptmount"

// PodCryptHelperName returns the name of an encrypted Pod's helper
// container, which joins the Pod container's PID namespace and serves its
// gocryptfs workspace.
func PodCryptHelperName(pod model.Pod) string { return "ratchet-crypt-" + podResourceKey(pod) }

// removePodContainersLocked removes a Pod's containers, its crypt helper
// first: the helper serves the Pod's plaintext (once it is gone, /workspace
// answers ENOTCONN), and Podman refuses to remove a container while another
// one (the helper) has joined its PID namespace. The Pod container is then
// removed by each id given, by ps.containerID and by name. It returns the
// error of removing the Pod container by name. Every removal of a Pod
// container goes through here. Caller must hold ps.mu (ps may be nil).
func (m *SandboxManager) removePodContainersLocked(ctx context.Context, ps *podState, pod model.Pod, ids ...string) error {
	if strings.TrimSpace(podResourceKey(pod)) != "" {
		_ = m.docker.RemoveContainer(ctx, PodCryptHelperName(pod), true)
	}
	seen := map[string]bool{}
	if ps != nil {
		ids = append(ids, ps.containerID)
	}
	for _, id := range ids {
		if id == "" || seen[id] {
			continue
		}
		seen[id] = true
		_ = m.docker.RemoveContainer(ctx, id, true)
	}
	return m.docker.RemoveContainer(ctx, PodContainerName(pod), true)
}
