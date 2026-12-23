// Package llm implements the token-authenticated OpenAI-compatible streaming
// client for bifrost / llama.cpp with a priority slot scheduler (Section 5.1).
package llm

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptrace"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/EnigmaCurry/ratchet/internal/model"
	"github.com/EnigmaCurry/ratchet/internal/secrets"
)

// activeCallTracker guards a sync.WaitGroup with a mutex and closed flag so
// TryAdd is strictly mutually exclusive with CloseAndWait: once CloseAndWait
// sets closed=true under mu, no future TryAdd can ever call wg.Add(1).
// Lock order: Router.mu -> Client.mu -> activeCallTracker.mu (leaf lock).
type activeCallTracker struct {
	mu     sync.Mutex
	closed bool
	wg     sync.WaitGroup
}

func (t *activeCallTracker) TryAdd() bool {
	if t == nil {
		return true
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.closed {
		return false
	}
	t.wg.Add(1)
	return true
}

func (t *activeCallTracker) Done() {
	if t == nil {
		return
	}
	t.wg.Done()
}

// CloseAndWait prevents any further TryAdd calls and waits up to timeout for
// already-admitted calls to finish.
func (t *activeCallTracker) CloseAndWait(timeout time.Duration) bool {
	if t == nil {
		return true
	}
	t.mu.Lock()
	t.closed = true
	t.mu.Unlock()

	done := make(chan struct{})
	go func() {
		t.wg.Wait()
		close(done)
	}()
	if timeout <= 0 {
		<-done
		return true
	}
	timer := time.NewTimer(timeout)
	defer timer.Stop()
	select {
	case <-done:
		return true
	case <-timer.C:
		return false
	}
}

// Client is an OpenAI-compatible streaming completion client bounded by a
// priority slot scheduler.
type Client struct {
	baseURL          string
	apiKey           string
	headers          map[string]string
	defaultModel     string
	maxConcurrent    int
	defaultMaxTokens int
	httpc            *http.Client
	// noStreamOptions is set once the upstream rejects stream_options, so
	// later requests leave it out instead of failing and retrying each time.
	noStreamOptions atomic.Bool

	mu         sync.Mutex
	cond       *sync.Cond
	closed     bool
	seq        uint64
	heap       jobHeap
	act        int
	ownTracker activeCallTracker
	tracker    *activeCallTracker
	vclock     map[model.Priority]uint64
	userFinish map[model.Priority]map[string]uint64
}

type job struct {
	priority       model.Priority
	fairTag        uint64
	userID         string
	arrival        uint64
	canceled       bool
	popped         bool
	ctx            context.Context
	req            model.ChatRequest
	beforeDispatch func(context.Context) error
	afterDispatch  func(model.ChatRequest, model.ChatResponse, time.Duration, error)
	onDrop         func()
	onDelta        func(model.StreamDelta)
	resultCh       chan jobResult
}

type jobResult struct {
	resp model.ChatResponse
	err  error
}

// NewClient constructs a Client. maxConcurrent defaults to 1; defaultMaxTokens
// defaults to 16384.
func NewClient(baseURL, apiKey, defaultModel string, maxConcurrent, defaultMaxTokens int) *Client {
	return newClientWithOptions(baseURL, apiKey, nil, defaultModel, maxConcurrent, defaultMaxTokens, &http.Client{})
}

func newClientWithOptions(baseURL, apiKey string, headers map[string]string, defaultModel string, maxConcurrent, defaultMaxTokens int, httpc *http.Client) *Client {
	return newClientWithTracker(baseURL, apiKey, headers, defaultModel, maxConcurrent, defaultMaxTokens, httpc, nil)
}

func newClientWithTracker(baseURL, apiKey string, headers map[string]string, defaultModel string, maxConcurrent, defaultMaxTokens int, httpc *http.Client, tracker *activeCallTracker) *Client {
	if maxConcurrent < 1 {
		maxConcurrent = 1
	}
	if defaultMaxTokens <= 0 {
		defaultMaxTokens = 16384
	}
	if httpc == nil {
		httpc = &http.Client{}
	}
	token := normalizeAPIKeyToken(apiKey)
	var hdrCopy map[string]string
	if len(headers) > 0 {
		hdrCopy = make(map[string]string, len(headers))
		for k, v := range headers {
			hdrCopy[k] = v
		}
	}
	c := &Client{
		baseURL:          strings.TrimRight(baseURL, "/"),
		apiKey:           token,
		headers:          hdrCopy,
		defaultModel:     defaultModel,
		maxConcurrent:    maxConcurrent,
		defaultMaxTokens: defaultMaxTokens,
		httpc:            httpc,
		tracker:          tracker,
		vclock:           map[model.Priority]uint64{},
		userFinish:       map[model.Priority]map[string]uint64{},
	}
	if c.tracker == nil {
		c.tracker = &c.ownTracker
	}
	c.cond = sync.NewCond(&c.mu)
	go c.schedulerLoop()
	return c
}

// closeScheduler stops the scheduler loop and cancels any queued waiters
// without blocking on HTTP transport teardown. Callers holding Router.mu may
// call closeScheduler directly (strict lock order: Router.mu -> Client.mu ->
// activeCallTracker.mu; Client never acquires Router.mu).
func (c *Client) closeScheduler() {
	if c == nil {
		return
	}
	c.mu.Lock()
	if c.closed {
		c.mu.Unlock()
		return
	}
	c.closed = true
	var drops []func()
	for c.heap.Len() > 0 {
		j := heapPop(&c.heap)
		if !j.canceled {
			j.canceled = true
			if j.onDrop != nil {
				drops = append(drops, j.onDrop)
			}
			j.resultCh <- jobResult{err: context.Canceled}
		}
	}
	c.mu.Unlock()
	c.cond.Broadcast()
	for _, fn := range drops {
		fn()
	}
}

// Close stops the scheduler loop once in-flight requests finish, cancels any
// queued waiters, and closes idle HTTP connections.
func (c *Client) Close() {
	if c == nil {
		return
	}
	c.closeScheduler()
	if c.httpc != nil {
		c.httpc.CloseIdleConnections()
	}
}

var _ model.LLMClient = (*Client)(nil)

// CompleteStream schedules the request according to priority and streams the
// completion, calling onDelta for each content/reasoning delta.
func (c *Client) CompleteStream(ctx context.Context, req model.ChatRequest, onDelta func(model.StreamDelta)) (model.ChatResponse, error) {
	return c.completeStreamWithPreCheck(ctx, req, nil, onDelta)
}

func (c *Client) completeStreamWithPreCheck(ctx context.Context, req model.ChatRequest, beforeDispatch func(context.Context) error, onDelta func(model.StreamDelta)) (model.ChatResponse, error) {
	return c.completeStreamWithHooks(ctx, req, beforeDispatch, nil, onDelta)
}

func (c *Client) completeStreamWithHooks(ctx context.Context, req model.ChatRequest, beforeDispatch func(context.Context) error, afterDispatch func(model.ChatRequest, model.ChatResponse, time.Duration, error), onDelta func(model.StreamDelta)) (model.ChatResponse, error) {
	return c.completeStreamWithLifecycle(ctx, req, beforeDispatch, afterDispatch, nil, onDelta)
}

func (c *Client) completeStreamWithLifecycle(ctx context.Context, req model.ChatRequest, beforeDispatch func(context.Context) error, afterDispatch func(model.ChatRequest, model.ChatResponse, time.Duration, error), onDrop func(), onDelta func(model.StreamDelta)) (model.ChatResponse, error) {
	userID := strings.TrimSpace(req.UserID)
	if userID == "" {
		userID = "_default"
	}
	j := &job{
		priority:       req.Priority,
		userID:         userID,
		req:            req,
		ctx:            ctx,
		beforeDispatch: beforeDispatch,
		afterDispatch:  afterDispatch,
		onDrop:         onDrop,
		onDelta:        onDelta,
		resultCh:       make(chan jobResult, 1),
	}

	c.mu.Lock()
	if c.closed {
		c.mu.Unlock()
		if onDrop != nil {
			onDrop()
		}
		return model.ChatResponse{}, context.Canceled
	}
	c.seq++
	j.arrival = c.seq
	byUser := c.userFinish[j.priority]
	if byUser == nil {
		byUser = map[string]uint64{}
		c.userFinish[j.priority] = byUser
	}
	start := c.vclock[j.priority]
	if last := byUser[userID]; last > start {
		start = last
	}
	j.fairTag = start
	byUser[userID] = start + 1
	heapPush(&c.heap, j)
	c.mu.Unlock()
	c.cond.Broadcast()

	select {
	case r := <-j.resultCh:
		return r.resp, r.err
	case <-ctx.Done():
		c.mu.Lock()
		wasCanceled := j.canceled
		j.canceled = true
		popped := j.popped
		c.mu.Unlock()
		c.cond.Broadcast()
		// If the job was never popped into runAndRelease (and not already
		// drained by closeScheduler), invoke onDrop now so any pre-acquired
		// budget reservation is released immediately. If already popped,
		// runAndRelease owns calling onDrop (on preCheck error) or afterDispatch.
		if !popped && !wasCanceled && onDrop != nil {
			onDrop()
		}
		return model.ChatResponse{}, ctx.Err()
	}
}

func (c *Client) schedulerLoop() {
	c.mu.Lock()
	defer c.mu.Unlock()
	for {
		if c.closed {
			return
		}
		for c.act < c.maxConcurrent {
			if c.closed {
				return
			}
			j := c.popPendingLocked()
			if j == nil {
				break
			}
			if !c.tracker.TryAdd() {
				dropFn := j.onDrop
				sendCancel := !j.canceled
				j.canceled = true
				c.mu.Unlock()
				if dropFn != nil {
					dropFn()
				}
				if sendCancel {
					j.resultCh <- jobResult{err: context.Canceled}
				}
				c.mu.Lock()
				continue
			}
			c.act++
			c.mu.Unlock()
			go c.runAndRelease(j)
			c.mu.Lock()
		}
		if c.closed {
			return
		}
		c.cond.Wait()
	}
}

func (c *Client) popPendingLocked() *job {
	for c.heap.Len() > 0 {
		j := heapPop(&c.heap)
		if !j.canceled {
			j.popped = true
			if j.fairTag > c.vclock[j.priority] {
				c.vclock[j.priority] = j.fairTag
			}
			return j
		}
	}
	return nil
}

func (c *Client) runAndRelease(j *job) {
	defer c.tracker.Done()
	var resp model.ChatResponse
	var err error
	if j.beforeDispatch != nil {
		err = j.beforeDispatch(j.ctx)
	}
	if err != nil {
		if j.onDrop != nil {
			j.onDrop()
		}
	} else {
		start := time.Now()
		var sentReq model.ChatRequest
		resp, sentReq, err = c.runStream(j.ctx, j.req, j.onDelta)
		dur := time.Since(start)
		if j.afterDispatch != nil {
			j.afterDispatch(sentReq, resp, dur, err)
		}
	}
	j.resultCh <- jobResult{resp: resp, err: err}

	c.mu.Lock()
	c.act--
	c.mu.Unlock()
	c.cond.Broadcast()
}

// --- HTTP / streaming ------------------------------------------------------

type wireContentPart struct {
	Type     string        `json:"type"`
	Text     string        `json:"text,omitempty"`
	ImageURL *wireImageURL `json:"image_url,omitempty"`
}

type wireImageURL struct {
	URL string `json:"url"`
}

type wireChatMessage struct {
	Role             string           `json:"role"`
	Content          any              `json:"content"`
	ReasoningContent string           `json:"reasoning_content,omitempty"`
	ToolCalls        []model.ToolCall `json:"tool_calls,omitempty"`
	ToolCallID       string           `json:"tool_call_id,omitempty"`
}

type requestBody struct {
	Model           string                 `json:"model"`
	Messages        []wireChatMessage      `json:"messages"`
	Stream          bool                   `json:"stream"`
	StreamOptions   *streamOptions         `json:"stream_options,omitempty"`
	MaxTokens       int                    `json:"max_tokens"`
	Temperature     *float64               `json:"temperature,omitempty"`
	Tools           []model.ToolDefinition `json:"tools,omitempty"`
	ReasoningEffort string                 `json:"reasoning_effort,omitempty"`
}

// streamOptions asks an OpenAI-compatible server to end the stream with a
// usage chunk, so the compactor can see the real prompt size. Servers that
// ignore it simply send no usage, and the compactor falls back to its estimate.
type streamOptions struct {
	IncludeUsage bool `json:"include_usage"`
}

func toWireMessages(msgs []model.ChatMessage) []wireChatMessage {
	out := make([]wireChatMessage, 0, len(msgs))
	for _, m := range msgs {
		wm := wireChatMessage{
			Role:             m.Role,
			Content:          m.Content,
			ReasoningContent: m.ReasoningContent,
			ToolCalls:        m.ToolCalls,
			ToolCallID:       m.ToolCallID,
		}
		if len(m.ImageURLs) > 0 {
			parts := make([]wireContentPart, 0, 1+len(m.ImageURLs))
			if m.Content != "" {
				parts = append(parts, wireContentPart{Type: "text", Text: m.Content})
			}
			for _, u := range m.ImageURLs {
				parts = append(parts, wireContentPart{
					Type:     "image_url",
					ImageURL: &wireImageURL{URL: u},
				})
			}
			wm.Content = parts
		}
		out = append(out, wm)
	}
	return out
}

func (c *Client) runStream(ctx context.Context, req model.ChatRequest, onDelta func(model.StreamDelta)) (model.ChatResponse, model.ChatRequest, error) {
	cur := req
	resp, err := c.runStreamOnce(ctx, cur, onDelta)
	if err != nil && !c.noStreamOptions.Load() && isUnsupportedStreamOptionsErr(err) {
		c.noStreamOptions.Store(true)
		resp, err = c.runStreamOnce(ctx, cur, onDelta)
	}
	if err != nil && cur.ReasoningEffort != "" && isUnsupportedReasoningEffortErr(err) {
		cur.ReasoningEffort = ""
		resp, err = c.runStreamOnce(ctx, cur, onDelta)
	}
	if err != nil && hasImageURLs(cur.Messages) && isUnsupportedImageErr(err) {
		origErr := err.Error()
		cur.Messages = stripImageURLsForFallback(cur.Messages, briefErr(origErr))
		resp, err = c.runStreamOnce(ctx, cur, onDelta)
		if err == nil {
			resp.VisionFallbackError = origErr
		}
	}
	return resp, cur, err
}

// isUnsupportedStreamOptionsErr reports an upstream 400/422 that names
// stream_options, from a server that does not accept the usage request.
func isUnsupportedStreamOptionsErr(err error) bool {
	if err == nil {
		return false
	}
	s := strings.ToLower(err.Error())
	return (strings.Contains(s, "stream_options") || strings.Contains(s, "include_usage")) &&
		(strings.Contains(s, "400") || strings.Contains(s, "422"))
}

func isUnsupportedReasoningEffortErr(err error) bool {
	if err == nil {
		return false
	}
	s := strings.ToLower(err.Error())
	return strings.Contains(s, "reasoning_effort") &&
		(strings.Contains(s, "400") || strings.Contains(s, "422") || strings.Contains(s, "unsupported") || strings.Contains(s, "unknown") || strings.Contains(s, "extra") || strings.Contains(s, "unrecognized"))
}

func hasImageURLs(msgs []model.ChatMessage) bool {
	for _, m := range msgs {
		if len(m.ImageURLs) > 0 {
			return true
		}
	}
	return false
}

func isUnsupportedImageErr(err error) bool {
	if err == nil {
		return false
	}
	s := strings.ToLower(err.Error())
	if !strings.Contains(s, "400") && !strings.Contains(s, "422") && !strings.Contains(s, "500") {
		return false
	}
	if strings.Contains(s, "image_url") ||
		strings.Contains(s, "multimodal") ||
		strings.Contains(s, "mmproj") ||
		strings.Contains(s, "mtmd") ||
		strings.Contains(s, "vision") ||
		strings.Contains(s, "clip") ||
		strings.Contains(s, "image") {
		return true
	}
	// A "content must be a string/array" complaint also indicates the endpoint
	// rejected the multimodal content serialization.
	return strings.Contains(s, "content") && (strings.Contains(s, "string") || strings.Contains(s, "array"))
}

// briefErr collapses an error string to a single line of at most 240 chars.
func briefErr(s string) string {
	s = strings.Join(strings.Fields(s), " ")
	if len(s) > 240 {
		s = s[:240]
	}
	return s
}

func stripImageURLsForFallback(msgs []model.ChatMessage, briefErr string) []model.ChatMessage {
	out := make([]model.ChatMessage, len(msgs))
	copy(out, msgs)
	lastIdx := -1
	for i := range out {
		if len(out[i].ImageURLs) > 0 {
			out[i].ImageURLs = nil
			lastIdx = i
		}
	}
	if lastIdx >= 0 {
		out[lastIdx].Content += "\n\n[System notice: Upstream model endpoint rejected multimodal image input (" + briefErr + "). Tell the user in 1-2 sentences that vision (mmproj) is not enabled on the active model endpoint. Do NOT run bash or python scripts or install packages to inspect the image unless the user explicitly asks for code-based file processing.]"
	}
	return out
}

// requestWriteSettle bounds how long a cancelled call waits for the transport to
// say how its request write ended. The answer normally follows at once. It stays
// out while the write is stuck in the kernel, or for good if the cancel coincides
// with a failed HTTP/2 header write (see requestWrite.sent).
const requestWriteSettle = time.Second

// requestWrite follows one HTTP call through httptrace to tell whether the
// whole request was written to the wire.
type requestWrite struct {
	mu   sync.Mutex
	done chan struct{} // open while a write is in progress; nil before it starts
	ok   bool          // headers and body were written without error
}

func (w *requestWrite) trace() *httptrace.ClientTrace {
	return &httptrace.ClientTrace{
		GetConn: func(string) {
			// Reset on each transport connection attempt so a transport-level
			// retry (e.g. HTTP/2 REFUSED_STREAM) is judged afresh.
			w.mu.Lock()
			defer w.mu.Unlock()
			w.done, w.ok = nil, false
		},
		WroteHeaders: func() {
			w.mu.Lock()
			defer w.mu.Unlock()
			w.done = make(chan struct{})
		},
		WroteRequest: func(info httptrace.WroteRequestInfo) {
			w.mu.Lock()
			defer w.mu.Unlock()
			w.ok = info.Err == nil
			if w.done != nil {
				close(w.done)
				w.done = nil
			}
		},
	}
}

// sent reports whether the whole request was written. Call it once the HTTP
// call has failed, with that call's context.
//
// Over HTTP/2 a cancelled call returns while another goroutine may still be
// writing: the upstream can hold the complete request before WroteRequest has
// run, so a write in progress is waited for. If the headers were not out yet,
// the transport no longer completes the body.
//
// A call that failed without its context ending has nothing to wait for: the
// transport returns only after its write goroutine is done. Waiting would be
// wrong there, as a failed HTTP/2 header write fires WroteHeaders but never
// WroteRequest. (An http.Client.Timeout would end the call without ending ctx;
// the router's clients set none.)
func (w *requestWrite) sent(ctx context.Context) bool {
	w.mu.Lock()
	done := w.done
	w.mu.Unlock()
	if done != nil && ctx.Err() != nil {
		timer := time.NewTimer(requestWriteSettle)
		defer timer.Stop()
		select {
		case <-done:
		case <-timer.C:
		}
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.ok
}

func (c *Client) runStreamOnce(ctx context.Context, req model.ChatRequest, onDelta func(model.StreamDelta)) (model.ChatResponse, error) {
	modelName := req.Model
	if modelName == "" {
		modelName = c.defaultModel
	}
	maxTokens := req.MaxTokens
	if maxTokens <= 0 {
		maxTokens = c.defaultMaxTokens
	}
	messages := coalesceLeadingSystemMessages(req.Messages)

	body := requestBody{
		Model:           modelName,
		Messages:        toWireMessages(messages),
		Stream:          true,
		MaxTokens:       maxTokens,
		Temperature:     req.Temperature,
		Tools:           req.Tools,
		ReasoningEffort: req.ReasoningEffort,
	}
	if !c.noStreamOptions.Load() {
		body.StreamOptions = &streamOptions{IncludeUsage: true}
	}
	payload, err := json.Marshal(body)
	if err != nil {
		return model.ChatResponse{}, fmt.Errorf("llm: marshal request: %w", err)
	}

	var write requestWrite
	traceCtx := httptrace.WithClientTrace(ctx, write.trace())
	httpReq, err := http.NewRequestWithContext(traceCtx, http.MethodPost, c.baseURL+"/chat/completions", bytes.NewReader(payload))
	if err != nil {
		return model.ChatResponse{}, err
	}
	httpReq.Header.Set("Content-Type", "application/json")
	applyEndpointHeaders(httpReq, c.apiKey, c.headers)

	resp, err := c.httpc.Do(httpReq)
	if err != nil {
		// Record estimated spend only once the request headers and body have
		// been written to the wire (WroteRequest with nil error). A call
		// cancelled before dispatch, during dial/TLS, or while writing the
		// request records nothing; once the body has been sent, cancellation or
		// drop before response headers conservatively records estimated prompt
		// spend since the upstream model may already be evaluating it.
		if write.sent(ctx) {
			return model.ChatResponse{ReachedEndpoint: true}, c.scrubErr(err)
		}
		return model.ChatResponse{}, c.scrubErr(err)
	}
	defer resp.Body.Close()

	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return model.ChatResponse{}, c.scrubErr(formatUpstreamHTTPError(resp.Status, resp.Body))
	}

	ct := resp.Header.Get("Content-Type")
	if strings.Contains(ct, "application/json") {
		cr, perr := parseNonStreaming(resp.Body)
		cr.ReachedEndpoint = true
		return cr, c.scrubErr(perr)
	}
	cr, perr := parseSSE(ctx, resp.Body, onDelta)
	cr.ReachedEndpoint = true
	return cr, c.scrubErr(perr)
}

func (c *Client) scrubErr(err error) error {
	if err == nil {
		return nil
	}
	vals := collectSecretValues(c.apiKey, c.headers)
	if len(vals) == 0 {
		return err
	}
	orig := err.Error()
	clean := secrets.ScrubSecrets(orig, vals...)
	if clean == orig {
		return err
	}
	return fmt.Errorf("%s", clean)
}

const (
	maxUpstreamBodyBytes = 512 * 1024
	maxErrorMsgChars     = 1200
	maxBodySnippetChars  = 600
)

// upstreamErrorObj decodes the OpenAI/Bifrost `"error"` object. `Code` is kept
// as raw JSON so a numeric (500), string ("500"), or null code never breaks
// unmarshalling.
type upstreamErrorObj struct {
	Message string          `json:"message"`
	Type    string          `json:"type"`
	Code    json.RawMessage `json:"code"`
}

// formatUpstreamHTTPError turns a non-2xx HTTP body into a compact, human-safe
// error. It reads up to 512 KB (so a large Bifrost `extra_fields.raw_request`
// still yields the real `"error"` object) and never returns tens of KB of raw
// request echo in the error string.
func formatUpstreamHTTPError(status string, body io.Reader) error {
	raw, _ := io.ReadAll(io.LimitReader(body, maxUpstreamBodyBytes+1))
	truncated := len(raw) > maxUpstreamBodyBytes
	if truncated {
		raw = raw[:maxUpstreamBodyBytes]
	}

	if msg, errType := extractUpstreamErrorMessage(raw); msg != "" {
		return upstreamErr(status, errType, msg)
	}

	// Fallback for non-JSON or truncated >512 KB bodies: the `"error"` object
	// is often complete before the huge `"extra_fields"`, so extract it directly.
	if msg := extractErrorMessageFromRaw(raw); msg != "" {
		return upstreamErr(status, "", msg)
	}

	snippet := strings.Join(strings.Fields(string(raw)), " ")
	if len(snippet) > maxBodySnippetChars {
		snippet = snippet[:maxBodySnippetChars] + "… [truncated]"
	}
	return fmt.Errorf("llm: upstream %s: %s", status, snippet)
}

func upstreamErr(status, errType, msg string) error {
	if len(msg) > maxErrorMsgChars {
		msg = msg[:maxErrorMsgChars]
	}
	if errType != "" {
		return fmt.Errorf("llm: upstream %s (%s): %s", status, errType, msg)
	}
	return fmt.Errorf("llm: upstream %s: %s", status, msg)
}

// extractUpstreamErrorMessage parses a complete JSON error envelope, ignoring
// unknown fields such as `extra_fields` / `raw_request`.
func extractUpstreamErrorMessage(raw []byte) (string, string) {
	var env struct {
		Error   json.RawMessage `json:"error"`
		Message string          `json:"message"`
		Detail  string          `json:"detail"`
	}
	if err := json.Unmarshal(raw, &env); err != nil {
		return "", ""
	}
	if len(env.Error) > 0 {
		trimmed := strings.TrimSpace(string(env.Error))
		switch {
		case strings.HasPrefix(trimmed, "{"):
			var eo upstreamErrorObj
			if err := json.Unmarshal(env.Error, &eo); err != nil {
				return "", ""
			}
			return strings.TrimSpace(eo.Message), strings.TrimSpace(eo.Type)
		case strings.HasPrefix(trimmed, `"`):
			var s string
			if err := json.Unmarshal(env.Error, &s); err != nil {
				return "", ""
			}
			return strings.TrimSpace(s), ""
		}
		return "", ""
	}
	if strings.TrimSpace(env.Message) != "" {
		return strings.TrimSpace(env.Message), ""
	}
	if strings.TrimSpace(env.Detail) != "" {
		return strings.TrimSpace(env.Detail), ""
	}
	return "", ""
}

// extractErrorMessageFromRaw recovers `"error": {... "message": "..."}` from a
// body that is not valid JSON (e.g. truncated mid-`extra_fields`). It decodes
// the balanced `"error"` sub-object, so braces inside message strings are safe.
func extractErrorMessageFromRaw(raw []byte) string {
	keyIdx := bytes.Index(raw, []byte(`"error"`))
	if keyIdx < 0 {
		return ""
	}
	rest := raw[keyIdx+len(`"error"`):]
	braceIdx := bytes.IndexByte(rest, '{')
	if braceIdx < 0 {
		// `"error": "string"` shape.
		quoteIdx := bytes.IndexByte(rest, '"')
		if quoteIdx < 0 {
			return ""
		}
		s, ok := decodeJSONString(rest[quoteIdx:])
		if !ok {
			return ""
		}
		return strings.TrimSpace(s)
	}
	obj := findBalancedObject(rest[braceIdx:])
	if obj == nil {
		return ""
	}
	var eo upstreamErrorObj
	if err := json.Unmarshal(obj, &eo); err != nil {
		return ""
	}
	return strings.TrimSpace(eo.Message)
}

// findBalancedObject returns the shortest JSON object starting at s[0]=='{',
// respecting string literals and escapes, or nil when unbalanced (truncated).
func findBalancedObject(s []byte) []byte {
	depth := 0
	inStr := false
	esc := false
	for i := 0; i < len(s); i++ {
		c := s[i]
		if inStr {
			if esc {
				esc = false
			} else if c == '\\' {
				esc = true
			} else if c == '"' {
				inStr = false
			}
			continue
		}
		switch c {
		case '"':
			inStr = true
		case '{':
			depth++
		case '}':
			depth--
			if depth == 0 {
				return s[:i+1]
			}
		}
	}
	return nil
}

// decodeJSONString decodes a `"..."` JSON string literal (s[0]=='"') and returns
// (value, true) on success, or ("", false) when the literal is unterminated.
func decodeJSONString(s []byte) (string, bool) {
	if len(s) == 0 || s[0] != '"' {
		return "", false
	}
	var out []byte
	for i := 1; i < len(s); i++ {
		c := s[i]
		if c == '\\' {
			if i+1 >= len(s) {
				return "", false
			}
			i++
			out = append(out, '\\', s[i])
			continue
		}
		if c == '"' {
			var v string
			if err := json.Unmarshal(append(append([]byte{'"'}, out...), '"'), &v); err != nil {
				return "", false
			}
			return v, true
		}
		out = append(out, c)
	}
	return "", false
}

// coalesceLeadingSystemMessages folds consecutive leading role=="system"
// messages into one system message so llama.cpp Jinja templates (e.g. Qwen)
// never reject multi-system prompts when a compaction checkpoint is active.
func coalesceLeadingSystemMessages(msgs []model.ChatMessage) []model.ChatMessage {
	if len(msgs) < 2 || msgs[0].Role != "system" || msgs[1].Role != "system" {
		return msgs
	}
	var sys strings.Builder
	sys.WriteString(msgs[0].Content)
	i := 1
	for i < len(msgs) && msgs[i].Role == "system" {
		sys.WriteString("\n\n---\n\n")
		sys.WriteString(msgs[i].Content)
		i++
	}
	out := make([]model.ChatMessage, 0, 1+len(msgs)-i)
	out = append(out, model.ChatMessage{Role: "system", Content: sys.String()})
	out = append(out, msgs[i:]...)
	return out
}
