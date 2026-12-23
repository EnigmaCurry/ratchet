package main

import (
	"bytes"
	"crypto/tls"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"
)

// TestServeProcess is not a test: TestServeSurvivesSIGHUP runs it in a child
// process to get the real main().
func TestServeProcess(t *testing.T) {
	if os.Getenv("RATCHET_TEST_SERVE_PROCESS") != "1" {
		t.Skip("helper process for TestServeSurvivesSIGHUP")
	}
	os.Args = []string{"ratchet", "serve"}
	main()
	os.Exit(0)
}

type procLog struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (l *procLog) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.buf.Write(p)
}

func (l *procLog) String() string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.buf.String()
}

// The default (selfsigned) server survives SIGHUP during start-up and while
// serving, and still shuts down cleanly on SIGTERM.
func TestServeSurvivesSIGHUP(t *testing.T) {
	dir, err := os.MkdirTemp("", "hup") // short: it holds a unix socket
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })

	// A stand-in container engine that knows nothing. Start-up blocks on its
	// image list until release is closed.
	sock := filepath.Join(dir, "e.sock")
	engineLn, err := net.Listen("unix", sock)
	if err != nil {
		t.Fatal(err)
	}
	starting, release := make(chan struct{}), make(chan struct{})
	var once, releaseOnce sync.Once
	unblock := func() { releaseOnce.Do(func() { close(release) }) }
	engine := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, "/images/json") {
			once.Do(func() { close(starting) })
			<-release
		}
		http.Error(w, `{"message":"test engine"}`, http.StatusInternalServerError)
	})}
	go func() { _ = engine.Serve(engineLn) }()
	t.Cleanup(func() { _ = engine.Close() })
	t.Cleanup(unblock)

	probe, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	addr := probe.Addr().String()
	_ = probe.Close()

	logs := &procLog{}
	cmd := exec.Command(os.Args[0], "-test.run=^TestServeProcess$")
	cmd.Env = []string{
		"RATCHET_TEST_SERVE_PROCESS=1",
		"PATH=" + os.Getenv("PATH"),
		"HOME=" + dir,
		"TMPDIR=" + dir,
		"RATCHET_DATA_DIR=" + filepath.Join(dir, "data"),
		"RATCHET_LISTEN_ADDR=" + addr,
		"RATCHET_DOCKER_HOST=unix://" + sock,
	}
	cmd.Stdout, cmd.Stderr = logs, logs
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	exited := make(chan struct{})
	var waitErr error
	go func() {
		waitErr = cmd.Wait()
		close(exited)
	}()
	t.Cleanup(func() {
		_ = cmd.Process.Kill()
		<-exited
	})

	waitFor := func(what string, ok func() bool) {
		t.Helper()
		for deadline := time.Now().Add(60 * time.Second); !ok(); time.Sleep(20 * time.Millisecond) {
			select {
			case <-exited:
				t.Fatalf("server exited (%v) while waiting for %s; log:\n%s", waitErr, what, logs)
			default:
			}
			if time.Now().After(deadline) {
				t.Fatalf("timed out waiting for %s; log:\n%s", what, logs)
			}
		}
	}
	client := &http.Client{
		Timeout:   5 * time.Second,
		Transport: &http.Transport{DisableKeepAlives: true, TLSClientConfig: &tls.Config{InsecureSkipVerify: true}},
	}
	serves := func() bool {
		resp, err := client.Get("https://" + addr + "/login")
		if err != nil {
			return false
		}
		_ = resp.Body.Close()
		return resp.StatusCode == http.StatusOK
	}
	hangUp := func(n int) {
		t.Helper()
		if err := cmd.Process.Signal(syscall.SIGHUP); err != nil {
			t.Fatalf("send SIGHUP %d: %v; log:\n%s", n, err, logs)
		}
		waitFor("the SIGHUP log line", func() bool {
			return strings.Count(logs.String(), "SIGHUP ignored: nothing to reload in TLS mode selfsigned") == n
		})
	}

	waitFor("start-up to reach the engine", func() bool {
		select {
		case <-starting:
			return true
		default:
			return false
		}
	})
	hangUp(1)
	unblock()
	waitFor("the server to answer", serves)
	hangUp(2)
	waitFor("the server to answer after SIGHUP", serves)

	if err := cmd.Process.Signal(syscall.SIGTERM); err != nil {
		t.Fatal(err)
	}
	select {
	case <-exited:
	case <-time.After(30 * time.Second):
		t.Fatalf("server did not stop on SIGTERM; log:\n%s", logs)
	}
	if waitErr != nil {
		t.Fatalf("exit after SIGTERM: %v; log:\n%s", waitErr, logs)
	}
}
