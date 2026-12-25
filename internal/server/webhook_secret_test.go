package server_test

import (
	"crypto/aes"
	"crypto/cipher"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/EnigmaCurry/ratchet/internal/auth"
	"github.com/EnigmaCurry/ratchet/internal/model"
	"github.com/EnigmaCurry/ratchet/internal/secrets"
	"github.com/EnigmaCurry/ratchet/internal/server"
)

// hookEnv is a staleEnv with a Pod and a bot to send webhooks to.
func hookEnv(t *testing.T) (env staleEnv, hooks string, bot model.Bot) {
	t.Helper()
	env = newStaleEnv(t)
	pod, err := env.st.CreatePod(t.Context(), model.Pod{Slug: "p", CreatedBy: "ryan"})
	if err != nil {
		t.Fatal(err)
	}
	bot, err = env.st.CreateBot(t.Context(), model.Bot{PodID: pod.ID, Name: "b"})
	if err != nil {
		t.Fatal(err)
	}
	return env, "/api/pods/" + pod.ID + "/webhooks", bot
}

func needsSecret(rec *httptest.ResponseRecorder) bool {
	return rec.Code == http.StatusBadRequest && strings.Contains(rec.Body.String(), "a webhook needs a secret (secret_value)")
}

// blank are the ways to send no secret.
var blank = []string{``, `,"secret_value":null`, `,"secret_value":""`, `,"secret_value":"  "`, `,"secret_value":"\u0000"`}

func TestCreateWebhookNeedsSecret(t *testing.T) {
	env, hooks, bot := hookEnv(t)
	for _, mode := range []string{``, `,"secret_mode":"bearer"`, `,"secret_mode":"hmac_sha256"`, `,"secret_mode":"other"`} {
		for _, secret := range blank {
			for _, enabled := range []string{"true", "false"} {
				body := `{"slug":"h","target_bot_id":"` + bot.ID + `","enabled":` + enabled + mode + secret + `}`
				if rec := env.do(t, http.MethodPost, hooks, body); !needsSecret(rec) {
					t.Errorf("%s: %d %s", body, rec.Code, rec.Body)
				}
			}
		}
	}
	if whs, err := env.st.ListWebhooksByPod(t.Context(), bot.PodID); err != nil || len(whs) != 0 {
		t.Errorf("stored %+v, %v", whs, err)
	}
	if rec := env.do(t, http.MethodPost, hooks, `{"slug":"h","target_bot_id":"`+bot.ID+`","secret_mode":"hmac_sha256","secret_value":"s"}`); rec.Code != http.StatusCreated {
		t.Errorf("with a secret: %d %s", rec.Code, rec.Body)
	}
}

// TestChangeOfWebhookKeepsSecret: a change that names no secret, or a blank one, keeps the
// stored one, also when it changes the mode.
func TestChangeOfWebhookKeepsSecret(t *testing.T) {
	env, _, bot := hookEnv(t)
	wh, err := env.st.CreateWebhook(t.Context(), model.Webhook{Slug: "h", PodID: bot.PodID, TargetBotID: bot.ID, SecretMode: "bearer", SecretValue: "secret-1", Enabled: true})
	if err != nil {
		t.Fatal(err)
	}
	mode := "bearer"
	for _, secret := range blank {
		next := map[string]string{"bearer": "hmac_sha256", "hmac_sha256": "bearer"}[mode]
		rec := env.put("/api/webhooks/"+wh.ID, `{"secret_mode":"`+next+`"`+secret+`}`)
		if strings.Contains(secret, "u0000") { // not blank to JSON, and no secret
			if !needsSecret(rec) {
				t.Errorf("%s: %d %s", secret, rec.Code, rec.Body)
			}
		} else if mode = next; rec.Code != http.StatusOK {
			t.Errorf("%s: %d %s", secret, rec.Code, rec.Body)
		}
		if got, err := env.st.GetWebhook(t.Context(), wh.ID); err != nil || got.SecretValue != "secret-1" || got.SecretMode != mode {
			t.Errorf("%s: stored %+v, %v; want mode %s", secret, got, err, mode)
		}
	}
}

// TestOldWebhookWithoutSecret: one that an older version stored without a secret accepts no
// delivery, and no change but to be disabled, until it gets a secret.
func TestOldWebhookWithoutSecret(t *testing.T) {
	// What a server that sealed an empty secret would have stored.
	sealedEmpty := func(podID, id string) string {
		block, err := aes.NewCipher(make([]byte, 32)) // the key of newStaleEnv
		if err != nil {
			t.Fatal(err)
		}
		gcm, err := cipher.NewGCM(block)
		if err != nil {
			t.Fatal(err)
		}
		nonce := make([]byte, gcm.NonceSize())
		return secrets.Prefix + base64.StdEncoding.EncodeToString(gcm.Seal(nonce, nonce, nil, secrets.StoreAAD("webhooks.secret_value", podID, id)))
	}
	for _, mode := range []string{"bearer", "hmac_sha256"} {
		for _, kind := range []string{"empty", "spaces", "NUL", "sealed empty"} {
			t.Run(mode+" "+kind, func(t *testing.T) {
				env, _, bot := hookEnv(t)
				stored := map[string]string{"empty": "", "spaces": "  ", "NUL": "\x00", "sealed empty": sealedEmpty(bot.PodID, "w")}[kind]
				inDatabase(t, env, `INSERT INTO webhooks (id, slug, pod_id, target_bot_id, secret_mode, secret_value, enabled) VALUES ('w', 'h', ?, ?, ?, ?, 1)`, bot.PodID, bot.ID, mode, stored)
				srv := server.New(server.Deps{Cfg: env.cfg, Store: env.st, Hub: env.hub, Actor: env.fa, Secrets: env.sealer, VerifyWebhook: auth.VerifyWebhook})
				deliver := func(key string) *httptest.ResponseRecorder {
					req := httptest.NewRequest(http.MethodPost, "/api/webhooks/h", strings.NewReader(`{}`))
					mac := hmac.New(sha256.New, []byte(key))
					mac.Write([]byte(`{}`))
					req.Header.Set("X-Hub-Signature-256", "sha256="+hex.EncodeToString(mac.Sum(nil)))
					req.Header.Set("Authorization", "Bearer "+key)
					rec := httptest.NewRecorder()
					srv.ServeHTTP(rec, req)
					return rec
				}
				refused := func(when string) {
					t.Helper()
					for _, key := range []string{"", "  ", "\x00", "guess"} {
						if rec := deliver(key); rec.Code != http.StatusUnauthorized {
							t.Errorf("%s: a delivery with key %q: %d %s", when, key, rec.Code, rec.Body)
						}
					}
				}
				refused("as it was")
				if n, unreadable, err := env.st.SealStoredSecrets(t.Context()); unreadable != 0 || err != nil {
					t.Fatal(n, unreadable, err)
				}
				refused("after the start")

				if whs, _, err := env.st.EnabledWebhooksThatRefuse(t.Context()); err != nil || len(whs) != 1 || whs[0].ID != "w" {
					t.Errorf("without a secret: %+v, %v", whs, err)
				}
				for _, body := range []string{`{"secret_mode":"hmac_sha256"}`, `{"secret_mode":"bearer"}`, `{"secret_mode":"hmac_sha256","secret_value":""}`, `{"enabled":true}`, `{"slug":"i"}`, `{"prompt_template":"x","enabled":false}`, `{"secret_value":"\u0000"}`} {
					if rec := env.put("/api/webhooks/w", body); !needsSecret(rec) {
						t.Errorf("%s: %d %s", body, rec.Code, rec.Body)
					}
				}
				for range 2 {
					if rec := env.put("/api/webhooks/w", `{"slug":"h","enabled":false}`); rec.Code != http.StatusOK {
						t.Errorf("disable: %d %s", rec.Code, rec.Body)
					}
				}
				if whs, _, err := env.st.EnabledWebhooksThatRefuse(t.Context()); err != nil || len(whs) != 0 {
					t.Errorf("when disabled: %+v, %v", whs, err)
				}
				if rec := env.put("/api/webhooks/w", `{"enabled":true}`); !needsSecret(rec) {
					t.Errorf("enable: %d %s", rec.Code, rec.Body)
				}
				if rec := env.put("/api/webhooks/w", `{"enabled":true,"secret_value":"good"}`); rec.Code != http.StatusOK {
					t.Errorf("a secret: %d %s", rec.Code, rec.Body)
				}
				refused("with a secret")
				if rec := deliver("good"); rec.Code != http.StatusAccepted {
					t.Errorf("a delivery with the secret: %d %s", rec.Code, rec.Body)
				}
			})
		}
	}
}

// TestWebhookWithUnreadableSecret: one whose secret does not open is not one without: its
// deliveries are refused as the server's fault, and its other settings can be changed.
func TestWebhookWithUnreadableSecret(t *testing.T) {
	env, _, bot := hookEnv(t)
	wh, err := env.st.CreateWebhook(t.Context(), model.Webhook{Slug: "h", PodID: bot.PodID, TargetBotID: bot.ID, SecretMode: "bearer", SecretValue: "secret-1", Enabled: true})
	if err != nil {
		t.Fatal(err)
	}
	inDatabase(t, env, `UPDATE webhooks SET secret_value = replace(secret_value, substr(secret_value, 12, 8), 'AAAAAAAA')`)
	if rec := env.put("/api/webhooks/"+wh.ID, `{"secret_mode":"hmac_sha256"}`); rec.Code != http.StatusOK {
		t.Errorf("change of the mode: %d %s", rec.Code, rec.Body)
	}
	if rec := env.do(t, http.MethodPost, "/api/webhooks/h", `{}`); rec.Code != http.StatusInternalServerError {
		t.Errorf("a delivery: %d %s", rec.Code, rec.Body)
	}
	if whs, _, err := env.st.EnabledWebhooksThatRefuse(t.Context()); err != nil || len(whs) != 0 {
		t.Errorf("without a secret: %+v, %v", whs, err)
	}
}

// TestWebhookModeMustBeKnown: a mode that no delivery is checked in is refused, and a webhook
// that has one can be changed otherwise, disabled, and given a mode that there is.
func TestWebhookModeMustBeKnown(t *testing.T) {
	env, hooks, bot := hookEnv(t)
	unknown := func(rec *httptest.ResponseRecorder) bool {
		return rec.Code == http.StatusBadRequest && strings.Contains(rec.Body.String(), "unknown secret_mode: it is bearer or hmac_sha256")
	}
	wh, err := env.st.CreateWebhook(t.Context(), model.Webhook{Slug: "h", PodID: bot.PodID, TargetBotID: bot.ID, SecretMode: "bearer", SecretValue: "secret-1", Enabled: true})
	if err != nil {
		t.Fatal(err)
	}
	for _, mode := range []string{"other", "HMAC_SHA256", "bearer "} {
		if rec := env.do(t, http.MethodPost, hooks, `{"slug":"i","target_bot_id":"`+bot.ID+`","secret_value":"s","secret_mode":"`+mode+`"}`); !unknown(rec) {
			t.Errorf("create %q: %d %s", mode, rec.Code, rec.Body)
		}
		if rec := env.put("/api/webhooks/"+wh.ID, `{"slug":"i","secret_mode":"`+mode+`"}`); !unknown(rec) {
			t.Errorf("change to %q: %d %s", mode, rec.Code, rec.Body)
		}
	}
	if got, err := env.st.GetWebhook(t.Context(), wh.ID); err != nil || got.Slug != "h" || got.SecretMode != "bearer" {
		t.Errorf("stored %+v, %v", got, err)
	}
	inDatabase(t, env, `UPDATE webhooks SET secret_mode = 'other'`)
	if _, whs, err := env.st.EnabledWebhooksThatRefuse(t.Context()); err != nil || len(whs) != 1 {
		t.Errorf("of an unknown mode: %+v, %v", whs, err)
	}
	for _, body := range []string{`{"slug":"i","secret_mode":"other"}`, `{"enabled":false}`, `{"enabled":true,"secret_mode":"hmac_sha256"}`} {
		if rec := env.put("/api/webhooks/"+wh.ID, body); rec.Code != http.StatusOK {
			t.Errorf("%s: %d %s", body, rec.Code, rec.Body)
		}
	}
}

// TestWebhookChangesAreTold: the windows that show the webhooks of a Pod are told to read them
// again, without anything of the webhook.
func TestWebhookChangesAreTold(t *testing.T) {
	env, hooks, bot := hookEnv(t)
	told := func(want int) {
		t.Helper()
		var got []model.SSEEvent
		for _, ev := range env.hub.events() {
			if ev.Type == "webhooks_changed" {
				got = append(got, ev)
			}
		}
		if len(got) != want {
			t.Fatalf("%d events, want %d", len(got), want)
		}
		if raw, err := json.Marshal(got[want-1]); err != nil || got[want-1].PodID != bot.PodID || strings.Contains(string(raw), "slug") || strings.Contains(string(raw), "secret") {
			t.Errorf("%s, %v", raw, err)
		}
	}
	rec := env.do(t, http.MethodPost, hooks, `{"slug":"slug-1","target_bot_id":"`+bot.ID+`","secret_value":"secret-1"}`)
	told(1)
	var wh model.Webhook
	if err := json.Unmarshal(rec.Body.Bytes(), &wh); err != nil {
		t.Fatal(err)
	}
	path := "/api/webhooks/" + wh.ID
	env.put(path, `{"prompt_template":"x"}`)
	told(2)
	env.put(path, `{"secret_mode":"other"}`)
	told(2)
	if rec := env.do(t, http.MethodDelete, path, ""); rec.Code != http.StatusNoContent {
		t.Errorf("%d %s", rec.Code, rec.Body)
	}
	told(3)
}
