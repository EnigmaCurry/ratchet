// What saving the settings of a Pod sends. Run by `go test ./internal/ui`.
import { test } from "node:test";
import assert from "node:assert/strict";
import fs from "node:fs";
import vm from "node:vm";
import { bashApprovalPolicyToSave } from "./bash-approval.js";
import { sandboxImageRequestValue } from "./sandboximage.js";

const app = fs.readFileSync(new URL("./app.js", import.meta.url), "utf8");
const section = (from, to) => app.slice(app.indexOf(from), app.indexOf(to, app.indexOf(from)));

const POD = {
  id: "p1", slug: "look", display_name: "Look", cpu_limit: 2, memory_limit_mb: 512, idle_reap_seconds: 120, sandbox_image: "img:1", privileged: false,
  allow_privileged_messages: false, allowed_privileged_pods: ["a"], ssh_enabled: false, speech_enabled: false, env: { A: "1" }, disabled_skills: [],
  egress_policy: { mode: "standard" }, bash_approval_policy: { mode: "rules", timeout_hours: 24, rules: [{ action: "ask", pattern: "a" }] },
};

// dialog is the settings form of a Pod as openPodModal fills it, and a page to save it from.
function dialog(pod = POD) {
  const text = (value) => ({ type: "text", value, defaultValue: value });
  const box = (checked) => ({ type: "checkbox", checked, defaultChecked: checked });
  const fields = {
    display_name: text(pod.display_name), cpu_limit: text(pod.cpu_limit ? String(pod.cpu_limit) : ""), memory_limit_mb: text(pod.memory_limit_mb ? String(pod.memory_limit_mb) : ""),
    idle_reap_seconds: text(String(pod.idle_reap_seconds)), sandbox_image: text(pod.sandbox_image), env: text("A=1"), auto_lock_hours: text("12"),
    allowed_privileged_pods: text(pod.allowed_privileged_pods.join(", ")), privileged: box(pod.privileged), allow_privileged: box(pod.allow_privileged_messages),
    ssh_enabled: box(pod.ssh_enabled), speech_enabled: box(pod.speech_enabled),
  };
  const policies = { "#pod-firewall-mode-select": { value: pod.egress_policy.mode }, "#pod-ba-mode-select": { dataset: {}, value: pod.bash_approval_policy } };
  const form = {
    dataset: { podId: pod.id }, fields,
    querySelector: (sel) => fields[(/^\[name="(.+)"\]$/.exec(sel) || [])[1]] || policies[sel] || null,
    _podOpened: { egress_policy: pod.egress_policy, bash_approval_policy: pod.bash_approval_policy },
  };
  const page = {
    sent: [], fail: null, form, policies, state: { pods: [structuredClone(pod)] },
    FormData: class { get(name) { return fields[name] ? fields[name].value ?? null : null; } },
    $: () => null, isAdmin: () => true, isPodLocked: () => false, isPodOwner: () => true, sandboxImageRequestValue, bashApprovalPolicyToSave,
    kvToObj: (v) => Object.fromEntries(v.split("\n").filter(Boolean).map((l) => l.split("="))),
    collectPodFirewallDraftFromDOM: () => ({ mode: policies["#pod-firewall-mode-select"].value }), validatePodFirewallDraft: (policy) => ({ ok: true, policy }),
    canonicalizePodEgressPolicyForDiff: (p) => p,
    collectPodBashApprovalDraftFromDOM: () => policies["#pod-ba-mode-select"].value, validateBashApprovalPolicyDraft: (policy) => ({ ok: true, policy }),
    newPodRestore: {}, podSlugProblem: () => "", toast() {}, closeModal() {}, refreshPods: async () => {}, switchTab() {},
    api: async (_url, { body }) => {
      page.sent.push(JSON.parse(JSON.stringify(body)));
      if (page.fail) throw page.fail;
      return {};
    },
  };
  vm.runInNewContext(`${section("function collectPod(form)", "function collectBot(form)")}\n${section("async function savePod(form)", "// Builds the full PUT/POST body")}\nglobalThis.save = () => savePod(form);`, page);
  // The settings that were sent, but for those the server must always be told.
  page.saved = async () => {
    await page.save();
    const { display_name, privileged, allow_privileged_messages, allowed_privileged_pods, disabled_skills, ...rest } = page.sent.at(-1);
    return rest;
  };
  return page;
}

test("a new name alone sends no limits and nothing else that was not changed", async () => {
  const d = dialog();
  d.form.fields.display_name.value = "New";
  assert.deepEqual(await d.saved(), {});
  assert.equal(d.sent[0].display_name, "New");
});

test("a changed limit is sent alone, and an empty one as no limit", async () => {
  const cpu = dialog();
  cpu.form.fields.cpu_limit.value = "3";
  assert.deepEqual(await cpu.saved(), { cpu_limit: 3 });
  const none = dialog();
  none.form.fields.cpu_limit.value = "";
  assert.deepEqual(await none.saved(), { cpu_limit: 0 });
  const mem = dialog();
  mem.form.fields.memory_limit_mb.value = "";
  assert.deepEqual(await mem.saved(), { memory_limit_mb: 0 });
});

test("each other setting is sent when it was changed", async () => {
  for (const [name, value, want] of [
    ["idle_reap_seconds", "60", { idle_reap_seconds: 60 }],
    ["sandbox_image", "", { sandbox_image: "default" }],
    ["env", "", { env: {} }],
    ["auto_lock_hours", "1", { auto_lock_seconds: 3600 }],
    ["ssh_enabled", true, { ssh_enabled: true }],
    ["speech_enabled", true, { speech_enabled: true }],
  ]) {
    const d = dialog();
    d.form.fields[name][typeof value === "boolean" ? "checked" : "value"] = value;
    assert.deepEqual(await d.saved(), want, name);
  }
});

test("what another window saved since the dialog was opened stays", async () => {
  const d = dialog();
  const newer = { display_name: "Other", privileged: true, allow_privileged_messages: true, allowed_privileged_pods: ["b"] };
  Object.assign(d.state.pods[0], newer, { egress_policy: { mode: "strict" }, bash_approval_policy: { mode: "all", timeout_hours: 1, rules: [] } });
  d.form.fields.cpu_limit.value = "3";
  await d.save();
  assert.deepEqual(d.sent[0], { ...newer, cpu_limit: 3, disabled_skills: [] });
  // A change here counts.
  const mine = dialog();
  Object.assign(mine.state.pods[0], newer);
  mine.form.fields.display_name.value = "Mine";
  mine.policies["#pod-firewall-mode-select"].value = "offline";
  await mine.save();
  assert.deepEqual(mine.sent[0], { ...newer, display_name: "Mine", egress_policy: { mode: "offline" }, disabled_skills: [] });
});

test("a setting whose save failed is sent again, also when it is as it was", async () => {
  const d = dialog();
  d.fail = new Error("stored, but not applied");
  d.form.fields.cpu_limit.value = "3";
  d.policies["#pod-ba-mode-select"].value = { mode: "off", timeout_hours: 24, rules: [] };
  await d.save();
  d.fail = null;
  d.form.fields.cpu_limit.value = "2";
  d.policies["#pod-ba-mode-select"].value = POD.bash_approval_policy;
  assert.deepEqual(await d.saved(), { cpu_limit: 2, bash_approval_policy: POD.bash_approval_policy });
});

test("a firewall policy that was not applied is sent again, and the Pods are read again", async () => {
  const d = dialog();
  let read = 0;
  d.refreshPods = async () => { read++; };
  d.closeModal = () => assert.fail("the dialog closed");
  d.fail = new Error("the other settings were saved, but the firewall policy was not applied: no engine");
  d.policies["#pod-firewall-mode-select"].value = "offline";
  await d.save();
  assert.equal(read, 1);
  d.fail = null;
  d.closeModal = () => {};
  d.policies["#pod-firewall-mode-select"].value = POD.egress_policy.mode;
  assert.deepEqual(await d.saved(), { egress_policy: POD.egress_policy });
});

test("a new Pod gets every setting of the form", async () => {
  const d = dialog();
  d.form.dataset.podId = "";
  await d.save();
  assert.equal(d.sent[0].cpu_limit, 2);
  assert.equal(d.sent[0].memory_limit_mb, 512);
  assert.deepEqual(d.sent[0].env, { A: "1" });
});

test("openPodModal notes the policies that it shows", () => {
  assert.match(section("function openPodModal(", "function wirePodExtraPackagesControls("), /form\._podOpened = \{ egress_policy: p\.egress_policy, bash_approval_policy: p\.bash_approval_policy \};/);
});
