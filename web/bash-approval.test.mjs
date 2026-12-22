import test from "node:test";
import assert from "node:assert/strict";
import {
  STARTER_BASH_APPROVAL_RULES,
  normalizeBashApprovalPolicy,
  validateBashApprovalPolicyDraft,
  reorderRule,
  computeBashApprovalState,
  formatApprovalExpiry,
  formatWakeSourceBadge,
  renderBashApprovalCardHTML,
  renderPodBashApprovalSectionHTML,
} from "./bash-approval.js";

test("normalizeBashApprovalPolicy preserves explicit timeout_hours=0 and defaults nil to 24", () => {
  const def = normalizeBashApprovalPolicy(null);
  assert.equal(def.mode, "off");
  assert.equal(def.timeout_hours, 24);
  assert.deepEqual(def.rules, []);

  const never = normalizeBashApprovalPolicy({ mode: "RULES", timeout_hours: 0, rules: [{ action: "ASK", pattern: "rm *" }] });
  assert.equal(never.mode, "rules");
  assert.equal(never.timeout_hours, 0);
  assert.deepEqual(never.rules, [{ action: "ask", pattern: "rm *" }]);
});

test("validateBashApprovalPolicyDraft catches invalid timeout, mode, and patterns", () => {
  assert.equal(validateBashApprovalPolicyDraft({ mode: "bogus" }).ok, false);
  assert.equal(validateBashApprovalPolicyDraft({ mode: "rules", timeout_hours: "-1" }).ok, false);
  assert.equal(validateBashApprovalPolicyDraft({ mode: "rules", rules: [{ action: "ask", pattern: "rm\n-rf" }] }).ok, false);
  const ok = validateBashApprovalPolicyDraft({
    mode: "rules",
    timeout_hours: "0",
    rules: [{ action: "allow", pattern: "git status", comment: "safe" }],
  });
  assert.equal(ok.ok, true);
  assert.equal(ok.policy.timeout_hours, 0);
  assert.equal(ok.policy.rules.length, 1);
});

test("reorderRule moves items cleanly within bounds", () => {
  const rules = [{ pattern: "a" }, { pattern: "b" }, { pattern: "c" }];
  assert.deepEqual(reorderRule(rules, 1, -1).map((r) => r.pattern), ["b", "a", "c"]);
  assert.deepEqual(reorderRule(rules, 1, 1).map((r) => r.pattern), ["a", "c", "b"]);
  assert.deepEqual(reorderRule(rules, 0, -1).map((r) => r.pattern), ["a", "b", "c"]);
});

test("computeBashApprovalState stays active across user_message and clears on decision or expiry", () => {
  const now = Date.parse("2026-12-22T12:00:00Z");
  const prompt = {
    id: "apr-1",
    command: "rm -rf /workspace/a",
    cwd: "/workspace",
    expires_at: "2026-12-23T12:00:00Z",
  };
  const thread = {
    loaded: false,
    messages: [
      { seq: 1, event_type: "bash_approval_prompt", content: JSON.stringify(prompt) },
      { seq: 2, event_type: "user_message", role: "user", content: "still there?" },
    ],
  };
  let st = computeBashApprovalState(thread, now);
  assert.equal(st.activeIds.has("apr-1"), true, "user_message must NOT clear active approval");

  // Past expiry clears activeIds.
  st = computeBashApprovalState(thread, Date.parse("2026-12-23T12:00:01Z"));
  assert.equal(st.activeIds.has("apr-1"), false, "expired approval must not be active");

  // Explicit decision clears activeIds and populates decisionsById.
  thread.messages.push({
    seq: 3,
    event_type: "bash_approval_decision",
    content: JSON.stringify({ approval_id: "apr-1", verdict: "denied", who: "alice", reason: "nope" }),
  });
  st = computeBashApprovalState(thread, now);
  assert.equal(st.activeIds.has("apr-1"), false);
  assert.equal(st.decisionsById.get("apr-1").verdict, "denied");
});

test("renderBashApprovalCardHTML hides always-allow for opaque or mode=all and enforces owner-only controls", () => {
  const basePrompt = {
    id: "apr-2",
    tool: "bash",
    command: "rm -rf /workspace/build",
    cwd: "/workspace/app",
    background: true,
    mode: "rules",
    can_always_allow: true,
    suggested_allow_pattern: "rm -rf *",
    wake_source: { event_type: "bot_message", sender: "coder", hop: 2, max_hops: 12, human_started: false },
    expires_at: "2026-12-23T12:00:00Z",
  };
  const now = Date.parse("2026-12-22T12:00:00Z");

  // Owner sees Approve, Deny, and editable Always Allow pattern.
  const ownerHTML = renderBashApprovalCardHTML(basePrompt, { botId: "b1", active: true, isOwner: true, nowMs: now });
  assert.match(ownerHTML, /bash-approval-approve/);
  assert.match(ownerHTML, /bash-approval-deny/);
  assert.match(ownerHTML, /bash-approval-always-allow/);
  assert.match(ownerHTML, /bot \(coder, hop 2\/12\)/);
  assert.match(ownerHTML, /background/);

  // Non-owner sees read-only notice, zero action buttons.
  const viewerHTML = renderBashApprovalCardHTML(basePrompt, { botId: "b1", active: true, isOwner: false, nowMs: now });
  assert.doesNotMatch(viewerHTML, /bash-approval-approve/);
  assert.match(viewerHTML, /Only the Pod owner/);

  // Opaque command hides always-allow.
  const opaqueHTML = renderBashApprovalCardHTML(
    { ...basePrompt, opaque: true, opaque_reason: "eval builtin", can_always_allow: false },
    { botId: "b1", active: true, isOwner: true, nowMs: now }
  );
  assert.doesNotMatch(opaqueHTML, /bash-approval-always-allow/);
  assert.match(opaqueHTML, /opaque shell constructs/i);

  // Destructive preset match enforces exact-match-only readonly pattern input.
  const exactOnlyHTML = renderBashApprovalCardHTML(
    { ...basePrompt, suggested_allow_pattern: "rm -rf /workspace/build", allow_pattern_exact_only: true },
    { botId: "b1", active: true, isOwner: true, nowMs: now }
  );
  assert.match(exactOnlyHTML, /readonly/);
  assert.match(exactOnlyHTML, /exact-match pattern only/i);
  assert.ok(STARTER_BASH_APPROVAL_RULES.some((r) => r.pattern === "rm -*r*"));
  assert.ok(STARTER_BASH_APPROVAL_RULES.some((r) => r.pattern === "find * -delete*"));
});

test("renderPodBashApprovalSectionHTML redacts locked Pod and exposes starter preset + tester", () => {
  const lockedHTML = renderPodBashApprovalSectionHTML({ id: "p1" }, { isOwner: true, locked: true });
  assert.match(lockedHTML, /Encrypted Pod is locked/);
  assert.doesNotMatch(lockedHTML, /pod-ba-mode-select/);

  const openHTML = renderPodBashApprovalSectionHTML(
    { id: "p1", bash_approval_policy: { mode: "rules", timeout_hours: 12, rules: STARTER_BASH_APPROVAL_RULES } },
    { isOwner: true, locked: false }
  );
  assert.match(openHTML, /pod-ba-load-preset/);
  assert.match(openHTML, /pod-ba-test/);
  assert.match(openHTML, /Guardrail only, not a security sandbox/);
  assert.equal(formatApprovalExpiry("", 0), "Never expires");
  assert.equal(formatWakeSourceBadge({ human_started: true, sender: "alice", origin: "matrix" }), "user (alice via Matrix)");
});
