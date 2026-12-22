package config

import (
	"fmt"
	"net/url"
	"regexp"
	"strings"
)

// DefaultMatrixPrefix is the appservice ID and namespace prefix used unless
// RATCHET_MATRIX_PREFIX says otherwise.
const DefaultMatrixPrefix = "ratchet"

// minMatrixTokenLen rejects hand-typed appservice tokens. The homeserver
// token is all that authenticates inbound Matrix events.
const minMatrixTokenLen = 32

var (
	// The prefix is short enough that it can never look like another
	// instance's "<prefix>_<bot UUID>" ghost user.
	matrixPrefixRe     = regexp.MustCompile(`^[a-z0-9][a-z0-9._-]{0,31}$`)
	matrixServerNameRe = regexp.MustCompile(`^([a-z0-9.-]+|\[[0-9a-f:.]+\])(:[0-9]{1,5})?$`)
	matrixTokenRe      = regexp.MustCompile(`^[A-Za-z0-9._~+/=-]+$`)
)

// EffectiveMatrixAppserviceURL is the base URL the homeserver uses to reach
// Ratchet: RATCHET_MATRIX_APPSERVICE_URL, or else Ratchet's own origin.
func (c Config) EffectiveMatrixAppserviceURL() string {
	if c.MatrixAppserviceURL != "" {
		return c.MatrixAppserviceURL
	}
	return c.EffectiveOrigin()
}

// ValidateMatrix checks the Matrix bridge settings whether or not the bridge
// is enabled, so a registration file can be generated before switching it on.
// Errors never include a token.
func (c Config) ValidateMatrix() error {
	if err := validateMatrixURL("RATCHET_MATRIX_HOMESERVER_URL", c.MatrixHomeserverURL); err != nil {
		return err
	}
	if c.MatrixServerName == "" {
		return fmt.Errorf("config: the Matrix bridge requires RATCHET_MATRIX_SERVER_NAME (the part after \":\" in your Matrix user ID)")
	}
	if !matrixServerNameRe.MatchString(c.MatrixServerName) {
		return fmt.Errorf("config: invalid RATCHET_MATRIX_SERVER_NAME %q (want a name such as example.com, not a URL or user ID)", c.MatrixServerName)
	}
	if !matrixPrefixRe.MatchString(c.MatrixPrefix) {
		return fmt.Errorf("config: invalid RATCHET_MATRIX_PREFIX %q (1-32 characters of a-z, 0-9, '.', '_' or '-', starting with a letter or digit)", c.MatrixPrefix)
	}
	for _, t := range []struct{ name, value string }{
		{"RATCHET_MATRIX_AS_TOKEN", c.MatrixASToken},
		{"RATCHET_MATRIX_HS_TOKEN", c.MatrixHSToken},
	} {
		if t.value == "" {
			return fmt.Errorf("config: the Matrix bridge requires %s (generate one with `openssl rand -hex 32`)", t.name)
		}
		if len(t.value) < minMatrixTokenLen || !matrixTokenRe.MatchString(t.value) {
			return fmt.Errorf("config: %s must be at least %d characters of A-Z, a-z, 0-9 or ._~+/=- (generate one with `openssl rand -hex 32`)", t.name, minMatrixTokenLen)
		}
	}
	if c.MatrixASToken == c.MatrixHSToken {
		return fmt.Errorf("config: RATCHET_MATRIX_AS_TOKEN and RATCHET_MATRIX_HS_TOKEN must be different")
	}
	return validateMatrixURL("RATCHET_MATRIX_APPSERVICE_URL", c.EffectiveMatrixAppserviceURL())
}

func validateMatrixURL(name, raw string) error {
	if strings.TrimSpace(raw) == "" {
		return fmt.Errorf("config: the Matrix bridge requires %s", name)
	}
	u, err := url.Parse(raw)
	// The URL is not echoed: it could carry credentials.
	if err != nil || u.Host == "" || (u.Scheme != "https" && u.Scheme != "http") {
		return fmt.Errorf("config: %s must be an absolute http:// or https:// URL", name)
	}
	if u.User != nil || u.RawQuery != "" || u.Fragment != "" {
		return fmt.Errorf("config: %s must not contain credentials, a query or a fragment", name)
	}
	return nil
}
