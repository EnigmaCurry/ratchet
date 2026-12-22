// Package mcpclient implements a lightweight command-line Model Context
// Protocol (MCP) client supporting stdio and Streamable HTTP transports,
// Pod/Bot layered mcp.json configs, ${VAR} expansion with redaction, local
// JSON Schema validation, and safe external-output framing.
package mcpclient

import (
	"bufio"
	"bytes"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"sync"
)

const (
	// DefaultConfigPath is the default Pod-wide MCP server configuration file.
	DefaultConfigPath = "/workspace/mcp.json"

	// DefaultBotsDir is the Ratchet per-bot workspace directory root.
	DefaultBotsDir = "/workspace/bots"

	// TransportStdio runs a local MCP server subprocess over stdin/stdout.
	TransportStdio = "stdio"

	// TransportHTTP connects to a Streamable HTTP MCP server endpoint.
	TransportHTTP = "http"

	maxConfigBytes = 2 << 20 // 2 MiB
	maxDotenvBytes = 1 << 20 // 1 MiB
)

// ServerConfig is one entry inside mcpServers in mcp.json.
type ServerConfig struct {
	Description string            `json:"description,omitempty"`
	Type        string            `json:"type,omitempty"`
	Transport   string            `json:"transport,omitempty"`
	Command     string            `json:"command,omitempty"`
	Args        []string          `json:"args,omitempty"`
	Env         map[string]string `json:"env,omitempty"`
	Cwd         string            `json:"cwd,omitempty"`
	URL         string            `json:"url,omitempty"`
	Headers     map[string]string `json:"headers,omitempty"`
	Disabled    bool              `json:"disabled,omitempty"`
}

// ResolvedServer is a merged Pod/Bot server entry before ${VAR} expansion.
type ResolvedServer struct {
	Name        string
	Transport   string
	Description string
	Source      string // "pod" or "bot"
	Disabled    bool

	Command string
	Args    []string
	Env     map[string]string
	Cwd     string
	URL     string
	Headers map[string]string
}

// ExpandedServer is a ResolvedServer with ${VAR} expanded in env and headers.
type ExpandedServer struct {
	ResolvedServer
	Env     map[string]string
	Headers map[string]string
}

// Config holds the merged Pod and Bot MCP server definitions.
type Config struct {
	PodConfigPath string
	BotConfigPath string
	BotName       string
	Servers       map[string]ResolvedServer
}

// LoadOptions controls how Pod and Bot mcp.json files are discovered.
type LoadOptions struct {
	ConfigPath    string
	BotConfigPath string
	BotName       string
	BotsDir       string
}

// ValidateBotName ensures a bot name cannot escape /workspace/bots/<name>.
func ValidateBotName(name string) error {
	if name == "" {
		return nil
	}
	if strings.ContainsAny(name, "/\\\x00") || name == "." || name == ".." || strings.Contains(name, "..") {
		return &UsageConfigError{Msg: fmt.Sprintf("invalid bot name %q", name)}
	}
	return nil
}

// LoadConfig loads and layers the Pod mcp.json and optional per-bot mcp.json.
// Missing config files are treated as empty; malformed JSON or invalid entries
// return a UsageConfigError.
func LoadConfig(opts LoadOptions) (*Config, error) {
	podPath := strings.TrimSpace(opts.ConfigPath)
	if podPath == "" {
		podPath = DefaultConfigPath
	}
	botName := strings.TrimSpace(opts.BotName)
	if err := ValidateBotName(botName); err != nil {
		return nil, err
	}
	botPath := strings.TrimSpace(opts.BotConfigPath)
	if botPath == "" && botName != "" {
		botsDir := strings.TrimSpace(opts.BotsDir)
		if botsDir == "" {
			botsDir = DefaultBotsDir
		}
		botPath = filepath.Join(botsDir, botName, "mcp.json")
	}

	cfg := &Config{
		PodConfigPath: podPath,
		BotConfigPath: botPath,
		BotName:       botName,
		Servers:       make(map[string]ResolvedServer),
	}

	podEntries, err := readConfigFile(podPath)
	if err != nil {
		return nil, err
	}
	for name, raw := range podEntries {
		srv, err := parseServerEntry(name, raw, "pod")
		if err != nil {
			return nil, fmt.Errorf("%s: %w", podPath, err)
		}
		cfg.Servers[name] = srv
	}

	if botPath != "" {
		botEntries, err := readConfigFile(botPath)
		if err != nil {
			return nil, err
		}
		for name, raw := range botEntries {
			srv, err := parseServerEntry(name, raw, "bot")
			if err != nil {
				return nil, fmt.Errorf("%s: %w", botPath, err)
			}
			// A bot entry completely replaces any Pod entry of the same name.
			// If the bot disables it (disabled: true or null), keep the
			// disabled marker so callers get a clear "disabled" message.
			cfg.Servers[name] = srv
		}
	}

	return cfg, nil
}

// List returns servers sorted by name. Disabled servers are omitted unless
// includeDisabled is true.
func (c *Config) List(includeDisabled bool) []ResolvedServer {
	out := make([]ResolvedServer, 0, len(c.Servers))
	for _, s := range c.Servers {
		if s.Disabled && !includeDisabled {
			continue
		}
		out = append(out, s)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	return out
}

// Get returns the active server named name or a UsageConfigError.
func (c *Config) Get(name string) (ResolvedServer, error) {
	srv, ok := c.Servers[name]
	if !ok {
		return ResolvedServer{}, &UsageConfigError{
			Msg: fmt.Sprintf("unknown MCP server %q (run `servers` to list configured servers)", name),
		}
	}
	if srv.Disabled {
		return ResolvedServer{}, &UsageConfigError{
			Msg: fmt.Sprintf("MCP server %q is disabled (source: %s)", name, srv.Source),
		}
	}
	return srv, nil
}

type rawConfigFile struct {
	MCPServers map[string]json.RawMessage `json:"mcpServers"`
}

func readConfigFile(path string) (map[string]json.RawMessage, error) {
	f, err := os.Open(path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, nil
		}
		return nil, &UsageConfigError{Msg: fmt.Sprintf("open config %s: %v", path, err)}
	}
	defer f.Close()

	data, err := io.ReadAll(io.LimitReader(f, maxConfigBytes+1))
	if err != nil {
		return nil, &UsageConfigError{Msg: fmt.Sprintf("read config %s: %v", path, err)}
	}
	if len(data) > maxConfigBytes {
		return nil, &UsageConfigError{Msg: fmt.Sprintf("config %s exceeds %d bytes", path, maxConfigBytes)}
	}
	if len(bytes.TrimSpace(data)) == 0 {
		return nil, nil
	}

	var parsed rawConfigFile
	dec := json.NewDecoder(bytes.NewReader(data))
	if err := dec.Decode(&parsed); err != nil {
		return nil, &UsageConfigError{Msg: fmt.Sprintf("parse config %s: %v", path, err)}
	}
	return parsed.MCPServers, nil
}

func parseServerEntry(name string, raw json.RawMessage, source string) (ResolvedServer, error) {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) {
		return ResolvedServer{
			Name:     name,
			Source:   source,
			Disabled: true,
		}, nil
	}
	var sc ServerConfig
	if err := json.Unmarshal(trimmed, &sc); err != nil {
		return ResolvedServer{}, &UsageConfigError{
			Msg: fmt.Sprintf("server %q: invalid JSON: %v", name, err),
		}
	}
	if sc.Disabled {
		return ResolvedServer{
			Name:        name,
			Description: strings.TrimSpace(sc.Description),
			Source:      source,
			Disabled:    true,
		}, nil
	}

	transport, err := resolveTransport(name, sc)
	if err != nil {
		return ResolvedServer{}, err
	}

	argsCopy := make([]string, len(sc.Args))
	copy(argsCopy, sc.Args)
	envCopy := make(map[string]string, len(sc.Env))
	for k, v := range sc.Env {
		envCopy[k] = v
	}
	headersCopy := make(map[string]string, len(sc.Headers))
	for k, v := range sc.Headers {
		headersCopy[k] = v
	}

	return ResolvedServer{
		Name:        name,
		Transport:   transport,
		Description: strings.TrimSpace(sc.Description),
		Source:      source,
		Command:     strings.TrimSpace(sc.Command),
		Args:        argsCopy,
		Env:         envCopy,
		Cwd:         strings.TrimSpace(sc.Cwd),
		URL:         strings.TrimSpace(sc.URL),
		Headers:     headersCopy,
	}, nil
}

func resolveTransport(name string, sc ServerConfig) (string, error) {
	explicit := strings.ToLower(strings.TrimSpace(sc.Type))
	if explicit == "" {
		explicit = strings.ToLower(strings.TrimSpace(sc.Transport))
	}
	hasCmd := strings.TrimSpace(sc.Command) != ""
	hasURL := strings.TrimSpace(sc.URL) != ""

	if hasCmd && hasURL {
		return "", &UsageConfigError{
			Msg: fmt.Sprintf("server %q: cannot set both \"command\" and \"url\"", name),
		}
	}

	switch explicit {
	case "":
		if hasCmd {
			return TransportStdio, nil
		}
		if hasURL {
			return TransportHTTP, nil
		}
		return "", &UsageConfigError{
			Msg: fmt.Sprintf("server %q: must set \"command\" (stdio) or \"url\" (http)", name),
		}
	case "stdio":
		if !hasCmd {
			return "", &UsageConfigError{
				Msg: fmt.Sprintf("server %q: stdio transport requires \"command\"", name),
			}
		}
		return TransportStdio, nil
	case "http", "streamable-http", "streamable_http":
		if !hasURL {
			return "", &UsageConfigError{
				Msg: fmt.Sprintf("server %q: http transport requires \"url\"", name),
			}
		}
		return TransportHTTP, nil
	case "sse":
		return "", &UsageConfigError{
			Msg: fmt.Sprintf("server %q: legacy HTTP+SSE transport is not supported; use Streamable HTTP (\"url\")", name),
		}
	default:
		return "", &UsageConfigError{
			Msg: fmt.Sprintf("server %q: unsupported transport %q (supported: stdio, http)", name, explicit),
		}
	}
}

// EnvLookup resolves an environment variable by name.
type EnvLookup func(key string) (string, bool)

// BuildEnvLookup builds a layered lookup function checking processEnv first,
// then each dotenv file in order (earlier files win). Missing dotenv files are
// ignored silently; malformed dotenv files return a UsageConfigError.
func BuildEnvLookup(processEnv EnvLookup, dotenvPaths []string) (EnvLookup, error) {
	if processEnv == nil {
		processEnv = os.LookupEnv
	}
	var layers []map[string]string
	seen := make(map[string]bool, len(dotenvPaths))
	for _, p := range dotenvPaths {
		p = strings.TrimSpace(p)
		if p == "" {
			continue
		}
		clean := filepath.Clean(p)
		if seen[clean] {
			continue
		}
		seen[clean] = true
		vals, err := parseDotenvFile(clean)
		if err != nil {
			return nil, err
		}
		if len(vals) > 0 {
			layers = append(layers, vals)
		}
	}
	return func(key string) (string, bool) {
		if v, ok := processEnv(key); ok {
			return v, true
		}
		for _, layer := range layers {
			if v, ok := layer[key]; ok {
				return v, true
			}
		}
		return "", false
	}, nil
}

// DefaultDotenvPaths returns the dotenv search order for a loaded Config:
// optional explicit envFile, then bot .env, then pod .env.
func DefaultDotenvPaths(cfg *Config, explicitEnvFile string) []string {
	var paths []string
	if strings.TrimSpace(explicitEnvFile) != "" {
		paths = append(paths, explicitEnvFile)
	}
	if cfg != nil && cfg.BotConfigPath != "" {
		paths = append(paths, filepath.Join(filepath.Dir(cfg.BotConfigPath), ".env"))
	}
	if cfg != nil && cfg.PodConfigPath != "" {
		paths = append(paths, filepath.Join(filepath.Dir(cfg.PodConfigPath), ".env"))
	}
	return paths
}

var varRefRe = regexp.MustCompile(`\$\{([A-Za-z_][A-Za-z0-9_]*)\}`)

// ExpandServer expands ${VAR} references in env values and HTTP headers,
// registering every expanded secret value and sensitive header with redactor.
func ExpandServer(srv ResolvedServer, lookup EnvLookup, redactor *Redactor) (ExpandedServer, error) {
	if lookup == nil {
		lookup = os.LookupEnv
	}
	out := ExpandedServer{
		ResolvedServer: srv,
		Env:            make(map[string]string, len(srv.Env)),
		Headers:        make(map[string]string, len(srv.Headers)),
	}

	envKeys := make([]string, 0, len(srv.Env))
	for k := range srv.Env {
		envKeys = append(envKeys, k)
	}
	sort.Strings(envKeys)
	for _, k := range envKeys {
		expanded, err := expandVars(srv.Name, "env."+k, srv.Env[k], lookup, redactor, isSensitiveName(k))
		if err != nil {
			return ExpandedServer{}, err
		}
		out.Env[k] = expanded
		if isSensitiveName(k) && expanded != "" && redactor != nil {
			redactor.Add(expanded)
		}
	}

	headerKeys := make([]string, 0, len(srv.Headers))
	for k := range srv.Headers {
		headerKeys = append(headerKeys, k)
	}
	sort.Strings(headerKeys)
	for _, k := range headerKeys {
		sensitive := isSensitiveHeader(k)
		expanded, err := expandVars(srv.Name, "headers."+k, srv.Headers[k], lookup, redactor, sensitive)
		if err != nil {
			return ExpandedServer{}, err
		}
		out.Headers[k] = expanded
		if sensitive && expanded != "" && redactor != nil {
			registerSensitiveHeaderValue(expanded, redactor)
		}
	}

	if srv.URL != "" && redactor != nil {
		registerURLSecrets(srv.URL, redactor)
	}

	return out, nil
}

// registerSensitiveHeaderValue registers a sensitive HTTP header value and any
// embedded Bearer or Basic credential tokens with redactor.
func registerSensitiveHeaderValue(val string, redactor *Redactor) {
	if redactor == nil || val == "" {
		return
	}
	redactor.Add(val)
	parts := strings.Fields(val)
	if len(parts) != 2 || parts[1] == "" {
		return
	}
	switch strings.ToLower(parts[0]) {
	case "bearer":
		redactor.Add(parts[1])
	case "basic":
		redactor.Add(parts[1])
		if decoded, err := decodeBasicCredentials(parts[1]); err == nil && decoded != "" {
			redactor.Add(decoded)
			if _, pass, ok := strings.Cut(decoded, ":"); ok && pass != "" {
				redactor.Add(pass)
			}
		}
	}
}

func decodeBasicCredentials(b64 string) (string, error) {
	if b, err := base64.StdEncoding.DecodeString(b64); err == nil {
		return string(b), nil
	}
	b, err := base64.RawStdEncoding.DecodeString(b64)
	if err != nil {
		return "", err
	}
	return string(b), nil
}

// registerURLSecrets registers URL userinfo (raw percent-encoded and decoded
// username:password / password) and sensitive query parameter values (both raw
// percent-encoded and decoded) from rawURL with redactor.
func registerURLSecrets(rawURL string, redactor *Redactor) {
	if redactor == nil || rawURL == "" {
		return
	}
	// Register raw percent-encoded userinfo and password before URL decoding.
	if idx := strings.Index(rawURL, "://"); idx >= 0 {
		rest := rawURL[idx+3:]
		authEnd := strings.IndexAny(rest, "/?#")
		authority := rest
		if authEnd >= 0 {
			authority = rest[:authEnd]
		}
		if at := strings.LastIndexByte(authority, '@'); at > 0 {
			rawUserInfo := authority[:at]
			if rawUserInfo != "" {
				redactor.Add(rawUserInfo)
			}
			if _, rawPass, ok := strings.Cut(rawUserInfo, ":"); ok && rawPass != "" {
				redactor.Add(rawPass)
			}
		}
	}

	u, err := url.Parse(rawURL)
	if err != nil {
		return
	}
	if u.User != nil {
		if ui := u.User.String(); ui != "" {
			redactor.Add(ui)
		}
		if pass, ok := u.User.Password(); ok && pass != "" {
			redactor.Add(pass)
			if esc := url.QueryEscape(pass); esc != "" {
				redactor.Add(esc)
			}
			if user := u.User.Username(); user != "" {
				redactor.Add(user + ":" + pass)
			}
		}
	}
	for k, vals := range u.Query() {
		if !isSensitiveName(k) {
			continue
		}
		for _, v := range vals {
			if v != "" {
				redactor.Add(v)
			}
		}
	}
	// Also scan RawQuery so percent-encoded query secrets are redacted verbatim.
	if u.RawQuery != "" {
		for _, pair := range strings.FieldsFunc(u.RawQuery, func(r rune) bool { return r == '&' || r == ';' }) {
			rawKey, rawVal, ok := strings.Cut(pair, "=")
			if !ok || rawVal == "" {
				continue
			}
			decKey, _ := url.QueryUnescape(rawKey)
			if isSensitiveName(rawKey) || isSensitiveName(decKey) {
				redactor.Add(rawVal)
			}
		}
	}
}

func expandVars(serverName, field, raw string, lookup EnvLookup, redactor *Redactor, sensitiveField bool) (string, error) {
	var missing []string
	var empty []string
	expanded := varRefRe.ReplaceAllStringFunc(raw, func(match string) string {
		m := varRefRe.FindStringSubmatch(match)
		if len(m) != 2 {
			return match
		}
		varName := m[1]
		val, ok := lookup(varName)
		if !ok {
			missing = append(missing, varName)
			return ""
		}
		if val == "" && (sensitiveField || isSensitiveName(varName)) {
			empty = append(empty, varName)
			return ""
		}
		if redactor != nil && val != "" {
			if len(val) >= 4 || sensitiveField || isSensitiveName(varName) {
				redactor.Add(val)
			}
		}
		return val
	})
	if len(missing) > 0 {
		return "", &UsageConfigError{
			Msg: fmt.Sprintf("server %q (%s): environment variable %s is not set (add it to /workspace/.env with request_secret_env or set it in the environment)",
				serverName, field, strings.Join(uniqueStrings(missing), ", ")),
		}
	}
	if len(empty) > 0 {
		return "", &UsageConfigError{
			Msg: fmt.Sprintf("server %q (%s): environment variable %s is empty",
				serverName, field, strings.Join(uniqueStrings(empty), ", ")),
		}
	}
	return expanded, nil
}

func uniqueStrings(in []string) []string {
	seen := make(map[string]bool, len(in))
	out := make([]string, 0, len(in))
	for _, s := range in {
		if !seen[s] {
			seen[s] = true
			out = append(out, s)
		}
	}
	return out
}

func isSensitiveHeader(name string) bool {
	lower := strings.ToLower(strings.TrimSpace(name))
	if lower == "authorization" || lower == "proxy-authorization" || lower == "cookie" || lower == "set-cookie" {
		return true
	}
	return isSensitiveName(lower)
}

func isSensitiveName(name string) bool {
	lower := strings.ToLower(name)
	for _, kw := range []string{"token", "secret", "key", "pass", "auth", "cred", "cookie", "bearer"} {
		if strings.Contains(lower, kw) {
			return true
		}
	}
	return false
}

// Redactor replaces registered secret values with [REDACTED].
type Redactor struct {
	mu      sync.RWMutex
	secrets []string
	seen    map[string]bool
}

// NewRedactor creates an empty secret redactor.
func NewRedactor() *Redactor {
	return &Redactor{seen: make(map[string]bool)}
}

// Add registers a secret value to redact from all logs and errors.
func (r *Redactor) Add(secret string) {
	if r == nil || secret == "" {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.seen[secret] {
		return
	}
	r.seen[secret] = true
	r.secrets = append(r.secrets, secret)
	sort.Slice(r.secrets, func(i, j int) bool {
		if len(r.secrets[i]) != len(r.secrets[j]) {
			return len(r.secrets[i]) > len(r.secrets[j])
		}
		return r.secrets[i] < r.secrets[j]
	})
}

// Redact replaces every registered secret in s with [REDACTED].
func (r *Redactor) Redact(s string) string {
	if r == nil || s == "" {
		return s
	}
	r.mu.RLock()
	secrets := make([]string, len(r.secrets))
	copy(secrets, r.secrets)
	r.mu.RUnlock()

	for _, sec := range secrets {
		if sec != "" && strings.Contains(s, sec) {
			s = strings.ReplaceAll(s, sec, "[REDACTED]")
		}
	}
	return s
}

var dotenvAssignRe = regexp.MustCompile(`^[ \t]*(?:export[ \t]+)?([A-Za-z_][A-Za-z0-9_]*)[ \t]*=(.*)$`)

// parseDotenvFile reads a .env file into a key-value map. Missing files return
// nil, nil. Syntax errors never echo raw file contents so secrets never leak.
func parseDotenvFile(path string) (map[string]string, error) {
	f, err := os.Open(path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, nil
		}
		return nil, &UsageConfigError{Msg: fmt.Sprintf("open env file %s: %v", path, err)}
	}
	defer f.Close()

	data, err := io.ReadAll(io.LimitReader(f, maxDotenvBytes+1))
	if err != nil {
		return nil, &UsageConfigError{Msg: fmt.Sprintf("read env file %s: %v", path, err)}
	}
	if len(data) > maxDotenvBytes {
		return nil, &UsageConfigError{Msg: fmt.Sprintf("env file %s exceeds %d bytes", path, maxDotenvBytes)}
	}
	if bytes.IndexByte(data, 0) >= 0 {
		return nil, &UsageConfigError{Msg: fmt.Sprintf("env file %s contains NUL bytes", path)}
	}

	out := make(map[string]string)
	sc := bufio.NewScanner(bytes.NewReader(data))
	sc.Buffer(make([]byte, 64*1024), maxDotenvBytes)
	lineNum := 0
	for sc.Scan() {
		lineNum++
		line := strings.TrimSuffix(sc.Text(), "\r")
		trimmed := strings.TrimSpace(line)
		if trimmed == "" || strings.HasPrefix(trimmed, "#") {
			continue
		}
		m := dotenvAssignRe.FindStringSubmatch(line)
		if m == nil {
			return nil, &UsageConfigError{Msg: fmt.Sprintf("env file %s: invalid syntax on line %d", path, lineNum)}
		}
		key := m[1]
		val, err := parseDotenvValue(strings.TrimSpace(m[2]))
		if err != nil {
			return nil, &UsageConfigError{Msg: fmt.Sprintf("env file %s: line %d: %v", path, lineNum, err)}
		}
		out[key] = val
	}
	if err := sc.Err(); err != nil {
		return nil, &UsageConfigError{Msg: fmt.Sprintf("scan env file %s: %v", path, err)}
	}
	return out, nil
}

func parseDotenvValue(raw string) (string, error) {
	if raw == "" {
		return "", nil
	}
	switch raw[0] {
	case '\'':
		end := strings.IndexByte(raw[1:], '\'')
		if end < 0 {
			return "", errors.New("unclosed single quote")
		}
		return raw[1 : 1+end], nil
	case '"':
		var b strings.Builder
		escaped := false
		for i := 1; i < len(raw); i++ {
			c := raw[i]
			if escaped {
				switch c {
				case 'n':
					b.WriteByte('\n')
				case 'r':
					b.WriteByte('\r')
				case 't':
					b.WriteByte('\t')
				case '"', '\\', '$':
					b.WriteByte(c)
				default:
					b.WriteByte('\\')
					b.WriteByte(c)
				}
				escaped = false
				continue
			}
			if c == '\\' {
				escaped = true
				continue
			}
			if c == '"' {
				return b.String(), nil
			}
			b.WriteByte(c)
		}
		return "", errors.New("unclosed double quote")
	default:
		// Strip trailing inline comment preceded by whitespace.
		for i := 0; i < len(raw); i++ {
			if raw[i] == '#' && i > 0 && (raw[i-1] == ' ' || raw[i-1] == '\t') {
				return strings.TrimSpace(raw[:i]), nil
			}
		}
		return raw, nil
	}
}
