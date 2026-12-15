package config

import (
	"strings"
	"testing"
)

func TestNormalizePreviewDomain(t *testing.T) {
	for raw, want := range map[string]string{
		"":                              "",
		"  ":                            "",
		"Ratchet-Preview.Example.com":   "ratchet-preview.example.com",
		"*.ratchet-preview.example.com": "ratchet-preview.example.com",
		".ratchet-preview.example.com.": "ratchet-preview.example.com",
		"preview.example.com:8443":      "preview.example.com",
		"preview.localhost":             "preview.localhost",
		"localhost":                     "",
		"127.0.0.1":                     "",
		"https://preview.example.com":   "",
		"preview.example.com/path":      "",
	} {
		if got := normalizePreviewDomain(raw); got != want {
			t.Errorf("normalizePreviewDomain(%q) = %q, want %q", raw, got, want)
		}
	}
	if (Config{}).PreviewEnabled() {
		t.Error("PreviewEnabled() with no domain = true, want false")
	}
	if !(Config{PreviewDomain: "preview.example.com"}).PreviewEnabled() {
		t.Error("PreviewEnabled() with a domain = false, want true")
	}
}

func TestValidatePreview(t *testing.T) {
	base := Config{TLSMode: "acme-dns", TLSDomain: "ratchet.example.com", PublicURL: "https://ratchet.example.com"}
	with := func(mod func(*Config)) Config {
		c := base
		mod(&c)
		return c
	}
	for name, tc := range map[string]struct {
		cfg     Config
		wantErr string
	}{
		"off":             {base, ""},
		"sibling":         {with(func(c *Config) { c.PreviewDomain = "ratchet-preview.example.com" }), ""},
		"separate domain": {with(func(c *Config) { c.PreviewDomain = "ratchet-preview.net" }), ""},
		"under the app":   {with(func(c *Config) { c.PreviewDomain = "preview.ratchet.example.com" }), ""},
		"files mode": {with(func(c *Config) {
			c.PreviewDomain = "p.example.com"
			c.TLSMode = "files"
			c.TLSCertFile, c.TLSKeyFile = "c", "k"
		}), ""},
		"selfsigned mode":  {with(func(c *Config) { c.PreviewDomain = "p.example.com"; c.TLSMode = "selfsigned" }), ""},
		"acme-alpn":        {with(func(c *Config) { c.PreviewDomain = "p.example.com"; c.TLSMode = "acme-alpn" }), "acme-alpn cannot issue"},
		"same as the app":  {with(func(c *Config) { c.PreviewDomain = "ratchet.example.com" }), "must not be, or contain"},
		"contains the app": {with(func(c *Config) { c.PreviewDomain = "example.com" }), "must not be, or contain"},
		"contains the origin": {with(func(c *Config) {
			c.PreviewDomain = "apps.example.net"
			c.WebAuthnOrigin = "https://ratchet.apps.example.net"
		}), "must not be, or contain"},
	} {
		err := tc.cfg.Validate()
		switch {
		case tc.wantErr == "" && err != nil:
			t.Errorf("%s: unexpected error: %v", name, err)
		case tc.wantErr != "" && (err == nil || !strings.Contains(err.Error(), tc.wantErr)):
			t.Errorf("%s: err = %v, want one containing %q", name, err, tc.wantErr)
		}
	}
	if got := (Config{PreviewDomain: "p.example.com"}).PreviewWildcard(); got != "*.p.example.com" {
		t.Errorf("PreviewWildcard = %q", got)
	}
	if got := (Config{}).PreviewWildcard(); got != "" {
		t.Errorf("PreviewWildcard with Preview off = %q, want empty", got)
	}
}
