// node --test web/close-task.test.mjs — the button of the Close Task dialog while the server closes the task
import assert from "node:assert/strict";
import { readFileSync } from "node:fs";
import { dirname, join } from "node:path";
import { test } from "node:test";
import { fileURLToPath } from "node:url";
import vm from "node:vm";

const appJS = readFileSync(join(dirname(fileURLToPath(import.meta.url)), "app.js"), "utf8");
function slice(from, to) {
  const i = appJS.indexOf(from);
  assert.ok(i >= 0, `missing start anchor: ${from}`);
  const j = appJS.indexOf(to, i);
  assert.ok(j > i, `missing end anchor: ${to}`);
  return appJS.slice(i, j);
}
const code = [slice("const ESC_MAP =", "function num("), slice("const closingTasks =", "let pendingReopenConfirmAction =")].join("\n");

function button(label) {
  return {
    html: label,
    disabled: false,
    attrs: {},
    focused: 0,
    get innerHTML() { return this.html; },
    set innerHTML(v) { this.html = v; },
    get textContent() { return this.html.replace(/<[^>]*>/g, "").replace(/&amp;/g, "&"); },
    set textContent(v) { this.html = v.replace(/&/g, "&amp;"); },
    setAttribute(k, v) { this.attrs[k] = v; },
    removeAttribute(k) { delete this.attrs[k]; },
    focus() { assert.equal(this.disabled, false, "focus of a disabled button"); this.focused++; },
  };
}

function dialog({ notify = false } = {}) {
  const btn = button(notify ? "Close &amp; Notify Parent" : "Close Task");
  const checkbox = { checked: notify, disabled: false };
  const error = { hidden: true, textContent: "" };
  return {
    btn,
    checkbox,
    error,
    dataset: { taskId: "task-1", tileId: "tile-1" },
    isConnected: true,
    elements: [checkbox],
    querySelector: (sel) => ({ 'input[name="notify_parent"]': checkbox, "#task-close-error": error })[sel] || null,
  };
}

function load() {
  const calls = [];
  const sb = {
    calls,
    toasts: [],
    opened: 0,
    modalsClosed: 0,
    tilesClosed: [],
    state: { tileRoot: {} },
    FormData: class { get() { return ""; } },
    findBot: (id) => ({ id }),
    isTaskBot: () => true,
    findParentBot: () => null,
    field: (_label, html) => html,
    openModal: () => sb.opened++,
    closeModal: () => sb.modalsClosed++,
    closeTile: (id) => sb.tilesClosed.push(id),
    findTileLeafById: () => ({ botId: "task-1" }),
    findFormSubmitButton: (f) => f.btn,
    toast: (msg, kind) => sb.toasts.push([kind, msg]),
    closeTaskById: (id, body) => new Promise((ok, fail) => calls.push({ id, body, ok, fail })),
  };
  vm.createContext(sb);
  vm.runInContext(code, sb);
  return sb;
}

for (const notify of [false, true]) {
  const label = notify ? "Close & Notify Parent" : "Close Task";
  test(`"${label}" shows a spinner and is disabled until the server answers`, async () => {
    const sb = load();
    const form = dialog({ notify });
    const done = sb.saveCloseTask(form);
    assert.match(form.btn.innerHTML, /<span class="spinner" aria-hidden="true"><\/span>/);
    assert.equal(form.btn.textContent.trim(), label, "the label is still read");
    assert.equal(form.btn.disabled, true);
    assert.equal(form.btn.attrs["aria-busy"], "true");
    assert.equal(form.checkbox.disabled, true);
    assert.equal(sb.modalsClosed, 0);
    sb.calls[0].ok({});
    await done;
    assert.equal(sb.calls[0].body.notify_parent, notify);
    assert.equal(sb.modalsClosed, 1);
    assert.deepEqual(sb.tilesClosed, ["tile-1"]);
  });
}

test("no second close while one is under way", async () => {
  const sb = load();
  const form = dialog();
  const done = sb.saveCloseTask(form);
  await sb.saveCloseTask(form); // a second click, or Enter in a field
  form.isConnected = false; // dismissed
  sb.taskCloseAction("task-1");
  assert.equal(sb.opened, 0, "the dialog opens again");
  await sb.saveCloseTask(dialog());
  assert.equal(sb.calls.length, 1);
  sb.taskCloseAction("task-2");
  assert.equal(sb.opened, 1, "another task can be closed meanwhile");
  sb.calls[0].ok({});
  await done;
  sb.taskCloseAction("task-1"); // reopened since
  assert.equal(sb.opened, 2);
});

test("a failure is shown in the dialog, whose button can be used again", async () => {
  const sb = load();
  const form = dialog({ notify: true });
  let done = sb.saveCloseTask(form);
  sb.calls[0].fail(new Error("no <answer>"));
  await done;
  assert.deepEqual({ ...form.error }, { hidden: false, textContent: "no <answer>" });
  assert.equal(form.btn.innerHTML, "Close &amp; Notify Parent");
  assert.equal(form.btn.disabled, false);
  assert.equal("aria-busy" in form.btn.attrs, false);
  assert.equal(form.checkbox.disabled, false);
  assert.equal(form.btn.focused, 1);
  assert.equal(sb.modalsClosed, 0);
  assert.deepEqual(sb.tilesClosed, []);

  done = sb.saveCloseTask(form);
  assert.equal(form.error.hidden, true, "the old error stays");
  assert.equal(sb.calls.length, 2);
  sb.calls[1].ok({});
  await done;
  assert.equal(sb.modalsClosed, 1);
});

test("the answer to a dismissed dialog leaves another one alone", async () => {
  for (const answer of ["ok", "fail"]) {
    const sb = load();
    const form = dialog();
    const done = sb.saveCloseTask(form);
    form.isConnected = false;
    sb.calls[0][answer](new Error("late"));
    await done;
    assert.equal(sb.modalsClosed, 0);
    assert.equal(form.btn.focused, 0);
    assert.deepEqual(sb.tilesClosed, answer === "ok" ? ["tile-1"] : []);
    assert.equal(sb.toasts.length, 1);
  }
});
