package matrix

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"regexp"
	"strings"
	"testing"

	"github.com/EnigmaCurry/ratchet/internal/config"
	"gopkg.in/yaml.v3"
)

const testBotID = "0f8fad5b-d9cb-469f-a165-70867728950e"

func testConfig() config.Config {
	return config.Config{
		PublicURL:           "https://ratchet.example.com",
		MatrixEnabled:       true,
		MatrixHomeserverURL: "https://matrix.example.com",
		MatrixServerName:    "example.com",
		MatrixASToken:       strings.Repeat("a", 64),
		MatrixHSToken:       strings.Repeat("b", 64),
		MatrixPrefix:        "ratchet",
	}
}

func TestRegistrationYAML(t *testing.T) {
	cfg := testConfig()
	raw, err := RegistrationYAML(cfg)
	if err != nil {
		t.Fatal(err)
	}
	var reg registration
	if err := yaml.Unmarshal(raw, &reg); err != nil {
		t.Fatal(err)
	}
	if reg.ID != "ratchet" || reg.SenderLocalpart != "ratchet" || reg.URL != "https://ratchet.example.com" ||
		reg.ASToken != cfg.MatrixASToken || reg.HSToken != cfg.MatrixHSToken {
		t.Fatalf("unexpected registration:\n%s", raw)
	}
	if !strings.Contains(string(raw), "rate_limited: false") || !strings.Contains(string(raw), "rooms: []") {
		t.Fatalf("missing explicit fields:\n%s", raw)
	}
	users := regexp.MustCompile("^" + reg.Namespaces.Users[0].Regex + "$")
	for id, want := range map[string]bool{
		"@ratchet_" + testBotID + ":example.com":   true,
		"@ratchet_" + testBotID + ":exampleXcom":   false,
		"@ratchet:example.com":                     false,
		"@ratchet_a:example.com":                   false, // another instance's bridge bot
		"@ratchet_a_" + testBotID + ":example.com": false, // another instance's ghost
		"@ryan:example.com":                        false,
	} {
		if got := users.MatchString(id); got != want {
			t.Errorf("users namespace matches %q = %v, want %v", id, got, want)
		}
	}
}

type sinkFunc func(context.Context, []Event) error

func (f sinkFunc) HandleEvents(ctx context.Context, ev []Event) error { return f(ctx, ev) }

func TestAppserviceHandler(t *testing.T) {
	token := strings.Repeat("b", 64)
	var got []Event
	var sinkErr error
	h := NewAppserviceHandler(token, sinkFunc(func(_ context.Context, ev []Event) error {
		got = append(got, ev...)
		return sinkErr
	}))
	call := func(method, path, auth, body string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(method, path, strings.NewReader(body))
		if auth != "" {
			req.Header.Set("Authorization", auth)
		}
		rr := httptest.NewRecorder()
		h.ServeHTTP(rr, req)
		return rr
	}
	const txn = "/_matrix/app/v1/transactions/1"
	body := `{"events":[{"event_id":"$1","type":"m.room.message","room_id":"!r","sender":"@me:example.com","content":{"body":"hi"}}]}`

	if rr := call("PUT", txn, "", body); rr.Code != 401 {
		t.Fatalf("no token: %d", rr.Code)
	}
	for _, bad := range []string{"Bearer nope", "Basic " + token, "Bearer " + token + "x"} {
		if rr := call("PUT", txn, bad, body); rr.Code != 401 && rr.Code != 403 {
			t.Fatalf("%q: %d", bad, rr.Code)
		}
	}
	// The query-string token of old spec versions is not accepted.
	if rr := call("PUT", txn+"?access_token="+token, "", body); rr.Code != 401 {
		t.Fatalf("query token: %d", rr.Code)
	}
	if len(got) != 0 {
		t.Fatal("unauthenticated events reached the sink")
	}

	auth := "Bearer " + token
	if rr := call("PUT", txn, auth, body); rr.Code != 200 || strings.TrimSpace(rr.Body.String()) != "{}" {
		t.Fatalf("transaction: %d %s", rr.Code, rr.Body)
	}
	if len(got) != 1 || got[0].ID != "$1" || got[0].Sender != "@me:example.com" {
		t.Fatalf("events = %+v", got)
	}
	sinkErr = errors.New("database is locked")
	if rr := call("PUT", txn, auth, body); rr.Code != 503 || strings.Contains(rr.Body.String(), "database") {
		t.Fatalf("temporary failure: %d %s", rr.Code, rr.Body)
	}
	if rr := call("PUT", txn, auth, "{"); rr.Code != 400 {
		t.Fatalf("bad JSON: %d", rr.Code)
	}
	if rr := call("POST", "/_matrix/app/v1/ping", auth, `{"transaction_id":"x"}`); rr.Code != 200 {
		t.Fatalf("ping: %d", rr.Code)
	}
	for _, p := range []string{"/_matrix/app/v1/users/@x:example.com", "/_matrix/app/v1/rooms/%23x:example.com", "/_matrix/app/v1/thirdparty/user"} {
		if rr := call("GET", p, auth, ""); rr.Code != 404 || !strings.Contains(rr.Body.String(), "errcode") {
			t.Fatalf("%s: %d %s", p, rr.Code, rr.Body)
		}
	}
	if rr := httptest.NewRecorder(); true {
		req := httptest.NewRequest("POST", "/_matrix/app/v1/ping", nil)
		req.Header.Set("Authorization", "Bearer ")
		NewAppserviceHandler("", nil).ServeHTTP(rr, req)
		if rr.Code == 200 {
			t.Fatal("an empty configured token must authenticate nobody")
		}
	}
}

func TestClientErrorsAndRedirects(t *testing.T) {
	leaked := false
	other := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		leaked = true
	}))
	defer other.Close()
	hs := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/_matrix/client/v3/account/whoami" {
			http.Redirect(w, r, other.URL, http.StatusFound)
			return
		}
		w.WriteHeader(429)
		_, _ = w.Write([]byte(`{"errcode":"M_LIMIT_EXCEEDED","error":"slow down","retry_after_ms":1500}`))
	}))
	defer hs.Close()
	cfg := testConfig()
	cfg.MatrixHomeserverURL = hs.URL
	c := NewClient(cfg, nil)
	if _, err := c.WhoAmI(context.Background()); err == nil || leaked {
		t.Fatalf("redirect must be an error and never followed (err=%v, followed=%v)", err, leaked)
	}
	_, err := c.Ping(context.Background(), "t")
	var ae *APIError
	if !errors.As(err, &ae) || ae.Code != "M_LIMIT_EXCEEDED" || ae.RetryAfter.Milliseconds() != 1500 {
		t.Fatalf("err = %#v", err)
	}
	if strings.Contains(err.Error(), cfg.MatrixASToken) {
		t.Fatal("error leaks the token")
	}
}
