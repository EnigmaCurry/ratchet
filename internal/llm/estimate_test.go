package llm

import (
	"strings"
	"testing"

	"github.com/EnigmaCurry/ratchet/internal/model"
)

func TestEstimateRequestPromptTokensIgnoresBase64ImageSize(t *testing.T) {
	// A 400 KB base64 PNG data URL must NOT be estimated as 100,000 tokens.
	bigDataURL := "data:image/png;base64," + strings.Repeat("A", 400*1024)
	req := model.ChatRequest{
		Messages: []model.ChatMessage{
			{
				Role:      "user",
				Content:   "Describe these two images.",
				ImageURLs: []string{bigDataURL, bigDataURL},
			},
		},
	}
	got := EstimateRequestPromptTokens(req)
	wantMin := 2*EstimatedTokensPerImage + 4
	wantMax := 2*EstimatedTokensPerImage + 30
	if got < wantMin || got > wantMax {
		t.Fatalf("EstimateRequestPromptTokens = %d, want in [%d, %d] (must use fixed per-image estimate, not base64 bytes)", got, wantMin, wantMax)
	}
}

func TestEstimateResponseCompletionTokensIncludesReasoningAndTools(t *testing.T) {
	resp := model.ChatResponse{
		Content:          strings.Repeat("a", 40), // 10
		ReasoningContent: strings.Repeat("b", 80), // 20
		ToolCalls: []model.ToolCall{
			{
				ID:   "call_1",
				Type: "function",
				Function: model.ToolCallFunction{
					Name:      "read_file",       // 3
					Arguments: `{"path":"/a"}`,   // 4 + overhead 20
				},
			},
		},
	}
	got := EstimateResponseCompletionTokens(resp)
	want := 10 + 20 + 3 + 4 + estimatedToolCallOverhead
	if got != want {
		t.Fatalf("EstimateResponseCompletionTokens = %d, want %d", got, want)
	}
}
