package sandbox

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net/netip"
	"slices"
	"strings"
	"time"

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

// nftRefused is the line on stdout that loadNftWrapperScript ends a load with that has failed.
const nftRefused = "ratchet-nft-refused"

const loadNftWrapperScript = `PATH=/usr/local/sbin:/usr/local/bin:/usr/sbin:/usr/bin:/sbin:/bin
export PATH
refused() { printf '%s\n' ` + nftRefused + `; exit "$1"; }
command -v nft >/dev/null 2>&1 || { echo "nftables (nft) not found in sandbox image; rebuild ratchet-sandbox:latest with just sandbox-image" >&2; refused 127; }
nft -f - || refused "$?"
`

// BuildNftablesScript validates policy (failing closed on any invalid rule or
// mode) and renders an idempotent, atomic `nft -f -` ruleset for `table inet ratchet_fw`.
// Rule comments are NEVER interpolated into the generated script. It is
// BuildNftablesScriptWithResolvers with no engine DNS resolvers.
func BuildNftablesScript(policy model.PodEgressPolicy) (string, error) {
	return BuildNftablesScriptWithResolvers(policy, nil)
}

// BuildNftablesScriptWithResolvers is BuildNftablesScript with the Pod's
// engine DNS resolver addresses. Docker's embedded DNS (127.0.0.11) is
// handled by the loopback rule; Podman's network gateway resolvers (e.g.
// 10.89.x.1 for aardvark-dns) are allowlisted here. resolvers are sanitized
// and, in Standard mode or Strict mode with DNS allowed, emitted as
// `ip/ip6 daddr <resolver> udp/tcp dport 53 accept` rules AFTER the user's
// explicit deny/allow rules and BEFORE the mode's default drop, so an
// explicit user deny of port 53 or a resolver CIDR always wins.
func BuildNftablesScriptWithResolvers(policy model.PodEgressPolicy, resolvers []netip.Addr) (string, error) {
	norm, err := model.NormalizeAndValidateEgressPolicy(&policy)
	if err != nil {
		return "", err
	}
	dnsResolvers := sanitizeResolvers(resolvers)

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

		// 5. Engine DNS resolver rules: allowlist the Pod's DNS server(s) on
		//    udp/tcp 53. Emitted AFTER the user's explicit deny/allow rules so
		//    an explicit user deny of port 53 or a resolver CIDR always wins,
		//    and BEFORE the mode's default drop. Standard always allows DNS;
		//    Strict allows it only when EffectiveAllowDNS(); Offline emits none.
		if norm.Mode == model.EgressModeStandard || (norm.Mode == model.EgressModeStrict && norm.EffectiveAllowDNS()) {
			for _, r := range dnsResolvers {
				fam := "ip "
				if !r.Is4() {
					fam = "ip6 "
				}
				b.WriteString("\t\t")
				b.WriteString(fam)
				b.WriteString("daddr ")
				b.WriteString(r.String())
				b.WriteString(" udp dport 53 accept\n")
				b.WriteString("\t\t")
				b.WriteString(fam)
				b.WriteString("daddr ")
				b.WriteString(r.String())
				b.WriteString(" tcp dport 53 accept\n")
			}
		}

		// 6. Mode default policy.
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

// maxResolverAddrs caps the number of engine DNS resolver addresses emitted
// into the firewall ruleset (and thus the script size and rule count).
const maxResolverAddrs = 8

// sanitizeResolvers canonicalizes engine DNS resolver addresses for the
// firewall script: each is unmapped (::ffff:a.b.c.d -> a.b.c.d) and
// zone-stripped; invalid, unspecified, loopback and multicast addresses are
// dropped (loopback is already allowed by the lo rule); the rest are
// deduplicated, sorted deterministically (netip.Addr.Compare), and capped at
// maxResolverAddrs.
func sanitizeResolvers(resolvers []netip.Addr) []netip.Addr {
	seen := make(map[netip.Addr]bool, len(resolvers))
	out := make([]netip.Addr, 0, len(resolvers))
	for _, a := range resolvers {
		a = a.Unmap().WithZone("")
		if !a.IsValid() || a.IsUnspecified() || a.IsLoopback() || a.IsMulticast() {
			continue
		}
		if seen[a] {
			continue
		}
		seen[a] = true
		out = append(out, a)
	}
	slices.SortFunc(out, func(x, y netip.Addr) int { return x.Compare(y) })
	if len(out) > maxResolverAddrs {
		out = out[:maxResolverAddrs]
	}
	return out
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

// firewallLoadHeader begins the script of the load with the given ID. The kernel carries out a
// script as a whole or not at all, and not at all if the chain that it creates first is there.
// So this one leaves the chains of the loads that were given up: if the engine carries one of
// those out only later, that changes nothing.
func firewallLoadHeader(id string, givenUp []string) string {
	var b strings.Builder
	b.WriteString("add table inet ratchet_loads\n")
	for _, g := range givenUp {
		b.WriteString("add chain inet ratchet_loads load_" + g + "\n")
	}
	b.WriteString("create chain inet ratchet_loads load_" + id + "\n")
	b.WriteString("delete chain inet ratchet_loads load_" + id + "\n\n")
	return b.String()
}

// loadPodFirewallRules loads the rules of policy. givenUp is true if the engine can still do
// so after this has failed. That is so for every failure once the engine was asked to start the
// script, but one: the script itself says that nft refused it, or is missing (nftRefused).
// Nothing less shows that it has ended. A stream that a proxy cuts can look like one that came
// to its end, and the status of an exec that has not ended, or not run, can be anything.
func (m *SandboxManager) loadPodFirewallRules(ctx context.Context, fwContainerID string, policy model.PodEgressPolicy, header string) (givenUp bool, err error) {
	var resolvers []netip.Addr
	if m.RuntimeInfo(ctx).IsPodman() {
		resolvers = m.discoverPodmanResolvers(ctx, fwContainerID)
	}
	script, err := BuildNftablesScriptWithResolvers(policy, resolvers)
	if err != nil {
		return false, fmt.Errorf("sandbox: build nftables script: %w", err)
	}
	ec := rootShellExec(loadNftWrapperScript)
	ec.AttachStdin, ec.AttachStdout, ec.AttachStderr = true, true, true
	execID, err := m.docker.CreateExec(ctx, fwContainerID, ec)
	if err != nil {
		return false, fmt.Errorf("sandbox: create firewall nft exec: %w", err)
	}
	stdout, stderr, code, err := m.docker.StartExecAttached(ctx, execID, strings.NewReader(header+script))
	if err != nil {
		return true, fmt.Errorf("sandbox: apply firewall nft rules: %w", err)
	}
	if code != 0 {
		said, refused := strings.CutSuffix(strings.TrimSpace(string(stdout)), nftRefused)
		detail := strings.TrimSpace(string(stderr))
		if detail == "" {
			detail = strings.TrimSpace(said)
		}
		if detail != "" {
			return !refused, fmt.Errorf("sandbox: nftables load failed (exit %d): %s", code, detail)
		}
		return !refused, fmt.Errorf("sandbox: nftables load failed (exit %d)", code)
	}
	err = checkRootExec(ec, stdout, "nftables load")
	return err != nil, err
}

// hasFirewall reports whether the rules of policy are known to be loaded in the sidecar fw.
func (ps *podState) hasFirewall(fw *ContainerInspect, policy model.PodEgressPolicy) bool {
	return ps.fwContainerID == fw.ID && ps.fwStartedAt == fw.State.StartedAt && ps.fwPolicyJSON == egressPolicyCacheKey(policy)
}

// firewallLoadsGivenUpMax is how many loads are given up in one sidecar before it is replaced.
// Each load has to name them all, and any that is forgotten could still be carried out, so only
// a new sidecar, for which they mean nothing, starts afresh.
var firewallLoadsGivenUpMax = 100

// firewallSpentLocked reports whether nothing is loaded into pod's sidecar fw any more, so that
// it has to be replaced with the Pod's container, and logs it. Caller must hold ps.mu.
func (ps *podState) firewallSpentLocked(pod model.Pod, fw *ContainerInspect) bool {
	if ps.fwGivenUpIn != fw.ID || len(ps.fwGivenUp) < firewallLoadsGivenUpMax {
		return false
	}
	log.Printf("ratchet [WARN] Pod %q: its container and firewall sidecar are replaced, which ends what runs in it: %d loads of firewall rules into the sidecar did not come to an end that Ratchet has seen", podKey(pod), len(ps.fwGivenUp))
	return true
}

// loadFirewallLocked loads the rules of policy into the Pod's sidecar and remembers them as
// those in force. If that fails, it is not known which are: the engine can have loaded them
// although its answer did not come, or do so later, but not after the next load that succeeds.
// Caller must hold ps.mu.
func (m *SandboxManager) loadFirewallLocked(ctx context.Context, ps *podState, fw *ContainerInspect, policy model.PodEgressPolicy) error {
	ps.fwContainerID, ps.fwStartedAt, ps.fwPolicyJSON = fw.ID, fw.State.StartedAt, ""
	if ps.fwGivenUpIn != fw.ID {
		ps.fwGivenUpIn, ps.fwGivenUp = fw.ID, nil
	}
	id := randomHex(8)
	givenUp, err := m.loadPodFirewallRules(ctx, fw.ID, policy, firewallLoadHeader(id, ps.fwGivenUp))
	if givenUp {
		ps.fwGivenUp = append(ps.fwGivenUp, id)
	}
	if err != nil {
		return err
	}
	ps.fwPolicyJSON = egressPolicyCacheKey(policy)
	return nil
}

// podmanResolverDiscoveryScript reads the network resolver configuration from
// inside the firewall sidecar: only a non-symlink regular file owned by 0:0,
// capped at 4096 bytes. Podman's aardvark-dns (or a pasta/slirp4netns
// forwarder when DNS is disabled) writes the nameserver(s) there; the sidecar
// runs the operator's read-only image as root, so a tenant cannot replace the
// file, and the guards defend against a symlink/FIFO swap anyway.
const podmanResolverDiscoveryScript = `if [ ! -L /etc/resolv.conf ] && [ -f /etc/resolv.conf ] && [ "$(stat -c '%u:%g' /etc/resolv.conf 2>/dev/null)" = "0:0" ]; then head -c 4096 /etc/resolv.conf; fi`

// discoverPodmanResolvers returns the DNS resolver addresses a Podman Pod's
// firewall sidecar must be allowed to reach: the network gateway(s) reported
// by container inspect, plus any `nameserver` lines from /etc/resolv.conf
// inside the sidecar. It is best-effort: any failure leaves those resolvers
// out, so the firewall fails closed (DNS is dropped) rather than opening a
// hole on unverified addresses.
func (m *SandboxManager) discoverPodmanResolvers(ctx context.Context, fwContainerID string) []netip.Addr {
	var resolvers []netip.Addr
	if insp, err := m.docker.InspectContainer(ctx, fwContainerID); err == nil && insp != nil {
		resolvers = appendAddrIfValid(resolvers, insp.NetworkSettings.Gateway)
		resolvers = appendAddrIfValid(resolvers, insp.NetworkSettings.IPv6Gateway)
		for _, nw := range insp.NetworkSettings.Networks {
			resolvers = appendAddrIfValid(resolvers, nw.Gateway)
			resolvers = appendAddrIfValid(resolvers, nw.IPv6Gateway)
		}
	}
	resolvers = append(resolvers, m.podmanResolvConfResolvers(ctx, fwContainerID)...)
	return resolvers
}

// appendAddrIfValid parses raw as a single IP address and appends it to addrs
// when it is non-empty and valid.
func appendAddrIfValid(addrs []netip.Addr, raw string) []netip.Addr {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return addrs
	}
	if a, err := netip.ParseAddr(raw); err == nil {
		return append(addrs, a)
	}
	return addrs
}

// podmanResolvConfResolvers runs podmanResolverDiscoveryScript in the sidecar
// and parses the `nameserver <ip>` lines it prints. It never fails the boot:
// a missing, tampered or unreadable resolv.conf just yields no resolvers.
func (m *SandboxManager) podmanResolvConfResolvers(ctx context.Context, fwContainerID string) []netip.Addr {
	ec := rootShellExec(podmanResolverDiscoveryScript)
	ec.AttachStdout = true
	execID, err := m.docker.CreateExec(ctx, fwContainerID, ec)
	if err != nil {
		return nil
	}
	stdout, _, code, err := m.docker.StartExecAttached(ctx, execID, nil)
	if err != nil || code != 0 {
		return nil
	}
	if checkRootExec(ec, stdout, "podman resolv.conf") != nil {
		return nil
	}
	return parseNameserverAddrs(string(stdout))
}

// parseNameserverAddrs extracts the addresses of `nameserver <ip>` lines.
func parseNameserverAddrs(s string) []netip.Addr {
	var addrs []netip.Addr
	for _, line := range strings.Split(s, "\n") {
		fields := strings.Fields(line)
		if len(fields) >= 2 && fields[0] == "nameserver" {
			if a, err := netip.ParseAddr(fields[1]); err == nil {
				addrs = append(addrs, a)
			}
		}
	}
	return addrs
}

// firewallSidecarRole is the sidecar's ratchet.role label.
const firewallSidecarRole = "firewall"

func (m *SandboxManager) bootFirewallSidecarLocked(
	ctx context.Context,
	ps *podState,
	pod model.Pod,
	netName string,
	rt RuntimeInfo,
	policy model.PodEgressPolicy,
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
		Labels:     map[string]string{"ratchet.pod": podResourceKey(pod), "ratchet.role": firewallSidecarRole},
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
	// Like other removals, one after a failure has its own time and goes on without the
	// client (removalContext).
	discard := func() {
		rctx, cancel := removalContext(ctx)
		defer cancel()
		_ = m.docker.RemoveContainer(rctx, fwID, true)
		_ = m.docker.RemoveContainer(rctx, fwName, true)
	}
	if err := m.docker.StartContainer(ctx, fwID); err != nil {
		discard()
		return "", fmt.Errorf("start firewall container: %w", err)
	}
	fw, err := m.docker.InspectContainer(ctx, fwID)
	if err != nil {
		discard()
		return "", fmt.Errorf("inspect firewall container: %w", err)
	}
	// Fail closed: load nftables rules BEFORE starting the unprivileged Pod container.
	if err := m.loadFirewallLocked(ctx, ps, fw, policy); err != nil {
		discard()
		return "", err
	}
	return fwID, nil
}

// firewallSidecarImage is the image the ratchet-fw sidecar runs: the
// operator-configured sandbox image (RATCHET_SANDBOX_IMAGE), whatever image
// the Pod itself names.
func (m *SandboxManager) firewallSidecarImage() string {
	return m.operatorSandboxImage()
}

// removePodFirewallLocked best-effort removes the Pod's ratchet-fw sidecar
// container (by name and cached ID) and clears cached firewall state on ps,
// but for the ID of one that can still be there.
// Like the Pod's containers, it goes although the client left (removalContext).
// Caller must hold ps.mu.
func (m *SandboxManager) removePodFirewallLocked(ctx context.Context, ps *podState, pod model.Pod) error {
	ctx, cancel := removalContext(ctx)
	defer cancel()
	var kept error
	if strings.TrimSpace(podResourceKey(pod)) != "" {
		// By name only if it is not, and cannot be, another instance's
		// (backlog #135): the error of that is returned (notOurs).
		if err := m.removeOwnedContainer(ctx, kindFirewall, PodFirewallContainerName(pod)); notOurs(err) {
			kept = err
		}
	}
	if ps != nil {
		left := ""
		if ps.fwContainerID != "" {
			if err := m.removeOwnedContainer(ctx, kindFirewall, ps.fwContainerID); err != nil && !errors.Is(err, ErrForeignInstance) {
				left = ps.fwContainerID // for the next removal
				if errors.Is(err, errOwnerUnknown) {
					kept = cmp.Or(kept, err)
				}
			}
		}
		ps.fwContainerID, ps.fwStartedAt, ps.fwPolicyJSON = left, "", ""
	}
	return kept
}

// readFirewallLocked reads the firewall policy that is stored for pod, and remembers it as the
// one read last. known is false if there is no SetPodLookup. Caller must hold ps.mu.
func (m *SandboxManager) readFirewallLocked(ctx context.Context, ps *podState, pod model.Pod) (policy *model.PodEgressPolicy, known bool, err error) {
	m.quotaMu.RLock()
	lookup := m.podLookup
	m.quotaMu.RUnlock()
	if lookup == nil {
		return nil, false, nil
	}
	stored, err := lookup(ctx, pod.ID)
	if err != nil {
		return nil, false, err
	}
	ps.firewall = &stored.EgressPolicy
	return stored.EgressPolicy, true, nil
}

// firewallReapplyTimeout bounds the engine calls of PodFirewallTakenBack.
var firewallReapplyTimeout = 30 * time.Second

// PodFirewallTakenBack makes the policy that is stored again, that of pod, the one read last,
// and applies it to a running Pod, whose container can have the one that failed. It leaves a
// container alone that has the restored policy, and a Pod for which another one was stored
// since: that is its request's to apply. needsReset is as in ApplyPodFirewall, and true also if
// the container can have other rules and the engine does not let it look. If the store
// cannot be read by now, only the policy that failed is replaced as the one read last, since
// another one is newer, and nothing is applied.
func (m *SandboxManager) PodFirewallTakenBack(ctx context.Context, pod model.Pod, failed *model.PodEgressPolicy) (needsReset bool, err error) {
	ps := m.getPodState(podKey(pod))
	ctx, unlock := ps.lock(ctx)
	defer unlock()
	ctx, cancel := context.WithTimeout(ctx, firewallReapplyTimeout)
	defer cancel()
	stored, known, err := m.readFirewallLocked(ctx, ps, pod)
	if err != nil {
		if ps.firewall != nil && model.EqualEgressPolicy(*ps.firewall, failed) {
			ps.firewall = &pod.EgressPolicy
		}
		return false, fmt.Errorf("read the Pod's stored firewall policy: %w", err)
	}
	if known && !model.EqualEgressPolicy(stored, pod.EgressPolicy) {
		return false, nil
	}
	if locked, _ := m.podLockState(pod); locked {
		return false, nil // and its container goes
	}
	policy, err := model.NormalizeAndValidateEgressPolicy(pod.EgressPolicy)
	if err != nil {
		return false, err
	}
	for range firewallLooks {
		_, needsReset, err = m.applyFirewallLocked(ctx, ps, pod, policy, true)
		if look := (*firewallLookError)(nil); !errors.As(err, &look) || ps.keptFirewall(policy) {
			return needsReset, err
		}
	}
	log.Printf("ratchet [WARN] Pod %q: it is reset, because it can have another firewall policy than the stored one: %v", podKey(pod), err)
	return true, nil
}

// firewallLooks is how often PodFirewallTakenBack looks at a Pod that can have other rules than
// it should, before it wants a reset without having seen it.
const firewallLooks = 3

// firewallLookError is a look at what a Pod runs that the engine did not answer.
type firewallLookError struct {
	at  string
	err error
}

func (e *firewallLookError) Error() string { return "inspect " + e.at + ": " + e.err.Error() }
func (e *firewallLookError) Unwrap() error { return e.err }

// keptFirewall reports whether the Pod had the rules of policy when its container was used or
// changed last. An offline one has no sidecar.
func (ps *podState) keptFirewall(policy model.PodEgressPolicy) bool {
	if policy.Mode == model.EgressModeOffline {
		return ps.fwContainerID == ""
	}
	return ps.fwPolicyJSON == egressPolicyCacheKey(policy)
}

// withStoredFirewallLocked returns pod with the firewall policy that is stored for it, for a
// use of its container. The caller's can be older: a turn has the Pod from its start. If it
// cannot be read, it is the one read last or, if that has a less strict mode or none was, the
// caller's. Caller must hold ps.mu.
func (m *SandboxManager) withStoredFirewallLocked(ctx context.Context, ps *podState, pod model.Pod) model.Pod {
	stored, known, err := m.readFirewallLocked(ctx, ps, pod)
	switch {
	case known:
		pod.EgressPolicy = stored
	case err == nil:
	case ps.firewall != nil && egressStrictness(pod.EgressPolicy) <= egressStrictness(*ps.firewall):
		log.Printf("ratchet [WARN] Pod %q: its stored firewall policy could not be read, so the one read last is used: %v", podKey(pod), err)
		pod.EgressPolicy = *ps.firewall
	case ps.firewall != nil:
		log.Printf("ratchet [WARN] Pod %q: its stored firewall policy could not be read, so one is used that can be older than it, but is stricter than the one read last: %v", podKey(pod), err)
	default:
		log.Printf("ratchet [WARN] Pod %q: its stored firewall policy could not be read, now or before, so one is used that can be older than it: %v", podKey(pod), err)
	}
	return pod
}

// egressStrictness orders policies by their mode: standard, strict, offline.
func egressStrictness(p *model.PodEgressPolicy) int {
	policy, err := model.NormalizeAndValidateEgressPolicy(p)
	if err != nil {
		return 3 // nothing starts with it
	}
	return slices.Index([]string{model.EgressModeStandard, model.EgressModeStrict, model.EgressModeOffline}, policy.Mode)
}

// ApplyPodFirewall applies pod.EgressPolicy to a running Pod atomically in
// place when the Pod stays within {standard, strict}, or signals needsReset=true
// when a running Pod crosses the offline (Internal: true) network boundary so
// the server can close active tunnels and call ResetPodVM. When the Pod is
// sleeping/reaped, it updates cached Pod state and returns (false, false, nil).
//
// The policy must be the stored one. If another one is, it is that request's to apply, and
// this returns ErrFirewallChanged; if that cannot be told, the store's error.
func (m *SandboxManager) ApplyPodFirewall(ctx context.Context, pod model.Pod) (liveReloaded bool, needsReset bool, err error) {
	if podKey(pod) == "" {
		return false, false, errors.New("sandbox: pod id/slug required")
	}
	if pod.Encrypted {
		if locked, _ := m.podLockState(pod); locked {
			return false, false, model.ErrPodLocked
		}
	}

	ps := m.getPodState(podKey(pod))
	ctx, unlock := ps.lock(ctx)
	defer unlock()
	policy, err := model.NormalizeAndValidateEgressPolicy(pod.EgressPolicy)
	if err != nil {
		return false, false, err
	}
	stored, known, err := m.readFirewallLocked(ctx, ps, pod)
	if err != nil {
		return false, false, fmt.Errorf("read the Pod's stored firewall policy: %w", err)
	}
	if known && !model.EqualEgressPolicy(stored, &policy) {
		return false, false, model.ErrFirewallChanged
	}
	return m.applyFirewallLocked(ctx, ps, pod, policy, false)
}

// applyFirewallLocked makes the Pod's container, if it runs, have policy, which is that of pod.
// With ifNeeded it leaves one alone whose rules are known to be those. Caller must hold ps.mu.
func (m *SandboxManager) applyFirewallLocked(ctx context.Context, ps *podState, pod model.Pod, policy model.PodEgressPolicy, ifNeeded bool) (liveReloaded bool, needsReset bool, err error) {
	prevPod := ps.pod
	ps.pod = pod
	defer func() {
		if err != nil {
			ps.pod = prevPod
		}
	}()

	insp, err := m.docker.InspectContainer(ctx, PodContainerName(pod))
	if err == nil {
		// Never another instance's Pod (backlog #135).
		if ferr := m.foreignResource(kindPodContainer, PodContainerName(pod), insp.Config.Labels); ferr != nil {
			return false, false, ferr
		}
	}
	if errors.Is(err, ErrNotFound) || (err == nil && !insp.State.Running) {
		var stale string
		if err == nil && insp != nil {
			stale = insp.ID
		}
		_ = m.dropContainerLocked(ctx, ps, pod, stale)
		m.removePodFirewallLocked(ctx, ps, pod)
		ps.idleSince = nil
		resetStatsLocked(ps)
		// If a dormant bridge network exists with the opposite Internal mode,
		// remove it now so next boot creates the network with the new mode.
		netName := PodNetworkName(pod)
		wantInternal := policy.Mode == model.EgressModeOffline
		if netInsp, nerr := m.docker.InspectNetwork(ctx, netName); nerr == nil && netInsp.Internal != wantInternal && m.foreignResource(kindPodNetwork, netName, netInsp.Labels) == nil {
			_ = m.docker.RemoveNetwork(ctx, netName)
		}
		return false, false, nil
	}
	if err != nil {
		return false, false, &firewallLookError{"container", err}
	}
	ps.containerID = insp.ID

	// A reset ends what runs in the Pod. A look that got no answer does not say that it is
	// needed.
	netName := PodNetworkName(pod)
	netInsp, nerr := m.docker.InspectNetwork(ctx, netName)
	if nerr != nil && !errors.Is(nerr, ErrNotFound) {
		return false, false, &firewallLookError{"network", nerr}
	}
	if policy.Mode == model.EgressModeOffline {
		if onNetwork(insp, netName) && nerr == nil && netInsp.Internal {
			m.removePodFirewallLocked(ctx, ps, pod)
			return true, false, nil
		}
		return false, true, nil
	}

	// Target mode is standard or strict: verify network is external and
	// ratchet-pod shares a running ratchet-fw sidecar network namespace.
	if nerr == nil && netInsp.Internal {
		return false, true, nil
	}
	fwName := PodFirewallContainerName(pod)
	fwInsp, fwErr := m.docker.InspectContainer(ctx, fwName)
	if fwErr != nil && !errors.Is(fwErr, ErrNotFound) {
		return false, false, &firewallLookError{"firewall container", fwErr}
	}
	if fwErr == nil {
		// Never exec as root into another instance's sidecar (backlog #135).
		if ferr := m.foreignResource(kindFirewall, fwName, fwInsp.Config.Labels); ferr != nil {
			return false, false, ferr
		}
	}
	if ifNeeded && fwErr == nil && fwInsp.State.Running && insp.HostConfig.NetworkMode == "container:"+fwInsp.ID && ps.hasFirewall(fwInsp, policy) {
		return true, false, nil
	}
	// A sidecar not built from the operator's image (one made before the
	// sidecar stopped using the Pod's image) is never exec'd into as root:
	// the reset recreates it from the operator's image.
	if fwErr != nil || !fwInsp.State.Running || insp.HostConfig.NetworkMode != "container:"+fwInsp.ID || !sameImageRef(fwInsp.Config.Image, m.firewallSidecarImage()) || ps.firewallSpentLocked(pod, fwInsp) {
		return false, true, nil
	}

	if err := m.loadFirewallLocked(ctx, ps, fwInsp, policy); err != nil {
		return false, false, err
	}
	return true, false, nil
}
