package config

import "testing"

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
