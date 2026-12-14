package config_test

import (
	"strings"
	"testing"

	"github.com/EnigmaCurry/ratchet/internal/config"
)

func TestEffectiveAuthMode(t *testing.T) {
	cases := []struct {
		in   string
		want string
	}{
		{"", "fido"},
		{"proxy", "proxy"},
		{"fido", "fido"},
		{"dev", "dev"},
		{"FIDO", "fido"},
		{" PROXY ", "proxy"},
		{" Dev ", "dev"},
	}
	for _, tc := range cases {
		c := config.Config{AuthMode: tc.in}
		if got := c.EffectiveAuthMode(); got != tc.want {
			t.Errorf("EffectiveAuthMode(%q) = %q, want %q", tc.in, got, tc.want)
		}
	}
}

func TestTrustProxyHeaders(t *testing.T) {
	empty := config.Config{AuthMode: ""}
	if empty.TrustProxyHeaders() {
		t.Fatal("empty auth mode (default fido) must not trust proxy headers")
	}
	proxy := config.Config{AuthMode: "proxy"}
	if !proxy.TrustProxyHeaders() {
		t.Fatal("proxy mode should trust proxy headers")
	}
	fido := config.Config{AuthMode: "fido"}
	if fido.TrustProxyHeaders() {
		t.Fatal("fido mode must not trust proxy headers")
	}
	dev := config.Config{AuthMode: "dev"}
	if dev.TrustProxyHeaders() {
		t.Fatal("dev mode must not trust proxy headers")
	}
}

func TestEffectiveOriginAndRPID(t *testing.T) {
	c := config.Config{PublicURL: "https://ratchet.example.com/"}
	if got := c.EffectiveOrigin(); got != "https://ratchet.example.com" {
		t.Fatalf("EffectiveOrigin = %q", got)
	}
	if got := c.EffectiveRPID(); got != "ratchet.example.com" {
		t.Fatalf("EffectiveRPID = %q", got)
	}

	// Explicit WebAuthnOrigin wins over PublicURL.
	c = config.Config{PublicURL: "https://ratchet.example.com", WebAuthnOrigin: "https://alt.example.com"}
	if got := c.EffectiveOrigin(); got != "https://alt.example.com" {
		t.Fatalf("EffectiveOrigin = %q", got)
	}

	// Explicit RP ID wins over origin hostname.
	c = config.Config{PublicURL: "https://ratchet.example.com", WebAuthnRPID: "auth.example.com"}
	if got := c.EffectiveRPID(); got != "auth.example.com" {
		t.Fatalf("EffectiveRPID = %q", got)
	}

	// Invalid/missing origin -> empty.
	empty := config.Config{}
	if got := empty.EffectiveOrigin(); got != "" {
		t.Fatalf("EffectiveOrigin (empty) = %q", got)
	}
	if got := empty.EffectiveRPID(); got != "" {
		t.Fatalf("EffectiveRPID (empty) = %q", got)
	}
}

func TestSecureCookies(t *testing.T) {
	// Default (unset TLSMode -> selfsigned HTTPS) always uses secure cookies.
	def := config.Config{ListenAddr: "127.0.0.1:8443"}
	if !def.SecureCookies() {
		t.Fatal("default selfsigned TLS mode should always use secure cookies")
	}
	https := config.Config{PublicURL: "https://ratchet.example.com"}
	if !https.SecureCookies() {
		t.Fatal("https origin should use secure cookies")
	}
	// Plain HTTP on loopback requires explicit TLSMode="off".
	localhost := config.Config{TLSMode: "off", PublicURL: "http://localhost:8080"}
	if localhost.SecureCookies() {
		t.Fatal("http localhost origin (TLSMode=off) should not use secure cookies")
	}
	loopback127 := config.Config{TLSMode: "off", PublicURL: "http://127.0.0.1:8080"}
	if loopback127.SecureCookies() {
		t.Fatal("http 127.0.0.1 origin (TLSMode=off) should not use secure cookies")
	}
	ipv6 := config.Config{TLSMode: "off", PublicURL: "http://[::1]:8080"}
	if ipv6.SecureCookies() {
		t.Fatal("http [::1] origin (TLSMode=off) should not use secure cookies")
	}
	// Empty origin with explicit TLSMode=off: loopback listen addr -> insecure.
	loopback := config.Config{TLSMode: "off", ListenAddr: "127.0.0.1:8080"}
	if loopback.SecureCookies() {
		t.Fatal("loopback listen addr with TLSMode=off should not use secure cookies")
	}
	// Empty origin: non-loopback listen addr -> secure.
	nonLoopback := config.Config{ListenAddr: ":443"}
	if !nonLoopback.SecureCookies() {
		t.Fatal("non-loopback listen addr with empty origin should use secure cookies")
	}
}

func TestValidate(t *testing.T) {
	t.Run("unknown auth mode", func(t *testing.T) {
		err := config.Config{AuthMode: "bogus"}.Validate()
		if err == nil || !strings.Contains(err.Error(), "RATCHET_AUTH_MODE") {
			t.Fatalf("expected unknown auth mode error, got %v", err)
		}
	})
	t.Run("fido rejects dev user", func(t *testing.T) {
		err := config.Config{AuthMode: "fido", DevUser: "bob", PublicURL: "https://x.example.com"}.Validate()
		if err == nil || !strings.Contains(err.Error(), "RATCHET_DEV_USER") {
			t.Fatalf("expected dev-user rejection, got %v", err)
		}
	})
	t.Run("fido without origin on non-loopback", func(t *testing.T) {
		err := config.Config{AuthMode: "fido", ListenAddr: ":443"}.Validate()
		if err == nil || !strings.Contains(err.Error(), "RATCHET_PUBLIC_URL") {
			t.Fatalf("expected origin pinning requirement, got %v", err)
		}
	})
	t.Run("fido on loopback without origin is fine", func(t *testing.T) {
		err := config.Config{AuthMode: "fido", ListenAddr: "127.0.0.1:8080"}.Validate()
		if err != nil {
			t.Fatalf("loopback fido should validate, got %v", err)
		}
	})
	t.Run("dev requires dev user", func(t *testing.T) {
		err := config.Config{AuthMode: "dev"}.Validate()
		if err == nil || !strings.Contains(err.Error(), "RATCHET_DEV_USER") {
			t.Fatalf("expected dev user requirement, got %v", err)
		}
	})
	t.Run("public url path rejected", func(t *testing.T) {
		err := config.Config{AuthMode: "fido", PublicURL: "https://x.example.com/path"}.Validate()
		if err == nil || !strings.Contains(err.Error(), "path") {
			t.Fatalf("expected path rejection, got %v", err)
		}
	})
	t.Run("public url http non-loopback rejected", func(t *testing.T) {
		err := config.Config{PublicURL: "http://x.example.com"}.Validate()
		if err == nil || !strings.Contains(err.Error(), "https") {
			t.Fatalf("expected http rejection, got %v", err)
		}
	})
	t.Run("valid fido", func(t *testing.T) {
		err := config.Config{AuthMode: "fido", PublicURL: "https://x.example.com"}.Validate()
		if err != nil {
			t.Fatalf("valid fido should pass, got %v", err)
		}
	})
}

func TestFromEnvAuthFields(t *testing.T) {
	t.Setenv("RATCHET_AUTH_MODE", " FIDO ")
	t.Setenv("RATCHET_PUBLIC_URL", "https://ratchet.example.com/")
	t.Setenv("RATCHET_OWNER_USER", "ryan")
	t.Setenv("RATCHET_SESSION_TTL_SECONDS", "3600")
	cfg := config.FromEnv()
	if cfg.AuthMode != "fido" {
		t.Fatalf("AuthMode = %q", cfg.AuthMode)
	}
	if cfg.PublicURL != "https://ratchet.example.com" {
		t.Fatalf("PublicURL = %q", cfg.PublicURL)
	}
	if cfg.OwnerUser != "ryan" {
		t.Fatalf("OwnerUser = %q", cfg.OwnerUser)
	}
	if cfg.SessionTTLS != 3600 {
		t.Fatalf("SessionTTLS = %d", cfg.SessionTTLS)
	}

	// Session TTL floor is 300.
	t.Setenv("RATCHET_SESSION_TTL_SECONDS", "60")
	cfg = config.FromEnv()
	if cfg.SessionTTLS < 300 {
		t.Fatalf("SessionTTLS should be floored to 300, got %d", cfg.SessionTTLS)
	}
}
