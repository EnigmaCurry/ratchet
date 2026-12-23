// Package tts forwards server-side text-to-speech requests to Gradium Phonon
// (24 kHz PCM) and/or Caramel-2 (48 kHz PCM) streaming backends.
package tts

import (
	"bytes"
	"context"
	"crypto/tls"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"os/exec"
	"regexp"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/EnigmaCurry/ratchet/internal/model"
	"github.com/EnigmaCurry/ratchet/internal/syncbuf"
)

// catalogVoices is Phonon's built-in English voice catalog. It is ordered with
// "default" first, matching what the Web UI exposes in its voice picker.
var catalogVoices = []string{
	"default", "Harper", "Trevor", "Miles", "Zoey", "Juniper", "Everly", "Hadley",
	"Delia", "Easton", "Micah", "Russell", "Preston", "Maeve", "Freya", "Pippa",
	"Elodie-Rose", "Imogen", "Lottie", "Bryony", "Alfie", "Hugh", "Edwin", "Spencer",
	"Toby", "Teddy",
}

// voiceCacheTTL is how long a successful upstream voice list is cached in memory.
const voiceCacheTTL = 60 * time.Second

const (
	// PhononSampleRate is Gradium Phonon's PCM output sample rate (Hz).
	PhononSampleRate = 24000
	// CaramelSampleRate is Caramel-2's PCM output sample rate (Hz).
	CaramelSampleRate = 48000
)

// sampleRateSetter is implemented by response writers (such as
// server.lazyPCMResponseWriter) that commit X-TTS-Sample-Rate and Content-Type
// lazily upon the first audio byte written.
type sampleRateSetter interface {
	SetSampleRate(rate int)
}

// DefaultCatalogVoices returns a fresh copy of Phonon's built-in English voice
// catalog ("default" first).
func DefaultCatalogVoices() []string {
	out := make([]string, len(catalogVoices))
	copy(out, catalogVoices)
	return out
}

// Client implements model.Synthesizer against an OpenAI-compatible
// /v1/audio/speech backend over HTTP(S) or an SSH TCP forward.
type Client struct {
	baseURL      string
	apiKey       string
	defaultVoice string

	httpc  *http.Client
	base   string
	sshErr error

	mu       sync.Mutex
	voices   []string
	voicesAt time.Time
}

// NewClient builds a text-to-speech client. baseURL may be an http(s):// URL or
// an ssh://[user@]host[:remotePort][/path] URL that tunnels to the remote
// host's 127.0.0.1:remotePort over SSH (default remotePort 8892, base path
// /v1). httpc may be nil to use a default client.
func NewClient(baseURL, apiKey, defaultVoice string, httpc *http.Client) *Client {
	baseURL = strings.TrimRight(strings.TrimSpace(baseURL), "/")
	apiKey = normalizeBearer(apiKey)
	c := &Client{
		baseURL:      baseURL,
		apiKey:       apiKey,
		defaultVoice: strings.TrimSpace(defaultVoice),
		httpc:        httpc,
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
		c.base = "http://ssh-tts" + basePath
		c.httpc = &http.Client{Transport: newSSHTransport(target, remotePort)}
	} else {
		c.base = baseURL
	}
	return c
}

// Enabled reports whether a backend URL has been configured.
func (c *Client) Enabled() bool {
	return c != nil && strings.TrimSpace(c.baseURL) != ""
}

// DefaultVoice returns the configured default voice, or "default".
func (c *Client) DefaultVoice() string {
	if c == nil {
		return "default"
	}
	v := strings.TrimSpace(c.defaultVoice)
	if v == "" {
		return "default"
	}
	return v
}

// SampleRate returns Phonon's fixed 24 kHz sample rate.
func (c *Client) SampleRate() int { return PhononSampleRate }

// SampleRateForVoice satisfies model.Synthesizer (24 kHz for all Phonon voices).
func (c *Client) SampleRateForVoice(_ string) int { return PhononSampleRate }

// ListVoices returns the upstream voice list (cached 60s), or the built-in
// catalog when disabled or when the upstream is unavailable (e.g. Phonon is
// still downloading its 65 MB checkpoint on first boot).
func (c *Client) ListVoices(ctx context.Context) ([]string, error) {
	if c == nil || !c.Enabled() {
		return DefaultCatalogVoices(), nil
	}
	if c.sshErr != nil {
		return DefaultCatalogVoices(), c.sshErr
	}

	c.mu.Lock()
	if time.Since(c.voicesAt) < voiceCacheTTL && len(c.voices) > 0 {
		out := make([]string, len(c.voices))
		copy(out, c.voices)
		c.mu.Unlock()
		return out, nil
	}
	c.mu.Unlock()

	childCtx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	voices, err := c.fetchVoices(childCtx)
	if err != nil || len(voices) == 0 {
		return DefaultCatalogVoices(), err
	}

	c.mu.Lock()
	c.voices = voices
	c.voicesAt = time.Now()
	c.mu.Unlock()
	out := make([]string, len(voices))
	copy(out, voices)
	return out, nil
}

func (c *Client) fetchVoices(ctx context.Context) ([]string, error) {
	httpReq, err := http.NewRequestWithContext(ctx, http.MethodGet, c.base+"/audio/voices", nil)
	if err != nil {
		return nil, err
	}
	if c.apiKey != "" {
		httpReq.Header.Set("Authorization", "Bearer "+c.apiKey)
	}
	resp, err := c.httpc.Do(httpReq)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		body, _ := io.ReadAll(io.LimitReader(resp.Body, 8<<10))
		return nil, fmt.Errorf("tts: upstream %s: %s", resp.Status, snippet(body))
	}
	raw, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	return parseVoicesJSON(raw), nil
}

// parseVoicesJSON tolerates {"voices":[...]}, {"data":[{"id":"..."}]}, or a
// bare ["..."] array, then normalizes the result.
func parseVoicesJSON(raw []byte) []string {
	raw = bytes.TrimSpace(raw)
	if len(raw) == 0 {
		return nil
	}
	var obj struct {
		Voices []string `json:"voices"`
		Data   []struct {
			ID string `json:"id"`
		} `json:"data"`
	}
	if json.Unmarshal(raw, &obj) == nil {
		if len(obj.Voices) > 0 {
			return normalizeVoices(obj.Voices)
		}
		if len(obj.Data) > 0 {
			out := make([]string, 0, len(obj.Data))
			for _, d := range obj.Data {
				out = append(out, d.ID)
			}
			return normalizeVoices(out)
		}
	}
	var arr []string
	if json.Unmarshal(raw, &arr) == nil {
		return normalizeVoices(arr)
	}
	return nil
}

// normalizeVoices ensures "default" is element 0 and deduplicates
// case-insensitively, preserving the first-seen casing.
func normalizeVoices(in []string) []string {
	seen := map[string]bool{"default": true}
	out := []string{"default"}
	for _, v := range in {
		v = strings.TrimSpace(v)
		if v == "" {
			continue
		}
		key := strings.ToLower(v)
		if seen[key] {
			continue
		}
		seen[key] = true
		out = append(out, v)
	}
	return out
}

var (
	rePauseBeforePunct     = regexp.MustCompile(`(?i)(?:\s*<p:\d+>)+[ \t]*([,.;:!?])`)
	rePauseMarker          = regexp.MustCompile(`(?i)\s*(?:<p:\d+>\s*)+`)
	reTrailingPartialPause = regexp.MustCompile(`(?i)<(?:p(?::\d*)?)?$`)
)

// StripPauseMarkers removes Caramel-2 inline pause hints (such as <p:200>,
// <p:500>, <p:900>) and collapses resulting whitespace so non-Caramel backends
// (such as Gradium Phonon) never read pause markers aloud.
func StripPauseMarkers(text string) string {
	if !strings.Contains(text, "<") {
		return text
	}
	s := rePauseBeforePunct.ReplaceAllString(text, "$1")
	s = rePauseMarker.ReplaceAllString(s, " ")
	return strings.TrimSpace(s)
}

// StripTrailingPartialPauseMarker trims a cut trailing "<", "<p", "<p:", or
// "<p:<digits>" fragment produced when a rune cap slices mid-pause-marker.
func StripTrailingPartialPauseMarker(text string) string {
	return strings.TrimSpace(reTrailingPartialPause.ReplaceAllString(text, ""))
}

// StreamSpeech synthesizes req.Text into dst as raw audio, flushing after each
// chunk so streaming clients receive audio live.
func (c *Client) StreamSpeech(ctx context.Context, req model.SpeechRequest, dst io.Writer) error {
	if c == nil || !c.Enabled() {
		return fmt.Errorf("tts: not configured")
	}
	if c.sshErr != nil {
		return c.sshErr
	}

	text := truncateSpeechText(StripPauseMarkers(req.Text))
	if text == "" {
		return fmt.Errorf("tts: empty text")
	}
	voice := strings.TrimSpace(req.Voice)
	if voice == "" {
		voice = c.DefaultVoice()
	}
	format := strings.TrimSpace(req.Format)
	if format == "" {
		format = "pcm"
	}

	body, err := json.Marshal(map[string]string{
		"model":           "tts-1",
		"input":           text,
		"voice":           voice,
		"response_format": format,
	})
	if err != nil {
		return err
	}

	backoff := []time.Duration{250 * time.Millisecond, 500 * time.Millisecond, time.Second, 1500 * time.Millisecond}
	var resp *http.Response
	for attempt := 0; ; attempt++ {
		httpReq, err := http.NewRequestWithContext(ctx, http.MethodPost, c.base+"/audio/speech", bytes.NewReader(body))
		if err != nil {
			return err
		}
		httpReq.Header.Set("Content-Type", "application/json")
		if c.apiKey != "" {
			httpReq.Header.Set("Authorization", "Bearer "+c.apiKey)
		}
		resp, err = c.httpc.Do(httpReq)
		if err != nil {
			if ctx.Err() != nil {
				return ctx.Err()
			}
			if attempt < len(backoff) && isTransientTTSErr(err) {
				select {
				case <-time.After(backoff[attempt]):
					continue
				case <-ctx.Done():
					return ctx.Err()
				}
			}
			return err
		}
		if resp.StatusCode == http.StatusTooManyRequests && attempt < len(backoff) {
			_ = resp.Body.Close()
			select {
			case <-time.After(backoff[attempt]):
			case <-ctx.Done():
				return ctx.Err()
			}
			continue
		}
		break
	}
	defer resp.Body.Close()

	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		b, _ := io.ReadAll(io.LimitReader(resp.Body, 8<<10))
		return fmt.Errorf("tts: upstream %s: %s", resp.Status, snippet(b))
	}

	if srw, ok := dst.(sampleRateSetter); ok {
		srw.SetSampleRate(PhononSampleRate)
	}

	buf := make([]byte, 4096)
	for {
		n, rerr := resp.Body.Read(buf)
		if n > 0 {
			if _, werr := dst.Write(buf[:n]); werr != nil {
				return werr
			}
			if f, ok := dst.(interface{ Flush() }); ok {
				f.Flush()
			}
		}
		if rerr == io.EOF {
			return nil
		}
		if rerr != nil {
			return rerr
		}
	}
}

// truncateSpeechText trims req.Text and caps it to <= 4000 runes (Phonon's
// limit is 4096 chars), breaking cleanly at the nearest sentence boundary.
func truncateSpeechText(text string) string {
	return truncateTextAtSentence(text, 4000)
}

func truncateTextAtSentence(text string, maxRunes int) string {
	text = strings.TrimSpace(text)
	if maxRunes <= 0 || utf8.RuneCountInString(text) <= maxRunes {
		return text
	}
	runes := []rune(text)
	cut := maxRunes
	for i := cut - 1; i >= 0 && i >= cut-200; i-- {
		if runes[i] != '.' && runes[i] != '!' && runes[i] != '?' {
			continue
		}
		if i+1 < len(runes) && runes[i+1] != ' ' && runes[i+1] != '\n' && runes[i+1] != '\t' {
			continue
		}
		cut = i + 1
		break
	}
	return strings.TrimSpace(string(runes[:cut]))
}

// isTransientTTSErr reports whether a transport error looks like a Phonon
// sidecar still binding its listen socket during cold container startup.
func isTransientTTSErr(err error) bool {
	if err == nil {
		return false
	}
	low := strings.ToLower(err.Error())
	return strings.Contains(low, "connection refused") || strings.Contains(low, "connection reset") || strings.Contains(low, "eof")
}

// snippet trims an upstream error body to a concise, single-line message.
func snippet(b []byte) string {
	s := strings.TrimSpace(string(b))
	s = strings.Join(strings.Fields(s), " ")
	if len(s) > 200 {
		s = s[:200]
	}
	return s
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
// the remote forwarded port (default "8892"), and the base path (default
// "/v1").
func parseSSHURL(raw string) (target, remotePort, basePath string, err error) {
	return parseSSHURLDefaultPort(raw, "8892")
}

func parseSSHURLDefaultPort(raw, defaultPort string) (target, remotePort, basePath string, err error) {
	rest := strings.TrimPrefix(raw, "ssh://")
	if rest == raw {
		return "", "", "", fmt.Errorf("tts: not an ssh:// URL: %q", raw)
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
	remotePort = defaultPort
	if i := strings.LastIndex(hostPort, ":"); i >= 0 {
		if p := hostPort[i+1:]; p != "" {
			target = hostPort[:i]
			remotePort = p
		}
	}
	if target == "" {
		return "", "", "", fmt.Errorf("tts: ssh:// URL missing host")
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
	tr.DialContext = sshTTSDialer(target, remotePort)
	return tr
}

// sshTTSDialer returns a DialContext that opens `ssh -W 127.0.0.1:<port>` to
// the remote host. exec.Command (not CommandContext) is used intentionally so
// pooled keep-alive connections survive after request #1's context finishes.
func sshTTSDialer(target, remotePort string) func(ctx context.Context, network, addr string) (net.Conn, error) {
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
			return nil, fmt.Errorf("tts: start ssh: %w", err)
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
			return 0, fmt.Errorf("tts ssh: %s (%w)", se, err)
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
func (c *sshConn) RemoteAddr() net.Addr { return sshAddr("ssh-tts") }

func (c *sshConn) SetDeadline(time.Time) error      { return nil }
func (c *sshConn) SetReadDeadline(time.Time) error  { return nil }
func (c *sshConn) SetWriteDeadline(time.Time) error { return nil }

type sshAddr string

func (a sshAddr) Network() string { return string(a) }
func (a sshAddr) String() string  { return string(a) }
