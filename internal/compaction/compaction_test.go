package compaction

import (
	"bytes"
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/EnigmaCurry/ratchet/internal/model"
	"github.com/EnigmaCurry/ratchet/internal/vault"
)

func TestMaybeSpillSmallPassesThrough(t *testing.T) {
	b := NewBlobStore(t.TempDir(), 12*1024)
	small := "small output"
	out, blobID, err := b.MaybeSpill("pod1", small)
	if err != nil {
		t.Fatalf("MaybeSpill: %v", err)
	}
	if out != small || blobID != "" {
		t.Fatalf("got out=%q blobID=%q", out, blobID)
	}
}

func TestMaybeSpillLarge(t *testing.T) {
	dir := t.TempDir()
	b := NewBlobStore(dir, 12*1024)

	big := strings.Repeat("A", 13*1024) // > 12 KB threshold
	out, blobID, err := b.MaybeSpill("pod1", big)
	if err != nil {
		t.Fatalf("MaybeSpill: %v", err)
	}
	if blobID == "" {
		t.Fatal("expected non-empty blob ID")
	}
	if !strings.Contains(out, "Spilled full output") {
		t.Fatalf("missing spill pointer: %q", out)
	}
	if !strings.Contains(out, "/data/blobs/pod1/"+blobID+".txt") {
		t.Fatalf("missing blob path in pointer: %q", out)
	}
	if !strings.HasPrefix(out, strings.Repeat("A", spillHeadBytes)) {
		t.Fatal("missing head bytes")
	}
	if !strings.HasSuffix(out, strings.Repeat("A", spillTailBytes)) {
		t.Fatal("missing tail bytes")
	}

	data, err := os.ReadFile(filepath.Join(dir, "pod1", blobID+".txt"))
	if err != nil {
		t.Fatalf("blob file: %v", err)
	}
	if string(data) != big {
		t.Fatal("blob content mismatch")
	}
}

func TestReadBlobLineNumbering(t *testing.T) {
	b := NewBlobStore(t.TempDir(), 5)
	content := "line1\nline2\nline3\nline4"
	_, blobID, err := b.MaybeSpill("pod1", content)
	if err != nil {
		t.Fatalf("MaybeSpill: %v", err)
	}

	got, err := b.ReadBlob("pod1", blobID, 2, 3)
	if err != nil {
		t.Fatalf("ReadBlob: %v", err)
	}
	if want := "2: line2\n3: line3\n"; got != want {
		t.Fatalf("got %q, want %q", got, want)
	}

	// Accepting the ".txt" suffix.
	got2, err := b.ReadBlob("pod1", blobID+".txt", 1, 1)
	if err != nil {
		t.Fatalf("ReadBlob with suffix: %v", err)
	}
	if got2 != "1: line1\n" {
		t.Fatalf("got %q", got2)
	}

	// Out-of-range start returns empty.
	got3, err := b.ReadBlob("pod1", blobID, 100, 200)
	if err != nil {
		t.Fatalf("ReadBlob out-of-range: %v", err)
	}
	if got3 != "" {
		t.Fatalf("expected empty, got %q", got3)
	}
}

func TestReadBlobACLRejection(t *testing.T) {
	b := NewBlobStore(t.TempDir(), 5)
	_, blobID, _ := b.MaybeSpill("pod1", "content that exceeds threshold")

	cases := []struct {
		name   string
		podID  string
		blobID string
	}{
		{"traversal blob", "pod1", "../pod1/" + blobID},
		{"dotdot blob", "pod1", ".."},
		{"traversal pod", "../etc", blobID},
		{"separator pod", "a/b", blobID},
		{"empty pod", "", blobID},
		{"empty blob", "pod1", ""},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := b.ReadBlob(tc.podID, tc.blobID, 1, -1); err == nil {
				t.Fatalf("expected rejection for podID=%q blobID=%q", tc.podID, tc.blobID)
			}
		})
	}

	// Cross-pod: a blob owned by pod1 is not readable from pod2.
	if _, err := b.ReadBlob("pod2", blobID, 1, -1); err == nil {
		t.Fatal("expected cross-pod read to fail")
	}
}

func TestBuildPromptMessagesStripsReasoning(t *testing.T) {
	c := NewCompactor(nil, nil, 75, 35, 32768)
	checkpoint := &model.Checkpoint{CoveredThroughSeq: 5, SummaryMarkdown: "summary here"}
	recent := []model.Message{
		{Seq: 4, Role: "user", Content: "old skipped"},
		{Seq: 6, Role: "user", Content: "hi"},
		{Seq: 7, Role: "assistant", Content: "answer", ReasoningContent: "secret reasoning", ToolCalls: []model.ToolCall{{ID: "tc1", Function: model.ToolCallFunction{Name: "bash", Arguments: "{}"}}}},
		{Seq: 8, Role: "tool", Content: "result", ToolCallID: "tc1"},
	}

	msgs := c.BuildPromptMessages("SYSTEM", checkpoint, recent)
	if len(msgs) != 5 {
		t.Fatalf("len = %d, want 5", len(msgs))
	}
	if msgs[0].Role != "system" || msgs[0].Content != "SYSTEM" {
		t.Fatalf("msgs[0] = %+v", msgs[0])
	}
	if !strings.Contains(msgs[1].Content, "[Compacted History Checkpoint through seq 5]") {
		t.Fatalf("checkpoint marker missing: %q", msgs[1].Content)
	}
	if msgs[2].Content != "hi" {
		t.Fatalf("msgs[2] = %+v", msgs[2])
	}
	// Assistant reasoning stripped, tool calls preserved.
	if msgs[3].ReasoningContent != "" {
		t.Fatalf("assistant reasoning not stripped: %q", msgs[3].ReasoningContent)
	}
	if len(msgs[3].ToolCalls) != 1 || msgs[3].ToolCalls[0].ID != "tc1" {
		t.Fatalf("tool calls not preserved: %+v", msgs[3].ToolCalls)
	}
	if msgs[4].ToolCallID != "tc1" || msgs[4].Content != "result" {
		t.Fatalf("tool result not preserved: %+v", msgs[4])
	}
}

func TestBuildPromptMessagesToolToUserJinjaGuard(t *testing.T) {
	c := NewCompactor(nil, nil, 75, 35, 32768)
	recent := []model.Message{
		{Seq: 1, Role: "user", Content: "run an interview"},
		{Seq: 2, Role: "assistant", Content: "", ToolCalls: []model.ToolCall{{ID: "tc1", Function: model.ToolCallFunction{Name: "ask_questions", Arguments: `{"question":"Which DB?"}`}}}},
		{Seq: 3, Role: "tool", Content: `{"id":"iv-1","questions":[{"id":"q1","question":"Which DB?"}]}`, ToolCallID: "tc1"},
		{Seq: 4, Role: "user", Content: "answer: SQLite"},
	}

	msgs := c.BuildPromptMessages("SYSTEM", nil, recent)
	if len(msgs) != 6 {
		t.Fatalf("len = %d, want 6", len(msgs))
	}
	if msgs[3].Role != "tool" || msgs[3].ToolCallID != "tc1" {
		t.Fatalf("expected tool result at index 3, got %+v", msgs[3])
	}
	if msgs[4].Role != "assistant" || msgs[4].Content != "Presented questions to user and awaiting answers." {
		t.Fatalf("expected synthetic assistant guard at index 4, got %+v", msgs[4])
	}
	if msgs[5].Role != "user" || msgs[5].Content != "answer: SQLite" {
		t.Fatalf("expected user message at index 5, got %+v", msgs[5])
	}
}

func TestBuildPromptMessagesRestartRecoverySystemNotice(t *testing.T) {
	c := NewCompactor(nil, nil, 75, 35, 32768)

	// Case 1: synthetic interrupted tool result followed by user-role system_notice.
	recent := []model.Message{
		{Seq: 1, Role: "user", EventType: model.EventUserMessage, Content: "build project"},
		{Seq: 2, Role: "assistant", EventType: model.EventAssistant, ToolCalls: []model.ToolCall{
			{ID: "tc_crash", Function: model.ToolCallFunction{Name: "bash", Arguments: `{"command":"make"}`}},
		}},
		{Seq: 3, Role: "tool", EventType: model.EventToolResult, ToolCallID: "tc_crash", Content: "error: tool call interrupted by Ratchet daemon restart; it was NOT automatically re-run."},
		{Seq: 4, Role: "user", EventType: model.EventSystemNotice, Sender: "ratchet", Content: `<event type="system_notice" from="ratchet">[System notice: Your previous turn was interrupted by a Ratchet daemon restart.]</event>`},
	}
	msgs := c.BuildPromptMessages("SYSTEM", nil, recent)
	if len(msgs) != 6 {
		t.Fatalf("len = %d, want 6: %+v", len(msgs), msgs)
	}
	if msgs[3].Role != "tool" || msgs[3].Content != recent[2].Content || strings.Contains(msgs[3].Content, "resolve_tool_error") {
		t.Fatalf("expected raw interrupted tool result at index 3, got %+v", msgs[3])
	}
	if msgs[4].Role != "assistant" || msgs[4].Content != "Turn interrupted; reading system recovery notice." {
		t.Fatalf("expected recovery assistant bridge at index 4, got %+v", msgs[4])
	}
	if msgs[5].Role != "user" || !strings.Contains(msgs[5].Content, "interrupted by a Ratchet daemon restart") {
		t.Fatalf("expected recovery system_notice user message at index 5, got %+v", msgs[5])
	}

	// Case 2: mid-LLM interruption (user message followed directly by user-role system_notice) merges cleanly.
	midLLM := []model.Message{
		{Seq: 1, Role: "user", EventType: model.EventUserMessage, Content: "hello bot"},
		{Seq: 2, Role: "user", EventType: model.EventSystemNotice, Sender: "ratchet", Content: "[System notice: Your previous turn was interrupted.]"},
	}
	merged := c.BuildPromptMessages("SYSTEM", nil, midLLM)
	if len(merged) != 2 || merged[1].Role != "user" {
		t.Fatalf("expected merged user message, got %+v", merged)
	}
	if !strings.Contains(merged[1].Content, "hello bot") || !strings.Contains(merged[1].Content, "Your previous turn was interrupted") {
		t.Fatalf("merged content missing original prompt or recovery notice: %q", merged[1].Content)
	}
}

func TestBuildPromptMessagesRelocatesInterleavedUserBeforeToolResult(t *testing.T) {
	c := NewCompactor(nil, nil, 75, 35, 32768)

	// Turn 1 also used sequential ID "call_0" so we verify Turn 2's tool result
	// is paired only with Turn 2's assistant message.
	recent := []model.Message{
		{Seq: 1, Role: "user", EventType: model.EventUserMessage, Content: "turn 1"},
		{Seq: 2, Role: "assistant", EventType: model.EventAssistant, ToolCalls: []model.ToolCall{
			{ID: "call_0", Function: model.ToolCallFunction{Name: "bash", Arguments: `{"command":"echo 1"}`}},
		}},
		{Seq: 3, Role: "tool", EventType: model.EventToolResult, ToolCallID: "call_0", Content: "1"},
		{Seq: 4, Role: "assistant", EventType: model.EventAssistant, Content: "done 1"},

		// Turn 2: call_0 completed, then an inbound user message was persisted at
		// seq 8 while call_1 was running, then restart recovery synthesized call_1
		// at seq 9 and appended system_notice at seq 10.
		{Seq: 5, Role: "user", EventType: model.EventUserMessage, Content: "deploy prod"},
		{Seq: 6, Role: "assistant", EventType: model.EventAssistant, ToolCalls: []model.ToolCall{
			{ID: "call_0", Function: model.ToolCallFunction{Name: "bash", Arguments: `{"command":"preflight"}`}},
			{ID: "call_1", Function: model.ToolCallFunction{Name: "bash", Arguments: `{"command":"deploy"}`}},
		}},
		{Seq: 7, Role: "tool", EventType: model.EventToolResult, ToolCallID: "call_0", Content: "preflight ok"},
		{Seq: 8, Role: "user", EventType: model.EventUserMessage, Content: "how is the deploy going?"},
		{Seq: 9, Role: "tool", EventType: model.EventToolResult, ToolCallID: "call_1", Content: "error: tool call interrupted by Ratchet daemon restart; it was NOT automatically re-run."},
		{Seq: 10, Role: "user", EventType: model.EventSystemNotice, Sender: "ratchet", Content: "[System notice: Your previous turn was interrupted by a Ratchet daemon restart.]"},
	}

	msgs := c.BuildPromptMessages("SYSTEM", nil, recent)
	// Expected layout:
	// 0: system
	// 1: user ("turn 1")
	// 2: assistant (call_0)
	// 3: tool (call_0 -> "1")
	// 4: assistant ("done 1")
	// 5: user ("deploy prod")
	// 6: assistant (call_0, call_1)
	// 7: tool (call_0 -> "preflight ok")
	// 8: tool (call_1 -> "error: tool call interrupted...")
	// 9: assistant ("Turn interrupted; reading system recovery notice.")
	// 10: user ("how is the deploy going?\n\n[System notice: ...]")
	if len(msgs) != 11 {
		t.Fatalf("len = %d, want 11: %+v", len(msgs), msgs)
	}
	if msgs[3].Role != "tool" || msgs[3].Content != "1" {
		t.Fatalf("turn 1 tool result corrupted: %+v", msgs[3])
	}
	if msgs[6].Role != "assistant" || len(msgs[6].ToolCalls) != 2 {
		t.Fatalf("expected turn 2 assistant tool_calls at 6, got %+v", msgs[6])
	}
	if msgs[7].Role != "tool" || msgs[7].ToolCallID != "call_0" || msgs[7].Content != "preflight ok" {
		t.Fatalf("expected call_0 tool result immediately at 7, got %+v", msgs[7])
	}
	if msgs[8].Role != "tool" || msgs[8].ToolCallID != "call_1" || !strings.Contains(msgs[8].Content, "error: tool call interrupted") || strings.Contains(msgs[8].Content, "resolve_tool_error") {
		t.Fatalf("expected relocated raw call_1 interrupted tool result immediately at 8, got %+v", msgs[8])
	}
	if msgs[9].Role != "assistant" || msgs[9].Content != "Turn interrupted; reading system recovery notice." {
		t.Fatalf("expected recovery assistant bridge at 9, got %+v", msgs[9])
	}
	if msgs[10].Role != "user" ||
		!strings.Contains(msgs[10].Content, "how is the deploy going?") ||
		!strings.Contains(msgs[10].Content, "Your previous turn was interrupted") {
		t.Fatalf("expected merged interleaved user + recovery notice at 10, got %+v", msgs[10])
	}
}

func TestChooseSplitNeverOrphansInterleavedToolResult(t *testing.T) {
	c := NewCompactor(nil, nil, 75, 35, 32768)
	msgs := []model.Message{
		{Seq: 1, Role: "user", EventType: model.EventUserMessage, Content: strings.Repeat("u", 120)},
		{Seq: 2, Role: "assistant", EventType: model.EventAssistant, Content: strings.Repeat("a", 80), ToolCalls: []model.ToolCall{
			{ID: "tc_1", Function: model.ToolCallFunction{Name: "bash", Arguments: `{"command":"make"}`}},
		}},
		{Seq: 3, Role: "user", EventType: model.EventUserMessage, Content: strings.Repeat("i", 80)}, // interleaved mid-tool user msg
		{Seq: 4, Role: "tool", EventType: model.EventToolResult, ToolCallID: "tc_1", Content: "error: tool call interrupted by Ratchet daemon restart; " + strings.Repeat("t", 80)},
		{Seq: 5, Role: "user", EventType: model.EventSystemNotice, Sender: "ratchet", Content: "[System notice: interrupted] " + strings.Repeat("n", 60)},
		{Seq: 6, Role: "assistant", EventType: model.EventAssistant, Content: strings.Repeat("r", 80)},
		{Seq: 7, Role: "user", EventType: model.EventUserMessage, Content: strings.Repeat("z", 80)},
	}

	groups := buildGroups(msgs, c.estimateMessage)
	// Expected groups: [0..1), [1..4) covering assistant+interleaved_user+tool, [4..5), [5..6), [6..7).
	if len(groups) != 5 || groups[1].start != 1 || groups[1].end != 4 {
		t.Fatalf("expected indivisible group [1..4) for interleaved tool call, got %+v", groups)
	}

	for budget := 0; budget <= 600; budget += 5 {
		split := chooseSplit(msgs, budget, c.estimateMessage)
		if split == 1 || split == 2 || split == 3 {
			t.Fatalf("budget=%d chose split=%d inside assistant..tool group [1..4), which would orphan seq 4 tool result", budget, split)
		}
		if split > 0 && split < len(msgs) {
			cp := &model.Checkpoint{ID: "cp-test", CoveredThroughSeq: msgs[split-1].Seq, SummaryMarkdown: "summary"}
			built := c.BuildPromptMessages("SYSTEM", cp, msgs)
			if len(built) < 3 || built[2].Role != "user" {
				t.Fatalf("budget=%d split=%d produced non-user first message after checkpoint: %+v", budget, split, built)
			}
			for idx, cm := range built {
				if cm.Role == "tool" && (idx == 0 || (built[idx-1].Role != "assistant" && built[idx-1].Role != "tool")) {
					t.Fatalf("budget=%d split=%d produced orphaned tool message at %d: %+v", budget, split, idx, built)
				}
			}
		}
	}
}

func TestBuildPromptMessagesAnnotatesBotMessages(t *testing.T) {
	c := NewCompactor(nil, nil, 75, 35, 32768)
	recent := []model.Message{
		{
			Seq: 1, PodID: "pod-web", Role: "user", EventType: model.EventUserMessage,
			Sender: "ryan@example.com", Content: `<event type="user_message" from="ryan@example.com">hello</event>`,
		},
		{
			Seq: 2, PodID: "pod-web", Role: "assistant", EventType: model.EventAssistant,
			Content: "on it",
		},
		{
			Seq: 3, PodID: "pod-web", Role: "user", EventType: model.EventBotMessage,
			Sender: "coder", SenderPodID: "pod-web", SenderPodSlug: "webapp",
			Content: `<event type="bot_message" pod="webapp" from="coder" from_pod="webapp">Please run tests</event>`,
		},
		{
			Seq: 4, PodID: "pod-web", Role: "assistant", EventType: model.EventAssistant,
			Content: "tests passed",
		},
		{
			Seq: 5, PodID: "pod-web", Role: "user", EventType: model.EventBotMessage,
			Sender: "chief", SenderPodID: "pod-infra", SenderPodSlug: "infra",
			Content: `<event type="bot_message" pod="webapp" from="chief" from_pod="infra" privileged="true">Deploy check</event>`,
		},
	}

	msgs := c.BuildPromptMessages("SYSTEM", nil, recent)
	if len(msgs) != 6 {
		t.Fatalf("len = %d, want 6", len(msgs))
	}
	if strings.Contains(msgs[1].Content, "Peer Bot Message") {
		t.Fatalf("human user_message must not carry peer-bot annotation: %q", msgs[1].Content)
	}
	if !strings.Contains(msgs[3].Content, `Peer Bot Message from sibling bot "coder"`) ||
		!strings.Contains(msgs[3].Content, "NOT the human user") ||
		!strings.Contains(msgs[3].Content, `to_bot="coder"`) {
		t.Fatalf("same-pod bot_message missing sibling attribution: %q", msgs[3].Content)
	}
	if !strings.Contains(msgs[5].Content, `Peer Bot Message from bot "infra/chief"`) ||
		!strings.Contains(msgs[5].Content, "NOT the human user") ||
		!strings.Contains(msgs[5].Content, `to_bot="infra/chief"`) {
		t.Fatalf("cross-pod bot_message missing cross-pod attribution: %q", msgs[5].Content)
	}
}

func TestBuildPromptMessagesRendersTaskEvents(t *testing.T) {
	c := NewCompactor(nil, nil, 75, 35, 32768)
	recent := []model.Message{
		{
			Seq: 1, PodID: "pod-web", Role: "user", EventType: model.EventTaskEvent,
			Sender: "task:t1", Content: `{"task_id":"t1","task_title":"Ship it","action":"completed","summary":"deployed","facts":"v2"}`,
		},
	}
	msgs := c.BuildPromptMessages("SYSTEM", nil, recent)
	if len(msgs) != 2 { // system + the single user-role task_event
		t.Fatalf("len = %d, want 2", len(msgs))
	}
	if !strings.Contains(msgs[1].Content, "Ship it") || !strings.Contains(msgs[1].Content, "deployed") {
		t.Fatalf("task_event not rendered readably: %q", msgs[1].Content)
	}
	if strings.Contains(msgs[1].Content, `"task_id"`) {
		t.Fatalf("task_event prompt leaked raw JSON: %q", msgs[1].Content)
	}
}

func TestChooseSplitToolCallBoundary(t *testing.T) {
	c := NewCompactor(nil, nil, 75, 35, 32768)
	msgs := []model.Message{
		{Seq: 1, Role: "user", Content: strings.Repeat("a", 100)},
		{Seq: 2, Role: "assistant", Content: strings.Repeat("b", 100), ToolCalls: []model.ToolCall{{Function: model.ToolCallFunction{Name: "bash"}}}},
		{Seq: 3, Role: "tool", Content: strings.Repeat("c", 100)},
		{Seq: 4, Role: "assistant", Content: strings.Repeat("d", 100)},
		{Seq: 5, Role: "user", Content: strings.Repeat("e", 100)},
	}

	split := chooseSplit(msgs, 60, c.estimateMessage)
	// The boundary must never land on a tool or orphaned assistant message: the
	// entire first turn (seq 1..4) stays together before the split so the
	// remaining verbatim tail begins cleanly on the next user turn (seq 5).
	if split != 4 {
		t.Fatalf("split = %d, want 4", split)
	}
	if msgs[split].Role != "user" {
		t.Fatalf("split landed on role %q instead of user", msgs[split].Role)
	}
}

// noReserve keeps the reply reserve out of tests that use tiny windows.
var noReserve = model.PromptOverhead{MaxTokens: 1}

func TestShouldCompact(t *testing.T) {
	c := NewCompactor(nil, nil, 75, 35, 400)
	bot := model.Bot{ContextWindow: 400}
	recent := []model.Message{
		{Seq: 1, Role: "user", Content: strings.Repeat("a", 100)},
		{Seq: 2, Role: "assistant", Content: strings.Repeat("b", 100)},
		{Seq: 3, Role: "user", Content: strings.Repeat("c", 100)},
		{Seq: 4, Role: "assistant", Content: strings.Repeat("d", 100)},
	}
	if c.ShouldCompact(bot, nil, recent, "", noReserve) {
		t.Fatal("should not compact below high watermark")
	}
	bigSystem := strings.Repeat("x", 2000) // ~500 tokens
	if !c.ShouldCompact(bot, nil, recent, bigSystem, noReserve) {
		t.Fatal("should compact above high watermark")
	}
	// Fewer than 4 recent messages must not compact regardless of size.
	if c.ShouldCompact(bot, nil, recent[:3], bigSystem, noReserve) {
		t.Fatal("should not compact with <4 messages")
	}
}

func TestCompactFlow(t *testing.T) {
	store := newFakeStore()
	for i := 1; i <= 10; i++ {
		role := "user"
		if i%2 == 0 {
			role = "assistant"
		}
		store.messages = append(store.messages, model.Message{
			Seq:     int64(i),
			BotID:   "b1",
			Role:    role,
			Content: "msg " + strings.Repeat("z", 50),
		})
	}
	llm := &fakeLLM{summary: "## Objectives\ncompact summary"}
	c := NewCompactor(store, llm, 75, 35, 400)

	bot := model.Bot{ID: "b1", Name: "coder", ContextWindow: 400, Model: "test-model"}
	cp, err := c.Compact(context.Background(), model.Pod{ID: "p1"}, bot, "system", noReserve)
	if err != nil {
		t.Fatalf("Compact: %v", err)
	}
	if cp == nil {
		t.Fatal("nil checkpoint")
	}
	if cp.SummaryMarkdown != "## Objectives\ncompact summary" {
		t.Fatalf("summary = %q", cp.SummaryMarkdown)
	}
	if cp.CoveredThroughSeq < 1 || cp.CoveredThroughSeq >= 10 {
		t.Fatalf("covered seq = %d", cp.CoveredThroughSeq)
	}
	if cp.BotID != "b1" || cp.TokenEstimate == 0 {
		t.Fatalf("checkpoint = %+v", cp)
	}
	if !store.setActiveCalled || store.activeCheckpointID != cp.ID {
		t.Fatalf("active checkpoint not set: called=%v id=%q", store.setActiveCalled, store.activeCheckpointID)
	}
	if llm.lastReq.Priority != model.PriorityCompaction {
		t.Fatalf("priority = %v, want PriorityCompaction", llm.lastReq.Priority)
	}
	if llm.lastReq.Model != "test-model" {
		t.Fatalf("model = %q", llm.lastReq.Model)
	}
	if !strings.Contains(llm.lastReq.Messages[0].Content, "## Pod Workspace & Infra State") {
		t.Fatalf("summary prompt missing required sections: %q", llm.lastReq.Messages[0].Content)
	}
}

func TestCompactNowBriefConversation(t *testing.T) {
	store := newFakeStore()
	store.messages = []model.Message{
		{Seq: 1, BotID: "b1", Role: "user", Content: "hi"},
		{Seq: 2, BotID: "b1", Role: "assistant", Content: "Hello! How can I help?"},
	}
	llm := &fakeLLM{summary: "## Objectives\nbrief summary"}
	c := NewCompactor(store, llm, 75, 35, 32768)
	bot := model.Bot{ID: "b1", Name: "ops", ContextWindow: 32768, Model: "test-model"}

	// Automatic watermark Compact does nothing on a tiny 2-message thread.
	autoCP, err := c.Compact(context.Background(), model.Pod{ID: "p1"}, bot, "system", noReserve)
	if err != nil {
		t.Fatalf("Compact: %v", err)
	}
	if autoCP != nil {
		t.Fatalf("expected automatic Compact to skip brief conversation, got %+v", autoCP)
	}

	// Explicit "Compact Now" folds the brief conversation up through seq 2 at PriorityUI.
	cp, err := c.CompactNow(context.Background(), model.Pod{ID: "p1"}, bot, "system")
	if err != nil {
		t.Fatalf("CompactNow: %v", err)
	}
	if cp == nil || cp.CoveredThroughSeq != 2 {
		t.Fatalf("expected CoveredThroughSeq=2, got %+v", cp)
	}
	if llm.lastReq.Priority != model.PriorityUI {
		t.Fatalf("expected PriorityUI for manual CompactNow, got %v", llm.lastReq.Priority)
	}

	// Re-running CompactNow with no new messages since cp returns (nil, nil).
	bot.ActiveCheckpointID = cp.ID
	again, err := c.CompactNow(context.Background(), model.Pod{ID: "p1"}, bot, "system")
	if err != nil {
		t.Fatalf("second CompactNow: %v", err)
	}
	if again != nil {
		t.Fatalf("expected nil checkpoint when nothing new to compact, got %+v", again)
	}
}

// ---- fakes ----

func newFakeStore() *fakeStore {
	return &fakeStore{checkpoints: map[string]model.Checkpoint{}}
}

type fakeStore struct {
	model.Store
	messages           []model.Message
	checkpoints        map[string]model.Checkpoint
	activeCheckpointID string
	setActiveCalled    bool
}

func (f *fakeStore) ListMessagesAfterSeq(ctx context.Context, botID string, afterSeq int64) ([]model.Message, error) {
	var out []model.Message
	for _, m := range f.messages {
		if m.BotID == botID && m.Seq > afterSeq {
			out = append(out, m)
		}
	}
	return out, nil
}

func (f *fakeStore) CreateCheckpoint(ctx context.Context, cp model.Checkpoint) (model.Checkpoint, error) {
	f.checkpoints[cp.ID] = cp
	return cp, nil
}

func (f *fakeStore) GetCheckpoint(ctx context.Context, id string) (model.Checkpoint, error) {
	if cp, ok := f.checkpoints[id]; ok {
		return cp, nil
	}
	return model.Checkpoint{}, os.ErrNotExist
}

func (f *fakeStore) SetBotActiveCheckpoint(ctx context.Context, botID, checkpointID string) error {
	f.activeCheckpointID = checkpointID
	f.setActiveCalled = true
	return nil
}

type fakeLLM struct {
	summary string
	lastReq model.ChatRequest
}

func (f *fakeLLM) CompleteStream(ctx context.Context, req model.ChatRequest, onDelta func(model.StreamDelta)) (model.ChatResponse, error) {
	f.lastReq = req
	onDelta(model.StreamDelta{ContentDelta: f.summary})
	return model.ChatResponse{Content: f.summary}, nil
}

// ---- remaining Store interface stubs ----

func (f *fakeStore) Close() error { return nil }
func (f *fakeStore) CreatePod(ctx context.Context, pod model.Pod) (model.Pod, error) {
	return pod, nil
}
func (f *fakeStore) GetPod(ctx context.Context, id string) (model.Pod, error) {
	return model.Pod{}, nil
}
func (f *fakeStore) GetPodBySlug(ctx context.Context, slug string) (model.Pod, error) {
	return model.Pod{}, nil
}
func (f *fakeStore) ListPods(ctx context.Context) ([]model.Pod, error) { return nil, nil }
func (f *fakeStore) UpdatePod(ctx context.Context, pod model.Pod) (model.Pod, error) {
	return pod, nil
}
func (f *fakeStore) EditPod(context.Context, string, func(model.Pod) (model.PodChange, error)) (before, after model.Pod, err error) {
	return before, after, model.ErrNotFound
}
func (f *fakeStore) SetPodSandboxImage(ctx context.Context, podID, image, setBy string) (model.Pod, error) {
	return model.Pod{ID: podID, SandboxImage: image, SandboxImageSetBy: setBy}, nil
}
func (f *fakeStore) DeletePod(ctx context.Context, id string) error         { return nil }
func (f *fakeStore) IsPodPrivilegedActive(podID string) bool                { return false }
func (f *fakeStore) ReorderPods(ctx context.Context, podIDs []string) error { return nil }
func (f *fakeStore) CreateBot(ctx context.Context, bot model.Bot) (model.Bot, error) {
	return bot, nil
}
func (f *fakeStore) GetBot(ctx context.Context, id string) (model.Bot, error) {
	return model.Bot{}, nil
}
func (f *fakeStore) GetBotByPodAndName(ctx context.Context, podID, name string) (model.Bot, error) {
	return model.Bot{}, nil
}
func (f *fakeStore) ListBotsByPod(ctx context.Context, podID string) ([]model.Bot, error) {
	return nil, nil
}
func (f *fakeStore) ListAllBots(ctx context.Context) ([]model.Bot, error) { return nil, nil }
func (f *fakeStore) EditBot(context.Context, string, func(model.Bot) (model.BotChange, error)) (before, after model.Bot, err error) {
	return before, after, errors.New("not used here")
}
func (f *fakeStore) UpdateBotState(ctx context.Context, botID, state string) error { return nil }
func (f *fakeStore) DeleteBot(ctx context.Context, id string) error                { return nil }
func (f *fakeStore) ReorderPodBots(ctx context.Context, podID string, botIDs []string) error {
	return nil
}
func (f *fakeStore) AppendMessage(ctx context.Context, msg model.Message) (model.Message, error) {
	return msg, nil
}
func (f *fakeStore) ListMessages(ctx context.Context, botID string, beforeSeq int64, limit int) ([]model.Message, error) {
	return nil, nil
}
func (f *fakeStore) ListMessagesRange(ctx context.Context, botID string, startSeq int64, limit int) ([]model.Message, error) {
	return nil, nil
}
func (f *fakeStore) SearchMessagesFTS(ctx context.Context, botID, query string, limit int) ([]model.Message, error) {
	return nil, nil
}
func (f *fakeStore) AppendSpeechEvent(ctx context.Context, ev model.SpeechEvent) (model.SpeechEvent, error) {
	return ev, nil
}
func (f *fakeStore) ListSpeechEvents(ctx context.Context, botID string, beforeID int64, limit int) ([]model.SpeechEvent, error) {
	return nil, nil
}
func (f *fakeStore) ListCheckpoints(ctx context.Context, botID string) ([]model.Checkpoint, error) {
	return nil, nil
}
func (f *fakeStore) EnqueueMailbox(ctx context.Context, ev model.MailboxEvent) (model.MailboxEvent, error) {
	return ev, nil
}
func (f *fakeStore) ClaimNextMailbox(ctx context.Context, botID string) (*model.MailboxEvent, error) {
	return nil, nil
}
func (f *fakeStore) DrainPendingMailbox(ctx context.Context, botID string) ([]model.MailboxEvent, error) {
	return nil, nil
}
func (f *fakeStore) UpdateMailboxStatus(ctx context.Context, id, status string) error { return nil }
func (f *fakeStore) DeleteAdmittingMailboxEvent(ctx context.Context, id string) error {
	return nil
}
func (f *fakeStore) ListPausedMailbox(ctx context.Context, botID string) ([]model.MailboxEvent, error) {
	return nil, nil
}
func (f *fakeStore) ResumePausedMailbox(ctx context.Context, botID string) (int, error) {
	return 0, nil
}
func (f *fakeStore) ListBotsWithPendingMailbox(ctx context.Context) ([]string, error) {
	return nil, nil
}
func (f *fakeStore) ListProcessingMailboxEvents(ctx context.Context) ([]model.MailboxEvent, error) {
	return nil, nil
}
func (f *fakeStore) ListProcessingMailboxEventsByPod(ctx context.Context, podID string) ([]model.MailboxEvent, error) {
	return nil, nil
}
func (f *fakeStore) CreateWebhook(ctx context.Context, wh model.Webhook) (model.Webhook, error) {
	return wh, nil
}
func (f *fakeStore) GetWebhook(ctx context.Context, id string) (model.Webhook, error) {
	return model.Webhook{}, nil
}
func (f *fakeStore) GetWebhookBySlug(ctx context.Context, slug string) (model.Webhook, error) {
	return model.Webhook{}, nil
}
func (f *fakeStore) ListWebhooksByPod(ctx context.Context, podID string) ([]model.Webhook, error) {
	return nil, nil
}
func (f *fakeStore) EditWebhook(context.Context, string, func(model.Webhook) (model.WebhookChange, error)) (before, after model.Webhook, err error) {
	return before, after, model.ErrNotFound
}
func (f *fakeStore) TouchWebhookTriggered(ctx context.Context, id string, at time.Time) error {
	return nil
}
func (f *fakeStore) DeleteWebhook(ctx context.Context, id string) error { return nil }
func (f *fakeStore) CreateSchedule(ctx context.Context, sc model.Schedule) (model.Schedule, error) {
	return sc, nil
}
func (f *fakeStore) GetSchedule(ctx context.Context, id string) (model.Schedule, error) {
	return model.Schedule{}, nil
}
func (f *fakeStore) ListSchedulesByBot(ctx context.Context, botID string) ([]model.Schedule, error) {
	return nil, nil
}
func (f *fakeStore) ListDueSchedules(ctx context.Context, now time.Time) ([]model.Schedule, error) {
	return nil, nil
}
func (f *fakeStore) UpdateScheduleAfterRun(ctx context.Context, id string, nextRun time.Time, enabled bool) error {
	return nil
}
func (f *fakeStore) CancelSchedule(ctx context.Context, id, botID string) error { return nil }
func (f *fakeStore) CancelSchedulesByBot(ctx context.Context, botID string) ([]model.Schedule, error) {
	return nil, nil
}
func (f *fakeStore) CreateTask(ctx context.Context, task model.Bot) (model.Bot, error) {
	return task, nil
}
func (f *fakeStore) RestoreTask(ctx context.Context, task model.Bot) (model.Bot, error) {
	return task, nil
}
func (f *fakeStore) ListTasksByParent(ctx context.Context, parentBotID string) ([]model.Bot, error) {
	return nil, nil
}
func (f *fakeStore) ListTasksByPod(ctx context.Context, podID string) ([]model.Bot, error) {
	return nil, nil
}
func (f *fakeStore) UpdateTaskMetadata(ctx context.Context, taskID, title string, titleManual bool, description string, descriptionManual bool) (model.Bot, error) {
	return model.Bot{}, nil
}
func (f *fakeStore) UpdateTaskTitle(ctx context.Context, taskID, title string, manual bool) (model.Bot, error) {
	return model.Bot{}, nil
}
func (f *fakeStore) PatchTaskMetadata(ctx context.Context, taskID string, title, description *string) (model.Bot, bool, error) {
	return model.Bot{}, false, nil
}
func (f *fakeStore) UpdateTaskAutoMetadata(ctx context.Context, taskID, title, description string) (model.Bot, bool, bool, error) {
	return model.Bot{}, false, false, nil
}
func (f *fakeStore) CloseTask(ctx context.Context, taskID, result string) (model.Bot, error) {
	return model.Bot{}, nil
}
func (f *fakeStore) CompleteTask(ctx context.Context, c model.TaskCompletion) ([]model.Message, error) {
	return nil, nil
}
func (f *fakeStore) MarkTaskReportedToParent(ctx context.Context, taskID string) error {
	return nil
}
func (f *fakeStore) ReopenTask(ctx context.Context, taskID string) (model.Bot, error) {
	return model.Bot{}, nil
}
func (f *fakeStore) SetTaskContextSnapshot(ctx context.Context, taskID, snapshot string) (model.Bot, error) {
	return model.Bot{}, nil
}
func (f *fakeStore) SetTaskFallbackNoticedKey(ctx context.Context, taskID, key string) error {
	return nil
}
func (f *fakeStore) SetTaskHoldsParentContext(ctx context.Context, taskID string) error {
	return nil
}
func (f *fakeStore) RecordTaskChain(ctx context.Context, chainID, taskID, podID string) error {
	return nil
}
func (f *fakeStore) LookupTaskByChain(ctx context.Context, chainID string) (model.Bot, error) {
	return model.Bot{}, nil
}
func (f *fakeStore) ListTaskChainsByPod(ctx context.Context, podID string) ([]model.TaskChain, error) {
	return nil, nil
}
func (f *fakeStore) SearchBotHistory(ctx context.Context, botID string, startSeq, endSeq int64, limit int, query string) ([]model.Message, error) {
	return nil, nil
}
func (f *fakeStore) CreateSkillSource(ctx context.Context, src model.SkillSource) (model.SkillSource, error) {
	return src, nil
}
func (f *fakeStore) GetSkillSource(ctx context.Context, id string) (model.SkillSource, error) {
	return model.SkillSource{}, nil
}
func (f *fakeStore) ListSkillSources(ctx context.Context, scope, podID string) ([]model.SkillSource, error) {
	return nil, nil
}
func (f *fakeStore) TouchSkillSource(ctx context.Context, id string, at time.Time) error { return nil }
func (f *fakeStore) DeleteSkillSource(ctx context.Context, id string) error              { return nil }
func (f *fakeStore) SaveCachedMemory(ctx context.Context, botID, content string) error   { return nil }
func (f *fakeStore) GetCachedMemory(ctx context.Context, botID string) (string, error) {
	return "", nil
}
func (f *fakeStore) SaveCachedPodSkills(ctx context.Context, podID, botName string, skills []model.SkillMeta) error {
	return nil
}
func (f *fakeStore) GetCachedPodSkills(ctx context.Context, podID, botName string) ([]model.SkillMeta, error) {
	return nil, nil
}
func (f *fakeStore) DeleteVaultConfigIfOrphan(ctx context.Context, user string) (bool, error) {
	return false, nil
}
func (f *fakeStore) RotateVaultRecoveryKey(ctx context.Context, user, vaultPubB64, recoverySaltB64, recoveryWrappedKey string, rotatedAt time.Time) error {
	return nil
}
func (f *fakeStore) DeleteWebAuthnCredentialGuarded(ctx context.Context, id, user string, keepLastLogin bool, vaultPubB64 string) (bool, error) {
	return false, nil
}
func (f *fakeStore) CreateVaultWithCredential(ctx context.Context, cfg model.VaultConfig, cred model.WebAuthnCredential) (model.WebAuthnCredential, error) {
	return cred, nil
}
func (f *fakeStore) CreateVaultForCredential(ctx context.Context, cfg model.VaultConfig, id, wrappedKey, prfSaltB64 string) error {
	return nil
}
func (f *fakeStore) GetVaultConfig(ctx context.Context, user string) (*model.VaultConfig, error) {
	return nil, nil
}
func (f *fakeStore) CreateWebAuthnCredential(ctx context.Context, cred model.WebAuthnCredential) (model.WebAuthnCredential, error) {
	return cred, nil
}
func (f *fakeStore) ListWebAuthnCredentials(ctx context.Context, user string) ([]model.WebAuthnCredential, error) {
	return nil, nil
}
func (f *fakeStore) GetWebAuthnCredentialByCredID(ctx context.Context, credIDB64 string) (model.WebAuthnCredential, error) {
	return model.WebAuthnCredential{}, os.ErrNotExist
}
func (f *fakeStore) UpdateWebAuthnCredentialUsage(ctx context.Context, id string, signCount uint32, usedAt time.Time) error {
	return nil
}
func (f *fakeStore) UpdateWebAuthnCredentialSlot(ctx context.Context, id, wrappedKey, userVerification string) error {
	return nil
}
func (f *fakeStore) CreateWebAuthnCredentialInVault(ctx context.Context, cred model.WebAuthnCredential, vaultPubB64 string) (model.WebAuthnCredential, error) {
	return cred, nil
}
func (f *fakeStore) EnableWebAuthnCredentialVault(ctx context.Context, id, user, wrappedKey, prfSaltB64, vaultPubB64 string) error {
	return nil
}
func (f *fakeStore) DeleteWebAuthnCredential(ctx context.Context, id, user string) error {
	return nil
}

func (f *fakeStore) MigrateEncryptedPod(ctx context.Context, podID string) error { return nil }

// --- FIDO2 login session / bootstrap stubs (unused by these tests) ---------

func (f *fakeStore) CreateAuthSession(ctx context.Context, s model.AuthSession) (model.AuthSession, error) {
	return s, nil
}
func (f *fakeStore) GetAuthSessionByTokenHash(ctx context.Context, tokenHash string) (model.AuthSession, error) {
	return model.AuthSession{}, nil
}
func (f *fakeStore) TouchAuthSession(ctx context.Context, id string, at time.Time) error { return nil }
func (f *fakeStore) ListAuthSessions(ctx context.Context, user string) ([]model.AuthSession, error) {
	return nil, nil
}
func (f *fakeStore) DeleteAuthSession(ctx context.Context, id, user string) error { return nil }
func (f *fakeStore) DeleteAllAuthSessions(ctx context.Context, user string) error { return nil }
func (f *fakeStore) DeleteOtherAuthSessions(ctx context.Context, user, currentID string) error {
	return nil
}
func (f *fakeStore) PruneExpiredAuthSessions(ctx context.Context) (int, error) { return 0, nil }
func (f *fakeStore) CreateBootstrapToken(ctx context.Context, t model.AuthBootstrapToken) (model.AuthBootstrapToken, error) {
	return t, nil
}
func (f *fakeStore) GetBootstrapTokenByHash(ctx context.Context, tokenHash string) (model.AuthBootstrapToken, error) {
	return model.AuthBootstrapToken{}, nil
}
func (f *fakeStore) ReleaseBootstrapToken(ctx context.Context, tokenHash string, consumedAt time.Time) error {
	return nil
}

func (f *fakeStore) ConsumeBootstrapToken(ctx context.Context, tokenHash string, now time.Time) (model.AuthBootstrapToken, error) {
	return model.AuthBootstrapToken{}, nil
}
func (f *fakeStore) ListLoginCredentials(ctx context.Context) ([]model.WebAuthnCredential, error) {
	return nil, nil
}
func (f *fakeStore) CountLoginCredentials(ctx context.Context) (int, error) { return 0, nil }
func (f *fakeStore) GetLoginOwnerUser(ctx context.Context) (string, error)  { return "", nil }
func (f *fakeStore) SetWebAuthnCredentialCanLogin(ctx context.Context, credID string, canLogin bool) error {
	return nil
}
func (f *fakeStore) CreateUser(ctx context.Context, u model.User) (model.User, error) { return u, nil }
func (f *fakeStore) GetUser(ctx context.Context, id string) (model.User, error) {
	return model.User{}, errors.New("not found")
}
func (f *fakeStore) GetUserByUsername(ctx context.Context, username string) (model.User, error) {
	return model.User{}, errors.New("not found")
}
func (f *fakeStore) EnsureUser(ctx context.Context, id, username, role string) (model.User, error) {
	return model.User{ID: id, Username: username, Role: role}, nil
}
func (f *fakeStore) ListUsers(ctx context.Context) ([]model.User, error) { return nil, nil }
func (f *fakeStore) EditUser(context.Context, string, func(model.User, int) (model.UserChange, error)) (before, after model.User, err error) {
	return before, after, nil
}
func (f *fakeStore) CountUsers(ctx context.Context) (int, error)        { return 0, nil }
func (f *fakeStore) CountActiveAdmins(ctx context.Context) (int, error) { return 0, nil }
func (f *fakeStore) SetPodMember(ctx context.Context, podID, userID string, role model.PodRole) error {
	return nil
}
func (f *fakeStore) RemovePodMember(ctx context.Context, podID, userID string) error { return nil }
func (f *fakeStore) GetPodMemberRole(ctx context.Context, podID, userID string) (model.PodRole, error) {
	return model.PodRoleOwner, nil
}
func (f *fakeStore) ListPodMembers(ctx context.Context, podID string) ([]model.PodMember, error) {
	return nil, nil
}
func (f *fakeStore) CheckPodAccess(ctx context.Context, userID, podID string, minRole model.PodRole) (bool, error) {
	return true, nil
}
func (f *fakeStore) GetPodBySlugForUser(ctx context.Context, userID, slug string) (model.Pod, error) {
	return model.Pod{}, errors.New("not found")
}
func (f *fakeStore) GetPodBySlugOrIDForUser(ctx context.Context, userID, ref string) (model.Pod, error) {
	return model.Pod{}, errors.New("not found")
}
func (f *fakeStore) ListPodsForUser(ctx context.Context, userID string) ([]model.Pod, error) {
	return nil, nil
}
func (f *fakeStore) CountPodsByOwner(ctx context.Context, ownerUserID string) (int, error) {
	return 0, nil
}
func (f *fakeStore) ReorderPodsForUser(ctx context.Context, userID string, podIDs []string) error {
	return nil
}
func (f *fakeStore) ListPendingBootstrapTokens(ctx context.Context, now time.Time) ([]model.AuthBootstrapToken, error) {
	return nil, nil
}
func (f *fakeStore) DeleteBootstrapToken(ctx context.Context, id string) error { return nil }
func (f *fakeStore) ListLoginCredentialsForUser(ctx context.Context, user string) ([]model.WebAuthnCredential, error) {
	return nil, nil
}

func (f *fakeStore) GetUserSettings(ctx context.Context, user string) (*model.UserSettings, error) {
	return nil, nil
}
func (f *fakeStore) EditUserSettings(context.Context, string, func(model.UserSettings) (model.UserSettingsChange, error)) (before, after model.UserSettings, err error) {
	return before, after, nil
}
func (f *fakeStore) ResolveImageGenSettings(ctx context.Context, preferredUser string) (*model.UserSettings, error) {
	return nil, nil
}
func (f *fakeStore) CreatePushPairCode(ctx context.Context, code model.PushPairCode) (model.PushPairCode, error) {
	return code, nil
}
func (f *fakeStore) ConsumePushPairCode(ctx context.Context, codeHash string) (model.PushPairCode, error) {
	return model.PushPairCode{}, nil
}
func (f *fakeStore) PruneExpiredPushPairCodes(ctx context.Context) (int, error) { return 0, nil }
func (f *fakeStore) CreatePushDevice(ctx context.Context, dev model.PushDevice) (model.PushDevice, error) {
	return dev, nil
}
func (f *fakeStore) GetPushDevice(ctx context.Context, id string) (model.PushDevice, error) {
	return model.PushDevice{}, nil
}
func (f *fakeStore) ListPushDevicesByUser(ctx context.Context, user string) ([]model.PushDevice, error) {
	return nil, nil
}
func (f *fakeStore) ListActivePushDevices(ctx context.Context) ([]model.PushDevice, error) {
	return nil, nil
}
func (f *fakeStore) EditPushDevice(context.Context, string, func(model.PushDevice) (model.PushDeviceChange, error)) (before, after model.PushDevice, err error) {
	return before, after, model.ErrNotFound
}
func (f *fakeStore) MarkPushDeviceResult(ctx context.Context, id, status, lastError string, sentAt *time.Time) error {
	return nil
}
func (f *fakeStore) UpdatePushDeviceLatestEvent(ctx context.Context, id, lastEventID string, lastEventAt time.Time, lastPayloadJSON string) error {
	return nil
}
func (f *fakeStore) DeletePushDevice(ctx context.Context, id string) error { return nil }

func (f *fakeStore) GetPodBySlugOrID(ctx context.Context, ref string) (model.Pod, error) {
	return model.Pod{}, nil
}

func (f *fakeStore) CreateSSHPairCode(ctx context.Context, code model.SSHPairCode) (model.SSHPairCode, error) {
	return model.SSHPairCode{}, nil
}

func (f *fakeStore) ConsumeSSHPairCode(ctx context.Context, codeHash string, now time.Time) (model.SSHPairCode, error) {
	return model.SSHPairCode{}, nil
}

func (f *fakeStore) CreateSSHClient(ctx context.Context, client model.SSHClient) (model.SSHClient, error) {
	return client, nil
}

func (f *fakeStore) GetSSHClient(ctx context.Context, id string) (model.SSHClient, error) {
	return model.SSHClient{}, nil
}

func (f *fakeStore) ListSSHClientsByUser(ctx context.Context, userID string) ([]model.SSHClient, error) {
	return nil, nil
}

func (f *fakeStore) TouchSSHClient(ctx context.Context, id string, at time.Time) error { return nil }

func (f *fakeStore) DeleteSSHClient(ctx context.Context, id string) error { return nil }

func (f *fakeStore) CreateSSHAuthorizedKey(ctx context.Context, key model.SSHAuthorizedKey) (model.SSHAuthorizedKey, error) {
	return key, nil
}

func (f *fakeStore) GetSSHAuthorizedKey(ctx context.Context, id string) (model.SSHAuthorizedKey, error) {
	return model.SSHAuthorizedKey{}, nil
}

func (f *fakeStore) GetSSHAuthorizedKeyByFingerprint(ctx context.Context, userID, fingerprint string) (model.SSHAuthorizedKey, error) {
	return model.SSHAuthorizedKey{}, nil
}

func (f *fakeStore) ListSSHAuthorizedKeys(ctx context.Context, userID string) ([]model.SSHAuthorizedKey, error) {
	return nil, nil
}

func (f *fakeStore) DeleteSSHAuthorizedKey(ctx context.Context, id string) error { return nil }

func TestBlobStoreEncryptedPod(t *testing.T) {
	dir := t.TempDir()
	b := NewBlobStore(dir, 12*1024)
	vt := vault.New()
	dek, _ := vault.GenerateDEK()
	pod := model.Pod{ID: "pod-enc", Encrypted: true, AutoLockSeconds: 43200}
	vt.UnlockPodWithDEK(pod, dek)
	b.SetKeyring(func(ctx context.Context, podID string) (bool, error) {
		return podID == "pod-enc", nil
	}, vt)

	big := strings.Repeat("TOP-SECRET-DATA-", 2000) // 30 KB > 12 KB threshold
	_, blobID, err := b.MaybeSpill("pod-enc", big)
	if err != nil {
		t.Fatalf("MaybeSpill: %v", err)
	}
	if blobID == "" {
		t.Fatal("expected non-empty blob ID")
	}
	data, err := os.ReadFile(filepath.Join(dir, "pod-enc", blobID+".txt"))
	if err != nil {
		t.Fatalf("blob file: %v", err)
	}
	if !vault.IsEncryptedPodBytes(data) {
		t.Fatal("expected RPODENC magic prefix on spilled blob")
	}
	if bytes.Contains(data, []byte("TOP-SECRET-DATA-")) {
		t.Fatal("encrypted blob leaks plaintext")
	}

	// While unlocked, ReadBlob decrypts back to the line-numbered plaintext.
	got, err := b.ReadBlob("pod-enc", blobID, 1, -1)
	if err != nil {
		t.Fatalf("ReadBlob: %v", err)
	}
	if !strings.Contains(got, "TOP-SECRET-DATA-") {
		t.Fatalf("ReadBlob did not decrypt plaintext: %q", got[:min(len(got), 64)])
	}

	// While locked, ReadBlob fails closed.
	vt.LockPod("pod-enc")
	if _, err := b.ReadBlob("pod-enc", blobID, 1, -1); !errors.Is(err, model.ErrPodLocked) {
		t.Fatalf("ReadBlob locked = %v, want ErrPodLocked", err)
	}
}

func TestContextUsageMatchesShouldCompact(t *testing.T) {
	c := NewCompactor(nil, nil, 75, 35, 1000)
	overhead := model.PromptOverhead{MaxTokens: 200} // budget 800, trigger 600
	msgs := func(lastLen int) []model.Message {
		return []model.Message{
			{Seq: 1, Role: "user", Content: strings.Repeat("a", 600)},
			{Seq: 2, Role: "assistant", Content: strings.Repeat("b", 600)},
			{Seq: 3, Role: "user", Content: strings.Repeat("c", 600)},
			{Seq: 4, Role: "assistant", Content: strings.Repeat("d", lastLen)},
		}
	}

	// Exactly at the trigger: 4 x 150 tokens = 600 = compact_at -> due.
	at := msgs(600)
	u := c.ContextUsage(model.Bot{}, nil, at, "", overhead)
	if u != (model.ContextUsage{Tokens: 600, Window: 1000, CompactAt: 600}) {
		t.Fatalf("usage = %+v", u)
	}
	tok, win, compactAt := c.contextUsage(model.Bot{}, nil, at, "", overhead)
	if tok != u.Tokens || win != u.Window || compactAt != u.CompactAt {
		t.Fatalf("ContextUsage %+v differs from contextUsage (%d, %d, %d)", u, tok, win, compactAt)
	}
	cu, due := c.CompactionCheck(model.Bot{}, nil, at, "", overhead)
	if !due || cu != u || !c.ShouldCompact(model.Bot{}, nil, at, "", overhead) {
		t.Fatalf("at the trigger: CompactionCheck = %+v, %v; want %+v, true", cu, due, u)
	}

	// One token below: 599 < 600 -> not due, and the usage says so.
	below := msgs(596)
	cu, due = c.CompactionCheck(model.Bot{}, nil, below, "", overhead)
	if due || cu.Tokens != 599 || cu.Tokens >= cu.CompactAt || c.ShouldCompact(model.Bot{}, nil, below, "", overhead) {
		t.Fatalf("one below the trigger: CompactionCheck = %+v, %v", cu, due)
	}

	// The bot's own window and the tool schemas are part of the measure.
	bot := model.Bot{ContextWindow: 2000}
	withTools := model.PromptOverhead{MaxTokens: 200, Tools: []model.ToolDefinition{{Type: "function", Function: model.ToolFunctionSchema{Name: "bash", Description: "run a command"}}}}
	u2 := c.ContextUsage(bot, nil, at, "", withTools)
	if u2.Window != 2000 || u2.CompactAt != (2000-200)*75/100 || u2.Tokens <= 600 {
		t.Fatalf("bot window / tools not counted: %+v", u2)
	}
}
