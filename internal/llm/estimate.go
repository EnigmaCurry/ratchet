package llm

import (
	"encoding/json"

	"github.com/EnigmaCurry/ratchet/internal/model"
)

const (
	// EstimatedTokensPerImage is the fixed prompt-token estimate used per image
	// attachment when an endpoint does not report usage (e.g. older proxies or
	// cancelled streams). Images are NEVER estimated from base64 byte length,
	// because a 400 KB PNG data URL would otherwise be miscounted as ~100k
	// tokens. 765 matches OpenAI's typical high-detail 512x512 tile average.
	EstimatedTokensPerImage = 765

	estimatedMessageOverhead  = 4
	estimatedToolCallOverhead = 20
)

// EstimateTextTokens approximates token count using the ~4 UTF-8 bytes/token
// heuristic (matching internal/compaction).
func EstimateTextTokens(text string) int {
	if text == "" {
		return 0
	}
	return (len(text) + 3) / 4
}

// EstimateToolsTokens estimates the prompt tokens consumed by OpenAI tool
// definitions on the wire.
func EstimateToolsTokens(tools []model.ToolDefinition) int {
	if len(tools) == 0 {
		return 0
	}
	raw, err := json.Marshal(tools)
	if err != nil {
		return 0
	}
	return (len(raw) + 3) / 4
}

// EstimateRequestPromptTokens structurally estimates the prompt tokens sent in
// req. Image attachments are counted via EstimatedTokensPerImage rather than
// base64 payload byte length.
func EstimateRequestPromptTokens(req model.ChatRequest) int {
	total := EstimateToolsTokens(req.Tools)
	for _, m := range req.Messages {
		total += estimatedMessageOverhead
		total += EstimateTextTokens(m.Content)
		total += EstimateTextTokens(m.ReasoningContent)
		for _, tc := range m.ToolCalls {
			total += EstimateTextTokens(tc.Function.Name) + EstimateTextTokens(tc.Function.Arguments) + estimatedToolCallOverhead
		}
		if len(m.ImageURLs) > 0 {
			total += len(m.ImageURLs) * EstimatedTokensPerImage
		}
	}
	if total == 0 && len(req.Messages) > 0 {
		total = 1
	}
	return total
}

// EstimateResponseCompletionTokens estimates completion tokens from the
// assembled response, including reasoning_content and tool calls.
func EstimateResponseCompletionTokens(resp model.ChatResponse) int {
	total := EstimateTextTokens(resp.Content) + EstimateTextTokens(resp.ReasoningContent)
	for _, tc := range resp.ToolCalls {
		total += EstimateTextTokens(tc.Function.Name) + EstimateTextTokens(tc.Function.Arguments) + estimatedToolCallOverhead
	}
	return total
}
