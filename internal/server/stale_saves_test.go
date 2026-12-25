package server_test

import (
	"bytes"
	"cmp"
	"context"
	"crypto/ecdh"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"net/http"
	"net/http/httptest"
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
	bearer string // sent by put, for a device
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
	env.st.SetSealer(sealer)
	st := &beforeSaves{SQLiteStore: env.st}
	env.srv = server.New(server.Deps{Cfg: env.cfg, Store: st, Sandbox: env.sb, Hub: env.hub, Actor: env.fa, Secrets: sealer, AuthMiddleware: auth.Middleware(env.cfg.AuthUserHeader, ""), UserFromContext: asRyan})
	return staleEnv{taskTestEnv: env, st: st, sealer: sealer}
}

func (e staleEnv) put(path, body string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(http.MethodPut, path, strings.NewReader(body))
	req.Header.Set("X-Forwarded-User", taskTestUser)
	req.Header.Set("Authorization", "Bearer "+e.bearer)
	rec := httptest.NewRecorder()
	e.srv.ServeHTTP(rec, req)
	return rec
}

// race sends body to path, and the request that meanwhile sends is answered after body's
// has read what is stored and before it writes.
func (e staleEnv) race(t *testing.T, path, body string, meanwhile func()) (code int) {
	t.Helper()
	e.st.hook = meanwhile
	rec := e.put(path, body)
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
// host of its address. address can be empty.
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
	if address == "" {
		return after, true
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
				if rec := env.put(path, `{"base_url":"https://10.0.0.1/v1","clear_api_key":true,"clear_headers":true}`); rec.Code != 200 {
					t.Fatal(rec.Body)
				}
				if rec := env.put(path, send(start)); rec.Code != 200 {
					t.Fatal(rec.Body)
				}
				found := state()
				var between map[string]any
				code := env.race(t, path, send(body), func() {
					env.put(path, send(other))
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

func (s *beforeSaves) EditUserSettings(ctx context.Context, user string, edit func(model.UserSettings) (model.UserSettingsChange, error)) (before, after model.UserSettings, err error) {
	s.run()
	return s.SQLiteStore.EditUserSettings(ctx, user, edit)
}

// asked says whether the values of together in after, if the one named secret is not
// empty, are stored already (between) or are what body made of what it found.
func asked(t *testing.T, found, between, after map[string]any, body, secret string, together ...string) bool {
	t.Helper()
	want, _ := overlay(t, found, found, body, "", secret)
	same := func(a, b map[string]any) bool {
		return !slices.ContainsFunc(together, func(name string) bool { return a[name] != b[name] })
	}
	return after[secret] == "" || same(after, between) || same(after, want)
}

// TestImageSettingsSavedTogether: as TestEndpointSavesTogether, for the image settings.
func TestImageSettingsSavedTogether(t *testing.T) {
	env := newStaleEnv(t)
	const path = "/api/account/image-settings"
	state := func() map[string]any {
		us, err := env.st.GetUserSettings(t.Context(), "ryan")
		if err != nil {
			t.Fatal(err)
		}
		if us == nil {
			us = &model.UserSettings{}
		}
		return map[string]any{"image_base_url": us.ImageBaseURL, "image_api_key": us.ImageAPIKey, "image_model": us.ImageModel, "tts": us.TTSPronunciationsJSON, "push": us.PushPrefsJSON}
	}
	requests := []string{
		`{"image_base_url":"http://10.0.0.1/v1","image_model":"n"}`, // what the page sends for a new model
		`{"image_base_url":"http://10.0.0.1/v1","image_model":"m","image_api_key":""}`,
		`{"image_base_url":"http://10.0.0.1/v1","image_model":"m","image_api_key":"secret-10.0.0.1-new"}`,
		`{"image_base_url":"http://10.0.0.2/v1","image_model":"m"}`,
		`{"image_base_url":"http://10.0.0.2/v1","image_model":"m","image_api_key":"secret-10.0.0.2"}`,
		`{"image_base_url":"http://10.0.0.3/v1","image_model":"o","image_api_key":"secret-10.0.0.3"}`,
		`{"image_base_url":"http://10.0.0.3/v1","image_model":"o","image_api_key":""}`,
		`{"image_base_url":"http://10.0.0.1/v2","image_model":"m"}`,
	}
	for _, start := range []string{"", "secret-10.0.0.1"} {
		refused := 0
		for _, other := range requests {
			for _, body := range requests {
				if err := env.st.UpsertUserSettings(t.Context(), model.UserSettings{User: "ryan", ImageBaseURL: "http://10.0.0.1/v1", ImageAPIKey: start, ImageModel: "m", TTSPronunciationsJSON: "[]", PushPrefsJSON: "{}"}); err != nil {
					t.Fatal(err)
				}
				found := state()
				var between map[string]any
				code := env.race(t, path, body, func() {
					env.put(path, other)
					between = state()
				})
				if between == nil { // refused before the edit, for what it found
					between = found
				}
				want, ok := overlay(t, found, between, body, "image_base_url", "image_api_key")
				if !ok {
					want = between
					refused++
				}
				if got := state(); (code == 200) != ok || !ok && code != 400 && code != 409 || !mapsEqual(got, want) {
					t.Errorf("%q: %s while %s is saved: %d, stored %v, want %v", start, body, other, code, got, want)
				}
			}
		}
		if refused == 0 {
			t.Errorf("%q: nothing was refused", start)
		}
	}
}

// TestAccountSettingsKeepEachOther: the image settings, the notifications and the
// pronunciations of an account are in one row, and a save of one leaves the others, also
// of a user who had none of them.
func TestAccountSettingsKeepEachOther(t *testing.T) {
	const image, push, tts = "/api/account/image-settings", "/api/account/notifications", "/api/account/tts-pronunciations"
	bodies := map[string]string{
		image: `{"image_base_url":"http://10.0.0.2/v1","image_model":"n","image_api_key":"secret-2"}`,
		push:  `{"enabled":true,"replies_mode":"off","always_push_alerts":true,"redact_encrypted_pods":true,"muted_bot_ids":["b1"]}`,
		tts:   `{"rules":[{"term":"a","spoken":"b"}]}`,
	}
	clearing := map[string]string{image: `{"clear_api_key":true,"image_model":"m"}`, push: `{"replies_mode":"async_only","muted_bot_ids":[]}`, tts: `{"reset_defaults":true}`}
	column := func(us *model.UserSettings, path string) string {
		switch path {
		case image:
			return us.ImageBaseURL + " " + us.ImageAPIKey + " " + us.ImageModel
		case push:
			return us.PushPrefsJSON
		}
		return us.TTSPronunciationsJSON
	}
	for path := range bodies {
		for other := range bodies {
			for _, was := range []bool{false, true} {
				if path == other {
					continue
				}
				env := newStaleEnv(t)
				save := func(path, body string) {
					if rec := env.put(path, body); rec.Code != 200 {
						t.Fatalf("%s %s: %d: %s", path, body, rec.Code, rec.Body)
					}
				}
				mine, others := bodies[path], bodies[other]
				if was {
					for path, body := range bodies {
						save(path, body)
					}
					mine, others = clearing[path], clearing[other]
				}
				var between *model.UserSettings
				if code := env.race(t, path, mine, func() {
					save(other, others)
					between, _ = env.st.GetUserSettings(t.Context(), "ryan")
				}); code != 200 {
					t.Fatalf("%s: %d", path, code)
				}
				got, err := env.st.GetUserSettings(t.Context(), "ryan")
				if err != nil || got == nil || between == nil {
					t.Fatal(got, between, err)
				}
				if a, b := column(got, other), column(between, other); a != b {
					t.Errorf("%s undid %s: %s, want %s", path, other, a, b)
				}
				if column(got, path) == column(between, path) {
					t.Errorf("%s was not saved: %s", path, column(got, path))
				}
			}
		}
	}
}

// TestNotificationSavesKeepEachOther: a page sends all notification settings; those that
// it leaves as they were do not undo another save.
func TestNotificationSavesKeepEachOther(t *testing.T) {
	env := newStaleEnv(t)
	const path = "/api/account/notifications"
	if code := env.race(t, path, `{"enabled":true,"replies_mode":"unfocused","always_push_alerts":false,"redact_encrypted_pods":true,"muted_bot_ids":["b1"]}`, func() {
		env.put(path, `{"enabled":false,"redact_encrypted_pods":false,"replies_mode":"off"}`)
	}); code != 200 {
		t.Fatal(code)
	}
	us, err := env.st.GetUserSettings(t.Context(), "ryan")
	if err != nil {
		t.Fatal(err)
	}
	const want = `{"enabled":false,"replies_mode":"off","always_push_alerts":false,"redact_encrypted_pods":false,"muted_bot_ids":["b1"]}`
	if us.PushPrefsJSON != want {
		t.Errorf("stored %s, want %s", us.PushPrefsJSON, want)
	}
}

func (s *beforeSaves) EditWebhook(ctx context.Context, id string, edit func(model.Webhook) (model.WebhookChange, error)) (before, after model.Webhook, err error) {
	s.run()
	return s.SQLiteStore.EditWebhook(ctx, id, edit)
}

// TestWebhookSavesTogether: as TestEndpointSavesTogether, for a webhook: a secret of one
// request does not open the target of another.
func TestWebhookSavesTogether(t *testing.T) {
	env := newStaleEnv(t)
	pod := env.makePod(t, "pod")
	for _, id := range []string{"b1", "b2", "b3"} {
		if _, err := env.st.CreateBot(t.Context(), model.Bot{ID: id, PodID: pod.ID, Name: id}); err != nil {
			t.Fatal(err)
		}
	}
	start := model.WebhookChange{Slug: new("hook"), TargetBotID: new("b1"), SecretMode: new("bearer"), SecretValue: new("secret-1-of-the-bot"), PromptTemplate: new("p"), Enabled: new(true)}
	wh, err := env.st.CreateWebhook(t.Context(), model.Webhook{Slug: "hook", PodID: pod.ID, TargetBotID: "b1", SecretMode: "bearer", SecretValue: "a-secret-for-tests"})
	if err != nil {
		t.Fatal(err)
	}
	path := "/api/webhooks/" + wh.ID
	state := func() map[string]any {
		wh, err := env.st.GetWebhook(t.Context(), wh.ID)
		if err != nil {
			t.Fatal(err)
		}
		return map[string]any{"slug": wh.Slug, "target_bot_id": wh.TargetBotID, "secret_mode": wh.SecretMode, "secret_value": wh.SecretValue, "prompt_template": wh.PromptTemplate, "enabled": wh.Enabled}
	}
	requests := []string{
		`{"target_bot_id":"b2"}`,
		`{"target_bot_id":"b3","secret_value":"secret-3-of-the-bot","secret_mode":"hmac_sha256"}`,
		`{"target_bot_id":"b1","secret_value":"secret-1-new-of-the-bot"}`,
		`{"secret_value":"secret-1-new-of-the-bot"}`,
		`{"secret_mode":"hmac_sha256"}`,
		`{"enabled":false}`,
		`{"prompt_template":""}`,
		`{"slug":"hook-2"}`,
		`{"slug":"hook","target_bot_id":"b1","secret_mode":"bearer","secret_value":"","prompt_template":"q","enabled":true}`,
	}
	refused := 0
	for _, other := range requests {
		for _, body := range requests {
			if _, _, err := env.st.EditWebhook(t.Context(), wh.ID, func(model.Webhook) (model.WebhookChange, error) { return start, nil }); err != nil {
				t.Fatal(err)
			}
			found := state()
			var between map[string]any
			code := env.race(t, path, body, func() {
				env.put(path, other)
				between = state()
			})
			sent := strings.Replace(body, `"secret_value":"",`, "", 1) // empty: not sent
			want, _ := overlay(t, found, between, sent, "", "secret_value")
			ok := asked(t, found, between, want, sent, "secret_value", "target_bot_id", "secret_mode", "secret_value")
			if !ok {
				want = between
				refused++
			}
			if got := state(); (code == 200) != ok || !ok && code != 409 || !mapsEqual(got, want) {
				t.Errorf("%s while %s is saved: %d, stored %v, want %v", body, other, code, got, want)
			}
		}
	}
	if refused == 0 {
		t.Error("nothing was refused")
	}
}

// TestWebhookDeletedMeanwhile: a save of a webhook that is deleted meanwhile is a 404, and
// one that takes the slug of another is refused.
func TestWebhookDeletedMeanwhile(t *testing.T) {
	env := newStaleEnv(t)
	pod := env.makePod(t, "pod")
	bot, err := env.st.CreateBot(t.Context(), model.Bot{PodID: pod.ID, Name: "bot"})
	if err != nil {
		t.Fatal(err)
	}
	var ids []string
	for _, slug := range []string{"one", "two"} {
		wh, err := env.st.CreateWebhook(t.Context(), model.Webhook{Slug: slug, PodID: pod.ID, TargetBotID: bot.ID, SecretMode: "bearer", SecretValue: "a-secret-for-tests"})
		if err != nil {
			t.Fatal(err)
		}
		ids = append(ids, wh.ID)
	}
	if code := env.race(t, "/api/webhooks/"+ids[0], `{"slug":"two"}`, func() {}); code != http.StatusBadRequest {
		t.Errorf("a slug that is taken: %d", code)
	}
	if code := env.race(t, "/api/webhooks/"+ids[0], `{"enabled":true}`, func() {
		if err := env.st.DeleteWebhook(t.Context(), ids[0]); err != nil {
			t.Error(err)
		}
	}); code != http.StatusNotFound {
		t.Errorf("deleted meanwhile: %d", code)
	}
}

func (s *beforeSaves) EditLLMModel(ctx context.Context, owner, id string, edit func(model.LLMModel) (model.LLMModelChange, error)) (before, after model.LLMModel, err error) {
	s.run()
	return s.SQLiteStore.EditLLMModel(ctx, owner, id, edit)
}

// TestModelSavesTogether: as TestEndpointSavesTogether, for a model, which has no secrets.
func TestModelSavesTogether(t *testing.T) {
	env := newStaleEnv(t)
	ep, err := env.st.CreateLLMEndpoint(t.Context(), model.LLMEndpoint{OwnerUserID: "ryan", Name: "x", BaseURL: "https://10.0.0.1/v1", Enabled: true})
	if err != nil {
		t.Fatal(err)
	}
	start := model.LLMModel{OwnerUserID: "ryan", EndpointID: ep.ID, ModelID: "m", DisplayName: "M", ContextWindow: 1000, MaxTokens: 100, SupportsTools: true, Enabled: true}
	m, err := env.st.CreateLLMModel(t.Context(), start)
	if err != nil {
		t.Fatal(err)
	}
	start.ID = m.ID
	path := "/api/account/llm/models/" + m.ID
	state := func() map[string]any {
		m, err := env.st.GetLLMModel(t.Context(), m.ID)
		if err != nil {
			t.Fatal(err)
		}
		return map[string]any{"model_id": m.ModelID, "display_name": m.DisplayName, "context_window": float64(m.ContextWindow), "max_tokens": float64(m.MaxTokens),
			"supports_tools": m.SupportsTools, "supports_vision": m.SupportsVision, "default_reasoning_effort": m.DefaultReasoningEffort, "enabled": m.Enabled}
	}
	requests := []string{
		`{"model_id":"n"}`,
		`{"display_name":""}`,
		`{"context_window":2000,"max_tokens":200}`,
		`{"supports_tools":false}`,
		`{"supports_vision":true,"default_reasoning_effort":"high"}`,
		`{"enabled":false}`,
		// What the page sends if its user changes the name.
		`{"model_id":"m","display_name":"N","context_window":1000,"max_tokens":100,"supports_tools":true,"supports_vision":false,"default_reasoning_effort":"","enabled":true}`,
	}
	for _, other := range requests {
		for _, body := range requests {
			if _, err := env.st.UpdateLLMModel(t.Context(), start); err != nil {
				t.Fatal(err)
			}
			found := state()
			var between map[string]any
			code := env.race(t, path, body, func() {
				env.put(path, other)
				between = state()
			})
			want, _ := overlay(t, found, between, body, "")
			if want["display_name"] == "" {
				want["display_name"] = want["model_id"]
			}
			if got := state(); code != 200 || !mapsEqual(got, want) {
				t.Errorf("%s while %s is saved: %d, stored %v, want %v", body, other, code, got, want)
			}
		}
	}
}

func (s *beforeSaves) EditPushDevice(ctx context.Context, id string, edit func(model.PushDevice) (model.PushDeviceChange, error)) (before, after model.PushDevice, err error) {
	s.run()
	return s.SQLiteStore.EditPushDevice(ctx, id, edit)
}

// TestDeviceSavesTogether: as TestEndpointSavesTogether, for a paired device: an endpoint
// and keys of two requests are not combined, and only a new one of them ends "expired".
func TestDeviceSavesTogether(t *testing.T) {
	env := newStaleEnv(t)
	env.bearer = "device"
	hash := sha256.Sum256([]byte(env.bearer))
	var keys, auths [3]string
	for i := range keys {
		key, err := ecdh.P256().GenerateKey(rand.Reader)
		if err != nil {
			t.Fatal(err)
		}
		keys[i] = base64.RawURLEncoding.EncodeToString(key.PublicKey().Bytes())
		auths[i] = base64.RawURLEncoding.EncodeToString(bytes.Repeat([]byte{byte(i)}, 16))
	}
	const path = "/api/push/device/dev"
	state := func() map[string]any {
		dev, err := env.st.GetPushDevice(t.Context(), "dev")
		if err != nil {
			t.Fatal(err)
		}
		return map[string]any{"label": dev.Label, "endpoint": dev.Endpoint, "p256dh": dev.P256DH, "auth": dev.AuthSecret, "status": dev.Status, "error": dev.LastError}
	}
	fill := strings.NewReplacer("KEY1", keys[1], "KEY2", keys[2], "AUTH1", auths[1], "AUTH2", auths[2], "KEY0", keys[0], "AUTH0", auths[0]).Replace
	requests := []string{
		`{"label":"new"}`,
		`{"endpoint":"https://8.8.8.8/1"}`,
		`{"p256dh":"KEY1","auth":"AUTH1"}`,
		`{"auth":"AUTH1"}`,
		`{"endpoint":"https://8.8.8.8/1","label":"one","p256dh":"KEY1","auth":"AUTH1"}`,
		`{"endpoint":"https://8.8.8.8/2","label":"two","p256dh":"KEY2","auth":"AUTH2"}`,
		`{"endpoint":"https://8.8.8.8/0","label":"old","p256dh":"KEY0","auth":"AUTH0"}`,
	}
	refused := 0
	for _, other := range requests {
		for _, body := range requests {
			other, body := fill(other), fill(body)
			_ = env.st.DeletePushDevice(t.Context(), "dev")
			if _, err := env.st.CreatePushDevice(t.Context(), model.PushDevice{ID: "dev", User: "ryan", Label: "old", Endpoint: "https://8.8.8.8/0", P256DH: keys[0], AuthSecret: auths[0], DeviceSecretHash: hex.EncodeToString(hash[:])}); err != nil {
				t.Fatal(err)
			}
			if err := env.st.MarkPushDeviceResult(t.Context(), "dev", model.PushDeviceStatusExpired, "gone", nil); err != nil {
				t.Fatal(err)
			}
			found := state()
			var between map[string]any
			code := env.race(t, path, body, func() {
				env.put(path, other)
				between = state()
			})
			secrets := []string{"label", "endpoint", "p256dh", "auth"} // all that is sent counts
			want, _ := overlay(t, found, between, body, "", secrets...)
			own, _ := overlay(t, found, found, body, "", secrets...)
			same := func(a, b map[string]any) bool {
				return a["endpoint"] == b["endpoint"] && a["p256dh"] == b["p256dh"] && a["auth"] == b["auth"]
			}
			ok := same(want, between) || same(want, own)
			if !ok {
				want = between
				refused++
			}
			want["status"], want["error"] = model.PushDeviceStatusActive, ""
			if body == requests[0] && other == requests[0] { // a label
				want["status"], want["error"] = model.PushDeviceStatusExpired, "gone"
			}
			if got := state(); (code == 200) != ok || !ok && code != 409 || !mapsEqual(got, want) {
				t.Errorf("%s while %s is saved: %d, stored %v, want %v", body, other, code, got, want)
			}
		}
	}
	if refused == 0 {
		t.Error("nothing was refused")
	}
}

// TestEndpointKeyStaysFromLookalikes: a host that only looks like the endpoint's, or that
// folds to it in Unicode, is another origin: no stored key goes there.
func TestEndpointKeyStaysFromLookalikes(t *testing.T) {
	env := newStaleEnv(t)
	rec := env.do(t, http.MethodPost, "/api/account/llm/endpoints", `{"name":"x","api_type":"openai_chat","base_url":"http://10.0.0.1/v1"}`)
	var ep model.LLMEndpoint
	if err := json.Unmarshal(rec.Body.Bytes(), &ep); err != nil || rec.Code != http.StatusCreated {
		t.Fatalf("%d: %s, %v", rec.Code, rec.Body, err)
	}
	found, err := env.st.GetLLMEndpoint(t.Context(), ep.ID)
	if err != nil {
		t.Fatal(err)
	}
	found.APIKeyEnc = "sealed"
	for _, c := range []struct{ stored, base string }{
		{"http://10.0.0.1/v1", "http://１0.0.0.1/v1"},
		{"http://10.0.0.1/v1", "http://167772161/v1"},
		{"http://s.localhost/v1", "http://ſ.localhost/v1"},
		{"http://i.localhost/v1", "http://İ.localhost/v1"},
		{"http://i.localhost/v1", "http://%C4%B0.localhost/v1"},
	} {
		found.BaseURL = c.stored
		if _, err := env.st.UpdateLLMEndpoint(t.Context(), found); err != nil {
			t.Fatal(err)
		}
		if rec := env.put("/api/account/llm/endpoints/"+ep.ID, `{"base_url":"`+c.base+`"}`); rec.Code != http.StatusBadRequest {
			t.Errorf("%s to %s: %d %s", c.stored, c.base, rec.Code, rec.Body)
		}
	}
}

// TestKeyOfUnusualHostCanBeReplaced: a host that net/http connects to by one name and asks
// for by another is still the same server as itself: its key can be replaced, and is kept
// when another path is saved.
func TestKeyOfUnusualHostCanBeReplaced(t *testing.T) {
	env := newStaleEnv(t)
	rec := env.do(t, http.MethodPost, "/api/account/llm/endpoints", `{"name":"x","api_type":"openai_chat","base_url":"http://10.0.0.1/v1"}`)
	var ep model.LLMEndpoint
	if err := json.Unmarshal(rec.Body.Bytes(), &ep); err != nil || rec.Code != http.StatusCreated {
		t.Fatalf("%d: %s, %v", rec.Code, rec.Body, err)
	}
	found, err := env.st.GetLLMEndpoint(t.Context(), ep.ID)
	if err != nil {
		t.Fatal(err)
	}
	found.APIKeyEnc = "sealed"
	for _, host := range []string{"BÜCHER.localhost", "my_büro.localhost"} {
		found.BaseURL = "http://" + host + "/v1"
		if _, err := env.st.UpdateLLMEndpoint(t.Context(), found); err != nil {
			t.Fatal(err)
		}
		if err := env.st.UpsertUserSettings(t.Context(), model.UserSettings{User: "ryan", ImageBaseURL: found.BaseURL, ImageAPIKey: "secret-old", ImageModel: "m"}); err != nil {
			t.Fatal(err)
		}
		for _, c := range []struct{ path, body string }{
			{"/api/account/llm/endpoints/" + ep.ID, `{"api_key":"secret-new"}`},
			{"/api/account/llm/endpoints/" + ep.ID, `{"base_url":"http://` + host + `/v2"}`},
			{"/api/account/image-settings", `{"image_base_url":"http://` + host + `/v1","image_model":"m","image_api_key":"secret-new"}`},
			{"/api/account/image-settings", `{"image_base_url":"http://` + host + `/v2","image_model":"m"}`},
		} {
			if rec := env.put(c.path, c.body); rec.Code != http.StatusOK {
				t.Errorf("%s: %d %s", c.body, rec.Code, rec.Body)
			}
		}
		if us, err := env.st.GetUserSettings(t.Context(), "ryan"); err != nil || us.ImageAPIKey != "secret-new" || us.ImageBaseURL != "http://"+host+"/v2" {
			t.Errorf("%s: stored %+v, %v", host, us, err)
		}
		if ep, err := env.st.GetLLMEndpoint(t.Context(), ep.ID); err != nil || ep.APIKeyEnc == "" || ep.APIKeyEnc == "sealed" || !strings.HasSuffix(ep.BaseURL, ".localhost/v2") {
			t.Errorf("%s: endpoint %+v, %v", host, ep, err)
		}
	}
}
