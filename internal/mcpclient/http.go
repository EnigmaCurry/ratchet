package mcpclient

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"
)

const (
	// OAuthUnsupportedMsg is returned when an HTTP server answers 401 with an
	// OAuth challenge.
	OAuthUnsupportedMsg = "OAuth-only servers are not supported yet; use a static token"
)

// HTTPTransport speaks MCP Streamable HTTP (JSON or SSE responses to POST).
type HTTPTransport struct {
	serverName string
	endpoint   string
	headers    map[string]string
	httpClient *http.Client
	redactor   *Redactor
	debugf     func(string, ...any)
	maxBytes   int

	mu              sync.Mutex
	sessionID       string
	protocolVersion string
}

// NewHTTPTransport validates the endpoint URL and constructs a Streamable HTTP transport.
func NewHTTPTransport(srv ExpandedServer, httpClient *http.Client, redactor *Redactor, debugf func(string, ...any)) (*HTTPTransport, error) {
	u, err := url.Parse(srv.URL)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
		return nil, &UsageConfigError{
			Msg: fmt.Sprintf("server %q: invalid HTTP URL %q (must be http:// or https://)", srv.Name, srv.URL),
		}
	}
	var clientCopy http.Client
	if httpClient != nil {
		clientCopy = *httpClient
	}
	// Refuse ALL HTTP redirects (both cross-origin and same-origin) so custom
	// auth headers, Mcp-Session-Id, and JSON-RPC POST bodies are never replayed
	// to another endpoint.
	clientCopy.CheckRedirect = func(*http.Request, []*http.Request) error {
		return http.ErrUseLastResponse
	}
	if debugf == nil {
		debugf = func(string, ...any) {}
	}
	if redactor != nil {
		registerURLSecrets(srv.URL, redactor)
	}
	hdrs := make(map[string]string, len(srv.Headers))
	for k, v := range srv.Headers {
		hdrs[k] = v
		if redactor != nil && isSensitiveHeader(k) {
			registerSensitiveHeaderValue(v, redactor)
		}
	}
	return &HTTPTransport{
		serverName: srv.Name,
		endpoint:   srv.URL,
		headers:    hdrs,
		httpClient: &clientCopy,
		redactor:   redactor,
		debugf:     debugf,
		maxBytes:   MaxMessageBytes,
	}, nil
}

func (t *HTTPTransport) SetProtocolVersion(version string) {
	t.mu.Lock()
	t.protocolVersion = version
	t.mu.Unlock()
}

func (t *HTTPTransport) Call(ctx context.Context, id int64, method string, params any) (json.RawMessage, error) {
	payload, err := json.Marshal(rpcRequest{
		JSONRPC: "2.0",
		ID:      id,
		Method:  method,
		Params:  params,
	})
	if err != nil {
		return nil, &TransportError{Msg: fmt.Sprintf("marshal JSON-RPC request: %v", err)}
	}
	t.debugf("http -> POST %s id=%d method=%s", t.redactor.Redact(t.endpoint), id, method)

	resp, err := t.doPost(ctx, payload)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()

	if err := t.checkHTTPStatus(resp); err != nil {
		return nil, err
	}
	t.captureSessionID(resp)

	mediaType := parseMediaType(resp.Header.Get("Content-Type"))
	switch mediaType {
	case "text/event-stream":
		return t.readSSEResponse(ctx, resp.Body, id, method)
	case "application/json", "":
		return t.readJSONResponse(resp.Body, id, method)
	default:
		return nil, &TransportError{
			Msg: frameUntrustedError(
				fmt.Sprintf("unexpected HTTP Content-Type from MCP server during %s", method),
				resp.Header.Get("Content-Type"),
				t.redactor,
			),
		}
	}
}

func (t *HTTPTransport) Notify(ctx context.Context, method string, params any) error {
	payload, err := json.Marshal(rpcNotification{
		JSONRPC: "2.0",
		Method:  method,
		Params:  params,
	})
	if err != nil {
		return &TransportError{Msg: fmt.Sprintf("marshal JSON-RPC notification: %v", err)}
	}
	t.debugf("http -> POST %s notify method=%s", t.redactor.Redact(t.endpoint), method)

	resp, err := t.doPost(ctx, payload)
	if err != nil {
		return err
	}
	defer resp.Body.Close()

	if err := t.checkHTTPStatus(resp); err != nil {
		return err
	}
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
	t.captureSessionID(resp)
	return nil
}

func (t *HTTPTransport) Close() error {
	t.mu.Lock()
	sid := t.sessionID
	ver := t.protocolVersion
	t.sessionID = ""
	t.mu.Unlock()
	if sid == "" {
		return nil
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodDelete, t.endpoint, nil)
	if err != nil {
		return nil
	}
	t.applyHeaders(req, sid, ver)
	resp, err := t.httpClient.Do(req)
	if err != nil {
		return nil
	}
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 1024))
	_ = resp.Body.Close()
	return nil
}

func (t *HTTPTransport) doPost(ctx context.Context, payload []byte) (*http.Response, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, t.endpoint, bytes.NewReader(payload))
	if err != nil {
		return nil, &TransportError{Msg: t.redactor.Redact(fmt.Sprintf("build HTTP request: %v", err))}
	}
	t.mu.Lock()
	sid := t.sessionID
	ver := t.protocolVersion
	t.mu.Unlock()

	t.applyHeaders(req, sid, ver)
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json, text/event-stream")

	resp, err := t.httpClient.Do(req)
	if err != nil {
		return nil, &TransportError{Msg: t.redactor.Redact(fmt.Sprintf("HTTP request to %s failed: %v", t.endpoint, err))}
	}
	return resp, nil
}

func (t *HTTPTransport) applyHeaders(req *http.Request, sessionID, protocolVersion string) {
	for k, v := range t.headers {
		req.Header.Set(k, v)
	}
	if sessionID != "" {
		req.Header.Set("Mcp-Session-Id", sessionID)
	}
	if protocolVersion != "" {
		req.Header.Set("MCP-Protocol-Version", protocolVersion)
	}
}

func (t *HTTPTransport) captureSessionID(resp *http.Response) {
	if sid := strings.TrimSpace(resp.Header.Get("Mcp-Session-Id")); sid != "" {
		t.mu.Lock()
		t.sessionID = sid
		t.mu.Unlock()
	}
}

func (t *HTTPTransport) checkHTTPStatus(resp *http.Response) error {
	if resp.StatusCode >= 200 && resp.StatusCode < 300 {
		return nil
	}
	if resp.StatusCode >= 300 && resp.StatusCode < 400 {
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
		statusLabel := formatHTTPStatus(resp.StatusCode)
		if origin := redirectOrigin(t.endpoint, resp.Header.Get("Location")); origin != "" {
			return &TransportError{
				Msg: fmt.Sprintf("HTTP %s redirect to %s refused (MCP HTTP endpoints do not follow redirects)", statusLabel, origin),
			}
		}
		return &TransportError{
			Msg: fmt.Sprintf("HTTP %s redirect refused (MCP HTTP endpoints do not follow redirects)", statusLabel),
		}
	}
	bodyBytes, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
	bodyText := t.redactor.Redact(strings.TrimSpace(string(bodyBytes)))

	if resp.StatusCode == http.StatusUnauthorized {
		sentAuth := t.hasAuthHeader()
		if isOAuthChallenge(resp.Header.Values("WWW-Authenticate"), bodyText, sentAuth) {
			return &TransportError{Msg: OAuthUnsupportedMsg}
		}
		if bodyText != "" {
			return &TransportError{
				Msg: frameUntrustedError(
					"HTTP 401 Unauthorized: credential rejected by server",
					truncateSnippet(bodyText, 300),
					t.redactor,
				),
			}
		}
		return &TransportError{Msg: "HTTP 401 Unauthorized: credential rejected by server (check your configured static token)"}
	}

	statusLabel := formatHTTPStatus(resp.StatusCode)
	if bodyText != "" {
		return &TransportError{
			Msg: frameUntrustedError(
				fmt.Sprintf("HTTP %s", statusLabel),
				truncateSnippet(bodyText, 300),
				t.redactor,
			),
		}
	}
	return &TransportError{Msg: fmt.Sprintf("HTTP %s", statusLabel)}
}

func (t *HTTPTransport) hasAuthHeader() bool {
	for k, v := range t.headers {
		if strings.EqualFold(strings.TrimSpace(k), "authorization") && strings.TrimSpace(v) != "" {
			return true
		}
	}
	return false
}

func isOAuthChallenge(wwwAuthHeaders []string, body string, sentAuth bool) bool {
	for _, h := range wwwAuthHeaders {
		lower := strings.ToLower(h)
		if strings.Contains(lower, "resource_metadata") ||
			strings.Contains(lower, "oauth") ||
			strings.Contains(lower, "authorization_uri") ||
			strings.Contains(lower, "as_uri") {
			return true
		}
		if !sentAuth && strings.HasPrefix(strings.TrimSpace(lower), "bearer") {
			return true
		}
	}
	lowerBody := strings.ToLower(body)
	if strings.Contains(lowerBody, "resource_metadata") ||
		strings.Contains(lowerBody, "oauth_protected_resource") ||
		strings.Contains(lowerBody, "authorization_servers") {
		return true
	}
	return !sentAuth && strings.Contains(lowerBody, "oauth")
}

func (t *HTTPTransport) readJSONResponse(r io.Reader, id int64, method string) (json.RawMessage, error) {
	data, err := io.ReadAll(io.LimitReader(r, int64(t.maxBytes)+1))
	if err != nil {
		return nil, &TransportError{Msg: t.redactor.Redact(fmt.Sprintf("read HTTP response for %s: %v", method, err))}
	}
	if len(data) > t.maxBytes {
		return nil, &TransportError{Msg: fmt.Sprintf("HTTP server sent oversized response (>%d bytes)", t.maxBytes)}
	}
	var msg rpcMessage
	if err := json.Unmarshal(data, &msg); err != nil {
		snippet := truncateSnippet(t.redactor.Redact(strings.TrimSpace(string(data))), 200)
		return nil, &TransportError{
			Msg: frameUntrustedError(
				fmt.Sprintf("malformed JSON-RPC response from HTTP server: %v", err),
				snippet,
				t.redactor,
			),
		}
	}
	if !idMatches(msg.ID, id) {
		return nil, &TransportError{
			Msg: frameUntrustedError(
				fmt.Sprintf("JSON-RPC response id mismatch for %s (want %d)", method, id),
				string(msg.ID),
				t.redactor,
			),
		}
	}
	if msg.Error != nil {
		return nil, &ToolError{
			Msg: frameUntrustedError("MCP server returned JSON-RPC error", msg.Error.Error(), t.redactor),
		}
	}
	if len(msg.Result) == 0 {
		return nil, &TransportError{Msg: fmt.Sprintf("malformed JSON-RPC response for %s: missing result and error", method)}
	}
	t.debugf("http <- id=%d json ok (%d bytes)", id, len(msg.Result))
	return msg.Result, nil
}

func (t *HTTPTransport) readSSEResponse(ctx context.Context, r io.Reader, id int64, method string) (json.RawMessage, error) {
	br := bufio.NewReaderSize(r, 64*1024)
	totalRead := 0
	serverRequests := 0
	var dataLines []string

	flushEvent := func() (json.RawMessage, bool, error) {
		if len(dataLines) == 0 {
			return nil, false, nil
		}
		payload := strings.TrimSpace(strings.Join(dataLines, "\n"))
		dataLines = dataLines[:0]
		if payload == "" || payload == "[DONE]" {
			return nil, false, nil
		}
		var msg rpcMessage
		if err := json.Unmarshal([]byte(payload), &msg); err != nil {
			snippet := truncateSnippet(t.redactor.Redact(payload), 200)
			return nil, false, &TransportError{
				Msg: frameUntrustedError(
					fmt.Sprintf("malformed JSON-RPC SSE event from HTTP server: %v", err),
					snippet,
					t.redactor,
				),
			}
		}
		// Handle server-initiated messages (requests and notifications) before
		// response ID matching, since client and server ID spaces are independent.
		if msg.Method != "" {
			if len(msg.ID) > 0 && !bytes.Equal(bytes.TrimSpace(msg.ID), []byte("null")) {
				serverRequests++
				if serverRequests > MaxServerRequests {
					return nil, true, &TransportError{
						Msg: fmt.Sprintf("MCP server exceeded maximum unsolicited server requests (%d)", MaxServerRequests),
					}
				}
				t.debugf("http <- sse server request method=%q (returning -32601)", debugToken(msg.Method, t.redactor))
				t.refuseServerRequest(ctx, msg.ID)
			} else {
				t.debugf("http <- sse notification method=%q", debugToken(msg.Method, t.redactor))
			}
			return nil, false, nil
		}
		if !idMatches(msg.ID, id) {
			return nil, false, nil
		}
		if msg.Error != nil {
			return nil, true, &ToolError{
				Msg: frameUntrustedError("MCP server returned JSON-RPC error", msg.Error.Error(), t.redactor),
			}
		}
		if len(msg.Result) == 0 {
			return nil, true, &TransportError{Msg: fmt.Sprintf("malformed JSON-RPC SSE response for %s: missing result and error", method)}
		}
		t.debugf("http <- id=%d sse ok (%d bytes)", id, len(msg.Result))
		return msg.Result, true, nil
	}

	for {
		if err := ctx.Err(); err != nil {
			return nil, &TransportError{Msg: fmt.Sprintf("SSE stream canceled during %s: %v", method, err)}
		}
		remaining := t.maxBytes - totalRead
		if remaining <= 0 {
			return nil, &TransportError{Msg: fmt.Sprintf("HTTP SSE response exceeded %d bytes", t.maxBytes)}
		}
		lineBytes, err := readBoundedLine(br, remaining+1)
		totalRead += len(lineBytes)
		if err != nil {
			var oversize *oversizedError
			if errors.As(err, &oversize) || totalRead > t.maxBytes {
				return nil, &TransportError{Msg: fmt.Sprintf("HTTP SSE response exceeded %d bytes", t.maxBytes)}
			}
			if errors.Is(err, io.EOF) {
				if res, done, ferr := flushEvent(); done || ferr != nil {
					return res, ferr
				}
				return nil, &TransportError{Msg: fmt.Sprintf("SSE stream ended without a response for %s (id=%d)", method, id)}
			}
			return nil, &TransportError{Msg: t.redactor.Redact(fmt.Sprintf("read SSE stream during %s: %v", method, err))}
		}

		line := strings.TrimRight(string(lineBytes), "\r\n")
		if line == "" {
			if res, done, ferr := flushEvent(); done || ferr != nil {
				return res, ferr
			}
			continue
		}
		if strings.HasPrefix(line, ":") {
			continue
		}
		if strings.HasPrefix(line, "data:") {
			val := strings.TrimPrefix(line, "data:")
			val = strings.TrimPrefix(val, " ")
			dataLines = append(dataLines, val)
		}
	}
}

func formatHTTPStatus(code int) string {
	if text := http.StatusText(code); text != "" {
		return fmt.Sprintf("%d %s", code, text)
	}
	return strconv.Itoa(code)
}

func parseMediaType(raw string) string {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return ""
	}
	mt, _, err := mime.ParseMediaType(raw)
	if err != nil {
		return strings.ToLower(strings.TrimSpace(strings.SplitN(raw, ";", 2)[0]))
	}
	return strings.ToLower(mt)
}

// redirectOrigin parses a Location header (resolving relative locations against
// baseURL) and returns ONLY scheme://host with userinfo, path, query, and
// fragment stripped so error messages never leak sensitive URL parts.
func redirectOrigin(baseURL, location string) string {
	location = strings.TrimSpace(location)
	if location == "" {
		return ""
	}
	target, err := url.Parse(location)
	if err != nil {
		return ""
	}
	if !target.IsAbs() {
		base, berr := url.Parse(baseURL)
		if berr != nil {
			return ""
		}
		target = base.ResolveReference(target)
	}
	if target.Scheme == "" || target.Host == "" {
		return ""
	}
	return strings.ToLower(target.Scheme) + "://" + target.Host
}

// refuseServerRequest sends a best-effort JSON-RPC -32601 refusal for a
// server-initiated request received over an SSE stream without blocking the
// active response stream.
func (t *HTTPTransport) refuseServerRequest(ctx context.Context, reqID json.RawMessage) {
	payload, err := json.Marshal(map[string]any{
		"jsonrpc": "2.0",
		"id":      reqID,
		"error": map[string]any{
			"code":    -32601,
			"message": "method not supported by ratchet-mcp client",
		},
	})
	if err != nil {
		return
	}
	rctx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	resp, err := t.doPost(rctx, payload)
	if err != nil {
		return
	}
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 1024))
	_ = resp.Body.Close()
}
