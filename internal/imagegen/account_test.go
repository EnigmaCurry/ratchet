package imagegen_test

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"unicode/utf8"

	"github.com/EnigmaCurry/ratchet/internal/imagegen"
	"github.com/EnigmaCurry/ratchet/internal/model"
)

func TestSameServer(t *testing.T) {
	for _, c := range []struct {
		a, b string
		same bool
	}{
		{"", "", true},
		{"", "https://api.openai.com/v1", true},
		{"", "https://API.openai.com:443/v2/", true},
		{"", "http://api.openai.com/v1", false},
		{"", "https://evil.example/api.openai.com/v1", false},
		{"", "https://api.openai.com@evil.example/v1", false},
		{"", "https://api.openai.com.evil.example/v1", false},
		{"", "https://api.openaİ.com/v1", false},
		{"http://images.example", "http://İmages.example", false},
		{"http://images.example", "http://%C4%B0mages.example", false},
		{"http://127.0.0.1", "http://2130706433", false},
		{"http://img:8080/v1", "http://img:8080/v2", true},
		{"http://img:8080/v1", "http://img:8081/v1", false},
		{"http://img:8080/v1", "ssh://img:8080/v1", false},
		{"ssh://me@img/v1", "ssh://me@img:8091/v2", true},
		{"ssh://me@img:8091", "ssh://me@img:8092", false},
		{"ssh://me@img", "ssh://you@img", false},
		{"ssh://", "ssh://", false},
		{"http://%", "http://%", false},
		{"http://BÜCHER.example/v1", "http://BÜCHER.example/v2", true},
		{"http://BÜCHER.example", "http://bücher.example", false},
	} {
		if imagegen.SameServer(c.a, c.b) != c.same || imagegen.SameServer(c.b, c.a) != c.same {
			t.Errorf("%q and %q: want %v", c.a, c.b, c.same)
		}
	}
}

func TestAccount(t *testing.T) {
	const server = "http://img:8080/v1"
	for _, c := range []struct {
		us                *model.UserSettings
		serverURL         string
		url, key, imgName string
		enabled           bool
	}{
		{nil, server, server, "server-key", "server-model", true},
		{nil, "", "", "server-key", "server-model", true},
		{&model.UserSettings{ImageModel: "m"}, server, server, "server-key", "m", true},
		{&model.UserSettings{ImageAPIKey: "own"}, server, server, "own", "server-model", true},
		{&model.UserSettings{ImageBaseURL: "http://img:8080/v2"}, server, "http://img:8080/v2", "server-key", "server-model", true},
		{&model.UserSettings{ImageBaseURL: "http://other/v1"}, server, "http://other/v1", "", "server-model", true},
		{&model.UserSettings{ImageBaseURL: "http://other/v1"}, "", "http://other/v1", "", "server-model", true},
		{&model.UserSettings{ImageBaseURL: "https://api.openai.com/v1"}, "", "https://api.openai.com/v1", "server-key", "server-model", true},
		{&model.UserSettings{ImageBaseURL: "http://other/v1", ImageAPIKey: "own"}, server, "http://other/v1", "own", "server-model", true},
	} {
		url, key, name, enabled := imagegen.Account(c.us, false, c.serverURL, "server-key", "server-model")
		if url != c.url || key != c.key || name != c.imgName || enabled != c.enabled {
			t.Errorf("%+v with %q: got %q %q %q %v", c.us, c.serverURL, url, key, name, enabled)
		}
	}
	if _, _, _, enabled := imagegen.Account(nil, false, "", "", ""); enabled {
		t.Error("enabled with neither a key nor a URL")
	}
}

// TestAccountSSH: an own ssh:// address is an admin's only. For others it is as if there were
// no settings, but a key and a model for the server's own address stay.
func TestAccountSSH(t *testing.T) {
	const web, tunnel = "http://img:8080/v1", "ssh://img:8080/v1"
	for _, c := range []struct {
		own, serverURL string
		admin          bool
		want           string
	}{
		{"ssh://mine", web, true, "ssh://mine own m"},
		{"ssh://mine", web, false, web + " server-key server-model"},
		{"ssh://mine", "", false, " server-key server-model"},
		{"SSH://mine", web, false, web + " server-key server-model"},
		{" ssh://mine", web, false, web + " server-key server-model"},
		{"ssh://", web, false, web + " server-key server-model"},
		{"ssh://mine", tunnel, false, tunnel + " server-key server-model"},
		{tunnel, tunnel, false, tunnel + " own m"},
		{"ssh://img:8080/v2", tunnel, true, "ssh://img:8080/v2 own m"},
		{"ssh://img:8080/v2", tunnel, false, tunnel + " own m"},
		{"", tunnel, false, tunnel + " own m"},
		{"https://ssh", web, false, "https://ssh own m"},
	} {
		us := &model.UserSettings{ImageBaseURL: c.own, ImageAPIKey: "own", ImageModel: "m"}
		url, key, name, _ := imagegen.Account(us, c.admin, c.serverURL, "server-key", "server-model")
		if got := url + " " + key + " " + name; got != c.want {
			t.Errorf("%q, server %q, admin %v: %q, want %q", c.own, c.serverURL, c.admin, got, c.want)
		}
	}
	if _, _, _, enabled := imagegen.Account(&model.UserSettings{ImageBaseURL: "ssh://mine", ImageAPIKey: "own"}, false, "", "", ""); enabled {
		t.Error("enabled by an address that is not used")
	}
}

// TestClientKeyStaysHome: a request for another server than the client's own does not get
// the client's key, and an answer that asks for one says what to do.
func TestClientKeyStaysHome(t *testing.T) {
	var mu sync.Mutex
	var got []string
	stub := func(name string) *httptest.Server {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			mu.Lock()
			defer mu.Unlock()
			got = append(got, name+r.URL.Path+" "+r.Header.Get("Authorization"))
			http.Error(w, "who are you", http.StatusUnauthorized)
		}))
		t.Cleanup(srv.Close)
		return srv
	}
	own, other := stub("own"), stub("other")
	c := imagegen.NewClient(own.URL+"/v1", "server-key", "gpt-image-1", nil)
	for _, base := range []string{"", own.URL + "/v2", other.URL + "/v1"} {
		_, _, lerr := c.ListModels(t.Context(), base, "")
		_, gerr := c.Generate(t.Context(), model.ImageGenRequest{BaseURL: base, Prompt: "p"})
		_, eerr := c.Generate(t.Context(), model.ImageGenRequest{BaseURL: base, Prompt: "p", ReferenceImage: pngBytes})
		for _, err := range []error{lerr, gerr, eerr} {
			if err == nil || strings.Contains(err.Error(), imagegen.NoKey) != (base == other.URL+"/v1") {
				t.Errorf("%q: %v", base, err)
			}
		}
	}
	want := []string{
		"own/v1/models Bearer server-key", "own/v1/images/generations Bearer server-key", "own/v1/images/edits Bearer server-key",
		"own/v2/models Bearer server-key", "own/v2/images/generations Bearer server-key", "own/v2/images/edits Bearer server-key",
		"other/v1/models ", "other/v1/images/generations ", "other/v1/images/edits ",
	}
	if strings.Join(got, "\n") != strings.Join(want, "\n") {
		t.Errorf("got\n%s\nwant\n%s", strings.Join(got, "\n"), strings.Join(want, "\n"))
	}
}

// TestKeyDoesNotFollowRedirects: an image server that redirects to another one, here at
// another port of the same host, does not take the key along. One to itself does.
func TestKeyDoesNotFollowRedirects(t *testing.T) {
	var got []string
	record := func(name string, r *http.Request) {
		got = append(got, name+r.URL.Path+" "+r.Header.Get("Authorization"))
	}
	other := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		record("other", r)
		http.Error(w, "no", http.StatusUnauthorized)
	}))
	defer other.Close()
	own := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		record("own", r)
		if strings.HasPrefix(r.URL.Path, "/v1/") {
			http.Redirect(w, r, strings.Replace(r.URL.Path, "v1", "v2", 1), http.StatusTemporaryRedirect)
			return
		}
		http.Redirect(w, r, other.URL+r.URL.Path, http.StatusTemporaryRedirect)
	}))
	defer own.Close()
	c := imagegen.NewClient(own.URL+"/v1", "server-key", "gpt-image-1", nil)
	_, _, _ = c.ListModels(t.Context(), "", "")
	_, _ = c.Generate(t.Context(), model.ImageGenRequest{Prompt: "p"})
	want := "own/v1/models Bearer server-key\nown/v2/models Bearer server-key\nother/v2/models \n" +
		"own/v1/images/generations Bearer server-key\nown/v2/images/generations Bearer server-key\nother/v2/images/generations "
	if strings.Join(got, "\n") != want {
		t.Errorf("got\n%s\nwant\n%s", strings.Join(got, "\n"), want)
	}
}

// TestErrorsDoNotShowTheKey: an image server that puts the key in its error does not make
// it visible to whoever asked for the image, wherever the text is cut.
func TestErrorsDoNotShowTheKey(t *testing.T) {
	const key = "server/key-abcdefgh"
	var write func(key string) string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, write(strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")), http.StatusBadRequest)
	}))
	defer srv.Close()
	c := imagegen.NewClient(srv.URL, key, "gpt-image-1", nil)
	for name, f := range map[string]func(string) string{
		"plain": func(k string) string { return "bad header " + k },
		"JSON": func(k string) string {
			return `{"error":{"message":"bad header ` + strings.ReplaceAll(k, "/", `\/`) + `"}}`
		},
		"other JSON":    func(k string) string { return `{"detail":"bad header ` + strings.ReplaceAll(k, "/", `\/`) + `"}` },
		"at the cut":    func(k string) string { return "bad header " + strings.Repeat(".", 4096-11-10) + k },
		"after the cut": func(k string) string { return "bad header " + strings.Repeat(k, 1000) },
		"JSON at the cut": func(k string) string {
			return `{"error":{"message":"bad header ` + strings.Repeat(".", 4096-11-10) + k + `"}}`
		},
		"long JSON": func(k string) string { return `{"error":{"message":"bad header ` + strings.Repeat("ü", 1<<20) + `"}}` },
	} {
		write = f
		_, _, lerr := c.ListModels(t.Context(), "", "")
		_, gerr := c.Generate(t.Context(), model.ImageGenRequest{Prompt: "p"})
		for _, err := range []error{lerr, gerr} {
			if err == nil || strings.Contains(err.Error(), "server") || strings.Contains(err.Error(), "key") || !strings.Contains(err.Error(), "bad header") {
				t.Errorf("%s: %.200v", name, err)
			} else if n := len(err.Error()); n > 4096+100 || !utf8.ValidString(err.Error()) {
				t.Errorf("%s: an error of %d bytes, ending in %q", name, n, err.Error()[n-3:])
			}
		}
	}
}

func TestSSHHost(t *testing.T) {
	for in, want := range map[string]string{"ssh://me@h:9/p": "ssh://h", " ssh://h/": "ssh://h", "ssh://me@[::1]:9/p": "ssh://[::1]", "ssh://": "", "ssh://h:-L1": "", "http://h": ""} {
		if got := imagegen.SSHHost(in); got != want {
			t.Errorf("%q: %q, want %q", in, got, want)
		}
	}
}

func TestCheckURLLength(t *testing.T) {
	for _, scheme := range []string{"ssh://h/", "http://h/", "https://h/"} {
		longest := scheme + strings.Repeat("x", 2048-len(scheme))
		if err := imagegen.CheckURL(longest); err != nil {
			t.Errorf("%s of 2048 bytes: %v", scheme, err)
		}
		if err := imagegen.CheckURL(longest + "x"); err == nil {
			t.Errorf("%s of 2049 bytes is accepted", scheme)
		}
	}
}
