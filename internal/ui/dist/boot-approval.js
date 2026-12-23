// Approval cards for a Pod's startup files (/workspace/etc/bootstrap.sh and the
// autostart services of /workspace/etc/services.toml) in approval mode "all".
// Pure logic and rendering, without DOM access. Every file text comes from the
// Pod and is untrusted: it goes through visibleHTML, in monospace boxes.

import { hasHiddenChars, visibleHTML } from "/bash-approval.js";

function defaultEsc(s) {
  return String(s ?? "")
    .replace(/&/g, "&amp;")
    .replace(/</g, "&lt;")
    .replace(/>/g, "&gt;");
}

function defaultEscAttr(s) {
  return defaultEsc(s).replace(/"/g, "&quot;").replace(/'/g, "&#39;");
}

export const MAX_DIFF_ROWS = 400;
const MAX_DIFF_CELLS = 1_000_000;

// diffLines compares two texts line by line and returns every line as
// { op: " " | "-" | "+", text }. A changed part too large to compare in detail
// is given as all old lines, then all new ones, which is still true.
export function diffLines(oldText, newText) {
  const a = String(oldText ?? "").split("\n");
  const b = String(newText ?? "").split("\n");
  let start = 0;
  while (start < a.length && start < b.length && a[start] === b[start]) start++;
  let endA = a.length;
  let endB = b.length;
  while (endA > start && endB > start && a[endA - 1] === b[endB - 1]) {
    endA--;
    endB--;
  }
  const rows = a.slice(0, start).map((text) => ({ op: " ", text }));
  const n = endA - start;
  const m = endB - start;
  if (n * m > MAX_DIFF_CELLS) {
    for (let i = start; i < endA; i++) rows.push({ op: "-", text: a[i] });
    for (let j = start; j < endB; j++) rows.push({ op: "+", text: b[j] });
  } else {
    // lcs[i][j]: longest common subsequence of a[start+i..endA) and b[start+j..endB).
    const w = m + 1;
    const lcs = new Uint32Array((n + 1) * w);
    for (let i = n - 1; i >= 0; i--) {
      for (let j = m - 1; j >= 0; j--) {
        lcs[i * w + j] = a[start + i] === b[start + j] ? lcs[(i + 1) * w + j + 1] + 1 : Math.max(lcs[(i + 1) * w + j], lcs[i * w + j + 1]);
      }
    }
    let i = 0;
    let j = 0;
    while (i < n || j < m) {
      if (i < n && j < m && a[start + i] === b[start + j]) {
        rows.push({ op: " ", text: a[start + i] });
        i++;
        j++;
      } else if (i < n && (j >= m || lcs[(i + 1) * w + j] >= lcs[i * w + j + 1])) {
        rows.push({ op: "-", text: a[start + i++] });
      } else {
        rows.push({ op: "+", text: b[start + j++] });
      }
    }
  }
  for (let k = endA; k < a.length; k++) rows.push({ op: " ", text: a[k] });
  return rows;
}

// diffHunks keeps the changed rows with some lines around them. A null stands
// for lines left out.
export function diffHunks(rows, around = 3) {
  const keep = new Array(rows.length).fill(false);
  rows.forEach((r, i) => {
    if (r.op === " ") return;
    for (let k = Math.max(0, i - around); k <= Math.min(rows.length - 1, i + around); k++) keep[k] = true;
  });
  const out = [];
  rows.forEach((r, i) => {
    if (keep[i]) out.push(r);
    else if (i === 0 || keep[i - 1]) out.push(null);
  });
  return out;
}

const ROW_CLASS = { "+": "add", "-": "del", " ": "same" };

function diffHTML(oldText, newText, esc) {
  const hunks = diffHunks(diffLines(oldText, newText));
  const shown = hunks.slice(0, MAX_DIFF_ROWS);
  const more = hunks.length - shown.length;
  // The mark has a column of its own, so that no line of the file can pose as one
  // of another kind.
  const rows = shown
    .map((r) =>
      r
        ? `<div class="boot-diff-row ${ROW_CLASS[r.op]}"><span class="boot-diff-mark">${r.op}</span><code class="mono approval-text" dir="ltr">${visibleHTML(r.text, esc)}</code></div>`
        : `<div class="boot-diff-gap muted small">unchanged lines left out</div>`
    )
    .join("");
  return {
    capped: more > 0,
    html: `<div class="boot-diff" tabindex="0" role="group" aria-label="Changes">${rows}</div>
    ${more > 0 ? `<div class="bash-approval-hidden-warn small" role="note">⚠ ${more} more lines of changes are not shown here. Read the whole file below.</div>` : ""}`,
  };
}

function fileBlockHTML(text, esc) {
  return `<div class="code-block">
      <div class="code-block-head"><span class="code-lang">whole file</span><button type="button" class="code-copy" data-action="copy-code" title="Copy file as shown" aria-label="Copy file as shown">Copy</button></div>
      <pre class="bash-approval-cmd" dir="ltr" tabindex="0" aria-label="Whole file"><code class="approval-text" dir="ltr">${visibleHTML(text, esc)}</code></pre>
    </div>`;
}

const shortHash = (h) => String(h || "").slice(0, 16);

function serviceHTML(s, esc) {
  const box = (text) => `<code class="mono approval-text reason-word" dir="ltr">${visibleHTML(text, esc)}</code>`;
  const when = s.autostart === false ? "not with the Pod, only when started by hand or by an approved call" : "starts with the Pod";
  return `<li><strong class="mono">${visibleHTML(s.name, esc)}</strong> runs ${box(s.command)} in ${box(s.cwd || "/workspace")}${s.env ? ` with env ${box(s.env)}` : ""}; ${when}; restart: ${box(s.restart || "default")}</li>`;
}

// renderBootApprovalCardHTML is one card: which file, what changed, the whole
// file, and the two buttons.
export function renderBootApprovalCardHTML(card, opts = {}) {
  const esc = opts.esc || defaultEsc;
  const escAttr = opts.escAttr || defaultEscAttr;
  const podId = opts.podId || "";
  const draft = opts.draft || {};
  const denied = card.status === "denied";
  const busy = Boolean(draft.submitting);
  const fresh = card.new || {};
  const old = card.old || null;
  const text = String(fresh.text || "");
  const services = Array.isArray(card.services) ? card.services : [];
  const file = card.kind === "services" ? "services file" : "startup script";
  const effect = card.kind === "services" ? "Ratchet starts no service from it. A service that already runs keeps running, even if it was started from this file" : "it was not run when the Pod started";
  const what = card.in_use
    ? `The Pod already had this ${file} when approval mode "all" was turned on. If it has started anything, that keeps running until the next Pod start, but a service that exits is not restarted. Once you approve it, ${card.kind === "services" ? "its services start" : "it runs"} at the next Pod start.`
    : old
      ? `The Pod's ${file} is not the one you approved, so ${effect}.`
      : `You have not approved a ${file} for this Pod yet, so ${effect}.`;
  // What startApproved in the sandbox does.
  const runsNow =
    card.kind === "services" && card.runs === "now"
      ? "Approving starts the services that start with the Pod, if they are new, changed or stopped (also by hand). One that has exited or failed is started only if it changed. A running service that changed is stopped, and starts again only if it starts with the Pod. One that the file no longer has is stopped. Changed means its command, folder or env."
      : "";
  const approveText = `${denied ? "Approve after all" : "Approve"}${card.runs === "now" ? " and run" : " (runs at the next Pod start)"}`;
  const diff = old ? diffHTML(old.text, text, esc) : null;
  const hides = [text, old ? old.text : "", ...services.flatMap((s) => [s.name, s.command, s.cwd, s.env, s.restart])].some(hasHiddenChars);
  const notText = Boolean(card.escaped || fresh.not_text || (old && old.not_text));
  const lines = text.split("\n").length;
  const attrs = `data-pod-id="${escAttr(podId)}" data-ask-id="${escAttr(card.id)}" data-sha256="${escAttr(fresh.sha256 || "")}" ${busy ? "disabled" : ""}`;
  return `<div class="bash-approval-card boot-approval-card active" data-boot-approval-card="${escAttr(card.id)}">
    <div class="bash-approval-head">
      <div class="bash-approval-title">
        <span class="bash-approval-icon" aria-hidden="true">🛡</span>
        <strong>Startup File Approval</strong>
        <code class="mono">${esc(card.path)}</code>
      </div>
      <div class="bash-approval-head-right"><span class="pill ${denied ? "danger" : "warn"}">${denied ? "Denied, not run" : "Awaiting approval"}</span></div>
    </div>
    <div class="small">${esc(what)}</div>
    <div class="bash-approval-meta small muted">
      <span>approved: ${old ? `<code class="mono" title="${escAttr(old.sha256)}">${esc(shortHash(old.sha256))}</code>` : "nothing yet"}</span>
      <span>now: <code class="mono" title="${escAttr(fresh.sha256 || "")}">${esc(shortHash(fresh.sha256))}</code></span>
      <span>SHA-256</span>
    </div>
    ${hides ? `<div class="bash-approval-hidden-warn small" role="note">⚠ Contains hidden characters. They are shown as codes like \\u202E.</div>` : ""}
    ${notText ? `<div class="bash-approval-hidden-warn small" role="note">⚠ Contains bytes that are not text. They are shown as codes like \\xff, and a backslash as \\\\.</div>` : ""}
    ${services.length ? `<div class="small">Services in this file:</div><ul class="boot-services small">${services.map((s) => serviceHTML(s, esc)).join("")}</ul>` : ""}
    ${diff ? `<div class="small muted">Changes since the file you approved:</div>${diff.html}` : ""}
    <details class="boot-whole-file" ${diff && !diff.capped && !notText ? "" : "open"}>
      <summary class="small">Whole file: ${lines === 1 ? "1 line" : `${lines} lines`}, ${text.length} characters</summary>
      ${fileBlockHTML(text, esc)}
    </details>
    ${runsNow ? `<div class="small">${esc(runsNow)}</div>` : ""}
    <div class="bash-approval-hint muted small">Approving covers this file only, not other files or programs it runs. A program named without a folder is looked up in folders a bot can write to first.</div>
    <div class="bash-approval-hint muted small">${denied ? "Denied: the file is not run, and you are asked again only when it changes." : "Deny: the file is not run, and you are asked again only when it changes. You can still approve it here later."}</div>
    <div class="bash-approval-actions">
      <div class="bash-approval-primary-row">
        <button type="button" class="btn primary small" data-action="boot-approval-approve" ${attrs}>${busy ? "Working…" : approveText}</button>
        ${denied ? "" : `<button type="button" class="btn danger small" data-action="boot-approval-deny" ${attrs}>Deny</button>`}
      </div>
      ${draft.error ? `<div class="bash-approval-error small" role="alert">${esc(draft.error)}</div>` : ""}
    </div>
  </div>`;
}

// problemHTML is a file that cannot be approved: there is nothing to decide, so
// it says what to do.
function problemHTML(p, esc) {
  return `<div class="bash-approval-card boot-approval-card active" data-boot-problem="${esc(p.kind)}">
    <div class="bash-approval-head">
      <div class="bash-approval-title">
        <span class="bash-approval-icon" aria-hidden="true">🛡</span>
        <strong>Startup File Cannot Be Approved</strong>
        <code class="mono">${esc(p.path)}</code>
      </div>
      <div class="bash-approval-head-right"><span class="pill danger">Not run</span></div>
    </div>
    <div class="small">This file cannot be approved: ${esc(p.detail)}. As it is, it never runs in approval mode "all".</div>
    <div class="bash-approval-hint muted small">Make it a regular file of at most 64 KiB (a short script can call a longer one) or delete it, then restart the Pod. Or choose another approval mode.</div>
  </div>`;
}

// renderBootApprovalsHTML is the body of the Startup Files dialog.
export function renderBootApprovalsHTML(data, opts = {}) {
  const esc = opts.esc || defaultEsc;
  const escAttr = opts.escAttr || defaultEscAttr;
  const drafts = opts.drafts || new Map();
  const approvals = (data && data.approvals) || [];
  const pinned = (data && data.pinned) || [];
  const problems = ((data && data.problems) || []).map((p) => problemHTML(p, esc)).join("");
  const cards = problems + approvals.map((c) => renderBootApprovalCardHTML(c, { ...opts, draft: drafts.get(c.id) })).join("");
  const pins = pinned
    .map((p) => {
      const when = p.pinned_at ? new Date(p.pinned_at).toLocaleString() : "";
      return `<li><code class="mono">${esc(p.path)}</code> <code class="mono muted" title="${escAttr(p.sha256)}">${esc(shortHash(p.sha256))}</code> approved by ${esc(p.pinned_by || "the owner")}${when ? `, ${esc(when)}` : ""}</li>`;
    })
    .join("");
  return `<div class="boot-approvals" data-boot-approvals="${escAttr(opts.podId || "")}">
    <div data-boot-approvals-stale hidden></div>
    ${cards || `<div class="muted small">No startup file is waiting for approval.</div>`}
    <div class="small"><strong>Approved startup files</strong></div>
    ${pins ? `<ul class="boot-services small">${pins}</ul>` : `<div class="muted small">None. A startup file that appears later has to be approved before it runs.</div>`}
  </div>`;
}

const HELD_TEXT = {
  pending: "waits for the Pod owner's approval",
  denied: "was denied by the Pod owner",
  problem: "cannot be approved",
  failed: "was approved, but running it failed (see Logs)",
};

// bootHeldNoticeHTML says in the Container tab what the Pod started without.
export function bootHeldNoticeHTML(vm, opts = {}) {
  const esc = opts.esc || defaultEsc;
  const held = (vm && vm.boot_held) || [];
  if (!held.length) return "";
  return held
    .map((h) => {
      const text = HELD_TEXT[h.state] || "was not run";
      const effect = h.state === "failed" ? "" : h.kind === "services" ? " No service is started from it; one that already runs keeps running." : " It was not run.";
      return `<div class="vault-warn-inline" data-boot-held="${esc(h.kind)}" style="margin-bottom:8px"><span>⚠ <code>${esc(h.path)}</code> ${esc(text)}${h.detail ? `: ${esc(h.detail)}` : ""}.${effect}</span></div>`;
    })
    .join("");
}

// bootReviewText says which files (their paths) are new to the owner.
export function bootReviewText(paths) {
  const names = (Array.isArray(paths) ? paths : []).map((p) => String(p).split("/").pop());
  if (!names.length) return "a startup file needs your review";
  return names.length === 1 ? `the startup file ${names[0]} needs your review` : `the startup files ${names.join(" and ")} need your review`;
}

// bootApprovalPillHTML is the mark on the Pod's row in the sidebar: a button for
// the owner of an unlocked Pod.
export function bootApprovalPillHTML(pod, opts = {}) {
  const escAttr = opts.escAttr || defaultEscAttr;
  const n = Number(pod && pod.pending_boot_approval_count) || 0;
  if (n < 1) return "";
  const files = n === 1 ? "1 startup file needs" : `${n} startup files need`;
  if (opts.locked || !opts.isOwner) {
    const title = `${files} review${opts.locked ? ": unlock the Pod first" : " by the Pod owner"}`;
    return `<span class="pill warn pod-boot-approval-pill" title="${escAttr(title)}">🛡 startup</span>`;
  }
  return `<button type="button" class="pill warn pod-boot-approval-pill" data-action="open-boot-approvals" data-pod-id="${escAttr(pod.id)}" title="${escAttr(`${files} your review`)}" aria-label="${escAttr(`${files} your review`)}">🛡 startup</button>`;
}
