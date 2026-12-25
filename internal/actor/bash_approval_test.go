package actor

import (
	"context"
	"encoding/json"
	"errors"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/EnigmaCurry/ratchet/internal/compaction"
	"github.com/EnigmaCurry/ratchet/internal/config"
	"github.com/EnigmaCurry/ratchet/internal/model"
	"github.com/EnigmaCurry/ratchet/internal/secrets"
	"github.com/EnigmaCurry/ratchet/internal/store"
)

type capturePushNotifier struct {
	mu     sync.Mutex
	events []model.PushEvent
}

func (c *capturePushNotifier) NotifyBotEvent(_ context.Context, ev model.PushEvent) {
	c.mu.Lock()
	c.events = append(c.events, ev)
	c.mu.Unlock()
}

func (c *capturePushNotifier) NotifyUserEvent(_ context.Context, _ string, _ model.PushPayload) {}
func (c *capturePushNotifier) SendTest(_ context.Context, _, _ string) error                    { return nil }
func (c *capturePushNotifier) Close() error                                                     { return nil }

func (c *capturePushNotifier) list() []model.PushEvent {
	c.mu.Lock()
	defer c.mu.Unlock()
	cp := make([]model.PushEvent, len(c.events))
	copy(cp, c.events)
	return cp
}

type testKeyring struct {
	mu   sync.RWMutex
	keys map[string][]byte
}

func (k *testKeyring) PeekPodDEK(podID string) ([]byte, bool) {
	k.mu.RLock()
	defer k.mu.RUnlock()
	src, ok := k.keys[podID]
	if !ok {
		return nil, false
	}
	cp := make([]byte, len(src))
	copy(cp, src)
	return cp, true
}

func (k *testKeyring) IsPodUnlocked(podID string) bool {
	k.mu.RLock()
	defer k.mu.RUnlock()
	_, ok := k.keys[podID]
	return ok
}

func (k *testKeyring) lock(podID string) {
	k.mu.Lock()
	delete(k.keys, podID)
	k.mu.Unlock()
}

func (k *testKeyring) unlock(podID string, dek []byte) {
	k.mu.Lock()
	cp := make([]byte, len(dek))
	copy(cp, dek)
	k.keys[podID] = cp
	k.mu.Unlock()
}

type sqliteActorHarness struct {
	dbPath  string
	st      *store.SQLiteStore
	sandbox *fakeSandbox
	llm     *fakeLLM
	push    *capturePushNotifier
	kr      *testKeyring
	hub     *EventHub
	engine  *Engine
	cancel  context.CancelFunc
	nowMu   sync.Mutex
	curTime time.Time
}

func newSQLiteActorHarness(t *testing.T, dbPath string) *sqliteActorHarness {
	t.Helper()
	if dbPath == "" {
		dbPath = filepath.Join(t.TempDir(), "ratchet-approval.db")
	}
	st, err := store.Open(dbPath)
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	sealWithTestKey(t, st)
	kr := &testKeyring{keys: map[string][]byte{}}
	st.SetKeyring(kr)

	h := &sqliteActorHarness{
		dbPath:  dbPath,
		st:      st,
		sandbox: newFakeSandbox(),
		llm:     newFakeLLM(),
		push:    &capturePushNotifier{},
		kr:      kr,
		hub:     NewEventHub(),
		curTime: time.Date(2026, 12, 22, 10, 0, 0, 0, time.UTC),
	}
	comp := compaction.NewCompactor(st, h.llm, 80, 60, 65536)
	h.engine = NewEngine(Deps{
		Cfg:          config.Config{MaxBotHops: 12},
		Store:        st,
		Sandbox:      h.sandbox,
		LLM:          h.llm,
		Searcher:     &fakeSearcher{},
		Fetcher:      &fakeFetcher{},
		Skills:       &fakeSkills{},
		Blobs:        newFakeBlobs(),
		Compactor:    comp,
		Hub:          h.hub,
		PushNotifier: h.push,
		IsPodLocked: func(p model.Pod) bool {
			return p.Encrypted && !kr.IsPodUnlocked(p.ID)
		},
		PeekPodDEK: kr.PeekPodDEK,
	})
	h.engine.SetClock(func() time.Time {
		h.nowMu.Lock()
		defer h.nowMu.Unlock()
		return h.curTime
	})
	ctx, cancel := context.WithCancel(context.Background())
	h.cancel = cancel
	if err := h.engine.Start(ctx); err != nil {
		t.Fatalf("engine.Start: %v", err)
	}
	t.Cleanup(func() {
		cancel()
		h.engine.Wait()
		_ = st.Close()
	})
	return h
}

func (h *sqliteActorHarness) advance(d time.Duration) {
	h.nowMu.Lock()
	h.curTime = h.curTime.Add(d)
	h.nowMu.Unlock()
}

func toolCallJSON(id, name string, args map[string]any) model.ToolCall {
	b, _ := json.Marshal(args)
	return model.ToolCall{
		ID:   id,
		Type: "function",
		Function: model.ToolCallFunction{
			Name:      name,
			Arguments: string(b),
		},
	}
}

func TestBashApproval_ModeOffByteIdenticalAndSchemasUnchanged(t *testing.T) {
	h := newSQLiteActorHarness(t, "")
	ctx := context.Background()

	podOff, err := h.st.CreatePod(ctx, model.Pod{ID: "p-off", OwnerUserID: "u1", Slug: "offpod"})
	if err != nil {
		t.Fatalf("CreatePod off: %v", err)
	}
	botOff, err := h.st.CreateBot(ctx, model.Bot{
		ID: "b-off", PodID: podOff.ID, Name: "dev", Model: "stub-off", DefaultCwd: "/workspace/app",
	})
	if err != nil {
		t.Fatalf("CreateBot off: %v", err)
	}

	podOn, err := h.st.CreatePod(ctx, model.Pod{
		ID: "p-on", OwnerUserID: "u1", Slug: "onpod",
		BashApprovalPolicy: &model.PodBashApprovalPolicy{
			Mode:  model.BashApprovalModeRules,
			Rules: []model.BashApprovalRule{{Action: model.BashApprovalActionAsk, Pattern: "rm *"}},
		},
	})
	if err != nil {
		t.Fatalf("CreatePod on: %v", err)
	}
	botOn, err := h.st.CreateBot(ctx, model.Bot{
		ID: "b-on", PodID: podOn.ID, Name: "dev", Model: "stub-on", DefaultCwd: "/workspace/app",
	})
	if err != nil {
		t.Fatalf("CreateBot on: %v", err)
	}

	// Tool schemas and system prompt prefix must be byte-identical regardless of gate policy.
	defsOff, _ := json.Marshal(h.engine.toolDefinitions(podOff, botOff))
	defsOn, _ := json.Marshal(h.engine.toolDefinitions(podOn, botOn))
	if string(defsOff) != string(defsOn) {
		t.Fatalf("toolDefinitions differ between gate off and gate on")
	}
	// Make slugs equal for system prefix comparison.
	podOnCopy := podOn
	podOnCopy.Slug = podOff.Slug
	prefOff, _ := h.engine.buildSystemPrefix(ctx, podOff, botOff)
	prefOn, _ := h.engine.buildSystemPrefix(ctx, podOnCopy, botOn)
	if prefOff != prefOn {
		t.Fatalf("buildSystemPrefix differs between gate off and gate on")
	}

	// Mode off runs dangerous command directly AND uses bot.DefaultCwd fallback (ruling m).
	h.sandbox.bashResult = model.BashResult{ExitCode: 0, Output: "gone\n"}
	h.llm.byModel["stub-off"] = []model.ChatResponse{
		{ToolCalls: []model.ToolCall{toolCallJSON("c1", "bash", map[string]any{"command": "rm -rf /workspace/tmp"})}},
		{Content: "done"},
	}
	if _, err := h.engine.SendUserMessage(ctx, botOff.ID, "alice", "clean up"); err != nil {
		t.Fatalf("SendUserMessage: %v", err)
	}
	waitFor(t, func() bool {
		b, _ := h.st.GetBot(ctx, botOff.ID)
		return b.State == model.BotStateSleeping && len(h.sandbox.bashCalls) == 1
	}, "mode off bash execution")

	if h.sandbox.bashCalls[0].Cwd != "/workspace/app" {
		t.Fatalf("toolBash DefaultCwd fallback = %q, want /workspace/app", h.sandbox.bashCalls[0].Cwd)
	}
	if cnt, _ := h.st.CountPendingBashApprovalsByPod(ctx, podOff.ID, h.engine.now()); cnt != 0 {
		t.Fatalf("mode off created %d pending approvals, want 0", cnt)
	}
}

func TestBashApproval_RulesApproveDenyAndAlwaysAllow(t *testing.T) {
	h := newSQLiteActorHarness(t, "")
	ctx := context.Background()

	pod, _ := h.st.CreatePod(ctx, model.Pod{
		ID: "p1", OwnerUserID: "u1", Slug: "p1",
		BashApprovalPolicy: &model.PodBashApprovalPolicy{
			Mode: model.BashApprovalModeRules,
			Rules: []model.BashApprovalRule{
				{Action: model.BashApprovalActionAsk, Pattern: "rm -rf *"},
				{Action: model.BashApprovalActionAsk, Pattern: "kubectl delete*"},
			},
		},
	})
	bot, _ := h.st.CreateBot(ctx, model.Bot{
		ID: "b1", PodID: pod.ID, Name: "ops", Model: "m1", DefaultCwd: "/workspace/svc",
	})

	h.sandbox.bashResult = model.BashResult{ExitCode: 0, Output: "ok\n"}
	// Turn 1: unmatched command ("git status") runs immediately, then matched command ("rm -rf /workspace/svc/build") suspends.
	h.llm.byModel["m1"] = []model.ChatResponse{
		{ToolCalls: []model.ToolCall{toolCallJSON("c1", "bash", map[string]any{"command": "git status"})}},
		{ToolCalls: []model.ToolCall{toolCallJSON("c2", "bash", map[string]any{"command": "rm -rf /workspace/svc/build", "background": true})}},
		{Content: "Approved command ran!"},
	}

	if _, err := h.engine.SendUserMessage(ctx, bot.ID, "alice", "rebuild"); err != nil {
		t.Fatalf("SendUserMessage: %v", err)
	}
	waitFor(t, func() bool {
		b, _ := h.st.GetBot(ctx, bot.ID)
		return b.State == model.BotStateWaitingInput && h.sandbox.beginTurnCount(pod.ID) == h.sandbox.endTurnCount(pod.ID)
	}, "bot waiting_input and container hold released for bash approval")

	// Only git status ran; rm -rf must NOT have executed yet; container hold released!
	if len(h.sandbox.bashCalls) != 1 || h.sandbox.bashCalls[0].Command != "git status" {
		t.Fatalf("unexpected bashCalls before approval: %+v", h.sandbox.bashCalls)
	}
	if h.sandbox.beginTurnCount(pod.ID) != h.sandbox.endTurnCount(pod.ID) {
		t.Fatalf("container hold not released while waiting_input: begin=%d end=%d",
			h.sandbox.beginTurnCount(pod.ID), h.sandbox.endTurnCount(pod.ID))
	}

	// Push notification fired with Kind="approval".
	pushes := h.push.list()
	foundPush := false
	for _, pe := range pushes {
		if pe.Kind == "approval" && pe.TriggerEventType == model.EventBashApprovalPrompt {
			foundPush = true
		}
	}
	if !foundPush {
		t.Fatalf("expected approval push notification, got %+v", pushes)
	}

	pending, err := h.st.ListPendingBashApprovalsByBot(ctx, bot.ID)
	if err != nil || len(pending) != 1 {
		t.Fatalf("ListPending = (%+v, %v), want 1", pending, err)
	}
	apr := pending[0]
	if parts := apr.ToPrompt().ReasonParts; len(parts) == 0 || !slices.ContainsFunc(parts, func(p model.BashApprovalReasonPart) bool { return p.Command }) {
		t.Errorf("the prompt has no pieces of the reason: %+v", parts)
	}
	if apr.Payload.Cwd != "/workspace/svc" || !apr.Payload.Background || !apr.Payload.WakeSource.HumanStarted {
		t.Fatalf("unexpected approval payload: %+v", apr.Payload)
	}

	// Approve the command.
	resp, err := h.engine.ResolveBashApproval(ctx, bot.ID, apr.ID, "alice", model.BashApprovalActionRequest{
		Decision:      "approve",
		CommandSHA256: apr.CommandSHA256,
	}, true)
	if err != nil || resp.Status != model.BashApprovalStatusApproved {
		t.Fatalf("ResolveBashApproval approve = (%+v, %v)", resp, err)
	}

	waitFor(t, func() bool {
		b, _ := h.st.GetBot(ctx, bot.ID)
		return b.State == model.BotStateSleeping && len(h.sandbox.bashCalls) == 2
	}, "approved bash command executed and turn finished")

	if h.sandbox.bashCalls[1].Command != "rm -rf /workspace/svc/build" || !h.sandbox.bashCalls[1].Background || h.sandbox.bashCalls[1].Cwd != "/workspace/svc" {
		t.Fatalf("executed bash request mismatch: %+v", h.sandbox.bashCalls[1])
	}

	// Verify timeline contains bash_approval_decision with verdict=approved, who=alice.
	msgs, _ := h.st.ListMessagesAfterSeq(ctx, bot.ID, 0)
	hasDecision := false
	for _, m := range msgs {
		if m.EventType == model.EventBashApprovalDecision {
			var d model.BashApprovalDecision
			_ = json.Unmarshal([]byte(m.Content), &d)
			if d.ApprovalID == apr.ID && d.Verdict == "approved" && d.Who == "alice" && d.Command == "rm -rf /workspace/svc/build" {
				hasDecision = true
			}
		}
	}
	if !hasDecision {
		t.Fatalf("missing bash_approval_decision timeline record")
	}

	// Turn 2: Deny with reason -> command does NOT execute, bot sees refusal and finishes.
	h.llm.byModel["m1"] = []model.ChatResponse{
		{ToolCalls: []model.ToolCall{toolCallJSON("c3", "bash", map[string]any{"command": "kubectl delete pod web-1"})}},
		{Content: "Understood, I will not delete the pod."},
	}
	if _, err := h.engine.SendUserMessage(ctx, bot.ID, "alice", "delete pod"); err != nil {
		t.Fatalf("SendUserMessage 2: %v", err)
	}
	waitFor(t, func() bool {
		b, _ := h.st.GetBot(ctx, bot.ID)
		return b.State == model.BotStateWaitingInput
	}, "waiting_input for deny test")

	pending, _ = h.st.ListPendingBashApprovalsByBot(ctx, bot.ID)
	if len(pending) != 1 {
		t.Fatalf("expected 1 pending approval for deny test, got %d", len(pending))
	}
	if _, err := h.engine.ResolveBashApproval(ctx, bot.ID, pending[0].ID, "alice", model.BashApprovalActionRequest{
		Decision: "deny",
		Reason:   "prod cluster is frozen",
	}, true); err != nil {
		t.Fatalf("ResolveBashApproval deny: %v", err)
	}
	waitFor(t, func() bool {
		b, _ := h.st.GetBot(ctx, bot.ID)
		return b.State == model.BotStateSleeping && h.llm.callCount >= 5
	}, "turn finished after deny")

	if len(h.sandbox.bashCalls) != 2 {
		t.Fatalf("denied command must not execute; bashCalls=%d", len(h.sandbox.bashCalls))
	}
	// Verify refusal reason reached the LLM prompt.
	lastReq := h.llm.requests[len(h.llm.requests)-1]
	foundRefusal := false
	for _, m := range lastReq.Messages {
		if strings.Contains(m.Content, "prod cluster is frozen") && strings.Contains(m.Content, "refused by alice") {
			foundRefusal = true
		}
	}
	if !foundRefusal {
		t.Fatalf("deny reason did not reach LLM prompt: %+v", lastReq.Messages)
	}

	// Turn 3: Approve and always allow -> inserts allow rule ABOVE ask rule #1,
	// so a second matching call runs immediately without asking!
	h.llm.byModel["m1"] = []model.ChatResponse{
		{ToolCalls: []model.ToolCall{toolCallJSON("c4", "bash", map[string]any{"command": "rm -rf /workspace/svc/dist"})}},
		{ToolCalls: []model.ToolCall{toolCallJSON("c5", "bash", map[string]any{"command": "rm -rf /workspace/svc/dist2"})}},
		{Content: "Both cleaned!"},
	}
	if _, err := h.engine.SendUserMessage(ctx, bot.ID, "alice", "clean dist"); err != nil {
		t.Fatalf("SendUserMessage 3: %v", err)
	}
	waitFor(t, func() bool {
		b, _ := h.st.GetBot(ctx, bot.ID)
		return b.State == model.BotStateWaitingInput
	}, "waiting_input for always-allow test")

	pending, _ = h.st.ListPendingBashApprovalsByBot(ctx, bot.ID)
	aaResp, err := h.engine.ResolveBashApproval(ctx, bot.ID, pending[0].ID, "alice", model.BashApprovalActionRequest{
		Decision:           "approve",
		AlwaysAllow:        true,
		AlwaysAllowPattern: "rm -rf /workspace/svc/dist*",
	}, true)
	if err != nil {
		t.Fatalf("ResolveBashApproval always_allow: %v", err)
	}
	if aaResp.Policy == nil || len(aaResp.Policy.Rules) != 3 || aaResp.Policy.Rules[0].Action != model.BashApprovalActionAllow || aaResp.Policy.Rules[0].Pattern != "rm -rf /workspace/svc/dist*" {
		t.Fatalf("expected allow rule inserted at index 0 above ask 'rm -rf *', got: %+v", aaResp.Policy)
	}

	waitFor(t, func() bool {
		b, _ := h.st.GetBot(ctx, bot.ID)
		return b.State == model.BotStateSleeping && len(h.sandbox.bashCalls) == 4
	}, "both approved and auto-allowed commands executed")
}

func TestBashApproval_MonitorToolAndParallelToolCalls(t *testing.T) {
	h := newSQLiteActorHarness(t, "")
	ctx := context.Background()

	pod, _ := h.st.CreatePod(ctx, model.Pod{
		ID: "p-mon", OwnerUserID: "u1", Slug: "pmon",
		BashApprovalPolicy: &model.PodBashApprovalPolicy{
			Mode:  model.BashApprovalModeRules,
			Rules: []model.BashApprovalRule{{Action: model.BashApprovalActionAsk, Pattern: "rm *"}},
		},
	})
	bot, _ := h.st.CreateBot(ctx, model.Bot{ID: "b-mon", PodID: pod.ID, Name: "ops", Model: "m-mon"})

	// Parallel step: [bash("echo ok"), monitor("rm -rf /workspace/x"), write_file("/workspace/after.txt")]
	// Call #1 runs; Call #2 (monitor) suspends; Call #3 (write_file) is SKIPPED with valid tool result.
	h.llm.byModel["m-mon"] = []model.ChatResponse{
		{ToolCalls: []model.ToolCall{
			toolCallJSON("c1", "bash", map[string]any{"command": "echo ok"}),
			toolCallJSON("c2", "monitor", map[string]any{"command": "rm -rf /workspace/x", "description": "cleanup"}),
			toolCallJSON("c3", "write_file", map[string]any{"path": "/workspace/after.txt", "content": "nope"}),
		}},
		{Content: "Monitor started."},
	}

	if _, err := h.engine.SendUserMessage(ctx, bot.ID, "alice", "run batch"); err != nil {
		t.Fatalf("SendUserMessage: %v", err)
	}
	waitFor(t, func() bool {
		b, _ := h.st.GetBot(ctx, bot.ID)
		return b.State == model.BotStateWaitingInput
	}, "waiting_input for monitor tool")

	if len(h.sandbox.bashCalls) != 1 || h.sandbox.bashCalls[0].Command != "echo ok" {
		t.Fatalf("expected call #1 echo ok to run, got %+v", h.sandbox.bashCalls)
	}
	if len(h.sandbox.monitors) != 0 {
		t.Fatalf("gated monitor must not start before approval, got %+v", h.sandbox.monitors)
	}
	if _, wrote := h.sandbox.writtenFiles["/workspace/after.txt"]; wrote {
		t.Fatalf("trailing write_file must NOT execute before earlier approval")
	}

	// Verify all 3 tool_call_ids have matching role="tool" rows in SQLite.
	msgs, _ := h.st.ListMessagesAfterSeq(ctx, bot.ID, 0)
	gotToolIDs := map[string]string{}
	for _, m := range msgs {
		if m.Role == "tool" {
			gotToolIDs[m.ToolCallID] = m.Content
		}
	}
	if !strings.Contains(gotToolIDs["c3"], "skipped: awaiting approval") {
		t.Fatalf("expected skipped tool result for c3, got %q", gotToolIDs["c3"])
	}

	// Approve monitor -> StartMonitor executes now!
	pending, _ := h.st.ListPendingBashApprovalsByBot(ctx, bot.ID)
	if len(pending) != 1 || pending[0].Payload.Tool != model.BashApprovalToolMonitor {
		t.Fatalf("expected pending monitor approval, got %+v", pending)
	}
	if _, err := h.engine.ResolveBashApproval(ctx, bot.ID, pending[0].ID, "alice", model.BashApprovalActionRequest{Decision: "approve"}, true); err != nil {
		t.Fatalf("Approve monitor: %v", err)
	}
	waitFor(t, func() bool {
		b, _ := h.st.GetBot(ctx, bot.ID)
		return b.State == model.BotStateSleeping && len(h.sandbox.monitors) == 1
	}, "approved monitor started")
}

func TestBashApproval_NonHumanWakeHopChainAndMatrixHuman(t *testing.T) {
	h := newSQLiteActorHarness(t, "")
	ctx := context.Background()

	pod, _ := h.st.CreatePod(ctx, model.Pod{
		ID: "p-nh", OwnerUserID: "u1", Slug: "pnh",
		BashApprovalPolicy: &model.PodBashApprovalPolicy{
			Mode: model.BashApprovalModeRules,
			Rules: []model.BashApprovalRule{
				{Action: model.BashApprovalActionAllow, Pattern: "echo *"},
			},
		},
	})
	botA, _ := h.st.CreateBot(ctx, model.Bot{ID: "b-a", PodID: pod.ID, Name: "alpha", Model: "m-a"})
	botB, _ := h.st.CreateBot(ctx, model.Bot{ID: "b-b", PodID: pod.ID, Name: "beta", Model: "m-b"})

	// 1. Peer bot_message at hop 4, chain "c-peer":
	//    - echo hi -> matches explicit allow rule -> runs immediately!
	//    - git status -> unmatched -> ASKS because non-human wake!
	//    - After approve, next step runs "ls -la" -> STILL asks because approval does NOT make a bot turn human-started!
	h.llm.byModel["m-b"] = []model.ChatResponse{
		{ToolCalls: []model.ToolCall{toolCallJSON("c1", "bash", map[string]any{"command": "echo hi"})}},
		{ToolCalls: []model.ToolCall{toolCallJSON("c2", "bash", map[string]any{"command": "git status"})}},
		{ToolCalls: []model.ToolCall{toolCallJSON("c3", "bash", map[string]any{"command": "ls -la"})}},
		{Content: "finished"},
	}

	_, _, err := h.engine.deliver(ctx, pod, botB, deliverSpec{
		eventType:     model.EventBotMessage,
		content:       "please check repo",
		sender:        botA.Name,
		senderBotID:   botA.ID,
		senderPodID:   pod.ID,
		senderPodSlug: pod.Slug,
		chainID:       "c-peer",
		hopCount:      4,
	})
	if err != nil {
		t.Fatalf("deliver peer: %v", err)
	}

	waitFor(t, func() bool {
		b, _ := h.st.GetBot(ctx, botB.ID)
		return b.State == model.BotStateWaitingInput
	}, "non-human peer turn asks on unmatched git status")

	if len(h.sandbox.bashCalls) != 1 || h.sandbox.bashCalls[0].Command != "echo hi" {
		t.Fatalf("expected only allowed 'echo hi' to run, got %+v", h.sandbox.bashCalls)
	}
	pending, _ := h.st.ListPendingBashApprovalsByBot(ctx, botB.ID)
	if len(pending) != 1 {
		t.Fatalf("expected 1 pending approval, got %d", len(pending))
	}
	if pending[0].Payload.WakeSource.HumanStarted || pending[0].Payload.HopCount != 4 || pending[0].Payload.ChainID != "c-peer" ||
		pending[0].Payload.Requester == nil || pending[0].Payload.Requester.BotID != botA.ID {
		t.Fatalf("wake/hop/chain/requester not captured accurately: %+v", pending[0].Payload)
	}

	// Approve git status -> resumed turn runs ls -la, which MUST STILL ASK and preserve hop=4, chain="c-peer", requester=botA!
	if _, err := h.engine.ResolveBashApproval(ctx, botB.ID, pending[0].ID, "alice", model.BashApprovalActionRequest{Decision: "approve"}, true); err != nil {
		t.Fatalf("approve #1: %v", err)
	}
	waitFor(t, func() bool {
		p, _ := h.st.ListPendingBashApprovalsByBot(ctx, botB.ID)
		return len(p) == 1 && p[0].Payload.Command == "ls -la"
	}, "second unmatched command after approval STILL asks on non-human turn")

	pending2, _ := h.st.ListPendingBashApprovalsByBot(ctx, botB.ID)
	if pending2[0].Payload.WakeSource.HumanStarted || pending2[0].Payload.HopCount != 4 || pending2[0].Payload.ChainID != "c-peer" ||
		pending2[0].Payload.Requester == nil || pending2[0].Payload.Requester.BotID != botA.ID {
		t.Fatalf("hop/chain/requester/humanStarted not preserved after resume: %+v", pending2[0].Payload)
	}
	// Deny second approval so bot finishes cleanly.
	_, _ = h.engine.ResolveBashApproval(ctx, botB.ID, pending2[0].ID, "alice", model.BashApprovalActionRequest{Decision: "deny"}, true)
	waitFor(t, func() bool {
		b, _ := h.st.GetBot(ctx, botB.ID)
		return b.State == model.BotStateSleeping
	}, "botB finished after deny")

	// 2. Verified linked Matrix owner user_message counts as human-started -> unmatched command allows!
	h.llm.byModel["m-a"] = []model.ChatResponse{
		{ToolCalls: []model.ToolCall{toolCallJSON("cm1", "bash", map[string]any{"command": "git status"})}},
		{Content: "matrix ok"},
	}
	if _, err := h.engine.SendUserMessageFrom(ctx, botA.ID, "alice", "status please", model.MessageOriginMatrix, "matrix:ev1"); err != nil {
		t.Fatalf("SendUserMessageFrom matrix: %v", err)
	}
	waitFor(t, func() bool {
		b, _ := h.st.GetBot(ctx, botA.ID)
		return b.State == model.BotStateSleeping && len(h.sandbox.bashCalls) == 3
	}, "Matrix owner user_message counts as human-started and allows unmatched command")
}

func TestBashApproval_RestartRestoreAndCrashWhileRunning(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "restart.db")
	h1 := newSQLiteActorHarness(t, dbPath)
	ctx := context.Background()

	pod, _ := h1.st.CreatePod(ctx, model.Pod{
		ID: "p-rs", OwnerUserID: "u1", Slug: "prs",
		BashApprovalPolicy: &model.PodBashApprovalPolicy{Mode: model.BashApprovalModeAll},
	})
	bot, _ := h1.st.CreateBot(ctx, model.Bot{ID: "b-rs", PodID: pod.ID, Name: "ops", Model: "m-rs"})

	h1.llm.byModel["m-rs"] = []model.ChatResponse{
		{ToolCalls: []model.ToolCall{toolCallJSON("c1", "bash", map[string]any{"command": "echo survive"})}},
	}
	_, _, _ = h1.engine.deliver(ctx, pod, bot, deliverSpec{
		eventType: model.EventTimer, content: "tick", sender: "timer", chainID: "c-timer", hopCount: 2,
	})
	waitFor(t, func() bool {
		b, _ := h1.st.GetBot(ctx, bot.ID)
		return b.State == model.BotStateWaitingInput
	}, "suspended before restart")

	// Simulate daemon restart: stop h1, start h2 on same SQLite DB.
	h1.cancel()
	h1.engine.Wait()
	_ = h1.st.Close()

	h2 := newSQLiteActorHarness(t, dbPath)
	bAfter, _ := h2.st.GetBot(ctx, bot.ID)
	if bAfter.State != model.BotStateWaitingInput {
		t.Fatalf("bot state after restart = %q, want waiting_input", bAfter.State)
	}
	pending, _ := h2.st.ListPendingBashApprovalsByBot(ctx, bot.ID)
	if len(pending) != 1 || pending[0].Payload.ChainID != "c-timer" || pending[0].Payload.HopCount != 2 {
		t.Fatalf("pending approval after restart = %+v", pending)
	}

	h2.llm.byModel["m-rs"] = []model.ChatResponse{{Content: "ran after restart"}}
	if _, err := h2.engine.ResolveBashApproval(ctx, bot.ID, pending[0].ID, "alice", model.BashApprovalActionRequest{Decision: "approve"}, true); err != nil {
		t.Fatalf("approve after restart: %v", err)
	}
	waitFor(t, func() bool {
		b, _ := h2.st.GetBot(ctx, bot.ID)
		return b.State == model.BotStateSleeping && len(h2.sandbox.bashCalls) == 1
	}, "approved command executed after restart")

	// Simulate crash-while-running: insert an approval in status='running', recover, must NOT execute RunBash!
	aprRunning, err := h2.st.CreateBashApproval(ctx, model.BashApproval{
		PodID:  pod.ID,
		BotID:  bot.ID,
		Status: model.BashApprovalStatusRunning,
		Payload: model.BashApprovalPayload{
			Tool:    model.BashApprovalToolBash,
			Command: "rm -rf /never-rerun",
			Cwd:     "/workspace",
			Mode:    model.BashApprovalModeAll,
		},
	})
	if err != nil {
		t.Fatalf("CreateBashApproval running: %v", err)
	}
	h2.llm.byModel["m-rs"] = []model.ChatResponse{{Content: "acknowledged interruption"}}
	h2.engine.RecoverInterruptedTurns(ctx)
	waitFor(t, func() bool {
		got, _ := h2.st.GetBashApproval(ctx, aprRunning.ID)
		b, _ := h2.st.GetBot(ctx, bot.ID)
		return got.Status == model.BashApprovalStatusInterrupted && b.State == model.BotStateSleeping
	}, "running approval recovered as interrupted")
	if len(h2.sandbox.bashCalls) != 1 {
		t.Fatalf("interrupted running approval must NEVER be re-executed; bashCalls=%d", len(h2.sandbox.bashCalls))
	}
}

func TestBashApproval_ExpiryLockedEncryptedSecondWakePolicyChangeAndRace(t *testing.T) {
	h := newSQLiteActorHarness(t, "")
	ctx := context.Background()

	dek := make([]byte, 32)
	for i := range dek {
		dek[i] = byte(i + 7)
	}
	hours := 2
	pod, _ := h.st.CreatePod(ctx, model.Pod{ID: "p-enc", OwnerUserID: "u1", Slug: "penc", Encrypted: true})
	h.kr.unlock(pod.ID, dek)
	pod, _ = h.st.UpdatePodBashApprovalPolicy(ctx, pod.ID, &model.PodBashApprovalPolicy{
		Mode:         model.BashApprovalModeAll,
		TimeoutHours: &hours,
	})
	bot, _ := h.st.CreateBot(ctx, model.Bot{ID: "b-enc", PodID: pod.ID, Name: "vaultbot", Model: "m-enc"})

	// 1. Trigger pending approval, then LOCK the encrypted Pod and advance clock past 2h expiry.
	h.llm.byModel["m-enc"] = []model.ChatResponse{
		{ToolCalls: []model.ToolCall{toolCallJSON("c1", "bash", map[string]any{"command": "echo secret-cmd"})}},
		{Content: "timed out ok"},
	}
	_, _ = h.engine.SendUserMessage(ctx, bot.ID, "alice", "run secret")
	waitFor(t, func() bool {
		b, _ := h.st.GetBot(ctx, bot.ID)
		h.engine.mu.Lock()
		running := h.engine.running[bot.ID]
		h.engine.mu.Unlock()
		return b.State == model.BotStateWaitingInput && !running
	}, "encrypted pod waiting_input and turn idle")

	pending, _ := h.st.ListPendingBashApprovalsByBot(ctx, bot.ID)
	if len(pending) != 1 {
		t.Fatalf("expected 1 pending approval")
	}
	aprID := pending[0].ID

	// Lock Pod, advance clock past expiry, run SweepExpiredApprovals -> deferred while locked!
	h.kr.lock(pod.ID)
	h.advance(3 * time.Hour)
	if n := h.engine.SweepExpiredApprovals(ctx); n != 0 {
		t.Fatalf("SweepExpiredApprovals while locked expired %d, want 0 (deferred)", n)
	}

	// Unlock Pod: late Approve MUST be refused with ErrBashApprovalExpired!
	h.kr.unlock(pod.ID, dek)
	if _, err := h.engine.ResolveBashApproval(ctx, bot.ID, aprID, "alice", model.BashApprovalActionRequest{Decision: "approve"}, true); !errors.Is(err, model.ErrBashApprovalExpired) {
		t.Fatalf("late approve after expiry = %v, want ErrBashApprovalExpired", err)
	}

	// SweepPodExpiredApprovals on unlock writes timeline decision and wakes bot with timeout notice!
	if n := h.engine.SweepPodExpiredApprovals(ctx, pod.ID); n != 1 {
		t.Fatalf("SweepPodExpiredApprovals on unlock = %d, want 1", n)
	}
	waitFor(t, func() bool {
		b, _ := h.st.GetBot(ctx, bot.ID)
		return b.State == model.BotStateSleeping && h.llm.callCount >= 2
	}, "bot woken and finished after deferred expiry on unlock")
	if len(h.sandbox.bashCalls) != 0 {
		t.Fatalf("expired command must never execute")
	}

	// 2. Policy change while pending + second wake queued + double-answer race!
	h.llm.byModel["m-enc"] = []model.ChatResponse{
		{ToolCalls: []model.ToolCall{toolCallJSON("c2", "bash", map[string]any{"command": "rm -rf /workspace/y"})}},
		{Content: "handled refusal and second wake"},
	}
	_, _ = h.engine.SendUserMessage(ctx, bot.ID, "alice", "delete y")
	waitFor(t, func() bool {
		b, _ := h.st.GetBot(ctx, bot.ID)
		return b.State == model.BotStateWaitingInput
	}, "waiting_input #2")
	pending, _ = h.st.ListPendingBashApprovalsByBot(ctx, bot.ID)
	apr2ID := pending[0].ID

	// Relax policy to OFF while pending: pending approval must NOT auto-execute!
	_, _ = h.st.UpdatePodBashApprovalPolicy(ctx, pod.ID, &model.PodBashApprovalPolicy{Mode: model.BashApprovalModeOff})
	if len(h.sandbox.bashCalls) != 0 {
		t.Fatalf("relaxing policy must not auto-execute pending approval")
	}

	// Second wake arrives while pending: must queue without running pending command or losing message!
	_, _ = h.engine.SendUserMessage(ctx, bot.ID, "alice", "second queued prompt")
	time.Sleep(50 * time.Millisecond)
	if len(h.sandbox.bashCalls) != 0 {
		t.Fatalf("second wake must not run pending command")
	}
	bStill, _ := h.st.GetBot(ctx, bot.ID)
	if bStill.State != model.BotStateWaitingInput {
		t.Fatalf("bot state during pending approval with queued wake = %q, want waiting_input", bStill.State)
	}

	// Double-answer race: two concurrent Denys -> exactly one succeeds!
	var wg sync.WaitGroup
	var mu sync.Mutex
	wins := 0
	for i := 0; i < 4; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if _, rerr := h.engine.ResolveBashApproval(ctx, bot.ID, apr2ID, "alice", model.BashApprovalActionRequest{Decision: "deny", Reason: "race"}, true); rerr == nil {
				mu.Lock()
				wins++
				mu.Unlock()
			}
		}()
	}
	wg.Wait()
	if wins != 1 {
		t.Fatalf("double-answer race wins = %d, want 1", wins)
	}

	// Both refusal AND the queued second wake are delivered cleanly!
	waitFor(t, func() bool {
		b, _ := h.st.GetBot(ctx, bot.ID)
		return b.State == model.BotStateSleeping && h.llm.callCount >= 4
	}, "turn finished after deny + queued second wake")
	foundSecondWake := false
	for _, m := range h.llm.requests[len(h.llm.requests)-1].Messages {
		if strings.Contains(m.Content, "second queued prompt") {
			foundSecondWake = true
		}
	}
	if !foundSecondWake {
		t.Fatalf("queued second wake was lost!")
	}

	// 3. Bot deleted while pending: approval row cascades cleanly (no orphan rows).
	_, _ = h.st.UpdatePodBashApprovalPolicy(ctx, pod.ID, &model.PodBashApprovalPolicy{Mode: model.BashApprovalModeAll})
	h.llm.byModel["m-enc"] = []model.ChatResponse{
		{ToolCalls: []model.ToolCall{toolCallJSON("c3", "bash", map[string]any{"command": "echo bye"})}},
	}
	_, _ = h.engine.SendUserMessage(ctx, bot.ID, "alice", "last cmd")
	waitFor(t, func() bool {
		p, _ := h.st.ListPendingBashApprovalsByBot(ctx, bot.ID)
		return len(p) == 1
	}, "pending before delete")
	if err := h.st.DeleteBot(ctx, bot.ID); err != nil {
		t.Fatalf("DeleteBot: %v", err)
	}
	if cnt, _ := h.st.CountPendingBashApprovalsByPod(ctx, pod.ID, h.engine.now()); cnt != 0 {
		t.Fatalf("deleting bot left %d orphan pending approvals", cnt)
	}
	// Verify reflect unused import avoided:
	_ = reflect.TypeOf(pod)
}

// sealWithTestKey has st seal its secrets with a key that is in no file.
func sealWithTestKey(t testing.TB, st *store.SQLiteStore) {
	t.Helper()
	sealer, err := secrets.NewFromKey([]byte("0123456789abcdef0123456789abcdef"))
	if err != nil {
		t.Fatal(err)
	}
	st.SetSealer(sealer)
}
