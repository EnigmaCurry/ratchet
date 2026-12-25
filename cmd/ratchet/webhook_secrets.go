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

// webhooksWithoutSecret says which webhooks need a secret, and what to do.
func webhooksWithoutSecret(hooks []model.Webhook) string {
	const most = 20
	var names []string
	for _, wh := range hooks[:min(len(hooks), most)] {
		names = append(names, fmt.Sprintf("%q (id %s, Pod %s)", wh.Slug, wh.ID, wh.PodID))
	}
	if len(hooks) > most {
		names = append(names, fmt.Sprintf("and %d more", len(hooks)-most))
	}
	return oneLine(fmt.Sprintf("%s without a secret, so every delivery is refused: %s. Set a secret, or delete and create it again (see \"Webhooks without a secret\" in docs/setup.md)",
		plural(len(hooks), "webhook"), strings.Join(names, ", ")))
}

// webhookSecretDoctorChecks looks for enabled webhooks that an older version stored without a
// secret. It opens the database to read, and changes nothing.
func webhookSecretDoctorChecks(ctx context.Context, cfg config.Config) []doctorCheck {
	line := func(status, detail string) []doctorCheck {
		return []doctorCheck{{webhookSecretsCheck, status, oneLine(detail)}}
	}
	const skipped = "check for webhooks without a secret skipped: "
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
	hooks, err := st.EnabledWebhooksWithoutSecret(ctx)
	if err != nil {
		return line("INFO", skipped+err.Error())
	}
	if len(hooks) == 0 {
		return line("PASS", "every enabled webhook has a secret")
	}
	return line("WARN", webhooksWithoutSecret(hooks))
}
