package llm

import (
	"context"
	"strings"
	"testing"

	"github.com/EnigmaCurry/ratchet/internal/model"
)

func TestParseSSEUsageCachedTokenShapes(t *testing.T) {
	t.Run("openai prompt_tokens_details cached_tokens positive", func(t *testing.T) {
		stream := strings.Join([]string{
			`data: {"choices":[{"delta":{"content":"hello"}}],"usage":{"prompt_tokens":0,"completion_tokens":0}}`,
			`data: {"choices":[{"delta":{"content":" world"},"finish_reason":"stop"}]}`,
			`data: {"choices":[],"usage":{"prompt_tokens":1200,"completion_tokens":45,"prompt_tokens_details":{"cached_tokens":900}}}`,
			`data: [DONE]`,
		}, "\n\n") + "\n\n"

		resp, err := parseSSE(context.Background(), strings.NewReader(stream), nil)
		if err != nil {
			t.Fatalf("parseSSE: %v", err)
		}
		if !resp.UsageReported {
			t.Fatalf("expected UsageReported=true")
		}
		if resp.PromptTokens != 1200 || resp.CompletionTokens != 45 {
			t.Fatalf("got prompt=%d completion=%d, want 1200/45", resp.PromptTokens, resp.CompletionTokens)
		}
		if resp.CachedPromptTokens == nil || *resp.CachedPromptTokens != 900 {
			t.Fatalf("got cached=%v, want 900", resp.CachedPromptTokens)
		}
	})

	t.Run("openai explicit zero cached_tokens distinct from absent", func(t *testing.T) {
		stream := strings.Join([]string{
			`data: {"choices":[{"delta":{"content":"ok"},"finish_reason":"stop"}]}`,
			`data: {"choices":[],"usage":{"prompt_tokens":200,"completion_tokens":10,"prompt_tokens_details":{"cached_tokens":0}}}`,
			`data: [DONE]`,
		}, "\n\n") + "\n\n"

		resp, err := parseSSE(context.Background(), strings.NewReader(stream), nil)
		if err != nil {
			t.Fatalf("parseSSE: %v", err)
		}
		if resp.CachedPromptTokens == nil {
			t.Fatalf("expected non-nil CachedPromptTokens=0 when explicitly reported")
		}
		if *resp.CachedPromptTokens != 0 {
			t.Fatalf("got cached=%d, want 0", *resp.CachedPromptTokens)
		}
	})

	t.Run("absent cached tokens yields nil unknown", func(t *testing.T) {
		stream := strings.Join([]string{
			`data: {"choices":[{"delta":{"content":"ok"},"finish_reason":"stop"}]}`,
			`data: {"choices":[],"usage":{"prompt_tokens":200,"completion_tokens":10}}`,
			`data: [DONE]`,
		}, "\n\n") + "\n\n"

		resp, err := parseSSE(context.Background(), strings.NewReader(stream), nil)
		if err != nil {
			t.Fatalf("parseSSE: %v", err)
		}
		if !resp.UsageReported {
			t.Fatalf("expected UsageReported=true")
		}
		if resp.CachedPromptTokens != nil {
			t.Fatalf("expected nil CachedPromptTokens when absent, got %d", *resp.CachedPromptTokens)
		}
	})

	t.Run("llama.cpp timings.cache_n fallback", func(t *testing.T) {
		stream := strings.Join([]string{
			`data: {"choices":[{"delta":{"content":"done"},"finish_reason":"stop"}],"usage":{"prompt_tokens":1500,"completion_tokens":30},"timings":{"cache_n":1100,"prompt_n":400,"predicted_n":30}}`,
			`data: [DONE]`,
		}, "\n\n") + "\n\n"

		resp, err := parseSSE(context.Background(), strings.NewReader(stream), nil)
		if err != nil {
			t.Fatalf("parseSSE: %v", err)
		}
		if resp.PromptTokens != 1500 || resp.CompletionTokens != 30 {
			t.Fatalf("got prompt=%d completion=%d, want 1500/30", resp.PromptTokens, resp.CompletionTokens)
		}
		if resp.CachedPromptTokens == nil || *resp.CachedPromptTokens != 1100 {
			t.Fatalf("got cached=%v, want 1100", resp.CachedPromptTokens)
		}
	})

	t.Run("deepseek prompt_cache_hit_tokens and anthropic cache_read_input_tokens", func(t *testing.T) {
		s1 := `data: {"choices":[],"usage":{"prompt_tokens":500,"completion_tokens":20,"prompt_cache_hit_tokens":320}}` + "\n\ndata: [DONE]\n\n"
		r1, err := parseSSE(context.Background(), strings.NewReader(s1), nil)
		if err != nil || r1.CachedPromptTokens == nil || *r1.CachedPromptTokens != 320 {
			t.Fatalf("deepseek shape failed: resp=%+v err=%v", r1, err)
		}
		s2 := `data: {"choices":[],"usage":{"prompt_tokens":500,"completion_tokens":20,"cache_read_input_tokens":210}}` + "\n\ndata: [DONE]\n\n"
		r2, err := parseSSE(context.Background(), strings.NewReader(s2), nil)
		if err != nil || r2.CachedPromptTokens == nil || *r2.CachedPromptTokens != 210 {
			t.Fatalf("anthropic proxy shape failed: resp=%+v err=%v", r2, err)
		}
	})

	t.Run("non-streaming JSON parses both shapes and absent cached", func(t *testing.T) {
		body1 := `{"choices":[{"message":{"content":"hi"},"finish_reason":"stop"}],"usage":{"prompt_tokens":400,"completion_tokens":12,"prompt_tokens_details":{"cached_tokens":250}}}`
		r1, err := parseNonStreaming(strings.NewReader(body1))
		if err != nil || !r1.UsageReported || r1.CachedPromptTokens == nil || *r1.CachedPromptTokens != 250 {
			t.Fatalf("non-streaming openai failed: resp=%+v err=%v", r1, err)
		}

		body2 := `{"choices":[{"message":{"content":"hi"},"finish_reason":"stop"}],"usage":{"prompt_tokens":400,"completion_tokens":12},"timings":{"cache_n":180}}`
		r2, err := parseNonStreaming(strings.NewReader(body2))
		if err != nil || !r2.UsageReported || r2.CachedPromptTokens == nil || *r2.CachedPromptTokens != 180 {
			t.Fatalf("non-streaming llama.cpp failed: resp=%+v err=%v", r2, err)
		}

		body3 := `{"choices":[{"message":{"content":"hi"},"finish_reason":"stop"}],"usage":{"prompt_tokens":400,"completion_tokens":12}}`
		r3, err := parseNonStreaming(strings.NewReader(body3))
		if err != nil || !r3.UsageReported || r3.CachedPromptTokens != nil {
			t.Fatalf("non-streaming absent cached should be nil: resp=%+v err=%v", r3, err)
		}
	})

	t.Run("cancelled mid-stream preserves partial content reasoning and tool calls", func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		stream := strings.Join([]string{
			`data: {"choices":[{"delta":{"reasoning_content":"step 1 reasoning"}}]}`,
			`data: {"choices":[{"delta":{"content":"partial reply"}}]}`,
			`data: {"choices":[{"delta":{"tool_calls":[{"index":0,"id":"call_1","type":"function","function":{"name":"bash","arguments":"{\"command\":\"ls"}}]}}]}`,
			`data: {"choices":[{"delta":{"content":"more"}}]}`,
		}, "\n\n") + "\n\n"

		seen := 0
		resp, err := parseSSE(ctx, strings.NewReader(stream), func(d model.StreamDelta) {
			seen++
			if seen == 2 {
				cancel()
			}
		})
		if err == nil {
			t.Fatalf("expected context cancel error")
		}
		if resp.ReasoningContent != "step 1 reasoning" {
			t.Fatalf("missing partial reasoning: %q", resp.ReasoningContent)
		}
		if resp.Content != "partial reply" {
			t.Fatalf("missing partial content: %q", resp.Content)
		}
	})
}
