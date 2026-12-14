package server

import (
	"net"
	"net/http"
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

// normalizeHost lowercases a Host header value and strips any port.
func normalizeHost(host string) string {
	host = strings.TrimSpace(host)
	if i := strings.IndexByte(host, ','); i >= 0 {
		host = strings.TrimSpace(host[:i])
	}
	if h, _, err := net.SplitHostPort(host); err == nil && h != "" {
		host = h
	}
	return strings.ToLower(host)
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

// csrfGuard enforces Origin / Sec-Fetch-Site checks on cookie-authenticated
// ("fido") state-changing requests. It is a no-op in proxy/dev mode.
func (s *Server) csrfGuard(next http.Handler) http.Handler {
	if s.deps.Cfg.EffectiveAuthMode() != "fido" {
		return next
	}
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
		if origin == "" && secFetchSite == "" {
			writeError(w, http.StatusForbidden, "missing Origin and Sec-Fetch-Site headers")
			return
		}
		next.ServeHTTP(w, r)
	})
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
