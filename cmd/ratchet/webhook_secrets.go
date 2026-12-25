package main

import (
	"context"
	"errors"
	"fmt"
	"os"
	"strings"

	"github.com/EnigmaCurry/ratchet/internal/config"
	"github.com/EnigmaCurry/ratchet/internal/model"
	"github.com/EnigmaCurry/ratchet/internal/secrets"
	"github.com/EnigmaCurry/ratchet/internal/store"
)

const webhookSecretsCheck = "webhook-secrets"

// webhookWarnings says which webhooks need a secret, or a mode that there is, and what to do.
func webhookWarnings(noSecret, unknownMode []model.Webhook) (warnings []string) {
	const refused = "so every delivery is refused"
	if len(noSecret) > 0 {
		warnings = append(warnings, oneLine(fmt.Sprintf("%s without a secret, %s: %s. Set a secret, or delete and create it again (see \"Webhooks without a secret\" in docs/setup.md)",
			plural(len(noSecret), "webhook"), refused, webhookNames(noSecret, false))))
	}
	if len(unknownMode) > 0 {
		warnings = append(warnings, oneLine(fmt.Sprintf("%s with an unknown secret_mode, %s: %s. Choose bearer or hmac_sha256 (see \"Webhooks with an unknown mode\" in docs/setup.md)",
			plural(len(unknownMode), "webhook"), refused, webhookNames(unknownMode, true))))
	}
	return warnings
}

func webhookNames(hooks []model.Webhook, modes bool) string {
	const most = 20
	var names []string
	for _, wh := range hooks[:min(len(hooks), most)] {
		mode := ""
		if modes {
			mode = fmt.Sprintf(", mode %.40q", wh.SecretMode)
		}
		names = append(names, fmt.Sprintf("%q (id %s, Pod %s%s)", wh.Slug, wh.ID, wh.PodID, mode))
	}
	if len(hooks) > most {
		names = append(names, fmt.Sprintf("and %d more", len(hooks)-most))
	}
	return strings.Join(names, ", ")
}

// webhookSecretDoctorChecks looks for enabled webhooks that refuse every delivery, as an older
// version stored them without a secret or with an unknown mode. It opens the database to read, and changes nothing.
func webhookSecretDoctorChecks(ctx context.Context, cfg config.Config) []doctorCheck {
	line := func(status, detail string) []doctorCheck {
		return []doctorCheck{{webhookSecretsCheck, status, oneLine(detail)}}
	}
	const skipped = "check for webhooks that refuse every delivery skipped: "
	st, err := store.OpenReadOnly(cfg.DBPath)
	if errors.Is(err, os.ErrNotExist) {
		return line("INFO", skipped+"no database yet")
	} else if err != nil {
		return line("INFO", skipped+err.Error())
	}
	defer st.Close()
	st.SetSealer(secrets.NewFileSealer(cfg.SecretsKeyFile)) // reading makes no key file
	ctx, cancel := context.WithTimeout(ctx, orphanRowsTimeout)
	defer cancel()
	noSecret, unknownMode, err := st.EnabledWebhooksThatRefuse(ctx)
	if err != nil {
		return line("INFO", skipped+err.Error())
	}
	var checks []doctorCheck
	for _, warning := range webhookWarnings(noSecret, unknownMode) {
		checks = append(checks, line("WARN", warning)...)
	}
	if checks == nil {
		return line("PASS", "every enabled webhook has a secret and a known mode")
	}
	return checks
}
