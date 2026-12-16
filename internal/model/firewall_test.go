package model

import (
	"reflect"
	"strings"
	"testing"
)

func TestNormalizeAndValidateEgressPolicyDefaults(t *testing.T) {
	gotNil, err := NormalizeAndValidateEgressPolicy(nil)
	if err != nil {
		t.Fatalf("nil policy error: %v", err)
	}
	if gotNil.Mode != EgressModeStandard || len(gotNil.AllowRules) != 0 || len(gotNil.DenyRules) != 0 || !gotNil.EffectiveAllowDNS() {
		t.Fatalf("unexpected normalized nil policy: %+v", gotNil)
	}

	gotZero, err := NormalizeAndValidateEgressPolicy(&PodEgressPolicy{})
	if err != nil {
		t.Fatalf("zero policy error: %v", err)
	}
	if gotZero.Mode != EgressModeStandard || !EqualEgressPolicy(nil, &gotZero) {
		t.Fatalf("zero policy = %+v, want standard equal to nil", gotZero)
	}
}

func TestNormalizeAndValidateEgressPolicyCanonicalization(t *testing.T) {
	allowDNS := false
	raw := &PodEgressPolicy{
		Mode:     "  STRICT ",
		AllowDNS: &allowDNS,
		AllowRules: []EgressRule{
			{
				CIDR:     " 10.13.17.11 ", // bare IPv4 -> /32
				Protocol: " TCP ",
				Port:     3000,
				PortEnd:  3000, // collapses single-port range to PortEnd=0
				Comment:  "  Forgejo\x00\ninternal\r\tserver  ",
			},
			{
				CIDR:     "192.168.1.99/24", // host bits masked -> 192.168.1.0/24
				Protocol: "",                // defaults to "any"
			},
			{
				CIDR:     "2001:0db8:0:0::1", // bare IPv6 -> canonical /128
				Protocol: "udp",
				Port:     8000,
				PortEnd:  8099,
				Comment:  "IPv6 UDP range",
			},
			{
				CIDR:     "fd12:3456:789a::abcd/64", // masked -> fd12:3456:789a::/64
				Protocol: "ICMP",
			},
			{
				CIDR:     "0.0.0.0/0", // explicit /0 allowed on allow_rules
				Protocol: "tcp",
				Port:     443,
			},
		},
		DenyRules: []EgressRule{
			{
				CIDR:     "", // port-only deny across all IPv4+IPv6
				Protocol: "tcp",
				Port:     25,
				Comment:  "Block outbound SMTP",
			},
			{
				CIDR:     "", // protocol-only deny
				Protocol: "icmp",
			},
		},
	}

	got, err := NormalizeAndValidateEgressPolicy(raw)
	if err != nil {
		t.Fatalf("NormalizeAndValidateEgressPolicy: %v", err)
	}
	if got.Mode != EgressModeStrict {
		t.Fatalf("Mode = %q, want %q", got.Mode, EgressModeStrict)
	}
	if got.EffectiveAllowDNS() {
		t.Fatal("EffectiveAllowDNS() = true, want false")
	}
	// Mutating caller bool must not mutate normalized policy.
	allowDNS = true
	if got.EffectiveAllowDNS() {
		t.Fatal("AllowDNS pointer aliased caller bool")
	}

	wantAllow := []EgressRule{
		{CIDR: "10.13.17.11/32", Protocol: EgressProtoTCP, Port: 3000, PortEnd: 0, Comment: "Forgejointernalserver"},
		{CIDR: "192.168.1.0/24", Protocol: EgressProtoAny},
		{CIDR: "2001:db8::1/128", Protocol: EgressProtoUDP, Port: 8000, PortEnd: 8099, Comment: "IPv6 UDP range"},
		{CIDR: "fd12:3456:789a::/64", Protocol: EgressProtoICMP},
		{CIDR: "0.0.0.0/0", Protocol: EgressProtoTCP, Port: 443},
	}
	if !reflect.DeepEqual(got.AllowRules, wantAllow) {
		t.Fatalf("AllowRules =\n%#v\nwant:\n%#v", got.AllowRules, wantAllow)
	}

	wantDeny := []EgressRule{
		{CIDR: "", Protocol: EgressProtoTCP, Port: 25, Comment: "Block outbound SMTP"},
		{CIDR: "", Protocol: EgressProtoICMP},
	}
	if !reflect.DeepEqual(got.DenyRules, wantDeny) {
		t.Fatalf("DenyRules =\n%#v\nwant:\n%#v", got.DenyRules, wantDeny)
	}
}

func TestNormalizeAndValidateEgressPolicyRejections(t *testing.T) {
	tooMany := make([]EgressRule, MaxEgressRules+1)
	for i := range tooMany {
		tooMany[i] = EgressRule{CIDR: "10.0.0.1/32", Protocol: "tcp", Port: 80}
	}

	cases := []struct {
		name    string
		policy  PodEgressPolicy
		wantSub string
	}{
		{
			name:    "unknown mode",
			policy:  PodEgressPolicy{Mode: "permissive"},
			wantSub: "invalid egress firewall mode",
		},
		{
			name:    "too many allow rules",
			policy:  PodEgressPolicy{Mode: EgressModeStandard, AllowRules: tooMany},
			wantSub: "too many allow_rules",
		},
		{
			name:    "too many deny rules",
			policy:  PodEgressPolicy{Mode: EgressModeStandard, DenyRules: tooMany},
			wantSub: "too many deny_rules",
		},
		{
			name: "allow rule missing cidr",
			policy: PodEgressPolicy{
				Mode:       EgressModeStandard,
				AllowRules: []EgressRule{{CIDR: "", Protocol: "tcp", Port: 443}},
			},
			wantSub: "cidr is required for allow rules",
		},
		{
			name: "deny rule empty catch-all",
			policy: PodEgressPolicy{
				Mode:      EgressModeStandard,
				DenyRules: []EgressRule{{CIDR: "", Protocol: "any", Port: 0}},
			},
			wantSub: "rule cannot be empty",
		},
		{
			name: "nft injection in cidr",
			policy: PodEgressPolicy{
				Mode:       EgressModeStandard,
				AllowRules: []EgressRule{{CIDR: "10.0.0.1/32; accept; #"}},
			},
			wantSub: "invalid cidr",
		},
		{
			name: "newline in cidr",
			policy: PodEgressPolicy{
				Mode:       EgressModeStandard,
				AllowRules: []EgressRule{{CIDR: "10.0.0.1/32\naccept"}},
			},
			wantSub: "invalid cidr",
		},
		{
			name: "ipv6 zone id rejected",
			policy: PodEgressPolicy{
				Mode:       EgressModeStandard,
				AllowRules: []EgressRule{{CIDR: "fe80::1%eth0"}},
			},
			wantSub: "invalid cidr",
		},
		{
			name: "hostname instead of ip rejected",
			policy: PodEgressPolicy{
				Mode:       EgressModeStandard,
				AllowRules: []EgressRule{{CIDR: "example.com"}},
			},
			wantSub: "invalid cidr",
		},
		{
			name: "out-of-range prefix length",
			policy: PodEgressPolicy{
				Mode:       EgressModeStandard,
				AllowRules: []EgressRule{{CIDR: "10.0.0.1/33"}},
			},
			wantSub: "invalid cidr",
		},
		{
			name: "unknown protocol",
			policy: PodEgressPolicy{
				Mode:       EgressModeStandard,
				AllowRules: []EgressRule{{CIDR: "10.0.0.1/32", Protocol: "sctp"}},
			},
			wantSub: "invalid protocol",
		},
		{
			name: "port with protocol any",
			policy: PodEgressPolicy{
				Mode:       EgressModeStandard,
				AllowRules: []EgressRule{{CIDR: "10.0.0.1/32", Protocol: "any", Port: 80}},
			},
			wantSub: "only allowed with protocol",
		},
		{
			name: "port with protocol icmp",
			policy: PodEgressPolicy{
				Mode:       EgressModeStandard,
				AllowRules: []EgressRule{{CIDR: "10.0.0.1/32", Protocol: "icmp", Port: 8}},
			},
			wantSub: "only allowed with protocol",
		},
		{
			name: "negative port",
			policy: PodEgressPolicy{
				Mode:       EgressModeStandard,
				AllowRules: []EgressRule{{CIDR: "10.0.0.1/32", Protocol: "tcp", Port: -1}},
			},
			wantSub: "invalid port",
		},
		{
			name: "port > 65535",
			policy: PodEgressPolicy{
				Mode:       EgressModeStandard,
				AllowRules: []EgressRule{{CIDR: "10.0.0.1/32", Protocol: "tcp", Port: 70000}},
			},
			wantSub: "invalid port",
		},
		{
			name: "port_end without port",
			policy: PodEgressPolicy{
				Mode:       EgressModeStandard,
				AllowRules: []EgressRule{{CIDR: "10.0.0.1/32", Protocol: "tcp", Port: 0, PortEnd: 8080}},
			},
			wantSub: "requires port > 0",
		},
		{
			name: "port_end < port",
			policy: PodEgressPolicy{
				Mode:       EgressModeStandard,
				AllowRules: []EgressRule{{CIDR: "10.0.0.1/32", Protocol: "tcp", Port: 9000, PortEnd: 8000}},
			},
			wantSub: "must be >= port",
		},
		{
			name: "port_end > 65535",
			policy: PodEgressPolicy{
				Mode:       EgressModeStandard,
				AllowRules: []EgressRule{{CIDR: "10.0.0.1/32", Protocol: "tcp", Port: 8000, PortEnd: 65536}},
			},
			wantSub: "invalid port_end",
		},
		{
			name: "comment exceeds 120 runes",
			policy: PodEgressPolicy{
				Mode:       EgressModeStandard,
				AllowRules: []EgressRule{{CIDR: "10.0.0.1/32", Comment: strings.Repeat("語", 121)}},
			},
			wantSub: "comment exceeds maximum length",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, err := NormalizeAndValidateEgressPolicy(&tc.policy)
			if err == nil {
				t.Fatalf("expected error containing %q, got nil", tc.wantSub)
			}
			if !strings.Contains(err.Error(), tc.wantSub) {
				t.Fatalf("error = %q, want substring %q", err.Error(), tc.wantSub)
			}
		})
	}
}

func TestEqualEgressPolicy(t *testing.T) {
	f := false
	tr := true
	if !EqualEgressPolicy(nil, &PodEgressPolicy{Mode: "standard"}) {
		t.Fatal("nil and explicit standard should be equal")
	}
	// AllowDNS is ignored in standard mode.
	if !EqualEgressPolicy(&PodEgressPolicy{Mode: "standard", AllowDNS: &f}, &PodEgressPolicy{Mode: "standard", AllowDNS: &tr}) {
		t.Fatal("AllowDNS should be ignored in standard mode equality")
	}
	// AllowDNS matters in strict mode.
	if EqualEgressPolicy(&PodEgressPolicy{Mode: "strict", AllowDNS: &f}, &PodEgressPolicy{Mode: "strict", AllowDNS: &tr}) {
		t.Fatal("AllowDNS must distinguish strict mode equality")
	}
	if !EqualEgressPolicy(
		&PodEgressPolicy{Mode: "standard", AllowRules: []EgressRule{{CIDR: "10.0.0.5", Protocol: "tcp", Port: 80}}},
		&PodEgressPolicy{Mode: "standard", AllowRules: []EgressRule{{CIDR: "10.0.0.5/32", Protocol: "TCP", Port: 80, PortEnd: 80}}},
	) {
		t.Fatal("canonicalized equivalent rules should compare equal")
	}
}
