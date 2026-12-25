package server_test

import (
	"crypto/hmac"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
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
		if _, err := env.st.CreateWebhook(t.Context(), model.Webhook{ID: mode, Slug: mode, PodID: pod.ID, TargetBotID: bot.ID, SecretMode: mode, SecretValue: "s", Enabled: true}); err != nil {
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
	wh, err := env.st.CreateWebhook(t.Context(), model.Webhook{Slug: "one", PodID: pod.ID, TargetBotID: bot.ID, SecretMode: "bearer", SecretValue: "secret-old"})
	if err != nil {
		t.Fatal(err)
	}
	env.st.SetSealer(nil)
	hooks := "/api/pods/" + pod.ID + "/webhooks"
	for _, c := range []struct {
		method, path, body string
		want               int
	}{
		{http.MethodPost, hooks, `{"slug":"two","target_bot_id":"` + bot.ID + `","secret_value":"secret-new"}`, http.StatusInternalServerError},
		{http.MethodPut, "/api/webhooks/" + wh.ID, `{"secret_value":"secret-new"}`, http.StatusInternalServerError},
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
	if hooks, err := env.st.ListWebhooksByPod(t.Context(), pod.ID); err != nil || len(hooks) != 1 || hooks[0].SecretValue != "secret-old" || !hooks[0].Enabled {
		t.Errorf("%+v, %v", hooks, err)
	}
}
