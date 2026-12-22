package mcpclient

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"sort"
	"strconv"
	"strings"
	"time"
)

const (
	DefaultTimeout = 30 * time.Second
	maxArgsBytes   = 2 << 20 // 2 MiB
)

// RunOptions configures I/O and environment hooks for CLI execution.
type RunOptions struct {
	ProgramName       string
	Stdin             io.Reader
	Stdout            io.Writer
	Stderr            io.Writer
	EnvLookup         EnvLookup
	HTTPClient        *http.Client
	DefaultConfigPath string
	DefaultBotsDir    string
	DefaultOutputDir  string
	Now               func() time.Time
}

// Run executes the MCP CLI (`ratchet-mcp` or `ratchet mcp`) and returns an exit code:
//   - 0: success
//   - 2: usage or configuration error
//   - 3: argument / schema validation error (rejected locally)
//   - 4: MCP server / tool error (isError or JSON-RPC error)
//   - 5: transport, protocol, OAuth-only, or timeout error
func Run(ctx context.Context, args []string, opts RunOptions) int {
	if opts.ProgramName == "" {
		opts.ProgramName = "ratchet-mcp"
	}
	if opts.Stdin == nil {
		opts.Stdin = os.Stdin
	}
	if opts.Stdout == nil {
		opts.Stdout = os.Stdout
	}
	if opts.Stderr == nil {
		opts.Stderr = os.Stderr
	}
	if opts.EnvLookup == nil {
		opts.EnvLookup = os.LookupEnv
	}

	redactor := NewRedactor()
	err := runErr(ctx, args, opts, redactor)
	if err == nil {
		return ExitOK
	}
	fmt.Fprintf(opts.Stderr, "%s: %s\n", opts.ProgramName, redactor.Redact(err.Error()))
	return ExitCodeForError(err)
}

type parsedFlags struct {
	configPath    string
	botName       string
	botConfigPath string
	envFile       string
	timeout       time.Duration
	outputDir     string
	maxOutput     int
	debug         bool
	asJSON        bool
	showAll       bool
	showSchema    bool
	argsFlag      string
	argsFlagSet   bool
	toolFlag      string
	help          bool
}

func runErr(ctx context.Context, rawArgs []string, opts RunOptions, redactor *Redactor) error {
	defaultCfg := opts.DefaultConfigPath
	if defaultCfg == "" {
		if v, ok := opts.EnvLookup("RATCHET_MCP_CONFIG"); ok && strings.TrimSpace(v) != "" {
			defaultCfg = strings.TrimSpace(v)
		} else {
			defaultCfg = DefaultConfigPath
		}
	}
	defaultBot := ""
	if v, ok := opts.EnvLookup("RATCHET_BOT"); ok {
		defaultBot = strings.TrimSpace(v)
	}
	defaultOutDir := opts.DefaultOutputDir
	if defaultOutDir == "" {
		if v, ok := opts.EnvLookup("RATCHET_MCP_OUTPUT_DIR"); ok && strings.TrimSpace(v) != "" {
			defaultOutDir = strings.TrimSpace(v)
		} else {
			defaultOutDir = DefaultOutputDir()
		}
	}

	fl := parsedFlags{
		configPath: defaultCfg,
		botName:    defaultBot,
		timeout:    DefaultTimeout,
		outputDir:  defaultOutDir,
		maxOutput:  DefaultMaxOutputBytes,
	}

	pos, err := parseFlexibleArgs(rawArgs, &fl)
	if err != nil {
		return err
	}

	if fl.help || len(pos) == 0 || pos[0] == "help" {
		printHelp(opts.Stdout, opts.ProgramName)
		return nil
	}

	if fl.timeout <= 0 {
		return &UsageConfigError{Msg: "--timeout must be positive"}
	}
	if fl.maxOutput <= 0 {
		return &UsageConfigError{Msg: "--max-output must be positive"}
	}

	debugf := func(format string, a ...any) {
		if !fl.debug {
			return
		}
		msg := fmt.Sprintf(format, a...)
		fmt.Fprintf(opts.Stderr, "[debug] %s\n", redactor.Redact(msg))
	}

	cfg, err := LoadConfig(LoadOptions{
		ConfigPath:    fl.configPath,
		BotConfigPath: fl.botConfigPath,
		BotName:       fl.botName,
		BotsDir:       opts.DefaultBotsDir,
	})
	if err != nil {
		return err
	}

	cmd := pos[0]
	rest := pos[1:]

	switch cmd {
	case "servers", "list-servers":
		if len(rest) != 0 {
			return &UsageConfigError{Msg: fmt.Sprintf("usage: %s servers [--all] [--json]", opts.ProgramName)}
		}
		return FormatServers(opts.Stdout, cfg.List(fl.showAll), fl.asJSON)

	case "tools", "list-tools":
		if len(rest) < 1 || len(rest) > 2 {
			return &UsageConfigError{Msg: fmt.Sprintf("usage: %s tools <server> [tool-name] [--schema] [--json]", opts.ProgramName)}
		}
		serverName := rest[0]
		toolName := fl.toolFlag
		if len(rest) == 2 {
			toolName = rest[1]
		}
		return runTools(ctx, cfg, serverName, toolName, fl, opts, redactor, debugf)

	case "call":
		if len(rest) < 2 || len(rest) > 3 {
			return &UsageConfigError{Msg: fmt.Sprintf("usage: %s call <server> <tool> [json-args | @file | -]", opts.ProgramName)}
		}
		serverName := rest[0]
		toolName := rest[1]
		argSpec := ""
		hasArgSpec := false
		if len(rest) == 3 {
			argSpec = rest[2]
			hasArgSpec = true
		} else if fl.argsFlagSet {
			argSpec = fl.argsFlag
			hasArgSpec = true
		}
		return runCall(ctx, cfg, serverName, toolName, argSpec, hasArgSpec, fl, opts, redactor, debugf)

	default:
		return &UsageConfigError{Msg: fmt.Sprintf("unknown command %q (use: servers, tools, call, help)", cmd)}
	}
}

func connectServer(ctx context.Context, cfg *Config, serverName string, fl parsedFlags, opts RunOptions, redactor *Redactor, debugf func(string, ...any)) (*Client, error) {
	srv, err := cfg.Get(serverName)
	if err != nil {
		return nil, err
	}
	lookup, err := BuildEnvLookup(opts.EnvLookup, DefaultDotenvPaths(cfg, fl.envFile))
	if err != nil {
		return nil, err
	}
	expanded, err := ExpandServer(srv, lookup, redactor)
	if err != nil {
		return nil, err
	}

	var tr Transport
	switch expanded.Transport {
	case TransportStdio:
		tr, err = StartStdio(expanded, redactor, debugf)
	case TransportHTTP:
		tr, err = NewHTTPTransport(expanded, opts.HTTPClient, redactor, debugf)
	default:
		return nil, &UsageConfigError{Msg: fmt.Sprintf("server %q: unsupported transport %q", serverName, expanded.Transport)}
	}
	if err != nil {
		return nil, err
	}

	client := NewClient(tr, redactor)
	if _, err := client.Initialize(ctx); err != nil {
		_ = client.Close()
		return nil, err
	}
	return client, nil
}

func runTools(ctx context.Context, cfg *Config, serverName, toolName string, fl parsedFlags, opts RunOptions, redactor *Redactor, debugf func(string, ...any)) error {
	tctx, cancel := context.WithTimeout(ctx, fl.timeout)
	defer cancel()

	client, err := connectServer(tctx, cfg, serverName, fl, opts, redactor, debugf)
	if err != nil {
		return err
	}
	defer client.Close()

	tools, err := client.ListTools(tctx)
	if err != nil {
		return err
	}

	if toolName != "" {
		t, found := findTool(tools, toolName)
		if !found {
			return &ValidationError{Msg: unknownToolMessageRedacted(serverName, toolName, tools, redactor)}
		}
		return FormatToolDetail(opts.Stdout, serverName, t, fl.asJSON, redactor)
	}

	if fl.showSchema {
		if fl.asJSON {
			var buf strings.Builder
			enc := json.NewEncoder(&buf)
			enc.SetIndent("", "  ")
			if err := enc.Encode(tools); err != nil {
				return err
			}
			_, err := io.WriteString(opts.Stdout, redactor.Redact(buf.String()))
			return err
		}
		for i, t := range tools {
			if i > 0 {
				fmt.Fprintln(opts.Stdout)
			}
			if err := FormatToolDetail(opts.Stdout, serverName, t, false, redactor); err != nil {
				return err
			}
		}
		return nil
	}

	return FormatToolsSummary(opts.Stdout, serverName, tools, fl.asJSON, redactor)
}

func runCall(ctx context.Context, cfg *Config, serverName, toolName, argSpec string, hasArgSpec bool, fl parsedFlags, opts RunOptions, redactor *Redactor, debugf func(string, ...any)) error {
	rawArgs, err := loadCallArgs(argSpec, hasArgSpec, opts.Stdin)
	if err != nil {
		return err
	}
	// Pre-parse JSON syntax locally before even starting the server so obvious
	// syntax errors fail fast without spawning a process.
	if _, err := ValidateArguments(Tool{Name: toolName}, rawArgs); err != nil {
		return err
	}

	tctx, cancel := context.WithTimeout(ctx, fl.timeout)
	defer cancel()

	client, err := connectServer(tctx, cfg, serverName, fl, opts, redactor, debugf)
	if err != nil {
		return err
	}
	defer client.Close()

	tools, err := client.ListTools(tctx)
	if err != nil {
		return err
	}
	tool, found := findTool(tools, toolName)
	if !found {
		return &ValidationError{Msg: unknownToolMessageRedacted(serverName, toolName, tools, redactor)}
	}

	validatedArgs, err := ValidateArguments(tool, rawArgs)
	if err != nil {
		return err
	}

	res, err := client.CallTool(tctx, toolName, validatedArgs)
	if err != nil {
		return err
	}

	outOpts := OutputOptions{
		OutputDir: fl.outputDir,
		MaxOutput: fl.maxOutput,
		Redactor:  redactor,
		Now:       opts.Now,
	}
	if err := FormatCallResult(opts.Stdout, serverName, toolName, res, outOpts); err != nil {
		return &TransportError{Msg: fmt.Sprintf("format tool output: %v", err)}
	}
	if res.IsError {
		return &ToolError{Msg: "MCP tool returned an error (isError: true)"}
	}
	return nil
}

func loadCallArgs(argSpec string, hasArgSpec bool, stdin io.Reader) ([]byte, error) {
	if hasArgSpec {
		if argSpec == "-" {
			return readBoundedArgs(stdin, "stdin")
		}
		if strings.HasPrefix(argSpec, "@") {
			path := strings.TrimPrefix(argSpec, "@")
			if path == "" {
				return nil, &UsageConfigError{Msg: "empty @file argument path"}
			}
			f, err := os.Open(path)
			if err != nil {
				return nil, &UsageConfigError{Msg: fmt.Sprintf("open arguments file %s: %v", path, err)}
			}
			defer f.Close()
			return readBoundedArgs(f, path)
		}
		return []byte(argSpec), nil
	}

	// No positional/flag args given: read stdin if it is piped (non-TTY), else {}.
	if stdin != nil && !isTerminalReader(stdin) {
		data, err := readBoundedArgs(stdin, "stdin")
		if err != nil {
			return nil, err
		}
		if len(strings.TrimSpace(string(data))) > 0 {
			return data, nil
		}
	}
	return []byte("{}"), nil
}

func readBoundedArgs(r io.Reader, label string) ([]byte, error) {
	data, err := io.ReadAll(io.LimitReader(r, maxArgsBytes+1))
	if err != nil {
		return nil, &UsageConfigError{Msg: fmt.Sprintf("read arguments from %s: %v", label, err)}
	}
	if len(data) > maxArgsBytes {
		return nil, &ValidationError{Msg: fmt.Sprintf("arguments from %s exceed %d bytes", label, maxArgsBytes)}
	}
	return data, nil
}

func isTerminalReader(r io.Reader) bool {
	f, ok := r.(*os.File)
	if !ok {
		return false
	}
	st, err := f.Stat()
	if err != nil {
		return false
	}
	return (st.Mode() & os.ModeCharDevice) != 0
}

func findTool(tools []Tool, name string) (Tool, bool) {
	for _, t := range tools {
		if t.Name == name {
			return t, true
		}
	}
	return Tool{}, false
}

func unknownToolMessage(serverName, toolName string, tools []Tool) string {
	return unknownToolMessageRedacted(serverName, toolName, tools, nil)
}

func unknownToolMessageRedacted(serverName, toolName string, tools []Tool, redactor *Redactor) string {
	names := make([]string, 0, len(tools))
	for _, t := range tools {
		names = append(names, collapseOneLine(redactor.Redact(t.Name), 140))
	}
	sort.Strings(names)
	var body strings.Builder
	fmt.Fprintf(&body, "Server: %s\n", collapseOneLine(redactor.Redact(serverName), 140))
	fmt.Fprintf(&body, "Requested tool: %s\n", collapseOneLine(redactor.Redact(toolName), 140))
	if len(names) == 0 {
		body.WriteString("Available tools: (none advertised)\n")
	} else if len(names) > 15 {
		fmt.Fprintf(&body, "Available tools: %s, ... (+%d more)\n", strings.Join(names[:15], ", "), len(names)-15)
	} else {
		fmt.Fprintf(&body, "Available tools: %s\n", strings.Join(names, ", "))
	}
	return frameUntrustedError("unknown MCP tool", body.String(), redactor)
}

// parseFlexibleArgs accepts flags before or after the subcommand so both
// `ratchet-mcp --timeout 10s call s t '{}'` and `ratchet-mcp call s t '{}' --timeout 10s`
// work cleanly. A standalone "-" is preserved as a positional argument (stdin).
func parseFlexibleArgs(args []string, fl *parsedFlags) ([]string, error) {
	var pos []string
	for i := 0; i < len(args); i++ {
		a := args[i]
		if a == "--" {
			pos = append(pos, args[i+1:]...)
			break
		}
		if a == "-" || !strings.HasPrefix(a, "-") {
			pos = append(pos, a)
			continue
		}

		name := a
		val := ""
		hasVal := false
		if k, v, ok := strings.Cut(a, "="); ok {
			name = k
			val = v
			hasVal = true
		}

		needVal := func() (string, error) {
			if hasVal {
				return val, nil
			}
			if i+1 >= len(args) {
				return "", &UsageConfigError{Msg: fmt.Sprintf("flag %s requires a value", name)}
			}
			i++
			return args[i], nil
		}

		switch name {
		case "-h", "--help", "-help":
			fl.help = true
		case "--debug", "-debug":
			b, err := parseOptionalBool(hasVal, val)
			if err != nil {
				return nil, &UsageConfigError{Msg: fmt.Sprintf("invalid %s: %v", name, err)}
			}
			fl.debug = b
		case "--json", "-json":
			b, err := parseOptionalBool(hasVal, val)
			if err != nil {
				return nil, &UsageConfigError{Msg: fmt.Sprintf("invalid %s: %v", name, err)}
			}
			fl.asJSON = b
		case "--all", "-all":
			b, err := parseOptionalBool(hasVal, val)
			if err != nil {
				return nil, &UsageConfigError{Msg: fmt.Sprintf("invalid %s: %v", name, err)}
			}
			fl.showAll = b
		case "--schema", "-schema":
			b, err := parseOptionalBool(hasVal, val)
			if err != nil {
				return nil, &UsageConfigError{Msg: fmt.Sprintf("invalid %s: %v", name, err)}
			}
			fl.showSchema = b
		case "--config", "-config":
			v, err := needVal()
			if err != nil {
				return nil, err
			}
			fl.configPath = v
		case "--bot", "-bot":
			v, err := needVal()
			if err != nil {
				return nil, err
			}
			fl.botName = v
		case "--bot-config", "-bot-config":
			v, err := needVal()
			if err != nil {
				return nil, err
			}
			fl.botConfigPath = v
		case "--env-file", "-env-file":
			v, err := needVal()
			if err != nil {
				return nil, err
			}
			fl.envFile = v
		case "--timeout", "-timeout":
			v, err := needVal()
			if err != nil {
				return nil, err
			}
			d, err := time.ParseDuration(v)
			if err != nil {
				return nil, &UsageConfigError{Msg: fmt.Sprintf("invalid --timeout %q: %v", v, err)}
			}
			fl.timeout = d
		case "--output-dir", "-output-dir":
			v, err := needVal()
			if err != nil {
				return nil, err
			}
			fl.outputDir = v
		case "--max-output", "-max-output":
			v, err := needVal()
			if err != nil {
				return nil, err
			}
			n, err := strconv.Atoi(v)
			if err != nil {
				return nil, &UsageConfigError{Msg: fmt.Sprintf("invalid --max-output %q: %v", v, err)}
			}
			fl.maxOutput = n
		case "--args", "-args":
			v, err := needVal()
			if err != nil {
				return nil, err
			}
			fl.argsFlag = v
			fl.argsFlagSet = true
		case "--tool", "-tool":
			v, err := needVal()
			if err != nil {
				return nil, err
			}
			fl.toolFlag = v
		default:
			return nil, &UsageConfigError{Msg: fmt.Sprintf("unknown flag %q", name)}
		}
	}
	return pos, nil
}

func parseOptionalBool(hasVal bool, val string) (bool, error) {
	if !hasVal {
		return true, nil
	}
	return strconv.ParseBool(val)
}

func printHelp(w io.Writer, prog string) {
	fmt.Fprintf(w, `Usage: %s [flags] <command> [args]

Commands:
  servers [--all] [--json]
      List configured MCP servers (never contacts them)
  tools <server> [tool-name] [--schema] [--json]
      List tools (name + one-line description), or show one tool's full JSON schema
  call <server> <tool> [json-args | @file | -]
      Validate arguments against inputSchema locally, then call the tool

Flags:
  --config PATH       Pod MCP config file (default /workspace/mcp.json or $RATCHET_MCP_CONFIG)
  --bot NAME          Bot name for /workspace/bots/<name>/mcp.json override (default $RATCHET_BOT)
  --bot-config PATH   Explicit bot override config file
  --env-file PATH     Additional .env file for ${VAR} expansion
  --timeout DURATION  Invocation timeout (default 30s)
  --output-dir DIR    Directory for saved images/blobs and spilled output
  --max-output BYTES  Stdout size cap before spilling to a file (default 16384)
  --args SPEC         Tool arguments (JSON string, @file, or -) for 'call'
  --debug             Print redacted protocol diagnostics to stderr
  --json              Machine-readable JSON output (servers, tools)

Exit codes:
  0  Success
  2  Usage or config error
  3  Argument or schema validation error (rejected locally before calling server)
  4  MCP server/tool error (isError or JSON-RPC error)
  5  Transport, protocol, OAuth-only, or timeout error
`, prog)
}
