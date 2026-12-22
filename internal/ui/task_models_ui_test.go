package ui

import (
	"os/exec"
	"strconv"
	"strings"
	"testing"
)

// TestTaskOptionsCreateForwardsModelAndConfirm verifies U1 and clear 403/409/423
// refusal messaging directly against the bundled dist/app.js:
//   - submitTaskOptionsCreate -> startNewTaskForBot -> createTaskForBot forwards
//     llm_model_id and confirm_cross_endpoint in POST /api/bots/{id}/tasks.
//   - Blank llm_model_id / unchecked confirm_cross_endpoint are omitted.
//   - 403 / 423 refusals display a plain reason inline (#task-create-error) and
//     in toast without closing the modal.
func TestTaskOptionsCreateForwardsModelAndConfirm(t *testing.T) {
	if _, err := exec.LookPath("node"); err != nil {
		t.Skip("node not installed")
	}
	appJS, sliceSection := appJSForVM(t)
	createSection := sliceSection("async function createTaskForBot(botId, payload = {})", "async function closeTaskById(taskId, opts = {})")
	submitSection := sliceSection("async function submitTaskOptionsCreate(form)", "function openBotMenu(trigger, point = null)")

	// Also verify dist/styles.css fixes U2 (.task-model-badge uses inline-block, not inline-flex)
	// and dist/app.js uses check-row (U3), Cancel button (N1), and uses_tasks (U5).
	rawCSS, err := distFS.ReadFile("dist/styles.css")
	if err != nil {
		t.Fatalf("read dist/styles.css: %v", err)
	}
	css := string(rawCSS)
	if idx := strings.Index(css, ".task-model-badge {"); idx < 0 || !strings.Contains(css[idx:idx+220], "display: inline-block;") {
		t.Fatalf("dist/styles.css .task-model-badge must use display: inline-block for ellipsis")
	}
	if strings.Contains(appJS, `class="checkbox-row"`) {
		t.Fatalf("dist/app.js still references undefined class checkbox-row")
	}
	if !strings.Contains(appJS, `b.uses_tasks ? "tasks" : ""`) {
		t.Fatalf("dist/app.js openLLMDeleteConfirmModal missing uses_tasks role label")
	}

	script := `
const assert = require("node:assert/strict");
const vm = require("node:vm");

const bot1 = { id: "bot-1", pod_id: "pod-1", name: "coder", display_name: "Coder", archived: false, tasks: [] };
const pod1 = { id: "pod-1", encrypted: true, bots: [bot1] };
const apiCalls = [];
let apiImpl = async () => ({ id: "task-new", kind: "task", parent_bot_id: "bot-1", llm_model_id: "m-cross-c" });
const toasts = [];
let modalClosed = 0;

class FakeFormData {
  constructor(form) { this.form = form; }
  get(k) { return Object.prototype.hasOwnProperty.call(this.form._values, k) ? this.form._values[k] : ""; }
}

const sandbox = {
  console,
  setTimeout: () => 0,
  clearTimeout: () => {},
  FormData: FakeFormData,
  state: { pods: [pod1], selectedBotId: "bot-1" },
  api: async (url, opts) => {
    apiCalls.push({ url, opts: JSON.parse(JSON.stringify(opts || {})) });
    return apiImpl(url, opts);
  },
  toast: (msg, kind) => { toasts.push({ msg, kind }); },
  findBot: (id) => (id === "bot-1" ? bot1 : null),
  findPodForBot: () => pod1,
  isTaskBot: (b) => Boolean(b && b.kind === "task"),
  upsertBotOrTaskInPods: () => true,
  findFormSubmitButton: () => ({ disabled: false }),
  closeModal: () => { modalClosed++; },
  selectBot: () => {},
  openBotTile: () => {},
  focusComposerForBot: () => {},
  renderSidebar: () => {},
  renderHeader: () => {},
  formatCrossEndpointRefusalError: (err, fallback) => {
    const raw = String((err && err.message) || err || "").trim();
    if (!raw || /^(403|409|423)\b/i.test(raw)) {
      return err && err.status === 423 ? "This encrypted Pod is locked. Unlock it before changing model settings." : fallback;
    }
    return raw;
  },
};
vm.createContext(sandbox);
vm.runInContext(` + strconv.Quote(createSection+"\n"+submitSection) + `, sandbox);

function makeForm(values, opts = {}) {
  const errEl = { hidden: true, textContent: "" };
  const confirmCb = { checked: Boolean(opts.confirmChecked) };
  const confirmWrap = { hidden: !opts.confirmVisible };
  return {
    dataset: { botId: "bot-1", podId: "pod-1" },
    _values: values,
    _errEl: errEl,
    _confirmWrap: confirmWrap,
    querySelector(sel) {
      if (sel === "#task-create-confirm-cross") return confirmCb;
      if (sel === "#task-create-confirm-cross-wrap") return confirmWrap;
      if (sel === "#task-create-error") return errEl;
      return null;
    },
  };
}

(async () => {
  // 1. Cross-endpoint model + confirmation forwarded in POST /api/bots/bot-1/tasks.
  const f1 = makeForm(
    { title: "Audit", prompt: "Inspect logs", llm_model_id: "m-cross-c" },
    { confirmVisible: true, confirmChecked: true },
  );
  await sandbox.submitTaskOptionsCreate(f1);
  assert.equal(apiCalls.length, 1);
  assert.equal(apiCalls[0].url, "/api/bots/bot-1/tasks");
  assert.equal(apiCalls[0].opts.method, "POST");
  assert.deepEqual(apiCalls[0].opts.body, {
    title: "Audit",
    prompt: "Inspect logs",
    llm_model_id: "m-cross-c",
    confirm_cross_endpoint: true,
  });
  assert.equal(modalClosed, 1);

  // 2. Default model (empty llm_model_id) omits llm_model_id and confirm_cross_endpoint.
  const f2 = makeForm({ title: "", prompt: "Quick check", llm_model_id: "" });
  await sandbox.submitTaskOptionsCreate(f2);
  assert.equal(apiCalls.length, 2);
  assert.deepEqual(apiCalls[1].opts.body, { prompt: "Quick check" });
  assert.equal(modalClosed, 2);

  // 3. 403 non-owner refusal keeps modal open and renders plain reason inline + toast.
  apiImpl = async () => {
    const e = new Error("Only the Pod owner may configure or change a cross-endpoint task model pairing on an encrypted Pod.");
    e.status = 403;
    throw e;
  };
  const f3 = makeForm({ title: "Blocked", prompt: "Test", llm_model_id: "m-cross-c" }, { confirmVisible: true, confirmChecked: true });
  await sandbox.submitTaskOptionsCreate(f3);
  assert.equal(modalClosed, 2, "modal must stay open on 403");
  assert.equal(f3._errEl.hidden, false);
  assert.ok(f3._errEl.textContent.includes("Only the Pod owner"));
  assert.ok(toasts[toasts.length - 1].msg.includes("Only the Pod owner"));

  // 4. Bare 423 refusal shows a plain locked explanation instead of bare "423 Locked".
  apiImpl = async () => {
    const e = new Error("423 Locked");
    e.status = 423;
    throw e;
  };
  const f4 = makeForm({ title: "Locked", prompt: "Test", llm_model_id: "m-cross-c" }, { confirmVisible: true, confirmChecked: true });
  await sandbox.submitTaskOptionsCreate(f4);
  assert.equal(f4._errEl.hidden, false);
  assert.ok(f4._errEl.textContent.includes("locked"), "expected plain locked message, got: " + f4._errEl.textContent);
  assert.equal(f4._errEl.textContent.startsWith("423"), false);
})().catch((err) => { console.error(err); process.exit(1); });
`

	cmd := exec.Command("node", "-e", script)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("node task options test failed: %v\n%s", err, string(out))
	}
}

// TestTaskReopenConfirmAndRefusal verifies R3-D2 UI behavior directly against
// the bundled dist/app.js:
//   - 409 cross_endpoint_confirmation_required opens the confirmation modal.
//   - Submitting the confirmation modal posts { confirm_cross_endpoint: true }.
//   - 403 / 423 refusals display a plain reason instead of bare status codes.
func TestTaskReopenConfirmAndRefusal(t *testing.T) {
	if _, err := exec.LookPath("node"); err != nil {
		t.Skip("node not installed")
	}
	_, sliceSection := appJSForVM(t)
	reopenByIdSection := sliceSection("async function reopenTaskById(taskId, opts = {})", "// PUT only the changed task metadata fields")
	reopenActionSection := sliceSection("let pendingReopenConfirmAction = null;", "async function taskDeleteAction(taskId)")

	script := `
const assert = require("node:assert/strict");
const vm = require("node:vm");

const apiCalls = [];
let apiImpl = async () => ({ id: "task-1", task_status: "open" });
const toasts = [];
const openedModals = [];
let modalClosed = 0;

const sandbox = {
  console,
  api: async (url, opts) => {
    apiCalls.push({ url, opts: JSON.parse(JSON.stringify(opts || {})) });
    return apiImpl(url, opts);
  },
  toast: (msg, kind) => { toasts.push({ msg, kind }); },
  findBot: (id) => ({ id, kind: "task", task_title: "Pinned Task" }),
  taskTitle: (b) => b.task_title || "Task",
  esc: (s) => String(s),
  escAttr: (s) => String(s),
  openModal: (title, body, opts) => { openedModals.push({ title, body, opts }); },
  closeModal: () => { modalClosed++; },
  findFormSubmitButton: () => ({ disabled: false }),
  formatCrossEndpointRefusalError: (err, fallback) => {
    const raw = String((err && err.message) || err || "").trim();
    if (!raw || /^(403|409|423)\b/i.test(raw)) {
      return err && err.status === 423 ? "This encrypted Pod is locked. Unlock it before changing model settings." : fallback;
    }
    return raw;
  },
};
vm.createContext(sandbox);
vm.runInContext(` + strconv.Quote(reopenByIdSection+"\n"+reopenActionSection) + `, sandbox);

(async () => {
  // 1. 409 cross_endpoint_confirmation_required opens confirm modal instead of error toast.
  apiImpl = async () => {
    const e = new Error("Explicit confirmation is required before sending task context to a different model endpoint on an encrypted Pod.");
    e.status = 409;
    e.code = "cross_endpoint_confirmation_required";
    throw e;
  };
  await sandbox.taskReopenAction("task-1");
  assert.equal(apiCalls.length, 1);
  assert.equal(apiCalls[0].url, "/api/bots/task-1/reopen");
  assert.equal(apiCalls[0].opts.body, undefined);
  assert.equal(openedModals.length, 1);
  assert.ok(openedModals[0].title.includes("Confirm Reopen"));
  assert.ok(openedModals[0].body.includes("Explicit confirmation is required"));

  // 2. Submitting confirm modal posts confirm_cross_endpoint: true and closes modal.
  apiImpl = async () => ({ id: "task-1", task_status: "open" });
  const errEl = { hidden: true, textContent: "" };
  await sandbox.submitReopenTaskConfirm({
    dataset: { taskId: "task-1" },
    querySelector: (s) => (s === "#task-reopen-confirm-error" ? errEl : null),
  });
  assert.equal(apiCalls.length, 2);
  assert.deepEqual(apiCalls[1].opts.body, { confirm_cross_endpoint: true });
  assert.equal(modalClosed, 1);
  assert.equal(toasts[toasts.length - 1].kind, "ok");

  // 3. 403 non-owner refusal shows plain reason in toast (no confirm modal).
  apiImpl = async () => {
    const e = new Error("Only the Pod owner may configure or change a cross-endpoint task model pairing on an encrypted Pod.");
    e.status = 403;
    throw e;
  };
  await sandbox.taskReopenAction("task-1");
  assert.equal(openedModals.length, 1);
  assert.equal(toasts[toasts.length - 1].kind, "error");
  assert.ok(toasts[toasts.length - 1].msg.includes("Only the Pod owner"));

  // 4. Bare 403 falls back to plain human reason (never "403 Forbidden").
  apiImpl = async () => {
    const e = new Error("403 Forbidden");
    e.status = 403;
    throw e;
  };
  await sandbox.taskReopenAction("task-1");
  assert.ok(toasts[toasts.length - 1].msg.includes("Only the Pod owner"));
  assert.equal(toasts[toasts.length - 1].msg.startsWith("403"), false);
})().catch((err) => { console.error(err); process.exit(1); });
`

	cmd := exec.Command("node", "-e", script)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("node task reopen test failed: %v\n%s", err, string(out))
	}
}

// TestImplicitComposerAndInterviewReopenConfirm verifies B3-D1 and B3-D2 directly
// against the bundled dist/app.js:
//   - submitComposer on 409 cross_endpoint_confirmation_required restores draft +
//     attachments, suppresses redundant error toast, and opens Confirm Reopen modal.
//   - Cancel clears the pending action while preserving composer draft + attachments.
//   - Confirm retries POST /api/bots/{id}/messages with confirm_cross_endpoint: true.
//   - submitInterview on 409 opens Confirm Reopen modal, preserves selection on Cancel,
//     retries POST /api/bots/{id}/interview-reply with confirm_cross_endpoint: true
//     on Confirm, and shows plain refusal reason on bare 403.
func TestImplicitComposerAndInterviewReopenConfirm(t *testing.T) {
	if _, err := exec.LookPath("node"); err != nil {
		t.Skip("node not installed")
	}
	_, sliceSection := appJSForVM(t)
	reopenActionSection := sliceSection("let pendingReopenConfirmAction = null;", "async function taskDeleteAction(taskId)")
	composerSection := sliceSection("async function postMessage(botId, content, opts = {})", "// ---------------------------------------------------------------------------\n// 6b. Voice input")
	interviewSection := sliceSection("async function submitInterview(id, opts = {})", "// ---------------------------------------------------------------------------\n// 8b. Zero-exposure secret input")

	script := `
const assert = require("node:assert/strict");
const vm = require("node:vm");

const bot = { id: "task-1", pod_id: "pod-1", kind: "task", task_title: "Closed Cross", task_status: "closed" };
const pod = { id: "pod-1", encrypted: true, locked: false };
const ta = { value: "DO NOT LOSE THIS TYPED MESSAGE", focused: false, focus() { this.focused = true; } };
const apiCalls = [];
let apiImpl = async () => ({ id: "msg-1" });
const toasts = [];
const openedModals = [];
let modalClosed = 0;

const ivPrompt = {
  id: "iv-1",
  title: "Deploy target",
  questions: [{ id: "q1", header: "Env", question: "Where?", options: ["Staging", "Prod"] }],
};
const ivDraft = {
  submitting: false,
  notes: "keep this note",
  byQ: new Map([["q1", { selected: new Set(["Staging"]), useOther: false, other: "", skipped: false }]]),
};

const sandbox = {
  console,
  document: { activeElement: null },
  state: {
    me: { llm_ready: true },
    composerDrafts: new Map(),
    pendingAttachments: new Map([["task-1", [{ kind: "file", name: "spec.txt", path: "/workspace/spec.txt", size: 12 }]]]),
    botStates: new Map(),
  },
  api: async (url, opts) => {
    apiCalls.push({ url, opts: JSON.parse(JSON.stringify(opts || {})) });
    return apiImpl(url, opts);
  },
  toast: (msg, kind) => { toasts.push({ msg, kind }); },
  findBot: (id) => (id === "task-1" ? bot : null),
  findPodForBot: () => pod,
  selectedBot: () => bot,
  selectedPod: () => pod,
  resolveTileEl: () => null,
  botForTileEl: () => bot,
  podForTileEl: () => pod,
  findComposerInputForBot: () => ta,
  getAttachments: (id) => [...(sandbox.state.pendingAttachments.get(id) || [])],
  isPodLocked: () => false,
  parseSlashCommand: () => null,
  fmtBytes: (n) => n + " B",
  hideSlashAutocomplete: () => {},
  autosize: () => {},
  persistComposerDrafts: () => {},
  updateComposerAttachments: () => {},
  markBotRead: () => {},
  unlockTtsAudioContext: () => {},
  renderSidebar: () => {},
  clearTurnJumpPending: () => {},
  cancelOpenBottomPin: () => {},
  updateThreadHead: () => {},
  updateThreadBanner: () => {},
  updateThreadTimeline: () => {},
  taskTitle: (b) => b.task_title || "Task",
  esc: (s) => String(s),
  escAttr: (s) => String(s),
  openModal: (title, body, opts) => { openedModals.push({ title, body, opts }); },
  closeModal: () => { sandbox.clearPendingReopenConfirmAction(); modalClosed++; },
  findFormSubmitButton: () => ({ disabled: false }),
  findPromptAndBot: () => ({ prompt: ivPrompt, bot, pod }),
  findPrompt: () => ivPrompt,
  getInterviewDraft: () => ivDraft,
  updateInterviewCard: () => {},
  reopenTaskById: async () => ({}),
  formatCrossEndpointRefusalError: (err, fallback) => {
    const raw = String((err && err.message) || err || "").trim();
    if (!raw || /^(403|409|423)\b/i.test(raw)) {
      return err && err.status === 423 ? "This encrypted Pod is locked. Unlock it before changing model settings." : fallback;
    }
    return raw;
  },
};
vm.createContext(sandbox);
vm.runInContext(` + strconv.Quote(reopenActionSection+"\n"+composerSection+"\n"+interviewSection) + `, sandbox);

const makeConfirmForm = () => {
  const errEl = { hidden: true, textContent: "" };
  return { dataset: { taskId: "task-1" }, querySelector: (s) => (s === "#task-reopen-confirm-error" ? errEl : null) };
};

(async () => {
  // 1. Composer submit -> 409 opens Confirm Reopen modal, preserves draft + attachment, no redundant toast.
  apiImpl = async () => {
    const e = new Error("Explicit confirmation is required before sending task context to a different model endpoint on an encrypted Pod.");
    e.status = 409;
    e.code = "cross_endpoint_confirmation_required";
    throw e;
  };
  await sandbox.submitComposer();
  assert.equal(apiCalls.length, 1);
  assert.equal(apiCalls[0].url, "/api/bots/task-1/messages");
  assert.equal(apiCalls[0].opts.body.confirm_cross_endpoint, undefined);
  assert.equal(openedModals.length, 1);
  assert.equal(toasts.length, 0, "no redundant 409 toast when Confirm Reopen modal opens");
  assert.equal(ta.value, "DO NOT LOSE THIS TYPED MESSAGE");
  assert.equal(sandbox.state.pendingAttachments.get("task-1").length, 1);

  // Cancel leaves draft + attachment intact.
  sandbox.closeModal();
  assert.equal(ta.value, "DO NOT LOSE THIS TYPED MESSAGE");
  assert.equal(sandbox.state.pendingAttachments.get("task-1").length, 1);

  // Re-trigger 409 then Confirm -> retries with confirm_cross_endpoint: true and clears draft + attachments!
  await sandbox.submitComposer();
  assert.equal(openedModals.length, 2);
  apiImpl = async () => ({ id: "msg-confirmed" });
  await sandbox.submitReopenTaskConfirm(makeConfirmForm());
  assert.equal(apiCalls.length, 3);
  assert.equal(apiCalls[2].url, "/api/bots/task-1/messages");
  assert.equal(apiCalls[2].opts.body.confirm_cross_endpoint, true);
  assert.ok(apiCalls[2].opts.body.content.includes("DO NOT LOSE THIS TYPED MESSAGE"));
  assert.ok(apiCalls[2].opts.body.content.includes("spec.txt"));
  assert.equal(ta.value, "");
  assert.equal(sandbox.state.pendingAttachments.get("task-1").length, 0);

  // 2. Interview submit -> 409 opens Confirm Reopen modal, preserves selection on Cancel, retries with confirm=true on Confirm!
  apiImpl = async () => {
    const e = new Error("Explicit confirmation is required before sending task context to a different model endpoint on an encrypted Pod.");
    e.status = 409;
    e.code = "cross_endpoint_confirmation_required";
    throw e;
  };
  await sandbox.submitInterview("iv-1");
  assert.equal(openedModals.length, 3);
  assert.equal(ivDraft.submitting, false);
  assert.equal(ivDraft.byQ.get("q1").selected.has("Staging"), true);
  assert.equal(ivDraft.notes, "keep this note");

  // Cancel preserves interview selection.
  sandbox.closeModal();
  assert.equal(ivDraft.byQ.get("q1").selected.has("Staging"), true);

  // Re-trigger 409 then Confirm -> posts confirm_cross_endpoint: true!
  await sandbox.submitInterview("iv-1");
  apiImpl = async () => ({ id: "iv-msg-1" });
  await sandbox.submitReopenTaskConfirm(makeConfirmForm());
  const lastIvCall = apiCalls[apiCalls.length - 1];
  assert.equal(lastIvCall.url, "/api/bots/task-1/interview-reply");
  assert.equal(lastIvCall.opts.body.confirm_cross_endpoint, true);
  assert.equal(lastIvCall.opts.body.answers[0].selected[0], "Staging");
  assert.equal(toasts[toasts.length - 1].kind, "ok");

  // 3. Non-owner bare 403 on interview reply gives plain refusal reason (never "403 Forbidden").
  ivDraft.submitting = false;
  apiImpl = async () => {
    const e = new Error("403 Forbidden");
    e.status = 403;
    throw e;
  };
  await sandbox.submitInterview("iv-1");
  assert.equal(toasts[toasts.length - 1].kind, "error");
  assert.ok(toasts[toasts.length - 1].msg.includes("Only the Pod owner"));
  assert.equal(toasts[toasts.length - 1].msg.startsWith("403"), false);

  // 4. B4-D1: openReopenTaskConfirmModal focuses Cancel on mount and submitInterview passes returnFocusTo.
  let focusedCancel = 0;
  const fakeCancelBtn = { focus() { focusedCancel++; } };
  const reopenModal = openedModals[0];
  assert.equal(typeof reopenModal.opts.onMount, "function", "openReopenTaskConfirmModal must define onMount focus placement");
  reopenModal.opts.onMount({
    querySelector: (sel) => (sel === '.modal-foot [data-action="close-modal"]' ? fakeCancelBtn : null),
  });
  assert.equal(focusedCancel, 1, "onMount must focus Cancel button synchronously");

  const fakeSubmitBtn = { id: "iv-submit-btn", isConnected: true };
  sandbox.document.querySelector = (sel) =>
    sel.includes('interview-submit') && sel.includes('iv-1') ? fakeSubmitBtn : null;
  ivDraft.submitting = false;
  apiImpl = async () => {
    const e = new Error("Explicit confirmation is required.");
    e.status = 409;
    e.code = "cross_endpoint_confirmation_required";
    throw e;
  };
  await sandbox.submitInterview("iv-1");
  assert.equal(openedModals[openedModals.length - 1].opts.returnFocusTo, fakeSubmitBtn);
  sandbox.closeModal();

  // 5. B4-D2: rapid double-Enter on an async slash command (/interview ...) fires ONLY 1 POST,
  //    and the guard releases cleanly in finally so a subsequent send succeeds.
  const callsBeforeSlash = apiCalls.length;
  let releaseSlash;
  sandbox.parseSlashCommand = (raw) =>
    raw.startsWith("/interview ")
      ? {
          args: raw.slice("/interview ".length),
          cmd: {
            run: async (args) => {
              await new Promise((r) => { releaseSlash = r; });
              return { handled: false, text: "Interview kickoff: " + args };
            },
          },
        }
      : null;
  apiImpl = async () => ({ id: "msg-slash-1" });
  ta.value = "/interview rapid double enter";
  const p1 = sandbox.submitComposer();
  const p2 = sandbox.submitComposer(); // second rapid Enter while slash.cmd.run is awaiting!
  releaseSlash();
  await Promise.all([p1, p2]);
  assert.equal(apiCalls.length - callsBeforeSlash, 1, "double-Enter during async slash command must send exactly 1 POST");
  assert.equal(apiCalls[apiCalls.length - 1].opts.body.content, "Interview kickoff: rapid double enter");

  // Guard released in finally -> subsequent send on the same bot succeeds!
  sandbox.parseSlashCommand = () => null;
  ta.value = "follow-up after guard release";
  await sandbox.submitComposer();
  assert.equal(apiCalls.length - callsBeforeSlash, 2);
})().catch((err) => { console.error(err); process.exit(1); });
`

	cmd := exec.Command("node", "-e", script)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("node implicit reopen test failed: %v\n%s", err, string(out))
	}
}

// TestModalFocusTrap verifies B4-D1 and B5-D1 modal Tab/Shift+Tab focus trap
// directly against the bundled dist/app.js, including:
//   - hidden-ancestor (display:none / getClientRects() === 0) exclusion
//   - closed <details> exclusion (while keeping <summary> and open <details> children)
//   - visibility:hidden, disabled, inert, and tabindex=-1 exclusion
//   - dynamic content appearing after modal open (recomputed on each Tab)
//   - focus() rejection fallthrough and activeElement not in focusables
func TestModalFocusTrap(t *testing.T) {
	if _, err := exec.LookPath("node"); err != nil {
		t.Skip("node not installed")
	}
	_, sliceSection := appJSForVM(t)
	trapSection := sliceSection("function isInsideClosedDetails(el, stopAt)", "function openModal(title, bodyHTML, opts = {})")

	script := `
const assert = require("node:assert/strict");
const vm = require("node:vm");

let activeEl = null;
const makeEl = (name, opts = {}) => {
  const el = {
    name,
    tagName: opts.tagName || "BUTTON",
    hidden: Boolean(opts.hidden),
    disabled: Boolean(opts.disabled),
    inert: Boolean(opts.inert),
    tabIndex: opts.tabIndex ?? 0,
    style: opts.style || {},
    parentElement: opts.parent || null,
    isConnected: opts.isConnected !== false,
    _rects: opts.rects,
    _unfocusable: Boolean(opts.unfocusable),
    getAttribute(k) {
      if (k === "tabindex" && opts.tabIndex !== undefined) return String(opts.tabIndex);
      if (k === "inert" && this.inert) return "";
      if (k === "hidden" && this.hidden) return "";
      return null;
    },
    closest(sel) {
      let cur = this;
      while (cur) {
        if (sel === "[hidden]" && cur.hidden) return cur;
        if (sel === "[inert]" && cur.inert) return cur;
        cur = cur.parentElement;
      }
      return null;
    },
    getClientRects() {
      if (typeof this._rects === "function") return this._rects();
      if (Array.isArray(this._rects)) return this._rects;
      // Mirror browser layout: empty rects when self or ancestor has display:none or closed details.
      let cur = this;
      while (cur) {
        if (cur.style && cur.style.display === "none") return [];
        if (cur.hidden) return [];
        if (cur.parentElement && cur.parentElement.tagName === "DETAILS" && !cur.parentElement.open && cur.tagName !== "SUMMARY") return [];
        cur = cur.parentElement;
      }
      return [{ width: 10, height: 10 }];
    },
    focus() {
      if (this._unfocusable) return; // simulates silent browser focus() failure
      activeEl = this;
    },
  };
  return el;
};

const closeBtn = makeEl("close");
const dropzone = makeEl("dropzone", { tagName: "DIV" });
const hiddenWrap = { tagName: "DIV", style: { display: "none" }, parentElement: null };
const hiddenActionBtn = makeEl("fido-decrypt", { parent: hiddenWrap });
const hiddenToggleBtn = makeEl("fido-recovery", { parent: hiddenWrap });
const detailsClosed = { tagName: "DETAILS", open: false, parentElement: null };
const summaryEl = makeEl("details-summary", { tagName: "SUMMARY", parent: detailsClosed });
const detailsChildBtn = makeEl("details-inner-btn", { parent: detailsClosed });
const visHiddenBtn = makeEl("vis-hidden", { style: { visibility: "hidden" } });
const disabledBtn = makeEl("disabled", { disabled: true });
const inertWrap = { tagName: "DIV", inert: true, parentElement: null };
const inertChildBtn = makeEl("inert-child", { parent: inertWrap });
const negTabEl = makeEl("neg-tab", { tabIndex: -1 });
const toggleInput1x1 = makeEl("toggle-1x1", { tagName: "INPUT", rects: [{ width: 1, height: 1 }] });

let allModalEls = [
  closeBtn,
  dropzone,
  summaryEl,
  detailsChildBtn,
  toggleInput1x1,
  visHiddenBtn,
  disabledBtn,
  inertChildBtn,
  negTabEl,
  hiddenActionBtn,
  hiddenToggleBtn,
];
const outsideTa = makeEl("outside-ta", { tagName: "TEXTAREA" });
const modal = {
  querySelectorAll: () => allModalEls,
  contains: (el) => allModalEls.includes(el),
};
const sandbox = {
  isModalOpen: () => true,
  $: () => ({ querySelector: () => modal }),
  document: { get activeElement() { return activeEl; } },
};
vm.createContext(sandbox);
vm.runInContext(` + strconv.Quote(trapSection) + `, sandbox);

// 1. Hidden display:none ancestor, closed <details> child, visibility:hidden, disabled, inert, tabindex=-1 excluded;
//    <summary> and 1x1 toggle input remain included!
const initial = Array.from(sandbox.getModalFocusableElements(modal), (e) => e.name);
assert.deepEqual(initial, ["close", "dropzone", "details-summary", "toggle-1x1"]);

// 2. Tab from last visible element wraps to closeBtn (never escapes to BODY!).
activeEl = toggleInput1x1;
let prevented = 0;
assert.equal(sandbox.trapModalTabKeydown({ key: "Tab", shiftKey: false, preventDefault() { prevented++; } }), true);
assert.equal(activeEl, closeBtn);
assert.equal(prevented, 1);

// 3. Shift+Tab from closeBtn wraps to last visible element (toggleInput1x1, NOT hiddenToggleBtn!).
activeEl = closeBtn;
assert.equal(sandbox.trapModalTabKeydown({ key: "Tab", shiftKey: true, preventDefault() { prevented++; } }), true);
assert.equal(activeEl, toggleInput1x1);

// 4. Dynamic content appears after open: hiddenWrap becomes visible AND details opens -> recomputed on Tab!
hiddenWrap.style.display = "";
detailsClosed.open = true;
const expanded = Array.from(sandbox.getModalFocusableElements(modal), (e) => e.name);
assert.deepEqual(expanded, ["close", "dropzone", "details-summary", "details-inner-btn", "toggle-1x1", "fido-decrypt", "fido-recovery"]);
activeEl = closeBtn;
assert.equal(sandbox.trapModalTabKeydown({ key: "Tab", shiftKey: true, preventDefault() {} }), true);
assert.equal(activeEl, hiddenToggleBtn);

// 5. focus() failure fallthrough: if last element silently refuses focus(), falls through to previous focusable!
hiddenToggleBtn._unfocusable = true;
activeEl = closeBtn;
assert.equal(sandbox.trapModalTabKeydown({ key: "Tab", shiftKey: true, preventDefault() {} }), true);
assert.equal(activeEl, hiddenActionBtn, "must fall through to next valid candidate when focus() fails");
hiddenToggleBtn._unfocusable = false;

// 6. Active element outside modal OR inside modal but no longer focusable (e.g. just disabled) gets pulled back safely!
activeEl = outsideTa;
assert.equal(sandbox.trapModalTabKeydown({ key: "Tab", shiftKey: false, preventDefault() {} }), true);
assert.equal(activeEl, closeBtn);

activeEl = disabledBtn; // inside modal but not in focusables
assert.equal(sandbox.trapModalTabKeydown({ key: "Tab", shiftKey: false, preventDefault() {} }), true);
assert.equal(activeEl, closeBtn);
`

	cmd := exec.Command("node", "-e", script)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("node modal focus trap test failed: %v\n%s", err, string(out))
	}
}
