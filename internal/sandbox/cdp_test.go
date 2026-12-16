package sandbox

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/EnigmaCurry/ratchet/internal/model"
)

func isCDPEnsureExec(cfg ExecConfig) bool {
	return len(cfg.Cmd) == 3 && cfg.Cmd[2] == ensurePodCDPScript
}

func isCDPStopExec(cfg ExecConfig) bool {
	return len(cfg.Cmd) == 3 && cfg.Cmd[2] == stopPodCDPScript
}

type trackingKeyring struct {
	mu      sync.Mutex
	locked  bool
	dek     []byte
	touches int
}

func (k *trackingKeyring) GetPodDEK(string) ([]byte, bool) {
	k.mu.Lock()
	defer k.mu.Unlock()
	if k.locked {
		return nil, false
	}
	cp := append([]byte(nil), k.dek...)
	return cp, true
}

func (k *trackingKeyring) PeekPodDEK(id string) ([]byte, bool) {
	return k.GetPodDEK(id)
}

func (k *trackingKeyring) PodLockState(model.Pod) (bool, *time.Time) {
	k.mu.Lock()
	defer k.mu.Unlock()
	if k.locked {
		return true, nil
	}
	until := time.Now().Add(time.Hour)
	return false, &until
}

func (k *trackingKeyring) TouchPod(string) {
	k.mu.Lock()
	k.touches++
	k.mu.Unlock()
}

var expectedCDPWebGLAndQuietFlags = []string{
	"--no-sandbox",
	"--use-gl=angle",
	"--use-angle=swiftshader",
	"--enable-webgl",
	"--ignore-gpu-blocklist",
	"--enable-unsafe-swiftshader",
	"--disable-dev-shm-usage",
	"--dbus-stub",
	"--no-first-run",
	"--no-default-browser-check",
	"--no-service-autorun",
	"--password-store=basic",
	"--use-mock-keychain",
	"--disable-background-networking",
	"--disable-background-timer-throttling",
	"--disable-backgrounding-occluded-windows",
	"--disable-renderer-backgrounding",
	"--disable-breakpad",
	"--disable-client-side-phishing-detection",
	"--disable-component-extensions-with-background-pages",
	"--disable-component-update",
	"--disable-default-apps",
	"--disable-extensions",
	"--disable-field-trial-config",
	"--disable-sync",
	"--metrics-recording-only",
	"--mute-audio",
	"--hide-scrollbars",
}

func assertCDPFlagsIncludeSwiftShaderAndExcludeDisableGPU(t *testing.T, label, flags string) {
	t.Helper()
	tokens := make(map[string]bool)
	for _, tok := range strings.Fields(flags) {
		tokens[tok] = true
		if tok == "--disable-gpu" || strings.HasPrefix(tok, "--disable-gpu=") {
			t.Errorf("%s flags %q must not pass %q (disables WebGL/WebGL2)", label, flags, tok)
		}
	}
	for _, wantFlag := range expectedCDPWebGLAndQuietFlags {
		if !tokens[wantFlag] {
			t.Errorf("%s flags %q missing %q", label, flags, wantFlag)
		}
	}
}

func TestEnsurePodCDPScriptSwiftShaderWebGLAndQuietFlags(t *testing.T) {
	if strings.Contains(ensurePodCDPScript, "--disable-gpu") {
		t.Fatal("ensurePodCDPScript must not pass --disable-gpu (disables WebGL/WebGL2 in headless Chromium)")
	}
	for _, wantFlag := range expectedCDPWebGLAndQuietFlags {
		if !strings.Contains(ensurePodCDPScript, wantFlag) {
			t.Errorf("ensurePodCDPScript missing required flag %q", wantFlag)
		}
	}
}

func TestSandboxDockerfileBundlesPlaywrightChromium(t *testing.T) {
	df := EmbeddedSandboxDockerfile
	if !strings.Contains(df, "PLAYWRIGHT_BROWSERS_PATH=/opt/ratchet-browser") {
		t.Fatal("sandbox Dockerfile missing PLAYWRIGHT_BROWSERS_PATH=/opt/ratchet-browser")
	}
	if !strings.Contains(df, "playwright@1.58.2 install --with-deps chromium") {
		t.Fatal("sandbox Dockerfile must pin Node-18-compatible playwright@1.58.2 install --with-deps chromium")
	}
	if !strings.Contains(df, "/usr/local/bin/ratchet-chromium") {
		t.Fatal("sandbox Dockerfile missing /usr/local/bin/ratchet-chromium symlink")
	}
	hsIdx := strings.Index(df, "chrome-headless-shell")
	chromeIdx := strings.Index(df, "-name chrome ")
	if hsIdx < 0 || chromeIdx < 0 || hsIdx > chromeIdx {
		t.Fatalf("sandbox Dockerfile should prefer chrome-headless-shell/headless_shell before full chrome (hsIdx=%d, chromeIdx=%d)", hsIdx, chromeIdx)
	}
	// Ensure Ubuntu 24.04's apt snap-stub package chromium-browser is never apt-installed.
	for _, line := range strings.Split(df, "\n") {
		trimmed := strings.TrimSpace(line)
		if strings.HasPrefix(trimmed, "#") {
			continue
		}
		if strings.Contains(trimmed, "chromium-browser") {
			t.Fatalf("sandbox Dockerfile must not install Ubuntu's snap stub chromium-browser: %s", trimmed)
		}
	}
}

func TestEnsurePodCDPPassiveNeverWakesSleepingPod(t *testing.T) {
	m, f := newTestManager(t, "", nil)
	pod := testPod("sleeping-cdp")

	if _, err := m.EnsurePodCDP(context.Background(), pod, false); !errors.Is(err, ErrPodNotRunning) {
		t.Fatalf("EnsurePodCDP(wake=false) err = %v, want ErrPodNotRunning", err)
	}
	if err := m.StopPodCDP(context.Background(), pod); err != nil {
		t.Fatalf("StopPodCDP on sleeping pod: %v", err)
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if len(f.containers) != 0 || len(f.execs) != 0 {
		t.Fatalf("sleeping pod created %d containers and %d execs, want 0", len(f.containers), len(f.execs))
	}
}

func TestEnsurePodCDPLockedAndAutoLockPreservation(t *testing.T) {
	m, f := newTestManager(t, "", nil)
	kr := &trackingKeyring{locked: true, dek: bytes.Repeat([]byte{0x42}, 32)}
	m.SetKeyring(kr)

	pod := testPod("enc-cdp")
	pod.Encrypted = true

	if _, err := m.EnsurePodCDP(context.Background(), pod, false); !errors.Is(err, model.ErrPodLocked) {
		t.Fatalf("locked passive EnsurePodCDP err = %v, want ErrPodLocked", err)
	}
	if _, err := m.EnsurePodCDP(context.Background(), pod, true); !errors.Is(err, model.ErrPodLocked) {
		t.Fatalf("locked wake EnsurePodCDP err = %v, want ErrPodLocked", err)
	}

	// Unlock and boot the Pod, then verify EnsurePodCDP and StopPodCDP never
	// extend the FIDO auto-lockout window (TouchPod stays 0).
	kr.mu.Lock()
	kr.locked = false
	kr.mu.Unlock()

	f.mu.Lock()
	f.streamHandler = func(cfg ExecConfig, _ io.Reader, stdout io.Writer) bool {
		if isCDPEnsureExec(cfg) {
			_, _ = io.WriteString(stdout, "9222\n")
			return true
		}
		if isCDPStopExec(cfg) {
			return true
		}
		return false
	}
	f.mu.Unlock()

	port, err := m.EnsurePodCDP(context.Background(), pod, true)
	if err != nil || port != 9222 {
		t.Fatalf("EnsurePodCDP(wake=true) = (%d, %v), want (9222, nil)", port, err)
	}
	if err := m.StopPodCDP(context.Background(), pod); err != nil {
		t.Fatalf("StopPodCDP: %v", err)
	}

	kr.mu.Lock()
	touches := kr.touches
	kr.mu.Unlock()
	if touches != 0 {
		t.Fatalf("TouchPod called %d times, want 0 (CDP management must not extend FIDO auto-lock)", touches)
	}
}

func TestEnsurePodCDPMissingBrowserReturnsActionableError(t *testing.T) {
	m, _ := newTestManager(t, "", nil)
	pod := testPod("no-chrome")
	if _, err := m.EnsurePodRunning(context.Background(), pod); err != nil {
		t.Fatalf("EnsurePodRunning: %v", err)
	}

	_, err := m.EnsurePodCDP(context.Background(), pod, false)
	if !errors.Is(err, ErrCDPBrowserNotFound) {
		t.Fatalf("err = %v, want ErrCDPBrowserNotFound", err)
	}
	if !strings.Contains(err.Error(), "headless Chromium not found in Pod; rebuild sandbox image with 'just sandbox-image'") {
		t.Fatalf("unexpected error message: %v", err)
	}
}

func TestDialPodCDPRelaysTrafficAndRunsUnprivileged(t *testing.T) {
	m, f := newTestManager(t, "", nil)
	pod := testPod("dial-cdp")

	f.mu.Lock()
	f.streamHandler = func(cfg ExecConfig, stdin io.Reader, stdout io.Writer) bool {
		switch {
		case isCDPEnsureExec(cfg):
			if cfg.User != "1000:1000" || cfg.Tty {
				t.Errorf("unexpected ensure exec config: user=%q tty=%v", cfg.User, cfg.Tty)
			}
			_, _ = io.WriteString(stdout, "9333\n")
			return true
		case isPodPortExec(cfg):
			if !containsEnv(cfg.Env, "RATCHET_PREVIEW_PORT=9333") {
				t.Errorf("expected RATCHET_PREVIEW_PORT=9333, got %v", cfg.Env)
			}
			_, _ = stdout.Write([]byte{podPortStatusOK})
			buf := make([]byte, 256)
			n, _ := stdin.Read(buf)
			if n > 0 {
				_, _ = stdout.Write([]byte("CDP:" + string(buf[:n])))
			}
			return true
		case isCDPStopExec(cfg):
			if cfg.User != "1000:1000" || cfg.Tty {
				t.Errorf("unexpected stop exec config: user=%q tty=%v", cfg.User, cfg.Tty)
			}
			return true
		default:
			return false
		}
	}
	f.mu.Unlock()

	conn, port, err := m.DialPodCDP(context.Background(), pod, true)
	if err != nil {
		t.Fatalf("DialPodCDP: %v", err)
	}
	defer conn.Close()
	if port != 9333 {
		t.Fatalf("port = %d, want 9333", port)
	}
	if _, err := conn.Write([]byte("ping")); err != nil {
		t.Fatalf("conn.Write: %v", err)
	}
	reply := make([]byte, 8)
	if _, err := io.ReadFull(conn, reply); err != nil {
		t.Fatalf("io.ReadFull: %v", err)
	}
	if string(reply) != "CDP:ping" {
		t.Fatalf("reply = %q, want %q", string(reply), "CDP:ping")
	}

	if err := m.StopPodCDP(context.Background(), pod); err != nil {
		t.Fatalf("StopPodCDP: %v", err)
	}
}

func TestPodCDPScriptsLive(t *testing.T) {
	shPath, err := exec.LookPath("sh")
	if err != nil {
		t.Skip("sh not found")
	}
	pyPath, err := exec.LookPath("python3")
	if err != nil {
		t.Skip("python3 not found")
	}

	tmpDir := t.TempDir()
	stateDir := filepath.Join(tmpDir, "state")
	if err := os.MkdirAll(stateDir, 0o700); err != nil {
		t.Fatal(err)
	}
	argsRecordFile := filepath.Join(tmpDir, "chrome-args.txt")

	// 1. Verify snap-stub rejection and exit code 127 when no real browser exists.
	snapStub := filepath.Join(tmpDir, "snap-chromium")
	if err := os.WriteFile(snapStub, []byte("#!/bin/sh\n# Ubuntu snap stub\nexec snap run chromium \"$@\"\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	emptyBinDir := filepath.Join(tmpDir, "emptybin")
	if err := os.MkdirAll(emptyBinDir, 0o755); err != nil {
		t.Fatal(err)
	}
	// Symlink only essential POSIX utilities + python3 into emptyBinDir so host
	// browsers on PATH do not mask the missing-browser check.
	for _, tool := range []string{"sh", "cat", "wc", "grep", "find", "sort", "head", "tr", "rm", "mkdir", "chmod", "basename", "readlink", "nohup", "sleep", "kill", "python3"} {
		if p, lerr := exec.LookPath(tool); lerr == nil {
			_ = os.Symlink(p, filepath.Join(emptyBinDir, tool))
		}
	}
	cmdMissing := exec.Command(shPath, "-c", ensurePodCDPScript)
	cmdMissing.Env = []string{
		"PATH=" + emptyBinDir,
		"CHROME_BIN=" + snapStub,
		"PLAYWRIGHT_BROWSERS_PATH=" + filepath.Join(tmpDir, "missing-browsers"),
		"RATCHET_CHROMIUM_BIN=" + filepath.Join(tmpDir, "missing-ratchet-chromium"),
		"RATCHET_CDP_STATE_DIR=" + stateDir,
	}
	err = cmdMissing.Run()
	var exitErr *exec.ExitError
	if !errors.As(err, &exitErr) || exitErr.ExitCode() != 127 {
		t.Fatalf("missing browser / snap stub exit = %v, want exit code 127", err)
	}

	// 2. Write a fake headless Chromium in Python that records its executable + CLI flags + HOME/XDG env and
	// serves /json/version ONLY on the requested --remote-debugging-address/--remote-debugging-port.
	binRecordFile := filepath.Join(tmpDir, "chrome-bin.txt")
	envRecordFile := filepath.Join(tmpDir, "chrome-env.txt")
	fakeChrome := filepath.Join(tmpDir, "chrome")
	fakeChromeScript := "#!" + pyPath + "\n" + `import http.server, json, os, sys

with open(` + strconv.Quote(binRecordFile) + `, "a") as f:
    f.write(sys.argv[0] + "\n")
with open(` + strconv.Quote(argsRecordFile) + `, "a") as f:
    f.write(" ".join(sys.argv[1:]) + "\n")
with open(` + strconv.Quote(envRecordFile) + `, "a") as f:
    f.write(f"HOME={os.environ.get('HOME','')} XDG_CONFIG_HOME={os.environ.get('XDG_CONFIG_HOME','')} XDG_CACHE_HOME={os.environ.get('XDG_CACHE_HOME','')}\n")

addr = "127.0.0.1"
port = 9222
for a in sys.argv[1:]:
    if a.startswith("--remote-debugging-address="):
        addr = a.split("=", 1)[1]
    elif a.startswith("--remote-debugging-port="):
        port = int(a.split("=", 1)[1])

class Handler(http.server.BaseHTTPRequestHandler):
    def do_GET(self):
        if self.path.startswith("/json/version"):
            body = json.dumps({"Browser": "HeadlessChrome/test"}).encode()
            self.send_response(200)
            self.send_header("Content-Type", "application/json")
            self.send_header("Content-Length", str(len(body)))
            self.end_headers()
            self.wfile.write(body)
        else:
            self.send_response(404)
            self.end_headers()
    def log_message(self, *args):
        pass

http.server.HTTPServer((addr, port), Handler).serve_forever()
`
	if err := os.WriteFile(fakeChrome, []byte(fakeChromeScript), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		stopCmd := exec.Command(shPath, "-c", stopPodCDPScript)
		stopCmd.Env = append(os.Environ(), "RATCHET_CDP_STATE_DIR="+stateDir)
		_ = stopCmd.Run()
	})

	// Occupy a loopback port so we also verify automatic fallback to an ephemeral loopback port!
	occupiedLn, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer occupiedLn.Close()
	occupiedPort := occupiedLn.Addr().(*net.TCPAddr).Port

	runEnsure := func() int {
		t.Helper()
		cmd := exec.Command(shPath, "-c", ensurePodCDPScript)
		cmd.Env = append(os.Environ(),
			"CHROME_BIN="+fakeChrome,
			"RATCHET_CDP_STATE_DIR="+stateDir,
			"RATCHET_CDP_PORT="+strconv.Itoa(occupiedPort),
		)
		out, rerr := cmd.CombinedOutput()
		if rerr != nil {
			t.Fatalf("ensurePodCDPScript failed: %v\noutput: %s", rerr, string(out))
		}
		lines := strings.Split(strings.TrimSpace(string(out)), "\n")
		p, perr := strconv.Atoi(strings.TrimSpace(lines[len(lines)-1]))
		if perr != nil || p <= 0 || p == occupiedPort {
			t.Fatalf("unexpected port output %q (occupied=%d, err=%v)", string(out), occupiedPort, perr)
		}
		return p
	}

	port1 := runEnsure()
	port2 := runEnsure()
	if port1 != port2 {
		t.Fatalf("second ensure spawned a new port %d instead of reusing %d", port2, port1)
	}

	recordedBytes, err := os.ReadFile(argsRecordFile)
	if err != nil {
		t.Fatal(err)
	}
	recordedLines := strings.Split(strings.TrimSpace(string(recordedBytes)), "\n")
	if len(recordedLines) != 1 {
		t.Fatalf("expected fake Chrome to be launched once, got %d launches: %v", len(recordedLines), recordedLines)
	}
	flags := recordedLines[0]
	assertCDPFlagsIncludeSwiftShaderAndExcludeDisableGPU(t, "chrome (--headless=new)", flags)
	for _, wantFlag := range []string{
		"--headless=new",
		"--remote-debugging-address=127.0.0.1",
		"--remote-debugging-port=" + strconv.Itoa(port1),
		"--user-data-dir=" + filepath.Join(stateDir, "ratchet-cdp-profile"),
	} {
		if !strings.Contains(flags, wantFlag) {
			t.Errorf("launched Chrome flags %q missing %q", flags, wantFlag)
		}
	}

	envBytes, err := os.ReadFile(envRecordFile)
	if err != nil {
		t.Fatal(err)
	}
	wantHome := filepath.Join(stateDir, "ratchet-cdp-home")
	for _, wantEnv := range []string{
		"HOME=" + wantHome,
		"XDG_CONFIG_HOME=" + filepath.Join(wantHome, ".config"),
		"XDG_CACHE_HOME=" + filepath.Join(wantHome, ".cache"),
	} {
		if !strings.Contains(string(envBytes), wantEnv) {
			t.Errorf("Chrome env %q missing %q", string(envBytes), wantEnv)
		}
	}

	// 3. StopPodCDP kills the process and removes profile + home + pid/port files.
	runStop := func() {
		t.Helper()
		stopCmd := exec.Command(shPath, "-c", stopPodCDPScript)
		stopCmd.Env = append(os.Environ(), "RATCHET_CDP_STATE_DIR="+stateDir)
		if out, serr := stopCmd.CombinedOutput(); serr != nil {
			t.Fatalf("stopPodCDPScript failed: %v (%s)", serr, string(out))
		}
	}
	runStop()
	for _, name := range []string{"ratchet-cdp.pid", "ratchet-cdp.port", "ratchet-cdp-profile", "ratchet-cdp-home"} {
		if _, serr := os.Stat(filepath.Join(stateDir, name)); !os.IsNotExist(serr) {
			t.Errorf("%s still exists after stopPodCDPScript", name)
		}
	}

	// 4. Verify symlinked ratchet-chromium -> chrome-headless-shell resolves via
	// readlink -f and passes --headless (not --headless=new) + ANGLE/SwiftShader flags,
	// plus default ephemeral port (RATCHET_CDP_PORT=0).
	_ = os.Remove(argsRecordFile)
	_ = os.Remove(binRecordFile)
	fakeHeadlessShell := filepath.Join(tmpDir, "chrome-headless-shell")
	if err := os.WriteFile(fakeHeadlessShell, []byte(fakeChromeScript), 0o755); err != nil {
		t.Fatal(err)
	}
	symlinkBin := filepath.Join(tmpDir, "ratchet-chromium")
	if err := os.Symlink(fakeHeadlessShell, symlinkBin); err != nil {
		t.Fatal(err)
	}
	cmdSym := exec.Command(shPath, "-c", ensurePodCDPScript)
	cmdSym.Env = append(os.Environ(),
		"CHROME_BIN="+symlinkBin,
		"RATCHET_CDP_STATE_DIR="+stateDir,
		"RATCHET_CDP_PORT=0",
	)
	outSym, err := cmdSym.CombinedOutput()
	if err != nil {
		t.Fatalf("symlink ensurePodCDPScript failed: %v (%s)", err, string(outSym))
	}
	symArgsBytes, err := os.ReadFile(argsRecordFile)
	if err != nil {
		t.Fatal(err)
	}
	symArgs := strings.TrimSpace(string(symArgsBytes))
	if strings.Contains(symArgs, "--headless=new") || !strings.HasPrefix(symArgs, "--headless ") {
		t.Fatalf("symlinked chrome-headless-shell flags = %q, want --headless (not --headless=new)", symArgs)
	}
	assertCDPFlagsIncludeSwiftShaderAndExcludeDisableGPU(t, "chrome-headless-shell (--headless)", symArgs)
	runStop()

	// 5. Verify Playwright PLAYWRIGHT_BROWSERS_PATH binary discovery prefers
	// chrome-headless-shell (even when a legacy ratchet-chromium symlink points
	// into PLAYWRIGHT_BROWSERS_PATH/.../chrome) and falls back cleanly to full
	// chrome (--headless=new) when chrome-headless-shell is absent.
	browsersDir := filepath.Join(tmpDir, "pw-browsers")
	pwChromeDir := filepath.Join(browsersDir, "chromium-1208", "chrome-linux64")
	pwShellDir := filepath.Join(browsersDir, "chromium_headless_shell-1208", "chrome-headless-shell-linux64")
	if err := os.MkdirAll(pwChromeDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(pwShellDir, 0o755); err != nil {
		t.Fatal(err)
	}
	pwChromeBin := filepath.Join(pwChromeDir, "chrome")
	pwShellBin := filepath.Join(pwShellDir, "chrome-headless-shell")
	if err := os.WriteFile(pwChromeBin, []byte(fakeChromeScript), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(pwShellBin, []byte(fakeChromeScript), 0o755); err != nil {
		t.Fatal(err)
	}
	legacySymlink := filepath.Join(tmpDir, "legacy-ratchet-chromium")
	if err := os.Symlink(pwChromeBin, legacySymlink); err != nil {
		t.Fatal(err)
	}

	_ = os.Remove(argsRecordFile)
	_ = os.Remove(binRecordFile)
	cmdPW := exec.Command(shPath, "-c", ensurePodCDPScript)
	cmdPW.Env = []string{
		"PATH=" + emptyBinDir,
		"PLAYWRIGHT_BROWSERS_PATH=" + browsersDir,
		"RATCHET_CHROMIUM_BIN=" + legacySymlink,
		"RATCHET_CDP_STATE_DIR=" + stateDir,
		"RATCHET_CDP_PORT=0",
	}
	if outPW, pwErr := cmdPW.CombinedOutput(); pwErr != nil {
		t.Fatalf("Playwright browsers discovery ensurePodCDPScript failed: %v (%s)", pwErr, string(outPW))
	}
	gotBinBytes, err := os.ReadFile(binRecordFile)
	if err != nil {
		t.Fatal(err)
	}
	if gotBin := strings.TrimSpace(string(gotBinBytes)); gotBin != pwShellBin {
		t.Fatalf("launched binary = %q, want preferred %q", gotBin, pwShellBin)
	}
	gotPWArgs, err := os.ReadFile(argsRecordFile)
	if err != nil {
		t.Fatal(err)
	}
	pwArgs := strings.TrimSpace(string(gotPWArgs))
	if strings.Contains(pwArgs, "--headless=new") || !strings.HasPrefix(pwArgs, "--headless ") {
		t.Fatalf("Playwright chrome-headless-shell flags = %q, want --headless", pwArgs)
	}
	assertCDPFlagsIncludeSwiftShaderAndExcludeDisableGPU(t, "Playwright chrome-headless-shell", pwArgs)
	runStop()

	// Remove chrome-headless-shell and verify fallback to full chrome (--headless=new).
	if err := os.Remove(pwShellBin); err != nil {
		t.Fatal(err)
	}
	_ = os.Remove(argsRecordFile)
	_ = os.Remove(binRecordFile)
	cmdFallback := exec.Command(shPath, "-c", ensurePodCDPScript)
	cmdFallback.Env = []string{
		"PATH=" + emptyBinDir,
		"PLAYWRIGHT_BROWSERS_PATH=" + browsersDir,
		"RATCHET_CHROMIUM_BIN=" + filepath.Join(tmpDir, "missing-ratchet-chromium"),
		"RATCHET_CDP_STATE_DIR=" + stateDir,
		"RATCHET_CDP_PORT=0",
	}
	if outFB, fbErr := cmdFallback.CombinedOutput(); fbErr != nil {
		t.Fatalf("Playwright chrome fallback ensurePodCDPScript failed: %v (%s)", fbErr, string(outFB))
	}
	gotFBBinBytes, err := os.ReadFile(binRecordFile)
	if err != nil {
		t.Fatal(err)
	}
	if gotBin := strings.TrimSpace(string(gotFBBinBytes)); gotBin != pwChromeBin {
		t.Fatalf("fallback binary = %q, want %q", gotBin, pwChromeBin)
	}
	gotFBArgs, err := os.ReadFile(argsRecordFile)
	if err != nil {
		t.Fatal(err)
	}
	fbArgs := strings.TrimSpace(string(gotFBArgs))
	if !strings.HasPrefix(fbArgs, "--headless=new ") {
		t.Fatalf("Playwright chrome fallback flags = %q, want --headless=new", fbArgs)
	}
	assertCDPFlagsIncludeSwiftShaderAndExcludeDisableGPU(t, "Playwright chrome fallback", fbArgs)
	runStop()
}
