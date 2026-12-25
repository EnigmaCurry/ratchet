package llm

import (
	"context"
	"errors"
	"fmt"
	"log"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"strconv"
	"strings"
	"syscall"
	"time"
	"unicode/utf8"

	"golang.org/x/net/idna"
)

// ErrSSRFBlocked is returned whenever a user-supplied LLM endpoint URL or a
// resolved dial/redirect IP violates the SSRF policy.
var ErrSSRFBlocked = errors.New("llm: endpoint URL blocked by SSRF policy")

// URLPolicy governs which LLM endpoint URLs and resolved IP addresses are
// permitted for a user or request.
type URLPolicy struct {
	// AllowPrivate permits private/LAN/loopback addresses and http:// URLs
	// (true for admins or users granted allow_private_llm_endpoints).
	// Cloud metadata addresses, IPv6 zones, transition/v4-embedding ranges,
	// and non-http(s) schemes are ALWAYS blocked.
	AllowPrivate bool

	// LookupIP optionally overrides DNS lookup for save-time validation tests.
	LookupIP func(ctx context.Context, host string) ([]netip.Addr, error)
}

var (
	// Special-use, metadata, and IPv4-embedding IPv6 transition prefixes
	// blocked for EVERYONE (including admins).
	prefixThisNetworkV4   = netip.MustParsePrefix("0.0.0.0/8")          // RFC 1122 "this network"
	prefixCloudMetadataV4 = netip.MustParsePrefix("169.254.0.0/16")     // AWS/GCP/Azure/DO IMDS, ECS metadata, link-local
	prefixAlibabaMetaV4   = netip.MustParsePrefix("100.100.100.200/32") // Alibaba Cloud metadata
	prefixOracleMetaV4    = netip.MustParsePrefix("192.0.0.192/32")     // Oracle Cloud IMDS
	prefixAWSMetaV6       = netip.MustParsePrefix("fd00:ec2::254/128")  // AWS IPv6 IMDS
	prefixNAT64WellKnown  = netip.MustParsePrefix("64:ff9b::/96")       // RFC 6052 NAT64 well-known
	prefixNAT64Local      = netip.MustParsePrefix("64:ff9b:1::/48")     // RFC 8215 NAT64 local-use
	prefix6to4            = netip.MustParsePrefix("2002::/16")          // RFC 3056 6to4
	prefixV4CompatV6      = netip.MustParsePrefix("::/96")              // Deprecated IPv4-compatible IPv6 (note ::1 handled explicitly)
	prefixSIITV4Trans     = netip.MustParsePrefix("::ffff:0:0:0/96")    // RFC 2765 IPv4-translated SIIT
	prefixTeredo          = netip.MustParsePrefix("2001::/32")          // RFC 4380 Teredo

	addrLoopbackV6 = netip.MustParseAddr("::1")

	// Additional non-public prefixes blocked when AllowPrivate is false.
	prefixCGNAT      = netip.MustParsePrefix("100.64.0.0/10")   // Shared address space / Tailscale
	prefixIETFProto  = netip.MustParsePrefix("192.0.0.0/24")    // IETF protocol assignments
	prefixTestNet1   = netip.MustParsePrefix("192.0.2.0/24")    // TEST-NET-1
	prefixBenchmark  = netip.MustParsePrefix("198.18.0.0/15")   // Benchmarking
	prefixTestNet2   = netip.MustParsePrefix("198.51.100.0/24") // TEST-NET-2
	prefixTestNet3   = netip.MustParsePrefix("203.0.113.0/24")  // TEST-NET-3
	prefixReservedV4 = netip.MustParsePrefix("240.0.0.0/4")     // Reserved / broadcast
	prefixDocV6      = netip.MustParsePrefix("2001:db8::/32")   // IPv6 documentation
	prefixDiscardV6  = netip.MustParsePrefix("100::/64")        // RFC 6666 Discard-Only
	prefixBenchV6    = netip.MustParsePrefix("2001:2::/48")     // RFC 5180 Benchmarking
)

// blockedMetadataHosts are well-known cloud metadata hostnames blocked for all users.
var blockedMetadataHosts = map[string]bool{
	"metadata.google.internal":   true,
	"metadata.goog":              true,
	"metadata.azure.com":         true,
	"metadata.aws.internal":      true,
	"instance-data":              true,
	"instance-data.ec2.internal": true,
}

func ssrfBlockError(policy URLPolicy, detail string) error {
	if !policy.AllowPrivate {
		// Never leak resolved internal IPs to non-admins; log detail server-side.
		log.Printf("ratchet [WARN] llm ssrf blocked (non-private): %s", detail)
		return fmt.Errorf("%w: endpoint resolved to a disallowed address (public HTTPS endpoints only)", ErrSSRFBlocked)
	}
	return fmt.Errorf("%w: %s", ErrSSRFBlocked, detail)
}

// CheckIP verifies whether addr is allowed under policy. It rejects any
// address carrying an IPv6 zone ID, unmaps IPv4-mapped IPv6 addresses, and
// blocks cloud metadata and IPv4-embedding transition prefixes for everyone.
func CheckIP(addr netip.Addr, policy URLPolicy) error {
	if !addr.IsValid() {
		return ssrfBlockError(policy, "invalid IP address")
	}
	// Reject scoped IPv6 zones outright (e.g. fd00:ec2::254%eth0) so zone IDs
	// can never bypass netip.Prefix.Contains checks.
	if addr.Zone() != "" {
		return ssrfBlockError(policy, "scoped IPv6 zone addresses are not allowed")
	}
	addr = addr.Unmap()

	// Always block unspecified, multicast, link-local, 0.0.0.0/8, cloud
	// metadata, and IPv4-embedding IPv6 transition ranges for EVERYONE.
	if addr.IsUnspecified() || addr.IsMulticast() || addr.IsLinkLocalMulticast() || addr.IsLinkLocalUnicast() {
		return ssrfBlockError(policy, fmt.Sprintf("address %s is link-local, multicast, or unspecified (blocked for all users)", addr))
	}
	if prefixThisNetworkV4.Contains(addr) ||
		prefixCloudMetadataV4.Contains(addr) ||
		prefixAlibabaMetaV4.Contains(addr) ||
		prefixOracleMetaV4.Contains(addr) ||
		prefixAWSMetaV6.Contains(addr) {
		return ssrfBlockError(policy, fmt.Sprintf("cloud metadata or special-use address %s is blocked for all users", addr))
	}
	if prefixNAT64WellKnown.Contains(addr) ||
		prefixNAT64Local.Contains(addr) ||
		prefix6to4.Contains(addr) ||
		prefixSIITV4Trans.Contains(addr) ||
		prefixTeredo.Contains(addr) {
		return ssrfBlockError(policy, fmt.Sprintf("IPv6 transition/embedded address %s is blocked for all users", addr))
	}
	// Deprecated IPv4-compatible IPv6 (::/96) includes ::1 (IPv6 loopback).
	// Allow ::1 only when AllowPrivate is true; block all other ::/96 addresses for everyone.
	if prefixV4CompatV6.Contains(addr) && addr != addrLoopbackV6 {
		return ssrfBlockError(policy, fmt.Sprintf("deprecated IPv4-compatible IPv6 address %s is blocked for all users", addr))
	}

	if policy.AllowPrivate {
		return nil
	}

	// Non-admin without AllowPrivate: public globally routable unicast IPs only.
	if addr.IsLoopback() || addr.IsPrivate() || !addr.IsGlobalUnicast() {
		return ssrfBlockError(policy, fmt.Sprintf("private or loopback address %s is not allowed", addr))
	}
	if prefixCGNAT.Contains(addr) ||
		prefixIETFProto.Contains(addr) ||
		prefixTestNet1.Contains(addr) ||
		prefixBenchmark.Contains(addr) ||
		prefixTestNet2.Contains(addr) ||
		prefixTestNet3.Contains(addr) ||
		prefixReservedV4.Contains(addr) ||
		prefixDocV6.Contains(addr) ||
		prefixDiscardV6.Contains(addr) ||
		prefixBenchV6.Contains(addr) {
		return ssrfBlockError(policy, fmt.Sprintf("non-public address %s is not allowed", addr))
	}
	return nil
}

// isNonCanonicalNumericHost reports whether host looks like an alternative
// (non-canonical) IPv4 representation such as decimal (2130706433), octal
// (0177.0.0.1), hex (0x7f.0.0.1), or short dotted form (127.1). Standard DNS
// forbids all-numeric top-level domains, so any host whose labels are all
// integer literals is rejected cleanly at save time.
func isNonCanonicalNumericHost(normHost string) bool {
	if normHost == "" || strings.Contains(normHost, ":") {
		return false
	}
	labels := strings.Split(normHost, ".")
	if len(labels) == 0 || len(labels) > 4 {
		return false
	}
	for _, lbl := range labels {
		if lbl == "" {
			return false
		}
		if _, err := strconv.ParseUint(lbl, 0, 64); err != nil {
			return false
		}
	}
	return true
}

// ValidateEndpointURL validates and normalizes a user-supplied LLM base URL
// according to policy. It enforces scheme, no query/fragment/userinfo/backslash,
// metadata-host, literal-IP (including trailing-dot and non-canonical numeric
// forms), and DNS-resolved-IP checks. Returns the normalized URL string.
func ValidateEndpointURL(ctx context.Context, rawURL string, policy URLPolicy) (string, error) {
	trimmed := strings.TrimSpace(rawURL)
	if trimmed == "" {
		return "", fmt.Errorf("%w: base URL must not be empty", ErrSSRFBlocked)
	}
	if strings.Contains(trimmed, "\\") {
		return "", fmt.Errorf("%w: URL must not contain backslashes", ErrSSRFBlocked)
	}
	if strings.ContainsAny(trimmed, "?#") {
		return "", fmt.Errorf("%w: base URL must not contain query parameters or fragments", ErrSSRFBlocked)
	}
	u, err := url.Parse(trimmed)
	if err != nil {
		return "", fmt.Errorf("%w: invalid URL: %v", ErrSSRFBlocked, err)
	}
	if u.RawQuery != "" || u.ForceQuery || u.Fragment != "" {
		return "", fmt.Errorf("%w: base URL must not contain query parameters or fragments", ErrSSRFBlocked)
	}
	scheme := strings.ToLower(u.Scheme)
	if scheme != "http" && scheme != "https" {
		return "", fmt.Errorf("%w: scheme %q is not allowed (only http and https are permitted)", ErrSSRFBlocked, u.Scheme)
	}
	if !policy.AllowPrivate && scheme != "https" {
		return "", fmt.Errorf("%w: only https:// endpoints are allowed for this account", ErrSSRFBlocked)
	}
	if u.User != nil {
		return "", fmt.Errorf("%w: URL must not contain embedded credentials", ErrSSRFBlocked)
	}
	host := strings.TrimSpace(u.Hostname())
	if host == "" {
		return "", fmt.Errorf("%w: URL must include a hostname", ErrSSRFBlocked)
	}
	// Reject scoped IPv6 literals immediately (e.g. [fd00:ec2::254%25eth0]).
	if strings.Contains(host, "%") {
		return "", ssrfBlockError(policy, "scoped IPv6 zone addresses are not allowed")
	}

	normHost := strings.ToLower(strings.TrimRight(host, "."))
	if normHost == "" {
		return "", fmt.Errorf("%w: URL must include a valid hostname", ErrSSRFBlocked)
	}
	if blockedMetadataHosts[normHost] {
		return "", ssrfBlockError(policy, fmt.Sprintf("cloud metadata host %q is blocked for all users", host))
	}

	// Literal IP check (after stripping any trailing dot like "127.0.0.1.").
	if addr, perr := netip.ParseAddr(normHost); perr == nil {
		if err := CheckIP(addr, policy); err != nil {
			return "", err
		}
		return strings.TrimRight(u.String(), "/"), nil
	}

	// Reject non-canonical numeric IPv4 literals (decimal/octal/hex/short).
	if isNonCanonicalNumericHost(normHost) {
		return "", ssrfBlockError(policy, "non-canonical numeric IP address literals are not allowed")
	}

	// Obviously local/internal hostnames are rejected immediately for non-private accounts.
	if !policy.AllowPrivate {
		if normHost == "localhost" ||
			strings.HasSuffix(normHost, ".localhost") ||
			strings.HasSuffix(normHost, ".local") ||
			strings.HasSuffix(normHost, ".internal") ||
			!strings.Contains(normHost, ".") {
			return "", fmt.Errorf("%w: internal or local hostname is not allowed for this account (public HTTPS endpoints only)", ErrSSRFBlocked)
		}
	}

	// Best-effort save-time DNS check: if the hostname resolves, every returned
	// IP must satisfy CheckIP. Dial-time net.Dialer.Control enforces the exact
	// same CheckIP against the actually-dialled IP to prevent DNS rebinding.
	lookup := policy.LookupIP
	if lookup == nil {
		lookup = defaultLookupIP
	}
	lookupCtx, cancel := context.WithTimeout(ctx, 4*time.Second)
	defer cancel()
	addrs, lerr := lookup(lookupCtx, normHost)
	if lerr == nil {
		for _, a := range addrs {
			if err := CheckIP(a, policy); err != nil {
				return "", err
			}
		}
	}

	return strings.TrimRight(u.String(), "/"), nil
}

func defaultLookupIP(ctx context.Context, host string) ([]netip.Addr, error) {
	return net.DefaultResolver.LookupNetIP(ctx, "ip", host)
}

// SameOrigin reports whether two URL strings share the exact same origin: the
// scheme, the same effective port, and a host spelled the same or the same to wireHost.
func SameOrigin(rawA, rawB string) bool {
	uA, errA := url.Parse(strings.TrimSpace(rawA))
	uB, errB := url.Parse(strings.TrimSpace(rawB))
	if errA != nil || errB != nil || uA == nil || uB == nil {
		return false
	}
	if !strings.EqualFold(uA.Scheme, uB.Scheme) {
		return false
	}
	return sameOriginHostPort(uA, uB)
}

// wireHost returns the host of u by its name on the wire, in lower case. Folding the case of
// Unicode instead takes names for one that are two in DNS, such as "İ" and "i". For a host
// that is not ASCII net/http makes two names: one to connect to (idna.Lookup), and one for
// the Host header (idna.Punycode), by which a front end of many sites chooses. ok is false
// if they differ, if there is none, and for no host. Two spellings of an IP address, or a
// name with and without a dot at its end, are two names.
func wireHost(u *url.URL) (host string, ok bool) {
	host = u.Hostname()
	if strings.ContainsFunc(host, func(r rune) bool { return r >= utf8.RuneSelf }) {
		dialed, err := idna.Lookup.ToASCII(host)
		header, herr := idna.Punycode.ToASCII(host)
		if err != nil || herr != nil || dialed != strings.ToLower(header) || !utf8.ValidString(host) {
			return "", false
		}
		host = dialed
	}
	if !strings.Contains(host, "%") { // the zone of an IPv6 address has a case
		host = strings.ToLower(host)
	}
	return host, host != ""
}

// IsPrivateEndpointURL reports whether rawURL targets a non-public/local host
// (used to pick default max_concurrent: 1 for local/LAN GPU servers, 4 for
// public HTTPS providers).
func IsPrivateEndpointURL(rawURL string) bool {
	u, err := url.Parse(strings.TrimSpace(rawURL))
	if err != nil {
		return true
	}
	if strings.EqualFold(u.Scheme, "http") {
		return true
	}
	host := strings.ToLower(strings.TrimRight(strings.TrimSpace(u.Hostname()), "."))
	if host == "" || host == "localhost" || strings.HasSuffix(host, ".localhost") ||
		strings.HasSuffix(host, ".local") || strings.HasSuffix(host, ".internal") ||
		!strings.Contains(host, ".") {
		return true
	}
	if addr, perr := netip.ParseAddr(host); perr == nil {
		return CheckIP(addr, URLPolicy{AllowPrivate: false}) != nil
	}
	return false
}

// NewHTTPClient builds an *http.Client that enforces policy on every dial
// (closing DNS-rebinding windows via net.Dialer.Control), disables host HTTP
// proxy env vars unconditionally so proxies cannot bypass target IP checks,
// and blocks redirects to any other host or scheme downgrade.
func NewHTTPClient(policy URLPolicy, timeout time.Duration) *http.Client {
	return newHTTPClient(policy, timeout, false)
}

// NewProbeHTTPClient builds a one-shot *http.Client with keep-alives disabled
// so probe/discovery calls never leak idle transport goroutines.
func NewProbeHTTPClient(policy URLPolicy, timeout time.Duration) *http.Client {
	return newHTTPClient(policy, timeout, true)
}

func newHTTPClient(policy URLPolicy, timeout time.Duration, disableKeepAlives bool) *http.Client {
	transport := http.DefaultTransport.(*http.Transport).Clone()
	transport.DialContext = policyDialContext(policy)
	// Always disable HTTP_PROXY/HTTPS_PROXY for LLM transports so a host proxy
	// can never bypass dial-time cloud-metadata or private-IP verification.
	transport.Proxy = nil
	if disableKeepAlives {
		transport.DisableKeepAlives = true
	}
	return &http.Client{
		Transport: transport,
		Timeout:   timeout,
		CheckRedirect: func(req *http.Request, via []*http.Request) error {
			if len(via) >= 3 {
				return fmt.Errorf("%w: too many redirects", ErrSSRFBlocked)
			}
			orig := via[0].URL
			if !sameOriginHostPort(orig, req.URL) {
				if !policy.AllowPrivate {
					return fmt.Errorf("%w: cross-host redirect is not allowed", ErrSSRFBlocked)
				}
				return fmt.Errorf("%w: cross-host redirect from %q to %q is not allowed", ErrSSRFBlocked, orig.Host, req.URL.Host)
			}
			if strings.EqualFold(orig.Scheme, "https") && !strings.EqualFold(req.URL.Scheme, "https") {
				return fmt.Errorf("%w: redirect scheme downgrade from https to %q is not allowed", ErrSSRFBlocked, req.URL.Scheme)
			}
			if _, err := ValidateEndpointURL(req.Context(), req.URL.String(), policy); err != nil {
				return err
			}
			return nil
		},
	}
}

func sameOriginHostPort(a, b *url.URL) bool {
	if a == nil || b == nil {
		return false
	}
	if h := a.Hostname(); h != "" && h == b.Hostname() { // sent the same, whatever that is
		return effectivePort(a) == effectivePort(b)
	}
	hA, okA := wireHost(a)
	hB, okB := wireHost(b)
	return okA && okB && hA == hB && effectivePort(a) == effectivePort(b)
}

func effectivePort(u *url.URL) string {
	if p := u.Port(); p != "" {
		return p
	}
	if strings.EqualFold(u.Scheme, "https") {
		return "443"
	}
	return "80"
}

// policyDialContext enforces policy against the actual resolved IP right
// before socket connect() (net.Dialer.Control), preventing DNS rebinding.
func policyDialContext(policy URLPolicy) func(ctx context.Context, network, addr string) (net.Conn, error) {
	return func(ctx context.Context, network, addr string) (net.Conn, error) {
		host, _, err := net.SplitHostPort(addr)
		if err != nil {
			return nil, err
		}
		if strings.Contains(host, "%") {
			return nil, ssrfBlockError(policy, "scoped IPv6 zone addresses are not allowed")
		}
		normHost := strings.ToLower(strings.TrimRight(strings.TrimSpace(host), "."))
		if blockedMetadataHosts[normHost] {
			return nil, ssrfBlockError(policy, fmt.Sprintf("cloud metadata host %q is blocked for all users", host))
		}
		if ipAddr, perr := netip.ParseAddr(normHost); perr == nil {
			if cerr := CheckIP(ipAddr, policy); cerr != nil {
				return nil, cerr
			}
		}

		dialer := &net.Dialer{
			Timeout:   10 * time.Second,
			KeepAlive: 30 * time.Second,
			Control: func(_ string, address string, _ syscall.RawConn) error {
				h, _, serr := net.SplitHostPort(address)
				if serr != nil {
					return serr
				}
				ipAddr, perr := netip.ParseAddr(h)
				if perr != nil {
					return ssrfBlockError(policy, fmt.Sprintf("invalid resolved address %q", h))
				}
				return CheckIP(ipAddr, policy)
			},
		}
		return dialer.DialContext(ctx, network, addr)
	}
}
