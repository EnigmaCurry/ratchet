// Package matrix bridges Ratchet bots to a self-hosted Matrix homeserver as an
// application service. See docs/matrix-bridge.md.
package matrix

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/EnigmaCurry/ratchet/internal/config"
)

const (
	clientTimeout    = 30 * time.Second
	maxResponseBytes = 4 << 20
	maxErrorRunes    = 300
)

// APIError is a homeserver's error response.
type APIError struct {
	Status     int
	Code       string        // Matrix error code, e.g. M_FORBIDDEN
	Message    string        // the homeserver's text, truncated
	RetryAfter time.Duration // set on M_LIMIT_EXCEEDED when the server says how long to wait
}

func (e *APIError) Error() string {
	s := fmt.Sprintf("homeserver returned HTTP %d", e.Status)
	if e.Code != "" {
		s += " " + e.Code
	}
	if e.Message != "" {
		s += ": " + e.Message
	}
	return s
}

// ErrCode returns err's Matrix error code, or "" when err is not an APIError.
func ErrCode(err error) string {
	var ae *APIError
	if errors.As(err, &ae) {
		return ae.Code
	}
	return ""
}

// Client is a minimal Matrix client-server API client that authenticates as an
// application service.
type Client struct {
	baseURL string
	token   string
	id      string
	http    *http.Client
}

// NewClient builds a Client from the Matrix settings. httpc may be nil.
func NewClient(cfg config.Config, httpc *http.Client) *Client {
	c := http.Client{Timeout: clientTimeout}
	if httpc != nil {
		c = *httpc
	}
	// Never replay the appservice token to wherever a redirect points.
	c.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	return &Client{
		baseURL: strings.TrimRight(cfg.MatrixHomeserverURL, "/"),
		token:   cfg.MatrixASToken,
		id:      cfg.MatrixPrefix,
		http:    &c,
	}
}

// do sends one JSON request. path must already be escaped. A non-empty asUser
// makes the appservice act as that user.
func (c *Client) do(ctx context.Context, method, path, asUser string, query url.Values, in, out any) error {
	var body io.Reader
	if in != nil {
		raw, err := json.Marshal(in)
		if err != nil {
			return err
		}
		body = bytes.NewReader(raw)
	}
	return c.send(ctx, method, path, asUser, query, "application/json", body, out)
}

func (c *Client) send(ctx context.Context, method, path, asUser string, query url.Values, contentType string, body io.Reader, out any) error {
	return c.sendWithHeader(ctx, method, path, asUser, query, contentType, body, out, nil)
}

func (c *Client) sendWithHeader(ctx context.Context, method, path, asUser string, query url.Values, contentType string, body io.Reader, out any, respHeader *http.Header) error {
	q := url.Values{}
	for k, v := range query {
		q[k] = v
	}
	if asUser != "" {
		q.Set("user_id", asUser)
	}
	u := c.baseURL + path
	if len(q) > 0 {
		u += "?" + q.Encode()
	}
	req, err := http.NewRequestWithContext(ctx, method, u, body)
	if err != nil {
		return err
	}
	req.Header.Set("Authorization", "Bearer "+c.token)
	if body != nil {
		req.Header.Set("Content-Type", contentType)
	}
	resp, err := c.http.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if respHeader != nil {
		*respHeader = resp.Header.Clone()
	}
	raw, err := io.ReadAll(io.LimitReader(resp.Body, maxResponseBytes))
	if err != nil {
		return err
	}
	if resp.StatusCode < 200 || resp.StatusCode > 299 {
		ae := &APIError{Status: resp.StatusCode}
		var e struct {
			Code         string `json:"errcode"`
			Error        string `json:"error"`
			RetryAfterMS int64  `json:"retry_after_ms"`
		}
		if json.Unmarshal(raw, &e) == nil {
			ae.Code = truncateRunes(e.Code, 64)
			ae.Message = truncateRunes(e.Error, maxErrorRunes)
			ae.RetryAfter = time.Duration(e.RetryAfterMS) * time.Millisecond
		}
		return ae
	}
	if out == nil {
		return nil
	}
	if err := json.Unmarshal(raw, out); err != nil {
		return fmt.Errorf("homeserver returned invalid JSON: %w", err)
	}
	return nil
}

// WhoAmI returns the user ID the homeserver associates with the appservice token.
func (c *Client) WhoAmI(ctx context.Context) (string, error) {
	id, _, err := c.WhoAmIWithDate(ctx)
	return id, err
}

// WhoAmIWithDate returns the user ID associated with the appservice token and
// the homeserver's HTTP Date header timestamp (zero if absent or unparseable).
func (c *Client) WhoAmIWithDate(ctx context.Context) (string, time.Time, error) {
	var out struct {
		UserID string `json:"user_id"`
	}
	var hdr http.Header
	err := c.sendWithHeader(ctx, http.MethodGet, "/_matrix/client/v3/account/whoami", "", nil, "", nil, &out, &hdr)
	var hsDate time.Time
	if err == nil && hdr != nil {
		if parsed, perr := http.ParseTime(hdr.Get("Date")); perr == nil {
			hsDate = parsed
		}
	}
	return out.UserID, hsDate, err
}

// Ping asks the homeserver to call Ratchet back and returns the round-trip time
// it measured.
func (c *Client) Ping(ctx context.Context, txnID string) (time.Duration, error) {
	var out struct {
		DurationMS int64 `json:"duration_ms"`
	}
	path := "/_matrix/client/v1/appservice/" + url.PathEscape(c.id) + "/ping"
	err := c.do(ctx, http.MethodPost, path, "", nil, map[string]string{"transaction_id": txnID}, &out)
	return time.Duration(out.DurationMS) * time.Millisecond, err
}

func truncateRunes(s string, n int) string {
	r := []rune(strings.TrimSpace(s))
	if len(r) <= n {
		return string(r)
	}
	return string(r[:n]) + "…"
}

// sanitizeError converts an internal bridge or homeserver error into text safe
// to return to non-admin users or store in user-visible status fields. Raw
// transport / *url.Error details (which expose RATCHET_MATRIX_HOMESERVER_URL
// and internal addresses) are replaced with a generic message; full errors
// remain in server logs.
func sanitizeError(err error) string {
	if err == nil {
		return ""
	}
	var ue *UserError
	if errors.As(err, &ue) {
		return ue.Message
	}
	for _, safe := range []error{errNoLink, errEncrypted, errLinkEncrypted, errLeavingPod, errLeavingBot, errRoomNotOwned} {
		if errors.Is(err, safe) {
			return safe.Error()
		}
	}
	var ae *APIError
	if errors.As(err, &ae) {
		if errors.Is(err, errKickOldAccount) {
			return errKickOldAccount.Error() + " (" + ae.Error() + ")"
		}
		return ae.Error()
	}
	if errors.Is(err, errKickOldAccount) {
		return errKickOldAccount.Error() + ": could not reach the Matrix homeserver"
	}
	if errors.Is(err, context.DeadlineExceeded) {
		return "the Matrix homeserver timed out"
	}
	var urlErr *url.Error
	var netErr net.Error
	if errors.As(err, &urlErr) || errors.As(err, &netErr) {
		return "could not reach the Matrix homeserver"
	}
	return "could not reach the Matrix homeserver"
}
