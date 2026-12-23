// Package imagegen implements an OpenAI-compatible image generation and
// image-edit client (POST /v1/images/generations and /v1/images/edits) over
// HTTP(S) or an SSH TCP forward.
package imagegen

import (
	"bytes"
	"context"
	"crypto/tls"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime/multipart"
	"net"
	"net/http"
	"net/textproto"
	"os/exec"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/EnigmaCurry/ratchet/internal/model"
	"github.com/EnigmaCurry/ratchet/internal/syncbuf"
)

const (
	// DefaultBaseURL is the OpenAI v1 API root when none is configured.
	DefaultBaseURL = "https://api.openai.com/v1"
	// DefaultModel is the OpenAI image model when none is configured.
	DefaultModel = "gpt-image-1"
)

// Client implements model.ImageGenerator against an OpenAI-compatible
// /v1/images backend over HTTP(S) or an SSH TCP forward.
type Client struct {
	baseURL string
	apiKey  string
	model   string

	httpc   *http.Client
	timeout time.Duration
	sshErr  error
}

// NewClient builds an image-generation client. baseURL may be an http(s):// URL
// or an ssh://[user@]host[:remotePort][/path] URL that tunnels to the remote
// host's 127.0.0.1:remotePort over SSH (default remotePort 8091, base path
// /v1). httpClient may be nil to use a 180s-timeout default client.
func NewClient(defaultBaseURL, defaultAPIKey, defaultModel string, httpClient *http.Client) *Client {
	c := &Client{
		baseURL: strings.TrimRight(strings.TrimSpace(defaultBaseURL), "/"),
		apiKey:  normalizeBearer(defaultAPIKey),
		model:   strings.TrimSpace(defaultModel),
		httpc:   httpClient,
		timeout: 180 * time.Second,
	}
	if c.httpc == nil {
		c.httpc = &http.Client{Timeout: c.timeout}
	}
	if strings.HasPrefix(c.baseURL, "ssh://") {
		if _, _, _, err := parseSSHURL(c.baseURL); err != nil {
			c.sshErr = err
		}
	}
	return c
}

// Generate runs an image generation or edit against the resolved backend.
func (c *Client) Generate(ctx context.Context, req model.ImageGenRequest) (model.ImageGenResult, error) {
	if c.sshErr != nil && req.BaseURL == "" {
		return model.ImageGenResult{}, c.sshErr
	}

	baseURL := strings.TrimRight(strings.TrimSpace(req.BaseURL), "/")
	if baseURL == "" {
		baseURL = c.baseURL
	}
	if baseURL == "" {
		baseURL = DefaultBaseURL
	}
	apiKey := req.APIKey
	if apiKey == "" {
		apiKey = c.apiKey
	}
	modelName := strings.TrimSpace(req.Model)
	if modelName == "" {
		modelName = c.model
	}
	if modelName == "" {
		modelName = DefaultModel
	}
	size := strings.TrimSpace(req.Size)
	if size == "" {
		size = "1024x1024"
	}

	if apiKey == "" && strings.Contains(strings.ToLower(baseURL), "api.openai.com") {
		return model.ImageGenResult{}, errors.New("image generation API key is not configured — add an OpenAI-compatible key in Account → Image Generation")
	}

	if len(req.ReferenceImage) == 0 || isGenerationOnlyModel(modelName) {
		return c.generate(ctx, baseURL, apiKey, modelName, size, req)
	}
	res, err := c.edit(ctx, baseURL, apiKey, modelName, size, req)
	if err != nil {
		// A server or model that does not understand the `input_fidelity`
		// multipart field (e.g. an OpenAI-compatible shim predating it):
		// retry /images/edits once without the field before falling back.
		if se, ok := err.(*httpStatusError); ok && se.status == http.StatusBadRequest &&
			strings.Contains(strings.ToLower(se.message), "input_fidelity") &&
			strings.TrimSpace(req.InputFidelity) != "" {
			retryReq := req
			retryReq.InputFidelity = ""
			res, err = c.edit(ctx, baseURL, apiKey, modelName, size, retryReq)
			if err != nil && isEditFallbackError(err) {
				return c.generate(ctx, baseURL, apiKey, modelName, size, req)
			}
			return res, err
		}
		if isEditFallbackError(err) {
			// An OpenAI-compatible server or model that only supports
			// /images/generations: retry once without the reference image.
			return c.generate(ctx, baseURL, apiKey, modelName, size, req)
		}
	}
	return res, err
}

func (c *Client) generate(ctx context.Context, baseURL, apiKey, modelName, size string, req model.ImageGenRequest) (model.ImageGenResult, error) {
	payload := map[string]any{
		"model":  modelName,
		"prompt": req.Prompt,
		"n":      1,
		"size":   size,
	}
	if q := strings.TrimSpace(req.Quality); q != "" {
		payload["quality"] = q
	}
	// gpt-image-* rejects response_format (HTTP 400); dall-e-* requires
	// b64_json to return inline image bytes instead of a URL.
	if strings.HasPrefix(strings.ToLower(modelName), "dall-e-") {
		payload["response_format"] = "b64_json"
	}
	raw, err := json.Marshal(payload)
	if err != nil {
		return model.ImageGenResult{}, err
	}

	endpointBase, httpc, err := c.resolveTarget(baseURL)
	if err != nil {
		return model.ImageGenResult{}, err
	}
	return c.do(ctx, endpointBase+"/images/generations", httpc, apiKey, "application/json", bytes.NewReader(raw), modelName)
}

func (c *Client) edit(ctx context.Context, baseURL, apiKey, modelName, size string, req model.ImageGenRequest) (model.ImageGenResult, error) {
	var body bytes.Buffer
	mw := multipart.NewWriter(&body)
	_ = mw.WriteField("model", modelName)
	_ = mw.WriteField("prompt", req.Prompt)
	_ = mw.WriteField("n", "1")
	_ = mw.WriteField("size", size)
	if q := strings.TrimSpace(req.Quality); q != "" {
		_ = mw.WriteField("quality", q)
	}
	if fid := strings.TrimSpace(req.InputFidelity); fid != "" && (fid != "high" || supportsHighInputFidelity(modelName)) {
		_ = mw.WriteField("input_fidelity", fid)
	}
	if strings.HasPrefix(strings.ToLower(modelName), "dall-e-") {
		_ = mw.WriteField("response_format", "b64_json")
	}

	name := req.ReferenceName
	if name == "" {
		name = "template.png"
	}
	mimeType := req.ReferenceMIME
	if mimeType == "" {
		mimeType = "image/png"
	}
	// CreatePart (not CreateFormFile) so the file part carries an explicit
	// Content-Type (e.g. image/png) — multipart.Writer.CreateFormFile hardcodes
	// application/octet-stream, which OpenAI /v1/images/edits rejects.
	h := textproto.MIMEHeader{}
	h.Set("Content-Disposition", fmt.Sprintf(`form-data; name="image"; filename=%q`, name))
	h.Set("Content-Type", mimeType)
	fw, err := mw.CreatePart(h)
	if err != nil {
		return model.ImageGenResult{}, err
	}
	if _, err := fw.Write(req.ReferenceImage); err != nil {
		return model.ImageGenResult{}, err
	}
	if err := mw.Close(); err != nil {
		return model.ImageGenResult{}, err
	}

	endpointBase, httpc, err := c.resolveTarget(baseURL)
	if err != nil {
		return model.ImageGenResult{}, err
	}
	return c.do(ctx, endpointBase+"/images/edits", httpc, apiKey, mw.FormDataContentType(), &body, modelName)
}

// resolveTarget maps a resolved baseURL to an endpoint prefix and HTTP client,
// building an SSH TCP forward for ssh:// URLs.
func (c *Client) resolveTarget(baseURL string) (string, *http.Client, error) {
	if strings.HasPrefix(baseURL, "ssh://") {
		target, remotePort, basePath, err := parseSSHURL(baseURL)
		if err != nil {
			return "", nil, err
		}
		return "http://ssh-imagegen" + basePath, &http.Client{
			Timeout:   c.timeout,
			Transport: newSSHTransport(target, remotePort),
		}, nil
	}
	return baseURL, c.httpc, nil
}

func (c *Client) do(ctx context.Context, endpoint string, httpc *http.Client, apiKey, contentType string, body io.Reader, modelName string) (model.ImageGenResult, error) {
	httpReq, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, body)
	if err != nil {
		return model.ImageGenResult{}, err
	}
	httpReq.Header.Set("Content-Type", contentType)
	if apiKey != "" {
		httpReq.Header.Set("Authorization", "Bearer "+apiKey)
	}

	resp, err := httpc.Do(httpReq)
	if err != nil {
		return model.ImageGenResult{}, err
	}
	defer resp.Body.Close()

	raw, err := io.ReadAll(io.LimitReader(resp.Body, 32<<20))
	if err != nil {
		return model.ImageGenResult{}, err
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return model.ImageGenResult{}, &httpStatusError{
			status:  resp.StatusCode,
			message: extractUpstreamError(raw, resp.Status),
		}
	}
	return c.decodeImageResult(ctx, raw, modelName)
}

func (c *Client) decodeImageResult(ctx context.Context, raw []byte, modelName string) (model.ImageGenResult, error) {
	var parsed struct {
		Data []struct {
			B64JSON       string `json:"b64_json"`
			URL           string `json:"url"`
			RevisedPrompt string `json:"revised_prompt"`
		} `json:"data"`
	}
	if err := json.Unmarshal(raw, &parsed); err != nil {
		return model.ImageGenResult{}, fmt.Errorf("imagegen: invalid upstream JSON: %w", err)
	}
	if len(parsed.Data) == 0 {
		return model.ImageGenResult{}, errors.New("imagegen: upstream returned no image data")
	}
	first := parsed.Data[0]

	var img []byte
	switch {
	case first.B64JSON != "":
		b, err := base64.StdEncoding.DecodeString(first.B64JSON)
		if err != nil {
			b, err = base64.RawStdEncoding.DecodeString(first.B64JSON)
		}
		if err != nil {
			return model.ImageGenResult{}, fmt.Errorf("imagegen: decode b64_json: %w", err)
		}
		img = b
	case first.URL != "":
		b, err := c.fetchURL(ctx, first.URL)
		if err != nil {
			return model.ImageGenResult{}, err
		}
		img = b
	default:
		return model.ImageGenResult{}, errors.New("imagegen: upstream returned neither b64_json nor url")
	}

	mimeType := http.DetectContentType(img)
	if mimeType == "" {
		mimeType = "image/png"
	}
	return model.ImageGenResult{
		Data:          img,
		MIME:          mimeType,
		RevisedPrompt: first.RevisedPrompt,
		Model:         modelName,
	}, nil
}

func (c *Client) fetchURL(ctx context.Context, rawURL string) ([]byte, error) {
	u := strings.TrimSpace(rawURL)
	if !strings.HasPrefix(u, "http://") && !strings.HasPrefix(u, "https://") {
		return nil, errors.New("imagegen: upstream returned a non-HTTP image URL")
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
	if err != nil {
		return nil, err
	}
	resp, err := (&http.Client{Timeout: c.timeout}).Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return nil, fmt.Errorf("imagegen: fetch image URL: %s", resp.Status)
	}
	raw, err := io.ReadAll(io.LimitReader(resp.Body, 25<<20))
	if err != nil {
		return nil, err
	}
	if len(raw) == 0 {
		return nil, errors.New("imagegen: fetched image URL is empty")
	}
	return raw, nil
}

type httpStatusError struct {
	status  int
	message string
}

func (e *httpStatusError) Error() string { return e.message }

func isGenerationOnlyModel(modelName string) bool {
	return strings.EqualFold(strings.TrimSpace(modelName), "dall-e-3") ||
		strings.EqualFold(strings.TrimSpace(modelName), "dall-e-2")
}

// supportsHighInputFidelity reports whether a model accepts the GPT-image
// `input_fidelity` multipart field on /images/edits. gpt-image-1-mini and
// dall-e-* do not support it.
func supportsHighInputFidelity(modelName string) bool {
	base := strings.ToLower(strings.TrimSpace(modelName))
	if idx := strings.LastIndex(base, "/"); idx >= 0 {
		base = base[idx+1:]
	}
	return base == "gpt-image-1" || base == "gpt-image-1.5" || strings.HasPrefix(base, "gpt-image-1.5-")
}

func isEditFallbackError(err error) bool {
	var se *httpStatusError
	if errors.As(err, &se) {
		switch se.status {
		case http.StatusNotFound, http.StatusMethodNotAllowed, http.StatusNotImplemented:
			return true
		case http.StatusBadRequest:
			low := strings.ToLower(se.message)
			if strings.Contains(low, "images/edits") || strings.Contains(low, "not supported for edit") {
				return true
			}
			for _, kw := range []string{"must have transparency", "invalid input image", "mask"} {
				if strings.Contains(low, kw) {
					return true
				}
			}
		}
	}
	return false
}

// ListModels queries GET {baseURL}/models, filters to image-capable models when
// connecting to a multi-modal catalog (such as OpenAI /v1/models), sorts them
// best-first, and returns (models, recommendedDefault, error).
func (c *Client) ListModels(ctx context.Context, reqBaseURL, reqAPIKey string) ([]string, string, error) {
	if c.sshErr != nil && reqBaseURL == "" {
		return nil, "", c.sshErr
	}
	baseURL := strings.TrimRight(strings.TrimSpace(reqBaseURL), "/")
	if baseURL == "" {
		baseURL = c.baseURL
	}
	if baseURL == "" {
		baseURL = DefaultBaseURL
	}
	apiKey := normalizeBearer(reqAPIKey)
	if apiKey == "" {
		apiKey = c.apiKey
	}
	if apiKey == "" && strings.Contains(strings.ToLower(baseURL), "api.openai.com") {
		return nil, "", errors.New("API key is required to list OpenAI models")
	}

	endpointBase, httpc, err := c.resolveTarget(baseURL)
	if err != nil {
		return nil, "", err
	}
	subCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()

	httpReq, err := http.NewRequestWithContext(subCtx, http.MethodGet, endpointBase+"/models", nil)
	if err != nil {
		return nil, "", err
	}
	if apiKey != "" {
		httpReq.Header.Set("Authorization", "Bearer "+apiKey)
	}
	resp, err := httpc.Do(httpReq)
	if err != nil {
		return nil, "", err
	}
	defer resp.Body.Close()

	raw, err := io.ReadAll(io.LimitReader(resp.Body, 4<<20))
	if err != nil {
		return nil, "", err
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return nil, "", &httpStatusError{
			status:  resp.StatusCode,
			message: extractUpstreamError(raw, resp.Status),
		}
	}

	allIDs := parseModelIDs(raw)
	if len(allIDs) == 0 {
		return []string{}, "", nil
	}
	isOpenAI := strings.Contains(strings.ToLower(baseURL), "api.openai.com")
	var imageIDs []string
	var nonAuxIDs []string
	seen := map[string]bool{}
	for _, rawID := range allIDs {
		id := strings.TrimSpace(rawID)
		if id == "" || seen[id] {
			continue
		}
		seen[id] = true
		if isImageModelID(id) {
			imageIDs = append(imageIDs, id)
		} else if !isOpenAI && !isNonImageAuxModelID(id) {
			nonAuxIDs = append(nonAuxIDs, id)
		}
	}
	candidates := imageIDs
	if len(candidates) == 0 && !isOpenAI {
		candidates = nonAuxIDs
	}
	sort.Slice(candidates, func(i, j int) bool {
		ri, rj := imageModelRank(candidates[i]), imageModelRank(candidates[j])
		if ri != rj {
			return ri < rj
		}
		return strings.ToLower(candidates[i]) < strings.ToLower(candidates[j])
	})
	rec := ""
	if len(candidates) > 0 {
		rec = candidates[0]
	}
	return candidates, rec, nil
}

func parseModelIDs(raw []byte) []string {
	var openAI struct {
		Data []struct {
			ID string `json:"id"`
		} `json:"data"`
		Models []any `json:"models"`
	}
	if json.Unmarshal(raw, &openAI) == nil {
		if len(openAI.Data) > 0 {
			out := make([]string, 0, len(openAI.Data))
			for _, d := range openAI.Data {
				if d.ID != "" {
					out = append(out, d.ID)
				}
			}
			return out
		}
		if len(openAI.Models) > 0 {
			out := make([]string, 0, len(openAI.Models))
			for _, item := range openAI.Models {
				switch v := item.(type) {
				case string:
					out = append(out, v)
				case map[string]any:
					if id, ok := v["id"].(string); ok && id != "" {
						out = append(out, id)
					}
				}
			}
			return out
		}
	}
	var list []string
	if json.Unmarshal(raw, &list) == nil {
		return list
	}
	return nil
}

func isNonImageAuxModelID(id string) bool {
	low := strings.ToLower(id)
	for _, kw := range []string{"embed", "whisper", "tts", "transcribe", "moderation", "realtime", "audio", "rerank", "babbage", "davinci"} {
		if strings.Contains(low, kw) {
			return true
		}
	}
	return false
}

func isImageModelID(id string) bool {
	if isNonImageAuxModelID(id) {
		return false
	}
	low := strings.ToLower(id)
	for _, kw := range []string{
		"gpt-image", "chatgpt-image", "dall-e", "dalle",
		"flux", "sdxl", "stable-diffusion", "sd3", "imagen",
		"ideogram", "recraft", "midjourney", "playground-v",
		"kandinsky", "pixart", "kolors", "auraflow", "hunyuan-dit",
		"sana", "omnigen", "-image", "image-", "/image",
	} {
		if strings.Contains(low, kw) {
			return true
		}
	}
	return false
}

func imageModelRank(id string) int {
	low := strings.ToLower(strings.TrimSpace(id))
	base := low
	if idx := strings.LastIndex(base, "/"); idx >= 0 {
		base = base[idx+1:]
	}
	switch {
	case base == "gpt-image-1.5" || strings.HasPrefix(base, "gpt-image-1.5-"):
		return 10
	case base == "gpt-image-1":
		return 20
	case strings.HasPrefix(base, "gpt-image-") && !strings.Contains(base, "mini"):
		return 25
	case base == "chatgpt-image-latest":
		return 30
	case strings.HasPrefix(base, "gpt-image-") && strings.Contains(base, "mini"):
		return 35
	case base == "dall-e-3" || strings.HasPrefix(base, "dall-e-3"):
		return 40
	case strings.Contains(base, "flux"):
		return 50
	case strings.Contains(base, "imagen"):
		return 55
	case base == "dall-e-2" || strings.HasPrefix(base, "dall-e-2"):
		return 70
	default:
		return 60
	}
}

// extractUpstreamError surfaces a clean upstream error message, extracting the
// OpenAI {"error":{"message":...}} field and capping the snippet at 4 KiB.
// The API key never appears in these messages (it is only ever sent as an
// Authorization header).
func extractUpstreamError(raw []byte, status string) string {
	var parsed struct {
		Error struct {
			Message string `json:"message"`
		} `json:"error"`
	}
	if json.Unmarshal(raw, &parsed) == nil && strings.TrimSpace(parsed.Error.Message) != "" {
		return "imagegen: upstream " + status + ": " + parsed.Error.Message
	}
	snippet := strings.TrimSpace(string(raw))
	if len(snippet) > 4096 {
		snippet = snippet[:4096]
	}
	if snippet == "" {
		return "imagegen: upstream " + status
	}
	return "imagegen: upstream " + status + ": " + snippet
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
// the remote forwarded port (default "8091"), and the base path (default "/v1").
func parseSSHURL(raw string) (target, remotePort, basePath string, err error) {
	rest := strings.TrimPrefix(raw, "ssh://")
	if rest == raw {
		return "", "", "", fmt.Errorf("imagegen: not an ssh:// URL: %q", raw)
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
		return "", "", "", fmt.Errorf("imagegen: ssh:// URL missing host")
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
	tr.DialContext = sshDialer(target, remotePort)
	return tr
}

func sshDialer(target, remotePort string) func(ctx context.Context, network, addr string) (net.Conn, error) {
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
			return nil, fmt.Errorf("imagegen: start ssh: %w", err)
		}
		conn := &sshConn{cmd: cmd, stdin: stdin, stdout: stdout, stderr: &stderrBuf}
		if err := ctx.Err(); err != nil {
			_ = conn.Close()
			return nil, err
		}
		return conn, nil
	}
}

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
			return 0, fmt.Errorf("imagegen ssh: %s (%w)", se, err)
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
func (c *sshConn) RemoteAddr() net.Addr { return sshAddr("ssh-imagegen") }

func (c *sshConn) SetDeadline(time.Time) error      { return nil }
func (c *sshConn) SetReadDeadline(time.Time) error  { return nil }
func (c *sshConn) SetWriteDeadline(time.Time) error { return nil }

type sshAddr string

func (a sshAddr) Network() string { return string(a) }
func (a sshAddr) String() string  { return string(a) }
