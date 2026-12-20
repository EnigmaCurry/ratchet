package sandbox

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/netip"
	"strings"

	"github.com/EnigmaCurry/ratchet/internal/model"
)

// firewallSidecarMemoryBytes caps the stateless ratchet-fw-<pod> network
// namespace sidecar at 64 MiB RAM.
const firewallSidecarMemoryBytes = 64 * 1024 * 1024

// nonPublicIPv4CIDRs lists all non-public, RFC1918 LAN, Tailscale/CGNAT,
// loopback, link-local/cloud-metadata, benchmarking, documentation, multicast,
// and reserved IPv4 ranges blocked by default in Standard egress mode.
var nonPublicIPv4CIDRs = []string{
	"0.0.0.0/8",
	"10.0.0.0/8",
	"100.64.0.0/10",
	"127.0.0.0/8",
	"169.254.0.0/16",
	"172.16.0.0/12",
	"192.0.0.0/24",
	"192.0.2.0/24",
	"192.168.0.0/16",
	"198.18.0.0/15",
	"198.51.100.0/24",
	"203.0.113.0/24",
	"224.0.0.0/4",
	"240.0.0.0/4",
}

// nonPublicIPv6CIDRs lists all non-public, unspecified, loopback, IPv4-mapped
// (::ffff:0:0/96 bypass protection), NAT64 well-known, discard, documentation,
// ULA (fc00::/7), link-local (fe80::/10), and multicast (ff00::/8) IPv6 ranges
// blocked by default in Standard egress mode.
var nonPublicIPv6CIDRs = []string{
	"::/128",
	"::1/128",
	"::ffff:0:0/96",
	"64:ff9b::/96",
	"100::/64",
	"2001:db8::/32",
	"fc00::/7",
	"fe80::/10",
	"ff00::/8",
}

const loadNftWrapperScript = `PATH=/usr/local/sbin:/usr/local/bin:/usr/sbin:/usr/bin:/sbin:/bin
export PATH
command -v nft >/dev/null 2>&1 || { echo "nftables (nft) not found in sandbox image; rebuild ratchet-sandbox:latest with just sandbox-image" >&2; exit 127; }
exec nft -f -
`

// BuildNftablesScript validates policy (failing closed on any invalid rule or
// mode) and renders an idempotent, atomic `nft -f -` ruleset for `table inet ratchet_fw`.
// Rule comments are NEVER interpolated into the generated script.
func BuildNftablesScript(policy model.PodEgressPolicy) (string, error) {
	norm, err := model.NormalizeAndValidateEgressPolicy(&policy)
	if err != nil {
		return "", err
	}

	var b strings.Builder
	b.WriteString("add table inet ratchet_fw\n")
	b.WriteString("flush table inet ratchet_fw\n\n")
	b.WriteString("table inet ratchet_fw {\n")
	b.WriteString("\tchain output {\n")
	b.WriteString("\t\ttype filter hook output priority 0; policy drop;\n")

	// 1. Loopback (keeps 127.0.0.1/::1 working for ServePodSSH, DialPodPort
	//    Preview, Pod-local CDP, and Docker embedded DNS 127.0.0.11 when allowed).
	//    Drop all traffic to 127.0.0.11 regardless of L4 protocol/port when DNS is
	//    disallowed: Docker's nat DOCKER_OUTPUT rewrites 127.0.0.11:53 to an
	//    ephemeral resolver port at priority -100 before filter output priority 0,
	//    and shared-netns processes could otherwise query that port directly.
	if (norm.Mode == model.EgressModeStrict && !norm.EffectiveAllowDNS()) || norm.Mode == model.EgressModeOffline {
		b.WriteString("\t\toifname \"lo\" ip daddr 127.0.0.11 drop\n")
	}
	b.WriteString("\t\toifname \"lo\" accept\n")

	if norm.Mode == model.EgressModeOffline {
		b.WriteString("\t\tdrop\n")
	} else {
		// 2. Conntrack return traffic & on-link IPv6 Neighbor Discovery (RFC 4861).
		//    Only `ct direction reply` established packets are auto-accepted so
		//    pre-existing outbound flows (`ct direction original`) re-evaluate
		//    immediately against live-reloaded deny/strict rules.
		b.WriteString("\t\tct state related accept\n")
		b.WriteString("\t\tct state established ct direction reply accept\n")
		b.WriteString("\t\tip6 hoplimit 255 icmpv6 type { nd-router-solicit, nd-neighbor-solicit, nd-neighbor-advert } accept\n")

		// 3. Explicit user DENY rules (evaluated BEFORE allow rules).
		for _, r := range norm.DenyRules {
			line, err := formatNftRule(r, "drop")
			if err != nil {
				return "", err
			}
			b.WriteString("\t\t")
			b.WriteString(line)
			b.WriteByte('\n')
		}

		// 4. Explicit user ALLOW rules (evaluated BEFORE default LAN/strict drop).
		for _, r := range norm.AllowRules {
			line, err := formatNftRule(r, "accept")
			if err != nil {
				return "", err
			}
			b.WriteString("\t\t")
			b.WriteString(line)
			b.WriteByte('\n')
		}

		// 5. Mode default policy.
		switch norm.Mode {
		case model.EgressModeStandard:
			b.WriteString("\t\tip daddr { ")
			b.WriteString(strings.Join(nonPublicIPv4CIDRs, ", "))
			b.WriteString(" } drop\n")
			b.WriteString("\t\tip6 daddr { ")
			b.WriteString(strings.Join(nonPublicIPv6CIDRs, ", "))
			b.WriteString(" } drop\n")
			b.WriteString("\t\taccept\n")
		case model.EgressModeStrict:
			b.WriteString("\t\tdrop\n")
		}
	}

	b.WriteString("\t}\n\n")
	b.WriteString("\tchain forward {\n")
	b.WriteString("\t\ttype filter hook forward priority 0; policy drop;\n")
	b.WriteString("\t}\n")
	b.WriteString("}\n")
	return b.String(), nil
}

func formatNftRule(r model.EgressRule, verdict string) (string, error) {
	if verdict != "accept" && verdict != "drop" {
		return "", fmt.Errorf("invalid nft verdict %q", verdict)
	}

	var parts []string
	var hasAddr bool
	var isV4 bool
	if r.CIDR != "" {
		pfx, err := netip.ParsePrefix(r.CIDR)
		if err != nil || !pfx.IsValid() || pfx.Addr().Zone() != "" {
			return "", fmt.Errorf("invalid canonical cidr %q", r.CIDR)
		}
		pfx = pfx.Masked()
		hasAddr = true
		if pfx.Addr().Is4() {
			isV4 = true
			parts = append(parts, "ip daddr "+pfx.String())
		} else {
			parts = append(parts, "ip6 daddr "+pfx.String())
		}
	}

	switch r.Protocol {
	case "", model.EgressProtoAny:
		if r.Port != 0 || r.PortEnd != 0 {
			return "", fmt.Errorf("port not permitted with protocol any")
		}
		if !hasAddr {
			return "", fmt.Errorf("catch-all rule without cidr or protocol is not permitted")
		}
	case model.EgressProtoTCP, model.EgressProtoUDP:
		if r.Port < 0 || r.Port > 65535 || r.PortEnd < 0 || r.PortEnd > 65535 {
			return "", fmt.Errorf("port out of range")
		}
		if r.Port == 0 {
			parts = append(parts, "meta l4proto "+r.Protocol)
		} else if r.PortEnd > r.Port {
			parts = append(parts, fmt.Sprintf("%s dport %d-%d", r.Protocol, r.Port, r.PortEnd))
		} else {
			parts = append(parts, fmt.Sprintf("%s dport %d", r.Protocol, r.Port))
		}
	case model.EgressProtoICMP:
		if r.Port != 0 || r.PortEnd != 0 {
			return "", fmt.Errorf("port not permitted with protocol icmp")
		}
		if !hasAddr {
			parts = append(parts, "meta l4proto { icmp, ipv6-icmp }")
		} else if isV4 {
			parts = append(parts, "meta l4proto icmp")
		} else {
			parts = append(parts, "meta l4proto ipv6-icmp")
		}
	default:
		return "", fmt.Errorf("unsupported protocol %q", r.Protocol)
	}

	parts = append(parts, verdict)
	return strings.Join(parts, " "), nil
}

func egressPolicyCacheKey(norm model.PodEgressPolicy) string {
	b, err := json.Marshal(norm)
	if err != nil {
		return ""
	}
	return string(b)
}

func (m *SandboxManager) loadPodFirewallRules(ctx context.Context, fwContainerID string, policy model.PodEgressPolicy) error {
	script, err := BuildNftablesScript(policy)
	if err != nil {
		return fmt.Errorf("sandbox: build nftables script: %w", err)
	}
	execID, err := m.docker.CreateExec(ctx, fwContainerID, ExecConfig{
		AttachStdin:  true,
		AttachStdout: true,
		AttachStderr: true,
		WorkingDir:   "/",
		User:         sandboxRootUserSpec,
		Cmd:          []string{"sh", "-c", loadNftWrapperScript},
	})
	if err != nil {
		return fmt.Errorf("sandbox: create firewall nft exec: %w", err)
	}
	stdout, stderr, code, err := m.docker.StartExecAttached(ctx, execID, strings.NewReader(script))
	if err != nil {
		return fmt.Errorf("sandbox: apply firewall nft rules: %w", err)
	}
	if code != 0 {
		detail := strings.TrimSpace(string(stderr))
		if detail == "" {
			detail = strings.TrimSpace(string(stdout))
		}
		if detail != "" {
			return fmt.Errorf("sandbox: nftables load failed (exit %d): %s", code, detail)
		}
		return fmt.Errorf("sandbox: nftables load failed (exit %d)", code)
	}
	return nil
}

func (m *SandboxManager) bootFirewallSidecarLocked(
	ctx context.Context,
	ps *podState,
	pod model.Pod,
	netName string,
	rt RuntimeInfo,
	policy model.PodEgressPolicy,
	policyKey string,
) (string, error) {
	fwName := PodFirewallContainerName(pod)
	// The sidecar runs as root with NET_ADMIN, so it always runs the
	// operator's sandbox image, never the Pod's own (tenant-chosen) base, and
	// replaces the image's ENTRYPOINT: nothing from a tenant image runs with
	// those rights, and the nft/sh it execs are the operator's binaries.
	fwImage := m.firewallSidecarImage()
	fwCfg := ContainerCreateConfig{
		Image:      fwImage,
		Hostname:   PodHostname(pod),
		WorkingDir: "/",
		Entrypoint: []string{"sleep"},
		Cmd:        []string{"infinity"},
		User:       sandboxRootUserSpec,
		HostConfig: HostConfig{
			Init:           rt.UseInit(),
			NetworkMode:    netName,
			CapDrop:        []string{"ALL"},
			CapAdd:         []string{"NET_ADMIN"},
			ReadonlyRootfs: true,
			Memory:         firewallSidecarMemoryBytes,
			MemorySwap:     rt.MemorySwapFor(firewallSidecarMemoryBytes),
		},
	}

	fwID, err := m.docker.CreateContainer(ctx, fwName, fwCfg)
	if errors.Is(err, ErrNotFound) {
		if perr := m.docker.PullImage(ctx, fwImage); perr != nil {
			return "", fmt.Errorf("pull firewall image %q: %w", fwImage, perr)
		}
		fwID, err = m.docker.CreateContainer(ctx, fwName, fwCfg)
	}
	if err != nil {
		return "", fmt.Errorf("create firewall container: %w", err)
	}
	if err := m.docker.StartContainer(ctx, fwID); err != nil {
		_ = m.docker.RemoveContainer(ctx, fwID, true)
		_ = m.docker.RemoveContainer(ctx, fwName, true)
		return "", fmt.Errorf("start firewall container: %w", err)
	}
	// Fail closed: load nftables rules BEFORE starting the unprivileged Pod container.
	if err := m.loadPodFirewallRules(ctx, fwID, policy); err != nil {
		_ = m.docker.RemoveContainer(ctx, fwID, true)
		_ = m.docker.RemoveContainer(ctx, fwName, true)
		return "", err
	}
	ps.fwContainerID = fwID
	ps.fwPolicyJSON = policyKey
	return fwID, nil
}

// firewallSidecarImage is the image the ratchet-fw sidecar runs: the
// operator-configured sandbox image (RATCHET_SANDBOX_IMAGE), whatever image
// the Pod itself names.
func (m *SandboxManager) firewallSidecarImage() string {
	return m.operatorSandboxImage()
}

// removePodFirewallLocked best-effort removes the Pod's ratchet-fw sidecar
// container (by name and cached ID) and clears cached firewall state on ps.
// Caller must hold ps.mu.
func (m *SandboxManager) removePodFirewallLocked(ctx context.Context, ps *podState, pod model.Pod) {
	if strings.TrimSpace(podResourceKey(pod)) != "" {
		_ = m.docker.RemoveContainer(ctx, PodFirewallContainerName(pod), true)
	}
	if ps != nil {
		if ps.fwContainerID != "" {
			_ = m.docker.RemoveContainer(ctx, ps.fwContainerID, true)
		}
		ps.fwContainerID = ""
		ps.fwPolicyJSON = ""
	}
}

// ApplyPodFirewall applies pod.EgressPolicy to a running Pod atomically in
// place when the Pod stays within {standard, strict}, or signals needsReset=true
// when a running Pod crosses the offline (Internal: true) network boundary so
// the server can close active tunnels and call ResetPodVM. When the Pod is
// sleeping/reaped, it updates cached Pod state and returns (false, false, nil).
func (m *SandboxManager) ApplyPodFirewall(ctx context.Context, pod model.Pod) (liveReloaded bool, needsReset bool, err error) {
	if podKey(pod) == "" {
		return false, false, errors.New("sandbox: pod id/slug required")
	}
	policy, err := model.NormalizeAndValidateEgressPolicy(pod.EgressPolicy)
	if err != nil {
		return false, false, err
	}
	if pod.Encrypted {
		if locked, _ := m.podLockState(pod); locked {
			return false, false, model.ErrPodLocked
		}
	}

	ps := m.getPodState(podKey(pod))
	ps.mu.Lock()
	defer ps.mu.Unlock()
	prevPod := ps.pod
	ps.pod = pod
	defer func() {
		if err != nil {
			ps.pod = prevPod
		}
	}()

	insp, err := m.docker.InspectContainer(ctx, PodContainerName(pod))
	if errors.Is(err, ErrNotFound) || (err == nil && !insp.State.Running) {
		if err == nil && insp != nil && insp.ID != "" {
			_ = m.docker.RemoveContainer(ctx, insp.ID, true)
		}
		if ps.containerID != "" {
			_ = m.docker.RemoveContainer(ctx, ps.containerID, true)
		}
		_ = m.docker.RemoveContainer(ctx, PodContainerName(pod), true)
		ps.containerID = ""
		m.removePodFirewallLocked(ctx, ps, pod)
		m.clearRunningPod(pod)
		ps.idleSince = nil
		resetStatsLocked(ps)
		// If a dormant bridge network exists with the opposite Internal mode,
		// remove it now so next boot creates the network with the new mode.
		netName := PodNetworkName(pod)
		wantInternal := policy.Mode == model.EgressModeOffline
		if netInsp, nerr := m.docker.InspectNetwork(ctx, netName); nerr == nil && netInsp.Internal != wantInternal {
			_ = m.docker.RemoveNetwork(ctx, netName)
		}
		return false, false, nil
	}
	if err != nil {
		return false, false, err
	}
	ps.containerID = insp.ID

	netName := PodNetworkName(pod)
	if policy.Mode == model.EgressModeOffline {
		netInsp, nerr := m.docker.InspectNetwork(ctx, netName)
		if onNetwork(insp, netName) && nerr == nil && netInsp.Internal {
			m.removePodFirewallLocked(ctx, ps, pod)
			return true, false, nil
		}
		return false, true, nil
	}

	// Target mode is standard or strict: verify network is external and
	// ratchet-pod shares a running ratchet-fw sidecar network namespace.
	if netInsp, nerr := m.docker.InspectNetwork(ctx, netName); nerr == nil && netInsp.Internal {
		return false, true, nil
	}
	fwName := PodFirewallContainerName(pod)
	fwInsp, fwErr := m.docker.InspectContainer(ctx, fwName)
	// A sidecar not built from the operator's image (one made before the
	// sidecar stopped using the Pod's image) is never exec'd into as root:
	// the reset recreates it from the operator's image.
	if fwErr != nil || !fwInsp.State.Running || insp.HostConfig.NetworkMode != "container:"+fwInsp.ID || !sameImageRef(fwInsp.Config.Image, m.firewallSidecarImage()) {
		return false, true, nil
	}

	if err := m.loadPodFirewallRules(ctx, fwInsp.ID, policy); err != nil {
		return false, false, err
	}
	ps.fwContainerID = fwInsp.ID
	ps.fwPolicyJSON = egressPolicyCacheKey(policy)
	return true, false, nil
}
