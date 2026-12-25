package model

import (
	"errors"
	"strings"
	"unicode"
)

// ErrWebhookNeedsSecret refuses to store a webhook without a secret.
var ErrWebhookNeedsSecret = errors.New("a webhook needs a secret (secret_value): without one, anyone who knows its address could use it")

// NoWebhookSecret reports whether secret protects nothing: it is empty, or only of spaces
// and NUL characters, as an HMAC key of those is the same as an empty one.
func NoWebhookSecret(secret string) bool {
	return strings.TrimFunc(secret, func(r rune) bool { return r == 0 || unicode.IsSpace(r) }) == ""
}

// WebhookChange names the settings of a webhook that a request changes, like PodChange
// those of a Pod: by a pointer to each new value; nil leaves what is stored.
type WebhookChange struct {
	Slug           *string
	TargetBotID    *string
	SecretMode     *string
	SecretValue    *string
	PromptTemplate *string
	Enabled        *bool
}
