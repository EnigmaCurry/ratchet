package config

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"os"
	"path/filepath"
	"strconv"
	"strings"
)

// Config holds daemon-level settings loaded from environment variables.
type Config struct {
	ListenAddr           string
	DataDir              string
	DBPath               string
	BlobsDir             string
	GlobalSkillsDir      string
	GlobalSkillsHostPath string

	// Auth (oauth2-proxy ForwardAuth via Traefik) & Zero-Knowledge Pod Vault
	AuthUserHeader   string
	DevUser          string
	DefaultAutoLockS int
	WebAuthnRPID     string
	WebAuthnOrigin   string

	// Docker / Sandbox
	DockerHost         string
	SandboxImage       string
	DefaultIdleReapS   int
	ReaperIntervalS    int
	DefaultPodCPUs     float64
	DefaultPodMemoryMB int64
	MaxPodCPUs         float64
	MaxPodMemoryMB     int64

	// LLM (token-authenticated OpenAI-compatible bifrost / llama.cpp)
	LLMBaseURL       string
	LLMAPIKey        string
	LLMDefaultModel  string
	LLMVisionModel   string
	LLMMaxConcurrent int
	LLMMaxTokens     int

	// Speech-to-Text (optional server-side Cohere Transcribe 2.0 / OpenAI-compatible /v1/audio/transcriptions)
	STTBaseURL        string
	STTAPIKey         string
	STTModel          string
	STTLanguage       string
	STTTranscriptMode string

	// Text-to-Speech (optional server-side Gradium Phonon / ptts-openai-server)
	TTSBaseURL      string
	TTSAPIKey       string
	TTSDefaultVoice string

	// Image Generation (optional account-level OpenAI-compatible /v1/images)
	ImageBaseURL string
	ImageAPIKey  string
	ImageModel   string

	// Web Research (optional d.rymcg.tech SearXNG)
	SearXNGURL        string
	SearXNGAuthHeader string
	AllowPrivateFetch bool

	// Actor & Compaction tuning
	MaxBotHops           int
	BlobSpillBytes       int
	CompactHighPct       int
	CompactLowPct        int
	DefaultContextTokens int

	// Android TWA & UnifiedPush
	AndroidPackage                string
	AndroidSHA256CertFingerprints []string
	PushAllowPrivateURLs          bool
}

// FromEnv loads configuration from environment variables with sensible defaults.
func FromEnv() Config {
	dataDir := envStr("RATCHET_DATA_DIR", "/data")
	dockerHost := envStr("RATCHET_DOCKER_HOST", os.Getenv("DOCKER_HOST"))
	if dockerHost == "" {
		dockerHost = resolveDockerContextHost()
	}
	if dockerHost == "" {
		dockerHost = "unix:///var/run/docker.sock"
	}

	maxConc := envInt("RATCHET_LLM_MAX_CONCURRENT", envInt("LLM_MAX_CONCURRENT", 1))
	if maxConc < 1 {
		maxConc = 1
	}

	maxHops := envInt("RATCHET_MAX_BOT_HOPS", envInt("MAX_BOT_HOPS", 12))
	if maxHops < 1 {
		maxHops = 12
	}

	llmBaseURL := envStr("RATCHET_LLM_BASE_URL", envStr("RATCHET_BIFROST_URL", "http://bifrost:8080/v1"))
	llmAPIKey := loadTokenEnv(
		[]string{"RATCHET_LLM_API_KEY", "RATCHET_BIFROST_TOKEN", "BIFROST_API_KEY"},
		[]string{"RATCHET_LLM_API_KEY_FILE", "RATCHET_BIFROST_TOKEN_FILE"},
	)

	sttBaseURL := strings.TrimRight(envStr("RATCHET_STT_BASE_URL", os.Getenv("RATCHET_TRANSCRIBE_URL")), "/")
	sttAPIKey := loadTokenEnv(
		[]string{"RATCHET_STT_API_KEY", "RATCHET_TRANSCRIBE_API_KEY"},
		[]string{"RATCHET_STT_API_KEY_FILE", "RATCHET_TRANSCRIBE_API_KEY_FILE"},
	)
	if sttAPIKey == "" && sttBaseURL != "" && sttBaseURL == strings.TrimRight(llmBaseURL, "/") {
		sttAPIKey = llmAPIKey
	}
	sttMode := strings.ToLower(envStr("RATCHET_STT_TRANSCRIPT_MODE", "clean"))
	if sttMode != "verbatim" {
		sttMode = "clean"
	}

	ttsBaseURL := strings.TrimRight(envStr("RATCHET_TTS_BASE_URL", os.Getenv("RATCHET_PHONON_BASE_URL")), "/")
	ttsAPIKey := loadTokenEnv(
		[]string{"RATCHET_TTS_API_KEY", "RATCHET_PHONON_API_KEY"},
		[]string{"RATCHET_TTS_API_KEY_FILE", "RATCHET_PHONON_API_KEY_FILE"},
	)
	if ttsAPIKey == "" && ttsBaseURL != "" && strings.EqualFold(ttsBaseURL, strings.TrimRight(llmBaseURL, "/")) {
		ttsAPIKey = llmAPIKey
	}
	ttsDefaultVoice := strings.TrimSpace(envStr("RATCHET_TTS_DEFAULT_VOICE", "default"))

	imageBaseURL := strings.TrimRight(strings.TrimSpace(os.Getenv("RATCHET_IMAGE_BASE_URL")), "/")
	imageAPIKey := loadTokenEnv(
		[]string{"RATCHET_IMAGE_API_KEY"},
		[]string{"RATCHET_IMAGE_API_KEY_FILE"},
	)
	imageModel := strings.TrimSpace(os.Getenv("RATCHET_IMAGE_MODEL"))

	autoLockS := envInt("RATCHET_POD_AUTO_LOCK_SECONDS", 12*3600)
	if autoLockS < 60 {
		autoLockS = 12 * 3600
	}

	return Config{
		ListenAddr:           envStr("RATCHET_LISTEN_ADDR", ":8080"),
		DataDir:              dataDir,
		DBPath:               envStr("RATCHET_DB_PATH", filepath.Join(dataDir, "ratchet.db")),
		BlobsDir:             filepath.Join(dataDir, "blobs"),
		GlobalSkillsDir:      filepath.Join(dataDir, "skills"),
		GlobalSkillsHostPath: os.Getenv("RATCHET_GLOBAL_SKILLS_HOST_PATH"),

		AuthUserHeader:   envStr("RATCHET_AUTH_USER_HEADER", "X-Auth-Request-Email"),
		DevUser:          strings.TrimSpace(os.Getenv("RATCHET_DEV_USER")),
		DefaultAutoLockS: autoLockS,
		WebAuthnRPID:     strings.TrimSpace(os.Getenv("RATCHET_WEBAUTHN_RP_ID")),
		WebAuthnOrigin:   strings.TrimRight(strings.TrimSpace(os.Getenv("RATCHET_WEBAUTHN_ORIGIN")), "/"),

		DockerHost:         dockerHost,
		SandboxImage:       envStr("RATCHET_SANDBOX_IMAGE", "ratchet-sandbox:latest"),
		DefaultIdleReapS:   envInt("RATCHET_IDLE_REAP_SECONDS", envInt("IDLE_REAP_GRACE_SECONDS", 120)),
		ReaperIntervalS:    envInt("RATCHET_REAPER_INTERVAL_SECONDS", 30),
		DefaultPodCPUs:     envFloat("RATCHET_POD_DEFAULT_CPUS", 0),
		DefaultPodMemoryMB: envInt64("RATCHET_POD_DEFAULT_MEMORY_MB", 0),
		MaxPodCPUs:         envFloat("RATCHET_POD_MAX_CPUS", 0),
		MaxPodMemoryMB:     envInt64("RATCHET_POD_MAX_MEMORY_MB", 0),

		LLMBaseURL:       strings.TrimRight(llmBaseURL, "/"),
		LLMAPIKey:        llmAPIKey,
		LLMDefaultModel:  envStr("RATCHET_LLM_DEFAULT_MODEL", "Qwen4-35B-A3B"),
		LLMVisionModel:   strings.TrimSpace(os.Getenv("RATCHET_LLM_VISION_MODEL")),
		LLMMaxConcurrent: maxConc,
		LLMMaxTokens:     envInt("RATCHET_LLM_MAX_TOKENS", 16384),

		STTBaseURL:        sttBaseURL,
		STTAPIKey:         sttAPIKey,
		STTModel:          envStr("RATCHET_STT_MODEL", "CohereLabs/cohere-transcribe-2.0"),
		STTLanguage:       strings.TrimSpace(os.Getenv("RATCHET_STT_LANGUAGE")),
		STTTranscriptMode: sttMode,

		TTSBaseURL:      ttsBaseURL,
		TTSAPIKey:       ttsAPIKey,
		TTSDefaultVoice: ttsDefaultVoice,

		ImageBaseURL: imageBaseURL,
		ImageAPIKey:  imageAPIKey,
		ImageModel:   imageModel,

		SearXNGURL:        strings.TrimRight(strings.TrimSpace(os.Getenv("RATCHET_SEARXNG_URL")), "/"),
		SearXNGAuthHeader: strings.TrimSpace(os.Getenv("RATCHET_SEARXNG_AUTH_HEADER")),
		AllowPrivateFetch: envBool("RATCHET_ALLOW_PRIVATE_FETCH", false),

		MaxBotHops:           maxHops,
		BlobSpillBytes:       envInt("RATCHET_BLOB_SPILL_BYTES", 12*1024),
		CompactHighPct:       envInt("RATCHET_COMPACT_HIGH_PCT", 75),
		CompactLowPct:        envInt("RATCHET_COMPACT_LOW_PCT", 35),
		DefaultContextTokens: envInt("RATCHET_DEFAULT_CONTEXT_WINDOW", 32768),

		AndroidPackage:                envStr("RATCHET_ANDROID_PACKAGE", "tech.rymcg.ratchet"),
		AndroidSHA256CertFingerprints: parseSHA256Fingerprints(os.Getenv("RATCHET_ANDROID_SHA256_CERT_FINGERPRINTS")),
		PushAllowPrivateURLs:          envBool("RATCHET_PUSH_ALLOW_PRIVATE_URLS", false),
	}
}

// parseSHA256Fingerprints splits a comma-separated list of uppercase
// colon-delimited SHA-256 fingerprints, trimming each entry and skipping
// empties so both debug and release signing keys can coexist.
func parseSHA256Fingerprints(raw string) []string {
	var out []string
	for _, part := range strings.Split(raw, ",") {
		fp := strings.TrimSpace(part)
		if fp != "" {
			out = append(out, fp)
		}
	}
	return out
}

func loadTokenEnv(envKeys, fileEnvKeys []string) string {
	for _, k := range envKeys {
		if v := normalizeBearerToken(os.Getenv(k)); v != "" {
			return v
		}
	}
	for _, fk := range fileEnvKeys {
		p := strings.TrimSpace(os.Getenv(fk))
		if p == "" {
			continue
		}
		if b, err := os.ReadFile(p); err == nil {
			if v := normalizeBearerToken(string(b)); v != "" {
				return v
			}
		}
	}
	return ""
}

func normalizeBearerToken(raw string) string {
	v := strings.TrimSpace(raw)
	if len(v) >= 7 && strings.EqualFold(v[:7], "bearer ") {
		v = strings.TrimSpace(v[7:])
	}
	return v
}

// resolveDockerContextHost reads RATCHET_DOCKER_CONTEXT, DOCKER_CONTEXT, or
// ~/.docker/config.json's currentContext and resolves its endpoint from
// ~/.docker/contexts/meta.
func resolveDockerContextHost() string {
	dockerCfgDir := strings.TrimSpace(os.Getenv("DOCKER_CONFIG"))
	if dockerCfgDir == "" {
		home, err := os.UserHomeDir()
		if err != nil || home == "" {
			return ""
		}
		dockerCfgDir = filepath.Join(home, ".docker")
	}

	ctxName := strings.TrimSpace(os.Getenv("RATCHET_DOCKER_CONTEXT"))
	if ctxName == "" {
		ctxName = strings.TrimSpace(os.Getenv("DOCKER_CONTEXT"))
	}
	if ctxName == "" {
		b, err := os.ReadFile(filepath.Join(dockerCfgDir, "config.json"))
		if err != nil {
			return ""
		}
		var cfg struct {
			CurrentContext string `json:"currentContext"`
		}
		if json.Unmarshal(b, &cfg) != nil {
			return ""
		}
		ctxName = strings.TrimSpace(cfg.CurrentContext)
	}
	if ctxName == "" || ctxName == "default" {
		return ""
	}

	sum := sha256.Sum256([]byte(ctxName))
	metaPath := filepath.Join(dockerCfgDir, "contexts", "meta", hex.EncodeToString(sum[:]), "meta.json")
	b, err := os.ReadFile(metaPath)
	if err != nil {
		return ""
	}
	var meta struct {
		Endpoints map[string]struct {
			Host string `json:"Host"`
		} `json:"Endpoints"`
	}
	if json.Unmarshal(b, &meta) != nil {
		return ""
	}
	return strings.TrimSpace(meta.Endpoints["docker"].Host)
}

func envStr(key, def string) string {
	if v := strings.TrimSpace(os.Getenv(key)); v != "" {
		return v
	}
	return def
}

func envInt(key string, def int) int {
	v := strings.TrimSpace(os.Getenv(key))
	if v == "" {
		return def
	}
	n, err := strconv.Atoi(v)
	if err != nil {
		return def
	}
	return n
}

func envInt64(key string, def int64) int64 {
	v := strings.TrimSpace(os.Getenv(key))
	if v == "" {
		return def
	}
	n, err := strconv.ParseInt(v, 10, 64)
	if err != nil || n < 0 {
		return def
	}
	return n
}

func envFloat(key string, def float64) float64 {
	v := strings.TrimSpace(os.Getenv(key))
	if v == "" {
		return def
	}
	f, err := strconv.ParseFloat(v, 64)
	if err != nil || f < 0 {
		return def
	}
	return f
}

func envBool(key string, def bool) bool {
	v := strings.ToLower(strings.TrimSpace(os.Getenv(key)))
	switch v {
	case "1", "true", "yes", "on":
		return true
	case "0", "false", "no", "off":
		return false
	default:
		return def
	}
}
