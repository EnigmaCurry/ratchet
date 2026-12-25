package main

import (
	"bufio"
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"time"
	"unicode"

	"github.com/EnigmaCurry/ratchet/internal/config"
	"github.com/EnigmaCurry/ratchet/internal/sandbox"
	"github.com/EnigmaCurry/ratchet/internal/store"
	"github.com/EnigmaCurry/ratchet/internal/tlsutil"
)

func printUsage(w io.Writer) {
	fmt.Fprintln(w, `Usage: ratchet [--env-file PATH] <command> [flags]

Commands:
  serve                         Run the Ratchet control plane daemon (default)
  init                          Interactive / scripted setup writing ratchet.env
  doctor                        Run preflight checks (config, auth, TLS, runtime, FUSE, LLM)
  db clean-orphans              List left-over rows of deleted Pods and bots; delete them with --apply
  sandbox build|dockerfile      Build ratchet-sandbox image locally (Docker or experimental Podman) without cloning
  mcp servers|tools|call        Query and call configured MCP servers (stdio or Streamable HTTP)
  tls acme-dns register|check   Register acme-dns credentials or verify DNS CNAME
  service systemd               Print a hardened systemd service unit, or write it with --output PATH (--user for rootless)
  auth bootstrap|invite|users|sessions|revoke-all
                                Manage FIDO2 setup tokens, invites, users, and login sessions
  llm list|add-endpoint|add-model|set-default|test|grant|grants|revoke
                                Manage per-user LLM endpoints, models, and account defaults
  matrix registration           Print the Matrix appservice registration file (contains secrets)
  ssh-login|ssh-config|ssh-proxy
                                Pair workstation and tunnel SSH-over-WebSocket into Pods
  vault-reset                   Reset zero-knowledge Vault configuration
  help                          Show this help message`)
}

// stripEnvFileFlag extracts --env-file PATH or --env-file=PATH from args while
// leaving all other arguments intact (except for `init`, which handles
// --env-file as its output destination).
func stripEnvFileFlag(args []string) (rest []string, envFile string) {
	if len(args) > 0 && args[0] == "init" {
		return args, ""
	}
	rest = make([]string, 0, len(args))
	for i := 0; i < len(args); i++ {
		a := args[i]
		if a == "--env-file" && i+1 < len(args) {
			envFile = strings.TrimSpace(args[i+1])
			i++
			continue
		}
		if strings.HasPrefix(a, "--env-file=") {
			envFile = strings.TrimSpace(strings.TrimPrefix(a, "--env-file="))
			continue
		}
		rest = append(rest, a)
	}
	return rest, envFile
}

// ---------------------------------------------------------------------------
// ratchet init
// ---------------------------------------------------------------------------

type initOptions struct {
	EnvFile       string
	DataDir       string
	Domain        string
	TLSMode       string
	TLSCertFile   string
	TLSKeyFile    string
	ACMEDNSServer string
	ACMEEmail     string
	ACMEStaging   bool
	AuthMode      string
	OwnerUser     string
	ListenAddr    string
	DockerHost    string
	SkipRegister  bool
	NonInteract   bool
	HTTPClient    *http.Client
}

func runInit(args []string) int {
	fs := flag.NewFlagSet("init", flag.ContinueOnError)
	var opt initOptions
	fs.StringVar(&opt.EnvFile, "env-file", "", "Output env file path (default <data-dir>/ratchet.env)")
	fs.StringVar(&opt.DataDir, "data-dir", "", "Ratchet data directory, absolute path (default ~/.local/share/ratchet or /var/lib/ratchet)")
	fs.StringVar(&opt.Domain, "domain", "", "Public hostname (e.g. ratchet.example.com)")
	fs.StringVar(&opt.TLSMode, "tls-mode", "acme-dns", "TLS mode: acme-dns, acme-alpn, selfsigned, or files")
	fs.StringVar(&opt.TLSCertFile, "tls-cert-file", "", "PEM certificate chain file, absolute path (required with --tls-mode files)")
	fs.StringVar(&opt.TLSKeyFile, "tls-key-file", "", "PEM private key file, absolute path (required with --tls-mode files)")
	fs.StringVar(&opt.ACMEDNSServer, "acme-dns-server", "https://auth.acme-dns.io", "acme-dns API server URL")
	fs.StringVar(&opt.ACMEEmail, "acme-email", "", "Contact email for Let's Encrypt notifications")
	fs.BoolVar(&opt.ACMEStaging, "acme-staging", false, "Use Let's Encrypt staging CA")
	fs.StringVar(&opt.AuthMode, "auth-mode", "fido", "Auth mode: fido or proxy")
	fs.StringVar(&opt.OwnerUser, "owner-user", "owner", "Default owner username/email for FIDO bootstrap")
	fs.StringVar(&opt.ListenAddr, "listen-addr", "", "HTTPS listen address (default :443 for ACME/files, 127.0.0.1:8443 for selfsigned)")
	fs.StringVar(&opt.DockerHost, "docker-host", "", "Container runtime socket/host (auto-detected if empty)")
	fs.BoolVar(&opt.SkipRegister, "skip-register", false, "Skip automatic acme-dns registration")
	fs.BoolVar(&opt.NonInteract, "non-interactive", false, "Use flags/defaults without interactive prompts")
	fs.SetOutput(os.Stderr)
	if err := fs.Parse(args); err != nil {
		return 2
	}

	if err := executeInit(context.Background(), opt, os.Stdin, os.Stdout); err != nil {
		fmt.Fprintf(os.Stderr, "ratchet init: %v\n", err)
		return 1
	}
	return 0
}

func defaultInitDataDir() string {
	if os.Geteuid() == 0 {
		return "/var/lib/ratchet"
	}
	if home, err := os.UserHomeDir(); err == nil && home != "" {
		return filepath.Join(home, ".local", "share", "ratchet")
	}
	return "/data"
}

func executeInit(ctx context.Context, opt initOptions, in io.Reader, out io.Writer) error {
	if opt.DataDir == "" {
		opt.DataDir = defaultInitDataDir()
	}

	if !opt.NonInteract {
		br := bufio.NewReader(in)
		ask := func(label, def string) string {
			if def != "" {
				fmt.Fprintf(out, "%s [%s]: ", label, def)
			} else {
				fmt.Fprintf(out, "%s: ", label)
			}
			line, _ := br.ReadString('\n')
			line = strings.TrimSpace(line)
			if line == "" {
				return def
			}
			return line
		}
		fmt.Fprintln(out, "Ratchet Standalone Single-Binary Setup")
		fmt.Fprintln(out, "--------------------------------------")
		opt.DataDir = ask("Data directory", opt.DataDir)
		opt.AuthMode = strings.ToLower(ask("Auth mode (fido | proxy)", opt.AuthMode))
		if opt.AuthMode == "fido" {
			opt.OwnerUser = ask("Owner email/username", opt.OwnerUser)
		}
		opt.TLSMode = strings.ToLower(ask("TLS mode (acme-dns | acme-alpn | selfsigned | files)", opt.TLSMode))
		if opt.TLSMode != "selfsigned" {
			opt.Domain = strings.ToLower(ask("Public domain (e.g. ratchet.example.com)", opt.Domain))
		} else {
			opt.Domain = strings.ToLower(ask("Optional hostname for self-signed SAN", opt.Domain))
		}
		if opt.TLSMode == "acme-dns" {
			opt.ACMEDNSServer = ask("acme-dns server URL", opt.ACMEDNSServer)
		}
		if opt.TLSMode == "files" {
			opt.TLSCertFile = ask("PEM certificate chain file (absolute path)", opt.TLSCertFile)
			opt.TLSKeyFile = ask("PEM private key file (absolute path)", opt.TLSKeyFile)
		}
		if opt.TLSMode == "acme-alpn" || opt.TLSMode == "acme-dns" {
			opt.ACMEEmail = ask("Let's Encrypt contact email (optional)", opt.ACMEEmail)
		}
	}

	opt.TLSMode = strings.ToLower(strings.TrimSpace(opt.TLSMode))
	opt.TLSCertFile = strings.TrimSpace(opt.TLSCertFile)
	opt.TLSKeyFile = strings.TrimSpace(opt.TLSKeyFile)
	if opt.TLSMode == "files" && (opt.TLSCertFile == "" || opt.TLSKeyFile == "") {
		return errors.New("TLS mode files needs both a certificate and a key: set --tls-cert-file and --tls-key-file")
	}
	// The service does not start in this directory, so relative paths would
	// lead it elsewhere.
	if !filepath.IsAbs(opt.DataDir) {
		return fmt.Errorf("--data-dir must be an absolute path (got %q)", opt.DataDir)
	}
	if opt.TLSMode == "files" && (!filepath.IsAbs(opt.TLSCertFile) || !filepath.IsAbs(opt.TLSKeyFile)) {
		return fmt.Errorf("--tls-cert-file and --tls-key-file must be absolute paths (got %q and %q)", opt.TLSCertFile, opt.TLSKeyFile)
	}

	if err := checkEnvFileValues(opt); err != nil {
		return err
	}

	if opt.EnvFile == "" {
		opt.EnvFile = filepath.Join(opt.DataDir, "ratchet.env")
	}
	if err := os.MkdirAll(filepath.Dir(opt.EnvFile), 0o700); err != nil {
		return fmt.Errorf("create env dir: %w", err)
	}

	credsPath := filepath.Join(opt.DataDir, "tls", "acme-dns.json")
	var cnameLine string
	if opt.TLSMode == "acme-dns" && opt.Domain != "" && !opt.SkipRegister {
		if _, err := os.Stat(credsPath); os.IsNotExist(err) {
			creds, err := tlsutil.RegisterACMEDNS(ctx, opt.HTTPClient, opt.ACMEDNSServer, opt.Domain, nil)
			if err != nil {
				return fmt.Errorf("register acme-dns: %w", err)
			}
			if err := tlsutil.SaveACMEDNSCredentials(credsPath, creds); err != nil {
				return fmt.Errorf("save acme-dns credentials: %w", err)
			}
			cnameLine = creds.CNAMERecord()
		}
	}

	var b strings.Builder
	fmt.Fprintln(&b, "# Ratchet standalone configuration generated by `ratchet init`")
	fmt.Fprintf(&b, "RATCHET_DATA_DIR=%s\n", envQuote(opt.DataDir))
	fmt.Fprintf(&b, "RATCHET_AUTH_MODE=%s\n", envQuote(opt.AuthMode))
	if opt.OwnerUser != "" {
		fmt.Fprintf(&b, "RATCHET_OWNER_USER=%s\n", envQuote(opt.OwnerUser))
	}
	fmt.Fprintf(&b, "RATCHET_TLS_MODE=%s\n", envQuote(opt.TLSMode))
	if opt.Domain != "" {
		fmt.Fprintf(&b, "RATCHET_TLS_DOMAIN=%s\n", envQuote(opt.Domain))
		publicURL := "https://" + opt.Domain
		if opt.ListenAddr != "" {
			if _, port, err := net.SplitHostPort(opt.ListenAddr); err == nil && port != "" && port != "443" {
				publicURL += ":" + port
			}
		}
		fmt.Fprintf(&b, "RATCHET_PUBLIC_URL=%s\n", envQuote(publicURL))
	}
	if opt.ListenAddr != "" {
		fmt.Fprintf(&b, "RATCHET_LISTEN_ADDR=%s\n", envQuote(opt.ListenAddr))
	}
	if opt.TLSMode == "files" {
		fmt.Fprintf(&b, "RATCHET_TLS_CERT_FILE=%s\n", envQuote(opt.TLSCertFile))
		fmt.Fprintf(&b, "RATCHET_TLS_KEY_FILE=%s\n", envQuote(opt.TLSKeyFile))
	}
	if opt.TLSMode == "acme-dns" {
		fmt.Fprintf(&b, "RATCHET_ACME_DNS_SERVER=%s\n", envQuote(opt.ACMEDNSServer))
		fmt.Fprintf(&b, "RATCHET_ACME_DNS_CREDENTIALS_FILE=%s\n", envQuote(credsPath))
	}
	if opt.ACMEEmail != "" {
		fmt.Fprintf(&b, "RATCHET_ACME_EMAIL=%s\n", envQuote(opt.ACMEEmail))
	}
	if opt.ACMEStaging {
		fmt.Fprintln(&b, "RATCHET_ACME_STAGING=true")
	}
	if opt.DockerHost != "" {
		fmt.Fprintf(&b, "RATCHET_DOCKER_HOST=%s\n", envQuote(opt.DockerHost))
	}
	fmt.Fprintln(&b, "# LLM endpoints and models are configured per user during web onboarding or via `ratchet llm`.")

	tmp := opt.EnvFile + ".tmp"
	if err := os.WriteFile(tmp, []byte(b.String()), 0o600); err != nil {
		return fmt.Errorf("write %q: %w", tmp, err)
	}
	if err := os.Chmod(tmp, 0o600); err != nil {
		_ = os.Remove(tmp)
		return err
	}
	if err := os.Rename(tmp, opt.EnvFile); err != nil {
		_ = os.Remove(tmp)
		return fmt.Errorf("rename %q: %w", opt.EnvFile, err)
	}

	fmt.Fprintf(out, "\nWrote configuration to %s (mode 0600).\n", opt.EnvFile)
	if cnameLine != "" {
		fmt.Fprintln(out, "\nAdd this DNS CNAME record once so Let's Encrypt can validate via acme-dns:")
		fmt.Fprintf(out, "  %s\n", cnameLine)
		fmt.Fprintf(out, "\nVerify propagation with:\n  ratchet --env-file %s tls acme-dns check\n", opt.EnvFile)
	}
	envFile := opt.EnvFile
	if abs, err := filepath.Abs(envFile); err == nil {
		envFile = abs
	}
	printNextSteps(out, os.Geteuid() == 0, envFile, opt.DataDir)
	return nil
}

// printNextSteps prints how to go on after `ratchet init`, as in "Option A" of
// docs/setup.md. Root is setting up the system service, which runs as another
// user: doctor run as root would not see what that user cannot read or write.
func printNextSteps(out io.Writer, root bool, envFile, dataDir string) {
	env, data := shellQuote(envFile), shellQuote(dataDir)
	if root {
		fmt.Fprintf(out, `
Next steps, for a system service (see "Option A" in docs/setup.md):
  1. Create the service's user, if you have not yet, and give it the data directory:
       useradd --system --user-group --home-dir %[2]s --shell /usr/sbin/nologin ratchet
       usermod -aG docker ratchet
       install -d -o ratchet -g ratchet -m 750 %[2]s
       chown -R ratchet:ratchet %[2]s
  2. Build the Pod sandbox image:
       ratchet sandbox build
  3. Check the setup as that user (root can also read and write what it cannot):
       systemd-run --collect --pipe --wait --uid=ratchet -p EnvironmentFile=%[1]s /usr/local/bin/ratchet doctor
  4. Install and start the service:
       ratchet service systemd --env-file %[1]s --output /etc/systemd/system/ratchet.service
       systemctl daemon-reload
       systemctl enable --now ratchet
`, env, data)
		return
	}
	fmt.Fprintf(out, `
Next steps:
  1. Build the Pod sandbox image:
       ratchet sandbox build
  2. Check the setup:
       ratchet --env-file %[1]s doctor
  3. Install and start a systemd --user service:
       mkdir -p ~/.config/systemd/user
       ratchet service systemd --user --env-file %[1]s --output ~/.config/systemd/user/ratchet.service
       systemctl --user daemon-reload
       systemctl --user enable --now ratchet
     or run it in the foreground:
       ratchet --env-file %[1]s serve
`, env)
}

// shellQuote quotes s for a POSIX shell when it needs it.
func shellQuote(s string) string {
	plain := func(r rune) bool {
		return r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9' || strings.ContainsRune("_./:@%+=,-", r)
	}
	if s != "" && strings.TrimFunc(s, plain) == "" {
		return s
	}
	return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'"
}

// checkEnvFileValues refuses control characters in the options that go into the
// env file: a newline would add a line of its own to it.
func checkEnvFileValues(opt initOptions) error {
	for _, f := range []struct{ flag, val string }{
		{"data-dir", opt.DataDir},
		{"auth-mode", opt.AuthMode},
		{"owner-user", opt.OwnerUser},
		{"tls-mode", opt.TLSMode},
		{"domain", opt.Domain},
		{"listen-addr", opt.ListenAddr},
		{"tls-cert-file", opt.TLSCertFile},
		{"tls-key-file", opt.TLSKeyFile},
		{"acme-dns-server", opt.ACMEDNSServer},
		{"acme-email", opt.ACMEEmail},
		{"docker-host", opt.DockerHost},
	} {
		if strings.ContainsFunc(f.val, unicode.IsControl) {
			return fmt.Errorf("--%s contains a newline or other control character: %q", f.flag, f.val)
		}
	}
	return nil
}

func envQuote(v string) string {
	if strings.ContainsAny(v, " \t#\"'") {
		return `"` + strings.ReplaceAll(v, `"`, `\"`) + `"`
	}
	return v
}

// ---------------------------------------------------------------------------
// ratchet tls acme-dns <register|check>
// ---------------------------------------------------------------------------

func runTLS(args []string) int {
	if len(args) < 2 || args[0] != "acme-dns" {
		fmt.Fprintln(os.Stderr, "usage: ratchet tls acme-dns <register|check> [flags]")
		return 2
	}
	switch args[1] {
	case "register":
		return runTLSAcmeDNSRegister(args[2:])
	case "check":
		return runTLSAcmeDNSCheck(args[2:])
	default:
		fmt.Fprintf(os.Stderr, "ratchet tls acme-dns: unknown subcommand %q\n", args[1])
		return 2
	}
}

func runTLSAcmeDNSRegister(args []string) int {
	cfg := config.FromEnv()
	fs := flag.NewFlagSet("tls acme-dns register", flag.ContinueOnError)
	server := fs.String("server", cfg.ACMEDNSServer, "acme-dns API server URL")
	domain := fs.String("domain", cfg.EffectiveTLSDomain(), "Domain to obtain TLS certificate for")
	outPath := fs.String("out", cfg.ACMEDNSCredentialsFile, "Output JSON credentials path")
	allowFrom := fs.String("allow-from", "", "Optional comma-separated CIDR allowlist for acme-dns /update")
	ifMissing := fs.Bool("if-missing", false, "Keep existing credentials at --out (print their CNAME) instead of registering again")
	fs.SetOutput(os.Stderr)
	if err := fs.Parse(args); err != nil {
		return 2
	}
	if *ifMissing {
		if existing, err := tlsutil.LoadACMEDNSCredentials(*outPath); err == nil {
			fmt.Printf("acme-dns credentials already present at %s.\n", *outPath)
			fmt.Println("Required CNAME record:")
			fmt.Printf("  %s\n", existing.CNAMERecord())
			printPreviewCNAME(cfg, existing)
			return 0
		} else if !errors.Is(err, os.ErrNotExist) {
			fmt.Fprintf(os.Stderr, "ratchet tls acme-dns register: %v\n", err)
			return 1
		}
	}
	var cidrs []string
	for _, p := range strings.Split(*allowFrom, ",") {
		if s := strings.TrimSpace(p); s != "" {
			cidrs = append(cidrs, s)
		}
	}
	creds, err := tlsutil.RegisterACMEDNS(context.Background(), nil, *server, *domain, cidrs)
	if err != nil {
		fmt.Fprintf(os.Stderr, "ratchet tls acme-dns register: %v\n", err)
		return 1
	}
	if err := tlsutil.SaveACMEDNSCredentials(*outPath, creds); err != nil {
		fmt.Fprintf(os.Stderr, "ratchet tls acme-dns register: %v\n", err)
		return 1
	}
	fmt.Printf("Saved acme-dns credentials to %s (0600).\n", *outPath)
	fmt.Println("Add this CNAME record to your DNS zone:")
	fmt.Printf("  %s\n", creds.CNAMERecord())
	printPreviewCNAME(cfg, creds)
	return 0
}

// printPreviewCNAME prints the second record Pod Preview needs: the wildcard
// certificate for RATCHET_PREVIEW_DOMAIN is validated through the same
// acme-dns registration, at the preview domain's own _acme-challenge name.
func printPreviewCNAME(cfg config.Config, creds tlsutil.ACMEDNSCredentials) {
	if !cfg.PreviewEnabled() {
		return
	}
	fmt.Printf("Pod Preview (%s) also needs:\n", cfg.PreviewWildcard())
	fmt.Printf("  %s\n", creds.CNAMERecordFor(cfg.PreviewDomain))
	fmt.Printf("and a wildcard address record pointing %s at this server.\n", cfg.PreviewWildcard())
}

func runTLSAcmeDNSCheck(args []string) int {
	cfg := config.FromEnv()
	fs := flag.NewFlagSet("tls acme-dns check", flag.ContinueOnError)
	domain := fs.String("domain", cfg.EffectiveTLSDomain(), "Domain to verify")
	file := fs.String("file", cfg.ACMEDNSCredentialsFile, "acme-dns credentials JSON path")
	fs.SetOutput(os.Stderr)
	if err := fs.Parse(args); err != nil {
		return 2
	}
	creds, err := tlsutil.LoadACMEDNSCredentials(*file)
	if err != nil {
		fmt.Fprintf(os.Stderr, "ratchet tls acme-dns check: %v\n", err)
		return 1
	}
	dom := strings.TrimSpace(*domain)
	if dom == "" {
		dom = creds.Domain
	}
	actual, ok, err := tlsutil.CheckACMEDNSCNAME(context.Background(), nil, dom, creds.FullDomain)
	if err != nil {
		fmt.Fprintf(os.Stderr, "FAIL: lookup _acme-challenge.%s: %v\nExpected: %s\n", dom, err, creds.CNAMERecord())
		return 1
	}
	if !ok {
		fmt.Fprintf(os.Stderr, "FAIL: _acme-challenge.%s points to %q, expected %q\n", dom, actual, creds.FullDomain)
		return 1
	}
	fmt.Printf("PASS: _acme-challenge.%s -> %s\n", dom, actual)
	// Pod Preview's wildcard certificate needs its own CNAME. Only checked
	// when verifying the configured domain, not an explicit --domain.
	if cfg.PreviewEnabled() && dom == cfg.EffectiveTLSDomain() {
		pd := cfg.PreviewDomain
		actual, ok, err := tlsutil.CheckACMEDNSCNAME(context.Background(), nil, pd, creds.FullDomain)
		if err != nil {
			fmt.Fprintf(os.Stderr, "FAIL: lookup _acme-challenge.%s (Pod Preview): %v\nExpected: %s\n", pd, err, creds.CNAMERecordFor(pd))
			return 1
		}
		if !ok {
			fmt.Fprintf(os.Stderr, "FAIL: _acme-challenge.%s (Pod Preview) points to %q, expected %q\n", pd, actual, creds.FullDomain)
			return 1
		}
		fmt.Printf("PASS: _acme-challenge.%s -> %s (Pod Preview)\n", pd, actual)
	}
	return 0
}

// ---------------------------------------------------------------------------
// ratchet service systemd
// ---------------------------------------------------------------------------

// runService prints a systemd unit. loadedEnvFile is the global --env-file (""
// when not given), which main has already taken out of args.
func runService(args []string, loadedEnvFile string, out io.Writer) int {
	if len(args) == 0 || args[0] != "systemd" {
		fmt.Fprintln(os.Stderr, "usage: ratchet service systemd [--user] [--bin PATH] [--env-file PATH] [--data-dir PATH] [--output PATH]")
		return 2
	}
	cfg := config.FromEnv()
	fs := flag.NewFlagSet("service systemd", flag.ContinueOnError)
	defaultEnvFile := loadedEnvFile
	if defaultEnvFile == "" {
		defaultEnvFile = filepath.Join(cfg.DataDir, "ratchet.env")
	}
	userUnit := fs.Bool("user", false, "Generate a rootless systemd --user unit (for experimental rootless Podman)")
	binPath := fs.String("bin", "/usr/local/bin/ratchet", "Path to ratchet binary")
	envFile := fs.String("env-file", defaultEnvFile, "Path to ratchet.env file")
	dataDir := fs.String("data-dir", cfg.DataDir, "Path to Ratchet data directory")
	serviceUser := fs.String("service-user", "ratchet", "System user for system-wide systemd unit")
	output := fs.String("output", "", "Write the unit to this file instead of standard output")
	fs.SetOutput(os.Stderr)
	if err := fs.Parse(args[1:]); err != nil {
		return 2
	}
	// systemd ignores an EnvironmentFile= that is not absolute.
	absEnvFile, err := filepath.Abs(*envFile)
	if err != nil {
		fmt.Fprintf(os.Stderr, "ratchet service systemd: env file %q: %v\n", *envFile, err)
		return 1
	}
	unit := renderSystemdUnit(*userUnit, *binPath, absEnvFile, *dataDir, *serviceUser)
	if *output == "" {
		fmt.Fprint(out, unit)
		return 0
	}
	if err := writeUnitFile(*output, unit); err != nil {
		fmt.Fprintf(os.Stderr, "ratchet service systemd: %v\n", err)
		return 1
	}
	fmt.Fprintf(out, "Wrote %s\n", *output)
	return 0
}

// writeUnitFile writes a complete unit file or nothing: unlike a shell
// redirection, a failure leaves neither an empty file nor a damaged old one. It
// replaces regular files only, not a symlink, device or directory.
func writeUnitFile(path, unit string) error {
	path = filepath.Clean(path)
	if st, err := os.Lstat(path); err == nil && !st.Mode().IsRegular() {
		return fmt.Errorf("--output %s exists and is not a regular file; nothing was changed", path)
	} else if err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	tmp, err := os.CreateTemp(filepath.Dir(path), "."+filepath.Base(path)+".*")
	if err != nil {
		return err
	}
	defer os.Remove(tmp.Name()) // fails harmlessly after the rename
	_, err = tmp.WriteString(unit)
	if err == nil {
		err = tmp.Chmod(0o644)
	}
	if cerr := tmp.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		return err
	}
	return os.Rename(tmp.Name(), path)
}

func renderSystemdUnit(userUnit bool, binPath, envFile, dataDir, serviceUser string) string {
	if userUnit {
		return fmt.Sprintf(`# Rootless user service (~/.config/systemd/user/ratchet.service)
# Enable with:
#   systemctl --user daemon-reload
#   systemctl --user enable --now ratchet.service
#   loginctl enable-linger "$USER"
# Tip: to bind :443 without root, either run on :8443 or set:
#   sudo sysctl -w net.ipv4.ip_unprivileged_port_start=443

[Unit]
Description=Ratchet Control Plane (rootless)
After=network-online.target podman.socket
Wants=network-online.target podman.socket

[Service]
Type=simple
EnvironmentFile=%s
ExecStart=%s serve
ExecReload=/bin/kill -HUP $MAINPID
Restart=on-failure
RestartSec=3

[Install]
WantedBy=default.target
`, envFile, binPath)
	}
	return fmt.Sprintf(`# System service (/etc/systemd/system/ratchet.service)
# Enable with:
#   sudo systemctl daemon-reload
#   sudo systemctl enable --now ratchet.service

[Unit]
Description=Ratchet Control Plane
After=network-online.target docker.service podman.socket
Wants=network-online.target

[Service]
Type=simple
User=%s
Group=%s
EnvironmentFile=%s
ExecStart=%s serve
ExecReload=/bin/kill -HUP $MAINPID
Restart=on-failure
RestartSec=3
AmbientCapabilities=CAP_NET_BIND_SERVICE
CapabilityBoundingSet=CAP_NET_BIND_SERVICE
NoNewPrivileges=true
PrivateTmp=true
ProtectSystem=strict
ProtectHome=read-only
ReadWritePaths=%s

[Install]
WantedBy=multi-user.target
`, serviceUser, serviceUser, envFile, binPath, dataDir)
}

// ---------------------------------------------------------------------------
// ratchet doctor
// ---------------------------------------------------------------------------

type doctorCheck struct {
	Name   string
	Status string // PASS, INFO, WARN, FAIL
	Detail string
}

type doctorDeps struct {
	Resolver    tlsutil.CNAMEResolver
	HTTPClient  *http.Client
	FusePath    string
	InContainer *bool
}

func runDoctor(args []string) int {
	fs := flag.NewFlagSet("doctor", flag.ContinueOnError)
	fs.SetOutput(os.Stderr)
	if err := fs.Parse(args); err != nil {
		return 2
	}
	cfg := config.FromEnv()
	checks := runDoctorChecks(context.Background(), cfg, doctorDeps{})
	failed := false
	for _, c := range checks {
		fmt.Printf("[%s] %-22s %s\n", c.Status, c.Name, c.Detail)
		if c.Status == "FAIL" {
			failed = true
		}
	}
	if failed {
		return 1
	}
	return 0
}

func runDoctorChecks(ctx context.Context, cfg config.Config, deps doctorDeps) []doctorCheck {
	var checks []doctorCheck
	add := func(name, status, detail string) {
		checks = append(checks, doctorCheck{Name: name, Status: status, Detail: detail})
	}

	// 1. Config validation
	if err := cfg.Validate(); err != nil {
		add("config", "FAIL", err.Error())
	} else {
		add("config", "PASS", fmt.Sprintf("auth=%s tls=%s listen=%s", cfg.EffectiveAuthMode(), cfg.EffectiveTLSMode(), cfg.EffectiveListenAddr()))
	}
	for _, w := range cfg.LimitWarnings {
		add("limits", "WARN", w)
	}

	// 2. Data dir writability
	if err := os.MkdirAll(cfg.DataDir, 0o755); err != nil {
		add("data-dir", "FAIL", fmt.Sprintf("cannot create %q: %v", cfg.DataDir, err))
	} else {
		probe := filepath.Join(cfg.DataDir, ".doctor-write-probe")
		if err := os.WriteFile(probe, []byte("ok"), 0o600); err != nil {
			add("data-dir", "FAIL", fmt.Sprintf("%q not writable: %v", cfg.DataDir, err))
		} else {
			_ = os.Remove(probe)
			add("data-dir", "PASS", fmt.Sprintf("%s writable", cfg.DataDir))
		}
	}

	// 3. Auth mode & enrolled FIDO keys
	if cfg.EffectiveAuthMode() == "fido" {
		const none = "0 login passkeys enrolled (run `ratchet auth bootstrap` or start daemon for one-time URL)"
		st, err := store.OpenReadOnly(cfg.DBPath)
		if errors.Is(err, os.ErrNotExist) {
			add("fido-auth", "WARN", none)
		} else if errors.Is(err, store.ErrOtherSchema) {
			add("fido-auth", "WARN", fmt.Sprintf("login passkeys not checked: %v", err))
		} else if err != nil {
			add("fido-auth", "FAIL", fmt.Sprintf("open db %q: %v", cfg.DBPath, err))
		} else {
			n, cerr := st.CountLoginCredentials(ctx)
			_ = st.Close()
			if cerr != nil {
				add("fido-auth", "FAIL", cerr.Error())
			} else if n == 0 {
				add("fido-auth", "WARN", none)
			} else {
				add("fido-auth", "PASS", fmt.Sprintf("%d login passkey(s) enrolled (rp_id=%s)", n, cfg.EffectiveRPID()))
			}
		}
	} else {
		add("auth", "PASS", fmt.Sprintf("mode=%s", cfg.EffectiveAuthMode()))
	}

	// 4. TLS readiness (HTTPS only and always)
	switch cfg.EffectiveTLSMode() {
	case "selfsigned":
		add("tls-selfsigned", "PASS", "ACME disabled; using persisted self-signed certificate for dev/LAN HTTPS")
	case "acme-dns":
		creds, err := tlsutil.LoadACMEDNSCredentials(cfg.ACMEDNSCredentialsFile)
		if err != nil {
			add("tls-acme-dns", "FAIL", fmt.Sprintf("missing/invalid %s (%v) — run `ratchet tls acme-dns register`", cfg.ACMEDNSCredentialsFile, err))
		} else {
			dom := cfg.EffectiveTLSDomain()
			if dom == "" {
				dom = creds.Domain
			}
			actual, ok, cerr := tlsutil.CheckACMEDNSCNAME(ctx, deps.Resolver, dom, creds.FullDomain)
			if cerr != nil {
				add("tls-acme-dns", "WARN", fmt.Sprintf("credentials OK; CNAME lookup _acme-challenge.%s failed (%v); expected %s", dom, cerr, creds.CNAMERecord()))
			} else if !ok {
				add("tls-acme-dns", "FAIL", fmt.Sprintf("_acme-challenge.%s CNAME=%q, expected %q", dom, actual, creds.FullDomain))
			} else {
				add("tls-acme-dns", "PASS", fmt.Sprintf("_acme-challenge.%s -> %s", dom, actual))
			}
			if cfg.PreviewEnabled() {
				pd := cfg.PreviewDomain
				pActual, pOK, pErr := tlsutil.CheckACMEDNSCNAME(ctx, deps.Resolver, pd, creds.FullDomain)
				if pErr != nil {
					add("tls-preview-acme-dns", "WARN", fmt.Sprintf("CNAME lookup _acme-challenge.%s failed (%v); expected %s", pd, pErr, creds.CNAMERecordFor(pd)))
				} else if !pOK {
					add("tls-preview-acme-dns", "FAIL", fmt.Sprintf("_acme-challenge.%s CNAME=%q, expected %q", pd, pActual, creds.FullDomain))
				} else {
					add("tls-preview-acme-dns", "PASS", fmt.Sprintf("_acme-challenge.%s -> %s (Pod Preview)", pd, pActual))
				}
			}
		}
	case "acme-alpn":
		dom := cfg.EffectiveTLSDomain()
		if dom == "" {
			add("tls-acme-alpn", "FAIL", "no public domain configured")
		} else {
			add("tls-acme-alpn", "PASS", fmt.Sprintf("domain=%s challenge=tls-alpn-01 staging=%v (compatible with Traefik TLS passthrough)", dom, cfg.ACMEStaging))
		}
	case "files":
		rel, err := tlsutil.NewFileCertReloader(cfg.TLSCertFile, cfg.TLSKeyFile)
		if err != nil {
			add("tls-files", "FAIL", err.Error())
		} else {
			if exp, eerr := rel.CertExpiry(); eerr == nil {
				days := int(time.Until(exp).Hours() / 24)
				if time.Now().After(exp) {
					add("tls-files", "FAIL", fmt.Sprintf("certificate EXPIRED at %s", exp.Format(time.RFC3339)))
				} else if days < 14 {
					add("tls-files", "WARN", fmt.Sprintf("certificate expires in %d day(s) (%s)", days, exp.Format(time.RFC3339)))
				} else {
					add("tls-files", "PASS", fmt.Sprintf("valid, expires in %d day(s) (%s)", days, exp.Format(time.RFC3339)))
				}
			} else {
				add("tls-files", "PASS", "certificate and key loaded")
			}
			if cfg.PreviewEnabled() {
				w := cfg.PreviewWildcard()
				if !rel.CoversHosts(w) {
					add("tls-preview-files", "WARN", fmt.Sprintf("certificate %s does not cover %s (Pod Preview hostnames will fail TLS)", cfg.TLSCertFile, w))
				} else {
					add("tls-preview-files", "PASS", fmt.Sprintf("certificate covers %s (Pod Preview)", w))
				}
			}
		}
	}

	// 5. Container runtime socket reachability & capability inspection
	if err := pingContainerRuntime(ctx, cfg.DockerHost); err != nil {
		tip := ""
		if strings.Contains(cfg.DockerHost, "podman") || cfg.ContainerRuntime == "podman" {
			tip = " (enable with `systemctl --user enable --now podman.socket`)"
		}
		add("container-runtime", "WARN", fmt.Sprintf("%s unreachable: %v%s", cfg.DockerHost, err, tip))
		why := "the container engine is unreachable"
		if strings.HasPrefix(strings.TrimSpace(cfg.DockerHost), "ssh://") {
			why = "this check does not support ssh:// engines"
		}
		add(orphanCheck, "INFO", "check for left-over Pod resources skipped: "+why)
	} else {
		detail := fmt.Sprintf("%s reachable", cfg.DockerHost)
		status := "PASS"
		isPodman := strings.EqualFold(cfg.ContainerRuntime, "podman") || strings.Contains(strings.ToLower(cfg.DockerHost), "podman")
		if dc, derr := sandbox.NewDockerClient(cfg.DockerHost); derr == nil {
			if info, ierr := dc.InspectRuntime(ctx); ierr == nil {
				if info.IsPodman() {
					isPodman = true
				}
				mode := info.Kind
				if info.Rootless {
					mode += " (rootless)"
				}
				detail = fmt.Sprintf("%s [%s, cgroup=v%s, swap_limit=%v, selinux=%v, apparmor=%v]",
					cfg.DockerHost, mode, info.CgroupVersion, info.SwapLimit, info.SELinux, info.AppArmor)
				if info.IsPodman() && info.Rootless && cfg.GlobalSkillsHostPath != "" {
					if st, serr := os.Stat(cfg.GlobalSkillsHostPath); serr == nil && st.Mode().Perm()&0o005 != 0o005 {
						add("global-skills", "WARN", fmt.Sprintf("%s lacks world read+execute (mode %04o): rootless Podman maps container uid 1000 to a host subuid, so the global skills path needs o+rX (e.g. chmod o+rX %s) to be readable inside Pods", cfg.GlobalSkillsHostPath, st.Mode().Perm(), cfg.GlobalSkillsHostPath))
					}
				}
			}
		}
		if isPodman {
			status = "WARN"
			detail += " — Podman backend is EXPERIMENTAL"
		}
		add("container-runtime", status, detail)
		checks = append(checks, orphanDoctorChecks(ctx, cfg)...)
	}

	// 6. /dev/fuse availability (for encrypted Pods)
	fusePath := deps.FusePath
	if fusePath == "" {
		fusePath = "/dev/fuse"
	}
	if _, err := os.Stat(fusePath); err != nil {
		if doctorInContainerOrRemoteRuntime(cfg, deps.InContainer) {
			add("fuse", "WARN", fmt.Sprintf("%s unavailable in this environment (expected inside a control-plane container or against a remote container host; encrypted Pods attach /dev/fuse on the container host via ratchet-crypt-* helpers)", fusePath))
		} else {
			add("fuse", "WARN", fmt.Sprintf("%s unavailable (encrypted Pods require FUSE on the container host)", fusePath))
		}
	} else {
		add("fuse", "PASS", fmt.Sprintf("%s present", fusePath))
	}

	// 7. Per-user LLM configuration in SQLite (no daemon-level LLM env vars)
	if _, serr := os.Stat(cfg.DBPath); serr != nil {
		add("llm", "PASS", "no database yet (configure LLM endpoints/models on first sign-in or via `ratchet llm`)")
	} else if st, oerr := store.OpenReadOnly(cfg.DBPath); oerr != nil {
		add("llm", "WARN", fmt.Sprintf("cannot inspect LLM config in %s: %v", cfg.DBPath, oerr))
	} else {
		epCount, modelCount, cerr := st.CountLLMEndpointsAndModels(ctx)
		_ = st.Close()
		if cerr != nil {
			add("llm", "WARN", fmt.Sprintf("cannot query LLM tables: %v", cerr))
		} else if epCount == 0 {
			add("llm", "PASS", "0 LLM endpoints configured yet (configure on first sign-in or via `ratchet llm`)")
		} else {
			add("llm", "PASS", fmt.Sprintf("%d LLM endpoint(s), %d model(s) configured in database", epCount, modelCount))
		}
	}
	if leg := config.ReadLegacyLLMEnv(); len(leg.SetVars) > 0 {
		add("llm-legacy-env", "WARN", fmt.Sprintf("deprecated daemon LLM env vars still set (%s); remove after one-time upgrade import", strings.Join(leg.SetVars, ", ")))
	}
	for _, w := range cfg.DeprecatedVoiceKeyWarnings() {
		add("voice-legacy-key", "WARN", w)
	}

	// 8. Rows of the database that a deleted Pod or bot left behind
	checks = append(checks, orphanRowsDoctorChecks(ctx, cfg)...)
	checks = append(checks, parkedEventsDoctorChecks(ctx, cfg)...)
	checks = append(checks, webhookSecretDoctorChecks(ctx, cfg)...)

	// 9. Matrix bridge (only when enabled)
	return append(checks, matrixDoctorChecks(ctx, cfg, deps.HTTPClient)...)
}

func doctorInContainerOrRemoteRuntime(cfg config.Config, override *bool) bool {
	if override != nil {
		return *override
	}
	for _, marker := range []string{"/.dockerenv", "/run/.containerenv"} {
		if _, err := os.Stat(marker); err == nil {
			return true
		}
	}
	h := strings.ToLower(strings.TrimSpace(cfg.DockerHost))
	return strings.HasPrefix(h, "tcp://") || strings.HasPrefix(h, "ssh://") ||
		strings.HasPrefix(h, "http://") || strings.HasPrefix(h, "https://")
}

func pingContainerRuntime(ctx context.Context, host string) error {
	host = strings.TrimSpace(host)
	if strings.HasPrefix(host, "unix://") {
		sockPath := strings.TrimPrefix(host, "unix://")
		c := &http.Client{
			Timeout: 3 * time.Second,
			Transport: &http.Transport{
				DialContext: func(dctx context.Context, _, _ string) (net.Conn, error) {
					return (&net.Dialer{Timeout: 2 * time.Second}).DialContext(dctx, "unix", sockPath)
				},
			},
		}
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, "http://docker/_ping", nil)
		if err != nil {
			return err
		}
		resp, err := c.Do(req)
		if err != nil {
			return err
		}
		defer resp.Body.Close()
		if resp.StatusCode >= 400 {
			return fmt.Errorf("HTTP %d", resp.StatusCode)
		}
		return nil
	}
	if strings.HasPrefix(host, "tcp://") || strings.HasPrefix(host, "http://") || strings.HasPrefix(host, "https://") {
		u := host
		if strings.HasPrefix(u, "tcp://") {
			u = "http://" + strings.TrimPrefix(u, "tcp://")
		}
		c := &http.Client{Timeout: 3 * time.Second}
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, strings.TrimRight(u, "/")+"/_ping", nil)
		if err != nil {
			return err
		}
		resp, err := c.Do(req)
		if err != nil {
			return err
		}
		defer resp.Body.Close()
		if resp.StatusCode >= 400 {
			return fmt.Errorf("HTTP %d", resp.StatusCode)
		}
		return nil
	}
	return fmt.Errorf("unsupported ping scheme for %q", host)
}
