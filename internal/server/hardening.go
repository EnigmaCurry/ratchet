package server

import (
	"cmp"
	"net"
	"net/http"
	"net/netip"
	"strings"
)

// firstHeaderValue returns the first comma-separated value of a header, trimmed.
func firstHeaderValue(r *http.Request, name string) string {
	v := strings.TrimSpace(r.Header.Get(name))
	if i := strings.IndexByte(v, ','); i >= 0 {
		v = strings.TrimSpace(v[:i])
	}
	return v
}

// normalizeHost lowercases a Host header value and strips any port and
// trailing FQDN dot(s).
func normalizeHost(host string) string {
	host = strings.TrimSpace(host)
	if i := strings.IndexByte(host, ','); i >= 0 {
		host = strings.TrimSpace(host[:i])
	}
	if h, _, err := net.SplitHostPort(host); err == nil && h != "" {
		host = h
	}
	return strings.TrimRight(strings.ToLower(host), ".")
}

// clientIP derives the client IP, trusting reverse-proxy forwarding headers ONLY
// when the effective auth mode is "proxy" (TrustProxyHeaders). In "fido" mode it
// always uses the connection remote address so spoofed headers cannot bypass
// rate limits.
func (s *Server) clientIP(r *http.Request) string {
	if s.deps.Cfg.TrustProxyHeaders() {
		if xff := firstHeaderValue(r, "X-Forwarded-For"); xff != "" {
			return xff
		}
		if xr := firstHeaderValue(r, "X-Real-IP"); xr != "" {
			return xr
		}
	}
	host, _, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil {
		return r.RemoteAddr
	}
	return host
}

// clientBucketKey normalizes a client address (or non-IP rate-limit key) into a
// shared fairness/rate-limit bucket key:
//   - IPv4 (including IPv4-mapped IPv6 such as ::ffff:192.0.2.1 via Unmap, with
//     or without a port) -> canonical IPv4 address (/32), preserving IPv4
//     behavior unchanged.
//   - IPv6 (with or without brackets/port) -> masked /64 prefix (e.g.
//     "2001:db8:dead:beef::/64") with any zone stripped, so rotating /128 host
//     addresses within a single /64 allocation cannot multiply per-source
//     challenge or rate-limit budgets.
//   - Non-IP keys (e.g. "user:<id>", "mxid:@u:h") -> trimmed string unchanged.
func clientBucketKey(raw string) string {
	s := strings.TrimSpace(raw)
	if s == "" {
		return ""
	}
	candidate := s
	if strings.HasPrefix(s, "[") && strings.HasSuffix(s, "]") {
		candidate = s[1 : len(s)-1]
	}
	addr, err := netip.ParseAddr(candidate)
	if err != nil {
		// Fallback for upstream proxies that include a port in X-Forwarded-For
		// (e.g. "192.0.2.1:54321" or "[2001:db8::1]:54321"). Only accept the
		// split host when it parses as an IP so non-IP keys ("user:alice",
		// "mxid:@a:b.c") and bare IPv6 addresses are never mis-split.
		host, _, serr := net.SplitHostPort(s)
		if serr != nil {
			return s
		}
		addr, err = netip.ParseAddr(host)
		if err != nil {
			return s
		}
	}
	addr = addr.Unmap().WithZone("")
	if addr.Is6() {
		return netip.PrefixFrom(addr, 64).Masked().String()
	}
	return addr.String()
}

// expectedOrigin returns the origin a browser request must carry, preferring the
// pinned EffectiveOrigin and falling back to scheme://r.Host.
func (s *Server) expectedOrigin(r *http.Request) string {
	if o := strings.TrimRight(s.deps.Cfg.EffectiveOrigin(), "/"); o != "" {
		return o
	}
	scheme := "https"
	if s.deps.Cfg.TrustProxyHeaders() {
		if p := firstHeaderValue(r, "X-Forwarded-Proto"); p != "" {
			scheme = strings.ToLower(p)
		}
	} else if r.TLS == nil {
		scheme = "http"
	}
	host := strings.TrimSpace(r.Host)
	if s.deps.Cfg.TrustProxyHeaders() {
		if h := firstHeaderValue(r, "X-Forwarded-Host"); h != "" {
			host = h
		}
	}
	return scheme + "://" + host
}

// withSecurityHeaders wraps a handler with internet-facing HTTPS hardening headers.
// HSTS is omitted in selfsigned mode so browsers allow bypassing the local
// self-signed certificate warning during dev/LAN use.
func (s *Server) withSecurityHeaders(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		h := w.Header()
		h.Set("X-Content-Type-Options", "nosniff")
		h.Set("X-Frame-Options", "DENY")
		h.Set("Referrer-Policy", "no-referrer")
		if s.deps.Cfg.EffectiveTLSMode() != "selfsigned" {
			h.Set("Strict-Transport-Security", "max-age=31536000")
		}
		next.ServeHTTP(w, r)
	})
}

// csrfGuard enforces Origin / Sec-Fetch-Site checks on state-changing requests
// across all auth modes (fido, proxy, and dev) so cross-origin or sibling-site
// pages (such as a previewed Pod port) cannot invoke control-plane writes.
// Rejecting requests where both Origin and Sec-Fetch-Site are absent remains
// scoped to cookie-authenticated ("fido") mode so headerless CLI and non-browser
// callers keep working in proxy and dev modes.
func (s *Server) csrfGuard(next http.Handler) http.Handler {
	requireHeaders := s.deps.Cfg.EffectiveAuthMode() == "fido"
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.Method {
		case http.MethodPost, http.MethodPut, http.MethodPatch, http.MethodDelete:
		default:
			next.ServeHTTP(w, r)
			return
		}
		origin := strings.TrimSpace(r.Header.Get("Origin"))
		secFetchSite := strings.ToLower(strings.TrimSpace(r.Header.Get("Sec-Fetch-Site")))
		expected := s.expectedOrigin(r)
		if origin != "" && origin != expected {
			writeError(w, http.StatusForbidden, "cross-origin request rejected")
			return
		}
		if secFetchSite != "" && secFetchSite != "same-origin" && secFetchSite != "none" {
			writeError(w, http.StatusForbidden, "cross-site request rejected")
			return
		}
		if requireHeaders && origin == "" && secFetchSite == "" {
			writeError(w, http.StatusForbidden, "missing Origin and Sec-Fetch-Site headers")
			return
		}
		next.ServeHTTP(w, r)
	})
}

// setPodBytesHeaders sets the headers for bytes that a Pod's bots or users wrote, which the
// main origin serves by a URL that a link can open. Every one goes out through here. The type is
// not guessed, and the document that a browser makes of the bytes (an SVG can hold XHTML) runs no
// script, submits no form, loads nothing from Ratchet, opens no window and has an origin
// of its own. None of this holds for the bytes in an <img> or <video> of the page.
func setPodBytesHeaders(h http.Header, contentType string) {
	h.Set("X-Content-Type-Options", "nosniff")
	h.Set("Content-Type", contentType)
	load := "img-src data:"
	if contentType != "image/svg+xml" { // the browser's own page around an image or a video loads it
		load = "img-src 'self'; media-src 'self'"
	}
	h.Set("Content-Security-Policy", "default-src 'none'; style-src 'unsafe-inline'; "+load+"; form-action 'none'; base-uri 'none'; frame-ancestors 'none'; sandbox")
}

// embeddableRoutes are the API routes that the page has in an <img> or <video>.
var embeddableRoutes = map[string]bool{
	"GET /api/pods/{podID}/files":            true,
	"GET /api/pods/{podID}/media/{filename}": true,
}

// bodyRoutes are the routes whose body is not, or not only, JSON: the media type that they
// take too, or "" for a file as it is, of any type that a form cannot send.
var bodyRoutes = map[string]string{
	"POST /api/transcribe":                    "multipart/form-data",
	"POST /api/pods/{podID}/workspace/upload": "",
	"POST /api/pods/{podID}/workspace/import": "",
}

// isNavigation reports whether the browser says that a link, a form or the address bar made r.
func isNavigation(r *http.Request) bool {
	return fetchMetadata(r, "Sec-Fetch-Mode") == "navigate" || fetchMetadata(r, "Sec-Fetch-Dest") == "document"
}

func fetchMetadata(r *http.Request, name string) string {
	return strings.ToLower(strings.TrimSpace(r.Header.Get(name)))
}

// refuseForms lets only what a script or a program sends change anything through the routes of
// mux: no form and no other navigation, also of our own origin, since a file from a Pod
// can hold one (an SVG with XHTML in it). A browser's Sec-Fetch headers tell, and so does the
// Content-Type, which a form always sends and which is never JSON; without either (a program, or a
// request that has no body) there is nothing to refuse. An <img> or the like, which text of
// a bot can hold, cannot load any API route but the files: some GETs do work, as starting the
// Pod. It comes after csrfGuard, and before any handler.
func (s *Server) refuseForms(mux *http.ServeMux, next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, route := mux.Handler(r)
		dest := fetchMetadata(r, "Sec-Fetch-Dest")
		if r.Method == http.MethodGet || r.Method == http.MethodHead {
			switch dest {
			case "", "empty", "document", "websocket":
			default:
				if strings.HasPrefix(r.URL.Path, "/api/") && !embeddableRoutes[route] {
					writeError(w, http.StatusForbidden, "this cannot be loaded as part of a page")
					return
				}
			}
			next.ServeHTTP(w, r)
			return
		}
		if isNavigation(r) || dest != "" && dest != "empty" {
			writeError(w, http.StatusForbidden, "request from a form or a link rejected")
			return
		}
		for _, ct := range r.Header.Values("Content-Type") {
			if !bodyTypeAllowed(route, ct) {
				writeError(w, http.StatusUnsupportedMediaType, bodyTypeWanted(route))
				return
			}
		}
		next.ServeHTTP(w, r)
	})
}

func bodyTypeWanted(route string) string {
	want := "application/json"
	if also, special := bodyRoutes[route]; special {
		want = cmp.Or(also, "application/octet-stream")
	}
	return "wrong Content-Type: send " + want
}

func bodyTypeAllowed(route, contentType string) bool {
	mediaType, _, _ := strings.Cut(contentType, ";")
	mediaType = strings.ToLower(strings.TrimSpace(mediaType))
	also, special := bodyRoutes[route]
	switch mediaType {
	case "application/json":
		return true
	case "application/x-www-form-urlencoded", "multipart/form-data", "text/plain":
		return special && also == mediaType
	}
	return special && also == ""
}

// checkWebSocketOrigin validates the WebSocket handshake Origin before hijacking.
// requireOrigin forces the Origin header to be present (fido-mode browser
// terminals); when false, a missing Origin is allowed (CLI SSH proxy) but a
// present Origin must still exact-match.
func (s *Server) checkWebSocketOrigin(w http.ResponseWriter, r *http.Request, requireOrigin bool) bool {
	origin := strings.TrimSpace(r.Header.Get("Origin"))
	if origin == "" {
		if requireOrigin {
			writeError(w, http.StatusForbidden, "missing Origin header")
			return false
		}
		return true
	}
	if origin != s.expectedOrigin(r) {
		writeError(w, http.StatusForbidden, "cross-origin websocket rejected")
		return false
	}
	return true
}
