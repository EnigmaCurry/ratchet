package actor

import (
	"testing"

	"github.com/EnigmaCurry/ratchet/internal/model"
)

// A bridge may deliver a message again after a restart or a lost reply.
func TestSendUserMessageFromIsIdempotent(t *testing.T) {
	env, ctx := newTestEnv(t)
	pod := env.addPod("pod-web", "web")
	bot := env.addBot("bot-coder", pod.ID, "coder")
	env.llm.byModel[bot.Model] = []model.ChatResponse{{Content: "hi"}}
	for i := 0; i < 3; i++ {
		if _, err := env.engine.SendUserMessageFrom(ctx, bot.ID, "ryan", "hello", model.MessageOriginMatrix, "matrix:$1"); err != nil {
			t.Fatal(err)
		}
	}
	waitFor(t, func() bool { return env.llm.requestCount() == 1 }, "one LLM step")
	msgs, err := env.store.ListMessages(ctx, bot.ID, 0, 0)
	if err != nil {
		t.Fatal(err)
	}
	var origins []string
	for _, m := range msgs {
		if m.EventType == model.EventUserMessage {
			origins = append(origins, m.Origin)
		}
	}
	if len(origins) != 1 || origins[0] != model.MessageOriginMatrix {
		t.Fatalf("stored user messages with origins %q, want one from matrix", origins)
	}
}
