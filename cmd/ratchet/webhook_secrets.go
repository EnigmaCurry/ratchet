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

// webhookWarnings says which webhooks need a secret, a longer one, or a mode that there is,
// and what to do.
func webhookWarnings(faults store.WebhookFaults) (warnings []string) {
	const refused = "so every delivery is refused"
	if len(faults.NoSecret) > 0 {
		warnings = append(warnings, oneLine(fmt.Sprintf("%s without a secret, %s: %s. Set a secret, or delete and create it again (see \"Webhooks without a secret\" in docs/setup.md)",
			plural(len(faults.NoSecret), "webhook"), refused, webhookNames(faults.NoSecret, false))))
	}
	if len(faults.UnknownMode) > 0 {
		warnings = append(warnings, oneLine(fmt.Sprintf("%s with an unknown secret_mode, %s: %s. Choose bearer or hmac_sha256 (see \"Webhooks with an unknown mode\" in docs/setup.md)",
			plural(len(faults.UnknownMode), "webhook"), refused, webhookNames(faults.UnknownMode, true))))
	}
	if len(faults.ShortSecret) > 0 {
		warnings = append(warnings, oneLine(fmt.Sprintf("%s with a short secret (under %d characters), which still works but is easier to guess: %s. Set a longer one there and at the sender (see \"Webhooks with a short secret\" in docs/setup.md)",
			plural(len(faults.ShortSecret), "webhook"), model.MinWebhookSecret, webhookNames(faults.ShortSecret, false))))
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

// webhookSecretDoctorChecks looks for enabled webhooks that an older version stored without a
// secret, with a short one or with an unknown mode. It opens the database to read, and changes nothing.
func webhookSecretDoctorChecks(ctx context.Context, cfg config.Config) []doctorCheck {
	line := func(status, detail string) []doctorCheck {
		return []doctorCheck{{webhookSecretsCheck, status, oneLine(detail)}}
	}
	const skipped = "check of the webhooks' secrets skipped: "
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
	faults, err := st.WebhookFaults(ctx)
	if err != nil {
		return line("INFO", skipped+err.Error())
	}
	var checks []doctorCheck
	for _, warning := range webhookWarnings(faults) {
		checks = append(checks, line("WARN", warning)...)
	}
	unread := ""
	if n := faults.Unreadable; n > 0 {
		unread = plural(n, "webhook secret") + " could not be read"
	}
	if checks == nil && unread != "" {
		return line("PASS", fmt.Sprintf("every enabled webhook has a known mode and, if its secret can be read, one of at least %d characters; %s", model.MinWebhookSecret, unread))
	}
	if checks == nil {
		return line("PASS", fmt.Sprintf("every enabled webhook has a secret of at least %d characters and a known mode", model.MinWebhookSecret))
	}
	if unread != "" {
		checks = append(line("INFO", unread+", so not judged"), checks...)
	}
	return checks
}
