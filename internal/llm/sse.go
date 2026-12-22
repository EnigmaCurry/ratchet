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
	Usage *struct {
		PromptTokens     int `json:"prompt_tokens"`
		CompletionTokens int `json:"completion_tokens"`
	} `json:"usage"`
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
			return resp, ctx.Err()
		default:
		}
		if !sc.Scan() {
			if err := ctx.Err(); err != nil {
				resp.Content = contentSB.String()
				resp.ReasoningContent = reasoningSB.String()
				return resp, err
			}
			if bytesRead > maxBodyBytes {
				return model.ChatResponse{}, fmt.Errorf("llm: stream response exceeded maximum size (%d bytes)", maxBodyBytes)
			}
			if err := sc.Err(); err != nil {
				resp.Content = contentSB.String()
				resp.ReasoningContent = reasoningSB.String()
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
		// last; never let a later empty object wipe a reported count.
		if chunk.Usage != nil && chunk.Usage.PromptTokens > 0 {
			resp.PromptTokens = chunk.Usage.PromptTokens
		}
		if chunk.Usage != nil && chunk.Usage.CompletionTokens > 0 {
			resp.CompletionTokens = chunk.Usage.CompletionTokens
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

	// Assemble tool calls in ascending index order.
	idxs := make([]int, 0, len(tools))
	for i := range tools {
		idxs = append(idxs, i)
	}
	sort.Ints(idxs)
	resp.ToolCalls = make([]model.ToolCall, 0, len(idxs))
	for _, i := range idxs {
		tb := tools[i]
		resp.ToolCalls = append(resp.ToolCalls, model.ToolCall{
			ID:   tb.id,
			Type: tb.typ,
			Function: model.ToolCallFunction{
				Name:      tb.name.String(),
				Arguments: tb.args.String(),
			},
		})
	}
	return resp, nil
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
		Usage *struct {
			PromptTokens     int `json:"prompt_tokens"`
			CompletionTokens int `json:"completion_tokens"`
		} `json:"usage"`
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
	if r.Usage != nil {
		resp.PromptTokens = r.Usage.PromptTokens
		resp.CompletionTokens = r.Usage.CompletionTokens
	}
	if resp.ToolCalls == nil {
		resp.ToolCalls = []model.ToolCall{}
	}
	return resp, nil
}
