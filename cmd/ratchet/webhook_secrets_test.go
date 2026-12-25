package main

import (
	"crypto/sha256"
	"encoding/base64"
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
	execDB(t, cfg.DBPath, insert+`('w1', 'good', 'p', 'b', 'bearer', 'SECRET-long-enough', 'SECRET', 1), ('w2', 'off', 'p', 'b', 'bearer', '', '', 0), ('w3', 'gone', 'deleted', 'b', 'bearer', '', '', 1)`)
	check("PASS", "every enabled webhook has a secret of at least 16 characters and a known mode")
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
	got := webhookWarnings(store.WebhookFaults{NoSecret: many, UnknownMode: many, ShortSecret: many})
	if len(got) != 3 {
		t.Fatal(got)
	}
	for _, warning := range got {
		if !strings.Contains(warning, "25 webhooks") || !strings.Contains(warning, "and 5 more") {
			t.Error(warning)
		}
	}

	execDB(t, cfg.DBPath, `DELETE FROM webhooks WHERE id IN ('w4', 'w5')`)
	execDB(t, cfg.DBPath, insert+`('w6', 'odd', 'p', 'b', 'HMAC', 'SECRET-long-enough', '', 1), ('w7', 'later', 'p', 'b', 'x', 'SECRET-long-enough', '', 0)`)
	check("WARN", "1 webhook with an unknown secret_mode", `"odd" (id w6, Pod p, mode "HMAC")`, "every delivery is refused", "docs/setup.md")

	unreadable := secrets.Prefix + base64.StdEncoding.EncodeToString(make([]byte, 64)) // by no key
	if !secrets.IsSealed(unreadable) {
		t.Fatal("does not count as sealed")
	}
	// Of 15 characters is short, one that cannot be read or that is disabled is not judged.
	execDB(t, cfg.DBPath, `DELETE FROM webhooks WHERE id = 'w6'`)
	execDB(t, cfg.DBPath, insert+`('w8', 'brief', 'p', 'b', 'bearer', 'SECRET-15-chars', '', 1), ('w9', 'brief-off', 'p', 'b', 'bearer', 'SECRET', '', 0), ('wa', 'just', 'p', 'b', 'bearer', 'SECRET-16-charss', '', 1), ('wb', 'sealed', 'p', 'b', 'bearer', '`+unreadable+`', '', 1)`)
	check("WARN", "1 webhook with a short secret (under 16 characters)", `: "brief" (id w8, Pod p). `, "still works", "docs/setup.md")
	if all := webhookSecretDoctorChecks(t.Context(), cfg); len(all) != 2 || all[0].Status != "INFO" || !strings.HasPrefix(all[0].Detail, "1 webhook secret could not be read") {
		t.Errorf("%+v", all)
	}
	execDB(t, cfg.DBPath, `DELETE FROM webhooks WHERE id = 'w8'`)
	check("PASS", "if its secret can be read, one of at least 16 characters; 1 webhook secret could not be read")
	execDB(t, cfg.DBPath, insert+`('wc', 'sealed2', 'p', 'b', 'bearer', '`+unreadable+`', '', 1), ('wd', 'sealed-off', 'p', 'b', 'bearer', '`+unreadable+`', '', 0)`)
	check("PASS", "2 webhook secrets could not be read")
}
