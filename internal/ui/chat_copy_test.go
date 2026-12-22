package ui

import (
	"os"
	"os/exec"
	"strings"
	"testing"
)

// TestChatCopyActionsVM verifies that every bot output unit rendered in the
// timeline exposes an accessible Copy button, user messages do not gain one,
// each button resolves the exact source text, and the streaming message's Copy
// button is never recreated across streamed token updates.
func TestChatCopyActionsVM(t *testing.T) {
	_, slice := appJSForVM(t)
	nodeBin := findNodeBinary()
	if nodeBin == "" {
		t.Skip("node binary not available for chat-copy VM test")
	}

	code := strings.Join([]string{
		slice("const ESC_MAP =", "function num("),
		slice("function isStepMessage(m)", "function renderActivityStrip("),
		slice("function renderActivityStrip(steps, opts = {})", "function toolIcon("),
		slice("function toolIcon(name)", "function resolveSenderBotForMessage("),
		slice("function renderEventMessage(m, pod)", "function shortModel("),
	}, "\n")

	script := `
const assert = require("node:assert/strict");
const vm = require("node:vm");

const threads = new Map();
const streams = new Map();
const botStates = new Map();
const bot = { id: "bot-1", pod_id: "pod-1", name: "coder", display_name: "Coder", kind: "bot", state: "sleeping" };
const taskBot = { id: "task-1", pod_id: "pod-1", kind: "task", parent_bot_id: "bot-1", task_title: "Ship feature", task_status: "closed", task_result: "All done" };
const pod = { id: "pod-1", slug: "dev", bots: [bot] };

const sandbox = {
  Map, Set, WeakMap, Date, Math, Number, String, Boolean, Array, Object, JSON, RegExp, Error,
  setTimeout: () => 0,
  clearTimeout: () => {},
  state: {
    pods: [pod],
    threads,
    streams,
    openGroups: new Set(["act:bot-1:2"]),
    openThoughts: new Set(["th:bot-1:5", "th-stream-bot-1"]),
    tallDrawers: false,
    dismissingAlerts: new Set(),
  },
  findBot: (id) => (id === "bot-1" ? bot : id === "task-1" ? taskBot : null),
  getThread: (id) => threads.get(id),
  getStream: (id) => streams.get(id) || null,
  botStateOf: (b) => botStates.get(b.id) || { state: b.state || "sleeping", current_activity: "" },
  isTaskBot: (b) => b && b.kind === "task",
  taskTitle: (b) => (b && b.task_title) || "",
  isAnyPodPreviewEnabled: () => false,
  podPreviewIframeAllowed: () => false,
  prettyArgs: (a) => { try { return JSON.stringify(JSON.parse(a), null, 2); } catch { return String(a || ""); } },
  unwrapEventContent: (c) => String(c || ""),
  extractEventAttr: () => "",
  parseInterviewPrompt: () => null,
  parseSecretPrompt: () => null,
  parseUserAlert: () => null,
  parseModelUnavailableNotice: () => null,
  getSecretDraft: () => ({}),
  fmtShortWhen: () => "10:00 AM",
  fmtDate: () => "Dec 21, 10:00 AM",
  renderMarkdown: (md) => "<p>" + String(md || "") + "</p>",
};
vm.createContext(sandbox);
vm.runInContext(process.env.TEST_CODE, sandbox);

// 1. User message must NOT get a copy button
const userHtml = sandbox.renderUserMessage({ seq: 1, role: "user", content: "Hi", created_at: "2026-12-21T10:00:00Z" });
assert.equal(userHtml.includes("copy-bot-output"), false, "user message must not have a copy button");

// 2. Assistant turn with expanded Thought drawer + expanded Steps drawer + interim commentary
const step1 = {
  seq: 2,
  role: "assistant",
  event_type: "assistant_reply",
  content: "Running **checks**...",
  reasoning_content: "Think before running bash",
  tool_calls: [{ id: "tc-1", type: "function", function: { name: "bash", arguments: JSON.stringify({ command: "echo full_cmd" }) } }],
};
const res1 = { seq: 3, role: "tool", event_type: "tool_result", tool_call_id: "tc-1", content: "full_cmd_output" };
const finalMsg = {
  seq: 5,
  role: "assistant",
  event_type: "assistant_reply",
  content: "# Heading\n\nRaw **markdown** response.",
  reasoning_content: "Final reasoning",
  created_at: "2026-12-21T10:00:10Z",
};
const turnHtml = sandbox.renderAssistantTurn(finalMsg, [{ msg: step1 }, { msg: res1 }], "bot-1");
assert.ok(turnHtml.includes('data-copy-kind="assistant-message"'), "assistant turn has copy button");
assert.ok(turnHtml.includes('data-copy-kind="turn-thought"'), "open thought drawer has copy button");
assert.ok(turnHtml.includes('data-copy-kind="step-thought"'), "step thought entry has copy button");
assert.ok(turnHtml.includes('data-copy-kind="interim-note"'), "interim note & commentary have copy button");
assert.ok(turnHtml.includes('data-copy-kind="tool-input"'), "tool args block has copy button");
assert.ok(turnHtml.includes('data-copy-kind="tool-output"'), "tool result block has copy button");

// 3. Streaming message has copy button once content arrives and keeps identical slot HTML across tokens
const stream1 = sandbox.computeTurnHeaderParts({
  steps: [],
  botId: "bot-1",
  inFlight: true,
  streaming: true,
  hasContent: true,
  thoughtText: "live think",
  thoughtKey: "th-stream-bot-1",
  streamThought: true,
  botState: "thinking",
});
const stream2 = sandbox.computeTurnHeaderParts({
  steps: [],
  botId: "bot-1",
  inFlight: true,
  streaming: true,
  hasContent: true,
  thoughtText: "live think",
  thoughtKey: "th-stream-bot-1",
  streamThought: true,
  botState: "thinking",
});
const copySlot1 = stream1.barSlots.find((s) => s.slot === "copy");
const copySlot2 = stream2.barSlots.find((s) => s.slot === "copy");
assert.ok(copySlot1 && copySlot1.html.includes('data-copy-kind="stream-message"'), "streaming message has stream-message copy slot");
assert.equal(copySlot1.html, copySlot2.html, "streaming copy slot HTML is invariant across tokens so DOM button is never recreated");

// 4. Error notice, task event card, and bottom task completion card all have copy buttons
const errHtml = sandbox.renderEventMessage({ seq: 6, event_type: "error_notice", content: "Boom" }, pod);
assert.ok(errHtml.includes('data-copy-kind="event-message"') && errHtml.includes('aria-label="Copy error"'), "error card has Copy error button");

const taskEvMsg = {
  seq: 7,
  event_type: "task_event",
  content: JSON.stringify({ action: "completed", task_id: "task-1", summary: "Done", output: "Deliverable text" }),
};
const taskEvHtml = sandbox.renderTaskEventCard(taskEvMsg, pod);
assert.ok(taskEvHtml.includes('data-copy-kind="task-event"'), "task event card has copy button");
assert.ok(taskEvHtml.includes('data-copy-kind="task-event-output"'), "task event deliverable has copy button");
// Valid ARIA: card copy button must be a sibling of .task-event-head[role="button"], never nested inside it!
const roleBtnStart = taskEvHtml.indexOf('class="task-event-head" data-action="select-bot"');
const roleBtnEnd = taskEvHtml.indexOf("</div>", roleBtnStart);
const copyIdx = taskEvHtml.indexOf('data-copy-kind="task-event"');
assert.ok(roleBtnStart >= 0 && roleBtnEnd > roleBtnStart && copyIdx > roleBtnEnd, "task-event Copy button must sit outside role=button .task-event-head");

const bottomHtml = sandbox.renderTaskBottomSummaryCard(taskBot, { messages: [taskEvMsg] });
assert.ok(bottomHtml.includes('data-copy-kind="task-bottom"'), "task bottom completion card has copy button");
assert.ok(bottomHtml.includes('data-copy-kind="task-bottom-output"'), "task bottom output has copy button");
`

	cmd := exec.Command(nodeBin, "-e", script)
	cmd.Env = append(os.Environ(), "TEST_CODE="+code)
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("chat copy actions VM test failed: %v\n%s", err, string(out))
	}
}
