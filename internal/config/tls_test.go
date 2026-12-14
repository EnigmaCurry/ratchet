package config

import (
	"os"
	"path/filepath"
	"testing"
)

func TestLoadEnvFile(t *testing.T) {
	dir := t.TempDir()
	p := filepath.Join(dir, "ratchet.env")
	content := `
# Comment line
export RATCHET_TLS_TEST_A=hello
RATCHET_TLS_TEST_B="quoted value with spaces"
RATCHET_TLS_TEST_C='single quoted'
RATCHET_TLS_TEST_PRESET=from_file
`
	if err := os.WriteFile(p, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("RATCHET_TLS_TEST_PRESET", "from_env")
	// Clear target keys after test.
	for _, k := range []string{"RATCHET_TLS_TEST_A", "RATCHET_TLS_TEST_B", "RATCHET_TLS_TEST_C"} {
		os.Unsetenv(k)
		k := k
		t.Cleanup(func() { os.Unsetenv(k) })
	}

	if err := LoadEnvFile(p); err != nil {
		t.Fatalf("LoadEnvFile: %v", err)
	}
	if got := os.Getenv("RATCHET_TLS_TEST_A"); got != "hello" {
		t.Fatalf("A = %q, want hello", got)
	}
	if got := os.Getenv("RATCHET_TLS_TEST_B"); got != "quoted value with spaces" {
		t.Fatalf("B = %q, want quoted value with spaces", got)
	}
	if got := os.Getenv("RATCHET_TLS_TEST_C"); got != "single quoted" {
		t.Fatalf("C = %q, want single quoted", got)
	}
	if got := os.Getenv("RATCHET_TLS_TEST_PRESET"); got != "from_env" {
		t.Fatalf("PRESET = %q, want from_env (process env must win)", got)
	}
}

func TestConfigTLSModesAndDerivation(t *testing.T) {
	// acme-dns with only RATCHET_TLS_DOMAIN derives EffectiveOrigin, EffectiveRPID,
	// EffectiveListenAddr (:443), and empty HTTPListenAddr (no port 80 needed).
	cfg := Config{
		AuthMode:  "fido",
		TLSMode:   "acme-dns",
		TLSDomain: "ratchet.example.com",
	}
	if err := cfg.Validate(); err != nil {
		t.Fatalf("Validate acme-dns: %v", err)
	}
	if got := cfg.EffectiveOrigin(); got != "https://ratchet.example.com" {
		t.Fatalf("EffectiveOrigin = %q", got)
	}
	if got := cfg.EffectiveRPID(); got != "ratchet.example.com" {
		t.Fatalf("EffectiveRPID = %q", got)
	}
	if got := cfg.EffectiveListenAddr(); got != ":443" {
		t.Fatalf("EffectiveListenAddr = %q, want :443", got)
	}
	if got := cfg.EffectiveHTTPListenAddr(); got != "" {
		t.Fatalf("EffectiveHTTPListenAddr = %q, want empty for acme-dns", got)
	}

	// Non-443 explicit listen port propagates into derived origin.
	cfgPort := Config{
		AuthMode:           "fido",
		TLSMode:            "acme-dns",
		TLSDomain:          "ratchet.example.com",
		ListenAddr:         ":8443",
		ListenAddrExplicit: true,
	}
	if got := cfgPort.EffectiveOrigin(); got != "https://ratchet.example.com:8443" {
		t.Fatalf("EffectiveOrigin non-443 = %q", got)
	}

	// acme HTTP-01 defaults HTTPListenAddr to :80.
	cfgACME := Config{TLSMode: "acme", TLSDomain: "ratchet.example.com"}
	if err := cfgACME.Validate(); err != nil {
		t.Fatalf("Validate acme: %v", err)
	}
	if got := cfgACME.EffectiveHTTPListenAddr(); got != ":80" {
		t.Fatalf("acme EffectiveHTTPListenAddr = %q, want :80", got)
	}

	// acme-alpn (TLS-ALPN-01) requires domain and leaves HTTPListenAddr empty (no port 80).
	cfgALPN := Config{AuthMode: "fido", TLSMode: "acme-alpn", TLSDomain: "ratchet.example.com", ProxyProtocolTrustedCIDRs: []string{"127.0.0.1", "172.16.0.0/12"}}
	if err := cfgALPN.Validate(); err != nil {
		t.Fatalf("Validate acme-alpn: %v", err)
	}
	if got := cfgALPN.EffectiveHTTPListenAddr(); got != "" {
		t.Fatalf("acme-alpn EffectiveHTTPListenAddr = %q, want empty", got)
	}

	// Reject plain-HTTP TLSMode="off", http:// PublicURL, missing domain, localhost, IP, or bad PROXY Protocol CIDR.
	for _, bad := range []Config{
		{TLSMode: "off"},
		{PublicURL: "http://localhost:8080"},
		{TLSMode: "acme-dns"},
		{TLSMode: "acme-alpn"},
		{TLSMode: "acme", TLSDomain: "localhost"},
		{TLSMode: "acme-dns", TLSDomain: "192.0.2.10"},
		{TLSMode: "files"},
		{TLSMode: "files", TLSCertFile: "/tmp/cert.pem"},
		{TLSMode: "bogus"},
		{ListenAddr: "127.0.0.1:8443", ProxyProtocolTrustedCIDRs: []string{"not-a-cidr"}},
	} {
		if err := bad.Validate(); err == nil {
			t.Fatalf("expected error for invalid config %+v", bad)
		}
	}
}
