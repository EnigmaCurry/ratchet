package sandbox

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"strings"

	"github.com/EnigmaCurry/ratchet/internal/model"
)

// UserQuota describes the aggregate running-container ceilings enforced per
// tenant when booting new Pod sandboxes. Zero values mean unlimited.
type UserQuota struct {
	MaxRunningPods   int
	MaxTotalCPUs     float64
	MaxTotalMemoryMB int64
}

type runningPodUsage struct {
	ownerUserID   string
	containerName string
	cpus          float64
	memoryMB      int64
}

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

func (m *SandboxManager) recordRunningPod(pod model.Pod) {
	key := podKey(pod)
	owner := strings.TrimSpace(pod.OwnerUserID)
	if owner == "" {
		owner = strings.TrimSpace(pod.CreatedBy)
	}
	m.runningMu.Lock()
	if m.runningPods == nil {
		m.runningPods = map[string]runningPodUsage{}
	}
	m.runningPods[key] = runningPodUsage{
		ownerUserID:   owner,
		containerName: PodContainerName(pod),
		cpus:          m.effectiveCPULimit(pod),
		memoryMB:      m.effectiveMemoryLimitMB(pod),
	}
	m.runningMu.Unlock()
}

func (m *SandboxManager) clearRunningPod(pod model.Pod) {
	m.runningMu.Lock()
	delete(m.runningPods, podKey(pod))
	m.runningMu.Unlock()
}

func (m *SandboxManager) checkUserQuotaForBoot(ctx context.Context, pod model.Pod) error {
	owner := strings.TrimSpace(pod.OwnerUserID)
	if owner == "" {
		owner = strings.TrimSpace(pod.CreatedBy)
	}
	if owner == "" {
		return nil
	}
	q := m.effectiveUserQuota(ctx, owner)
	if q.MaxRunningPods <= 0 && q.MaxTotalCPUs <= 0 && q.MaxTotalMemoryMB <= 0 {
		return nil
	}

	selfKey := podKey(pod)
	m.runningMu.Lock()
	var others []struct {
		key   string
		usage runningPodUsage
	}
	for k, u := range m.runningPods {
		if k == selfKey || u.ownerUserID != owner {
			continue
		}
		others = append(others, struct {
			key   string
			usage runningPodUsage
		}{k, u})
	}
	m.runningMu.Unlock()

	runningCount := 0
	var usedCPUs float64
	var usedMemMB int64
	for _, o := range others {
		// Verify container is still running; prune stale entries so a crashed
		// container never permanently counts against a user's quota.
		if insp, err := m.docker.InspectContainer(ctx, o.usage.containerName); err != nil || !insp.State.Running {
			m.runningMu.Lock()
			delete(m.runningPods, o.key)
			m.runningMu.Unlock()
			continue
		}
		runningCount++
		usedCPUs += o.usage.cpus
		usedMemMB += o.usage.memoryMB
	}

	if q.MaxRunningPods > 0 && runningCount >= q.MaxRunningPods {
		return fmt.Errorf("%w: max running pods (%d/%d) reached; wait for an idle Pod to stop or increase user quota",
			model.ErrUserQuotaExceeded, runningCount, q.MaxRunningPods)
	}
	podCPUs := m.effectiveCPULimit(pod)
	if q.MaxTotalCPUs > 0 && usedCPUs+podCPUs > q.MaxTotalCPUs {
		return fmt.Errorf("%w: aggregate CPU quota exceeded (%.2f + %.2f > %.2f cores)",
			model.ErrUserQuotaExceeded, usedCPUs, podCPUs, q.MaxTotalCPUs)
	}
	podMemMB := m.effectiveMemoryLimitMB(pod)
	if q.MaxTotalMemoryMB > 0 && usedMemMB+podMemMB > q.MaxTotalMemoryMB {
		return fmt.Errorf("%w: aggregate memory quota exceeded (%d + %d > %d MiB)",
			model.ErrUserQuotaExceeded, usedMemMB, podMemMB, q.MaxTotalMemoryMB)
	}
	return nil
}
