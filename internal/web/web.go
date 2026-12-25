// Package web implements the Web Research tool suite: SearXNG-backed
// `web_search` and an SSRF-safe `web_fetch` with HTML-to-Markdown extraction.
package web

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"strings"
	"syscall"
	"time"

	"github.com/EnigmaCurry/ratchet/internal/model"
	"github.com/EnigmaCurry/ratchet/internal/origin"
)

const (
	defaultSearchLimit = 8
	maxSearchLimit     = 25

	// maxBodyBytes caps the raw response body read by the Fetcher.
	maxBodyBytes = 2 * 1024 * 1024

	// defaultMaxChars is the paging window applied when maxChars <= 0.
	defaultMaxChars = 20000
)

// Searcher queries a self-hosted SearXNG instance.
type Searcher struct {
	searxngURL string
	authName   string // the header that has the key, "" without one
	authValue  string
	client     *http.Client
}

// NewSearcher constructs a SearXNG-backed web_search client. A nil httpClient
// falls back to a client with a 30s timeout.
func NewSearcher(searxngURL, authHeader string, httpClient *http.Client) *Searcher {
	if httpClient == nil {
		httpClient = &http.Client{Timeout: 30 * time.Second}
	}
	name, value := parseAuthHeader(authHeader)
	return &Searcher{
		searxngURL: strings.TrimSpace(searxngURL),
		authName:   name,
		authValue:  value,
		client:     origin.KeepSecrets(httpClient, name),
	}
}

// Enabled reports whether a SearXNG backend is configured.
func (s *Searcher) Enabled() bool {
	return strings.TrimSpace(s.searxngURL) != ""
}

// searxngResponse mirrors the subset of SearXNG's JSON output we consume.
type searxngResponse struct {
	Results []searxngResult `json:"results"`
}

type searxngResult struct {
	Title         string `json:"title"`
	URL           string `json:"url"`
	Content       string `json:"content"`
	Engine        string `json:"engine"`
	PublishedDate string `json:"publishedDate"`
}

// Search calls SearXNG's /search?format=json endpoint and returns compact,
// Qwen-sized structured results capped at limit.
func (s *Searcher) Search(ctx context.Context, query, categories, timeRange string, limit int) ([]model.SearchResult, error) {
	if !s.Enabled() {
		return nil, errors.New("web_search is not configured (SearXNG URL unset)")
	}

	q := url.Values{}
	q.Set("format", "json")
	q.Set("q", query)
	if strings.TrimSpace(categories) != "" {
		q.Set("categories", categories)
	}
	if strings.TrimSpace(timeRange) != "" {
		q.Set("time_range", timeRange)
	}

	endpoint := s.searxngURL + "/search?" + q.Encode()

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
	if err != nil {
		return nil, fmt.Errorf("web_search: build request: %w", err)
	}
	req.Header.Set("Accept", "application/json")
	if s.authName != "" {
		req.Header.Set(s.authName, s.authValue)
	}

	resp, err := s.client.Do(req)
	if err != nil {
		return nil, fmt.Errorf("web_search: %w", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		body, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
		return nil, fmt.Errorf("web_search: SearXNG returned %s: %s", resp.Status, strings.TrimSpace(string(body)))
	}

	var payload searxngResponse
	if err := json.NewDecoder(io.LimitReader(resp.Body, maxBodyBytes)).Decode(&payload); err != nil {
		return nil, fmt.Errorf("web_search: decode SearXNG response: %w", err)
	}

	if limit <= 0 {
		limit = defaultSearchLimit
	}
	if limit > maxSearchLimit {
		limit = maxSearchLimit
	}

	results := make([]model.SearchResult, 0, len(payload.Results))
	for i, r := range payload.Results {
		if i >= limit {
			break
		}
		results = append(results, model.SearchResult{
			Title:         strings.TrimSpace(r.Title),
			URL:           r.URL,
			Snippet:       strings.TrimSpace(r.Content),
			Engine:        strings.TrimSpace(r.Engine),
			PublishedDate: strings.TrimSpace(r.PublishedDate),
		})
	}
	return results, nil
}

// parseAuthHeader interprets an optional auth header string. When it is
// formatted "Header-Name: value", it returns that header; otherwise the whole
// value is that of a bearer-style Authorization header.
func parseAuthHeader(authHeader string) (name, value string) {
	authHeader = strings.TrimSpace(authHeader)
	if authHeader == "" {
		return "", ""
	}
	if idx := strings.Index(authHeader, ": "); idx > 0 {
		name := strings.TrimSpace(authHeader[:idx])
		value := strings.TrimSpace(authHeader[idx+2:])
		if name != "" {
			return name, value
		}
	}
	return "Authorization", authHeader
}

// Fetcher reads HTTP(S) URLs and extracts clean Markdown/text/raw content,
// protecting against SSRF when private networks are not explicitly allowed.
type Fetcher struct {
	allowPrivate bool
	client       *http.Client
}

// NewFetcher constructs a web_fetch client. When allowPrivate is false, requests
// to loopback, private, link-local, unspecified and multicast IPs are rejected,
// including across HTTP redirects.
func NewFetcher(allowPrivate bool) *Fetcher {
	return &Fetcher{
		allowPrivate: allowPrivate,
		client:       origin.KeepSecrets(newHTTPClient(allowPrivate)), // from Referer, a URL can have one
	}
}

func newHTTPClient(allowPrivate bool) *http.Client {
	transport := &http.Transport{
		Proxy:                 http.ProxyFromEnvironment,
		MaxIdleConns:          32,
		IdleConnTimeout:       90 * time.Second,
		TLSHandshakeTimeout:   15 * time.Second,
		ExpectContinueTimeout: 1 * time.Second,
	}
	if allowPrivate {
		transport.DialContext = (&net.Dialer{
			Timeout:   30 * time.Second,
			KeepAlive: 30 * time.Second,
		}).DialContext
	} else {
		transport.DialContext = restrictedDialContext
	}

	return &http.Client{
		Transport: transport,
		Timeout:   60 * time.Second,
		// Re-validate the resolved target of every redirect as a second line of
		// defence in addition to the dial-time check.
		CheckRedirect: func(req *http.Request, via []*http.Request) error {
			if len(via) >= 10 {
				return errors.New("web_fetch: stopped after 10 redirects")
			}
			if !allowPrivate {
				if err := rejectHostIfDisallowed(req.Context(), req.URL); err != nil {
					return err
				}
			}
			return nil
		},
	}
}

// restrictedDialContext resolves the remote address and refuses to connect to
// loopback, private, link-local/cloud-metadata, unspecified and multicast IPs.
func restrictedDialContext(ctx context.Context, network, addr string) (net.Conn, error) {
	host, _, err := net.SplitHostPort(addr)
	if err != nil {
		return nil, err
	}

	// Fast fail when the host is already a literal IP.
	if ip := net.ParseIP(host); ip != nil && isDisallowedIP(ip) {
		return nil, fmt.Errorf("web_fetch: blocked disallowed address %s (SSRF protection)", ip)
	}

	dialer := &net.Dialer{
		Timeout:   30 * time.Second,
		KeepAlive: 30 * time.Second,
		// Control runs against the already-resolved remote IP right before the
		// socket is connected, closing any DNS-rebinding window.
		Control: func(network, address string, _ syscall.RawConn) error {
			h, _, err := net.SplitHostPort(address)
			if err != nil {
				return err
			}
			ip := net.ParseIP(h)
			if ip == nil {
				return fmt.Errorf("web_fetch: cannot resolve dial address %q", h)
			}
			if isDisallowedIP(ip) {
				return fmt.Errorf("web_fetch: blocked disallowed address %s (SSRF protection)", ip)
			}
			return nil
		},
	}
	return dialer.DialContext(ctx, network, addr)
}

// rejectHostIfDisallowed resolves a URL host and rejects it if any resolved
// address is disallowed.
func rejectHostIfDisallowed(ctx context.Context, u *url.URL) error {
	host := u.Hostname()
	if ip := net.ParseIP(host); ip != nil {
		if isDisallowedIP(ip) {
			return fmt.Errorf("web_fetch: blocked disallowed address %s (SSRF protection)", ip)
		}
		return nil
	}
	addrs, err := net.DefaultResolver.LookupIPAddr(ctx, host)
	if err != nil {
		return fmt.Errorf("web_fetch: resolve redirect host %q: %w", host, err)
	}
	for _, a := range addrs {
		if isDisallowedIP(a.IP) {
			return fmt.Errorf("web_fetch: blocked disallowed address %s (SSRF protection)", a.IP)
		}
	}
	return nil
}

// isDisallowedIP reports whether ip falls into a blocked network range.
func isDisallowedIP(ip net.IP) bool {
	if ip == nil {
		return true
	}
	if ip.IsUnspecified() || ip.IsLoopback() || ip.IsMulticast() ||
		ip.IsLinkLocalUnicast() || ip.IsLinkLocalMulticast() || ip.IsPrivate() {
		return true
	}
	// Reject everything that is not a globally routable unicast address:
	// documentation ranges, carrier-grade NAT (100.64.0.0/10), reserved and
	// broadcast ranges.
	return !ip.IsGlobalUnicast()
}

// Fetch reads a URL and returns extracted content paged by offset/maxChars.
func (f *Fetcher) Fetch(ctx context.Context, rawURL, format string, maxChars, offset int) (model.FetchResult, error) {
	result := model.FetchResult{URL: rawURL}

	format = normalizeFormat(format)
	result.Format = format

	u, err := url.Parse(strings.TrimSpace(rawURL))
	if err != nil {
		return result, fmt.Errorf("web_fetch: invalid URL: %w", err)
	}
	scheme := strings.ToLower(u.Scheme)
	if scheme != "http" && scheme != "https" {
		return result, fmt.Errorf("web_fetch: unsupported URL scheme %q (only http/https allowed)", u.Scheme)
	}
	if u.Host == "" {
		return result, errors.New("web_fetch: URL has no host")
	}
	// Reject a clearly disallowed literal host before issuing the request.
	if !f.allowPrivate {
		if err := rejectHostIfDisallowed(ctx, u); err != nil {
			return result, err
		}
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u.String(), nil)
	if err != nil {
		return result, fmt.Errorf("web_fetch: build request: %w", err)
	}
	req.Header.Set("User-Agent", "Ratchet/1.0 (+web_fetch)")
	req.Header.Set("Accept", "text/html,application/xhtml+xml,text/plain;q=0.9,*/*;q=0.5")

	resp, err := f.client.Do(req)
	if err != nil {
		return result, fmt.Errorf("web_fetch: %w", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		body, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
		return result, fmt.Errorf("web_fetch: %s: %s", resp.Status, strings.TrimSpace(string(body)))
	}

	// Record the final URL after any redirects.
	if resp.Request != nil && resp.Request.URL != nil {
		result.URL = resp.Request.URL.String()
	}

	body, err := io.ReadAll(io.LimitReader(resp.Body, maxBodyBytes))
	if err != nil {
		return result, fmt.Errorf("web_fetch: read body: %w", err)
	}

	contentType := strings.ToLower(resp.Header.Get("Content-Type"))
	isHTML := strings.Contains(contentType, "text/html") || strings.Contains(contentType, "application/xhtml+xml")

	var full string
	if format == "raw" {
		full = string(body)
	} else if isHTML {
		doc, parseErr := parseHTML(string(body))
		if parseErr != nil {
			full = string(body)
		} else {
			result.Title = extractTitle(doc)
			root := contentRoot(doc)
			if format == "text" {
				full = renderText(root)
			} else {
				full = renderMarkdown(root)
			}
		}
	} else {
		full = string(body)
	}

	content, totalChars, truncated, nextOffset := pageContent(full, maxChars, offset)
	result.Content = content
	result.TotalChars = totalChars
	result.Truncated = truncated
	result.NextOffset = nextOffset
	return result, nil
}

func normalizeFormat(format string) string {
	format = strings.ToLower(strings.TrimSpace(format))
	switch format {
	case "markdown", "text", "raw":
		return format
	default:
		return "markdown"
	}
}

// pageContent slices full by rune count, returning the page, the total rune
// count, whether more content follows, and the offset of the next page.
func pageContent(full string, maxChars, offset int) (string, int, bool, int) {
	if maxChars <= 0 {
		maxChars = defaultMaxChars
	}
	runes := []rune(full)
	total := len(runes)

	if offset < 0 {
		offset = 0
	}
	if offset > total {
		offset = total
	}
	end := offset + maxChars
	if end > total {
		end = total
	}
	page := string(runes[offset:end])
	truncated := end < total

	nextOffset := 0
	if truncated {
		nextOffset = end
	}
	return page, total, truncated, nextOffset
}
