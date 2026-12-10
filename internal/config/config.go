package config

import (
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

	// Auth (oauth2-proxy ForwardAuth via Traefik)
	AuthUserHeader string
	DevUser        string

	// Docker / Sandbox
	DockerHost       string
	SandboxImage     string
	DefaultIdleReapS int
	ReaperIntervalS  int

	// LLM (OpenAI-compatible llm-bridge / llama.cpp)
	LLMBaseURL       string
	LLMAPIKey        string
	LLMDefaultModel  string
	LLMMaxConcurrent int
	LLMMaxTokens     int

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
}

// FromEnv loads configuration from environment variables with sensible defaults.
func FromEnv() Config {
	dataDir := envStr("RATCHET_DATA_DIR", "/data")
	dockerHost := envStr("RATCHET_DOCKER_HOST", os.Getenv("DOCKER_HOST"))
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

	return Config{
		ListenAddr:           envStr("RATCHET_LISTEN_ADDR", ":8080"),
		DataDir:              dataDir,
		DBPath:               envStr("RATCHET_DB_PATH", filepath.Join(dataDir, "ratchet.db")),
		BlobsDir:             filepath.Join(dataDir, "blobs"),
		GlobalSkillsDir:      filepath.Join(dataDir, "skills"),
		GlobalSkillsHostPath: os.Getenv("RATCHET_GLOBAL_SKILLS_HOST_PATH"),

		AuthUserHeader: envStr("RATCHET_AUTH_USER_HEADER", "X-Forwarded-User"),
		DevUser:        strings.TrimSpace(os.Getenv("RATCHET_DEV_USER")),

		DockerHost:       dockerHost,
		SandboxImage:     envStr("RATCHET_SANDBOX_IMAGE", "ratchet-sandbox:latest"),
		DefaultIdleReapS: envInt("RATCHET_IDLE_REAP_SECONDS", envInt("IDLE_REAP_GRACE_SECONDS", 120)),
		ReaperIntervalS:  envInt("RATCHET_REAPER_INTERVAL_SECONDS", 30),

		LLMBaseURL:       strings.TrimRight(envStr("RATCHET_LLM_BASE_URL", "http://llm-bridge:8000/v1"), "/"),
		LLMAPIKey:        os.Getenv("RATCHET_LLM_API_KEY"),
		LLMDefaultModel:  envStr("RATCHET_LLM_DEFAULT_MODEL", "Qwen4-35B-A3B"),
		LLMMaxConcurrent: maxConc,
		LLMMaxTokens:     envInt("RATCHET_LLM_MAX_TOKENS", 8192),

		SearXNGURL:        strings.TrimRight(strings.TrimSpace(os.Getenv("RATCHET_SEARXNG_URL")), "/"),
		SearXNGAuthHeader: strings.TrimSpace(os.Getenv("RATCHET_SEARXNG_AUTH_HEADER")),
		AllowPrivateFetch: envBool("RATCHET_ALLOW_PRIVATE_FETCH", false),

		MaxBotHops:           maxHops,
		BlobSpillBytes:       envInt("RATCHET_BLOB_SPILL_BYTES", 12*1024),
		CompactHighPct:       envInt("RATCHET_COMPACT_HIGH_PCT", 75),
		CompactLowPct:        envInt("RATCHET_COMPACT_LOW_PCT", 35),
		DefaultContextTokens: envInt("RATCHET_DEFAULT_CONTEXT_WINDOW", 32768),
	}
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
