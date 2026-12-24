// node --test web/podlimits.test.mjs — hints of the Pod limit fields (web/podlimits.js).
import { test } from "node:test";
import assert from "node:assert/strict";
import { limitHint, quotaCapText } from "./podlimits.js";

test("a cap by the quota is shown beside the field of that limit", () => {
  const pod = { member_role: "owner", cpu_limit: 0, memory_limit_mb: 512, vm_status: { state: "active", quota_cpu_cap: 1.5 } };
  assert.equal(limitHint("0 or blank = no limit", pod, "cpu"), "0 or blank = no limit. No limit set: capped at 1.5 CPUs by your quota while running.");
  assert.equal(limitHint("0 or blank = no limit", pod, "memory"), "0 or blank = no limit");
  pod.vm_status = { state: "idle_grace", quota_memory_cap_mb: 768, quota_cpu_cap: 1 };
  assert.equal(quotaCapText(pod, "memory"), "No limit set: capped at 768 MB by your quota while running");
  assert.equal(quotaCapText(pod, "cpu"), "No limit set: capped at 1 CPU by your quota while running");
});

test("a Pod someone else owns is capped by their quota", () => {
  const pod = { member_role: "admin", vm_status: { quota_cpu_cap: 2 } };
  assert.equal(quotaCapText(pod, "cpu"), "No limit set: capped at 2 CPUs by its owner's quota while running");
});

test("the live status counts, not the caps the Pod was listed with", () => {
  const pod = { quota_cpu_cap: 2, quota_memory_cap_mb: 512 };
  assert.match(quotaCapText(pod, "cpu"), /2 CPUs/);
  assert.match(quotaCapText(pod, "memory"), /512 MB/);
  pod.vm_status = { state: "reaped" };
  assert.equal(quotaCapText(pod, "cpu"), "");
  assert.equal(quotaCapText(pod, "memory"), "");
});

test("no cap, a new Pod", () => {
  for (const pod of [undefined, null, {}, { vm_status: null }, { vm_status: { quota_cpu_cap: 0 } }]) {
    assert.equal(limitHint("rule", pod, "cpu"), "rule");
  }
});
