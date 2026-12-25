// What the page says after the image settings are saved. Run by `go test ./internal/ui`.
import { test } from "node:test";
import assert from "node:assert/strict";
import fs from "node:fs";
import vm from "node:vm";
import * as settingsForm from "./settings-form.js";

const app = fs.readFileSync(new URL("./app.js", import.meta.url), "utf8");
const section = (from, to) => app.slice(app.indexOf(from), app.indexOf(to, app.indexOf(from)));

const NOTICE = "no API key is stored for this image server";

// fakeForm has these fields, of which the user typed those in typed since it was opened.
function fakeForm(fields, typed) {
  const els = Object.entries(fields).map(([name, value]) => ({ name, value, type: "text", tagName: "INPUT", defaultValue: "", dispatchEvent() {} }));
  const form = { dataset: {}, els, isConnected: true, querySelectorAll: () => els, querySelector: (sel) => els.find((el) => [`[name="${el.name}"]`, `[name$="${el.name.replace("image_", "")}"]`].includes(sel)) || null };
  settingsForm.noteShown(form);
  for (const [name, value] of Object.entries(typed)) form.querySelector(`[name="${name}"]`).value = value;
  return form;
}
const byName = (form, name) => form.querySelector(`[name="${name}"]`);

// page saves or clears the settings in form; the server answers with answer, and stores what
// stored has.
function page(form, answer, stored = {}) {
  const p = {
    ...settingsForm, showStaleSave: (_form, text) => { p.said = text; }, said: "", btn: { disabled: false },
    document: { createElement: () => ({ set innerHTML(_html) { this.content = fakeForm(stored, {}); } }) }, accountImageSettingsFormHTML: () => "", refreshAccountImageModels() {},
    sent: [], toasts: [], closed: 0,
    FormData: class { get(name) { return byName(form, name).value; } },
    $: () => form, findFormSubmitButton: () => p.btn, resolveModalElement: () => null, isActiveModalElement: () => false,
    updateMe() {}, renderHeader() {}, closeModal() { p.closed++; }, toast: (msg, kind) => p.toasts.push([msg, kind]),
    api: async (_url, opts) => {
      if (!opts) {
        if (p.offline) throw new Error("offline");
        return {};
      }
      p.sent.push(JSON.parse(JSON.stringify(opts.body)));
      if (answer instanceof Error) throw answer;
      return answer;
    },
  };
  vm.runInNewContext(`${section("function toastImageSettings(", "// Zero-dependency QR code encoder").replace(/\/\/ -+\s*$/, "")}
globalThis.save = () => saveAccountImageSettings($()); globalThis.clear = () => clearAccountImageKey();`, p);
  return p;
}

const FIELDS = { image_base_url: "http://images.example/v1", image_model: "m", image_api_key: "" };

test("a save sends what was changed, and shows the notice of the server", async () => {
  const p = page(fakeForm(FIELDS, { image_model: "n" }), { key_notice: NOTICE });
  await p.save();
  assert.deepEqual(p.sent, [{ image_model: "n" }]);
  assert.deepEqual(p.toasts, [[`Account image generation settings saved, but ${NOTICE}`, "warn"]]);
  assert.equal(p.closed, 1);
});

test("clearing the key shows it too", async () => {
  const p = page(fakeForm(FIELDS, {}), { key_notice: NOTICE });
  await p.clear();
  assert.deepEqual(p.sent, [{ clear_api_key: true }]);
  assert.deepEqual(p.toasts, [[`Saved image API key cleared, but ${NOTICE}`, "warn"]]);
});

test("a new key goes with the address that is shown, a new address with the model", async () => {
  const key = page(fakeForm(FIELDS, { image_api_key: "k" }), {});
  await key.save();
  assert.deepEqual(key.sent, [{ image_base_url: FIELDS.image_base_url, image_api_key: "k" }]);
  assert.deepEqual(key.toasts, [["Account image generation settings saved", "ok"]]);
  const url = page(fakeForm(FIELDS, { image_base_url: "http://b.example" }), {});
  await url.save();
  await url.clear();
  assert.deepEqual(url.sent, [{ image_base_url: "http://b.example", image_model: "m" }, { image_base_url: "http://b.example", image_model: "m", clear_api_key: true }]);
});

// What the server answers with 409 when someone else saved in between.
const MEANWHILE = "the settings were changed meanwhile; load them again and retry";
const conflict = () => Object.assign(new Error(MEANWHILE), { status: 409 });

test("the server's words for a save that came between are what this page shows", () => {
  const go = fs.readFileSync(new URL("../internal/server/bot_change.go", import.meta.url), "utf8");
  assert.ok(go.includes(`errChangedMeanwhile = errors.New("${MEANWHILE}")`));
});

const THEIRS = { image_base_url: "http://theirs.example/v1", image_model: "theirs", image_api_key: "" };

test("a save or a cleared key refused with 409 shows the stored values and says so in the form", async () => {
  for (const what of ["save", "clear"]) {
    const form = fakeForm(FIELDS, { image_api_key: "k" });
    const p = page(form, conflict(), THEIRS);
    await p[what]();
    assert.match(p.said, /changed meanwhile.*nothing was saved.*The address is now http:\/\/theirs\.example\/v1.*save again/);
    assert.deepEqual(form.els.map((el) => el.value), [THEIRS.image_base_url, THEIRS.image_model, "k"], "what was typed stays");
    assert.equal(p.closed, 0);
    assert.deepEqual(p.toasts, []);
    assert.equal(p.btn.disabled, false);
  }
});

test("a save cannot be sent again unless the stored values came", async () => {
  const p = page(fakeForm(FIELDS, { image_api_key: "k" }), conflict(), THEIRS);
  p.offline = true;
  await p.save();
  assert.match(p.said, /could not be loaded \(offline\)/);
  assert.equal(p.btn.disabled, true);
  assert.equal(p.closed, 0);
});

test("so does an endpoint", async () => {
  const fields = { name: "e", base_url: "http://llm.example/v1", api_key: "" };
  const form = fakeForm(fields, { api_key: "k" });
  form.dataset.endpointId = "e1";
  const gone = { yes: false };
  const p = {
    ...settingsForm, showStaleSave: (_form, text) => { p.said = text; }, sent: [], opened: 0, btn: { disabled: false },
    FormData: class { get(name) { return (byName(form, name) || {}).value ?? null; } }, document: { createElement: () => ({ set innerHTML(_html) { this.content = fakeForm({ ...fields, base_url: "http://theirs.example" }, {}); } }) },
    findFormSubmitButton: () => p.btn, parseHeadersText: () => ({}), toast: assert.fail, accountLLMCache: {}, openLLMEndpointFormModal: () => "", openAccountLLMModal: async () => { p.opened++; },
    api: async (_url, opts) => {
      if (!opts) return { endpoints: gone.yes ? [] : [{ id: "e1" }] };
      p.sent.push(JSON.parse(JSON.stringify(opts.body)));
      throw conflict();
    },
  };
  vm.runInNewContext(`${/^async function saveAccountLLMEndpoint\([\s\S]*?^}/m.exec(app)[0]}\n${/^async function staleSave\([\s\S]*?^}/m.exec(app)[0]}\nglobalThis.save = saveAccountLLMEndpoint;`, p);
  await p.save(form);
  assert.equal(p.sent[0].api_key, "k");
  assert.equal(p.sent[0].base_url, fields.base_url, "the key is for the address that was shown");
  assert.equal("name" in p.sent[0], false);
  assert.match(p.said, /The address is now http:\/\/theirs\.example/);
  assert.equal(byName(form, "base_url").value, "http://theirs.example");
  assert.equal(byName(form, "api_key").value, "k");
  assert.equal(p.btn.disabled, false);
  gone.yes = true;
  await p.save(form);
  assert.match(p.said, /the endpoint was deleted/);
  assert.equal(p.btn.disabled, true);
  assert.equal(p.opened, 0);
});

test("a refused save shows the error and leaves the form open", async () => {
  const p = page(fakeForm(FIELDS, { image_model: "n" }), new Error("another server requires a key"));
  await p.save();
  assert.deepEqual(p.toasts, [["another server requires a key", "error"]]);
  assert.equal(p.closed, 0);
});
