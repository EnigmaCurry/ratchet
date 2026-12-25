// Package origin tells whether two URLs are of one server, and keeps what is secret with the
// server that it is for.
package origin

import (
	"net/url"
	"strings"
	"unicode/utf8"

	"golang.org/x/net/idna"
)

// Same reports whether two URL strings share the exact same origin: the
// scheme, the same effective port, and a host spelled the same or the same to wireHost.
func Same(rawA, rawB string) bool {
	uA, errA := url.Parse(strings.TrimSpace(rawA))
	uB, errB := url.Parse(strings.TrimSpace(rawB))
	if errA != nil || errB != nil || uA == nil || uB == nil {
		return false
	}
	if !strings.EqualFold(uA.Scheme, uB.Scheme) {
		return false
	}
	return SameHostPort(uA, uB)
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

// SameHostPort is Same without the scheme: only the host and the effective port count.
func SameHostPort(a, b *url.URL) bool {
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
