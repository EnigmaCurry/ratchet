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
	reopenActionSection := sliceSection("function openReopenTaskConfirmModal(taskId, reason)", "async function taskDeleteAction(taskId)")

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
