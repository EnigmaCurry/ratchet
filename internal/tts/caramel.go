package tts

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"math"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/EnigmaCurry/ratchet/internal/model"
	"github.com/EnigmaCurry/ratchet/internal/origin"
	"github.com/EnigmaCurry/ratchet/internal/sshconn"
)

var defaultCaramelVoices = []string{
	"caramel-2-female",
	"caramel-2-male",
}

// DefaultCaramelVoices returns a fresh copy of Caramel-2's fallback voice
// catalog ("caramel-2-female", "caramel-2-male").
func DefaultCaramelVoices() []string {
	out := make([]string, len(defaultCaramelVoices))
	copy(out, defaultCaramelVoices)
	return out
}

// Bool returns a pointer to v for optional boolean configuration fields.
func Bool(v bool) *bool { return &v }

// Int returns a pointer to v for optional integer configuration fields.
func Int(v int) *int { return &v }

// CaramelOptions configures a Caramel-2 streaming TTS client.
type CaramelOptions struct {
	BaseURL string
	APIKey  string
	Tone    string  // default "normal"
	Gain    float64 // 0.05..8.0; <=0 selects default (2.0 when streaming, 1.0 when non-streaming)
	Steps   int     // optional 2..32; <=0 omits field so server default applies
	Stream  *bool   // nil defaults to true
	BestOf  int     // optional 1..4, sent only when Stream is false
	Seed    *int    // optional deterministic seed
}

// CaramelClient implements model.Synthesizer against a Caramel-2 TTS server
// streaming 48 kHz mono 16-bit signed LE PCM.
type CaramelClient struct {
	baseURL string
	apiKey  string
	tone    string
	gain    float64
	steps   int
	stream  bool
	bestOf  int
	seed    *int

	httpc  *http.Client
	root   string
	sshErr error

	mu       sync.Mutex
	voices   []string
	voicesAt time.Time
}

// NewCaramelClient constructs a Caramel-2 TTS client. Both bare origins
// ("http://host:63983") and "/v1"-suffixed URLs ("http://host:63983/v1") are
// normalized so requests hit /v1/voices, /v1/audio/speech, and /health cleanly.
func NewCaramelClient(opts CaramelOptions, httpc *http.Client) *CaramelClient {
	baseURL := sshconn.TrimURL(opts.BaseURL)
	stream := true
	if opts.Stream != nil {
		stream = *opts.Stream
	}
	tone, ok := parseCaramelToneStrict(opts.Tone)
	if !ok {
		tone = "normal"
	}
	gain := normalizeCaramelGain(opts.Gain, stream)
	steps := normalizeCaramelSteps(opts.Steps)
	bestOf := 0
	if !stream && opts.BestOf > 0 {
		bestOf = opts.BestOf
		if bestOf > 4 {
			bestOf = 4
		}
	}
	var seed *int
	if opts.Seed != nil {
		sv := *opts.Seed
		seed = &sv
	}

	c := &CaramelClient{
		baseURL: baseURL,
		apiKey:  normalizeBearer(opts.APIKey),
		tone:    tone,
		gain:    gain,
		steps:   steps,
		stream:  stream,
		bestOf:  bestOf,
		seed:    seed,
		httpc:   httpc,
	}
	if c.httpc == nil {
		c.httpc = &http.Client{}
	}
	c.httpc = origin.KeepSecrets(c.httpc)

	if strings.HasPrefix(baseURL, "ssh://") {
		target, remotePort, basePath, err := parseSSHURLDefaultPort(baseURL, "63983")
		if err != nil {
			c.sshErr = err
			log.Printf("ratchet [ERROR] the configured Caramel address is not used: %v", err)
			return c
		}
		c.root = normalizeCaramelRootURL("http://ssh-tts" + basePath)
		c.httpc = &http.Client{Transport: newSSHTransport(target, remotePort)}
	} else {
		c.root = normalizeCaramelRootURL(baseURL)
	}
	return c
}

func normalizeCaramelRootURL(raw string) string {
	u := strings.TrimRight(strings.TrimSpace(raw), "/")
	if len(u) >= 3 && strings.EqualFold(u[len(u)-3:], "/v1") {
		u = strings.TrimRight(u[:len(u)-3], "/")
	}
	return u
}

// NormalizeCaramelTone validates and lowercases raw against Caramel-2's
// supported emotions ("normal", "thinking", "happy", "excited", "serious",
// "shout"), returning "" when raw is empty or unrecognized.
func NormalizeCaramelTone(raw string) string {
	if t, ok := parseCaramelToneStrict(raw); ok {
		return t
	}
	return ""
}

func parseCaramelToneStrict(raw string) (string, bool) {
	switch t := strings.ToLower(strings.TrimSpace(raw)); t {
	case "normal", "thinking", "happy", "excited", "serious", "shout":
		return t, true
	default:
		return "", false
	}
}

func normalizeCaramelGain(gain float64, stream bool) float64 {
	if gain <= 0 || math.IsNaN(gain) || math.IsInf(gain, 0) {
		if stream {
			return 2.0
		}
		return 1.0
	}
	if gain < 0.05 {
		return 0.05
	}
	if gain > 8.0 {
		return 8.0
	}
	return gain
}

func normalizeCaramelSteps(steps int) int {
	if steps <= 0 {
		return 0
	}
	if steps < 2 {
		return 2
	}
	if steps > 32 {
		return 32
	}
	return steps
}

// Enabled reports whether a Caramel-2 backend URL has been configured.
func (c *CaramelClient) Enabled() bool {
	return c != nil && strings.TrimSpace(c.baseURL) != ""
}

// DefaultVoice returns Caramel-2's default voice ("caramel-2-female").
func (c *CaramelClient) DefaultVoice() string {
	return "caramel-2-female"
}

// SampleRate returns Caramel-2's fixed 48 kHz PCM output sample rate.
func (c *CaramelClient) SampleRate() int {
	return CaramelSampleRate
}

// SampleRateForVoice satisfies model.Synthesizer (48 kHz for all Caramel voices).
func (c *CaramelClient) SampleRateForVoice(_ string) int {
	return CaramelSampleRate
}

// IsCaramelVoice reports whether voice belongs to Caramel-2 by prefix
// ("caramel-", "caramel_", "caramel:") or by bare Caramel voice alias
// ("female", "male").
func IsCaramelVoice(voice string) bool {
	v := strings.TrimSpace(voice)
	if v == "" || strings.EqualFold(v, "default") {
		return false
	}
	low := strings.ToLower(v)
	if low == "female" || low == "male" {
		return true
	}
	return strings.HasPrefix(low, "caramel-") || strings.HasPrefix(low, "caramel_") || strings.HasPrefix(low, "caramel:")
}

// OwnsVoice reports whether voice belongs to Caramel-2 by prefix ("caramel-",
// "caramel_", "caramel:") or by bare Caramel voice alias ("female", "male").
// Because custom voices discovered from GET /v1/voices are normalized with a
// "caramel:" prefix, routing is deterministic on cold boot before ListVoices
// has ever run and can never hijack a colliding Phonon voice (e.g. "Harper").
func (c *CaramelClient) OwnsVoice(voice string) bool {
	if c == nil {
		return false
	}
	return IsCaramelVoice(voice)
}

// Health checks GET /health without sending an Authorization header.
func (c *CaramelClient) Health(ctx context.Context) error {
	if c == nil || !c.Enabled() {
		return fmt.Errorf("tts: caramel not configured")
	}
	if c.sshErr != nil {
		return c.sshErr
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, c.root+"/health", nil)
	if err != nil {
		return err
	}
	resp, err := c.httpc.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		body, _ := io.ReadAll(io.LimitReader(resp.Body, 8<<10))
		return fmt.Errorf("tts: caramel health %s: %s", resp.Status, snippet(body))
	}
	return nil
}

// ListVoices fetches GET /v1/voices (cached 60s, 3s timeout, Bearer auth),
// normalizing short names ("female", "male") to unambiguous "caramel-2-female"
// and "caramel-2-male". Falls back to DefaultCaramelVoices() on error.
func (c *CaramelClient) ListVoices(ctx context.Context) ([]string, error) {
	if c == nil || !c.Enabled() {
		return DefaultCaramelVoices(), nil
	}
	if c.sshErr != nil {
		return DefaultCaramelVoices(), c.sshErr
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
		return DefaultCaramelVoices(), err
	}

	c.mu.Lock()
	c.voices = voices
	c.voicesAt = time.Now()
	c.mu.Unlock()

	out := make([]string, len(voices))
	copy(out, voices)
	return out, nil
}

func (c *CaramelClient) fetchVoices(ctx context.Context) ([]string, error) {
	httpReq, err := http.NewRequestWithContext(ctx, http.MethodGet, c.root+"/v1/voices", nil)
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
		return nil, fmt.Errorf("tts: caramel upstream %s: %s", resp.Status, snippet(body))
	}
	raw, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	return parseCaramelVoicesJSON(raw), nil
}

func parseCaramelVoicesJSON(raw []byte) []string {
	raw = bytes.TrimSpace(raw)
	if len(raw) == 0 {
		return nil
	}
	var items []string
	switch raw[0] {
	case '{':
		var obj struct {
			Voices json.RawMessage `json:"voices"`
			Data   json.RawMessage `json:"data"`
		}
		if json.Unmarshal(raw, &obj) != nil {
			return nil
		}
		items = extractCaramelVoiceItems(obj.Voices)
		if len(items) == 0 {
			items = extractCaramelVoiceItems(obj.Data)
		}
	case '[':
		items = extractCaramelVoiceItems(raw)
	default:
		return nil
	}
	if len(items) == 0 {
		return nil
	}

	seen := make(map[string]bool, len(items))
	out := make([]string, 0, len(items))
	for _, item := range items {
		norm := normalizeCaramelCatalogVoice(item)
		if norm == "" {
			continue
		}
		key := strings.ToLower(norm)
		if seen[key] {
			continue
		}
		seen[key] = true
		out = append(out, norm)
	}
	return out
}

func extractCaramelVoiceItems(raw json.RawMessage) []string {
	raw = bytes.TrimSpace(raw)
	if len(raw) == 0 || raw[0] != '[' {
		return nil
	}
	var elems []json.RawMessage
	if json.Unmarshal(raw, &elems) != nil {
		return nil
	}
	out := make([]string, 0, len(elems))
	for _, elem := range elems {
		elem = bytes.TrimSpace(elem)
		if len(elem) == 0 {
			continue
		}
		var s string
		if json.Unmarshal(elem, &s) == nil {
			if strings.TrimSpace(s) != "" {
				out = append(out, s)
			}
			continue
		}
		var obj struct {
			ID    string `json:"id"`
			Name  string `json:"name"`
			Voice string `json:"voice"`
		}
		if json.Unmarshal(elem, &obj) == nil {
			switch {
			case strings.TrimSpace(obj.ID) != "":
				out = append(out, obj.ID)
			case strings.TrimSpace(obj.Name) != "":
				out = append(out, obj.Name)
			case strings.TrimSpace(obj.Voice) != "":
				out = append(out, obj.Voice)
			}
		}
	}
	return out
}

// normalizeCaramelCatalogVoice maps Caramel's short or aliased voice names into
// unambiguous catalog identifiers so they never collide with Phonon voices:
//   - "female" / "caramel_female" / "caramel:female" -> "caramel-2-female"
//   - "male" / "caramel_male" / "caramel:male"       -> "caramel-2-male"
//   - "caramel-*" / "caramel_*" / "caramel:*"        -> preserved as-is
//   - any other custom voice "<id>"                  -> "caramel:<id>"
func normalizeCaramelCatalogVoice(raw string) string {
	v := strings.TrimSpace(raw)
	if v == "" || strings.EqualFold(v, "default") {
		return ""
	}
	hadColonPrefix := false
	stripped := v
	if len(v) >= 8 && strings.EqualFold(v[:8], "caramel:") {
		hadColonPrefix = true
		stripped = strings.TrimSpace(v[8:])
		if stripped == "" || strings.EqualFold(stripped, "default") {
			return ""
		}
	}
	switch strings.ToLower(stripped) {
	case "female", "caramel-2-female", "caramel_female", "caramel-female", "caramel_2_female":
		return "caramel-2-female"
	case "male", "caramel-2-male", "caramel_male", "caramel-male", "caramel_2_male":
		return "caramel-2-male"
	}
	lowStripped := strings.ToLower(stripped)
	if strings.HasPrefix(lowStripped, "caramel-") || strings.HasPrefix(lowStripped, "caramel_") {
		return stripped
	}
	if hadColonPrefix {
		return "caramel:" + stripped
	}
	return "caramel:" + v
}

// normalizeCaramelSpeechVoice resolves req.Voice into the voice identifier sent
// to Caramel-2's POST /v1/audio/speech endpoint, stripping any "caramel:"
// catalog namespace prefix before sending on the wire.
func normalizeCaramelSpeechVoice(raw string) string {
	v := strings.TrimSpace(raw)
	if v == "" || strings.EqualFold(v, "default") {
		return "caramel-2-female"
	}
	if len(v) >= 8 && strings.EqualFold(v[:8], "caramel:") {
		v = strings.TrimSpace(v[8:])
		if v == "" || strings.EqualFold(v, "default") {
			return "caramel-2-female"
		}
	}
	switch strings.ToLower(v) {
	case "female", "caramel-2-female", "caramel_female", "caramel-female", "caramel_2_female":
		return "caramel-2-female"
	case "male", "caramel-2-male", "caramel_male", "caramel-male", "caramel_2_male":
		return "caramel-2-male"
	default:
		return v
	}
}

type caramelSpeechPayload struct {
	Input          string  `json:"input"`
	Voice          string  `json:"voice"`
	Tone           string  `json:"tone"`
	ResponseFormat string  `json:"response_format"`
	Stream         bool    `json:"stream"`
	Gain           float64 `json:"gain"`
	Seed           *int    `json:"seed,omitempty"`
	Steps          int     `json:"steps,omitempty"`
	BestOf         int     `json:"best_of,omitempty"`
}

// StreamSpeech synthesizes req.Text via Caramel-2 POST /v1/audio/speech and
// streams raw 48 kHz S16LE mono PCM directly into dst, flushing on every chunk.
// Transient transport and 429/502/503/504 errors are retried only before any
// bytes are written; 400/401/403/500 and mid-stream failures are never retried.
func (c *CaramelClient) StreamSpeech(ctx context.Context, req model.SpeechRequest, dst io.Writer) error {
	if c == nil || !c.Enabled() {
		return fmt.Errorf("tts: not configured")
	}
	if c.sshErr != nil {
		return c.sshErr
	}

	text := truncateCaramelText(req.Text)
	if text == "" {
		return fmt.Errorf("tts: empty text")
	}
	voice := normalizeCaramelSpeechVoice(req.Voice)
	tone := c.tone
	if t, ok := parseCaramelToneStrict(req.Tone); ok {
		tone = t
	}
	format := strings.ToLower(strings.TrimSpace(req.Format))
	if format == "" {
		format = "pcm"
	}

	payload := caramelSpeechPayload{
		Input:          text,
		Voice:          voice,
		Tone:           tone,
		ResponseFormat: format,
		Stream:         c.stream,
		Gain:           c.gain,
		Seed:           c.seed,
		Steps:          c.steps,
	}
	if !c.stream && c.bestOf > 0 {
		payload.BestOf = c.bestOf
	}
	body, err := json.Marshal(payload)
	if err != nil {
		return err
	}

	backoff := []time.Duration{200 * time.Millisecond, 400 * time.Millisecond, 800 * time.Millisecond}
	var resp *http.Response
	for attempt := 0; ; attempt++ {
		httpReq, err := http.NewRequestWithContext(ctx, http.MethodPost, c.root+"/v1/audio/speech", bytes.NewReader(body))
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
		if isRetryableCaramelStatus(resp.StatusCode) && attempt < len(backoff) {
			_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 8<<10))
			_ = resp.Body.Close()
			select {
			case <-time.After(backoff[attempt]):
				continue
			case <-ctx.Done():
				return ctx.Err()
			}
		}
		break
	}
	defer resp.Body.Close()

	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		b, _ := io.ReadAll(io.LimitReader(resp.Body, 8<<10))
		return fmt.Errorf("tts: caramel upstream %s: %s", resp.Status, snippet(b))
	}

	if srw, ok := dst.(sampleRateSetter); ok {
		srw.SetSampleRate(CaramelSampleRate)
	}

	buf := make([]byte, 4096)
	var totalBytes int64
	var firstByte [1]byte
	haveFirstByte := false
	for {
		n, rerr := resp.Body.Read(buf)
		if n > 0 {
			totalBytes += int64(n)
			if totalBytes == 1 {
				// Hold a 1-byte initial read until at least one complete 16-bit
				// S16LE sample (>= 2 bytes) arrives so lazyPCMResponseWriter
				// never commits HTTP 200 on an empty/truncated <2-byte stream.
				firstByte[0] = buf[0]
				haveFirstByte = true
			} else {
				if haveFirstByte {
					haveFirstByte = false
					if _, werr := dst.Write(firstByte[:]); werr != nil {
						return werr
					}
				}
				if _, werr := dst.Write(buf[:n]); werr != nil {
					return werr
				}
				if f, ok := dst.(interface{ Flush() }); ok {
					f.Flush()
				}
			}
		}
		if rerr == io.EOF {
			if totalBytes < 2 {
				return fmt.Errorf("tts: caramel upstream returned empty audio stream (%d bytes)", totalBytes)
			}
			return nil
		}
		if rerr != nil {
			return rerr
		}
	}
}

func isRetryableCaramelStatus(code int) bool {
	switch code {
	case http.StatusTooManyRequests, http.StatusBadGateway, http.StatusServiceUnavailable, http.StatusGatewayTimeout:
		return true
	default:
		return false
	}
}

// truncateCaramelText trims text and caps it to <= 20,000 runes (Caramel-2's
// input limit), breaking cleanly at the nearest sentence boundary and stripping
// any mid-tag partial pause fragment. Returns "" if only pause markers remain.
func truncateCaramelText(text string) string {
	raw := strings.TrimSpace(text)
	out := truncateTextAtSentence(raw, 20000)
	if len([]rune(raw)) > 20000 {
		out = StripTrailingPartialPauseMarker(out)
	}
	if strings.TrimSpace(StripPauseMarkers(out)) == "" {
		return ""
	}
	return out
}
