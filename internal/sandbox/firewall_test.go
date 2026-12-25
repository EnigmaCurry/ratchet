package sandbox

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"math/rand"
	"net/http"
	"net/netip"
	"os/exec"
	"reflect"
	"regexp"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/EnigmaCurry/ratchet/internal/config"
	"github.com/EnigmaCurry/ratchet/internal/model"
)

var validNftStatementLineRe = regexp.MustCompile(
	`^(?:` +
		`add table inet ratchet_fw|` +
		`flush table inet ratchet_fw|` +
		`table inet ratchet_fw \{|` +
		`\tchain (?:output|forward) \{|` +
		`\t\ttype filter hook (?:output|forward) priority 0; policy drop;|` +
		`\t\toifname "lo" ip daddr 127\.0\.0\.11 drop|` +
		`\t\toifname "lo" accept|` +
		`\t\tct state related accept|` +
		`\t\tct state established ct direction reply accept|` +
		`\t\tip6 hoplimit 255 icmpv6 type \{ nd-router-solicit, nd-neighbor-solicit, nd-neighbor-advert \} accept|` +
		`\t\tip daddr \{ [0-9./, ]+ \} drop|` +
		`\t\tip6 daddr \{ [0-9a-f:./, ]+ \} drop|` +
		`\t\tip daddr [0-9.]+ udp dport 53 accept|` +
		`\t\tip daddr [0-9.]+ tcp dport 53 accept|` +
		`\t\tip6 daddr [0-9a-f:.]+ udp dport 53 accept|` +
		`\t\tip6 daddr [0-9a-f:.]+ tcp dport 53 accept|` +
		`\t\t(?:ip daddr [0-9.]+/[0-9]{1,2} |ip6 daddr [0-9a-f:.]+/[0-9]{1,3} )?(?:(?:tcp|udp) dport [0-9]{1,5}(?:-[0-9]{1,5})? |meta l4proto (?:tcp|udp|icmp|ipv6-icmp|\{ icmp, ipv6-icmp \}) )?(?:accept|drop)|` +
		`\t\}|` +
		`\}` +
		`)$`,
)

func assertValidNftablesSyntax(t *testing.T, script string) {
	t.Helper()
	if strings.TrimSpace(script) == "" {
		t.Fatal("empty nftables script")
	}
	openBraces := 0
	for i, line := range strings.Split(strings.TrimSuffix(script, "\n"), "\n") {
		if line == "" {
			continue
		}
		if !validNftStatementLineRe.MatchString(line) {
			t.Fatalf("invalid or unexpected nft syntax on line %d: %q\nfull script:\n%s", i+1, line, script)
		}
		openBraces += strings.Count(line, "{") - strings.Count(line, "}")
		if openBraces < 0 {
			t.Fatalf("unbalanced closing brace on line %d: %q", i+1, line)
		}
	}
	if openBraces != 0 {
		t.Fatalf("unbalanced braces (%d) in nft script:\n%s", openBraces, script)
	}
}

func TestBuildNftablesScriptStandardDefault(t *testing.T) {
	script, err := BuildNftablesScript(model.PodEgressPolicy{})
	if err != nil {
		t.Fatalf("BuildNftablesScript: %v", err)
	}
	assertValidNftablesSyntax(t, script)

	if !strings.HasPrefix(script, "add table inet ratchet_fw\nflush table inet ratchet_fw\n") {
		t.Fatalf("expected idempotent add+flush header, got:\n%s", script)
	}
	if strings.Contains(script, "127.0.0.11") {
		t.Fatalf("standard mode must not block Docker DNS 127.0.0.11:\n%s", script)
	}
	if strings.Contains(script, "ct state established,related accept") {
		t.Fatalf("output chain must not accept outbound ct direction original established packets:\n%s", script)
	}
	for _, want := range []string{
		"\t\tct state related accept\n",
		"\t\tct state established ct direction reply accept\n",
		"\t\tip6 hoplimit 255 icmpv6 type { nd-router-solicit, nd-neighbor-solicit, nd-neighbor-advert } accept\n",
	} {
		if !strings.Contains(script, want) {
			t.Fatalf("standard mode missing %q:\n%s", want, script)
		}
	}
	for _, cidr := range nonPublicIPv4CIDRs {
		if !strings.Contains(script, cidr) {
			t.Errorf("standard mode missing non-public IPv4 CIDR %q", cidr)
		}
	}
	for _, cidr := range nonPublicIPv6CIDRs {
		if !strings.Contains(script, cidr) {
			t.Errorf("standard mode missing non-public IPv6 CIDR %q", cidr)
		}
	}
	if !strings.Contains(script, "\t\taccept\n\t}\n") {
		t.Fatalf("standard mode must end output chain with public internet accept:\n%s", script)
	}
	if !strings.Contains(script, "\tchain forward {\n\t\ttype filter hook forward priority 0; policy drop;\n\t}\n") {
		t.Fatalf("missing drop forward chain:\n%s", script)
	}
}

func TestBuildNftablesScriptStrictAndOrderingAndNoCommentInjection(t *testing.T) {
	allowDNSFalse := false
	maliciousComment := `pwn"; accept; } table inet evil { chain c { accept`
	policy := model.PodEgressPolicy{
		Mode:     model.EgressModeStrict,
		AllowDNS: &allowDNSFalse,
		DenyRules: []model.EgressRule{
			{CIDR: "10.13.17.11", Protocol: "tcp", Port: 22, Comment: maliciousComment},
			{CIDR: "", Protocol: "tcp", Port: 25, Comment: "no smtp"},
			{CIDR: "", Protocol: "icmp", Comment: "no ping"},
		},
		AllowRules: []model.EgressRule{
			{CIDR: "10.13.17.11", Protocol: "tcp", Port: 3000, Comment: maliciousComment},
			{CIDR: "192.168.10.99/24", Protocol: "udp", Port: 8000, PortEnd: 8099, Comment: "media"},
			{CIDR: "10.99.0.0/16", Protocol: "tcp", Comment: "all tcp"},
			{CIDR: "10.88.0.1", Protocol: "icmp", Comment: "v4 ping"},
			{CIDR: "fd00::1", Protocol: "icmp", Comment: "v6 ping"},
			{CIDR: "::ffff:10.13.17.11/128", Protocol: "tcp", Port: 8443, Comment: "v4-mapped v6"},
			{CIDR: "1.1.1.1", Protocol: "any", Comment: "cloudflare"},
		},
	}

	script, err := BuildNftablesScript(policy)
	if err != nil {
		t.Fatalf("BuildNftablesScript strict: %v", err)
	}
	assertValidNftablesSyntax(t, script)

	for _, forbidden := range []string{"pwn", "evil", "no smtp", "no ping", "media", "v4-mapped", "cloudflare", "dport 53", "established,related"} {
		if strings.Contains(script, forbidden) {
			t.Fatalf("unexpected token or comment text %q in nftables script:\n%s", forbidden, script)
		}
	}

	// Verify exact evaluation order inside chain output:
	// 1) Full 127.0.0.11 drop on lo (defeats Docker DOCKER_OUTPUT priority -100 DNAT) ->
	// 2) lo accept -> 3) ct related + ct established reply -> 4) on-link IPv6 NDP ->
	// 5) deny rules -> 6) allow rules -> 7) final drop
	orderedTokens := []string{
		`oifname "lo" ip daddr 127.0.0.11 drop`,
		`oifname "lo" accept`,
		`ct state related accept`,
		`ct state established ct direction reply accept`,
		`ip6 hoplimit 255 icmpv6 type { nd-router-solicit, nd-neighbor-solicit, nd-neighbor-advert } accept`,
		`ip daddr 10.13.17.11/32 tcp dport 22 drop`,
		`tcp dport 25 drop`,
		`meta l4proto { icmp, ipv6-icmp } drop`,
		`ip daddr 10.13.17.11/32 tcp dport 3000 accept`,
		`ip daddr 192.168.10.0/24 udp dport 8000-8099 accept`,
		`ip daddr 10.99.0.0/16 meta l4proto tcp accept`,
		`ip daddr 10.88.0.1/32 meta l4proto icmp accept`,
		`ip6 daddr fd00::1/128 meta l4proto ipv6-icmp accept`,
		`ip6 daddr ::ffff:10.13.17.11/128 tcp dport 8443 accept`,
		`ip daddr 1.1.1.1/32 accept`,
		"\t\tdrop\n\t}",
	}
	lastPos := -1
	for _, tok := range orderedTokens {
		pos := strings.Index(script, tok)
		if pos < 0 {
			t.Fatalf("missing expected rule %q in script:\n%s", tok, script)
		}
		if pos <= lastPos {
			t.Fatalf("rule %q appeared out of order (pos=%d <= prev=%d) in:\n%s", tok, pos, lastPos, script)
		}
		lastPos = pos
	}

	// Strict mode with default AllowDNS (nil -> true) keeps Docker DNS allowed on lo.
	scriptDNSAllowed, err := BuildNftablesScript(model.PodEgressPolicy{
		Mode:       model.EgressModeStrict,
		AllowRules: []model.EgressRule{{CIDR: "1.1.1.1/32", Protocol: "tcp", Port: 443}},
	})
	if err != nil {
		t.Fatalf("BuildNftablesScript strict default DNS: %v", err)
	}
	assertValidNftablesSyntax(t, scriptDNSAllowed)
	if strings.Contains(scriptDNSAllowed, "127.0.0.11") {
		t.Fatalf("strict mode with default AllowDNS=true must allow 127.0.0.11 on lo:\n%s", scriptDNSAllowed)
	}

	// Invalid policy fails closed.
	if _, err := BuildNftablesScript(model.PodEgressPolicy{Mode: "bogus"}); err == nil {
		t.Fatal("expected BuildNftablesScript to fail closed on invalid policy")
	}
}

func TestSanitizeResolvers(t *testing.T) {
	for _, tc := range []struct {
		name string
		in   []netip.Addr
		want []netip.Addr
	}{
		{
			name: "drops invalid, unspecified, loopback and multicast",
			in: []netip.Addr{
				netip.Addr{},                           // invalid
				netip.MustParseAddr("0.0.0.0"),         // unspecified v4
				netip.MustParseAddr("::"),              // unspecified v6
				netip.MustParseAddr("127.0.0.1"),       // loopback v4
				netip.MustParseAddr("::1"),             // loopback v6
				netip.MustParseAddr("224.0.0.1"),       // multicast v4
				netip.MustParseAddr("ff02::1"),         // multicast v6
				netip.MustParseAddr("::ffff:10.0.0.1"), // v4-mapped -> 10.0.0.1
			},
			want: []netip.Addr{netip.MustParseAddr("10.0.0.1")},
		},
		{
			name: "dedupes and sorts deterministically",
			in: []netip.Addr{
				netip.MustParseAddr("10.2.0.1"),
				netip.MustParseAddr("10.1.0.1"),
				netip.MustParseAddr("10.2.0.1"),
				netip.MustParseAddr("fd00::2"),
				netip.MustParseAddr("fd00::1"),
			},
			want: []netip.Addr{
				netip.MustParseAddr("10.1.0.1"),
				netip.MustParseAddr("10.2.0.1"),
				netip.MustParseAddr("fd00::1"),
				netip.MustParseAddr("fd00::2"),
			},
		},
		{
			name: "caps at eight",
			in: []netip.Addr{
				netip.MustParseAddr("10.0.0.1"), netip.MustParseAddr("10.0.0.2"),
				netip.MustParseAddr("10.0.0.3"), netip.MustParseAddr("10.0.0.4"),
				netip.MustParseAddr("10.0.0.5"), netip.MustParseAddr("10.0.0.6"),
				netip.MustParseAddr("10.0.0.7"), netip.MustParseAddr("10.0.0.8"),
				netip.MustParseAddr("10.0.0.9"),
			},
			want: []netip.Addr{
				netip.MustParseAddr("10.0.0.1"), netip.MustParseAddr("10.0.0.2"),
				netip.MustParseAddr("10.0.0.3"), netip.MustParseAddr("10.0.0.4"),
				netip.MustParseAddr("10.0.0.5"), netip.MustParseAddr("10.0.0.6"),
				netip.MustParseAddr("10.0.0.7"), netip.MustParseAddr("10.0.0.8"),
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := sanitizeResolvers(tc.in); !slices.Equal(got, tc.want) {
				t.Fatalf("sanitizeResolvers(%v) = %v, want %v", tc.in, got, tc.want)
			}
		})
	}
}

func TestParseNameserverAddrs(t *testing.T) {
	got := parseNameserverAddrs("search dns.podman\n# comment\nnameserver 10.89.0.1\nnameserver\tfd00::1\nnameserver not-an-ip\nnameserver 127.0.0.1\nratchet-root-exec-ok-deadbeef\n")
	want := []netip.Addr{
		netip.MustParseAddr("10.89.0.1"),
		netip.MustParseAddr("fd00::1"),
		netip.MustParseAddr("127.0.0.1"),
	}
	if !slices.Equal(got, want) {
		t.Fatalf("parseNameserverAddrs = %v, want %v", got, want)
	}
}

func TestBuildNftablesScriptWithResolvers(t *testing.T) {
	resolvers := []netip.Addr{
		netip.MustParseAddr("10.89.0.1"),
		netip.MustParseAddr("fd00::1"),
		netip.MustParseAddr("127.0.0.1"), // loopback: dropped, lo already allows it
	}

	// Standard mode: resolver rules sit after the user's allow rules and
	// before the mode's default non-public drop.
	script, err := BuildNftablesScriptWithResolvers(model.PodEgressPolicy{
		Mode:       model.EgressModeStandard,
		AllowRules: []model.EgressRule{{CIDR: "1.1.1.1/32", Protocol: "tcp", Port: 443}},
	}, resolvers)
	if err != nil {
		t.Fatalf("standard: %v", err)
	}
	assertValidNftablesSyntax(t, script)
	for _, tok := range []string{
		`ip daddr 1.1.1.1/32 tcp dport 443 accept`,
		`ip daddr 10.89.0.1 udp dport 53 accept`,
		`ip daddr 10.89.0.1 tcp dport 53 accept`,
		`ip6 daddr fd00::1 udp dport 53 accept`,
		`ip6 daddr fd00::1 tcp dport 53 accept`,
	} {
		if !strings.Contains(script, tok) {
			t.Fatalf("standard script missing %q:\n%s", tok, script)
		}
	}
	// Resolver rules are ordered after allow rules and before the default drop.
	last := -1
	for _, tok := range []string{
		`ip daddr 1.1.1.1/32 tcp dport 443 accept`,
		`ip daddr 10.89.0.1 udp dport 53 accept`,
		`ip6 daddr fd00::1 tcp dport 53 accept`,
		`ip daddr { `,
	} {
		pos := strings.Index(script, tok)
		if pos < 0 {
			t.Fatalf("missing %q:\n%s", tok, script)
		}
		if pos <= last {
			t.Fatalf("out of order %q (pos %d <= %d):\n%s", tok, pos, last, script)
		}
		last = pos
	}
	if strings.Contains(script, "127.0.0.1") {
		t.Fatalf("loopback resolver must be dropped (lo already allows it):\n%s", script)
	}

	// Strict mode mirrors the DNS gate: AllowDNS=true emits them, false emits none.
	allowDNS, denyDNS := true, false
	strictAllow, err := BuildNftablesScriptWithResolvers(model.PodEgressPolicy{Mode: model.EgressModeStrict, AllowDNS: &allowDNS}, resolvers)
	if err != nil {
		t.Fatalf("strict allow: %v", err)
	}
	assertValidNftablesSyntax(t, strictAllow)
	if !strings.Contains(strictAllow, `ip daddr 10.89.0.1 udp dport 53 accept`) {
		t.Fatalf("strict AllowDNS=true missing resolver accept:\n%s", strictAllow)
	}
	strictDeny, err := BuildNftablesScriptWithResolvers(model.PodEgressPolicy{Mode: model.EgressModeStrict, AllowDNS: &denyDNS}, resolvers)
	if err != nil {
		t.Fatalf("strict deny: %v", err)
	}
	assertValidNftablesSyntax(t, strictDeny)
	if strings.Contains(strictDeny, "dport 53") {
		t.Fatalf("strict AllowDNS=false must emit no DNS resolver rules:\n%s", strictDeny)
	}

	// Offline mode emits none either.
	offline, err := BuildNftablesScriptWithResolvers(model.PodEgressPolicy{Mode: model.EgressModeOffline}, resolvers)
	if err != nil {
		t.Fatalf("offline: %v", err)
	}
	assertValidNftablesSyntax(t, offline)
	if strings.Contains(offline, "dport 53") {
		t.Fatalf("offline mode must emit no DNS resolver rules:\n%s", offline)
	}

	// An explicit user deny of the resolver's CIDR always wins: it is emitted
	// before the engine resolver accept rules.
	denyScript, err := BuildNftablesScriptWithResolvers(model.PodEgressPolicy{
		Mode:      model.EgressModeStandard,
		DenyRules: []model.EgressRule{{CIDR: "10.89.0.0/16"}},
	}, []netip.Addr{netip.MustParseAddr("10.89.0.1")})
	if err != nil {
		t.Fatalf("deny: %v", err)
	}
	denyPos := strings.Index(denyScript, `ip daddr 10.89.0.0/16 drop`)
	acceptPos := strings.Index(denyScript, `ip daddr 10.89.0.1 udp dport 53 accept`)
	if denyPos < 0 || acceptPos < 0 || denyPos >= acceptPos {
		t.Fatalf("explicit user deny must precede resolver accept rules:\n%s", denyScript)
	}
}

func TestFirewallSidecarLifecycleLiveReloadAndOfflineSwitch(t *testing.T) {
	mgr, fd := newTestManager(t, "", nil)
	ctx := context.Background()

	pod := model.Pod{
		ID:            "pod-fw-1",
		OwnerUserID:   "u-alice",
		Slug:          "studio",
		DisplayName:   "Studio",
		SandboxImage:  "ratchet-sandbox:latest",
		ExtraPackages: []string{"ripgrep"},
	}
	customImg := PodCustomImageName(pod)
	fd.mu.Lock()
	fd.images[customImg] = true
	fd.mu.Unlock()

	// 1. Sleeping Pod: ApplyPodFirewall neither boots containers nor requests reset.
	live, needsReset, err := mgr.ApplyPodFirewall(ctx, pod)
	if err != nil || live || needsReset {
		t.Fatalf("sleeping ApplyPodFirewall = (%v, %v, %v), want (false, false, nil)", live, needsReset, err)
	}
	fd.mu.Lock()
	if len(fd.containers) != 0 {
		fd.mu.Unlock()
		t.Fatalf("ApplyPodFirewall on sleeping Pod created containers: %v", fd.containers)
	}
	fd.mu.Unlock()

	// 2. Standard mode boot: ratchet-fw uses base image (zero extra build!), NET_ADMIN only,
	//    ReadonlyRootfs, 64 MiB limit, zero binds, Hostname; ratchet-pod shares container:<fwID>
	//    with zero NET_ADMIN, User 1000:1000, and custom apt image.
	if err := mgr.EnsurePodResources(ctx, pod); err != nil {
		t.Fatalf("EnsurePodResources standard: %v", err)
	}

	netName := PodNetworkName(pod)
	fwName := PodFirewallContainerName(pod)
	podName := PodContainerName(pod)

	fd.mu.Lock()
	if fd.networkInternal[netName] {
		fd.mu.Unlock()
		t.Fatalf("standard network %q must have Internal=false", netName)
	}
	fwCont := fd.containers[fwName]
	podCont := fd.containers[podName]
	if fwCont == nil || podCont == nil {
		fd.mu.Unlock()
		t.Fatalf("expected both %s and %s containers, got fw=%v pod=%v", fwName, podName, fwCont, podCont)
	}
	origPodID := podCont.id
	origFwID := fwCont.id
	if fwCont.image != "ratchet-sandbox:latest" {
		t.Errorf("fwCont.image = %q, want base image ratchet-sandbox:latest", fwCont.image)
	}
	if fwCont.user != "0:0" {
		t.Errorf("fwCont.user = %q, want 0:0", fwCont.user)
	}
	if fwCont.hostname != "studio" {
		t.Errorf("fwCont.hostname = %q, want studio", fwCont.hostname)
	}
	if !reflect.DeepEqual(fwCont.capDrop, []string{"ALL"}) || !reflect.DeepEqual(fwCont.capAdd, []string{"NET_ADMIN"}) {
		t.Errorf("fwCont caps: drop=%v add=%v, want drop=[ALL] add=[NET_ADMIN]", fwCont.capDrop, fwCont.capAdd)
	}
	if !fwCont.readonlyRootfs {
		t.Error("fwCont.readonlyRootfs = false, want true")
	}
	if fwCont.memory != 64*1024*1024 {
		t.Errorf("fwCont.memory = %d, want 67108864", fwCont.memory)
	}
	if len(fwCont.binds) != 0 {
		t.Errorf("fwCont.binds = %v, want empty", fwCont.binds)
	}
	if len(fwCont.nftScripts) != 1 || !strings.Contains(fwCont.nftScripts[0], "10.0.0.0/8") {
		t.Errorf("expected initial standard nft script on fwCont, got %d scripts", len(fwCont.nftScripts))
	}
	if podCont.image != customImg {
		t.Errorf("podCont.image = %q, want %q", podCont.image, customImg)
	}
	if podCont.networkMode != "container:"+fwCont.id {
		t.Errorf("podCont.networkMode = %q, want container:%s", podCont.networkMode, fwCont.id)
	}
	if podCont.hostname != "" {
		t.Errorf("podCont.hostname = %q, want empty when sharing sidecar netns", podCont.hostname)
	}
	if podCont.user != "1000:1000" || len(podCont.capAdd) != 0 ||
		!slices.Contains(podCont.capDrop, "NET_ADMIN") || !slices.Contains(podCont.capDrop, "NET_RAW") {
		t.Errorf("podCont must run as 1000:1000 with no CapAdd and NET_ADMIN/NET_RAW dropped, got user=%q capAdd=%v capDrop=%v", podCont.user, podCont.capAdd, podCont.capDrop)
	}
	fd.mu.Unlock()

	// 3. Live atomic reload (standard -> strict with LAN allowlist rule):
	//    execs nft -f - inside ratchet-fw WITHOUT restarting ratchet-pod!
	pod.EgressPolicy = &model.PodEgressPolicy{
		Mode: model.EgressModeStrict,
		AllowRules: []model.EgressRule{
			{CIDR: "10.13.17.11/32", Protocol: "tcp", Port: 3000, Comment: "Forgejo"},
		},
	}
	live, needsReset, err = mgr.ApplyPodFirewall(ctx, pod)
	if err != nil || !live || needsReset {
		t.Fatalf("live ApplyPodFirewall = (%v, %v, %v), want (true, false, nil)", live, needsReset, err)
	}
	fd.mu.Lock()
	if fd.containers[podName].id != origPodID || fd.containers[fwName].id != origFwID {
		fd.mu.Unlock()
		t.Fatal("live reload must NOT recreate ratchet-pod or ratchet-fw")
	}
	if len(fwCont.nftScripts) != 2 || !strings.Contains(fwCont.nftScripts[1], "ip daddr 10.13.17.11/32 tcp dport 3000 accept") {
		fd.mu.Unlock()
		t.Fatalf("expected 2nd live-reloaded nft script with allow rule, got %v", fwCont.nftScripts)
	}
	fd.mu.Unlock()

	// Subsequent EnsurePodResources with same policy does not redundantly reload nft.
	if err := mgr.EnsurePodResources(ctx, pod); err != nil {
		t.Fatalf("idempotent EnsurePodResources: %v", err)
	}
	fd.mu.Lock()
	nftCountAfterReuse := len(fwCont.nftScripts)
	fd.mu.Unlock()
	if nftCountAfterReuse != 2 {
		t.Fatalf("expected idempotent EnsurePodResources not to re-exec nft, got %d loads", nftCountAfterReuse)
	}

	// Failed live ApplyPodFirewall (e.g. nft exec failure) must restore ps.pod to prevPod!
	fd.mu.Lock()
	fd.nftFailErr = "Error: simulated nft kernel load error"
	fd.mu.Unlock()
	failedCandidate := pod
	failedCandidate.EgressPolicy = &model.PodEgressPolicy{
		Mode:       model.EgressModeStrict,
		AllowRules: []model.EgressRule{{CIDR: "10.99.99.99/32", Protocol: "tcp", Port: 443}},
	}
	if _, _, ferr := mgr.ApplyPodFirewall(ctx, failedCandidate); ferr == nil {
		t.Fatal("expected ApplyPodFirewall to fail when nft -f fails")
	}
	fd.mu.Lock()
	fd.nftFailErr = ""
	fd.mu.Unlock()
	psCheck := mgr.getPodState(podKey(pod))
	psCheck.mu.Lock()
	restoredPolicy := psCheck.pod.EgressPolicy
	psCheck.mu.Unlock()
	if !model.EqualEgressPolicy(restoredPolicy, pod.EgressPolicy) {
		t.Fatalf("ps.pod.EgressPolicy was left mutated after failed ApplyPodFirewall: got %#v, want %#v", restoredPolicy, pod.EgressPolicy)
	}

	// 4. Transition strict -> offline on running Pod signals needsReset=true.
	pod.EgressPolicy = &model.PodEgressPolicy{Mode: model.EgressModeOffline}
	live, needsReset, err = mgr.ApplyPodFirewall(ctx, pod)
	if err != nil || live || !needsReset {
		t.Fatalf("strict->offline ApplyPodFirewall = (%v, %v, %v), want (false, true, nil)", live, needsReset, err)
	}
	if err := mgr.ResetPodVM(ctx, pod); err != nil {
		t.Fatalf("ResetPodVM for offline transition: %v", err)
	}
	fd.mu.Lock()
	if fd.containers[podName] != nil || fd.containers[fwName] != nil {
		fd.mu.Unlock()
		t.Fatal("ResetPodVM must remove both ratchet-pod and ratchet-fw")
	}
	fd.mu.Unlock()

	// Boot in offline mode: Internal=true network, zero ratchet-fw container, Hostname on ratchet-pod.
	if err := mgr.EnsurePodResources(ctx, pod); err != nil {
		t.Fatalf("EnsurePodResources offline: %v", err)
	}
	fd.mu.Lock()
	if !fd.networkInternal[netName] {
		fd.mu.Unlock()
		t.Fatalf("offline network %q must have Internal=true", netName)
	}
	if fd.containers[fwName] != nil {
		fd.mu.Unlock()
		t.Fatal("offline mode must not create ratchet-fw container")
	}
	offPod := fd.containers[podName]
	if offPod == nil || offPod.networkMode != netName || offPod.hostname != "studio" {
		fd.mu.Unlock()
		t.Fatalf("unexpected offline pod container: %+v", offPod)
	}
	fd.mu.Unlock()

	// 5. Transition offline -> standard on running Pod signals needsReset=true,
	//    and next boot recreates network with Internal=false + ratchet-fw sidecar!
	pod.EgressPolicy = &model.PodEgressPolicy{Mode: model.EgressModeStandard}
	live, needsReset, err = mgr.ApplyPodFirewall(ctx, pod)
	if err != nil || live || !needsReset {
		t.Fatalf("offline->standard ApplyPodFirewall = (%v, %v, %v), want (false, true, nil)", live, needsReset, err)
	}
	if err := mgr.ResetPodVM(ctx, pod); err != nil {
		t.Fatalf("ResetPodVM offline->standard: %v", err)
	}
	if err := mgr.EnsurePodResources(ctx, pod); err != nil {
		t.Fatalf("EnsurePodResources back to standard: %v", err)
	}
	fd.mu.Lock()
	if fd.networkInternal[netName] {
		fd.mu.Unlock()
		t.Fatalf("standard network %q must be recreated with Internal=false", netName)
	}
	if fd.containers[fwName] == nil || fd.containers[podName] == nil {
		fd.mu.Unlock()
		t.Fatal("expected ratchet-fw and ratchet-pod recreated in standard mode")
	}
	// Simulate ratchet-fw dying unexpectedly: next EnsurePodResources must recreate both!
	deadFwID := fd.containers[fwName].id
	fd.containers[fwName].running = false
	fd.mu.Unlock()

	if err := mgr.EnsurePodResources(ctx, pod); err != nil {
		t.Fatalf("EnsurePodResources after dead sidecar: %v", err)
	}
	fd.mu.Lock()
	newFw := fd.containers[fwName]
	newPod := fd.containers[podName]
	fd.mu.Unlock()
	if newFw == nil || !newFw.running || newFw.id == deadFwID {
		t.Fatalf("expected dead ratchet-fw to be recreated, got %+v", newFw)
	}
	if newPod == nil || newPod.networkMode != "container:"+newFw.id {
		t.Fatalf("expected ratchet-pod re-attached to new ratchet-fw %s, got %+v", newFw.id, newPod)
	}
}

func TestFirewallFailClosedAndZeroOrphanCleanup(t *testing.T) {
	ctx := context.Background()

	// 1. Fail-closed when nft binary is missing (exit 127) or nft -f fails (exit 1):
	//    ratchet-fw is removed and ratchet-pod is NEVER created!
	for _, tc := range []struct {
		name       string
		nftMissing bool
		nftFailErr string
		wantErrSub string
	}{
		{
			name:       "nft binary missing",
			nftMissing: true,
			wantErrSub: "nftables (nft) not found",
		},
		{
			name:       "nft syntax/kernel load failure",
			nftFailErr: "Error: Could not process rule: Operation not permitted",
			wantErrSub: "Operation not permitted",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			mgr, fd := newTestManager(t, "", nil)
			fd.mu.Lock()
			fd.nftMissing = tc.nftMissing
			fd.nftFailErr = tc.nftFailErr
			fd.mu.Unlock()

			pod := model.Pod{ID: "pod-fc", Slug: "failclosed"}
			err := mgr.EnsurePodResources(ctx, pod)
			if err == nil || !strings.Contains(err.Error(), tc.wantErrSub) {
				t.Fatalf("EnsurePodResources err = %v, want substring %q", err, tc.wantErrSub)
			}
			fd.mu.Lock()
			defer fd.mu.Unlock()
			if len(fd.containers) != 0 {
				t.Fatalf("fail-closed boot left container(s) running: %v", fd.containers)
			}
		})
	}

	// 2. Idle reaper removes BOTH ratchet-pod AND ratchet-fw (zero orphans!).
	mgr, fd := newTestManager(t, "", func(cfg *config.Config) {
		cfg.DefaultIdleReapS = 1
	})
	reapPod := model.Pod{ID: "pod-reap", Slug: "idlefw", IdleReapSeconds: 1}
	if err := mgr.EnsurePodResources(ctx, reapPod); err != nil {
		t.Fatalf("EnsurePodResources reapPod: %v", err)
	}
	ps := mgr.getPodState(podKey(reapPod))
	mgr.reapPod(ctx, ps) // marks idleSince
	past := time.Now().Add(-5 * time.Second)
	ps.mu.Lock()
	ps.idleSince = &past
	ps.mu.Unlock()
	mgr.reapPod(ctx, ps) // reaps

	fd.mu.Lock()
	if fd.containers[PodContainerName(reapPod)] != nil || fd.containers[PodFirewallContainerName(reapPod)] != nil {
		fd.mu.Unlock()
		t.Fatalf("idle reaper left container(s): %v", fd.containers)
	}
	fd.mu.Unlock()

	// 3. Encrypted Pod lock cleanup removes BOTH ratchet-pod AND ratchet-fw.
	kr := &fakeKeyring{deks: map[string][]byte{"pod-enc-fw": bytes.Repeat([]byte{0x33}, 32)}}
	mgr.SetKeyring(kr)
	encPod := model.Pod{ID: "pod-enc-fw", Slug: "encfw", Encrypted: true}
	if err := mgr.EnsurePodResources(ctx, encPod); err != nil {
		t.Fatalf("EnsurePodResources encPod: %v", err)
	}
	kr.mu.Lock()
	delete(kr.deks, encPod.ID)
	kr.mu.Unlock()

	if err := mgr.EnsurePodResources(ctx, encPod); !errors.Is(err, model.ErrPodLocked) {
		t.Fatalf("locked EnsurePodResources err = %v, want ErrPodLocked", err)
	}
	fd.mu.Lock()
	if fd.containers[PodContainerName(encPod)] != nil || fd.containers[PodFirewallContainerName(encPod)] != nil {
		fd.mu.Unlock()
		t.Fatalf("locked encrypted Pod left container(s): %v", fd.containers)
	}
	fd.mu.Unlock()

	// 4. RemovePodResources removes ratchet-pod, ratchet-fw, network, and volume cleanly.
	rmPod := model.Pod{ID: "pod-rm-fw", Slug: "rmfw"}
	if err := mgr.EnsurePodResources(ctx, rmPod); err != nil {
		t.Fatalf("EnsurePodResources rmPod: %v", err)
	}
	if err := mgr.RemovePodResources(ctx, rmPod, true); err != nil {
		t.Fatalf("RemovePodResources: %v", err)
	}
	fd.mu.Lock()
	_, hasPod := fd.containers[PodContainerName(rmPod)]
	_, hasFw := fd.containers[PodFirewallContainerName(rmPod)]
	_, hasNet := fd.networks[PodNetworkName(rmPod)]
	_, hasVol := fd.volumes[PodVolumeName(rmPod)]
	fd.mu.Unlock()
	if hasPod || hasFw || hasNet || hasVol {
		t.Fatalf("RemovePodResources left resources: pod=%v fw=%v net=%v vol=%v", hasPod, hasFw, hasNet, hasVol)
	}

	// 5. OOM-killed / exited ratchet-pod (State.Running=false while container still
	//    exists in Docker, so ContainerTop returns 409 ErrConflict): reapPod must
	//    remove BOTH the exited ratchet-pod AND its still-running ratchet-fw sidecar,
	//    and release the runningPods quota slot.
	oomPod := model.Pod{ID: "pod-oom-fw", OwnerUserID: "u-quota", Slug: "oomfw"}
	if err := mgr.EnsurePodResources(ctx, oomPod); err != nil {
		t.Fatalf("EnsurePodResources oomPod: %v", err)
	}
	fd.mu.Lock()
	fd.containers[PodContainerName(oomPod)].running = false
	fd.mu.Unlock()

	oomPS := mgr.getPodState(podKey(oomPod))
	mgr.reapPod(ctx, oomPS)

	fd.mu.Lock()
	_, oomHasPod := fd.containers[PodContainerName(oomPod)]
	_, oomHasFw := fd.containers[PodFirewallContainerName(oomPod)]
	fd.mu.Unlock()
	if oomHasPod || oomHasFw {
		t.Fatalf("reapPod after OOM-kill/exit left container(s): pod=%v fw=%v", oomHasPod, oomHasFw)
	}
	mgr.runningMu.Lock()
	_, oomStillTracked := mgr.runningPods[podKey(oomPod)]
	mgr.runningMu.Unlock()
	if oomStillTracked {
		t.Fatal("reapPod after OOM-kill/exit did not clear runningPods quota entry")
	}

	// 6. Exited / externally stopped ratchet-pod encountered by ApplyPodLimits,
	//    WriteFileBytesIfActive, and ApplyPodFirewall must remove BOTH the stopped
	//    ratchet-pod AND its still-running ratchet-fw sidecar (zero orphans!).
	for _, tc := range []struct {
		name    string
		slug    string
		trigger func(p model.Pod) error
	}{
		{
			name: "ApplyPodLimits on exited pod",
			slug: "limexit",
			trigger: func(p model.Pod) error {
				return mgr.ApplyPodLimits(ctx, p)
			},
		},
		{
			name: "WriteFileBytesIfActive on exited pod",
			slug: "writeexit",
			trigger: func(p model.Pod) error {
				active, err := mgr.WriteFileBytesIfActive(ctx, p, "/workspace/note.txt", []byte("x"))
				if err != nil {
					return err
				}
				if active {
					t.Fatal("expected WriteFileBytesIfActive to return active=false on exited container")
				}
				return nil
			},
		},
		{
			name: "ApplyPodFirewall on exited pod",
			slug: "fwexit",
			trigger: func(p model.Pod) error {
				live, reset, err := mgr.ApplyPodFirewall(ctx, p)
				if err != nil {
					return err
				}
				if live || reset {
					t.Fatalf("expected (false, false) for exited container, got (%v, %v)", live, reset)
				}
				return nil
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p := model.Pod{ID: "pod-" + tc.slug, OwnerUserID: "u-quota", Slug: tc.slug}
			if err := mgr.EnsurePodResources(ctx, p); err != nil {
				t.Fatalf("EnsurePodResources: %v", err)
			}
			fd.mu.Lock()
			fd.containers[PodContainerName(p)].running = false
			fd.mu.Unlock()

			if err := tc.trigger(p); err != nil {
				t.Fatalf("%s: %v", tc.name, err)
			}

			fd.mu.Lock()
			_, leftPod := fd.containers[PodContainerName(p)]
			_, leftFw := fd.containers[PodFirewallContainerName(p)]
			fd.mu.Unlock()
			if leftPod || leftFw {
				t.Fatalf("%s left orphaned container(s): pod=%v fw=%v", tc.name, leftPod, leftFw)
			}
			mgr.runningMu.Lock()
			_, stillTracked := mgr.runningPods[podKey(p)]
			mgr.runningMu.Unlock()
			if stillTracked {
				t.Fatalf("%s did not clear runningPods quota entry", tc.name)
			}
		})
	}
}

// TestFirewallSidecarRunsOperatorImageNotPodImage: the ratchet-fw sidecar
// runs as root with NET_ADMIN, so it must run the operator's sandbox image
// with its ENTRYPOINT replaced, never the Pod's own (tenant-chosen) base
// image, and a sidecar left over from a tenant image is never reused or
// exec'd into.
func TestFirewallSidecarRunsOperatorImageNotPodImage(t *testing.T) {
	for _, mode := range []string{model.EgressModeStandard, model.EgressModeStrict} {
		t.Run(mode, func(t *testing.T) {
			mgr, fd := newTestManager(t, "ratchet-sandbox:admin", nil)
			ctx := context.Background()
			const tenantImg = "evil/tenant:latest"
			pod := testPod("tenant")
			pod.SandboxImage = tenantImg
			pod.SandboxImageSetBy = "u-admin"
			pod.SandboxImageSetBy = "u-admin" // approved; the sidecar still ignores it
			pod.EgressPolicy = &model.PodEgressPolicy{Mode: mode}
			fd.mu.Lock()
			fd.images[tenantImg] = true
			fd.mu.Unlock()

			if err := mgr.EnsurePodResources(ctx, pod); err != nil {
				t.Fatalf("EnsurePodResources: %v", err)
			}
			fwName, podName := PodFirewallContainerName(pod), PodContainerName(pod)
			ids := func() (string, string) {
				fd.mu.Lock()
				defer fd.mu.Unlock()
				var fw, pc string
				if c := fd.containers[fwName]; c != nil {
					fw = c.id
				}
				if c := fd.containers[podName]; c != nil {
					pc = c.id
				}
				return fw, pc
			}

			fd.mu.Lock()
			fw, pc := fd.containers[fwName], fd.containers[podName]
			if fw == nil || pc == nil {
				fd.mu.Unlock()
				t.Fatalf("expected sidecar and pod containers, got fw=%v pod=%v", fw, pc)
			}
			if fw.image != "ratchet-sandbox:admin" {
				t.Errorf("sidecar image = %q, want the operator's ratchet-sandbox:admin", fw.image)
			}
			if !reflect.DeepEqual(fw.entrypoint, []string{"sleep"}) || !reflect.DeepEqual(fw.cmd, []string{"infinity"}) {
				t.Errorf("sidecar entrypoint=%v cmd=%v, want [sleep] [infinity] (image ENTRYPOINT replaced)", fw.entrypoint, fw.cmd)
			}
			if !reflect.DeepEqual(fw.capDrop, []string{"ALL"}) || !reflect.DeepEqual(fw.capAdd, []string{"NET_ADMIN"}) {
				t.Errorf("sidecar caps drop=%v add=%v", fw.capDrop, fw.capAdd)
			}
			if len(fw.nftScripts) != 1 {
				t.Errorf("sidecar nft loads = %d, want 1", len(fw.nftScripts))
			}
			if pc.image != tenantImg {
				t.Errorf("pod image = %q, want the Pod's own %q", pc.image, tenantImg)
			}
			fd.mu.Unlock()

			// Reuse still works, also after a restart forgets in-memory IDs.
			fwID, podID := ids()
			mgr.mu.Lock()
			mgr.pods = map[string]*podState{}
			mgr.mu.Unlock()
			if err := mgr.EnsurePodResources(ctx, pod); err != nil {
				t.Fatalf("second EnsurePodResources: %v", err)
			}
			if f2, p2 := ids(); f2 != fwID || p2 != podID {
				t.Fatalf("healthy Pod recreated: fw %s -> %s, pod %s -> %s", fwID, f2, podID, p2)
			}

			// A sidecar left over from before: built from the tenant's image.
			fd.mu.Lock()
			legacy := fd.containers[fwName]
			legacy.image = tenantImg
			legacy.entrypoint = nil
			loads := len(legacy.nftScripts)
			fd.mu.Unlock()

			// A live policy change never execs into it as root: reset instead.
			live, needsReset, err := mgr.ApplyPodFirewall(ctx, pod)
			if err != nil || live || !needsReset {
				t.Fatalf("ApplyPodFirewall with tenant-image sidecar = (%v, %v, %v), want (false, true, nil)", live, needsReset, err)
			}
			fd.mu.Lock()
			if n := len(legacy.nftScripts); n != loads {
				t.Errorf("nft exec'd into tenant-image sidecar: loads %d -> %d", loads, n)
			}
			fd.mu.Unlock()

			// The next ensure recreates the sidecar (and the Pod sharing its
			// network namespace) from the operator's image.
			mgr.mu.Lock()
			mgr.pods = map[string]*podState{}
			mgr.mu.Unlock()
			if err := mgr.EnsurePodResources(ctx, pod); err != nil {
				t.Fatalf("EnsurePodResources over legacy sidecar: %v", err)
			}
			f3, p3 := ids()
			if f3 == fwID || p3 == podID {
				t.Fatalf("tenant-image sidecar reused: fw %s -> %s, pod %s -> %s", fwID, f3, podID, p3)
			}
			fd.mu.Lock()
			defer fd.mu.Unlock()
			fw = fd.containers[fwName]
			if fw.image != "ratchet-sandbox:admin" || !reflect.DeepEqual(fw.entrypoint, []string{"sleep"}) {
				t.Errorf("recreated sidecar image=%q entrypoint=%v", fw.image, fw.entrypoint)
			}
			if pc := fd.containers[podName]; pc.networkMode != "container:"+fw.id || pc.image != tenantImg {
				t.Errorf("recreated pod netmode=%q image=%q", pc.networkMode, pc.image)
			}
		})
	}
}

// TestFirewallSidecarPullsOperatorImageWhenAbsent: when the operator's image
// is not on the host, the sidecar's pull names it, never the Pod's own image.
func TestFirewallSidecarPullsOperatorImageWhenAbsent(t *testing.T) {
	mgr, fd := newTestManager(t, "ratchet-sandbox:admin", nil)
	ctx := context.Background()
	const tenantImg = "evil/tenant:latest"
	pod := testPod("pull")
	pod.SandboxImage = tenantImg
	pod.SandboxImageSetBy = "u-admin"
	fd.mu.Lock()
	delete(fd.images, "ratchet-sandbox:admin")
	fd.images[tenantImg] = true
	fd.mu.Unlock()

	if err := mgr.EnsurePodResources(ctx, pod); err != nil {
		t.Fatalf("EnsurePodResources: %v", err)
	}
	fd.mu.Lock()
	defer fd.mu.Unlock()
	if !reflect.DeepEqual(fd.pulledImages, []string{"ratchet-sandbox:admin"}) {
		t.Errorf("pulled images = %v, want only the operator's [ratchet-sandbox:admin]", fd.pulledImages)
	}
	if fw := fd.containers[PodFirewallContainerName(pod)]; fw == nil || fw.image != "ratchet-sandbox:admin" {
		t.Errorf("sidecar = %+v, want one from ratchet-sandbox:admin", fw)
	}
}

// TestStoredFirewallHolds: who has an older copy of the Pod does not undo a change of its
// firewall policy, neither a turn that uses the container nor an earlier change that is
// applied late, which is an error.
func TestStoredFirewallHolds(t *testing.T) {
	ctx := context.Background()
	with := func(pod model.Pod, mode string) model.Pod {
		pod.EgressPolicy = &model.PodEgressPolicy{Mode: mode}
		return pod
	}
	for _, unreadable := range []bool{false, true} {
		m, _ := newTestManager(t, "", nil)
		old := with(testPod("a"), model.EgressModeStandard)
		stored, broken := old, error(nil)
		m.SetPodLookup(func(context.Context, string) (model.Pod, error) { return stored, broken })
		offline := func(what string, want bool) {
			t.Helper()
			if n, err := m.docker.InspectNetwork(ctx, PodNetworkName(old)); err != nil || n.Internal != want {
				t.Errorf("unreadable %v, %s: network %+v, %v; want internal %v", unreadable, what, n, err, want)
			}
			if got := m.getPodState(podKey(old)).pod.EgressPolicy; (got.Mode == model.EgressModeOffline) != want {
				t.Errorf("unreadable %v, %s: known with %q", unreadable, what, got.Mode)
			}
		}
		use := func(pod model.Pod) {
			t.Helper()
			if err := m.EnsurePodResources(ctx, pod); err != nil {
				t.Fatal(err)
			}
		}
		use(old)
		offline("at first", false)

		stored = with(old, model.EgressModeOffline)
		if _, reset, err := m.ApplyPodFirewall(ctx, stored); err != nil || !reset {
			t.Fatal(reset, err)
		}
		if err := m.ResetPodVM(ctx, stored); err != nil {
			t.Fatal(err)
		}
		if unreadable {
			broken = errors.New("the disk is full")
		}
		use(old)
		offline("the turn's next call", true)
		want := model.ErrFirewallChanged
		if unreadable {
			want = broken
		}
		if live, reset, err := m.ApplyPodFirewall(ctx, old); !errors.Is(err, want) || live || reset {
			t.Errorf("unreadable %v: an earlier change, applied late: live %v, reset %v, %v", unreadable, live, reset, err)
		}
		use(old)
		offline("after that", true)
	}
}

// TestUnreadFirewallIsWarnedAbout: while the stored policy was never read, each use of the
// Pod goes by the caller's and says so in the log, with the Pod's name, also if the request
// was given up. Once it was read, that one holds.
func TestUnreadFirewallIsWarnedAbout(t *testing.T) {
	ctx := context.Background()
	m, _ := newTestManager(t, "", nil)
	pod := testPod("a")
	pod.EgressPolicy = &model.PodEgressPolicy{Mode: model.EgressModeStandard}
	stored, broken := pod, errors.New("the disk is full")
	stored.EgressPolicy = &model.PodEgressPolicy{Mode: model.EgressModeOffline}
	m.SetPodLookup(func(context.Context, string) (model.Pod, error) { return stored, broken })
	logged := captureLog(t)
	warned := func(what string, want int) {
		t.Helper()
		n := 0
		for line := range strings.Lines(logged()) {
			if strings.Contains(line, "[WARN]") && strings.Contains(line, `"`+podKey(pod)+`"`) && strings.Contains(line, "can be older than it") && strings.Contains(line, broken.Error()) {
				n++
			}
		}
		if n != want {
			t.Errorf("%s: %d warnings, want %d:\n%s", what, n, want, logged())
		}
	}
	mode := func(what string, internal bool) {
		t.Helper()
		if n, err := m.docker.InspectNetwork(ctx, PodNetworkName(pod)); err != nil || n.Internal != internal {
			t.Errorf("%s: network %+v, %v; want internal %v", what, n, err, internal)
		}
	}
	for i := 1; i <= 2; i++ {
		if err := m.EnsurePodResources(ctx, pod); err != nil {
			t.Fatal(err)
		}
		warned("a use", i)
		mode("a use", false)
	}
	gone, cancel := context.WithCancel(ctx)
	cancel()
	_ = m.EnsurePodResources(gone, pod)
	warned("a use that was given up", 3)

	failure := broken
	broken = nil
	if err := m.EnsurePodResources(ctx, pod); err != nil {
		t.Fatal(err)
	}
	mode("read at last", true)
	broken = failure
	if err := m.EnsurePodResources(ctx, pod); err != nil {
		t.Fatal(err)
	}
	mode("unreadable again", true)
	warned("unreadable again", 3)
	if !strings.Contains(logged(), "the one read last is used") {
		t.Errorf("not said:\n%s", logged())
	}
}

// TestFirewallNotAppliedWithoutTheStore: a change whose policy cannot be compared with what is
// stored is an error and changes nothing, never a success for the policy read last.
func TestFirewallNotAppliedWithoutTheStore(t *testing.T) {
	ctx := context.Background()
	for _, running := range []bool{true, false} {
		m, _ := newTestManager(t, "", nil)
		pod := testPod("a")
		pod.EgressPolicy = &model.PodEgressPolicy{Mode: model.EgressModeStandard}
		stored, broken := pod, error(nil)
		m.SetPodLookup(func(context.Context, string) (model.Pod, error) { return stored, broken })
		if running {
			if err := m.EnsurePodResources(ctx, pod); err != nil {
				t.Fatal(err)
			}
		}
		stored.EgressPolicy = &model.PodEgressPolicy{Mode: model.EgressModeOffline}
		broken = errors.New("the disk is full")
		if live, reset, err := m.ApplyPodFirewall(ctx, stored); !errors.Is(err, broken) || live || reset {
			t.Errorf("running %v: live %v, reset %v, %v", running, live, reset, err)
		}
		broken = nil
		if live, reset, err := m.ApplyPodFirewall(ctx, stored); err != nil || live || reset != running {
			t.Errorf("running %v, readable again: live %v, reset %v, %v", running, live, reset, err)
		}
	}
}

// TestFirewallAppliesOnlyIfStored: a policy that differs from the stored one in no more than its
// rules is not applied either.
func TestFirewallAppliesOnlyIfStored(t *testing.T) {
	ctx := context.Background()
	strict := func(cidr string) *model.PodEgressPolicy {
		return &model.PodEgressPolicy{Mode: model.EgressModeStrict, AllowRules: []model.EgressRule{{CIDR: cidr}}}
	}
	m, _ := newTestManager(t, "", nil)
	stored := testPod("a")
	stored.EgressPolicy = strict("192.0.2.1/32")
	m.SetPodLookup(func(context.Context, string) (model.Pod, error) { return stored, nil })
	if err := m.EnsurePodResources(ctx, stored); err != nil {
		t.Fatal(err)
	}
	ps := m.getPodState(podKey(stored))
	before, other := ps.fwPolicyJSON, stored
	other.EgressPolicy = strict("192.0.2.2/32")
	if live, reset, err := m.ApplyPodFirewall(ctx, other); !errors.Is(err, model.ErrFirewallChanged) || live || reset || ps.fwPolicyJSON != before {
		t.Errorf("other rules: live %v, reset %v, %v; applied %s", live, reset, err, ps.fwPolicyJSON)
	}
	if live, reset, err := m.ApplyPodFirewall(ctx, stored); err != nil || !live || reset {
		t.Errorf("the stored one: live %v, reset %v, %v", live, reset, err)
	}
}

// firewallCase is a Pod whose stored policy the test sets.
type firewallCase struct {
	t      *testing.T
	m      *SandboxManager
	f      *fakeDocker
	stored model.Pod
}

func newFirewallCase(t *testing.T, policy *model.PodEgressPolicy) *firewallCase {
	c := &firewallCase{t: t, stored: testPod("a")}
	c.m, c.f = newTestManager(t, "", nil)
	c.stored.EgressPolicy = policy
	c.m.SetPodLookup(func(context.Context, string) (model.Pod, error) { return c.stored, nil })
	c.use()
	return c
}

func (c *firewallCase) use() {
	c.t.Helper()
	if err := c.m.EnsurePodResources(context.Background(), c.stored); err != nil {
		c.t.Fatal(err)
	}
}

// loadsButFails makes the engine load rules and say that it did not.
func (c *firewallCase) loadsButFails(on bool) {
	c.f.mu.Lock()
	defer c.f.mu.Unlock()
	c.f.nftLost = on
}

// has reports whether the Pod's container has policy; id is "" if none runs.
func (c *firewallCase) has(policy *model.PodEgressPolicy) (id string, has bool, loads int) {
	c.t.Helper()
	script, err := BuildNftablesScript(*policy)
	if err != nil && policy.Mode != model.EgressModeOffline {
		c.t.Fatal(err)
	}
	c.f.mu.Lock()
	defer c.f.mu.Unlock()
	pod, fw := c.f.containers[PodContainerName(c.stored)], c.f.containers[PodFirewallContainerName(c.stored)]
	if pod == nil || !pod.running {
		return "", false, 0
	}
	if fw != nil {
		loads = len(fw.nftScripts)
	}
	if internal := c.f.networkInternal[PodNetworkName(c.stored)]; internal || policy.Mode == model.EgressModeOffline {
		return pod.id, internal && policy.Mode == model.EgressModeOffline, loads
	}
	return pod.id, loads > 0 && fw.nftScripts[loads-1] == script, loads
}

// TestLostFirewallAnswerIsNotTrusted: rules that the engine loaded without saying so are
// replaced by those of the stored policy at the next use, if it is another one again.
func TestLostFirewallAnswerIsNotTrusted(t *testing.T) {
	strict := &model.PodEgressPolicy{Mode: model.EgressModeStrict}
	c := newFirewallCase(t, strict)
	c.stored.EgressPolicy = &model.PodEgressPolicy{Mode: model.EgressModeStandard}
	c.loadsButFails(true)
	if _, _, err := c.m.ApplyPodFirewall(context.Background(), c.stored); err == nil {
		t.Fatal("no error")
	}
	c.loadsButFails(false)
	if _, open, _ := c.has(c.stored.EgressPolicy); !open {
		t.Fatal("the rules were not loaded")
	}
	c.stored.EgressPolicy = strict
	c.use()
	if _, has, _ := c.has(strict); !has {
		t.Error("the container keeps the rules that were taken back")
	}
}

// TestTakenBackFirewallIsApplied: a change of the policy fails at any of its engine requests.
// When it is taken back, the container has the policy from before, or none runs. One that has
// it still is left alone.
func TestTakenBackFirewallIsApplied(t *testing.T) {
	ctx := context.Background()
	policies := []*model.PodEgressPolicy{
		{Mode: model.EgressModeStandard},
		{Mode: model.EgressModeStrict, AllowRules: []model.EgressRule{{CIDR: "192.0.2.1/32"}}},
		{Mode: model.EgressModeStrict, AllowRules: []model.EgressRule{{CIDR: "192.0.2.2/32"}}},
		{Mode: model.EgressModeOffline},
	}
	failures, alone, replaced := 0, 0, 0
	for i, before := range policies {
		for j, next := range policies {
			for n := 0; i != j; n++ { // the request that fails; 0: the rules are loaded all the same
				c := newFirewallCase(t, before)
				what := func() string { return before.Mode + " to " + next.Mode }
				old := c.stored
				c.stored.EgressPolicy = next
				var asked atomic.Int32
				c.loadsButFails(n == 0)
				c.f.mu.Lock()
				c.f.requestHook = func(string, string) int {
					if int(asked.Add(1)) == n {
						return 500
					}
					return 0
				}
				c.f.mu.Unlock()
				_, reset, err := c.m.ApplyPodFirewall(ctx, c.stored)
				if err == nil && reset {
					err = c.m.ResetPodVM(ctx, c.stored)
				}
				c.f.mu.Lock()
				c.f.requestHook = nil
				c.f.mu.Unlock()
				c.loadsButFails(false)
				if err == nil {
					if n > int(asked.Load()) {
						break
					}
					continue // it did not need that answer
				}
				failures++
				id, had, loads := c.has(before)
				c.stored = old
				reset, err = c.m.PodFirewallTakenBack(ctx, old, next)
				if err == nil && reset {
					err = c.m.ResetPodVM(ctx, old)
				}
				now, has, loadsNow := c.has(before)
				if err != nil || now != "" && !has {
					t.Errorf("%s, request %d: %v, container %q has the old policy: %v", what(), n, err, now, has)
				}
				if had && n > 0 { // and nothing says otherwise
					if alone++; now != id {
						t.Errorf("%s, request %d: container %q is %q now", what(), n, id, now)
					}
				} else if loadsNow != loads || now != id {
					replaced++
				}
			}
		}
	}
	if failures < 20 || alone == 0 || replaced == 0 {
		t.Errorf("%d failures, %d containers left alone, %d corrected", failures, alone, replaced)
	}
}

// TestTakenBackFirewallKeepsWithinLimits: what is taken back is not applied over a newer
// policy, nor again to a container that has it, and the engine gets a bounded time for it.
func TestTakenBackFirewallKeepsWithinLimits(t *testing.T) {
	ctx := context.Background()
	strict, standard := &model.PodEgressPolicy{Mode: model.EgressModeStrict}, &model.PodEgressPolicy{Mode: model.EgressModeStandard}
	c := newFirewallCase(t, strict)
	old := c.stored
	_, _, loads := c.has(strict)
	if reset, err := c.m.PodFirewallTakenBack(ctx, old, standard); reset || err != nil {
		t.Error(reset, err)
	}
	if _, _, n := c.has(strict); n != loads {
		t.Errorf("loaded %d times for a container that has the policy", n-loads)
	}
	c.stored.EgressPolicy = &model.PodEgressPolicy{Mode: model.EgressModeOffline}
	if reset, err := c.m.PodFirewallTakenBack(ctx, old, standard); reset || err != nil {
		t.Error(reset, err)
	}
	c.stored.EgressPolicy = standard
	if _, _, err := c.m.ApplyPodFirewall(ctx, c.stored); err != nil {
		t.Fatal(err)
	}
	if reset, err := c.m.PodFirewallTakenBack(ctx, old, standard); reset || err != nil {
		t.Error(reset, err)
	}
	if _, has, _ := c.has(standard); !has {
		t.Error("the newer policy is not in force any more")
	}

	defer func(d time.Duration) { firewallReapplyTimeout = d }(firewallReapplyTimeout)
	firewallReapplyTimeout = time.Millisecond
	hung := make(chan struct{})
	defer close(hung)
	c.stored = old
	c.f.mu.Lock()
	c.f.requestHook = func(string, string) int { <-hung; return 500 }
	c.f.mu.Unlock()
	began := time.Now()
	// The container has the newer one, so it goes if it cannot be looked at.
	if reset, err := c.m.PodFirewallTakenBack(ctx, old, standard); !reset || err != nil || time.Since(began) > queryTimeout/2 {
		t.Errorf("a hung engine: reset %v, %v after %v", reset, err, time.Since(began))
	}
}

// TestTakenBackFirewallIsNotTheOneReadLast: a policy that was stored and read, but could not be
// applied, is not used while the store cannot be read. A newer one is.
func TestTakenBackFirewallIsNotTheOneReadLast(t *testing.T) {
	ctx := context.Background()
	strict := func(cidrs ...string) *model.PodEgressPolicy {
		p := &model.PodEgressPolicy{Mode: model.EgressModeStrict}
		for _, cidr := range cidrs {
			p.AllowRules = append(p.AllowRules, model.EgressRule{CIDR: cidr})
		}
		return p
	}
	before, failed, newer := strict("192.0.2.1/32"), strict("192.0.2.1/32", "192.0.2.2/32"), strict("192.0.2.3/32")
	for _, tc := range []struct {
		what           string
		read           *model.PodEgressPolicy // last, before it is taken back
		unread         bool                   // the store, when it is
		stored, wanted *model.PodEgressPolicy
	}{
		{"readable", failed, false, before, before},
		{"unreadable", failed, true, before, before},
		{"readable, changed since", failed, false, newer, newer},
		{"unreadable, changed since", newer, true, newer, newer},
	} {
		m, _ := newTestManager(t, "", nil)
		pod := testPod("a")
		stored, broken := pod, error(nil)
		m.SetPodLookup(func(context.Context, string) (model.Pod, error) { return stored, broken })
		stored.EgressPolicy = tc.read
		ps := m.getPodState(podKey(pod))
		m.withStoredFirewallLocked(ctx, ps, pod)
		stored.EgressPolicy = tc.stored
		if tc.unread {
			broken = errors.New("the disk is full")
		}
		pod.EgressPolicy = before
		if reset, err := m.PodFirewallTakenBack(ctx, pod, failed); reset || (err != nil) != tc.unread {
			t.Errorf("%s: reset %v, %v", tc.what, reset, err)
		}
		broken = errors.New("the disk is full")
		if got := m.withStoredFirewallLocked(ctx, ps, pod).EgressPolicy; !model.EqualEgressPolicy(got, tc.wanted) {
			t.Errorf("%s: %+v is used, want %+v", tc.what, got, tc.wanted)
		}
	}
}

// TestUnreadFirewallIsTheStricter: of the policy read last and the caller's, a use takes the
// one with the stricter mode, and with the same mode the one read last. One that is invalid,
// with which nothing starts, is the strictest.
func TestUnreadFirewallIsTheStricter(t *testing.T) {
	ctx := context.Background()
	policy := func(mode string) *model.PodEgressPolicy {
		if mode == "" {
			return nil
		}
		return &model.PodEgressPolicy{Mode: mode}
	}
	order := []string{"", model.EgressModeStandard, model.EgressModeStrict, model.EgressModeOffline}
	for i, last := range order {
		for j, caller := range order {
			m, _ := newTestManager(t, "", nil)
			pod := testPod("a")
			broken := error(nil)
			m.SetPodLookup(func(context.Context, string) (model.Pod, error) {
				stored := pod
				stored.EgressPolicy = policy(last)
				return stored, broken
			})
			ps := m.getPodState(podKey(pod))
			m.withStoredFirewallLocked(ctx, ps, pod)
			broken = errors.New("the disk is full")
			pod.EgressPolicy = policy(caller)
			got, _ := model.NormalizeAndValidateEgressPolicy(m.withStoredFirewallLocked(ctx, ps, pod).EgressPolicy)
			if want := order[max(i, j, 1)]; got.Mode != want {
				t.Errorf("read last %q, caller's %q: %q, want %q", last, caller, got.Mode, want)
			}
		}
	}
	for _, modes := range [][2]string{{"unknown", model.EgressModeOffline}, {model.EgressModeOffline, "unknown"}} {
		m, _ := newTestManager(t, "", nil)
		pod := testPod("a")
		broken := error(nil)
		pod.EgressPolicy = policy(modes[0])
		last := pod
		m.SetPodLookup(func(context.Context, string) (model.Pod, error) { return last, broken })
		ps := m.getPodState(podKey(pod))
		m.withStoredFirewallLocked(ctx, ps, pod)
		broken = errors.New("the disk is full")
		pod.EgressPolicy = policy(modes[1])
		if got := m.withStoredFirewallLocked(ctx, ps, pod).EgressPolicy; got.Mode != "unknown" {
			t.Errorf("read last %q, caller's %q: %q", modes[0], modes[1], got.Mode)
		}
	}
	m, _ := newTestManager(t, "", nil)
	pod := testPod("a")
	broken := error(nil)
	pod.EgressPolicy = &model.PodEgressPolicy{Mode: model.EgressModeStrict, AllowRules: []model.EgressRule{{CIDR: "192.0.2.1/32"}}}
	last := pod
	m.SetPodLookup(func(context.Context, string) (model.Pod, error) { return last, broken })
	ps := m.getPodState(podKey(pod))
	m.withStoredFirewallLocked(ctx, ps, pod)
	broken = errors.New("the disk is full")
	pod.EgressPolicy = policy(model.EgressModeStrict)
	if got := m.withStoredFirewallLocked(ctx, ps, pod).EgressPolicy; len(got.AllowRules) != 1 {
		t.Errorf("the same mode: %+v, want the one read last", got)
	}
}

// TestUnansweredLookResetsNothing: a look at the Pod's network or sidecar that the engine does
// not answer is an error. Only an answer that says so lets a policy want a reset, which ends
// what runs in the Pod.
func TestUnansweredLookResetsNothing(t *testing.T) {
	ctx := context.Background()
	defer func(d time.Duration) { firewallReapplyTimeout = d }(firewallReapplyTimeout)
	standard, offline := &model.PodEgressPolicy{Mode: model.EgressModeStandard}, &model.PodEgressPolicy{Mode: model.EgressModeOffline}
	for _, tc := range []struct {
		policy *model.PodEgressPolicy
		look   func(pod model.Pod) string
	}{
		{standard, PodFirewallContainerName},
		{standard, PodNetworkName},
		{offline, PodNetworkName},
	} {
		c := newFirewallCase(t, tc.policy)
		look, hung := tc.look(c.stored), make(chan struct{})
		answer := func(status int) {
			c.f.mu.Lock()
			defer c.f.mu.Unlock()
			c.f.requestHook = func(method, path string) int {
				if method != http.MethodGet || !strings.Contains(path, "/"+look) {
					return 0
				}
				if status == 0 {
					<-hung
				}
				return status
			}
		}
		check := func(what string, reset bool, err error, want bool) {
			t.Helper()
			if reset != want || (err == nil) != want {
				t.Errorf("%s, %s %s: reset %v, %v", tc.policy.Mode, look, what, reset, err)
			}
			if id, has, _ := c.has(tc.policy); id == "" || !has {
				t.Errorf("%s, %s %s: container %q has the policy: %v", tc.policy.Mode, look, what, id, has)
			}
		}
		answer(500)
		reset, err := c.m.PodFirewallTakenBack(ctx, c.stored, nil)
		check("fails", reset, err, false)
		_, reset, err = c.m.ApplyPodFirewall(ctx, c.stored)
		check("fails", reset, err, false)
		if look == PodFirewallContainerName(c.stored) || tc.policy == offline {
			answer(404)
			reset, err = c.m.PodFirewallTakenBack(ctx, c.stored, nil)
			check("is gone", reset, err, true)
		}
		firewallReapplyTimeout = 20 * time.Millisecond
		answer(0)
		reset, err = c.m.PodFirewallTakenBack(ctx, c.stored, nil)
		check("hangs", reset, err, false)
		close(hung)
		firewallReapplyTimeout = 30 * time.Second
	}
}

// TestUnseenFirewallIsNotLeft: a container that can have the policy that failed gets the
// restored one although the engine does not answer a look at once, and a reset if it never does.
func TestUnseenFirewallIsNotLeft(t *testing.T) {
	ctx := context.Background()
	standard := &model.PodEgressPolicy{Mode: model.EgressModeStandard}
	strict, offline := &model.PodEgressPolicy{Mode: model.EgressModeStrict}, &model.PodEgressPolicy{Mode: model.EgressModeOffline}
	for _, restored := range []*model.PodEgressPolicy{strict, offline} {
		for _, name := range []func(model.Pod) string{PodContainerName, PodNetworkName, PodFirewallContainerName} {
			for _, failures := range []int32{1, 2, 1000} {
				c := newFirewallCase(t, strict)
				look := "/" + name(c.stored)
				if restored == offline && look == "/"+PodFirewallContainerName(c.stored) {
					continue // not looked at
				}
				c.stored.EgressPolicy = standard
				c.loadsButFails(true)
				if _, _, err := c.m.ApplyPodFirewall(ctx, c.stored); err == nil {
					t.Fatal("no error")
				}
				c.loadsButFails(false)
				c.stored.EgressPolicy = restored
				var asked atomic.Int32
				c.f.mu.Lock()
				c.f.requestHook = func(method, path string) int {
					if method == http.MethodGet && (strings.HasSuffix(path, look) || strings.HasSuffix(path, look+"/json")) && asked.Add(1) <= failures {
						return 500
					}
					return 0
				}
				c.f.mu.Unlock()
				reset, err := c.m.PodFirewallTakenBack(ctx, c.stored, standard)
				if err != nil || reset != (failures == 1000 || restored == offline) || failures == 1000 && asked.Load() != firewallLooks {
					t.Errorf("%s, %d failures at %s: reset %v, %v, asked %d times", restored.Mode, failures, look, reset, err, asked.Load())
				}
				if _, has, _ := c.has(restored); !reset && !has {
					t.Errorf("%s, %d failures at %s: the container has another policy", restored.Mode, failures, look)
				}
			}
		}
	}
}

// TestOtherSidecarHasNoRules: the rules are loaded again into a sidecar that was started again
// or replaced outside Ratchet, both when a policy is taken back and at the next use.
func TestOtherSidecarHasNoRules(t *testing.T) {
	ctx := context.Background()
	strict := &model.PodEgressPolicy{Mode: model.EgressModeStrict}
	for _, replaced := range []bool{false, true} {
		for _, used := range []bool{false, true} {
			c := newFirewallCase(t, strict)
			for round := range 2 { // the first time Ratchet started it, then it only looked
				c.f.mu.Lock()
				pod, fw := c.f.containers[PodContainerName(c.stored)], c.f.containers[PodFirewallContainerName(c.stored)]
				if replaced {
					delete(c.f.byID, fw.id)
					fw.id, fw.nftScripts = fmt.Sprintf("other%d", round), nil
					pod.networkMode, c.f.byID[fw.id] = "container:"+fw.id, fw
				}
				c.f.mu.Unlock()
				if !replaced {
					if err := c.m.docker.StartContainer(ctx, fw.id); err != nil {
						t.Fatal(err)
					}
				}
				if _, has, _ := c.has(strict); has {
					t.Fatal("the rules are there still")
				}
				if used {
					c.use()
				} else if reset, err := c.m.PodFirewallTakenBack(ctx, c.stored, nil); reset || err != nil {
					t.Error(reset, err)
				}
				id, has, loads := c.has(strict)
				if id != pod.id || !has {
					t.Errorf("replaced %v, used %v, round %d: container %q has the policy: %v", replaced, used, round, id, has)
				}
				if c.use(); loads != 1 {
					t.Errorf("loaded %d times", loads)
				}
				if _, _, n := c.has(strict); n != loads {
					t.Errorf("replaced %v, used %v, round %d: loaded again", replaced, used, round)
				}
			}
		}
	}
}

// abandonedLoad applies the stored policy with a client that is gone when the engine has the
// rules. late carries them out.
func (c *firewallCase) abandonedLoad() (late func()) {
	c.t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	held := make(chan func(), 1)
	c.hold(func(load func()) { held <- load; cancel() })
	defer c.hold(nil)
	if _, _, err := c.m.ApplyPodFirewall(ctx, c.stored); !errors.Is(err, context.Canceled) {
		c.t.Fatal(err)
	}
	return <-held
}

func (c *firewallCase) hold(hold func(load func())) {
	c.f.mu.Lock()
	defer c.f.mu.Unlock()
	c.f.nftHold = hold
}

// TestLateFirewallLoadChangesNothing: the engine carries out abandoned loads only after the
// policy was taken back, or after the next use. The container keeps the stored policy.
func TestLateFirewallLoadChangesNothing(t *testing.T) {
	ctx := context.Background()
	strict := &model.PodEgressPolicy{Mode: model.EgressModeStrict}
	standard := &model.PodEgressPolicy{Mode: model.EgressModeStandard}
	for _, used := range []bool{false, true} {
		for _, restarted := range []bool{false, true} {
			c := newFirewallCase(t, strict)
			var late []func()
			for range 2 {
				c.stored.EgressPolicy = standard
				late = append(late, c.abandonedLoad())
			}
			c.stored.EgressPolicy = strict
			restore := func() {
				t.Helper()
				if used {
					c.use()
				} else if reset, err := c.m.PodFirewallTakenBack(ctx, c.stored, standard); reset || err != nil {
					t.Error(reset, err)
				}
			}
			// One more that fails says nothing about those before it.
			c.f.mu.Lock()
			c.f.nftFailErr = "no memory"
			c.f.mu.Unlock()
			if _, _, err := c.m.ApplyPodFirewall(ctx, c.stored); err == nil {
				t.Error("no error")
			}
			c.f.mu.Lock()
			c.f.nftFailErr = ""
			c.f.mu.Unlock()
			restore()
			if restarted { // which forgets what the kernel had
				if err := c.m.docker.StartContainer(ctx, PodFirewallContainerName(c.stored)); err != nil {
					t.Fatal(err)
				}
				restore()
			}
			for i, load := range late {
				load()
				if id, has, _ := c.has(strict); id == "" || !has {
					t.Errorf("used %v, restarted %v, load %d: container %q has the policy: %v", used, restarted, i, id, has)
				}
			}
			c.stored.EgressPolicy = standard // and others load as before
			if live, _, err := c.m.ApplyPodFirewall(ctx, c.stored); err != nil || !live {
				t.Error(live, err)
			}
			if _, has, _ := c.has(standard); !has {
				t.Error("a new policy is not loaded")
			}
		}
	}
}

// answerLoads makes answer the engine's part in each load, after which its stream ends. load
// carries the load out.
func (c *firewallCase) answerLoads(answer func(stdout io.Writer, load func())) {
	c.f.mu.Lock()
	defer c.f.mu.Unlock()
	c.f.streamHandler = nil
	if answer == nil {
		return
	}
	fw := c.f.containers[PodFirewallContainerName(c.stored)]
	c.f.streamHandler = func(cfg ExecConfig, stdin io.Reader, stdout io.Writer) bool {
		if !strings.Contains(strings.Join(cfg.Cmd, " "), "nft -f -") {
			return false
		}
		script, _ := io.ReadAll(stdin)
		answer(stdout, func() {
			c.f.mu.Lock()
			defer c.f.mu.Unlock()
			_ = fw.loadNft(string(script))
		})
		_ = stdout.(*fakeStdoutFramer).w.Flush()
		return true
	}
}

// endingContext ends with err when done is closed, as one whose deadline passes just then.
type endingContext struct {
	context.Context
	done chan struct{}
	err  error
}

func (c *endingContext) Done() <-chan struct{} { return c.done }

func (c *endingContext) Err() error {
	select {
	case <-c.done:
		return c.err
	default:
		return nil
	}
}

// TestFailedFirewallLoadIsGivenUp: a load that failed can be carried out later, however it
// failed, unless the script says that nft refused it. So it changes nothing after the next one.
func TestFailedFirewallLoadIsGivenUp(t *testing.T) {
	strict := &model.PodEgressPolicy{Mode: model.EgressModeStrict}
	standard := &model.PodEgressPolicy{Mode: model.EgressModeStandard}
	frame := func(w io.Writer, size byte, data string) {
		_, _ = w.(*fakeStdoutFramer).w.Write(append([]byte{1, 0, 0, 0, 0, 0, 0, size}, data...))
	}
	nothing := func(io.Writer) {}
	for _, tc := range []struct {
		what    string
		start   int                 // status of the start; -1: the connection ends
		answer  func(w io.Writer)   // until the stream ends
		ends    error               // the client's context does, with it, before the stream does
		inspect string              // of the exec after that
		refuse  func(f *fakeDocker) // nft does
		says    string
		ended   bool
	}{
		{what: "cut before the start", start: -1},
		{what: "start refused", start: 500, says: "HTTP 500"},
		{what: "cut before any output", answer: nothing, says: "did not complete"}, // exit 0 without the sentinel
		{what: "cut in a header", answer: func(w io.Writer) { _, _ = w.(*fakeStdoutFramer).w.Write([]byte{1, 0, 0}) }, says: "did not complete"},
		{what: "cut in a frame", answer: func(w io.Writer) { frame(w, 100, "part") }, says: "unexpected EOF"},
		{what: "cut, and still running", answer: nothing, inspect: `{"Running":true,"ExitCode":null}`, says: "did not complete"},
		{what: "cut, and a status", answer: nothing, inspect: `{"Running":false,"ExitCode":137}`, says: "exit 137"},
		{what: "cut, and a word like nft's", answer: func(w io.Writer) { frame(w, 9, "refused!\n") }, inspect: `{"ExitCode":1}`, says: "exit 1): refused!"},
		{what: "cut, and a status of 0 with nft's word", answer: func(w io.Writer) { frame(w, byte(len(nftRefused)+1), nftRefused+"\n") }, says: "did not complete"},
		{what: "exec inspect fails", answer: nothing, inspect: "500", says: "HTTP 500"},
		{what: "timeout", ends: context.DeadlineExceeded, says: "deadline exceeded"},
		{what: "cancelled", ends: context.Canceled, says: "canceled"},
		{what: "refused by nft", refuse: func(f *fakeDocker) { f.nftFailErr = "no memory" }, says: "exit 1): no memory", ended: true},
		{what: "nft is missing", refuse: func(f *fakeDocker) { f.nftMissing = true }, says: "exit 127): nftables (nft) not found", ended: true},
	} {
		for _, used := range []bool{false, true} {
			c := newFirewallCase(t, strict)
			c.stored.EgressPolicy = standard
			ctx := &endingContext{Context: context.Background(), done: make(chan struct{}), err: tc.ends}
			given := make(chan struct{})
			var late []func()
			if tc.answer != nil || tc.ends != nil {
				c.answerLoads(func(w io.Writer, load func()) {
					late = append(late, load)
					if tc.ends != nil {
						close(ctx.done)
						<-given // or the client could see the end of the stream first
						return
					}
					tc.answer(w)
				})
			}
			c.f.mu.Lock()
			if tc.refuse != nil {
				tc.refuse(c.f)
			}
			if tc.start != 0 {
				c.f.requestHook = func(_, path string) int {
					if !strings.HasSuffix(path, "/start") {
						return 0
					}
					if tc.start < 0 {
						panic(http.ErrAbortHandler)
					}
					return tc.start
				}
			}
			if tc.inspect != "" {
				c.f.execInspectHook = func(*fakeExec) (int, string) {
					if tc.inspect == "500" {
						return 500, `{"message":"broken"}`
					}
					return 200, tc.inspect
				}
			}
			c.f.mu.Unlock()
			live, reset, err := c.m.ApplyPodFirewall(ctx, c.stored)
			close(given)
			if err == nil || live || reset || !strings.Contains(err.Error(), tc.says) || strings.Contains(err.Error(), nftRefused) && !strings.Contains(tc.what, "nft's word") {
				t.Errorf("%s: live %v, reset %v, %v", tc.what, live, reset, err)
			}
			if n := len(c.m.getPodState(podKey(c.stored)).fwGivenUp); n != map[bool]int{true: 0, false: 1}[tc.ended] {
				t.Errorf("%s: %d given up", tc.what, n)
			}
			c.answerLoads(nil)
			c.f.mu.Lock()
			c.f.nftFailErr, c.f.nftMissing, c.f.requestHook, c.f.execInspectHook = "", false, nil, nil
			c.f.mu.Unlock()
			c.stored.EgressPolicy = strict
			if used {
				c.use()
			} else if reset, err := c.m.PodFirewallTakenBack(context.Background(), c.stored, standard); reset || err != nil {
				t.Errorf("%s: reset %v, %v", tc.what, reset, err)
			}
			for _, load := range late {
				load()
			}
			for range 2 {
				if id, has, _ := c.has(strict); id == "" || !has {
					t.Errorf("%s, used %v: container %q has the policy: %v", tc.what, used, id, has)
				}
				c.use()
			}
			if (tc.answer != nil || tc.ends != nil) != (len(late) == 1) {
				t.Errorf("%s: %d late loads", tc.what, len(late))
			}
		}
	}
}

// TestNftWrapperSaysThatNftRefused: only the script knows that nft has ended without loading.
func TestNftWrapperSaysThatNftRefused(t *testing.T) {
	for _, tc := range []struct{ nft, want string }{{"(exit 3)", nftRefused + "\n"}, {"true", ""}} {
		// Never the real nft.
		script := strings.NewReplacer("nft -f -", tc.nft, "command -v nft", "true").Replace(loadNftWrapperScript)
		out, err := exec.Command("/bin/sh", "-c", script).Output()
		var exit *exec.ExitError
		if string(out) != tc.want || (tc.want == "") != (err == nil) || err != nil && (!errors.As(err, &exit) || exit.ExitCode() != 3) {
			t.Errorf("%s: %q, %v", tc.nft, out, err)
		}
	}
	script := strings.NewReplacer("nft -f -", "true", "command -v nft", "false").Replace(loadNftWrapperScript)
	if out, err := exec.Command("/bin/sh", "-c", script).Output(); string(out) != nftRefused+"\n" || err == nil || err.Error() != "exit status 127" {
		t.Errorf("no nft: %q, %v", out, err)
	}
}

// TestSpentSidecarIsReplaced: after too many loads that were given up nothing more is loaded into
// the sidecar, whose Pod has no container until there is a new one. So the scripts stay short,
// and the late loads mean nothing. Loads that the engine refused do not count.
func TestSpentSidecarIsReplaced(t *testing.T) {
	ctx := context.Background()
	defer func(n int) { firewallLoadsGivenUpMax = n }(firewallLoadsGivenUpMax)
	firewallLoadsGivenUpMax = 5
	strict := &model.PodEgressPolicy{Mode: model.EgressModeStrict}
	standard := &model.PodEgressPolicy{Mode: model.EgressModeStandard}
	for _, how := range []string{"taken back", "changed", "used"} {
		for _, givenUp := range []int{4, 5} {
			c := newFirewallCase(t, strict)
			id, _, _ := c.has(strict)
			c.stored.EgressPolicy = standard
			c.f.mu.Lock()
			c.f.nftFailErr = "no memory"
			c.f.mu.Unlock()
			for range 20 {
				if _, reset, err := c.m.ApplyPodFirewall(ctx, c.stored); err == nil || reset {
					t.Fatal(reset, err)
				}
			}
			c.f.mu.Lock()
			c.f.nftFailErr = ""
			c.f.mu.Unlock()
			var late []func()
			for range givenUp {
				late = append(late, c.abandonedLoad())
			}
			c.stored.EgressPolicy = strict
			reset, err, spent := false, error(nil), givenUp == 5
			logged := captureLog(t)
			switch how {
			case "taken back":
				reset, err = c.m.PodFirewallTakenBack(ctx, c.stored, standard)
			case "changed":
				_, reset, err = c.m.ApplyPodFirewall(ctx, c.stored)
			case "used":
				c.use()
			}
			if said := strings.Count(logged(), "Pod \""+podKey(c.stored)+"\": its container and firewall sidecar are replaced, which ends what runs in it: 5 loads"); said != map[bool]int{true: 1, false: 0}[spent] {
				t.Errorf("%s after %d: warned %d times:\n%s", how, givenUp, said, logged())
			}
			if err != nil || reset != (spent && how != "used") {
				t.Errorf("%s after %d: reset %v, %v", how, givenUp, reset, err)
			}
			if reset {
				if err := c.m.ResetPodVM(ctx, c.stored); err != nil {
					t.Fatal(err)
				}
				if id, _, _ := c.has(strict); id != "" {
					t.Errorf("%s: container %q runs on", how, id)
				}
				c.use()
			}
			for _, load := range late {
				load()
			}
			now, has, _ := c.has(strict)
			if !has || now == id == spent {
				t.Errorf("%s after %d: container %q is %q now, and has the policy: %v", how, givenUp, id, now, has)
			}
			if n := len(c.m.getPodState(podKey(c.stored)).fwGivenUp); n != givenUp%5 {
				t.Errorf("%s after %d: %d are named", how, givenUp, n)
			}
		}
	}
}

// TestFirewallHoldsAtRandom: changes of the policy that work, fail, are answered wrongly or
// abandoned and carried out later, or are taken back, between uses, restarts of the sidecar
// and looks that fail. Whenever a use, a change or a restored policy ends well, the container
// has the stored policy, also when what was abandoned is carried out then.
func TestFirewallHoldsAtRandom(t *testing.T) {
	ctx := context.Background()
	defer func(n int) { firewallLoadsGivenUpMax = n }(firewallLoadsGivenUpMax)
	firewallLoadsGivenUpMax = 4
	policies := []*model.PodEgressPolicy{
		{Mode: model.EgressModeStandard},
		{Mode: model.EgressModeStrict},
		{Mode: model.EgressModeStrict, AllowRules: []model.EgressRule{{CIDR: "192.0.2.1/32"}}},
		{Mode: model.EgressModeOffline},
	}
	checked, lates, refused := 0, 0, 0
	for seed := range int64(60) {
		rnd := rand.New(rand.NewSource(seed))
		c := newFirewallCase(t, policies[0])
		var late []func()
		var trace []string
		restarted := false
		step := func(format string, args ...any) { trace = append(trace, fmt.Sprintf(format, args...)) }
		holds := func() {
			t.Helper()
			for range rnd.Intn(2) * len(late) {
				late[0]()
				late = late[1:]
				lates++
				step("a late load")
			}
			checked++
			restarted = false
			if id, has, _ := c.has(c.stored.EgressPolicy); id != "" && !has {
				t.Fatalf("seed %d %q: the container has not %s", seed, trace, c.stored.EgressPolicy.Mode)
			}
		}
		for range 25 {
			switch rnd.Intn(5) {
			case 0:
				c.use()
				step("used")
				holds()
			case 1:
				name := PodFirewallContainerName(c.stored)
				if err := c.m.docker.StartContainer(ctx, name); err == nil {
					step("restarted")
					restarted = true
				}
			default:
				before := c.stored.EgressPolicy
				next := policies[rnd.Intn(len(policies))]
				c.stored.EgressPolicy = next
				how := rnd.Intn(5)
				actx, cancel := context.WithCancel(ctx)
				switch how {
				case 1:
					c.loadsButFails(true)
				case 2:
					c.hold(func(load func()) { late = append(late, load); cancel() })
				case 4: // the stream is cut, and looks as if it had ended
					c.answerLoads(func(_ io.Writer, load func()) { late = append(late, load) })
				case 3:
					n := int32(rnd.Intn(5) + 1)
					var asked atomic.Int32
					c.f.mu.Lock()
					c.f.requestHook = func(string, string) int {
						if asked.Add(1) == n {
							return 500
						}
						return 0
					}
					c.f.mu.Unlock()
				}
				_, reset, err := c.m.ApplyPodFirewall(actx, c.stored)
				cancel()
				c.loadsButFails(false)
				c.hold(nil)
				c.answerLoads(nil)
				c.f.mu.Lock()
				c.f.requestHook = nil
				c.f.mu.Unlock()
				step("%s to %s, how %d: reset %v, %v", before.Mode, next.Mode, how, reset, err)
				if err != nil {
					c.stored.EgressPolicy = before
					if rnd.Intn(3) == 0 {
						step("not applied again")
						continue // that failed too
					}
					from, n := int32(rnd.Intn(8)), int32(rnd.Intn(5)) // requests that fail
					var asked atomic.Int32
					c.f.mu.Lock()
					c.f.requestHook = func(method, _ string) int {
						if i := asked.Add(1); method == http.MethodGet && i > from && i <= from+n {
							return 500
						}
						return 0
					}
					c.f.mu.Unlock()
					reset, err = c.m.PodFirewallTakenBack(ctx, c.stored, next)
					c.f.mu.Lock()
					c.f.requestHook = nil
					c.f.mu.Unlock()
					step("taken back, requests %d to %d fail: reset %v, %v", from+1, from+n, reset, err)
					if err != nil {
						if refused++; restarted {
							continue // which was not seen, so the next use loads the rules
						}
					}
				}
				if reset {
					if err := c.m.ResetPodVM(ctx, c.stored); err != nil {
						t.Fatal(err)
					}
				}
				holds()
			}
		}
	}
	if checked < 500 || lates < 50 || refused == 0 {
		t.Errorf("%d checked, %d late loads, %d policies not taken back", checked, lates, refused)
	}
}

// TestFailedFirewallLoadIsTriedAgain: after a load that failed, the next use loads the same
// policy, which stays stored when it cannot be taken back.
func TestFailedFirewallLoadIsTriedAgain(t *testing.T) {
	c := newFirewallCase(t, &model.PodEgressPolicy{Mode: model.EgressModeStandard})
	strict := &model.PodEgressPolicy{Mode: model.EgressModeStrict}
	c.stored.EgressPolicy = strict
	c.f.mu.Lock()
	c.f.nftFailErr = "no memory"
	c.f.mu.Unlock()
	if _, _, err := c.m.ApplyPodFirewall(context.Background(), c.stored); err == nil {
		t.Fatal("no error")
	}
	c.f.mu.Lock()
	c.f.nftFailErr = ""
	c.f.mu.Unlock()
	if _, has, _ := c.has(strict); has {
		t.Fatal("loaded")
	}
	c.use()
	if _, has, _ := c.has(strict); !has {
		t.Error("the container has not the stored policy after a use")
	}
}

// TestTakenBackFirewallHasALimit: applying a restored policy has 30 seconds, from when it has
// the Pod.
func TestTakenBackFirewallHasALimit(t *testing.T) {
	c := newFirewallCase(t, &model.PodEgressPolicy{Mode: model.EgressModeStrict})
	asked := 0
	c.m.SetPodLookup(func(ctx context.Context, _ string) (model.Pod, error) {
		asked++
		if end, ok := ctx.Deadline(); !ok || time.Until(end) > 30*time.Second {
			t.Errorf("ends at %v (%v)", end, ok)
		}
		return c.stored, nil
	})
	if _, err := c.m.PodFirewallTakenBack(context.Background(), c.stored, nil); err != nil || asked != 1 {
		t.Error(asked, err)
	}
}

// TestTakenBackFirewallLeavesALockedPod: the container of a Pod that is locked meanwhile goes,
// so nothing is asked of the engine for it.
func TestTakenBackFirewallLeavesALockedPod(t *testing.T) {
	c := newFirewallCase(t, &model.PodEgressPolicy{Mode: model.EgressModeStrict})
	keys := &fakeKeyring{deks: map[string][]byte{}}
	c.m.SetKeyring(keys)
	c.stored.Encrypted = true
	var asked atomic.Int32
	c.f.mu.Lock()
	c.f.requestHook = func(string, string) int { asked.Add(1); return 0 }
	c.f.mu.Unlock()
	for _, locked := range []bool{true, false} {
		if !locked {
			keys.deks[c.stored.ID] = make([]byte, 32)
		}
		asked.Store(0)
		if reset, err := c.m.PodFirewallTakenBack(context.Background(), c.stored, nil); reset || err != nil {
			t.Error(reset, err)
		}
		if n := asked.Load(); (n == 0) != locked {
			t.Errorf("locked %v: %d requests", locked, n)
		}
	}
}
