package server

import (
	"net/http"
	"strings"

	"github.com/EnigmaCurry/ratchet/internal/auth"
)

// isPreviewReservedCookie reports whether a cookie name belongs to Ratchet
// rather than to the app in the Pod: either preview cookie, or anything that
// looks like the main session cookie.
func isPreviewReservedCookie(name string) bool {
	name = strings.TrimSpace(name)
	if strings.EqualFold(name, previewCookieIframe) || strings.EqualFold(name, previewCookieTab) {
		return true
	}
	lower := strings.ToLower(name)
	return strings.HasPrefix(lower, strings.ToLower(auth.SessionCookieName(true))) ||
		strings.HasPrefix(lower, strings.ToLower(auth.SessionCookieName(false)))
}

// stripPreviewRequestCookies removes Ratchet's own cookies from a request
// bound for the Pod and leaves the app's cookies as they were.
func stripPreviewRequestCookies(h http.Header) {
	lines := h.Values("Cookie")
	if len(lines) == 0 {
		return
	}
	var kept []string
	for _, line := range lines {
		for _, pair := range strings.Split(line, ";") {
			pair = strings.TrimSpace(pair)
			if pair == "" {
				continue
			}
			name, _, _ := strings.Cut(pair, "=")
			if !isPreviewReservedCookie(name) {
				kept = append(kept, pair)
			}
		}
	}
	if len(kept) == 0 {
		h.Del("Cookie")
		return
	}
	h.Set("Cookie", strings.Join(kept, "; "))
}

// rewritePreviewFraming makes mainOrigin the only origin that may frame the
// response. The Pod's own framing rules are removed first: X-Frame-Options
// outright, and frame-ancestors from every Content-Security-Policy the
// response carries. A response may send several policies, as separate headers
// or comma-separated in one, and the browser enforces all of them, so a
// single surviving frame-ancestors would block the preview.
func rewritePreviewFraming(h http.Header, mainOrigin string) {
	h.Del("X-Frame-Options")
	var kept []string
	for _, line := range h.Values("Content-Security-Policy") {
		for _, policy := range strings.Split(line, ",") {
			var directives []string
			for _, d := range strings.Split(policy, ";") {
				d = strings.TrimSpace(d)
				if d == "" {
					continue
				}
				name := d
				if i := strings.IndexAny(d, " \t\r\n\f\v"); i >= 0 {
					name = d[:i]
				}
				if strings.EqualFold(name, "frame-ancestors") {
					continue
				}
				directives = append(directives, d)
			}
			if len(directives) > 0 {
				kept = append(kept, strings.Join(directives, "; "))
			}
		}
	}
	h.Del("Content-Security-Policy")
	for _, policy := range kept {
		h.Add("Content-Security-Policy", policy)
	}
	ancestors := "'none'"
	if mainOrigin != "" {
		ancestors = mainOrigin
	}
	h.Add("Content-Security-Policy", "frame-ancestors "+ancestors)
}

// rewritePreviewSetCookies adjusts the cookies the Pod's app sets.
//
// Always: a cookie using one of Ratchet's names is dropped, Domain is removed
// so the cookie stays on this one hostname instead of reaching every other
// preview, and Secure is added because preview is HTTPS while the app thinks
// it is plain HTTP on localhost.
//
// In a framed preview the cookie is also made SameSite=None; Partitioned,
// replacing whatever the app chose: a cross-site iframe is a third-party
// context, where browsers discard anything else. In a tab the app's SameSite
// is left alone, since a top-level page is first-party and its choice works.
func rewritePreviewSetCookies(h http.Header, iframe bool) {
	lines := h.Values("Set-Cookie")
	if len(lines) == 0 {
		return
	}
	h.Del("Set-Cookie")
	for _, line := range lines {
		parts := strings.Split(line, ";")
		pair := strings.TrimSpace(parts[0])
		name, _, hasValue := strings.Cut(pair, "=")
		if !hasValue || isPreviewReservedCookie(name) {
			continue
		}
		out := []string{pair}
		for _, attr := range parts[1:] {
			attr = strings.TrimSpace(attr)
			if attr == "" {
				continue
			}
			key, _, _ := strings.Cut(attr, "=")
			switch strings.ToLower(strings.TrimSpace(key)) {
			case "domain", "secure":
				continue
			case "samesite", "partitioned":
				if iframe {
					continue
				}
			}
			out = append(out, attr)
		}
		out = append(out, "Secure")
		if iframe {
			out = append(out, "SameSite=None", "Partitioned")
		}
		h.Add("Set-Cookie", strings.Join(out, "; "))
	}
}
