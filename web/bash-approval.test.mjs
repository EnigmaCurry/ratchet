import test from "node:test";
import assert from "node:assert/strict";
import fs from "node:fs";
import path from "node:path";
import vm from "node:vm";
import { fileURLToPath } from "node:url";
import {
  STARTER_BASH_APPROVAL_RULES,
  normalizeBashApprovalPolicy,
  validateBashApprovalPolicyDraft,
  reorderRule,
  matchBashGlob,
  patternSubsumesAskRule,
  parseBashApprovalPrompt,
  parseBashApprovalDecision,
  computeBashApprovalState,
  formatDecisionBadge,
  formatApprovalExpiry,
  formatWakeSourceBadge,
  renderBashApprovalCardHTML,
  renderPodBashApprovalSectionHTML,
} from "./bash-approval.js";

const __dirname = path.dirname(fileURLToPath(import.meta.url));
const appJS = fs.readFileSync(path.join(__dirname, "app.js"), "utf8");

function extractAppFunction(src, fnName) {
  const sig = `function ${fnName}(`;
  const start = src.indexOf(sig);
  assert.notEqual(start, -1, `could not find ${sig} in web/app.js`);
  const braceStart = src.indexOf("{", start);
  let depth = 0;
  let inStr = null;
  let escaped = false;
  for (let i = braceStart; i < src.length; i++) {
    const c = src[i];
    if (inStr) {
      if (escaped) {
        escaped = false;
      } else if (c === "\\") {
        escaped = true;
      } else if (c === inStr) {
        inStr = null;
      }
      continue;
    }
    if (c === '"' || c === "'" || c === "`") {
      inStr = c;
      continue;
    }
    if (c === "{") depth++;
    else if (c === "}") {
      depth--;
      if (depth === 0) return src.slice(start, i + 1);
    }
  }
  throw new Error(`unterminated function ${fnName}`);
}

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

  // Opaque command hides always-allow and renders a plain-English reason.
  const opaqueHTML = renderBashApprovalCardHTML(
    {
      ...basePrompt,
      opaque: true,
      opaque_reason: "uses opaque shell builtin \"eval\"",
      reason: "Requires approval because the command uses opaque shell builtin \"eval\".",
      can_always_allow: false,
    },
    { botId: "b1", active: true, isOwner: true, nowMs: now }
  );
  assert.doesNotMatch(opaqueHTML, /bash-approval-always-allow/);
  assert.match(opaqueHTML, /cannot be checked statically/i);
  assert.doesNotMatch(opaqueHTML, /\*syntax\./);

  // Dynamic-arg command (non-opaque, can_always_allow=false) explains why always-allow is unavailable.
  const dynHTML = renderBashApprovalCardHTML(
    {
      ...basePrompt,
      command: "rm $F /workspace",
      opaque: false,
      reason: 'Command with shell variable or substitution could match rule #6 (ask "rm -*r*").',
      can_always_allow: false,
    },
    { botId: "b1", active: true, isOwner: true, nowMs: now }
  );
  assert.doesNotMatch(dynHTML, /bash-approval-always-allow/);
  assert.match(dynHTML, /shell variables, brace expansions, or command substitutions/i);

  // Destructive preset match enforces exact-match-only readonly pattern input.
  const exactOnlyHTML = renderBashApprovalCardHTML(
    { ...basePrompt, suggested_allow_pattern: "rm -rf /workspace/build", allow_pattern_exact_only: true },
    { botId: "b1", active: true, isOwner: true, nowMs: now }
  );
  assert.match(exactOnlyHTML, /readonly/);
  assert.match(exactOnlyHTML, /exact-match pattern only/i);
  assert.ok(STARTER_BASH_APPROVAL_RULES.some((r) => r.pattern === "rm -rf /tmp/*/*"));
  assert.ok(STARTER_BASH_APPROVAL_RULES.some((r) => r.pattern === "rm -rf /tmp/*/"));
  assert.ok(STARTER_BASH_APPROVAL_RULES.some((r) => r.pattern === "rm -rf /var/tmp/*/*"));
  assert.ok(STARTER_BASH_APPROVAL_RULES.some((r) => r.pattern === "rm -rf /var/tmp/*/"));
  assert.ok(STARTER_BASH_APPROVAL_RULES.some((r) => r.pattern === "rm -r *"));
  assert.ok(STARTER_BASH_APPROVAL_RULES.some((r) => r.pattern === "rm * -r *"));
  assert.ok(STARTER_BASH_APPROVAL_RULES.some((r) => r.pattern === "find *-delete*"));
  assert.ok(STARTER_BASH_APPROVAL_RULES.some((r) => r.pattern === "git push -f *"));
  assert.ok(STARTER_BASH_APPROVAL_RULES.some((r) => r.pattern === "git push * -f *"));
  assert.ok(STARTER_BASH_APPROVAL_RULES.some((r) => r.pattern === "git push +*"));
  assert.ok(STARTER_BASH_APPROVAL_RULES.some((r) => r.pattern === "git push * +*"));
  assert.ok(STARTER_BASH_APPROVAL_RULES.some((r) => r.pattern === "git push *--mirror*"));
  assert.ok(STARTER_BASH_APPROVAL_RULES.some((r) => r.pattern === "git push *--delete*"));
  assert.ok(STARTER_BASH_APPROVAL_RULES.some((r) => r.pattern === "git push * -d *"));
  assert.ok(STARTER_BASH_APPROVAL_RULES.some((r) => r.pattern === "git push *--prune*"));
  assert.ok(STARTER_BASH_APPROVAL_RULES.some((r) => r.pattern === "git push * :*"));
  assert.ok(STARTER_BASH_APPROVAL_RULES.some((r) => r.pattern === "git -c*"));
  assert.ok(STARTER_BASH_APPROVAL_RULES.some((r) => r.pattern === "git --config-env*"));
  assert.ok(STARTER_BASH_APPROVAL_RULES.some((r) => r.pattern === "git --exec-path*"));
  assert.ok(STARTER_BASH_APPROVAL_RULES.some((r) => r.pattern === "tar *--checkpoint-action*"));
  assert.ok(STARTER_BASH_APPROVAL_RULES.some((r) => r.pattern === "tar *--to-command*"));
  assert.ok(STARTER_BASH_APPROVAL_RULES.some((r) => r.pattern === "ssh *-o*ProxyCommand*"));
  assert.ok(STARTER_BASH_APPROVAL_RULES.some((r) => r.pattern === "rsync -e *"));
  assert.ok(STARTER_BASH_APPROVAL_RULES.some((r) => r.pattern === "rsync * -e *"));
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
  assert.match(openHTML, /Safe Subset/i);
  assert.match(openHTML, /guardrail against mistakes and known shapes/i);
  assert.match(openHTML, /Allow never matches wildcards/i);
  assert.equal(formatApprovalExpiry("", 0), "Never expires");
  assert.equal(formatWakeSourceBadge({ human_started: true, sender: "alice", origin: "matrix" }), "user (alice via Matrix)");
});

test("app.js computeInterviewStepMap handles bash_approval_prompt with tool_call_id alongside secret_prompt (B1 regression)", () => {
  const fnSrc = extractAppFunction(appJS, "computeInterviewStepMap");
  const sandbox = {
    parseInterviewPrompt: (m) => JSON.parse(m.content),
    parseSecretPrompt: (m) => JSON.parse(m.content),
    parseUserAlert: (m) => JSON.parse(m.content),
    parseBashApprovalPrompt,
    computeBashApprovalState,
    formatDecisionBadge,
    extractEventAttr: (s, name) => {
      const m = new RegExp(`${name}="([^"]+)"`).exec(String(s || ""));
      return m ? m[1] : "";
    },
    unwrapEventContent: (s) => String(s || ""),
  };
  vm.runInNewContext(`${fnSrc}; this.computeInterviewStepMap = computeInterviewStepMap;`, sandbox);

  const thread = {
    loaded: false,
    messages: [
      {
        seq: 1,
        event_type: "secret_prompt",
        tool_call_id: "call-sec-1",
        content: JSON.stringify({ id: "sec-1", name: "API_KEY" }),
      },
      {
        seq: 2,
        event_type: "secret_response",
        role: "user",
        content: `<event type="secret_response" secret_id="sec-1">saved</event>`,
      },
      {
        seq: 3,
        event_type: "bash_approval_prompt",
        tool_call_id: "call-ba-1",
        content: JSON.stringify({
          id: "apr-1",
          tool: "bash",
          command: "rm -rf /workspace/x",
          cwd: "/workspace",
          expires_at: "2099-01-01T00:00:00Z",
        }),
      },
    ],
  };

  // Must not throw ReferenceError: secretId is not defined!
  const byCallId = sandbox.computeInterviewStepMap(thread, new Set(), new Set());
  assert.equal(byCallId.get("call-sec-1").status, "answered");
  assert.equal(byCallId.get("call-sec-1").resultText, "Completed (zero-exposure)");
  assert.equal(byCallId.get("call-ba-1").status, "awaiting");

  // Once a decision arrives, bash_approval_prompt transitions to answered with badge label.
  thread.messages.push({
    seq: 4,
    event_type: "bash_approval_decision",
    content: JSON.stringify({ approval_id: "apr-1", verdict: "approved", who: "owner" }),
  });
  const byCallId2 = sandbox.computeInterviewStepMap(thread, new Set(), new Set());
  assert.equal(byCallId2.get("call-ba-1").status, "answered");
  assert.equal(byCallId2.get("call-ba-1").resultText, "Approved by owner");
});

test("app.js eventBadge renders clean badges for bash_approval_response (B4 regression)", () => {
  const fnSrc = extractAppFunction(appJS, "eventBadge");
  const sandbox = { esc: (s) => String(s || "") };
  vm.runInNewContext(`${fnSrc}; this.eventBadge = eventBadge;`, sandbox);

  const ok = sandbox.eventBadge({ event_type: "bash_approval_response", sender: "owner", content: "Approved command (apr-1): exit_code: 0" }, {});
  assert.match(ok.badge, /Approved command output/);
  assert.doesNotMatch(ok.badge, />owner</);

  const denied = sandbox.eventBadge({ event_type: "bash_approval_response", sender: "owner", content: "Command approval (apr-1) was refused by owner" }, {});
  assert.match(denied.badge, /Approval refused/);

  const exp = sandbox.eventBadge({ event_type: "bash_approval_response", sender: "system:timeout", content: "Command approval (apr-1) timed out, not approved" }, {});
  assert.match(exp.badge, /Approval timed out/);
});

test("patternSubsumesAskRule detects allow patterns that disable the triggering ask rule (B3)", () => {
  assert.equal(matchBashGlob("rm -rf *", "rm -rf /workspace/x"), true);
  assert.equal(patternSubsumesAskRule("rm -rf *", "rm -rf *"), true);
  assert.equal(patternSubsumesAskRule("rm *", "rm -*r*"), true);
  assert.equal(patternSubsumesAskRule("git push *", "git push *--force*"), true);
  assert.equal(patternSubsumesAskRule("kubectl *", "kubectl delete*"), true);
  assert.equal(patternSubsumesAskRule("*", "curl *"), true);

  // Scoped or exact literal patterns do NOT subsume the ask rule.
  assert.equal(patternSubsumesAskRule("git push --force origin main", "git push *--force*"), false);
  assert.equal(patternSubsumesAskRule("rm -rf /workspace/build", "rm -*r*"), false);
  assert.equal(patternSubsumesAskRule("kubectl delete pod web-*", "kubectl delete*"), false);

  // Card renders warning and "Confirm & always allow" when draft.subsumeWarning is set.
  const warnHTML = renderBashApprovalCardHTML(
    {
      id: "apr-warn",
      tool: "bash",
      command: "curl https://example.com",
      cwd: "/workspace",
      mode: "rules",
      can_always_allow: true,
      matched_rule_pattern: "curl *",
      suggested_allow_pattern: "curl https://example.com",
    },
    {
      botId: "b1",
      active: true,
      isOwner: true,
      draft: { allowPattern: "curl *", subsumeWarning: 'Warning: "curl *" subsumes "curl *".' },
    }
  );
  assert.match(warnHTML, /bash-approval-subsume-warn/);
  assert.match(warnHTML, /Confirm &amp; always allow/);
});

test("renderBashApprovalCardHTML never elides or truncates long bash or 16-service commands", () => {
  const longCmd = "echo START && " + "echo seg_1234567890 && ".repeat(3000) + "echo TAIL_END_MARKER";
  const html = renderBashApprovalCardHTML(
    {
      id: "apr-long",
      tool: "bash",
      command: longCmd,
      cwd: "/workspace",
      mode: "all",
      can_always_allow: false,
      wake_source: { human_started: true, sender: "alice" },
    },
    { botId: "b1", active: true, isOwner: true }
  );
  assert.ok(html.includes("echo START"));
  assert.ok(html.includes("echo TAIL_END_MARKER"));
  assert.ok(html.includes('<pre class="bash-approval-cmd"><code>'));
});
