// Pure helpers and HTML renderers for Pod bash command approval gates (#161).
// Kept separate from web/app.js so logic stays modular and unit-testable with `node --test`.

export const DEFAULT_BASH_APPROVAL_TIMEOUT_HOURS = 24;
export const MAX_BASH_APPROVAL_TIMEOUT_HOURS = 24 * 365;
export const MAX_BASH_APPROVAL_RULES = 128;

// Mirror of internal/bashgate.StarterPresetRules() for instant client-side load.
export const STARTER_BASH_APPROVAL_RULES = Object.freeze([
  { action: "ask", pattern: "rm *../*", comment: "Ask on path-traversal deletes" },
  { action: "ask", pattern: "rm *..", comment: "Ask on path-traversal deletes" },
  { action: "ask", pattern: "rm *.. *", comment: "Ask on path-traversal deletes" },
  { action: "ask", pattern: "rm -rf /tmp/* *", comment: "Ask on multi-target rm -rf outside /tmp" },
  { action: "ask", pattern: "rm -rf /tmp/*/*", comment: "Ask on nested path or symlink subpath under /tmp" },
  { action: "ask", pattern: "rm -rf /tmp/*/", comment: "Ask on trailing-slash symlink traversal under /tmp" },
  { action: "allow", pattern: "rm -rf /tmp/?*", comment: "Allow single-segment cleanup directly inside /tmp" },
  { action: "ask", pattern: "rm -rf /var/tmp/* *", comment: "Ask on multi-target rm -rf outside /var/tmp" },
  { action: "ask", pattern: "rm -rf /var/tmp/*/*", comment: "Ask on nested path or symlink subpath under /var/tmp" },
  { action: "ask", pattern: "rm -rf /var/tmp/*/", comment: "Ask on trailing-slash symlink traversal under /var/tmp" },
  { action: "allow", pattern: "rm -rf /var/tmp/?*", comment: "Allow single-segment cleanup directly inside /var/tmp" },
  { action: "ask", pattern: "rm -r *", comment: "Ask before recursive delete (-r / -rf)" },
  { action: "ask", pattern: "rm * -r *", comment: "Ask before recursive delete (bundled/split -r)" },
  { action: "ask", pattern: "rm * -r", comment: "Ask before recursive delete (trailing -r)" },
  { action: "ask", pattern: "rm -R *", comment: "Ask before recursive delete (-R / -Rf)" },
  { action: "ask", pattern: "rm * -R *", comment: "Ask before recursive delete (bundled/split -R)" },
  { action: "ask", pattern: "rm * -R", comment: "Ask before recursive delete (trailing -R)" },
  { action: "ask", pattern: "rm --recursive*", comment: "Ask before recursive delete (--recursive)" },
  { action: "ask", pattern: "rm * --recursive*", comment: "Ask before recursive delete (--recursive)" },
  { action: "ask", pattern: "rm --force*", comment: "Ask before force delete (--force)" },
  { action: "ask", pattern: "rm * --force*", comment: "Ask before force delete (--force)" },
  { action: "ask", pattern: "find *-delete*", comment: "Ask before find -delete" },
  { action: "ask", pattern: "git push *--force*", comment: "Ask before git force push" },
  { action: "ask", pattern: "git push -f", comment: "Ask before git force push (-f)" },
  { action: "ask", pattern: "git push -f *", comment: "Ask before git force push (-f / -fu)" },
  { action: "ask", pattern: "git push * -f", comment: "Ask before git force push (trailing -f)" },
  { action: "ask", pattern: "git push * -f *", comment: "Ask before git force push (bundled/split -f)" },
  { action: "ask", pattern: "git push +*", comment: "Ask before git force-push (+refspec)" },
  { action: "ask", pattern: "git push * +*", comment: "Ask before git force-push (+refspec)" },
  { action: "ask", pattern: "git push *--mirror*", comment: "Ask before git push --mirror" },
  { action: "ask", pattern: "git push *--delete*", comment: "Ask before git push --delete" },
  { action: "ask", pattern: "git push -d *", comment: "Ask before git push -d" },
  { action: "ask", pattern: "git push * -d *", comment: "Ask before git push (bundled/split -d)" },
  { action: "ask", pattern: "git push * -d", comment: "Ask before git push (trailing -d)" },
  { action: "ask", pattern: "git push *--prune*", comment: "Ask before git push --prune" },
  { action: "ask", pattern: "git push :*", comment: "Ask before git push ref deletion (:ref)" },
  { action: "ask", pattern: "git push * :*", comment: "Ask before git push ref deletion (remote :ref)" },
  { action: "ask", pattern: "git -c*", comment: "Ask before git -c inline config override" },
  { action: "ask", pattern: "git --config-env*", comment: "Ask before git --config-env override" },
  { action: "ask", pattern: "git --exec-path*", comment: "Ask before git --exec-path override" },
  { action: "ask", pattern: "git checkout -- *", comment: "Ask before discarding changes in the working tree" },
  { action: "ask", pattern: "git checkout .*", comment: "Ask before discarding changes in the working tree" },
  { action: "ask", pattern: "git checkout :*", comment: "Ask before discarding changes in the working tree" },
  { action: "ask", pattern: "git restore *--worktree*", comment: "Ask before discarding changes in the working tree" },
  { action: "ask", pattern: "doctl * delete*", comment: "Ask before deleting DigitalOcean resources" },
  { action: "ask", pattern: "doctl * rm", comment: "Ask before deleting DigitalOcean resources (short name)" },
  { action: "ask", pattern: "doctl * rm *", comment: "Ask before deleting DigitalOcean resources (short name)" },
  { action: "ask", pattern: "doctl * del", comment: "Ask before deleting DigitalOcean resources (short name)" },
  { action: "ask", pattern: "doctl * del *", comment: "Ask before deleting DigitalOcean resources (short name)" },
  { action: "ask", pattern: "doctl * d", comment: "Ask before deleting DigitalOcean resources (short name)" },
  { action: "ask", pattern: "doctl * d *", comment: "Ask before deleting DigitalOcean resources (short name)" },
  { action: "ask", pattern: "doctl registry * d[tm] *", comment: "Ask before deleting DigitalOcean resources (short name)" },
  { action: "ask", pattern: "terraform destroy*", comment: "Ask before terraform destroy" },
  { action: "ask", pattern: "terraform apply *-destroy*", comment: "Ask before terraform apply -destroy" },
  { action: "ask", pattern: "kubectl delete*", comment: "Ask before deleting Kubernetes resources" },
  { action: "ask", pattern: "gh repo delete*", comment: "Ask before deleting GitHub repositories" },
  { action: "ask", pattern: "dd *", comment: "Ask before raw disk write (dd)" },
  { action: "ask", pattern: "mkfs*", comment: "Ask before formatting filesystems (mkfs)" },
  { action: "ask", pattern: "mke2fs*", comment: "Ask before formatting filesystems (mke2fs)" },
]);

function defaultEsc(s) {
  return String(s ?? "")
    .replace(/&/g, "&amp;")
    .replace(/</g, "&lt;")
    .replace(/>/g, "&gt;");
}

function defaultEscAttr(s) {
  return defaultEsc(s).replace(/"/g, "&quot;").replace(/'/g, "&#39;");
}

export function normalizeBashApprovalPolicy(raw) {
  const modeRaw = raw && typeof raw.mode === "string" ? raw.mode.trim().toLowerCase() : "off";
  const mode = modeRaw === "rules" || modeRaw === "all" ? modeRaw : "off";
  let timeoutHours = DEFAULT_BASH_APPROVAL_TIMEOUT_HOURS;
  if (raw && raw.timeout_hours !== undefined && raw.timeout_hours !== null && raw.timeout_hours !== "") {
    const n = Number(raw.timeout_hours);
    if (Number.isInteger(n) && n >= 0 && n <= MAX_BASH_APPROVAL_TIMEOUT_HOURS) {
      timeoutHours = n;
    }
  }
  const rules = [];
  if (raw && Array.isArray(raw.rules)) {
    for (const r of raw.rules) {
      if (!r || typeof r !== "object") continue;
      const action = String(r.action || "").trim().toLowerCase() === "allow" ? "allow" : "ask";
      const pattern = String(r.pattern || "").trim();
      const comment = String(r.comment || "").trim();
      if (!pattern) continue;
      rules.push(comment ? { action, pattern, comment } : { action, pattern });
    }
  }
  return { mode, timeout_hours: timeoutHours, rules };
}

export function canonicalizeBashApprovalPolicyForDiff(raw) {
  return normalizeBashApprovalPolicy(raw);
}

export function validateBashApprovalPolicyDraft(draft) {
  const modeRaw = String((draft && draft.mode) || "off").trim().toLowerCase();
  if (modeRaw !== "off" && modeRaw !== "rules" && modeRaw !== "all") {
    return { ok: false, error: `Invalid approval mode "${draft && draft.mode}".` };
  }
  const rawTimeout = draft && draft.timeout_hours !== undefined && draft.timeout_hours !== null ? String(draft.timeout_hours).trim() : "";
  let timeoutHours = DEFAULT_BASH_APPROVAL_TIMEOUT_HOURS;
  if (rawTimeout !== "") {
    if (!/^\d+$/.test(rawTimeout)) {
      return { ok: false, error: "Expiry hours must be a whole number (0 = never expire)." };
    }
    timeoutHours = parseInt(rawTimeout, 10);
    if (timeoutHours < 0 || timeoutHours > MAX_BASH_APPROVAL_TIMEOUT_HOURS) {
      return { ok: false, error: `Expiry hours must be between 0 and ${MAX_BASH_APPROVAL_TIMEOUT_HOURS}.` };
    }
  }
  const rawRules = Array.isArray(draft && draft.rules) ? draft.rules : [];
  if (rawRules.length > MAX_BASH_APPROVAL_RULES) {
    return { ok: false, error: `Too many rules (${rawRules.length}); maximum is ${MAX_BASH_APPROVAL_RULES}.` };
  }
  const rules = [];
  for (let i = 0; i < rawRules.length; i++) {
    const r = rawRules[i] || {};
    const action = String(r.action || "").trim().toLowerCase();
    const pattern = String(r.pattern || "").trim();
    const comment = String(r.comment || "").trim();
    if (!pattern && !comment) continue;
    if (action !== "ask" && action !== "allow") {
      return { ok: false, error: `Rule #${i + 1}: action must be "ask" or "allow".` };
    }
    if (!pattern) {
      return { ok: false, error: `Rule #${i + 1}: glob pattern is required.` };
    }
    if (/[\r\n\0]/.test(pattern)) {
      return { ok: false, error: `Rule #${i + 1}: pattern cannot contain newlines or control characters.` };
    }
    rules.push(comment ? { action, pattern, comment } : { action, pattern });
  }
  return {
    ok: true,
    policy: {
      mode: modeRaw,
      timeout_hours: timeoutHours,
      rules,
    },
  };
}

export function reorderRule(rules, idx, delta) {
  const list = Array.isArray(rules) ? rules.slice() : [];
  const next = idx + delta;
  if (idx < 0 || idx >= list.length || next < 0 || next >= list.length) return list;
  const [item] = list.splice(idx, 1);
  list.splice(next, 0, item);
  return list;
}

// Linear-time glob matcher matching internal/bashgate.MatchGlob semantics
// (* crosses / and whitespace, ? matches any single rune, [...] char classes, \ escapes).
export function matchBashGlob(pattern, text) {
  const p = Array.from(String(pattern || ""));
  const s = Array.from(String(text || ""));
  const n = s.length;
  let dp = new Uint8Array(n + 1);
  dp[0] = 1;
  let i = 0;
  while (i < p.length) {
    const next = new Uint8Array(n + 1);
    const ch = p[i];
    if (ch === "*") {
      while (i + 1 < p.length && p[i + 1] === "*") i++;
      let seen = false;
      for (let j = 0; j <= n; j++) {
        if (dp[j]) seen = true;
        if (seen) next[j] = 1;
      }
      dp = next;
      i++;
      continue;
    }
    if (ch === "?") {
      for (let j = 0; j < n; j++) {
        if (dp[j]) next[j + 1] = 1;
      }
      dp = next;
      i++;
      continue;
    }
    if (ch === "[") {
      let end = i + 1;
      if (end < p.length && (p[end] === "!" || p[end] === "^")) end++;
      if (end < p.length && p[end] === "]") end++;
      while (end < p.length && p[end] !== "]") end++;
      if (end < p.length && p[end] === "]") {
        let neg = false;
        let k = i + 1;
        if (k < end && (p[k] === "!" || p[k] === "^")) {
          neg = true;
          k++;
        }
        const matchChar = (c) => {
          let hit = false;
          for (let m = k; m < end; m++) {
            if (m + 2 < end && p[m + 1] === "-") {
              if (c >= p[m] && c <= p[m + 2]) hit = true;
              m += 2;
            } else if (c === p[m]) {
              hit = true;
            }
          }
          return neg ? !hit : hit;
        };
        for (let j = 0; j < n; j++) {
          if (dp[j] && matchChar(s[j])) next[j + 1] = 1;
        }
        dp = next;
        i = end + 1;
        continue;
      }
    }
    let lit = ch;
    if (ch === "\\" && i + 1 < p.length) {
      i++;
      lit = p[i];
    }
    for (let j = 0; j < n; j++) {
      if (dp[j] && s[j] === lit) next[j + 1] = 1;
    }
    dp = next;
    i++;
  }
  return dp[n] === 1;
}

// patternSubsumesAskRule reports whether inserting an Allow rule with
// allowPattern above askPattern would match askPattern's own pattern class
// (effectively disabling the ask rule that triggered the approval card).
export function patternSubsumesAskRule(allowPattern, askPattern) {
  const allow = String(allowPattern || "").trim();
  const ask = String(askPattern || "").trim();
  if (!allow || !ask) return false;
  if (allow === ask || allow === "*" || allow === "**") return true;
  if (matchBashGlob(allow, ask)) return true;

  // Instantiate ask's unescaped wildcards with two distinct probe strings to
  // detect broader allow patterns such as `git push *` over `git push *--force*`.
  const instantiate = (starRep, qRep) => {
    let out = "";
    for (let i = 0; i < ask.length; i++) {
      const c = ask[i];
      if (c === "\\" && i + 1 < ask.length) {
        out += ask[i + 1];
        i++;
      } else if (c === "*") {
        out += starRep;
      } else if (c === "?") {
        out += qRep;
      } else {
        out += c;
      }
    }
    return out;
  };
  const s1 = instantiate("__arg__", "x");
  const s2 = instantiate("__a__ __b__", "y");
  const s3 = instantiate("", "z");
  return matchBashGlob(allow, s1) && matchBashGlob(allow, s2) && matchBashGlob(allow, s3);
}

export function bashApprovalModeMeta(mode) {
  switch (String(mode || "off").trim().toLowerCase()) {
    case "rules":
      return {
        status: "Rules",
        pillClass: "pill warn",
        note: "Ordered glob rules (first match wins) evaluated ONLY on a small Safe Subset of Bash: plain lists/pipelines/control-flow, basic redirections, plain $VAR/${VAR}/$(...) and unquoted globs/braces as wildcards (Allow never matches wildcards; Ask matches conservatively, including abbreviated GNU long options), 12 safe builtins, positive option allow-lists for sed, find, git, tar, rsync, ssh, scp, sftp, curl, and wget, and explicit pre-subcommand tables for kubectl, terraform, and doctl. Everything outside that subset (shells, wrappers like env/sudo/xargs, awk, functions, [[ ]], arithmetic, other builtins, exec-env vars, unlisted options on checked programs, multi-command scripts running a path or interpreter) asks for approval. Human-started turns allow unmatched safe-subset commands; timer, webhook, and bot turns ask.",
      };
    case "all":
      return {
        status: "All commands",
        pillClass: "pill danger",
        note: "Strongest bot-tool boundary: every bash, monitor, pod_services (start/reload/restart), and shader_view service reload/start call suspends for Pod-owner approval, showing every target service's command, cwd, and env and handing the verified config directly to the supervisor with no second file read. Allow rules are ignored in this mode.",
      };
    default:
      return {
        status: "Off",
        pillClass: "pill muted",
        note: "Approval gate disabled (default). Bots execute bash and monitor commands immediately.",
      };
  }
}

export function parseBashApprovalPrompt(msg) {
  if (!msg || msg.event_type !== "bash_approval_prompt") return null;
  try {
    const p = JSON.parse(msg.content || "");
    if (!p || typeof p !== "object" || !p.id) return null;
    return p;
  } catch {
    return null;
  }
}

export function parseBashApprovalDecision(msg) {
  if (!msg || msg.event_type !== "bash_approval_decision") return null;
  try {
    const d = JSON.parse(msg.content || "");
    if (!d || typeof d !== "object" || !d.approval_id) return null;
    return d;
  } catch {
    return null;
  }
}

// Compute active approval IDs and resolved decisions from a bot thread.
// CRITICAL: unlike interviews/secrets, pending approvals are NEVER dismissed by
// a subsequent user_message; they stay active until a matching
// bash_approval_decision arrives (or server pendingApprovals no longer lists them).
export function computeBashApprovalState(thread, nowMs = Date.now()) {
  const decisionsById = new Map();
  const promptIds = new Set();
  const promptsById = new Map();

  for (const m of (thread && thread.messages) || []) {
    if (m.event_type === "bash_approval_prompt") {
      const p = parseBashApprovalPrompt(m);
      if (p) {
        promptIds.add(p.id);
        promptsById.set(p.id, p);
      }
    } else if (m.event_type === "bash_approval_decision") {
      const d = parseBashApprovalDecision(m);
      if (d) decisionsById.set(d.approval_id, d);
    }
  }

  const serverPending = Array.isArray(thread && thread.pendingApprovals) ? thread.pendingApprovals : null;
  const serverPendingIds = serverPending ? new Set(serverPending.map((p) => p && p.id).filter(Boolean)) : null;

  const activeIds = new Set();
  for (const id of promptIds) {
    if (decisionsById.has(id)) continue;
    const p = promptsById.get(id);
    if (p && p.expires_at) {
      const expMs = Date.parse(p.expires_at);
      if (Number.isFinite(expMs) && expMs <= nowMs) continue;
    }
    if (serverPendingIds && thread && thread.loaded && !serverPendingIds.has(id)) {
      // Server returned authoritative pending_approvals on load, and this prompt
      // wasn't newly appended via SSE after load: treat as resolved/cancelled.
      if (!p || !thread.sseApprovalIds || !thread.sseApprovalIds.has(id)) {
        continue;
      }
    }
    activeIds.add(id);
  }
  if (serverPending) {
    for (const p of serverPending) {
      if (p && p.id && !decisionsById.has(p.id)) {
        const expMs = p.expires_at ? Date.parse(p.expires_at) : NaN;
        if (!Number.isFinite(expMs) || expMs > nowMs) {
          activeIds.add(p.id);
        }
      }
    }
  }

  return { activeIds, decisionsById };
}

export function formatApprovalExpiry(expiresAtIso, nowMs = Date.now()) {
  if (!expiresAtIso) return "Never expires";
  const expMs = Date.parse(expiresAtIso);
  if (!Number.isFinite(expMs)) return "";
  const diffMs = expMs - nowMs;
  if (diffMs <= 0) return "Expired";
  const totalMin = Math.ceil(diffMs / 60000);
  if (totalMin < 60) return `Expires in ${totalMin}m`;
  const h = Math.floor(totalMin / 60);
  const m = totalMin % 60;
  return m > 0 ? `Expires in ${h}h ${m}m` : `Expires in ${h}h`;
}

export function formatWakeSourceBadge(wake) {
  if (!wake || typeof wake !== "object") return "unknown wake";
  if (wake.label) return wake.label;
  if (wake.human_started) {
    const via = wake.origin === "matrix" ? " via Matrix" : "";
    return wake.sender ? `user (${wake.sender}${via})` : `user${via}`;
  }
  const ev = wake.event_type || "non-human";
  if (ev === "bot_message") {
    const who = wake.sender_pod_slug ? `${wake.sender_pod_slug}/${wake.sender || "peer"}` : wake.sender || "peer";
    return wake.hop > 0 ? `bot (${who}, hop ${wake.hop}/${wake.max_hops || 12})` : `bot (${who})`;
  }
  return wake.sender ? `${ev} (${wake.sender})` : ev;
}

export function formatDecisionBadge(decision) {
  if (!decision || typeof decision !== "object") {
    return { label: "Resolved", cls: "muted", detail: "" };
  }
  const who = decision.who || "operator";
  switch (decision.verdict) {
    case "approved":
      return {
        label: `Approved by ${who}`,
        cls: "ok",
        detail: decision.always_allow_pattern ? `Added Allow rule: ${decision.always_allow_pattern}` : "",
      };
    case "denied":
      return {
        label: `Denied by ${who}`,
        cls: "danger",
        detail: decision.reason ? `Reason: ${decision.reason}` : "",
      };
    case "expired":
      return {
        label: "Expired (timed out, not approved)",
        cls: "warn",
        detail: "",
      };
    case "cancelled":
      return {
        label: "Cancelled",
        cls: "muted",
        detail: "",
      };
    default:
      return { label: decision.verdict || "Resolved", cls: "muted", detail: "" };
  }
}

export function renderBashApprovalCardHTML(prompt, opts = {}) {
  const esc = opts.esc || defaultEsc;
  const escAttr = opts.escAttr || defaultEscAttr;
  const botId = opts.botId || "";
  const active = Boolean(opts.active);
  const isOwner = Boolean(opts.isOwner);
  const decision = opts.decision || null;
  const draft = opts.draft || {};
  const nowMs = opts.nowMs || Date.now();

  const tool = prompt.tool || "bash";
  const wakeLabel = formatWakeSourceBadge(prompt.wake_source);
  const expiryText = formatApprovalExpiry(prompt.expires_at, nowMs);
  const statusPill = active
    ? `<span class="pill warn">Awaiting approval</span>`
    : decision
      ? `<span class="pill ${escAttr(formatDecisionBadge(decision).cls)}">${esc(formatDecisionBadge(decision).label)}</span>`
      : `<span class="pill muted">Closed</span>`;

  const bgBadge = prompt.background ? `<span class="pill info">background</span>` : "";
  const toolBadge = `<span class="pill muted">${esc(tool)}</span>`;
  const wakeClass = prompt.wake_source && prompt.wake_source.human_started ? "muted" : "warn";
  const wakeBadge = `<span class="pill ${wakeClass}" title="Turn wake source">${esc(wakeLabel)}</span>`;
  const expBadge = active && expiryText ? `<span class="bash-approval-expiry muted small">${esc(expiryText)}</span>` : "";

  const reasonText = prompt.reason
    ? prompt.reason
    : prompt.opaque
      ? `Cannot be checked statically: ${prompt.opaque_reason || "unreadable shell construct"}.`
      : "";

  let actionsHTML = "";
  if (active) {
    if (!isOwner) {
      actionsHTML = `<div class="bash-approval-readonly muted small">Only the Pod owner can approve or deny commands.</div>`;
    } else {
      const busy = Boolean(draft.submitting);
      const denyReason = draft.denyReason || "";
      const exactOnly = Boolean(prompt.allow_pattern_exact_only);
      const allowPattern = exactOnly
        ? (prompt.suggested_allow_pattern || "")
        : (draft.allowPattern !== undefined ? draft.allowPattern : (prompt.suggested_allow_pattern || ""));
      const showAlwaysAllow = Boolean(prompt.can_always_allow && !prompt.opaque && prompt.mode === "rules");
      const alwaysAllowDisabledNote =
        !showAlwaysAllow
          ? `<div class="bash-approval-hint muted small">${
              prompt.mode === "all"
                ? "Always-allow is unavailable while Pod approval mode is set to All commands."
                : prompt.opaque
                  ? "Always-allow is unavailable because this command cannot be checked statically."
                  : "Always-allow is unavailable for commands containing shell variables, brace expansions, or command substitutions."
            }</div>`
          : "";

      actionsHTML = `
        <div class="bash-approval-actions" data-approval-id="${escAttr(prompt.id)}" data-bot-id="${escAttr(botId)}" data-cmd-hash="${escAttr(prompt.command_sha256 || "")}" data-matched-rule-pattern="${escAttr(prompt.matched_rule_pattern || "")}">
          <div class="bash-approval-primary-row">
            <button type="button" class="btn primary small" data-action="bash-approval-approve" data-approval-id="${escAttr(prompt.id)}" data-bot-id="${escAttr(botId)}" data-cmd-hash="${escAttr(prompt.command_sha256 || "")}" ${busy ? "disabled" : ""}>${busy ? "Working…" : "Approve"}</button>
            <input type="text" class="bash-approval-deny-input" data-approval-deny-input="${escAttr(prompt.id)}" value="${escAttr(denyReason)}" placeholder="Optional deny reason…" maxlength="500" ${busy ? "disabled" : ""}>
            <button type="button" class="btn danger small" data-action="bash-approval-deny" data-approval-id="${escAttr(prompt.id)}" data-bot-id="${escAttr(botId)}" ${busy ? "disabled" : ""}>Deny</button>
          </div>
          ${
            showAlwaysAllow
              ? `<div class="bash-approval-always-row">
                  <label class="small muted" for="ba-pat-${escAttr(prompt.id)}">${exactOnly ? "Exact allow pattern:" : "Allow pattern:"}</label>
                  <input type="text" id="ba-pat-${escAttr(prompt.id)}" class="bash-approval-pattern-input mono" data-approval-pattern-input="${escAttr(prompt.id)}" value="${escAttr(allowPattern)}" maxlength="512" ${exactOnly ? "readonly" : ""} ${busy ? "disabled" : ""}>
                  <button type="button" class="btn ${draft.subsumeWarning ? "danger" : "ghost"} small" data-action="bash-approval-always-allow" data-approval-id="${escAttr(prompt.id)}" data-bot-id="${escAttr(botId)}" data-cmd-hash="${escAttr(prompt.command_sha256 || "")}" ${busy ? "disabled" : ""}>${draft.subsumeWarning ? "Confirm &amp; always allow" : "Approve &amp; always allow"}</button>
                </div>
                ${exactOnly ? `<div class="bash-approval-hint muted small">Matched a destructive rule: exact-match pattern only.</div>` : ""}
                ${draft.subsumeWarning ? `<div class="bash-approval-subsume-warn small">${esc(draft.subsumeWarning)}</div>` : ""}`
              : alwaysAllowDisabledNote
          }
          ${draft.error ? `<div class="bash-approval-error small">${esc(draft.error)}</div>` : ""}
        </div>`;
    }
  } else if (decision) {
    const info = formatDecisionBadge(decision);
    actionsHTML = info.detail ? `<div class="bash-approval-outcome small muted">${esc(info.detail)}</div>` : "";
  }

  return `<div class="msg bash-approval-card ${active ? "active" : "resolved"}" data-approval-card="${escAttr(prompt.id)}">
    <div class="bash-approval-head">
      <div class="bash-approval-title">
        <span class="bash-approval-icon" aria-hidden="true">🛡</span>
        <strong>Command Approval</strong>
        ${toolBadge}${bgBadge}${wakeBadge}
      </div>
      <div class="bash-approval-head-right">${expBadge}${statusPill}</div>
    </div>
    <div class="bash-approval-meta small muted">
      <span>cwd: <code class="mono">${esc(prompt.cwd || "/workspace")}</code></span>
      ${prompt.description ? `<span>description: ${esc(prompt.description)}</span>` : ""}
    </div>
    <pre class="bash-approval-cmd"><code>${esc(prompt.command || "")}</code></pre>
    ${reasonText ? `<div class="bash-approval-reason small muted">${esc(reasonText)}</div>` : ""}
    ${actionsHTML}
  </div>`;
}

export function renderBashApprovalDecisionRowHTML(decision, opts = {}) {
  const esc = opts.esc || defaultEsc;
  const escAttr = opts.escAttr || defaultEscAttr;
  const info = formatDecisionBadge(decision);
  const when = decision.when ? new Date(decision.when).toLocaleString() : "";
  const cmdPreview = String(decision.command || "").replace(/\s+/g, " ").trim();
  const shortCmd = cmdPreview.length > 100 ? cmdPreview.slice(0, 100) + "…" : cmdPreview;
  return `<div class="msg bash-approval-audit small muted" data-approval-decision="${escAttr(decision.approval_id || "")}">
    <span class="pill ${escAttr(info.cls)}">${esc(info.label)}</span>
    <code class="mono bash-approval-audit-cmd" title="${escAttr(decision.command || "")}">${esc(shortCmd)}</code>
    ${info.detail ? `<span class="bash-approval-audit-detail">${esc(info.detail)}</span>` : ""}
    ${when ? `<span class="bash-approval-audit-when">${esc(when)}</span>` : ""}
  </div>`;
}

export function renderBashApprovalRuleRowHTML(rule, idx, total, opts = {}) {
  const esc = opts.esc || defaultEsc;
  const escAttr = opts.escAttr || defaultEscAttr;
  const r = rule || { action: "ask", pattern: "", comment: "" };
  const action = String(r.action || "ask").toLowerCase() === "allow" ? "allow" : "ask";
  return `<div class="pod-ba-rule-row" data-ba-rule-row="${idx}">
    <select class="pod-ba-action" aria-label="Rule action">
      <option value="ask" ${action === "ask" ? "selected" : ""}>Ask</option>
      <option value="allow" ${action === "allow" ? "selected" : ""}>Allow</option>
    </select>
    <input type="text" class="pod-ba-pattern mono" value="${escAttr(r.pattern || "")}" placeholder="e.g. rm -rf * or git push *--force*" maxlength="512" aria-label="Command glob pattern">
    <input type="text" class="pod-ba-comment" value="${escAttr(r.comment || "")}" placeholder="Optional note" maxlength="160" aria-label="Rule note">
    <button type="button" class="icon-btn pod-ba-move-up" data-action="pod-ba-move-up" title="Move rule up" aria-label="Move rule up" ${idx === 0 ? "disabled" : ""}>↑</button>
    <button type="button" class="icon-btn pod-ba-move-down" data-action="pod-ba-move-down" title="Move rule down" aria-label="Move rule down" ${idx >= total - 1 ? "disabled" : ""}>↓</button>
    <button type="button" class="icon-btn danger pod-ba-remove" data-action="pod-ba-remove-rule" title="Remove rule" aria-label="Remove rule">×</button>
  </div>`;
}

export function renderPodBashApprovalSectionHTML(pod, opts = {}) {
  const esc = opts.esc || defaultEsc;
  const escAttr = opts.escAttr || defaultEscAttr;
  const isNew = Boolean(opts.isNew);
  const locked = Boolean(opts.locked);
  const isOwner = Boolean(opts.isOwner);
  const lockEmoji = opts.lockEmoji || "🔒";

  if (isNew) {
    return `<div class="field pod-ba-field">
      <label>Bash Command Approvals</label>
      <div class="vault-pod-box small muted">New Pods start with command approvals <b>Off</b>. Configure Rules or All-commands mode in <b>Pod Settings → Runtime</b> after creating the Pod.</div>
    </div>`;
  }

  const norm = normalizeBashApprovalPolicy(pod && pod.bash_approval_policy);
  const meta = bashApprovalModeMeta(norm.mode);

  if (!isOwner) {
    const modeNote = !locked ? ` Active mode: <b>${esc(meta.status)}</b>.` : "";
    return `<div class="field pod-ba-field">
      <label>Bash Command Approvals</label>
      <div class="vault-pod-box small muted">Only the Pod owner can configure bash approval gates.${modeNote}</div>
    </div>`;
  }

  if (locked) {
    return `<div class="field pod-ba-field">
      <label>Bash Command Approvals</label>
      <div class="vault-pod-box small muted">${lockEmoji} Encrypted Pod is locked — unlock this Pod to view or modify bash command approval rules.</div>
    </div>`;
  }

  const rowsHTML = norm.rules
    .map((r, i) => renderBashApprovalRuleRowHTML(r, i, norm.rules.length, { esc, escAttr }))
    .join("");

  return `<div class="field pod-ba-field" data-pod-ba-card="${escAttr(pod.id)}">
    <div class="pod-firewall-head">
      <label for="pod-ba-mode-select">Bash Command Approvals</label>
      <span class="${meta.pillClass}" id="pod-ba-status">${esc(meta.status)}</span>
    </div>
    <div class="pod-firewall-box">
      <div class="pod-ba-top-row">
        <select id="pod-ba-mode-select">
          <option value="off" ${norm.mode === "off" ? "selected" : ""}>Off (default)</option>
          <option value="rules" ${norm.mode === "rules" ? "selected" : ""}>Rules (ordered globs)</option>
          <option value="all" ${norm.mode === "all" ? "selected" : ""}>All commands</option>
        </select>
        <label class="pod-ba-timeout-wrap" for="pod-ba-timeout-hours">
          <span class="small muted">Expire (hours, 0 = never):</span>
          <input type="number" id="pod-ba-timeout-hours" min="0" max="${MAX_BASH_APPROVAL_TIMEOUT_HOURS}" step="1" value="${escAttr(String(norm.timeout_hours))}">
        </label>
      </div>
      <div class="hint pod-ba-mode-note" id="pod-ba-mode-note">${esc(meta.note)}</div>
      <div class="hint small muted"><code>Rules</code> mode reads the command line as written as a guardrail against mistakes and known shapes, not a security boundary against a bot determined to evade it: it does not know what an arbitrary program does with its own options or files (such as <code>make</code>, <code>npm</code>, or a script on disk), so those run on human-started turns unless a rule names them; for checked programs (<code>git</code>, <code>tar</code>, <code>rsync</code>, <code>ssh</code>, <code>scp</code>, <code>sftp</code>, <code>curl</code>, <code>wget</code>, <code>sed</code>, <code>find</code>, <code>kubectl</code>, <code>terraform</code>, <code>doctl</code>) it reads options against positive allow-lists and asks on any it does not know. Note: <code>*</code> matches across <code>/</code> and spaces, so keep <code>ask</code> rules for nested/trailing slashes above any temp-dir <code>allow</code> rules (the starter preset guards <code>/tmp/*/*</code> and <code>/tmp/*/</code> before allowing single-segment <code>/tmp/?*</code>). <code>All commands</code> gates every <code>bash</code>, <code>monitor</code>, <code>pod_services</code> (start/reload/restart), and <code>shader_view</code> service launch; Pod container boot still runs existing <code>/workspace/etc/bootstrap.sh</code> and <code>services.toml</code> autostart entries. Container isolation and the egress firewall above remain the real sandbox.</div>

      <div class="pod-ba-rules-wrap" id="pod-ba-rules-wrap" ${norm.mode === "rules" ? "" : "hidden"}>
        <div class="pod-firewall-group-head">
          <span class="pod-firewall-group-title">Ordered Rules <span class="muted small">(first match wins; evaluated per simple command)</span></span>
          <div class="pod-ba-rule-btns">
            <button type="button" class="btn small ghost" data-action="pod-ba-load-preset" data-pod-id="${escAttr(pod.id)}" title="Load short starter examples (not a security boundary)">Load Starter Preset</button>
            <button type="button" class="btn small ghost" data-action="pod-ba-add-rule" data-pod-id="${escAttr(pod.id)}">+ Add Rule</button>
          </div>
        </div>
        <div class="pod-ba-rules-list" id="pod-ba-rules-list">${rowsHTML}</div>
        <div class="small muted pod-fw-empty" id="pod-ba-rules-empty" ${norm.rules.length > 0 ? "hidden" : ""}>No rules configured. Human-started turns allow unmatched commands; non-human wakes ask on unmatched commands.</div>

        <div class="pod-ba-tester" id="pod-ba-tester">
          <div class="pod-firewall-group-title">Test a Command</div>
          <div class="pod-ba-test-row">
            <input type="text" id="pod-ba-test-cmd" class="mono" placeholder="e.g. echo ok && rm -rf /workspace/build" aria-label="Command to test against rules">
            <select id="pod-ba-test-wake" aria-label="Simulated wake source">
              <option value="human">Human turn</option>
              <option value="nonhuman">Non-human wake (timer/webhook/bot)</option>
            </select>
            <button type="button" class="btn small ghost" data-action="pod-ba-test" data-pod-id="${escAttr(pod.id)}">Test</button>
          </div>
          <div class="pod-ba-test-result small" id="pod-ba-test-result" hidden></div>
        </div>
      </div>

      <div class="pod-firewall-error" id="pod-ba-error" hidden></div>
    </div>
  </div>`;
}
