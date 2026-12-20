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

func TestCaramelConfigAndTTSEnabled(t *testing.T) {
	for _, k := range []string{
		"RATCHET_TTS_BASE_URL", "RATCHET_PHONON_BASE_URL",
		"RATCHET_CARAMEL_BASE_URL", "RATCHET_CARAMEL_API_KEY", "RATCHET_CARAMEL_API_KEY_FILE",
		"RATCHET_CARAMEL_TONE", "RATCHET_CARAMEL_GAIN", "RATCHET_CARAMEL_STEPS", "RATCHET_CARAMEL_STREAM",
		"RATCHET_LLM_BASE_URL", "RATCHET_LLM_API_KEY",
	} {
		t.Setenv(k, "")
	}

	// Defaults when neither Phonon nor Caramel is configured.
	cfg := config.FromEnv()
	if cfg.CaramelBaseURL != "" {
		t.Fatalf("expected empty CaramelBaseURL, got %q", cfg.CaramelBaseURL)
	}
	if cfg.CaramelAPIKey != "" {
		t.Fatalf("expected empty CaramelAPIKey, got %q", cfg.CaramelAPIKey)
	}
	if cfg.CaramelTone != "normal" {
		t.Fatalf("expected CaramelTone=normal, got %q", cfg.CaramelTone)
	}
	if !cfg.CaramelStream {
		t.Fatal("expected CaramelStream=true by default")
	}
	if cfg.CaramelGain != 2.0 {
		t.Fatalf("expected CaramelGain=2.0 when stream=true, got %v", cfg.CaramelGain)
	}
	if cfg.CaramelSteps != 0 {
		t.Fatalf("expected CaramelSteps=0 by default, got %d", cfg.CaramelSteps)
	}
	if cfg.TTSEnabled() {
		t.Fatal("expected TTSEnabled()=false when neither backend is configured")
	}

	// Stream=false lowers default gain from 2.0 to 1.0.
	t.Setenv("RATCHET_CARAMEL_STREAM", "false")
	cfg = config.FromEnv()
	if cfg.CaramelStream {
		t.Fatal("expected CaramelStream=false")
	}
	if cfg.CaramelGain != 1.0 {
		t.Fatalf("expected CaramelGain=1.0 when stream=false, got %v", cfg.CaramelGain)
	}
	t.Setenv("RATCHET_CARAMEL_STREAM", "")

	// Gain clamping (0.05..8.0).
	for _, tc := range []struct {
		raw  string
		want float64
	}{
		{"0.01", 0.05},
		{"-1", 0.05},
		{"1.75", 1.75},
		{"15.0", 8.0},
	} {
		t.Setenv("RATCHET_CARAMEL_GAIN", tc.raw)
		if got := config.FromEnv().CaramelGain; got != tc.want {
			t.Fatalf("RATCHET_CARAMEL_GAIN=%q -> %v, want %v", tc.raw, got, tc.want)
		}
	}
	t.Setenv("RATCHET_CARAMEL_GAIN", "")

	// Steps clamping (0 = server default, otherwise 2..32).
	for _, tc := range []struct {
		raw  string
		want int
	}{
		{"", 0},
		{"0", 0},
		{"-5", 0},
		{"1", 2},
		{"12", 12},
		{"64", 32},
	} {
		t.Setenv("RATCHET_CARAMEL_STEPS", tc.raw)
		if got := config.FromEnv().CaramelSteps; got != tc.want {
			t.Fatalf("RATCHET_CARAMEL_STEPS=%q -> %d, want %d", tc.raw, got, tc.want)
		}
	}
	t.Setenv("RATCHET_CARAMEL_STEPS", "")

	// Tone normalization and fallback.
	for _, tc := range []struct {
		raw  string
		want string
	}{
		{"", "normal"},
		{"  EXCITED ", "excited"},
		{"thinking", "thinking"},
		{"happy", "happy"},
		{"serious", "serious"},
		{"shout", "shout"},
		{"bogus", "normal"},
	} {
		t.Setenv("RATCHET_CARAMEL_TONE", tc.raw)
		if got := config.FromEnv().CaramelTone; got != tc.want {
			t.Fatalf("RATCHET_CARAMEL_TONE=%q -> %q, want %q", tc.raw, got, tc.want)
		}
	}

	// Caramel MUST NEVER fall back to LLMAPIKey, even if base URLs match.
	t.Setenv("RATCHET_LLM_BASE_URL", "http://10.13.17.12:63983/v1")
	t.Setenv("RATCHET_LLM_API_KEY", "llm-secret-should-not-leak")
	t.Setenv("RATCHET_CARAMEL_BASE_URL", "http://10.13.17.12:63983/v1/")
	cfg = config.FromEnv()
	if cfg.CaramelBaseURL != "http://10.13.17.12:63983/v1" {
		t.Fatalf("unexpected CaramelBaseURL: %q", cfg.CaramelBaseURL)
	}
	if cfg.CaramelAPIKey != "" {
		t.Fatalf("CaramelAPIKey unexpectedly fell back to LLM key: %q", cfg.CaramelAPIKey)
	}
	if !cfg.TTSEnabled() {
		t.Fatal("expected TTSEnabled()=true with Caramel-only")
	}

	// Secret file loading + explicit env precedence.
	keyFile := filepath.Join(t.TempDir(), "caramel.key")
	if err := os.WriteFile(keyFile, []byte("Bearer caramel-file-tok\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("RATCHET_CARAMEL_API_KEY_FILE", keyFile)
	if got := config.FromEnv().CaramelAPIKey; got != "caramel-file-tok" {
		t.Fatalf("expected CaramelAPIKey from file, got %q", got)
	}
	t.Setenv("RATCHET_CARAMEL_API_KEY", "Bearer caramel-env-tok")
	if got := config.FromEnv().CaramelAPIKey; got != "caramel-env-tok" {
		t.Fatalf("expected explicit CaramelAPIKey to win over file, got %q", got)
	}

	// TTSEnabled() across Phonon-only, Caramel-only, both, neither.
	if !(config.Config{TTSBaseURL: "http://phonon:8880/v1"}).TTSEnabled() {
		t.Fatal("expected TTSEnabled()=true for Phonon-only")
	}
	if !(config.Config{CaramelBaseURL: "http://10.13.17.12:63983"}).TTSEnabled() {
		t.Fatal("expected TTSEnabled()=true for Caramel-only")
	}
	if !(config.Config{TTSBaseURL: "http://phonon:8880/v1", CaramelBaseURL: "http://10.13.17.12:63983"}).TTSEnabled() {
		t.Fatal("expected TTSEnabled()=true for both backends")
	}
	if (config.Config{}).TTSEnabled() {
		t.Fatal("expected TTSEnabled()=false for neither backend")
	}

	// EffectiveTTSDefaultVoice() across backends and explicit defaults.
	if got := (config.Config{CaramelBaseURL: "http://10.13.17.12:63983", TTSDefaultVoice: "default"}).EffectiveTTSDefaultVoice(); got != "caramel-2-female" {
		t.Fatalf("Caramel-only EffectiveTTSDefaultVoice() = %q, want caramel-2-female", got)
	}
	if got := (config.Config{TTSBaseURL: "http://phonon:8880/v1", CaramelBaseURL: "http://10.13.17.12:63983", TTSDefaultVoice: "default"}).EffectiveTTSDefaultVoice(); got != "default" {
		t.Fatalf("Both-enabled EffectiveTTSDefaultVoice() = %q, want default", got)
	}
	if got := (config.Config{TTSBaseURL: "http://phonon:8880/v1", CaramelBaseURL: "http://10.13.17.12:63983", TTSDefaultVoice: "caramel-2-male"}).EffectiveTTSDefaultVoice(); got != "caramel-2-male" {
		t.Fatalf("Explicit Caramel EffectiveTTSDefaultVoice() = %q, want caramel-2-male", got)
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

func TestCompactionDefaults(t *testing.T) {
	for _, k := range []string{"RATCHET_DEFAULT_CONTEXT_WINDOW", "RATCHET_COMPACT_HIGH_PCT", "RATCHET_COMPACT_LOW_PCT"} {
		t.Setenv(k, "")
	}
	cfg := config.FromEnv()
	if cfg.DefaultContextTokens != 262144 || cfg.CompactHighPct != 80 || cfg.CompactLowPct != 50 {
		t.Fatalf("defaults = window %d, high %d, low %d; want 262144, 80, 50", cfg.DefaultContextTokens, cfg.CompactHighPct, cfg.CompactLowPct)
	}
	t.Setenv("RATCHET_DEFAULT_CONTEXT_WINDOW", "131072")
	if got := config.FromEnv().DefaultContextTokens; got != 131072 {
		t.Fatalf("override = %d", got)
	}
}
