package server_test

import (
	"cmp"
	"context"
	"encoding/json"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"testing"

	"github.com/EnigmaCurry/ratchet/internal/auth"
	"github.com/EnigmaCurry/ratchet/internal/model"
	"github.com/EnigmaCurry/ratchet/internal/secrets"
	"github.com/EnigmaCurry/ratchet/internal/server"
	"github.com/EnigmaCurry/ratchet/internal/store"
)

// beforeSaves is a store that calls hook once, before the next save: what a request has
// read by then is old.
type beforeSaves struct {
	*store.SQLiteStore
	hook func()
}

func (s *beforeSaves) run() {
	if hook := s.hook; hook != nil {
		s.hook = nil
		hook()
	}
}

func (s *beforeSaves) EditLLMEndpoint(ctx context.Context, owner, id string, edit func(model.LLMEndpoint) (model.LLMEndpointChange, error)) (before, after model.LLMEndpoint, err error) {
	s.run()
	return s.SQLiteStore.EditLLMEndpoint(ctx, owner, id, edit)
}

// staleEnv is a server where the user ryan sends two requests at the same time.
type staleEnv struct {
	*taskTestEnv
	st     *beforeSaves
	sealer *secrets.Sealer
}

func newStaleEnv(t *testing.T) staleEnv {
	t.Helper()
	env := newTaskTestEnv(t)
	if _, err := env.st.CreateUser(t.Context(), model.User{ID: "ryan", Username: "ryan", Role: model.UserRoleAdmin, AllowPrivateLLMEndpoints: true}); err != nil {
		t.Fatal(err)
	}
	sealer, err := secrets.NewFromKey(make([]byte, 32))
	if err != nil {
		t.Fatal(err)
	}
	st := &beforeSaves{SQLiteStore: env.st}
	env.srv = server.New(server.Deps{Cfg: env.cfg, Store: st, Sandbox: env.sb, Hub: env.hub, Actor: env.fa, Secrets: sealer, AuthMiddleware: auth.Middleware(env.cfg.AuthUserHeader, ""), UserFromContext: asRyan})
	return staleEnv{env, st, sealer}
}

// race sends body to path, and the request that meanwhile sends is answered after body's
// has read what is stored and before it writes.
func (e staleEnv) race(t *testing.T, path, body string, meanwhile func()) (code int) {
	t.Helper()
	e.st.hook = meanwhile
	rec := e.do(t, http.MethodPut, path, body)
	if e.st.hook != nil && rec.Code == http.StatusOK {
		t.Errorf("%s: saved without the store's edit", body)
	}
	e.st.hook = nil
	if strings.Contains(rec.Body.String(), "secret-") {
		t.Errorf("%s: the answer shows a secret: %s", body, rec.Body)
	}
	return rec.Code
}

// overlay is what is stored if state, with the settings of names, gets those of body that
// are not as in found, and every secret of body. ok is false if a value whose name is in secret ends up with an
// address (the setting named address) that it was not given for: each secret holds the
// host of its address.
func overlay(t *testing.T, found, state map[string]any, body, address string, secret ...string) (after map[string]any, ok bool) {
	t.Helper()
	var sent map[string]any
	if err := json.Unmarshal([]byte(body), &sent); err != nil {
		t.Fatal(err)
	}
	after = map[string]any{}
	for name, value := range state {
		after[name] = value
		if v, is := sent[name]; is && (v != found[name] || slices.Contains(secret, name)) {
			after[name] = v
		}
		if clear, _ := sent["clear_"+name].(bool); clear {
			after[name] = ""
		}
	}
	u, err := url.Parse(after[address].(string))
	if err != nil {
		t.Fatal(err)
	}
	for _, name := range secret {
		if v := after[name].(string); v != "" && !strings.Contains(v, u.Hostname()) {
			return after, false
		}
	}
	return after, true
}

// TestEndpointSavesTogether: of two requests for one endpoint, in every combination of the
// list, each keeps what only the other changes, and none brings a key or a header to an
// origin that it was not given for: that one is refused, and changes nothing.
func TestEndpointSavesTogether(t *testing.T) {
	env := newStaleEnv(t)
	rec := env.do(t, http.MethodPost, "/api/account/llm/endpoints", `{"name":"x","api_type":"openai_chat","base_url":"https://10.0.0.1/v1"}`)
	var ep model.LLMEndpoint
	if err := json.Unmarshal(rec.Body.Bytes(), &ep); err != nil || rec.Code != http.StatusCreated {
		t.Fatalf("%d: %s, %v", rec.Code, rec.Body, err)
	}
	path := "/api/account/llm/endpoints/" + ep.ID
	state := func() map[string]any {
		ep, err := env.st.GetLLMEndpoint(t.Context(), ep.ID)
		if err != nil {
			t.Fatal(err)
		}
		open := func(enc, field string) string {
			if enc == "" {
				return ""
			}
			plain, err := env.sealer.Open(enc, secrets.EndpointAAD("ryan", ep.ID, field))
			if err != nil {
				t.Fatal(err)
			}
			return plain
		}
		header := open(ep.HeadersEnc, "headers")
		if (ep.APIKeyHint != "") != (ep.APIKeyEnc != "") || (len(ep.HeaderNames) != 0) != (header != "") {
			t.Errorf("a hint or names without what they are for: %+v", ep)
		}
		return map[string]any{"name": ep.Name, "base_url": ep.BaseURL, "api_key": open(ep.APIKeyEnc, "api_key"), "headers": header,
			"max_concurrent": float64(ep.MaxConcurrent), "enabled": ep.Enabled}
	}
	// As overlay sees them headers are text; the API takes an object.
	send := func(body string) string {
		var m map[string]any
		if err := json.Unmarshal([]byte(body), &m); err != nil {
			t.Fatal(err)
		}
		if h, ok := m["headers"].(string); ok {
			m["headers"] = json.RawMessage(cmp.Or(h, "{}"))
		}
		b, _ := json.Marshal(m)
		return string(b)
	}
	requests := []string{
		`{"base_url":"https://10.0.0.2/v1"}`,
		`{"base_url":"https://10.0.0.2/v1","api_key":"secret-10.0.0.2"}`,
		`{"base_url":"https://10.0.0.2/v1","headers":"{\"X-Key\":\"secret-10.0.0.2\"}"}`,
		`{"base_url":"https://10.0.0.2/v1","api_key":"secret-10.0.0.2","headers":"{\"X-Key\":\"secret-10.0.0.2\"}"}`,
		`{"base_url":"https://10.0.0.3/v1","api_key":"secret-10.0.0.3","clear_headers":true}`,
		`{"base_url":"https://10.0.0.3/v1","clear_api_key":true,"clear_headers":true,"enabled":false}`,
		`{"base_url":"https://10.0.0.1/v2"}`,
		`{"base_url":"https://10.0.0.1/v2","api_key":"secret-10.0.0.1-new"}`,
		`{"base_url":"https://10.0.0.1/v1","api_key":"secret-10.0.0.1-new"}`,
		`{"api_key":"secret-10.0.0.1-new"}`,
		`{"headers":"{\"X-Key\":\"secret-10.0.0.1-new\"}"}`,
		`{"clear_api_key":true}`,
		`{"clear_headers":true}`,
		`{"headers":""}`,
		`{"enabled":false}`,
		`{"max_concurrent":3}`,
		// What the page sends if its user changes the name.
		`{"name":"y","base_url":"https://10.0.0.1/v1","max_concurrent":2,"enabled":true}`,
	}
	start := map[string]string{
		"with a key and a header": `{"name":"x","base_url":"https://10.0.0.1/v1","api_key":"secret-10.0.0.1","headers":"{\"X-Key\":\"secret-10.0.0.1\"}","max_concurrent":2,"enabled":true}`,
		"without":                 `{"name":"x","base_url":"https://10.0.0.1/v1","clear_api_key":true,"clear_headers":true,"max_concurrent":2,"enabled":true}`,
	}
	for name, start := range start {
		refused := 0
		for _, other := range requests {
			for _, body := range requests {
				if rec := env.do(t, http.MethodPut, path, `{"base_url":"https://10.0.0.1/v1","clear_api_key":true,"clear_headers":true}`); rec.Code != 200 {
					t.Fatal(rec.Body)
				}
				if rec := env.do(t, http.MethodPut, path, send(start)); rec.Code != 200 {
					t.Fatal(rec.Body)
				}
				found := state()
				var between map[string]any
				code := env.race(t, path, send(body), func() {
					env.do(t, http.MethodPut, path, send(other))
					between = state()
				})
				want, ok := overlay(t, found, between, body, "base_url", "api_key", "headers")
				if !ok {
					want = between
					refused++
				}
				if got := state(); (code == 200) != ok || !ok && code != 400 && code != 409 || !mapsEqual(got, want) {
					t.Errorf("%s: %s while %s is saved: %d, stored %v, want %v", name, body, other, code, got, want)
				}
			}
		}
		if refused == 0 {
			t.Errorf("%s: nothing was refused", name)
		}
	}
}

func mapsEqual(a, b map[string]any) bool {
	x, _ := json.Marshal(a)
	y, _ := json.Marshal(b)
	return string(x) == string(y)
}
