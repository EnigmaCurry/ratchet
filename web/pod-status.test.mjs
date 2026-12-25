// What the page shows of a Pod whose sandbox does not answer. Run by `go test ./internal/ui`.
import { test } from "node:test";
import assert from "node:assert/strict";
import fs from "node:fs";
import vm from "node:vm";
import { quotaCapText } from "./podlimits.js";

const app = fs.readFileSync(new URL("./app.js", import.meta.url), "utf8");
const slice = (from, to) => app.slice(app.indexOf(from), app.indexOf(to, app.indexOf(from)));
const code = [
  slice("function isPodLocked(pod)", "// Fully scrub"),
  slice("function vmPill(vm, pod)", "const SPEAKER_ON_SVG"),
  slice("function renderPodTopGauges(vm)", "function openPodTopModal("),
  slice("// takeVMStatus makes", "function handleCheckpointCreated("),
  slice("function isPodPreviewPodSleeping(", "function parsePodPreviewZoom("),
].join("\n");

function page(pods = []) {
  const p = { state: { pods }, timers: [], told: [], list: [], setTimeout: (f) => p.timers.push(f), api: async () => p.list, esc: String, escAttr: String, fmtRelativeUntil: String, fmtCPU: String, fmtBytes: String };
  for (const name of ["RUNNING", "IDLE", "LOCKED", "UNLOCKED"]) p[`POD_${name}_EMOJI`] = name;
  p.handlePodVMStatus = (ev) => {
    p.told.push(ev);
    p.takeVMStatus(p.state.pods.find((x) => x.id === ev.pod_id), ev.payload);
  };
  vm.runInNewContext(code, p);
  return p;
}
const UNKNOWN = { state: "unknown", error: "the sandbox did not answer in time" };

test("without an answer of the sandbox, a Pod stays as it was last known", () => {
  const pod = { id: "p", vm_status: { state: "active", tmux_active: true, cpu_percent: 5 } };
  const p = page([pod]);
  p.takeVMStatus(pod, UNKNOWN);
  assert.equal(pod.vm_status.state, "active");
  assert.match(p.vmPill(pod.vm_status, pod), /RUNNING/);
  assert.match(p.vmPill(pod.vm_status, pod), /last known/);
  assert.match(p.podTerminalButton(pod), /terminal: running/);
  p.takeVMStatus(pod, UNKNOWN);
  assert.equal(pod.vm_status.tmux_active, true, "the second time too");
  assert.equal(p.timers.length, 1);
  p.takeVMStatus(pod, { state: "active" });
  assert.doesNotMatch(p.vmPill(pod.vm_status, pod), /last known/);
});

test("the lock is not from the sandbox, and counts", () => {
  const pod = { id: "p", encrypted: true, vm_status: { state: "active", encrypted: true, unlocked_until: "1" } };
  const p = page([pod]);
  p.takeVMStatus(pod, { ...UNKNOWN, encrypted: true, unlocked_until: "2" });
  assert.equal(pod.vm_status.unlocked_until, "2");
  p.takeVMStatus(pod, { state: "locked", encrypted: true, locked: true });
  assert.equal(p.isPodLocked(pod), true);
  p.takeVMStatus(pod, { ...UNKNOWN, encrypted: true, locked: false });
  assert.equal(p.isPodLocked(pod), false);
  assert.equal(pod.vm_status.state, "unknown", "it is not running because it was locked");
});

test("a Pod of which nothing is known is not shown as stopped", () => {
  const pod = { id: "p" };
  const p = page([pod]);
  p.takeVMStatus(pod, UNKNOWN);
  assert.match(p.vmPill(pod.vm_status, pod), /does not answer/);
  assert.match(p.podTerminalButton(pod), /not known whether it runs/);
  assert.equal(p.vmPill({ state: "reaped" }, pod), "");
});

test("everything that shows a kept state says that it is old", () => {
  const p = page();
  for (const [vm_status, icon] of [[{ state: "active", tmux_active: true }, /RUNNING/], [{ state: "idle_grace" }, /IDLE/], [{ state: "reaped" }, /Stopped when last known: the sandbox does not answer/]]) {
    const pod = { id: "p", vm_status };
    const shown = () => [p.vmPill(pod.vm_status, pod), p.podTerminalButton(pod), p.renderPodTopGauges(pod.vm_status)];
    for (const html of shown()) assert.doesNotMatch(html, /last known/);
    p.takeVMStatus(pod, UNKNOWN);
    for (const html of shown()) assert.match(html, /last known/);
    assert.match(shown()[0], icon);
    assert.match(shown()[1], vm_status.tmux_active ? /aria-label="Open Pod terminal \(running, last known\)"/ : /not running \(last known: the sandbox does not answer\)/);
    assert.match(p.terminalDot(pod.vm_status), /stale.*last known/);
    p.takeVMStatus(pod, vm_status);
    for (const html of shown()) assert.doesNotMatch(html, /last known/);
  }
  assert.match(quotaCapText({ vm_status: { quota_cpu_cap: 2, stale: true } }, "cpu"), /last known/);
  assert.doesNotMatch(quotaCapText({ vm_status: { quota_cpu_cap: 2 } }, "cpu"), /last known/);
});

test("a preview says asleep only of a Pod that is known to be", () => {
  const pod = { id: "p", vm_status: { state: "reaped" } };
  const p = page([pod]);
  assert.equal(p.isPodPreviewPodSleeping(pod), true);
  p.takeVMStatus(pod, UNKNOWN);
  assert.equal(p.isPodPreviewPodSleeping(pod), false);
  assert.equal(p.isPodPreviewPodSleeping({ vm_status: UNKNOWN }), false);
});

test("the page asks again until the sandbox answers", async () => {
  const pods = ["a", "b"].map((id) => ({ id, vm_status: { state: "active" } }));
  const p = page(pods);
  for (const pod of pods) p.takeVMStatus(pod, UNKNOWN);
  p.list = [{ id: "a", vm_status: { state: "reaped" } }, { id: "b", vm_status: UNKNOWN }, { id: "new", vm_status: { state: "active" } }];
  await p.timers[0]();
  assert.deepEqual(p.told.map((ev) => ev.pod_id), ["a"]);
  assert.equal(p.timers.length, 2);
  p.takeVMStatus(pods[1], { state: "idle_grace" }); // an event
  p.list = [{ id: "b", vm_status: { state: "active" } }];
  await p.timers[1]();
  assert.equal(pods[1].vm_status.state, "idle_grace");
  assert.equal(p.timers.length, 2, "nothing left to ask");
});
