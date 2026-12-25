package actor

import (
	"context"
	"testing"

	"github.com/EnigmaCurry/ratchet/internal/model"
)

// startThreeCalls has the bot answer "work" with three commands and returns once the
// first one runs. That one ends when finish is called, whether its turn is stopped or not.
func startThreeCalls(t *testing.T) (h *realRecoveryHarness, bot model.Bot, eng *Engine, finish func()) {
	t.Helper()
	h, bot = newArchiveHarness(t)
	eng = h.newEngine()
	started, goOn := make(chan struct{}), make(chan struct{})
	h.sandbox.onBash = func(model.BashRequest) (model.BashResult, error) {
		close(started)
		<-goOn
		return model.BashResult{Output: "FIRST-RESULT"}, nil
	}
	h.llm.byModel["m"] = []model.ChatResponse{{ToolCalls: []model.ToolCall{
		toolCallJSON("c1", "bash", map[string]any{"command": "one"}),
		toolCallJSON("c2", "bash", map[string]any{"command": "two"}),
		toolCallJSON("c3", "bash", map[string]any{"command": "three"}),
	}}}
	startEngine(t, eng)
	if _, err := eng.SendUserMessage(context.Background(), bot.ID, "ryan", "work"); err != nil {
		t.Fatal(err)
	}
	<-started
	return h, bot, eng, func() { close(goOn) }
}

// TestStopAnswersEveryToolCall: Stop during the first of three calls of one reply. The
// others do not run, and get an error as their answer: the model's next prompt would be
// invalid with a call that has none.
func TestStopAnswersEveryToolCall(t *testing.T) {
	ctx := context.Background()
	h, bot, eng, finish := startThreeCalls(t)
	if !eng.StopBot(bot.ID) {
		t.Fatal("no turn to stop")
	}
	finish()
	waitFor(t, func() bool { return !h.isRunning(eng, bot.ID) }, "the turn to end")

	if _, err := eng.SendUserMessage(ctx, bot.ID, "ryan", "next"); err != nil {
		t.Fatal(err)
	}
	waitFor(t, func() bool { l := h.log(t, bot.ID); return l[len(l)-1].Content == "done" }, "the answer")
	if n := len(h.sandbox.bashCalls); n != 1 {
		t.Errorf("%d commands ran, want the first only", n)
	}
	reqs := h.llm.requestsFor("m")
	if len(reqs) != 2 {
		t.Fatalf("%d calls of the model, want 2", len(reqs))
	}
	answers := map[string]string{}
	for i, m := range reqs[1].Messages {
		if m.Role == "tool" {
			answers[m.ToolCallID] = m.Content
			if prev := reqs[1].Messages[i-1]; prev.Role != "tool" && len(prev.ToolCalls) == 0 {
				t.Errorf("the answer to %s does not follow its call", m.ToolCallID)
			}
		}
	}
	if len(answers) != 3 || answers["c2"] != model.StoppedToolResultContent || answers["c3"] != model.StoppedToolResultContent {
		t.Errorf("answers in the next prompt: %q", answers)
	}
}

// TestResetDuringToolCallLeavesLogEmpty: a command outlasts the reset of its Pod. Its
// result does not go into the wiped log, and is not shown.
func TestResetDuringToolCallLeavesLogEmpty(t *testing.T) {
	ctx := context.Background()
	h, bot, eng, finish := startThreeCalls(t)
	shown, unsubscribe := h.hub.Subscribe()
	defer unsubscribe()
	release := eng.EndBot(bot.ID) // as the reset handler does
	eng.ResetBotHistoryState([]string{bot.ID})
	if err := h.st.ResetPodHistory(ctx, bot.PodID); err != nil {
		t.Fatal(err)
	}
	release()
	finish()
	waitFor(t, func() bool { return !h.isRunning(eng, bot.ID) }, "the turn to end")
	if log := h.log(t, bot.ID); len(log) != 0 {
		t.Errorf("the wiped log has %d messages, the first is %+v", len(log), log[0])
	}
	for len(shown) > 0 {
		if ev := <-shown; ev.Type == "message_created" {
			t.Errorf("shown after the reset: %+v", ev.Payload)
		}
	}
	h.noQueued(t, bot.ID)

	if _, err := eng.SendUserMessage(ctx, bot.ID, "ryan", "new"); err != nil {
		t.Fatal(err)
	}
	waitFor(t, func() bool { l := h.log(t, bot.ID); return len(l) == 2 && l[1].Content == "done" }, "the answer to a new message")
}
