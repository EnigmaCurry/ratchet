package config

import (
	"strings"
	"testing"
)

func matrixTestConfig() Config {
	return Config{
		PublicURL:           "https://ratchet.example.com",
		MatrixEnabled:       true,
		MatrixHomeserverURL: "https://matrix.example.com",
		MatrixServerName:    "example.com",
		MatrixASToken:       strings.Repeat("a", 64),
		MatrixHSToken:       strings.Repeat("b", 64),
		MatrixPrefix:        "ratchet",
	}
}

func TestMatrixDisabledByDefault(t *testing.T) {
	t.Setenv("RATCHET_MATRIX_ENABLED", "")
	t.Setenv("RATCHET_MATRIX_PREFIX", "")
	cfg := FromEnv()
	if cfg.MatrixEnabled {
		t.Fatal("the Matrix bridge must be off by default")
	}
	if cfg.MatrixPrefix != "ratchet" {
		t.Fatalf("prefix = %q", cfg.MatrixPrefix)
	}
	// Nonsense settings are ignored while it is off.
	cfg.MatrixHomeserverURL, cfg.MatrixPrefix = "nonsense", "BAD PREFIX"
	if err := cfg.Validate(); err != nil {
		t.Fatalf("disabled bridge settings must not be validated: %v", err)
	}
}

func TestValidateChecksMatrixOnlyWhenEnabled(t *testing.T) {
	cfg := matrixTestConfig()
	if err := cfg.Validate(); err != nil {
		t.Fatal(err)
	}
	cfg.MatrixHSToken = ""
	if err := cfg.Validate(); err == nil {
		t.Fatal("an enabled bridge without a token must not start")
	}
}

func TestValidateMatrix(t *testing.T) {
	for name, tc := range map[string]struct {
		mod     func(*Config)
		wantErr string
	}{
		"valid":                  {func(*Config) {}, ""},
		"plain http homeserver":  {func(c *Config) { c.MatrixHomeserverURL = "http://synapse:8008" }, ""},
		"server name with port":  {func(c *Config) { c.MatrixServerName = "example.com:8448" }, ""},
		"explicit callback":      {func(c *Config) { c.PublicURL = ""; c.MatrixAppserviceURL = "https://r.example.com" }, ""},
		"no homeserver":          {func(c *Config) { c.MatrixHomeserverURL = "" }, "RATCHET_MATRIX_HOMESERVER_URL"},
		"homeserver not a URL":   {func(c *Config) { c.MatrixHomeserverURL = "matrix.example.com" }, "RATCHET_MATRIX_HOMESERVER_URL"},
		"URL with credentials":   {func(c *Config) { c.MatrixHomeserverURL = "https://u:hunter2@example.com" }, "must not contain credentials"},
		"no server name":         {func(c *Config) { c.MatrixServerName = "" }, "RATCHET_MATRIX_SERVER_NAME"},
		"server name is a URL":   {func(c *Config) { c.MatrixServerName = "https://example.com" }, "RATCHET_MATRIX_SERVER_NAME"},
		"server name is an MXID": {func(c *Config) { c.MatrixServerName = "@me:example.com" }, "RATCHET_MATRIX_SERVER_NAME"},
		"no as token":            {func(c *Config) { c.MatrixASToken = "" }, "RATCHET_MATRIX_AS_TOKEN"},
		"short hs token":         {func(c *Config) { c.MatrixHSToken = "hunter2" }, "RATCHET_MATRIX_HS_TOKEN"},
		"equal tokens":           {func(c *Config) { c.MatrixHSToken = c.MatrixASToken }, "must be different"},
		"uppercase prefix":       {func(c *Config) { c.MatrixPrefix = "Ratchet" }, "RATCHET_MATRIX_PREFIX"},
		"long prefix":            {func(c *Config) { c.MatrixPrefix = strings.Repeat("a", 33) }, "RATCHET_MATRIX_PREFIX"},
		"no callback URL":        {func(c *Config) { c.PublicURL = "" }, "RATCHET_MATRIX_APPSERVICE_URL"},
	} {
		t.Run(name, func(t *testing.T) {
			cfg := matrixTestConfig()
			tc.mod(&cfg)
			err := cfg.ValidateMatrix()
			if tc.wantErr == "" {
				if err != nil {
					t.Fatalf("unexpected error: %v", err)
				}
				return
			}
			if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
				t.Fatalf("error = %v, want one mentioning %q", err, tc.wantErr)
			}
			if strings.Contains(err.Error(), "hunter2") {
				t.Fatalf("error leaks a secret: %v", err)
			}
		})
	}
}
