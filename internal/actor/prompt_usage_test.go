package actor

import (
	"testing"

	"github.com/EnigmaCurry/ratchet/internal/model"
)

func TestTurnRecordsProviderPromptUsage(t *testing.T) {
	env, ctx := newTestEnv(t)
	pod := env.addPod("pod-webapp", "webapp")
	bot := env.addBot("bot-coder", pod.ID, "coder")
	env.llm.byModel[bot.Model] = []model.ChatResponse{
		{ToolCalls: []model.ToolCall{toolCall("bash", `{"command":"true"}`)}, PromptTokens: 1200},
		{Content: "no usage reported"},
	}
	if _, err := env.engine.SendUserMessage(ctx, bot.ID, "ryan", "go"); err != nil {
		t.Fatalf("SendUserMessage: %v", err)
	}
	waitFor(t, func() bool { return env.llm.requestCount() == 2 }, "two LLM steps")
	waitFor(t, func() bool { return len(env.compactor.recordedUsage()) == 2 }, "usage recorded per saved reply")

	msgs, _ := env.store.ListMessages(ctx, bot.ID, 0, 0)
	var asstSeqs []int64
	for _, m := range msgs {
		if m.Role == "assistant" {
			asstSeqs = append(asstSeqs, m.Seq)
		}
	}
	got := env.compactor.recordedUsage()
	if got[0].botID != bot.ID || got[0].checkpointID != "" || got[0].promptTokens != 1200 || got[0].throughSeq != asstSeqs[0]-1 {
		t.Fatalf("first usage = %+v (assistant seqs %v)", got[0], asstSeqs)
	}
	// A reply with no usage is passed through as 0; the compactor ignores it.
	if got[1].promptTokens != 0 || got[1].throughSeq != asstSeqs[1]-1 {
		t.Fatalf("second usage = %+v", got[1])
	}
	// The post-turn check reserves the largest max_tokens a retry can request
	// (8192 configured, boosted twice to 32768).
	waitFor(t, func() bool {
		env.compactor.mu.Lock()
		defer env.compactor.mu.Unlock()
		return env.compactor.lastOverhead.MaxTokens != 0
	}, "post-turn compaction check")
	env.compactor.mu.Lock()
	ov := env.compactor.lastOverhead
	env.compactor.mu.Unlock()
	if ov.MaxTokens != 32768 || !hasTool(ov.Tools, "bash") {
		t.Fatalf("overhead = max_tokens %d, %d tools", ov.MaxTokens, len(ov.Tools))
	}
}
