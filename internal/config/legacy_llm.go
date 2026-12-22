package config

import (
	"fmt"
	"os"
	"strconv"
	"strings"
)

// DefaultLLMMaxTokens is the fallback per-turn max_tokens budget when an
// LLM model does not specify its own max_tokens ceiling.
const DefaultLLMMaxTokens = 16384

// LegacyLLMEnv captures deprecated daemon-level LLM environment variables
// solely for the one-time startup migration (`llm.env_bootstrap_import`) and
// startup deprecation warnings. None of these fields are used as a runtime
// fallback once migration completes.
type LegacyLLMEnv struct {
	BaseURL       string
	APIKey        string
	DefaultModel  string
	VisionModel   string
	MaxConcurrent int
	MaxTokens     int
	SetVars       []string
}

// ReadLegacyLLMEnv inspects the process environment for deprecated daemon-level
// LLM configuration variables. Unlike the pre-Stage-2 FromEnv(), it never
// synthesizes a default URL when no env vars are set.
func ReadLegacyLLMEnv() LegacyLLMEnv {
	var setVars []string
	recordIfSet := func(keys ...string) {
		for _, k := range keys {
			if strings.TrimSpace(os.Getenv(k)) != "" {
				setVars = append(setVars, k)
			}
		}
	}
	recordIfSet(
		"RATCHET_LLM_BASE_URL",
		"RATCHET_BIFROST_URL",
		"RATCHET_LLM_API_KEY",
		"RATCHET_BIFROST_TOKEN",
		"BIFROST_API_KEY",
		"RATCHET_LLM_API_KEY_FILE",
		"RATCHET_BIFROST_TOKEN_FILE",
		"RATCHET_LLM_DEFAULT_MODEL",
		"RATCHET_LLM_VISION_MODEL",
		"RATCHET_LLM_MAX_CONCURRENT",
		"LLM_MAX_CONCURRENT",
		"RATCHET_LLM_MAX_TOKENS",
	)

	baseURL := strings.TrimRight(envStr("RATCHET_LLM_BASE_URL", strings.TrimSpace(os.Getenv("RATCHET_BIFROST_URL"))), "/")
	apiKey := loadTokenEnv(
		[]string{"RATCHET_LLM_API_KEY", "RATCHET_BIFROST_TOKEN", "BIFROST_API_KEY"},
		[]string{"RATCHET_LLM_API_KEY_FILE", "RATCHET_BIFROST_TOKEN_FILE"},
	)
	defModel := strings.TrimSpace(os.Getenv("RATCHET_LLM_DEFAULT_MODEL"))
	visModel := strings.TrimSpace(os.Getenv("RATCHET_LLM_VISION_MODEL"))

	maxConc := 0
	for _, k := range []string{"RATCHET_LLM_MAX_CONCURRENT", "LLM_MAX_CONCURRENT"} {
		if raw := strings.TrimSpace(os.Getenv(k)); raw != "" {
			if n, err := strconv.Atoi(raw); err == nil && n > 0 {
				maxConc = n
				break
			}
		}
	}
	if maxConc > 64 {
		maxConc = 64
	}

	maxTok := 0
	if raw := strings.TrimSpace(os.Getenv("RATCHET_LLM_MAX_TOKENS")); raw != "" {
		if n, err := strconv.Atoi(raw); err == nil && n > 0 {
			maxTok = n
		}
	}

	return LegacyLLMEnv{
		BaseURL:       baseURL,
		APIKey:        apiKey,
		DefaultModel:  defModel,
		VisionModel:   visModel,
		MaxConcurrent: maxConc,
		MaxTokens:     maxTok,
		SetVars:       setVars,
	}
}

// DeprecatedVoiceKeyWarnings returns startup deprecation warnings whenever STT
// or TTS inherited its API key from legacy RATCHET_LLM_API_KEY / _FILE for
// upgrade compatibility. Never includes any secret values.
func (c Config) DeprecatedVoiceKeyWarnings() []string {
	var out []string
	if c.STTAPIKeyInheritedLegacy {
		out = append(out, fmt.Sprintf("deprecated: STT (%s) inherited its API key from RATCHET_LLM_API_KEY / RATCHET_LLM_API_KEY_FILE; set RATCHET_STT_API_KEY or RATCHET_STT_API_KEY_FILE explicitly before removing legacy LLM env vars", c.STTBaseURL))
	}
	if c.TTSAPIKeyInheritedLegacy {
		out = append(out, fmt.Sprintf("deprecated: TTS (%s) inherited its API key from RATCHET_LLM_API_KEY / RATCHET_LLM_API_KEY_FILE; set RATCHET_TTS_API_KEY or RATCHET_TTS_API_KEY_FILE explicitly before removing legacy LLM env vars", c.TTSBaseURL))
	}
	return out
}
