package main

import (
	"crypto/sha256"
	"os"
	"strings"
	"testing"

	"github.com/EnigmaCurry/ratchet/internal/model"
	"github.com/EnigmaCurry/ratchet/internal/secrets"
	"github.com/EnigmaCurry/ratchet/internal/store"
)

func TestDoctorWebhookSecrets(t *testing.T) {
	cfg := fidoConfig(t)
	cfg.SecretsKeyFile = cfg.DataDir + "/secrets.key"
	check := func(status string, parts ...string) {
		t.Helper()
		got, detail := doctorStatus(t, cfg, webhookSecretsCheck)
		t.Log(got, detail)
		for _, part := range parts {
			if got != status || !strings.Contains(detail, part) {
				t.Errorf("%s %q; want %s %q", got, detail, status, part)
			}
		}
		if strings.Contains(detail, "SECRET") || strings.Contains(detail, `"good"`) || strings.Contains(detail, `"off"`) || strings.Contains(detail, `"gone"`) {
			t.Errorf("%q", detail)
		}
	}
	check("INFO", "no database yet")

	st, err := store.Open(cfg.DBPath)
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	if _, err := st.CreatePod(t.Context(), model.Pod{ID: "p", Slug: "p"}); err != nil {
		t.Fatal(err)
	}
	if _, err := st.CreateBot(t.Context(), model.Bot{ID: "b", PodID: "p", Name: "b"}); err != nil {
		t.Fatal(err)
	}
	const insert = `INSERT INTO webhooks (id, slug, pod_id, target_bot_id, secret_mode, secret_value, prompt_template, enabled) VALUES `
	execDB(t, cfg.DBPath, insert+`('w1', 'good', 'p', 'b', 'bearer', 'SECRET', 'SECRET', 1), ('w2', 'off', 'p', 'b', 'bearer', '', '', 0), ('w3', 'gone', 'deleted', 'b', 'bearer', '', '', 1)`)
	check("PASS", "every enabled webhook has a secret")
	if _, err := os.Stat(cfg.SecretsKeyFile); err == nil {
		t.Error("doctor made a key file")
	}

	execDB(t, cfg.DBPath, insert+`('w4', 'one', 'p', 'b', 'hmac_sha256', '', 'SECRET', 1), ('w5', 'two', 'p', 'b', 'bearer', ' ', '', 1)`)
	warns := []string{"2 webhooks without a secret", `"one" (id w4, Pod p), "two" (id w5, Pod p)`, "every delivery is refused", "docs/setup.md"}
	check("WARN", warns...)
	st.SetSealer(secrets.NewFileSealer(cfg.SecretsKeyFile))
	if n, _, err := st.SealStoredSecrets(t.Context()); n != 2 || err != nil {
		t.Fatal(n, err)
	}
	sum := func() [32]byte {
		raw, err := os.ReadFile(cfg.DBPath)
		if err != nil {
			t.Fatal(err)
		}
		return sha256.Sum256(raw)
	}
	before := sum()
	check("WARN", warns...)
	if sum() != before {
		t.Error("doctor changed the database")
	}

	many := make([]model.Webhook, 25)
	if got := webhooksWithoutSecret(many); !strings.Contains(got, "25 webhooks") || !strings.Contains(got, "and 5 more") {
		t.Error(got)
	}
}
