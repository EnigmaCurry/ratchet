// What the page does with a new webhook. Run by `go test ./internal/ui`.
import { test } from "node:test";
import assert from "node:assert/strict";
import fs from "node:fs";
import vm from "node:vm";
import * as settingsForm from "./settings-form.js";

const app = fs.readFileSync(new URL("./app.js", import.meta.url), "utf8");
const start = app.indexOf("async function createWebhook(");
const code = app.slice(start, app.indexOf("async function installSkill(", start));

// create submits a form with these fields, to a server that may refuse it.
async function create(fields, refusal) {
  const p = {
    sent: [], toasts: [], cleared: false,
    FormData: class { get(name) { return fields[name] ?? null; } },
    $: () => ({}), loadPodWebhooksPane() {}, refusedWebhookChange() {}, webhookURL: (slug) => slug,
    toast: (msg, kind) => p.toasts.push([msg, kind]),
    api: async (url, opts) => { p.sent.push([url, opts.body.secret_value]); if (refusal) throw new Error(refusal); return { slug: "s" }; },
  };
  vm.runInNewContext(`${code}\nglobalThis.create = () => createWebhook({ dataset: { podId: "p" }, reset() { cleared = true; } });`, p);
  await p.create();
  return p;
}

const FIELDS = { slug: "s", target_bot_id: "b", secret_mode: "hmac_sha256", secret_value: "x" };

test("a webhook without a secret is not sent, and the page says why", async () => {
  for (const secret of ["", "  "]) {
    const p = await create({ ...FIELDS, secret_value: secret });
    assert.deepEqual(p.sent, []);
    assert.equal(p.toasts.length, 1);
    assert.match(p.toasts[0][0], /secret value is required/);
    assert.equal(p.toasts[0][1], "error");
  }
});

test("one with a secret is sent", async () => {
  const p = await create(FIELDS);
  assert.deepEqual(p.sent, [["/api/pods/p/webhooks", "x"]]);
  assert.equal(p.toasts[0][1], "ok");
  assert.ok(p.cleared, "the form is empty for the next one");
});

test("a secret that the server refuses is reported, and the form keeps what was entered", async () => {
  const p = await create(FIELDS, "the secret of a webhook (secret_value) needs at least 16 characters");
  assert.equal(p.toasts.length, 1);
  assert.match(p.toasts[0][0], /at least 16 characters/);
  assert.equal(p.toasts[0][1], "error");
  assert.equal(p.cleared, false);
});

test("both forms say how long a secret must be", () => {
  const hints = app.split("\n").filter((line) => line.includes('name="secret_value"'));
  assert.equal(hints.length, 2);
  for (const line of hints) assert.match(line, /At least 16 characters/);
});

// editor is the Webhooks tab of two hooks, with the form of the first one open. render takes a
// webhook to the controls of the form; server is what the list is asked for.
function editor() {
  const control = (name, value, more) => ({ name, value, defaultValue: value, tagName: "INPUT", type: "text", dataset: {}, dispatchEvent() {}, focus() {}, ...more });
  const box = (name, checked) => ({ ...control(name, "on", { type: "checkbox" }), checked, defaultChecked: checked });
  const render = (wh) => {
    const els = [control("slug", wh.slug), control("secret_mode", wh.secret_mode, { tagName: "SELECT", innerHTML: "" }), control("secret_value", "", { type: "password" }), control("prompt_template", wh.prompt_template, { tagName: "TEXTAREA" }), box("enabled", wh.enabled)];
    return { els, dataset: { webhookId: wh.id }, status: { style: {} }, submit: {}, isConnected: true, scrollIntoView() {}, closest: () => pane, querySelectorAll: () => els, get: (name) => els.find((el) => el.name === name),
      querySelector(sel) { return sel === "[data-webhook-status]" ? this.status : sel === '[type="submit"]' ? this.submit : els.find((el) => sel === `[name="${el.name}"]`); } };
  };
  const create = { hidden: false };
  const slot = { form: null, set innerHTML(form) { this.form = form || null; }, querySelector() { return this.form; } };
  const list = { contains: () => false };
  const pane = {
    dataset: { podId: "p" }, isConnected: true, querySelectorAll: () => [],
    querySelector: (sel) => ({ "[data-webhook-edit]": slot, "[data-webhook-list]": list, 'form[data-form="webhook"]': create, 'form[data-form="webhook-edit"]': slot.form })[sel],
  };
  const p = {
    ...settingsForm, Event, pane, list, create, slot, sent: [], toasts: [], server: [{ id: "w1", slug: "one", secret_mode: "bearer", prompt_template: "old", enabled: true, target_bot_id: "b" }, { id: "w2", slug: "two", secret_mode: "x", prompt_template: "", enabled: false, target_bot_id: "b" }],
    $: (sel) => (sel === "#modal-root" ? { querySelector: () => pane } : pane), state: { pods: [] }, mayEdit: true, isPodEditorOrOwner: (pod) => p.mayEdit && !(pod && ["viewer", "none"].includes(pod.member_role)), role: "editor", esc: String, escAttr: String, botNameById: String, webhookURL: String, field() {}, botOptions() {}, toast: (m, kind) => p.toasts.push([m, kind]),
    document: { activeElement: null, createElement: () => ({ set innerHTML(form) { this.content = form; } }) },
    api: async (url, opts) => {
      if (url === "/api/pods/p") {
        if (p.role instanceof Error) throw p.role;
        return { member_role: p.role };
      }
      if (!opts && p.role.status === 404) throw p.role;
      if (!opts) return structuredClone(p.server);
      p.sent.push([url, JSON.parse(JSON.stringify(opts.body))]);
      if (p.during) await p.during();
      if (p.fail) throw p.fail;
    },
  };
  const source = app.slice(app.indexOf("const WEBHOOK_MODES"), app.indexOf("function renderSkillChecks("));
  vm.runInNewContext(`${source}\nwebhookEditHTML = render;\nObject.assign(globalThis, { load: () => loadPodWebhooksPane("p", $("#modal-root")), edit: editWebhook, save: () => saveWebhook(slot.form), event: handleWebhooksChanged, html: webhookModeOptions });`, Object.assign(p, { render }));
  return p;
}
const settled = () => new Promise((r) => setTimeout(r));

test("the edit form sends only what was changed in it, and a secret only if there is a new one", async () => {
  const p = editor();
  await p.load();
  p.edit("w1");
  const form = p.slot.form;
  assert.equal(p.create.hidden, true);
  await p.save();
  assert.equal(form.status.textContent, "Nothing was changed");
  form.get("secret_value").value = "  ";
  form.get("prompt_template").value = "";
  await p.save();
  assert.deepEqual(p.sent, []);
  assert.match(form.status.textContent, /^Not saved: the new secret is only spaces/);
  form.get("secret_value").value = "";
  form.get("slug").value = " ";
  await p.save();
  assert.equal(form.status.textContent, "Slug is required");
  form.get("slug").value = "one";
  form.get("prompt_template").value = "";
  form.get("enabled").checked = false;
  await p.save();
  assert.deepEqual(p.sent, [["/api/webhooks/w1", { prompt_template: "", enabled: false }]]);
  assert.equal(p.slot.form, null, "it closes");
  assert.equal(p.create.hidden, false);
  p.edit("w1");
  p.slot.form.get("secret_value").value = " new ";
  await p.save();
  assert.deepEqual(p.sent[1][1], { secret_value: "new" });
});

test("the other fields of the edit form follow what others save, a field with the caret later", async () => {
  const p = editor();
  await p.load();
  p.edit("w1");
  const form = p.slot.form;
  form.get("slug").value = "mine";
  p.document.activeElement = form.get("prompt_template");
  p.server[0] = { ...p.server[0], slug: "theirs", secret_mode: "hmac_sha256", prompt_template: "theirs", enabled: false };
  p.event({ pod_id: "other" });
  await settled();
  assert.equal(form.get("enabled").checked, true, "another Pod");
  p.event({ pod_id: "p" });
  await settled();
  assert.deepEqual(["slug", "secret_mode", "prompt_template"].map((n) => form.get(n).value), ["mine", "hmac_sha256", "old"]);
  assert.equal(form.get("enabled").checked, false);
  assert.match(p.list.innerHTML, /theirs/);
  p.during = async () => { p.event({ pod_id: "p" }); await settled(); }; // its event before its answer
  p.fail = new Error("the settings were changed meanwhile");
  await p.save();
  assert.deepEqual(p.sent, [["/api/webhooks/w1", { slug: "mine" }]], "what only waits is not sent back");
  assert.match(form.status.textContent, /^Not saved: the settings were changed/);
  assert.equal(form.get("slug").value, "mine");
  p.document.activeElement = null;
  p.event({ pod_id: "p" });
  await settled();
  assert.equal(form.get("prompt_template").value, "theirs");
  p.server.shift();
  p.event({ pod_id: "p" });
  await settled();
  assert.equal(p.slot.form, null);
  assert.match(p.toasts.at(-1)[0], /was deleted/);
});

test("a list that was asked for earlier does not replace a newer one", async () => {
  const p = editor();
  await p.load();
  const answers = [];
  p.api = () => new Promise((resolve) => answers.push(resolve));
  const loads = [p.load(), p.load()];
  answers[1]([{ ...p.server[0], slug: "new" }]);
  answers[0]([{ ...p.server[0], slug: "old" }]);
  await Promise.all(loads);
  assert.match(p.list.innerHTML, />new</);
});

test("who may not change the webhooks of a Pod sees no controls for it", async () => {
  const p = editor();
  await p.load();
  assert.match(p.list.innerHTML, /data-action="edit-webhook".*data-action="delete-webhook"/s);
  assert.equal(p.create.hidden, false);
  p.edit("w1");
  p.mayEdit = false; // no editor any more
  await p.load();
  assert.doesNotMatch(p.list.innerHTML, /edit-webhook|delete-webhook/);
  assert.match(p.list.innerHTML, /copy-webhook/);
  assert.match(p.list.innerHTML, /Only an owner or an editor/);
  assert.equal(p.create.hidden, true);
  assert.equal(p.slot.form, null);
});

test("the form closes for who is no editor any more, after a refusal or a change of another", async () => {
  const gone = Object.assign(new Error("not found"), { status: 404 });
  for (const role of ["viewer", gone]) {
    for (const by of ["refusal", "event"]) {
      const p = editor();
      p.state.pods = [{ id: "p", member_role: "editor" }];
      await p.load();
      p.edit("w1");
      p.role = role;
      if (by === "event") {
        p.event({ pod_id: "p" });
      } else {
        p.fail = role === gone ? gone : Object.assign(new Error("only an owner or an editor"), { status: 403 });
        p.slot.form.get("slug").value = "mine";
        await p.save();
      }
      await settled();
      assert.equal(p.slot.form, null, by);
      assert.equal(p.create.hidden, true);
      assert.doesNotMatch(p.list.innerHTML, /edit-webhook|delete-webhook/);
      assert.equal(p.toasts.length, 1, "nothing else is told");
      assert.match(p.toasts[0][0], /form was closed: you can no longer change/);
    }
  }
  const p = editor(); // who is still one keeps it, also if the role cannot be read
  p.state.pods = [{ id: "p", member_role: "editor" }];
  await p.load();
  p.edit("w1");
  for (const role of ["editor", Object.assign(new Error("x"), { status: 500 })]) {
    p.role = role;
    p.event({ pod_id: "p" });
    await settled();
    assert.ok(p.slot.form);
  }
});

test("a save of a webhook that is gone, in a Pod that is not, tells that", async () => {
  const p = editor();
  p.state.pods = [{ id: "p", member_role: "editor" }];
  await p.load();
  p.edit("w1");
  p.slot.form.get("slug").value = "mine";
  p.fail = Object.assign(new Error("not found"), { status: 404 });
  p.server.shift();
  await p.save();
  await settled();
  assert.equal(p.slot.form, null);
  assert.equal(p.create.hidden, false);
  assert.deepEqual(p.toasts.map(([m]) => m), ["This webhook was deleted"]);
});

test("a mode that there is not is shown as such", () => {
  const p = editor();
  assert.match(p.html("x"), /<option value="x" selected>unknown: x</);
  assert.doesNotMatch(p.html("bearer"), /unknown/);
});

test("the form does not promise a secret that nothing makes", () => {
  assert.doesNotMatch(app, /auto-generated if empty/);
});
