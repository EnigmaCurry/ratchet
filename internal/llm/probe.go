package llm

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"image"
	"image/color"
	"image/png"
	"io"
	"net/http"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/EnigmaCurry/ratchet/internal/model"
	"github.com/EnigmaCurry/ratchet/internal/secrets"
)

// ProbeEndpointConfig specifies the connection parameters for DiscoverModels,
// TestEndpoint, and TestModel.
type ProbeEndpointConfig struct {
	APIType         string
	BaseURL         string
	APIKey          string
	Headers         map[string]string
	Policy          URLPolicy
	ReasoningEffort string
}

// DiscoveredModel describes one model entry parsed from GET {base_url}/models.
type DiscoveredModel struct {
	ID            string `json:"id"`
	ContextWindow int    `json:"context_window,omitempty"`
}

// DiscoverResult is returned by DiscoverModels.
type DiscoverResult struct {
	Models    []DiscoveredModel `json:"models"`
	Supported bool              `json:"supported"`
	Note      string            `json:"note,omitempty"`
}

// EndpointTestResult is returned by TestEndpoint.
type EndpointTestResult struct {
	OK         bool   `json:"ok"`
	Reachable  bool   `json:"reachable"`
	StatusCode int    `json:"status_code,omitempty"`
	LatencyMS  int64  `json:"latency_ms"`
	ModelCount int    `json:"model_count,omitempty"`
	Note       string `json:"note,omitempty"`
	Error      string `json:"error,omitempty"`
}

// CompletionCheckResult captures the streaming completion sub-probe outcome.
type CompletionCheckResult struct {
	OK            bool   `json:"ok"`
	Skipped       bool   `json:"skipped,omitempty"`
	LatencyMS     int64  `json:"latency_ms,omitempty"`
	TTFTMS        int64  `json:"ttft_ms,omitempty"`
	Streaming     bool   `json:"streaming,omitempty"`
	UsageReported bool   `json:"usage_reported,omitempty"`
	ReasoningSeen bool   `json:"reasoning_seen,omitempty"`
	Error         string `json:"error,omitempty"`
}

// ToolsCheckResult captures the two-turn tool-calling round-trip sub-probe outcome.
type ToolsCheckResult struct {
	OK        bool   `json:"ok"`
	Skipped   bool   `json:"skipped,omitempty"`
	LatencyMS int64  `json:"latency_ms,omitempty"`
	Error     string `json:"error,omitempty"`
}

// VisionCheckResult captures the optional vision sub-probe outcome.
type VisionCheckResult struct {
	OK        bool   `json:"ok"`
	Skipped   bool   `json:"skipped,omitempty"`
	LatencyMS int64  `json:"latency_ms,omitempty"`
	Error     string `json:"error,omitempty"`
}

// ModelTestChecks groups per-capability check results.
type ModelTestChecks struct {
	Completion CompletionCheckResult `json:"completion"`
	Tools      ToolsCheckResult      `json:"tools"`
	Vision     VisionCheckResult     `json:"vision"`
}

// ModelTestResult is returned by TestModel.
type ModelTestResult struct {
	Status   string          `json:"status"` // "ok" | "partial" | "error"
	TestedAt time.Time       `json:"tested_at"`
	Checks   ModelTestChecks `json:"checks"`
	Error    string          `json:"error,omitempty"`
}

const (
	discoverTimeout        = 10 * time.Second
	endpointTestTimeout    = 10 * time.Second
	modelTestTotalTimeout  = 35 * time.Second
	completionProbeTimeout = 12 * time.Second
	toolsProbeTimeout      = 15 * time.Second
	visionProbeTimeout     = 12 * time.Second
	maxModelsBodyBytes     = 4 * 1024 * 1024
	maxDiscoveredModels    = 2000
)

func collectSecretValues(apiKey string, headers map[string]string) []string {
	vals := make([]string, 0, 1+len(headers))
	if apiKey != "" {
		vals = append(vals, apiKey)
	}
	for _, v := range headers {
		if v != "" {
			vals = append(vals, v)
		}
	}
	return vals
}

func scrubProbeText(s string, apiKey string, headers map[string]string) string {
	if s == "" {
		return ""
	}
	scrubbed := secrets.ScrubSecrets(s, collectSecretValues(apiKey, headers)...)
	return truncateErrorText(scrubbed, maxErrorMsgChars)
}

func scrubProbeErr(err error, apiKey string, headers map[string]string) string {
	if err == nil {
		return ""
	}
	return scrubProbeText(err.Error(), apiKey, headers)
}

func scrubModelTestResult(res *ModelTestResult, apiKey string, headers map[string]string) {
	if res == nil {
		return
	}
	res.Error = scrubProbeText(res.Error, apiKey, headers)
	res.Checks.Completion.Error = scrubProbeText(res.Checks.Completion.Error, apiKey, headers)
	res.Checks.Tools.Error = scrubProbeText(res.Checks.Tools.Error, apiKey, headers)
	res.Checks.Vision.Error = scrubProbeText(res.Checks.Vision.Error, apiKey, headers)
}

func applyEndpointHeaders(req *http.Request, apiKey string, headers map[string]string) {
	for k, v := range headers {
		name := strings.TrimSpace(k)
		if name == "" {
			continue
		}
		// Never allow custom headers to override Host or Content-Length.
		if strings.EqualFold(name, "Host") || strings.EqualFold(name, "Content-Length") {
			continue
		}
		req.Header.Set(name, v)
	}
	token := normalizeAPIKeyToken(apiKey)
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
}

func normalizeAPIKeyToken(apiKey string) string {
	token := strings.TrimSpace(apiKey)
	if len(token) >= 7 && strings.EqualFold(token[:7], "bearer ") {
		token = strings.TrimSpace(token[7:])
	}
	return token
}

func parseModelsList(raw []byte) ([]DiscoveredModel, bool, error) {
	type modelEntry struct {
		ID               string `json:"id"`
		Name             string `json:"name"`
		ContextLength    int    `json:"context_length"`
		MaxContextLength int    `json:"max_context_length"`
		ContextWindow    int    `json:"context_window"`
		Meta             struct {
			NCtxTrain int `json:"n_ctx_train"`
		} `json:"meta"`
	}
	var env struct {
		Data   []modelEntry `json:"data"`
		Models []modelEntry `json:"models"`
	}
	if err := json.Unmarshal(raw, &env); err != nil {
		return nil, false, err
	}
	src := env.Data
	if len(src) == 0 && len(env.Models) > 0 {
		src = env.Models
	}
	capHint := len(src)
	if capHint > maxDiscoveredModels {
		capHint = maxDiscoveredModels
	}
	seen := make(map[string]struct{}, capHint)
	out := make([]DiscoveredModel, 0, capHint)
	truncated := false
	for _, item := range src {
		id := strings.TrimSpace(item.ID)
		if id == "" {
			id = strings.TrimSpace(item.Name)
		}
		if id == "" {
			continue
		}
		if _, dup := seen[id]; dup {
			continue
		}
		if len(out) >= maxDiscoveredModels {
			truncated = true
			break
		}
		seen[id] = struct{}{}
		ctxWin := item.ContextLength
		if ctxWin <= 0 {
			ctxWin = item.ContextWindow
		}
		if ctxWin <= 0 {
			ctxWin = item.MaxContextLength
		}
		if ctxWin <= 0 {
			ctxWin = item.Meta.NCtxTrain
		}
		out = append(out, DiscoveredModel{ID: id, ContextWindow: ctxWin})
	}
	sort.Slice(out, func(i, j int) bool { return out[i].ID < out[j].ID })
	return out, truncated, nil
}

// DiscoverModels queries GET {base_url}/models on an OpenAI-compatible
// endpoint using the SSRF-enforcing HTTP client.
func DiscoverModels(ctx context.Context, cfg ProbeEndpointConfig) (DiscoverResult, error) {
	baseURL, err := ValidateEndpointURL(ctx, cfg.BaseURL, cfg.Policy)
	if err != nil {
		return DiscoverResult{}, err
	}
	tctx, cancel := context.WithTimeout(ctx, discoverTimeout)
	defer cancel()

	httpc := NewProbeHTTPClient(cfg.Policy, discoverTimeout)
	defer httpc.CloseIdleConnections()
	req, err := http.NewRequestWithContext(tctx, http.MethodGet, baseURL+"/models", nil)
	if err != nil {
		return DiscoverResult{}, fmt.Errorf("llm: build discover request: %w", err)
	}
	req.Header.Set("Accept", "application/json")
	applyEndpointHeaders(req, cfg.APIKey, cfg.Headers)

	resp, err := httpc.Do(req)
	if err != nil {
		return DiscoverResult{}, fmt.Errorf("%s", scrubProbeErr(err, cfg.APIKey, cfg.Headers))
	}
	defer resp.Body.Close()

	if resp.StatusCode == http.StatusNotFound || resp.StatusCode == http.StatusMethodNotAllowed {
		return DiscoverResult{
			Models:    []DiscoveredModel{},
			Supported: false,
			Note:      "/models is not supported by this endpoint; enter a model ID manually",
		}, nil
	}
	if resp.StatusCode == http.StatusUnauthorized || resp.StatusCode == http.StatusForbidden {
		upErr := formatUpstreamHTTPError(resp.Status, resp.Body)
		return DiscoverResult{}, fmt.Errorf("authentication failed: %s", scrubProbeErr(upErr, cfg.APIKey, cfg.Headers))
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		upErr := formatUpstreamHTTPError(resp.Status, resp.Body)
		return DiscoverResult{}, fmt.Errorf("%s", scrubProbeErr(upErr, cfg.APIKey, cfg.Headers))
	}

	raw, err := io.ReadAll(io.LimitReader(resp.Body, maxModelsBodyBytes))
	if err != nil {
		return DiscoverResult{}, fmt.Errorf("llm: read models response: %s", scrubProbeErr(err, cfg.APIKey, cfg.Headers))
	}
	models, truncated, err := parseModelsList(raw)
	if err != nil {
		return DiscoverResult{}, fmt.Errorf("llm: parse /models JSON: %s", scrubProbeErr(err, cfg.APIKey, cfg.Headers))
	}
	var note string
	if truncated {
		note = fmt.Sprintf("Showing first %d models returned by /models; enter other model IDs manually.", maxDiscoveredModels)
	}
	return DiscoverResult{
		Models:    models,
		Supported: true,
		Note:      note,
	}, nil
}

// TestEndpoint checks reachability and authentication against GET {base_url}/models.
func TestEndpoint(ctx context.Context, cfg ProbeEndpointConfig) EndpointTestResult {
	start := time.Now()
	baseURL, err := ValidateEndpointURL(ctx, cfg.BaseURL, cfg.Policy)
	if err != nil {
		return EndpointTestResult{
			OK:        false,
			Reachable: false,
			LatencyMS: time.Since(start).Milliseconds(),
			Error:     scrubProbeErr(err, cfg.APIKey, cfg.Headers),
		}
	}
	tctx, cancel := context.WithTimeout(ctx, endpointTestTimeout)
	defer cancel()

	httpc := NewProbeHTTPClient(cfg.Policy, endpointTestTimeout)
	defer httpc.CloseIdleConnections()
	req, err := http.NewRequestWithContext(tctx, http.MethodGet, baseURL+"/models", nil)
	if err != nil {
		return EndpointTestResult{
			OK:        false,
			Reachable: false,
			LatencyMS: time.Since(start).Milliseconds(),
			Error:     scrubProbeErr(err, cfg.APIKey, cfg.Headers),
		}
	}
	req.Header.Set("Accept", "application/json")
	applyEndpointHeaders(req, cfg.APIKey, cfg.Headers)

	resp, err := httpc.Do(req)
	latency := time.Since(start).Milliseconds()
	if err != nil {
		return EndpointTestResult{
			OK:        false,
			Reachable: false,
			LatencyMS: latency,
			Error:     scrubProbeErr(err, cfg.APIKey, cfg.Headers),
		}
	}
	defer resp.Body.Close()

	if resp.StatusCode == http.StatusUnauthorized || resp.StatusCode == http.StatusForbidden {
		upErr := formatUpstreamHTTPError(resp.Status, resp.Body)
		return EndpointTestResult{
			OK:         false,
			Reachable:  true,
			StatusCode: resp.StatusCode,
			LatencyMS:  latency,
			Error:      "Authentication failed: " + scrubProbeErr(upErr, cfg.APIKey, cfg.Headers),
		}
	}
	if resp.StatusCode == http.StatusNotFound || resp.StatusCode == http.StatusMethodNotAllowed {
		return EndpointTestResult{
			OK:         true,
			Reachable:  true,
			StatusCode: resp.StatusCode,
			LatencyMS:  latency,
			Note:       "/models not supported by this endpoint; test a model directly",
		}
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		upErr := formatUpstreamHTTPError(resp.Status, resp.Body)
		return EndpointTestResult{
			OK:         false,
			Reachable:  true,
			StatusCode: resp.StatusCode,
			LatencyMS:  latency,
			Error:      scrubProbeErr(upErr, cfg.APIKey, cfg.Headers),
		}
	}

	raw, err := io.ReadAll(io.LimitReader(resp.Body, maxModelsBodyBytes))
	if err != nil {
		return EndpointTestResult{
			OK:         false,
			Reachable:  true,
			StatusCode: resp.StatusCode,
			LatencyMS:  latency,
			Error:      scrubProbeErr(err, cfg.APIKey, cfg.Headers),
		}
	}
	models, _, perr := parseModelsList(raw)
	if perr != nil {
		return EndpointTestResult{
			OK:         true,
			Reachable:  true,
			StatusCode: resp.StatusCode,
			LatencyMS:  latency,
			Note:       "Endpoint reachable (non-standard /models response)",
		}
	}
	return EndpointTestResult{
		OK:         true,
		Reachable:  true,
		StatusCode: resp.StatusCode,
		LatencyMS:  latency,
		ModelCount: len(models),
	}
}

// TestModel runs sequential capability probes (streaming completion, two-turn
// tool-calling round-trip, and optional vision) against modelID on cfg.
func TestModel(ctx context.Context, cfg ProbeEndpointConfig, modelID string, includeVision bool) ModelTestResult {
	now := time.Now().UTC()
	res := ModelTestResult{
		Status:   model.LLMTestStatusError,
		TestedAt: now,
		Checks: ModelTestChecks{
			Tools:  ToolsCheckResult{Skipped: true},
			Vision: VisionCheckResult{Skipped: true},
		},
	}

	modelID = strings.TrimSpace(modelID)
	if modelID == "" {
		res.Error = "model_id must not be empty"
		res.Checks.Completion.Error = res.Error
		return res
	}
	baseURL, err := ValidateEndpointURL(ctx, cfg.BaseURL, cfg.Policy)
	if err != nil {
		msg := scrubProbeErr(err, cfg.APIKey, cfg.Headers)
		res.Error = msg
		res.Checks.Completion.Error = msg
		return res
	}

	totalCtx, totalCancel := context.WithTimeout(ctx, modelTestTotalTimeout)
	defer totalCancel()

	httpc := NewProbeHTTPClient(cfg.Policy, 0)
	defer httpc.CloseIdleConnections()
	probeClient := &probeInvoker{
		baseURL:         baseURL,
		apiKey:          cfg.APIKey,
		headers:         cfg.Headers,
		httpc:           httpc,
		reasoningEffort: strings.TrimSpace(cfg.ReasoningEffort),
	}

	// 1. Streaming completion probe.
	comp := runCompletionProbe(totalCtx, probeClient, modelID)
	res.Checks.Completion = comp
	if !comp.OK {
		res.Status = model.LLMTestStatusError
		res.Error = comp.Error
		scrubModelTestResult(&res, cfg.APIKey, cfg.Headers)
		return res
	}

	// 2. Two-turn tool-calling round-trip probe.
	tools := runToolsProbe(totalCtx, probeClient, modelID)
	res.Checks.Tools = tools

	// 3. Optional vision probe.
	if includeVision {
		vis := runVisionProbe(totalCtx, probeClient, modelID)
		res.Checks.Vision = vis
	}

	if tools.OK && (res.Checks.Vision.Skipped || res.Checks.Vision.OK) {
		res.Status = model.LLMTestStatusOK
	} else {
		res.Status = model.LLMTestStatusPartial
		var parts []string
		if !tools.OK && tools.Error != "" {
			parts = append(parts, "tool calling failed: "+tools.Error)
		}
		if !res.Checks.Vision.Skipped && !res.Checks.Vision.OK && res.Checks.Vision.Error != "" {
			parts = append(parts, "vision failed: "+res.Checks.Vision.Error)
		}
		res.Error = strings.Join(parts, "; ")
	}
	scrubModelTestResult(&res, cfg.APIKey, cfg.Headers)
	return res
}

type probeInvoker struct {
	baseURL         string
	apiKey          string
	headers         map[string]string
	httpc           *http.Client
	reasoningEffort string
	noStreamOptions bool
}

func (p *probeInvoker) call(ctx context.Context, req model.ChatRequest, onDelta func(model.StreamDelta)) (model.ChatResponse, bool, error) {
	resp, streamed, err := p.callOnce(ctx, req, onDelta)
	if err != nil && !p.noStreamOptions && isUnsupportedStreamOptionsErr(err) {
		p.noStreamOptions = true
		resp, streamed, err = p.callOnce(ctx, req, onDelta)
	}
	if err != nil {
		return model.ChatResponse{}, streamed, fmt.Errorf("%s", scrubProbeErr(err, p.apiKey, p.headers))
	}
	return resp, streamed, nil
}

func (p *probeInvoker) callOnce(ctx context.Context, req model.ChatRequest, onDelta func(model.StreamDelta)) (model.ChatResponse, bool, error) {
	maxTokens := req.MaxTokens
	if maxTokens <= 0 {
		maxTokens = 64
	}
	effort := strings.TrimSpace(req.ReasoningEffort)
	if effort == "" {
		effort = p.reasoningEffort
	}
	body := requestBody{
		Model:           req.Model,
		Messages:        toWireMessages(coalesceLeadingSystemMessages(req.Messages)),
		Stream:          true,
		MaxTokens:       maxTokens,
		Temperature:     req.Temperature,
		ReasoningEffort: effort,
		Tools:           req.Tools,
	}
	if !p.noStreamOptions {
		body.StreamOptions = &streamOptions{IncludeUsage: true}
	}
	payload, err := json.Marshal(body)
	if err != nil {
		return model.ChatResponse{}, false, fmt.Errorf("llm: marshal request: %w", err)
	}
	httpReq, err := http.NewRequestWithContext(ctx, http.MethodPost, p.baseURL+"/chat/completions", bytes.NewReader(payload))
	if err != nil {
		return model.ChatResponse{}, false, err
	}
	httpReq.Header.Set("Content-Type", "application/json")
	applyEndpointHeaders(httpReq, p.apiKey, p.headers)

	resp, err := p.httpc.Do(httpReq)
	if err != nil {
		return model.ChatResponse{}, false, err
	}
	defer resp.Body.Close()

	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return model.ChatResponse{}, false, formatUpstreamHTTPError(resp.Status, resp.Body)
	}
	ct := resp.Header.Get("Content-Type")
	if strings.Contains(ct, "application/json") {
		cr, perr := parseNonStreamingWithLimits(resp.Body, maxProbeBodyBytes)
		return cr, false, perr
	}
	sawDelta := false
	cr, perr := parseSSEWithLimits(ctx, resp.Body, func(d model.StreamDelta) {
		if d.ContentDelta != "" || d.ReasoningDelta != "" {
			sawDelta = true
		}
		if onDelta != nil {
			onDelta(d)
		}
	}, maxProbeBodyBytes, maxProbeContentBytes)
	return cr, sawDelta, perr
}

func runCompletionProbe(parent context.Context, p *probeInvoker, modelID string) CompletionCheckResult {
	ctx, cancel := context.WithTimeout(parent, completionProbeTimeout)
	defer cancel()

	start := time.Now()
	var ttft int64
	gotFirst := false
	resp, streamed, err := p.call(ctx, model.ChatRequest{
		Model:     modelID,
		MaxTokens: 32,
		Messages: []model.ChatMessage{
			{Role: "user", Content: "Reply with only the word OK."},
		},
	}, func(d model.StreamDelta) {
		if !gotFirst && (d.ContentDelta != "" || d.ReasoningDelta != "") {
			gotFirst = true
			ttft = time.Since(start).Milliseconds()
		}
	})
	latency := time.Since(start).Milliseconds()
	if err != nil {
		return CompletionCheckResult{
			OK:        false,
			LatencyMS: latency,
			Error:     err.Error(),
		}
	}
	if strings.TrimSpace(resp.Content) == "" && strings.TrimSpace(resp.ReasoningContent) == "" {
		return CompletionCheckResult{
			OK:            false,
			LatencyMS:     latency,
			TTFTMS:        ttft,
			Streaming:     streamed,
			UsageReported: resp.PromptTokens > 0 || resp.CompletionTokens > 0,
			Error:         "model returned an empty completion",
		}
	}
	return CompletionCheckResult{
		OK:            true,
		LatencyMS:     latency,
		TTFTMS:        ttft,
		Streaming:     streamed,
		UsageReported: resp.PromptTokens > 0 || resp.CompletionTokens > 0,
		ReasoningSeen: strings.TrimSpace(resp.ReasoningContent) != "",
	}
}

func runToolsProbe(parent context.Context, p *probeInvoker, modelID string) ToolsCheckResult {
	ctx, cancel := context.WithTimeout(parent, toolsProbeTimeout)
	defer cancel()

	start := time.Now()
	toolDef := model.ToolDefinition{
		Type: "function",
		Function: model.ToolFunctionSchema{
			Name:        "ratchet_test_ping",
			Description: "Connectivity test tool that echoes the provided value.",
			Parameters: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"value": map[string]any{
						"type":        "string",
						"description": "Short value to echo back.",
					},
				},
				"required": []string{"value"},
			},
		},
	}

	turn1Msgs := []model.ChatMessage{
		{Role: "user", Content: `Call the ratchet_test_ping tool with value="pong". Do not reply with plain text before calling the tool.`},
	}
	resp1, _, err := p.call(ctx, model.ChatRequest{
		Model:     modelID,
		MaxTokens: 256,
		Messages:  turn1Msgs,
		Tools:     []model.ToolDefinition{toolDef},
	}, nil)
	if err != nil {
		return ToolsCheckResult{
			OK:        false,
			LatencyMS: time.Since(start).Milliseconds(),
			Error:     "turn 1: " + err.Error(),
		}
	}
	if len(resp1.ToolCalls) == 0 {
		return ToolsCheckResult{
			OK:        false,
			LatencyMS: time.Since(start).Milliseconds(),
			Error:     "model did not emit a tool call for ratchet_test_ping",
		}
	}
	tc := resp1.ToolCalls[0]
	if tc.Function.Name != "ratchet_test_ping" {
		gotName := truncateErrorText(scrubProbeText(tc.Function.Name, p.apiKey, p.headers), 128)
		return ToolsCheckResult{
			OK:        false,
			LatencyMS: time.Since(start).Milliseconds(),
			Error:     fmt.Sprintf("model called unexpected tool %q instead of ratchet_test_ping", gotName),
		}
	}
	var parsedArgs map[string]any
	if err := json.Unmarshal([]byte(tc.Function.Arguments), &parsedArgs); err != nil {
		return ToolsCheckResult{
			OK:        false,
			LatencyMS: time.Since(start).Milliseconds(),
			Error:     fmt.Sprintf("tool call arguments are not valid JSON: %s", scrubProbeErr(err, p.apiKey, p.headers)),
		}
	}
	callID := strings.TrimSpace(tc.ID)
	if callID == "" {
		callID = "call_ratchet_ping_1"
		tc.ID = callID
	}
	if tc.Type == "" {
		tc.Type = "function"
	}

	// Turn 2: feed tool result back to verify Jinja/template continuation works.
	turn2Msgs := []model.ChatMessage{
		turn1Msgs[0],
		{
			Role:             "assistant",
			Content:          resp1.Content,
			ReasoningContent: resp1.ReasoningContent,
			ToolCalls:        []model.ToolCall{tc},
		},
		{
			Role:       "tool",
			ToolCallID: callID,
			Content:    "pong",
		},
	}
	resp2, _, err := p.call(ctx, model.ChatRequest{
		Model:     modelID,
		MaxTokens: 64,
		Messages:  turn2Msgs,
		Tools:     []model.ToolDefinition{toolDef},
	}, nil)
	latency := time.Since(start).Milliseconds()
	if err != nil {
		return ToolsCheckResult{
			OK:        false,
			LatencyMS: latency,
			Error:     "turn 2 (tool result continuation): " + err.Error(),
		}
	}
	if strings.TrimSpace(resp2.Content) == "" && strings.TrimSpace(resp2.ReasoningContent) == "" && len(resp2.ToolCalls) == 0 {
		return ToolsCheckResult{
			OK:        false,
			LatencyMS: latency,
			Error:     "turn 2 returned an empty response after tool result",
		}
	}
	return ToolsCheckResult{
		OK:        true,
		LatencyMS: latency,
	}
}

var (
	redProbePNGOnce sync.Once
	redProbePNGURL  string
)

func testRedPNGDataURL() string {
	redProbePNGOnce.Do(func() {
		img := image.NewRGBA(image.Rect(0, 0, 16, 16))
		red := color.RGBA{R: 220, G: 20, B: 20, A: 255}
		for y := 0; y < 16; y++ {
			for x := 0; x < 16; x++ {
				img.SetRGBA(x, y, red)
			}
		}
		var buf bytes.Buffer
		_ = png.Encode(&buf, img)
		redProbePNGURL = "data:image/png;base64," + base64.StdEncoding.EncodeToString(buf.Bytes())
	})
	return redProbePNGURL
}

func runVisionProbe(parent context.Context, p *probeInvoker, modelID string) VisionCheckResult {
	ctx, cancel := context.WithTimeout(parent, visionProbeTimeout)
	defer cancel()

	start := time.Now()
	resp, _, err := p.call(ctx, model.ChatRequest{
		Model:     modelID,
		MaxTokens: 32,
		Messages: []model.ChatMessage{
			{
				Role:      "user",
				Content:   "What single color is this image? Reply with one word.",
				ImageURLs: []string{testRedPNGDataURL()},
			},
		},
	}, nil)
	latency := time.Since(start).Milliseconds()
	if err != nil {
		return VisionCheckResult{
			OK:        false,
			LatencyMS: latency,
			Error:     err.Error(),
		}
	}
	if resp.VisionFallbackError != "" {
		return VisionCheckResult{
			OK:        false,
			LatencyMS: latency,
			Error:     resp.VisionFallbackError,
		}
	}
	if strings.TrimSpace(resp.Content) == "" && strings.TrimSpace(resp.ReasoningContent) == "" {
		return VisionCheckResult{
			OK:        false,
			LatencyMS: latency,
			Error:     "vision probe returned an empty response",
		}
	}
	return VisionCheckResult{
		OK:        true,
		LatencyMS: latency,
	}
}
