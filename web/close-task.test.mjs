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
const code = [slice("const ESC_MAP =", "function num("), slice("// The tasks the server is closing", "let pendingReopenConfirmAction =")].join("\n");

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
    elements: [checkbox, btn], // the button stands in the footer, but is the form's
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
    openModal: (_title, _html, opts) => {
      sb.opened++;
      sb.footer = opts.footerHTML;
    },
    closeModal: () => sb.modalsClosed++,
    closeTile: (id) => sb.tilesClosed.push(id),
    findTileLeafById: () => ({ botId: "task-1" }),
    findFormSubmitButton: (f) => f.btn,
    toast: (msg, kind) => sb.toasts.push([kind, msg]),
    timers: [],
    setTimeout: (fn, ms) => sb.timers.push({ fn, ms }),
    clearTimeout: (n) => (sb.timers[n - 1].cleared = true),
    closeTaskById: (id, body) => new Promise((ok, fail) => calls.push({ id, body, ok, fail })),
  };
  vm.createContext(sb);
  vm.runInContext(code, sb);
  return sb;
}

for (const notify of [false, true]) {
  const label = notify ? "Close & Notify Parent" : "Close Task";
  test(`"${label}" shows a spinner, and keeps the focus, until the server answers`, async () => {
    const sb = load();
    const form = dialog({ notify });
    const done = sb.saveCloseTask(form);
    assert.match(form.btn.innerHTML, /<span class="spinner" aria-hidden="true"><\/span>/);
    assert.equal(form.btn.textContent.trim(), label, "the label is still read");
    assert.equal(form.btn.disabled, false, "a disabled button drops the focus");
    assert.equal(form.btn.focused, 1);
    assert.equal(form.btn.attrs["aria-busy"], "true");
    assert.equal(form.btn.attrs["aria-disabled"], "true");
    assert.equal(form.checkbox.disabled, true);
    assert.equal(sb.modalsClosed, 0);
    sb.calls[0].ok({});
    await done;
    assert.equal(sb.calls[0].body.notify_parent, notify);
    assert.deepEqual(sb.timers.map((t) => Boolean(t.cleared)), [true], "the 30 seconds still run");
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
  assert.deepEqual(form.btn.attrs, {});
  assert.equal(form.checkbox.disabled, false);
  assert.equal(form.btn.focused, 2);
  assert.equal(sb.modalsClosed, 0);
  assert.deepEqual(sb.tilesClosed, []);
  assert.equal(sb.timers[0].cleared, true, "the 30 seconds still run");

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
    assert.equal(form.btn.focused, 1, "focus taken from the other dialog");
    assert.deepEqual(sb.tilesClosed, answer === "ok" ? ["tile-1"] : []);
    assert.equal(sb.toasts.length, 1);
  }
});

test("Cancel stands beside the button", () => {
  const sb = load();
  sb.taskCloseAction("task-1");
  assert.match(sb.footer, /<button type="button" class="btn ghost" data-action="close-modal">Cancel<\/button>\s*<button type="submit" form="task-close-form"/);
});

// A close the server has not answered for 30 seconds.
async function unanswered(sb = load(), form = dialog()) {
  const done = sb.saveCloseTask(form);
  assert.equal(sb.timers.at(-1).ms, 30000);
  sb.timers.at(-1).fn();
  return { sb, form, done };
}

test("no answer for 30 seconds: the dialog says so and can be used again", async () => {
  const { sb, form, done } = await unanswered();
  assert.match(form.error.textContent, /not answered for 30 seconds/);
  assert.equal(form.error.hidden, false);
  assert.deepEqual(form.btn.attrs, {});
  assert.equal(form.checkbox.disabled, false);
  sb.taskCloseAction("task-1");
  assert.equal(sb.opened, 1, "nor can it be opened again");
  // The answer comes after all.
  sb.calls[0].ok({});
  await done;
  assert.equal(sb.modalsClosed, 1);
  assert.deepEqual(sb.tilesClosed, ["tile-1"]);
});

test("a second try after no answer: whichever is answered first counts, once", async () => {
  for (const first of [0, 1]) {
    const { sb, form, done } = await unanswered();
    const again = sb.saveCloseTask(form);
    assert.equal(form.error.hidden, true);
    assert.equal(form.btn.attrs["aria-busy"], "true");
    assert.equal(sb.calls.length, 2);
    sb.calls[first].ok({});
    await [done, again][first];
    sb.calls[1 - first].fail(new Error("task is already closed"));
    await Promise.all([done, again]);
    assert.deepEqual(sb.toasts, [["ok", "Task closed"]]);
    assert.equal(sb.modalsClosed, 1);
    assert.equal(form.error.hidden, true);
  }
  // Both say yes.
  const { sb, form, done } = await unanswered();
  const again = sb.saveCloseTask(form);
  sb.calls.forEach((c) => c.ok({}));
  await Promise.all([done, again]);
  assert.equal(sb.toasts.length, 1);
  assert.equal(sb.modalsClosed, 1);
  // The first fails late while the second is waited for.
  const u = await unanswered();
  const second = u.sb.saveCloseTask(u.form);
  u.sb.calls[0].fail(new Error("gateway timeout"));
  await u.done;
  assert.equal(u.form.btn.attrs["aria-busy"], "true");
  assert.equal(u.form.error.hidden, true);
  u.sb.calls[1].fail(new Error("no"));
  await second;
  assert.equal(u.form.error.textContent, "no");
  assert.ok(u.sb.timers.every((t) => t.cleared));
});

test("no answer to a dismissed dialog says nothing, but lets the task be closed again", async () => {
  const sb = load();
  const form = dialog();
  sb.saveCloseTask(form);
  form.isConnected = false;
  sb.timers[0].fn();
  assert.equal(form.error.hidden, true);
  assert.equal(form.btn.focused, 1);
  sb.taskCloseAction("task-1");
  assert.equal(sb.opened, 1);
});
