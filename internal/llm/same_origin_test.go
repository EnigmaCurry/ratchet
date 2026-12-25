package llm

import (
	"context"
	"errors"
	"net"
	"net/http"
	"net/url"
	"strings"
	"testing"
	"unicode/utf8"
)

// wire sends requests with net/http, which connect to nothing, and keeps their addresses.
type wire struct {
	addr string
	tr   http.Transport
}

func newWire() *wire {
	w := &wire{}
	w.tr.DialContext = func(_ context.Context, _, addr string) (net.Conn, error) {
		w.addr = addr
		return nil, errors.New("not in a test")
	}
	return w
}

// names returns the address that a request for u connects to, and its Host header.
func (w *wire) names(t *testing.T, u *url.URL) (addr, header string) {
	t.Helper()
	w.addr = ""
	req := (&http.Request{Method: http.MethodGet, URL: u, Header: http.Header{}}).WithContext(t.Context())
	if _, err := w.tr.RoundTrip(req); err == nil {
		t.Fatalf("%s: answered", u)
	}
	var sent strings.Builder
	if err := req.Write(&sent); err != nil {
		return w.addr, ""
	}
	_, header, _ = strings.Cut(sent.String(), "Host: ")
	header, _, _ = strings.Cut(header, "\r\n")
	return w.addr, header
}

// TestSameOriginIsWhatIsSent: two URLs are of one origin only if net/http connects to one
// address for both, and sends one Host header.
func TestSameOriginIsWhatIsSent(t *testing.T) {
	w := newWire()
	for _, c := range []struct {
		a, b string
		same bool
	}{
		{"http://images.example", "http://IMAGES.example:80/v1", true},
		{"https://images.example", "https://images.example:443", true},
		{"http://images.example", "http://images.example:8080", false},
		{"http://images.example", "http://images.example:080", false},
		{"http://images.example", "http://images.example.", false},
		// İ is another name than i.
		{"http://images.example", "http://İmages.example", false},
		{"http://images.example", "http://%C4%B0mages.example", false},
		{"http://images.example", "http://ımages.example", false},
		{"http://xn--mages-g4a.example", "http://İmages.example", false},
		{"https://api.openai.com/v1", "https://api.openaİ.com/v1", false},
		{"http://bücher.example", "http://bücher.EXAMPLE", true},
		{"http://bücher.example", "http://xn--bcher-kva.example", true},
		{"http://bücher.example", "http://b%C3%BCcher.example", true},
		{"http://bücher.example", "http://bucher.example", false},
		// These connect to the first, but their Host header has another name.
		{"http://kiosk.example", "http://\u212Aio\u017F\u212A.example", false},
		{"http://bücher.example", "http://BÜCHER.example", false},
		{"http://images.example", "http://images。example", false},
		{"http://images.example", "http://ｉmages.example", false},
		{"http://images.example", "http://im\u00ADages.example", false},
		{"https://api.openai.com", "https://api.openai\U000E0100.com", false},
		{"http://127.0.0.1", "http://１２７.0.0.1", false},
		// Such a host, or one that cannot be converted, is its own origin only as spelled.
		{"http://BÜCHER.example", "http://BÜCHER.example:80/v1", true},
		{"http://BÜCHER.example", "http://B%C3%9CCHER.example", true},
		{"http://BÜCHER.example", "http://BÜCHER.example:81", false},
		{"http://BÜCHER.example", "https://BÜCHER.example", false},
		{"http://BÜCHER.example", "http://BÜCHER.EXAMPLE", false},
		{"http://my_büro.example", "http://my_büro.example", true},
		{"http://my_büro.example", "http://xn--my_bro-4ya.example", false},
		{"http://\u2024a.example", "http://\u2024a.example", true},
		{"http://%FFa.example", "http://%FFa.example", true},
		{"http://%FFa.example", "http://%FEa.example", false},
		{"http://%69mages.example", "http://images.example", false},
		{"http://", "http://", false},
		// An IP address is one only if it is written the same.
		{"http://127.0.0.1", "http://127.0.0.1:80", true},
		{"http://127.0.0.1", "http://2130706433", false},
		{"http://127.0.0.1", "http://0x7f000001", false},
		{"http://127.0.0.1", "http://0x7f.0.0.1", false},
		{"http://127.0.0.1", "http://0177.0.0.1", false},
		{"http://127.0.0.1", "http://127.1", false},
		{"http://127.0.0.1", "http://127.0.0.1.", false},
		{"http://127.0.0.1", "http://[::ffff:127.0.0.1]", false},
		{"http://[::1]", "http://[::1]:80", true},
		{"http://[2001:db8::a]", "http://[2001:DB8::A]", true},
		{"http://[::1]", "http://[0:0:0:0:0:0:0:1]", false},
		{"http://[fe80::1%25eth0]", "http://[fe80::1%25eth0]", true},
		{"http://[fe80::1%25eth0]", "http://[fe80::1%25ETH0]", false},
		{"http://[fe80::1%25eth0]", "http://[fe80::1]", false},
	} {
		if SameOrigin(c.a, c.b) != c.same || SameOrigin(c.b, c.a) != c.same {
			t.Errorf("%q and %q: want %v", c.a, c.b, c.same)
		}
		if !c.same {
			continue
		}
		var names [2]string
		for i, raw := range []string{c.a, c.b} {
			u, err := url.Parse(raw)
			if err != nil {
				t.Fatal(err)
			}
			addr, header := w.names(t, u)
			header = strings.TrimSuffix(strings.TrimSuffix(header, ":80"), ":443")
			if names[i] = addr + " " + header; !strings.Contains(raw, "%25") {
				names[i] = strings.ToLower(names[i])
			}
		}
		if names[0] != names[1] {
			t.Errorf("%q and %q: net/http sends to %q and %q", c.a, c.b, names[0], names[1])
		}
	}
}

// TestWireHostOfEveryRune: wireHost gives the name that net/http connects to and sends for a
// host with any one character in it, or none. With -short it tries one character of seven.
func TestWireHostOfEveryRune(t *testing.T) {
	w, step, none, some := newWire(), rune(1), 0, 0
	if testing.Short() {
		step = 7
	}
	for r := rune(utf8.RuneSelf); r <= utf8.MaxRune; r += step {
		if !utf8.ValidRune(r) {
			continue
		}
		u := &url.URL{Scheme: "http", Host: "m" + string(r) + "ages.example"}
		got, ok := wireHost(u)
		if !ok {
			none++
			continue
		}
		some++
		if addr, header := w.names(t, u); addr != got+":80" || header != got {
			t.Errorf("%U: %q, but net/http connects to %q for %q", r, got, addr, header)
		}
	}
	if none == 0 || some == 0 {
		t.Errorf("%d characters with a name, %d without", some, none)
	}
}
