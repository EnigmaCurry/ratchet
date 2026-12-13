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

func TestLLMVisionModelConfig(t *testing.T) {
	t.Setenv("RATCHET_LLM_VISION_MODEL", "Qwen2.5-VL-7B-Instruct")
	cfg := config.FromEnv()
	if cfg.LLMVisionModel != "Qwen2.5-VL-7B-Instruct" {
		t.Fatalf("LLMVisionModel = %q", cfg.LLMVisionModel)
	}
	t.Setenv("RATCHET_LLM_VISION_MODEL", "")
	cfg = config.FromEnv()
	if cfg.LLMVisionModel != "" {
		t.Fatalf("expected empty LLMVisionModel by default, got %q", cfg.LLMVisionModel)
	}
}

func TestSTTConfigDefaultsAndBifrostTokenFallback(t *testing.T) {
	t.Setenv("RATCHET_STT_BASE_URL", "")
	t.Setenv("RATCHET_TRANSCRIBE_URL", "")
	t.Setenv("RATCHET_STT_API_KEY", "")
	t.Setenv("RATCHET_STT_MODEL", "")
	t.Setenv("RATCHET_STT_TRANSCRIPT_MODE", "")

	cfg := config.FromEnv()
	if cfg.STTBaseURL != "" {
		t.Fatalf("expected empty STTBaseURL by default, got %q", cfg.STTBaseURL)
	}
	if cfg.STTModel != "CohereLabs/cohere-transcribe-2.0" {
		t.Fatalf("unexpected default STTModel: %q", cfg.STTModel)
	}
	if cfg.STTTranscriptMode != "clean" {
		t.Fatalf("expected clean transcript mode, got %q", cfg.STTTranscriptMode)
	}

	// Sharing the Bifrost URL automatically reuses LLMAPIKey when STTAPIKey is unset.
	t.Setenv("RATCHET_LLM_BASE_URL", "https://llm.mrfusion-nvidia.rymcg.tech/v1")
	t.Setenv("RATCHET_LLM_API_KEY", "bf-tok")
	t.Setenv("RATCHET_STT_BASE_URL", "https://llm.mrfusion-nvidia.rymcg.tech/v1/")
	t.Setenv("RATCHET_STT_TRANSCRIPT_MODE", "verbatim")

	cfg = config.FromEnv()
	if cfg.STTBaseURL != "https://llm.mrfusion-nvidia.rymcg.tech/v1" {
		t.Fatalf("unexpected STTBaseURL: %q", cfg.STTBaseURL)
	}
	if cfg.STTAPIKey != "bf-tok" {
		t.Fatalf("expected STTAPIKey fallback to LLMAPIKey, got %q", cfg.STTAPIKey)
	}
	if cfg.STTTranscriptMode != "verbatim" {
		t.Fatalf("expected verbatim transcript mode, got %q", cfg.STTTranscriptMode)
	}
}

func TestTTSConfigDefaultsAndBifrostTokenFallback(t *testing.T) {
	for _, k := range []string{
		"RATCHET_TTS_BASE_URL", "RATCHET_PHONON_BASE_URL",
		"RATCHET_TTS_API_KEY", "RATCHET_PHONON_API_KEY",
		"RATCHET_TTS_API_KEY_FILE", "RATCHET_PHONON_API_KEY_FILE",
		"RATCHET_TTS_DEFAULT_VOICE",
		"RATCHET_LLM_BASE_URL", "RATCHET_LLM_API_KEY",
	} {
		t.Setenv(k, "")
	}

	cfg := config.FromEnv()
	if cfg.TTSBaseURL != "" {
		t.Fatalf("expected empty TTSBaseURL by default, got %q", cfg.TTSBaseURL)
	}
	if cfg.TTSDefaultVoice != "default" {
		t.Fatalf("expected default TTSDefaultVoice, got %q", cfg.TTSDefaultVoice)
	}

	// PHONON fallback env var is honored when RATCHET_TTS_BASE_URL is unset.
	t.Setenv("RATCHET_PHONON_BASE_URL", "http://phonon:8880/v1/")
	t.Setenv("RATCHET_TTS_DEFAULT_VOICE", "Harper")
	cfg = config.FromEnv()
	if cfg.TTSBaseURL != "http://phonon:8880/v1" {
		t.Fatalf("unexpected TTSBaseURL: %q", cfg.TTSBaseURL)
	}
	if cfg.TTSDefaultVoice != "Harper" {
		t.Fatalf("unexpected TTSDefaultVoice: %q", cfg.TTSDefaultVoice)
	}

	// Sharing the Bifrost URL automatically reuses LLMAPIKey when TTSAPIKey is unset.
	t.Setenv("RATCHET_TTS_BASE_URL", "https://llm.mrfusion-nvidia.rymcg.tech/v1/")
	t.Setenv("RATCHET_LLM_BASE_URL", "https://llm.mrfusion-nvidia.rymcg.tech/v1")
	t.Setenv("RATCHET_LLM_API_KEY", "bf-tok")
	cfg = config.FromEnv()
	if cfg.TTSAPIKey != "bf-tok" {
		t.Fatalf("expected TTSAPIKey fallback to LLMAPIKey, got %q", cfg.TTSAPIKey)
	}

	// An explicit TTS key wins over the LLM fallback.
	t.Setenv("RATCHET_TTS_API_KEY", "tts-tok")
	cfg = config.FromEnv()
	if cfg.TTSAPIKey != "tts-tok" {
		t.Fatalf("expected explicit TTSAPIKey, got %q", cfg.TTSAPIKey)
	}
}

func TestAndroidPushConfig(t *testing.T) {
	t.Setenv("RATCHET_ANDROID_PACKAGE", "")
	t.Setenv("RATCHET_ANDROID_SHA256_CERT_FINGERPRINTS", "")
	t.Setenv("RATCHET_PUSH_ALLOW_PRIVATE_URLS", "")

	cfg := config.FromEnv()
	if cfg.AndroidPackage != "tech.rymcg.ratchet" {
		t.Fatalf("expected default AndroidPackage, got %q", cfg.AndroidPackage)
	}
	if len(cfg.AndroidSHA256CertFingerprints) != 0 {
		t.Fatalf("expected empty fingerprints by default, got %v", cfg.AndroidSHA256CertFingerprints)
	}
	if cfg.PushAllowPrivateURLs {
		t.Fatal("expected PushAllowPrivateURLs=false by default")
	}

	t.Setenv("RATCHET_ANDROID_PACKAGE", "com.example.app")
	t.Setenv("RATCHET_ANDROID_SHA256_CERT_FINGERPRINTS", "AA:BB:CC:DD, EE:FF:00:11 , ,GG:HH:II:JJ")
	t.Setenv("RATCHET_PUSH_ALLOW_PRIVATE_URLS", "true")
	cfg = config.FromEnv()
	if cfg.AndroidPackage != "com.example.app" {
		t.Fatalf("unexpected AndroidPackage %q", cfg.AndroidPackage)
	}
	want := []string{"AA:BB:CC:DD", "EE:FF:00:11", "GG:HH:II:JJ"}
	if len(cfg.AndroidSHA256CertFingerprints) != len(want) {
		t.Fatalf("fingerprints = %v, want %v", cfg.AndroidSHA256CertFingerprints, want)
	}
	for i := range want {
		if cfg.AndroidSHA256CertFingerprints[i] != want[i] {
			t.Fatalf("fingerprints[%d] = %q, want %q", i, cfg.AndroidSHA256CertFingerprints[i], want[i])
		}
	}
	if !cfg.PushAllowPrivateURLs {
		t.Fatal("expected PushAllowPrivateURLs=true")
	}
}
