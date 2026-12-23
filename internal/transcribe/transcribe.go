// Package transcribe forwards recorded user voice clips to a server-side
// speech-to-text backend (CohereLabs/cohere-transcribe-2.0) exposing the
// OpenAI-compatible POST /v1/audio/transcriptions endpoint.
package transcribe

import (
	"bytes"
	"context"
	"crypto/tls"
	"encoding/json"
	"fmt"
	"io"
	"mime/multipart"
	"net"
	"net/http"
	"os/exec"
	"strings"
	"sync"
	"time"

	"github.com/EnigmaCurry/ratchet/internal/model"
	"github.com/EnigmaCurry/ratchet/internal/syncbuf"
)

// defaultModel is the Cohere Transcribe 2.0 checkpoint used when no model is
// configured.
const defaultModel = "CohereLabs/cohere-transcribe-2.0"

// Client implements model.Transcriber against an OpenAI-compatible
// /v1/audio/transcriptions backend over HTTP(S) or an SSH TCP forward.
type Client struct {
	baseURL        string
	apiKey         string
	model          string
	language       string
	transcriptMode string

	httpc    *http.Client
	endpoint string
	sshErr   error
}

// NewClient builds a speech-to-text client. baseURL may be an http(s):// URL or
// an ssh://[user@]host[:remotePort][/path] URL that tunnels to the remote
// host's 127.0.0.1:remotePort over SSH (default remotePort 8091, base path
// /v1). httpc may be nil to use a default client.
func NewClient(baseURL, apiKey, modelName, language, transcriptMode string, httpc *http.Client) *Client {
	baseURL = strings.TrimRight(strings.TrimSpace(baseURL), "/")
	apiKey = normalizeBearer(apiKey)
	modelName = strings.TrimSpace(modelName)
	if modelName == "" {
		modelName = defaultModel
	}

	c := &Client{
		baseURL:        baseURL,
		apiKey:         apiKey,
		model:          modelName,
		language:       strings.TrimSpace(language),
		transcriptMode: strings.TrimSpace(transcriptMode),
		httpc:          httpc,
	}
	if c.httpc == nil {
		c.httpc = &http.Client{}
	}

	if strings.HasPrefix(baseURL, "ssh://") {
		target, remotePort, basePath, err := parseSSHURL(baseURL)
		if err != nil {
			c.sshErr = err
			return c
		}
		c.endpoint = "http://ssh-stt" + basePath + "/audio/transcriptions"
		c.httpc = &http.Client{Transport: newSSHTransport(target, remotePort)}
	} else {
		c.endpoint = baseURL + "/audio/transcriptions"
	}
	return c
}

// Enabled reports whether a backend URL has been configured.
func (c *Client) Enabled() bool {
	return strings.TrimSpace(c.baseURL) != ""
}

// Model returns the configured (or default) transcription model id.
func (c *Client) Model() string {
	if c.model == "" {
		return defaultModel
	}
	return c.model
}

// Transcribe uploads audio and returns the recognized text.
func (c *Client) Transcribe(ctx context.Context, req model.TranscribeRequest) (model.TranscribeResponse, error) {
	if c.sshErr != nil {
		return model.TranscribeResponse{}, c.sshErr
	}
	if len(req.Audio) == 0 {
		return model.TranscribeResponse{}, fmt.Errorf("transcribe: empty audio")
	}

	var body bytes.Buffer
	mw := multipart.NewWriter(&body)

	filename := strings.TrimSpace(req.Filename)
	if filename == "" {
		filename = "voice.webm"
	}
	fw, err := mw.CreateFormFile("file", filename)
	if err != nil {
		return model.TranscribeResponse{}, err
	}
	if _, err := fw.Write(req.Audio); err != nil {
		return model.TranscribeResponse{}, err
	}
	_ = mw.WriteField("model", c.Model())
	_ = mw.WriteField("response_format", "json")
	mode := strings.TrimSpace(req.TranscriptMode)
	if mode == "" {
		mode = c.transcriptMode
	}
	if mode == "" {
		mode = "clean"
	}
	_ = mw.WriteField("transcript_mode", mode)
	lang := strings.TrimSpace(req.Language)
	if lang == "" {
		lang = c.language
	}
	if lang != "" {
		_ = mw.WriteField("language", lang)
	}
	if err := mw.Close(); err != nil {
		return model.TranscribeResponse{}, err
	}

	httpReq, err := http.NewRequestWithContext(ctx, http.MethodPost, c.endpoint, &body)
	if err != nil {
		return model.TranscribeResponse{}, err
	}
	httpReq.Header.Set("Content-Type", mw.FormDataContentType())
	if c.apiKey != "" {
		httpReq.Header.Set("Authorization", "Bearer "+c.apiKey)
	}

	start := time.Now()
	resp, err := c.httpc.Do(httpReq)
	if err != nil {
		return model.TranscribeResponse{}, err
	}
	defer resp.Body.Close()

	rawBody, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		snippet := strings.TrimSpace(string(rawBody))
		if len(snippet) > 200 {
			snippet = snippet[:200]
		}
		return model.TranscribeResponse{}, fmt.Errorf("transcribe: upstream %s: %s", resp.Status, snippet)
	}

	text := strings.TrimSpace(string(rawBody))
	langOut := ""
	if !strings.HasPrefix(strings.ToLower(resp.Header.Get("Content-Type")), "text/plain") {
		var parsed struct {
			Text     string `json:"text"`
			Language string `json:"language"`
		}
		if json.Unmarshal(rawBody, &parsed) == nil {
			text = parsed.Text
			langOut = parsed.Language
		}
	}

	return model.TranscribeResponse{
		Text:       text,
		Language:   langOut,
		DurationMs: time.Since(start).Milliseconds(),
		Model:      c.Model(),
	}, nil
}

// normalizeBearer strips a leading "Bearer " (case-insensitive) token prefix.
func normalizeBearer(raw string) string {
	v := strings.TrimSpace(raw)
	if len(v) >= 7 && strings.EqualFold(v[:7], "bearer ") {
		v = strings.TrimSpace(v[7:])
	}
	return v
}

// parseSSHURL parses ssh://[user@]host[:remotePort][/path] into the ssh target,
// the remote forwarded port (default "8091"), and the base path (default
// "/v1").
func parseSSHURL(raw string) (target, remotePort, basePath string, err error) {
	rest := strings.TrimPrefix(raw, "ssh://")
	if rest == raw {
		return "", "", "", fmt.Errorf("transcribe: not an ssh:// URL: %q", raw)
	}

	hostPort := rest
	pathPart := ""
	if i := strings.IndexByte(rest, '/'); i >= 0 {
		hostPort = rest[:i]
		pathPart = rest[i:]
	}

	basePath = "/v1"
	if pathPart != "" && pathPart != "/" {
		basePath = pathPart
		if !strings.HasPrefix(basePath, "/") {
			basePath = "/" + basePath
		}
	}

	target = hostPort
	remotePort = "8091"
	if i := strings.LastIndex(hostPort, ":"); i >= 0 {
		if p := hostPort[i+1:]; p != "" {
			target = hostPort[:i]
			remotePort = p
		}
	}
	if target == "" {
		return "", "", "", fmt.Errorf("transcribe: ssh:// URL missing host")
	}
	return target, remotePort, basePath, nil
}

// newSSHTransport builds an HTTP transport that dials through an `ssh -W`
// TCP forward to the remote host's 127.0.0.1:remotePort.
func newSSHTransport(target, remotePort string) *http.Transport {
	tr := &http.Transport{
		ForceAttemptHTTP2: false,
		TLSNextProto:      map[string]func(string, *tls.Conn) http.RoundTripper{},
	}
	tr.DialContext = sshSTTDialer(target, remotePort)
	return tr
}

// sshSTTDialer returns a DialContext that opens `ssh -W 127.0.0.1:<port>` to
// the remote host. exec.Command (not CommandContext) is used intentionally so
// pooled keep-alive connections survive after request #1's context finishes.
func sshSTTDialer(target, remotePort string) func(ctx context.Context, network, addr string) (net.Conn, error) {
	return func(ctx context.Context, _, _ string) (net.Conn, error) {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		args := []string{"-o", "BatchMode=yes", "-o", "ConnectTimeout=15", "-T", "-W", "127.0.0.1:" + remotePort, target}
		cmd := exec.Command("ssh", args...)
		stdin, err := cmd.StdinPipe()
		if err != nil {
			return nil, err
		}
		stdout, err := cmd.StdoutPipe()
		if err != nil {
			_ = stdin.Close()
			return nil, err
		}
		var stderrBuf syncbuf.Buffer // read by sshConn.Read while the child may still write
		cmd.Stderr = &stderrBuf
		if err := cmd.Start(); err != nil {
			_ = stdin.Close()
			_ = stdout.Close()
			return nil, fmt.Errorf("transcribe: start ssh: %w", err)
		}
		conn := &sshConn{cmd: cmd, stdin: stdin, stdout: stdout, stderr: &stderrBuf}
		if err := ctx.Err(); err != nil {
			_ = conn.Close()
			return nil, err
		}
		return conn, nil
	}
}

// sshConn adapts an `ssh -W` child process's stdin/stdout pipes into a net.Conn.
type sshConn struct {
	cmd       *exec.Cmd
	stdin     io.WriteCloser
	stdout    io.ReadCloser
	stderr    *syncbuf.Buffer
	closeOnce sync.Once
}

func (c *sshConn) Read(p []byte) (int, error) {
	n, err := c.stdout.Read(p)
	if err != nil && n == 0 && c.stderr != nil {
		if se := strings.TrimSpace(c.stderr.String()); se != "" {
			return 0, fmt.Errorf("transcribe ssh: %s (%w)", se, err)
		}
	}
	return n, err
}

func (c *sshConn) Write(p []byte) (int, error) { return c.stdin.Write(p) }

func (c *sshConn) CloseWrite() error { return c.stdin.Close() }

func (c *sshConn) Close() error {
	c.closeOnce.Do(func() {
		_ = c.stdin.Close()
		_ = c.stdout.Close()
		if c.cmd != nil && c.cmd.Process != nil {
			_ = c.cmd.Process.Kill()
			_, _ = c.cmd.Process.Wait()
		}
	})
	return nil
}

func (c *sshConn) LocalAddr() net.Addr  { return sshAddr("ssh") }
func (c *sshConn) RemoteAddr() net.Addr { return sshAddr("ssh-stt") }

func (c *sshConn) SetDeadline(time.Time) error      { return nil }
func (c *sshConn) SetReadDeadline(time.Time) error  { return nil }
func (c *sshConn) SetWriteDeadline(time.Time) error { return nil }

type sshAddr string

func (a sshAddr) Network() string { return string(a) }
func (a sshAddr) String() string  { return string(a) }
