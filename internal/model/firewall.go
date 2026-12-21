package model

import (
	"fmt"
	"net/netip"
	"reflect"
	"strings"
	"unicode"
	"unicode/utf8"
)

// Pod egress firewall modes.
const (
	EgressModeStandard = "standard" // default: public internet allowed, private/LAN/Tailscale/metadata blocked unless allowlisted
	EgressModeStrict   = "strict"   // default-deny all outbound except explicit allow rules (+ optional DNS)
	EgressModeOffline  = "offline"  // air-gapped Docker network (Internal: true), zero external egress
)

// Supported L4 protocol selectors for EgressRule.
const (
	EgressProtoAny  = "any"
	EgressProtoTCP  = "tcp"
	EgressProtoUDP  = "udp"
	EgressProtoICMP = "icmp"
)

// Bounds enforced on PodEgressPolicy.
const (
	MaxEgressRules        = 64
	MaxEgressCommentRunes = 120
)

// EgressRule defines one strictly typed outbound CIDR/protocol/port allow or
// deny rule for a Pod's kernel-enforced nftables firewall.
type EgressRule struct {
	CIDR     string `json:"cidr,omitempty"`     // IPv4 or IPv6 CIDR (e.g. "10.13.17.11/32", "192.168.1.0/24"); empty means any (0.0.0.0/0 & ::/0) for port-only deny rules
	Protocol string `json:"protocol,omitempty"` // "any" (default when empty), "tcp", "udp", "icmp"
	Port     int    `json:"port,omitempty"`     // optional 1..65535 (only with tcp/udp)
	PortEnd  int    `json:"port_end,omitempty"` // optional range end >= Port, <= 65535 (only with Port > 0)
	Comment  string `json:"comment,omitempty"`  // optional human note (max 120 chars, NEVER interpolated into nft script!)
}

// PodEgressPolicy configures a Pod's outbound network isolation and firewall rules.
// A nil *PodEgressPolicy normalizes to Standard mode (LAN/private CIDRs blocked).
type PodEgressPolicy struct {
	Mode       string       `json:"mode"`                  // "standard" (default) | "strict" | "offline"
	AllowDNS   *bool        `json:"allow_dns,omitempty"`   // relevant in strict mode (default true if nil; ignored in standard/offline)
	AllowRules []EgressRule `json:"allow_rules,omitempty"` // max 64
	DenyRules  []EgressRule `json:"deny_rules,omitempty"`  // max 64
}

// EffectiveMode returns the normalized mode of p, defaulting to EgressModeStandard.
func (p PodEgressPolicy) EffectiveMode() string {
	m := strings.ToLower(strings.TrimSpace(p.Mode))
	if m == "" {
		return EgressModeStandard
	}
	return m
}

// EffectiveAllowDNS reports whether the Pod's engine DNS is allowed when
// Mode == EgressModeStrict: Docker's embedded DNS (127.0.0.11) on loopback,
// and Podman's network DNS resolvers (aardvark-dns, or a pasta/slirp4netns
// forwarder, queried on udp/tcp port 53). Defaults to true when AllowDNS is nil.
func (p PodEgressPolicy) EffectiveAllowDNS() bool {
	if p.AllowDNS == nil {
		return true
	}
	return *p.AllowDNS
}

// NormalizeAndValidateEgressPolicy validates and canonicalizes p. A nil pointer
// normalizes to Standard mode (blocking all non-public/LAN CIDRs by default).
// Every CIDR (or bare IP address) is parsed via net/netip and formatted with
// Prefix.Masked().String(), and Comment is stripped of control characters and
// capped at 120 runes (never interpolated into nftables scripts).
func NormalizeAndValidateEgressPolicy(p *PodEgressPolicy) (PodEgressPolicy, error) {
	if p == nil {
		return PodEgressPolicy{Mode: EgressModeStandard}, nil
	}
	mode := strings.ToLower(strings.TrimSpace(p.Mode))
	if mode == "" {
		mode = EgressModeStandard
	}
	switch mode {
	case EgressModeStandard, EgressModeStrict, EgressModeOffline:
	default:
		return PodEgressPolicy{}, fmt.Errorf("invalid egress firewall mode %q: must be %q, %q, or %q", p.Mode, EgressModeStandard, EgressModeStrict, EgressModeOffline)
	}

	if len(p.AllowRules) > MaxEgressRules {
		return PodEgressPolicy{}, fmt.Errorf("too many allow_rules (%d): maximum is %d", len(p.AllowRules), MaxEgressRules)
	}
	if len(p.DenyRules) > MaxEgressRules {
		return PodEgressPolicy{}, fmt.Errorf("too many deny_rules (%d): maximum is %d", len(p.DenyRules), MaxEgressRules)
	}

	out := PodEgressPolicy{
		Mode: mode,
	}
	if p.AllowDNS != nil {
		v := *p.AllowDNS
		out.AllowDNS = &v
	}

	if len(p.AllowRules) > 0 {
		out.AllowRules = make([]EgressRule, 0, len(p.AllowRules))
		for i, r := range p.AllowRules {
			clean, err := normalizeAndValidateEgressRule(r, true)
			if err != nil {
				return PodEgressPolicy{}, fmt.Errorf("allow_rules[%d]: %w", i, err)
			}
			out.AllowRules = append(out.AllowRules, clean)
		}
	}

	if len(p.DenyRules) > 0 {
		out.DenyRules = make([]EgressRule, 0, len(p.DenyRules))
		for i, r := range p.DenyRules {
			clean, err := normalizeAndValidateEgressRule(r, false)
			if err != nil {
				return PodEgressPolicy{}, fmt.Errorf("deny_rules[%d]: %w", i, err)
			}
			out.DenyRules = append(out.DenyRules, clean)
		}
	}

	return out, nil
}

func normalizeAndValidateEgressRule(r EgressRule, isAllow bool) (EgressRule, error) {
	rawCIDR := strings.TrimSpace(r.CIDR)
	var cleanCIDR string
	if rawCIDR == "" {
		if isAllow {
			return EgressRule{}, fmt.Errorf("cidr is required for allow rules (specify 0.0.0.0/0 or ::/0 explicitly to allow all addresses)")
		}
	} else {
		pfx, err := parseCanonicalPrefix(rawCIDR)
		if err != nil {
			return EgressRule{}, err
		}
		cleanCIDR = pfx.String()
	}

	proto := strings.ToLower(strings.TrimSpace(r.Protocol))
	if proto == "" {
		proto = EgressProtoAny
	}
	switch proto {
	case EgressProtoAny, EgressProtoTCP, EgressProtoUDP, EgressProtoICMP:
	default:
		return EgressRule{}, fmt.Errorf("invalid protocol %q: must be %q, %q, %q, or %q", r.Protocol, EgressProtoAny, EgressProtoTCP, EgressProtoUDP, EgressProtoICMP)
	}

	if r.Port < 0 || r.Port > 65535 {
		return EgressRule{}, fmt.Errorf("invalid port %d: must be between 0 and 65535", r.Port)
	}
	if r.PortEnd < 0 || r.PortEnd > 65535 {
		return EgressRule{}, fmt.Errorf("invalid port_end %d: must be between 0 and 65535", r.PortEnd)
	}
	if r.Port == 0 && r.PortEnd > 0 {
		return EgressRule{}, fmt.Errorf("port_end (%d) requires port > 0", r.PortEnd)
	}
	if r.Port > 0 && proto != EgressProtoTCP && proto != EgressProtoUDP {
		return EgressRule{}, fmt.Errorf("port (%d) is only allowed with protocol %q or %q, not %q", r.Port, EgressProtoTCP, EgressProtoUDP, proto)
	}
	portEnd := r.PortEnd
	if portEnd > 0 {
		if portEnd < r.Port {
			return EgressRule{}, fmt.Errorf("port_end (%d) must be >= port (%d)", portEnd, r.Port)
		}
		if portEnd == r.Port {
			portEnd = 0
		}
	}

	if cleanCIDR == "" && proto == EgressProtoAny && r.Port == 0 {
		return EgressRule{}, fmt.Errorf("rule cannot be empty: specify at least a cidr, protocol, or port")
	}

	cleanComment, err := sanitizeEgressComment(r.Comment)
	if err != nil {
		return EgressRule{}, err
	}

	return EgressRule{
		CIDR:     cleanCIDR,
		Protocol: proto,
		Port:     r.Port,
		PortEnd:  portEnd,
		Comment:  cleanComment,
	}, nil
}

func parseCanonicalPrefix(raw string) (netip.Prefix, error) {
	for _, ch := range raw {
		if ch <= 0x20 || ch >= 0x7f || unicode.IsControl(ch) || unicode.IsSpace(ch) {
			return netip.Prefix{}, fmt.Errorf("invalid cidr %q", raw)
		}
	}
	if strings.Contains(raw, "/") {
		pfx, err := netip.ParsePrefix(raw)
		if err != nil || !pfx.IsValid() || pfx.Addr().Zone() != "" {
			return netip.Prefix{}, fmt.Errorf("invalid cidr %q", raw)
		}
		return pfx.Masked(), nil
	}
	addr, err := netip.ParseAddr(raw)
	if err != nil || !addr.IsValid() || addr.Zone() != "" {
		return netip.Prefix{}, fmt.Errorf("invalid cidr or IP address %q", raw)
	}
	return netip.PrefixFrom(addr, addr.BitLen()).Masked(), nil
}

func sanitizeEgressComment(raw string) (string, error) {
	if !utf8.ValidString(raw) {
		return "", fmt.Errorf("comment must be valid UTF-8")
	}
	var b strings.Builder
	b.Grow(len(raw))
	for _, r := range raw {
		if unicode.IsControl(r) {
			continue
		}
		b.WriteRune(r)
	}
	clean := strings.TrimSpace(b.String())
	if utf8.RuneCountInString(clean) > MaxEgressCommentRunes {
		return "", fmt.Errorf("comment exceeds maximum length of %d characters", MaxEgressCommentRunes)
	}
	return clean, nil
}

// EqualEgressPolicy reports whether two PodEgressPolicy pointers normalize to
// the same effective runtime firewall configuration.
func EqualEgressPolicy(a, b *PodEgressPolicy) bool {
	na, errA := NormalizeAndValidateEgressPolicy(a)
	nb, errB := NormalizeAndValidateEgressPolicy(b)
	if errA != nil || errB != nil {
		return reflect.DeepEqual(a, b)
	}
	if na.Mode != nb.Mode {
		return false
	}
	if na.Mode == EgressModeStrict && na.EffectiveAllowDNS() != nb.EffectiveAllowDNS() {
		return false
	}
	if !reflect.DeepEqual(na.AllowRules, nb.AllowRules) {
		return false
	}
	if !reflect.DeepEqual(na.DenyRules, nb.DenyRules) {
		return false
	}
	return true
}
