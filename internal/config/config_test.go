package config_test

import (
	"crypto/sha256"
	"encoding/hex"
	"os"
	"path/filepath"
	"testing"

	"github.com/EnigmaCurry/ratchet/internal/config"
)

func TestBifrostDefaultsAndTokenLoading(t *testing.T) {
	for _, k := range []string{
		"RATCHET_LLM_BASE_URL", "RATCHET_BIFROST_URL",
		"RATCHET_LLM_API_KEY", "RATCHET_BIFROST_TOKEN", "BIFROST_API_KEY",
		"RATCHET_LLM_API_KEY_FILE", "RATCHET_BIFROST_TOKEN_FILE",
	} {
		t.Setenv(k, "")
	}

	cfg := config.FromEnv()
	if cfg.LLMBaseURL != "http://bifrost:8080/v1" {
		t.Fatalf("expected default bifrost URL, got %q", cfg.LLMBaseURL)
	}
	if cfg.LLMAPIKey != "" {
		t.Fatalf("expected empty token by default, got %q", cfg.LLMAPIKey)
	}

	// Token file with leading "Bearer " prefix is normalized cleanly
	secretFile := filepath.Join(t.TempDir(), "bifrost.token")
	if err := os.WriteFile(secretFile, []byte("Bearer bf-secret-123\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("RATCHET_BIFROST_URL", "https://bifrost.d.rymcg.tech/v1/")
	t.Setenv("RATCHET_BIFROST_TOKEN_FILE", secretFile)

	cfg = config.FromEnv()
	if cfg.LLMBaseURL != "https://bifrost.d.rymcg.tech/v1" {
		t.Fatalf("unexpected bifrost URL: %q", cfg.LLMBaseURL)
	}
	if cfg.LLMAPIKey != "bf-secret-123" {
		t.Fatalf("expected normalized token bf-secret-123, got %q", cfg.LLMAPIKey)
	}
}

func TestDockerContextResolution(t *testing.T) {
	t.Setenv("RATCHET_DOCKER_HOST", "")
	t.Setenv("DOCKER_HOST", "")
	t.Setenv("DOCKER_CONTEXT", "")

	dockerDir := t.TempDir()
	t.Setenv("DOCKER_CONFIG", dockerDir)

	ctxName := "mrfusion-docker-nvidia"
	if err := os.WriteFile(filepath.Join(dockerDir, "config.json"), []byte(`{"currentContext":"`+ctxName+`"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	sum := sha256.Sum256([]byte(ctxName))
	metaDir := filepath.Join(dockerDir, "contexts", "meta", hex.EncodeToString(sum[:]))
	if err := os.MkdirAll(metaDir, 0o755); err != nil {
		t.Fatal(err)
	}
	metaJSON := `{"Name":"mrfusion-docker-nvidia","Endpoints":{"docker":{"Host":"ssh://mrfusion-docker-nvidia"}}}`
	if err := os.WriteFile(filepath.Join(metaDir, "meta.json"), []byte(metaJSON), 0o600); err != nil {
		t.Fatal(err)
	}

	cfg := config.FromEnv()
	if cfg.DockerHost != "ssh://mrfusion-docker-nvidia" {
		t.Fatalf("expected DockerHost from active docker context, got %q", cfg.DockerHost)
	}
}
