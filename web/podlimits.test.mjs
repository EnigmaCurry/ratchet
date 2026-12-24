// node --test web/podlimits.test.mjs — hints of the Pod limit fields (web/podlimits.js).
import { test } from "node:test";
import assert from "node:assert/strict";
import { limitHint, limitRule, quotaCapText } from "./podlimits.js";

test("a cap by the quota is shown beside the field of that limit", () => {
  const me = { max_total_cpus: 2, max_total_memory_mb: 1024 };
  const pod = { member_role: "owner", cpu_limit: 0, memory_limit_mb: 512, vm_status: { state: "active", quota_cpu_cap: 1.5 } };
  assert.equal(limitHint(pod, me, "cpu"), "0 or blank = what your quota leaves (e.g. 0.5, 2, 4). No limit set: capped at 1.5 CPUs by your quota while running.");
  assert.equal(limitHint(pod, me, "memory"), "0 or blank = what your quota leaves (e.g. 2048 = 2 GiB, 4096 = 4 GiB)");
  pod.vm_status = { state: "idle_grace", quota_memory_cap_mb: 768, quota_cpu_cap: 1 };
  assert.equal(quotaCapText(pod, "memory"), "No limit set: capped at 768 MB by your quota while running");
  assert.equal(quotaCapText(pod, "cpu"), "No limit set: capped at 1 CPU by your quota while running");
});

test("a Pod someone else owns is capped by their quota", () => {
  const pod = { member_role: "editor", vm_status: { quota_cpu_cap: 2 } };
  assert.equal(quotaCapText(pod, "cpu"), "No limit set: capped at 2 CPUs by its owner's quota while running");
  // The user's own quota says nothing of it.
  assert.equal(limitRule(pod, { max_total_cpus: 1 }, "cpu"), "0 or blank = unlimited, or what its owner's quota leaves, if less (e.g. 0.5, 2, 4)");
});

test("the rule names the operator's maximum and the quota, if there are any", () => {
  const max = { max_pod_cpus: 4, max_pod_memory_mb: 2048 };
  const quota = { max_total_cpus: 2, max_total_memory_mb: 1024 };
  for (const [me, cpu, memory] of [
    [null, "0 or blank = unlimited (e.g. 0.5, 2, 4)", "0 or blank = unlimited (e.g. 2048 = 2 GiB, 4096 = 4 GiB)"],
    [max, "0 or blank = max 4 cores (e.g. 0.5, 2)", "0 or blank = max 2048 MB (e.g. 2048 = 2 GiB)"],
    [{ ...max, ...quota }, "0 or blank = what your quota leaves, at most 4 cores (e.g. 0.5, 2)", "0 or blank = what your quota leaves, at most 2048 MB (e.g. 2048 = 2 GiB)"],
    [{ ...max, max_total_cpus: 2 }, "0 or blank = what your quota leaves, at most 4 cores (e.g. 0.5, 2)", "0 or blank = max 2048 MB (e.g. 2048 = 2 GiB)"],
  ]) {
    assert.equal(limitRule({}, me, "cpu"), cpu);
    assert.equal(limitRule({ member_role: "owner" }, me, "memory"), memory);
  }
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
    assert.equal(limitHint(pod, null, "cpu"), limitRule(pod, null, "cpu"));
  }
});
