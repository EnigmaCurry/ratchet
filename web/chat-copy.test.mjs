// node --test web/chat-copy.test.mjs — unit tests for bot-output copy resolution & clipboard fallback
import assert from "node:assert/strict";
import { readFileSync } from "node:fs";
import { dirname, join } from "node:path";
import { test } from "node:test";
import { fileURLToPath } from "node:url";
import vm from "node:vm";

const here = dirname(fileURLToPath(import.meta.url));
const appJS = readFileSync(join(here, "app.js"), "utf8");

function slice(from, to) {
  const i = appJS.indexOf(from);
  assert.ok(i >= 0, `missing start anchor: ${from}`);
  const j = appJS.indexOf(to, i);
  assert.ok(j > i, `missing end anchor: ${to}`);
  return appJS.slice(i, j);
}

const code = [
  slice("const ESC_MAP =", "function num("),
  slice("function isStepMessage(m)", "function renderTurnInterimNotes("),
  slice("function parseTaskEventPayload(m)", "function renderCompactText("),
  slice("const copyBtnFeedbackTimers =", "// ---------------------------------------------------------------------------\n// Chat text pinch-to-zoom"),
].join("\n");

function makeSandbox(overrides = {}) {
  const toasts = [];
  const sandbox = {
    Map,
    Set,
    WeakMap,
    Array,
    Object,
    String,
    Number,
    Boolean,
    JSON,
    Math,
    setTimeout: (fn) => {
      const t = { unref() {} };
      sandbox._timers.push(fn);
      return t;
    },
    clearTimeout: () => {},
    _timers: [],
    toasts,
    toast: (msg, kind) => toasts.push({ msg, kind }),
    prettyArgs: (raw) => {
      try {
        return JSON.stringify(JSON.parse(raw), null, 2);
      } catch {
        return String(raw || "");
      }
    },
    unwrapEventContent: (s) => String(s || "").replace(/^<[^>]+>\n?/, "").replace(/\n?<\/[^>]+>$/, ""),
    parseUserAlert: (m) => {
      try {
        return JSON.parse(m.content);
      } catch {
        return null;
      }
    },
    taskTitle: (b) => b.task_title || b.name || "",
    ...overrides,
  };
  vm.createContext(sandbox);
  vm.runInContext(code, sandbox);
  return sandbox;
}

test("extractToolCallCopyInput returns raw full command for bash/monitor and formatted args for others", () => {
  const sb = makeSandbox();
  const longBash = `export PATH="/a/b:$PATH"\npython3 -c 'print("hello world")' --flag-one --flag-two --flag-three 2>&1 | tail -n 50`;
  assert.equal(sb.extractToolCallCopyInput("bash", JSON.stringify({ command: longBash })), longBash);

  const monCmd = `tail -f /var/log/app.log | grep --line-buffered ERROR`;
  assert.equal(
    sb.extractToolCallCopyInput("monitor", JSON.stringify({ description: "Watch errors", command: monCmd, persistent: true })),
    monCmd
  );

  assert.equal(
    sb.extractToolCallCopyInput("write_file", JSON.stringify({ path: "/workspace/a.txt", content: "hi" })),
    JSON.stringify({ path: "/workspace/a.txt", content: "hi" }, null, 2)
  );
});

test("resolveBotOutputCopyText returns exact original source for every bot output kind", () => {
  const sb = makeSandbox();
  const longOutput = "line\n".repeat(5000) + "END_OF_FULL_OUTPUT";
  const bashCmd = "export FOO=1\ngo test -race ./internal/ui/...";
  const thread = {
    messages: [
      { seq: 1, role: "user", event_type: "user_message", content: "Run tests" },
      {
        seq: 2,
        role: "assistant",
        event_type: "assistant_reply",
        content: "Checking **tests** now.",
        reasoning_content: "Step 1 thinking",
        tool_calls: [
          { id: "call-bash", type: "function", function: { name: "bash", arguments: JSON.stringify({ command: bashCmd }) } },
          { id: "call-read", type: "function", function: { name: "read_file", arguments: JSON.stringify({ path: "/workspace/README.md" }) } },
        ],
      },
      { seq: 3, role: "tool", event_type: "tool_result", tool_call_id: "call-bash", content: longOutput },
      { seq: 4, role: "tool", event_type: "tool_result", tool_call_id: "call-read", content: "# Readme\n" },
      {
        seq: 5,
        role: "assistant",
        event_type: "assistant_reply",
        content: "## Done\n\nAll `tests` **passed**.\n\n```go\nfmt.Println(1)\n```",
        reasoning_content: "Final thinking",
      },
      { seq: 6, role: "system", event_type: "error_notice", content: "HTTP 502 upstream timeout" },
      { seq: 7, role: "user", event_type: "bot_message", content: "<bot_message from=\"ops\">\nDeploy **complete**.\n</bot_message>" },
      { seq: 8, role: "assistant", event_type: "user_alert", content: JSON.stringify({ id: "al-1", title: "Disk 95%", message: "Clean `/tmp` now." }) },
      {
        seq: 9,
        role: "system",
        event_type: "task_event",
        content: JSON.stringify({
          action: "completed",
          task_id: "t-1",
          task_title: "Audit logs",
          summary: "Audited 12 services",
          output: "Full deliverable report body\nLine 2",
          facts: "0 critical issues",
        }),
      },
      {
        seq: 10,
        role: "assistant",
        event_type: "assistant_reply",
        content: "",
        reasoning_content: "Trailing step thought",
        tool_calls: [{ id: "call-live", type: "function", function: { name: "monitor", arguments: JSON.stringify({ command: "watch -n1 uptime" }) } }],
      },
    ],
  };
  const stream = { botId: "b1", content: "Streaming **partial** answer", reasoning: "Live reasoning token" };
  const bot = { id: "t-1", kind: "task", task_title: "Audit logs", task_status: "closed", task_result: "Audited 12 services" };
  const ctx = { thread, stream, bot };

  assert.equal(
    sb.resolveBotOutputCopyText({ copyKind: "assistant-message", msgSeq: "5" }, ctx),
    "## Done\n\nAll `tests` **passed**.\n\n```go\nfmt.Println(1)\n```"
  );
  assert.equal(sb.resolveBotOutputCopyText({ copyKind: "stream-message" }, ctx), "Streaming **partial** answer");
  assert.equal(sb.resolveBotOutputCopyText({ copyKind: "turn-thought", msgSeq: "5" }, ctx), "Step 1 thinking\n\nFinal thinking");
  assert.equal(sb.resolveBotOutputCopyText({ copyKind: "stream-thought" }, ctx), "Trailing step thought\n\nLive reasoning token");
  assert.equal(sb.resolveBotOutputCopyText({ copyKind: "step-thought", stepSeq: "2" }, ctx), "Step 1 thinking");
  assert.equal(sb.resolveBotOutputCopyText({ copyKind: "interim-note", stepSeq: "2" }, ctx), "Checking **tests** now.");
  assert.equal(sb.resolveBotOutputCopyText({ copyKind: "tool-input", stepSeq: "2", toolCallId: "call-bash" }, ctx), bashCmd);
  assert.equal(
    sb.resolveBotOutputCopyText({ copyKind: "tool-input", stepSeq: "2", toolCallId: "call-read" }, ctx),
    JSON.stringify({ path: "/workspace/README.md" }, null, 2)
  );
  assert.equal(sb.resolveBotOutputCopyText({ copyKind: "tool-input", stepSeq: "10", toolCallId: "call-live" }, ctx), "watch -n1 uptime");
  assert.equal(sb.resolveBotOutputCopyText({ copyKind: "tool-output", resultSeq: "3", toolCallId: "call-bash" }, ctx), longOutput);
  assert.equal(sb.resolveBotOutputCopyText({ copyKind: "event-message", msgSeq: "6" }, ctx), "HTTP 502 upstream timeout");
  assert.equal(sb.resolveBotOutputCopyText({ copyKind: "bot-inbound", msgSeq: "7" }, ctx), "Deploy **complete**.");
  assert.equal(sb.resolveBotOutputCopyText({ copyKind: "alert-card", msgSeq: "8" }, ctx), "Disk 95%\n\nClean `/tmp` now.");
  assert.equal(
    sb.resolveBotOutputCopyText({ copyKind: "task-event", msgSeq: "9" }, ctx),
    "Audited 12 services\n\nFull deliverable report body\nLine 2\n\nFacts:\n0 critical issues"
  );
  assert.equal(sb.resolveBotOutputCopyText({ copyKind: "task-event-output", msgSeq: "9" }, ctx), "Full deliverable report body\nLine 2");
  assert.equal(
    sb.resolveBotOutputCopyText({ copyKind: "task-bottom" }, ctx),
    "Audited 12 services\n\nFull deliverable report body\nLine 2\n\nFacts:\n0 critical issues"
  );
  assert.equal(sb.resolveBotOutputCopyText({ copyKind: "task-bottom-output" }, ctx), "Full deliverable report body\nLine 2");
});

test("copyToClipboard uses navigator.clipboard, falls back to execCommand on HTTP/rejection, and toasts on failure", async () => {
  // 1. Async navigator.clipboard.writeText succeeds
  let wrote = "";
  const btn1 = { classList: { _s: new Set(), add(c) { this._s.add(c); }, remove(c) { this._s.delete(c); } } };
  const sb1 = makeSandbox({
    navigator: {
      clipboard: {
        writeText: async (t) => {
          wrote = t;
        },
      },
    },
  });
  await sb1.copyToClipboard("hello async", btn1);
  assert.equal(wrote, "hello async");
  assert.deepEqual(sb1.toasts, [{ msg: "Copied", kind: "ok" }]);
  assert.ok(btn1.classList._s.has("copied"));

  // 2. navigator.clipboard unavailable (plain HTTP LAN) -> execCommand fallback succeeds & preserves selection
  let fallbackCopied = "";
  let rangeRestored = false;
  const fakeRange = { cloneRange() { return this; } };
  const fakeSel = {
    rangeCount: 1,
    getRangeAt: () => fakeRange,
    removeAllRanges() {},
    addRange(r) { if (r === fakeRange) rangeRestored = true; },
  };
  let appendedTa = null;
  const sb2 = makeSandbox({
    navigator: {},
    window: { getSelection: () => fakeSel },
    document: {
      activeElement: null,
      body: {
        appendChild(el) { appendedTa = el; },
      },
      createElement() {
        return {
          value: "",
          style: {},
          setAttribute() {},
          focus() {},
          select() {},
          setSelectionRange() {},
          remove() {},
        };
      },
      execCommand(cmd) {
        if (cmd === "copy" && appendedTa) {
          fallbackCopied = appendedTa.value;
          return true;
        }
        return false;
      },
    },
  });
  sb2.copyToClipboard("plain http fallback");
  assert.equal(fallbackCopied, "plain http fallback");
  assert.equal(rangeRestored, true);
  assert.deepEqual(sb2.toasts, [{ msg: "Copied", kind: "ok" }]);

  // 3. navigator.clipboard rejects AND execCommand fails -> visible error toast
  const sb3 = makeSandbox({
    navigator: {
      clipboard: {
        writeText: () => Promise.reject(new Error("NotAllowedError")),
      },
    },
    document: {
      body: { appendChild() {} },
      createElement: () => ({ value: "", style: {}, setAttribute() {}, focus() {}, select() {}, remove() {} }),
      execCommand: () => false,
    },
  });
  await sb3.copyToClipboard("cannot copy");
  assert.deepEqual(sb3.toasts, [{ msg: "Copy failed", kind: "error" }]);
});
