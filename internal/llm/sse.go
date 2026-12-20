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

// parseSSE consumes a text/event-stream body, calling onDelta for each
// content/reasoning delta and assembling tool_calls fragments by index.
func parseSSE(ctx context.Context, body io.Reader, onDelta func(model.StreamDelta)) (model.ChatResponse, error) {
	var resp model.ChatResponse
	tools := map[int]*model.ToolCall{}

	sc := bufio.NewScanner(body)
	// Generous buffer so tool-call JSON chunks >64 KB never fail.
	sc.Buffer(make([]byte, 64*1024), 32*1024*1024)

	var nonSSELines []string
	sawSSEData := false

	for {
		select {
		case <-ctx.Done():
			return resp, ctx.Err()
		default:
		}
		if !sc.Scan() {
			if err := ctx.Err(); err != nil {
				return resp, err
			}
			if err := sc.Err(); err != nil {
				return resp, err
			}
			break
		}
		line := sc.Text()
		if !strings.HasPrefix(line, "data:") {
			if !sawSSEData && len(nonSSELines) < 32 && strings.TrimSpace(line) != "" && !strings.HasPrefix(line, ":") {
				nonSSELines = append(nonSSELines, line)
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
			return resp, fmt.Errorf("llm stream error: %s", msg)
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
			if onDelta != nil && (reasoning != "" || content != "") {
				onDelta(model.StreamDelta{ContentDelta: content, ReasoningDelta: reasoning})
			}
			resp.ReasoningContent += reasoning
			resp.Content += content

			for _, tc := range d.ToolCalls {
				t := tools[tc.Index]
				if t == nil {
					t = &model.ToolCall{}
					tools[tc.Index] = t
				}
				if tc.ID != "" {
					t.ID = tc.ID
				}
				if tc.Type != "" {
					t.Type = tc.Type
				}
				if tc.Function.Name != "" {
					t.Function.Name += tc.Function.Name
				}
				if tc.Function.Arguments != "" {
					t.Function.Arguments += tc.Function.Arguments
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
			return resp, fmt.Errorf("llm upstream error: %s", errEnv.Error.Message)
		}
		if nonStreamResp, err := parseNonStreaming(strings.NewReader(raw)); err == nil &&
			(nonStreamResp.Content != "" || nonStreamResp.ReasoningContent != "" || len(nonStreamResp.ToolCalls) > 0) {
			return nonStreamResp, nil
		}
	}

	// Assemble tool calls in ascending index order.
	idxs := make([]int, 0, len(tools))
	for i := range tools {
		idxs = append(idxs, i)
	}
	sort.Ints(idxs)
	resp.ToolCalls = make([]model.ToolCall, 0, len(idxs))
	for _, i := range idxs {
		resp.ToolCalls = append(resp.ToolCalls, *tools[i])
	}
	return resp, nil
}

// parseNonStreaming parses a single application/json completion response.
func parseNonStreaming(body io.Reader) (model.ChatResponse, error) {
	data, err := io.ReadAll(body)
	if err != nil {
		return model.ChatResponse{}, err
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
		return model.ChatResponse{}, fmt.Errorf("llm upstream error: %s", msg)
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
