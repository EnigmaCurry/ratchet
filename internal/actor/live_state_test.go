package actor

import (
	"context"
	"sync"
	"testing"

	"github.com/EnigmaCurry/ratchet/internal/model"
)

// gateLLM is a channel-gated streaming fake that emits a scripted sequence of
// deltas, optionally blocks on a gate channel after emitting them, then returns
// a scripted response. It lets tests pause a turn mid-stream and inspect live
// state deterministically.
type gateLLM struct {
	mu        sync.Mutex
	steps     []gateStep
	gate      chan struct{} // closed by the test to unblock the current gate
	gated     chan struct{} // buffered: signals "blocked at the gate"
	callCount int
}

type gateStep struct {
	deltas []model.StreamDelta
	block  bool
	resp   model.ChatResponse
}

func (g *gateLLM) CompleteStream(_ context.Context, _ model.ChatRequest, onDelta func(model.StreamDelta)) (model.ChatResponse, error) {
	g.mu.Lock()
	g.callCount++
	if len(g.steps) == 0 {
		g.mu.Unlock()
		return model.ChatResponse{Content: "done"}, nil
	}
	step := g.steps[0]
	g.steps = g.steps[1:]
	g.mu.Unlock()

	for _, d := range step.deltas {
		onDelta(d)
	}
	if step.block {
		select {
		case g.gated <- struct{}{}:
		default:
		}
		<-g.gate
	}
	return step.resp, nil
}

func TestLiveStateMidStreamAndCompletion(t *testing.T) {
	env, ctx := newTestEnv(t)
	pod := env.addPod("pod-webapp", "webapp")
	bot := env.addBot("bot-coder", pod.ID, "coder")

	gllm := &gateLLM{
		steps: []gateStep{
			{
				deltas: []model.StreamDelta{{ReasoningDelta: "step 1..."}, {ContentDelta: "hello "}},
				block:  true,
				resp:   model.ChatResponse{Content: "hello world"},
			},
		},
		gate:  make(chan struct{}),
		gated: make(chan struct{}, 1),
	}
	env.engine.deps.LLM = gllm

	if _, err := env.engine.SendUserMessage(ctx, bot.ID, "ryan", "greet me"); err != nil {
		t.Fatalf("SendUserMessage: %v", err)
	}

	// Wait until the LLM has emitted reasoning + content and is blocked mid-stream.
	waitFor(t, func() bool {
		select {
		case <-gllm.gated:
			return true
		default:
			return false
		}
	}, "LLM to reach mid-stream gate")

	ls, ok := env.engine.LiveState(bot.ID)
	if !ok {
		t.Fatal("expected live state mid-stream")
	}
	if ls.State != model.BotStateThinking {
		t.Fatalf("live.state = %q, want thinking", ls.State)
	}
	if ls.Reasoning != "step 1..." {
		t.Fatalf("live.reasoning = %q, want %q", ls.Reasoning, "step 1...")
	}
	if ls.Content != "hello " {
		t.Fatalf("live.content = %q, want %q", ls.Content, "hello ")
	}
	if ls.Seq == 0 {
		t.Fatal("live.seq must be > 0")
	}

	// The durable bot state is also persisted as thinking.
	if b, _ := env.store.GetBot(ctx, bot.ID); b.State != model.BotStateThinking {
		t.Fatalf("store bot state = %q, want thinking", b.State)
	}

	// Release the stream and wait for the turn to finish.
	close(gllm.gate)
	waitFor(t, func() bool {
		b, _ := env.store.GetBot(ctx, bot.ID)
		return b.State == model.BotStateSleeping
	}, "bot to finish turn")

	lsAfter, ok := env.engine.LiveState(bot.ID)
	if !ok {
		t.Fatal("expected live state after completion")
	}
	if lsAfter.State != model.BotStateSleeping {
		t.Fatalf("post-turn live.state = %q, want sleeping", lsAfter.State)
	}
	if lsAfter.Content != "" || lsAfter.Reasoning != "" {
		t.Fatalf("post-turn live content/reasoning must be empty, got %q / %q", lsAfter.Content, lsAfter.Reasoning)
	}

	msgs, _ := env.store.ListMessages(ctx, bot.ID, 0, 0)
	found := false
	for _, m := range msgs {
		if m.Role == "assistant" && m.Content == "hello world" {
			found = true
		}
	}
	if !found {
		t.Fatalf("expected full assistant reply in messages, got %+v", msgs)
	}
}

func TestLiveStateRunningTool(t *testing.T) {
	env, ctx := newTestEnv(t)
	pod := env.addPod("pod-webapp", "webapp")
	bot := env.addBot("bot-coder", pod.ID, "coder")

	env.llm.byModel[bot.Model] = []model.ChatResponse{
		{ToolCalls: []model.ToolCall{toolCall("bash", `{"command":"echo hi"}`)}},
		{Content: "done"},
	}
	env.sandbox.bashResult = model.BashResult{Output: "hi", ExitCode: 0}
	env.sandbox.bashStarted = make(chan struct{}, 1)
	env.sandbox.releaseBash = make(chan struct{})

	if _, err := env.engine.SendUserMessage(ctx, bot.ID, "ryan", "run a tool"); err != nil {
		t.Fatalf("SendUserMessage: %v", err)
	}

	waitFor(t, func() bool {
		select {
		case <-env.sandbox.bashStarted:
			return true
		default:
			return false
		}
	}, "bash tool to start")

	ls, ok := env.engine.LiveState(bot.ID)
	if !ok {
		t.Fatal("expected live state during running_tool")
	}
	if ls.State != model.BotStateRunningTool || ls.CurrentActivity != "bash" {
		t.Fatalf("live state = %q activity=%q, want running_tool/bash", ls.State, ls.CurrentActivity)
	}
	if ls.Content != "" || ls.Reasoning != "" {
		t.Fatalf("live content/reasoning must be empty during running_tool, got %q / %q", ls.Content, ls.Reasoning)
	}

	close(env.sandbox.releaseBash)
	waitFor(t, func() bool {
		b, _ := env.store.GetBot(ctx, bot.ID)
		return b.State == model.BotStateSleeping
	}, "bot to finish tool turn")
}
