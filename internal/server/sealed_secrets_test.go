package server_test

import (
	"crypto/hmac"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"path/filepath"
	"strings"
	"testing"

	"github.com/EnigmaCurry/ratchet/internal/auth"
	"github.com/EnigmaCurry/ratchet/internal/model"
	"github.com/EnigmaCurry/ratchet/internal/secrets"
	"github.com/EnigmaCurry/ratchet/internal/server"
)

// inDatabase runs query on the database of env as another program would.
func inDatabase(t *testing.T, env staleEnv, query string, args ...any) {
	t.Helper()
	db, err := sql.Open("sqlite", filepath.Join(filepath.Dir(env.cfg.DataDir), "ratchet.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err := db.Exec(query, args...); err != nil {
		t.Fatal(err)
	}
}

// TestWebhooksWithSealedSecrets: a delivery is checked against the secret that an older
// version stored in plain, before and after it is sealed, with nobody signed in; one whose
// secret cannot be read is refused, also if it is signed with nothing.
func TestWebhooksWithSealedSecrets(t *testing.T) {
	env := newStaleEnv(t)
	pod, err := env.st.CreatePod(t.Context(), model.Pod{Slug: "p", CreatedBy: "ryan"})
	if err != nil {
		t.Fatal(err)
	}
	bot, err := env.st.CreateBot(t.Context(), model.Bot{PodID: pod.ID, Name: "b"})
	if err != nil {
		t.Fatal(err)
	}
	for _, mode := range []string{"bearer", "hmac_sha256"} {
		if _, err := env.st.CreateWebhook(t.Context(), model.Webhook{ID: mode, Slug: mode, PodID: pod.ID, TargetBotID: bot.ID, SecretMode: mode, SecretValue: "a-secret-for-tests", Enabled: true}); err != nil {
			t.Fatal(err)
		}
	}
	inDatabase(t, env, `UPDATE webhooks SET secret_value = 'secret-' || id`)
	srv := server.New(server.Deps{Cfg: env.cfg, Store: env.st, Hub: env.hub, Actor: env.fa, Secrets: env.sealer, VerifyWebhook: auth.VerifyWebhook})
	deliver := func(mode, secret string) int {
		t.Helper()
		const body = `{"a":1}`
		req := httptest.NewRequest(http.MethodPost, "/api/webhooks/"+mode, strings.NewReader(body))
		if mode == "bearer" {
			req.Header.Set("Authorization", "Bearer "+secret)
		} else {
			mac := hmac.New(sha256.New, []byte(secret))
			mac.Write([]byte(body))
			req.Header.Set("X-Hub-Signature-256", "sha256="+hex.EncodeToString(mac.Sum(nil)))
		}
		rec := httptest.NewRecorder()
		srv.ServeHTTP(rec, req)
		if strings.Contains(rec.Body.String(), "secret-") || strings.Contains(rec.Body.String(), secrets.Prefix) {
			t.Errorf("%s: the answer shows a secret: %s", mode, rec.Body)
		}
		return rec.Code
	}
	check := func(when string, want map[string]int) {
		t.Helper()
		for _, mode := range []string{"bearer", "hmac_sha256"} {
			for kind, secret := range map[string]string{"right": "secret-" + mode, "wrong": "secret-other", "empty": ""} {
				if got := deliver(mode, secret); got != want[kind] {
					t.Errorf("%s, %s, %s secret: %d, want %d", when, mode, kind, got, want[kind])
				}
			}
		}
	}
	works := map[string]int{"right": http.StatusAccepted, "wrong": http.StatusUnauthorized, "empty": http.StatusUnauthorized}
	check("plain", works)
	if n, _, err := env.st.SealStoredSecrets(t.Context()); n != 2 || err != nil {
		t.Fatal(n, err)
	}
	check("sealed", works)
	inDatabase(t, env, `UPDATE webhooks SET secret_value = replace(secret_value, substr(secret_value, 12, 8), 'AAAAAAAA')`)
	check("unreadable", map[string]int{"right": http.StatusInternalServerError, "wrong": http.StatusInternalServerError, "empty": http.StatusInternalServerError})
}

// TestImagesWithSealedKey: the key that an older version stored in plain is used once it is
// sealed. One that cannot be read is not replaced by the server's own, the settings say so,
// and a new one can be saved.
func TestImagesWithSealedKey(t *testing.T) {
	env := newStaleEnv(t)
	stubs := newImageStubs(t)
	bot := env.useImages(t, stubs.home, stubs.key("server", stubs.home))
	u, _ := url.Parse(stubs.home)
	images := func(want string) {
		t.Helper()
		clear(stubs.got)
		env.makeImages(t, bot)
		env.do(t, http.MethodPost, imageSettingsPath+"/models", `{}`)
		for _, path := range []string{"/v1/images/edits ", "/v1/models "} {
			if stubs.got[u.Host+path+want] == 0 {
				t.Errorf("%q was not sent: %v", path+want, stubs.got)
			}
		}
		for got := range stubs.got {
			if !strings.HasSuffix(got, " "+want) {
				t.Errorf("sent %q", got)
			}
		}
	}
	own := stubs.key("own", stubs.home)
	inDatabase(t, env, `INSERT INTO user_settings (user, image_api_key) VALUES ('ryan', ?)`, own)
	images(own)
	if n, _, err := env.st.SealStoredSecrets(t.Context()); n != 1 || err != nil {
		t.Fatal(n, err)
	}
	images(own)

	inDatabase(t, env, `UPDATE user_settings SET image_api_key = replace(image_api_key, substr(image_api_key, 12, 8), 'AAAAAAAA')`)
	clear(stubs.got)
	for _, rec := range append(env.makeImages(t, bot), env.do(t, http.MethodPost, imageSettingsPath+"/models", `{}`), env.put(imageSettingsPath, `{"image_model":""}`)) {
		if rec.Code != http.StatusBadRequest && rec.Code != http.StatusOK {
			t.Errorf("with an unreadable key: %d %s", rec.Code, rec.Body)
		}
	}
	if len(stubs.got) > 0 {
		t.Errorf("with an unreadable key, sent %v", stubs.got)
	}
	if body := env.do(t, http.MethodGet, imageSettingsPath, "").Body.String(); !strings.Contains(body, "cannot be read") || strings.Contains(body, secrets.Prefix) {
		t.Errorf("settings: %s", body)
	}
	if rec := env.put(imageSettingsPath, `{"image_base_url":"`+stubs.one+`","image_model":"m"}`); rec.Code != http.StatusBadRequest {
		t.Errorf("moved to another server: %d %s", rec.Code, rec.Body)
	}
	if rec := env.put(imageSettingsPath, `{"image_model":"m","image_api_key":"`+stubs.key("new", stubs.home)+`"}`); rec.Code != http.StatusOK || strings.Contains(rec.Body.String(), "secret-") {
		t.Errorf("a new key: %d %s", rec.Code, rec.Body)
	}
	images(stubs.key("new", stubs.home))
}

// TestSavingSecretsWithoutTheKey: a secret that cannot be sealed is refused as the server's
// fault and not saved. What does not need the key is still saved.
func TestSavingSecretsWithoutTheKey(t *testing.T) {
	env := newStaleEnv(t)
	pod, err := env.st.CreatePod(t.Context(), model.Pod{Slug: "p", CreatedBy: "ryan"})
	if err != nil {
		t.Fatal(err)
	}
	bot, err := env.st.CreateBot(t.Context(), model.Bot{PodID: pod.ID, Name: "b"})
	if err != nil {
		t.Fatal(err)
	}
	wh, err := env.st.CreateWebhook(t.Context(), model.Webhook{Slug: "one", PodID: pod.ID, TargetBotID: bot.ID, SecretMode: "bearer", SecretValue: "secret-old-of-the-hook"})
	if err != nil {
		t.Fatal(err)
	}
	env.st.SetSealer(nil)
	hooks := "/api/pods/" + pod.ID + "/webhooks"
	for _, c := range []struct {
		method, path, body string
		want               int
	}{
		{http.MethodPost, hooks, `{"slug":"two","target_bot_id":"` + bot.ID + `","secret_value":"secret-new-of-the-hook"}`, http.StatusInternalServerError},
		{http.MethodPut, "/api/webhooks/" + wh.ID, `{"secret_value":"secret-new-of-the-hook"}`, http.StatusInternalServerError},
		{http.MethodPut, imageSettingsPath, `{"image_model":"m","image_api_key":"secret-new"}`, http.StatusInternalServerError},
		{http.MethodPut, "/api/webhooks/" + wh.ID, `{"enabled":true}`, http.StatusOK},
		{http.MethodPut, imageSettingsPath, `{"image_model":"m"}`, http.StatusOK},
		{http.MethodPost, hooks, `{"slug":"one","target_bot_id":"` + bot.ID + `"}`, http.StatusBadRequest},
	} {
		rec := env.do(t, c.method, c.path, c.body)
		if rec.Code != c.want || strings.Contains(rec.Body.String(), "secret-") || c.want == http.StatusInternalServerError && !strings.Contains(rec.Body.String(), "contact administrator") {
			t.Errorf("%s %s %s: %d %s, want %d", c.method, c.path, c.body, rec.Code, rec.Body, c.want)
		}
	}
	env.st.SetSealer(env.sealer)
	if hooks, err := env.st.ListWebhooksByPod(t.Context(), pod.ID); err != nil || len(hooks) != 1 || hooks[0].SecretValue != "secret-old-of-the-hook" || !hooks[0].Enabled {
		t.Errorf("%+v, %v", hooks, err)
	}
}

// TestPartialImageSavesWithUnreadableKey: a save that names one of the image settings
// leaves the others, and a key that cannot be read stays as it is stored, belongs to its
// server and is not taken for none, until it is replaced or cleared.
func TestPartialImageSavesWithUnreadableKey(t *testing.T) {
	env := newStaleEnv(t)
	stubs := newImageStubs(t)
	env.useImages(t, stubs.home, stubs.key("server", stubs.home))
	row := func() (at, model, key string) {
		t.Helper()
		db, err := sql.Open("sqlite", filepath.Join(filepath.Dir(env.cfg.DataDir), "ratchet.db"))
		if err != nil {
			t.Fatal(err)
		}
		defer db.Close()
		if err := db.QueryRow(`SELECT image_base_url, image_model, image_api_key FROM user_settings WHERE user = 'ryan'`).Scan(&at, &model, &key); err != nil {
			t.Fatal(err)
		}
		return at, model, key
	}
	newKey := stubs.key("new", stubs.one)
	const kept, replaced, none = "kept", "replaced", "none"
	for _, tc := range []struct {
		body           string
		code           int
		at, model, key string
	}{
		{`{}`, http.StatusOK, stubs.one, "old", kept},
		{`{"image_model":"m"}`, http.StatusOK, stubs.one, "m", kept},
		{`{"image_model":""}`, http.StatusOK, stubs.one, "", kept},
		{`{"image_base_url":"` + stubs.one + `/x"}`, http.StatusOK, stubs.one + "/x", "old", kept},
		{`{"image_base_url":"` + stubs.two + `"}`, http.StatusBadRequest, stubs.one, "old", kept},
		{`{"image_base_url":""}`, http.StatusBadRequest, stubs.one, "old", kept},
		{`{"image_api_key":"` + newKey + `"}`, http.StatusOK, stubs.one, "old", replaced},
		{`{"image_api_key":""}`, http.StatusOK, stubs.one, "old", none},
		{`{"clear_api_key":true}`, http.StatusOK, stubs.one, "old", none},
		{`{"clear_api_key":true,"image_base_url":"` + stubs.two + `"}`, http.StatusOK, stubs.two, "", none},
	} {
		inDatabase(t, env, `DELETE FROM user_settings`)
		inDatabase(t, env, `INSERT INTO user_settings (user, image_base_url, image_model, image_api_key) VALUES ('ryan', ?, 'old', ?)`, stubs.one, stubs.key("own", stubs.one))
		if n, _, err := env.st.SealStoredSecrets(t.Context()); n != 1 || err != nil {
			t.Fatal(n, err)
		}
		inDatabase(t, env, `UPDATE user_settings SET image_api_key = replace(image_api_key, substr(image_api_key, 12, 8), 'AAAAAAAA')`)
		_, _, sealed := row()
		clear(stubs.got)

		rec := env.put(imageSettingsPath, tc.body)
		if rec.Code != tc.code {
			t.Errorf("%s: %d %s, want %d", tc.body, rec.Code, rec.Body, tc.code)
		}
		at, model, key := row()
		if at != tc.at || model != tc.model {
			t.Errorf("%s: saved %q, %q, want %q, %q", tc.body, at, model, tc.at, tc.model)
		}
		us, err := env.st.GetUserSettings(t.Context(), "ryan")
		if err != nil {
			t.Fatal(err)
		}
		state := map[bool]string{true: kept, false: "changed"}[key == sealed && us.ImageAPIKeyUnreadable && us.ImageAPIKey == ""]
		if !us.ImageAPIKeyUnreadable {
			state = map[string]string{"": none, newKey: replaced}[us.ImageAPIKey]
		}
		if state != tc.key {
			t.Errorf("%s: the key is %s, want %s", tc.body, state, tc.key)
		}
		shown := env.do(t, http.MethodGet, imageSettingsPath, "").Body.String()
		if strings.Contains(shown, "cannot be read") != (tc.key == kept) || strings.Contains(shown, `"has_api_key":true`) != (tc.key != none) {
			t.Errorf("%s: shown %s", tc.body, shown)
		}
		if all := rec.Body.String() + shown; strings.Contains(all, "secret-") || strings.Contains(all, secrets.Prefix) {
			t.Errorf("%s: the answer shows a secret: %s", tc.body, all)
		}
		for got := range stubs.got {
			if tc.key == kept || !strings.HasSuffix(got, " ") {
				t.Errorf("%s: sent %q", tc.body, got)
			}
		}
	}
}

// TestSavesShowNoStoredSecret: neither the events nor the answers of saves have a secret,
// plain or as it is stored.
func TestSavesShowNoStoredSecret(t *testing.T) {
	env := newStaleEnv(t)
	stubs := newImageStubs(t)
	pod, err := env.st.CreatePod(t.Context(), model.Pod{Slug: "p", CreatedBy: "ryan"})
	if err != nil {
		t.Fatal(err)
	}
	bot, err := env.st.CreateBot(t.Context(), model.Bot{PodID: pod.ID, Name: "b"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := env.st.CreateWebhook(t.Context(), model.Webhook{ID: "hook", Slug: "hook", PodID: bot.PodID, TargetBotID: bot.ID, SecretMode: "bearer", SecretValue: "secret-hook-of-the-pod", Enabled: true}); err != nil {
		t.Fatal(err)
	}
	if _, err := env.st.CreatePushDevice(t.Context(), model.PushDevice{ID: "phone", User: "ryan", Label: "phone", Endpoint: "https://push.example/secret-endpoint", P256DH: "secret-p256dh", AuthSecret: "secret-auth", DeviceSecretHash: "secret-hash", Status: model.PushDeviceStatusActive}); err != nil {
		t.Fatal(err)
	}
	seen, old := map[string]bool{}, len(env.hub.events())
	for _, r := range [][3]string{
		{http.MethodPut, imageSettingsPath, `{"image_base_url":"` + stubs.home + `","image_api_key":"` + stubs.key("own", stubs.home) + `","image_model":"m"}`},
		{http.MethodPut, imageSettingsPath, `{"image_model":"n"}`},
		{http.MethodGet, imageSettingsPath, ""},
		{http.MethodPut, "/api/webhooks/hook", `{"enabled":false}`},
		{http.MethodPut, "/api/webhooks/hook", `{"secret_value":"secret-other-of-the-pod"}`},
		{http.MethodGet, "/api/pods/" + bot.PodID + "/webhooks", ""},
		{http.MethodGet, "/api/push/devices", ""},
		{http.MethodPut, "/api/bots/" + bot.ID, `{"description":"d"}`},
		{http.MethodPut, "/api/pods/" + bot.PodID, `{"description":"d"}`},
		{http.MethodPut, "/api/pods/" + bot.PodID + "/bash-approval-policy", `{"mode":"all"}`},
	} {
		rec := env.do(t, r[0], r[1], r[2])
		texts := []string{rec.Body.String()}
		if rec.Code != http.StatusOK {
			t.Errorf("%v: %d %s", r, rec.Code, rec.Body)
		}
		for _, ev := range env.hub.events()[old:] {
			old++
			seen[ev.Type] = true
			b, err := json.Marshal(ev)
			if err != nil {
				t.Fatal(err)
			}
			texts = append(texts, string(b))
		}
		for _, text := range texts {
			if strings.Contains(text, "secret-") || strings.Contains(text, secrets.Prefix) {
				t.Errorf("%v shows a secret: %s", r, text)
			}
		}
	}
	if !seen["bot_updated"] || !seen["pod_updated"] {
		t.Errorf("events: %v", seen)
	}
}
