// Package origin tells whether two URLs are of one server, and keeps what is secret with the
// server that it is for.
package origin

import (
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"slices"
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
	return same(uA, uB)
}

func same(a, b *url.URL) bool {
	return strings.EqualFold(a.Scheme, b.Scheme) && SameHostPort(a, b)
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

// harmless are the headers of a request that tell nothing which its server alone may know.
// All others are dropped, not only the known ones, as a key can have any name.
var harmless = map[string]bool{
	"Accept": true, "Accept-Encoding": true, "Accept-Language": true, "Content-Encoding": true, "Content-Type": true, "User-Agent": true,
}

// KeepSecrets returns httpc, but once a request is redirected to another server, it goes on
// without its secrets, also if it is sent back later: without headers such as Authorization,
// Cookie, a key by any other name, and Referer, which has the first URL and its query. net/http
// itself drops only some of them, and not for another port or scheme of the same host.
// Headers named in secret are dropped even if others by that name are harmless.
func KeepSecrets(httpc *http.Client, secret ...string) *http.Client {
	return redirects(httpc, func(req *http.Request, _ *url.URL) error {
		for name := range req.Header {
			if !harmless[name] || slices.ContainsFunc(secret, func(s string) bool { return strings.EqualFold(s, name) }) {
				delete(req.Header, name)
			}
		}
		return nil
	})
}

// Stay returns httpc, but a redirect to another server is an error: for requests that have a
// secret in their body, which a redirect can take along as well.
func Stay(httpc *http.Client) *http.Client {
	return redirects(httpc, func(req *http.Request, home *url.URL) error {
		return fmt.Errorf("%s://%s redirects to another server, %s://%s: nothing is sent there", home.Scheme, home.Host, req.URL.Scheme, req.URL.Host)
	})
}

// redirects returns httpc with left called for each request that follows a redirect away from
// the server of the first one, home.
func redirects(httpc *http.Client, left func(req *http.Request, home *url.URL) error) *http.Client {
	c := *httpc
	c.CheckRedirect = func(req *http.Request, via []*http.Request) error {
		home := via[0].URL
		if away := func(r *http.Request) bool { return !same(home, r.URL) }; away(req) || slices.ContainsFunc(via, away) {
			if err := left(req, home); err != nil {
				return err
			}
		}
		if httpc.CheckRedirect != nil {
			return httpc.CheckRedirect(req, via)
		}
		if len(via) >= 10 {
			return errors.New("stopped after 10 redirects")
		}
		return nil
	}
	return &c
}
