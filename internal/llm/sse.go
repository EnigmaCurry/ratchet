package llm

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"sort"
	"strings"

	"github.com/EnigmaCurry/ratchet/internal/model"
)

const (
	// Completion response caps (prevent memory exhaustion from hostile servers).
	maxCompletionBodyBytes    = 32 * 1024 * 1024 // 32 MiB raw HTTP body
	maxCompletionContentBytes = 16 * 1024 * 1024 // 16 MiB assembled content/reasoning/args
	maxCompletionToolCalls    = 256

	// Tighter response caps for one-shot TestModel probes.
	maxProbeBodyBytes    = 1 * 1024 * 1024 // 1 MiB raw HTTP body
	maxProbeContentBytes = 256 * 1024      // 256 KiB assembled text
)

type sseErrorPayload struct {
	Message string `json:"message"`
	Type    string `json:"type"`
}

type wireUsagePromptDetails struct {
	CachedTokens *int64 `json:"cached_tokens"`
}

type wireUsage struct {
	PromptTokens         int64                   `json:"prompt_tokens"`
	CompletionTokens     int64                   `json:"completion_tokens"`
	PromptTokensDetails  *wireUsagePromptDetails `json:"prompt_tokens_details"`
	PromptCacheHitTokens *int64                  `json:"prompt_cache_hit_tokens"`
	CacheReadInputTokens *int64                  `json:"cache_read_input_tokens"`
}

// wireTimings captures llama.cpp's top-level timings object on the final chunk,
// used as a fallback for cached prompt tokens when usage.prompt_tokens_details
// is absent.
type wireTimings struct {
	CacheN *int64 `json:"cache_n"`
}

func isUntrustedTokenCount(v int64) bool {
	return v < 0 || v > model.MaxReasonableTokensPerCall
}

func clampReasonableTokens(v int64) int64 {
	if v < 0 {
		return 0
	}
	if v > model.MaxReasonableTokensPerCall {
		return model.MaxReasonableTokensPerCall
	}
	return v
}

func hasUntrustedWireUsage(u *wireUsage, t *wireTimings) bool {
	if u != nil {
		if isUntrustedTokenCount(u.PromptTokens) || isUntrustedTokenCount(u.CompletionTokens) {
			return true
		}
		if u.PromptTokensDetails != nil && u.PromptTokensDetails.CachedTokens != nil && isUntrustedTokenCount(*u.PromptTokensDetails.CachedTokens) {
			return true
		}
		if u.PromptCacheHitTokens != nil && isUntrustedTokenCount(*u.PromptCacheHitTokens) {
			return true
		}
		if u.CacheReadInputTokens != nil && isUntrustedTokenCount(*u.CacheReadInputTokens) {
			return true
		}
	}
	if t != nil && t.CacheN != nil && isUntrustedTokenCount(*t.CacheN) {
		return true
	}
	return false
}

func markUsageUntrusted(resp *model.ChatResponse) {
	resp.UsageUntrusted = true
	resp.UsageReported = false
	resp.PromptTokens = 0
	resp.CompletionTokens = 0
	resp.CachedPromptTokens = nil
}

// extractCachedPromptTokens defensively reads cached prompt token counts from
// OpenAI-compatible usage variants and llama.cpp timings. Returns nil when
// absent (unknown), distinct from a reported 0. Caller validates bounds via
// hasUntrustedWireUsage first.
func extractCachedPromptTokens(u *wireUsage, t *wireTimings) *int {
	if u != nil {
		if u.PromptTokensDetails != nil && u.PromptTokensDetails.CachedTokens != nil && !isUntrustedTokenCount(*u.PromptTokensDetails.CachedTokens) {
			v := int(*u.PromptTokensDetails.CachedTokens)
			return &v
		}
		if u.PromptCacheHitTokens != nil && !isUntrustedTokenCount(*u.PromptCacheHitTokens) {
			v := int(*u.PromptCacheHitTokens)
			return &v
		}
		if u.CacheReadInputTokens != nil && !isUntrustedTokenCount(*u.CacheReadInputTokens) {
			v := int(*u.CacheReadInputTokens)
			return &v
		}
	}
	if t != nil && t.CacheN != nil && !isUntrustedTokenCount(*t.CacheN) {
		v := int(*t.CacheN)
		return &v
	}
	return nil
}

// clampCachedPromptTokens ensures cached_prompt_tokens <= prompt_tokens
// unconditionally (including when prompt_tokens == 0) and clears any untrusted
// counts.
func clampCachedPromptTokens(resp *model.ChatResponse) {
	if resp.UsageUntrusted {
		markUsageUntrusted(resp)
		return
	}
	if resp.CachedPromptTokens == nil {
		return
	}
	if isUntrustedTokenCount(int64(*resp.CachedPromptTokens)) {
		markUsageUntrusted(resp)
		return
	}
	prompt := resp.PromptTokens
	if prompt < 0 {
		prompt = 0
	}
	if *resp.CachedPromptTokens > prompt {
		v := prompt
		resp.CachedPromptTokens = &v
	}
}

type sseChunk struct {
	Error   *sseErrorPayload `json:"error"`
	Choices []struct {
		Delta struct {
			Content          *string `json:"content"`
			ReasoningContent *string `json:"reasoning_content"`
			Reasoning        *string `json:"reasoning"`
			ToolCalls        []struct {
				Index    int    `json:"index"`
				ID       string `json:"id"`
				Type     string `json:"type"`
				Function struct {
					Name      string `json:"name"`
					Arguments string `json:"arguments"`
				} `json:"function"`
			} `json:"tool_calls"`
		} `json:"delta"`
		FinishReason *string `json:"finish_reason"`
	} `json:"choices"`
	Usage   *wireUsage   `json:"usage"`
	Timings *wireTimings `json:"timings"`
}

func truncateErrorText(s string, maxChars int) string {
	s = strings.TrimSpace(s)
	if maxChars <= 0 || len(s) <= maxChars {
		return s
	}
	return s[:maxChars] + "… [truncated]"
}

// parseSSE consumes a text/event-stream body with the standard completion byte
// caps, calling onDelta for each content/reasoning delta and assembling
// tool_calls fragments by index.
func parseSSE(ctx context.Context, body io.Reader, onDelta func(model.StreamDelta)) (model.ChatResponse, error) {
	return parseSSEWithLimits(ctx, body, onDelta, maxCompletionBodyBytes, maxCompletionContentBytes)
}

type toolCallBuilder struct {
	id   string
	typ  string
	name strings.Builder
	args strings.Builder
}

func parseSSEWithLimits(ctx context.Context, body io.Reader, onDelta func(model.StreamDelta), maxBodyBytes, maxContentBytes int64) (model.ChatResponse, error) {
	if maxBodyBytes <= 0 {
		maxBodyBytes = maxCompletionBodyBytes
	}
	if maxContentBytes <= 0 {
		maxContentBytes = maxCompletionContentBytes
	}

	var resp model.ChatResponse
	var contentSB, reasoningSB strings.Builder
	tools := map[int]*toolCallBuilder{}
	var accumulatedBytes int64

	limited := io.LimitReader(body, maxBodyBytes+1)
	var bytesRead int64
	counting := &countingReader{r: limited, n: &bytesRead}

	sc := bufio.NewScanner(counting)
	maxLine := int(maxBodyBytes)
	if maxLine > 32*1024*1024 {
		maxLine = 32 * 1024 * 1024
	}
	if maxLine < 64*1024 {
		maxLine = 64 * 1024
	}
	sc.Buffer(make([]byte, 64*1024), maxLine)

	var nonSSELines []string
	var nonSSEBytes int
	sawSSEData := false

	for {
		select {
		case <-ctx.Done():
			resp.Content = contentSB.String()
			resp.ReasoningContent = reasoningSB.String()
			resp.ToolCalls = assembleToolCalls(tools)
			clampCachedPromptTokens(&resp)
			return resp, ctx.Err()
		default:
		}
		if !sc.Scan() {
			if err := ctx.Err(); err != nil {
				resp.Content = contentSB.String()
				resp.ReasoningContent = reasoningSB.String()
				resp.ToolCalls = assembleToolCalls(tools)
				clampCachedPromptTokens(&resp)
				return resp, err
			}
			if bytesRead > maxBodyBytes {
				return model.ChatResponse{}, fmt.Errorf("llm: stream response exceeded maximum size (%d bytes)", maxBodyBytes)
			}
			if err := sc.Err(); err != nil {
				resp.Content = contentSB.String()
				resp.ReasoningContent = reasoningSB.String()
				resp.ToolCalls = assembleToolCalls(tools)
				clampCachedPromptTokens(&resp)
				return resp, err
			}
			break
		}
		if bytesRead > maxBodyBytes {
			return model.ChatResponse{}, fmt.Errorf("llm: stream response exceeded maximum size (%d bytes)", maxBodyBytes)
		}
		line := sc.Text()
		if !strings.HasPrefix(line, "data:") {
			if !sawSSEData && len(nonSSELines) < 32 && nonSSEBytes < int(maxBodyBytes) && strings.TrimSpace(line) != "" && !strings.HasPrefix(line, ":") {
				nonSSELines = append(nonSSELines, line)
				nonSSEBytes += len(line) + 1
			}
			continue
		}
		sawSSEData = true
		data := strings.TrimSpace(strings.TrimPrefix(line, "data:"))
		if data == "[DONE]" {
			break
		}
		if data == "" {
			continue
		}

		var chunk sseChunk
		if err := json.Unmarshal([]byte(data), &chunk); err != nil {
			continue // ignore keep-alives / malformed comments
		}
		if chunk.Error != nil && (chunk.Error.Message != "" || chunk.Error.Type != "") {
			msg := chunk.Error.Message
			if msg == "" {
				msg = chunk.Error.Type
			}
			resp.Content = contentSB.String()
			resp.ReasoningContent = reasoningSB.String()
			resp.ToolCalls = assembleToolCalls(tools)
			clampCachedPromptTokens(&resp)
			return resp, fmt.Errorf("llm stream error: %s", truncateErrorText(msg, maxErrorMsgChars))
		}

		if len(chunk.Choices) > 0 {
			d := chunk.Choices[0].Delta
			var reasoning, content string
			if d.ReasoningContent != nil {
				reasoning = *d.ReasoningContent
			} else if d.Reasoning != nil {
				reasoning = *d.Reasoning
			}
			if d.Content != nil {
				content = *d.Content
			}
			accumulatedBytes += int64(len(reasoning) + len(content))
			if accumulatedBytes > maxContentBytes {
				return model.ChatResponse{}, fmt.Errorf("llm: stream content exceeded maximum size (%d bytes)", maxContentBytes)
			}
			if onDelta != nil && (reasoning != "" || content != "") {
				onDelta(model.StreamDelta{ContentDelta: content, ReasoningDelta: reasoning})
			}
			if reasoning != "" {
				reasoningSB.WriteString(reasoning)
			}
			if content != "" {
				contentSB.WriteString(content)
			}

			for _, tc := range d.ToolCalls {
				t := tools[tc.Index]
				if t == nil {
					if len(tools) >= maxCompletionToolCalls {
						return model.ChatResponse{}, fmt.Errorf("llm: stream exceeded maximum tool calls (%d)", maxCompletionToolCalls)
					}
					t = &toolCallBuilder{}
					tools[tc.Index] = t
				}
				if tc.ID != "" && len(tc.ID) <= 256 {
					t.id = tc.ID
				}
				if tc.Type != "" && len(tc.Type) <= 64 {
					t.typ = tc.Type
				}
				if tc.Function.Name != "" {
					accumulatedBytes += int64(len(tc.Function.Name))
					if accumulatedBytes > maxContentBytes {
						return model.ChatResponse{}, fmt.Errorf("llm: stream content exceeded maximum size (%d bytes)", maxContentBytes)
					}
					t.name.WriteString(tc.Function.Name)
				}
				if tc.Function.Arguments != "" {
					accumulatedBytes += int64(len(tc.Function.Arguments))
					if accumulatedBytes > maxContentBytes {
						return model.ChatResponse{}, fmt.Errorf("llm: stream content exceeded maximum size (%d bytes)", maxContentBytes)
					}
					t.args.WriteString(tc.Function.Arguments)
				}
			}
			if chunk.Choices[0].FinishReason != nil {
				resp.FinishReason = *chunk.Choices[0].FinishReason
			}
		}
		// Some servers send a zero usage object on every chunk and the real one
		// last; never let a later empty object wipe a reported count. Any
		// negative or out-of-range count marks usage untrusted for the whole
		// call so the router falls back to estimation.
		if !resp.UsageUntrusted {
			if hasUntrustedWireUsage(chunk.Usage, chunk.Timings) {
				markUsageUntrusted(&resp)
			} else {
				hasRealUsage := chunk.Usage != nil && (chunk.Usage.PromptTokens > 0 || chunk.Usage.CompletionTokens > 0)
				if chunk.Usage != nil && chunk.Usage.PromptTokens > 0 {
					resp.PromptTokens = int(chunk.Usage.PromptTokens)
					resp.UsageReported = true
				}
				if chunk.Usage != nil && chunk.Usage.CompletionTokens > 0 {
					resp.CompletionTokens = int(chunk.Usage.CompletionTokens)
					resp.UsageReported = true
				}
				if cached := extractCachedPromptTokens(chunk.Usage, chunk.Timings); cached != nil {
					if hasRealUsage || resp.CachedPromptTokens == nil || *cached > *resp.CachedPromptTokens {
						resp.CachedPromptTokens = cached
					}
				}
			}
		}
	}

	if !sawSSEData && len(nonSSELines) > 0 {
		raw := strings.Join(nonSSELines, "\n")
		var errEnv struct {
			Error *sseErrorPayload `json:"error"`
		}
		if json.Unmarshal([]byte(raw), &errEnv) == nil && errEnv.Error != nil && errEnv.Error.Message != "" {
			return resp, fmt.Errorf("llm upstream error: %s", truncateErrorText(errEnv.Error.Message, maxErrorMsgChars))
		}
		if nonStreamResp, err := parseNonStreamingWithLimits(strings.NewReader(raw), maxBodyBytes); err == nil &&
			(nonStreamResp.Content != "" || nonStreamResp.ReasoningContent != "" || len(nonStreamResp.ToolCalls) > 0) {
			return nonStreamResp, nil
		}
	}

	resp.Content = contentSB.String()
	resp.ReasoningContent = reasoningSB.String()
	resp.ToolCalls = assembleToolCalls(tools)
	clampCachedPromptTokens(&resp)
	return resp, nil
}

func assembleToolCalls(tools map[int]*toolCallBuilder) []model.ToolCall {
	if len(tools) == 0 {
		return []model.ToolCall{}
	}
	idxs := make([]int, 0, len(tools))
	for i := range tools {
		idxs = append(idxs, i)
	}
	sort.Ints(idxs)
	out := make([]model.ToolCall, 0, len(idxs))
	for _, i := range idxs {
		tb := tools[i]
		out = append(out, model.ToolCall{
			ID:   tb.id,
			Type: tb.typ,
			Function: model.ToolCallFunction{
				Name:      tb.name.String(),
				Arguments: tb.args.String(),
			},
		})
	}
	return out
}

type countingReader struct {
	r io.Reader
	n *int64
}

func (c *countingReader) Read(p []byte) (int, error) {
	n, err := c.r.Read(p)
	*c.n += int64(n)
	return n, err
}

// parseNonStreaming parses a single application/json completion response with
// the standard completion size cap.
func parseNonStreaming(body io.Reader) (model.ChatResponse, error) {
	return parseNonStreamingWithLimits(body, maxCompletionBodyBytes)
}

func parseNonStreamingWithLimits(body io.Reader, maxBodyBytes int64) (model.ChatResponse, error) {
	if maxBodyBytes <= 0 {
		maxBodyBytes = maxCompletionBodyBytes
	}
	data, err := io.ReadAll(io.LimitReader(body, maxBodyBytes+1))
	if err != nil {
		return model.ChatResponse{}, err
	}
	if int64(len(data)) > maxBodyBytes {
		return model.ChatResponse{}, fmt.Errorf("llm: response body exceeded maximum size (%d bytes)", maxBodyBytes)
	}
	var r struct {
		Error   *sseErrorPayload `json:"error"`
		Choices []struct {
			Message struct {
				Content          string           `json:"content"`
				ReasoningContent string           `json:"reasoning_content"`
				Reasoning        string           `json:"reasoning"`
				ToolCalls        []model.ToolCall `json:"tool_calls"`
			} `json:"message"`
			FinishReason string `json:"finish_reason"`
		} `json:"choices"`
		Usage   *wireUsage   `json:"usage"`
		Timings *wireTimings `json:"timings"`
	}
	if err := json.Unmarshal(data, &r); err != nil {
		return model.ChatResponse{}, err
	}
	if r.Error != nil && (r.Error.Message != "" || r.Error.Type != "") {
		msg := r.Error.Message
		if msg == "" {
			msg = r.Error.Type
		}
		return model.ChatResponse{}, fmt.Errorf("llm upstream error: %s", truncateErrorText(msg, maxErrorMsgChars))
	}

	var resp model.ChatResponse
	if len(r.Choices) > 0 {
		m := r.Choices[0].Message
		resp.Content = m.Content
		resp.ReasoningContent = m.ReasoningContent
		if resp.ReasoningContent == "" {
			resp.ReasoningContent = m.Reasoning
		}
		resp.ToolCalls = m.ToolCalls
		resp.FinishReason = r.Choices[0].FinishReason
	}
	if hasUntrustedWireUsage(r.Usage, r.Timings) {
		markUsageUntrusted(&resp)
	} else {
		if r.Usage != nil {
			resp.PromptTokens = int(r.Usage.PromptTokens)
			resp.CompletionTokens = int(r.Usage.CompletionTokens)
			if r.Usage.PromptTokens > 0 || r.Usage.CompletionTokens > 0 {
				resp.UsageReported = true
			}
		}
		if cached := extractCachedPromptTokens(r.Usage, r.Timings); cached != nil {
			resp.CachedPromptTokens = cached
		}
	}
	clampCachedPromptTokens(&resp)
	if resp.ToolCalls == nil {
		resp.ToolCalls = []model.ToolCall{}
	}
	return resp, nil
}
