package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"testing"

	"github.com/EnigmaCurry/ratchet/internal/config"
	"github.com/EnigmaCurry/ratchet/internal/tlsutil"
)

type fakeCNAMEResolver map[string]string

func (f fakeCNAMEResolver) LookupCNAME(_ context.Context, host string) (string, error) {
	if v, ok := f[host]; ok {
		return v, nil
	}
	return "", os.ErrNotExist
}

func TestRenderSystemdUnit(t *testing.T) {
	sys := renderSystemdUnit(false, "/usr/local/bin/ratchet", "/var/lib/ratchet/ratchet.env", "/var/lib/ratchet", "ratchet")
	for _, want := range []string{
		"AmbientCapabilities=CAP_NET_BIND_SERVICE",
		"NoNewPrivileges=true",
		"ProtectSystem=strict",
		"ReadWritePaths=/var/lib/ratchet",
		"EnvironmentFile=/var/lib/ratchet/ratchet.env",
		"ExecStart=/usr/local/bin/ratchet serve",
	} {
		if !strings.Contains(sys, want) {
			t.Fatalf("system unit missing %q:\n%s", want, sys)
		}
	}

	usr := renderSystemdUnit(true, "/home/me/.local/bin/ratchet", "/home/me/.local/share/ratchet/ratchet.env", "/home/me/.local/share/ratchet", "ratchet")
	for _, want := range []string{
		"After=network-online.target podman.socket",
		"loginctl enable-linger",
		"ExecStart=/home/me/.local/bin/ratchet serve",
	} {
		if !strings.Contains(usr, want) {
			t.Fatalf("user unit missing %q:\n%s", want, usr)
		}
	}
}

func TestExecuteInitNonInteractiveACMEDNS(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/register" {
			http.NotFound(w, r)
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{
			"username":   "u-init",
			"password":   "p-init",
			"fulldomain": "xyz-999.auth.acme-dns.io",
			"subdomain":  "xyz-999",
		})
	}))
	defer srv.Close()

	dir := t.TempDir()
	envPath := filepath.Join(dir, "ratchet.env")
	var out bytes.Buffer
	err := executeInit(context.Background(), initOptions{
		EnvFile:       envPath,
		DataDir:       dir,
		Domain:        "ratchet.example.com",
		TLSMode:       "acme-dns",
		ACMEDNSServer: srv.URL,
		AuthMode:      "fido",
		OwnerUser:     "ryan@example.com",
		NonInteract:   true,
		HTTPClient:    srv.Client(),
	}, strings.NewReader(""), &out)
	if err != nil {
		t.Fatalf("executeInit: %v", err)
	}
	st, err := os.Stat(envPath)
	if err != nil {
		t.Fatal(err)
	}
	if st.Mode().Perm() != 0o600 {
		t.Fatalf("env file perm = %04o, want 0600", st.Mode().Perm())
	}
	raw, _ := os.ReadFile(envPath)
	s := string(raw)
	for _, want := range []string{
		"RATCHET_AUTH_MODE=fido",
		"RATCHET_TLS_MODE=acme-dns",
		"RATCHET_TLS_DOMAIN=ratchet.example.com",
		"RATCHET_PUBLIC_URL=https://ratchet.example.com",
	} {
		if !strings.Contains(s, want) {
			t.Fatalf("ratchet.env missing %q:\n%s", want, s)
		}
	}
	if !strings.Contains(out.String(), "_acme-challenge.ratchet.example.com CNAME xyz-999.auth.acme-dns.io.") {
		t.Fatalf("init output missing CNAME hint:\n%s", out.String())
	}
}

// TestExecuteInitTLSFiles: files mode writes both certificate paths, from
// flags or prompts, and refuses (writing nothing) when either is empty
// or relative.
func TestExecuteInitTLSFiles(t *testing.T) {
	const cert, key = "/etc/ratchet/tls/fullchain.pem", "/etc/ratchet/tls/privkey.pem"
	// Data dir, auth mode, owner, TLS mode, domain; then the two paths.
	const answers = "\n\n\nfiles\nratchet.example.com\n"
	cases := []struct {
		name      string
		mode      string
		cert, key string
		stdin     string // interactive when set
		wantErr   bool
	}{
		{name: "flags", mode: "files", cert: cert, key: key},
		{name: "mode case", mode: "Files", cert: cert, key: key},
		{name: "prompts", mode: "acme-dns", stdin: answers + cert + "\n" + key + "\n"},
		{name: "prompts keep flags", mode: "acme-dns", cert: cert, key: key, stdin: answers + "\n\n"},
		{name: "no paths", mode: "files", wantErr: true},
		{name: "no key", mode: "files", cert: cert, wantErr: true},
		{name: "blank cert", mode: "files", cert: "  ", key: key, wantErr: true},
		{name: "relative cert", mode: "files", cert: "tls/fullchain.pem", key: key, wantErr: true},
		{name: "relative key", mode: "files", cert: cert, key: "./privkey.pem", wantErr: true},
		{name: "relative answer", mode: "acme-dns", stdin: answers + cert + "\nprivkey.pem\n", wantErr: true},
		{name: "blank answers", mode: "acme-dns", stdin: answers + "\n\n", wantErr: true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			envPath := filepath.Join(dir, "conf", "ratchet.env")
			var out bytes.Buffer
			err := executeInit(context.Background(), initOptions{
				EnvFile:     envPath,
				DataDir:     dir,
				Domain:      "ratchet.example.com",
				TLSMode:     tc.mode,
				TLSCertFile: tc.cert,
				TLSKeyFile:  tc.key,
				AuthMode:    "fido",
				NonInteract: tc.stdin == "",
			}, strings.NewReader(tc.stdin), &out)
			if tc.wantErr {
				if err == nil || !strings.Contains(err.Error(), "--tls-cert-file and --tls-key-file") {
					t.Fatalf("err = %v, want a refusal naming the flags", err)
				}
				if _, serr := os.Stat(filepath.Dir(envPath)); !os.IsNotExist(serr) {
					t.Fatalf("refused init still wrote to disk: %v", serr)
				}
				return
			}
			if err != nil {
				t.Fatalf("executeInit: %v\n%s", err, out.String())
			}
			raw, _ := os.ReadFile(envPath)
			for _, want := range []string{"RATCHET_TLS_MODE=files\n", "RATCHET_TLS_CERT_FILE=" + cert + "\n", "RATCHET_TLS_KEY_FILE=" + key + "\n"} {
				if !strings.Contains(string(raw), want) {
					t.Errorf("ratchet.env missing %q:\n%s", want, raw)
				}
			}
		})
	}
}

// TestExecuteInitRefusesControlCharacters: no option that goes into the env
// file can add a line to it; init refuses before writing anything.
func TestExecuteInitRefusesControlCharacters(t *testing.T) {
	fields := map[string]func(*initOptions) *string{
		"data-dir":        func(o *initOptions) *string { return &o.DataDir },
		"auth-mode":       func(o *initOptions) *string { return &o.AuthMode },
		"owner-user":      func(o *initOptions) *string { return &o.OwnerUser },
		"tls-mode":        func(o *initOptions) *string { return &o.TLSMode },
		"domain":          func(o *initOptions) *string { return &o.Domain },
		"listen-addr":     func(o *initOptions) *string { return &o.ListenAddr },
		"tls-cert-file":   func(o *initOptions) *string { return &o.TLSCertFile },
		"tls-key-file":    func(o *initOptions) *string { return &o.TLSKeyFile },
		"acme-dns-server": func(o *initOptions) *string { return &o.ACMEDNSServer },
		"acme-email":      func(o *initOptions) *string { return &o.ACMEEmail },
		"docker-host":     func(o *initOptions) *string { return &o.DockerHost },
	}
	for flagName, field := range fields {
		for _, inject := range []string{"\nRATCHET_AUTH_MODE=dev", "\rx", "\x00x", "\x1b[0m"} {
			t.Run(fmt.Sprintf("%s %q", flagName, inject), func(t *testing.T) {
				dir := t.TempDir()
				envPath := filepath.Join(dir, "conf", "ratchet.env")
				opt := initOptions{
					EnvFile: envPath, DataDir: dir, Domain: "ratchet.example.com", TLSMode: "files",
					TLSCertFile: "/tls/c.pem", TLSKeyFile: "/tls/k.pem", ACMEDNSServer: "https://auth.example.com",
					AuthMode: "fido", OwnerUser: "owner", NonInteract: true,
				}
				*field(&opt) += inject
				err := executeInit(context.Background(), opt, strings.NewReader(""), &bytes.Buffer{})
				if err == nil || !strings.Contains(err.Error(), "--"+flagName+" contains a newline or other control character") {
					t.Fatalf("err = %v, want a refusal naming --%s", err, flagName)
				}
				if _, serr := os.Stat(filepath.Dir(envPath)); !os.IsNotExist(serr) {
					t.Fatalf("refused init still wrote to disk: %v", serr)
				}
			})
		}
	}
}

// TestExecuteInitRefusesRelativeDataDir: from the flag or the prompt, before
// anything is written.
func TestExecuteInitRefusesRelativeDataDir(t *testing.T) {
	for name, opt := range map[string]initOptions{
		"flag":   {DataDir: "data", NonInteract: true},
		"dot":    {DataDir: "./data", NonInteract: true},
		"prompt": {DataDir: "/unused"},
	} {
		t.Run(name, func(t *testing.T) {
			envPath := filepath.Join(t.TempDir(), "conf", "ratchet.env")
			opt.EnvFile, opt.AuthMode, opt.TLSMode = envPath, "fido", "selfsigned"
			err := executeInit(context.Background(), opt, strings.NewReader("~/ratchet\n"), &bytes.Buffer{})
			if err == nil || !strings.Contains(err.Error(), "--data-dir must be an absolute path") {
				t.Fatalf("err = %v, want a refusal", err)
			}
			if _, serr := os.Stat(filepath.Dir(envPath)); !os.IsNotExist(serr) {
				t.Fatalf("refused init still wrote to disk: %v", serr)
			}
		})
	}
}

// TestServiceSystemdKeepsEnvFile: main strips --env-file from every command
// line but init's, and the unit must still name that file.
func TestServiceSystemdKeepsEnvFile(t *testing.T) {
	cwd, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("RATCHET_DATA_DIR", "/var/lib/ratchet")
	for _, tc := range []struct {
		args []string
		want string
	}{
		{[]string{"service", "systemd", "--env-file", "/etc/ratchet/ratchet.env"}, "/etc/ratchet/ratchet.env"},
		{[]string{"--env-file=/etc/ratchet/ratchet.env", "service", "systemd", "--user"}, "/etc/ratchet/ratchet.env"},
		{[]string{"service", "systemd", "--env-file", "conf/ratchet.env"}, filepath.Join(cwd, "conf/ratchet.env")},
		{[]string{"service", "systemd"}, "/var/lib/ratchet/ratchet.env"},
	} {
		args, envFile := stripEnvFileFlag(tc.args)
		var out bytes.Buffer
		if rc := runService(args[1:], envFile, &out); rc != 0 {
			t.Fatalf("%v: rc %d", tc.args, rc)
		}
		if !strings.Contains(out.String(), "\nEnvironmentFile="+tc.want+"\n") {
			t.Errorf("%v: want EnvironmentFile=%s in:\n%s", tc.args, tc.want, out.String())
		}
	}
}

// TestServiceSystemdOutput: --output writes the whole unit, replacing an older
// one, and a failed run leaves no file behind and an existing one alone.
func TestServiceSystemdOutput(t *testing.T) {
	dir := t.TempDir()
	unit := filepath.Join(dir, "ratchet.service")
	entries := func() int {
		ents, err := os.ReadDir(dir)
		if err != nil {
			t.Fatal(err)
		}
		return len(ents)
	}

	if rc := runService([]string{"systemd", "--output", unit, "--no-such-flag"}, "/etc/r.env", io.Discard); rc == 0 {
		t.Fatal("bad flag accepted")
	}
	if n := entries(); n != 0 {
		t.Fatalf("failed run left %d file(s)", n)
	}

	if err := os.WriteFile(unit, []byte("old"), 0o600); err != nil {
		t.Fatal(err)
	}
	var out bytes.Buffer
	if rc := runService([]string{"systemd", "--user", "--output", unit}, "/etc/r.env", &out); rc != 0 {
		t.Fatalf("rc %d", rc)
	}
	raw, _ := os.ReadFile(unit)
	if !strings.Contains(string(raw), "\nEnvironmentFile=/etc/r.env\n") || !strings.HasSuffix(string(raw), "WantedBy=default.target\n") {
		t.Errorf("unit:\n%s", raw)
	}
	if st, err := os.Stat(unit); err != nil || st.Mode().Perm() != 0o644 {
		t.Errorf("unit mode: %v, %v", st, err)
	}
	if strings.Contains(out.String(), "[Unit]") {
		t.Errorf("unit also printed:\n%s", out.String())
	}

	if n := entries(); n != 1 {
		t.Errorf("a temporary file was left behind: %d entries", n)
	}
}

// TestServiceSystemdOutputRefusesSpecialFiles: --output replaces regular files
// only, and leaves anything else as it was.
func TestServiceSystemdOutputRefusesSpecialFiles(t *testing.T) {
	dir := t.TempDir()
	path := func(name string) string { return filepath.Join(dir, name) }
	for _, err := range []error{
		os.WriteFile(path("target"), []byte("keep"), 0o600),
		os.Symlink("target", path("link")),
		os.Symlink("missing", path("dangling")),
		os.Mkdir(path("directory"), 0o755),
		syscall.Mkfifo(path("fifo"), 0o600),
	} {
		if err != nil {
			t.Fatal(err)
		}
	}
	list := func() string {
		ents, err := os.ReadDir(dir)
		if err != nil {
			t.Fatal(err)
		}
		var b strings.Builder
		for _, e := range ents {
			fmt.Fprintln(&b, e.Type(), e.Name())
		}
		return b.String()
	}
	before := list()
	for _, name := range []string{"link", "dangling", "directory", "directory/", "fifo"} {
		err := writeUnitFile(dir+"/"+name, "unit")
		if err == nil || !strings.Contains(err.Error(), "is not a regular file") {
			t.Errorf("%s: err = %v, want a refusal", name, err)
		}
		if rc := runService([]string{"systemd", "--output", dir + "/" + name}, "/etc/r.env", io.Discard); rc != 1 {
			t.Errorf("%s: rc %d, want 1", name, rc)
		}
	}
	if after := list(); after != before {
		t.Errorf("directory changed from\n%sto\n%s", before, after)
	}
	if raw, _ := os.ReadFile(path("target")); string(raw) != "keep" {
		t.Errorf("symlink target changed: %q", raw)
	}
}

// TestInitNextSteps: root is told to run doctor as the service's user, never
// plainly (that would create a root-owned database); anyone else gets the
// --user service.
func TestInitNextSteps(t *testing.T) {
	var root, user bytes.Buffer
	printNextSteps(&root, true, "/etc/ratchet/ratchet.env", "/var/lib/ratchet")
	printNextSteps(&user, false, "/home/me/my conf/ratchet.env", "/home/me/data")
	for _, tc := range []struct {
		name, got  string
		want, deny []string
	}{
		{"root", root.String(), []string{
			"chown -R ratchet:ratchet /var/lib/ratchet\n",
			"systemd-run --collect --pipe --wait --uid=ratchet -p EnvironmentFile=/etc/ratchet/ratchet.env /usr/local/bin/ratchet doctor\n",
			"ratchet service systemd --env-file /etc/ratchet/ratchet.env --output /etc/systemd/system/ratchet.service\n",
			"systemctl enable --now ratchet\n",
		}, []string{"ratchet --env-file", "--user ", " serve"}},
		{"user", user.String(), []string{
			"ratchet --env-file '/home/me/my conf/ratchet.env' doctor\n",
			"mkdir -p ~/.config/systemd/user\n",
			"ratchet service systemd --user --env-file '/home/me/my conf/ratchet.env' --output ~/.config/systemd/user/ratchet.service\n",
			"systemctl --user enable --now ratchet\n",
			"ratchet --env-file '/home/me/my conf/ratchet.env' serve\n",
		}, []string{"useradd", "systemd-run", "/etc/systemd"}},
	} {
		for _, w := range tc.want {
			if !strings.Contains(tc.got, w) {
				t.Errorf("%s: missing %q in:\n%s", tc.name, w, tc.got)
			}
		}
		for _, d := range tc.deny {
			if strings.Contains(tc.got, d) {
				t.Errorf("%s: unexpected %q in:\n%s", tc.name, d, tc.got)
			}
		}
	}

	// init prints the form for whoever runs it.
	dir := t.TempDir()
	envPath := filepath.Join(dir, "ratchet.env")
	var got, want bytes.Buffer
	if err := executeInit(context.Background(), initOptions{EnvFile: envPath, DataDir: dir, TLSMode: "selfsigned", AuthMode: "fido", NonInteract: true}, strings.NewReader(""), &got); err != nil {
		t.Fatal(err)
	}
	printNextSteps(&want, os.Geteuid() == 0, envPath, dir)
	if !strings.HasSuffix(got.String(), want.String()) {
		t.Errorf("init printed:\n%s\nwant it to end with:\n%s", got.String(), want.String())
	}
}

// TestMainPassesEnvFileToService runs the real main(): the unit must name the
// env file that main loaded, from the flag or from RATCHET_ENV_FILE.
func TestMainPassesEnvFileToService(t *testing.T) {
	envFile := filepath.Join(t.TempDir(), "r.env")
	if err := os.WriteFile(envFile, []byte("RATCHET_DATA_DIR=/srv/ratchet\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	for name, tc := range map[string]struct{ args, env string }{
		"flag after":  {"service systemd --env-file " + envFile, ""},
		"flag before": {"--env-file=" + envFile + " service systemd --user", ""},
		"environment": {"service systemd", envFile},
	} {
		t.Run(name, func(t *testing.T) {
			cmd := exec.Command(os.Args[0], "-test.run=^TestServeProcess$")
			cmd.Env = []string{"RATCHET_TEST_SERVE_PROCESS=1", "RATCHET_TEST_ARGS=" + tc.args, "RATCHET_ENV_FILE=" + tc.env}
			out, err := cmd.CombinedOutput()
			if err != nil {
				t.Fatalf("%v\n%s", err, out)
			}
			if !strings.Contains(string(out), "\nEnvironmentFile="+envFile+"\n") {
				t.Errorf("want EnvironmentFile=%s in:\n%s", envFile, out)
			}
		})
	}
}

// TestInitNextStepsMatchGuide: the printed commands are those of "Option A" in
// docs/setup.md, in its order. Left out are the steps up to init itself and the
// acme-dns check on the guide's side, and the foreground alternative on init's.
func TestInitNextStepsMatchGuide(t *testing.T) {
	raw, err := os.ReadFile("../../docs/setup.md")
	if err != nil {
		t.Fatal(err)
	}
	_, optionA, ok := strings.Cut(string(raw), "\n## Option A")
	if !ok {
		t.Fatal("no Option A in docs/setup.md")
	}
	blocks := strings.Split(optionA, "```")
	if len(blocks) < 4 {
		t.Fatal("Option A has fewer than two code blocks")
	}
	guide := func(block string) (cmds []string) {
		block = strings.ReplaceAll(strings.TrimPrefix(block, "bash\n"), "\\\n", "")
		for _, line := range strings.Split(block, "\n") {
			line = strings.Join(strings.Fields(line), " ")
			if line == "" || line[0] == '#' || strings.HasPrefix(line, "ratchet init ") || strings.HasSuffix(line, " acme-dns check") {
				continue
			}
			cmds = append(cmds, line)
		}
		return cmds
	}
	printed := func(root bool, envFile string) (cmds []string) {
		var out bytes.Buffer
		printNextSteps(&out, root, envFile, "/var/lib/ratchet")
		for _, line := range strings.Split(out.String(), "\n") {
			cmd, ok := strings.CutPrefix(line, "       ")
			if ok && !strings.HasSuffix(cmd, " serve") {
				cmds = append(cmds, strings.ReplaceAll(cmd, "/HOME/", "~/"))
			}
		}
		return cmds
	}
	for name, tc := range map[string]struct{ guide, printed []string }{
		"root": {guide(blocks[1]), printed(true, "/etc/ratchet/ratchet.env")},
		"user": {guide(blocks[3]), printed(false, "/HOME/.local/share/ratchet/ratchet.env")},
	} {
		if g, p := strings.Join(tc.guide, "\n"), strings.Join(tc.printed, "\n"); g != p || g == "" {
			t.Errorf("%s: the guide has\n%s\n\ninit prints\n%s", name, g, p)
		}
	}
}

func TestRunDoctorChecks(t *testing.T) {
	dir := t.TempDir()
	cfg := config.Config{
		DataDir:   dir,
		DBPath:    filepath.Join(dir, "ratchet.db"),
		AuthMode:  "fido",
		PublicURL: "https://ratchet.example.com",
		TLSMode:   "selfsigned",
	}
	checks := runDoctorChecks(context.Background(), cfg, doctorDeps{FusePath: filepath.Join(dir, "no-fuse")})
	var foundConfig, foundFido bool
	for _, c := range checks {
		if c.Name == "config" && c.Status == "PASS" {
			foundConfig = true
		}
		if c.Name == "fido-auth" && c.Status == "WARN" {
			foundFido = true
		}
	}
	if !foundConfig || !foundFido {
		t.Fatalf("unexpected doctor checks: %+v", checks)
	}

	cfg.LimitWarnings = []string{"a limit is out of range"}
	if checks := runDoctorChecks(context.Background(), cfg, doctorDeps{}); !slices.Contains(checks, doctorCheck{Name: "limits", Status: "WARN", Detail: "a limit is out of range"}) {
		t.Errorf("no warning of a limit: %+v", checks)
	}

	// Verify doctor surfaces voice-legacy-key WARN checks when STT/TTS inherit legacy LLM key.
	cfg.STTBaseURL = "http://bifrost:8080/v1"
	cfg.STTAPIKey = "legacy-secret-999"
	cfg.STTAPIKeyInheritedLegacy = true
	cfg.TTSBaseURL = "http://bifrost:8080/v1"
	cfg.TTSAPIKey = "legacy-secret-999"
	cfg.TTSAPIKeyInheritedLegacy = true
	checks2 := runDoctorChecks(context.Background(), cfg, doctorDeps{FusePath: filepath.Join(dir, "no-fuse")})
	voiceWarns := 0
	for _, c := range checks2 {
		if c.Name == "voice-legacy-key" && c.Status == "WARN" {
			if strings.Contains(c.Detail, "legacy-secret-999") {
				t.Fatalf("doctor warning leaked secret key: %s", c.Detail)
			}
			voiceWarns++
		}
	}
	if voiceWarns != 2 {
		t.Fatalf("expected 2 voice-legacy-key WARN checks, got %d (%+v)", voiceWarns, checks2)
	}
}

func TestRunDoctorChecksPreview(t *testing.T) {
	t.Run("acme-dns checks preview CNAME", func(t *testing.T) {
		dir := t.TempDir()
		credsPath := filepath.Join(dir, "acmedns.json")
		credsRaw, _ := json.Marshal(tlsutil.ACMEDNSCredentials{
			Username:   "u",
			Password:   "p",
			FullDomain: "abc-123.auth.acme-dns.io",
			SubDomain:  "abc-123",
			ServerURL:  "https://auth.acme-dns.io",
			Domain:     "ratchet.example.com",
		})
		if err := os.WriteFile(credsPath, credsRaw, 0o600); err != nil {
			t.Fatal(err)
		}
		cfg := config.Config{
			DataDir:                dir,
			DBPath:                 filepath.Join(dir, "ratchet.db"),
			AuthMode:               "dev",
			DevUser:                "dev@localhost",
			PublicURL:              "https://ratchet.example.com",
			TLSDomain:              "ratchet.example.com",
			PreviewDomain:          "preview.example.com",
			TLSMode:                "acme-dns",
			ACMEDNSCredentialsFile: credsPath,
		}
		findStatus := func(checks []doctorCheck, name string) string {
			for _, c := range checks {
				if c.Name == name {
					return c.Status
				}
			}
			return ""
		}

		// Mismatched preview CNAME -> FAIL.
		checks := runDoctorChecks(context.Background(), cfg, doctorDeps{
			FusePath: filepath.Join(dir, "no-fuse"),
			Resolver: fakeCNAMEResolver{
				"_acme-challenge.ratchet.example.com": "abc-123.auth.acme-dns.io.",
				"_acme-challenge.preview.example.com": "wrong.auth.acme-dns.io.",
			},
		})
		if got := findStatus(checks, "tls-acme-dns"); got != "PASS" {
			t.Fatalf("tls-acme-dns = %q, want PASS (%+v)", got, checks)
		}
		if got := findStatus(checks, "tls-preview-acme-dns"); got != "FAIL" {
			t.Fatalf("tls-preview-acme-dns = %q, want FAIL (%+v)", got, checks)
		}

		// Matching preview CNAME -> PASS.
		checks = runDoctorChecks(context.Background(), cfg, doctorDeps{
			FusePath: filepath.Join(dir, "no-fuse"),
			Resolver: fakeCNAMEResolver{
				"_acme-challenge.ratchet.example.com": "abc-123.auth.acme-dns.io.",
				"_acme-challenge.preview.example.com": "abc-123.auth.acme-dns.io.",
			},
		})
		if got := findStatus(checks, "tls-preview-acme-dns"); got != "PASS" {
			t.Fatalf("tls-preview-acme-dns = %q, want PASS (%+v)", got, checks)
		}
	})

	t.Run("files checks wildcard coverage", func(t *testing.T) {
		dir := t.TempDir()
		certNoWild := filepath.Join(dir, "nowild.crt")
		keyNoWild := filepath.Join(dir, "nowild.key")
		if _, err := tlsutil.EnsureSelfSignedCert(certNoWild, keyNoWild, []string{"ratchet.example.com"}); err != nil {
			t.Fatal(err)
		}
		certWild := filepath.Join(dir, "wild.crt")
		keyWild := filepath.Join(dir, "wild.key")
		if _, err := tlsutil.EnsureSelfSignedCert(certWild, keyWild, []string{"ratchet.example.com", "*.preview.example.com"}); err != nil {
			t.Fatal(err)
		}
		findStatus := func(checks []doctorCheck, name string) string {
			for _, c := range checks {
				if c.Name == name {
					return c.Status
				}
			}
			return ""
		}

		cfg := config.Config{
			DataDir:       dir,
			DBPath:        filepath.Join(dir, "ratchet.db"),
			AuthMode:      "dev",
			DevUser:       "dev@localhost",
			PublicURL:     "https://ratchet.example.com",
			PreviewDomain: "preview.example.com",
			TLSMode:       "files",
			TLSCertFile:   certNoWild,
			TLSKeyFile:    keyNoWild,
		}
		checks := runDoctorChecks(context.Background(), cfg, doctorDeps{FusePath: filepath.Join(dir, "no-fuse")})
		if got := findStatus(checks, "tls-preview-files"); got != "WARN" {
			t.Fatalf("tls-preview-files without wildcard = %q, want WARN (%+v)", got, checks)
		}

		cfg.TLSCertFile = certWild
		cfg.TLSKeyFile = keyWild
		checks = runDoctorChecks(context.Background(), cfg, doctorDeps{FusePath: filepath.Join(dir, "no-fuse")})
		if got := findStatus(checks, "tls-preview-files"); got != "PASS" {
			t.Fatalf("tls-preview-files with wildcard = %q, want PASS (%+v)", got, checks)
		}
	})
}

func TestFormatBootstrapSetupURL(t *testing.T) {
	cases := []struct {
		name string
		cfg  config.Config
		want string
	}{
		{
			name: "default selfsigned loopback IPv4 rewrites to localhost for WebAuthn",
			cfg:  config.Config{TLSMode: "selfsigned", ListenAddr: "127.0.0.1:8443", ListenAddrExplicit: true},
			want: "https://localhost:8443/login#bootstrap=tok123",
		},
		{
			name: "IPv6 loopback rewrites to localhost",
			cfg:  config.Config{TLSMode: "selfsigned", ListenAddr: "[::1]:8443", ListenAddrExplicit: true},
			want: "https://localhost:8443/login#bootstrap=tok123",
		},
		{
			name: "wildcard port rewrites to localhost",
			cfg:  config.Config{TLSMode: "selfsigned", ListenAddr: ":8443", ListenAddrExplicit: true},
			want: "https://localhost:8443/login#bootstrap=tok123",
		},
		{
			name: "pinned PublicURL takes precedence",
			cfg:  config.Config{TLSMode: "acme-alpn", PublicURL: "https://ratchet.example.com/", ListenAddr: ":8443", ListenAddrExplicit: true},
			want: "https://ratchet.example.com/login#bootstrap=tok123",
		},
	}
	for _, tc := range cases {
		if got := formatBootstrapSetupURL(tc.cfg, "tok123"); got != tc.want {
			t.Errorf("%s: got %q, want %q", tc.name, got, tc.want)
		}
	}
}

func TestDoctorFuseCheckMessage(t *testing.T) {
	dir := t.TempDir()
	noFuse := filepath.Join(dir, "no-fuse")
	findFuse := func(checks []doctorCheck) doctorCheck {
		for _, c := range checks {
			if c.Name == "fuse" {
				return c
			}
		}
		t.Fatalf("missing fuse check in %+v", checks)
		return doctorCheck{}
	}

	falseVal := false
	standalone := config.Config{
		DataDir:    dir,
		DBPath:     filepath.Join(dir, "ratchet.db"),
		AuthMode:   "dev",
		DevUser:    "dev@localhost",
		TLSMode:    "selfsigned",
		DockerHost: "unix:///var/run/docker.sock",
	}
	gotLocal := findFuse(runDoctorChecks(context.Background(), standalone, doctorDeps{
		FusePath:    noFuse,
		InContainer: &falseVal,
	}))
	if gotLocal.Status != "WARN" || !strings.Contains(gotLocal.Detail, "require FUSE on the container host") {
		t.Fatalf("unexpected standalone fuse check: %+v", gotLocal)
	}

	// Control-plane container talking to socket proxy: still WARN, with accurate container note.
	containerized := standalone
	containerized.DockerHost = "tcp://docker-socket-proxy:2375"
	gotContainer := findFuse(runDoctorChecks(context.Background(), containerized, doctorDeps{
		FusePath: noFuse,
	}))
	if gotContainer.Status != "WARN" || !strings.Contains(gotContainer.Detail, "expected inside a control-plane container") || !strings.Contains(gotContainer.Detail, "ratchet-crypt-*") {
		t.Fatalf("unexpected container fuse check: %+v", gotContainer)
	}

	var usage bytes.Buffer
	printUsage(&usage)
	if !strings.Contains(usage.String(), "grant|grants|revoke") {
		t.Fatalf("printUsage missing llm grant subcommands:\n%s", usage.String())
	}
}
