package llm

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"strings"
	"syscall"
	"time"
)

// ErrSSRFBlocked is returned whenever a user-supplied LLM endpoint URL or a
// resolved dial/redirect IP violates the SSRF policy.
var ErrSSRFBlocked = errors.New("llm: endpoint URL blocked by SSRF policy")

// URLPolicy governs which LLM endpoint URLs and resolved IP addresses are
// permitted for a user or request.
type URLPolicy struct {
	// AllowPrivate permits private/LAN/loopback addresses and http:// URLs
	// (true for admins or users granted allow_private_llm_endpoints).
	// Cloud metadata addresses and non-http(s) schemes are ALWAYS blocked.
	AllowPrivate bool

	// LookupIP optionally overrides DNS lookup for save-time validation tests.
	LookupIP func(ctx context.Context, host string) ([]netip.Addr, error)
}

var (
	// Cloud metadata & special-purpose prefixes blocked even when AllowPrivate is true.
	prefixCloudMetadataV4 = netip.MustParsePrefix("169.254.0.0/16")   // IPv4 link-local (AWS/GCP/Azure/DO IMDS 169.254.169.254, ECS 169.254.170.2)
	prefixAlibabaMetaV4   = netip.MustParsePrefix("100.100.100.200/32") // Alibaba Cloud metadata
	prefixAWSMetaV6       = netip.MustParsePrefix("fd00:ec2::254/128")  // AWS IPv6 IMDS

	// Additional non-public prefixes blocked when AllowPrivate is false.
	prefixCGNAT      = netip.MustParsePrefix("100.64.0.0/10")   // Shared address space / Tailscale
	prefixIETFProto  = netip.MustParsePrefix("192.0.0.0/24")    // IETF protocol assignments
	prefixTestNet1   = netip.MustParsePrefix("192.0.2.0/24")    // TEST-NET-1
	prefixBenchmark  = netip.MustParsePrefix("198.18.0.0/15")   // Benchmarking
	prefixTestNet2   = netip.MustParsePrefix("198.51.100.0/24") // TEST-NET-2
	prefixTestNet3   = netip.MustParsePrefix("203.0.113.0/24")  // TEST-NET-3
	prefixReservedV4 = netip.MustParsePrefix("240.0.0.0/4")     // Reserved / broadcast
	prefixDocV6      = netip.MustParsePrefix("2001:db8::/32")   // IPv6 documentation
)

// blockedMetadataHosts are well-known cloud metadata hostnames blocked for all users.
var blockedMetadataHosts = map[string]bool{
	"metadata.google.internal": true,
	"metadata.goog":            true,
	"metadata.azure.com":       true,
	"metadata.aws.internal":    true,
	"instance-data":            true,
	"instance-data.ec2.internal": true,
}

// CheckIP verifies whether addr is allowed under policy. It always unmaps
// IPv4-mapped IPv6 addresses (e.g. ::ffff:169.254.169.254) so IPv6-mapped
// forms cannot bypass IPv4 checks.
func CheckIP(addr netip.Addr, policy URLPolicy) error {
	if !addr.IsValid() {
		return fmt.Errorf("%w: invalid IP address", ErrSSRFBlocked)
	}
	addr = addr.Unmap()

	// Always block unspecified, multicast, link-local, and cloud metadata IPs
	// for EVERYONE (including admins).
	if addr.IsUnspecified() || addr.IsMulticast() || addr.IsLinkLocalMulticast() || addr.IsLinkLocalUnicast() {
		return fmt.Errorf("%w: address %s is link-local, multicast, or unspecified (blocked for all users)", ErrSSRFBlocked, addr)
	}
	if prefixCloudMetadataV4.Contains(addr) || prefixAlibabaMetaV4.Contains(addr) || prefixAWSMetaV6.Contains(addr) {
		return fmt.Errorf("%w: cloud metadata address %s is blocked for all users", ErrSSRFBlocked, addr)
	}

	if policy.AllowPrivate {
		return nil
	}

	// Non-admin without AllowPrivate: public globally routable unicast IPs only.
	if addr.IsLoopback() || addr.IsPrivate() || !addr.IsGlobalUnicast() {
		return fmt.Errorf("%w: private or loopback address %s is not allowed for this account (public HTTPS endpoints only)", ErrSSRFBlocked, addr)
	}
	if prefixCGNAT.Contains(addr) ||
		prefixIETFProto.Contains(addr) ||
		prefixTestNet1.Contains(addr) ||
		prefixBenchmark.Contains(addr) ||
		prefixTestNet2.Contains(addr) ||
		prefixTestNet3.Contains(addr) ||
		prefixReservedV4.Contains(addr) ||
		prefixDocV6.Contains(addr) {
		return fmt.Errorf("%w: non-public address %s is not allowed for this account", ErrSSRFBlocked, addr)
	}
	return nil
}

// ValidateEndpointURL validates and normalizes a user-supplied LLM base URL
// according to policy. It enforces scheme, metadata-host, literal-IP, and
// DNS-resolved-IP checks. Returns the normalized URL string (trimmed, no
// trailing slash).
func ValidateEndpointURL(ctx context.Context, rawURL string, policy URLPolicy) (string, error) {
	trimmed := strings.TrimSpace(rawURL)
	if trimmed == "" {
		return "", fmt.Errorf("%w: base URL must not be empty", ErrSSRFBlocked)
	}
	u, err := url.Parse(trimmed)
	if err != nil {
		return "", fmt.Errorf("%w: invalid URL: %v", ErrSSRFBlocked, err)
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

	normHost := strings.ToLower(strings.TrimSuffix(host, "."))
	if blockedMetadataHosts[normHost] {
		return "", fmt.Errorf("%w: cloud metadata host %q is blocked for all users", ErrSSRFBlocked, host)
	}

	// Literal IP check.
	if addr, perr := netip.ParseAddr(host); perr == nil {
		if err := CheckIP(addr, policy); err != nil {
			return "", err
		}
		return strings.TrimRight(u.String(), "/"), nil
	}

	// Obviously local/internal hostnames are rejected immediately for non-private accounts.
	if !policy.AllowPrivate {
		if normHost == "localhost" ||
			strings.HasSuffix(normHost, ".localhost") ||
			strings.HasSuffix(normHost, ".local") ||
			strings.HasSuffix(normHost, ".internal") ||
			!strings.Contains(normHost, ".") {
			return "", fmt.Errorf("%w: internal or local hostname %q is not allowed for this account (public HTTPS endpoints only)", ErrSSRFBlocked, host)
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
	addrs, lerr := lookup(lookupCtx, host)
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
	host := strings.ToLower(strings.TrimSuffix(strings.TrimSpace(u.Hostname()), "."))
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
// (closing DNS-rebinding windows via net.Dialer.Control) and blocks redirects
// to any other host or scheme downgrade.
func NewHTTPClient(policy URLPolicy, timeout time.Duration) *http.Client {
	transport := http.DefaultTransport.(*http.Transport).Clone()
	transport.DialContext = policyDialContext(policy)
	// Ignore proxy env vars when policy forbids private URLs so a host proxy
	// cannot silently bypass the dialer's IP checks.
	if !policy.AllowPrivate {
		transport.Proxy = nil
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
	return strings.EqualFold(a.Hostname(), b.Hostname()) && effectivePort(a) == effectivePort(b)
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
		normHost := strings.ToLower(strings.TrimSuffix(strings.TrimSpace(host), "."))
		if blockedMetadataHosts[normHost] {
			return nil, fmt.Errorf("%w: cloud metadata host %q is blocked for all users", ErrSSRFBlocked, host)
		}
		if ipAddr, perr := netip.ParseAddr(host); perr == nil {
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
					return fmt.Errorf("%w: invalid resolved address %q", ErrSSRFBlocked, h)
				}
				return CheckIP(ipAddr, policy)
			},
		}
		return dialer.DialContext(ctx, network, addr)
	}
}
