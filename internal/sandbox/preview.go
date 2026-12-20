package sandbox

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/EnigmaCurry/ratchet/internal/model"
)

// Errors returned by DialPodPort. The preview proxy maps each to its own page.
var (
	// ErrPodNotRunning means the Pod's container is asleep or reaped. Preview
	// never wakes a Pod: a stopped Pod has no server to show.
	ErrPodNotRunning = errors.New("sandbox: pod is not running")
	// ErrPodPortRefused means nothing accepted a connection on the port, on
	// either 127.0.0.1 or ::1.
	ErrPodPortRefused = errors.New("sandbox: nothing is listening on that pod port")
	// ErrPodPortNoRelay means the sandbox image has neither socat nor python3,
	// so there is nothing to carry the connection.
	ErrPodPortNoRelay = errors.New("sandbox: sandbox image has neither socat nor python3 (rebuild ratchet-sandbox:latest)")
)

// podPortDialTimeout bounds how long DialPodPort waits for the in-Pod relay to
// report whether it connected.
const podPortDialTimeout = 15 * time.Second

// Status bytes the in-Pod relay writes to stdout before any payload, so the
// caller can tell "connected" from "refused" without parsing stderr.
const (
	podPortStatusOK      = 'K'
	podPortStatusRefused = 'R'
	podPortStatusNoRelay = 'N'
)

// podPortRelayScript runs inside the Pod (sh -c) and bridges the exec's
// stdin/stdout to a loopback TCP port. It writes exactly one status byte, then
// (on 'K') relays bytes both ways until either side closes.
//
// Both loopback families are tried because many dev servers listen on
// "localhost", which is ::1 only on current Node. socat cannot report a
// refused connection in-band, so each address is probed with a throwaway
// connection first; python3 is the fallback for images without socat and
// needs no probe.
const podPortRelayScript = `p="$RATCHET_PREVIEW_PORT"
if command -v socat >/dev/null 2>&1; then
  for a in 127.0.0.1 '[::1]'; do
    if socat -u /dev/null "TCP:$a:$p,connect-timeout=5" 2>/dev/null; then
      printf K
      exec socat STDIO "TCP:$a:$p,connect-timeout=5"
    fi
  done
  printf R
  exit 0
fi
if command -v python3 >/dev/null 2>&1; then
  exec python3 -c "$RATCHET_PREVIEW_RELAY"
fi
printf N
`

// podPortRelayPython is the socat-free relay. It exits as soon as either
// direction ends: the HTTP proxy never half-closes a connection, and a relay
// that waited for the far side could outlive its tunnel forever.
const podPortRelayPython = `import os, socket, threading
p = int(os.environ["RATCHET_PREVIEW_PORT"])
s = None
for fam, addr in ((socket.AF_INET, "127.0.0.1"), (socket.AF_INET6, "::1")):
    try:
        c = socket.socket(fam, socket.SOCK_STREAM)
        c.settimeout(5)
        c.connect((addr, p))
        c.settimeout(None)
        s = c
        break
    except OSError:
        pass
if s is None:
    os.write(1, b"R")
    os._exit(0)
os.write(1, b"K")
def up():
    try:
        while True:
            d = os.read(0, 65536)
            if not d:
                break
            s.sendall(d)
    except OSError:
        pass
    os._exit(0)
threading.Thread(target=up, daemon=True).start()
try:
    while True:
        d = s.recv(65536)
        if not d:
            break
        v = memoryview(d)
        while v:
            v = v[os.write(1, v):]
except OSError:
    pass
os._exit(0)
`

// DialPodPort opens a byte stream to 127.0.0.1:port (or [::1]:port) inside the
// Pod's running container, carried over a non-TTY docker exec the way
// ServePodSSH carries sshd. It needs no route to the Pod's network, works with
// a remote Docker host, reaches servers bound to loopback, and can only ever
// reach the Pod's own loopback.
//
// It does not wake a sleeping Pod (ErrPodNotRunning), does not unlock or
// extend the auto-lock window of an encrypted one (model.ErrPodLocked), and
// reports a closed port as ErrPodPortRefused.
func (m *SandboxManager) DialPodPort(ctx context.Context, pod model.Pod, port int) (net.Conn, error) {
	if port < 1 || port > 65535 {
		return nil, fmt.Errorf("sandbox: invalid pod port %d", port)
	}
	if pod.Encrypted {
		if locked, _ := m.podLockState(pod); locked {
			return nil, model.ErrPodLocked
		}
	}
	containerID, err := m.resolveRunningContainerID(ctx, pod)
	if err != nil {
		return nil, err
	}
	if containerID == "" {
		return nil, ErrPodNotRunning
	}
	return m.dialContainerPort(ctx, containerID, podKey(pod), port)
}

// dialContainerPort starts the relay exec in containerID and waits for it to
// report whether it connected to the port.
func (m *SandboxManager) dialContainerPort(ctx context.Context, containerID, name string, port int) (net.Conn, error) {
	execID, err := m.docker.CreateExec(ctx, containerID, ExecConfig{
		AttachStdin:  true,
		AttachStdout: true,
		AttachStderr: true,
		Tty:          false,
		User:         sandboxUserSpec,
		Env: []string{
			"RATCHET_PREVIEW_PORT=" + strconv.Itoa(port),
			"RATCHET_PREVIEW_RELAY=" + podPortRelayPython,
		},
		Cmd: []string{"sh", "-c", podPortRelayScript},
	})
	if err != nil {
		if errors.Is(err, ErrNotFound) {
			return nil, ErrPodNotRunning
		}
		return nil, fmt.Errorf("sandbox: create pod port exec: %w", err)
	}

	stderr := &tailBuffer{max: 512}
	stream, err := m.docker.startExecInteractive(ctx, execID, stderr.write)
	if err != nil {
		return nil, fmt.Errorf("sandbox: start pod port exec: %w", err)
	}

	status, err := readPodPortStatus(ctx, stream)
	if err != nil {
		_ = stream.Close()
		if msg := stderr.String(); msg != "" {
			return nil, fmt.Errorf("sandbox: pod port relay: %w (%s)", err, msg)
		}
		return nil, fmt.Errorf("sandbox: pod port relay: %w", err)
	}
	switch status {
	case podPortStatusOK:
		return &podPortConn{stream: stream, podKey: name, port: port}, nil
	case podPortStatusRefused:
		_ = stream.Close()
		return nil, ErrPodPortRefused
	case podPortStatusNoRelay:
		_ = stream.Close()
		return nil, ErrPodPortNoRelay
	default:
		_ = stream.Close()
		return nil, fmt.Errorf("sandbox: pod port relay sent unexpected status %q", status)
	}
}

// readPodPortStatus reads the relay's single status byte, giving up when ctx
// ends or podPortDialTimeout passes. On timeout the caller closes the stream,
// which unblocks the reader goroutine.
func readPodPortStatus(ctx context.Context, stream *execStream) (byte, error) {
	type result struct {
		b   byte
		err error
	}
	done := make(chan result, 1)
	go func() {
		var b [1]byte
		_, err := io.ReadFull(stream.Stdout(), b[:])
		done <- result{b[0], err}
	}()
	timer := time.NewTimer(podPortDialTimeout)
	defer timer.Stop()
	select {
	case r := <-done:
		if r.err != nil {
			return 0, fmt.Errorf("relay exited before reporting a status: %w", r.err)
		}
		return r.b, nil
	case <-ctx.Done():
		return 0, ctx.Err()
	case <-timer.C:
		return 0, errors.New("timed out waiting for the relay to connect")
	}
}

// podPortConn adapts an exec stream to net.Conn for http.Transport.
type podPortConn struct {
	stream *execStream
	podKey string
	port   int
}

func (c *podPortConn) Read(p []byte) (int, error) { return c.stream.Stdout().Read(p) }
func (c *podPortConn) Close() error               { return c.stream.Close() }

// Write sends p to the relay's stdin as raw bytes through execStream.Stdin(),
// which serializes concurrent writes and honors half-close/Close state. Docker
// and Podman only frame daemon-to-client stdout/stderr on attached non-TTY exec
// streams and pass client-to-daemon bytes to the process unchanged.
func (c *podPortConn) Write(p []byte) (int, error) { return c.stream.Stdin().Write(p) }

func (c *podPortConn) LocalAddr() net.Addr { return podPortAddr("ratchet") }
func (c *podPortConn) RemoteAddr() net.Addr {
	return podPortAddr(c.podKey + ":" + strconv.Itoa(c.port))
}

// Deadlines are not supported: reads come from an in-process pipe fed by the
// exec demultiplexer, which has no deadline to set. http.Transport and
// httputil.ReverseProxy enforce their timeouts with timers and Close, not
// connection deadlines, so the tunnel does not need them.
func (c *podPortConn) SetDeadline(time.Time) error      { return nil }
func (c *podPortConn) SetReadDeadline(time.Time) error  { return nil }
func (c *podPortConn) SetWriteDeadline(time.Time) error { return nil }

type podPortAddr string

func (a podPortAddr) Network() string { return "pod-exec" }
func (a podPortAddr) String() string  { return string(a) }

// tailBuffer keeps the last max bytes written to it (the relay's stderr,
// bootstrap's output), for error messages.
type tailBuffer struct {
	mu  sync.Mutex
	max int
	buf []byte
}

func (t *tailBuffer) write(p []byte) {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.buf = append(t.buf, p...)
	if len(t.buf) > t.max {
		t.buf = t.buf[len(t.buf)-t.max:]
	}
}

// Write is write as an io.Writer (bootstrap's output).
func (t *tailBuffer) Write(p []byte) (int, error) {
	t.write(p)
	return len(p), nil
}

func (t *tailBuffer) String() string {
	t.mu.Lock()
	defer t.mu.Unlock()
	return strings.TrimSpace(string(t.buf))
}

// PodHelperMarker is the last argument of every helper Ratchet runs inside a
// Pod with StartPodHelper. A helper is Ratchet's own plumbing: it does not
// count as the Pod doing work, so it never keeps an idle Pod awake, and it is
// left out of the Pod's process list.
const PodHelperMarker = "ratchet-pod-helper"

// podHelperLoader runs the Python program held in RATCHET_POD_HELPER. The
// program travels in the environment so that the process's command line stays
// short enough to recognise (see isSystemAnchorProc).
const podHelperLoader = `import os;exec(os.environ["RATCHET_POD_HELPER"])`

// StartPodHelper runs a Python program inside the Pod's running container, as
// the sandbox user, and returns its stdin and stdout as one stream. Closing
// the stream ends the program's input; the program is expected to exit then.
// It never boots a container: a sleeping Pod returns ErrPodNotRunning, a
// locked one model.ErrPodLocked. onStderr, if set, receives what the program
// writes to stderr.
func (m *SandboxManager) StartPodHelper(ctx context.Context, pod model.Pod, program string, env []string, onStderr func([]byte)) (io.ReadWriteCloser, error) {
	if pod.Encrypted {
		if locked, _ := m.podLockState(pod); locked {
			return nil, model.ErrPodLocked
		}
	}
	containerID, err := m.resolveRunningContainerID(ctx, pod)
	if err != nil {
		return nil, err
	}
	if containerID == "" {
		return nil, ErrPodNotRunning
	}
	execID, err := m.docker.CreateExec(ctx, containerID, ExecConfig{
		AttachStdin:  true,
		AttachStdout: true,
		AttachStderr: true,
		User:         sandboxUserSpec,
		Env:          append([]string{"RATCHET_POD_HELPER=" + program}, env...),
		Cmd:          []string{"python3", "-c", podHelperLoader, PodHelperMarker},
	})
	if err != nil {
		if errors.Is(err, ErrNotFound) {
			return nil, ErrPodNotRunning
		}
		return nil, fmt.Errorf("sandbox: create pod helper exec: %w", err)
	}
	if onStderr == nil {
		onStderr = func([]byte) {}
	}
	stream, err := m.docker.startExecInteractive(ctx, execID, onStderr)
	if err != nil {
		return nil, fmt.Errorf("sandbox: start pod helper exec: %w", err)
	}
	return podHelperStream{stream}, nil
}

type podHelperStream struct{ es *execStream }

func (s podHelperStream) Read(p []byte) (int, error)  { return s.es.Stdout().Read(p) }
func (s podHelperStream) Write(p []byte) (int, error) { return s.es.Stdin().Write(p) }
func (s podHelperStream) Close() error                { return s.es.Close() }
