package push

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/url"
	"strings"
)

// ValidateEndpoint checks a UnifiedPush endpoint URL against SSRF rules,
// mirroring internal/web/web.go. The endpoint must be https:// (http:// is
// allowed only when allowPrivate is true, for LAN/Tailscale self-hosted ntfy),
// and it must not resolve to loopback, link-local, cloud-metadata
// (169.254.169.254), or private RFC1918/ULA addresses unless allowPrivate is
// true.
func ValidateEndpoint(ctx context.Context, rawURL string, allowPrivate bool) error {
	u, err := url.Parse(strings.TrimSpace(rawURL))
	if err != nil {
		return fmt.Errorf("push: invalid endpoint URL: %w", err)
	}
	scheme := strings.ToLower(u.Scheme)
	switch scheme {
	case "https":
	case "http":
		if !allowPrivate {
			return errors.New("push: http:// endpoints require RATCHET_PUSH_ALLOW_PRIVATE_URLS=true")
		}
	default:
		return fmt.Errorf("push: endpoint must use https (got %q)", u.Scheme)
	}
	if u.Host == "" {
		return errors.New("push: endpoint URL has no host")
	}
	if allowPrivate {
		// Explicitly opted in: LAN/Tailscale/loopback are permitted.
		return nil
	}

	host := u.Hostname()
	if ip := net.ParseIP(host); ip != nil {
		if isDisallowedIP(ip) {
			return fmt.Errorf("push: endpoint resolves to a disallowed address %s (SSRF protection)", ip)
		}
		return nil
	}

	addrs, err := net.DefaultResolver.LookupIPAddr(ctx, host)
	if err != nil {
		return fmt.Errorf("push: resolve endpoint host %q: %w", host, err)
	}
	for _, a := range addrs {
		if isDisallowedIP(a.IP) {
			return fmt.Errorf("push: endpoint resolves to a disallowed address %s (SSRF protection)", a.IP)
		}
	}
	return nil
}

// isDisallowedIP reports whether ip falls into a blocked network range:
// unspecified, loopback, multicast, link-local (including cloud metadata
// 169.254.169.254), or private RFC1918/ULA, plus anything that is not a
// globally routable unicast address.
func isDisallowedIP(ip net.IP) bool {
	if ip == nil {
		return true
	}
	if ip.IsUnspecified() || ip.IsLoopback() || ip.IsMulticast() ||
		ip.IsLinkLocalUnicast() || ip.IsLinkLocalMulticast() || ip.IsPrivate() {
		return true
	}
	return !ip.IsGlobalUnicast()
}
