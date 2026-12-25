package sandbox

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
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

type podCDPDiscoveryDoc struct {
	Port    int    `json:"port"`
	PID     int    `json:"pid"`
	HTTPURL string `json:"http_url"`
	WSURL   string `json:"ws_url"`
}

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
	if podCDPDiscoveryPath != "/tmp/ratchet-cdp.json" {
		t.Fatalf("podCDPDiscoveryPath = %q, want /tmp/ratchet-cdp.json", podCDPDiscoveryPath)
	}
	m, f := newTestManager(t, "", nil)
	pod := testPod("dial-cdp")

	f.mu.Lock()
	f.streamHandler = func(cfg ExecConfig, stdin io.Reader, stdout io.Writer) bool {
		switch {
		case isCDPEnsureExec(cfg):
			if cfg.User != "1000:1000" || cfg.Tty {
				t.Errorf("unexpected ensure exec config: user=%q tty=%v", cfg.User, cfg.Tty)
			}
			if !containsEnv(cfg.Env, "RATCHET_CDP_DISCOVERY_PATH="+podCDPDiscoveryPath) {
				t.Errorf("ensure exec missing RATCHET_CDP_DISCOVERY_PATH=%s: %v", podCDPDiscoveryPath, cfg.Env)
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
			if !containsEnv(cfg.Env, "RATCHET_CDP_DISCOVERY_PATH="+podCDPDiscoveryPath) {
				t.Errorf("stop exec missing RATCHET_CDP_DISCOVERY_PATH=%s: %v", podCDPDiscoveryPath, cfg.Env)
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
	for _, tool := range []string{"sh", "cat", "wc", "grep", "find", "sort", "head", "tr", "rm", "mv", "mkdir", "chmod", "basename", "readlink", "nohup", "sleep", "kill", "python3"} {
		if p, lerr := exec.LookPath(tool); lerr == nil {
			_ = os.Symlink(p, filepath.Join(emptyBinDir, tool))
		}
	}
	discoveryFile := filepath.Join(stateDir, filepath.Base(podCDPDiscoveryPath))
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

	// 2. Write a fake headless Chromium in Python that records its executable + CLI flags + HOME/XDG env,
	// records whether discovery JSON existed at process spawn time, and serves /json/version ONLY on
	// the requested --remote-debugging-address/--remote-debugging-port.
	binRecordFile := filepath.Join(tmpDir, "chrome-bin.txt")
	envRecordFile := filepath.Join(tmpDir, "chrome-env.txt")
	preSpawnDiscoveryRecordFile := filepath.Join(tmpDir, "chrome-prespawn-discovery.txt")
	fakeChrome := filepath.Join(tmpDir, "chrome")
	fakeChromeScript := "#!" + pyPath + "\n" + `import http.server, json, os, socket, sys

addr = "127.0.0.1"
port = 9222
for a in sys.argv[1:]:
    if a.startswith("--remote-debugging-address="):
        addr = a.split("=", 1)[1]
    elif a.startswith("--remote-debugging-port="):
        port = int(a.split("=", 1)[1])

ws_suffix = os.environ.get("FAKE_WS_SUFFIX", "")
version_body = os.environ.get("FAKE_VERSION_BODY")
max_reqs = int(os.environ.get("FAKE_EXIT_AFTER_REQUESTS", "0") or "0")
req_count = 0

class Handler(http.server.BaseHTTPRequestHandler):
    def do_GET(self):
        global req_count
        if self.path.startswith("/json/version"):
            req_count += 1
            if version_body is not None:
                body = version_body.encode("utf-8")
                ctype = "text/html" if version_body.lstrip().startswith("<") else "application/json"
            else:
                ws_url = f"ws://{addr}:{port}/devtools/browser/test-{os.getpid()}{ws_suffix}"
                body = json.dumps({"Browser": "HeadlessChrome/test", "webSocketDebuggerUrl": ws_url}).encode()
                ctype = "application/json"
            self.send_response(200)
            self.send_header("Content-Type", ctype)
            self.send_header("Content-Length", str(len(body)))
            self.end_headers()
            self.wfile.write(body)
        else:
            self.send_response(404)
            self.end_headers()
    def log_message(self, *args):
        pass

listen_fd = os.environ.get("FAKE_LISTEN_FD", "")
if listen_fd:
    fd = int(listen_fd)
    sock = socket.fromfd(fd, socket.AF_INET, socket.SOCK_STREAM)
    os.close(fd)
    bound_port = sock.getsockname()[1]
    if bound_port != port:
        sock.close()
        raise RuntimeError(f"FAKE_LISTEN_FD port {bound_port} != requested {port}")
    srv = http.server.HTTPServer((addr, port), Handler, bind_and_activate=False)
    srv.socket = sock
    srv.server_address = sock.getsockname()
else:
    srv = http.server.HTTPServer((addr, port), Handler)

with open(` + strconv.Quote(binRecordFile) + `, "a") as f:
    f.write(sys.argv[0] + "\n")
with open(` + strconv.Quote(argsRecordFile) + `, "a") as f:
    f.write(" ".join(sys.argv[1:]) + "\n")
with open(` + strconv.Quote(envRecordFile) + `, "a") as f:
    f.write(f"HOME={os.environ.get('HOME','')} XDG_CONFIG_HOME={os.environ.get('XDG_CONFIG_HOME','')} XDG_CACHE_HOME={os.environ.get('XDG_CACHE_HOME','')}\n")
with open(` + strconv.Quote(preSpawnDiscoveryRecordFile) + `, "a") as f:
    f.write(("True" if os.path.exists(` + strconv.Quote(discoveryFile) + `) else "False") + "\n")

if max_reqs > 0:
    while req_count < max_reqs:
        srv.handle_request()
    srv.server_close()
else:
    srv.serve_forever()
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

	runEnsureWithEnv := func(extraEnv ...string) int {
		t.Helper()
		cmd := exec.Command(shPath, "-c", ensurePodCDPScript)
		cmd.Env = append(os.Environ(),
			"CHROME_BIN="+fakeChrome,
			"RATCHET_CDP_STATE_DIR="+stateDir,
			"RATCHET_CDP_PORT="+strconv.Itoa(occupiedPort),
		)
		cmd.Env = append(cmd.Env, extraEnv...)
		var stdout, stderr bytes.Buffer
		cmd.Stdout = &stdout
		cmd.Stderr = &stderr
		if rerr := cmd.Run(); rerr != nil {
			t.Fatalf("ensurePodCDPScript failed: %v\nstdout: %q\nstderr: %q", rerr, stdout.String(), stderr.String())
		}
		outStr := stdout.String()
		trimmed := strings.TrimSpace(outStr)
		if strings.Contains(trimmed, "\n") {
			t.Fatalf("ensurePodCDPScript stdout must be a single port line, got %q (stderr=%q)", outStr, stderr.String())
		}
		p, perr := strconv.Atoi(trimmed)
		if perr != nil || p <= 0 || p == occupiedPort || outStr != fmt.Sprintf("%d\n", p) {
			t.Fatalf("unexpected port stdout %q (occupied=%d, err=%v, stderr=%q)", outStr, occupiedPort, perr, stderr.String())
		}
		return p
	}
	runEnsure := func() int {
		t.Helper()
		return runEnsureWithEnv()
	}

	assertDiscoveryJSON := func(wantPort int, wantWSSuffix string) podCDPDiscoveryDoc {
		t.Helper()
		st, serr := os.Lstat(discoveryFile)
		if serr != nil {
			t.Fatalf("stat %s: %v", discoveryFile, serr)
		}
		if !st.Mode().IsRegular() {
			t.Fatalf("%s mode = %v, want regular file", discoveryFile, st.Mode())
		}
		if perm := st.Mode().Perm(); perm != 0o600 {
			t.Fatalf("%s permissions = %04o, want 0600", discoveryFile, perm)
		}
		tmpMatches, _ := filepath.Glob(discoveryFile + ".tmp.*")
		if len(tmpMatches) != 0 {
			t.Fatalf("unexpected leftover discovery temp files: %v", tmpMatches)
		}

		pidBytes, perr := os.ReadFile(filepath.Join(stateDir, "ratchet-cdp.pid"))
		if perr != nil {
			t.Fatalf("read ratchet-cdp.pid: %v", perr)
		}
		wantPID, perr := strconv.Atoi(strings.TrimSpace(string(pidBytes)))
		if perr != nil || wantPID <= 0 {
			t.Fatalf("invalid pid in ratchet-cdp.pid: %q (%v)", string(pidBytes), perr)
		}

		raw, rerr := os.ReadFile(discoveryFile)
		if rerr != nil {
			t.Fatalf("read %s: %v", discoveryFile, rerr)
		}
		dec := json.NewDecoder(bytes.NewReader(raw))
		dec.DisallowUnknownFields()
		var doc podCDPDiscoveryDoc
		if derr := dec.Decode(&doc); derr != nil {
			t.Fatalf("decode %s (%s): %v", discoveryFile, string(raw), derr)
		}
		wantHTTP := fmt.Sprintf("http://127.0.0.1:%d", wantPort)
		wantWS := fmt.Sprintf("ws://127.0.0.1:%d/devtools/browser/test-%d%s", wantPort, wantPID, wantWSSuffix)
		if doc.Port != wantPort || doc.PID != wantPID || doc.HTTPURL != wantHTTP || doc.WSURL != wantWS {
			t.Fatalf("discovery JSON = %+v, want {Port:%d PID:%d HTTPURL:%q WSURL:%q}", doc, wantPort, wantPID, wantHTTP, wantWS)
		}
		return doc
	}

	// 2a. Fresh start creates ratchet-cdp.json with 0600 permissions and valid JSON from /json/version.
	port1 := runEnsure()
	doc1 := assertDiscoveryJSON(port1, "")

	// 2b. Fast-path reuse when Chromium is already running re-creates ratchet-cdp.json even if it was deleted!
	if err := os.Remove(discoveryFile); err != nil {
		t.Fatalf("remove discoveryFile before reuse check: %v", err)
	}
	port2 := runEnsure()
	if port1 != port2 {
		t.Fatalf("second ensure spawned a new port %d instead of reusing %d", port2, port1)
	}
	doc2 := assertDiscoveryJSON(port2, "")
	if doc2 != doc1 {
		t.Fatalf("re-created discovery JSON = %+v, want %+v", doc2, doc1)
	}

	// 2c. Proxy env vars must be bypassed when probing local 127.0.0.1 /json/version.
	if err := os.Remove(discoveryFile); err != nil {
		t.Fatalf("remove discoveryFile before proxy bypass check: %v", err)
	}
	portProxy := runEnsureWithEnv(
		"HTTP_PROXY=http://127.0.0.1:1",
		"http_proxy=http://127.0.0.1:1",
		"HTTPS_PROXY=http://127.0.0.1:1",
		"ALL_PROXY=http://127.0.0.1:1",
		"NO_PROXY=",
		"no_proxy=",
	)
	if portProxy != port1 {
		t.Fatalf("proxy-bypass ensure returned port %d, want %d", portProxy, port1)
	}
	if docProxy := assertDiscoveryJSON(portProxy, ""); docProxy != doc1 {
		t.Fatalf("proxy-bypass discovery JSON = %+v, want %+v", docProxy, doc1)
	}

	// 2d. Pre-existing directory symlink at discoveryFile must be atomically
	// replaced via os.replace without writing anything inside the target dir.
	workspaceDir := filepath.Join(tmpDir, "workspace")
	if err := os.MkdirAll(workspaceDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(discoveryFile); err != nil {
		t.Fatalf("remove discoveryFile before symlink check: %v", err)
	}
	if err := os.Symlink(workspaceDir, discoveryFile); err != nil {
		t.Fatalf("symlink discoveryFile -> workspaceDir: %v", err)
	}
	portSymDisc := runEnsure()
	if portSymDisc != port1 {
		t.Fatalf("symlink-replace ensure returned port %d, want %d", portSymDisc, port1)
	}
	if docSym := assertDiscoveryJSON(portSymDisc, ""); docSym != doc1 {
		t.Fatalf("symlink-replace discovery JSON = %+v, want %+v", docSym, doc1)
	}
	wsEntries, err := os.ReadDir(workspaceDir)
	if err != nil {
		t.Fatalf("ReadDir(workspaceDir): %v", err)
	}
	if len(wsEntries) != 0 {
		t.Fatalf("workspaceDir must remain untouched, found entries: %v", wsEntries)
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

	// 3. StopPodCDP kills the process and removes ratchet-cdp.json (and any temp file) + profile + home + pid/port files.
	staleTmpDiscovery := discoveryFile + ".tmp.99999"
	if err := os.WriteFile(staleTmpDiscovery, []byte("partial"), 0o600); err != nil {
		t.Fatal(err)
	}
	runStop := func() {
		t.Helper()
		stopCmd := exec.Command(shPath, "-c", stopPodCDPScript)
		stopCmd.Env = append(os.Environ(), "RATCHET_CDP_STATE_DIR="+stateDir)
		if out, serr := stopCmd.CombinedOutput(); serr != nil {
			t.Fatalf("stopPodCDPScript failed: %v (%s)", serr, string(out))
		}
	}
	runStop()
	for _, name := range []string{"ratchet-cdp.json", "ratchet-cdp.json.tmp.99999", "ratchet-cdp.pid", "ratchet-cdp.port", "ratchet-cdp-profile", "ratchet-cdp-home"} {
		if _, serr := os.Stat(filepath.Join(stateDir, name)); !os.IsNotExist(serr) {
			t.Errorf("%s still exists after stopPodCDPScript", name)
		}
	}

	// 3b. Stale PID / dead process removes stale ratchet-cdp.json BEFORE spawning fresh Chromium,
	// and JSON escaping handles special characters in webSocketDebuggerUrl cleanly.
	exitedCmd := exec.Command(shPath, "-c", "exit 0")
	if err := exitedCmd.Run(); err != nil {
		t.Fatal(err)
	}
	deadPID := exitedCmd.Process.Pid
	// Keep stalePortLn bound until after runEnsureWithEnv so the kernel cannot
	// reassign stalePort to the fresh Chrome instance (deadPID already fails
	// kill -0, so ensurePodCDPScript never probes stalePort).
	stalePortLn, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer stalePortLn.Close()
	closedPort := stalePortLn.Addr().(*net.TCPAddr).Port

	if err := os.WriteFile(filepath.Join(stateDir, "ratchet-cdp.pid"), []byte(strconv.Itoa(deadPID)+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(stateDir, "ratchet-cdp.port"), []byte(strconv.Itoa(closedPort)+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	staleJSON := fmt.Sprintf(`{"port":%d,"pid":%d,"http_url":"http://127.0.0.1:%d","ws_url":"ws://127.0.0.1:%d/devtools/browser/stale"}`, closedPort, deadPID, closedPort, closedPort)
	if err := os.WriteFile(discoveryFile, []byte(staleJSON), 0o600); err != nil {
		t.Fatal(err)
	}
	_ = os.Remove(preSpawnDiscoveryRecordFile)
	specialWSSuffix := `?tok="q"&p=\x`
	port3 := runEnsureWithEnv("FAKE_WS_SUFFIX=" + specialWSSuffix)
	preSpawnBytes, err := os.ReadFile(preSpawnDiscoveryRecordFile)
	if err != nil {
		t.Fatal(err)
	}
	if gotPreSpawn := strings.TrimSpace(string(preSpawnBytes)); gotPreSpawn != "False" {
		t.Fatalf("stale %s existed at fresh Chrome spawn time: got %q, want False", discoveryFile, gotPreSpawn)
	}
	doc3 := assertDiscoveryJSON(port3, specialWSSuffix)
	if doc3.PID == deadPID || doc3.Port == closedPort {
		t.Fatalf("fresh discovery JSON still references stale pid/port: %+v", doc3)
	}
	runStop()

	// 3c. Non-uint ratchet-cdp.pid and malformed /json/version responses (non-JSON
	// and missing webSocketDebuggerUrl) must fail non-zero and leave no discovery
	// file or temp files behind.
	for _, tc := range []struct {
		name string
		body string
	}{
		{name: "non-JSON", body: "not-json"},
		{name: "missing-ws-url", body: `{"Browser":"HeadlessChrome/test"}`},
	} {
		if err := os.WriteFile(filepath.Join(stateDir, "ratchet-cdp.pid"), []byte("not-a-pid\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(stateDir, "ratchet-cdp.port"), []byte("9222\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(discoveryFile, []byte(`{"stale":true}`), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(discoveryFile+".tmp.stale", []byte("partial"), 0o600); err != nil {
			t.Fatal(err)
		}
		cmdBad := exec.Command(shPath, "-c", ensurePodCDPScript)
		cmdBad.Env = append(os.Environ(),
			"CHROME_BIN="+fakeChrome,
			"RATCHET_CDP_STATE_DIR="+stateDir,
			"RATCHET_CDP_PORT=0",
			"FAKE_VERSION_BODY="+tc.body,
			"FAKE_EXIT_AFTER_REQUESTS=1",
		)
		var badStdout, badStderr bytes.Buffer
		cmdBad.Stdout = &badStdout
		cmdBad.Stderr = &badStderr
		if berr := cmdBad.Run(); berr == nil {
			t.Fatalf("malformed /json/version (%s) unexpectedly succeeded: stdout=%q stderr=%q", tc.name, badStdout.String(), badStderr.String())
		}
		if _, serr := os.Lstat(discoveryFile); !os.IsNotExist(serr) {
			t.Fatalf("malformed /json/version (%s) left discoveryFile behind: err=%v", tc.name, serr)
		}
		if leftovers, _ := filepath.Glob(discoveryFile + ".tmp.*"); len(leftovers) != 0 {
			t.Fatalf("malformed /json/version (%s) left temp files behind: %v", tc.name, leftovers)
		}
		runStop()
	}

	// 3d. curl-only fallback (python3 absent from PATH): rejects non-CDP HTTP 200
	// HTML and publishes valid 0600 ratchet-cdp.json (bypassing proxies and safely
	// replacing a directory symlink) both with jq and with pure tr/sed.
	if _, cerr := exec.LookPath("curl"); cerr == nil {
		buildCurlOnlyBinDir := func(name string, includeJQ bool) string {
			dir := filepath.Join(tmpDir, name)
			if err := os.MkdirAll(dir, 0o755); err != nil {
				t.Fatal(err)
			}
			tools := []string{
				"sh", "cat", "wc", "grep", "find", "sort", "head", "tr", "rm",
				"mv", "mkdir", "chmod", "basename", "dirname", "readlink",
				"nohup", "sleep", "kill", "mktemp", "sed", "curl",
			}
			if includeJQ {
				tools = append(tools, "jq")
			}
			for _, tool := range tools {
				if p, lerr := exec.LookPath(tool); lerr == nil {
					_ = os.Symlink(p, filepath.Join(dir, tool))
				}
			}
			return dir
		}

		curlVariants := []struct {
			name      string
			includeJQ bool
		}{
			{name: "curl-sed", includeJQ: false},
		}
		if _, jqErr := exec.LookPath("jq"); jqErr == nil {
			curlVariants = append(curlVariants, struct {
				name      string
				includeJQ bool
			}{name: "curl-jq", includeJQ: true})
		}

		// bindPreboundSocket binds 127.0.0.1:0 and returns the port plus the
		// duplicated socket *os.File to pass via ExtraFiles (FD 3) into
		// fakeChrome, eliminating any port pick-then-bind TOCTOU race.
		bindPreboundSocket := func() (int, *os.File) {
			t.Helper()
			ln, lerr := net.Listen("tcp", "127.0.0.1:0")
			if lerr != nil {
				t.Fatal(lerr)
			}
			port := ln.Addr().(*net.TCPAddr).Port
			f, ferr := ln.(*net.TCPListener).File()
			_ = ln.Close()
			if ferr != nil {
				t.Fatal(ferr)
			}
			return port, f
		}

		for _, variant := range curlVariants {
			curlBinDir := buildCurlOnlyBinDir("bin-"+variant.name, variant.includeJQ)

			makeCurlEnv := func(port int) []string {
				return []string{
					"PATH=" + curlBinDir,
					"CHROME_BIN=" + fakeChrome,
					"RATCHET_CDP_STATE_DIR=" + stateDir,
					"RATCHET_CDP_PORT=" + strconv.Itoa(port),
					"HTTP_PROXY=http://127.0.0.1:1",
					"http_proxy=http://127.0.0.1:1",
					"HTTPS_PROXY=http://127.0.0.1:1",
					"ALL_PROXY=http://127.0.0.1:1",
					"NO_PROXY=",
					"no_proxy=",
				}
			}

			// Non-CDP HTTP 200 HTML must be rejected and leave no discovery file.
			htmlPort, htmlSock := bindPreboundSocket()
			cmdHTML := exec.Command(shPath, "-c", ensurePodCDPScript)
			cmdHTML.ExtraFiles = []*os.File{htmlSock}
			cmdHTML.Env = append(makeCurlEnv(htmlPort),
				"FAKE_LISTEN_FD=3",
				"FAKE_VERSION_BODY=<html><body>not cdp</body></html>",
				"FAKE_EXIT_AFTER_REQUESTS=1",
			)
			var htmlOut, htmlErr bytes.Buffer
			cmdHTML.Stdout = &htmlOut
			cmdHTML.Stderr = &htmlErr
			herr := cmdHTML.Run()
			_ = htmlSock.Close()
			if herr == nil {
				t.Fatalf("%s fallback unexpectedly accepted HTTP 200 HTML: stdout=%q stderr=%q", variant.name, htmlOut.String(), htmlErr.String())
			}
			if _, serr := os.Lstat(discoveryFile); !os.IsNotExist(serr) {
				t.Fatalf("%s HTML rejection left discoveryFile behind: %v", variant.name, serr)
			}
			if leftovers, _ := filepath.Glob(discoveryFile + ".tmp.*"); len(leftovers) != 0 {
				t.Fatalf("%s HTML rejection left temp files behind: %v", variant.name, leftovers)
			}
			runStop()

			// Valid CDP JSON must succeed, print strictly "<port>\n", and publish 0600 JSON.
			freePort, okSock := bindPreboundSocket()
			baseCurlEnv := makeCurlEnv(freePort)
			cmdOK := exec.Command(shPath, "-c", ensurePodCDPScript)
			cmdOK.ExtraFiles = []*os.File{okSock}
			cmdOK.Env = append(append([]string(nil), baseCurlEnv...), "FAKE_LISTEN_FD=3")
			var okOut, okErr bytes.Buffer
			cmdOK.Stdout = &okOut
			cmdOK.Stderr = &okErr
			oerr := cmdOK.Run()
			_ = okSock.Close()
			if oerr != nil {
				t.Fatalf("%s valid CDP ensure failed: %v\nstdout: %q\nstderr: %q", variant.name, oerr, okOut.String(), okErr.String())
			}
			if okOut.String() != fmt.Sprintf("%d\n", freePort) {
				t.Fatalf("%s stdout = %q, want %q (stderr=%q)", variant.name, okOut.String(), fmt.Sprintf("%d\n", freePort), okErr.String())
			}
			docCurl := assertDiscoveryJSON(freePort, "")

			// Directory symlink at discoveryFile on curl reuse path must be replaced
			// without writing inside workspaceDir.
			if err := os.Remove(discoveryFile); err != nil {
				t.Fatal(err)
			}
			if err := os.Symlink(workspaceDir, discoveryFile); err != nil {
				t.Fatal(err)
			}
			cmdSymCurl := exec.Command(shPath, "-c", ensurePodCDPScript)
			cmdSymCurl.Env = baseCurlEnv
			var symCurlOut, symCurlErr bytes.Buffer
			cmdSymCurl.Stdout = &symCurlOut
			cmdSymCurl.Stderr = &symCurlErr
			if serr := cmdSymCurl.Run(); serr != nil {
				t.Fatalf("%s symlink reuse ensure failed: %v\nstdout: %q\nstderr: %q", variant.name, serr, symCurlOut.String(), symCurlErr.String())
			}
			if symCurlOut.String() != fmt.Sprintf("%d\n", freePort) {
				t.Fatalf("%s symlink reuse stdout = %q, want %q", variant.name, symCurlOut.String(), fmt.Sprintf("%d\n", freePort))
			}
			if docSymCurl := assertDiscoveryJSON(freePort, ""); docSymCurl != docCurl {
				t.Fatalf("%s symlink reuse discovery JSON = %+v, want %+v", variant.name, docSymCurl, docCurl)
			}
			if entries, rerr := os.ReadDir(workspaceDir); rerr != nil || len(entries) != 0 {
				t.Fatalf("%s symlink reuse touched workspaceDir: entries=%v err=%v", variant.name, entries, rerr)
			}

			runStop()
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
	outPW, pwErr := cmdPW.CombinedOutput()
	if pwErr != nil {
		t.Fatalf("Playwright browsers discovery ensurePodCDPScript failed: %v (%s)", pwErr, string(outPW))
	}
	pwLines := strings.Split(strings.TrimSpace(string(outPW)), "\n")
	pwPort, perr := strconv.Atoi(strings.TrimSpace(pwLines[len(pwLines)-1]))
	if perr != nil || pwPort <= 0 {
		t.Fatalf("unexpected Playwright port output %q (%v)", string(outPW), perr)
	}
	_ = assertDiscoveryJSON(pwPort, "")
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

// To stop the browser of a Pod does not take longer than the caller allows.
func TestStopPodCDPGivesUp(t *testing.T) {
	m, _, pod, _ := bootEncryptedPod(t, nil)
	ps := m.getPodState(podKey(pod))
	for _, mu := range []*waitMutex{&ps.mu, &ps.cdpMu} {
		mu.Lock()
		ctx, cancel := context.WithTimeout(t.Context(), 20*time.Millisecond)
		stopped := make(chan error, 1)
		go func() { stopped <- m.StopPodCDP(ctx, pod) }()
		select {
		case err := <-stopped:
			if !errors.Is(err, context.DeadlineExceeded) {
				t.Errorf("%v, want that its time is over", err)
			}
			mu.Unlock()
		case <-time.After(5 * time.Second):
			t.Error("still waiting")
			mu.Unlock()
			<-stopped
		}
		cancel()
	}
	if err := m.StopPodCDP(t.Context(), pod); err != nil {
		t.Error(err)
	}
}
