package main

import (
	"bufio"
	"context"
	"flag"
	"fmt"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"syscall"

	"github.com/EnigmaCurry/ratchet/internal/sshclient"
)

// runSSHLogin pairs this workstation with a one-time pair code.
func runSSHLogin(args []string) int {
	fs := flag.NewFlagSet("ssh-login", flag.ContinueOnError)
	code := fs.String("code", "", "One-time pair code from Settings -> SSH Access")
	name := fs.String("name", "", "Workstation name (default: os.Hostname())")
	pubkey := fs.String("pubkey", "", "Path to an SSH public key to register (default ~/.ssh/id_ed25519.pub, fallback id_rsa.pub)")
	noPubkey := fs.Bool("no-pubkey", false, "Do not register an SSH public key")
	config := fs.String("config", "", "Config file path (default ~/.config/ratchet/ssh.json)")
	fs.SetOutput(os.Stderr)
	if err := parseInterspersedFlags(fs, args); err != nil {
		return 2
	}
	if fs.NArg() != 1 {
		fmt.Fprintln(os.Stderr, "usage: ratchet ssh-login <server-url> [--code CODE] [--name NAME] [--pubkey PATH] [--no-pubkey] [--config PATH]")
		return 2
	}
	serverURL := sshclient.NormalizeServerURL(fs.Arg(0))

	pairCode := strings.TrimSpace(*code)
	if pairCode == "" {
		fmt.Fprint(os.Stderr, "Pair code: ")
		line, err := bufio.NewReader(os.Stdin).ReadString('\n')
		if err == nil {
			pairCode = strings.TrimSpace(line)
		}
	}

	wsName := strings.TrimSpace(*name)
	if wsName == "" {
		wsName, _ = os.Hostname()
	}

	var sshPubkey string
	if !*noPubkey {
		sshPubkey = readPublicKey(*pubkey)
	}

	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()

	cfg, keyAdded, err := sshclient.RegisterClient(ctx, serverURL, pairCode, wsName, sshPubkey, nil)
	if err != nil {
		fmt.Fprintf(os.Stderr, "ratchet ssh-login: %v\n", err)
		return 1
	}

	if err := cfg.Save(*config); err != nil {
		fmt.Fprintf(os.Stderr, "ratchet ssh-login: save config: %v\n", err)
		return 1
	}
	savedPath := *config
	if savedPath == "" {
		savedPath = sshclient.DefaultConfigPath()
	}

	fmt.Printf("Paired workstation %q as user %q.\n", wsName, cfg.User)
	if keyAdded {
		fmt.Println("Registered your SSH public key with Ratchet.")
	}
	fmt.Printf("Saved config to %s\n", savedPath)
	fmt.Println("Hint: run `ratchet ssh-config >> ~/.ssh/config`, then `ssh my-pod.ratchet`.")
	return 0
}

func readPublicKey(path string) string {
	if path == "" {
		home, err := os.UserHomeDir()
		if err != nil {
			return ""
		}
		for _, p := range []string{
			filepath.Join(home, ".ssh", "id_ed25519.pub"),
			filepath.Join(home, ".ssh", "id_rsa.pub"),
		} {
			if b, err := os.ReadFile(p); err == nil {
				return strings.TrimSpace(string(b))
			}
		}
		return ""
	}
	b, err := os.ReadFile(path)
	if err != nil {
		fmt.Fprintf(os.Stderr, "ratchet ssh-login: warning: cannot read public key %s: %v\n", path, err)
		return ""
	}
	return strings.TrimSpace(string(b))
}

// runSSHConfig prints the ready-to-paste ~/.ssh/config block.
func runSSHConfig(args []string) int {
	fs := flag.NewFlagSet("ssh-config", flag.ContinueOnError)
	suffix := fs.String("suffix", ".ratchet", "Host suffix to match")
	binary := fs.String("binary", "ratchet", "Path to the ratchet binary used by ProxyCommand")
	config := fs.String("config", "", "Config file path (unused; accepted for symmetry with ssh-login)")
	fs.SetOutput(os.Stderr)
	if err := parseInterspersedFlags(fs, args); err != nil {
		return 2
	}
	if fs.NArg() != 0 {
		fmt.Fprintln(os.Stderr, "usage: ratchet ssh-config [--suffix .ratchet] [--binary ratchet] [--config PATH]")
		return 2
	}
	_ = config
	fmt.Print(sshclient.SSHConfigBlock(*suffix, *binary))
	return 0
}

// runSSHProxy bridges stdin/stdout to a Pod's SSH stream over WebSocket.
func runSSHProxy(args []string) int {
	fs := flag.NewFlagSet("ssh-proxy", flag.ContinueOnError)
	config := fs.String("config", "", "Config file path (default ~/.config/ratchet/ssh.json)")
	unlock := fs.String("unlock", "auto", "Unlock provider: auto, hid, fido2-assert, browser, or none")
	timeout := fs.Duration("timeout", sshclient.DefaultProxyTimeout, "Timeout for the FIDO unlock (touch) phase")
	fs.SetOutput(os.Stderr)
	if err := parseInterspersedFlags(fs, args); err != nil {
		return 2
	}
	if fs.NArg() != 1 {
		fmt.Fprintln(os.Stderr, "usage: ratchet ssh-proxy <host-or-slug> [--config PATH] [--unlock auto|hid|fido2-assert|browser|none] [--timeout 55s]")
		return 2
	}
	hostOrSlug := fs.Arg(0)

	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()

	opts := sshclient.ProxyOptions{
		ConfigPath: *config,
		UnlockMode: *unlock,
		Timeout:    *timeout,
		Stdin:      os.Stdin,
		Stdout:     os.Stdout,
		Stderr:     os.Stderr,
	}
	if err := sshRunProxy(ctx, hostOrSlug, opts); err != nil {
		fmt.Fprintf(os.Stderr, "ratchet ssh-proxy: %v\n", err)
		return 1
	}
	return 0
}

var sshRunProxy = sshclient.RunProxy

// parseInterspersedFlags parses flags and positional arguments in any order
// using fs, unlike flag.FlagSet.Parse which stops at the first positional
// argument. Unknown flags, bad flag syntax, -h/--help, and missing flag values
// are delegated directly to fs.Parse so standard error reporting and
// flag.ErrHelp semantics are preserved.
func parseInterspersedFlags(fs *flag.FlagSet, args []string) error {
	flagArgs := make([]string, 0, len(args))
	posArgs := make([]string, 0, len(args))

	for i := 0; i < len(args); i++ {
		s := args[i]
		if len(s) < 2 || s[0] != '-' {
			posArgs = append(posArgs, s)
			continue
		}
		if s == "--" {
			posArgs = append(posArgs, args[i+1:]...)
			break
		}
		numMinuses := 1
		if s[1] == '-' {
			numMinuses = 2
		}
		name := s[numMinuses:]
		if len(name) == 0 || name[0] == '-' || name[0] == '=' {
			flagArgs = append(flagArgs, s)
			continue
		}
		if strings.ContainsRune(name, '=') {
			flagArgs = append(flagArgs, s)
			continue
		}
		f := fs.Lookup(name)
		if f == nil {
			flagArgs = append(flagArgs, s)
			continue
		}
		if bf, ok := f.Value.(interface{ IsBoolFlag() bool }); ok && bf.IsBoolFlag() {
			flagArgs = append(flagArgs, s)
			continue
		}
		if i+1 >= len(args) {
			flagArgs = append(flagArgs, s)
			return fs.Parse(flagArgs)
		}
		flagArgs = append(flagArgs, s, args[i+1])
		i++
	}

	if len(posArgs) > 0 {
		reordered := make([]string, 0, len(flagArgs)+1+len(posArgs))
		reordered = append(reordered, flagArgs...)
		reordered = append(reordered, "--")
		reordered = append(reordered, posArgs...)
		return fs.Parse(reordered)
	}
	return fs.Parse(flagArgs)
}
