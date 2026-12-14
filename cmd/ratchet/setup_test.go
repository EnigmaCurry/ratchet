package main

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/EnigmaCurry/ratchet/internal/config"
)

func TestRenderSystemdUnit(t *testing.T) {
	sys := renderSystemdUnit(false, "/usr/local/bin/ratchet", "/var/lib/ratchet/ratchet.env", "/var/lib/ratchet", "ratchet")
	for _, want := range []string{
		"AmbientCapabilities=CAP_NET_BIND_SERVICE",
		"NoNewPrivileges=true",
		"ProtectSystem=strict",
		"ReadWritePaths=/var/lib/ratchet",
		"EnvironmentFile=/var/lib/ratchet/ratchet.env",
		"ExecStart=/usr/local/bin/ratchet serve",
	} {
		if !strings.Contains(sys, want) {
			t.Fatalf("system unit missing %q:\n%s", want, sys)
		}
	}

	usr := renderSystemdUnit(true, "/home/me/.local/bin/ratchet", "/home/me/.local/share/ratchet/ratchet.env", "/home/me/.local/share/ratchet", "ratchet")
	for _, want := range []string{
		"After=network-online.target podman.socket",
		"loginctl enable-linger",
		"ExecStart=/home/me/.local/bin/ratchet serve",
	} {
		if !strings.Contains(usr, want) {
			t.Fatalf("user unit missing %q:\n%s", want, usr)
		}
	}
}

func TestExecuteInitNonInteractiveACMEDNS(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/register" {
			http.NotFound(w, r)
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{
			"username":   "u-init",
			"password":   "p-init",
			"fulldomain": "xyz-999.auth.acme-dns.io",
			"subdomain":  "xyz-999",
		})
	}))
	defer srv.Close()

	dir := t.TempDir()
	envPath := filepath.Join(dir, "ratchet.env")
	var out bytes.Buffer
	err := executeInit(context.Background(), initOptions{
		EnvFile:       envPath,
		DataDir:       dir,
		Domain:        "ratchet.example.com",
		TLSMode:       "acme-dns",
		ACMEDNSServer: srv.URL,
		AuthMode:      "fido",
		OwnerUser:     "ryan@example.com",
		LLMURL:        "https://api.openai.com/v1",
		LLMModel:      "gpt-4o",
		NonInteract:   true,
		HTTPClient:    srv.Client(),
	}, strings.NewReader(""), &out)
	if err != nil {
		t.Fatalf("executeInit: %v", err)
	}
	st, err := os.Stat(envPath)
	if err != nil {
		t.Fatal(err)
	}
	if st.Mode().Perm() != 0o600 {
		t.Fatalf("env file perm = %04o, want 0600", st.Mode().Perm())
	}
	raw, _ := os.ReadFile(envPath)
	s := string(raw)
	for _, want := range []string{
		"RATCHET_AUTH_MODE=fido",
		"RATCHET_TLS_MODE=acme-dns",
		"RATCHET_TLS_DOMAIN=ratchet.example.com",
		"RATCHET_PUBLIC_URL=https://ratchet.example.com",
	} {
		if !strings.Contains(s, want) {
			t.Fatalf("ratchet.env missing %q:\n%s", want, s)
		}
	}
	if !strings.Contains(out.String(), "_acme-challenge.ratchet.example.com CNAME xyz-999.auth.acme-dns.io.") {
		t.Fatalf("init output missing CNAME hint:\n%s", out.String())
	}
}

func TestRunDoctorChecks(t *testing.T) {
	dir := t.TempDir()
	cfg := config.Config{
		DataDir:   dir,
		DBPath:    filepath.Join(dir, "ratchet.db"),
		AuthMode:  "fido",
		PublicURL: "https://ratchet.example.com",
		TLSMode:   "selfsigned",
	}
	checks := runDoctorChecks(context.Background(), cfg, doctorDeps{FusePath: filepath.Join(dir, "no-fuse")})
	var foundConfig, foundFido bool
	for _, c := range checks {
		if c.Name == "config" && c.Status == "PASS" {
			foundConfig = true
		}
		if c.Name == "fido-auth" && c.Status == "WARN" {
			foundFido = true
		}
	}
	if !foundConfig || !foundFido {
		t.Fatalf("unexpected doctor checks: %+v", checks)
	}
}

func TestFormatBootstrapSetupURL(t *testing.T) {
	cases := []struct {
		name string
		cfg  config.Config
		want string
	}{
		{
			name: "default selfsigned loopback IPv4 rewrites to localhost for WebAuthn",
			cfg:  config.Config{TLSMode: "selfsigned", ListenAddr: "127.0.0.1:8443", ListenAddrExplicit: true},
			want: "https://localhost:8443/login#bootstrap=tok123",
		},
		{
			name: "IPv6 loopback rewrites to localhost",
			cfg:  config.Config{TLSMode: "selfsigned", ListenAddr: "[::1]:8443", ListenAddrExplicit: true},
			want: "https://localhost:8443/login#bootstrap=tok123",
		},
		{
			name: "wildcard port rewrites to localhost",
			cfg:  config.Config{TLSMode: "selfsigned", ListenAddr: ":8443", ListenAddrExplicit: true},
			want: "https://localhost:8443/login#bootstrap=tok123",
		},
		{
			name: "pinned PublicURL takes precedence",
			cfg:  config.Config{TLSMode: "acme-alpn", PublicURL: "https://ratchet.example.com/", ListenAddr: ":8443", ListenAddrExplicit: true},
			want: "https://ratchet.example.com/login#bootstrap=tok123",
		},
	}
	for _, tc := range cases {
		if got := formatBootstrapSetupURL(tc.cfg, "tok123"); got != tc.want {
			t.Errorf("%s: got %q, want %q", tc.name, got, tc.want)
		}
	}
}
