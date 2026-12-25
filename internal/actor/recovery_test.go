package actor

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/EnigmaCurry/ratchet/internal/compaction"
	"github.com/EnigmaCurry/ratchet/internal/config"
	"github.com/EnigmaCurry/ratchet/internal/model"
	"github.com/EnigmaCurry/ratchet/internal/store"
	"github.com/EnigmaCurry/ratchet/internal/vault"
)

type realRecoveryHarness struct {
	dbPath    string
	st        *store.SQLiteStore
	vt        *vault.Vault
	sandbox   *fakeSandbox
	llm       *fakeLLM
	compactor *compaction.Compactor
	hub       *EventHub
	logs      *LogBuffer
	stop      func() // of the engine that openCard has started
}

func newRealRecoveryHarness(t *testing.T) *realRecoveryHarness {
	t.Helper()
	dbPath := filepath.Join(t.TempDir(), "recovery.db")
	st, err := store.Open(dbPath)
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })

	vt := vault.New()
	st.SetKeyring(vt)

	sb := newFakeSandbox()
	llm := newFakeLLM()
	comp := compaction.NewCompactor(st, llm, 75, 35, 32768)
	hub := NewEventHub()
	logs := NewLogBuffer(100, hub)

	return &realRecoveryHarness{
		dbPath:    dbPath,
		st:        st,
		vt:        vt,
		sandbox:   sb,
		llm:       llm,
		compactor: comp,
		hub:       hub,
		logs:      logs,
	}
}

// exec changes the database behind the store's back.
func (h *realRecoveryHarness) exec(t *testing.T, query string, args ...any) {
	t.Helper()
	db, err := sql.Open("sqlite", h.dbPath+"?_pragma=busy_timeout(10000)")
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err := db.Exec(query, args...); err != nil {
		t.Fatal(err)
	}
}

func (h *realRecoveryHarness) newEngine() *Engine {
	return NewEngine(Deps{
		Cfg:       config.Config{MaxBotHops: 12},
		Store:     h.st,
		Sandbox:   h.sandbox,
		LLM:       h.llm,
		Searcher:  &fakeSearcher{},
		Fetcher:   &fakeFetcher{},
		Skills:    &fakeSkills{},
		Blobs:     newFakeBlobs(),
		Compactor: h.compactor,
		Hub:       h.hub,
		Logs:      h.logs,
		IsPodLocked: func(pod model.Pod) bool {
			if !pod.Encrypted {
				return false
			}
			locked, _ := h.vt.PodLockState(pod)
			return locked
		},
		PeekPodDEK: h.vt.PeekPodDEK,
	})
}

func TestRecoveryStartupDanglingToolCallPreservesSiblingsAndNeverRerunsTool(t *testing.T) {
	h := newRealRecoveryHarness(t)
	ctx := context.Background()

	pod, err := h.st.CreatePod(ctx, model.Pod{ID: "pod-rec-1", Slug: "rec1", DisplayName: "Recovery 1"})
	if err != nil {
		t.Fatal(err)
	}
	bot, err := h.st.CreateBot(ctx, model.Bot{
		ID:           "bot-rec-1",
		PodID:        pod.ID,
		Name:         "builder",
		DisplayName:  "Builder",
		Model:        "rec-model",
		SystemPrompt: "You are builder.",
		State:        model.BotStateRunningTool, // stale transient state from crash
	})
	if err != nil {
		t.Fatal(err)
	}

	// Simulate an in-flight turn interrupted mid-tool-batch:
	// - tc_done already completed before the crash
	// - tc_interrupted had no tool result written when the daemon died
	userEnv := `<event type="user_message" pod="rec1" from="ryan" time="2026-12-15T00:00:00Z">Deploy and check health</event>`
	if _, err := h.st.AppendMessage(ctx, model.Message{
		BotID:     bot.ID,
		PodID:     pod.ID,
		Role:      "user",
		EventType: model.EventUserMessage,
		Sender:    "ryan",
		ChainID:   "chain-crash-1",
		HopCount:  2,
		Content:   userEnv,
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := h.st.AppendMessage(ctx, model.Message{
		BotID:     bot.ID,
		PodID:     pod.ID,
		Role:      "assistant",
		EventType: model.EventAssistant,
		ChainID:   "chain-crash-1",
		HopCount:  2,
		Content:   "Running preflight and deploy.",
		ToolCalls: []model.ToolCall{
			{
				ID:   "tc_done",
				Type: "function",
				Function: model.ToolCallFunction{
					Name:      "bash",
					Arguments: `{"command":"echo preflight-ok"}`,
				},
			},
			{
				ID:   "tc_interrupted",
				Type: "function",
				Function: model.ToolCallFunction{
					Name:      "bash",
					Arguments: `{"command":"./deploy.sh --prod"}`,
				},
			},
		},
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := h.st.AppendMessage(ctx, model.Message{
		BotID:      bot.ID,
		PodID:      pod.ID,
		Role:       "tool",
		EventType:  model.EventToolResult,
		ChainID:    "chain-crash-1",
		HopCount:   2,
		ToolCallID: "tc_done",
		Content:    "exit_code: 0\npreflight-ok",
	}); err != nil {
		t.Fatal(err)
	}

	payload, _ := json.Marshal(inboxPayload{Content: userEnv, Sender: "ryan", AlreadyAppended: true})
	if _, err := h.st.EnqueueMailbox(ctx, model.MailboxEvent{
		ID:        "mb-stranded-1",
		BotID:     bot.ID,
		PodID:     pod.ID,
		EventType: model.EventUserMessage,
		Payload:   payload,
		ChainID:   "chain-crash-1",
		HopCount:  2,
		Status:    model.MailboxProcessing,
	}); err != nil {
		t.Fatal(err)
	}

	// Configure the recovery LLM reply (plain final reply, no new tool calls).
	h.llm.byModel["rec-model"] = []model.ChatResponse{
		{Content: "I see deploy.sh was interrupted by a restart and not re-run; checking with you before retrying."},
	}

	sseCh, unsub := h.hub.Subscribe()
	defer unsub()

	eng := h.newEngine()
	runCtx, cancel := context.WithCancel(context.Background())
	defer cancel()
	if err := eng.Start(runCtx); err != nil {
		t.Fatalf("Engine.Start: %v", err)
	}

	waitFor(t, func() bool {
		if h.llm.requestCount() < 1 {
			return false
		}
		b, gerr := h.st.GetBot(ctx, bot.ID)
		return gerr == nil && b.State == model.BotStateSleeping
	}, "recovery turn completed and bot settled to sleeping")

	// 1. NEVER re-run the interrupted bash tool automatically!
	h.sandbox.mu.Lock()
	bashCalls := len(h.sandbox.bashCalls)
	h.sandbox.mu.Unlock()
	if bashCalls != 0 {
		t.Fatalf("expected 0 automatic bash executions during recovery, got %d", bashCalls)
	}

	// 2. Old processing mailbox event must be marked done (zero processing rows remain).
	procLeft, err := h.st.ListProcessingMailboxEvents(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if len(procLeft) != 0 {
		t.Fatalf("expected 0 processing mailbox events after recovery, got %+v", procLeft)
	}

	// 3. Verify persisted transcript messages:
	//    seq 1: user
	//    seq 2: assistant (tc_done, tc_interrupted)
	//    seq 3: tool (tc_done preserved)
	//    seq 4: tool (tc_interrupted synthetic error)
	//    seq 5: user (system_notice recovery wake)
	//    seq 6: assistant (recovery reply)
	msgs, err := h.st.ListMessagesAfterSeq(ctx, bot.ID, 0)
	if err != nil {
		t.Fatal(err)
	}
	if len(msgs) != 6 {
		t.Fatalf("expected 6 messages in transcript, got %d: %+v", len(msgs), msgs)
	}
	if msgs[2].ToolCallID != "tc_done" || !strings.Contains(msgs[2].Content, "preflight-ok") {
		t.Fatalf("answered sibling tool result not preserved at msgs[2]: %+v", msgs[2])
	}
	if msgs[3].Role != "tool" || msgs[3].EventType != model.EventToolResult || msgs[3].ToolCallID != "tc_interrupted" {
		t.Fatalf("expected synthetic tool result for tc_interrupted at msgs[3], got %+v", msgs[3])
	}
	if msgs[3].Content != InterruptedToolResultContent {
		t.Fatalf("unexpected synthetic tool content: %q", msgs[3].Content)
	}
	if msgs[3].ChainID != "chain-crash-1" || msgs[3].HopCount != 2 {
		t.Fatalf("synthetic tool result did not inherit ChainID/HopCount: %+v", msgs[3])
	}
	if msgs[4].Role != "user" || msgs[4].EventType != model.EventSystemNotice {
		t.Fatalf("expected user-role EventSystemNotice at msgs[4], got %+v", msgs[4])
	}
	if msgs[5].Role != "assistant" || !strings.Contains(msgs[5].Content, "interrupted by a restart") {
		t.Fatalf("expected recovery assistant reply at msgs[5], got %+v", msgs[5])
	}

	// 4. Verify the real Compactor.BuildPromptMessages passed BOTH the synthetic
	//    interrupted tool result AND the recovery system notice to the LLM!
	reqs := h.llm.requestsFor("rec-model")
	if len(reqs) != 1 {
		t.Fatalf("expected 1 LLM request, got %d", len(reqs))
	}
	var sawSyntheticToolInPrompt, sawNoticeInPrompt bool
	for _, cm := range reqs[0].Messages {
		if cm.Role == "tool" && cm.ToolCallID == "tc_interrupted" && strings.Contains(cm.Content, "interrupted by Ratchet daemon restart") {
			sawSyntheticToolInPrompt = true
		}
		if cm.Role == "user" && strings.Contains(cm.Content, "interrupted by a Ratchet daemon restart") {
			sawNoticeInPrompt = true
		}
	}
	if !sawSyntheticToolInPrompt {
		t.Fatalf("LLM prompt missing synthetic interrupted tool result: %+v", reqs[0].Messages)
	}
	if !sawNoticeInPrompt {
		t.Fatalf("LLM prompt missing recovery system_notice wake: %+v", reqs[0].Messages)
	}

	// 5. Verify SSE broadcast included message_created for the synthetic tool result.
	events := drainEvents(t, sseCh)
	var sawToolSSE bool
	for _, ev := range events {
		if ev.Type == "message_created" {
			if m, ok := ev.Payload.(model.Message); ok && m.Role == "tool" && m.ToolCallID == "tc_interrupted" {
				sawToolSSE = true
			}
		}
	}
	if !sawToolSSE {
		t.Fatalf("expected message_created SSE for synthetic tool result")
	}
}

func TestRecoveryStartupInterruptedMidLLMNoToolCalls(t *testing.T) {
	h := newRealRecoveryHarness(t)
	ctx := context.Background()

	pod, _ := h.st.CreatePod(ctx, model.Pod{ID: "pod-midllm", Slug: "midllm", DisplayName: "Mid LLM"})
	bot, _ := h.st.CreateBot(ctx, model.Bot{
		ID:    "bot-midllm",
		PodID: pod.ID,
		Name:  "writer",
		Model: "writer-model",
		State: model.BotStateThinking,
	})

	// Earlier completed turn that used a tool (must NOT be touched).
	_, _ = h.st.AppendMessage(ctx, model.Message{BotID: bot.ID, PodID: pod.ID, Role: "user", EventType: model.EventUserMessage, Content: "turn 1"})
	_, _ = h.st.AppendMessage(ctx, model.Message{
		BotID: bot.ID, PodID: pod.ID, Role: "assistant", EventType: model.EventAssistant,
		ToolCalls: []model.ToolCall{{ID: "tc_old", Type: "function", Function: model.ToolCallFunction{Name: "bash", Arguments: `{"command":"pwd"}`}}},
	})
	_, _ = h.st.AppendMessage(ctx, model.Message{BotID: bot.ID, PodID: pod.ID, Role: "tool", EventType: model.EventToolResult, ToolCallID: "tc_old", Content: "/workspace"})
	_, _ = h.st.AppendMessage(ctx, model.Message{BotID: bot.ID, PodID: pod.ID, Role: "assistant", EventType: model.EventAssistant, Content: "Turn 1 complete."})

	// Second turn: user message persisted, claimed into processing, then daemon crashed mid-LLM stream.
	userEnv := `<event type="user_message" pod="midllm" from="ryan" time="2026-12-15T01:00:00Z">Summarize our architecture</event>`
	_, _ = h.st.AppendMessage(ctx, model.Message{
		BotID:     bot.ID,
		PodID:     pod.ID,
		Role:      "user",
		EventType: model.EventUserMessage,
		Sender:    "ryan",
		ChainID:   "chain-midllm",
		Content:   userEnv,
	})
	payload, _ := json.Marshal(inboxPayload{Content: userEnv, Sender: "ryan", AlreadyAppended: true})
	_, _ = h.st.EnqueueMailbox(ctx, model.MailboxEvent{
		ID:        "mb-midllm",
		BotID:     bot.ID,
		PodID:     pod.ID,
		EventType: model.EventUserMessage,
		Payload:   payload,
		ChainID:   "chain-midllm",
		Status:    model.MailboxProcessing,
	})

	h.llm.byModel["writer-model"] = []model.ChatResponse{
		{Content: "Here is the architecture summary after recovering."},
	}

	eng := h.newEngine()
	runCtx, cancel := context.WithCancel(context.Background())
	defer cancel()
	if err := eng.Start(runCtx); err != nil {
		t.Fatalf("Engine.Start: %v", err)
	}

	waitFor(t, func() bool {
		if h.llm.requestCount() < 1 {
			return false
		}
		b, gerr := h.st.GetBot(ctx, bot.ID)
		return gerr == nil && b.State == model.BotStateSleeping
	}, "mid-LLM recovery turn finished")

	procLeft, _ := h.st.ListProcessingMailboxEvents(ctx)
	if len(procLeft) != 0 {
		t.Fatalf("expected 0 processing events left, got %+v", procLeft)
	}

	msgs, err := h.st.ListMessagesAfterSeq(ctx, bot.ID, 0)
	if err != nil {
		t.Fatal(err)
	}
	// 4 from turn 1 + user + system_notice + assistant reply = 7 messages; zero synthetic tool results.
	if len(msgs) != 7 {
		t.Fatalf("expected 7 messages, got %d: %+v", len(msgs), msgs)
	}
	for _, m := range msgs[4:] {
		if m.Role == "tool" {
			t.Fatalf("unexpected synthetic tool result when interrupted mid-LLM: %+v", m)
		}
	}
	if msgs[5].Role != "user" || msgs[5].EventType != model.EventSystemNotice {
		t.Fatalf("expected system_notice at msgs[5], got %+v", msgs[5])
	}
	if msgs[6].Role != "assistant" || !strings.Contains(msgs[6].Content, "architecture summary") {
		t.Fatalf("expected assistant reply at msgs[6], got %+v", msgs[6])
	}
}

func TestRecoveryIdempotencyAndMultipleStrandedRows(t *testing.T) {
	h := newRealRecoveryHarness(t)
	ctx := context.Background()

	pod, _ := h.st.CreatePod(ctx, model.Pod{ID: "pod-idem", Slug: "idem", DisplayName: "Idempotent"})
	bot, _ := h.st.CreateBot(ctx, model.Bot{
		ID:    "bot-idem",
		PodID: pod.ID,
		Name:  "worker",
		Model: "idem-model",
	})

	_, _ = h.st.AppendMessage(ctx, model.Message{
		BotID: bot.ID, PodID: pod.ID, Role: "user", EventType: model.EventUserMessage, Content: "do work",
	})
	_, _ = h.st.AppendMessage(ctx, model.Message{
		BotID: bot.ID, PodID: pod.ID, Role: "assistant", EventType: model.EventAssistant,
		ToolCalls: []model.ToolCall{{ID: "tc_idem_1", Type: "function", Function: model.ToolCallFunction{Name: "bash", Arguments: `{"command":"date"}`}}},
	})
	// Defensive: two stranded processing rows for the same bot (e.g. primary turn + drained mid-turn event).
	p1, _ := json.Marshal(inboxPayload{Content: "do work", AlreadyAppended: true})
	_, _ = h.st.EnqueueMailbox(ctx, model.MailboxEvent{
		ID: "mb-idem-1", BotID: bot.ID, PodID: pod.ID, EventType: model.EventUserMessage,
		Payload: p1, ChainID: "c-idem", Status: model.MailboxProcessing, CreatedAt: time.Now().UTC().Add(-2 * time.Minute),
	})
	_, _ = h.st.EnqueueMailbox(ctx, model.MailboxEvent{
		ID: "mb-idem-2", BotID: bot.ID, PodID: pod.ID, EventType: model.EventBotMessage,
		Payload: p1, ChainID: "c-idem", Status: model.MailboxProcessing, CreatedAt: time.Now().UTC().Add(-1 * time.Minute),
	})

	h.llm.byModel["idem-model"] = []model.ChatResponse{
		{Content: "Recovered once cleanly."},
	}

	eng := h.newEngine()
	runCtx, cancel := context.WithCancel(context.Background())
	defer cancel()
	eng.baseCtx = runCtx

	// Call RecoverInterruptedTurns twice back-to-back, then once more after completion.
	eng.RecoverInterruptedTurns(runCtx)
	eng.RecoverInterruptedTurns(runCtx)

	waitFor(t, func() bool {
		if h.llm.requestCount() < 1 {
			return false
		}
		b, gerr := h.st.GetBot(ctx, bot.ID)
		return gerr == nil && b.State == model.BotStateSleeping
	}, "single recovery turn finished")

	eng.RecoverInterruptedTurns(runCtx)
	time.Sleep(30 * time.Millisecond)

	if got := h.llm.requestCount(); got != 1 {
		t.Fatalf("expected exactly 1 recovery LLM turn across repeated RecoverInterruptedTurns calls, got %d", got)
	}

	msgs, err := h.st.ListMessagesAfterSeq(ctx, bot.ID, 0)
	if err != nil {
		t.Fatal(err)
	}
	var toolResults, notices int
	for _, m := range msgs {
		if m.Role == "tool" && m.ToolCallID == "tc_idem_1" {
			toolResults++
		}
		if m.EventType == model.EventSystemNotice {
			notices++
		}
	}
	if toolResults != 1 {
		t.Fatalf("expected exactly 1 synthetic tool result for tc_idem_1, got %d", toolResults)
	}
	if notices != 1 {
		t.Fatalf("expected exactly 1 recovery wake notice for bot with 2 processing rows, got %d", notices)
	}
}

func TestRecoveryEncryptedPodDeferralAndUnlock(t *testing.T) {
	h := newRealRecoveryHarness(t)
	ctx := context.Background()

	dek := make([]byte, 32)
	for i := range dek {
		dek[i] = byte(0x21 + i)
	}
	pod, err := h.st.CreatePod(ctx, model.Pod{
		ID:              "pod-enc-defer",
		Slug:            "encdefer",
		DisplayName:     "Encrypted Defer",
		Encrypted:       true,
		AutoLockSeconds: 3600,
	})
	if err != nil {
		t.Fatal(err)
	}
	h.vt.UnlockPodWithDEK(pod, dek)

	bot, err := h.st.CreateBot(ctx, model.Bot{
		ID:    "bot-enc-defer",
		PodID: pod.ID,
		Name:  "vaultbot",
		Model: "vault-model",
		State: model.BotStateRunningTool,
	})
	if err != nil {
		t.Fatal(err)
	}

	userEnv := `<event type="user_message" pod="encdefer" from="ryan" time="2026-12-15T02:00:00Z">Check encrypted workspace</event>`
	if _, err := h.st.AppendMessage(ctx, model.Message{
		BotID: bot.ID, PodID: pod.ID, Role: "user", EventType: model.EventUserMessage, Content: userEnv, ChainID: "chain-enc-1",
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := h.st.AppendMessage(ctx, model.Message{
		BotID: bot.ID, PodID: pod.ID, Role: "assistant", EventType: model.EventAssistant, ChainID: "chain-enc-1",
		ToolCalls: []model.ToolCall{{ID: "tc_enc_1", Type: "function", Function: model.ToolCallFunction{Name: "bash", Arguments: `{"command":"ls -la /workspace"}`}}},
	}); err != nil {
		t.Fatal(err)
	}
	payload, _ := json.Marshal(inboxPayload{Content: userEnv, Sender: "ryan", AlreadyAppended: true})
	if _, err := h.st.EnqueueMailbox(ctx, model.MailboxEvent{
		ID: "mb-enc-1", BotID: bot.ID, PodID: pod.ID, EventType: model.EventUserMessage,
		Payload: payload, ChainID: "chain-enc-1", Status: model.MailboxProcessing,
	}); err != nil {
		t.Fatal(err)
	}

	// Simulate daemon restart: wipe DEK so the encrypted Pod boots locked.
	h.vt.LockPod(pod.ID)

	h.llm.byModel["vault-model"] = []model.ChatResponse{
		{Content: "Pod unlocked; saw the interrupted tool notice and did not re-run automatically."},
	}

	eng := h.newEngine()
	runCtx, cancel := context.WithCancel(context.Background())
	defer cancel()
	if err := eng.Start(runCtx); err != nil {
		t.Fatalf("Engine.Start while encrypted pod locked: %v", err)
	}
	time.Sleep(40 * time.Millisecond)

	// While locked: processing row must stay untouched in processing, zero LLM or sandbox calls, zero error logs.
	if got := h.llm.requestCount(); got != 0 {
		t.Fatalf("expected 0 LLM calls while encrypted pod is locked, got %d", got)
	}
	stillProc, err := h.st.ListProcessingMailboxEventsByPod(ctx, pod.ID)
	if err != nil {
		t.Fatalf("ListProcessingMailboxEventsByPod while locked: %v", err)
	}
	if len(stillProc) != 1 || stillProc[0].ID != "mb-enc-1" || stillProc[0].Status != model.MailboxProcessing {
		t.Fatalf("expected processing row mb-enc-1 untouched while locked, got %+v", stillProc)
	}
	for _, entry := range h.logs.List() {
		if entry.Level == "error" {
			t.Fatalf("unexpected error log during locked-pod startup: %+v", entry)
		}
	}

	// Now unlock the encrypted Pod and trigger RecoverPodInterruptedTurns!
	h.vt.UnlockPodWithDEK(pod, dek)
	eng.RecoverPodInterruptedTurns(runCtx, pod.ID)

	waitFor(t, func() bool {
		if h.llm.requestCount() < 1 {
			return false
		}
		b, gerr := h.st.GetBot(ctx, bot.ID)
		return gerr == nil && b.State == model.BotStateSleeping
	}, "encrypted pod recovery turn completed after unlock")

	h.sandbox.mu.Lock()
	bashCalls := len(h.sandbox.bashCalls)
	h.sandbox.mu.Unlock()
	if bashCalls != 0 {
		t.Fatalf("expected 0 automatic bash calls after unlock recovery, got %d", bashCalls)
	}

	afterUnlockProc, err := h.st.ListProcessingMailboxEventsByPod(ctx, pod.ID)
	if err != nil || len(afterUnlockProc) != 0 {
		t.Fatalf("expected 0 processing rows after unlock recovery, got %+v, %v", afterUnlockProc, err)
	}

	msgs, err := h.st.ListMessagesAfterSeq(ctx, bot.ID, 0)
	if err != nil {
		t.Fatal(err)
	}
	if len(msgs) != 5 {
		t.Fatalf("expected 5 decrypted messages after unlock recovery, got %d: %+v", len(msgs), msgs)
	}
	if msgs[2].Role != "tool" || msgs[2].ToolCallID != "tc_enc_1" || msgs[2].Content != InterruptedToolResultContent {
		t.Fatalf("expected synthetic tool result at msgs[2], got %+v", msgs[2])
	}
	if msgs[3].Role != "user" || msgs[3].EventType != model.EventSystemNotice {
		t.Fatalf("expected system_notice at msgs[3], got %+v", msgs[3])
	}
	if msgs[4].Role != "assistant" || !strings.Contains(msgs[4].Content, "Pod unlocked") {
		t.Fatalf("expected assistant recovery reply at msgs[4], got %+v", msgs[4])
	}
}

func TestRecoveryOpenTaskRecoversWhileClosedTaskAndArchivedBotSkip(t *testing.T) {
	h := newRealRecoveryHarness(t)
	ctx := context.Background()

	pod, _ := h.st.CreatePod(ctx, model.Pod{ID: "pod-skip", Slug: "skip", DisplayName: "Skip & Tasks"})

	// 1. Archived bot with stranded processing row + dangling tool call.
	archivedBot, err := h.st.CreateBot(ctx, model.Bot{
		ID:    "bot-archived",
		PodID: pod.ID,
		Name:  "oldbot",
		Model: "archived-model",
	})
	if err != nil {
		t.Fatal(err)
	}

	// 2. Active parent bot with one CLOSED task and one OPEN task.
	parentBot, err := h.st.CreateBot(ctx, model.Bot{
		ID:    "bot-parent-active",
		PodID: pod.ID,
		Name:  "lead",
		Model: "lead-model",
	})
	if err != nil {
		t.Fatal(err)
	}
	closedTask, err := h.st.CreateTask(ctx, model.Bot{
		ID:          "task-closed",
		ParentBotID: parentBot.ID,
		TaskTitle:   "Already closed task",
		TaskOrigin:  model.TaskOriginUser,
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := h.st.CloseTask(ctx, closedTask.ID, "closed before restart"); err != nil {
		t.Fatal(err)
	}
	openTask, err := h.st.CreateTask(ctx, model.Bot{
		ID:          "task-open",
		ParentBotID: parentBot.ID,
		TaskTitle:   "Active open task",
		TaskOrigin:  model.TaskOriginUser,
	})
	if err != nil {
		t.Fatal(err)
	}

	seedDanglingTurn := func(target model.Bot, mbID, tcID string) {
		_, err := h.st.AppendMessage(ctx, model.Message{
			BotID: target.ID, PodID: pod.ID, Role: "user", EventType: model.EventUserMessage, Content: "work on " + target.ID,
		})
		if err != nil {
			t.Fatal(err)
		}
		_, err = h.st.AppendMessage(ctx, model.Message{
			BotID: target.ID, PodID: pod.ID, Role: "assistant", EventType: model.EventAssistant,
			ToolCalls: []model.ToolCall{{ID: tcID, Type: "function", Function: model.ToolCallFunction{Name: "bash", Arguments: `{"command":"true"}`}}},
		})
		if err != nil {
			t.Fatal(err)
		}
		pl, _ := json.Marshal(inboxPayload{Content: "work", AlreadyAppended: true})
		_, err = h.st.EnqueueMailbox(ctx, model.MailboxEvent{
			ID: mbID, BotID: target.ID, PodID: pod.ID, EventType: model.EventUserMessage,
			Payload: pl, Status: model.MailboxProcessing,
		})
		if err != nil {
			t.Fatal(err)
		}
	}

	seedDanglingTurn(archivedBot, "mb-arch", "tc_arch")
	h.exec(t, `UPDATE bots SET archived = 1 WHERE id = ?`, archivedBot.ID) // as an older version left it: UpdateBot drops the event
	seedDanglingTurn(closedTask, "mb-closed-task", "tc_closed_task")
	seedDanglingTurn(openTask, "mb-open-task", "tc_open_task")

	// Open task uses its parent's model ("lead-model").
	h.llm.byModel["lead-model"] = []model.ChatResponse{
		{Content: "Open task recovered cleanly."},
	}

	eng := h.newEngine()
	runCtx, cancel := context.WithCancel(context.Background())
	defer cancel()
	if err := eng.Start(runCtx); err != nil {
		t.Fatalf("Engine.Start: %v", err)
	}

	waitFor(t, func() bool {
		if h.llm.requestCount() < 1 {
			return false
		}
		tk, gerr := h.st.GetBot(ctx, openTask.ID)
		return gerr == nil && tk.State == model.BotStateSleeping
	}, "open task recovery turn finished")
	time.Sleep(30 * time.Millisecond)

	// All 3 stranded processing events must now be marked done (so none loop forever).
	procLeft, err := h.st.ListProcessingMailboxEvents(ctx)
	if err != nil || len(procLeft) != 0 {
		t.Fatalf("expected 0 processing events remaining, got %+v, %v", procLeft, err)
	}

	// Archived bot & closed task must NOT have woken or received synthetic messages.
	if reqs := h.llm.requestsFor("archived-model"); len(reqs) != 0 {
		t.Fatalf("archived bot should never wake on recovery, got %d LLM calls", len(reqs))
	}
	if reqs := h.llm.requestsFor("lead-model"); len(reqs) != 1 {
		t.Fatalf("expected only openTask (1 LLM call on lead-model) to wake, got %d", len(reqs))
	}
	archMsgs, _ := h.st.ListMessagesAfterSeq(ctx, archivedBot.ID, 0)
	if len(archMsgs) != 2 {
		t.Fatalf("archived bot messages should be untouched (len 2), got %d: %+v", len(archMsgs), archMsgs)
	}
	closedMsgs, _ := h.st.ListMessagesAfterSeq(ctx, closedTask.ID, 0)
	if len(closedMsgs) != 2 {
		t.Fatalf("closed task messages should be untouched (len 2), got %d: %+v", len(closedMsgs), closedMsgs)
	}
	reloadedClosed, _ := h.st.GetBot(ctx, closedTask.ID)
	if reloadedClosed.TaskStatus != model.TaskStatusClosed {
		t.Fatalf("closed task must stay closed, got %q", reloadedClosed.TaskStatus)
	}

	// Open task must have received synthetic tool result + recovery wake + assistant reply.
	openMsgs, _ := h.st.ListMessagesAfterSeq(ctx, openTask.ID, 0)
	// user + assistant(tc) + synthetic tool + system_notice + assistant(reply) = 5 (plus optional auto-title doesn't add messages to transcript).
	if len(openMsgs) != 5 {
		t.Fatalf("open task expected 5 messages after recovery, got %d: %+v", len(openMsgs), openMsgs)
	}
	if openMsgs[2].Role != "tool" || openMsgs[2].ToolCallID != "tc_open_task" || openMsgs[2].Content != InterruptedToolResultContent {
		t.Fatalf("open task missing synthetic interrupted tool result: %+v", openMsgs[2])
	}
}

func TestRecoverySequentialToolCallIDCollisionAcrossTurns(t *testing.T) {
	h := newRealRecoveryHarness(t)
	ctx := context.Background()

	pod, _ := h.st.CreatePod(ctx, model.Pod{ID: "pod-seqid", Slug: "seqid", DisplayName: "Seq ID"})
	bot, _ := h.st.CreateBot(ctx, model.Bot{ID: "bot-seqid", PodID: pod.ID, Name: "coder", Model: "seqid-model"})

	// Turn 1 used local-engine sequential tool call ID "call_0" and completed.
	_, _ = h.st.AppendMessage(ctx, model.Message{BotID: bot.ID, PodID: pod.ID, Role: "user", EventType: model.EventUserMessage, Content: "first task"})
	_, _ = h.st.AppendMessage(ctx, model.Message{
		BotID: bot.ID, PodID: pod.ID, Role: "assistant", EventType: model.EventAssistant,
		ToolCalls: []model.ToolCall{{ID: "call_0", Type: "function", Function: model.ToolCallFunction{Name: "bash", Arguments: `{"command":"echo 1"}`}}},
	})
	_, _ = h.st.AppendMessage(ctx, model.Message{
		BotID: bot.ID, PodID: pod.ID, Role: "tool", EventType: model.EventToolResult, ToolCallID: "call_0", Content: "exit_code: 0\n1",
	})
	_, _ = h.st.AppendMessage(ctx, model.Message{BotID: bot.ID, PodID: pod.ID, Role: "assistant", EventType: model.EventAssistant, Content: "First task done."})

	// Turn 2 ALSO used "call_0" and crashed before its tool result was persisted.
	_, _ = h.st.AppendMessage(ctx, model.Message{BotID: bot.ID, PodID: pod.ID, Role: "user", EventType: model.EventUserMessage, Content: "second task"})
	_, _ = h.st.AppendMessage(ctx, model.Message{
		BotID: bot.ID, PodID: pod.ID, Role: "assistant", EventType: model.EventAssistant,
		ToolCalls: []model.ToolCall{{ID: "call_0", Type: "function", Function: model.ToolCallFunction{Name: "bash", Arguments: `{"command":"echo 2"}`}}},
	})
	pl, _ := json.Marshal(inboxPayload{Content: "second task", AlreadyAppended: true})
	_, _ = h.st.EnqueueMailbox(ctx, model.MailboxEvent{
		ID: "mb-seqid-2", BotID: bot.ID, PodID: pod.ID, EventType: model.EventUserMessage, Payload: pl, Status: model.MailboxProcessing,
	})

	h.llm.byModel["seqid-model"] = []model.ChatResponse{{Content: "Recovered second call_0 cleanly."}}

	eng := h.newEngine()
	runCtx, cancel := context.WithCancel(context.Background())
	defer cancel()
	if err := eng.Start(runCtx); err != nil {
		t.Fatalf("Engine.Start: %v", err)
	}

	waitFor(t, func() bool {
		b, gerr := h.st.GetBot(ctx, bot.ID)
		return h.llm.requestCount() >= 1 && gerr == nil && b.State == model.BotStateSleeping
	}, "sequential call_0 recovery turn finished")

	msgs, err := h.st.ListMessagesAfterSeq(ctx, bot.ID, 0)
	if err != nil {
		t.Fatal(err)
	}
	// 4 from turn 1 + user + assistant(call_0) + synthetic tool(call_0) + system_notice + assistant(reply) = 9.
	if len(msgs) != 9 {
		t.Fatalf("expected 9 messages, got %d: %+v", len(msgs), msgs)
	}
	if msgs[6].Role != "tool" || msgs[6].ToolCallID != "call_0" || msgs[6].Content != InterruptedToolResultContent {
		t.Fatalf("expected synthetic tool result for turn 2 call_0 at msgs[6], got %+v", msgs[6])
	}
}

func TestRecoveryFailedCompleteTaskSynthesizesTrailingSibling(t *testing.T) {
	h := newRealRecoveryHarness(t)
	ctx := context.Background()

	pod, _ := h.st.CreatePod(ctx, model.Pod{ID: "pod-ctfail", Slug: "ctfail", DisplayName: "CompleteTask Fail"})
	parent, _ := h.st.CreateBot(ctx, model.Bot{ID: "bot-ctparent", PodID: pod.ID, Name: "lead", Model: "ct-model"})
	task, err := h.st.CreateTask(ctx, model.Bot{
		ID:          "task-ctfail",
		ParentBotID: parent.ID,
		TaskTitle:   "Bot task",
		TaskOrigin:  model.TaskOriginBot,
	})
	if err != nil {
		t.Fatal(err)
	}

	// complete_task failed with an error, so runTurn continued to sibling tc_bash and crashed mid-bash.
	_, _ = h.st.AppendMessage(ctx, model.Message{BotID: task.ID, PodID: pod.ID, Role: "user", EventType: model.EventUserMessage, Content: "finish task"})
	_, _ = h.st.AppendMessage(ctx, model.Message{
		BotID: task.ID, PodID: pod.ID, Role: "assistant", EventType: model.EventAssistant,
		ToolCalls: []model.ToolCall{
			{ID: "tc_ct", Type: "function", Function: model.ToolCallFunction{Name: "complete_task", Arguments: `{}`}},
			{ID: "tc_bash", Type: "function", Function: model.ToolCallFunction{Name: "bash", Arguments: `{"command":"make test"}`}},
		},
	})
	_, _ = h.st.AppendMessage(ctx, model.Message{
		BotID: task.ID, PodID: pod.ID, Role: "tool", EventType: model.EventToolResult,
		ToolCallID: "tc_ct", Content: "error: summary is required",
	})
	pl, _ := json.Marshal(inboxPayload{Content: "finish task", AlreadyAppended: true})
	_, _ = h.st.EnqueueMailbox(ctx, model.MailboxEvent{
		ID: "mb-ctfail", BotID: task.ID, PodID: pod.ID, EventType: model.EventUserMessage, Payload: pl, Status: model.MailboxProcessing,
	})

	h.llm.byModel["ct-model"] = []model.ChatResponse{{Content: "Saw failed complete_task and interrupted bash."}}

	eng := h.newEngine()
	runCtx, cancel := context.WithCancel(context.Background())
	defer cancel()
	if err := eng.Start(runCtx); err != nil {
		t.Fatalf("Engine.Start: %v", err)
	}

	waitFor(t, func() bool {
		tk, gerr := h.st.GetBot(ctx, task.ID)
		return h.llm.requestCount() >= 1 && gerr == nil && tk.State == model.BotStateSleeping
	}, "open task recovered after failed complete_task")

	msgs, err := h.st.ListMessagesAfterSeq(ctx, task.ID, 0)
	if err != nil {
		t.Fatal(err)
	}
	// user + assistant(tc_ct, tc_bash) + tool(tc_ct error) + synthetic tool(tc_bash) + system_notice + assistant(reply) = 6.
	if len(msgs) != 6 {
		t.Fatalf("expected 6 messages on task, got %d: %+v", len(msgs), msgs)
	}
	if msgs[3].Role != "tool" || msgs[3].ToolCallID != "tc_bash" || msgs[3].Content != InterruptedToolResultContent {
		t.Fatalf("expected synthetic tool result for sibling tc_bash at msgs[3], got %+v", msgs[3])
	}
}

func TestRecoveryInterleavedUserAndExistingPendingMailboxNoDuplicateTurn(t *testing.T) {
	h := newRealRecoveryHarness(t)
	ctx := context.Background()

	pod, _ := h.st.CreatePod(ctx, model.Pod{ID: "pod-inter", Slug: "inter", DisplayName: "Interleaved"})
	bot1, _ := h.st.CreateBot(ctx, model.Bot{ID: "bot-inter-1", PodID: pod.ID, Name: "bot1", Model: "inter1-model"})
	bot2, _ := h.st.CreateBot(ctx, model.Bot{ID: "bot-inter-2", PodID: pod.ID, Name: "bot2", Model: "inter2-model"})

	// Part A (bot1): While tc_1 was executing in processing, a new user message
	// arrived via deliver() (persisting seq 3 Role=="user" AND enqueuing a
	// MailboxPending AlreadyAppended:true row) right before the daemon crashed.
	_, _ = h.st.AppendMessage(ctx, model.Message{BotID: bot1.ID, PodID: pod.ID, Role: "user", EventType: model.EventUserMessage, Content: "run slow migration"})
	_, _ = h.st.AppendMessage(ctx, model.Message{
		BotID: bot1.ID, PodID: pod.ID, Role: "assistant", EventType: model.EventAssistant,
		ToolCalls: []model.ToolCall{{ID: "tc_slow", Type: "function", Function: model.ToolCallFunction{Name: "bash", Arguments: `{"command":"./migrate.sh"}`}}},
	})
	interUserEnv := `<event type="user_message" pod="inter" from="ryan" time="2026-12-15T04:00:00Z">Status check — is migration done?</event>`
	_, _ = h.st.AppendMessage(ctx, model.Message{BotID: bot1.ID, PodID: pod.ID, Role: "user", EventType: model.EventUserMessage, Sender: "ryan", Content: interUserEnv})

	pOrig, _ := json.Marshal(inboxPayload{Content: "run slow migration", AlreadyAppended: true})
	_, _ = h.st.EnqueueMailbox(ctx, model.MailboxEvent{
		ID: "mb-inter-proc", BotID: bot1.ID, PodID: pod.ID, EventType: model.EventUserMessage,
		Payload: pOrig, Status: model.MailboxProcessing, CreatedAt: time.Now().UTC().Add(-2 * time.Minute),
	})
	pFollow, _ := json.Marshal(inboxPayload{Content: interUserEnv, Sender: "ryan", AlreadyAppended: true})
	_, _ = h.st.EnqueueMailbox(ctx, model.MailboxEvent{
		ID: "mb-inter-pend", BotID: bot1.ID, PodID: pod.ID, EventType: model.EventUserMessage,
		Payload: pFollow, Status: model.MailboxPending, CreatedAt: time.Now().UTC().Add(-1 * time.Minute),
	})

	// Part B (bot2): Simulate a crash mid-recovery AFTER savedTool, savedNotice,
	// and EnqueueMailbox(MailboxPending) succeeded, BEFORE markMailboxEventsDone!
	_, _ = h.st.AppendMessage(ctx, model.Message{BotID: bot2.ID, PodID: pod.ID, Role: "user", EventType: model.EventUserMessage, Content: "deploy service"})
	_, _ = h.st.AppendMessage(ctx, model.Message{
		BotID: bot2.ID, PodID: pod.ID, Role: "assistant", EventType: model.EventAssistant,
		ToolCalls: []model.ToolCall{{ID: "tc_partial", Type: "function", Function: model.ToolCallFunction{Name: "bash", Arguments: `{"command":"./deploy.sh"}`}}},
	})
	_, _ = h.st.AppendMessage(ctx, model.Message{
		BotID: bot2.ID, PodID: pod.ID, Role: "tool", EventType: model.EventToolResult, ToolCallID: "tc_partial", Content: InterruptedToolResultContent,
	})
	priorNotice := `<event type="system_notice" pod="inter" from="ratchet" time="2026-12-15T04:01:00Z">` + recoveryToolWakeNotice + `</event>`
	_, _ = h.st.AppendMessage(ctx, model.Message{
		BotID: bot2.ID, PodID: pod.ID, Role: "user", EventType: model.EventSystemNotice, Sender: "ratchet", Content: priorNotice,
	})
	pPartialNotice, _ := json.Marshal(inboxPayload{Content: priorNotice, Sender: "ratchet", AlreadyAppended: true})
	_, _ = h.st.EnqueueMailbox(ctx, model.MailboxEvent{
		ID: "mb-bot2-proc", BotID: bot2.ID, PodID: pod.ID, EventType: model.EventUserMessage,
		Payload: pOrig, Status: model.MailboxProcessing, CreatedAt: time.Now().UTC().Add(-2 * time.Minute),
	})
	_, _ = h.st.EnqueueMailbox(ctx, model.MailboxEvent{
		ID: "mb-bot2-pend", BotID: bot2.ID, PodID: pod.ID, EventType: model.EventSystemNotice,
		Payload: pPartialNotice, Status: model.MailboxPending, CreatedAt: time.Now().UTC().Add(-1 * time.Minute),
	})

	h.llm.byModel["inter1-model"] = []model.ChatResponse{
		{Content: "Answered both the interrupted migration and your status check in one turn."},
		{Content: "SPURIOUS SECOND TURN SHOULD NEVER RUN"},
	}
	h.llm.byModel["inter2-model"] = []model.ChatResponse{
		{Content: "Completed partial-recovery retry in one turn."},
		{Content: "SPURIOUS SECOND TURN SHOULD NEVER RUN"},
	}

	eng := h.newEngine()
	runCtx, cancel := context.WithCancel(context.Background())
	defer cancel()
	if err := eng.Start(runCtx); err != nil {
		t.Fatalf("Engine.Start: %v", err)
	}

	waitFor(t, func() bool {
		b1, e1 := h.st.GetBot(ctx, bot1.ID)
		b2, e2 := h.st.GetBot(ctx, bot2.ID)
		return len(h.llm.requestsFor("inter1-model")) >= 1 &&
			len(h.llm.requestsFor("inter2-model")) >= 1 &&
			e1 == nil && b1.State == model.BotStateSleeping &&
			e2 == nil && b2.State == model.BotStateSleeping
	}, "both bots recovered and settled to sleeping")
	time.Sleep(40 * time.Millisecond)

	// Verify bot1 ran EXACTLY 1 LLM turn (no extra trailing-assistant turn) and
	// its LLM prompt relocated tool(tc_slow) immediately after assistant(tc_slow)!
	reqs1 := h.llm.requestsFor("inter1-model")
	if len(reqs1) != 1 {
		t.Fatalf("bot1 expected exactly 1 LLM turn, got %d", len(reqs1))
	}
	prompt1 := reqs1[0].Messages
	asstPos, toolPos := -1, -1
	for idx, cm := range prompt1 {
		if cm.Role == "assistant" && len(cm.ToolCalls) == 1 && cm.ToolCalls[0].ID == "tc_slow" {
			asstPos = idx
		}
		if cm.Role == "tool" && cm.ToolCallID == "tc_slow" {
			toolPos = idx
		}
	}
	if asstPos < 0 || toolPos != asstPos+1 {
		t.Fatalf("expected tool(tc_slow) immediately after assistant(tc_slow), got asstPos=%d toolPos=%d in %+v", asstPos, toolPos, prompt1)
	}
	if prompt1[len(prompt1)-1].Role != "user" || !strings.Contains(prompt1[len(prompt1)-1].Content, "Status check") {
		t.Fatalf("expected final prompt message to be user containing interleaved status check, got %+v", prompt1[len(prompt1)-1])
	}

	// Verify bot2 ran EXACTLY 1 LLM turn and did NOT duplicate tool result or system_notice.
	reqs2 := h.llm.requestsFor("inter2-model")
	if len(reqs2) != 1 {
		t.Fatalf("bot2 expected exactly 1 LLM turn on crash-mid-recovery retry, got %d", len(reqs2))
	}
	msgs2, _ := h.st.ListMessagesAfterSeq(ctx, bot2.ID, 0)
	var tools2, notices2 int
	for _, m := range msgs2 {
		if m.Role == "tool" {
			tools2++
		}
		if m.EventType == model.EventSystemNotice {
			notices2++
		}
	}
	if tools2 != 1 || notices2 != 1 {
		t.Fatalf("bot2 expected 1 tool result and 1 notice, got tools=%d notices=%d: %+v", tools2, notices2, msgs2)
	}
}

func TestRecoveryUnappendedProcessingEventMaterializedAfterSyntheticToolResult(t *testing.T) {
	h := newRealRecoveryHarness(t)
	ctx := context.Background()

	pod, _ := h.st.CreatePod(ctx, model.Pod{ID: "pod-mat", Slug: "mat", DisplayName: "Materialize Order"})
	bot, _ := h.st.CreateBot(ctx, model.Bot{ID: "bot-mat", PodID: pod.ID, Name: "matbot", Model: "mat-model"})

	_, _ = h.st.AppendMessage(ctx, model.Message{BotID: bot.ID, PodID: pod.ID, Role: "user", EventType: model.EventUserMessage, Content: "first"})
	_, _ = h.st.AppendMessage(ctx, model.Message{
		BotID: bot.ID, PodID: pod.ID, Role: "assistant", EventType: model.EventAssistant,
		ToolCalls: []model.ToolCall{{ID: "tc_mat", Type: "function", Function: model.ToolCallFunction{Name: "bash", Arguments: `{"command":"ls"}`}}},
	})
	resumedEnv := `<event type="bot_message" pod="mat" from="peer" time="2026-12-15T04:30:00Z">Resumed hop message</event>`
	unappendedPayload, _ := json.Marshal(inboxPayload{Content: resumedEnv, Sender: "peer", AlreadyAppended: false})
	_, _ = h.st.EnqueueMailbox(ctx, model.MailboxEvent{
		ID: "mb-mat-unappended", BotID: bot.ID, PodID: pod.ID, EventType: model.EventBotMessage,
		Payload: unappendedPayload, Status: model.MailboxProcessing,
	})

	h.llm.byModel["mat-model"] = []model.ChatResponse{{Content: "Recovered unappended event in proper seq order."}}

	eng := h.newEngine()
	runCtx, cancel := context.WithCancel(context.Background())
	defer cancel()
	if err := eng.Start(runCtx); err != nil {
		t.Fatalf("Engine.Start: %v", err)
	}

	waitFor(t, func() bool {
		b, gerr := h.st.GetBot(ctx, bot.ID)
		return h.llm.requestCount() >= 1 && gerr == nil && b.State == model.BotStateSleeping
	}, "materialized recovery turn completed")

	msgs, err := h.st.ListMessagesAfterSeq(ctx, bot.ID, 0)
	if err != nil {
		t.Fatal(err)
	}
	// seq 1: user, seq 2: assistant(tc_mat), seq 3: tool(tc_mat), seq 4: materialized bot_message, seq 5: system_notice, seq 6: assistant.
	if len(msgs) != 6 {
		t.Fatalf("expected 6 messages, got %d: %+v", len(msgs), msgs)
	}
	if msgs[2].Role != "tool" || msgs[2].ToolCallID != "tc_mat" {
		t.Fatalf("expected synthetic tool result BEFORE materialized user message (at msgs[2]), got %+v", msgs[2])
	}
	if msgs[3].Role != "user" || msgs[3].EventType != model.EventBotMessage {
		t.Fatalf("expected materialized bot_message AFTER synthetic tool result (at msgs[3]), got %+v", msgs[3])
	}
}

func TestRecoveryConcurrentUnlockAndSendUserMessageRace(t *testing.T) {
	for iter := 0; iter < 6; iter++ {
		h := newRealRecoveryHarness(t)
		ctx := context.Background()

		dek := make([]byte, 32)
		for i := range dek {
			dek[i] = byte(0x70 + i)
		}
		pod, err := h.st.CreatePod(ctx, model.Pod{
			ID:              "pod-race",
			Slug:            "racepod",
			DisplayName:     "Race Pod",
			Encrypted:       true,
			AutoLockSeconds: 3600,
		})
		if err != nil {
			t.Fatal(err)
		}
		h.vt.UnlockPodWithDEK(pod, dek)

		bot, err := h.st.CreateBot(ctx, model.Bot{
			ID:    "bot-race",
			PodID: pod.ID,
			Name:  "racer",
			Model: "race-model",
			State: model.BotStateRunningTool,
		})
		if err != nil {
			t.Fatal(err)
		}

		_, _ = h.st.AppendMessage(ctx, model.Message{
			BotID: bot.ID, PodID: pod.ID, Role: "user", EventType: model.EventUserMessage, Content: "initial work",
		})
		_, _ = h.st.AppendMessage(ctx, model.Message{
			BotID: bot.ID, PodID: pod.ID, Role: "assistant", EventType: model.EventAssistant,
			ToolCalls: []model.ToolCall{{ID: "tc_race_1", Type: "function", Function: model.ToolCallFunction{Name: "bash", Arguments: `{"command":"echo race"}`}}},
		})
		pl, _ := json.Marshal(inboxPayload{Content: "initial work", AlreadyAppended: true})
		_, _ = h.st.EnqueueMailbox(ctx, model.MailboxEvent{
			ID: "mb-race-1", BotID: bot.ID, PodID: pod.ID, EventType: model.EventUserMessage,
			Payload: pl, Status: model.MailboxProcessing,
		})

		h.llm.byModel["race-model"] = []model.ChatResponse{
			{Content: "Turn 1 reply"},
			{Content: "Turn 2 reply"},
		}

		// Boot engine while pod is locked.
		h.vt.LockPod(pod.ID)
		eng := h.newEngine()
		runCtx, cancel := context.WithCancel(context.Background())
		if err := eng.Start(runCtx); err != nil {
			cancel()
			t.Fatalf("Engine.Start: %v", err)
		}

		// Unlock DEK and concurrently race multiple RecoverPodInterruptedTurns
		// callers against a concurrent SendUserMessage! On iter == 5, force
		// SendUserMessage to arrive mid-stream while Turn 1 is inside CompleteStream.
		h.vt.UnlockPodWithDEK(pod, dek)
		if iter == 5 {
			inStream := make(chan struct{})
			releaseStream := make(chan struct{})
			h.llm.onCall = func(call int, _ model.ChatRequest) {
				if call == 1 {
					close(inStream)
					<-releaseStream
				}
			}
			eng.RecoverPodInterruptedTurns(runCtx, pod.ID)
			<-inStream
			if _, serr := eng.SendUserMessage(runCtx, bot.ID, "ryan", "concurrent message during unlock"); serr != nil {
				close(releaseStream)
				cancel()
				t.Fatalf("iter 5 SendUserMessage: %v", serr)
			}
			close(releaseStream)
		} else {
			startGate := make(chan struct{})
			doneCh := make(chan struct{}, 7)
			for g := 0; g < 6; g++ {
				go func() {
					<-startGate
					eng.RecoverPodInterruptedTurns(runCtx, pod.ID)
					doneCh <- struct{}{}
				}()
			}
			go func() {
				<-startGate
				_, _ = eng.SendUserMessage(runCtx, bot.ID, "ryan", "concurrent message during unlock")
				doneCh <- struct{}{}
			}()
			close(startGate)
			for g := 0; g < 7; g++ {
				<-doneCh
			}
		}

		waitFor(t, func() bool {
			if h.llm.requestCount() < 1 {
				return false
			}
			pending, perr := h.st.ListBotsWithPendingMailbox(ctx)
			if perr == nil && len(pending) > 0 {
				return false
			}
			b, gerr := h.st.GetBot(ctx, bot.ID)
			return gerr == nil && b.State == model.BotStateSleeping
		}, "concurrent recovery + SendUserMessage settled")
		time.Sleep(25 * time.Millisecond)

		msgs, err := h.st.ListMessagesAfterSeq(ctx, bot.ID, 0)
		if err != nil {
			cancel()
			t.Fatal(err)
		}
		var toolCount, noticeCount int
		for _, m := range msgs {
			if m.Role == "tool" && m.ToolCallID == "tc_race_1" {
				toolCount++
			}
			if m.EventType == model.EventSystemNotice {
				noticeCount++
			}
		}
		if toolCount != 1 {
			cancel()
			t.Fatalf("iter %d: expected exactly 1 synthetic tool result under race, got %d: %+v", iter, toolCount, msgs)
		}
		if noticeCount != 1 {
			cancel()
			t.Fatalf("iter %d: expected exactly 1 recovery system_notice under race, got %d: %+v", iter, noticeCount, msgs)
		}

		// Verify every LLM request sent had valid tool pairing and ended on a user
		// message (never trailing assistant), AND that the concurrent user message
		// was actually delivered to the LLM (never silently dropped).
		sawConcurrentMsgInLLM := false
		for rIdx, req := range h.llm.requestsFor("race-model") {
			if len(req.Messages) == 0 || req.Messages[len(req.Messages)-1].Role != "user" {
				cancel()
				t.Fatalf("iter %d req %d: expected prompt to end on user role, got %+v", iter, rIdx, req.Messages)
			}
			for mIdx, cm := range req.Messages {
				if strings.Contains(cm.Content, "concurrent message during unlock") {
					sawConcurrentMsgInLLM = true
				}
				if cm.Role == "tool" && (mIdx == 0 || (req.Messages[mIdx-1].Role != "assistant" && req.Messages[mIdx-1].Role != "tool")) {
					cancel()
					t.Fatalf("iter %d req %d: invalid interleaved message before tool result at %d: %+v", iter, rIdx, mIdx, req.Messages)
				}
			}
		}
		if !sawConcurrentMsgInLLM {
			cancel()
			t.Fatalf("iter %d: concurrent SendUserMessage was never delivered to the LLM: %+v", iter, h.llm.requestsFor("race-model"))
		}

		procLeft, _ := h.st.ListProcessingMailboxEventsByPod(ctx, pod.ID)
		if len(procLeft) != 0 {
			cancel()
			t.Fatalf("iter %d: expected 0 processing rows remaining, got %+v", iter, procLeft)
		}
		cancel()
	}
}

// processingListStore calls onList between the reading and the return of each list of
// the events being processed. The call fail returns an error.
type processingListStore struct {
	*store.SQLiteStore
	onList func(call int)
	fail   int
	calls  atomic.Int32
}

func (s *processingListStore) ListProcessingMailboxEventsByPod(ctx context.Context, podID string) ([]model.MailboxEvent, error) {
	evs, err := s.SQLiteStore.ListProcessingMailboxEventsByPod(ctx, podID)
	n := int(s.calls.Add(1))
	s.onList(n)
	if n == s.fail {
		return nil, errors.New("disk I/O error")
	}
	return evs, err
}

// A Pod is unlocked a second time while a turn runs, and the turn ends after recovery
// listed its event and before it claimed the bot: there is nothing to recover. A message
// that comes in while recovery has the bot is answered all the same.
func TestRecoveryLeavesTurnThatEndedMeanwhile(t *testing.T) {
	h := newRealRecoveryHarness(t)
	ctx, cancel := context.WithCancel(context.Background())
	pod, err := h.st.CreatePod(ctx, model.Pod{ID: "pod-live", Slug: "live"})
	if err != nil {
		t.Fatal(err)
	}
	bot, err := h.st.CreateBot(ctx, model.Bot{ID: "bot-live", PodID: pod.ID, Name: "b", Model: "live-model"})
	if err != nil {
		t.Fatal(err)
	}
	h.llm.byModel["live-model"] = []model.ChatResponse{{Content: "reply 1"}, {Content: "reply 2"}}
	inTurn, finish := make(chan struct{}), make(chan struct{})
	h.llm.onCall = func(call int, _ model.ChatRequest) {
		if call == 1 {
			close(inTurn)
			<-finish
		}
	}

	eng := h.newEngine()
	st := &processingListStore{SQLiteStore: h.st, onList: func(int) {}}
	eng.deps.Store = st
	if err := eng.Start(ctx); err != nil {
		t.Fatal(err)
	}
	defer func() { cancel(); eng.Wait() }()
	idle := func() bool {
		eng.mu.Lock()
		defer eng.mu.Unlock()
		return !eng.running[bot.ID]
	}
	if _, err := eng.SendUserMessage(ctx, bot.ID, "ryan", "first message"); err != nil {
		t.Fatal(err)
	}
	<-inTurn
	st.calls.Store(0)
	st.onList = func(call int) {
		switch call {
		case 1:
			close(finish)
			waitFor(t, idle, "the turn to end")
		case 2:
			if idle() {
				t.Error("recovery reads the events again without having claimed the bot")
			}
			if _, err := eng.SendUserMessage(ctx, bot.ID, "ryan", "second message"); err != nil {
				t.Error(err)
			}
		}
	}
	eng.RecoverPodInterruptedTurns(ctx, pod.ID)
	waitFor(t, func() bool { return idle() && h.llm.requestCount() >= 2 }, "the second message to be answered")

	msgs, err := h.st.ListMessagesAfterSeq(ctx, bot.ID, 0)
	if err != nil {
		t.Fatal(err)
	}
	var got []string
	for _, m := range msgs {
		got = append(got, m.Role+" "+m.EventType)
	}
	want := []string{"user user_message", "assistant assistant_reply", "user user_message", "assistant assistant_reply"}
	if !slices.Equal(got, want) {
		t.Errorf("messages %q, want %q", got, want)
	}
}

// As above, with a second message queued, and the bot ends together with its turn: that
// message starts no turn in a closed task or an archived bot.
func TestRecoveryWakesNoEndedBot(t *testing.T) {
	for _, archive := range []bool{false, true} {
		t.Run(fmt.Sprintf("archive=%v", archive), func(t *testing.T) {
			h := newRealRecoveryHarness(t)
			ctx := context.Background()
			pod, err := h.st.CreatePod(ctx, model.Pod{ID: "pod-end", Slug: "end"})
			if err != nil {
				t.Fatal(err)
			}
			bot, err := h.st.CreateBot(ctx, model.Bot{ID: "bot-end", PodID: pod.ID, Name: "b", Model: "end-model"})
			if err != nil {
				t.Fatal(err)
			}
			if !archive {
				bot, err = h.st.CreateTask(ctx, model.Bot{ID: "task-end", PodID: pod.ID, ParentBotID: bot.ID, Kind: model.BotKindTask, TaskTitle: "t", TaskStatus: model.TaskStatusOpen})
				if err != nil {
					t.Fatal(err)
				}
			}
			inTurn, finish := make(chan struct{}), make(chan struct{})
			h.llm.onCall = func(call int, _ model.ChatRequest) {
				if call == 1 {
					close(inTurn)
					<-finish
				}
			}
			eng := h.newEngine()
			st := &processingListStore{SQLiteStore: h.st, onList: func(int) {}}
			eng.deps.Store = st
			startEngine(t, eng)
			idle := func() bool { return !h.isRunning(eng, bot.ID) }
			if _, err := eng.SendUserMessage(ctx, bot.ID, "ryan", "first message"); err != nil {
				t.Fatal(err)
			}
			<-inTurn
			st.calls.Store(0)
			st.onList = func(call int) {
				if call != 1 {
					return
				}
				if _, err := eng.SendUserMessage(ctx, bot.ID, "ryan", "second message"); err != nil {
					t.Error(err)
				}
				if archive {
					release := eng.EndBot(bot.ID)
					archiveBot(t, h.st, bot.ID, true)
					release()
				} else if _, err := eng.CloseTask(ctx, bot.ID); err != nil {
					t.Error(err)
				}
				close(finish)
				waitFor(t, idle, "the turn to end")
			}
			eng.RecoverPodInterruptedTurns(ctx, pod.ID)
			if n := st.calls.Load(); n != 2 {
				t.Errorf("recovery read the events %d times, want 2: it did not claim the bot", n)
			}
			waitFor(t, idle, "the bot to be idle")
			if n := h.llm.requestCount(); n != 1 {
				t.Errorf("%d model calls, want only that of the first message", n)
			}
			pending, err := h.st.ListBotsWithPendingMailbox(ctx)
			if err != nil || containsString(pending, bot.ID) == archive {
				t.Errorf("bots with queued events: %q, %v; a closed task keeps its own, an archived bot does not", pending, err)
			}
		})
	}
}

// If the events cannot be read again, an interrupted turn is recovered all the same.
func TestRecoveryIfSecondReadFails(t *testing.T) {
	for _, by := range []string{"unlock", "message"} {
		t.Run(by, func(t *testing.T) {
			h := newRealRecoveryHarness(t)
			ctx := context.Background()
			pod, err := h.st.CreatePod(ctx, model.Pod{ID: "pod-fail", Slug: "fail"})
			if err != nil {
				t.Fatal(err)
			}
			bot, err := h.st.CreateBot(ctx, model.Bot{ID: "bot-fail", PodID: pod.ID, Name: "b", Model: "fail-model"})
			if err != nil {
				t.Fatal(err)
			}
			eng := h.newEngine()
			st := &processingListStore{SQLiteStore: h.st, onList: func(int) {}, fail: 2}
			eng.deps.Store = st
			startEngine(t, eng)
			if _, err := h.st.AppendMessage(ctx, model.Message{BotID: bot.ID, PodID: pod.ID, Role: "user", EventType: model.EventUserMessage, Content: "work"}); err != nil {
				t.Fatal(err)
			}
			payload, _ := json.Marshal(inboxPayload{Content: "work", AlreadyAppended: true})
			if _, err := h.st.EnqueueMailbox(ctx, model.MailboxEvent{BotID: bot.ID, PodID: pod.ID, EventType: model.EventUserMessage, Payload: payload, Status: model.MailboxProcessing}); err != nil {
				t.Fatal(err)
			}
			if by == "unlock" {
				eng.RecoverPodInterruptedTurns(ctx, pod.ID)
			} else if _, err := eng.SendUserMessage(ctx, bot.ID, "ryan", "are you there?"); err != nil {
				t.Fatal(err)
			}
			waitFor(t, func() bool { return !h.isRunning(eng, bot.ID) }, "the bot to be idle")
			if n := st.calls.Load(); n < 2 {
				t.Fatalf("the events were read %d times, so no read failed", n)
			}
			if evs, err := h.st.ListProcessingMailboxEvents(ctx); err != nil || len(evs) != 0 {
				t.Errorf("still in progress: %+v, %v", evs, err)
			}
			notices := 0
			for _, m := range h.log(t, bot.ID) {
				if m.EventType == model.EventSystemNotice {
					notices++
				}
			}
			if notices != 1 || h.llm.requestCount() != 1 {
				t.Errorf("%d notices and %d model calls, want one of each", notices, h.llm.requestCount())
			}
			if !slices.ContainsFunc(h.logs.List(), func(l model.LogEntry) bool { return l.Level == "error" && l.Details == "disk I/O error" }) {
				t.Error("the failed read is not in the log")
			}
		})
	}
}

func TestMidStreamInboundMessageDuringNonToolReplyIsAnsweredInTurn2(t *testing.T) {
	h := newRealRecoveryHarness(t)
	ctx := context.Background()

	pod, err := h.st.CreatePod(ctx, model.Pod{ID: "pod-midstream", Slug: "midstream", DisplayName: "Mid Stream"})
	if err != nil {
		t.Fatal(err)
	}
	bot, err := h.st.CreateBot(ctx, model.Bot{
		ID:    "bot-midstream",
		PodID: pod.ID,
		Name:  "streamer",
		Model: "stream-model",
	})
	if err != nil {
		t.Fatal(err)
	}

	turn1InStream := make(chan struct{})
	releaseTurn1 := make(chan struct{})
	h.llm.byModel["stream-model"] = []model.ChatResponse{
		{Content: "Answer 1 to Question 1"},
		{Content: "Answer 2 to Question 2"},
		{Content: "Answer 3 to Question 3"},
	}
	h.llm.onCall = func(call int, _ model.ChatRequest) {
		if call == 1 {
			close(turn1InStream)
			<-releaseTurn1
		}
	}

	eng := h.newEngine()
	runCtx, cancel := context.WithCancel(context.Background())
	defer cancel()
	if err := eng.Start(runCtx); err != nil {
		t.Fatalf("Engine.Start: %v", err)
	}

	// 1. Start Turn 1 ("Question 1") and wait until it is inside CompleteStream.
	q1, err := eng.SendUserMessage(runCtx, bot.ID, "ryan", "Question 1")
	if err != nil {
		t.Fatalf("SendUserMessage Q1: %v", err)
	}
	<-turn1InStream

	// 2. While Turn 1 is streaming its non-tool reply, send "Question 2".
	//    Q2 gets persisted at seq 2 BEFORE Turn 1 commits Answer 1 at seq 3!
	q2, err := eng.SendUserMessage(runCtx, bot.ID, "ryan", "Question 2")
	if err != nil {
		t.Fatalf("SendUserMessage Q2: %v", err)
	}
	if q2.Seq <= q1.Seq {
		t.Fatalf("expected q2.Seq (%d) > q1.Seq (%d)", q2.Seq, q1.Seq)
	}

	// 3. Release Turn 1: Turn 1 commits Answer 1 (seq 3 > q2.Seq), and Turn 2
	//    MUST run automatically to answer Question 2 (never silently dropped!).
	close(releaseTurn1)

	waitFor(t, func() bool {
		b, gerr := h.st.GetBot(ctx, bot.ID)
		return len(h.llm.requestsFor("stream-model")) >= 2 && gerr == nil && b.State == model.BotStateSleeping
	}, "Turn 1 and Turn 2 both completed")

	reqs := h.llm.requestsFor("stream-model")
	if len(reqs) != 2 {
		t.Fatalf("expected 2 LLM turns (Q1 then Q2), got %d", len(reqs))
	}

	// Turn 2's prompt MUST place Answer 1 before Question 2 and end on Role=="user" with Question 2.
	t2Msgs := reqs[1].Messages
	if len(t2Msgs) != 4 {
		t.Fatalf("expected 4 prompt messages in Turn 2 [system, Q1, A1, Q2], got %d: %+v", len(t2Msgs), t2Msgs)
	}
	if t2Msgs[1].Role != "user" || !strings.Contains(t2Msgs[1].Content, "Question 1") || strings.Contains(t2Msgs[1].Content, "Question 2") {
		t.Fatalf("Turn 2 msg[1] should be Q1 alone, got %+v", t2Msgs[1])
	}
	if t2Msgs[2].Role != "assistant" || t2Msgs[2].Content != "Answer 1 to Question 1" {
		t.Fatalf("Turn 2 msg[2] should be Answer 1, got %+v", t2Msgs[2])
	}
	if t2Msgs[3].Role != "user" || !strings.Contains(t2Msgs[3].Content, "Question 2") {
		t.Fatalf("Turn 2 msg[3] (final) must be user Question 2, got %+v", t2Msgs[3])
	}

	// 4. Send Question 3 to verify Turn 3 preserves strict alternating roles
	//    even though SQLite holds [seq 1: Q1, seq 2: Q2, seq 3: A1, seq 4: A2].
	if _, err := eng.SendUserMessage(runCtx, bot.ID, "ryan", "Question 3"); err != nil {
		t.Fatalf("SendUserMessage Q3: %v", err)
	}
	waitFor(t, func() bool {
		b, gerr := h.st.GetBot(ctx, bot.ID)
		return len(h.llm.requestsFor("stream-model")) >= 3 && gerr == nil && b.State == model.BotStateSleeping
	}, "Turn 3 completed")

	reqs = h.llm.requestsFor("stream-model")
	if len(reqs) != 3 {
		t.Fatalf("expected 3 LLM turns after Q3, got %d", len(reqs))
	}
	t3Msgs := reqs[2].Messages
	for i := 1; i < len(t3Msgs); i++ {
		if t3Msgs[i].Role == t3Msgs[i-1].Role && t3Msgs[i].Role != "system" {
			t.Fatalf("Turn 3 prompt has consecutive %q messages at %d..%d: %+v", t3Msgs[i].Role, i-1, i, t3Msgs)
		}
	}
	if t3Msgs[len(t3Msgs)-1].Role != "user" || !strings.Contains(t3Msgs[len(t3Msgs)-1].Content, "Question 3") {
		t.Fatalf("Turn 3 final message must be user Question 3, got %+v", t3Msgs[len(t3Msgs)-1])
	}
}

func TestMidStreamIdempotentWebhookDuringNonToolReplyAndPostRecoveryDedup(t *testing.T) {
	h := newRealRecoveryHarness(t)
	ctx := context.Background()

	pod, err := h.st.CreatePod(ctx, model.Pod{ID: "pod-wh-mid", Slug: "wh-mid", DisplayName: "Webhook Mid Stream"})
	if err != nil {
		t.Fatal(err)
	}
	bot, err := h.st.CreateBot(ctx, model.Bot{
		ID:    "bot-wh-mid",
		PodID: pod.ID,
		Name:  "deployer",
		Model: "wh-stream-model",
	})
	if err != nil {
		t.Fatal(err)
	}
	sealWithTestKey(t, h.st)
	wh, err := h.st.CreateWebhook(ctx, model.Webhook{
		SecretMode:     "bearer",
		ID:             "wh-mid-1",
		Slug:           "gh-hook",
		PodID:          pod.ID,
		TargetBotID:    bot.ID,
		SecretValue:    "a-secret-for-tests",
		PromptTemplate: "Deploy webhook payload: {{payload}}",
		Enabled:        true,
	})
	if err != nil {
		t.Fatal(err)
	}

	turn1InStream := make(chan struct{})
	releaseTurn1 := make(chan struct{})
	h.llm.byModel["wh-stream-model"] = []model.ChatResponse{
		{Content: "Answer 1 to Question 1"},
		{Content: "Handled mid-stream idempotent webhook"},
		{Content: "Recovered crashed webhook turn cleanly"},
	}
	h.llm.onCall = func(call int, _ model.ChatRequest) {
		if call == 1 {
			close(turn1InStream)
			<-releaseTurn1
		}
	}

	eng := h.newEngine()
	runCtx, cancel := context.WithCancel(context.Background())
	if err := eng.Start(runCtx); err != nil {
		cancel()
		t.Fatalf("Engine.Start: %v", err)
	}

	// 1. Start Turn 1 ("Question 1") and block inside CompleteStream.
	if _, err := eng.SendUserMessage(runCtx, bot.ID, "ryan", "Question 1"); err != nil {
		cancel()
		t.Fatalf("SendUserMessage Q1: %v", err)
	}
	<-turn1InStream

	// 2. While Turn 1 is streaming, deliver an idempotent webhook (RequestID != "",
	//    so MailboxAdmitting is reserved before AppendMessage and MessageSeq == 0),
	//    followed immediately by a duplicate retry with the same delivery header.
	hdrs := map[string]string{"X-GitHub-Delivery": "deliv-midstream-1"}
	mb1, err := eng.DeliverWebhook(runCtx, wh, hdrs, `{"sha":"deadbeef"}`, "")
	if err != nil {
		cancel()
		t.Fatalf("DeliverWebhook 1: %v", err)
	}
	if mb1.Deduplicated || mb1.RequestID != "webhook:wh-mid-1:deliv-midstream-1" {
		cancel()
		t.Fatalf("unexpected mb1: %+v", mb1)
	}
	var mb1Payload inboxPayload
	if err := json.Unmarshal(mb1.Payload, &mb1Payload); err != nil {
		cancel()
		t.Fatalf("unmarshal mb1 payload: %v", err)
	}
	if !mb1Payload.AlreadyAppended || mb1Payload.MessageSeq != 0 {
		cancel()
		t.Fatalf("expected AlreadyAppended=true and MessageSeq=0 on request_id admission, got %+v", mb1Payload)
	}

	mbDup, err := eng.DeliverWebhook(runCtx, wh, hdrs, `{"sha":"deadbeef"}`, "")
	if err != nil {
		cancel()
		t.Fatalf("DeliverWebhook duplicate: %v", err)
	}
	if !mbDup.Deduplicated || mbDup.ID != mb1.ID {
		cancel()
		t.Fatalf("expected deduplicated webhook event %s, got %+v", mb1.ID, mbDup)
	}

	// 3. Release Turn 1: Turn 1 commits Answer 1 (seq 3 > webhook msg seq 2), and
	//    Turn 2 must relocate the MessageSeq==0 webhook envelope to the tail after Answer 1.
	close(releaseTurn1)
	waitFor(t, func() bool {
		b, gerr := h.st.GetBot(ctx, bot.ID)
		return len(h.llm.requestsFor("wh-stream-model")) >= 2 && gerr == nil && b.State == model.BotStateSleeping
	}, "Turn 1 and mid-stream webhook Turn 2 completed")

	reqs := h.llm.requestsFor("wh-stream-model")
	if len(reqs) != 2 {
		cancel()
		t.Fatalf("expected 2 LLM turns, got %d", len(reqs))
	}
	t2Msgs := reqs[1].Messages
	if len(t2Msgs) != 4 {
		cancel()
		t.Fatalf("expected 4 prompt messages in Turn 2 [system, Q1, A1, webhook], got %d: %+v", len(t2Msgs), t2Msgs)
	}
	if t2Msgs[2].Role != "assistant" || t2Msgs[2].Content != "Answer 1 to Question 1" {
		cancel()
		t.Fatalf("Turn 2 msg[2] should be Answer 1, got %+v", t2Msgs[2])
	}
	if t2Msgs[3].Role != "user" || !strings.Contains(t2Msgs[3].Content, `Deploy webhook payload: {"sha":"deadbeef"}`) {
		cancel()
		t.Fatalf("Turn 2 msg[3] (final) must be relocated webhook envelope, got %+v", t2Msgs[3])
	}
	cancel()

	// 4. Simulate a crashed webhook turn with RequestID != "" left in status='processing'
	//    with an unanswered tool call; verify RecoverInterruptedTurns preserves idempotency
	//    so a post-restart retry of the same delivery ID is still deduplicated.
	crashedEnv := `<event type="webhook_event" pod="wh-mid" from="gh-hook" time="2026-12-15T05:00:00Z">Deploy webhook payload: {"sha":"cafebabe"}</event>`
	if _, err := h.st.AppendMessage(ctx, model.Message{
		BotID: bot.ID, PodID: pod.ID, Role: "user", EventType: model.EventWebhook,
		Sender: "gh-hook", ChainID: "chain-wh-crash", Content: crashedEnv,
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := h.st.AppendMessage(ctx, model.Message{
		BotID: bot.ID, PodID: pod.ID, Role: "assistant", EventType: model.EventAssistant,
		ChainID: "chain-wh-crash",
		ToolCalls: []model.ToolCall{{
			ID:       "tc_wh_1",
			Type:     "function",
			Function: model.ToolCallFunction{Name: "bash", Arguments: `{"command":"./deploy.sh"}`},
		}},
	}); err != nil {
		t.Fatal(err)
	}
	crashedMBPayload, _ := json.Marshal(inboxPayload{
		Content:         crashedEnv,
		Sender:          "gh-hook",
		AlreadyAppended: true,
	})
	crashedMB, err := h.st.EnqueueMailbox(ctx, model.MailboxEvent{
		ID:        "mb-wh-crashed",
		BotID:     bot.ID,
		PodID:     pod.ID,
		RequestID: "webhook:wh-mid-1:deliv-crashed-1",
		EventType: model.EventWebhook,
		Payload:   crashedMBPayload,
		ChainID:   "chain-wh-crash",
		Status:    model.MailboxProcessing,
	})
	if err != nil {
		t.Fatal(err)
	}

	eng2 := h.newEngine()
	runCtx2, cancel2 := context.WithCancel(context.Background())
	defer cancel2()
	if err := eng2.Start(runCtx2); err != nil {
		t.Fatalf("eng2.Start: %v", err)
	}
	waitFor(t, func() bool {
		b, gerr := h.st.GetBot(ctx, bot.ID)
		return len(h.llm.requestsFor("wh-stream-model")) >= 3 && gerr == nil && b.State == model.BotStateSleeping
	}, "Restart recovery completed for crashed webhook turn")

	postRecoveryReplay, err := eng2.DeliverWebhook(runCtx2, wh, map[string]string{"X-GitHub-Delivery": "deliv-crashed-1"}, `{"sha":"cafebabe"}`, "")
	if err != nil {
		t.Fatalf("post-recovery DeliverWebhook replay: %v", err)
	}
	if !postRecoveryReplay.Deduplicated || postRecoveryReplay.ID != crashedMB.ID || postRecoveryReplay.Status != model.MailboxDone {
		t.Fatalf("expected post-recovery replay to deduplicate against done row %s, got %+v", crashedMB.ID, postRecoveryReplay)
	}
	if got := len(h.llm.requestsFor("wh-stream-model")); got != 3 {
		t.Fatalf("expected post-recovery deduplicated replay not to wake LLM again, got %d total calls", got)
	}
}

// failingReadStore lets the GetBot or GetPod fail that brings its counter to 0.
type failingReadStore struct {
	*store.SQLiteStore
	bot, pod atomic.Int32
	err      error
}

func (s *failingReadStore) GetBot(ctx context.Context, id string) (model.Bot, error) {
	if s.bot.Add(-1) == 0 {
		return model.Bot{}, s.err
	}
	return s.SQLiteStore.GetBot(ctx, id)
}

func (s *failingReadStore) GetPod(ctx context.Context, id string) (model.Pod, error) {
	if s.pod.Add(-1) == 0 {
		return model.Pod{}, s.err
	}
	return s.SQLiteStore.GetPod(ctx, id)
}

// An interrupted turn is given up only if its bot or Pod is gone. If one could not be
// read, the next recovery finds the turn.
func TestRecoveryKeepsTurnIfReadFails(t *testing.T) {
	broken := errors.New("disk I/O error")
	for _, c := range []struct {
		name     string
		bot, pod int32
		err      error
		kept     bool
	}{
		{"bot not read", 1, 0, broken, true},
		{"Pod not read", 0, 2, broken, true}, // the first is by RecoverPodInterruptedTurns
		{"bot gone", 1, 0, store.ErrNotFound, false},
		{"Pod gone", 0, 2, store.ErrNotFound, false},
	} {
		t.Run(c.name, func(t *testing.T) {
			ctx := context.Background()
			h, bot := newArchiveHarness(t)
			eng := h.newEngine()
			st := &failingReadStore{SQLiteStore: h.st, err: c.err}
			eng.deps.Store = st
			startEngine(t, eng)
			payload, _ := json.Marshal(inboxPayload{Content: "work", AlreadyAppended: true})
			ev, err := h.st.EnqueueMailbox(ctx, model.MailboxEvent{BotID: bot.ID, PodID: bot.PodID, EventType: model.EventUserMessage, Payload: payload, Status: model.MailboxProcessing})
			if err != nil {
				t.Fatal(err)
			}
			st.bot.Store(c.bot)
			st.pod.Store(c.pod)
			eng.RecoverPodInterruptedTurns(ctx, bot.PodID)
			evs, err := h.st.ListProcessingMailboxEvents(ctx)
			if err != nil || (len(evs) == 1 && evs[0].ID == ev.ID) != c.kept {
				t.Errorf("after the failed read: %d events in progress, %v; kept should be %v", len(evs), err, c.kept)
			}
			logged := false
			for _, l := range h.logs.List() {
				logged = logged || l.Level == "error" && l.Details == broken.Error()
			}
			if logged != c.kept {
				t.Errorf("logged = %v, want %v", logged, c.kept)
			}
			eng.RecoverPodInterruptedTurns(ctx, bot.PodID)
			waitFor(t, func() bool { return !h.isRunning(eng, bot.ID) }, "the bot to be idle")
			want := 0
			if c.kept {
				want = 1
			}
			if n := h.llm.requestCount(); n != want {
				t.Errorf("%d turns after the next recovery, want %d", n, want)
			}
		})
	}
}
