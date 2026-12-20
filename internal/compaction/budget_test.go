package compaction

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/EnigmaCurry/ratchet/internal/model"
)

func TestEstimateSkipsStrippedAssistantReasoning(t *testing.T) {
	c := NewCompactor(nil, nil, 80, 50, 262144)
	asst := model.Message{Seq: 2, Role: "assistant", Content: strings.Repeat("a", 40), ReasoningContent: strings.Repeat("r", 4000)}
	if got := c.estimateMessage(asst); got != 10 {
		t.Fatalf("assistant estimate = %d, want 10 (reasoning is stripped from the prompt)", got)
	}
	// Non-assistant reasoning is sent, so it is counted.
	user := model.Message{Seq: 1, Role: "user", Content: strings.Repeat("u", 40), ReasoningContent: strings.Repeat("r", 40)}
	if got := c.estimateMessage(user); got != 20 {
		t.Fatalf("user estimate = %d, want 20", got)
	}
	// UI-only rows are not sent, so they are not counted.
	for _, m := range []model.Message{
		{Role: "system", Content: strings.Repeat("s", 400)},
		{Role: "assistant", EventType: model.EventErrorNotice, Content: strings.Repeat("e", 400)},
	} {
		if got := c.estimateMessage(m); got != 0 {
			t.Fatalf("UI-only row %+v estimate = %d, want 0", m, got)
		}
	}
	// The total matches what BuildPromptMessages actually sends.
	recent := []model.Message{user, asst}
	sent := 0
	for _, cm := range c.BuildPromptMessages("", nil, recent) {
		sent += c.EstimateTokens(cm.Content) + c.EstimateTokens(cm.ReasoningContent)
	}
	if got := c.estimateTotal("", nil, recent, nil); got != sent {
		t.Fatalf("estimateTotal = %d, sent = %d", got, sent)
	}
}

func TestEstimateCountsToolSchemas(t *testing.T) {
	c := NewCompactor(nil, nil, 80, 50, 262144)
	tools := []model.ToolDefinition{{
		Type: "function",
		Function: model.ToolFunctionSchema{
			Name:        "bash",
			Description: strings.Repeat("run a command ", 50),
			Parameters:  map[string]any{"type": "object", "properties": map[string]any{"command": map[string]any{"type": "string"}}},
		},
	}}
	raw, _ := json.Marshal(tools)
	want := (len(raw) + 3) / 4
	base := c.estimateTotal("sys", nil, nil, nil)
	if got := c.estimateTotal("sys", nil, nil, tools) - base; got != want {
		t.Fatalf("tool schema tokens = %d, want %d", got, want)
	}
}

// fill returns alternating user/assistant rows of about tokens each.
func fill(n, tokens int) []model.Message {
	var out []model.Message
	for i := 0; i < n; i++ {
		role := "user"
		if i%2 == 1 {
			role = "assistant"
		}
		out = append(out, model.Message{Seq: int64(i + 1), Role: role, Content: strings.Repeat("x", tokens*4)})
	}
	return out
}

func TestShouldCompactReservesReplyAndUsesHighWatermark(t *testing.T) {
	c := NewCompactor(nil, nil, 80, 50, 100000)
	bot := model.Bot{ID: "b", ContextWindow: 100000}
	// Budget with the default 16384 reserve: 83616; 80% of it = 66892.
	under := fill(4, 16000) // 64000
	over := fill(4, 17000)  // 68000
	if c.ShouldCompact(bot, nil, under, "", model.PromptOverhead{}) {
		t.Fatal("64k of a 100k window less a 16k reserve is under 80%")
	}
	if !c.ShouldCompact(bot, nil, over, "", model.PromptOverhead{}) {
		t.Fatal("68k should cross 80% of the 100k window less the 16k reserve")
	}
	// A smaller reply reserve moves the threshold up: 80% of 99000 = 79200.
	if c.ShouldCompact(bot, nil, over, "", model.PromptOverhead{MaxTokens: 1000}) {
		t.Fatal("68k is under 80% of the window less a 1k reserve")
	}
	// Tool schemas count towards the threshold.
	tools := []model.ToolDefinition{{Type: "function", Function: model.ToolFunctionSchema{Name: "t", Description: strings.Repeat("d", 4*12000)}}}
	if !c.ShouldCompact(bot, nil, over, "", model.PromptOverhead{MaxTokens: 1000, Tools: tools}) {
		t.Fatal("68k + 12k of tool schemas should cross 79.2k")
	}
}

func TestShouldCompactUsesReportedPromptTokens(t *testing.T) {
	c := NewCompactor(nil, nil, 80, 50, 100000)
	bot := model.Bot{ID: "b", ContextWindow: 100000}
	ov := model.PromptOverhead{MaxTokens: 1} // threshold = 79999
	recent := fill(6, 1000)                  // estimate 6000
	if c.ShouldCompact(bot, nil, recent, "", ov) {
		t.Fatal("no usage reported: the estimate is far under the threshold")
	}
	// The provider says the prompt through seq 5 was 79500 tokens; seq 6
	// (1000 estimated) was added since.
	c.RecordPromptUsage("b", "", 79500, 5)
	if !c.ShouldCompact(bot, nil, recent, "", ov) {
		t.Fatal("79500 reported + 1000 added should cross the threshold")
	}
	// A report made on another checkpoint's prompt is ignored. The rows are
	// all newer than the checkpoint, so the turn gap does not decide this.
	made := time.Now()
	cp := &model.Checkpoint{ID: "cp2", SummaryMarkdown: "s", CreatedAt: made}
	for i := range recent {
		recent[i].CreatedAt = made.Add(time.Minute)
	}
	if c.ShouldCompact(bot, cp, recent, "", ov) {
		t.Fatal("usage recorded before the checkpoint must not count")
	}
	// A call with no usage does not replace the last report or invent one.
	c.RecordPromptUsage("b", "", 0, 6)
	if !c.ShouldCompact(bot, nil, recent, "", ov) {
		t.Fatal("a zero usage report must be ignored")
	}
	// Another bot is unaffected.
	if c.ShouldCompact(model.Bot{ID: "other", ContextWindow: 100000}, nil, recent, "", ov) {
		t.Fatal("usage is per bot")
	}
	// The estimate still wins when it is larger than the report.
	c.RecordPromptUsage("b", "", 10, 6)
	big := fill(6, 14000) // 84000 estimated
	if !c.ShouldCompact(bot, nil, big, "", ov) {
		t.Fatal("max(estimate, reported) must use the larger estimate")
	}
}

func TestShouldCompactWaitsTwoTurnsAfterCheckpoint(t *testing.T) {
	c := NewCompactor(nil, nil, 80, 50, 100000)
	bot := model.Bot{ID: "b", ContextWindow: 100000}
	ov := model.PromptOverhead{MaxTokens: 1}
	made := time.Now()
	cp := &model.Checkpoint{ID: "cp", CreatedAt: made}
	recent := fill(6, 14000) // 84000: over 80%, under the 99999 budget
	for i := range recent {
		recent[i].CreatedAt = made.Add(-time.Minute) // the kept tail predates the checkpoint
	}
	recent[4].CreatedAt = made.Add(time.Minute) // one new user turn
	if c.ShouldCompact(bot, cp, recent, "", ov) {
		t.Fatal("only one user turn since the checkpoint")
	}
	recent = append(recent, model.Message{Seq: 7, Role: "user", Content: "next", CreatedAt: made.Add(2 * time.Minute)})
	if !c.ShouldCompact(bot, cp, recent, "", ov) {
		t.Fatal("two user turns since the checkpoint")
	}
	// Even one turn after a checkpoint compacts from the midpoint between the
	// high watermark (79999) and the full budget (99999) on: 89999.
	near := fill(6, 15000) // 90000
	for i := range near {
		near[i].CreatedAt = made.Add(-time.Minute)
	}
	if !c.ShouldCompact(bot, cp, near, "", ov) {
		t.Fatal("must bypass the turn gap at the midpoint to the full budget")
	}
	below := fill(6, 14990) // 89940
	for i := range below {
		below[i].CreatedAt = made.Add(-time.Minute)
	}
	if c.ShouldCompact(bot, cp, below, "", ov) {
		t.Fatal("the turn gap still holds just below the midpoint")
	}
}

func TestChooseSplitNeverFoldsCurrentTurnUserMessage(t *testing.T) {
	c := NewCompactor(nil, nil, 80, 50, 262144)
	tc := func(id string) []model.ToolCall {
		return []model.ToolCall{{ID: id, Function: model.ToolCallFunction{Name: "bash", Arguments: "{}"}}}
	}
	msgs := []model.Message{
		{Seq: 1, Role: "user", Content: "old question"},
		{Seq: 2, Role: "assistant", Content: "old answer"},
		{Seq: 3, Role: "user", Content: "current question"},
		{Seq: 4, Role: "assistant", Content: strings.Repeat("a", 4000), ToolCalls: tc("t1")},
		{Seq: 5, Role: "tool", ToolCallID: "t1", Content: strings.Repeat("o", 4000)},
		{Seq: 6, Role: "user", Content: "injected mid-turn"},
		{Seq: 7, Role: "assistant", Content: strings.Repeat("b", 4000), ToolCalls: tc("t2")},
		{Seq: 8, Role: "tool", ToolCallID: "t2", Content: strings.Repeat("p", 4000)},
		{Seq: 9, Role: "assistant", Content: strings.Repeat("final ", 100)},
	}
	for budget := 0; budget <= 6000; budget += 50 {
		split := chooseSplit(msgs, budget, c.estimateMessage)
		if split > 2 {
			t.Fatalf("budget=%d split=%d folds the current turn's user message (seq 3)", budget, split)
		}
	}
	// With room for the whole current turn, only the old turn is folded.
	if split := chooseSplit(msgs, 4200, c.estimateMessage); split != 2 {
		t.Fatalf("split = %d, want 2", split)
	}
}

func TestCompactKeepsTwoThirdsTailAndCapsSummary(t *testing.T) {
	store := newFakeStore()
	// 20 turns of ~1000 tokens each (user 100 + assistant 900).
	seq := int64(0)
	for i := 0; i < 20; i++ {
		seq++
		store.messages = append(store.messages, model.Message{Seq: seq, BotID: "b1", Role: "user", Content: strings.Repeat("u", 400)})
		seq++
		store.messages = append(store.messages, model.Message{Seq: seq, BotID: "b1", Role: "assistant", Content: strings.Repeat("a", 3600)})
	}
	llm := &fakeLLM{summary: "## Objectives\nsummary"}
	c := NewCompactor(store, llm, 80, 50, 21000)
	bot := model.Bot{ID: "b1", Name: "coder", ContextWindow: 21000}
	// Budget 20000, low target 10000, tail ~ 2/3 * (10000 - 0) = 6666 -> 6 turns.
	cp, err := c.Compact(context.Background(), model.Pod{ID: "p1"}, bot, "", model.PromptOverhead{MaxTokens: 1000})
	if err != nil || cp == nil {
		t.Fatalf("Compact: cp=%v err=%v", cp, err)
	}
	if cp.CoveredThroughSeq != 28 {
		t.Fatalf("covered through %d, want 28 (6 turns kept verbatim)", cp.CoveredThroughSeq)
	}
	if llm.lastReq.MaxTokens != summaryMaxTokens+summaryReasoningHeadroom {
		t.Fatalf("summary max_tokens = %d", llm.lastReq.MaxTokens)
	}
	if !strings.Contains(llm.lastReq.Messages[0].Content, "under 2048 tokens") {
		t.Fatal("summary prompt does not ask for the size cap")
	}
}

func TestReplyReserveNeverTakesMoreThanHalfTheWindow(t *testing.T) {
	c := NewCompactor(nil, nil, 80, 50, 32768)
	bot := model.Bot{ID: "b", ContextWindow: 32768}
	// A boosted 32768 reserve on a 32768 window would leave no prompt budget
	// and compact after every turn; it is clamped to half the window.
	if got := c.promptBudget(bot, model.PromptOverhead{MaxTokens: 32768}); got != 16384 {
		t.Fatalf("budget = %d, want 16384", got)
	}
	if c.ShouldCompact(bot, nil, fill(4, 1000), "", model.PromptOverhead{MaxTokens: 32768}) {
		t.Fatal("4k of a 32k window must not compact")
	}
	big := model.Bot{ID: "b", ContextWindow: 262144}
	if got := c.promptBudget(big, model.PromptOverhead{MaxTokens: 32768}); got != 262144-32768 {
		t.Fatalf("large window budget = %d", got)
	}
}
