import test from "node:test";
import assert from "node:assert/strict";
import fs from "node:fs";
import path from "node:path";
import vm from "node:vm";
import { fileURLToPath } from "node:url";
import { withEvents } from "./settings-form.js";
import {
  STARTER_BASH_APPROVAL_RULES,
  normalizeBashApprovalPolicy,
  validateBashApprovalPolicyDraft,
  matchBashGlob,
  patternSubsumesAskRule,
  parseBashApprovalPrompt,
  parseBashApprovalDecision,
  computeBashApprovalState,
  approvalArrived,
  approvalDecided,
  askApprovals,
  takeLoadedApprovals,
  formatDecisionBadge,
  oneLineHTML,
  decisionToast,
  writeFailedToast,
  approvedResultBadge,
  formatApprovalExpiry,
  formatWakeSourceBadge,
  renderBashApprovalCardHTML,
  renderPodBashApprovalSectionHTML,
  bashWritesNoteHTML,
  envTextareaHTML,
  syncBashWritesNote,
  renderBashApprovalDecisionRowHTML,
  renderBashApprovalRuleNoteHTML,
  renderBashApprovalRuleRowHTML,
  renderPresetConfirmHTML,
  planStarterPreset,
  retiredRuleInfo,
  writerRuleNote,
  noEffectRuleNote,
  fileRuleNote,
  reasonHTML,
  renderTestedCommandsHTML,
  hasHiddenChars,
  visibleText,
  MAX_BASH_APPROVAL_RULES,
  bashApprovalPolicyToSave,
  renderRestoreWarningsHTML,
} from "./bash-approval.js";

const __dirname = path.dirname(fileURLToPath(import.meta.url));
const appJS = fs.readFileSync(path.join(__dirname, "app.js"), "utf8");

function extractAppFunction(src, fnName) {
  const sig = `function ${fnName}(`;
  const start = src.indexOf(sig);
  assert.notEqual(start, -1, `could not find ${sig} in web/app.js`);
  const braceStart = src.indexOf("{", start);
  let depth = 0;
  let inStr = null;
  let escaped = false;
  for (let i = braceStart; i < src.length; i++) {
    const c = src[i];
    if (inStr) {
      if (escaped) {
        escaped = false;
      } else if (c === "\\") {
        escaped = true;
      } else if (c === inStr) {
        inStr = null;
      }
      continue;
    }
    if (c === '"' || c === "'" || c === "`") {
      inStr = c;
      continue;
    }
    if (c === "{") depth++;
    else if (c === "}") {
      depth--;
      if (depth === 0) return src.slice(start, i + 1);
    }
  }
  throw new Error(`unterminated function ${fnName}`);
}

test("normalizeBashApprovalPolicy preserves explicit timeout_hours=0 and defaults nil to 24", () => {
  const def = normalizeBashApprovalPolicy(null);
  assert.equal(def.mode, "off");
  assert.equal(def.timeout_hours, 24);
  assert.deepEqual(def.rules, []);

  const never = normalizeBashApprovalPolicy({ mode: "RULES", timeout_hours: 0, rules: [{ action: "ASK", pattern: "rm *" }] });
  assert.equal(never.mode, "rules");
  assert.equal(never.timeout_hours, 0);
  assert.deepEqual(never.rules, [{ action: "ask", pattern: "rm *" }]);
});

test("validateBashApprovalPolicyDraft catches invalid timeout, mode, and patterns", () => {
  assert.equal(validateBashApprovalPolicyDraft({ mode: "bogus" }).ok, false);
  assert.equal(validateBashApprovalPolicyDraft({ mode: "rules", timeout_hours: "-1" }).ok, false);
  assert.equal(validateBashApprovalPolicyDraft({ mode: "rules", rules: [{ action: "ask", pattern: "rm\n-rf" }] }).ok, false);
  const ok = validateBashApprovalPolicyDraft({
    mode: "rules",
    timeout_hours: "0",
    rules: [{ action: "allow", pattern: "git status", comment: "safe" }],
  });
  assert.equal(ok.ok, true);
  assert.equal(ok.policy.timeout_hours, 0);
  assert.equal(ok.policy.rules.length, 1);
});

test("computeBashApprovalState stays active across user_message and clears on decision or expiry", () => {
  const now = Date.parse("2026-12-22T12:00:00Z");
  const prompt = {
    id: "apr-1",
    command: "rm -rf /workspace/a",
    cwd: "/workspace",
    expires_at: "2026-12-23T12:00:00Z",
  };
  const thread = {
    loaded: false,
    messages: [
      { seq: 1, event_type: "bash_approval_prompt", content: JSON.stringify(prompt) },
      { seq: 2, event_type: "user_message", role: "user", content: "still there?" },
    ],
  };
  let st = computeBashApprovalState(thread, now);
  assert.equal(st.activeIds.has("apr-1"), true, "user_message must NOT clear active approval");

  // Past expiry clears activeIds.
  st = computeBashApprovalState(thread, Date.parse("2026-12-23T12:00:01Z"));
  assert.equal(st.activeIds.has("apr-1"), false, "expired approval must not be active");

  // Explicit decision clears activeIds and populates decisionsById.
  thread.messages.push({
    seq: 3,
    event_type: "bash_approval_decision",
    content: JSON.stringify({ approval_id: "apr-1", verdict: "denied", who: "alice", reason: "nope" }),
  });
  st = computeBashApprovalState(thread, now);
  assert.equal(st.activeIds.has("apr-1"), false);
  assert.equal(st.decisionsById.get("apr-1").verdict, "denied");
});

// chat is a page with the chat of bot b1 and the functions of app.js that load it and take its
// events; everything else in app.js does nothing. api answers a load.
function chat(api, thread = { messages: [], checkpoints: [], loaded: false, loading: false }) {
  const env = {
    parseBashApprovalPrompt, parseBashApprovalDecision, approvalArrived, approvalDecided, askApprovals, takeLoadedApprovals, api,
    state: { threads: new Map([["b1", thread]]), streams: new Map(), openThoughts: new Set(), bashApprovalDrafts: new Map(), lastReadSeqByBot: new Map(), tileRoot: null },
    getThread: () => thread, document: { hidden: false },
  };
  const page = new Proxy(env, { has: (_t, k) => typeof k === "string" && !(k in globalThis && !(k in env)), get: (t, k) => (k === Symbol.unscopables ? undefined : k in t ? t[k] : () => null) });
  const src = ["loadThread", "handleMessageCreated", "dropPendingBashApproval", "handleBotBudgetPauseEvent"].map((name) => new RegExp(`^(?:async )?function ${name}\\([\\s\\S]*?^}`, "m").exec(appJS)[0]).join("\n");
  const fns = new Function("page", `with (page) { ${src}\nreturn { loadThread, handleMessageCreated, dropPendingBashApproval, handleBotBudgetPauseEvent }; }`)(page);
  const event = (seq, event_type, content) => ({ seq, event_type, role: "system", content: JSON.stringify(content) });
  const p = {
    thread,
    prompt: (id, seq) => event(seq, "bash_approval_prompt", { id, command: "make" }),
    decision: (id, seq) => event(seq, "bash_approval_decision", { approval_id: id, verdict: "approved", who: "alice" }),
    event: (payload) => fns.handleMessageCreated({ bot_id: "b1", payload }),
    pause: (paused) => fns.handleBotBudgetPauseEvent({ bot_id: "b1", payload: { paused, llm_model_id: "m" } }),
    drop: (id) => fns.dropPendingBashApproval("b1", id),
    load: (opts) => fns.loadThread("b1", opts),
    waiting: () => [...computeBashApprovalState(thread).activeIds].sort(),
  };
  return p;
}

test("an approval that arrives while the chat loads stays, a decided one does not come back (#250)", async () => {
  let during = () => {};
  let answer = {};
  const p = chat(async () => { const old = structuredClone(answer); await during(); return old; });
  // The answer was made before the prompt.
  during = () => p.event(p.prompt("a", 5));
  await p.load();
  assert.deepEqual(p.waiting(), ["a"]);
  assert.equal(p.thread.loaded, true);
  // It has the one of before, which is decided while it is under way, here or by the event.
  answer = { messages: [p.prompt("a", 5)], pending_approvals: [{ id: "a", command: "make" }] };
  for (const decide of [() => p.drop("a"), () => p.event(p.decision("a", 7))]) {
    during = () => { p.event(p.prompt("b", 6)); decide(); };
    await p.load();
    assert.deepEqual(p.waiting(), ["b"]);
  }
  during = () => {};
  await p.load();
  assert.ok(!p.waiting().includes("a"), "nor with a later answer that is older");
  // An answer that was asked for after all events says which wait.
  answer = { messages: [p.prompt("a", 5), p.prompt("b", 6), p.prompt("c", 8)], pending_approvals: [{ id: "c", command: "make" }] };
  await p.load();
  assert.deepEqual(p.waiting(), ["c"]);
  // Both have it: one card. A load that fails and one of older messages change nothing.
  during = () => p.event(p.prompt("c", 8));
  await p.load();
  assert.equal(p.thread.pendingApprovals.length, 1);
  during = () => { throw new Error("offline"); };
  await p.load();
  assert.deepEqual(p.waiting(), ["c"]);
  during = () => {};
  answer = {};
  await p.load({ older: true });
  assert.deepEqual(p.waiting(), ["c"]);
});

test("a budget pause that begins or ends while the chat loads is as the event says (#257)", async () => {
  let during = () => {};
  let answer = {};
  const p = chat(async () => { const old = structuredClone(answer); await during(); return old; });
  during = () => p.pause(true);
  await p.load();
  assert.equal(p.thread.budgetPause.llm_model_id, "m");
  answer = { budget_pause: { llm_model_id: "old" } };
  during = () => p.pause(false);
  await p.load();
  assert.equal(p.thread.budgetPause, null);
  // An answer that was asked for after the event counts.
  during = () => {};
  await p.load();
  assert.equal(p.thread.budgetPause.llm_model_id, "old");
  answer = {};
  await p.load();
  assert.equal(p.thread.budgetPause, null);
});

test("renderBashApprovalCardHTML hides always-allow for opaque or mode=all and enforces owner-only controls", () => {
  const basePrompt = {
    id: "apr-2",
    tool: "bash",
    command: "rm -rf /workspace/build",
    cwd: "/workspace/app",
    background: true,
    mode: "rules",
    can_always_allow: true,
    suggested_allow_pattern: "rm -rf *",
    wake_source: { event_type: "bot_message", sender: "coder", hop: 2, max_hops: 12, human_started: false },
    expires_at: "2026-12-23T12:00:00Z",
  };
  const now = Date.parse("2026-12-22T12:00:00Z");

  // Owner sees Approve, Deny, and editable Always Allow pattern.
  const ownerHTML = renderBashApprovalCardHTML(basePrompt, { botId: "b1", active: true, isOwner: true, nowMs: now });
  assert.match(ownerHTML, /bash-approval-approve/);
  assert.match(ownerHTML, /bash-approval-deny/);
  assert.match(ownerHTML, /bash-approval-always-allow/);
  assert.match(ownerHTML, /bot \(coder, hop 2\/12\)/);
  assert.match(ownerHTML, /background/);

  // Non-owner sees read-only notice, zero action buttons.
  const viewerHTML = renderBashApprovalCardHTML(basePrompt, { botId: "b1", active: true, isOwner: false, nowMs: now });
  assert.doesNotMatch(viewerHTML, /bash-approval-approve/);
  assert.match(viewerHTML, /Only the Pod owner/);

  // Opaque command hides always-allow and renders a plain-English reason.
  const opaqueHTML = renderBashApprovalCardHTML(
    {
      ...basePrompt,
      opaque: true,
      opaque_reason: "uses opaque shell builtin \"eval\"",
      reason: "Requires approval because the command uses opaque shell builtin \"eval\".",
      can_always_allow: false,
    },
    { botId: "b1", active: true, isOwner: true, nowMs: now }
  );
  assert.doesNotMatch(opaqueHTML, /bash-approval-always-allow/);
  assert.match(opaqueHTML, /cannot read this command, so no rule could allow it/i);
  assert.doesNotMatch(opaqueHTML, /\*syntax\./);

  // Dynamic-arg command (non-opaque, can_always_allow=false) explains why always-allow is unavailable.
  const dynHTML = renderBashApprovalCardHTML(
    {
      ...basePrompt,
      command: "rm $F /workspace",
      opaque: false,
      reason: 'Command with shell variable or substitution could match rule #6 (ask "rm -*r*").',
      can_always_allow: false,
    },
    { botId: "b1", active: true, isOwner: true, nowMs: now }
  );
  assert.doesNotMatch(dynHTML, /bash-approval-always-allow/);
  assert.match(dynHTML, /not fixed text \(a variable, wildcard, substitution, braces or here-document\)/i);

  // Destructive preset match enforces exact-match-only readonly pattern input.
  const exactOnlyHTML = renderBashApprovalCardHTML(
    { ...basePrompt, suggested_allow_pattern: "rm -rf /workspace/build", allow_pattern_exact_only: true },
    { botId: "b1", active: true, isOwner: true, nowMs: now }
  );
  assert.match(exactOnlyHTML, /readonly/);
  assert.match(exactOnlyHTML, /covers exactly this command/i);
  assert.ok(STARTER_BASH_APPROVAL_RULES.some((r) => r.pattern === "rm -rf /tmp/*/*"));
  assert.ok(STARTER_BASH_APPROVAL_RULES.some((r) => r.pattern === "rm -rf /tmp/*/"));
  assert.ok(STARTER_BASH_APPROVAL_RULES.some((r) => r.pattern === "rm -rf /var/tmp/*/*"));
  assert.ok(STARTER_BASH_APPROVAL_RULES.some((r) => r.pattern === "rm -rf /var/tmp/*/"));
  assert.ok(STARTER_BASH_APPROVAL_RULES.some((r) => r.pattern === "rm -r *"));
  assert.ok(STARTER_BASH_APPROVAL_RULES.some((r) => r.pattern === "rm * -r *"));
  assert.ok(STARTER_BASH_APPROVAL_RULES.some((r) => r.pattern === "find *-delete*"));
  assert.ok(STARTER_BASH_APPROVAL_RULES.some((r) => r.pattern === "git push -f *"));
  assert.ok(STARTER_BASH_APPROVAL_RULES.some((r) => r.pattern === "git push * -f *"));
  assert.ok(STARTER_BASH_APPROVAL_RULES.some((r) => r.pattern === "git push +*"));
  assert.ok(STARTER_BASH_APPROVAL_RULES.some((r) => r.pattern === "git push * +*"));
  assert.ok(STARTER_BASH_APPROVAL_RULES.some((r) => r.pattern === "git push *--mirror*"));
  assert.ok(STARTER_BASH_APPROVAL_RULES.some((r) => r.pattern === "git push *--delete*"));
  assert.ok(STARTER_BASH_APPROVAL_RULES.some((r) => r.pattern === "git push * -d *"));
  assert.ok(STARTER_BASH_APPROVAL_RULES.some((r) => r.pattern === "git push *--prune*"));
  assert.ok(STARTER_BASH_APPROVAL_RULES.some((r) => r.pattern === "git push * :*"));
  assert.ok(STARTER_BASH_APPROVAL_RULES.some((r) => r.pattern === "git -c*"));
  assert.ok(STARTER_BASH_APPROVAL_RULES.some((r) => r.pattern === "git --config-env*"));
  assert.ok(STARTER_BASH_APPROVAL_RULES.some((r) => r.pattern === "git --exec-path*"));
  // tar and rsync options are checked by the server's option lists; rules here
  // would only make every quoted or wildcard tar/rsync command ask.
  assert.ok(!STARTER_BASH_APPROVAL_RULES.some((r) => /^(tar|rsync) /.test(r.pattern)));
});

test("the warnings of a restored backup are one box, in order, with hidden characters shown", () => {
  const html = renderRestoreWarningsHTML(["mode first", "model \u202Egnp.exe", "<img src=x>"]);
  assert.match(html, /with 3 warnings/);
  assert.match(html, /<li dir="ltr">mode first<\/li><li[^>]*>model <span class="hidden-char">\\u202E<\/span>gnp\.exe<\/li>/);
  assert.doesNotMatch(html, /\u202E|<img/);
  assert.match(renderRestoreWarningsHTML(["x"]), /with a warning</);
});

test("a mode the owner chose is sent, also when the page knows it already", () => {
  const all = { mode: "all", rules: [] };
  assert.equal(bashApprovalPolicyToSave(all, { mode: "all" }, false), undefined);
  assert.equal(bashApprovalPolicyToSave(all, { mode: "all" }, true), all);
  assert.equal(bashApprovalPolicyToSave(all, null, false), all);
  assert.equal(bashApprovalPolicyToSave({ mode: "off", rules: [] }, null, false), undefined);
  // The dialog says when the owner chose one.
  assert.match(appJS, /modeSel\.addEventListener\("change", \(\) => \{\s*modeSel\.dataset\.chosen = "1";/);
  assert.match(appJS, /bashApprovalPolicyToSave\(baCheck\.policy, [^;]*, baModeSel\.dataset\.chosen === "1" /);
});

test("the note that every write asks is the server's text, below the Env of a Pod and of a bot", () => {
  assert.equal(bashWritesNoteHTML({ env: { GIT_SSH_COMMAND: "ssh -F $X" } }), "");
  assert.equal(bashWritesNoteHTML(null), "");
  const html = bashWritesNoteHTML({ bash_writes_note: "asks because of <b>%h" });
  assert.match(html, /data-bash-writes-note/);
  assert.match(html, /asks because of &lt;b&gt;%h/);
  const app = fs.readFileSync(new URL("./app.js", import.meta.url), "utf8");
  for (const [record, id] of [["p", "pod-env"], ["b", "bot-env"]]) {
    assert.ok(app.includes(`envTextareaHTML(${record}, { id: "${id}", rows: `));
    assert.equal(app.split(`"${id}"`).length, 2, "the id is there once");
  }
});

// envField is an Env textarea with the note below it, as far as syncBashWritesNote looks.
function envField() {
  const attrs = {};
  const el = {
    id: "bot-env", nextElementSibling: null, attrs,
    setAttribute(k, v) { attrs[k] = v; }, removeAttribute(k) { delete attrs[k]; },
    insertAdjacentHTML(where, html) {
      assert.equal(where, "afterend");
      const next = el.nextElementSibling;
      el.nextElementSibling = { id: / id="([^"]+)"/.exec(html)[1], html, remove() { el.nextElementSibling = next; } };
    },
  };
  return el;
}

test("the note is redrawn from what the server answers", () => {
  const el = envField();
  const hint = { id: "", remove() { assert.fail("the hint is not the note"); } };
  el.nextElementSibling = hint;
  syncBashWritesNote(el, { bash_writes_note: "asks <b>1" });
  assert.match(el.nextElementSibling.html, /asks &lt;b&gt;1/);
  assert.equal(el.attrs["aria-describedby"], "bot-env-note");
  syncBashWritesNote(el, { bash_writes_note: "asks 2" });
  assert.match(el.nextElementSibling.html, /asks 2/);
  syncBashWritesNote(el, {});
  assert.equal(el.nextElementSibling, hint);
  assert.deepEqual(el.attrs, {});
  syncBashWritesNote(null, {}); // a locked Pod shows no Env
});

test("tabs reach over exactly the sides of a dialog, also on a narrow screen", () => {
  const css = fs.readFileSync(new URL("./styles.css", import.meta.url), "utf8");
  const bodies = [...css.matchAll(/^\s*\.modal-body \{[^}]*\}/gm)].map((m) => m[0]);
  assert.equal(bodies.length, 2);
  for (const rule of bodies) assert.match(rule, /--modal-pad: \d+px;[^}]*padding: \d+px var\(--modal-pad\);/);
  assert.match(css, /^\.tabs \{[^}]*margin: 0 calc\(-1 \* var\(--modal-pad, 18px\)\) 16px;/m);
});

test("a long error without a space breaks inside a dialog, and widens no column of it", () => {
  const css = fs.readFileSync(new URL("./styles.css", import.meta.url), "utf8");
  assert.match(css, /^\.modal-body \{[^}]*overflow-wrap: break-word;/m);
  // break-word leaves the least width of a grid column or a flex item as wide as the text.
  assert.match(css, /^\.field \.hint, #llm-draft-test-status, \.ws-error \{ min-width: 0; overflow-wrap: anywhere; \}/m);
});

test("the pronunciation guide has no fixed columns wider than a narrow dialog", () => {
  const css = fs.readFileSync(new URL("./styles.css", import.meta.url), "utf8");
  const narrow = /@media \(max-width: ?480px\) \{\s*\.tts-pron[\s\S]*?\n\}/.exec(css);
  assert.ok(narrow);
  const columns = /grid-template-columns: ([^;]+);/.exec(narrow[0])[1];
  assert.equal(columns, "minmax(0, 1fr) 32px 28px");
  assert.ok(css.indexOf(narrow[0]) > css.lastIndexOf("\n.tts-pron-row {"), "no later rule undoes it");
});

test("the note describes the Env textarea, breaks a long name, and the label belongs to the field", () => {
  const field = new Function("esc", `${/^function field\([\s\S]*?^}/m.exec(appJS)[0]}; return field;`)((s) => s);
  const html = field("Environment variables", envTextareaHTML({ bash_writes_note: "asks" }, { id: "pod-env", rows: 4, text: "A=<b>" }));
  assert.match(html, /<label for="pod-env">Environment variables<\/label><textarea name="env" id="pod-env" aria-describedby="pod-env-note" rows="4" placeholder="KEY=VALUE">A=&lt;b&gt;<\/textarea><div [^>]* id="pod-env-note" /);
  assert.match(html, /<span style="[^"]*overflow-wrap:anywhere">/);
  const none = envTextareaHTML({}, { id: "bot-env", rows: 3, text: "" });
  assert.equal(none, '<textarea name="env" id="bot-env" rows="3" placeholder="KEY=VALUE"></textarea>');
  // Other fields: only a control at the start, with an id of its own.
  for (const inner of ['<input name="a">', '<div><input id="a"></div>', '<button id="a">x</button>', '<div id="a">x</div>', '<input name="a"><input id="b">']) assert.match(field("L", inner), /<label>L<\/label>/);
  assert.match(field("L", '<select name="a" id="a-b">'), /<label for="a-b">/);
});

test("renderPodBashApprovalSectionHTML redacts locked Pod and exposes starter preset + tester", () => {
  const lockedHTML = renderPodBashApprovalSectionHTML({ id: "p1" }, { isOwner: true, locked: true });
  assert.match(lockedHTML, /Encrypted Pod is locked/);
  assert.doesNotMatch(lockedHTML, /pod-ba-mode-select/);

  const openHTML = renderPodBashApprovalSectionHTML(
    { id: "p1", bash_approval_policy: { mode: "rules", timeout_hours: 12, rules: STARTER_BASH_APPROVAL_RULES } },
    { isOwner: true, locked: false }
  );
  assert.match(openHTML, /pod-ba-load-preset/);
  assert.match(openHTML, /pod-ba-test/);
  assert.match(openHTML, /Safe Subset/i);
  assert.match(openHTML, /guardrail against mistakes and known shapes/i);
  assert.match(openHTML, /Allow never matches wildcards/i);
  assert.equal(formatApprovalExpiry("", 0), "Never expires");
  assert.equal(formatWakeSourceBadge({ human_started: true, sender: "alice", origin: "matrix" }), "user (alice via Matrix)");
});

// A part of the page for the functions of app.js: elements that find others by selector.
function fakeEl(props = {}, found = {}) {
  const el = {
    value: "", innerHTML: "", dataset: {}, focused: 0, on: {},
    focus() { this.focused++; },
    querySelector: (sel) => found[sel] || null,
    addEventListener(name, fn) { this.on[name] = fn; },
    classes: new Set(),
    classList: { toggle(name, on) { on ? el.classes.add(name) : el.classes.delete(name); } },
    get textContent() { return this.innerHTML.replace(/<[^>]*>/g, ""); },
    ...props,
  };
  return Object.defineProperties(el, Object.getOwnPropertyDescriptors({ get textContent() { return this.innerHTML.replace(/<[^>]*>/g, ""); } }));
}

test("the note of a rule describes its pattern field and is announced", () => {
  const rows = [{ action: "allow", pattern: "npx *" }, { action: "ask", pattern: "ls" }].map((r, i) => renderBashApprovalRuleRowHTML(r, i, 2));
  rows.forEach((html, i) => {
    assert.match(html, new RegExp(`class="pod-ba-pattern mono" aria-describedby="pod-ba-rule-note-${i}"`));
    assert.match(html, new RegExp(`id="pod-ba-rule-note-${i}" aria-live="polite" aria-atomic="true">`));
    assert.doesNotMatch(html, /pod-ba-rule-note[^>]*hidden/, "a hidden element is no live region");
    // Firefox computes no description from an element with role="status".
    assert.doesNotMatch(html, /<div class="pod-ba-rule-note[^>]*role=/);
  });
  assert.match(rows[1], /aria-atomic="true"><\/div>/);
});

test("a note is announced after a pause in the typing, and only when it changed", () => {
  const timers = new Map();
  let id = 0;
  const context = {
    renderBashApprovalRuleNoteHTML, esc: (s) => s,
    document: { createElement: () => fakeEl() },
    setTimeout: (fn, ms) => (timers.set(++id, { fn, ms }), id),
    clearTimeout: (t) => timers.delete(t),
  };
  vm.runInNewContext(`${extractAppFunction(appJS, "syncPodBashApprovalRuleNote")}\nglobalThis.sync = syncPodBashApprovalRuleNote;`, context);
  let writes = 0;
  const note = fakeEl();
  let html = "";
  Object.defineProperty(note, "innerHTML", { get: () => html, set: (v) => { html = v; writes++; } });
  const pattern = fakeEl({ value: "" });
  const row = fakeEl({}, { ".pod-ba-rule-note": note, ".pod-ba-action": fakeEl({ value: "allow" }), ".pod-ba-pattern": pattern });
  for (const text of ["n", "np", "npx", "npx *"]) {
    pattern.value = text;
    context.sync(row, 400);
  }
  assert.equal(writes, 0);
  assert.equal(timers.size, 1);
  assert.ok(note.classes.has("is-outdated"));
  [...timers.values()][0].fn();
  assert.equal(writes, 1);
  assert.match(html, /npx always asks/);
  assert.ok(!note.classes.has("is-outdated"));
  // A note that is not true of the new text is out of sight at once, one that is stays.
  pattern.value = "npx a *";
  context.sync(row, 400);
  assert.ok(!note.classes.has("is-outdated"));
  pattern.value = "Xnpx *";
  context.sync(row, 400);
  assert.ok(note.classes.has("is-outdated"));
  assert.equal(writes, 1);
  pattern.value = "npx *";
  context.sync(row, 400);
  assert.ok(!note.classes.has("is-outdated"));
  assert.equal(timers.size, 0);
  assert.match(fs.readFileSync(path.join(__dirname, "styles.css"), "utf8"), /\.pod-ba-rule-note\.is-outdated \{\s*opacity: 0;/);
  pattern.value = "npx  *"; // the same note
  context.sync(row);
  assert.equal(writes, 1);
  pattern.value = "ls *";
  context.sync(row);
  assert.equal(html, "");
  const wire = appJS;
  assert.match(wire, /"input", \(e\) => syncPodBashApprovalRuleNote\(e\.target\.closest\("\.pod-ba-rule-row"\), 400\)/);
  assert.match(wire, /"change", \(e\) => syncPodBashApprovalRuleNote\(e\.target\.closest\("\.pod-ba-rule-row"\)\)/);
});

// The list of rules, with rows that know their neighbours.
function fakeRuleList(patterns) {
  const list = { rows: [], drawn: [] };
  const row = (r, id) => {
    const parts = {};
    for (const c of ["move-up", "move-down", "remove"]) parts[`.pod-ba-${c}`] = fakeEl({ disabled: false });
    parts[".pod-ba-action"] = fakeEl({ value: r.action || "ask" });
    parts[".pod-ba-pattern"] = fakeEl({ value: r.pattern });
    parts[".pod-ba-comment"] = fakeEl({ value: r.comment || "" });
    const el = fakeEl({ id }, parts);
    const put = (at, els) => { for (const e of els) e.remove(); list.rows.splice(list.rows.indexOf(el) + at, 0, ...els); };
    Object.assign(el, {
      closest: () => el,
      remove() { list.rows = list.rows.filter((x) => x !== el); },
      before: (e) => put(0, [e]),
      after: (e) => put(1, [e]),
      insertAdjacentHTML(where, html) { assert.equal(where, "afterend"); put(1, list.parse(html)); },
    });
    Object.defineProperties(el, {
      previousElementSibling: { get: () => list.rows[list.rows.indexOf(el) - 1] || null },
      nextElementSibling: { get: () => list.rows[list.rows.indexOf(el) + 1] || null },
    });
    return el;
  };
  list.parse = (html) => (html ? html.split("\n") : []).map((line) => {
    const { r, id } = JSON.parse(line);
    list.drawn.push(r.pattern);
    return row(r, id);
  });
  list.rows = patterns.map((pattern, i) => row({ action: "allow", pattern }, i));
  const listEl = fakeEl({
    querySelectorAll: () => list.rows,
    insertAdjacentHTML(where, html) { assert.equal(where, "afterbegin"); list.rows.unshift(...list.parse(html)); },
  });
  list.root = fakeEl({ querySelectorAll: () => list.rows }, { "#pod-ba-rules-list": listEl, "#pod-ba-test-result": fakeEl() });
  const names = ["renderPodBashApprovalRulesIntoDOM", "addPodBashApprovalRuleRow", "removePodBashApprovalRuleRow", "movePodBashApprovalRuleRow", "retirePodBashApprovalRule",
    "collectPodBashApprovalDraftFromDOM", "syncPodBashApprovalRuleButtons", "clearPodBashApprovalTest"];
  list.app = { esc: (x) => x, escAttr: (x) => x, $: () => list.root, toast() {}, retiredRuleInfo, MAX_BASH_APPROVAL_RULES: 200, podBashApprovalNoteSeq: 0,
    renderBashApprovalRuleRowHTML: (r, i, n, { noteId }) => JSON.stringify({ r, id: noteId }) };
  // Rows are one line of JSON each here.
  const code = names.map((n) => extractAppFunction(appJS, n)).join("\n").replace('.join("")', '.join("\\n")');
  vm.runInNewContext(`${code}\nObject.assign(globalThis, { ${names.join(", ")} });`, list.app);
  list.app.syncPodBashApprovalRuleButtons(list.root);
  list.patterns = () => list.rows.map((r) => r.querySelector(".pod-ba-pattern").value);
  return list;
}

test("adding or moving a rule leaves the rows of the others in the page", () => {
  const list = fakeRuleList(["a", "b", "c"]);
  const [a, b, c] = list.rows;
  const button = (row, name) => row.querySelector(`.pod-ba-${name}`);
  list.app.movePodBashApprovalRuleRow(b, -1, list.root);
  assert.deepEqual(list.rows, [b, a, c]);
  assert.equal(button(b, "move-up").disabled, true);
  assert.equal(button(b, "move-down").focused, 1, "up is disabled at the top");
  assert.equal(button(a, "move-up").disabled, false);
  list.app.movePodBashApprovalRuleRow(b, -1, list.root);
  assert.deepEqual(list.rows, [b, a, c]);
  list.app.movePodBashApprovalRuleRow(a, 1, list.root);
  assert.deepEqual(list.rows, [b, c, a]);
  assert.equal(button(a, "move-up").focused, 1);
  list.app.movePodBashApprovalRuleRow(a, -1, list.root);
  assert.equal(button(a, "move-up").focused, 2, "the same button while it works");
  assert.deepEqual(list.rows.map((r) => r.dataset.baRuleRow), ["0", "1", "2"]);
  assert.deepEqual(list.drawn, []);

  b.querySelector(".pod-ba-pattern").value = "typed";
  list.app.addPodBashApprovalRuleRow(list.root);
  assert.deepEqual(list.rows.slice(0, 3), [b, a, c]);
  assert.deepEqual(list.patterns(), ["typed", "a", "c", ""]);
  assert.deepEqual(list.drawn, [""]);
  assert.equal(list.rows[3].querySelector(".pod-ba-pattern").focused, 1);
  // Two empty rules are alike, and a row that is gone leaves its number free: no id twice.
  list.app.removePodBashApprovalRuleRow(b, list.root);
  list.app.addPodBashApprovalRuleRow(list.root);
  assert.deepEqual(list.rows.slice(0, 2), [a, c]);
  assert.equal(list.rows.length, 4);
  assert.equal(new Set(list.rows.map((r) => r.id)).size, 4);
});

test("an outdated rule is replaced in its place, and a preset draws only what is new", () => {
  const list = fakeRuleList(["a", "rm *..*", "c"]);
  const [a, old, c] = list.rows;
  old.querySelector(".pod-ba-action").value = "ask";
  const { replacement } = retiredRuleInfo({ action: "ask", pattern: "rm *..*" });
  list.app.retirePodBashApprovalRule(old, list.root);
  assert.equal(list.rows[0], a);
  assert.equal(list.rows.at(-1), c);
  assert.deepEqual(list.drawn, replacement.map((r) => r.pattern));
  list.app.renderPodBashApprovalRulesIntoDOM(list.root, [{ action: "ask", pattern: "new" }, { action: "allow", pattern: "c" }]);
  assert.deepEqual(list.patterns(), ["new", "c"]);
  assert.equal(list.rows[1], c);
  list.app.renderPodBashApprovalRulesIntoDOM(list.root, []);
  assert.deepEqual(list.rows, []);
});

test("the test box sends every line as written and shows the answer in a live region", async () => {
  const section = renderPodBashApprovalSectionHTML({ id: "p1", bash_approval_policy: { mode: "rules", rules: [] } }, { isOwner: true });
  assert.match(section, /<textarea id="pod-ba-test-cmd"[^>]*rows="2"[^>]*><\/textarea>/);
  assert.match(section, /id="pod-ba-test-result" role="status"><\/div>/);
  const sent = [];
  const cmd = fakeEl({ value: "cat <<E\n  hi\nE\n" });
  const res = fakeEl();
  const root = fakeEl({}, { "#pod-ba-test-cmd": cmd, "#pod-ba-test-result": res });
  const context = {
    esc: (s) => s, reasonHTML, renderTestedCommandsHTML, oneLineHTML, $: () => root,
    collectPodBashApprovalDraftFromDOM: () => ({}),
    validateBashApprovalPolicyDraft: () => ({ ok: true, policy: { mode: "rules" } }),
    api: async (url, { body }) => (sent.push(body), { action: "ask", reason: "why", evaluations: [] }),
  };
  vm.runInNewContext(`async ${extractAppFunction(appJS, "testPodBashApprovalCommand")}\n${extractAppFunction(appJS, "clearPodBashApprovalTest")}\nglobalThis.run = testPodBashApprovalCommand; globalThis.clear = clearPodBashApprovalTest;`, context);
  await context.run("p1", root);
  assert.equal(sent[0].command, "cat <<E\n  hi\nE\n");
  assert.match(res.innerHTML, /^<div class="pod-ba-test-result" tabindex="0" role="group" aria-label="Test result">.*ASK.*<\/div>$/s);
  cmd.value = " \n";
  await context.run("p1", root);
  assert.equal(sent.length, 1);
  assert.match(res.innerHTML, /Enter a command to test/);
  // With a file tool chosen the text is a path.
  const tool = fakeEl({ value: "edit_file" });
  const both = fakeEl({}, { "#pod-ba-test-cmd": fakeEl({ value: "/workspace/.git/config\n" }), "#pod-ba-test-result": res, "#pod-ba-test-tool": tool });
  await context.run("p1", both);
  tool.value = "bash";
  await context.run("p1", both);
  assert.deepEqual(sent.splice(1).map(({ tool, path, command }) => ({ tool, path, command })), [
    { tool: "edit_file", path: "/workspace/.git/config\n", command: undefined },
    { tool: undefined, path: undefined, command: "/workspace/.git/config\n" },
  ]);
  // Every path goes out as written (the Go tests hold the server and the tools to the same
  // list), and the box says so when that is hard to see.
  tool.value = "write_file";
  const paths = Object.keys(JSON.parse(fs.readFileSync(path.join(__dirname, "../internal/bashgate/testdata/file-paths.json"), "utf8"))).filter((p) => p.trim());
  assert.ok(paths.length > 20);
  for (const p of paths) {
    both.querySelector("#pod-ba-test-cmd").value = p;
    await context.run("p1", both);
    assert.equal(sent.pop().path, p);
    assert.equal(/Tested exactly this path/.test(res.innerHTML), p.trim() !== p, JSON.stringify(p));
  }
  assert.match(section, /<select id="pod-ba-test-tool"[^>]*>\s*<option value="bash">.*<option value="write_file">.*<option value="edit_file">/s);
  // An answer goes when the command changes, also one that is still on its way.
  context.clear(root);
  assert.equal(res.innerHTML, "");
  cmd.value = "ls";
  const late = context.run("p1", root);
  context.clear(root);
  await late;
  assert.equal(sent.length, 2);
  assert.equal(res.innerHTML, "");
  assert.match(appJS, /rulesWrap\.addEventListener\("input", \(\) => clearPodBashApprovalTest\(root\)\)/);
  for (const name of ["renderPodBashApprovalRulesIntoDOM", "removePodBashApprovalRuleRow"]) {
    assert.match(appJS, new RegExp(`function ${name}\\([^]*?\\n}`));
    assert.match(new RegExp(`function ${name}\\([^]*?\\n}`).exec(appJS)[0], /clearPodBashApprovalTest\(root\)/);
  }
});

test("the focus stays on a button of the sidebar when the list is drawn anew", () => {
  const draw = (active) => {
    const fresh = fakeEl();
    const asked = [];
    const slot = fakeEl({ contains: (el) => el === active });
    slot.querySelector = (sel) => (asked.push(sel), fresh);
    const context = {
      state: { pods: [] }, window: {}, $: () => slot, document: { activeElement: active }, CSS: { escape: (s) => s },
      renderPodSection: () => "", syncAvatarTVMeta() {}, syncTileWorkspaceMarks() {},
    };
    vm.runInNewContext(`${extractAppFunction(appJS, "sidebarFocusSelector")}\n${extractAppFunction(appJS, "renderSidebar")}\nrenderSidebar();`, context);
    return { fresh, asked };
  };
  const attrs = { "data-action": "pod-settings", "data-pod-id": "p1" };
  const gear = { dataset: { action: "pod-settings", podId: "p1" }, getAttribute: (n) => attrs[n] ?? null };
  const kept = draw(gear);
  assert.deepEqual(kept.asked, ['[data-action="pod-settings"][data-pod-id="p1"]']);
  assert.equal(kept.fresh.focused, 1);
  assert.equal(draw({ dataset: {}, getAttribute: () => null }).fresh.focused, 0);
  assert.match(appJS, /await refreshPods\(\);\s*(?:\/\/.*\s*)?if \(podId && typeof document !== "undefined" && \(!document\.activeElement \|\| document\.activeElement === document\.body\)\) \{\s*const gear = .*\s*if \(gear\) gear\.focus\(/);
});

test("closing a menu puts the focus on the button that took the place of its own", () => {
  const close = (active) => {
    const fresh = fakeEl();
    const body = {};
    const context = {
      contextMenu: { el: { remove() {} }, trigger: null, returnFocus: fakeEl({ isConnected: false }), returnFocusSelector: "[data-bot-id]" },
      $: () => fakeEl({}, { "[data-bot-id]": fresh }), window: { removeEventListener() {} },
      document: { body, activeElement: active || body, removeEventListener() {} }, contextMenuKeydown: 0, contextMenuScroll: 0,
    };
    vm.runInNewContext(`${extractAppFunction(appJS, "closeContextMenu")}\ncloseContextMenu();`, context);
    return fresh.focused;
  };
  assert.equal(close(), 1);
  assert.equal(close({}), 0, "something else has the focus by now");
});

test("the test box shows several commands with their quotes", () => {
  const ev = (raw, quoted, action = "allow") => ({ command: { raw, quoted }, action, reason: "", reason_parts: [{ text: "Why " }, { text: "x", command: true }] });
  const several = renderTestedCommandsHTML([ev("rm a b", "rm 'a b'", "ask"), ev("echo <i>", "echo '<i>'"), ev("echo \u202e", "echo \u202e")], "rm 'a b'; echo '<i>'");
  assert.match(several, />rm 'a b'<\/code> → <strong>ask<\/strong>/);
  assert.match(several, />echo '&lt;i&gt;'<\/code>/);
  assert.match(several, /<span class="hidden-char">\\u202E<\/span>/);
  assert.doesNotMatch(several, />rm a b</);
  // Each command stands in a box, so that it cannot pass for a verdict.
  assert.equal(several.match(/<li><code class="mono approval-text reason-word" dir="ltr">/g).length, 3);
  assert.match(several, /Why <code[^>]*>x<\/code>/);
  // One command stands there as it was typed.
  assert.match(renderTestedCommandsHTML([ev("rm a b", "rm 'a b'")], 'X=1 rm "a b"'), />X=1 rm "a b"<\/code>/);
  // So does each of several, from a server that sends it.
  const typed = renderTestedCommandsHTML([{ ...ev("echo a", "echo a"), command: { raw: "echo a", quoted: "echo a", typed: "X=1 echo a >f<b>" } }, ev("git status", "git status")], "X=1 echo a >f<b> ; git status");
  assert.match(typed, />X=1 echo a &gt;f&lt;b&gt;<\/code>/);
  assert.match(typed, />git status<\/code>/);
  assert.equal(renderTestedCommandsHTML([], "x"), "");
  assert.equal(renderTestedCommandsHTML(undefined, "x"), "");
  assert.match(extractAppFunction(appJS, "testPodBashApprovalCommand"), /renderTestedCommandsHTML\(dec\.evaluations, cmd, esc\)/);
});

test("app.js computeInterviewStepMap handles bash_approval_prompt with tool_call_id alongside secret_prompt (B1 regression)", () => {
  const fnSrc = extractAppFunction(appJS, "computeInterviewStepMap");
  const sandbox = {
    parseInterviewPrompt: (m) => JSON.parse(m.content),
    parseSecretPrompt: (m) => JSON.parse(m.content),
    parseUserAlert: (m) => JSON.parse(m.content),
    parseBashApprovalPrompt,
    computeBashApprovalState,
    formatDecisionBadge,
    extractEventAttr: (s, name) => {
      const m = new RegExp(`${name}="([^"]+)"`).exec(String(s || ""));
      return m ? m[1] : "";
    },
    unwrapEventContent: (s) => String(s || ""),
  };
  vm.runInNewContext(`${fnSrc}; this.computeInterviewStepMap = computeInterviewStepMap;`, sandbox);

  const thread = {
    loaded: false,
    messages: [
      {
        seq: 1,
        event_type: "secret_prompt",
        tool_call_id: "call-sec-1",
        content: JSON.stringify({ id: "sec-1", name: "API_KEY" }),
      },
      {
        seq: 2,
        event_type: "secret_response",
        role: "user",
        content: `<event type="secret_response" secret_id="sec-1">saved</event>`,
      },
      {
        seq: 3,
        event_type: "bash_approval_prompt",
        tool_call_id: "call-ba-1",
        content: JSON.stringify({
          id: "apr-1",
          tool: "bash",
          command: "rm -rf /workspace/x",
          cwd: "/workspace",
          expires_at: "2099-01-01T00:00:00Z",
        }),
      },
    ],
  };

  // Must not throw ReferenceError: secretId is not defined!
  const byCallId = sandbox.computeInterviewStepMap(thread, new Set(), new Set());
  assert.equal(byCallId.get("call-sec-1").status, "answered");
  assert.equal(byCallId.get("call-sec-1").resultText, "Completed (zero-exposure)");
  assert.equal(byCallId.get("call-ba-1").status, "awaiting");

  // Once a decision arrives, bash_approval_prompt transitions to answered with badge label.
  thread.messages.push({
    seq: 4,
    event_type: "bash_approval_decision",
    content: JSON.stringify({ approval_id: "apr-1", verdict: "approved", who: "owner" }),
  });
  const byCallId2 = sandbox.computeInterviewStepMap(thread, new Set(), new Set());
  assert.equal(byCallId2.get("call-ba-1").status, "answered");
  assert.equal(byCallId2.get("call-ba-1").resultText, "Approved by owner");
});

test("app.js eventBadge renders clean badges for bash_approval_response (B4 regression)", () => {
  const fnSrc = extractAppFunction(appJS, "eventBadge");
  const sandbox = { esc: (s) => String(s || ""), approvedResultBadge };
  vm.runInNewContext(`${fnSrc}; this.eventBadge = eventBadge;`, sandbox);

  const ok = sandbox.eventBadge({ event_type: "bash_approval_response", sender: "owner", content: "Approved command (apr-1): exit_code: 0" }, {});
  assert.match(ok.badge, /Approved command output/);
  assert.doesNotMatch(ok.badge, />owner</);
  const file = (tool, output, kind = "file write") => sandbox.eventBadge({ event_type: "bash_approval_response", sender: "owner", content: `<event type="x">\nApproved ${kind} (apr-1, tool=${tool}, cwd=/workspace) approved by owner:\n${output}` }, {});
  assert.match(file("write_file", "Wrote 3 bytes to /workspace/.npmrc.").badge, /system">🛡 Approved write_file result</);
  assert.match(file("edit_file", "error: sandbox: write failed").badge, /error">🛡 Approved edit_file failed</);
  assert.match(file("bash", "error: x", "command").badge, /Approved command output/);
  assert.match(sandbox.eventBadge({ event_type: "bash_approval_response", content: "Approved file write (a, tool=write_file, cwd=/) was interrupted by a Ratchet daemon restart" }, {}).badge, /File write interrupted/);

  const denied = sandbox.eventBadge({ event_type: "bash_approval_response", sender: "owner", content: "Command approval (apr-1) was refused by owner" }, {});
  assert.match(denied.badge, /Approval refused/);

  const exp = sandbox.eventBadge({ event_type: "bash_approval_response", sender: "system:timeout", content: "Command approval (apr-1) timed out, not approved" }, {});
  assert.match(exp.badge, /Approval timed out/);
});

test("patternSubsumesAskRule detects allow patterns that disable the triggering ask rule (B3)", () => {
  assert.equal(matchBashGlob("rm -rf *", "rm -rf /workspace/x"), true);
  assert.equal(patternSubsumesAskRule("rm -rf *", "rm -rf *"), true);
  assert.equal(patternSubsumesAskRule("rm *", "rm -*r*"), true);
  assert.equal(patternSubsumesAskRule("git push *", "git push *--force*"), true);
  assert.equal(patternSubsumesAskRule("kubectl *", "kubectl delete*"), true);
  assert.equal(patternSubsumesAskRule("*", "curl *"), true);

  // Scoped or exact literal patterns do NOT subsume the ask rule.
  assert.equal(patternSubsumesAskRule("git push --force origin main", "git push *--force*"), false);
  assert.equal(patternSubsumesAskRule("rm -rf /workspace/build", "rm -*r*"), false);
  assert.equal(patternSubsumesAskRule("kubectl delete pod web-*", "kubectl delete*"), false);

  // Card renders warning and "Confirm & always allow" when draft.subsumeWarning is set.
  const warnHTML = renderBashApprovalCardHTML(
    {
      id: "apr-warn",
      tool: "bash",
      command: "curl https://example.com",
      cwd: "/workspace",
      mode: "rules",
      can_always_allow: true,
      matched_rule_pattern: "curl *",
      suggested_allow_pattern: "curl https://example.com",
    },
    {
      botId: "b1",
      active: true,
      isOwner: true,
      draft: { allowPattern: "curl *", subsumeWarning: 'Warning: "curl *" subsumes "curl *".' },
    }
  );
  assert.match(warnHTML, /bash-approval-subsume-warn/);
  assert.match(warnHTML, /Confirm &amp; always allow/);
});

test("renderBashApprovalCardHTML never elides or truncates long bash or 16-service commands", () => {
  const longCmd = "echo START && " + "echo seg_1234567890 && ".repeat(3000) + "echo TAIL_END_MARKER";
  const html = renderBashApprovalCardHTML(
    {
      id: "apr-long",
      tool: "bash",
      command: longCmd,
      cwd: "/workspace",
      mode: "all",
      can_always_allow: false,
      wake_source: { human_started: true, sender: "alice" },
    },
    { botId: "b1", active: true, isOwner: true }
  );
  assert.ok(html.includes("echo START"));
  assert.ok(html.includes("echo TAIL_END_MARKER"));
  assert.match(html, /<pre class="bash-approval-cmd"[^>]*><code/);
  assert.match(html, /1 line, \d+ characters\. Scroll to read all of it/);
});

const HIDDEN_SAMPLES = ["\u0000", "\u0007", "\r", "\u001b", "\u007f", "\u0085", "\u00a0", "\u00ad", "\u034f", "\u061c", "\u115f", "\u1680", "\u180e", "\u2000", "\u2003", "\u200b", "\u200d", "\u200e", "\u2028", "\u2029",
  "\u202a", "\u202e", "\u2060", "\u2066", "\u2069", "\u2800", "\u3000", "\u3164", "\ufe0f", "\ufeff", "\uffa0", "\ue000", "\ud800", "\u{e0041}", "\u{1d173}", "\u{10ffff}"];

test("every hidden character in a command is shown as a code with a warning", () => {
  for (const ch of HIDDEN_SAMPLES) {
    const name = visibleText(ch);
    assert.match(name, /^\\u([0-9A-F]{4}|\{[0-9A-F]{5,6}\})$/, JSON.stringify(ch));
    const command = `echo "a${ch}b"`;
    const card = renderBashApprovalCardHTML(
      { id: "a", tool: "bash", command, cwd: `/w${ch}`, description: `d${ch}`, reason: `r${ch}`, mode: "rules", can_always_allow: true, suggested_allow_pattern: "echo", wake_source: { event_type: "bot_message", sender: `s${ch}` } },
      { active: true, isOwner: true }
    );
    const row = renderBashApprovalDecisionRowHTML({ approval_id: "a", command, verdict: "denied", who: "x", reason: `no${ch}` });
    for (const html of [card, row]) {
      assert.ok(!html.includes(ch), `raw ${name} in the page`);
      assert.ok(html.includes(`<span class="hidden-char">${name}</span>`), name);
      assert.match(html, /Contains hidden characters/);
    }
  }
  for (const plain of ["echo 'é 漢字 שלום'\n\tls", "a b", "\\u202E"]) {
    assert.equal(hasHiddenChars(plain), false, plain);
    assert.equal(visibleText(plain), plain);
  }
  const plainCard = renderBashApprovalCardHTML({ id: "a", command: "echo '\\u202E'" }, { active: true, isOwner: true });
  assert.ok(!plainCard.includes("hidden-char") && !plainCard.includes("Contains hidden"));
  assert.match(plainCard, /<code class="approval-text" dir="ltr">/);
});

test("the decision row shows line breaks and never cuts a command silently", () => {
  const short = renderBashApprovalDecisionRowHTML({ approval_id: "a", command: "echo hi\n  rm x", verdict: "approved" });
  assert.match(short, /echo hi ⏎ rm x/);
  const command = "echo " + "x".repeat(200) + " && rm -rf /TAIL";
  const long = renderBashApprovalDecisionRowHTML({ approval_id: "a", command, verdict: "approved" });
  assert.match(long, /<summary>.*\(121 more characters\)/s);
  assert.ok(long.includes("rm -rf /TAIL"));
});

test("a rule or pattern with hidden characters is spelled out below its field", () => {
  const row = renderBashApprovalRuleRowHTML({ action: "ask", pattern: "rm\u200b *", comment: "" }, 0, 1);
  assert.match(row, /pod-ba-rule-note small"[^>]*>.+rm<span class="hidden-char">\\u200B<\/span> \*/s);
  assert.match(renderBashApprovalRuleRowHTML({ action: "ask", pattern: "rm *" }, 0, 1), /pod-ba-rule-note small"[^>]*><\/div>/);
});

test("the card says why always-allow is not offered", () => {
  const note = (p) => renderBashApprovalCardHTML({ id: "a", command: "x", mode: "rules", ...p }, { active: true, isOwner: true });
  assert.match(note({ opaque: true }), /no rule could allow it\. Approve runs it once/);
  assert.match(note({ mode: "all" }), /rules do not count then/);
  assert.match(note({ trigger_commands: ["a", "b"] }), /more than one command in it needs approval/);
  assert.match(note({ trigger_commands: ["a $X"] }), /not fixed text \(a variable, wildcard, substitution, braces or here-document\)/);
  assert.match(note({ trigger_commands: ["cp a b"], allow_pattern_exact_only: true }), /only when it is the whole command/);
  assert.match(note({ trigger_commands: ["rm $X"], allow_pattern_exact_only: true, matched_rule_pattern: "rm -r *" }), /not fixed text \(a variable, wildcard, substitution, braces or here-document\)/);
  const offered = note({ can_always_allow: true, suggested_allow_pattern: "x" });
  assert.match(offered, /in any folder, not the rest of a longer script/);
  assert.ok(!offered.includes("not offered"));
  assert.match(note({ can_always_allow: true, suggested_allow_pattern: "x", allow_pattern_exact_only: true }), /covers exactly this command and cannot be made broader, in any folder/);
});

test("loading the starter preset lists the rules it would remove, or keeps them", () => {
  const own = { action: "allow", pattern: "make <test>", comment: "mine" };
  const plan = planStarterPreset([STARTER_BASH_APPROVAL_RULES[3], own, { action: "ask", pattern: " " }]);
  assert.deepEqual(plan.removed, [own]);
  assert.deepEqual(plan.merged, [own, ...STARTER_BASH_APPROVAL_RULES]);
  assert.deepEqual(plan.starter, [...STARTER_BASH_APPROVAL_RULES]);
  assert.deepEqual(planStarterPreset([...STARTER_BASH_APPROVAL_RULES]).removed, []);
  const html = renderPresetConfirmHTML(plan);
  assert.match(html, /make &lt;test&gt;/);
  for (const a of ["merge", "replace", "cancel"]) assert.ok(html.includes(`data-action="pod-ba-preset-${a}"`));
  const many = Array.from({ length: MAX_BASH_APPROVAL_RULES }, (_, i) => ({ action: "ask", pattern: `p${i}` }));
  assert.match(renderPresetConfirmHTML(planStarterPreset(many)), /pod-ba-preset-merge" disabled/);
});

test("rules of older presets and unused always-allow rules are marked", () => {
  for (const pattern of ["rsync *-e*", "rsync *--rsh*", "tar *--checkpoint-action*", "tar *--to-command*", "ssh *-o*ProxyCommand*"]) {
    assert.deepEqual(retiredRuleInfo({ action: "ask", pattern }).replacement, [], pattern);
    assert.match(renderBashApprovalRuleRowHTML({ action: "ask", pattern }, 0, 1), /No longer in the starter preset.*Remove this rule/s);
  }
  assert.equal(retiredRuleInfo({ action: "ask", pattern: "rm *..*" }).replacement.length, 3);
  assert.match(renderBashApprovalRuleRowHTML({ action: "ask", pattern: "rm *--force*" }, 0, 1), /Replace with the new rules/);
  assert.match(retiredRuleInfo({ action: "allow", pattern: "make", comment: "Added via Approve and always allow" }).note, /Not used any more/);
  assert.equal(retiredRuleInfo({ action: "allow", pattern: "rsync *-e*" }), null);
  for (const r of STARTER_BASH_APPROVAL_RULES) assert.equal(retiredRuleInfo(r), null, r.pattern);
});

test("the card shows the command's words in the reason in boxes, the gate's own as text", () => {
  const card = (prompt) => renderBashApprovalCardHTML({ id: "a", tool: "bash", command: "x", cwd: "/w", mode: "rules", command_sha256: "x", ...prompt }, { active: true, isOwner: true }).match(/<div class="bash-approval-reason[^>]*>(.*?)<\/div>/s)[1];
  const box = (s) => `<code class="mono approval-text reason-word" dir="ltr">${s}</code>`;
  const parts = [{ text: "The word " }, { text: "x was reviewed <b>", command: true }, { text: " is <not> on the list." }];
  assert.equal(card({ reason: "flat", reason_parts: parts }), `The word ${box("x was reviewed &lt;b&gt;")} is &lt;not&gt; on the list.`);
  // Stored by an older version, or only a reason why it cannot be read.
  assert.equal(card({ reason: "has <x>" }), box("has &lt;x&gt;"));
  assert.equal(card({ opaque: true, opaque_reason: "a<b" }), `Cannot be checked statically: ${box("a&lt;b")}`);
  assert.equal(reasonHTML(undefined, ""), "");
  // The rules test box uses the same function.
  const app = fs.readFileSync(path.join(__dirname, "app.js"), "utf8");
  assert.match(app, /reasonHTML\(dec\.reason_parts, dec\.reason, esc\)/);
});

// The gate's side is TestNoEffectRulesParityWithWeb.
test("allow rules that can only match commands which always ask are marked", () => {
  for (const [pattern, what] of [["uv run *", "uv run"], ["npx *", "npx"], ["npx tsc", "npx"], ["/usr/bin/env *", "env"], ["python3 -m pytest *", "python3 -m"], ["git rebase *", "git rebase"], ["git reb*", "git reb*"], ["git stash d*", "git stash d*"], ["git -C d stash dr*", "git -C d stash dr*"], ["git remote ad*", "git remote ad*"], ["git branch d*", "git branch d*"], ["git branch -d*", "git branch -d*"], ["git -C d tag v*", "git -C d tag v*"], ["git config s*", "git config s*"], ["git stash -u*", "git stash -u*"], ["git worktree list x*", "git worktree list x*"], ["git submodule *", "git submodule"], ["git stash drop *", "git stash drop"], ["git stash -u *", "git stash -u"], ["git stash --porcelain *", "git stash --porcelain"], ["git remote -u *", "git remote -u"], ["git remote add x *", "git remote add"], ["npm exec *", "npm exec"], ["mise -q exec *", "mise exec"], ["podman unshare *", "podman unshare"],
    ["git -C d stash drop *", "git -C d stash drop"], ["git stash -- *", "git stash -- with more words behind it"], ["git tag -- *", "git tag -- with more words behind it"], ["git config --get a *", "git config --get a with more words behind it"], ["git --version *", "git --version with more words behind it"], ["exit 1 *", "exit 1 with more words behind it"], ["git -c a=b *", "git -c"], ["git status -x *", "git status -x"], ["git status -s -bx a *", "git status -s -bx"], ["git tag v1 *", "git tag v1"], ["git remote - *", "git remote -"], ["git clone ext::x *", "git clone ext::x"], ["git config a b *", "git config a"],
    ["node build *", "node build"], ["node '' *", "node ''"], ["python3 --version *", "python3 --version with more words behind it"], ["python3.13 -m *", "python -m"], ["tar build *", "tar build"], ["gtar --to-command=x *", "gtar --to-command=x"], ["curl -K *", "curl -K"], ["ssh -o ProxyCommand=x *", "ssh -o"], ["kubectl --as x *", "kubectl --as"], ["npm --script-shell=x *", "npm --script-shell=x"], ["pnpm run eslint *", "pnpm run eslint"], ["git-lfs *", "git-lfs"], ["printf -v *", "printf -v"], ["curl -w %output{f} *", "curl -w %output{f}"], ["curl -w@f *", "curl -w@f"], ["git clone http::x *", "git clone http::x"], ["git add --all=x *", "git add --all=x"], ["git config --get --get *", "git config --get --get"], ["npm --prefix --x *", "npm --prefix --x"], ["npm install --json true *", "npm install --json true"], ["npm run env *", "npm run env"], ["python3", "python3 alone"], ["node", "node alone"], ["git -C", "git -C alone"], ["git -C d worktree", "git -C d worktree alone"], ["git config --get", "git config --get alone"], ["printf", "printf alone"], ["git stash --porcelain", "git stash --porcelain"], ["perl5.40-x86_64-linux-gnu -e *", "perl -e"], ["cpan5.40-x86_64-linux-gnu *", "cpan"], ["git tag v1", "git tag v1"], ["tar -f", "tar -f alone"]]) {
    const rule = { action: "allow", pattern };
    assert.equal(noEffectRuleNote(rule), `Has no effect: ${what} always asks, and no rule can allow it.`, pattern);
    const html = renderBashApprovalRuleRowHTML(rule, 0, 1);
    assert.match(html, /Has no effect: /, pattern);
    assert.doesNotMatch(html, /Does not apply to|pod-ba-rule-note small"[^>]*><\/div>/, pattern);
    assert.equal(noEffectRuleNote({ action: "ask", pattern }), null, pattern);
  }
  for (const pattern of ["*", "", "u*", "uv *", "uv pip *", "npm run *", "npm *", "git *", "git st*", "python3 *", "python3 a.py", "python3 --version", "env*", "npx*", "pipx run*", "uv run*", "podman container run*", "git re*", "git stash*", "git stash p*", "git stash pu*", "git -C d*", "git branch -*", "git branch --*", "git branch -l*", "git branch --li*", "git branch -l d*", "git tag -*", "git tag -l v*", "git config --g*", "git config --get s*", "git status a*", "git stash -*", "git stash --*", "git stash push a*", "git commit -m a*", "git remote -v *", "git stash push *", "find . -name -exec", "find . -exec rm *", "apt install *", "docker b*", "docker build*", "mise en*", "make *", "cp *", "fd . -x *", "docker run *", "docker --context a run *", "gh alias *", "cargo --config *", "cargo test -- --config *",
    "git status -s *", "git -C *", "git -C d *", "git log -5 *", "git log -n *", "git tag -l v1 *", "git tag *", "git config --get *", "git config --list *", "git config --list", "git config --get a", "git --version", "git push origin *", "git clone https://h/x *", "git clone -- *", "node ./build *", "node a.js *", "bun *", "tar xzf a *", "tar -C *", "curl -w *", "curl -X POST *", "ssh h ls -la *", "ssh -p 2 h ls -x *", "npm install -D *", "npm -- - *", "npm --prefix d run x *", "yarn run build *", "kubectl -n a get --bogus *", "printf %s *", "exit *", "exit 1", "tar --version", "sed -i *", "find -bogus *"]) {
    assert.equal(noEffectRuleNote({ action: "allow", pattern }), null, pattern);
  }
  for (const r of STARTER_BASH_APPROVAL_RULES) assert.equal(noEffectRuleNote(r), null, r.pattern);
  assert.equal(noEffectRuleNote({ action: "allow", pattern: "npx *", comment: "Added via Approve and always allow" }), null);
  assert.equal(noEffectRuleNote(null), null);
  assert.match(renderBashApprovalRuleRowHTML({ action: "allow", pattern: "git a&b\u202e *" }, 0, 1), /Has no effect: git a&amp;b\\u202E always asks/);
});

// The gate's side of this file is TestWriterRulesParityWithWeb.
test("allow rules with wildcards are marked when they match a command that can write files or start a program", () => {
  const rows = fs.readFileSync(path.join(__dirname, "../internal/bashgate/testdata/writer-rules.tsv"), "utf8").trim().split("\n").filter((l) => !l.startsWith("#")).map((l) => l.split("\t"));
  assert.ok(rows.length > 40);
  for (const [mark, pattern] of rows) {
    const rule = { action: "allow", pattern };
    const html = renderBashApprovalRuleRowHTML(rule, 0, 1);
    if (mark === "mark") {
      assert.match(html, /Covers every command that begins like this, not only the one you may have in mind\. It does not apply to those that can write files, change settings or start another program|Does not apply to (commands that can write files, change settings or start another program \(such as cp or docker run\): only an exact rule for the whole command, without wildcards, does|every form of [a-z0-9 -]+: one that can write files, change settings or start another program needs an exact rule for the whole command, without wildcards)\./, pattern);
      assert.doesNotMatch(html, /pod-ba-retire-rule|pod-ba-rule-note small"[^>]*><\/div>/, pattern);
    } else {
      assert.equal(writerRuleNote(rule), null, pattern);
      if (!noEffectRuleNote(rule)) assert.match(html, /pod-ba-rule-note small"[^>]*><\/div>/, pattern);
    }
    assert.equal(writerRuleNote({ action: "ask", pattern }), null, pattern);
  }
  for (const [pattern, start] of [["fd *", "every form of fd:"], ["npm test *", "every form of npm:"], ["/usr/bin/rg foo *", "every form of rg:"], ["/usr/bin/rg --pre *", "commands that can"], ["apt-get install *", "commands that can"], ["apt-get *", "every form of apt-get:"], ["docker run *", "commands that can"], ["docker *", "every form of docker:"], ["docker container *", "every form of docker:"], ["openssl cms *", "commands that can"], ["npx*", "npx, whatever stands behind it: that always asks, and no rule can allow it."],
    ["mise use *", "every form of mise use:"], ["mise trust *", "every form of mise trust:"], ["mise *", "every form of mise:"], ["mise us*", "every form of mise:"], ["mise plugins install *", "every form of mise plugins install:"], ["mise plugins install a *", "commands that can"], ["pip config set *", "every form of pip config:"], ["pip config set a *", "commands that can"], ["mise plugins install --help *", "every form of mise plugins install:"], ["pip config set --help *", "every form of pip config:"], ["pip config list a *", "every form of pip config:"], ["pip config --user set *", "commands that can"], ["mise config -E --x *", "commands that can"], ["pip3.13 config *", "every form of pip config:"], ["pip *", "every form of pip:"], ["composer CONFIG a b *", "commands that can"], ["bundler config *", "every form of bundler config:"], ["rustup +nightly default x *", "commands that can"], ["direnv allow *", "commands that can"], ["go env *", "every form of go env:"], ["go -C d env -w *", "every form of go env:"], ["ed *", "commands that can"], ["sponge *", "commands that can"], ["crontab *", "every form of crontab:"], ["gh auth login *", "every form of gh auth login:"], ["kubectl +x cp *", "every form of kubectl:"], ["cargo +nightly install *", "commands that can"]]) {
    assert.ok(writerRuleNote({ action: "allow", pattern }).startsWith(`Does not apply to ${start}`), pattern);
  }
  for (const pattern of ["*", "p*", "git s*", "git st*", "git re*", "aa*", "aarch6*", "x8*", "x86_6*", "git *", "gh *", "ru*", "com*", "compos*", "dir*", "as*", "do*", "docker*", "/usr/bin/do*", "mise-1.2*", "mise-*", "aarch64-*", "x86_64-*", "gcc-a*", "llvm-*", "cp.r*", "tar.d*", "cp-d*", "..*", "/usr/bin*", "/b*"]) assert.match(writerRuleNote({ action: "allow", pattern }), /^Covers every command that begins like this.* No rule can allow a command that always asks \(such as npx or git stash drop\)\.$/, pattern);
  assert.match(writerRuleNote({ action: "allow", pattern: "set*" }), /^Does not apply to set, whatever stands behind it: .* Covers every command that begins like this/);
  for (const pattern of ["cat*", "git lo*", "git log*", "git stash*", "aarch7*", "perl5*", "/workspace/run*", "mise install *", "mise ls *", "pip install *", "pip list *", "composer require *", "rustup show *", "rustup target add *", "go build *", "go test *", "gh pr list *", "direnv status *", "poetry add *", "mise use node", "pip config set a b"]) assert.equal(writerRuleNote({ action: "allow", pattern }), null, pattern);
  for (const r of STARTER_BASH_APPROVAL_RULES) assert.equal(writerRuleNote(r), null, r.pattern);
  assert.equal(writerRuleNote({ action: "allow", pattern: "cp *", comment: "Added via Approve and always allow" }), null);
  assert.equal(writerRuleNote(null), null);
  assert.equal(writerRuleNote({ action: "allow", pattern: "" }), null);
});

test("the card of a file write shows the file and the change, and says what it leaves out", () => {
  const base = { id: "a1", tool: "write_file", command: "write_file /workspace/.git/config", cwd: "/workspace", file_path: "/workspace/.git/config", mode: "rules", reason: "Writes to it.", can_always_allow: true, allow_pattern_exact_only: true, suggested_allow_pattern: "write_file /workspace/.git/config", created_at: "2026-12-24T00:00:00Z" };
  const card = (p) => renderBashApprovalCardHTML({ ...base, ...p }, { botId: "b", active: true, isOwner: true });
  const full = card({ file_texts: [{ kind: "content", text: "[core]\n<b>\n", chars: 11, lines: 2 }] });
  assert.match(full, /File Write Approval/);
  assert.match(full, /file: <code[^>]*>\/workspace\/\.git\/config<\/code>/);
  assert.match(full, /Replaces the whole file/);
  assert.match(full, /aria-label="New content"><code[^>]*>\[core\]\n&lt;b&gt;\n<\/code>/);
  assert.match(full, /data-action="bash-approval-always-allow"/);
  assert.match(full, /lets write_file write this file from now on, whatever it writes/);
  assert.doesNotMatch(full, /cwd:|NOT shown|the rest of a longer script/);
  assert.match(card({ file_append: true, file_texts: [{ kind: "content", text: "x", chars: 1, lines: 1 }] }), /Adds this text at the end.*text to add/s);

  const edit = card({ tool: "edit_file", file_texts: [{ kind: "old", text: "a", chars: 1, lines: 1 }, { kind: "new", text: "", chars: 0 }] });
  assert.match(edit, /in every place where it stands.*aria-label="Old text".*aria-label="New text".*The new text is empty/s);

  const cut = card({ file_texts: [{ kind: "content", text: "a".repeat(8000), chars: 9000, cut: 1000, lines: 1 }] });
  assert.match(cut, /The new content is longer than this box: 1 line, 9000 characters\. The last 1000 characters are NOT shown, and Approve covers them too\.<\/div>/);
  assert.match(card({ file_texts: [{ kind: "content", text: "a".repeat(8000), chars: 9000, cut: 1000, cut_hidden: true, lines: 1 }] }), /Approve covers them too\. Hidden characters are among them\.<\/div>/);
  assert.match(card({ file_texts: [{ kind: "content", text: "a\u202eb", chars: 3, lines: 1 }] }), /Contains hidden characters.*\\u202E/s);
  assert.match(card({ opaque: true, can_always_allow: false, file_texts: [] }), /no rule can allow this write/);
  assert.match(card({ mode: "all", can_always_allow: false, file_texts: [] }), /rules do not count then\. Approve writes it once/);
});

test("an approved file write that failed says so, on the card and in the timeline", () => {
  const msg = (verdict, extra = {}) => ({ event_type: "bash_approval_decision", content: JSON.stringify({ approval_id: "a1", tool: "write_file", command: "write_file /workspace/.npmrc", verdict, who: "alice", ...extra }) });
  const failed = { reason: "it leads to /workspace/<x>" };
  const { decisionsById } = computeBashApprovalState({ messages: [msg("approved"), msg("failed", failed)] });
  const info = formatDecisionBadge(decisionsById.get("a1"));
  assert.deepEqual(info, { label: "Approved by alice, but the write failed", cls: "danger", detail: "Error: it leads to /workspace/<x>" });
  assert.match(renderBashApprovalCardHTML({ id: "a1", tool: "write_file", file_path: "/workspace/.npmrc", file_texts: [] }, { decision: decisionsById.get("a1") }), /but the write failed/);
});

test("an approved file write that was stopped says so, not that it failed", () => {
  const msg = (verdict, reason) => ({ event_type: "bash_approval_decision", content: JSON.stringify({ approval_id: "a1", tool: "write_file", command: "write_file /workspace/.npmrc", verdict, who: "alice", reason }) });
  const card = (reason) => {
    const { decisionsById } = computeBashApprovalState({ messages: [msg("approved"), msg("stopped", reason)] });
    return renderBashApprovalCardHTML({ id: "a1", tool: "write_file", file_path: "/workspace/.npmrc", file_texts: [] }, { decision: decisionsById.get("a1") });
  };
  assert.match(card("stopped; the file may have changed"), /pill warn">Approved by alice, then stopped; the file may have changed</);
  assert.match(card("stopped; nothing was appended"), /then stopped; nothing was appended</);
  assert.match(card(), /then stopped; the file may have changed</);
  assert.doesNotMatch(card("stopped; the file may have changed"), /failed/);
  assert.equal(writeFailedToast({ verdict: "stopped", tool: "write_file", reason: "stopped; the file may have changed" }), "The approved write_file was stopped; the file may have changed");
  const badge = approvedResultBadge("Approved file write (a1, tool=write_file, cwd=/workspace) approved by alice:\nstopped; the file may have changed");
  assert.deepEqual(badge, { label: "Approved write_file stopped", failed: false });
  const context = {};
  vm.runInNewContext(`${extractAppFunction(appJS, "detectToolFailure")}\nglobalThis.detect = detectToolFailure;`, context);
  for (const tool of ["write_file", "edit_file", "memory_update"]) assert.equal(context.detect(tool, "stopped; the file may have changed").badge, "stopped");
  assert.equal(context.detect("write_file", "error: no space").badge, "failed");
  assert.equal(context.detect("read_file", "stopped; the file may have changed"), null);
  assert.equal(context.detect("write_file", "Wrote 3 bytes to a."), null);
});

test("the pill of a decision wraps: it can be a sentence with a long name", () => {
  const css = fs.readFileSync(new URL("./styles.css", import.meta.url), "utf8");
  for (const box of [".bash-approval-head-right", ".bash-approval-audit"]) {
    const rule = css.split("}").find((r) => r.includes(`${box} .pill`) && r.includes("white-space: normal"));
    assert.match(rule || "", /overflow-wrap: anywhere/, box);
  }
});

test("a path on the card shows every space, tab and line break", () => {
  const code = (s) => `<span class="hidden-char">${s}</span>`;
  for (const [path, want] of [
    ["/workspace/a  b", "/workspace/a  b"],
    ["/workspace/ok.txt\nfile: /x", `/workspace/ok.txt${code("\\n")}file: /x`],
    ["/a\tb\r\x1b", `/a${code("\\t")}b${code("\\u000D")}${code("\\u001B")}`],
    [" /a  ", `${code("\\u0020")}/a${code("\\u0020")}${code("\\u0020")}`],
    ["  ", code("\\u0020").repeat(2)],
    ["/a\\n<b>", "/a\\n&lt;b&gt;"],
    ["/a \n b", `/a ${code("\\n")} b`],
    ["", ""],
  ]) {
    assert.equal(oneLineHTML(path), want, JSON.stringify(path));
    const shown = `<code class="mono approval-text" dir="ltr">${want}</code>`;
    const file = renderBashApprovalCardHTML({ id: "p", tool: "write_file", file_path: path, file_texts: [] }, { active: true, isOwner: true });
    assert.ok(file.includes(`file: ${shown}`), JSON.stringify(path));
    assert.equal(file.includes("Contains hidden characters"), want.includes("hidden-char"), JSON.stringify(path));
    if (path) assert.ok(renderBashApprovalCardHTML({ id: "p", tool: "bash", command: "ls", cwd: path }, {}).includes(`cwd: ${shown}`));
  }
  assert.match(reasonHTML([{ text: "Writes to " }, { text: "a  b ", command: true }], ""), /a  b<span class="hidden-char">\\u0020<\/span><\/code>/);
});

test("the styles keep a long path inside the card, with its spaces", () => {
  const css = fs.readFileSync(path.join(__dirname, "styles.css"), "utf8");
  const rule = (sel) => css.slice(css.indexOf(`\n${sel}`)).split("}")[0];
  for (const sel of [".bash-approval-card {", ".bash-approval-audit .approval-text {", ".reason-word {", ".event-card-body {"]) assert.match(rule(sel), /overflow-wrap: anywhere/, sel);
  assert.match(rule(".bash-approval-meta .approval-text,"), /white-space: break-spaces/);
  assert.match(rule(".reason-word {"), /white-space: break-spaces/);
});

test("a write that failed has the last word, whichever answer comes first", async () => {
  const run = async (tool, verdict, failFirst, alwaysAllow = false, answer = { policy: {} }) => {
    const toasts = [];
    const card = { dataset: { approvalTool: tool }, querySelector: (s) => (s.includes("pattern") ? { value: "write_file /workspace/.npmrc", readOnly: true } : null) };
    let context;
    const event = () => context.note({ approval_id: "a1", tool, verdict });
    context = {
      state: { bashApprovalDrafts: new Map(), approvedHere: new Map() },
      document: { querySelector: () => card }, CSS: { escape: (s) => s },
      focusedBashApprovalControl: () => null, restoreBashApprovalFocus() {}, renderBotTimelineEverywhere() {}, dropPendingBashApproval() {}, findPodForBot: () => null,
      patternSubsumesAskRule: () => false, decisionToast, writeFailedToast, withEvents,
      toast: (text, kind) => toasts.push(`${kind}: ${text}`),
      api: async () => {
        if (failFirst) event();
        if (answer instanceof Error) throw answer;
        return alwaysAllow ? answer : {};
      },
    };
    vm.runInNewContext(`${extractAppFunction(appJS, "noteFailedWrite")}\nasync ${extractAppFunction(appJS, "submitBashApprovalDecision")}\nglobalThis.note = noteFailedWrite; globalThis.submit = submitBashApprovalDecision;`, context);
    event(); // somebody else's approval says nothing here
    await context.submit("b1", "a1", "approve", alwaysAllow, "h");
    if (!failFirst) event();
    event(); // again, as after a new connection
    return toasts;
  };
  const failed = "error: The approved write_file failed: see the card";
  assert.deepEqual(await run("write_file", "failed", true), [failed]);
  assert.deepEqual(await run("write_file", "failed", true, true), [`${failed}. The allow rule was added.`]);
  assert.deepEqual(await run("write_file", "failed", false, true), ["ok: Approved & allow rule added", failed]);
  assert.deepEqual(await run("write_file", "failed", true, true, {}), ["warn: Approved once. No rule was added, because the Pod's rules changed.", failed]);
  assert.equal((await run("write_file", "failed", true, false, new Error("connection lost")))[0], failed);
  assert.deepEqual(await run("write_file", "failed", false), ["ok: File write approved", failed]);
  assert.deepEqual(await run("write_file", "approved", true), ["ok: File write approved"]);
  assert.deepEqual(await run("bash", "approved", true), ["ok: Command approved"]);
  assert.match(appJS, /const d = parseBashApprovalDecision\(msg\);\s*if \(d\) \{\s*noteFailedWrite\(d\);/);
});

test("the messages after a click name a file write", () => {
  assert.equal(decisionToast("approve", "write_file", false), "File write approved");
  assert.equal(decisionToast("deny", "edit_file", false), "File write denied");
  assert.equal(decisionToast("approve", "bash", false), "Command approved");
  assert.equal(decisionToast("deny", undefined, false), "Command denied");
  assert.equal(decisionToast("approve", "write_file", true), "Approved & allow rule added");
  assert.equal(writeFailedToast({ verdict: "failed", tool: "edit_file" }), "The approved edit_file failed: see the card");
  assert.equal(writeFailedToast({ verdict: "approved", tool: "edit_file" }), "");
  assert.match(renderBashApprovalCardHTML({ id: "p", tool: "write_file", file_texts: [] }, {}), /data-approval-tool="write_file"/);
  const one = (hidden) => renderBashApprovalCardHTML({ id: "p", tool: "write_file", file_texts: [{ kind: "content", text: "a", chars: 8001, cut: 1, cut_hidden: hidden, lines: 1 }] }, {});
  assert.match(one(false), /The last character is NOT shown, and Approve covers it too\.<\/div>/);
  assert.match(one(true), /covers it too\. It is a hidden character\.<\/div>/);
});

test("a rule for a file tool says whether it counts", () => {
  const note = (pattern, action = "allow") => fileRuleNote({ action, pattern });
  assert.match(note("write_file /workspace/.git/config"), /^Lets the tool write_file write this file without asking/);
  assert.match(note("edit_file '/workspace/a b/.npmrc'"), /^Lets the tool edit_file/);
  for (const p of ["write_file *", "write_file", "write_file*", "write_file /workspace/*", "write_file ~/.ssh/config", "write_file /etc/x", "edit_file /workspace/a/../b", "edit_file /workspace/a b", "write_file /workspace/a > b", "A=1 write_file /workspace/a"]) assert.match(note(p), /^Has no effect on the tool (write|edit)_file: a rule/, p);
  assert.match(note("write_file /workspace/.git/config", "ask"), /whatever the Ask rules are/);
  for (const p of ["*", "echo write_file", "write_files /a", "ls", ""]) assert.equal(note(p), null, p);
  assert.match(renderBashApprovalRuleNoteHTML({ action: "allow", pattern: "write_file /workspace/x" }), /Lets the tool write_file/);
  assert.equal(fileRuleNote(null), null);
});
