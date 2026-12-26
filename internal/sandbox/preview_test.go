package sandbox

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"os/exec"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/EnigmaCurry/ratchet/internal/model"
)

// fakeStdoutFramer frames each write as a stdout (stream 1) frame and flushes.
type fakeStdoutFramer struct {
	mu sync.Mutex
	w  *bufio.ReadWriter
}

func (f *fakeStdoutFramer) Write(p []byte) (int, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	writeStreamFrame(f.w, 1, p)
	return len(p), f.w.Flush()
}

func isPodPortExec(cfg ExecConfig) bool {
	return len(cfg.Cmd) == 3 && cfg.Cmd[2] == podPortRelayScript
}

// bootPreviewPod starts the Pod's container and installs relay as the fake
// in-Pod relay for DialPodPort execs.
func bootPreviewPod(t *testing.T, relay func(cfg ExecConfig, stdin io.Reader, stdout io.Writer)) (*SandboxManager, *fakeDocker, model.Pod) {
	t.Helper()
	m, f := newTestManager(t, "", nil)
	pod := testPod("preview")
	if _, err := m.EnsurePodRunning(context.Background(), pod); err != nil {
		t.Fatalf("EnsurePodRunning: %v", err)
	}
	f.mu.Lock()
	f.streamHandler = func(cfg ExecConfig, stdin io.Reader, stdout io.Writer) bool {
		if !isPodPortExec(cfg) {
			return false
		}
		relay(cfg, stdin, stdout)
		return true
	}
	f.mu.Unlock()
	return m, f, pod
}

func TestDialPodPortRelaysBothWays(t *testing.T) {
	relayDone := make(chan struct{})
	m, f, pod := bootPreviewPod(t, func(_ ExecConfig, stdin io.Reader, stdout io.Writer) {
		defer close(relayDone)
		_, _ = stdout.Write([]byte{podPortStatusOK})
		buf := make([]byte, 1024)
		for {
			n, err := stdin.Read(buf)
			if n > 0 {
				_, _ = stdout.Write(bytes.ToUpper(buf[:n]))
			}
			if err != nil {
				return
			}
		}
	})

	conn, err := m.DialPodPort(context.Background(), pod, 3000)
	if err != nil {
		t.Fatalf("DialPodPort: %v", err)
	}
	for _, msg := range []string{"hello", "second write"} {
		if _, err := conn.Write([]byte(msg)); err != nil {
			t.Fatalf("write %q: %v", msg, err)
		}
		got := make([]byte, len(msg))
		if _, err := io.ReadFull(conn, got); err != nil {
			t.Fatalf("read reply to %q: %v", msg, err)
		}
		// The relay sees stdin exactly as the daemon received it, so this
		// also fails if the tunnel ever frames its writes: the 8-byte stream
		// header would come back ahead of the payload.
		if string(got) != strings.ToUpper(msg) {
			t.Fatalf("reply = %q, want %q", got, strings.ToUpper(msg))
		}
	}
	if got := conn.RemoteAddr().String(); got != "pod-preview:3000" {
		t.Errorf("RemoteAddr = %q, want pod-preview:3000", got)
	}

	// Closing the tunnel must end the in-Pod relay, or relays would pile up,
	// and subsequent Writes must report net.ErrClosed via execStream.Stdin().
	if err := conn.Close(); err != nil {
		t.Fatalf("close: %v", err)
	}
	if _, err := conn.Write([]byte("after close")); !errors.Is(err, net.ErrClosed) {
		t.Fatalf("write after close err = %v, want net.ErrClosed", err)
	}
	select {
	case <-relayDone:
	case <-time.After(5 * time.Second):
		t.Fatal("relay still running 5s after the tunnel was closed")
	}

	var relayExec *ExecConfig
	for _, cfg := range snapshotExecs(f) {
		if isPodPortExec(cfg) {
			c := cfg
			relayExec = &c
		}
	}
	if relayExec == nil {
		t.Fatal("relay exec not found")
	}
	if relayExec.Tty {
		t.Error("relay exec must use Tty:false")
	}
	if relayExec.User != "1000:1000" {
		t.Errorf("relay exec User = %q, want 1000:1000", relayExec.User)
	}
	if !relayExec.AttachStdin || !relayExec.AttachStdout || !relayExec.AttachStderr {
		t.Errorf("relay exec must attach stdin/stdout/stderr: %+v", relayExec)
	}
	if !containsEnv(relayExec.Env, "RATCHET_PREVIEW_PORT=3000") {
		t.Errorf("relay exec missing RATCHET_PREVIEW_PORT=3000: %v", relayExec.Env)
	}
}

func TestDialPodPortStatusErrors(t *testing.T) {
	for _, tc := range []struct {
		name   string
		status []byte
		want   error
	}{
		{"refused", []byte{podPortStatusRefused}, ErrPodPortRefused},
		{"no relay", []byte{podPortStatusNoRelay}, ErrPodPortNoRelay},
		{"unknown status", []byte{'?'}, nil},
		{"relay exits silently", nil, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			m, _, pod := bootPreviewPod(t, func(_ ExecConfig, _ io.Reader, stdout io.Writer) {
				if tc.status != nil {
					_, _ = stdout.Write(tc.status)
				}
			})
			conn, err := m.DialPodPort(context.Background(), pod, 8080)
			if err == nil {
				_ = conn.Close()
				t.Fatal("DialPodPort succeeded, want an error")
			}
			if tc.want != nil && !errors.Is(err, tc.want) {
				t.Fatalf("err = %v, want %v", err, tc.want)
			}
		})
	}
}

func TestDialPodPortDoesNotWakeASleepingPod(t *testing.T) {
	m, f := newTestManager(t, "", nil)
	_, err := m.DialPodPort(context.Background(), testPod("asleep"), 3000)
	if !errors.Is(err, ErrPodNotRunning) {
		t.Fatalf("err = %v, want ErrPodNotRunning", err)
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if len(f.containers) != 0 {
		t.Fatalf("DialPodPort created %d container(s); it must never boot a Pod", len(f.containers))
	}
}

func TestDialPodPortRejectsLockedPodAndBadPorts(t *testing.T) {
	m, f := newTestManager(t, "", nil)
	// An encrypted Pod with no keyring is locked.
	locked := testPod("locked")
	locked.Encrypted = true
	if _, err := m.DialPodPort(context.Background(), locked, 3000); !errors.Is(err, model.ErrPodLocked) {
		t.Fatalf("locked pod err = %v, want ErrPodLocked", err)
	}
	for _, port := range []int{-1, 0, 65536} {
		if _, err := m.DialPodPort(context.Background(), testPod("ports"), port); err == nil {
			t.Errorf("DialPodPort(port %d) succeeded, want an error", port)
		}
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if len(f.execs) != 0 {
		t.Fatalf("%d exec(s) created for rejected dials, want 0", len(f.execs))
	}
}

// TestPodPortRelayScripts runs the real in-Pod relay programs on this machine
// against local listeners, covering what the fake Docker daemon cannot: the
// status byte, both loopback families, and exit on close.
func TestPodPortRelayScripts(t *testing.T) {
	sh, err := exec.LookPath("sh")
	if err != nil {
		t.Skip("sh not found")
	}
	relays := map[string]func(port int) *exec.Cmd{}
	if _, err := exec.LookPath("socat"); err == nil {
		relays["socat"] = func(port int) *exec.Cmd {
			cmd := exec.Command(sh, "-c", podPortRelayScript)
			cmd.Env = append(cmd.Environ(), "RATCHET_PREVIEW_PORT="+strconv.Itoa(port))
			return cmd
		}
	}
	if py, err := exec.LookPath("python3"); err == nil {
		relays["python3"] = func(port int) *exec.Cmd {
			cmd := exec.Command(py, "-c", podPortRelayPython)
			cmd.Env = append(cmd.Environ(), "RATCHET_PREVIEW_PORT="+strconv.Itoa(port))
			return cmd
		}
	}
	if len(relays) == 0 {
		t.Skip("neither socat nor python3 found")
	}

	// echoServer answers each connection's first line in upper case and then
	// keeps the connection open, like a keep-alive HTTP server.
	echoServer := func(t *testing.T, ln net.Listener) int {
		t.Cleanup(func() { _ = ln.Close() })
		go func() {
			for {
				c, err := ln.Accept()
				if err != nil {
					return
				}
				go func() {
					defer c.Close()
					line, err := bufio.NewReader(c).ReadString('\n')
					if err != nil {
						return
					}
					_, _ = io.WriteString(c, strings.ToUpper(line))
					_, _ = io.Copy(io.Discard, c)
				}()
			}
		}()
		return ln.Addr().(*net.TCPAddr).Port
	}

	// refusing returns a port of addr that nothing listens on and, as the test holds it,
	// nothing else can: a connection to it is refused.
	refusing := func(t *testing.T, family int, addr syscall.Sockaddr) (port int, err error) {
		fd, err := syscall.Socket(family, syscall.SOCK_STREAM, 0)
		if err != nil {
			return 0, err
		}
		syscall.CloseOnExec(fd)
		t.Cleanup(func() { _ = syscall.Close(fd) })
		if err := syscall.Bind(fd, addr); err != nil {
			return 0, err
		}
		name, err := syscall.Getsockname(fd)
		if err != nil {
			return 0, err
		}
		if in4, ok := name.(*syscall.SockaddrInet4); ok {
			return in4.Port, nil
		}
		return name.(*syscall.SockaddrInet6).Port, nil
	}
	// refusing4 is such a port of 127.0.0.1 for which then does not say that it is in use.
	refusing4 := func(t *testing.T, then func(port int) error) (int, error) {
		t.Helper()
		for try := 0; ; try++ {
			port, err := refusing(t, syscall.AF_INET, &syscall.SockaddrInet4{Addr: [4]byte{127, 0, 0, 1}})
			if err != nil {
				t.Fatal(err)
			}
			if err = then(port); !errors.Is(err, syscall.EADDRINUSE) || try == 20 {
				return port, err
			}
		}
	}

	for name, relay := range relays {
		for _, target := range []struct{ family, network, addr string }{
			{"ipv4", "tcp4", "127.0.0.1:%d"},
			{"ipv6", "tcp6", "[::1]:%d"},
		} {
			t.Run(name+"/"+target.family, func(t *testing.T) {
				var ln net.Listener
				listen := func(port int) (err error) {
					ln, err = net.Listen(target.network, fmt.Sprintf(target.addr, port))
					return err
				}
				var err error
				if target.family == "ipv4" {
					err = listen(0)
				} else {
					// The relay asks 127.0.0.1 first, where the port could be another program's.
					_, err = refusing4(t, listen)
				}
				if err != nil {
					t.Skipf("cannot listen on %s: %v", target.network, err)
				}
				port := echoServer(t, ln)
				cmd := relay(port)
				stdin, _ := cmd.StdinPipe()
				stdout, _ := cmd.StdoutPipe()
				if err := cmd.Start(); err != nil {
					t.Fatalf("start relay: %v", err)
				}
				exited := make(chan error, 1)
				t.Cleanup(func() { _ = cmd.Process.Kill() })

				out := bufio.NewReader(stdout)
				status, err := out.ReadByte()
				if err != nil || status != podPortStatusOK {
					t.Fatalf("status = %q, %v; want %q", status, err, podPortStatusOK)
				}
				if _, err := io.WriteString(stdin, "ping\n"); err != nil {
					t.Fatalf("write: %v", err)
				}
				line, err := out.ReadString('\n')
				if err != nil || line != "PING\n" {
					t.Fatalf("reply = %q, %v; want %q", line, err, "PING\n")
				}

				// The far side is still open. Closing our side alone must
				// end the relay.
				_ = stdin.Close()
				go func() { exited <- cmd.Wait() }()
				select {
				case <-exited:
				case <-time.After(5 * time.Second):
					t.Fatal("relay still running 5s after stdin closed")
				}
			})
		}

		t.Run(name+"/refused", func(t *testing.T) {
			port, err := refusing4(t, func(port int) error {
				_, err := refusing(t, syscall.AF_INET6, &syscall.SockaddrInet6{Addr: [16]byte{15: 1}, Port: port})
				return err
			})
			if errors.Is(err, syscall.EADDRINUSE) { // any other: there is no ::1 to connect to
				t.Fatal(err)
			}

			out, err := relay(port).Output()
			if err != nil {
				t.Fatalf("relay: %v", err)
			}
			if string(out) != string([]byte{podPortStatusRefused}) {
				t.Fatalf("output = %q, want %q", out, podPortStatusRefused)
			}
		})
	}
}
