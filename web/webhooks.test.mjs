// What the page does with a new webhook. Run by `go test ./internal/ui`.
import { test } from "node:test";
import assert from "node:assert/strict";
import fs from "node:fs";
import vm from "node:vm";

const app = fs.readFileSync(new URL("./app.js", import.meta.url), "utf8");
const start = app.indexOf("async function createWebhook(");
const code = app.slice(start, app.indexOf("async function installSkill(", start));

// create submits a form with these fields.
async function create(fields) {
  const p = {
    sent: [], toasts: [],
    FormData: class { get(name) { return fields[name] ?? null; } },
    $: () => ({}), loadPodWebhooksPane() {}, webhookURL: (slug) => slug,
    toast: (msg, kind) => p.toasts.push([msg, kind]),
    api: async (url, opts) => { p.sent.push([url, opts.body.secret_value]); return { slug: "s" }; },
  };
  vm.runInNewContext(`${code}\nglobalThis.create = () => createWebhook({ dataset: { podId: "p" } });`, p);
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
});

test("the form does not promise a secret that nothing makes", () => {
  assert.doesNotMatch(app, /auto-generated if empty/);
});
