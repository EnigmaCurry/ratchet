package main

import (
	"bytes"
	"crypto/tls"
	"io"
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

// TestServeProcess is not a test: startServe and others run it in a child
// process to get the real main(), as `ratchet serve` or with the arguments in
// RATCHET_TEST_ARGS.
func TestServeProcess(t *testing.T) {
	if os.Getenv("RATCHET_TEST_SERVE_PROCESS") != "1" {
		t.Skip("helper process for startServe")
	}
	os.Args = []string{"ratchet", "serve"}
	if args := os.Getenv("RATCHET_TEST_ARGS"); args != "" {
		os.Args = append(os.Args[:1], strings.Fields(args)...)
	}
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

// serveProc is the real server in a child process, in the default selfsigned
// mode, with a stand-in container engine that knows nothing.
type serveProc struct {
	t       *testing.T
	cmd     *exec.Cmd
	addr    string
	logs    *procLog
	exited  chan struct{}
	waitErr error // valid once exited is closed
	client  *http.Client

	starting chan struct{} // closed when start-up asks the engine for images
	unblock  func()        // lets that request, and so start-up, go on
}

// startServe starts the server. Its output goes to p.logs unless setup, which
// may be nil, changes that. With hold, start-up blocks until p.unblock.
func startServe(t *testing.T, hold bool, setup func(*exec.Cmd)) *serveProc {
	t.Helper()
	dir, err := os.MkdirTemp("", "hup") // short: it holds a unix socket
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })

	sock := filepath.Join(dir, "e.sock")
	engineLn, err := net.Listen("unix", sock)
	if err != nil {
		t.Fatal(err)
	}
	release := make(chan struct{})
	var startOnce, releaseOnce sync.Once
	p := &serveProc{
		t: t, logs: &procLog{}, exited: make(chan struct{}), starting: make(chan struct{}),
		unblock: func() { releaseOnce.Do(func() { close(release) }) },
		client: &http.Client{
			Timeout:   5 * time.Second,
			Transport: &http.Transport{DisableKeepAlives: true, TLSClientConfig: &tls.Config{InsecureSkipVerify: true}},
		},
	}
	if !hold {
		p.unblock()
	}
	engine := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, "/images/json") {
			startOnce.Do(func() { close(p.starting) })
			<-release
		}
		http.Error(w, `{"message":"test engine"}`, http.StatusInternalServerError)
	})}
	go func() { _ = engine.Serve(engineLn) }()
	t.Cleanup(func() { _ = engine.Close() })
	t.Cleanup(p.unblock)

	probe, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	p.addr = probe.Addr().String()
	_ = probe.Close()

	p.cmd = exec.Command(os.Args[0], "-test.run=^TestServeProcess$")
	p.cmd.Env = []string{
		"RATCHET_TEST_SERVE_PROCESS=1",
		"PATH=" + os.Getenv("PATH"),
		"HOME=" + dir,
		"TMPDIR=" + dir,
		"RATCHET_DATA_DIR=" + filepath.Join(dir, "data"),
		"RATCHET_LISTEN_ADDR=" + p.addr,
		"RATCHET_DOCKER_HOST=unix://" + sock,
	}
	p.cmd.Stdout, p.cmd.Stderr = p.logs, p.logs
	if setup != nil {
		setup(p.cmd)
	}
	if err := p.cmd.Start(); err != nil {
		t.Fatal(err)
	}
	go func() {
		p.waitErr = p.cmd.Wait()
		close(p.exited)
	}()
	t.Cleanup(func() {
		_ = p.cmd.Process.Kill()
		<-p.exited
	})
	return p
}

// waitFor polls ok until it holds, failing if the server exits first.
func (p *serveProc) waitFor(what string, ok func() bool) {
	p.t.Helper()
	for deadline := time.Now().Add(60 * time.Second); !ok(); time.Sleep(20 * time.Millisecond) {
		select {
		case <-p.exited:
			p.t.Fatalf("server exited (%v) while waiting for %s; log:\n%s", p.waitErr, what, p.logs)
		default:
		}
		if time.Now().After(deadline) {
			p.t.Fatalf("timed out waiting for %s; log:\n%s", what, p.logs)
		}
	}
}

func (p *serveProc) serves() bool {
	resp, err := p.client.Get("https://" + p.addr + "/login")
	if err != nil {
		return false
	}
	_ = resp.Body.Close()
	return resp.StatusCode == http.StatusOK
}

func (p *serveProc) signal(sig syscall.Signal) {
	p.t.Helper()
	if err := p.cmd.Process.Signal(sig); err != nil {
		p.t.Fatalf("send %v: %v; log:\n%s", sig, err, p.logs)
	}
}

func (p *serveProc) wantCleanExit(after string) {
	p.t.Helper()
	select {
	case <-p.exited:
	case <-time.After(30 * time.Second):
		p.t.Fatalf("server did not stop on %s; log:\n%s", after, p.logs)
	}
	if p.waitErr != nil {
		p.t.Fatalf("exit after %s: %v; log:\n%s", after, p.waitErr, p.logs)
	}
}

// Outside a terminal the server survives SIGHUP during start-up and while
// serving, and still shuts down cleanly on SIGTERM.
func TestServeSurvivesSIGHUP(t *testing.T) {
	p := startServe(t, true, nil)
	hangUp := func(n int) {
		t.Helper()
		p.signal(syscall.SIGHUP)
		p.waitFor("the SIGHUP log line", func() bool {
			return strings.Count(p.logs.String(), "SIGHUP ignored: nothing to reload in TLS mode selfsigned") == n
		})
	}
	p.waitFor("start-up to reach the engine", func() bool {
		select {
		case <-p.starting:
			return true
		default:
			return false
		}
	})
	hangUp(1)
	p.unblock()
	p.waitFor("the server to answer", p.serves)
	hangUp(2)
	p.waitFor("the server to answer after SIGHUP", p.serves)
	p.signal(syscall.SIGTERM)
	p.wantCleanExit("SIGTERM")
}

// When the reader of the server's piped output is gone, log lines are lost but
// the server keeps running, here on the line that SIGHUP logs.
func TestServeSurvivesClosedLogPipe(t *testing.T) {
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	p := startServe(t, false, func(cmd *exec.Cmd) { cmd.Stdout, cmd.Stderr = w, w })
	_ = w.Close()
	drained := make(chan struct{})
	go func() { // keep the pipe from filling up until it is closed
		defer close(drained)
		_, _ = io.Copy(io.Discard, r)
	}()
	p.waitFor("the server to answer", p.serves)
	_ = r.Close()
	<-drained

	for range 3 {
		p.signal(syscall.SIGHUP)
		// The log line is lost, so there is nothing to wait for: give the
		// write time to happen.
		select {
		case <-p.exited:
			t.Fatalf("server exited after logging to a closed pipe: %v", p.waitErr)
		case <-time.After(200 * time.Millisecond):
		}
	}
	p.waitFor("the server to answer after losing its log pipe", p.serves)
	p.signal(syscall.SIGTERM)
	p.wantCleanExit("SIGTERM")
}
