package actor

import (
	"context"
	"testing"

	"github.com/EnigmaCurry/ratchet/internal/model"
)

// A browser keeps the highest bot_state seq it has seen and drops any event
// with a lower one (web/app.js applyBotState). Its SSE stream reconnects by
// itself across a daemon restart without reloading the page, so a restarted
// Engine must never hand out seqs below the previous process's. Otherwise a
// bot left in the durable waiting_input state (an interview awaiting an
// answer) keeps showing "Awaiting your answer" after the user answers: every
// later bot_state (thinking, sleeping) looks older than the stored one and is
// ignored until a full page reload.
func TestLiveSeqStaysMonotonicAcrossEngineRestart(t *testing.T) {
	env, ctx := newTestEnv(t)
	pod := env.addPod("pod-webapp", "webapp")
	bot := env.addBot("bot-coder", pod.ID, "coder")

	env.llm.byModel[bot.Model] = []model.ChatResponse{
		{ToolCalls: []model.ToolCall{toolCall("ask_questions", `{"question":"Which DB?","options":"SQLite\nPostgreSQL"}`)}},
	}
	if _, err := env.engine.SendUserMessage(ctx, bot.ID, "ryan", "interview me"); err != nil {
		t.Fatalf("SendUserMessage: %v", err)
	}
	waitFor(t, func() bool {
		ls, ok := env.engine.LiveState(bot.ID)
		return ok && ls.State == model.BotStateWaitingInput
	}, "bot to reach waiting_input")
	waitFor(t, func() bool {
		env.engine.mu.Lock()
		defer env.engine.mu.Unlock()
		return !env.engine.running[bot.ID]
	}, "first engine's actor loop to exit")
	before, _ := env.engine.LiveState(bot.ID)
	if before.Seq == 0 {
		t.Fatal("waiting_input live state has no seq")
	}

	// Simulate a daemon restart: a fresh Engine on the same store, publishing
	// to the hub the browser is still subscribed to.
	ch, unsub := env.hub.Subscribe()
	defer unsub()
	restarted := NewEngine(env.engine.deps)
	rctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	if err := restarted.Start(rctx); err != nil {
		t.Fatalf("Start restarted engine: %v", err)
	}

	env.llm.byModel[bot.Model] = []model.ChatResponse{{Content: "thanks for the answers"}}
	if _, err := restarted.SubmitInterviewReply(rctx, bot.ID, "ryan", model.InterviewReplyRequest{
		InterviewID: "iv-12345678",
		Answers:     []model.InterviewAnswer{{QuestionID: "q1", Question: "Which DB?", Selected: []string{"SQLite"}}},
	}); err != nil {
		t.Fatalf("SubmitInterviewReply: %v", err)
	}
	waitFor(t, func() bool {
		b, _ := env.store.GetBot(rctx, bot.ID)
		return b.State == model.BotStateSleeping
	}, "answered bot to go back to sleeping")

	var states []botStatePayload
	for _, ev := range drainEvents(t, ch) {
		if ev.Type != "bot_state" || ev.BotID != bot.ID {
			continue
		}
		p, ok := ev.Payload.(botStatePayload)
		if !ok {
			t.Fatalf("bot_state payload = %T", ev.Payload)
		}
		states = append(states, p)
	}
	if len(states) == 0 {
		t.Fatal("restarted engine published no bot_state for the answered bot")
	}
	for _, p := range states {
		if p.Seq <= before.Seq {
			t.Fatalf("restarted engine published bot_state %q with seq %d <= %d from before the restart; the browser drops it and stays on waiting_input", p.State, p.Seq, before.Seq)
		}
	}
	if last := states[len(states)-1]; last.State != model.BotStateSleeping {
		t.Fatalf("last bot_state = %q, want sleeping", last.State)
	}
}
