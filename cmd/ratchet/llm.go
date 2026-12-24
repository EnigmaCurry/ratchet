package main

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"sort"
	"strings"
	"time"

	"github.com/EnigmaCurry/ratchet/internal/config"
	"github.com/EnigmaCurry/ratchet/internal/llm"
	"github.com/EnigmaCurry/ratchet/internal/model"
	"github.com/EnigmaCurry/ratchet/internal/secrets"
	"github.com/EnigmaCurry/ratchet/internal/server"
	"github.com/EnigmaCurry/ratchet/internal/store"
	"github.com/google/uuid"
)

// runLLM implements `ratchet llm <list|add-endpoint|add-model|set-default|test>`.
// API keys are ONLY accepted from a file (--api-key-file) or stdin (--api-key-stdin),
// never as command-line arguments.
func runLLM(args []string) int {
	return executeLLM(args, os.Stdin, os.Stdout, os.Stderr)
}

func executeLLM(args []string, in io.Reader, out, errOut io.Writer) int {
	if len(args) == 0 {
		printLLMUsage(errOut)
		return 2
	}
	for _, a := range args {
		if a == "--api-key" || a == "-api-key" || strings.HasPrefix(a, "--api-key=") || strings.HasPrefix(a, "-api-key=") {
			fmt.Fprintln(errOut, "ratchet llm: passing API keys on the command line (--api-key) is forbidden; use --api-key-file PATH or --api-key-stdin")
			return 2
		}
	}
	switch args[0] {
	case "help", "-h", "--help":
		printLLMUsage(out)
		return 0
	case "list":
		return runLLMList(args[1:], out, errOut)
	case "add-endpoint":
		return runLLMAddEndpoint(args[1:], in, out, errOut)
	case "add-model":
		return runLLMAddModel(args[1:], out, errOut)
	case "set-default":
		return runLLMSetDefault(args[1:], out, errOut)
	case "test":
		return runLLMTest(args[1:], out, errOut)
	case "grant":
		return runLLMGrant(args[1:], out, errOut)
	case "revoke":
		return runLLMRevoke(args[1:], out, errOut)
	case "grants":
		return runLLMGrants(args[1:], out, errOut)
	case "usage":
		return runLLMUsage(args[1:], out, errOut)
	default:
		fmt.Fprintf(errOut, "ratchet llm: unknown subcommand %q\n", args[0])
		printLLMUsage(errOut)
		return 2
	}
}

func printLLMUsage(w io.Writer) {
	fmt.Fprintln(w, `Usage: ratchet [--env-file PATH] llm <command> [flags]

Commands:
  list           List a user's LLM endpoints, models, and account default
  add-endpoint   Add an OpenAI-compatible LLM endpoint (key via --api-key-file or --api-key-stdin, never argv)
  add-model      Add a model under an endpoint (optionally --set-default)
  set-default    Set a user's default LLM model
  test           Run completion + tool-calling (+ optional --vision) probe on a saved model
  grant          Share an admin-owned model with a user or --all-users (optional --budget)
  revoke         Revoke a user's grant on an admin-owned model
  grants         List active grants and budgets on an admin's shared model(s)
  usage          Show token usage (own usage, or --shared for grantee usage on your models)`)
}

func openLLMCLIStoreAndSealer(cfg config.Config) (*store.SQLiteStore, *secrets.Sealer, error) {
	if err := os.MkdirAll(cfg.DataDir, 0o755); err != nil {
		return nil, nil, fmt.Errorf("create data dir %q: %w", cfg.DataDir, err)
	}
	st, err := store.Open(cfg.DBPath)
	if err != nil {
		return nil, nil, fmt.Errorf("open store %q: %w", cfg.DBPath, err)
	}
	return withLLMCLISealer(cfg, st)
}

// openLLMCLIStoreToRead is openLLMCLIStoreAndSealer for a command that changes nothing.
func openLLMCLIStoreToRead(cfg config.Config) (*store.SQLiteStore, error) {
	st, err := openStoreToRead(cfg.DBPath)
	if errors.Is(err, os.ErrNotExist) {
		return nil, fmt.Errorf("no database %q yet: start the server first", cfg.DBPath)
	}
	if err != nil {
		return nil, fmt.Errorf("open store %q: %w", cfg.DBPath, err)
	}
	st, _, err = withLLMCLISealer(cfg, st)
	return st, err
}

func withLLMCLISealer(cfg config.Config, st *store.SQLiteStore) (*store.SQLiteStore, *secrets.Sealer, error) {
	sealer := secrets.NewFileSealer(cfg.SecretsKeyFile)
	sealer.SetHasSealedDataCheck(func() (bool, error) {
		return st.HasSealedLLMEndpoints(context.Background())
	})
	if err := sealer.VerifyKeyIfSealed(); err != nil {
		_ = st.Close()
		return nil, nil, err
	}
	return st, sealer, nil
}

func resolveLLMCLIUser(ctx context.Context, st *store.SQLiteStore, cfg config.Config, target string, ensureAdmin bool) (model.User, error) {
	target = strings.TrimSpace(target)
	if target == "" {
		if cfg.EffectiveAuthMode() == "dev" && strings.TrimSpace(cfg.DevUser) != "" {
			target = strings.TrimSpace(cfg.DevUser)
		} else {
			u, err := st.GetFirstActiveAdmin(ctx)
			if err != nil {
				return model.User{}, fmt.Errorf("no active admin user found (pass --user NAME or enroll first): %w", err)
			}
			return u, nil
		}
	}
	if u, err := st.GetUser(ctx, target); err == nil {
		return u, nil
	}
	if u, err := st.GetUserByUsername(ctx, target); err == nil {
		return u, nil
	}
	if ensureAdmin {
		return st.EnsureUser(ctx, target, target, model.UserRoleAdmin)
	}
	return model.User{}, fmt.Errorf("user %q not found (pass --ensure-admin to create an admin account for headless/dev seeding)", target)
}

const maxCLISecretFileBytes = 64 * 1024

func readRegularBoundedFile(path string, maxBytes int64) ([]byte, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	fi, err := f.Stat()
	if err != nil {
		return nil, err
	}
	if !fi.Mode().IsRegular() {
		return nil, fmt.Errorf("%q is not a regular file", path)
	}
	if fi.Size() > maxBytes {
		return nil, fmt.Errorf("%q exceeds maximum size of %d bytes", path, maxBytes)
	}
	raw, err := io.ReadAll(io.LimitReader(f, maxBytes+1))
	if err != nil {
		return nil, err
	}
	if int64(len(raw)) > maxBytes {
		return nil, fmt.Errorf("%q exceeds maximum size of %d bytes", path, maxBytes)
	}
	return raw, nil
}

func readSecretFromFileOrStdin(filePath string, fromStdin bool, in io.Reader) (string, error) {
	if filePath != "" && fromStdin {
		return "", fmt.Errorf("specify at most one of --api-key-file or --api-key-stdin")
	}
	var raw []byte
	var err error
	if filePath != "" {
		raw, err = readRegularBoundedFile(filePath, maxCLISecretFileBytes)
		if err != nil {
			return "", fmt.Errorf("read api key file: %w", err)
		}
	} else if fromStdin {
		raw, err = io.ReadAll(io.LimitReader(in, maxCLISecretFileBytes+1))
		if err != nil {
			return "", fmt.Errorf("read api key from stdin: %w", err)
		}
		if int64(len(raw)) > maxCLISecretFileBytes {
			return "", fmt.Errorf("api key from stdin exceeds maximum size of %d bytes", maxCLISecretFileBytes)
		}
	} else {
		return "", nil
	}
	key := strings.TrimSpace(string(raw))
	if len(key) >= 7 && strings.EqualFold(key[:7], "bearer ") {
		key = strings.TrimSpace(key[7:])
	}
	return key, nil
}

func readHeadersFile(path string) (map[string]string, []string, error) {
	if strings.TrimSpace(path) == "" {
		return nil, nil, nil
	}
	raw, err := readRegularBoundedFile(path, maxCLISecretFileBytes)
	if err != nil {
		return nil, nil, fmt.Errorf("read headers file: %w", err)
	}
	out := map[string]string{}
	sc := bufio.NewScanner(strings.NewReader(string(raw)))
	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		k, v, ok := strings.Cut(line, ":")
		if !ok {
			continue
		}
		k = strings.TrimSpace(k)
		v = strings.TrimSpace(v)
		if k == "" || v == "" {
			continue
		}
		if strings.EqualFold(k, "Host") || strings.EqualFold(k, "Content-Length") || strings.EqualFold(k, "Authorization") {
			continue
		}
		out[k] = v
	}
	if err := sc.Err(); err != nil {
		return nil, nil, err
	}
	if len(out) == 0 {
		return nil, nil, nil
	}
	names := make([]string, 0, len(out))
	for k := range out {
		names = append(names, k)
	}
	sort.Strings(names)
	return out, names, nil
}

func runLLMList(args []string, out, errOut io.Writer) int {
	fs := flag.NewFlagSet("llm list", flag.ContinueOnError)
	userFlag := fs.String("user", "", "User ID or username (default: first active admin or dev user)")
	asJSON := fs.Bool("json", false, "Output JSON")
	fs.SetOutput(errOut)
	if err := fs.Parse(args); err != nil {
		return 2
	}
	cfg := config.FromEnv()
	ctx := context.Background()
	st, err := openLLMCLIStoreToRead(cfg)
	if err != nil {
		fmt.Fprintf(errOut, "ratchet llm list: %v\n", err)
		return 1
	}
	defer st.Close()

	u, err := resolveLLMCLIUser(ctx, st, cfg, *userFlag, false)
	if err != nil {
		fmt.Fprintf(errOut, "ratchet llm list: %v\n", err)
		return 1
	}
	eps, err := st.ListLLMEndpointsByOwner(ctx, u.ID)
	if err != nil {
		fmt.Fprintf(errOut, "ratchet llm list: %v\n", err)
		return 1
	}
	models, err := st.ListLLMModelsByOwner(ctx, u.ID)
	if err != nil {
		fmt.Fprintf(errOut, "ratchet llm list: %v\n", err)
		return 1
	}
	var defID string
	if us, uerr := st.GetUserSettings(ctx, u.ID); uerr == nil && us != nil {
		defID = us.DefaultLLMModelID
	}
	if *asJSON {
		enc := json.NewEncoder(out)
		enc.SetIndent("", "  ")
		_ = enc.Encode(map[string]any{
			"user_id":              u.ID,
			"username":             u.Username,
			"default_llm_model_id": defID,
			"endpoints":            eps,
			"models":               models,
		})
		return 0
	}
	fmt.Fprintf(out, "User: %s (%s)\nDefault model ID: %s\n\nEndpoints (%d):\n", u.Username, u.ID, defID, len(eps))
	for _, ep := range eps {
		keyDesc := "no key"
		if ep.HasAPIKey {
			keyDesc = ep.APIKeyHint
		}
		fmt.Fprintf(out, "  - %s  name=%q  url=%s  key=%s  enabled=%v\n", ep.ID, ep.Name, ep.BaseURL, keyDesc, ep.Enabled)
	}
	fmt.Fprintf(out, "\nModels (%d):\n", len(models))
	for _, m := range models {
		defTag := ""
		if m.ID == defID {
			defTag = " [DEFAULT]"
		}
		fmt.Fprintf(out, "  - %s  endpoint=%s  model_id=%q  display=%q  ctx=%d  max_tok=%d  enabled=%v%s\n",
			m.ID, m.EndpointID, m.ModelID, m.DisplayName, m.ContextWindow, m.MaxTokens, m.Enabled, defTag)
	}
	return 0
}

func runLLMAddEndpoint(args []string, in io.Reader, out, errOut io.Writer) int {
	fs := flag.NewFlagSet("llm add-endpoint", flag.ContinueOnError)
	userFlag := fs.String("user", "", "User ID or username (default: first active admin or dev user)")
	ensureAdmin := fs.Bool("ensure-admin", false, "Create admin user if --user does not exist yet (for headless/dev seeding)")
	name := fs.String("name", "", "Endpoint display name (required)")
	baseURL := fs.String("base-url", "", "OpenAI-compatible base URL ending in /v1 (required)")
	apiKeyFile := fs.String("api-key-file", "", "Path to file containing API key (never pass keys in argv)")
	apiKeyStdin := fs.Bool("api-key-stdin", false, "Read API key from stdin")
	headersFile := fs.String("headers-file", "", "Optional path to file containing 'Header-Name: value' lines")
	maxConc := fs.Int("max-concurrent", 0, "Max concurrent requests (0 = auto, 1..64)")
	asJSON := fs.Bool("json", false, "Output JSON")
	fs.SetOutput(errOut)
	if err := fs.Parse(args); err != nil {
		return 2
	}
	if strings.TrimSpace(*name) == "" || strings.TrimSpace(*baseURL) == "" {
		fmt.Fprintln(errOut, "ratchet llm add-endpoint: --name and --base-url are required")
		return 2
	}
	if *maxConc < 0 || *maxConc > 64 {
		fmt.Fprintln(errOut, "ratchet llm add-endpoint: --max-concurrent must be between 0 and 64")
		return 2
	}

	rawKey, err := readSecretFromFileOrStdin(*apiKeyFile, *apiKeyStdin, in)
	if err != nil {
		fmt.Fprintf(errOut, "ratchet llm add-endpoint: %v\n", err)
		return 2
	}
	headers, headerNames, err := readHeadersFile(*headersFile)
	if err != nil {
		fmt.Fprintf(errOut, "ratchet llm add-endpoint: %v\n", err)
		return 2
	}

	cfg := config.FromEnv()
	ctx := context.Background()
	st, sealer, err := openLLMCLIStoreAndSealer(cfg)
	if err != nil {
		fmt.Fprintf(errOut, "ratchet llm add-endpoint: %v\n", err)
		return 1
	}
	defer st.Close()

	u, err := resolveLLMCLIUser(ctx, st, cfg, *userFlag, *ensureAdmin)
	if err != nil {
		fmt.Fprintf(errOut, "ratchet llm add-endpoint: %v\n", err)
		return 1
	}

	policy := llm.URLPolicy{AllowPrivate: !u.Disabled && (u.IsAdmin() || u.AllowPrivateLLMEndpoints)}
	normURL, err := llm.ValidateEndpointURL(ctx, *baseURL, policy)
	if err != nil {
		fmt.Fprintf(errOut, "ratchet llm add-endpoint: invalid base URL: %v\n", err)
		return 1
	}

	epID := uuid.NewString()
	var keyEnc, keyHint, hdrEnc string
	if rawKey != "" {
		keyEnc, err = sealer.Seal(rawKey, secrets.EndpointAAD(u.ID, epID, "api_key"))
		if err != nil {
			fmt.Fprintf(errOut, "ratchet llm add-endpoint: seal API key: %v\n", err)
			return 1
		}
		keyHint = secrets.MaskAPIKey(rawKey)
	}
	if len(headers) > 0 {
		b, _ := json.Marshal(headers)
		hdrEnc, err = sealer.Seal(string(b), secrets.EndpointAAD(u.ID, epID, "headers"))
		if err != nil {
			fmt.Fprintf(errOut, "ratchet llm add-endpoint: seal headers: %v\n", err)
			return 1
		}
	}

	created, err := st.CreateLLMEndpointWithLimit(ctx, model.LLMEndpoint{
		ID:            epID,
		OwnerUserID:   u.ID,
		Name:          strings.TrimSpace(*name),
		APIType:       model.LLMAPITypeOpenAIChat,
		BaseURL:       normURL,
		APIKeyEnc:     keyEnc,
		APIKeyHint:    keyHint,
		HeadersEnc:    hdrEnc,
		HeaderNames:   headerNames,
		MaxConcurrent: *maxConc,
		Enabled:       true,
	}, server.MaxLLMEndpointsPerUser)
	if err != nil {
		fmt.Fprintf(errOut, "ratchet llm add-endpoint: %v\n", err)
		return 1
	}
	if *asJSON {
		enc := json.NewEncoder(out)
		enc.SetIndent("", "  ")
		_ = enc.Encode(created)
		return 0
	}
	fmt.Fprintf(out, "Created endpoint %s (%q -> %s)\n", created.ID, created.Name, created.BaseURL)
	return 0
}

func runLLMAddModel(args []string, out, errOut io.Writer) int {
	fs := flag.NewFlagSet("llm add-model", flag.ContinueOnError)
	userFlag := fs.String("user", "", "User ID or username (default: first active admin or dev user)")
	endpointRef := fs.String("endpoint", "", "Endpoint ID or name (required)")
	modelID := fs.String("model-id", "", "Wire model identifier (required)")
	displayName := fs.String("display-name", "", "Display label (defaults to --model-id)")
	ctxWin := fs.Int("context-window", 0, "Context window tokens (0 = server default)")
	maxTok := fs.Int("max-tokens", 0, "Max output tokens (0 = 16384)")
	effort := fs.String("reasoning-effort", "", "Default reasoning effort: empty, low, medium, or high")
	vision := fs.Bool("vision", false, "Model supports vision / images")
	noTools := fs.Bool("no-tools", false, "Model does not support tool calling")
	setDefault := fs.Bool("set-default", false, "Also set this model as the user's Account Default")
	asJSON := fs.Bool("json", false, "Output JSON")
	fs.SetOutput(errOut)
	if err := fs.Parse(args); err != nil {
		return 2
	}
	if strings.TrimSpace(*endpointRef) == "" || strings.TrimSpace(*modelID) == "" {
		fmt.Fprintln(errOut, "ratchet llm add-model: --endpoint and --model-id are required")
		return 2
	}
	if *ctxWin < 0 || *maxTok < 0 {
		fmt.Fprintln(errOut, "ratchet llm add-model: --context-window and --max-tokens must be >= 0")
		return 2
	}
	eff := strings.ToLower(strings.TrimSpace(*effort))
	switch eff {
	case "", "low", "medium", "high":
	default:
		fmt.Fprintln(errOut, "ratchet llm add-model: --reasoning-effort must be empty, low, medium, or high")
		return 2
	}

	cfg := config.FromEnv()
	ctx := context.Background()
	st, _, err := openLLMCLIStoreAndSealer(cfg)
	if err != nil {
		fmt.Fprintf(errOut, "ratchet llm add-model: %v\n", err)
		return 1
	}
	defer st.Close()

	u, err := resolveLLMCLIUser(ctx, st, cfg, *userFlag, false)
	if err != nil {
		fmt.Fprintf(errOut, "ratchet llm add-model: %v\n", err)
		return 1
	}
	ep, err := resolveUserEndpointByRef(ctx, st, u.ID, *endpointRef)
	if err != nil {
		fmt.Fprintf(errOut, "ratchet llm add-model: %v\n", err)
		return 1
	}
	if *setDefault && !ep.Enabled {
		fmt.Fprintln(errOut, "ratchet llm add-model: cannot set a model on a disabled endpoint as default")
		return 1
	}

	created, err := st.CreateLLMModelWithLimit(ctx, model.LLMModel{
		EndpointID:             ep.ID,
		OwnerUserID:            u.ID,
		ModelID:                strings.TrimSpace(*modelID),
		DisplayName:            strings.TrimSpace(*displayName),
		ContextWindow:          *ctxWin,
		MaxTokens:              *maxTok,
		SupportsTools:          !*noTools,
		SupportsVision:         *vision,
		DefaultReasoningEffort: eff,
		Enabled:                true,
	}, server.MaxLLMModelsPerEndpoint)
	if err != nil {
		fmt.Fprintf(errOut, "ratchet llm add-model: %v\n", err)
		return 1
	}
	if *setDefault {
		if err := st.SetUserDefaultLLMModel(ctx, u.ID, created.ID); err != nil {
			fmt.Fprintf(errOut, "ratchet llm add-model: set default: %v\n", err)
			return 1
		}
	}
	if *asJSON {
		enc := json.NewEncoder(out)
		enc.SetIndent("", "  ")
		_ = enc.Encode(map[string]any{"model": created, "default_set": *setDefault})
		return 0
	}
	suffix := ""
	if *setDefault {
		suffix = " (set as Account Default)"
	}
	fmt.Fprintf(out, "Created model %s (%q on %q)%s\n", created.ID, created.ModelID, ep.Name, suffix)
	return 0
}

func runLLMSetDefault(args []string, out, errOut io.Writer) int {
	fs := flag.NewFlagSet("llm set-default", flag.ContinueOnError)
	userFlag := fs.String("user", "", "User ID or username (default: first active admin or dev user)")
	modelRef := fs.String("model", "", "Model row ID or wire model_id (required)")
	fs.SetOutput(errOut)
	if err := fs.Parse(args); err != nil {
		return 2
	}
	if strings.TrimSpace(*modelRef) == "" {
		fmt.Fprintln(errOut, "ratchet llm set-default: --model is required")
		return 2
	}

	cfg := config.FromEnv()
	ctx := context.Background()
	st, _, err := openLLMCLIStoreAndSealer(cfg)
	if err != nil {
		fmt.Fprintf(errOut, "ratchet llm set-default: %v\n", err)
		return 1
	}
	defer st.Close()

	u, err := resolveLLMCLIUser(ctx, st, cfg, *userFlag, false)
	if err != nil {
		fmt.Fprintf(errOut, "ratchet llm set-default: %v\n", err)
		return 1
	}
	acc, err := resolveAccessibleModelByRef(ctx, st, u.ID, *modelRef)
	if err != nil {
		fmt.Fprintf(errOut, "ratchet llm set-default: %v\n", err)
		return 1
	}
	if !acc.Model.Enabled || !acc.Endpoint.Enabled {
		fmt.Fprintln(errOut, "ratchet llm set-default: cannot set a disabled model or endpoint as default")
		return 1
	}
	if err := st.SetUserDefaultLLMModel(ctx, u.ID, acc.Model.ID); err != nil {
		fmt.Fprintf(errOut, "ratchet llm set-default: %v\n", err)
		return 1
	}
	fmt.Fprintf(out, "Default LLM model for %s set to %s (%q)\n", u.Username, acc.Model.ID, acc.Model.ModelID)
	return 0
}

func runLLMTest(args []string, out, errOut io.Writer) int {
	fs := flag.NewFlagSet("llm test", flag.ContinueOnError)
	userFlag := fs.String("user", "", "User ID or username (default: first active admin or dev user)")
	modelRef := fs.String("model", "", "Model row ID or wire model_id (defaults to user's Account Default)")
	includeVision := fs.Bool("vision", false, "Also run the vision probe")
	asJSON := fs.Bool("json", false, "Output JSON")
	fs.SetOutput(errOut)
	if err := fs.Parse(args); err != nil {
		return 2
	}

	cfg := config.FromEnv()
	ctx := context.Background()
	st, sealer, err := openLLMCLIStoreAndSealer(cfg)
	if err != nil {
		fmt.Fprintf(errOut, "ratchet llm test: %v\n", err)
		return 1
	}
	defer st.Close()

	u, err := resolveLLMCLIUser(ctx, st, cfg, *userFlag, false)
	if err != nil {
		fmt.Fprintf(errOut, "ratchet llm test: %v\n", err)
		return 1
	}
	ref := strings.TrimSpace(*modelRef)
	if ref == "" {
		if us, uerr := st.GetUserSettings(ctx, u.ID); uerr == nil && us != nil {
			ref = strings.TrimSpace(us.DefaultLLMModelID)
		}
	}
	if ref == "" {
		fmt.Fprintln(errOut, "ratchet llm test: no default model set and --model not provided")
		return 1
	}
	m, ep, err := resolveOwnedModelByRef(ctx, st, u.ID, ref)
	if err != nil {
		fmt.Fprintf(errOut, "ratchet llm test: %v\n", err)
		return 1
	}

	var apiKey string
	var headers map[string]string
	if ep.APIKeyEnc != "" {
		apiKey, err = sealer.Open(ep.APIKeyEnc, secrets.EndpointAAD(ep.OwnerUserID, ep.ID, "api_key"))
		if err != nil {
			fmt.Fprintf(errOut, "ratchet llm test: decrypt API key: %v\n", err)
			return 1
		}
	}
	if ep.HeadersEnc != "" {
		raw, oerr := sealer.Open(ep.HeadersEnc, secrets.EndpointAAD(ep.OwnerUserID, ep.ID, "headers"))
		if oerr != nil {
			fmt.Fprintf(errOut, "ratchet llm test: decrypt headers: %v\n", oerr)
			return 1
		}
		if strings.TrimSpace(raw) != "" {
			_ = json.Unmarshal([]byte(raw), &headers)
		}
	}

	res := llm.TestModel(ctx, llm.ProbeEndpointConfig{
		APIType:         ep.APIType,
		BaseURL:         ep.BaseURL,
		APIKey:          apiKey,
		Headers:         headers,
		Policy:          llm.URLPolicy{AllowPrivate: !u.Disabled && (u.IsAdmin() || u.AllowPrivateLLMEndpoints)},
		ReasoningEffort: m.DefaultReasoningEffort,
	}, m.ModelID, *includeVision)

	rawJSON, _ := json.Marshal(res)
	var supportsTools, supportsVision *bool
	if !res.Checks.Tools.Skipped {
		v := res.Checks.Tools.OK
		supportsTools = &v
	}
	if !res.Checks.Vision.Skipped {
		v := res.Checks.Vision.OK
		supportsVision = &v
	}
	_ = st.UpdateLLMModelTestResult(ctx, m.ID, res.Status, string(rawJSON), supportsTools, supportsVision, res.TestedAt)

	if *asJSON {
		enc := json.NewEncoder(out)
		enc.SetIndent("", "  ")
		_ = enc.Encode(res)
	} else {
		fmt.Fprintf(out, "Model: %s (%s)\nStatus: %s\n", m.DisplayName, m.ModelID, res.Status)
		fmt.Fprintf(out, "  completion: ok=%v latency=%dms streaming=%v %s\n", res.Checks.Completion.OK, res.Checks.Completion.LatencyMS, res.Checks.Completion.Streaming, res.Checks.Completion.Error)
		if !res.Checks.Tools.Skipped {
			fmt.Fprintf(out, "  tools:      ok=%v latency=%dms %s\n", res.Checks.Tools.OK, res.Checks.Tools.LatencyMS, res.Checks.Tools.Error)
		}
		if !res.Checks.Vision.Skipped {
			fmt.Fprintf(out, "  vision:     ok=%v latency=%dms %s\n", res.Checks.Vision.OK, res.Checks.Vision.LatencyMS, res.Checks.Vision.Error)
		}
		if res.Error != "" {
			fmt.Fprintf(out, "Error: %s\n", res.Error)
		}
	}
	if res.Status != model.LLMTestStatusOK {
		return 1
	}
	return 0
}

func resolveUserEndpointByRef(ctx context.Context, st *store.SQLiteStore, userID, ref string) (model.LLMEndpoint, error) {
	ref = strings.TrimSpace(ref)
	if ep, err := st.GetLLMEndpointForOwner(ctx, userID, ref); err == nil {
		return ep, nil
	}
	eps, err := st.ListLLMEndpointsByOwner(ctx, userID)
	if err != nil {
		return model.LLMEndpoint{}, err
	}
	var matches []model.LLMEndpoint
	for _, ep := range eps {
		if strings.EqualFold(ep.Name, ref) {
			matches = append(matches, ep)
		}
	}
	if len(matches) == 1 {
		return matches[0], nil
	}
	if len(matches) > 1 {
		return model.LLMEndpoint{}, fmt.Errorf("multiple endpoints named %q; specify endpoint ID instead", ref)
	}
	return model.LLMEndpoint{}, fmt.Errorf("endpoint %q not found for user", ref)
}

func resolveOwnedModelByRef(ctx context.Context, st *store.SQLiteStore, userID, ref string) (model.LLMModel, model.LLMEndpoint, error) {
	ref = strings.TrimSpace(ref)
	if m, err := st.GetLLMModelForOwner(ctx, userID, ref); err == nil {
		ep, eerr := st.GetLLMEndpointForOwner(ctx, userID, m.EndpointID)
		if eerr != nil {
			return model.LLMModel{}, model.LLMEndpoint{}, eerr
		}
		return m, ep, nil
	} else if !errors.Is(err, store.ErrNotFound) {
		return model.LLMModel{}, model.LLMEndpoint{}, err
	}
	list, err := st.ListLLMModelsByOwner(ctx, userID)
	if err != nil {
		return model.LLMModel{}, model.LLMEndpoint{}, err
	}
	var matches []model.LLMModel
	for _, m := range list {
		if m.ModelID == ref || strings.EqualFold(m.DisplayName, ref) {
			matches = append(matches, m)
		}
	}
	if len(matches) == 1 {
		ep, eerr := st.GetLLMEndpointForOwner(ctx, userID, matches[0].EndpointID)
		if eerr != nil {
			return model.LLMModel{}, model.LLMEndpoint{}, eerr
		}
		return matches[0], ep, nil
	}
	if len(matches) > 1 {
		return model.LLMModel{}, model.LLMEndpoint{}, fmt.Errorf("multiple owned models match %q; specify model row ID instead", ref)
	}
	return model.LLMModel{}, model.LLMEndpoint{}, fmt.Errorf("model %q not found or not owned by user", ref)
}

func resolveAccessibleModelByRef(ctx context.Context, st *store.SQLiteStore, userID, ref string) (*model.AccessibleLLMModel, error) {
	ref = strings.TrimSpace(ref)
	if acc, err := st.GetAccessibleLLMModel(ctx, userID, ref); err == nil {
		return acc, nil
	} else if !errors.Is(err, store.ErrNotFound) {
		return nil, err
	}
	list, err := st.ListAccessibleLLMModels(ctx, userID)
	if err != nil {
		return nil, err
	}
	var matches []model.AccessibleLLMModel
	for _, a := range list {
		if a.Model.ModelID == ref || strings.EqualFold(a.Model.DisplayName, ref) {
			matches = append(matches, a)
		}
	}
	if len(matches) == 1 {
		m := matches[0]
		return &m, nil
	}
	if len(matches) > 1 {
		return nil, fmt.Errorf("multiple models match %q; specify model row ID instead", ref)
	}
	return nil, fmt.Errorf("model %q not found or not accessible", ref)
}

func resolveCLIExistingUser(ctx context.Context, st *store.SQLiteStore, ref string) (model.User, error) {
	ref = strings.TrimSpace(ref)
	if ref == "" {
		return model.User{}, fmt.Errorf("user reference must not be empty")
	}
	if u, err := st.GetUser(ctx, ref); err == nil {
		return u, nil
	}
	if u, err := st.GetUserByUsername(ctx, ref); err == nil {
		return u, nil
	}
	return model.User{}, fmt.Errorf("user %q not found", ref)
}

func runLLMGrant(args []string, out, errOut io.Writer) int {
	fs := flag.NewFlagSet("llm grant", flag.ContinueOnError)
	userRef := fs.String("user", "", "Owning admin username or user ID (defaults to first active admin)")
	modelRef := fs.String("model", "", "Model row ID, model_id, or display name owned by the admin (required)")
	toRef := fs.String("to", "", "Target grantee username or user ID")
	allUsers := fs.Bool("all-users", false, "Grant to all active non-owner users")
	setDefault := fs.Bool("set-default", false, "Set as grantee's Account Default if they currently have no usable default")
	budgetSpec := fs.String("budget", "", "Optional token budget per UTC period (e.g. 500k/day, 2m/month, or unlimited; with --all-users applies only to newly granted users)")
	asJSON := fs.Bool("json", false, "Emit JSON output")
	fs.SetOutput(errOut)
	if err := fs.Parse(args); err != nil {
		return 2
	}
	if fs.NArg() > 0 {
		fmt.Fprintf(errOut, "ratchet llm grant: unexpected argument(s): %s\n", strings.Join(fs.Args(), " "))
		return 2
	}
	if strings.TrimSpace(*modelRef) == "" || (!*allUsers && strings.TrimSpace(*toRef) == "") || (*allUsers && strings.TrimSpace(*toRef) != "") {
		fmt.Fprintln(errOut, "usage: ratchet llm grant --model REF [--user ADMIN] (--to USER | --all-users) [--budget SPEC] [--set-default] [--json]")
		return 2
	}
	budgetProvided := false
	fs.Visit(func(f *flag.Flag) {
		if f.Name == "budget" {
			budgetProvided = true
		}
	})
	var budgetLimit int64
	var budgetPeriod string
	if budgetProvided {
		var perr error
		budgetLimit, budgetPeriod, perr = model.ParseBudgetSpec(*budgetSpec)
		if perr != nil {
			fmt.Fprintf(errOut, "ratchet llm grant: %v\n", perr)
			return 2
		}
	}
	cfg := config.FromEnv()
	st, _, err := openLLMCLIStoreAndSealer(cfg)
	if err != nil {
		fmt.Fprintf(errOut, "ratchet llm grant: %v\n", err)
		return 1
	}
	defer st.Close()

	ctx := context.Background()
	owner, err := resolveLLMCLIUser(ctx, st, cfg, *userRef, false)
	if err != nil {
		fmt.Fprintf(errOut, "ratchet llm grant: %v\n", err)
		return 1
	}
	if owner.Disabled || !owner.IsAdmin() {
		fmt.Fprintf(errOut, "ratchet llm grant: only active administrators can share LLM models (%q is role=%s disabled=%v)\n", owner.Username, owner.Role, owner.Disabled)
		return 1
	}
	m, ep, err := resolveOwnedModelByRef(ctx, st, owner.ID, *modelRef)
	if err != nil {
		fmt.Fprintf(errOut, "ratchet llm grant: %v\n", err)
		return 1
	}
	if !m.Enabled || !ep.Enabled {
		fmt.Fprintf(errOut, "ratchet llm grant: cannot share a disabled model or endpoint\n")
		return 1
	}

	var newlyGranted []string
	var budgetTargets []string
	var defaultTargets []string
	if *allUsers {
		newlyGranted, err = st.GrantLLMModelToAllActiveUsers(ctx, owner.ID, m.ID)
		if err != nil {
			fmt.Fprintf(errOut, "ratchet llm grant: %v\n", err)
			return 1
		}
		// Align with POST /api/account/llm/models/{id}/grants: with --all-users,
		// apply --budget only to newly granted users so existing custom budgets
		// are not silently overwritten. Use --to USER to update an existing grant.
		budgetTargets = append(budgetTargets, newlyGranted...)
		if *setDefault {
			if users, uerr := st.ListUsers(ctx); uerr == nil {
				for _, cand := range users {
					if cand.ID == owner.ID || cand.Disabled {
						continue
					}
					defaultTargets = append(defaultTargets, cand.ID)
				}
			}
		}
	} else {
		target, uerr := resolveCLIExistingUser(ctx, st, *toRef)
		if uerr != nil {
			fmt.Fprintf(errOut, "ratchet llm grant: %v\n", uerr)
			return 1
		}
		if target.ID == owner.ID {
			fmt.Fprintf(errOut, "ratchet llm grant: %q already owns this model\n", target.Username)
			return 1
		}
		if target.Disabled {
			fmt.Fprintf(errOut, "ratchet llm grant: cannot share a model with disabled user %q\n", target.Username)
			return 1
		}
		alreadyGranted := false
		if existing, gerr := st.ListLLMGrantsForGrantee(ctx, target.ID); gerr == nil {
			for _, g := range existing {
				if g.LLMModelID == m.ID {
					alreadyGranted = true
					break
				}
			}
		}
		if _, err := st.GrantLLMModel(ctx, target.ID, owner.ID, m.ID); err != nil {
			fmt.Fprintf(errOut, "ratchet llm grant: %v\n", err)
			return 1
		}
		if !alreadyGranted {
			newlyGranted = []string{target.ID}
		}
		budgetTargets = []string{target.ID}
		if *setDefault {
			defaultTargets = []string{target.ID}
		}
	}
	if budgetProvided {
		for _, uid := range budgetTargets {
			if _, err := st.UpdateLLMGrantBudget(ctx, owner.ID, m.ID, uid, budgetLimit, budgetPeriod); err != nil {
				fmt.Fprintf(errOut, "ratchet llm grant: update budget: %v\n", err)
				return 1
			}
		}
	}
	defaultsSet := 0
	if *setDefault {
		for _, uid := range defaultTargets {
			us, _ := st.GetUserSettings(ctx, uid)
			hasUsable := false
			if us != nil && strings.TrimSpace(us.DefaultLLMModelID) != "" {
				if acc, aerr := st.GetAccessibleLLMModel(ctx, uid, us.DefaultLLMModelID); aerr == nil && acc != nil && acc.Model.Enabled && acc.Endpoint.Enabled {
					hasUsable = true
				}
			}
			if !hasUsable {
				if serr := st.SetUserDefaultLLMModel(ctx, uid, m.ID); serr == nil {
					defaultsSet++
				}
			}
		}
	}
	grants, _ := st.ListLLMGrantsForModel(ctx, owner.ID, m.ID)
	if *asJSON {
		enc := json.NewEncoder(out)
		enc.SetIndent("", "  ")
		_ = enc.Encode(map[string]any{
			"model_id":      m.ID,
			"granted_count": len(newlyGranted),
			"defaults_set":  defaultsSet,
			"grants":        grants,
		})
		return 0
	}
	if defaultsSet > 0 {
		fmt.Fprintf(out, "Granted %s (%s) to %d new user(s); defaults set: %d; total grants: %d\n", m.DisplayName, m.ID, len(newlyGranted), defaultsSet, len(grants))
	} else {
		fmt.Fprintf(out, "Granted %s (%s) to %d new user(s); total grants: %d\n", m.DisplayName, m.ID, len(newlyGranted), len(grants))
	}
	return 0
}

func runLLMRevoke(args []string, out, errOut io.Writer) int {
	fs := flag.NewFlagSet("llm revoke", flag.ContinueOnError)
	userRef := fs.String("user", "", "Owning admin username or user ID (defaults to first active admin)")
	modelRef := fs.String("model", "", "Model row ID, model_id, or display name owned by the admin (required)")
	fromRef := fs.String("from", "", "Grantee username or user ID to revoke (required)")
	fs.SetOutput(errOut)
	if err := fs.Parse(args); err != nil {
		return 2
	}
	if strings.TrimSpace(*modelRef) == "" || strings.TrimSpace(*fromRef) == "" {
		fmt.Fprintln(errOut, "usage: ratchet llm revoke --model REF --from USER [--user ADMIN]")
		return 2
	}
	cfg := config.FromEnv()
	st, _, err := openLLMCLIStoreAndSealer(cfg)
	if err != nil {
		fmt.Fprintf(errOut, "ratchet llm revoke: %v\n", err)
		return 1
	}
	defer st.Close()

	ctx := context.Background()
	owner, err := resolveLLMCLIUser(ctx, st, cfg, *userRef, false)
	if err != nil {
		fmt.Fprintf(errOut, "ratchet llm revoke: %v\n", err)
		return 1
	}
	m, _, err := resolveOwnedModelByRef(ctx, st, owner.ID, *modelRef)
	if err != nil {
		fmt.Fprintf(errOut, "ratchet llm revoke: %v\n", err)
		return 1
	}
	target, err := resolveCLIExistingUser(ctx, st, *fromRef)
	if err != nil {
		fmt.Fprintf(errOut, "ratchet llm revoke: %v\n", err)
		return 1
	}
	if err := st.RevokeLLMModelGrant(ctx, owner.ID, m.ID, target.ID); err != nil {
		fmt.Fprintf(errOut, "ratchet llm revoke: %v\n", err)
		return 1
	}
	fmt.Fprintf(out, "Revoked %s (%s) from %s\n", m.DisplayName, m.ID, target.Username)
	return 0
}

func runLLMGrants(args []string, out, errOut io.Writer) int {
	fs := flag.NewFlagSet("llm grants", flag.ContinueOnError)
	userRef := fs.String("user", "", "Owning admin username or user ID (defaults to first active admin)")
	modelRef := fs.String("model", "", "Optional model row ID, model_id, or display name (defaults to all owned models)")
	asJSON := fs.Bool("json", false, "Emit JSON output")
	fs.SetOutput(errOut)
	if err := fs.Parse(args); err != nil {
		return 2
	}
	cfg := config.FromEnv()
	st, err := openLLMCLIStoreToRead(cfg)
	if err != nil {
		fmt.Fprintf(errOut, "ratchet llm grants: %v\n", err)
		return 1
	}
	defer st.Close()

	ctx := context.Background()
	owner, err := resolveLLMCLIUser(ctx, st, cfg, *userRef, false)
	if err != nil {
		fmt.Fprintf(errOut, "ratchet llm grants: %v\n", err)
		return 1
	}
	grantorActiveAdmin := owner.IsAdmin()
	var models []model.LLMModel
	if strings.TrimSpace(*modelRef) != "" {
		m, _, err := resolveOwnedModelByRef(ctx, st, owner.ID, *modelRef)
		if err != nil {
			fmt.Fprintf(errOut, "ratchet llm grants: %v\n", err)
			return 1
		}
		models = []model.LLMModel{m}
	} else {
		models, err = st.ListLLMModelsByOwner(ctx, owner.ID)
		if err != nil {
			fmt.Fprintf(errOut, "ratchet llm grants: %v\n", err)
			return 1
		}
	}
	type modelGrantsEntry struct {
		ModelID     string                    `json:"model_id"`
		ModelName   string                    `json:"model_name"`
		WireModelID string                    `json:"wire_model_id"`
		Dormant     bool                      `json:"dormant"`
		Grants      []model.LLMModelGrantInfo `json:"grants"`
	}
	entries := make([]modelGrantsEntry, 0, len(models))
	now := time.Now().UTC()
	for _, m := range models {
		g, gerr := st.ListLLMGrantsForModel(ctx, owner.ID, m.ID)
		if gerr != nil {
			fmt.Fprintf(errOut, "ratchet llm grants: %v\n", gerr)
			return 1
		}
		for i := range g {
			if g[i].TokenLimit > 0 {
				if _, fromDay, toDay, resetAt, ok := model.BudgetPeriodWindow(g[i].BudgetPeriod, now); ok {
					g[i].PeriodResetAt = resetAt
					if used, uerr := st.QueryGrantPeriodSpend(ctx, g[i].GranteeUserID, g[i].LLMModelID, fromDay, toDay); uerr == nil {
						g[i].PeriodUsedTokens = used
					}
				}
			}
		}
		epEnabled := true
		if ep, eerr := st.GetLLMEndpointForOwner(ctx, owner.ID, m.EndpointID); eerr != nil || !ep.Enabled {
			epEnabled = false
		}
		entries = append(entries, modelGrantsEntry{
			ModelID:     m.ID,
			ModelName:   m.DisplayName,
			WireModelID: m.ModelID,
			Dormant:     !grantorActiveAdmin || !m.Enabled || !epEnabled,
			Grants:      g,
		})
	}
	if *asJSON {
		enc := json.NewEncoder(out)
		enc.SetIndent("", "  ")
		_ = enc.Encode(map[string]any{
			"owner":                owner.Username,
			"grantor_active_admin": grantorActiveAdmin,
			"models":               entries,
		})
		return 0
	}
	total := 0
	for _, e := range entries {
		if len(e.Grants) == 0 && strings.TrimSpace(*modelRef) == "" {
			continue
		}
		dormantTag := ""
		if e.Dormant {
			dormantTag = " [dormant]"
		}
		fmt.Fprintf(out, "Model: %s (%s)%s\n", e.ModelName, e.ModelID, dormantTag)
		if len(e.Grants) == 0 {
			fmt.Fprintln(out, "  (no grants)")
			continue
		}
		for _, g := range e.Grants {
			total++
			status := "active"
			if g.GranteeDisabled {
				status = "disabled"
			} else if e.Dormant {
				status = "dormant"
			}
			budgetInfo := "budget=unlimited"
			if g.TokenLimit > 0 {
				budgetInfo = fmt.Sprintf("budget=%d/%s used=%d", g.TokenLimit, g.BudgetPeriod, g.PeriodUsedTokens)
			}
			fmt.Fprintf(out, "  - @%s (%s, bots=%d, %s)\n", g.GranteeUsername, status, g.BotCount, budgetInfo)
		}
	}
	if total == 0 && strings.TrimSpace(*modelRef) == "" {
		fmt.Fprintln(out, "No model grants.")
	}
	return 0
}
