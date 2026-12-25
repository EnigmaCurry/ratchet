// What the page says after the image settings are saved. Run by `go test ./internal/ui`.
import { test } from "node:test";
import assert from "node:assert/strict";
import fs from "node:fs";
import vm from "node:vm";

const app = fs.readFileSync(new URL("./app.js", import.meta.url), "utf8");
const section = (from, to) => app.slice(app.indexOf(from), app.indexOf(to, app.indexOf(from)));

const NOTICE = "no API key is stored for this image server";

// page saves or clears the settings in a form with these fields; the server answers with answer.
function page(fields, answer) {
  const p = {
    sent: [], toasts: [], closed: 0,
    FormData: class { get(name) { return fields[name] ?? null; } },
    $: () => ({}), findFormSubmitButton: () => null, resolveModalElement: () => null, isActiveModalElement: () => false,
    updateMe() {}, renderHeader() {}, closeModal() { p.closed++; }, toast: (msg, kind) => p.toasts.push([msg, kind]),
    api: async (_url, opts) => {
      if (!opts) return {};
      p.sent.push(JSON.parse(JSON.stringify(opts.body)));
      if (answer instanceof Error) throw answer;
      return answer;
    },
  };
  vm.runInNewContext(`${section("function toastImageSettings(", "// Zero-dependency QR code encoder").replace(/\/\/ -+\s*$/, "")}
globalThis.save = () => saveAccountImageSettings({}); globalThis.clear = () => clearAccountImageKey();`, p);
  return p;
}

const FIELDS = { image_base_url: "http://images.example/v1", image_model: "m", image_api_key: "" };

test("a save without a key shows the notice of the server", async () => {
  const p = page(FIELDS, { key_notice: NOTICE });
  await p.save();
  assert.deepEqual(p.sent, [{ image_base_url: "http://images.example/v1", image_model: "m" }]);
  assert.deepEqual(p.toasts, [[`Account image generation settings saved, but ${NOTICE}`, "warn"]]);
  assert.equal(p.closed, 1);
});

test("so does clearing the key", async () => {
  const p = page(FIELDS, { key_notice: NOTICE });
  await p.clear();
  assert.equal(p.sent[0].clear_api_key, true);
  assert.deepEqual(p.toasts, [[`Saved image API key cleared, but ${NOTICE}`, "warn"]]);
});

test("without a notice both say only that it is done", async () => {
  const p = page({ ...FIELDS, image_api_key: "k" }, {});
  await p.save();
  await p.clear();
  assert.equal(p.sent[0].image_api_key, "k");
  assert.deepEqual(p.toasts, [["Account image generation settings saved", "ok"], ["Saved image API key cleared", "ok"]]);
});

test("a refused save shows the error and leaves the form open", async () => {
  const p = page(FIELDS, new Error("another server requires a key"));
  await p.save();
  assert.deepEqual(p.toasts, [["another server requires a key", "error"]]);
  assert.equal(p.closed, 0);
});
