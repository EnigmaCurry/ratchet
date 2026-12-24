package config

import (
	"bufio"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"net"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"

	"github.com/EnigmaCurry/ratchet/internal/model"
)

// Config holds daemon-level settings loaded from environment variables.
type Config struct {
	ListenAddr           string
	ListenAddrExplicit   bool
	DataDir              string
	DBPath               string
	SecretsKeyFile       string
	BlobsDir             string
	GlobalSkillsDir      string
	GlobalSkillsHostPath string

	// TLS (HTTPS only and always: default selfsigned on 127.0.0.1:8443;
	// set RATCHET_TLS_MODE=acme-alpn|acme-dns|files for CA-signed certs)
	TLSMode                   string // "" (selfsigned), "selfsigned", "acme-alpn", "acme-dns", "files"
	TLSDomain                 string // trimmed lowercased
	ACMEEmail                 string
	ACMEStaging               bool
	ACMEDNSServer             string
	ACMEDNSCredentialsFile    string
	TLSCertFile               string
	TLSKeyFile                string
	TLSStorageDir             string
	ProxyProtocolTrustedCIDRs []string // CIDRs/IPs allowed to send HAProxy PROXY Protocol v1/v2 (e.g. Traefik TLS passthrough)

	// Auth (default: built-in single-owner FIDO2/WebAuthn; set RATCHET_AUTH_MODE=proxy for Traefik/oauth2-proxy) & Zero-Knowledge Pod Vault
	AuthUserHeader   string
	DevUser          string
	AuthMode         string // "" (fido), "fido", "proxy", "dev"
	PublicURL        string // canonical internet-facing origin (https://...)
	OwnerUser        string // default owner for built-in FIDO2 single-owner login
	SessionTTLS      int    // FIDO2 login session lifetime (seconds)
	DefaultAutoLockS int
	WebAuthnRPID     string
	WebAuthnOrigin   string

	// Pod Preview: owner-only HTTP proxy into a Pod, served on its own domain
	// (one hostname per Pod and port under it). Empty disables the feature.
	PreviewDomain string // trimmed lowercased, e.g. "ratchet-preview.example.com"

	// Docker / Podman (experimental) / Sandbox
	ContainerRuntime          string // ""/"auto", "docker", "podman" (experimental)
	DockerHost                string
	SandboxImage              string
	InstanceID                string // label ratchet.instance on every created resource; see EnsureInstanceID
	DefaultIdleReapS          int
	ReaperIntervalS           int
	DefaultPodCPUs            float64
	DefaultPodMemoryMB        int64
	MaxPodCPUs                float64
	MaxPodMemoryMB            int64
	DefaultUserMaxPods        int
	DefaultUserMaxRunningPods int
	DefaultUserMaxCPUs        float64
	DefaultUserMaxMemoryMB    int64
	LimitWarnings             []string // about limits and quotas above that were set out of range and are bounded

	// Speech-to-Text (optional server-side Cohere Transcribe 2.0 / OpenAI-compatible /v1/audio/transcriptions)
	STTBaseURL               string
	STTAPIKey                string
	STTAPIKeyInheritedLegacy bool
	STTModel                 string
	STTLanguage              string
	STTTranscriptMode        string

	// Text-to-Speech (optional server-side Gradium Phonon / ptts-openai-server)
	TTSBaseURL               string
	TTSAPIKey                string
	TTSAPIKeyInheritedLegacy bool
	TTSDefaultVoice          string

	// Caramel-2 Text-to-Speech (optional server-side 48 kHz streaming TTS)
	CaramelBaseURL string
	CaramelAPIKey  string
	CaramelTone    string
	CaramelGain    float64
	CaramelSteps   int
	CaramelStream  bool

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

	// Avatars: whether a bot may write its own avatar shader, which then runs
	// (sandboxed and timed) in the browser of everyone who looks at that bot.
	AvatarShaders bool

	// Android TWA & UnifiedPush
	AndroidPackage                string
	AndroidSHA256CertFingerprints []string
	PushAllowPrivateURLs          bool

	// Matrix bridge (docs/matrix-bridge.md). The Matrix* settings are only
	// used, and only validated, when MatrixEnabled is true.
	MatrixEnabled       bool
	MatrixHomeserverURL string // client-server API base URL, as reached from Ratchet
	MatrixServerName    string // the part after ":" in the homeserver's user IDs
	MatrixASToken       string // secret Ratchet presents to the homeserver
	MatrixHSToken       string // secret the homeserver presents to Ratchet
	MatrixPrefix        string // appservice ID and user/alias namespace
	MatrixAppserviceURL string // Ratchet's base URL as reached from the homeserver; "" = EffectiveOrigin
}

// FromEnv loads configuration from environment variables with sensible defaults.
func FromEnv() Config {
	dataDir := envStr("RATCHET_DATA_DIR", "/data")
	listenAddr := envStr("RATCHET_LISTEN_ADDR", "127.0.0.1:8443")
	listenAddrExplicit := strings.TrimSpace(os.Getenv("RATCHET_LISTEN_ADDR")) != ""
	tlsMode := strings.ToLower(strings.TrimSpace(os.Getenv("RATCHET_TLS_MODE")))
	containerRuntime := strings.ToLower(strings.TrimSpace(os.Getenv("RATCHET_CONTAINER_RUNTIME")))
	dockerHost := resolveContainerHost(containerRuntime)

	maxHops := envInt("RATCHET_MAX_BOT_HOPS", envInt("MAX_BOT_HOPS", 12))
	if maxHops < 1 {
		maxHops = 12
	}

	// Deprecated STT/TTS compatibility only: while legacy RATCHET_LLM_API_KEY /
	// _FILE remain in the environment, STT and TTS keep inheriting that key when
	// their base URL matches the legacy LLM URL so upgrades never break voice.
	// These values are NEVER stored on Config or used as an LLM runtime fallback.
	legacyLLMBaseURL := strings.TrimRight(envStr("RATCHET_LLM_BASE_URL", envStr("RATCHET_BIFROST_URL", "http://bifrost:8080/v1")), "/")
	legacyLLMAPIKey := loadTokenEnv(
		[]string{"RATCHET_LLM_API_KEY", "RATCHET_BIFROST_TOKEN", "BIFROST_API_KEY"},
		[]string{"RATCHET_LLM_API_KEY_FILE", "RATCHET_BIFROST_TOKEN_FILE"},
	)

	sttBaseURL := strings.TrimRight(envStr("RATCHET_STT_BASE_URL", os.Getenv("RATCHET_TRANSCRIBE_URL")), "/")
	sttAPIKey := loadTokenEnv(
		[]string{"RATCHET_STT_API_KEY", "RATCHET_TRANSCRIBE_API_KEY"},
		[]string{"RATCHET_STT_API_KEY_FILE", "RATCHET_TRANSCRIBE_API_KEY_FILE"},
	)
	sttKeyInheritedLegacy := false
	if sttAPIKey == "" && legacyLLMAPIKey != "" && sttBaseURL != "" && strings.EqualFold(sttBaseURL, legacyLLMBaseURL) {
		sttAPIKey = legacyLLMAPIKey
		sttKeyInheritedLegacy = true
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
	ttsKeyInheritedLegacy := false
	if ttsAPIKey == "" && legacyLLMAPIKey != "" && ttsBaseURL != "" && strings.EqualFold(ttsBaseURL, legacyLLMBaseURL) {
		ttsAPIKey = legacyLLMAPIKey
		ttsKeyInheritedLegacy = true
	}
	ttsDefaultVoice := strings.TrimSpace(envStr("RATCHET_TTS_DEFAULT_VOICE", "default"))

	caramelBaseURL := strings.TrimRight(strings.TrimSpace(os.Getenv("RATCHET_CARAMEL_BASE_URL")), "/")
	caramelAPIKey := loadTokenEnv(
		[]string{"RATCHET_CARAMEL_API_KEY"},
		[]string{"RATCHET_CARAMEL_API_KEY_FILE"},
	)
	caramelStream := envBool("RATCHET_CARAMEL_STREAM", true)
	caramelTone := normalizeCaramelTone(os.Getenv("RATCHET_CARAMEL_TONE"))
	caramelGain := parseCaramelGain(os.Getenv("RATCHET_CARAMEL_GAIN"), caramelStream)
	caramelSteps := parseCaramelSteps(os.Getenv("RATCHET_CARAMEL_STEPS"))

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

	var limits limitEnv
	userMaxCPUs, userMaxMemoryMB := limits.cpus("RATCHET_DEFAULT_USER_MAX_CPUS"), limits.memoryMB("RATCHET_DEFAULT_USER_MAX_MEMORY_MB")
	podMaxCPUs, podMaxMemoryMB := limits.cpus("RATCHET_POD_MAX_CPUS"), limits.memoryMB("RATCHET_POD_MAX_MEMORY_MB")
	podCPUs, podMemoryMB := limits.cpus("RATCHET_POD_DEFAULT_CPUS"), limits.memoryMB("RATCHET_POD_DEFAULT_MEMORY_MB")
	if podMaxCPUs > 0 && podCPUs > podMaxCPUs {
		podCPUs = podMaxCPUs
		limits.warn("RATCHET_POD_DEFAULT_CPUS", fmt.Sprintf("RATCHET_POD_MAX_CPUS, %g cores", podCPUs))
	}
	if podMaxMemoryMB > 0 && podMemoryMB > podMaxMemoryMB {
		podMemoryMB = podMaxMemoryMB
		limits.warn("RATCHET_POD_DEFAULT_MEMORY_MB", fmt.Sprintf("RATCHET_POD_MAX_MEMORY_MB, %d MiB", podMemoryMB))
	}

	return Config{
		ListenAddr:           listenAddr,
		ListenAddrExplicit:   listenAddrExplicit,
		DataDir:              dataDir,
		DBPath:               envStr("RATCHET_DB_PATH", filepath.Join(dataDir, "ratchet.db")),
		SecretsKeyFile:       envStr("RATCHET_SECRETS_KEY_FILE", filepath.Join(dataDir, "auth", "secrets.key")),
		BlobsDir:             filepath.Join(dataDir, "blobs"),
		GlobalSkillsDir:      filepath.Join(dataDir, "skills"),
		GlobalSkillsHostPath: os.Getenv("RATCHET_GLOBAL_SKILLS_HOST_PATH"),

		TLSMode:                   tlsMode,
		TLSDomain:                 strings.ToLower(strings.TrimSpace(os.Getenv("RATCHET_TLS_DOMAIN"))),
		ACMEEmail:                 strings.TrimSpace(os.Getenv("RATCHET_ACME_EMAIL")),
		ACMEStaging:               envBool("RATCHET_ACME_STAGING", false),
		ACMEDNSServer:             envStr("RATCHET_ACME_DNS_SERVER", "https://auth.acme-dns.io"),
		ACMEDNSCredentialsFile:    envStr("RATCHET_ACME_DNS_CREDENTIALS_FILE", filepath.Join(dataDir, "tls", "acme-dns.json")),
		TLSCertFile:               strings.TrimSpace(os.Getenv("RATCHET_TLS_CERT_FILE")),
		TLSKeyFile:                strings.TrimSpace(os.Getenv("RATCHET_TLS_KEY_FILE")),
		TLSStorageDir:             envStr("RATCHET_TLS_STORAGE_DIR", filepath.Join(dataDir, "tls", "certmagic")),
		ProxyProtocolTrustedCIDRs: parseCSVList(os.Getenv("RATCHET_PROXY_PROTOCOL_TRUSTED_CIDRS")),

		AuthUserHeader:   envStr("RATCHET_AUTH_USER_HEADER", "X-Auth-Request-Email"),
		DevUser:          strings.TrimSpace(os.Getenv("RATCHET_DEV_USER")),
		AuthMode:         strings.ToLower(strings.TrimSpace(os.Getenv("RATCHET_AUTH_MODE"))),
		PublicURL:        strings.TrimRight(strings.TrimSpace(os.Getenv("RATCHET_PUBLIC_URL")), "/"),
		OwnerUser:        envStr("RATCHET_OWNER_USER", "owner"),
		SessionTTLS:      sessionTTLS(),
		DefaultAutoLockS: autoLockS,
		WebAuthnRPID:     strings.TrimSpace(os.Getenv("RATCHET_WEBAUTHN_RP_ID")),
		WebAuthnOrigin:   strings.TrimRight(strings.TrimSpace(os.Getenv("RATCHET_WEBAUTHN_ORIGIN")), "/"),
		PreviewDomain:    normalizePreviewDomain(os.Getenv("RATCHET_PREVIEW_DOMAIN")),

		ContainerRuntime:          containerRuntime,
		DockerHost:                dockerHost,
		SandboxImage:              envStr("RATCHET_SANDBOX_IMAGE", "ratchet-sandbox:latest"),
		InstanceID:                strings.TrimSpace(os.Getenv("RATCHET_INSTANCE_ID")),
		DefaultIdleReapS:          envInt("RATCHET_IDLE_REAP_SECONDS", envInt("IDLE_REAP_GRACE_SECONDS", 120)),
		ReaperIntervalS:           envInt("RATCHET_REAPER_INTERVAL_SECONDS", 30),
		DefaultPodCPUs:            podCPUs,
		DefaultPodMemoryMB:        podMemoryMB,
		MaxPodCPUs:                podMaxCPUs,
		MaxPodMemoryMB:            podMaxMemoryMB,
		DefaultUserMaxPods:        envInt("RATCHET_DEFAULT_USER_MAX_PODS", 0),
		DefaultUserMaxRunningPods: envInt("RATCHET_DEFAULT_USER_MAX_RUNNING_PODS", 0),
		DefaultUserMaxCPUs:        userMaxCPUs,
		DefaultUserMaxMemoryMB:    userMaxMemoryMB,
		LimitWarnings:             limits.warnings,

		STTBaseURL:               sttBaseURL,
		STTAPIKey:                sttAPIKey,
		STTAPIKeyInheritedLegacy: sttKeyInheritedLegacy,
		STTModel:                 envStr("RATCHET_STT_MODEL", "CohereLabs/cohere-transcribe-2.0"),
		STTLanguage:              strings.TrimSpace(os.Getenv("RATCHET_STT_LANGUAGE")),
		STTTranscriptMode:        sttMode,

		TTSBaseURL:               ttsBaseURL,
		TTSAPIKey:                ttsAPIKey,
		TTSAPIKeyInheritedLegacy: ttsKeyInheritedLegacy,
		TTSDefaultVoice:          ttsDefaultVoice,

		CaramelBaseURL: caramelBaseURL,
		CaramelAPIKey:  caramelAPIKey,
		CaramelTone:    caramelTone,
		CaramelGain:    caramelGain,
		CaramelSteps:   caramelSteps,
		CaramelStream:  caramelStream,

		ImageBaseURL: imageBaseURL,
		ImageAPIKey:  imageAPIKey,
		ImageModel:   imageModel,

		SearXNGURL:        strings.TrimRight(strings.TrimSpace(os.Getenv("RATCHET_SEARXNG_URL")), "/"),
		SearXNGAuthHeader: strings.TrimSpace(os.Getenv("RATCHET_SEARXNG_AUTH_HEADER")),
		AllowPrivateFetch: envBool("RATCHET_ALLOW_PRIVATE_FETCH", false),

		AvatarShaders: envBool("RATCHET_AVATAR_SHADERS", false),

		MaxBotHops:           maxHops,
		BlobSpillBytes:       envInt("RATCHET_BLOB_SPILL_BYTES", 12*1024),
		CompactHighPct:       envInt("RATCHET_COMPACT_HIGH_PCT", 80),
		CompactLowPct:        envInt("RATCHET_COMPACT_LOW_PCT", 50),
		DefaultContextTokens: envInt("RATCHET_DEFAULT_CONTEXT_WINDOW", 262144),

		AndroidPackage:                envStr("RATCHET_ANDROID_PACKAGE", "tech.rymcg.ratchet"),
		AndroidSHA256CertFingerprints: parseSHA256Fingerprints(os.Getenv("RATCHET_ANDROID_SHA256_CERT_FINGERPRINTS")),
		PushAllowPrivateURLs:          envBool("RATCHET_PUSH_ALLOW_PRIVATE_URLS", false),

		MatrixEnabled:       envBool("RATCHET_MATRIX_ENABLED", false),
		MatrixHomeserverURL: strings.TrimRight(strings.TrimSpace(os.Getenv("RATCHET_MATRIX_HOMESERVER_URL")), "/"),
		MatrixServerName:    strings.ToLower(strings.TrimSpace(os.Getenv("RATCHET_MATRIX_SERVER_NAME"))),
		MatrixASToken:       strings.TrimSpace(os.Getenv("RATCHET_MATRIX_AS_TOKEN")),
		MatrixHSToken:       strings.TrimSpace(os.Getenv("RATCHET_MATRIX_HS_TOKEN")),
		MatrixPrefix:        envStr("RATCHET_MATRIX_PREFIX", DefaultMatrixPrefix),
		MatrixAppserviceURL: strings.TrimRight(strings.TrimSpace(os.Getenv("RATCHET_MATRIX_APPSERVICE_URL")), "/"),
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
	n, err := strconv.ParseInt(v, 10, 64) // if out of range, n is the largest there is
	if (err != nil && !errors.Is(err, strconv.ErrRange)) || n < 0 {
		return def
	}
	return n
}

func envFloat(key string, def float64) float64 {
	v := strings.TrimSpace(os.Getenv(key))
	if v == "" {
		return def
	}
	f, err := strconv.ParseFloat(v, 64)                                 // if out of range, f is infinite
	if (err != nil && !errors.Is(err, strconv.ErrRange)) || !(f >= 0) { // NaN is no number
		return def
	}
	return f
}

// limitEnv reads limits and quotas for CPUs and memory. Too large a value, a usual way to
// say "no limit", becomes the most there can be, with a warning: it would overflow on its
// way to the engine.
type limitEnv struct{ warnings []string }

func (e *limitEnv) cpus(key string) float64 {
	f := envFloat(key, 0)
	if f <= model.MaxCPULimit {
		return f
	}
	e.warn(key, fmt.Sprintf("the most there can be, %g cores", model.MaxCPULimit))
	return model.MaxCPULimit
}

func (e *limitEnv) memoryMB(key string) int64 {
	n := envInt64(key, 0)
	if n <= model.MaxMemoryLimitMB {
		return n
	}
	e.warn(key, fmt.Sprintf("the most there can be, %d MiB", model.MaxMemoryLimitMB))
	return model.MaxMemoryLimitMB
}

// warn warns of a key once, of what is used in the end.
func (e *limitEnv) warn(key, used string) {
	e.warnings = slices.DeleteFunc(e.warnings, func(w string) bool { return strings.HasPrefix(w, key+"=") })
	e.warnings = append(e.warnings, fmt.Sprintf("%s=%s is out of range: using %s (0 is no limit)", key, strings.TrimSpace(os.Getenv(key)), used))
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

// sessionTTLS resolves the FIDO2 login session lifetime with a 300s floor.
func sessionTTLS() int {
	n := envInt("RATCHET_SESSION_TTL_SECONDS", 7*24*3600)
	if n < 300 {
		n = 300
	}
	return n
}

// EffectiveAuthMode resolves the active authentication strategy. Unset
// defaults to "fido" (secure-by-default bare-binary mode: never trusts
// forwarded identity/host/IP headers or RATCHET_DEV_USER). Reverse-proxy
// deployments (e.g. Traefik + oauth2-proxy) must explicitly set
// RATCHET_AUTH_MODE=proxy.
func (c Config) EffectiveAuthMode() string {
	switch strings.ToLower(strings.TrimSpace(c.AuthMode)) {
	case "proxy":
		return "proxy"
	case "dev":
		return "dev"
	default:
		return "fido"
	}
}

// TrustProxyHeaders reports whether reverse-proxy forwarding headers
// (X-Forwarded-For / X-Real-IP / X-Forwarded-Host / X-Forwarded-Proto) may be
// trusted. Only proxy mode trusts them.
func (c Config) TrustProxyHeaders() bool { return c.EffectiveAuthMode() == "proxy" }

// EffectiveOrigin returns the pinned internet-facing origin (https://host) to
// use for WebAuthn origin checks and CSRF validation.
func (c Config) EffectiveOrigin() string {
	if o := strings.TrimRight(strings.TrimSpace(c.WebAuthnOrigin), "/"); o != "" {
		return o
	}
	if p := strings.TrimSpace(c.PublicURL); p != "" {
		if u, err := url.Parse(p); err == nil && u.Scheme == "https" && u.Host != "" {
			return u.Scheme + "://" + strings.ToLower(u.Host)
		}
	}
	// Derive from configured TLS domain.
	if d := c.EffectiveTLSDomain(); d != "" {
		origin := "https://" + d
		addr := c.EffectiveListenAddr()
		if _, port, err := net.SplitHostPort(addr); err == nil && port != "" && port != "443" {
			origin += ":" + port
		}
		return origin
	}
	return ""
}

// EffectiveRPID returns the WebAuthn RP ID (hostname without port, lowercased).
func (c Config) EffectiveRPID() string {
	if rp := strings.TrimSpace(c.WebAuthnRPID); rp != "" {
		return strings.ToLower(rp)
	}
	origin := c.EffectiveOrigin()
	if origin == "" {
		return ""
	}
	u, err := url.Parse(origin)
	if err != nil {
		return ""
	}
	return strings.ToLower(u.Hostname())
}

// EffectiveTLSMode resolves the active TLS strategy. Ratchet always serves
// HTTPS; unset defaults to "selfsigned" for zero-config dev/LAN TLS.
func (c Config) EffectiveTLSMode() string {
	switch strings.ToLower(strings.TrimSpace(c.TLSMode)) {
	case "acme-dns":
		return "acme-dns"
	case "acme-alpn":
		return "acme-alpn"
	case "files":
		return "files"
	default:
		return "selfsigned"
	}
}

// tlsDomainCandidate returns the raw TLS domain, derived from TLSDomain or the
// hostname of PublicURL/WebAuthnOrigin/WebAuthnRPID, WITHOUT calling
// EffectiveOrigin/EffectiveRPID (avoiding mutual recursion) and WITHOUT
// filtering loopback/IP literals.
func (c Config) tlsDomainCandidate() string {
	if d := strings.ToLower(strings.TrimSpace(c.TLSDomain)); d != "" {
		return d
	}
	for _, rawURL := range []string{c.PublicURL, c.WebAuthnOrigin} {
		if p := strings.TrimSpace(rawURL); p != "" {
			if u, err := url.Parse(p); err == nil && u.Host != "" {
				if h := strings.ToLower(strings.TrimSpace(u.Hostname())); h != "" {
					return h
				}
			}
		}
	}
	return strings.ToLower(strings.TrimSpace(c.WebAuthnRPID))
}

// EffectiveTLSDomain returns the TLS certificate domain, excluding empty,
// localhost, and raw IP literals (which ACME cannot issue for).
func (c Config) EffectiveTLSDomain() string {
	d := c.tlsDomainCandidate()
	if d == "" || isLoopbackHost(d) || isIPLiteral(d) {
		return ""
	}
	return d
}

// isIPLiteral reports whether host is a raw IPv4 or IPv6 address.
func isIPLiteral(host string) bool {
	return net.ParseIP(strings.Trim(host, "[]")) != nil
}

// EffectiveListenAddr returns the HTTPS listen address: when
// RATCHET_LISTEN_ADDR is not explicitly set, defaults to 127.0.0.1:8443 for
// selfsigned dev TLS and :443 for ACME/files TLS.
func (c Config) EffectiveListenAddr() string {
	if !c.ListenAddrExplicit {
		switch c.EffectiveTLSMode() {
		case "selfsigned":
			if c.ListenAddr == "" {
				return "127.0.0.1:8443"
			}
		case "acme-dns", "acme-alpn", "files":
			return ":443"
		}
	}
	return c.ListenAddr
}

// isLoopbackHost reports whether host is localhost, 127.0.0.1, or [::1].
func isLoopbackHost(host string) bool {
	h := strings.ToLower(strings.TrimSpace(host))
	switch h {
	case "localhost", "127.0.0.1", "[::1]", "::1":
		return true
	}
	return false
}

func isLoopbackListenAddr(addr string) bool {
	if addr == "" {
		return false
	}
	host, _, err := net.SplitHostPort(addr)
	if err != nil {
		host = addr
	}
	return isLoopbackHost(host)
}

// SecureCookies always returns true because Ratchet always serves HTTPS.
func (c Config) SecureCookies() bool {
	return true
}

// Validate rejects unsafe or contradictory authentication configuration.
func (c Config) Validate() error {
	if c.InstanceID != "" && !ValidInstanceID(c.InstanceID) {
		return fmt.Errorf("config: invalid RATCHET_INSTANCE_ID %q (1-64 characters of a-z, A-Z, 0-9, '.', '_' or '-', starting with a letter or digit)", c.InstanceID)
	}
	switch strings.ToLower(strings.TrimSpace(c.AuthMode)) {
	case "", "proxy", "fido", "dev":
	default:
		return fmt.Errorf("config: unknown RATCHET_AUTH_MODE %q (must be empty, \"proxy\", \"fido\", or \"dev\")", c.AuthMode)
	}

	switch strings.ToLower(strings.TrimSpace(c.ContainerRuntime)) {
	case "", "auto", "docker", "podman":
	default:
		return fmt.Errorf("config: unknown RATCHET_CONTAINER_RUNTIME %q (must be empty, \"auto\", \"docker\", or \"podman\")", c.ContainerRuntime)
	}

	switch strings.ToLower(strings.TrimSpace(c.TLSMode)) {
	case "", "selfsigned", "acme-alpn", "acme-dns", "files":
	default:
		return fmt.Errorf("config: unknown RATCHET_TLS_MODE %q (Ratchet serves HTTPS only; must be empty, \"selfsigned\", \"acme-alpn\", \"acme-dns\", or \"files\")", c.TLSMode)
	}

	switch c.EffectiveTLSMode() {
	case "acme-alpn", "acme-dns":
		raw := c.tlsDomainCandidate()
		if raw == "" {
			return fmt.Errorf("config: RATCHET_TLS_MODE=%s requires RATCHET_TLS_DOMAIN (or RATCHET_PUBLIC_URL/RATCHET_WEBAUTHN_RP_ID with a public hostname)", c.EffectiveTLSMode())
		}
		if isLoopbackHost(raw) || isIPLiteral(raw) {
			return fmt.Errorf("config: RATCHET_TLS_MODE=%s cannot use localhost or IP address %q as the ACME domain", c.EffectiveTLSMode(), raw)
		}
	case "files":
		if strings.TrimSpace(c.TLSCertFile) == "" || strings.TrimSpace(c.TLSKeyFile) == "" {
			return fmt.Errorf("config: RATCHET_TLS_MODE=files requires RATCHET_TLS_CERT_FILE and RATCHET_TLS_KEY_FILE")
		}
	}

	if err := c.validatePreview(); err != nil {
		return err
	}

	if c.MatrixEnabled {
		if err := c.ValidateMatrix(); err != nil {
			return err
		}
	}

	for _, raw := range c.ProxyProtocolTrustedCIDRs {
		s := strings.TrimSpace(raw)
		if s == "" {
			continue
		}
		if strings.Contains(s, "/") {
			if _, _, err := net.ParseCIDR(s); err != nil {
				return fmt.Errorf("config: invalid RATCHET_PROXY_PROTOCOL_TRUSTED_CIDRS entry %q: %w", s, err)
			}
		} else if net.ParseIP(s) == nil {
			return fmt.Errorf("config: invalid RATCHET_PROXY_PROTOCOL_TRUSTED_CIDRS entry %q (must be IP or CIDR)", s)
		}
	}

	if p := strings.TrimSpace(c.PublicURL); p != "" {
		u, err := url.Parse(p)
		if err != nil || u.Host == "" {
			return fmt.Errorf("config: RATCHET_PUBLIC_URL %q must be an absolute https:// origin with a host", p)
		}
		if u.Scheme != "https" {
			return fmt.Errorf("config: RATCHET_PUBLIC_URL must use https:// (Ratchet is HTTPS-only); got %q", p)
		}
		if u.Path != "" && u.Path != "/" {
			return fmt.Errorf("config: RATCHET_PUBLIC_URL must have no path; got %q", p)
		}
		if u.RawQuery != "" || u.Fragment != "" {
			return fmt.Errorf("config: RATCHET_PUBLIC_URL must have no query or fragment; got %q", p)
		}
	}

	switch c.EffectiveAuthMode() {
	case "fido":
		if strings.TrimSpace(c.DevUser) != "" {
			return fmt.Errorf("config: RATCHET_DEV_USER cannot be set when RATCHET_AUTH_MODE=fido")
		}
		if c.EffectiveOrigin() == "" && !isLoopbackListenAddr(c.ListenAddr) {
			return fmt.Errorf("config: RATCHET_AUTH_MODE=fido requires RATCHET_PUBLIC_URL or RATCHET_WEBAUTHN_ORIGIN to pin the origin/RP ID (listen addr %q is not loopback)", c.ListenAddr)
		}
	case "dev":
		if strings.TrimSpace(c.DevUser) == "" {
			return fmt.Errorf("config: RATCHET_AUTH_MODE=dev requires RATCHET_DEV_USER")
		}
	}
	return nil
}

// LoadEnvFile parses a KEY=VALUE file and calls os.Setenv ONLY for keys not
// already present in the process environment, so explicit environment variables
// always win over file-provided values. It supports full-line `#` comments, an
// optional `export ` prefix, and single- or double-quoted values.
func LoadEnvFile(path string) error {
	f, err := os.Open(path)
	if err != nil {
		return err
	}
	defer f.Close()

	sc := bufio.NewScanner(f)
	sc.Buffer(make([]byte, 0, 64*1024), 1024*1024)
	lineNo := 0
	for sc.Scan() {
		lineNo++
		line := strings.TrimSpace(sc.Text())
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		line = strings.TrimSpace(strings.TrimPrefix(line, "export "))
		key, val, ok := strings.Cut(line, "=")
		if !ok {
			continue
		}
		key = strings.TrimSpace(key)
		if key == "" {
			continue
		}
		val = strings.TrimSpace(val)
		if len(val) >= 2 {
			if (val[0] == '"' && val[len(val)-1] == '"') || (val[0] == '\'' && val[len(val)-1] == '\'') {
				val = val[1 : len(val)-1]
			}
		}
		if _, exists := os.LookupEnv(key); exists {
			continue
		}
		_ = os.Setenv(key, val)
	}
	if err := sc.Err(); err != nil {
		return fmt.Errorf("config: parse env file %q: line %d: %w", path, lineNo, err)
	}
	return nil
}

// resolveContainerHost resolves the Docker/Podman API socket or endpoint
// honoring explicit env vars, Docker contexts, and rootless Podman sockets.
func resolveContainerHost(runtime string) string {
	for _, k := range []string{"RATCHET_DOCKER_HOST", "RATCHET_CONTAINER_HOST", "DOCKER_HOST", "CONTAINER_HOST"} {
		if v := strings.TrimSpace(os.Getenv(k)); v != "" {
			return v
		}
	}
	podmanSock := findPodmanSocket()
	switch strings.ToLower(strings.TrimSpace(runtime)) {
	case "podman":
		if podmanSock != "" {
			return "unix://" + podmanSock
		}
		if xdg := strings.TrimSpace(os.Getenv("XDG_RUNTIME_DIR")); xdg != "" {
			return "unix://" + filepath.Join(xdg, "podman", "podman.sock")
		}
		return "unix://" + filepath.Join("/run/user", strconv.Itoa(os.Getuid()), "podman", "podman.sock")
	case "docker":
		if h := resolveDockerContextHost(); h != "" {
			return h
		}
		return "unix:///var/run/docker.sock"
	default:
		if h := resolveDockerContextHost(); h != "" {
			return h
		}
		if _, err := os.Stat("/var/run/docker.sock"); err == nil {
			return "unix:///var/run/docker.sock"
		}
		if podmanSock != "" {
			return "unix://" + podmanSock
		}
		return "unix:///var/run/docker.sock"
	}
}

func parseCSVList(raw string) []string {
	var out []string
	for _, p := range strings.Split(raw, ",") {
		if s := strings.TrimSpace(p); s != "" {
			out = append(out, s)
		}
	}
	return out
}

func findPodmanSocket() string {
	var candidates []string
	if xdg := strings.TrimSpace(os.Getenv("XDG_RUNTIME_DIR")); xdg != "" {
		candidates = append(candidates, filepath.Join(xdg, "podman", "podman.sock"))
	}
	uidSock := filepath.Join("/run/user", strconv.Itoa(os.Getuid()), "podman", "podman.sock")
	if len(candidates) == 0 || candidates[0] != uidSock {
		candidates = append(candidates, uidSock)
	}
	candidates = append(candidates, "/run/podman/podman.sock")
	for _, p := range candidates {
		if _, err := os.Stat(p); err == nil {
			return p
		}
	}
	return ""
}

// normalizePreviewDomain lowercases RATCHET_PREVIEW_DOMAIN and strips a
// leading wildcard ("*.") or dots, any trailing dot, and any port, so
// "*.Preview.Example.com." and "preview.example.com" configure the same
// domain. A value that is empty, an IP literal or a loopback name disables
// Pod Preview: preview hostnames are subdomains, which neither can have.
func normalizePreviewDomain(raw string) string {
	d := strings.ToLower(strings.TrimSpace(raw))
	d = strings.TrimPrefix(d, "*.")
	d = strings.Trim(d, ".")
	if strings.ContainsAny(d, "/@ \t") {
		return ""
	}
	if h, _, err := net.SplitHostPort(d); err == nil && h != "" {
		d = h
	}
	if d == "" || strings.Contains(d, ":") || isIPLiteral(d) || isLoopbackHost(d) {
		return ""
	}
	return d
}

// PreviewEnabled reports whether Pod Preview is configured.
func (c Config) PreviewEnabled() bool { return c.PreviewDomain != "" }

// PreviewWildcard returns the wildcard name every preview hostname falls
// under ("*.<preview domain>"), or "" when Pod Preview is off. It is the name
// the TLS certificate has to cover.
func (c Config) PreviewWildcard() string {
	if c.PreviewDomain == "" {
		return ""
	}
	return "*." + c.PreviewDomain
}

// validatePreview rejects preview settings that cannot work or are unsafe.
func (c Config) validatePreview() error {
	if !c.PreviewEnabled() {
		return nil
	}
	// Every preview hostname is a different subdomain, so the certificate
	// must be a wildcard, and TLS-ALPN-01 cannot issue one.
	if c.EffectiveTLSMode() == "acme-alpn" {
		return fmt.Errorf("config: RATCHET_PREVIEW_DOMAIN needs a wildcard certificate for %s, which RATCHET_TLS_MODE=acme-alpn cannot issue; use acme-dns or files (or unset RATCHET_PREVIEW_DOMAIN)", c.PreviewWildcard())
	}
	// Requests for the preview domain and everything under it go to the Pod
	// proxy, never to the app. If Ratchet's own hostname were inside it, the
	// app would be unreachable and would share a hostname space with
	// untrusted Pod pages.
	for _, host := range c.mainHostnames() {
		if host == c.PreviewDomain || strings.HasSuffix(host, "."+c.PreviewDomain) {
			return fmt.Errorf("config: RATCHET_PREVIEW_DOMAIN %q must not be, or contain, Ratchet's own hostname %q; use a separate name such as ratchet-preview.example.com", c.PreviewDomain, host)
		}
	}
	return nil
}

// mainHostnames returns every hostname configured for the main app.
func (c Config) mainHostnames() []string {
	seen := map[string]bool{}
	var out []string
	add := func(h string) {
		h = strings.Trim(strings.ToLower(strings.TrimSpace(h)), ".")
		if h != "" && !seen[h] {
			seen[h] = true
			out = append(out, h)
		}
	}
	add(c.TLSDomain)
	add(c.WebAuthnRPID)
	for _, raw := range []string{c.PublicURL, c.WebAuthnOrigin} {
		if u, err := url.Parse(strings.TrimSpace(raw)); err == nil {
			add(u.Hostname())
		}
	}
	return out
}

// TTSEnabled reports whether at least one server-side TTS backend (Gradium
// Phonon or Caramel-2) is configured.
func (c Config) TTSEnabled() bool {
	return strings.TrimSpace(c.TTSBaseURL) != "" || strings.TrimSpace(c.CaramelBaseURL) != ""
}

// EffectiveTTSDefaultVoice resolves the daemon-wide default TTS voice: an
// explicit non-"default" RATCHET_TTS_DEFAULT_VOICE when configured, "default"
// when Phonon is enabled (or no backend is configured), and
// "caramel-2-female" when Caramel-2 is the sole configured TTS backend.
func (c Config) EffectiveTTSDefaultVoice() string {
	v := strings.TrimSpace(c.TTSDefaultVoice)
	if v != "" && !strings.EqualFold(v, "default") {
		return v
	}
	if strings.TrimSpace(c.TTSBaseURL) == "" && strings.TrimSpace(c.CaramelBaseURL) != "" {
		return "caramel-2-female"
	}
	return "default"
}

func normalizeCaramelTone(raw string) string {
	switch t := strings.ToLower(strings.TrimSpace(raw)); t {
	case "normal", "thinking", "happy", "excited", "serious", "shout":
		return t
	default:
		return "normal"
	}
}

func parseCaramelGain(raw string, stream bool) float64 {
	def := 1.0
	if stream {
		def = 2.0
	}
	v := strings.TrimSpace(raw)
	if v == "" {
		return def
	}
	f, err := strconv.ParseFloat(v, 64)
	if err != nil || math.IsNaN(f) || math.IsInf(f, 0) {
		return def
	}
	if f < 0.05 {
		return 0.05
	}
	if f > 8.0 {
		return 8.0
	}
	return f
}

func parseCaramelSteps(raw string) int {
	v := strings.TrimSpace(raw)
	if v == "" {
		return 0
	}
	n, err := strconv.Atoi(v)
	if err != nil || n <= 0 {
		return 0
	}
	if n < 2 {
		return 2
	}
	if n > 32 {
		return 32
	}
	return n
}
