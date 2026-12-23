package podman_test

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

const oldEnvHeader = "# Ratchet production configuration (rootless Podman Quadlet).\n"

// TestInstallWritesLiteralEnvValues (#176): podman's --env-file takes
// everything after "=" literally, so install.sh writes values as they are, with
// no quotes or escapes of its own.
func TestInstallWritesLiteralEnvValues(t *testing.T) {
	got, _, out, err := runInstall(t, strings.Join([]string{
		"RATCHET_TRAEFIK_HOST=ratchet.example.com",
		"RATCHET_TLS_MODE=files",
		"RATCHET_TLS_CERT_FILE='/data/my tls/full chain.pem'",
		"RATCHET_TLS_KEY_FILE='/data/tls/key#1.pem'",
		`RATCHET_SEARXNG_AUTH_HEADER='Basic a"b\c $HOME ` + "`id`" + `'`,
		`RATCHET_CARAMEL_TONE="it's calm"`,
		"RATCHET_LLM_API_KEY='legacy key'",
		"RATCHET_ENABLE_TRANSCRIBE=cpu",
		"COHERE_ASR_MODEL='my model'",
	}, "\n")+"\n")
	if err != nil {
		t.Fatalf("%v\n%s", err, out)
	}
	lines := set(strings.Split(got, "\n"))
	for _, want := range []string{
		"RATCHET_AUTH_MODE=fido",
		"RATCHET_TLS_MODE=files",
		"RATCHET_TLS_CERT_FILE=/data/my tls/full chain.pem",
		"RATCHET_TLS_KEY_FILE=/data/tls/key#1.pem",
		`RATCHET_SEARXNG_AUTH_HEADER=Basic a"b\c $HOME ` + "`id`",
		"RATCHET_CARAMEL_TONE=it's calm",
		"RATCHET_LLM_API_KEY=legacy key",
		"COHERE_ASR_MODEL=my model",
		"COHERE_ASR_API_KEY=",
	} {
		if !lines[want] {
			t.Errorf("ratchet.env has no line %q", want)
		}
	}
	if t.Failed() {
		t.Log(got)
	}
}

// TestInstallRefusesLineBreaks (#176): a value with a line break cannot be
// written; install.sh names the setting, keeps the old ratchet.env and starts
// nothing.
func TestInstallRefusesLineBreaks(t *testing.T) {
	for name, tc := range map[string]struct {
		args []string
		key  string
	}{
		"newline": {[]string{"--acme-email", "me@example.com\nRATCHET_DEV_USER=x"}, "RATCHET_ACME_EMAIL"},
		"cr":      {[]string{"--acme-email", "me@example.com\rx"}, "RATCHET_ACME_EMAIL"},
		"mode":    {[]string{"--auth-mode", "proxy\nRATCHET_DEV_USER=x"}, "RATCHET_AUTH_MODE"},
	} {
		t.Run(name, func(t *testing.T) {
			dir := t.TempDir()
			writeRatchetEnv(t, dir, "OLD=1\n")
			got, stubLog, out, err := runInstallIn(t, dir, "", append([]string{"--domain", "ratchet.example.com"}, tc.args...)...)
			if err == nil || !strings.Contains(out, "error: "+tc.key+" contains a line break") {
				t.Fatalf("not refused: %v\n%s", err, out)
			}
			if got != "OLD=1\n" {
				t.Errorf("ratchet.env changed: %q", got)
			}
			if strings.Contains(stubLog, "restart") {
				t.Errorf("restarted services: %s", stubLog)
			}
		})
	}
}

// TestInstallKeepsLegacyValuesFromEitherFormat (#176): legacy LLM settings that
// exist only in ratchet.env survive a reinstall, read as an older install.sh
// wrote them (quoted) or as this one does (literally), however often it runs.
func TestInstallKeepsLegacyValuesFromEitherFormat(t *testing.T) {
	dir := t.TempDir()
	writeRatchetEnv(t, dir, oldEnvHeader+`RATCHET_LLM_API_KEY="a \"b\" \\c"`+"\nRATCHET_BIFROST_TOKEN=plain\n")
	for i := 1; i <= 3; i++ {
		got, _, out, err := runInstallIn(t, dir, "", "--domain", "ratchet.example.com")
		if err != nil {
			t.Fatalf("run %d: %v\n%s", i, err, out)
		}
		for _, want := range []string{"\n" + `RATCHET_LLM_API_KEY=a "b" \c` + "\n", "\nRATCHET_BIFROST_TOKEN=plain\n"} {
			if !strings.Contains(got, want) {
				t.Fatalf("run %d: ratchet.env has no line %q:\n%s", i, want, got)
			}
		}
		if i == 2 { // A literal value that looks quoted keeps its quotes.
			writeRatchetEnv(t, dir, strings.Replace(got, "=plain\n", `="quoted"`+"\n", 1))
			got, _, out, err = runInstallIn(t, dir, "", "--domain", "ratchet.example.com")
			if err != nil || !strings.Contains(got, "\n"+`RATCHET_BIFROST_TOKEN="quoted"`+"\n") {
				t.Fatalf("literal quotes lost: %v\n%s\n%s", err, out, got)
			}
			writeRatchetEnv(t, dir, strings.Replace(got, `="quoted"`, "=plain", 1))
		}
	}
}

func writeRatchetEnv(t *testing.T, dir, content string) {
	t.Helper()
	p := filepath.Join(dir, "home/.config/ratchet/ratchet.env")
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(p, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
}
