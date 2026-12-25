package model

import (
	"errors"
	"fmt"
	"strings"
	"unicode"
	"unicode/utf8"
)

// ErrWebhookNeedsSecret refuses to store a webhook without a secret.
var ErrWebhookNeedsSecret = errors.New("a webhook needs a secret (secret_value): without one, anyone who knows its address could use it")

// ErrWebhookSecretMode refuses to store a webhook with a mode that nothing checks.
var ErrWebhookSecretMode = errors.New("unknown secret_mode: it is bearer or hmac_sha256")

// KnownWebhookSecretMode reports whether deliveries can be checked in this mode
// (auth.VerifyWebhook).
func KnownWebhookSecretMode(mode string) bool {
	return mode == "bearer" || mode == "hmac_sha256"
}

// NoWebhookSecret reports whether secret protects nothing: it is empty, or only of spaces
// and NUL characters. An HMAC key of up to 64 NULs is the same as an empty one. One of
// spaces is not, but it is as good as none: it is the first that anyone would try, and in
// mode bearer no request can send it.
func NoWebhookSecret(secret string) bool {
	return strings.TrimFunc(secret, func(r rune) bool { return r == 0 || unicode.IsSpace(r) }) == ""
}

// MinWebhookSecret is how many characters a new secret needs.
const MinWebhookSecret = 16

// ErrWebhookSecretShort refuses to store a new secret that ShortWebhookSecret finds short.
var ErrWebhookSecretShort = fmt.Errorf("the secret of a webhook (secret_value) needs at least %d characters; spaces and invisible characters at its ends do not count", MinWebhookSecret)

// ShortWebhookSecret reports whether secret has fewer than MinWebhookSecret characters
// (code points, not bytes) from its first visible one to its last. One of invisible
// characters alone has none. An older version stored such secrets, which still work.
func ShortWebhookSecret(secret string) bool {
	return utf8.RuneCountInString(strings.TrimFunc(secret, invisible)) < MinWebhookSecret
}

// invisible is for spaces, control and format characters, and others that show nothing.
func invisible(r rune) bool {
	return unicode.IsSpace(r) || r == '\u2800' || // an empty braille pattern
		unicode.In(r, unicode.Z, unicode.Cc, unicode.Cf, unicode.Other_Default_Ignorable_Code_Point, unicode.Variation_Selector)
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
