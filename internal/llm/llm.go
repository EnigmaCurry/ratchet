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
	"strings"
	"sync"

	"github.com/EnigmaCurry/ratchet/internal/model"
)

// Client is an OpenAI-compatible streaming completion client bounded by a
// priority slot scheduler.
type Client struct {
	baseURL          string
	apiKey           string
	defaultModel     string
	maxConcurrent    int
	defaultMaxTokens int
	httpc            *http.Client

	mu   sync.Mutex
	cond *sync.Cond
	seq  uint64
	heap jobHeap
	act  int
}

type job struct {
	priority model.Priority
	arrival  uint64
	canceled bool
	ctx      context.Context
	req      model.ChatRequest
	onDelta  func(model.StreamDelta)
	resultCh chan jobResult
}

type jobResult struct {
	resp model.ChatResponse
	err  error
}

// NewClient constructs a Client. maxConcurrent defaults to 1; defaultMaxTokens
// defaults to 8192.
func NewClient(baseURL, apiKey, defaultModel string, maxConcurrent, defaultMaxTokens int) *Client {
	if maxConcurrent < 1 {
		maxConcurrent = 1
	}
	if defaultMaxTokens <= 0 {
		defaultMaxTokens = 8192
	}
	token := strings.TrimSpace(apiKey)
	if len(token) >= 7 && strings.EqualFold(token[:7], "bearer ") {
		token = strings.TrimSpace(token[7:])
	}
	c := &Client{
		baseURL:          strings.TrimRight(baseURL, "/"),
		apiKey:           token,
		defaultModel:     defaultModel,
		maxConcurrent:    maxConcurrent,
		defaultMaxTokens: defaultMaxTokens,
		httpc:            &http.Client{},
	}
	c.cond = sync.NewCond(&c.mu)
	go c.schedulerLoop()
	return c
}

var _ model.LLMClient = (*Client)(nil)

// CompleteStream schedules the request according to priority and streams the
// completion, calling onDelta for each content/reasoning delta.
func (c *Client) CompleteStream(ctx context.Context, req model.ChatRequest, onDelta func(model.StreamDelta)) (model.ChatResponse, error) {
	j := &job{
		priority: req.Priority,
		req:      req,
		ctx:      ctx,
		onDelta:  onDelta,
		resultCh: make(chan jobResult, 1),
	}

	c.mu.Lock()
	c.seq++
	j.arrival = c.seq
	heapPush(&c.heap, j)
	c.mu.Unlock()
	c.cond.Broadcast()

	select {
	case r := <-j.resultCh:
		return r.resp, r.err
	case <-ctx.Done():
		c.mu.Lock()
		j.canceled = true
		c.mu.Unlock()
		c.cond.Broadcast()
		return model.ChatResponse{}, ctx.Err()
	}
}

func (c *Client) schedulerLoop() {
	c.mu.Lock()
	defer c.mu.Unlock()
	for {
		for c.act < c.maxConcurrent {
			j := c.popPendingLocked()
			if j == nil {
				break
			}
			c.act++
			c.mu.Unlock()
			go c.runAndRelease(j)
			c.mu.Lock()
		}
		c.cond.Wait()
	}
}

func (c *Client) popPendingLocked() *job {
	for c.heap.Len() > 0 {
		j := heapPop(&c.heap)
		if !j.canceled {
			return j
		}
	}
	return nil
}

func (c *Client) runAndRelease(j *job) {
	resp, err := c.runStream(j.ctx, j.req, j.onDelta)
	j.resultCh <- jobResult{resp: resp, err: err}

	c.mu.Lock()
	c.act--
	c.mu.Unlock()
	c.cond.Broadcast()
}

// --- HTTP / streaming ------------------------------------------------------

type requestBody struct {
	Model           string                 `json:"model"`
	Messages        []model.ChatMessage    `json:"messages"`
	Stream          bool                   `json:"stream"`
	MaxTokens       int                    `json:"max_tokens"`
	Temperature     *float64               `json:"temperature,omitempty"`
	Tools           []model.ToolDefinition `json:"tools,omitempty"`
	ReasoningEffort string                 `json:"reasoning_effort,omitempty"`
}

func (c *Client) runStream(ctx context.Context, req model.ChatRequest, onDelta func(model.StreamDelta)) (model.ChatResponse, error) {
	resp, err := c.runStreamOnce(ctx, req, onDelta)
	if err != nil && req.ReasoningEffort != "" && isUnsupportedReasoningEffortErr(err) {
		retryReq := req
		retryReq.ReasoningEffort = ""
		return c.runStreamOnce(ctx, retryReq, onDelta)
	}
	return resp, err
}

func isUnsupportedReasoningEffortErr(err error) bool {
	if err == nil {
		return false
	}
	s := strings.ToLower(err.Error())
	return strings.Contains(s, "reasoning_effort") &&
		(strings.Contains(s, "400") || strings.Contains(s, "422") || strings.Contains(s, "unsupported") || strings.Contains(s, "unknown") || strings.Contains(s, "extra") || strings.Contains(s, "unrecognized"))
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
	if messages == nil {
		messages = []model.ChatMessage{}
	}

	body := requestBody{
		Model:           modelName,
		Messages:        messages,
		Stream:          true,
		MaxTokens:       maxTokens,
		Temperature:     req.Temperature,
		Tools:           req.Tools,
		ReasoningEffort: req.ReasoningEffort,
	}
	payload, err := json.Marshal(body)
	if err != nil {
		return model.ChatResponse{}, fmt.Errorf("llm: marshal request: %w", err)
	}

	httpReq, err := http.NewRequestWithContext(ctx, http.MethodPost, c.baseURL+"/chat/completions", bytes.NewReader(payload))
	if err != nil {
		return model.ChatResponse{}, err
	}
	httpReq.Header.Set("Content-Type", "application/json")
	if c.apiKey != "" {
		httpReq.Header.Set("Authorization", "Bearer "+c.apiKey)
	}

	resp, err := c.httpc.Do(httpReq)
	if err != nil {
		return model.ChatResponse{}, err
	}
	defer resp.Body.Close()

	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		b, _ := io.ReadAll(io.LimitReader(resp.Body, 64*1024))
		return model.ChatResponse{}, fmt.Errorf("llm: upstream %s: %s", resp.Status, strings.TrimSpace(string(b)))
	}

	ct := resp.Header.Get("Content-Type")
	if strings.Contains(ct, "application/json") {
		return parseNonStreaming(resp.Body)
	}
	return parseSSE(ctx, resp.Body, onDelta)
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
