package origin_test

import (
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/EnigmaCurry/ratchet/internal/imagegen"
	"github.com/EnigmaCurry/ratchet/internal/model"
	"github.com/EnigmaCurry/ratchet/internal/origin"
	"github.com/EnigmaCurry/ratchet/internal/sshclient"
	"github.com/EnigmaCurry/ratchet/internal/tlsutil"
	"github.com/EnigmaCurry/ratchet/internal/transcribe"
	"github.com/EnigmaCurry/ratchet/internal/tts"
	"github.com/EnigmaCurry/ratchet/internal/web"
)

// secret is the key, or the pair code, of every client; place is part of its server's URL,
// which Referer would tell.
const secret, place = "SECRET", "PLACE"

// clients are those that send a secret of this server's, or of a user's, to another one.
var clients = []struct {
	name string
	stay bool // goes to no other server at all
	send func(t *testing.T, base string) error
}{
	{"web_search, own header", false, func(t *testing.T, base string) error {
		_, err := web.NewSearcher(base, "X-Any-Name: "+secret, nil).Search(t.Context(), "q", "", "", 1)
		return err
	}},
	{"web_search, Authorization", false, func(t *testing.T, base string) error {
		_, err := web.NewSearcher(base, "Bearer "+secret, nil).Search(t.Context(), "q", "", "", 1)
		return err
	}},
	{"web_search, Cookie", false, func(t *testing.T, base string) error {
		_, err := web.NewSearcher(base, "Cookie: session="+secret, nil).Search(t.Context(), "q", "", "", 1)
		return err
	}},
	{"web_search, Accept", false, func(t *testing.T, base string) error {
		_, err := web.NewSearcher(base, "accept: "+secret, nil).Search(t.Context(), "q", "", "", 1)
		return err
	}},
	{"web_search, User-Agent", false, func(t *testing.T, base string) error {
		_, err := web.NewSearcher(base, "USER-AGENT: "+secret, nil).Search(t.Context(), "q", "", "", 1)
		return err
	}},
	{"web_search, Accept-Language", false, func(t *testing.T, base string) error {
		_, err := web.NewSearcher(base, "Accept-Language: "+secret, nil).Search(t.Context(), "q", "", "", 1)
		return err
	}},
	{"transcribe", false, func(t *testing.T, base string) error {
		_, err := transcribe.NewClient(base, secret, "", "", "", nil).Transcribe(t.Context(), model.TranscribeRequest{Audio: []byte("x")})
		return err
	}},
	{"tts, speech", false, func(t *testing.T, base string) error {
		return tts.NewClient(base, secret, "v", nil).StreamSpeech(t.Context(), model.SpeechRequest{Text: "x", Voice: "v"}, io.Discard)
	}},
	{"tts, voices", false, func(t *testing.T, base string) error {
		_, err := tts.NewClient(base, secret, "v", nil).ListVoices(t.Context())
		return err
	}},
	{"caramel, speech", false, func(t *testing.T, base string) error {
		return tts.NewCaramelClient(tts.CaramelOptions{BaseURL: base, APIKey: secret}, nil).StreamSpeech(t.Context(), model.SpeechRequest{Text: "x", Voice: "v"}, io.Discard)
	}},
	{"caramel, voices", false, func(t *testing.T, base string) error {
		_, err := tts.NewCaramelClient(tts.CaramelOptions{BaseURL: base, APIKey: secret}, nil).ListVoices(t.Context())
		return err
	}},
	{"image models", false, func(t *testing.T, base string) error {
		_, _, err := imagegen.NewClient(base, secret, "m", nil).ListModels(t.Context(), "", "")
		return err
	}},
	{"images", false, func(t *testing.T, base string) error {
		_, err := imagegen.NewClient("", "", "m", nil).Generate(t.Context(), model.ImageGenRequest{BaseURL: base, APIKey: secret, Prompt: "x"})
		return err
	}},
	{"acme-dns", false, func(t *testing.T, base string) error {
		return tlsutil.UpdateACMEDNS(t.Context(), nil, tlsutil.ACMEDNSCredentials{ServerURL: base, Username: secret + "u", Password: secret, SubDomain: "s"}, "t")
	}},
	{"ssh client, pairing", true, func(t *testing.T, base string) error {
		_, _, err := sshclient.RegisterClient(t.Context(), base, secret, "n", "", nil)
		return err
	}},
}

// world is a server that redirects each first request to where the test says, and another.
type world struct {
	home, away *httptest.Server
	mu         sync.Mutex
	code       int
	to         string
	got        map[string][]string // by host and path: the requests, headers and body
}

func (w *world) ServeHTTP(rw http.ResponseWriter, r *http.Request) {
	body, _ := io.ReadAll(r.Body)
	w.mu.Lock()
	defer w.mu.Unlock()
	switch at := r.Host + r.URL.Path; {
	case strings.HasPrefix(r.URL.Path, "/"+place):
		http.Redirect(rw, r, w.to, w.code)
	case r.URL.Path == "/bounce": // back to the first server
		w.got[at] = append(w.got[at], fmt.Sprint(r.Header, string(body)))
		http.Redirect(rw, r, w.home.URL+"/moved", w.code)
	default:
		w.got[at] = append(w.got[at], fmt.Sprint(r.Header, string(body)))
		http.Error(rw, "no", http.StatusBadRequest)
	}
}

// TestSecretsStayWithTheirServer: whatever kind of redirect, no client takes its secret to
// another host, port or scheme, nor to its own server by way of another one. One to another
// place on the same server keeps it.
func TestSecretsStayWithTheirServer(t *testing.T) {
	for _, homeTLS := range []bool{false, true} {
		w := &world{}
		w.home, w.away = httptest.NewUnstartedServer(w), httptest.NewUnstartedServer(w)
		start := func(s *httptest.Server, tls bool) {
			if tls {
				s.StartTLS()
			} else {
				s.Start()
			}
			t.Cleanup(s.Close)
		}
		start(w.home, homeTLS)
		start(w.away, false)
		secure := httptest.NewTLSServer(w)
		t.Cleanup(secure.Close)
		// The clients have net/http's default transport: let it trust the stubs.
		old := http.DefaultTransport
		tr := secure.Client().Transport.(*http.Transport).Clone()
		http.DefaultTransport = tr
		t.Cleanup(func() { http.DefaultTransport = old; tr.CloseIdleConnections() })

		for _, c := range clients {
			for _, code := range []int{301, 302, 303, 307, 308} {
				for _, to := range []struct {
					name, url string
					away      bool
				}{
					{"the same server", w.home.URL + "/moved", false},
					{"a relative path", "/moved", false},
					{"another port", w.away.URL + "/moved", true},
					{"another host", strings.Replace(w.away.URL, "127.0.0.1", "localhost", 1) + "/moved", true},
					{"https", secure.URL + "/moved", true},
					{"another and back", w.away.URL + "/bounce", true},
				} {
					w.mu.Lock()
					w.code, w.to, w.got = code, to.url, map[string][]string{}
					w.mu.Unlock()
					what := fmt.Sprintf("home TLS %v, %s, %d to %s", homeTLS, c.name, code, to.name)
					err := c.send(t, w.home.URL+"/"+place)
					if err == nil {
						t.Errorf("%s: no error", what)
					}
					w.mu.Lock()
					all := fmt.Sprint(w.got)
					n := len(w.got)
					w.mu.Unlock()
					switch {
					case !to.away:
						// The pair code is in the body, which only 307 and 308 repeat.
						if bodyGone := c.stay && code < 307; n != 1 || strings.Contains(all, secret) == bodyGone {
							t.Errorf("%s: arrived: %s", what, all)
						}
					case strings.Contains(all, secret) || strings.Contains(all, place):
						t.Errorf("%s: %s", what, all)
					case c.stay && (n != 0 || !strings.Contains(err.Error(), "redirects to another server")):
						t.Errorf("%s: %v, sent %s", what, err, all)
					case !c.stay && n == 0:
						t.Errorf("%s: not followed: %v", what, err)
					}
				}
			}
		}
	}
}

// TestKeepSecretsBySchemeAlone: http and https on one host and port are two servers, and the
// redirect rule of the client that is wrapped still holds.
func TestKeepSecretsBySchemeAlone(t *testing.T) {
	first, _ := http.NewRequest(http.MethodGet, "http://a.example:1/x", nil)
	for target, kept := range map[string]bool{"http://a.example:1/y": true, "http://A.example:1/y": true, "https://a.example:1/y": false, "http://a.example/y": false} {
		calls := 0
		c := origin.KeepSecrets(&http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { calls++; return http.ErrUseLastResponse }}, "content-type")
		req, _ := http.NewRequest(http.MethodGet, target, nil)
		req.Header.Set("Authorization", secret)
		req.Header["x-odd"] = []string{secret}
		req.Header.Set("Accept", "a/b")
		req.Header.Set("Content-Type", secret)
		if err := c.CheckRedirect(req, []*http.Request{first}); err != http.ErrUseLastResponse || calls != 1 {
			t.Errorf("%s: %v, %d calls", target, err, calls)
		}
		if has := strings.Contains(fmt.Sprint(req.Header), secret); has != kept || req.Header.Get("Accept") != "a/b" {
			t.Errorf("%s: %v", target, req.Header)
		}
	}
	c := origin.KeepSecrets(&http.Client{})
	if err := c.CheckRedirect(first, slices.Repeat([]*http.Request{first}, 10)); err == nil {
		t.Error("an endless redirect is followed")
	}
}
