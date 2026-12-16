package actor

import (
	"context"
	"encoding/json"
	"fmt"
	"image/png"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/EnigmaCurry/ratchet/internal/config"
	"github.com/EnigmaCurry/ratchet/internal/imagegen"
	"github.com/EnigmaCurry/ratchet/internal/model"
)

// ---------------------------------------------------------------------------
// Test harness.
// ---------------------------------------------------------------------------

type testEnv struct {
	store     *fakeStore
	sandbox   *fakeSandbox
	llm       *fakeLLM
	searcher  *fakeSearcher
	fetcher   *fakeFetcher
	skills    *fakeSkills
	blobs     *fakeBlobs
	compactor *fakeCompactor
	hub       *EventHub
	engine    *Engine
}

func newTestEnv(t *testing.T) (*testEnv, context.Context) {
	t.Helper()
	env := &testEnv{
		store:     newFakeStore(),
		sandbox:   newFakeSandbox(),
		llm:       newFakeLLM(),
		searcher:  &fakeSearcher{},
		fetcher:   &fakeFetcher{},
		skills:    &fakeSkills{},
		blobs:     newFakeBlobs(),
		compactor: &fakeCompactor{},
		hub:       NewEventHub(),
	}
	env.engine = NewEngine(Deps{
		Cfg:       config.Config{MaxBotHops: 12, LLMMaxTokens: 8192, LLMDefaultModel: "Qwen4-35B-A3B"},
		Store:     env.store,
		Sandbox:   env.sandbox,
		LLM:       env.llm,
		Searcher:  env.searcher,
		Fetcher:   env.fetcher,
		Skills:    env.skills,
		Blobs:     env.blobs,
		Compactor: env.compactor,
		Hub:       env.hub,
	})
	ctx, cancel := context.WithCancel(context.Background())
	if err := env.engine.Start(ctx); err != nil {
		t.Fatalf("Start: %v", err)
	}
	t.Cleanup(cancel)
	return env, ctx
}

func (e *testEnv) addPod(id, slug string) model.Pod {
	p := model.Pod{ID: id, Slug: slug, DisplayName: slug}
	if _, err := e.store.CreatePod(context.Background(), p); err != nil {
		panic(err)
	}
	return p
}

func (e *testEnv) addBot(id, podID, name string) model.Bot {
	b := model.Bot{ID: id, PodID: podID, Name: name, DisplayName: name, Model: name + "-model", SystemPrompt: "You are " + name + "."}
	if _, err := e.store.CreateBot(context.Background(), b); err != nil {
		panic(err)
	}
	return b
}

func (e *testEnv) setPod(p model.Pod) {
	if _, err := e.store.UpdatePod(context.Background(), p); err != nil {
		panic(err)
	}
}

func waitFor(t *testing.T, cond func() bool, msg string) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if cond() {
			return
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for: %s", msg)
}

func hasTool(defs []model.ToolDefinition, name string) bool {
	for _, d := range defs {
		if d.Function.Name == name {
			return true
		}
	}
	return false
}

func toolNames(defs []model.ToolDefinition) []string {
	var out []string
	for _, d := range defs {
		out = append(out, d.Function.Name)
	}
	return out
}

func drainEvents(t *testing.T, ch <-chan model.SSEEvent) []model.SSEEvent {
	t.Helper()
	time.Sleep(30 * time.Millisecond)
	var out []model.SSEEvent
	for {
		select {
		case ev := <-ch:
			out = append(out, ev)
		default:
			return out
		}
	}
}

func containsEventType(events []model.SSEEvent, typ string) bool {
	for _, ev := range events {
		if ev.Type == typ {
			return true
		}
	}
	return false
}

// assertBotStateSequence verifies that a bot_state SSE event with the transient
// state was broadcast and that a later bot_state with the settled state closes
// the sequence (so the UI's "compacting"/"thinking" indicator never sticks).
func assertBotStateSequence(t *testing.T, events []model.SSEEvent, transient, settled string) {
	t.Helper()
	var sawTransient, sawSettled bool
	for _, ev := range events {
		if ev.Type != "bot_state" {
			continue
		}
		p, ok := ev.Payload.(botStatePayload)
		if !ok {
			continue
		}
		switch p.State {
		case transient:
			sawTransient = true
		case settled:
			sawSettled = true
		}
	}
	if !sawTransient {
		t.Errorf("expected a bot_state %q SSE event, got %+v", transient, events)
	}
	if !sawSettled {
		t.Errorf("expected a bot_state %q SSE event, got %+v", settled, events)
	}
}

func toolCall(name, args string) model.ToolCall {
	return model.ToolCall{ID: "call-" + name, Type: "function", Function: model.ToolCallFunction{Name: name, Arguments: args}}
}

// ---------------------------------------------------------------------------
// Test 1: single-bot turn with bash + blob spilling + streaming SSE.
// ---------------------------------------------------------------------------

func TestSingleBotTurnBashBlobAndSSE(t *testing.T) {
	env, ctx := newTestEnv(t)
	pod := env.addPod("pod-webapp", "webapp")
	bot := env.addBot("bot-coder", pod.ID, "coder")

	env.llm.byModel[bot.Model] = []model.ChatResponse{
		{ToolCalls: []model.ToolCall{toolCall("bash", `{"command":"echo hello"}`)}},
		{Content: "build complete"},
	}
	env.llm.deltas = []model.StreamDelta{{ContentDelta: "build"}, {ContentDelta: " complete"}}
	env.sandbox.bashResult = model.BashResult{Output: strings.Repeat("x", 2000), ExitCode: 0}
	env.blobs.threshold = 100

	ch, unsub := env.hub.Subscribe()
	defer unsub()

	msg, err := env.engine.SendUserMessage(ctx, bot.ID, "ryan", "please build it")
	if err != nil {
		t.Fatalf("SendUserMessage: %v", err)
	}
	if msg.Seq != 1 || msg.EventType != model.EventUserMessage || msg.ChainID == "" {
		t.Fatalf("unexpected message: %+v", msg)
	}

	waitFor(t, func() bool { return env.llm.requestCount() == 2 }, "two LLM steps")

	reqs := env.llm.requestsFor(bot.Model)
	if len(reqs) != 2 {
		t.Fatalf("expected 2 requests for coder, got %d", len(reqs))
	}
	first := reqs[0]
	if len(first.Messages) < 2 || first.Messages[0].Role != "system" || first.Messages[1].Role != "user" {
		t.Fatalf("unexpected prompt shape: %d messages", len(first.Messages))
	}
	if !strings.Contains(first.Messages[0].Content, "Pod Roster") {
		t.Errorf("system prefix missing Pod Roster")
	}
	if !strings.Contains(first.Messages[1].Content, "<event") || !strings.Contains(first.Messages[1].Content, `type="user_message"`) {
		t.Errorf("user message not enveloped: %q", first.Messages[1].Content)
	}
	if !hasTool(first.Tools, "bash") {
		t.Errorf("bash tool missing from schema")
	}
	if hasTool(first.Tools, "web_search") {
		t.Errorf("web_search should be omitted when searcher disabled")
	}

	// Blob spilling happened and the tool result references it.
	if env.blobs.spillCount() != 1 {
		t.Errorf("expected 1 blob spill, got %d", env.blobs.spillCount())
	}
	msgs, _ := env.store.ListMessages(ctx, bot.ID, 0, 0)
	foundBlobRef := false
	for _, m := range msgs {
		if m.EventType == model.EventToolResult && strings.Contains(m.Content, "spilled to blob") {
			foundBlobRef = true
		}
	}
	if !foundBlobRef {
		t.Errorf("tool result missing blob spill reference")
	}

	events := drainEvents(t, ch)
	for _, typ := range []string{"token_delta", "bot_state", "message_created"} {
		if !containsEventType(events, typ) {
			t.Errorf("missing SSE event type %q", typ)
		}
	}
	if !containsEventType(events, "message_created") {
		t.Errorf("missing message_created")
	}
}

// ---------------------------------------------------------------------------
// Test 2: mid-turn message arrival injected right after the tool finishes.
// ---------------------------------------------------------------------------

func TestMidTurnMessageInjection(t *testing.T) {
	env, ctx := newTestEnv(t)
	pod := env.addPod("pod-webapp", "webapp")
	bot := env.addBot("bot-coder", pod.ID, "coder")

	env.llm.byModel[bot.Model] = []model.ChatResponse{
		{ToolCalls: []model.ToolCall{toolCall("bash", `{"command":"slow build"}`)}},
		{Content: "acknowledged both messages"},
	}
	env.sandbox.bashResult = model.BashResult{Output: "built", ExitCode: 0}
	env.sandbox.bashStarted = make(chan struct{}, 1)
	env.sandbox.releaseBash = make(chan struct{})

	if _, err := env.engine.SendUserMessage(ctx, bot.ID, "ryan", "first message"); err != nil {
		t.Fatalf("SendUserMessage: %v", err)
	}

	// Wait until the bash tool is running, then inject a second message.
	waitFor(t, func() bool {
		select {
		case <-env.sandbox.bashStarted:
			return true
		default:
			return false
		}
	}, "bash tool to start")

	if _, err := env.engine.SendUserMessage(ctx, bot.ID, "ryan", "second message mid-turn"); err != nil {
		t.Fatalf("second SendUserMessage: %v", err)
	}
	close(env.sandbox.releaseBash)

	waitFor(t, func() bool { return env.llm.requestCount() == 2 }, "two LLM steps")

	reqs := env.llm.requestsFor(bot.Model)
	second := reqs[1]
	var userContents []string
	for _, m := range second.Messages {
		if m.Role == "user" {
			userContents = append(userContents, m.Content)
		}
	}
	if len(userContents) != 2 {
		t.Fatalf("expected 2 user messages in second prompt, got %d", len(userContents))
	}
	if !strings.Contains(userContents[1], "second message mid-turn") {
		t.Errorf("mid-turn message not injected: %q", userContents[1])
	}

	// No duplicate: exactly one stored message contains the second text.
	msgs, _ := env.store.ListMessages(ctx, bot.ID, 0, 0)
	count := 0
	for _, m := range msgs {
		if strings.Contains(m.Content, "second message mid-turn") {
			count++
		}
	}
	if count != 1 {
		t.Errorf("expected exactly one stored copy of the mid-turn message, got %d", count)
	}
}

// ---------------------------------------------------------------------------
// Test 3: intra-pod coder -> tester -> coder handoff.
// ---------------------------------------------------------------------------

func TestIntraPodHandoff(t *testing.T) {
	env, ctx := newTestEnv(t)
	pod := env.addPod("pod-webapp", "webapp")
	coder := env.addBot("bot-coder", pod.ID, "coder")
	tester := env.addBot("bot-tester", pod.ID, "tester")

	env.llm.byModel[coder.Model] = []model.ChatResponse{
		{ToolCalls: []model.ToolCall{toolCall("send_bot_message", `{"to_bot":"tester","message":"Test /healthz"}`)}},
		{Content: "delegated to tester"},
		{Content: "tests passed, done"},
	}
	env.llm.byModel[tester.Model] = []model.ChatResponse{
		{ToolCalls: []model.ToolCall{toolCall("send_bot_message", `{"to_bot":"coder","message":"18/18 tests passed"}`)}},
		{Content: "reported back"},
	}

	userMsg, err := env.engine.SendUserMessage(ctx, coder.ID, "ryan", "Implement /healthz")
	if err != nil {
		t.Fatalf("SendUserMessage: %v", err)
	}
	chain := userMsg.ChainID

	waitFor(t, func() bool {
		return len(env.llm.requestsFor(coder.Model)) == 3 &&
			len(env.llm.requestsFor(tester.Model)) == 2
	}, "full coder/tester handoff")

	testerMsgs, _ := env.store.ListMessages(ctx, tester.ID, 0, 0)
	var toTester *model.Message
	for i := range testerMsgs {
		if testerMsgs[i].EventType == model.EventBotMessage {
			toTester = &testerMsgs[i]
		}
	}
	if toTester == nil {
		t.Fatalf("tester never received a bot_message")
	}
	if toTester.Sender != "coder" || toTester.HopCount != 1 || toTester.ChainID != chain {
		t.Errorf("unexpected tester bot_message: sender=%q hop=%d chain=%q", toTester.Sender, toTester.HopCount, toTester.ChainID)
	}
	if !strings.Contains(toTester.Content, `type="bot_message"`) ||
		!strings.Contains(toTester.Content, `from="coder"`) ||
		!strings.Contains(toTester.Content, `authority="delegated_user"`) ||
		!strings.Contains(toTester.Content, `hop="1/12"`) {
		t.Errorf("tester envelope malformed: %q", toTester.Content)
	}

	coderMsgs, _ := env.store.ListMessages(ctx, coder.ID, 0, 0)
	var toCoder *model.Message
	for i := range coderMsgs {
		if coderMsgs[i].EventType == model.EventBotMessage && coderMsgs[i].Sender == "tester" {
			toCoder = &coderMsgs[i]
		}
	}
	if toCoder == nil {
		t.Fatalf("coder never received the reply from tester")
	}
	if toCoder.HopCount != 2 || toCoder.ChainID != chain {
		t.Errorf("unexpected coder reply: hop=%d chain=%q", toCoder.HopCount, toCoder.ChainID)
	}
}

// ---------------------------------------------------------------------------
// Test 4: cross-pod ACLs.
// ---------------------------------------------------------------------------

func TestCrossPodACLs(t *testing.T) {
	env, _ := newTestEnv(t)
	infra := env.addPod("pod-infra", "infra")
	webapp := env.addPod("pod-webapp", "webapp")
	chief := env.addBot("bot-chief", infra.ID, "chief")
	coder := env.addBot("bot-coder", webapp.ID, "coder")
	ctx := context.Background()

	send := func(senderPod model.Pod, sender model.Bot, toBot string, chain string, hop int) (string, error) {
		tc := toolCtx{engine: env.engine, ctx: ctx, pod: senderPod, bot: sender, chainID: chain, hop: hop}
		return env.engine.toolSendBotMessage(tc, map[string]any{"to_bot": toBot, "message": "hello"})
	}

	// (a) Denial by default: target pod does not allow privileged messages.
	infra.PrivilegedActive = false
	webapp.AllowPrivilegedMessages = false
	env.setPod(infra)
	env.setPod(webapp)
	if _, err := send(infra, chief, "webapp/coder", "c1", 0); err == nil || !strings.Contains(err.Error(), "cross-pod messaging denied") {
		t.Errorf("expected default denial, got %v", err)
	}

	// (b) Denial when Privileged=true but not privileged-active (pending restart).
	infra.Privileged = true
	infra.PrivilegedActive = false
	webapp.AllowPrivilegedMessages = true
	env.setPod(infra)
	env.setPod(webapp)
	if _, err := send(infra, chief, "webapp/coder", "c1", 0); err == nil || !strings.Contains(err.Error(), "cross-pod messaging denied") {
		t.Errorf("expected pending-restart denial, got %v", err)
	}

	// (c) Approval when privileged-active + AllowPrivilegedMessages.
	infra.PrivilegedActive = true
	env.setPod(infra)
	if _, err := send(infra, chief, "webapp/coder", "c2", 0); err != nil {
		t.Fatalf("expected approval, got %v", err)
	}
	coderMsgs, _ := env.store.ListMessages(ctx, coder.ID, 0, 0)
	var delivered *model.Message
	for i := range coderMsgs {
		if coderMsgs[i].EventType == model.EventBotMessage && coderMsgs[i].Sender == "chief" {
			delivered = &coderMsgs[i]
		}
	}
	if delivered == nil {
		t.Fatalf("coder did not receive the privileged message")
	}
	if !strings.Contains(delivered.Content, `privileged="true"`) || !strings.Contains(delivered.Content, `from_pod="infra"`) {
		t.Errorf("privileged envelope malformed: %q", delivered.Content)
	}

	// (d) Target reply back on the active chain (reply path).
	// Establish the inbound chain: chief (infra, privileged-active) messaged coder.
	env.store.AppendMessage(ctx, model.Message{
		BotID: coder.ID, PodID: webapp.ID, Role: "user", EventType: model.EventBotMessage,
		Sender: "chief", SenderPodID: infra.ID, SenderPodSlug: "infra", ChainID: "reply-chain", HopCount: 1,
		Content: "from chief", CreatedAt: time.Now(),
	})
	if _, err := send(webapp, coder, "infra/chief", "reply-chain", 1); err != nil {
		t.Fatalf("expected reply-path approval, got %v", err)
	}
	chiefMsgs, _ := env.store.ListMessages(ctx, chief.ID, 0, 0)
	var reply *model.Message
	for i := range chiefMsgs {
		if chiefMsgs[i].EventType == model.EventBotMessage && chiefMsgs[i].Sender == "coder" {
			reply = &chiefMsgs[i]
		}
	}
	if reply == nil {
		t.Fatalf("chief did not receive the reply")
	}
	if strings.Contains(reply.Content, `privileged="true"`) {
		t.Errorf("reply must not be marked privileged: %q", reply.Content)
	}
	if !strings.Contains(reply.Content, `from_pod="webapp"`) {
		t.Errorf("reply missing from_pod: %q", reply.Content)
	}
}

// ---------------------------------------------------------------------------
// Test 5: MAX_BOT_HOPS loop breaker + resume.
// ---------------------------------------------------------------------------

func TestMaxBotHopsLoopBreakerAndResume(t *testing.T) {
	env, ctx := newTestEnv(t)
	pod := env.addPod("pod-webapp", "webapp")
	a := env.addBot("bot-a", pod.ID, "a")
	b := env.addBot("bot-b", pod.ID, "b")

	// Tight hop budget so the next hop exceeds it.
	env.engine.deps.Cfg.MaxBotHops = 2
	env.llm.byModel[b.Model] = []model.ChatResponse{{Content: "resumed and done"}}

	// Bot "a" is at hop 2; sending to "b" would be hop 3 > 2.
	tc := toolCtx{engine: env.engine, ctx: ctx, pod: pod, bot: a, chainID: "hop-chain", hop: 2}
	result, err := env.engine.toolSendBotMessage(tc, map[string]any{"to_bot": "b", "message": "loop forever"})
	if err != nil {
		t.Fatalf("toolSendBotMessage: %v", err)
	}
	if !strings.Contains(result, "MAX_BOT_HOPS") {
		t.Errorf("expected MAX_BOT_HOPS note, got %q", result)
	}

	paused, _ := env.store.ListPausedMailbox(ctx, b.ID)
	if len(paused) != 1 {
		t.Fatalf("expected 1 paused event, got %d", len(paused))
	}
	if paused[0].HopCount != 3 {
		t.Errorf("expected paused hop 3, got %d", paused[0].HopCount)
	}
	if got, _ := env.store.GetBot(ctx, b.ID); got.State != model.BotStatePausedHops {
		t.Errorf("expected paused_hops state, got %q", got.State)
	}

	n, err := env.engine.ResumeBotHops(ctx, b.ID)
	if err != nil || n != 1 {
		t.Fatalf("ResumeBotHops = %d, %v", n, err)
	}

	waitFor(t, func() bool {
		msgs, _ := env.store.ListMessages(ctx, b.ID, 0, 0)
		for _, m := range msgs {
			if m.EventType == model.EventBotMessage && m.HopCount == 3 {
				return true
			}
		}
		return false
	}, "resumed message delivered")

	waitFor(t, func() bool {
		got, _ := env.store.GetBot(ctx, b.ID)
		return got.State == model.BotStateSleeping
	}, "bot sleeping after resume turn")

	if got, _ := env.store.GetBot(ctx, b.ID); got.State != model.BotStateSleeping {
		t.Errorf("expected sleeping after resume, got %q", got.State)
	}
}

// ---------------------------------------------------------------------------
// Test 6: web_search omitted/included by SearXNG enablement.
// ---------------------------------------------------------------------------

func TestWebSearchToolOmission(t *testing.T) {
	env, _ := newTestEnv(t)
	pod := env.addPod("pod-webapp", "webapp")
	bot := env.addBot("bot-coder", pod.ID, "coder")

	env.searcher.enabled = false
	defs := env.engine.toolDefinitions(pod, bot)
	if hasTool(defs, "web_search") {
		t.Errorf("web_search should be omitted when disabled: %v", toolNames(defs))
	}

	env.searcher.enabled = true
	defs = env.engine.toolDefinitions(pod, bot)
	if !hasTool(defs, "web_search") {
		t.Errorf("web_search should be included when enabled: %v", toolNames(defs))
	}

	// nil searcher is also treated as disabled.
	env.engine.deps.Searcher = nil
	defs = env.engine.toolDefinitions(pod, bot)
	if hasTool(defs, "web_search") {
		t.Errorf("web_search should be omitted when searcher is nil")
	}
}

// ---------------------------------------------------------------------------
// Test 7: StopBot cancels an in-flight turn immediately.
// ---------------------------------------------------------------------------

func TestStopBotCancelsTurn(t *testing.T) {
	env, ctx := newTestEnv(t)
	pod := env.addPod("pod-webapp", "webapp")
	bot := env.addBot("bot-coder", pod.ID, "coder")

	env.llm.blocking = true
	env.llm.started = make(chan struct{}, 1)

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

	if !env.engine.StopBot(bot.ID) {
		t.Fatalf("StopBot returned false, expected true")
	}

	// Wait for the turn goroutine to fully unwind (EndTurn deferred), since
	// StopBot reports "sleeping" before the in-flight turn's defers complete.
	waitFor(t, func() bool { return env.sandbox.endTurnCount(pod.ID) == 1 }, "turn to unwind")

	waitFor(t, func() bool {
		b, _ := env.store.GetBot(ctx, bot.ID)
		return b.State == model.BotStateSleeping
	}, "bot to return to sleeping")

	if env.llm.requestCount() != 1 {
		t.Errorf("expected exactly 1 LLM request, got %d", env.llm.requestCount())
	}
	if env.sandbox.beginTurnCount(pod.ID) != 1 || env.sandbox.endTurnCount(pod.ID) != 1 {
		t.Errorf("expected 1 BeginTurn/EndTurn, got begin=%d end=%d", env.sandbox.beginTurnCount(pod.ID), env.sandbox.endTurnCount(pod.ID))
	}
}

// ---------------------------------------------------------------------------
// Extra: webhook prompt rendering and scheduling ticker smoke tests.
// ---------------------------------------------------------------------------

func TestRenderWebhookPrompt(t *testing.T) {
	if got := renderWebhookPrompt("do {{payload}}", `{"a":1}`); got != `do {"a":1}` {
		t.Errorf("payload substitution failed: %q", got)
	}
	if got := renderWebhookPrompt("do {{body}} please", "raw"); got != "do raw please" {
		t.Errorf("body substitution failed: %q", got)
	}
	if got := renderWebhookPrompt("do work", `{"a":1}`); !strings.Contains(got, `{"a":1}`) {
		t.Errorf("append fallback failed: %q", got)
	}
}

func TestTriggerWebhookEnqueuesEvent(t *testing.T) {
	env, ctx := newTestEnv(t)
	pod := env.addPod("pod-webapp", "webapp")
	bot := env.addBot("bot-coder", pod.ID, "coder")
	wh := model.Webhook{ID: "wh-1", Slug: "github", PodID: pod.ID, TargetBotID: bot.ID, PromptTemplate: "PR: {{payload}}", Enabled: true}
	if _, err := env.store.CreateWebhook(ctx, wh); err != nil {
		t.Fatal(err)
	}
	env.llm.byModel[bot.Model] = []model.ChatResponse{{Content: "handled webhook"}}

	evID, err := env.engine.TriggerWebhook(ctx, wh, nil, `{"action":"opened"}`)
	if err != nil {
		t.Fatalf("TriggerWebhook: %v", err)
	}
	if evID == "" {
		t.Fatalf("expected mailbox event id")
	}
	waitFor(t, func() bool { return env.llm.requestCount() == 1 }, "webhook turn")

	msgs, _ := env.store.ListMessages(ctx, bot.ID, 0, 0)
	var found bool
	for _, m := range msgs {
		if m.EventType == model.EventWebhook && strings.Contains(m.Content, `{"action":"opened"}`) {
			found = true
		}
	}
	if !found {
		t.Errorf("webhook_event message not recorded")
	}
	if got, _ := env.store.GetWebhook(ctx, wh.ID); got.LastTriggeredAt == nil {
		t.Errorf("webhook trigger time not touched")
	}
}

func TestToolSchemasNeverSerializeNullRequired(t *testing.T) {
	env, _ := newTestEnv(t)
	env.searcher.enabled = true
	pod := env.addPod("pod-infra", "infra")
	bot := env.addBot("bot-ops", pod.ID, "ops")

	defs := env.engine.toolDefinitions(pod, bot)
	raw, err := json.Marshal(defs)
	if err != nil {
		t.Fatalf("marshal tool defs: %v", err)
	}
	if strings.Contains(string(raw), `"required":null`) {
		t.Fatalf("tool definitions contain invalid \"required\":null schema: %s", string(raw))
	}
}

func TestLLMErrorSurfacesInThreadAndLogBuffer(t *testing.T) {
	env, ctx := newTestEnv(t)
	logs := NewLogBuffer(50, env.hub)
	env.engine.deps.Logs = logs

	pod := env.addPod("pod-infra", "infra")
	bot := env.addBot("bot-ops", pod.ID, "ops")
	env.llm.err = fmt.Errorf("llm: upstream 400 Bad Request: invalid tool schema")

	ch, unsub := env.hub.Subscribe()
	defer unsub()

	if _, err := env.engine.SendUserMessage(ctx, bot.ID, "dev@localhost", "hi"); err != nil {
		t.Fatalf("SendUserMessage: %v", err)
	}

	waitFor(t, func() bool {
		return len(logs.List()) > 0
	}, "error log entry recorded")

	waitFor(t, func() bool {
		msgs, _ := env.store.ListMessages(ctx, bot.ID, 0, 10)
		for _, m := range msgs {
			if m.EventType == model.EventErrorNotice {
				return true
			}
		}
		return false
	}, "error_notice appended to bot timeline")

	entries := logs.List()
	if entries[0].Source != "llm" || !strings.Contains(entries[0].Details, "400 Bad Request") {
		t.Fatalf("unexpected log entry: %+v", entries[0])
	}

	events := drainEvents(t, ch)
	if !containsEventType(events, "log_entry") {
		t.Fatalf("expected live SSE log_entry broadcast")
	}
}

func TestCompactBotRestoresStateOnSuccessNoOpAndError(t *testing.T) {
	env, ctx := newTestEnv(t)
	logs := NewLogBuffer(50, env.hub)
	env.engine.deps.Logs = logs

	pod := env.addPod("pod-infra", "infra")
	bot := env.addBot("bot-ops", pod.ID, "ops")

	ch, unsub := env.hub.Subscribe()
	defer unsub()

	// 1. Successful manual compaction sets checkpoint, broadcasts a transient
	// bot_state: compacting, and returns to sleeping.
	cp, err := env.engine.CompactBot(ctx, bot.ID)
	if err != nil || cp == nil {
		t.Fatalf("CompactBot: cp=%+v err=%v", cp, err)
	}
	if got, _ := env.store.GetBot(ctx, bot.ID); got.State != model.BotStateSleeping {
		t.Fatalf("expected bot state sleeping after CompactBot, got %q", got.State)
	}
	assertBotStateSequence(t, drainEvents(t, ch), model.BotStateCompacting, model.BotStateSleeping)

	// 2. No-op manual compaction (nothing new to compact) still restores sleeping.
	env.compactor.compactNowNil = true
	cp, err = env.engine.CompactBot(ctx, bot.ID)
	if err != nil || cp != nil {
		t.Fatalf("expected (nil, nil) on empty CompactNow, got cp=%+v err=%v", cp, err)
	}
	if got, _ := env.store.GetBot(ctx, bot.ID); got.State != model.BotStateSleeping {
		t.Fatalf("expected bot state sleeping after no-op CompactBot, got %q", got.State)
	}

	// 3. Failed manual compaction logs error and still restores sleeping.
	env.compactor.compactNowNil = false
	env.compactor.compactNowErr = fmt.Errorf("upstream timeout")
	if _, err := env.engine.CompactBot(ctx, bot.ID); err == nil {
		t.Fatal("expected error from CompactBot")
	}
	if got, _ := env.store.GetBot(ctx, bot.ID); got.State != model.BotStateSleeping {
		t.Fatalf("expected bot state sleeping after failed CompactBot, got %q", got.State)
	}
	if len(logs.List()) == 0 || logs.List()[0].Source != "compaction" {
		t.Fatalf("expected compaction error in log buffer, got %+v", logs.List())
	}
}

// ---------------------------------------------------------------------------
// ask_questions tool & interview suspension.
// ---------------------------------------------------------------------------

func TestToolAskQuestionsSingle(t *testing.T) {
	env, _ := newTestEnv(t)
	pod := env.addPod("pod-infra", "infra")
	bot := env.addBot("bot-ops", pod.ID, "ops")

	tc := &toolCtx{engine: env.engine, ctx: context.Background(), pod: pod, bot: bot, chainID: "c", hop: 0}
	result, err := env.engine.dispatchTool(tc, "ask_questions", map[string]any{
		"title":    "Database",
		"question": "Which DB?",
		"options":  "(Recommended) SQLite\nPostgreSQL",
	})
	if err != nil {
		t.Fatalf("dispatchTool: %v", err)
	}
	if tc.interviewOut == nil {
		t.Fatal("expected interviewOut to be set")
	}
	var p model.InterviewPrompt
	if err := json.Unmarshal([]byte(result), &p); err != nil {
		t.Fatalf("result is not InterviewPrompt JSON: %v", err)
	}
	if !strings.HasPrefix(p.ID, "iv-") || p.Title != "Database" || len(p.Questions) != 1 {
		t.Fatalf("unexpected prompt: %+v", p)
	}
	q := p.Questions[0]
	if q.ID != "q1" || q.Question != "Which DB?" {
		t.Errorf("unexpected question: %+v", q)
	}
	if len(q.Options) != 2 || q.Options[0] != "(Recommended) SQLite" || q.Options[1] != "PostgreSQL" {
		t.Errorf("unexpected options: %v", q.Options)
	}
	if !q.AllowOther {
		t.Errorf("allow_other should default to true")
	}
}

func TestToolAskQuestionsJSONArrayAndAliases(t *testing.T) {
	env, _ := newTestEnv(t)
	pod := env.addPod("pod-infra", "infra")
	bot := env.addBot("bot-ops", pod.ID, "ops")

	raw := "```json\n[{\"header\":\"Database\",\"question\":\"Which DB?\",\"options\":[\"(Recommended) SQLite\",\"Postgres\"],\"multi_select\":false},{\"question\":\"Notes?\",\"options\":\"alpha|beta\"}]\n```"
	for _, alias := range []string{"ask_questions", "ask_question", "interview"} {
		tc := &toolCtx{engine: env.engine, ctx: context.Background(), pod: pod, bot: bot, chainID: "c", hop: 0}
		result, err := env.engine.dispatchTool(tc, alias, map[string]any{"questions_json": raw})
		if err != nil {
			t.Fatalf("dispatchTool(%q): %v", alias, err)
		}
		if tc.interviewOut == nil {
			t.Fatalf("alias %q: expected interviewOut", alias)
		}
		var p model.InterviewPrompt
		if err := json.Unmarshal([]byte(result), &p); err != nil {
			t.Fatalf("alias %q: bad JSON: %v", alias, err)
		}
		if len(p.Questions) != 2 {
			t.Fatalf("alias %q: expected 2 questions, got %+v", alias, p.Questions)
		}
		if p.Questions[0].ID != "q1" || p.Questions[1].ID != "q2" {
			t.Errorf("alias %q: question ids not assigned: %+v", alias, p.Questions)
		}
		if len(p.Questions[0].Options) != 2 || p.Questions[0].Options[1] != "Postgres" {
			t.Errorf("alias %q: array options not parsed: %v", alias, p.Questions[0].Options)
		}
		if len(p.Questions[1].Options) != 2 || p.Questions[1].Options[1] != "beta" {
			t.Errorf("alias %q: pipe options not parsed: %v", alias, p.Questions[1].Options)
		}
		if !p.Questions[0].AllowOther || !p.Questions[1].AllowOther {
			t.Errorf("alias %q: allow_other must default true when omitted", alias)
		}
	}
}

func TestToolAskQuestionsEmpty(t *testing.T) {
	env, _ := newTestEnv(t)
	pod := env.addPod("pod-infra", "infra")
	bot := env.addBot("bot-ops", pod.ID, "ops")

	tc := &toolCtx{engine: env.engine, ctx: context.Background(), pod: pod, bot: bot, chainID: "c", hop: 0}
	if _, err := env.engine.dispatchTool(tc, "ask_questions", map[string]any{}); err == nil {
		t.Fatal("expected error when no question is provided")
	}
}

func TestAskQuestionsSuspendsTurn(t *testing.T) {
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
		b, _ := env.store.GetBot(ctx, bot.ID)
		return b.State == model.BotStateWaitingInput
	}, "bot to reach waiting_input")

	if env.llm.requestCount() != 1 {
		t.Fatalf("expected exactly 1 LLM call (suspended), got %d", env.llm.requestCount())
	}

	msgs, _ := env.store.ListMessages(ctx, bot.ID, 0, 0)
	var found bool
	for _, m := range msgs {
		if m.EventType == model.EventInterviewPrompt {
			found = true
			var p model.InterviewPrompt
			if err := json.Unmarshal([]byte(m.Content), &p); err != nil {
				t.Fatalf("interview prompt content not JSON: %v", err)
			}
			if !strings.HasPrefix(p.ID, "iv-") || len(p.Questions) != 1 || p.Questions[0].ID != "q1" {
				t.Errorf("unexpected interview prompt: %+v", p)
			}
		}
	}
	if !found {
		t.Fatal("no interview_prompt message recorded")
	}
}

func TestSubmitInterviewReplyDeliversResponse(t *testing.T) {
	env, ctx := newTestEnv(t)
	pod := env.addPod("pod-webapp", "webapp")
	bot := env.addBot("bot-coder", pod.ID, "coder")

	env.llm.byModel[bot.Model] = []model.ChatResponse{{Content: "thanks for the answers"}}

	msg, err := env.engine.SubmitInterviewReply(ctx, bot.ID, "ryan", model.InterviewReplyRequest{
		InterviewID: "iv-12345678",
		Title:       "DB Choice",
		Answers: []model.InterviewAnswer{
			{QuestionID: "q1", Header: "Database", Question: "Which DB?", Selected: []string{"SQLite"}, Other: ""},
			{QuestionID: "q2", Question: "Notes?", Other: "use WAL mode"},
		},
		Notes: "ship it",
	})
	if err != nil {
		t.Fatalf("SubmitInterviewReply: %v", err)
	}
	if msg.EventType != model.EventInterviewResponse {
		t.Fatalf("expected interview_response message, got %+v", msg)
	}
	if !strings.Contains(msg.Content, `type="interview_response"`) || !strings.Contains(msg.Content, `interview_id="iv-12345678"`) {
		t.Errorf("envelope missing interview_id: %q", msg.Content)
	}
	if !strings.Contains(msg.Content, "### Interview Answers: DB Choice") {
		t.Errorf("markdown heading missing: %q", msg.Content)
	}
	if !strings.Contains(msg.Content, "**[Database] Which DB?**: SQLite") {
		t.Errorf("answer bullet missing: %q", msg.Content)
	}
	if !strings.Contains(msg.Content, "**Notes?**: use WAL mode") {
		t.Errorf("other-answer bullet missing: %q", msg.Content)
	}
	if !strings.Contains(msg.Content, "**Additional Notes:** ship it") {
		t.Errorf("notes missing: %q", msg.Content)
	}

	waitFor(t, func() bool { return env.llm.requestCount() == 1 }, "interview response turn")
}

func TestSubmitInterviewReplySkippedMarkdown(t *testing.T) {
	got := formatInterviewReplyMarkdown(model.InterviewReplyRequest{Skipped: true, Title: "Setup"})
	if !strings.Contains(got, "### Interview Answers: Setup") || !strings.Contains(got, "_User skipped the interview._") {
		t.Fatalf("unexpected skipped markdown: %q", got)
	}
}

func TestPodMediaVisionEnrichmentAndLazySandboxSync(t *testing.T) {
	env, ctx := newTestEnv(t)
	dataDir := t.TempDir()
	env.engine.deps.Cfg.DataDir = dataDir

	pod := env.addPod("pod-draw", "draw")
	bot := env.addBot("bot-vision", pod.ID, "vision")

	mediaDir := filepath.Join(dataDir, "media", pod.ID)
	if err := os.MkdirAll(mediaDir, 0o755); err != nil {
		t.Fatal(err)
	}
	pngBytes := []byte("\x89PNG\r\n\x1a\nSTAR")
	filename := "e388b3bf-sketch.png"
	if err := os.WriteFile(filepath.Join(mediaDir, filename), pngBytes, 0o644); err != nil {
		t.Fatal(err)
	}

	// Start with a reaped sandbox (active=false); RunBash boots it so lazy sync writes /workspace/uploads/.
	env.sandbox.active = false
	env.sandbox.bashResult = model.BashResult{ExitCode: 0, Output: "ok"}

	env.llm.byModel[bot.Model] = []model.ChatResponse{
		{
			ToolCalls: []model.ToolCall{{
				ID:       "call_ls",
				Type:     "function",
				Function: model.ToolCallFunction{Name: "bash", Arguments: `{"command":"ls -l /workspace/uploads"}`},
			}},
		},
		{Content: "It is a five-pointed star."},
	}

	userText := fmt.Sprintf("what shape is this?\n\n![sketch](/api/pods/%s/media/%s)", pod.ID, filename)
	if _, err := env.engine.SendUserMessage(ctx, bot.ID, "ryan", userText); err != nil {
		t.Fatalf("SendUserMessage: %v", err)
	}

	waitFor(t, func() bool { return env.llm.requestCount() == 2 }, "vision + bash turn")

	// 1. First LLM request must include multimodal ImageURLs data:image/png;base64,...
	env.llm.mu.Lock()
	firstReq := env.llm.requests[0]
	env.llm.mu.Unlock()
	lastMsg := firstReq.Messages[len(firstReq.Messages)-1]
	if len(lastMsg.ImageURLs) != 1 || !strings.HasPrefix(lastMsg.ImageURLs[0], "data:image/png;base64,") {
		t.Fatalf("expected multimodal ImageURLs on user message, got %+v", lastMsg.ImageURLs)
	}

	// 2. When bash ran, lazy media sync booted the reaped sandbox and wrote /workspace/uploads/<filename>.
	env.sandbox.mu.Lock()
	synced := env.sandbox.writtenFiles["/workspace/uploads/"+filename]
	env.sandbox.mu.Unlock()
	if synced != string(pngBytes) {
		t.Fatalf("expected /workspace/uploads/%s to be synced into sandbox, got %q", filename, synced)
	}

	// 3. The old "[Attached image synced in sandbox at ...]" hint must NOT be
	// appended to the user message content anymore.
	if strings.Contains(lastMsg.Content, "Attached image synced in sandbox") {
		t.Fatalf("stale sandbox-sync hint present: %q", lastMsg.Content)
	}
}

func TestVisionModelFor(t *testing.T) {
	env, _ := newTestEnv(t)
	env.engine.deps.Cfg.LLMVisionModel = "cfg-vision"
	env.engine.deps.Cfg.LLMDefaultModel = "cfg-text"

	cases := []struct {
		bot  model.Bot
		want string
	}{
		{model.Bot{VisionModel: "bot-vision", Model: "bot-text"}, "bot-vision"},
		{model.Bot{Model: "bot-text"}, "cfg-vision"},
		{model.Bot{Model: ""}, "cfg-vision"},
	}
	for i, tc := range cases {
		if got := env.engine.visionModelFor(tc.bot); got != tc.want {
			t.Errorf("case %d: visionModelFor = %q, want %q", i, got, tc.want)
		}
	}
	// With no per-bot or daemon vision model, fall back to the text model.
	env.engine.deps.Cfg.LLMVisionModel = ""
	if got := env.engine.visionModelFor(model.Bot{Model: "bot-text"}); got != "bot-text" {
		t.Errorf("fallback = %q, want bot-text", got)
	}
}

func TestVisionFallbackNotice(t *testing.T) {
	env, ctx := newTestEnv(t)
	logs := NewLogBuffer(50, env.hub)
	env.engine.deps.Logs = logs
	pod := env.addPod("pod-infra", "infra")
	bot := env.addBot("bot-ops", pod.ID, "ops")

	env.llm.byModel[bot.Model] = []model.ChatResponse{
		{Content: "I described the image", VisionFallbackError: "llm: upstream 400 Bad Request: image input is not supported - server started without --mmproj"},
	}

	if _, err := env.engine.SendUserMessage(ctx, bot.ID, "ryan", "describe this"); err != nil {
		t.Fatalf("SendUserMessage: %v", err)
	}
	waitFor(t, func() bool {
		if env.llm.requestCount() < 1 || len(logs.List()) == 0 {
			return false
		}
		msgs, _ := env.store.ListMessages(ctx, bot.ID, 0, 0)
		for _, m := range msgs {
			if m.EventType == model.EventErrorNotice && strings.Contains(m.Content, "mmproj") && m.Role == "system" {
				return true
			}
		}
		return false
	}, "vision fallback log + error_notice")

	entries := logs.List()
	if len(entries) == 0 || entries[0].Source != "llm-vision" || entries[0].Level != "warn" {
		t.Fatalf("unexpected log entries: %+v", entries)
	}
	if !strings.Contains(entries[0].Details, "mmproj") {
		t.Fatalf("log details missing upstream snippet: %+v", entries[0])
	}
}

// ---------------------------------------------------------------------------
// write_file append + self-healing truncation recovery.
// ---------------------------------------------------------------------------

func TestWriteFileAppend(t *testing.T) {
	env, _ := newTestEnv(t)
	pod := env.addPod("pod-infra", "infra")
	bot := env.addBot("bot-ops", pod.ID, "ops")
	ctx := context.Background()
	tc := &toolCtx{engine: env.engine, ctx: ctx, pod: pod, bot: bot, chainID: "c", hop: 0}

	if _, err := env.engine.dispatchTool(tc, "write_file", map[string]any{"path": "/workspace/doc.md", "content": "first\n"}); err != nil {
		t.Fatalf("write: %v", err)
	}
	if _, err := env.engine.dispatchTool(tc, "write_file", map[string]any{"path": "/workspace/doc.md", "content": "second\n", "append": true}); err != nil {
		t.Fatalf("append: %v", err)
	}

	env.sandbox.mu.Lock()
	got := env.sandbox.writtenFiles["/workspace/doc.md"]
	env.sandbox.mu.Unlock()
	if got != "first\nsecond\n" {
		t.Fatalf("appended content = %q", got)
	}

	// append=true on a non-existent file creates it cleanly.
	if _, err := env.engine.dispatchTool(tc, "write_file", map[string]any{"path": "/workspace/new.md", "content": "fresh", "append": true}); err != nil {
		t.Fatalf("append on missing file: %v", err)
	}
	env.sandbox.mu.Lock()
	got2 := env.sandbox.writtenFiles["/workspace/new.md"]
	env.sandbox.mu.Unlock()
	if got2 != "fresh" {
		t.Fatalf("append-created content = %q", got2)
	}
}

func TestTruncatedToolCallErrorRecovery(t *testing.T) {
	env, ctx := newTestEnv(t)
	logs := NewLogBuffer(50, env.hub)
	env.engine.deps.Logs = logs

	pod := env.addPod("pod-infra", "infra")
	bot := env.addBot("bot-ops", pod.ID, "ops")

	env.llm.errs = []error{
		fmt.Errorf("llm: upstream 500 Internal Server Error (server_error): Failed to parse tool call arguments as JSON: [json.exception.parse_error.101] ... missing closing quote"),
	}
	env.llm.byModel[bot.Model] = []model.ChatResponse{
		{ToolCalls: []model.ToolCall{toolCall("write_file", `{"path":"/workspace/dossier.md","content":"# Section 1\n...","append":false}`)}},
		{Content: "dossier written in chunks"},
	}

	if _, err := env.engine.SendUserMessage(ctx, bot.ID, "ryan", "write a big dossier"); err != nil {
		t.Fatalf("SendUserMessage: %v", err)
	}

	waitFor(t, func() bool { return env.llm.requestCount() == 3 }, "three LLM calls (fail + retry + final)")

	reqs := env.llm.requestsFor(bot.Model)
	if len(reqs) != 3 {
		t.Fatalf("expected 3 requests, got %d", len(reqs))
	}
	if reqs[0].MaxTokens != 8192 || reqs[1].MaxTokens != 16384 {
		t.Errorf("max_tokens = (%d, %d), want (8192, 16384)", reqs[0].MaxTokens, reqs[1].MaxTokens)
	}

	// The retried turn chunked the write and the chunk landed in the sandbox.
	env.sandbox.mu.Lock()
	written := env.sandbox.writtenFiles["/workspace/dossier.md"]
	env.sandbox.mu.Unlock()
	if written != "# Section 1\n..." {
		t.Errorf("unexpected written file content: %q", written)
	}

	msgs, _ := env.store.ListMessages(ctx, bot.ID, 0, 0)
	for _, m := range msgs {
		if m.EventType == model.EventErrorNotice {
			t.Fatalf("unexpected error notice posted to chat: %q", m.Content)
		}
	}
	var final *model.Message
	for i := range msgs {
		if msgs[i].EventType == model.EventAssistant && msgs[i].Content == "dossier written in chunks" {
			final = &msgs[i]
		}
	}
	if final == nil {
		t.Fatal("final reply was not delivered")
	}

	if len(logs.List()) == 0 || logs.List()[0].Source != "llm" || logs.List()[0].Level != "warn" {
		t.Fatalf("expected warn log entry, got %+v", logs.List())
	}
}

func TestTruncatedLengthStopRecovery(t *testing.T) {
	env, ctx := newTestEnv(t)
	logs := NewLogBuffer(50, env.hub)
	env.engine.deps.Logs = logs

	pod := env.addPod("pod-infra", "infra")
	bot := env.addBot("bot-ops", pod.ID, "ops")

	env.llm.byModel[bot.Model] = []model.ChatResponse{
		{FinishReason: "length", ReasoningContent: "long thought that burns all tokens"},
		{Content: "final answer"},
	}

	if _, err := env.engine.SendUserMessage(ctx, bot.ID, "ryan", "solve this"); err != nil {
		t.Fatalf("SendUserMessage: %v", err)
	}

	waitFor(t, func() bool { return env.llm.requestCount() == 2 }, "two LLM calls")

	reqs := env.llm.requestsFor(bot.Model)
	if len(reqs) != 2 {
		t.Fatalf("expected 2 requests, got %d", len(reqs))
	}
	if reqs[0].MaxTokens != 8192 || reqs[1].MaxTokens != 16384 {
		t.Errorf("max_tokens = (%d, %d), want (8192, 16384)", reqs[0].MaxTokens, reqs[1].MaxTokens)
	}

	msgs, _ := env.store.ListMessages(ctx, bot.ID, 0, 0)
	for _, m := range msgs {
		if m.EventType == model.EventErrorNotice {
			t.Fatalf("unexpected error notice posted to chat: %q", m.Content)
		}
		if m.EventType == model.EventAssistant && strings.Contains(m.ReasoningContent, "long thought") {
			t.Fatalf("truncated assistant message was persisted: %+v", m)
		}
	}
	var final *model.Message
	for i := range msgs {
		if msgs[i].EventType == model.EventAssistant && msgs[i].Content == "final answer" {
			final = &msgs[i]
		}
	}
	if final == nil {
		t.Fatal("final answer was not delivered")
	}
}

func TestCoreOperatingInstructionsPreferMiseAndDockerCLI(t *testing.T) {
	if !strings.Contains(coreOperatingInstructions, "mise use -g") {
		t.Error("coreOperatingInstructions must mention `mise use -g`")
	}
	if !strings.Contains(coreOperatingInstructions, "docker-cli") {
		t.Error("coreOperatingInstructions must mention `docker-cli`")
	}
}

func TestBuiltinSystemPromptPersistenceAndWebGLPreviewGuidance(t *testing.T) {
	env, ctx := newTestEnv(t)
	pod := env.addPod("pod-prompt-guidance", "guidance")
	bot := env.addBot("bot-prompt-guidance", pod.ID, "builder")

	prompt, err := env.engine.BuiltinSystemPrompt(ctx, pod, bot)
	if err != nil {
		t.Fatalf("BuiltinSystemPrompt: %v", err)
	}
	prefix, err := env.engine.buildSystemPrefix(ctx, pod, bot)
	if err != nil {
		t.Fatalf("buildSystemPrefix: %v", err)
	}

	requiredSnippets := []string{
		"Only /workspace (and mise-managed tools under /workspace/home) persists across Pod restarts or resets",
		"/tmp is ephemeral",
		"reusable scripts and verification harnesses in /workspace, not /tmp",
		"WebGL/WebGL2",
		"show_preview",
		"screenshot=true",
		"SwiftShader software WebGL",
		"/tmp/ratchet-cdp.json",
		"chrome --headless --screenshot",
		"EventSource/WebSocket",
	}
	for _, want := range requiredSnippets {
		if !strings.Contains(coreOperatingInstructions, want) {
			t.Errorf("coreOperatingInstructions missing %q", want)
		}
		if !strings.Contains(prompt, want) {
			t.Errorf("BuiltinSystemPrompt missing %q", want)
		}
		if !strings.Contains(prefix, want) {
			t.Errorf("buildSystemPrefix missing %q", want)
		}
	}
}

func TestToolShowFile(t *testing.T) {
	env, _ := newTestEnv(t)
	pod := env.addPod("pod-show", "show")
	bot := model.Bot{ID: "bot-show", PodID: pod.ID, Name: "show", DisplayName: "Show", Model: "m", DefaultCwd: "/workspace/src"}
	if _, err := env.store.CreateBot(context.Background(), bot); err != nil {
		t.Fatalf("CreateBot: %v", err)
	}
	ctx := context.Background()
	tc := &toolCtx{engine: env.engine, ctx: ctx, pod: pod, bot: bot, chainID: "c", hop: 0}

	env.sandbox.mu.Lock()
	env.sandbox.writtenFiles["/workspace/src/main.go"] = "package main\n"
	env.sandbox.writtenFiles["/workspace/docs/guide.md"] = "# Guide\n\n## Getting Started\nHello\n"
	env.sandbox.mu.Unlock()

	ch, unsub := env.hub.Subscribe()
	defer unsub()

	// Nonexistent file -> tool error and no show_file SSE event.
	if _, err := env.engine.dispatchTool(tc, "show_file", map[string]any{"path": "/workspace/src/missing.go"}); err == nil {
		t.Fatal("expected error for missing file")
	}
	if containsEventType(drainEvents(t, ch), "show_file") {
		t.Fatal("no show_file event expected for missing file")
	}

	findShowFile := func(events []model.SSEEvent) *model.ShowFilePayload {
		for i := range events {
			if events[i].Type == "show_file" {
				if p, ok := events[i].Payload.(model.ShowFilePayload); ok {
					return &p
				}
			}
		}
		return nil
	}

	// Existing file resolved relative to the bot's DefaultCwd, with `line`.
	res, err := env.engine.dispatchTool(tc, "show_file", map[string]any{"path": "main.go", "line": 42})
	if err != nil {
		t.Fatalf("show_file: %v", err)
	}
	if !strings.Contains(res, "/workspace/src/main.go") || !strings.Contains(res, "line 42") {
		t.Fatalf("unexpected confirmation message for line: %q", res)
	}
	if p := findShowFile(drainEvents(t, ch)); p == nil {
		t.Fatal("expected show_file SSE event")
	} else if p.PodID != pod.ID || p.BotID != bot.ID || p.Path != "/workspace/src/main.go" || p.Line != 42 || p.StartLine != 42 || p.EndLine != 42 || p.Anchor != "" {
		t.Fatalf("unexpected show_file payload: %+v", p)
	}

	// `line: 0` is ignored cleanly (treated as no line target).
	res, err = env.engine.dispatchTool(tc, "show_file", map[string]any{"path": "main.go", "line": 0})
	if err != nil {
		t.Fatalf("show_file line=0: %v", err)
	}
	if strings.Contains(res, "line ") {
		t.Fatalf("expected no line target in confirmation for line=0, got %q", res)
	}
	if p := findShowFile(drainEvents(t, ch)); p == nil {
		t.Fatal("expected show_file SSE event for line=0")
	} else if p.Line != 0 || p.StartLine != 0 || p.EndLine != 0 {
		t.Fatalf("unexpected line=0 payload: %+v", p)
	}

	// Markdown `anchor` without leading `#`.
	res, err = env.engine.dispatchTool(tc, "show_file", map[string]any{"path": "/workspace/docs/guide.md", "anchor": "getting-started"})
	if err != nil {
		t.Fatalf("show_file anchor: %v", err)
	}
	if !strings.Contains(res, "/workspace/docs/guide.md") || !strings.Contains(res, "#getting-started") {
		t.Fatalf("unexpected confirmation message for anchor: %q", res)
	}
	if p := findShowFile(drainEvents(t, ch)); p == nil {
		t.Fatal("expected show_file SSE event for anchor")
	} else if p.Path != "/workspace/docs/guide.md" || p.Anchor != "getting-started" || p.Line != 0 || p.StartLine != 0 {
		t.Fatalf("unexpected anchor payload: %+v", p)
	}

	// Markdown `anchor` WITH leading `#` (stripped in payload).
	res, err = env.engine.dispatchTool(tc, "show_file", map[string]any{"path": "/workspace/docs/guide.md", "anchor": "#Getting Started"})
	if err != nil {
		t.Fatalf("show_file #anchor: %v", err)
	}
	if !strings.Contains(res, "#Getting Started") {
		t.Fatalf("unexpected confirmation message for #anchor: %q", res)
	}
	if p := findShowFile(drainEvents(t, ch)); p == nil {
		t.Fatal("expected show_file SSE event for #anchor")
	} else if p.Anchor != "Getting Started" {
		t.Fatalf("expected leading '#' stripped from anchor, got %+v", p)
	}

	// Both `anchor` and `line` provided together.
	res, err = env.engine.dispatchTool(tc, "show_file", map[string]any{"path": "/workspace/docs/guide.md", "anchor": "#getting-started", "line": float64(3)})
	if err != nil {
		t.Fatalf("show_file anchor+line: %v", err)
	}
	if !strings.Contains(res, "#getting-started") || !strings.Contains(res, "line 3") {
		t.Fatalf("expected confirmation to mention both anchor and line, got %q", res)
	}
	if p := findShowFile(drainEvents(t, ch)); p == nil {
		t.Fatal("expected show_file SSE event for anchor+line")
	} else if p.Anchor != "getting-started" || p.Line != 3 || p.StartLine != 3 || p.EndLine != 3 {
		t.Fatalf("unexpected anchor+line payload: %+v", p)
	}

	// Invalid `line` values (negative, fractional, non-numeric) are rejected cleanly with no SSE event.
	for _, badLine := range []any{-1, float64(-5), 2.5, "not-a-line", true} {
		if _, err := env.engine.dispatchTool(tc, "show_file", map[string]any{"path": "main.go", "line": badLine}); err == nil {
			t.Fatalf("expected error for invalid line=%v (%T)", badLine, badLine)
		}
		if containsEventType(drainEvents(t, ch), "show_file") {
			t.Fatalf("no show_file SSE event expected for invalid line=%v", badLine)
		}
	}

	// Absolute path with start_line/end_line.
	if _, err := env.engine.dispatchTool(tc, "show_file", map[string]any{"path": "/workspace/src/main.go", "start_line": 10, "end_line": 20}); err != nil {
		t.Fatalf("show_file: %v", err)
	}
	if p := findShowFile(drainEvents(t, ch)); p == nil {
		t.Fatal("expected show_file SSE event for range")
	} else if p.StartLine != 10 || p.EndLine != 20 || p.Path != "/workspace/src/main.go" {
		t.Fatalf("unexpected range payload: %+v", p)
	}

	// `#fragment` embedded directly in `path` falls back to splitting path + anchor/line.
	res, err = env.engine.dispatchTool(tc, "show_file", map[string]any{"path": "/workspace/docs/guide.md#getting-started"})
	if err != nil {
		t.Fatalf("show_file path#section: %v", err)
	}
	if !strings.Contains(res, "/workspace/docs/guide.md") || !strings.Contains(res, "#getting-started") {
		t.Fatalf("unexpected confirmation for path#section: %q", res)
	}
	if p := findShowFile(drainEvents(t, ch)); p == nil {
		t.Fatal("expected show_file SSE event for path#section")
	} else if p.Path != "/workspace/docs/guide.md" || p.Anchor != "getting-started" || p.Line != 0 || p.StartLine != 0 {
		t.Fatalf("unexpected path#section payload: %+v", p)
	}

	res, err = env.engine.dispatchTool(tc, "show_file", map[string]any{"path": "main.go#L42"})
	if err != nil {
		t.Fatalf("show_file path#L42: %v", err)
	}
	if p := findShowFile(drainEvents(t, ch)); p == nil {
		t.Fatal("expected show_file SSE event for path#L42")
	} else if p.Path != "/workspace/src/main.go" || p.Line != 42 || p.StartLine != 42 || p.EndLine != 42 || p.Anchor != "" {
		t.Fatalf("unexpected path#L42 payload: %+v", p)
	}

	// Literal filename containing `#` wins when the literal file exists on disk.
	env.sandbox.mu.Lock()
	env.sandbox.writtenFiles["/workspace/docs/issue#13.md"] = "# Issue 13\n"
	env.sandbox.mu.Unlock()
	if _, err := env.engine.dispatchTool(tc, "show_file", map[string]any{"path": "/workspace/docs/issue#13.md"}); err != nil {
		t.Fatalf("show_file literal # filename: %v", err)
	}
	if p := findShowFile(drainEvents(t, ch)); p == nil {
		t.Fatal("expected show_file SSE event for literal # filename")
	} else if p.Path != "/workspace/docs/issue#13.md" || p.Anchor != "" {
		t.Fatalf("expected literal # filename to stay intact without splitting anchor, got %+v", p)
	}

	// Directory targets (`is_dir == true`) zero out Anchor, Line, StartLine, EndLine.
	res, err = env.engine.dispatchTool(tc, "show_file", map[string]any{
		"path":       "/workspace/docs",
		"anchor":     "#getting-started",
		"line":       12,
		"start_line": 10,
		"end_line":   20,
	})
	if err != nil {
		t.Fatalf("show_file directory: %v", err)
	}
	if !strings.Contains(res, "Displayed directory /workspace/docs") {
		t.Fatalf("unexpected directory confirmation: %q", res)
	}
	if p := findShowFile(drainEvents(t, ch)); p == nil {
		t.Fatal("expected show_file SSE event for directory")
	} else if !p.IsDir || p.Path != "/workspace/docs" || p.Anchor != "" || p.Line != 0 || p.StartLine != 0 || p.EndLine != 0 {
		t.Fatalf("expected directory payload to zero out anchor/line targets, got %+v", p)
	}

	// `#fragment` split must still reject a pathPart that escapes `/workspace`.
	if _, err := env.engine.dispatchTool(tc, "show_file", map[string]any{"path": "/workspace/../outside#../../workspace/docs/missing.md"}); err == nil || !strings.Contains(err.Error(), "inside /workspace") {
		t.Fatalf("expected /workspace boundary error for crafted #fragment path, got %v", err)
	}
	if containsEventType(drainEvents(t, ch), "show_file") {
		t.Fatal("no show_file event expected for out-of-workspace #fragment path")
	}
}

func TestViewImageToolAndReadFileImageAutoRoute(t *testing.T) {
	// Minimal valid PNG signature (plus a few trailing bytes) so both the
	// extension check and http.DetectContentType recognize it.
	pngBytes := []byte{0x89, 'P', 'N', 'G', '\r', '\n', 0x1a, '\n', 0x00, 0x00, 0x00, 0x0D, 'I', 'H', 'D', 'R'}

	runImageTurn := func(t *testing.T, toolName, toolArgs string) {
		t.Helper()
		env, ctx := newTestEnv(t)
		pod := env.addPod("pod-img", "img")
		bot := model.Bot{ID: "bot-img", PodID: pod.ID, Name: "img", DisplayName: "Img", Model: "text-v1", VisionModel: "vision-v1", SystemPrompt: "You are img."}
		if _, err := env.store.CreateBot(context.Background(), bot); err != nil {
			t.Fatalf("CreateBot: %v", err)
		}

		env.sandbox.mu.Lock()
		env.sandbox.writtenFiles["/workspace/diagrams/arch.png"] = string(pngBytes)
		env.sandbox.mu.Unlock()

		env.llm.byModel["text-v1"] = []model.ChatResponse{
			{ToolCalls: []model.ToolCall{toolCall(toolName, toolArgs)}},
		}
		env.llm.byModel["vision-v1"] = []model.ChatResponse{
			{Content: "The image shows a diagram."},
		}

		if _, err := env.engine.SendUserMessage(ctx, bot.ID, "ryan", "What is in /workspace/diagrams/arch.png?"); err != nil {
			t.Fatalf("SendUserMessage: %v", err)
		}
		waitFor(t, func() bool { return env.llm.requestCount() == 2 }, "two LLM steps")

		reqs := env.llm.requestsFor("vision-v1")
		if len(reqs) != 1 {
			t.Fatalf("expected 1 vision-model request, got %d", len(reqs))
		}
		if reqs[0].Model != "vision-v1" {
			t.Fatalf("second request model = %q, want vision-v1", reqs[0].Model)
		}

		var foundBridge, foundImage bool
		for _, m := range reqs[0].Messages {
			if m.Role == "assistant" && m.Content == "Loaded image from workspace for visual inspection." {
				foundBridge = true
			}
			if m.Role == "user" && strings.HasPrefix(m.Content, "[Workspace image(s) loaded via view_image:") {
				if len(m.ImageURLs) == 1 && strings.HasPrefix(m.ImageURLs[0], "data:image/png;base64,") {
					foundImage = true
				}
			}
		}
		if !foundBridge {
			t.Error("missing assistant bridge message")
		}
		if !foundImage {
			t.Error("missing multimodal user message with image data URL")
		}

		// Persisted SQLite messages: only the user prompt, assistant tool call,
		// compact tool_result, and final assistant reply — no base64 leak and no
		// synthetic persisted user messages.
		msgs, _ := env.store.ListMessages(ctx, bot.ID, 0, 0)
		var roles []string
		for _, m := range msgs {
			roles = append(roles, m.Role)
			if strings.Contains(m.Content, "base64,") {
				t.Fatalf("persisted message seq=%d role=%q leaked base64: %q", m.Seq, m.Role, m.Content)
			}
			if strings.Contains(m.Content, "[Workspace image(s) loaded via view_image") {
				t.Fatalf("synthetic user message persisted to SQLite: %q", m.Content)
			}
		}
		wantRoles := "user,assistant,tool,assistant"
		if strings.Join(roles, ",") != wantRoles {
			t.Fatalf("persisted roles = %q, want %q", strings.Join(roles, ","), wantRoles)
		}
	}

	t.Run("view_image_tool", func(t *testing.T) {
		runImageTurn(t, "view_image", `{"path":"/workspace/diagrams/arch.png"}`)
	})
	t.Run("read_file_auto_route", func(t *testing.T) {
		runImageTurn(t, "read_file", `{"path":"/workspace/diagrams/arch.png"}`)
	})

	t.Run("non_image_rejection", func(t *testing.T) {
		env, _ := newTestEnv(t)
		pod := env.addPod("pod-img", "img")
		bot := model.Bot{ID: "bot-img2", PodID: pod.ID, Name: "img2", DisplayName: "Img2", Model: "m", DefaultCwd: "/workspace"}
		if _, err := env.store.CreateBot(context.Background(), bot); err != nil {
			t.Fatalf("CreateBot: %v", err)
		}
		env.sandbox.mu.Lock()
		env.sandbox.writtenFiles["/workspace/notes.txt"] = "hello world"
		env.sandbox.mu.Unlock()
		tc := &toolCtx{engine: env.engine, ctx: context.Background(), pod: pod, bot: bot, chainID: "c", hop: 0}
		_, err := env.engine.dispatchTool(tc, "view_image", map[string]any{"path": "/workspace/notes.txt"})
		if err == nil {
			t.Fatal("expected error for non-image file")
		}
		if !strings.Contains(err.Error(), "not a supported raster image") {
			t.Fatalf("unexpected error: %v", err)
		}
	})
}

type fakeImageGen struct {
	lastReq model.ImageGenRequest
	result  model.ImageGenResult
	err     error
}

func (f *fakeImageGen) Generate(ctx context.Context, req model.ImageGenRequest) (model.ImageGenResult, error) {
	f.lastReq = req
	return f.result, f.err
}

func (f *fakeImageGen) ListModels(ctx context.Context, baseURL, apiKey string) ([]string, string, error) {
	return []string{"dall-e-3"}, "dall-e-3", f.err
}

func TestGenerateImageToolAndGoldeneyeAvatarApply(t *testing.T) {
	env, ctx := newTestEnv(t)

	pod := model.Pod{ID: "pod-1", Slug: "p1", DisplayName: "p1", CreatedBy: "user@example.com"}
	if _, err := env.store.CreatePod(ctx, pod); err != nil {
		t.Fatalf("CreatePod: %v", err)
	}
	bot := env.addBot("bot-1", "pod-1", "worker")

	fig := &fakeImageGen{result: model.ImageGenResult{Data: []byte("PNG-BYTES"), MIME: "image/png"}}
	env.engine.deps.ImageGen = fig
	if err := env.store.UpsertUserSettings(ctx, model.UserSettings{
		User:         "user@example.com",
		ImageBaseURL: "http://img:8080/v1",
		ImageAPIKey:  "sk-test",
		ImageModel:   "gpt-image-1",
	}); err != nil {
		t.Fatalf("UpsertUserSettings: %v", err)
	}

	sub, unsub := env.hub.Subscribe()
	defer unsub()

	tc := &toolCtx{engine: env.engine, ctx: ctx, pod: pod, bot: bot, chainID: "chain-1", hop: 0}
	args := map[string]any{
		"prompt":               "a green alien with antennae",
		"goldeneye_uv_texture": true,
		"apply_to_my_avatar":   true,
	}
	out, err := env.engine.toolGenerateImage(tc, args)
	if err != nil {
		t.Fatalf("toolGenerateImage: %v", err)
	}
	if !strings.Contains(out, "Goldeneye avatar texture") {
		t.Fatalf("unexpected output: %q", out)
	}

	// The generated bytes landed under /workspace.
	found := false
	for p := range env.sandbox.writtenFiles {
		if strings.HasPrefix(p, "/workspace/images/gen-") {
			found = true
		}
	}
	if !found {
		t.Fatalf("generated image not written: %+v", env.sandbox.writtenFiles)
	}

	// Prompt was wrapped with the UV atlas contract and size forced to 1024.
	if !strings.Contains(fig.lastReq.Prompt, "GOLDENEYE_UV_V1") {
		t.Fatalf("prompt not wrapped: %q", fig.lastReq.Prompt)
	}
	if fig.lastReq.Size != "1024x1024" {
		t.Fatalf("size = %q", fig.lastReq.Size)
	}

	// Bot switched to goldeneye and got a texture URL in avatar_config.
	got, err := env.store.GetBot(ctx, "bot-1")
	if err != nil {
		t.Fatalf("GetBot: %v", err)
	}
	if got.AvatarHead != model.AvatarHeadGoldeneye {
		t.Fatalf("avatar_head = %q", got.AvatarHead)
	}
	var cfg map[string]any
	if err := json.Unmarshal([]byte(got.AvatarConfig), &cfg); err != nil {
		t.Fatalf("avatar_config invalid JSON: %v (%q)", err, got.AvatarConfig)
	}
	if texture, _ := cfg["texture"].(string); !strings.Contains(texture, "/api/pods/") {
		t.Fatalf("texture = %v", cfg["texture"])
	}

	// A bot_updated SSE event was broadcast.
	sawBotUpdated := false
loop:
	for {
		select {
		case ev := <-sub:
			if ev.Type == "bot_updated" && ev.BotID == "bot-1" {
				sawBotUpdated = true
			}
		case <-time.After(20 * time.Millisecond):
			break loop
		}
	}
	if !sawBotUpdated {
		t.Fatalf("expected bot_updated SSE event")
	}

	// An unconfigured account errors cleanly.
	env2, ctx2 := newTestEnv(t)
	pod2 := model.Pod{ID: "pod-2", Slug: "p2", DisplayName: "p2", CreatedBy: "nobody@example.com"}
	if _, err := env2.store.CreatePod(ctx2, pod2); err != nil {
		t.Fatalf("CreatePod2: %v", err)
	}
	bot2 := env2.addBot("bot-2", "pod-2", "worker2")
	env2.engine.deps.ImageGen = &fakeImageGen{}
	tc2 := &toolCtx{engine: env2.engine, ctx: ctx2, pod: pod2, bot: bot2, chainID: "chain-2", hop: 0}
	if _, err := env2.engine.toolGenerateImage(tc2, map[string]any{"prompt": "x"}); err == nil || !strings.Contains(err.Error(), "not configured") {
		t.Fatalf("expected not-configured error, got %v", err)
	}
}

func TestGenerateImageToolGoldeneyeTorsoApply(t *testing.T) {
	env, ctx := newTestEnv(t)

	pod := model.Pod{ID: "pod-1", Slug: "p1", DisplayName: "p1", CreatedBy: "user@example.com"}
	if _, err := env.store.CreatePod(ctx, pod); err != nil {
		t.Fatalf("CreatePod: %v", err)
	}
	bot := env.addBot("bot-1", "pod-1", "worker")

	fig := &fakeImageGen{result: model.ImageGenResult{Data: []byte("PNG-BYTES"), MIME: "image/png"}}
	env.engine.deps.ImageGen = fig
	if err := env.store.UpsertUserSettings(ctx, model.UserSettings{
		User:         "user@example.com",
		ImageBaseURL: "http://img:8080/v1",
		ImageAPIKey:  "sk-test",
		ImageModel:   "gpt-image-1",
	}); err != nil {
		t.Fatalf("UpsertUserSettings: %v", err)
	}

	sub, unsub := env.hub.Subscribe()
	defer unsub()

	tc := &toolCtx{engine: env.engine, ctx: ctx, pod: pod, bot: bot, chainID: "chain-1", hop: 0}
	out, err := env.engine.toolGenerateImage(tc, map[string]any{
		"prompt":                     "a weathered black trenchcoat over a ribbed grey turtleneck",
		"goldeneye_torso_uv_texture": true,
		"apply_to_my_avatar":         true,
	})
	if err != nil {
		t.Fatalf("toolGenerateImage torso: %v", err)
	}
	if !strings.Contains(out, "Goldeneye avatar torso texture") {
		t.Fatalf("unexpected output: %q", out)
	}

	// Prompt wrapped with the torso atlas, high fidelity, 1024, default torso ref.
	if !strings.Contains(fig.lastReq.Prompt, "GOLDENEYE_TORSO_UV_V1") {
		t.Fatalf("prompt not wrapped: %q", fig.lastReq.Prompt)
	}
	if fig.lastReq.Size != "1024x1024" {
		t.Fatalf("size = %q", fig.lastReq.Size)
	}
	if fig.lastReq.InputFidelity != "high" {
		t.Fatalf("InputFidelity = %q", fig.lastReq.InputFidelity)
	}
	if len(fig.lastReq.ReferenceImage) == 0 {
		t.Fatalf("ReferenceImage empty; want default torso template")
	}
	if _, err := png.Decode(strings.NewReader(string(fig.lastReq.ReferenceImage))); err != nil {
		t.Fatalf("default torso ReferenceImage is not a valid PNG: %v", err)
	}

	// Bot switched to goldeneye with torsoTexture (and NOT face texture) set.
	got, err := env.store.GetBot(ctx, "bot-1")
	if err != nil {
		t.Fatalf("GetBot: %v", err)
	}
	if got.AvatarHead != model.AvatarHeadGoldeneye {
		t.Fatalf("avatar_head = %q", got.AvatarHead)
	}
	var cfg map[string]any
	if err := json.Unmarshal([]byte(got.AvatarConfig), &cfg); err != nil {
		t.Fatalf("avatar_config invalid: %v (%q)", err, got.AvatarConfig)
	}
	if torso, _ := cfg["torsoTexture"].(string); !strings.Contains(torso, "/api/pods/") {
		t.Fatalf("torsoTexture = %v", cfg["torsoTexture"])
	}
	if _, ok := cfg["texture"]; ok {
		t.Fatalf("face texture unexpectedly set: %v", cfg["texture"])
	}

	// A bot_updated SSE event was broadcast.
	sawBotUpdated := false
loop:
	for {
		select {
		case ev := <-sub:
			if ev.Type == "bot_updated" && ev.BotID == "bot-1" {
				sawBotUpdated = true
			}
		case <-time.After(20 * time.Millisecond):
			break loop
		}
	}
	if !sawBotUpdated {
		t.Fatalf("expected bot_updated SSE event")
	}

	// Mutually exclusive with the face UV texture flag.
	if _, err := env.engine.toolGenerateImage(tc, map[string]any{
		"prompt":                     "x",
		"goldeneye_uv_texture":       true,
		"goldeneye_torso_uv_texture": true,
	}); err == nil || !strings.Contains(err.Error(), "mutually exclusive") {
		t.Fatalf("expected mutually exclusive error, got %v", err)
	}
}

func TestConfigureAvatarTorsoFields(t *testing.T) {
	env, ctx := newTestEnv(t)
	pod := model.Pod{ID: "pod-1", Slug: "p1", DisplayName: "p1", CreatedBy: "user@example.com"}
	if _, err := env.store.CreatePod(ctx, pod); err != nil {
		t.Fatalf("CreatePod: %v", err)
	}
	bot := env.addBot("bot-1", "pod-1", "worker")
	tc := &toolCtx{engine: env.engine, ctx: ctx, pod: pod, bot: bot, chainID: "chain-1", hop: 0}

	if _, err := env.engine.toolConfigureAvatar(tc, map[string]any{
		"action":       "update",
		"avatar_head":  "goldeneye",
		"torso_preset": "denton",
		"torso_style":  "trenchcoat",
	}); err != nil {
		t.Fatalf("configure_avatar torso: %v", err)
	}

	got, err := env.store.GetBot(ctx, "bot-1")
	if err != nil {
		t.Fatalf("GetBot: %v", err)
	}
	if got.AvatarHead != model.AvatarHeadGoldeneye {
		t.Fatalf("avatar_head = %q, want goldeneye", got.AvatarHead)
	}
	var cfg map[string]any
	if err := json.Unmarshal([]byte(got.AvatarConfig), &cfg); err != nil {
		t.Fatalf("avatar_config invalid: %v", err)
	}
	if cfg["torsoPreset"] != "denton" || cfg["torsoStyle"] != "trenchcoat" {
		t.Fatalf("torso cfg = %v / %v", cfg["torsoPreset"], cfg["torsoStyle"])
	}

	// torso_style="auto" deletes torsoStyle while keeping torsoPreset.
	if _, err := env.engine.toolConfigureAvatar(tc, map[string]any{
		"action":      "update",
		"torso_style": "auto",
	}); err != nil {
		t.Fatalf("configure_avatar torso auto: %v", err)
	}
	got, err = env.store.GetBot(ctx, "bot-1")
	if err != nil {
		t.Fatalf("GetBot (auto): %v", err)
	}
	cfg = map[string]any{}
	if err := json.Unmarshal([]byte(got.AvatarConfig), &cfg); err != nil {
		t.Fatalf("avatar_config invalid (auto): %v", err)
	}
	if _, ok := cfg["torsoStyle"]; ok {
		t.Fatalf("torsoStyle not deleted on auto: %v", cfg["torsoStyle"])
	}
	if cfg["torsoPreset"] != "denton" {
		t.Fatalf("torsoPreset = %v", cfg["torsoPreset"])
	}

	// torso_texture_path clears torsoTexture when explicitly empty.
	if _, err := env.engine.toolConfigureAvatar(tc, map[string]any{
		"action":             "update",
		"torso_texture_path": "",
	}); err != nil {
		t.Fatalf("configure_avatar torso_texture_path clear: %v", err)
	}
	got, _ = env.store.GetBot(ctx, "bot-1")
	cfg = map[string]any{}
	_ = json.Unmarshal([]byte(got.AvatarConfig), &cfg)
	if _, ok := cfg["torsoTexture"]; ok {
		t.Fatalf("torsoTexture not cleared: %v", cfg["torsoTexture"])
	}
}

// ---------------------------------------------------------------------------
// Zero-Exposure Secret Input & Explicit-Dismissal Alerts
// ---------------------------------------------------------------------------

const testSecretValue = "dop_v1_SUPER_SECRET_TOKEN_999"

func appendSecretPrompt(t *testing.T, env *testEnv, bot model.Bot, p model.SecretPrompt) model.Message {
	t.Helper()
	b, err := json.Marshal(p)
	if err != nil {
		t.Fatalf("marshal secret prompt: %v", err)
	}
	msg, err := env.store.AppendMessage(context.Background(), model.Message{
		BotID:     bot.ID,
		PodID:     bot.PodID,
		Role:      "tool",
		EventType: model.EventSecretPrompt,
		Sender:    "ratchet",
		ChainID:   "chain-secret",
		HopCount:  0,
		Content:   string(b),
		CreatedAt: time.Now(),
	})
	if err != nil {
		t.Fatalf("append secret prompt: %v", err)
	}
	return msg
}

func TestSecretToolPreflightFailures(t *testing.T) {
	env, _ := newTestEnv(t)
	pod := env.addPod("pod-sec", "sec")
	bot := env.addBot("bot-sec", pod.ID, "sec")
	ctx := context.Background()

	fileFailures := []struct {
		name string
		args map[string]any
	}{
		{"outside_workspace", map[string]any{"name": "k", "description": "d", "path": "/etc/passwd"}},
		{"existing_directory", map[string]any{"name": "k", "description": "d", "path": "/workspace/secrets"}},
		{"existing_file_no_overwrite", map[string]any{"name": "k", "description": "d", "path": "/workspace/token.txt"}},
		{"unwritable_file", map[string]any{"name": "k", "description": "d", "path": "/workspace/ro.txt", "overwrite": true}},
	}
	env.sandbox.mu.Lock()
	env.sandbox.secretDirs["/workspace/secrets"] = true
	env.sandbox.writtenFiles["/workspace/token.txt"] = "existing"
	env.sandbox.writtenFiles["/workspace/ro.txt"] = "readonly"
	env.sandbox.secretUnwritable["/workspace/ro.txt"] = true
	env.sandbox.mu.Unlock()

	for _, tc := range fileFailures {
		tc2 := &toolCtx{engine: env.engine, ctx: ctx, pod: pod, bot: bot, chainID: "c", hop: 0}
		_, err := env.engine.toolRequestSecretFile(tc2, tc.args)
		if err == nil {
			t.Fatalf("request_secret_file %s: expected error", tc.name)
		}
		if tc2.secretOut != nil {
			t.Fatalf("request_secret_file %s: secretOut must be nil on preflight failure", tc.name)
		}
	}

	env.sandbox.mu.Lock()
	env.sandbox.writtenFiles["/workspace/.env"] = `{"json":true}`
	env.sandbox.mu.Unlock()
	envFailures := []struct {
		name    string
		args    map[string]any
		wantSub string
	}{
		{"invalid_var_name", map[string]any{"var_name": "123BAD", "description": "d", "path": "/workspace/.env"}, "invalid var_name"},
		{"non_env_filename", map[string]any{"var_name": "TOKEN", "description": "d", "path": "/workspace/config.json"}, ".env"},
		{"corrupt_dotenv", map[string]any{"var_name": "TOKEN", "description": "d", "path": "/workspace/.env"}, "line 1"},
		{"existing_var_no_overwrite", map[string]any{"var_name": "DIGITALOCEAN_ACCESS_TOKEN", "description": "d", "path": "/workspace/existing.env"}, "already defined"},
	}
	env.sandbox.mu.Lock()
	env.sandbox.writtenFiles["/workspace/existing.env"] = "DIGITALOCEAN_ACCESS_TOKEN=old\n"
	env.sandbox.mu.Unlock()

	for _, tc := range envFailures {
		tc2 := &toolCtx{engine: env.engine, ctx: ctx, pod: pod, bot: bot, chainID: "c", hop: 0}
		_, err := env.engine.toolRequestSecretEnv(tc2, tc.args)
		if err == nil {
			t.Fatalf("request_secret_env %s: expected error", tc.name)
		}
		if !strings.Contains(err.Error(), tc.wantSub) {
			t.Fatalf("request_secret_env %s: error %q missing %q", tc.name, err.Error(), tc.wantSub)
		}
		if tc.name == "corrupt_dotenv" && strings.Contains(err.Error(), `{"json":true}`) {
			t.Fatalf("request_secret_env corrupt_dotenv: leaked file contents: %q", err.Error())
		}
		if tc2.secretOut != nil {
			t.Fatalf("request_secret_env %s: secretOut must be nil on preflight failure", tc.name)
		}
	}
}

func TestRequestSecretFileHappyPathNoLeak(t *testing.T) {
	env, ctx := newTestEnv(t)
	logs := NewLogBuffer(50, env.hub)
	env.engine.deps.Logs = logs

	pod := env.addPod("pod-sec", "sec")
	bot := env.addBot("bot-sec", pod.ID, "sec")
	path := "/workspace/secrets/token.txt"

	env.llm.byModel[bot.Model] = []model.ChatResponse{
		{ToolCalls: []model.ToolCall{toolCall("request_secret_file", `{"name":"DO token","description":"to call the API","path":"/workspace/secrets/token.txt"}`)}},
		{Content: "secret saved and used"},
	}

	if _, err := env.engine.SendUserMessage(ctx, bot.ID, "ryan", "store the token"); err != nil {
		t.Fatalf("SendUserMessage: %v", err)
	}
	waitFor(t, func() bool {
		b, _ := env.store.GetBot(ctx, bot.ID)
		return b.State == model.BotStateWaitingInput
	}, "bot to suspend on secret_prompt")

	if env.llm.requestCount() != 1 {
		t.Fatalf("expected 1 LLM call (suspended), got %d", env.llm.requestCount())
	}

	msgs, _ := env.store.ListMessages(ctx, bot.ID, 0, 0)
	var secretID string
	for _, m := range msgs {
		if m.EventType == model.EventSecretPrompt {
			var p model.SecretPrompt
			if err := json.Unmarshal([]byte(m.Content), &p); err != nil {
				t.Fatalf("secret prompt content not JSON: %v", err)
			}
			secretID = p.ID
		}
	}
	if secretID == "" {
		t.Fatal("no secret_prompt message recorded")
	}

	msg, err := env.engine.SubmitSecret(ctx, bot.ID, "ryan", model.SecretSubmitRequest{SecretID: secretID, Value: testSecretValue})
	if err != nil {
		t.Fatalf("SubmitSecret: %v", err)
	}
	if msg.EventType != model.EventSecretResponse || !strings.Contains(msg.Content, `secret_id="`+secretID+`"`) {
		t.Fatalf("unexpected secret_response: %+v", msg)
	}

	waitFor(t, func() bool { return env.llm.requestCount() == 2 }, "resumed turn after secret submit")

	env.sandbox.mu.Lock()
	written := env.sandbox.writtenFiles[path]
	env.sandbox.mu.Unlock()
	if written != testSecretValue {
		t.Fatalf("secret written = %q, want %q", written, testSecretValue)
	}

	// The secret must appear nowhere in SQLite messages, LLM requests, or logs.
	msgs, _ = env.store.ListMessages(ctx, bot.ID, 0, 0)
	for _, m := range msgs {
		if strings.Contains(m.Content, testSecretValue) || strings.Contains(m.ReasoningContent, testSecretValue) {
			t.Fatalf("secret leaked into SQLite message seq=%d role=%q: %q", m.Seq, m.Role, m.Content)
		}
	}
	for _, req := range env.llm.requestsFor(bot.Model) {
		for _, cm := range req.Messages {
			if strings.Contains(cm.Content, testSecretValue) || strings.Contains(cm.ReasoningContent, testSecretValue) {
				t.Fatalf("secret leaked into LLM request: %q", cm.Content)
			}
		}
	}
	for _, le := range logs.List() {
		if strings.Contains(le.Message, testSecretValue) || strings.Contains(le.Details, testSecretValue) {
			t.Fatalf("secret leaked into log: %+v", le)
		}
	}
}

func TestRequestSecretEnvHappyPath(t *testing.T) {
	env, ctx := newTestEnv(t)
	logs := NewLogBuffer(50, env.hub)
	env.engine.deps.Logs = logs

	pod := env.addPod("pod-sec", "sec")
	bot := env.addBot("bot-sec", pod.ID, "sec")
	path := "/workspace/.env"

	env.llm.byModel[bot.Model] = []model.ChatResponse{
		{ToolCalls: []model.ToolCall{toolCall("request_secret_env", `{"var_name":"DIGITALOCEAN_ACCESS_TOKEN","description":"DO API","path":"/workspace/.env"}`)}},
		{Content: "env saved"},
	}

	if _, err := env.engine.SendUserMessage(ctx, bot.ID, "ryan", "store DO token"); err != nil {
		t.Fatalf("SendUserMessage: %v", err)
	}
	waitFor(t, func() bool {
		b, _ := env.store.GetBot(ctx, bot.ID)
		return b.State == model.BotStateWaitingInput
	}, "bot to suspend on secret_prompt")

	msgs, _ := env.store.ListMessages(ctx, bot.ID, 0, 0)
	var secretID string
	for _, m := range msgs {
		if m.EventType == model.EventSecretPrompt {
			var p model.SecretPrompt
			if err := json.Unmarshal([]byte(m.Content), &p); err != nil {
				t.Fatalf("secret prompt content not JSON: %v", err)
			}
			secretID = p.ID
		}
	}
	if secretID == "" {
		t.Fatal("no secret_prompt message recorded")
	}

	if _, err := env.engine.SubmitSecret(ctx, bot.ID, "ryan", model.SecretSubmitRequest{SecretID: secretID, Value: testSecretValue}); err != nil {
		t.Fatalf("SubmitSecret: %v", err)
	}
	waitFor(t, func() bool { return env.llm.requestCount() == 2 }, "resumed turn after env submit")

	env.sandbox.mu.Lock()
	written := env.sandbox.writtenFiles[path]
	env.sandbox.mu.Unlock()
	want := "DIGITALOCEAN_ACCESS_TOKEN=" + testSecretValue + "\n"
	if written != want {
		t.Fatalf("written .env = %q, want %q", written, want)
	}

	for _, m := range mustListMessages(env, ctx, bot.ID) {
		if strings.Contains(m.Content, testSecretValue) || strings.Contains(m.ReasoningContent, testSecretValue) {
			t.Fatalf("secret leaked into SQLite message: %q", m.Content)
		}
	}
	for _, req := range env.llm.requestsFor(bot.Model) {
		for _, cm := range req.Messages {
			if strings.Contains(cm.Content, testSecretValue) {
				t.Fatalf("secret leaked into LLM request: %q", cm.Content)
			}
		}
	}
	for _, le := range logs.List() {
		if strings.Contains(le.Message, testSecretValue) || strings.Contains(le.Details, testSecretValue) {
			t.Fatalf("secret leaked into log: %+v", le)
		}
	}
}

func TestSubmitSecretEnvUpdatePreservesCommentsAndSiblings(t *testing.T) {
	env, ctx := newTestEnv(t)
	pod := env.addPod("pod-sec", "sec")
	bot := env.addBot("bot-sec", pod.ID, "sec")
	path := "/workspace/.env"

	env.sandbox.mu.Lock()
	env.sandbox.writtenFiles[path] = "# keep this comment\nDIGITALOCEAN_ACCESS_TOKEN=old-token\nOTHER_VAR=keep-me\n"
	env.sandbox.mu.Unlock()

	prompt := model.SecretPrompt{
		ID:         "sec-12345678",
		Kind:       "env",
		Name:       "DIGITALOCEAN_ACCESS_TOKEN",
		Path:       path,
		VarName:    "DIGITALOCEAN_ACCESS_TOKEN",
		Overwrite:  true,
		FileExists: true,
		VarExists:  true,
	}
	appendSecretPrompt(t, env, bot, prompt)

	msg, err := env.engine.SubmitSecret(ctx, bot.ID, "ryan", model.SecretSubmitRequest{SecretID: prompt.ID, Value: testSecretValue})
	if err != nil {
		t.Fatalf("SubmitSecret: %v", err)
	}
	if msg.EventType != model.EventSecretResponse {
		t.Fatalf("expected secret_response, got %+v", msg)
	}

	env.sandbox.mu.Lock()
	written := env.sandbox.writtenFiles[path]
	env.sandbox.mu.Unlock()
	want := "# keep this comment\nDIGITALOCEAN_ACCESS_TOKEN=" + testSecretValue + "\nOTHER_VAR=keep-me\n"
	if written != want {
		t.Fatalf("merged .env = %q, want %q", written, want)
	}
}

func mustListMessages(env *testEnv, ctx context.Context, botID string) []model.Message {
	msgs, err := env.store.ListMessages(ctx, botID, 0, 0)
	if err != nil {
		return nil
	}
	return msgs
}

func TestUpsertDotenvVar(t *testing.T) {
	cases := []struct {
		name     string
		existing string
		varName  string
		val      string
		want     string
	}{
		{"append", "", "A", "tok", "A=tok\n"},
		{"append_after_no_newline", "X=1", "A", "tok", "X=1\nA=tok\n"},
		{"replace_in_place", "# c\nA=old\nB=2\n", "A", "tok", "# c\nA=tok\nB=2\n"},
		{"preserve_siblings_and_comments", "# header\nA=1\n\nB=2\n", "B", "two", "# header\nA=1\n\nB=two\n"},
		{"quoted_special", "", "A", "line1\nline2", "A=\"line1\\nline2\"\n"},
	}
	for _, tc := range cases {
		got, err := upsertDotenvVar([]byte(tc.existing), tc.varName, tc.val)
		if err != nil {
			t.Fatalf("%s: %v", tc.name, err)
		}
		if string(got) != tc.want {
			t.Fatalf("%s: got %q, want %q", tc.name, string(got), tc.want)
		}
	}
}

func TestValidateAndInspectDotenv(t *testing.T) {
	if _, err := validateAndInspectDotenv("/workspace/.env", []byte("A=1\n# c\nB=2\n")); err != nil {
		t.Fatalf("valid dotenv rejected: %v", err)
	}
	if _, err := validateAndInspectDotenv("/workspace/.env", []byte("{\"json\":true}")); err == nil {
		t.Fatal("expected error for non-dotenv JSON")
	} else if !strings.Contains(err.Error(), "line 1") || strings.Contains(err.Error(), `{"json":true}`) {
		t.Fatalf("error must name only line number: %q", err.Error())
	}
	if _, err := validateAndInspectDotenv("/workspace/.env", append([]byte("A=1\n"), 0x00)); err == nil {
		t.Fatal("expected error for NUL byte")
	}
	if _, err := validateAndInspectDotenv("/workspace/.env", []byte("A=1\nB=2\n\n# trailing comment\n")); err != nil {
		t.Fatalf("valid dotenv with trailing comment rejected: %v", err)
	}
}

func TestFlagAlertDoesNotSuspend(t *testing.T) {
	env, ctx := newTestEnv(t)
	pod := env.addPod("pod-sec", "sec")
	bot := env.addBot("bot-sec", pod.ID, "sec")

	env.llm.byModel[bot.Model] = []model.ChatResponse{
		{ToolCalls: []model.ToolCall{toolCall("flag_alert", `{"title":"Secret exposed","message":"rotate the token","severity":"critical","category":"secret_exposure"}`)}},
		{Content: "final reply"},
	}

	if _, err := env.engine.SendUserMessage(ctx, bot.ID, "ryan", "check for leaks"); err != nil {
		t.Fatalf("SendUserMessage: %v", err)
	}
	waitFor(t, func() bool { return env.llm.requestCount() == 2 }, "flag_alert turn to continue to final reply")

	if env.llm.requestCount() != 2 {
		t.Fatalf("flag_alert must not suspend the turn, got %d LLM calls", env.llm.requestCount())
	}

	b, _ := env.store.GetBot(ctx, bot.ID)
	if b.State == model.BotStateWaitingInput {
		t.Fatalf("flag_alert must not set waiting_input")
	}

	msgs, _ := env.store.ListMessages(ctx, bot.ID, 0, 0)
	var foundAlert, foundFinal bool
	for _, m := range msgs {
		if m.EventType == model.EventUserAlert {
			foundAlert = true
			var a model.UserAlert
			if err := json.Unmarshal([]byte(m.Content), &a); err != nil {
				t.Fatalf("user_alert content not JSON: %v", err)
			}
			if !strings.HasPrefix(a.ID, "al-") || a.Severity != "critical" || a.Category != "secret_exposure" {
				t.Fatalf("unexpected alert: %+v", a)
			}
		}
		if m.EventType == model.EventAssistant && m.Content == "final reply" {
			foundFinal = true
		}
	}
	if !foundAlert {
		t.Fatal("no user_alert message recorded")
	}
	if !foundFinal {
		t.Fatal("final reply not persisted in the same turn")
	}
}

func TestBuildSystemPrefixPlacesBuiltinBeforeCustom(t *testing.T) {
	env, _ := newTestEnv(t)
	pod := env.addPod("pod-sec", "sec")
	bot := env.addBot("bot-sec", pod.ID, "sec")
	bot.SystemPrompt = "MY CUSTOM RULES"
	ctx := context.Background()

	prefix, err := env.engine.buildSystemPrefix(ctx, pod, bot)
	if err != nil {
		t.Fatalf("buildSystemPrefix: %v", err)
	}
	coreIdx := strings.Index(prefix, "request_secret_file")
	customIdx := strings.Index(prefix, "## Bot Custom Instructions")
	if coreIdx < 0 {
		t.Fatal("builtin prompt missing request_secret_file rule")
	}
	if customIdx < 0 {
		t.Fatal("custom instructions section missing")
	}
	if coreIdx > customIdx {
		t.Fatalf("builtin prompt must precede custom instructions: core=%d custom=%d", coreIdx, customIdx)
	}
	if !strings.Contains(prefix, "flag_alert") {
		t.Fatal("builtin prompt missing flag_alert rule")
	}
	if !strings.Contains(prefix, "MY CUSTOM RULES") {
		t.Fatal("custom prompt not appended")
	}
}

func TestConfigureAvatarTool(t *testing.T) {
	env, ctx := newTestEnv(t)

	pod := model.Pod{ID: "pod-1", Slug: "p1", DisplayName: "p1", CreatedBy: "user@example.com"}
	if _, err := env.store.CreatePod(ctx, pod); err != nil {
		t.Fatalf("CreatePod: %v", err)
	}
	bot := env.addBot("bot-1", "pod-1", "worker")

	sub, unsub := env.hub.Subscribe()
	defer unsub()

	tc := &toolCtx{engine: env.engine, ctx: ctx, pod: pod, bot: bot, chainID: "chain-1", hop: 0}

	// action="get" returns a catalog summary.
	out, err := env.engine.toolConfigureAvatar(tc, map[string]any{"action": "get"})
	if err != nil {
		t.Fatalf("configure_avatar get: %v", err)
	}
	for _, want := range []string{"avatar_head", "ratchet_themes", "head_shapes", "torso_shapes", "chest_styles", "chest_icons", "goldeneye_presets", "goldeneye_shapes"} {
		if !strings.Contains(out, want) {
			t.Fatalf("get summary missing %q: %s", want, out)
		}
	}

	// Update ratchet theme + hex colors + morphs + built-in chest icon.
	_, err = env.engine.toolConfigureAvatar(tc, map[string]any{
		"action":          "update",
		"ratchet_theme":   "outrun",
		"primary_color":   "#ff0000",
		"secondary_color": "#00ff00",
		"head_shape":      "titan",
		"torso_shape":     "heavy",
		"head_width":      1.3,
		"chest_icon":      "docker",
	})
	if err != nil {
		t.Fatalf("configure_avatar update: %v", err)
	}
	got, err := env.store.GetBot(ctx, "bot-1")
	if err != nil {
		t.Fatalf("GetBot: %v", err)
	}
	if got.AvatarHead != model.AvatarHeadRatchet {
		t.Fatalf("avatar_head = %q, want ratchet", got.AvatarHead)
	}
	var cfg map[string]any
	if err := json.Unmarshal([]byte(got.AvatarConfig), &cfg); err != nil {
		t.Fatalf("avatar_config invalid: %v (%q)", err, got.AvatarConfig)
	}
	if cfg["ratchetTheme"] != "outrun" {
		t.Fatalf("ratchetTheme = %v", cfg["ratchetTheme"])
	}
	if cfg["headShape"] != "titan" || cfg["torsoShape"] != "heavy" {
		t.Fatalf("shapes = %v / %v", cfg["headShape"], cfg["torsoShape"])
	}
	if cfg["chestIcon"] != "docker" || cfg["chestStyle"] != "icon" {
		t.Fatalf("chest = %v / %v", cfg["chestIcon"], cfg["chestStyle"])
	}
	colors, _ := cfg["ratchetColors"].(map[string]any)
	if colors["primary"] != "#ff0000" || colors["secondary"] != "#00ff00" {
		t.Fatalf("ratchetColors = %v", colors)
	}
	morph, _ := cfg["ratchetMorph"].(map[string]any)
	if morph["headWidth"] != 1.3 {
		t.Fatalf("ratchetMorph = %v", morph)
	}

	// Inline custom SVG chest plate.
	svg := `<svg xmlns="http://www.w3.org/2000/svg" viewBox="0 0 100 100"><circle cx="50" cy="50" r="40"/></svg>`
	if _, err := env.engine.toolConfigureAvatar(tc, map[string]any{"action": "update", "chest_svg": svg}); err != nil {
		t.Fatalf("configure_avatar chest_svg: %v", err)
	}
	got, _ = env.store.GetBot(ctx, "bot-1")
	_ = json.Unmarshal([]byte(got.AvatarConfig), &cfg)
	if cfg["chestStyle"] != "svg" {
		t.Fatalf("chestStyle = %v, want svg", cfg["chestStyle"])
	}
	if sv, _ := cfg["chestSvg"].(string); !strings.Contains(sv, "<circle") {
		t.Fatalf("chestSvg = %q", sv)
	}

	// XSS SVG is rejected.
	bad := `<svg><script>alert(1)</script><path d="M0 0"/></svg>`
	if _, err := env.engine.toolConfigureAvatar(tc, map[string]any{"action": "update", "chest_svg": bad}); err == nil {
		t.Fatal("expected <script> SVG to be rejected")
	} else if !strings.Contains(err.Error(), "script") {
		t.Fatalf("unexpected XSS error: %v", err)
	}

	// chest_svg_path loads a file from /workspace.
	env.sandbox.writtenFiles["/workspace/bots/worker/emblem.svg"] = `<svg xmlns="http://www.w3.org/2000/svg" viewBox="0 0 100 100"><rect width="100" height="100"/></svg>`
	if _, err := env.engine.toolConfigureAvatar(tc, map[string]any{"action": "update", "chest_svg_path": "/workspace/bots/worker/emblem.svg"}); err != nil {
		t.Fatalf("configure_avatar chest_svg_path: %v", err)
	}
	got, _ = env.store.GetBot(ctx, "bot-1")
	_ = json.Unmarshal([]byte(got.AvatarConfig), &cfg)
	if sv, _ := cfg["chestSvg"].(string); !strings.Contains(sv, "<rect") {
		t.Fatalf("chest_svg_path chestSvg = %q", sv)
	}

	// Goldeneye texture_path + preset + eye color.
	env.sandbox.writtenFiles["/workspace/textures/face.png"] = "PNG-BYTES"
	if _, err := env.engine.toolConfigureAvatar(tc, map[string]any{
		"action":           "update",
		"avatar_head":      "goldeneye",
		"goldeneye_preset": "agent",
		"goldeneye_shape":  "oval",
		"eye_color":        "#00aaff",
		"texture_path":     "/workspace/textures/face.png",
	}); err != nil {
		t.Fatalf("configure_avatar goldeneye: %v", err)
	}
	got, _ = env.store.GetBot(ctx, "bot-1")
	if got.AvatarHead != model.AvatarHeadGoldeneye {
		t.Fatalf("avatar_head = %q, want goldeneye", got.AvatarHead)
	}
	_ = json.Unmarshal([]byte(got.AvatarConfig), &cfg)
	if cfg["preset"] != "agent" || cfg["shape"] != "oval" || cfg["eyeColor"] != "#00aaff" {
		t.Fatalf("goldeneye cfg = %v", cfg)
	}
	if tex, _ := cfg["texture"].(string); !strings.Contains(tex, "/api/pods/") {
		t.Fatalf("texture = %v", cfg["texture"])
	}

	// Switch to the crt head with a color theme; unknown themes are rejected.
	if _, err = env.engine.toolConfigureAvatar(tc, map[string]any{
		"avatar_head": "crt",
		"crt_theme":   "amber",
	}); err != nil {
		t.Fatalf("configure_avatar crt: %v", err)
	}
	got, _ = env.store.GetBot(ctx, "bot-1")
	if got.AvatarHead != model.AvatarHeadCRT {
		t.Fatalf("avatar_head = %q, want crt", got.AvatarHead)
	}
	_ = json.Unmarshal([]byte(got.AvatarConfig), &cfg)
	if cfg["crtTheme"] != "amber" {
		t.Fatalf("crtTheme = %v", cfg["crtTheme"])
	}
	if _, err = env.engine.toolConfigureAvatar(tc, map[string]any{"crt_theme": "plaid"}); err == nil {
		t.Fatal("configure_avatar accepted an unknown crt_theme")
	}

	// The oscilloscope keeps its own theme, beside the crt one.
	if _, err = env.engine.toolConfigureAvatar(tc, map[string]any{
		"avatar_head":        "oscilloscope",
		"oscilloscope_theme": "purple",
	}); err != nil {
		t.Fatalf("configure_avatar oscilloscope: %v", err)
	}
	got, _ = env.store.GetBot(ctx, "bot-1")
	_ = json.Unmarshal([]byte(got.AvatarConfig), &cfg)
	if got.AvatarHead != model.AvatarHeadOscilloscope || cfg["scopeTheme"] != "purple" || cfg["crtTheme"] != "amber" {
		t.Fatalf("oscilloscope head = %q, cfg = %v", got.AvatarHead, cfg)
	}

	// Echo has its own theme list.
	if _, err = env.engine.toolConfigureAvatar(tc, map[string]any{
		"avatar_head": "echo",
		"echo_theme":  "crimson",
	}); err != nil {
		t.Fatalf("configure_avatar echo: %v", err)
	}
	got, _ = env.store.GetBot(ctx, "bot-1")
	_ = json.Unmarshal([]byte(got.AvatarConfig), &cfg)
	if got.AvatarHead != model.AvatarHeadEcho || cfg["echoTheme"] != "crimson" {
		t.Fatalf("echo head = %q, cfg = %v", got.AvatarHead, cfg)
	}
	if _, err = env.engine.toolConfigureAvatar(tc, map[string]any{"crt_theme": "cyan"}); err == nil {
		t.Fatal("configure_avatar accepted an echo-only theme for crt_theme")
	}

	// Nixie has its own theme list too.
	if _, err = env.engine.toolConfigureAvatar(tc, map[string]any{
		"avatar_head": "nixie",
		"nixie_theme": "cyan",
	}); err != nil {
		t.Fatalf("configure_avatar nixie: %v", err)
	}
	got, _ = env.store.GetBot(ctx, "bot-1")
	_ = json.Unmarshal([]byte(got.AvatarConfig), &cfg)
	if got.AvatarHead != model.AvatarHeadNixie || cfg["nixieTheme"] != "cyan" || cfg["echoTheme"] != "crimson" {
		t.Fatalf("nixie head = %q, cfg = %v", got.AvatarHead, cfg)
	}
	if _, err = env.engine.toolConfigureAvatar(tc, map[string]any{"nixie_theme": "teal"}); err == nil {
		t.Fatal("configure_avatar accepted an unknown nixie_theme")
	}

	// Trace is a head with no options of its own.
	if _, err = env.engine.toolConfigureAvatar(tc, map[string]any{"avatar_head": "trace"}); err != nil {
		t.Fatalf("configure_avatar trace: %v", err)
	}
	got, _ = env.store.GetBot(ctx, "bot-1")
	if got.AvatarHead != model.AvatarHeadTrace {
		t.Fatalf("trace head = %q", got.AvatarHead)
	}

	// Axiom takes a theme and a projection.
	if _, err = env.engine.toolConfigureAvatar(tc, map[string]any{
		"avatar_head":      "axiom",
		"axiom_theme":      "amber",
		"axiom_projection": "perspective",
	}); err != nil {
		t.Fatalf("configure_avatar axiom: %v", err)
	}
	got, _ = env.store.GetBot(ctx, "bot-1")
	_ = json.Unmarshal([]byte(got.AvatarConfig), &cfg)
	if got.AvatarHead != model.AvatarHeadAxiom || cfg["axiomTheme"] != "amber" || cfg["axiomProjection"] != "perspective" || cfg["nixieTheme"] != "cyan" {
		t.Fatalf("axiom head = %q, cfg = %v", got.AvatarHead, cfg)
	}
	if _, err = env.engine.toolConfigureAvatar(tc, map[string]any{"axiom_projection": "fisheye"}); err == nil {
		t.Fatal("configure_avatar accepted an unknown axiom_projection")
	}

	// Crease is selectable and has no options of its own.
	if _, err = env.engine.toolConfigureAvatar(tc, map[string]any{"avatar_head": "crease"}); err != nil {
		t.Fatalf("configure_avatar crease: %v", err)
	}
	got, _ = env.store.GetBot(ctx, "bot-1")
	if got.AvatarHead != model.AvatarHeadCrease {
		t.Fatalf("crease head = %q", got.AvatarHead)
	}

	// A shader head of the bot's own: refused unless the server allows it.
	shader := "void mainImage(out vec4 fragColor, in vec2 fragCoord) {\n  fragColor = vec4(fragCoord / iResolution.xy, uMouth.x, 1.0);\n}"
	if _, err = env.engine.toolConfigureAvatar(tc, map[string]any{"shader_source": shader}); err == nil || !strings.Contains(err.Error(), "turned off") {
		t.Fatalf("configure_avatar took a shader with shaders off: %v", err)
	}
	if _, err = env.engine.toolConfigureAvatar(tc, map[string]any{"avatar_head": "shader"}); err == nil {
		t.Fatal("configure_avatar chose the shader head with shaders off")
	}
	env.engine.deps.Cfg.AvatarShaders = true
	oldWait := shaderReportWait
	shaderReportWait = 0
	defer func() { shaderReportWait = oldWait }()
	if _, err = env.engine.toolConfigureAvatar(tc, map[string]any{"avatar_head": "shader"}); err == nil {
		t.Fatal("configure_avatar chose the shader head with no shader")
	}
	if _, err = env.engine.toolConfigureAvatar(tc, map[string]any{"shader_source": "void main() { gl_FragColor = vec4(1.0); }"}); err == nil {
		t.Fatal("configure_avatar took a shader that defines main()")
	}
	out, err = env.engine.toolConfigureAvatar(tc, map[string]any{"shader_source": shader})
	if err != nil {
		t.Fatalf("configure_avatar shader: %v", err)
	}
	if !strings.Contains(out, "No browser has reported") || strings.Contains(out, "mainImage") {
		t.Fatalf("shader result should note the missing report and leave the source out: %s", out)
	}
	got, _ = env.store.GetBot(ctx, "bot-1")
	var shaderCfg map[string]any
	_ = json.Unmarshal([]byte(got.AvatarConfig), &shaderCfg)
	shaderID := model.AvatarShaderID(shader + "\n")
	if got.AvatarHead != model.AvatarHeadShader || shaderCfg["shader"] != shader+"\n" || shaderCfg["shaderId"] != shaderID {
		t.Fatalf("shader not stored: head %q id %v want %s", got.AvatarHead, shaderCfg["shaderId"], shaderID)
	}
	if shaderCfg["ratchetTheme"] != "outrun" {
		t.Fatalf("setting a shader lost the ratchet config: %v", shaderCfg["ratchetTheme"])
	}
	// A browser's report of that shader comes back in the tool result, and a
	// report of some other shader is dropped when the source changes.
	shaderCfg["shaderStatus"] = map[string]any{"id": shaderID, "ok": false, "stage": "compile", "message": "ERROR: line 2: 'wobble' : undeclared identifier"}
	withStatus, _ := json.Marshal(shaderCfg)
	got.AvatarConfig = string(withStatus)
	if _, err = env.store.UpdateBot(ctx, got); err != nil {
		t.Fatalf("UpdateBot: %v", err)
	}
	out, err = env.engine.toolConfigureAvatar(tc, map[string]any{"shader_source": shader})
	if err != nil || !strings.Contains(out, "undeclared identifier") || !strings.Contains(out, "switched off") {
		t.Fatalf("shader result should carry the browser's report: %v %s", err, out)
	}
	if _, err = env.engine.toolConfigureAvatar(tc, map[string]any{"shader_source": strings.Replace(shader, "uMouth.x", "uTalk", 1)}); err != nil {
		t.Fatalf("configure_avatar second shader: %v", err)
	}
	got, _ = env.store.GetBot(ctx, "bot-1")
	if strings.Contains(got.AvatarConfig, "shaderStatus") {
		t.Fatalf("a new shader kept the old one's report: %s", got.AvatarConfig)
	}
	if _, err = env.engine.toolConfigureAvatar(tc, map[string]any{"shader_source": "clear"}); err != nil {
		t.Fatalf("configure_avatar clear shader: %v", err)
	}
	got, _ = env.store.GetBot(ctx, "bot-1")
	if got.AvatarHead != model.AvatarHeadRatchet || strings.Contains(got.AvatarConfig, "shader") {
		t.Fatalf("clearing the shader left head %q config %s", got.AvatarHead, got.AvatarConfig)
	}

	// A bot_updated SSE event was broadcast for the bot.
	sawBotUpdated := false
loop:
	for {
		select {
		case ev := <-sub:
			if ev.Type == "bot_updated" && ev.BotID == "bot-1" {
				sawBotUpdated = true
			}
		case <-time.After(30 * time.Millisecond):
			break loop
		}
	}
	if !sawBotUpdated {
		t.Fatal("expected bot_updated SSE event from configure_avatar")
	}
}

func TestConfigureAvatarAutoAlignTexture(t *testing.T) {
	env, ctx := newTestEnv(t)
	pod := model.Pod{ID: "pod-1", Slug: "p1", DisplayName: "p1", CreatedBy: "user@example.com"}
	if _, err := env.store.CreatePod(ctx, pod); err != nil {
		t.Fatalf("CreatePod: %v", err)
	}
	bot := env.addBot("bot-1", "pod-1", "worker")
	tc := &toolCtx{engine: env.engine, ctx: ctx, pod: pod, bot: bot, chainID: "chain-1", hop: 0}

	// A real, decodable face-pelt source texture.
	srcPNG, err := imagegen.RenderGoldeneyeUVTemplatePNG(1024)
	if err != nil {
		t.Fatalf("RenderGoldeneyeUVTemplatePNG: %v", err)
	}
	env.sandbox.writtenFiles["/workspace/textures/raw.png"] = string(srcPNG)

	if _, err := env.engine.toolConfigureAvatar(tc, map[string]any{
		"action":             "update",
		"avatar_head":        "goldeneye",
		"texture_path":       "/workspace/textures/raw.png",
		"auto_align_texture": true,
	}); err != nil {
		t.Fatalf("configure_avatar auto_align: %v", err)
	}

	got, err := env.store.GetBot(ctx, "bot-1")
	if err != nil {
		t.Fatalf("GetBot: %v", err)
	}
	if got.AvatarHead != model.AvatarHeadGoldeneye {
		t.Fatalf("avatar_head = %q, want goldeneye", got.AvatarHead)
	}
	var cfg map[string]any
	if err := json.Unmarshal([]byte(got.AvatarConfig), &cfg); err != nil {
		t.Fatalf("avatar_config invalid: %v", err)
	}
	tex, _ := cfg["texture"].(string)
	if !strings.Contains(tex, "goldeneye-texture.png") {
		t.Fatalf("texture = %v, want goldeneye-texture.png URL", tex)
	}
	written := env.sandbox.writtenFiles["/workspace/bots/worker/goldeneye-texture.png"]
	if written == "" {
		t.Fatal("aligned texture was not written")
	}
	if _, err := png.Decode(strings.NewReader(written)); err != nil {
		t.Fatalf("aligned texture is not a valid PNG: %v", err)
	}
}

func TestWorkspaceChangedSSEEmittedByTools(t *testing.T) {
	env, ctx := newTestEnv(t)
	pod := model.Pod{ID: "pod-1", Slug: "p1", DisplayName: "p1", CreatedBy: "user@example.com"}
	if _, err := env.store.CreatePod(ctx, pod); err != nil {
		t.Fatalf("CreatePod: %v", err)
	}
	bot := env.addBot("bot-1", "pod-1", "worker")
	bot.DefaultCwd = "/workspace/sub"

	env.engine.deps.ImageGen = &fakeImageGen{result: model.ImageGenResult{Data: []byte("PNG-BYTES"), MIME: "image/png"}}
	if err := env.store.UpsertUserSettings(ctx, model.UserSettings{
		User:         "user@example.com",
		ImageBaseURL: "http://img:8080/v1",
		ImageAPIKey:  "sk-test",
		ImageModel:   "gpt-image-1",
	}); err != nil {
		t.Fatalf("UpsertUserSettings: %v", err)
	}

	sub, unsub := env.hub.Subscribe()
	defer unsub()

	drainWorkspaceEvents := func() []model.WorkspaceChangedPayload {
		var out []model.WorkspaceChangedPayload
		for _, ev := range drainAvailable(sub) {
			if ev.Type != "workspace_changed" {
				continue
			}
			if ev.PodID != pod.ID {
				t.Fatalf("ev.PodID = %q, want %q", ev.PodID, pod.ID)
			}
			p, ok := ev.Payload.(model.WorkspaceChangedPayload)
			if !ok {
				t.Fatalf("payload type = %T, want model.WorkspaceChangedPayload", ev.Payload)
			}
			out = append(out, p)
		}
		return out
	}

	tc := &toolCtx{engine: env.engine, ctx: ctx, pod: pod, bot: bot, chainID: "chain-1", hop: 0}

	// 1. write_file (overwrite, append, relative path, and validation error).
	if _, err := env.engine.toolWriteFile(*tc, map[string]any{"path": "/workspace/docs/../notes.md", "content": "v1"}); err != nil {
		t.Fatalf("toolWriteFile: %v", err)
	}
	if _, err := env.engine.toolWriteFile(*tc, map[string]any{"path": "rel.txt", "content": "chunk", "append": true}); err != nil {
		t.Fatalf("toolWriteFile append: %v", err)
	}
	if _, err := env.engine.toolWriteFile(*tc, map[string]any{"path": "", "content": "bad"}); err == nil {
		t.Fatal("expected error for empty write_file path")
	}
	evts := drainWorkspaceEvents()
	if len(evts) != 2 {
		t.Fatalf("write_file workspace_changed count = %d, want 2: %+v", len(evts), evts)
	}
	if evts[0].Reason != "write_file" || len(evts[0].Paths) != 1 || evts[0].Paths[0] != "/workspace/notes.md" {
		t.Fatalf("write_file[0] = %+v", evts[0])
	}
	if evts[1].Reason != "write_file" || len(evts[1].Paths) != 1 || evts[1].Paths[0] != "/workspace/sub/rel.txt" {
		t.Fatalf("write_file[1] = %+v", evts[1])
	}

	// 2. edit_file.
	if _, err := env.engine.toolEditFile(*tc, map[string]any{"path": "/workspace/src/main.go", "target": "a", "replacement": "b"}); err != nil {
		t.Fatalf("toolEditFile: %v", err)
	}
	evts = drainWorkspaceEvents()
	if len(evts) != 1 || evts[0].Reason != "edit_file" || len(evts[0].Paths) != 1 || evts[0].Paths[0] != "/workspace/src/main.go" {
		t.Fatalf("edit_file events = %+v", evts)
	}

	// 3. memory_update: read emits nothing; write emits [memPath].
	if _, err := env.engine.toolMemoryUpdate(*tc, map[string]any{"action": "read"}); err != nil {
		t.Fatalf("toolMemoryUpdate read: %v", err)
	}
	if got := drainWorkspaceEvents(); len(got) != 0 {
		t.Fatalf("memory_update read should not emit workspace_changed, got %+v", got)
	}
	if _, err := env.engine.toolMemoryUpdate(*tc, map[string]any{"action": "write", "content": "# Memory"}); err != nil {
		t.Fatalf("toolMemoryUpdate write: %v", err)
	}
	evts = drainWorkspaceEvents()
	if len(evts) != 1 || evts[0].Reason != "memory_update" || len(evts[0].Paths) != 1 || evts[0].Paths[0] != "/workspace/bots/worker/MEMORY.md" {
		t.Fatalf("memory_update write events = %+v", evts)
	}

	// 4. generate_image.
	if _, err := env.engine.toolGenerateImage(tc, map[string]any{
		"prompt":      "diagram of control plane",
		"output_path": "/workspace/images/arch.png",
	}); err != nil {
		t.Fatalf("toolGenerateImage: %v", err)
	}
	evts = drainWorkspaceEvents()
	if len(evts) != 1 || evts[0].Reason != "generate_image" || len(evts[0].Paths) != 1 || evts[0].Paths[0] != "/workspace/images/arch.png" {
		t.Fatalf("generate_image events = %+v", evts)
	}

	// 5. bash: foreground completion emits wildcard (empty Paths); background start and RunBash error do not.
	env.sandbox.bashResult = model.BashResult{Backgrounded: false, Output: "ok\n", ExitCode: 0}
	if _, err := env.engine.toolBash(*tc, map[string]any{"command": "touch /workspace/out.txt"}); err != nil {
		t.Fatalf("toolBash foreground: %v", err)
	}
	evts = drainWorkspaceEvents()
	if len(evts) != 1 || evts[0].Reason != "bash" || len(evts[0].Paths) != 0 {
		t.Fatalf("bash foreground events = %+v, want 1 wildcard bash event", evts)
	}

	env.sandbox.bashResult = model.BashResult{Backgrounded: true, ProcID: "p1", LogPath: "/tmp/p1.log"}
	if _, err := env.engine.toolBash(*tc, map[string]any{"command": "sleep 60", "background": true}); err != nil {
		t.Fatalf("toolBash background: %v", err)
	}
	if got := drainWorkspaceEvents(); len(got) != 0 {
		t.Fatalf("background bash launch should not emit workspace_changed before completion, got %+v", got)
	}

	env.sandbox.bashErr = fmt.Errorf("sandbox unavailable")
	if _, err := env.engine.toolBash(*tc, map[string]any{"command": "ls"}); err == nil {
		t.Fatal("expected toolBash error")
	}
	env.sandbox.bashErr = nil
	if got := drainWorkspaceEvents(); len(got) != 0 {
		t.Fatalf("failed bash execution should not emit workspace_changed, got %+v", got)
	}

	// 6. manage_process: list/logs do not emit; kill emits wildcard manage_process; process exit emits wildcard process_exit.
	for _, roAction := range []string{"list", "logs"} {
		if _, err := env.engine.toolManageProcess(*tc, map[string]any{"action": roAction, "proc_id": "p1"}); err != nil {
			t.Fatalf("toolManageProcess %s: %v", roAction, err)
		}
	}
	if got := drainWorkspaceEvents(); len(got) != 0 {
		t.Fatalf("manage_process list/logs should not emit workspace_changed, got %+v", got)
	}
	if _, err := env.engine.toolManageProcess(*tc, map[string]any{"action": "kill", "proc_id": "p1"}); err != nil {
		t.Fatalf("toolManageProcess kill: %v", err)
	}
	evts = drainWorkspaceEvents()
	if len(evts) != 1 || evts[0].Reason != "manage_process" || len(evts[0].Paths) != 0 {
		t.Fatalf("manage_process kill events = %+v", evts)
	}

	env.engine.handleProcessExit(model.ProcessExitNotice{
		PodID:    pod.ID,
		PodSlug:  pod.Slug,
		BotID:    bot.ID,
		ProcID:   "p1",
		Command:  "make build",
		ExitCode: 0,
	})
	evts = drainWorkspaceEvents()
	if len(evts) != 1 || evts[0].Reason != "process_exit" || len(evts[0].Paths) != 0 {
		t.Fatalf("handleProcessExit events = %+v", evts)
	}
}

func TestWorkspaceChangedSSESuppressedWhenPodLocked(t *testing.T) {
	env, ctx := newTestEnv(t)
	lockedPod := model.Pod{ID: "pod-locked", Slug: "plock", DisplayName: "Locked", Encrypted: true, CreatedBy: "user@example.com"}
	if _, err := env.store.CreatePod(ctx, lockedPod); err != nil {
		t.Fatalf("CreatePod locked: %v", err)
	}
	lockedBot := env.addBot("bot-locked", lockedPod.ID, "vaultworker")
	env.engine.deps.IsPodLocked = func(p model.Pod) bool {
		return p.ID == lockedPod.ID
	}

	sub, unsub := env.hub.Subscribe()
	defer unsub()

	lockedTC := &toolCtx{engine: env.engine, ctx: ctx, pod: lockedPod, bot: lockedBot, chainID: "chain-lock", hop: 0}

	env.engine.publishWorkspaceChanged(lockedPod, lockedBot.ID, []string{"/workspace/secret.txt"}, "write_file")
	_, _ = env.engine.toolWriteFile(*lockedTC, map[string]any{"path": "/workspace/secret.txt", "content": "top-secret"})
	_, _ = env.engine.toolEditFile(*lockedTC, map[string]any{"path": "/workspace/secret.txt", "target": "top", "replacement": "very"})
	env.sandbox.bashResult = model.BashResult{Backgrounded: false, Output: "ok\n", ExitCode: 0}
	_, _ = env.engine.toolBash(*lockedTC, map[string]any{"command": "echo hi"})
	env.engine.handleProcessExit(model.ProcessExitNotice{
		PodID:    lockedPod.ID,
		PodSlug:  lockedPod.Slug,
		BotID:    lockedBot.ID,
		ProcID:   "p2",
		Command:  "echo done",
		ExitCode: 0,
	})

	for _, ev := range drainAvailable(sub) {
		if ev.Type == "workspace_changed" {
			t.Fatalf("expected workspace_changed to be suppressed while IsPodLocked == true, got %+v", ev)
		}
	}
}

func TestResolveToolErrorToolExecutionScopingAndSSE(t *testing.T) {
	env, ctx := newTestEnv(t)
	pod := env.addPod("pod-res", "res")
	botA := env.addBot("bot-a", pod.ID, "alpha")
	botB := env.addBot("bot-b", pod.ID, "beta")
	taskA, err := env.store.CreateTask(ctx, model.Bot{
		ParentBotID:     botA.ID,
		TaskTitle:       "Fix build",
		TaskDescription: "Diagnose and fix failing build",
		TaskOrigin:      model.TaskOriginUser,
	})
	if err != nil {
		t.Fatalf("CreateTask: %v", err)
	}

	// Core prompt & tool availability checks (both bots and tasks get resolve_tool_error).
	if !strings.Contains(coreOperatingInstructions, "resolve_tool_error") {
		t.Fatal("coreOperatingInstructions must instruct bots to use resolve_tool_error")
	}
	if !hasTool(env.engine.toolDefinitions(pod, botA), "resolve_tool_error") {
		t.Fatal("bot toolDefinitions missing resolve_tool_error")
	}
	if !hasTool(env.engine.toolDefinitions(pod, taskA), "resolve_tool_error") {
		t.Fatal("task toolDefinitions missing resolve_tool_error")
	}

	sub, unsub := env.hub.Subscribe()
	defer unsub()

	// Configure sandbox: first bash command fails with exit_code 127, second succeeds.
	env.sandbox.onBash = func(req model.BashRequest) (model.BashResult, error) {
		if strings.Contains(req.Command, "jq --version") {
			return model.BashResult{ExitCode: 127, Output: "jq: command not found\n"}, nil
		}
		return model.BashResult{ExitCode: 0, Output: "jq-1.7.1\n"}, nil
	}

	resolutionNote := "Installed jq via mise and verified version"
	env.llm.byModel[botA.Model] = []model.ChatResponse{
		{
			ToolCalls: []model.ToolCall{{
				ID:       "call_fail_jq",
				Type:     "function",
				Function: model.ToolCallFunction{Name: "bash", Arguments: `{"command":"jq --version"}`},
			}},
		},
		{
			ToolCalls: []model.ToolCall{
				{
					ID:       "call_fix_jq",
					Type:     "function",
					Function: model.ToolCallFunction{Name: "bash", Arguments: `{"command":"mise use -g jq@latest"}`},
				},
				{
					ID:   "call_resolve_jq",
					Type: "function",
					Function: model.ToolCallFunction{
						Name:      "resolve_tool_error",
						Arguments: fmt.Sprintf(`{"tool_call_id":"call_fail_jq","resolution":%q}`, resolutionNote),
					},
				},
			},
		},
		{Content: "jq is now installed and ready."},
	}

	if _, err := env.engine.SendUserMessage(ctx, botA.ID, "ryan", "Check jq"); err != nil {
		t.Fatalf("SendUserMessage: %v", err)
	}
	waitFor(t, func() bool {
		b, _ := env.store.GetBot(ctx, botA.ID)
		return env.llm.requestCount() == 3 && b.State == model.BotStateSleeping
	}, "three LLM steps and sleeping")

	// Verify the LLM prompt saw the actionable resolve_tool_error reminder on the
	// failed tool output, while persisted SQLite Message.Content remains untouched.
	reqs := env.llm.requestsFor(botA.Model)
	if len(reqs) != 3 {
		t.Fatalf("LLM requests = %d, want 3", len(reqs))
	}
	wantPromptTag := `[tool_call_id: call_fail_jq — once you fix this error, call resolve_tool_error(tool_call_id="call_fail_jq", resolution="...")]`
	sawPromptCallID := false
	for _, cm := range reqs[1].Messages {
		if cm.Role == "tool" && cm.ToolCallID == "call_fail_jq" && strings.Contains(cm.Content, wantPromptTag) {
			sawPromptCallID = true
		}
	}
	if !sawPromptCallID {
		t.Fatalf("second LLM request missing %s on failed tool result: %+v", wantPromptTag, reqs[1].Messages)
	}

	msgs, err := env.store.ListMessages(ctx, botA.ID, 0, 0)
	if err != nil {
		t.Fatalf("ListMessages botA: %v", err)
	}
	var failedMsg, resolveToolMsg *model.Message
	for i := range msgs {
		if msgs[i].Role == "tool" && msgs[i].ToolCallID == "call_fail_jq" {
			failedMsg = &msgs[i]
		}
		if msgs[i].Role == "tool" && msgs[i].ToolCallID == "call_resolve_jq" {
			resolveToolMsg = &msgs[i]
		}
	}
	if failedMsg == nil {
		t.Fatalf("failed tool message not found in %+v", msgs)
	}
	if strings.Contains(failedMsg.Content, "[tool_call_id:") {
		t.Fatalf("persisted Message.Content polluted with prompt tag: %q", failedMsg.Content)
	}
	if !failedMsg.ToolErrorResolved || failedMsg.ToolErrorResolution != resolutionNote {
		t.Fatalf("failedMsg not marked resolved: %+v", failedMsg)
	}
	if resolveToolMsg == nil || strings.HasPrefix(resolveToolMsg.Content, "error: ") || len(resolveToolMsg.Content) > 160 {
		t.Fatalf("unexpected resolve_tool_error result message: %+v", resolveToolMsg)
	}

	// Verify pod-scoped message_updated SSE event was broadcast with the updated Message.
	evts := drainEvents(t, sub)
	var gotUpdated *model.Message
	for _, ev := range evts {
		if ev.Type == "message_updated" && ev.PodID == pod.ID && ev.BotID == botA.ID {
			if m, ok := ev.Payload.(model.Message); ok && m.ToolCallID == "call_fail_jq" {
				mc := m
				gotUpdated = &mc
			}
		}
	}
	if gotUpdated == nil {
		t.Fatalf("expected message_updated SSE event for call_fail_jq, got %+v", evts)
	}
	if gotUpdated.Seq != failedMsg.Seq || !gotUpdated.ToolErrorResolved || gotUpdated.ToolErrorResolution != resolutionNote {
		t.Fatalf("unexpected message_updated payload: %+v", gotUpdated)
	}

	// Wrong-bot scoping & task scoping: botB and child taskA must NOT be able to
	// resolve another bot's tool_call_id, while taskA CAN resolve its own tool error.
	tcB := &toolCtx{engine: env.engine, ctx: ctx, pod: pod, bot: botB, chainID: "c-b"}
	if out := env.engine.executeTool(tcB, model.ToolCall{
		ID:       "call_hijack",
		Type:     "function",
		Function: model.ToolCallFunction{Name: "resolve_tool_error", Arguments: `{"tool_call_id":"call_fail_jq","resolution":"hijack"}`},
	}); !strings.HasPrefix(out, "error: ") {
		t.Fatalf("expected wrong-bot resolve_tool_error to fail, got %q", out)
	}
	for _, ev := range drainEvents(t, sub) {
		if ev.Type == "message_updated" {
			t.Fatalf("unexpected message_updated broadcast on rejected wrong-bot call: %+v", ev)
		}
	}

	// Seed a failed tool result on taskA and verify taskA can resolve its own error
	// (without a resolution note) and cannot resolve parent botA's tool_call_id.
	taskToolMsg, err := env.store.AppendMessage(ctx, model.Message{
		BotID:      taskA.ID,
		PodID:      pod.ID,
		Role:       "tool",
		EventType:  model.EventToolResult,
		Content:    "error: file not found",
		ToolCallID: "call_task_err",
	})
	if err != nil {
		t.Fatalf("AppendMessage taskA: %v", err)
	}
	tcTask := &toolCtx{engine: env.engine, ctx: ctx, pod: pod, bot: taskA, chainID: "c-t"}
	if out := env.engine.executeTool(tcTask, model.ToolCall{
		ID:       "call_task_cross",
		Type:     "function",
		Function: model.ToolCallFunction{Name: "resolve_tool_error", Arguments: `{"tool_call_id":"call_fail_jq"}`},
	}); !strings.HasPrefix(out, "error: ") {
		t.Fatalf("expected task cross-bot resolve_tool_error to fail, got %q", out)
	}
	if out := env.engine.executeTool(tcTask, model.ToolCall{
		ID:       "call_task_ok",
		Type:     "function",
		Function: model.ToolCallFunction{Name: "resolve_tool_error", Arguments: `{"tool_call_id":"call_task_err"}`},
	}); strings.HasPrefix(out, "error: ") {
		t.Fatalf("task resolve_tool_error failed: %q", out)
	}
	taskEvents := drainEvents(t, sub)
	sawTaskSSE := false
	for _, ev := range taskEvents {
		if ev.Type == "message_updated" && ev.PodID == pod.ID && ev.BotID == taskA.ID {
			if m, ok := ev.Payload.(model.Message); ok && m.Seq == taskToolMsg.Seq && m.ToolErrorResolved && m.ToolErrorResolution == "" {
				sawTaskSSE = true
			}
		}
	}
	if !sawTaskSSE {
		t.Fatalf("expected message_updated SSE event for taskA tool resolution, got %+v", taskEvents)
	}

	// Non-error tool results must not be resolvable via resolve_tool_error.
	if out := env.engine.executeTool(tcTask, model.ToolCall{
		ID:       "call_task_resolve_non_err",
		Type:     "function",
		Function: model.ToolCallFunction{Name: "resolve_tool_error", Arguments: `{"tool_call_id":"call_fix_jq"}`},
	}); !strings.HasPrefix(out, "error: ") {
		t.Fatalf("expected non-error tool call resolve_tool_error to fail, got %q", out)
	}
	tcA := &toolCtx{engine: env.engine, ctx: ctx, pod: pod, bot: botA, chainID: "c-a"}
	if out := env.engine.executeTool(tcA, model.ToolCall{
		ID:       "call_botA_resolve_non_err",
		Type:     "function",
		Function: model.ToolCallFunction{Name: "resolve_tool_error", Arguments: `{"tool_call_id":"call_fix_jq"}`},
	}); !strings.HasPrefix(out, "error: ") {
		t.Fatalf("expected non-error tool call resolve_tool_error on owning bot to fail, got %q", out)
	}
}

func TestDeliverWebhookIdempotencySequentialAndConcurrent(t *testing.T) {
	env, ctx := newTestEnv(t)
	pod := env.addPod("pod-wh-idem", "webapp")
	bot := env.addBot("bot-wh-idem", pod.ID, "coder")

	wh1 := model.Webhook{ID: "wh-1", Slug: "github-main", PodID: pod.ID, TargetBotID: bot.ID, PromptTemplate: "Event: {{payload}}", Enabled: true}
	wh2 := model.Webhook{ID: "wh-2", Slug: "github-aux", PodID: pod.ID, TargetBotID: bot.ID, PromptTemplate: "Aux: {{payload}}", Enabled: true}
	if _, err := env.store.CreateWebhook(ctx, wh1); err != nil {
		t.Fatal(err)
	}
	if _, err := env.store.CreateWebhook(ctx, wh2); err != nil {
		t.Fatal(err)
	}
	env.llm.byModel[bot.Model] = []model.ChatResponse{
		{Content: "turn 1"},
		{Content: "turn 2"},
		{Content: "turn 3"},
		{Content: "turn 4"},
	}

	sub, unsub := env.hub.Subscribe()
	defer unsub()

	// 1. Concurrent replay of the exact same webhook delivery ID produces 1 mailbox row,
	// 1 webhook_event message, 1 message_created SSE for webhook_event, and 1 bot wake.
	const callers = 16
	start := make(chan struct{})
	mbs := make([]model.MailboxEvent, callers)
	errs := make([]error, callers)
	var wg sync.WaitGroup
	wg.Add(callers)
	for i := 0; i < callers; i++ {
		i := i
		go func() {
			defer wg.Done()
			<-start
			mbs[i], errs[i] = env.engine.DeliverWebhook(
				ctx,
				wh1,
				map[string]string{"X-GitHub-Delivery": "deliv-123"},
				`{"action":"opened"}`,
				"",
			)
		}()
	}
	close(start)
	wg.Wait()

	admitted := 0
	deduped := 0
	firstID := ""
	for i := 0; i < callers; i++ {
		if errs[i] != nil {
			t.Fatalf("caller %d DeliverWebhook err: %v", i, errs[i])
		}
		if mbs[i].RequestID != "webhook:wh-1:deliv-123" {
			t.Fatalf("caller %d RequestID = %q, want webhook:wh-1:deliv-123", i, mbs[i].RequestID)
		}
		if firstID == "" {
			firstID = mbs[i].ID
		} else if mbs[i].ID != firstID {
			t.Fatalf("caller %d ID = %q, want %q", i, mbs[i].ID, firstID)
		}
		if mbs[i].Deduplicated {
			deduped++
		} else {
			admitted++
		}
	}
	if admitted != 1 || deduped != callers-1 {
		t.Fatalf("admitted=%d deduped=%d, want 1 and %d", admitted, deduped, callers-1)
	}

	waitFor(t, func() bool {
		env.store.mu.Lock()
		defer env.store.mu.Unlock()
		return len(env.store.mailbox[bot.ID]) == 1 && env.store.mailbox[bot.ID][0].Status == model.MailboxDone
	}, "single webhook turn completed")

	// Sequential replay after turn completion (via both DeliverWebhook and TriggerWebhook) is also a no-op.
	seqDup, err := env.engine.DeliverWebhook(ctx, wh1, map[string]string{"x-github-delivery": "  deliv-123  "}, `{"action":"opened"}`, "")
	if err != nil {
		t.Fatalf("sequential DeliverWebhook replay: %v", err)
	}
	if !seqDup.Deduplicated || seqDup.ID != firstID {
		t.Fatalf("seqDup = %+v, want Deduplicated=true ID=%s", seqDup, firstID)
	}
	trigID, err := env.engine.TriggerWebhook(ctx, wh1, map[string]string{"X-GitHub-Delivery": "deliv-123"}, `{"action":"opened"}`)
	if err != nil || trigID != firstID {
		t.Fatalf("TriggerWebhook replay = (%q, %v), want (%q, nil)", trigID, err, firstID)
	}

	if got := env.llm.requestCount(); got != 1 {
		t.Fatalf("LLM request count = %d, want 1", got)
	}
	msgs, _ := env.store.ListMessages(ctx, bot.ID, 0, 0)
	whMsgCount := 0
	for _, m := range msgs {
		if m.EventType == model.EventWebhook {
			whMsgCount++
		}
	}
	if whMsgCount != 1 {
		t.Fatalf("persisted webhook_event messages = %d, want 1 (all=%+v)", whMsgCount, msgs)
	}
	whSSECount := 0
	for _, ev := range drainEvents(t, sub) {
		if ev.Type == "message_created" {
			if m, ok := ev.Payload.(model.Message); ok && m.EventType == model.EventWebhook {
				whSSECount++
			}
		}
	}
	if whSSECount != 1 {
		t.Fatalf("webhook_event message_created SSE count = %d, want 1", whSSECount)
	}

	// 2. Different webhook targeting the SAME bot with the same raw delivery ID does NOT collide.
	mbWh2, err := env.engine.DeliverWebhook(ctx, wh2, map[string]string{"X-GitHub-Delivery": "deliv-123"}, `{"action":"aux"}`, "")
	if err != nil {
		t.Fatalf("wh2 DeliverWebhook: %v", err)
	}
	if mbWh2.Deduplicated || mbWh2.ID == firstID || mbWh2.RequestID != "webhook:wh-2:deliv-123" {
		t.Fatalf("expected distinct admission for wh2, got %+v", mbWh2)
	}
	waitFor(t, func() bool { return env.llm.requestCount() == 2 }, "wh2 turn")

	// 3. Different delivery ID and omitted header on wh1 still enqueue normally.
	mbNext, err := env.engine.DeliverWebhook(ctx, wh1, map[string]string{"X-GitHub-Delivery": "deliv-456"}, `{"action":"synchronize"}`, "")
	if err != nil || mbNext.Deduplicated || mbNext.ID == firstID {
		t.Fatalf("distinct delivery ID failed: %+v, %v", mbNext, err)
	}
	waitFor(t, func() bool { return env.llm.requestCount() == 3 }, "deliv-456 turn")

	mbNoHdr, err := env.engine.DeliverWebhook(ctx, wh1, nil, `{"action":"closed"}`, "")
	if err != nil || mbNoHdr.Deduplicated || mbNoHdr.RequestID != "" {
		t.Fatalf("omitted header delivery failed: %+v, %v", mbNoHdr, err)
	}
	waitFor(t, func() bool { return env.llm.requestCount() == 4 }, "no-header turn")
}

func TestDeliverWebhookRollsBackAdmittingReservationOnAppendFailure(t *testing.T) {
	env, ctx := newTestEnv(t)
	pod := env.addPod("pod-wh-rb", "webapp")
	bot := env.addBot("bot-wh-rb", pod.ID, "coder")
	wh := model.Webhook{ID: "wh-rb", Slug: "github-rb", PodID: pod.ID, TargetBotID: bot.ID, PromptTemplate: "Event: {{payload}}", Enabled: true}
	if _, err := env.store.CreateWebhook(ctx, wh); err != nil {
		t.Fatal(err)
	}
	env.llm.byModel[bot.Model] = []model.ChatResponse{
		{Content: "recovered turn 1"},
		{Content: "recovered turn 2"},
		{Content: "recovered turn 3"},
		{Content: "recovered turn 4"},
	}

	sub, unsub := env.hub.Subscribe()
	defer unsub()

	// 1. First delivery fails in AppendMessage -> reservation row MUST be deleted
	// (never left as 'failed'), zero messages/SSE/wakes, and a subsequent retry
	// with the same X-GitHub-Delivery succeeds cleanly.
	env.store.mu.Lock()
	env.store.failNextAppend = fmt.Errorf("simulated append failure")
	env.store.mu.Unlock()

	if _, err := env.engine.DeliverWebhook(ctx, wh, map[string]string{"X-GitHub-Delivery": "deliv-rb-1"}, `{"seq":1}`, ""); err == nil {
		t.Fatal("expected DeliverWebhook error when AppendMessage fails")
	}
	env.store.mu.Lock()
	mbLenAfterFail := len(env.store.mailbox[bot.ID])
	msgLenAfterFail := len(env.store.messages[bot.ID])
	env.store.mu.Unlock()
	if mbLenAfterFail != 0 || msgLenAfterFail != 0 {
		t.Fatalf("expected clean rollback after AppendMessage failure, got mailbox=%d messages=%d", mbLenAfterFail, msgLenAfterFail)
	}
	if got := env.llm.requestCount(); got != 0 {
		t.Fatalf("expected 0 LLM turns after failed admission, got %d", got)
	}

	// Retry the exact same delivery ID -> must NOT be falsely deduplicated.
	retried, err := env.engine.DeliverWebhook(ctx, wh, map[string]string{"X-GitHub-Delivery": "deliv-rb-1"}, `{"seq":1}`, "")
	if err != nil {
		t.Fatalf("retry DeliverWebhook after AppendMessage failure: %v", err)
	}
	if retried.Deduplicated || retried.ID == "" || retried.RequestID != "webhook:wh-rb:deliv-rb-1" {
		t.Fatalf("expected fresh admission on retry, got %+v", retried)
	}
	waitFor(t, func() bool {
		env.store.mu.Lock()
		defer env.store.mu.Unlock()
		return len(env.store.mailbox[bot.ID]) == 1 && env.store.mailbox[bot.ID][0].Status == model.MailboxDone
	}, "retried webhook turn completed")
	if got := env.llm.requestCount(); got != 1 {
		t.Fatalf("LLM request count after retry = %d, want 1", got)
	}

	// 2. Double failure (AppendMessage fails AND DeleteAdmittingMailboxEvent also fails)
	// leaves 'admitting' (not 'failed'), and the next healthy retry cleans up the
	// unmaterialized 'admitting' row and delivers cleanly.
	env.store.mu.Lock()
	env.store.failNextAppend = fmt.Errorf("simulated append outage")
	env.store.failNextDeleteAdmit = fmt.Errorf("simulated delete outage")
	env.store.mu.Unlock()

	if _, err := env.engine.DeliverWebhook(ctx, wh, map[string]string{"X-GitHub-Delivery": "deliv-rb-2"}, `{"seq":2}`, ""); err == nil {
		t.Fatal("expected DeliverWebhook error on double outage")
	}
	env.store.mu.Lock()
	if len(env.store.mailbox[bot.ID]) != 2 || env.store.mailbox[bot.ID][1].Status != model.MailboxAdmitting {
		st := env.store.mailbox[bot.ID]
		env.store.mu.Unlock()
		t.Fatalf("expected uncleaned reservation to remain in 'admitting' (not 'failed'), got %+v", st)
	}
	env.store.mu.Unlock()

	retried2, err := env.engine.DeliverWebhook(ctx, wh, map[string]string{"X-GitHub-Delivery": "deliv-rb-2"}, `{"seq":2}`, "")
	if err != nil || retried2.Deduplicated {
		t.Fatalf("retry after double outage = (%+v, %v), want fresh admission", retried2, err)
	}
	waitFor(t, func() bool { return env.llm.requestCount() == 2 }, "second recovered turn")

	// 3. Transient single-shot failure in UpdateMailboxStatus(..., MailboxPending)
	// after AppendMessage succeeded recovers via immediate retry with 1 message and 1 turn.
	_ = drainEvents(t, sub)
	env.store.mu.Lock()
	env.store.failNextUpdateStatus = fmt.Errorf("transient busy on status promotion")
	env.store.mu.Unlock()

	promoted, err := env.engine.DeliverWebhook(ctx, wh, map[string]string{"X-GitHub-Delivery": "deliv-rb-3"}, `{"seq":3}`, "")
	if err != nil || promoted.Deduplicated {
		t.Fatalf("DeliverWebhook with transient UpdateMailboxStatus error = (%+v, %v)", promoted, err)
	}
	waitFor(t, func() bool { return env.llm.requestCount() == 3 }, "promoted turn")

	// 4. Persistent failure of BOTH UpdateMailboxStatus attempts on first call leaves
	// the already-materialized message + 'admitting' row promotable; the caller's next
	// retry promotes it to 'pending' and wakes the bot WITHOUT duplicating the message!
	env.store.mu.Lock()
	env.store.failNextUpdateStatus = fmt.Errorf("persistent status update outage")
	env.store.failNextUpdateStatusCount = 2
	env.store.mu.Unlock()

	if _, err := env.engine.DeliverWebhook(ctx, wh, map[string]string{"X-GitHub-Delivery": "deliv-rb-4"}, `{"seq":4}`, ""); err == nil {
		t.Fatal("expected DeliverWebhook error when both status promotion attempts fail")
	}
	promotedOnRetry, err := env.engine.DeliverWebhook(ctx, wh, map[string]string{"X-GitHub-Delivery": "deliv-rb-4"}, `{"seq":4}`, "")
	if err != nil || promotedOnRetry.Deduplicated {
		t.Fatalf("expected retry to promote materialized admitting row, got (%+v, %v)", promotedOnRetry, err)
	}
	waitFor(t, func() bool { return env.llm.requestCount() == 4 }, "cross-call promoted turn")

	msgs, _ := env.store.ListMessages(ctx, bot.ID, 0, 0)
	whMsgs := 0
	for _, m := range msgs {
		if m.EventType == model.EventWebhook {
			whMsgs++
		}
	}
	if whMsgs != 4 {
		t.Fatalf("total persisted webhook_event messages = %d, want 4", whMsgs)
	}
}
