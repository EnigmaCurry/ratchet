package mcpclient

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"runtime"
	"sort"
	"strings"
	"sync"
	"syscall"
	"time"
)

const (
	stdioMaxStderrBytes   = 16 * 1024
	stdioEOFGrace         = 200 * time.Millisecond
	stdioStderrDrainGrace = 500 * time.Millisecond
	stdioTermGrace        = 500 * time.Millisecond
)

// StdioTransport runs an MCP server as a child process in its own process group
// and exchanges newline-delimited JSON-RPC 2.0 frames over stdin/stdout.
type StdioTransport struct {
	cmd      *exec.Cmd
	pgid     int
	stdin    io.WriteCloser
	stdout   *bufio.Reader
	stderr   *boundedBuffer
	waitCh   chan error
	waitDone chan struct{}
	redactor *Redactor
	debugf   func(string, ...any)
	maxBytes int

	writeMu   sync.Mutex
	closeOnce sync.Once
}

// StartStdio launches a stdio MCP server process in its own process group.
func StartStdio(srv ExpandedServer, redactor *Redactor, debugf func(string, ...any)) (*StdioTransport, error) {
	if srv.Command == "" {
		return nil, &UsageConfigError{Msg: fmt.Sprintf("server %q: empty command", srv.Name)}
	}
	if debugf == nil {
		debugf = func(string, ...any) {}
	}

	cmd := exec.Command(srv.Command, srv.Args...)
	if srv.Cwd != "" {
		cmd.Dir = srv.Cwd
	}
	cmd.Env = mergeProcessEnv(os.Environ(), srv.Env)
	configureStdioSysProcAttr(cmd)

	stdin, err := cmd.StdinPipe()
	if err != nil {
		return nil, &TransportError{Msg: fmt.Sprintf("stdio server %q: stdin pipe: %v", srv.Name, err)}
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		_ = stdin.Close()
		return nil, &TransportError{Msg: fmt.Sprintf("stdio server %q: stdout pipe: %v", srv.Name, err)}
	}
	stderrBuf := newBoundedBuffer(stdioMaxStderrBytes)
	cmd.Stderr = stderrBuf

	envKeyList := make([]string, 0, len(srv.Env))
	for k := range srv.Env {
		envKeyList = append(envKeyList, k)
	}
	sort.Strings(envKeyList)
	debugf("stdio start server=%q cmd=%q args=%q env_keys=%v", debugToken(srv.Name, redactor), srv.Command, srv.Args, envKeyList)

	// Start and Wait on one OS-thread-locked goroutine so Linux Pdeathsig
	// stays tied to a live OS thread for the entire lifetime of the child and
	// delivers SIGKILL if ratchet-mcp itself is SIGKILLed.
	waitCh := make(chan error, 1)
	waitDone := make(chan struct{})
	started := make(chan error, 1)
	go func() {
		runtime.LockOSThread()
		defer runtime.UnlockOSThread()
		if err := cmd.Start(); err != nil {
			started <- err
			close(waitDone)
			return
		}
		started <- nil
		waitErr := cmd.Wait()
		close(waitDone)
		waitCh <- waitErr
	}()
	if err := <-started; err != nil {
		_ = stdin.Close()
		msg := fmt.Sprintf("failed to start stdio server %q (%s): %v", srv.Name, srv.Command, err)
		return nil, &TransportError{Msg: redactor.Redact(msg)}
	}

	t := &StdioTransport{
		cmd:      cmd,
		pgid:     cmd.Process.Pid,
		stdin:    stdin,
		stdout:   bufio.NewReaderSize(stdout, 64*1024),
		stderr:   stderrBuf,
		waitCh:   waitCh,
		waitDone: waitDone,
		redactor: redactor,
		debugf:   debugf,
		maxBytes: MaxMessageBytes,
	}
	return t, nil
}

func (t *StdioTransport) SetProtocolVersion(string) {}

// Call sends a JSON-RPC request and reads lines until the matching response arrives.
func (t *StdioTransport) Call(ctx context.Context, id int64, method string, params any) (json.RawMessage, error) {
	req := rpcRequest{
		JSONRPC: "2.0",
		ID:      id,
		Method:  method,
		Params:  params,
	}
	if err := t.sendJSON(ctx, req); err != nil {
		return nil, err
	}
	t.debugf("stdio -> id=%d method=%s", id, method)

	done := make(chan struct{})
	go func() {
		select {
		case <-ctx.Done():
			_ = t.Close()
		case <-done:
		}
	}()
	defer close(done)

	serverRequests := 0
	for {
		line, err := readBoundedLine(t.stdout, t.maxBytes)
		if err != nil {
			if ctx.Err() != nil {
				return nil, &TransportError{Msg: fmt.Sprintf("stdio server timed out or canceled during %s: %v", method, ctx.Err())}
			}
			var oversize *oversizedError
			if errors.As(err, &oversize) {
				_ = t.Close()
				return nil, &TransportError{Msg: fmt.Sprintf("stdio server sent oversized response (>%d bytes)", t.maxBytes)}
			}
			t.waitForStderr()
			tail := t.redactedStderr()
			if tail != "" {
				return nil, &TransportError{
					Msg: frameUntrustedError(
						fmt.Sprintf("stdio server closed stdout during %s (%v); stderr follows", method, err),
						tail,
						t.redactor,
					),
				}
			}
			return nil, &TransportError{Msg: fmt.Sprintf("stdio server closed stdout during %s: %v", method, err)}
		}
		trimmed := bytes.TrimSpace(line)
		if len(trimmed) == 0 {
			continue
		}

		var msg rpcMessage
		if err := json.Unmarshal(trimmed, &msg); err != nil {
			snippet := truncateSnippet(t.redactor.Redact(string(trimmed)), 200)
			return nil, &TransportError{
				Msg: frameUntrustedError(
					fmt.Sprintf("malformed JSON-RPC response from stdio server: %v", err),
					snippet,
					t.redactor,
				),
			}
		}

		// Server-to-client request: reply with Method not found so server does not hang.
		if msg.Method != "" && len(msg.ID) > 0 && !bytes.Equal(bytes.TrimSpace(msg.ID), []byte("null")) {
			serverRequests++
			if serverRequests > MaxServerRequests {
				_ = t.Close()
				return nil, &TransportError{
					Msg: fmt.Sprintf("stdio server exceeded maximum unsolicited server requests (%d)", MaxServerRequests),
				}
			}
			t.debugf("stdio <- server request method=%q (returning -32601)", debugToken(msg.Method, t.redactor))
			_ = t.sendJSON(ctx, map[string]any{
				"jsonrpc": "2.0",
				"id":      msg.ID,
				"error": map[string]any{
					"code":    -32601,
					"message": "method not supported by ratchet-mcp client",
				},
			})
			continue
		}

		// Notification from server: ignore.
		if msg.Method != "" && (len(msg.ID) == 0 || bytes.Equal(bytes.TrimSpace(msg.ID), []byte("null"))) {
			t.debugf("stdio <- notification method=%q", debugToken(msg.Method, t.redactor))
			continue
		}

		if !idMatches(msg.ID, id) {
			t.debugf("stdio <- ignoring response for unexpected id=%q", debugToken(string(msg.ID), t.redactor))
			continue
		}
		if msg.Error != nil {
			return nil, &ToolError{
				Msg: frameUntrustedError("MCP server returned JSON-RPC error", msg.Error.Error(), t.redactor),
			}
		}
		if len(msg.Result) == 0 {
			return nil, &TransportError{Msg: fmt.Sprintf("malformed JSON-RPC response for %s: missing result and error", method)}
		}
		t.debugf("stdio <- id=%d ok (%d bytes)", id, len(msg.Result))
		return msg.Result, nil
	}
}

// Notify sends a JSON-RPC notification without waiting for a response.
func (t *StdioTransport) Notify(ctx context.Context, method string, params any) error {
	t.debugf("stdio -> notify method=%s", method)
	return t.sendJSON(ctx, rpcNotification{
		JSONRPC: "2.0",
		Method:  method,
		Params:  params,
	})
}

func (t *StdioTransport) sendJSON(ctx context.Context, v any) error {
	if err := ctx.Err(); err != nil {
		return &TransportError{Msg: fmt.Sprintf("canceled before send: %v", err)}
	}
	payload, err := json.Marshal(v)
	if err != nil {
		return &TransportError{Msg: fmt.Sprintf("marshal JSON-RPC message: %v", err)}
	}
	payload = append(payload, '\n')
	t.writeMu.Lock()
	defer t.writeMu.Unlock()
	if _, err := t.stdin.Write(payload); err != nil {
		t.waitForStderr()
		tail := t.redactedStderr()
		if tail != "" {
			return &TransportError{
				Msg: frameUntrustedError(
					fmt.Sprintf("write to stdio server failed (%v); stderr follows", err),
					tail,
					t.redactor,
				),
			}
		}
		return &TransportError{Msg: fmt.Sprintf("write to stdio server failed: %v", err)}
	}
	return nil
}

// Close stops the stdio server and kills its entire process group (including
// any grandchildren) so nothing lingers in the Pod container.
func (t *StdioTransport) Close() error {
	t.closeOnce.Do(func() {
		t.writeMu.Lock()
		_ = t.stdin.Close()
		t.writeMu.Unlock()

		// Give well-behaved servers a short moment to exit cleanly on stdin EOF.
		select {
		case <-t.waitCh:
			// Reap any lingering grandchildren in the process group too.
			_ = syscall.Kill(-t.pgid, syscall.SIGKILL)
			return
		case <-time.After(stdioEOFGrace):
		}

		// Graceful SIGTERM to the entire process group.
		_ = syscall.Kill(-t.pgid, syscall.SIGTERM)
		select {
		case <-t.waitCh:
			_ = syscall.Kill(-t.pgid, syscall.SIGKILL)
			return
		case <-time.After(stdioTermGrace):
		}

		// Hard SIGKILL to the entire process group, then reap.
		_ = syscall.Kill(-t.pgid, syscall.SIGKILL)
		select {
		case <-t.waitCh:
		case <-time.After(2 * time.Second):
		}
	})
	return nil
}

func (t *StdioTransport) waitForStderr() {
	if t.waitDone == nil {
		return
	}
	select {
	case <-t.waitDone:
	case <-time.After(stdioStderrDrainGrace):
	}
}

func (t *StdioTransport) redactedStderr() string {
	s := strings.TrimSpace(t.stderr.String())
	if s == "" {
		return ""
	}
	s = t.redactor.Redact(s)
	if len(s) > 1024 {
		s = "..." + s[len(s)-1024:]
	}
	return s
}

func mergeProcessEnv(base []string, overrides map[string]string) []string {
	if len(overrides) == 0 {
		return base
	}
	m := make(map[string]string, len(base)+len(overrides))
	for _, kv := range base {
		if k, v, ok := strings.Cut(kv, "="); ok {
			m[k] = v
		}
	}
	for k, v := range overrides {
		m[k] = v
	}
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	out := make([]string, 0, len(keys))
	for _, k := range keys {
		out = append(out, k+"="+m[k])
	}
	return out
}

type oversizedError struct {
	limit int
}

func (e *oversizedError) Error() string {
	return fmt.Sprintf("line exceeds %d bytes", e.limit)
}

// readBoundedLine reads one newline-delimited line up to maxBytes.
func readBoundedLine(r *bufio.Reader, maxBytes int) ([]byte, error) {
	var buf []byte
	for {
		frag, err := r.ReadSlice('\n')
		if len(buf)+len(frag) > maxBytes {
			return nil, &oversizedError{limit: maxBytes}
		}
		buf = append(buf, frag...)
		if err == nil {
			return buf, nil
		}
		if errors.Is(err, bufio.ErrBufferFull) {
			continue
		}
		if errors.Is(err, io.EOF) && len(buf) > 0 {
			return buf, nil
		}
		return nil, err
	}
}

type boundedBuffer struct {
	mu  sync.Mutex
	max int
	buf []byte
}

func newBoundedBuffer(max int) *boundedBuffer {
	return &boundedBuffer{max: max}
}

func (b *boundedBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	n := len(p)
	if len(p) >= b.max {
		b.buf = append(b.buf[:0], p[len(p)-b.max:]...)
		return n, nil
	}
	if len(b.buf)+len(p) > b.max {
		drop := len(b.buf) + len(p) - b.max
		copy(b.buf, b.buf[drop:])
		b.buf = b.buf[:len(b.buf)-drop]
	}
	b.buf = append(b.buf, p...)
	return n, nil
}

func (b *boundedBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return string(b.buf)
}

func debugToken(s string, redactor *Redactor) string {
	return truncateSnippet(redactor.Redact(s), 120)
}

func truncateSnippet(s string, max int) string {
	if len(s) <= max {
		return s
	}
	return s[:max] + "..."
}
