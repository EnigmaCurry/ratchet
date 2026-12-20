package actor

import (
	"fmt"
	"testing"

	"github.com/EnigmaCurry/ratchet/internal/model"
)

func contextUsageEvents(events []model.SSEEvent, botID string) []model.ContextUsage {
	var out []model.ContextUsage
	for _, ev := range events {
		if ev.Type != "context_usage" || ev.BotID != botID {
			continue
		}
		if u, ok := ev.Payload.(model.ContextUsage); ok {
			out = append(out, u)
		}
	}
	return out
}

// A finished turn reports the compactor's measurement of the bot's prompt
// against its own context window, both live (thread snapshot) and over SSE.
func TestContextUsageReportedAfterTurn(t *testing.T) {
	env, ctx := newTestEnv(t)
	pod := env.addPod("pod-cu", "cu")
	bot := env.addBot("bot-cu", pod.ID, "cu")
	bot.ContextWindow = 4096
	if _, err := env.store.UpdateBot(ctx, bot); err != nil {
		t.Fatalf("UpdateBot: %v", err)
	}
	env.llm.byModel[bot.Model] = []model.ChatResponse{{Content: "hello there"}}

	if ls, ok := env.engine.LiveState(bot.ID); ok && ls.ContextUsage != nil {
		t.Fatalf("expected no context usage before the first turn, got %+v", ls.ContextUsage)
	}

	ch, unsub := env.hub.Subscribe()
	defer unsub()
	if _, err := env.engine.SendUserMessage(ctx, bot.ID, "ryan", "hi"); err != nil {
		t.Fatalf("SendUserMessage: %v", err)
	}
	waitFor(t, func() bool {
		ls, ok := env.engine.LiveState(bot.ID)
		return ok && ls.ContextUsage != nil
	}, "live context usage after the turn")

	ls, _ := env.engine.LiveState(bot.ID)
	u := ls.ContextUsage
	if u.Window != 4096 || u.CompactAt != 3072 || u.Tokens <= 0 || u.Seq == 0 {
		t.Fatalf("unexpected live context usage: %+v", u)
	}
	// One measurement per turn, shared with the compaction decision, made
	// with the turn's real overhead (tool schemas and reply reserve).
	env.compactor.mu.Lock()
	checks, overheads := env.compactor.checkCalls, append([]model.PromptOverhead(nil), env.compactor.usageOverheads...)
	env.compactor.mu.Unlock()
	if checks != 1 || len(overheads) != 1 {
		t.Fatalf("expected one CompactionCheck and one measurement per turn, got %d checks, %d measurements", checks, len(overheads))
	}
	if len(overheads[0].Tools) == 0 || overheads[0].MaxTokens != env.engine.replyReserveTokens() {
		t.Fatalf("measurement overhead = %d tools, max_tokens %d; want the turn's tools and %d", len(overheads[0].Tools), overheads[0].MaxTokens, env.engine.replyReserveTokens())
	}
	evs := contextUsageEvents(drainEvents(t, ch), bot.ID)
	if len(evs) != 1 {
		t.Fatalf("expected one context_usage event, got %+v", evs)
	}
	if evs[0] != *u {
		t.Fatalf("SSE usage %+v differs from live usage %+v", evs[0], *u)
	}
}

// Automatic compaction re-measures against the new checkpoint and publishes it
// after checkpoint_created, with a newer seq.
func TestContextUsageRemeasuredAfterAutoCompaction(t *testing.T) {
	env, ctx := newTestEnv(t)
	pod := env.addPod("pod-cu2", "cu2")
	bot := env.addBot("bot-cu2", pod.ID, "cu2")
	env.compactor.shouldCompact = true
	env.llm.byModel[bot.Model] = []model.ChatResponse{{Content: "done"}}

	ch, unsub := env.hub.Subscribe()
	defer unsub()
	if _, err := env.engine.SendUserMessage(ctx, bot.ID, "ryan", "hi"); err != nil {
		t.Fatalf("SendUserMessage: %v", err)
	}
	var events []model.SSEEvent
	waitFor(t, func() bool {
		events = append(events, drainEvents(t, ch)...)
		return len(contextUsageEvents(events, bot.ID)) >= 2
	}, "context usage before and after compaction")

	cpIdx, lastIdx := -1, -1
	for i, ev := range events {
		if ev.BotID != bot.ID {
			continue
		}
		switch ev.Type {
		case "checkpoint_created":
			cpIdx = i
		case "context_usage":
			lastIdx = i
		}
	}
	if cpIdx < 0 || lastIdx < cpIdx {
		t.Fatalf("expected context_usage after checkpoint_created (cp=%d, usage=%d)", cpIdx, lastIdx)
	}
	evs := contextUsageEvents(events, bot.ID)
	before, after := evs[0], evs[len(evs)-1]
	if after.Seq <= before.Seq {
		t.Fatalf("post-compaction seq %d not newer than %d", after.Seq, before.Seq)
	}
	// The fake checkpoint's summary is part of the new measurement.
	if after.Tokens <= before.Tokens {
		t.Fatalf("expected the checkpoint summary to be counted: before %+v after %+v", before, after)
	}
	ls, _ := env.engine.LiveState(bot.ID)
	if ls.ContextUsage == nil || *ls.ContextUsage != after {
		t.Fatalf("live usage %+v, want %+v", ls.ContextUsage, after)
	}
}

// Manual "Compact Now" re-measures too.
func TestContextUsageAfterManualCompaction(t *testing.T) {
	env, ctx := newTestEnv(t)
	pod := env.addPod("pod-cu3", "cu3")
	bot := env.addBot("bot-cu3", pod.ID, "cu3")

	if _, err := env.engine.CompactBot(ctx, bot.ID); err != nil {
		t.Fatalf("CompactBot: %v", err)
	}
	ls, ok := env.engine.LiveState(bot.ID)
	if !ok || ls.ContextUsage == nil {
		t.Fatalf("expected live context usage after manual compaction, got %+v", ls)
	}
	env.compactor.mu.Lock()
	overheads := append([]model.PromptOverhead(nil), env.compactor.usageOverheads...)
	env.compactor.mu.Unlock()
	if len(overheads) != 1 || len(overheads[0].Tools) == 0 || overheads[0].MaxTokens != env.engine.replyReserveTokens() {
		t.Fatalf("manual compaction measured without the turn overhead: %+v", overheads)
	}
	if ls.ContextUsage.Window != 32768 || ls.ContextUsage.Tokens <= 0 {
		t.Fatalf("unexpected usage: %+v", ls.ContextUsage)
	}
}

// Two bots measured at once keep their own values, live and over SSE.
func TestContextUsageIsPerBot(t *testing.T) {
	env, ctx := newTestEnv(t)
	pod := env.addPod("pod-cu4", "cu4")
	a := env.addBot("bot-a", pod.ID, "alpha")
	b := env.addBot("bot-b", pod.ID, "beta")
	b.ContextWindow = 8192
	if _, err := env.store.UpdateBot(ctx, b); err != nil {
		t.Fatalf("UpdateBot: %v", err)
	}
	env.llm.byModel[a.Model] = []model.ChatResponse{{Content: "short"}}
	env.llm.byModel[b.Model] = []model.ChatResponse{{Content: "a much longer reply that makes this context bigger than the other one"}}

	ch, unsub := env.hub.Subscribe()
	defer unsub()
	if _, err := env.engine.SendUserMessage(ctx, a.ID, "ryan", "hi"); err != nil {
		t.Fatalf("SendUserMessage a: %v", err)
	}
	if _, err := env.engine.SendUserMessage(ctx, b.ID, "ryan", "hello there, a longer message"); err != nil {
		t.Fatalf("SendUserMessage b: %v", err)
	}
	live := func(id string) *model.ContextUsage {
		ls, ok := env.engine.LiveState(id)
		if !ok {
			return nil
		}
		return ls.ContextUsage
	}
	waitFor(t, func() bool { return live(a.ID) != nil && live(b.ID) != nil }, "both bots measured")
	ua, ub := live(a.ID), live(b.ID)
	if ua.Window != 32768 || ub.Window != 8192 {
		t.Fatalf("windows mixed up: a=%+v b=%+v", ua, ub)
	}
	if ua.Tokens == ub.Tokens {
		t.Fatalf("expected different token counts: a=%+v b=%+v", ua, ub)
	}
	events := drainEvents(t, ch)
	ea, eb := contextUsageEvents(events, a.ID), contextUsageEvents(events, b.ID)
	if len(ea) != 1 || len(eb) != 1 || ea[0] != *ua || eb[0] != *ub {
		t.Fatalf("SSE per bot: a=%+v b=%+v; live a=%+v b=%+v", ea, eb, *ua, *ub)
	}
}

// A turn that suspends on an interview, or ends on an LLM failure, returns
// before maybeCompact but still reports the context usage.
func TestContextUsageOnInterviewSuspensionAndLLMFailure(t *testing.T) {
	env, ctx := newTestEnv(t)
	pod := env.addPod("pod-cu5", "cu5")
	iv := env.addBot("bot-iv", pod.ID, "iv")
	env.llm.byModel[iv.Model] = []model.ChatResponse{
		{ToolCalls: []model.ToolCall{toolCall("ask_questions", `{"question":"Which DB?","options":"SQLite\nPostgreSQL"}`)}},
	}
	if _, err := env.engine.SendUserMessage(ctx, iv.ID, "ryan", "interview me"); err != nil {
		t.Fatalf("SendUserMessage: %v", err)
	}
	waitFor(t, func() bool {
		ls, ok := env.engine.LiveState(iv.ID)
		return ok && ls.State == model.BotStateWaitingInput && ls.ContextUsage != nil
	}, "usage reported on interview suspension")
	env.compactor.mu.Lock()
	checks := env.compactor.checkCalls
	env.compactor.mu.Unlock()
	if checks != 0 {
		t.Fatalf("an interview suspension must not run the compaction check, got %d", checks)
	}

	failing := env.addBot("bot-fail", pod.ID, "fail")
	env.llm.mu.Lock()
	env.llm.errs = []error{fmt.Errorf("upstream 500")}
	env.llm.mu.Unlock()
	if _, err := env.engine.SendUserMessage(ctx, failing.ID, "ryan", "hi"); err != nil {
		t.Fatalf("SendUserMessage: %v", err)
	}
	waitFor(t, func() bool {
		ls, ok := env.engine.LiveState(failing.ID)
		return ok && ls.ContextUsage != nil && ls.ContextUsage.Tokens > 0
	}, "usage reported after an LLM failure")
}

// A turn the user stops mid-stream returns before maybeCompact, yet still
// reports the context usage (and never runs the compaction check).
func TestContextUsageOnStop(t *testing.T) {
	env, ctx := newTestEnv(t)
	pod := env.addPod("pod-cu6", "cu6")
	bot := env.addBot("bot-stop", pod.ID, "stop")
	env.llm.blocking = true
	env.llm.started = make(chan struct{}, 1)

	ch, unsub := env.hub.Subscribe()
	defer unsub()
	if _, err := env.engine.SendUserMessage(ctx, bot.ID, "ryan", "run a long job"); err != nil {
		t.Fatalf("SendUserMessage: %v", err)
	}
	waitFor(t, func() bool {
		select {
		case <-env.llm.started:
			return true
		default:
			return false
		}
	}, "LLM stream to start")
	if ls, ok := env.engine.LiveState(bot.ID); ok && ls.ContextUsage != nil {
		t.Fatalf("no usage expected mid-turn before the stop, got %+v", ls.ContextUsage)
	}
	if !env.engine.StopBot(bot.ID) {
		t.Fatal("StopBot returned false")
	}
	waitFor(t, func() bool { return env.sandbox.endTurnCount(pod.ID) == 1 }, "turn to unwind")
	waitFor(t, func() bool {
		ls, ok := env.engine.LiveState(bot.ID)
		return ok && ls.ContextUsage != nil && ls.ContextUsage.Tokens > 0
	}, "usage reported after Stop")

	env.compactor.mu.Lock()
	checks, overheads := env.compactor.checkCalls, append([]model.PromptOverhead(nil), env.compactor.usageOverheads...)
	env.compactor.mu.Unlock()
	if checks != 0 {
		t.Fatalf("a stopped turn must not run the compaction check, got %d", checks)
	}
	if len(overheads) != 1 || len(overheads[0].Tools) == 0 || overheads[0].MaxTokens != env.engine.replyReserveTokens() {
		t.Fatalf("Stop measurement overhead: %+v", overheads)
	}
	ls, _ := env.engine.LiveState(bot.ID)
	evs := contextUsageEvents(drainEvents(t, ch), bot.ID)
	if len(evs) != 1 || evs[0] != *ls.ContextUsage {
		t.Fatalf("SSE usage after Stop = %+v, live %+v", evs, *ls.ContextUsage)
	}
}
