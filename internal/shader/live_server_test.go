package shader

import (
	"bufio"
	"context"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"syscall"
	"testing"
	"time"
)

// TestLiveServer runs the Pod's server.py (as the shader_view service does)
// against a stand-in /workspace and checks what it will and will not serve.
func TestLiveServer(t *testing.T) {
	py, err := exec.LookPath("python3")
	if err != nil {
		t.Skip("python3 not installed")
	}
	dir := t.TempDir()
	app := filepath.Join(dir, "app")
	ws := filepath.Join(dir, "ws")
	for _, d := range []string{app, filepath.Join(ws, "shaders"), filepath.Join(ws, ".ratchet")} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	for _, f := range LiveFiles() {
		if err := os.WriteFile(filepath.Join(app, f.Name), f.Data, 0o644); err != nil {
			t.Fatal(err)
		}
	}
	write := func(rel, s string) {
		if err := os.WriteFile(filepath.Join(ws, rel), []byte(s), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	write("shaders/wave.frag", "void mainImage(out vec4 c, in vec2 p) { c = vec4(1.0); }\n")
	write(".ratchet/secret", "no")
	write("big.frag", strings.Repeat("x", MaxSourceBytes+1))
	outside := filepath.Join(dir, "outside.txt")
	if err := os.WriteFile(outside, []byte("outside"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outside, filepath.Join(ws, "link.frag")); err != nil {
		t.Fatal(err)
	}
	// A sibling folder whose name starts with the workspace's ("wsX" beside
	// "ws"): the prefix check must be on "ws/", not "ws".
	if err := os.MkdirAll(ws+"X", 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(ws+"X", "s.frag"), []byte("sibling"), 0o644); err != nil {
		t.Fatal(err)
	}
	// A FIFO: opening it would block the server, so it must be refused as
	// not a regular file before it is opened.
	if err := syscall.Mkfifo(filepath.Join(ws, "pipe.frag"), 0o644); err != nil {
		t.Fatal(err)
	}

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, py, filepath.Join(app, "server.py"), "--port", "0", "--workspace", ws)
	stdout, _ := cmd.StdoutPipe()
	cmd.Stderr = io.Discard // the refusals below are logged
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	defer func() { _ = cmd.Process.Kill(); _ = cmd.Wait() }()
	line, err := bufio.NewReader(stdout).ReadString('\n')
	if err != nil {
		t.Fatalf("server did not start: %v", err)
	}
	m := regexp.MustCompile(`on (\S+):(\d+)`).FindStringSubmatch(line)
	if m == nil {
		t.Fatalf("no address in %q", line)
	}
	if m[1] != "127.0.0.1" {
		t.Fatalf("the server listens on %s; it must listen on loopback only (127.0.0.1)", m[1])
	}
	base := "http://127.0.0.1:" + m[2]
	client := &http.Client{Timeout: 5 * time.Second}
	get := func(path string, hdr map[string]string) (*http.Response, string) {
		t.Helper()
		req, _ := http.NewRequestWithContext(ctx, http.MethodGet, base+path, nil)
		for k, v := range hdr {
			req.Header.Set(k, v)
		}
		res, err := client.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer res.Body.Close()
		b, _ := io.ReadAll(res.Body)
		return res, string(b)
	}

	res, body := get("/", nil)
	if res.StatusCode != 200 || !strings.Contains(body, "ratchet-shader-view") || !strings.Contains(res.Header.Get("Content-Security-Policy"), "script-src 'self'") {
		t.Fatalf("index: %d %q", res.StatusCode, res.Header)
	}
	for _, p := range []string{"/live.js", "/shader-guard.js", "/config.js"} {
		if res, _ := get(p, nil); res.StatusCode != 200 || !strings.HasPrefix(res.Header.Get("Content-Type"), "text/javascript") {
			t.Fatalf("%s: %d %s", p, res.StatusCode, res.Header.Get("Content-Type"))
		}
	}
	res, body = get("/src?path=%2Fworkspace%2Fshaders%2Fwave.frag", nil)
	etag := res.Header.Get("ETag")
	if res.StatusCode != 200 || !strings.Contains(body, "mainImage") || etag == "" || res.Header.Get("Cache-Control") != "no-store" {
		t.Fatalf("src: %d %q %q", res.StatusCode, body, res.Header)
	}
	if res, _ := get("/src?path=/workspace/shaders/wave.frag", map[string]string{"If-None-Match": etag}); res.StatusCode != 304 {
		t.Fatalf("unchanged file: %d, want 304", res.StatusCode)
	}
	for path, want := range map[string]int{
		"/src?path=/workspace/.ratchet/secret":            404,
		"/src?path=/workspace/shaders/../.ratchet/secret": 404,
		"/src?path=/workspace/link.frag":                  404, // resolves outside /workspace
		"/src?path=/etc/passwd":                           404,
		"/src?path=/workspace/shaders":                    404, // a directory
		"/src?path=/workspace/missing.frag":               404,
		"/src?path=/workspace/big.frag":                   413,
		"/src?path=/workspace/../wsX/s.frag":              404, // a sibling folder named like the workspace
		"/src?path=/workspace/pipe.frag":                  404, // a FIFO
		"/src?path=/workspaceX/s.frag":                    404,
		"/src":                                            404,
		"/server.py":                                      404,
		"/shaders/":                                       404,
	} {
		if res, body := get(path, nil); res.StatusCode != want || strings.Contains(body, "outside") || strings.Contains(body, "sibling") || body == "no" {
			t.Errorf("%s: %d %q, want %d", path, res.StatusCode, body, want)
		}
	}
}

// The server exits by itself (status 0) when nothing asks it for anything, so
// a forgotten view does not keep its Pod awake.
func TestLiveServerIdleExit(t *testing.T) {
	py, err := exec.LookPath("python3")
	if err != nil {
		t.Skip("python3 not installed")
	}
	app := t.TempDir()
	for _, f := range LiveFiles() {
		if err := os.WriteFile(filepath.Join(app, f.Name), f.Data, 0o644); err != nil {
			t.Fatal(err)
		}
	}
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	start := time.Now()
	out, err := exec.CommandContext(ctx, py, filepath.Join(app, "server.py"), "--port", "0", "--idle-exit", "0.5", "--workspace", app).Output()
	if err != nil {
		t.Fatalf("server: %v\n%s", err, out)
	}
	if !strings.Contains(string(out), "exiting") || time.Since(start) > 15*time.Second {
		t.Fatalf("no idle exit: %q after %s", out, time.Since(start))
	}
}
