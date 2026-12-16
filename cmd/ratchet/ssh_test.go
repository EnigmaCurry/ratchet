package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/EnigmaCurry/ratchet/internal/sshclient"
)

func TestParseInterspersedFlags(t *testing.T) {
	t.Run("ssh-login trailing flags", func(t *testing.T) {
		fs := flag.NewFlagSet("ssh-login", flag.ContinueOnError)
		var out bytes.Buffer
		fs.SetOutput(&out)
		code := fs.String("code", "", "")
		name := fs.String("name", "", "")
		noPubkey := fs.Bool("no-pubkey", false, "")

		err := parseInterspersedFlags(fs, []string{"https://example.com", "--code", "abc123"})
		if err != nil {
			t.Fatalf("parseInterspersedFlags error: %v (stderr: %s)", err, out.String())
		}
		if *code != "abc123" || *name != "" || *noPubkey {
			t.Fatalf("got code=%q name=%q noPubkey=%v", *code, *name, *noPubkey)
		}
		if got := fs.Args(); !reflect.DeepEqual(got, []string{"https://example.com"}) {
			t.Fatalf("Args() = %v, want [https://example.com]", got)
		}
	})

	t.Run("ssh-login leading flags", func(t *testing.T) {
		fs := flag.NewFlagSet("ssh-login", flag.ContinueOnError)
		var out bytes.Buffer
		fs.SetOutput(&out)
		code := fs.String("code", "", "")

		err := parseInterspersedFlags(fs, []string{"--code", "abc123", "https://example.com"})
		if err != nil {
			t.Fatalf("parseInterspersedFlags error: %v", err)
		}
		if *code != "abc123" {
			t.Fatalf("code = %q, want abc123", *code)
		}
		if got := fs.Args(); !reflect.DeepEqual(got, []string{"https://example.com"}) {
			t.Fatalf("Args() = %v, want [https://example.com]", got)
		}
	})

	t.Run("ssh-login mixed leading trailing bool and equals syntax", func(t *testing.T) {
		fs := flag.NewFlagSet("ssh-login", flag.ContinueOnError)
		var out bytes.Buffer
		fs.SetOutput(&out)
		code := fs.String("code", "", "")
		name := fs.String("name", "", "")
		pubkey := fs.String("pubkey", "", "")
		noPubkey := fs.Bool("no-pubkey", false, "")
		cfg := fs.String("config", "", "")

		err := parseInterspersedFlags(fs, []string{
			"--code=abc123",
			"https://example.com",
			"--no-pubkey",
			"--name", "mybox",
			"-pubkey=/tmp/id_ed25519.pub",
			"-config", "/tmp/ssh.json",
		})
		if err != nil {
			t.Fatalf("parseInterspersedFlags error: %v", err)
		}
		if *code != "abc123" || !*noPubkey || *name != "mybox" || *pubkey != "/tmp/id_ed25519.pub" || *cfg != "/tmp/ssh.json" {
			t.Fatalf("unexpected flags: code=%q noPubkey=%v name=%q pubkey=%q cfg=%q",
				*code, *noPubkey, *name, *pubkey, *cfg)
		}
		if got := fs.Args(); !reflect.DeepEqual(got, []string{"https://example.com"}) {
			t.Fatalf("Args() = %v, want [https://example.com]", got)
		}
	})

	t.Run("boolean flag with explicit equals value", func(t *testing.T) {
		fs := flag.NewFlagSet("ssh-login", flag.ContinueOnError)
		var out bytes.Buffer
		fs.SetOutput(&out)
		noPubkey := fs.Bool("no-pubkey", true, "")

		if err := parseInterspersedFlags(fs, []string{"https://example.com", "--no-pubkey=false"}); err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if *noPubkey {
			t.Fatalf("noPubkey = true, want false")
		}
		if got := fs.Args(); !reflect.DeepEqual(got, []string{"https://example.com"}) {
			t.Fatalf("Args() = %v, want [https://example.com]", got)
		}
	})

	t.Run("ssh-proxy trailing flags", func(t *testing.T) {
		fs := flag.NewFlagSet("ssh-proxy", flag.ContinueOnError)
		var out bytes.Buffer
		fs.SetOutput(&out)
		cfg := fs.String("config", "", "")
		unlock := fs.String("unlock", "auto", "")
		timeout := fs.Duration("timeout", sshclient.DefaultProxyTimeout, "")

		err := parseInterspersedFlags(fs, []string{"my-pod.ratchet", "--unlock", "hid", "--timeout", "30s"})
		if err != nil {
			t.Fatalf("parseInterspersedFlags error: %v", err)
		}
		if *unlock != "hid" || *timeout != 30*time.Second || *cfg != "" {
			t.Fatalf("got unlock=%q timeout=%v cfg=%q", *unlock, *timeout, *cfg)
		}
		if got := fs.Args(); !reflect.DeepEqual(got, []string{"my-pod.ratchet"}) {
			t.Fatalf("Args() = %v, want [my-pod.ratchet]", got)
		}
	})

	t.Run("double-dash end-of-flags terminator", func(t *testing.T) {
		fs := flag.NewFlagSet("ssh-proxy", flag.ContinueOnError)
		var out bytes.Buffer
		fs.SetOutput(&out)
		unlock := fs.String("unlock", "auto", "")

		err := parseInterspersedFlags(fs, []string{"--unlock", "hid", "--", "-leading-dash.ratchet", "--unlock"})
		if err != nil {
			t.Fatalf("parseInterspersedFlags error: %v", err)
		}
		if *unlock != "hid" {
			t.Fatalf("unlock = %q, want hid", *unlock)
		}
		want := []string{"-leading-dash.ratchet", "--unlock"}
		if got := fs.Args(); !reflect.DeepEqual(got, want) {
			t.Fatalf("Args() = %v, want %v", got, want)
		}
	})

	t.Run("help flags -h and --help", func(t *testing.T) {
		for _, helpFlag := range []string{"-h", "--help"} {
			fs := flag.NewFlagSet("ssh-login", flag.ContinueOnError)
			var out bytes.Buffer
			fs.SetOutput(&out)
			_ = fs.String("code", "", "One-time pair code")

			err := parseInterspersedFlags(fs, []string{"https://example.com", helpFlag})
			if !errors.Is(err, flag.ErrHelp) {
				t.Fatalf("flag %s: err = %v, want flag.ErrHelp", helpFlag, err)
			}
			if !strings.Contains(out.String(), "-code") {
				t.Fatalf("flag %s: help output missing -code:\n%s", helpFlag, out.String())
			}
		}
	})

	t.Run("unknown flag error preserved before and after positional arg", func(t *testing.T) {
		for _, argv := range [][]string{
			{"https://example.com", "-foo"},
			{"https://example.com", "--foo"},
			{"https://example.com", "--foo=bar"},
			{"-foo", "https://example.com"},
		} {
			fs := flag.NewFlagSet("ssh-login", flag.ContinueOnError)
			var out bytes.Buffer
			fs.SetOutput(&out)
			_ = fs.String("code", "", "")

			err := parseInterspersedFlags(fs, argv)
			if err == nil {
				t.Fatalf("argv %v: expected error for unknown flag, got nil", argv)
			}
			if !strings.Contains(out.String(), "flag provided but not defined: -foo") {
				t.Fatalf("argv %v: stderr = %q, want 'flag provided but not defined: -foo'", argv, out.String())
			}
		}
	})

	t.Run("missing value for value flag after positional arg", func(t *testing.T) {
		for _, argv := range [][]string{
			{"https://example.com", "--code"},
			{"https://example.com", "-code"},
			{"--code"},
		} {
			fs := flag.NewFlagSet("ssh-login", flag.ContinueOnError)
			var out bytes.Buffer
			fs.SetOutput(&out)
			_ = fs.String("code", "", "")

			err := parseInterspersedFlags(fs, argv)
			if err == nil {
				t.Fatalf("argv %v: expected missing-argument error, got nil", argv)
			}
			if !strings.Contains(out.String(), "flag needs an argument: -code") {
				t.Fatalf("argv %v: stderr = %q, want 'flag needs an argument: -code'", argv, out.String())
			}
		}
	})
}

func captureStdStreams(t *testing.T, fn func() int) (code int, stdout, stderr string) {
	t.Helper()
	origOut, origErr := os.Stdout, os.Stderr
	outR, outW, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	errR, errW, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	os.Stdout, os.Stderr = outW, errW
	defer func() {
		os.Stdout, os.Stderr = origOut, origErr
	}()

	var outBuf, errBuf bytes.Buffer
	outDone := make(chan struct{})
	errDone := make(chan struct{})
	go func() {
		_, _ = io.Copy(&outBuf, outR)
		close(outDone)
	}()
	go func() {
		_, _ = io.Copy(&errBuf, errR)
		close(errDone)
	}()

	code = fn()
	_ = outW.Close()
	_ = errW.Close()
	<-outDone
	<-errDone
	_ = outR.Close()
	_ = errR.Close()
	return code, outBuf.String(), errBuf.String()
}

func TestRunSSHLoginFlagPositions(t *testing.T) {
	var lastReq sshclient.RegisterRequest
	var srvURL string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost || r.URL.Path != "/api/ssh/client/register" {
			http.NotFound(w, r)
			return
		}
		if err := json.NewDecoder(r.Body).Decode(&lastReq); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		_ = json.NewEncoder(w).Encode(sshclient.RegisterResponse{
			ClientID:     "client-1",
			ClientSecret: "secret-1",
			User:         "alice",
			ServerURL:    srvURL,
			RPID:         "example.com",
			Origin:       srvURL,
			KeyAdded:     lastReq.SSHPublicKey != "",
		})
	}))
	defer srv.Close()
	srvURL = srv.URL

	dir := t.TempDir()
	pubPath := filepath.Join(dir, "id_ed25519.pub")
	const fakeKey = "ssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAAITestKey test@workstation"
	if err := os.WriteFile(pubPath, []byte(fakeKey+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	t.Run("trailing flags after server URL", func(t *testing.T) {
		lastReq = sshclient.RegisterRequest{}
		cfgPath := filepath.Join(dir, "trailing.json")
		code, stdout, stderr := captureStdStreams(t, func() int {
			return runSSHLogin([]string{srv.URL, "--code", "abc123", "--pubkey", pubPath, "--config", cfgPath})
		})
		if code != 0 {
			t.Fatalf("runSSHLogin exit = %d, want 0 (stderr: %s)", code, stderr)
		}
		if lastReq.PairCode != "abc123" || lastReq.SSHPublicKey != fakeKey {
			t.Fatalf("unexpected RegisterRequest: %+v", lastReq)
		}
		if !strings.Contains(stdout, "Registered your SSH public key") {
			t.Fatalf("stdout missing key confirmation:\n%s", stdout)
		}
	})

	t.Run("leading flags before server URL", func(t *testing.T) {
		lastReq = sshclient.RegisterRequest{}
		cfgPath := filepath.Join(dir, "leading.json")
		code, _, stderr := captureStdStreams(t, func() int {
			return runSSHLogin([]string{"--code", "abc123", "--no-pubkey", "--config", cfgPath, srv.URL})
		})
		if code != 0 {
			t.Fatalf("runSSHLogin exit = %d, want 0 (stderr: %s)", code, stderr)
		}
		if lastReq.PairCode != "abc123" || lastReq.SSHPublicKey != "" {
			t.Fatalf("unexpected RegisterRequest: %+v", lastReq)
		}
	})

	t.Run("mixed leading trailing bool and equals syntax", func(t *testing.T) {
		lastReq = sshclient.RegisterRequest{}
		cfgPath := filepath.Join(dir, "mixed.json")
		code, _, stderr := captureStdStreams(t, func() int {
			return runSSHLogin([]string{"--code=abc123", srv.URL, "--no-pubkey", "--name", "mybox", "--config=" + cfgPath})
		})
		if code != 0 {
			t.Fatalf("runSSHLogin exit = %d, want 0 (stderr: %s)", code, stderr)
		}
		if lastReq.PairCode != "abc123" || lastReq.Name != "mybox" || lastReq.SSHPublicKey != "" {
			t.Fatalf("unexpected RegisterRequest: %+v", lastReq)
		}
		saved, err := sshclient.LoadConfig(cfgPath)
		if err != nil {
			t.Fatalf("LoadConfig: %v", err)
		}
		if saved.ClientID != "client-1" || saved.User != "alice" {
			t.Fatalf("unexpected saved config: %+v", saved)
		}
	})

	t.Run("error cases return exit code 2", func(t *testing.T) {
		cases := []struct {
			name       string
			args       []string
			wantStderr string
		}{
			{
				name:       "extra positional arg",
				args:       []string{srv.URL, "https://extra.example.com", "--code", "abc123"},
				wantStderr: "usage: ratchet ssh-login",
			},
			{
				name:       "double-dash turns trailing flag into extra positional arg",
				args:       []string{srv.URL, "--", "--code", "abc123"},
				wantStderr: "usage: ratchet ssh-login",
			},
			{
				name:       "unknown flag after positional arg",
				args:       []string{srv.URL, "--bogus"},
				wantStderr: "flag provided but not defined: -bogus",
			},
			{
				name:       "missing value for --code after positional arg",
				args:       []string{srv.URL, "--code"},
				wantStderr: "flag needs an argument: -code",
			},
			{
				name:       "help flag after positional arg",
				args:       []string{srv.URL, "--help"},
				wantStderr: "-code",
			},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				code, _, stderr := captureStdStreams(t, func() int {
					return runSSHLogin(tc.args)
				})
				if code != 2 {
					t.Fatalf("exit = %d, want 2 (stderr: %s)", code, stderr)
				}
				if !strings.Contains(stderr, tc.wantStderr) {
					t.Fatalf("stderr = %q, want substring %q", stderr, tc.wantStderr)
				}
			})
		}
	})
}

func TestRunSSHProxyAndConfigFlagPositions(t *testing.T) {
	t.Run("ssh-proxy trailing flags", func(t *testing.T) {
		origRun := sshRunProxy
		t.Cleanup(func() { sshRunProxy = origRun })

		var gotHost string
		var gotOpts sshclient.ProxyOptions
		sshRunProxy = func(_ context.Context, hostOrSlug string, opts sshclient.ProxyOptions) error {
			gotHost = hostOrSlug
			gotOpts = opts
			return nil
		}

		code, _, stderr := captureStdStreams(t, func() int {
			return runSSHProxy([]string{"my-pod.ratchet", "--unlock", "hid", "--timeout", "30s", "--config", "/tmp/custom-ssh.json"})
		})
		if code != 0 {
			t.Fatalf("runSSHProxy exit = %d, want 0 (stderr: %s)", code, stderr)
		}
		if gotHost != "my-pod.ratchet" {
			t.Fatalf("hostOrSlug = %q, want my-pod.ratchet", gotHost)
		}
		if gotOpts.UnlockMode != "hid" || gotOpts.Timeout != 30*time.Second || gotOpts.ConfigPath != "/tmp/custom-ssh.json" {
			t.Fatalf("unexpected ProxyOptions: unlock=%q timeout=%v config=%q",
				gotOpts.UnlockMode, gotOpts.Timeout, gotOpts.ConfigPath)
		}
	})

	t.Run("ssh-proxy double-dash terminator and errors", func(t *testing.T) {
		origRun := sshRunProxy
		t.Cleanup(func() { sshRunProxy = origRun })

		var gotHost string
		sshRunProxy = func(_ context.Context, hostOrSlug string, _ sshclient.ProxyOptions) error {
			gotHost = hostOrSlug
			return nil
		}

		code, _, stderr := captureStdStreams(t, func() int {
			return runSSHProxy([]string{"--unlock=none", "--", "-dash-pod.ratchet"})
		})
		if code != 0 {
			t.Fatalf("runSSHProxy with -- exit = %d, want 0 (stderr: %s)", code, stderr)
		}
		if gotHost != "-dash-pod.ratchet" {
			t.Fatalf("hostOrSlug = %q, want -dash-pod.ratchet", gotHost)
		}

		for _, tc := range []struct {
			name       string
			args       []string
			wantStderr string
		}{
			{"extra positional", []string{"a.ratchet", "b.ratchet", "--unlock", "hid"}, "usage: ratchet ssh-proxy"},
			{"unknown flag", []string{"my-pod.ratchet", "--bogus"}, "flag provided but not defined: -bogus"},
			{"missing value", []string{"my-pod.ratchet", "--timeout"}, "flag needs an argument: -timeout"},
			{"help flag", []string{"my-pod.ratchet", "-h"}, "-unlock"},
		} {
			t.Run(tc.name, func(t *testing.T) {
				c, _, errOut := captureStdStreams(t, func() int {
					return runSSHProxy(tc.args)
				})
				if c != 2 {
					t.Fatalf("exit = %d, want 2 (stderr: %s)", c, errOut)
				}
				if !strings.Contains(errOut, tc.wantStderr) {
					t.Fatalf("stderr = %q, want substring %q", errOut, tc.wantStderr)
				}
			})
		}
	})

	t.Run("ssh-config flags and extra positional rejection", func(t *testing.T) {
		code, stdout, stderr := captureStdStreams(t, func() int {
			return runSSHConfig([]string{"--suffix", ".dev", "--binary", "/usr/local/bin/ratchet"})
		})
		if code != 0 {
			t.Fatalf("runSSHConfig exit = %d, want 0 (stderr: %s)", code, stderr)
		}
		if !strings.Contains(stdout, "Host *.dev") || !strings.Contains(stdout, "ProxyCommand /usr/local/bin/ratchet ssh-proxy %h") {
			t.Fatalf("unexpected ssh-config output:\n%s", stdout)
		}

		c2, _, errOut := captureStdStreams(t, func() int {
			return runSSHConfig([]string{"unexpected-positional", "--suffix", ".dev"})
		})
		if c2 != 2 || !strings.Contains(errOut, "usage: ratchet ssh-config") {
			t.Fatalf("runSSHConfig extra positional: exit=%d stderr=%q", c2, errOut)
		}
	})
}
