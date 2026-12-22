// Pure helpers and table renderers for Account -> Models & Endpoints -> Usage.

export const USAGE_RANGES = [
  { id: "today", label: "Today (UTC)" },
  { id: "7d", label: "Last 7 days" },
  { id: "30d", label: "Last 30 days" },
  { id: "month", label: "This month (UTC)" },
  { id: "all", label: "All time" },
];

export const USAGE_PURPOSE_LABELS = {
  turn: "Bot turn",
  compaction: "Compaction",
  vision: "Vision fallback",
  task_title: "Task title",
  voice_summary: "Voice summary",
  tts_text: "TTS summary",
};

function escHTML(s) {
  return String(s ?? "")
    .replace(/&/g, "&amp;")
    .replace(/</g, "&lt;")
    .replace(/>/g, "&gt;")
    .replace(/"/g, "&quot;")
    .replace(/'/g, "&#39;");
}

export function normalizeUsageRange(raw) {
  const v = String(raw || "").trim().toLowerCase();
  return USAGE_RANGES.some((r) => r.id === v) ? v : "30d";
}

export function formatUsagePurpose(purpose) {
  const key = String(purpose || "").trim();
  return USAGE_PURPOSE_LABELS[key] || key || "other";
}

export function formatTokenCount(n, estimated = false) {
  const num = Number(n);
  const safe = Number.isFinite(num) && num >= 0 ? Math.round(num) : 0;
  const formatted = safe.toLocaleString("en-US");
  return estimated ? `~${formatted}` : formatted;
}

export function formatCachedTokens(cached) {
  if (cached === null || cached === undefined) return "—";
  return formatTokenCount(cached, false);
}

export function formatDurationMS(ms) {
  const n = Number(ms);
  if (!Number.isFinite(n) || n <= 0) return "0ms";
  if (n < 1000) return `${Math.round(n)}ms`;
  const totalSec = n / 1000;
  if (totalSec < 60) return `${totalSec.toFixed(1)}s`;
  const mins = Math.floor(totalSec / 60);
  const secs = Math.round(totalSec % 60);
  return `${mins}m ${secs}s`;
}

function renderEstimatedBadge(estimatedCalls) {
  const n = Number(estimatedCalls) || 0;
  if (n <= 0) return "";
  return ` <span class="badge llm-usage-est-badge" title="Includes ${escHTML(n)} call(s) with estimated token counts">est.</span>`;
}

function renderUsageTable(title, colHeader, rows, renderLabel) {
  if (!Array.isArray(rows) || rows.length === 0) return "";
  const body = rows
    .map((r) => {
      const est = (Number(r.estimated_calls) || 0) > 0;
      const callsText = formatTokenCount(r.calls, false);
      return `<tr>
        <td class="llm-usage-label">${renderLabel(r)}${renderEstimatedBadge(r.estimated_calls)}</td>
        <td class="mono num">${escHTML(callsText)}</td>
        <td class="mono num">${escHTML(formatTokenCount(r.prompt_tokens, false))}</td>
        <td class="mono num">${escHTML(formatTokenCount(r.completion_tokens, false))}</td>
        <td class="mono num">${escHTML(formatCachedTokens(r.cached_prompt_tokens))}</td>
        <td class="mono num"><strong>${escHTML(formatTokenCount(r.total_tokens, est))}</strong></td>
        <td class="mono num">${escHTML(formatDurationMS(r.duration_ms))}</td>
      </tr>`;
    })
    .join("");
  return `<div class="llm-usage-section">
    <div class="admin-section-title">${escHTML(title)}</div>
    <div class="llm-usage-table-wrap">
      <table class="llm-usage-table">
        <thead>
          <tr>
            <th>${escHTML(colHeader)}</th>
            <th class="num">Calls</th>
            <th class="num">Prompt</th>
            <th class="num">Completion</th>
            <th class="num">Cached</th>
            <th class="num">Total</th>
            <th class="num">Duration</th>
          </tr>
        </thead>
        <tbody>${body}</tbody>
      </table>
    </div>
  </div>`;
}

/**
 * Renders the Account -> Models & Endpoints -> Usage panel HTML from a
 * GET /api/account/llm/usage payload. Simple tables, no charts.
 */
export function renderAccountLLMUsageHTML(data, opts = {}) {
  const selectedRange = normalizeUsageRange(opts.range || (data && data.range));
  const totals = (data && data.totals) || {};
  const calls = Number(totals.calls) || 0;
  const estCalls = Number(totals.estimated_calls) || 0;
  const from = (data && data.from) || "";
  const to = (data && data.to) || "";
  const windowLabel = from && to ? `${from} to ${to} UTC` : "All recorded UTC days";

  const rangeOptions = USAGE_RANGES.map(
    (r) => `<option value="${escHTML(r.id)}" ${r.id === selectedRange ? "selected" : ""}>${escHTML(r.label)}</option>`
  ).join("");

  const toolbar = `<div class="llm-usage-toolbar">
    <div class="llm-usage-range-wrap">
      <label for="account-llm-usage-range" class="small muted">Range</label>
      <select id="account-llm-usage-range">${rangeOptions}</select>
    </div>
    <span class="small muted">${escHTML(windowLabel)}</span>
  </div>`;

  if (calls === 0) {
    return `${toolbar}
      <div class="llm-empty-box muted small">
        No recorded model calls in this range yet. Completed calls through the router are logged here (raw rows are kept 30 days, then rolled into daily UTC totals).
      </div>`;
  }

  const estNote = estCalls > 0
    ? `<div class="small muted llm-usage-note">Rows marked <span class="badge llm-usage-est-badge">est.</span> include calls whose provider did not report usage or whose stream was cancelled mid-flight (~4 bytes/token; fixed per-image estimate). Cached prompt tokens are counted at full weight in totals; "—" means the provider did not report cache counts.</div>`
    : `<div class="small muted llm-usage-note">Cached prompt tokens are already included in Prompt / Total counts; "—" means the provider did not report cache counts.</div>`;

  const summary = `<div class="llm-usage-summary">
    <div class="llm-usage-stat"><span class="small muted">Total tokens</span><strong class="mono">${escHTML(formatTokenCount(totals.total_tokens, estCalls > 0))}</strong></div>
    <div class="llm-usage-stat"><span class="small muted">Prompt</span><strong class="mono">${escHTML(formatTokenCount(totals.prompt_tokens, false))}</strong></div>
    <div class="llm-usage-stat"><span class="small muted">Completion</span><strong class="mono">${escHTML(formatTokenCount(totals.completion_tokens, false))}</strong></div>
    <div class="llm-usage-stat"><span class="small muted">Cached prompt</span><strong class="mono">${escHTML(formatCachedTokens(totals.cached_prompt_tokens))}</strong></div>
    <div class="llm-usage-stat"><span class="small muted">Calls</span><strong class="mono">${escHTML(formatTokenCount(calls, false))}${estCalls > 0 ? ` (${escHTML(formatTokenCount(estCalls, false))} est.)` : ""}</strong></div>
    <div class="llm-usage-stat"><span class="small muted">Duration</span><strong class="mono">${escHTML(formatDurationMS(totals.duration_ms))}</strong></div>
  </div>`;

  const byModelHTML = renderUsageTable("By Model", "Model", data.by_model, (r) => {
    const fallback = r.unavailable ? "unavailable model" : "deleted model";
    const label = escHTML(r.model_label || fallback);
    const badges = [];
    if (r.shared && r.shared_by) badges.push(`<span class="badge">${escHTML(r.shared_by)}</span>`);
    else if (r.shared) badges.push(`<span class="badge">Shared</span>`);
    if (r.deleted) badges.push(`<span class="badge role-disabled">Deleted</span>`);
    else if (r.unavailable) badges.push(`<span class="badge role-disabled">Unavailable</span>`);
    return `${label}${badges.length ? " " + badges.join(" ") : ""}`;
  });

  const byBotHTML = renderUsageTable("By Bot", "Bot", data.by_bot, (r) => {
    if (r.encrypted_locked) {
      return `<span class="muted">🔒 ${escHTML(r.bot_name || "encrypted bot (locked)")}</span>`;
    }
    if (r.deleted) {
      return `${escHTML(r.bot_name || "deleted bot")} <span class="badge role-disabled">Deleted</span>`;
    }
    if (r.pod_slug) {
      return `<span class="muted mono">${escHTML(r.pod_slug)}/</span>${escHTML(r.bot_name)}`;
    }
    return escHTML(r.bot_name || "unattributed");
  });

  const byPurposeHTML = renderUsageTable("By Purpose", "Purpose", data.by_purpose, (r) => {
    return escHTML(formatUsagePurpose(r.purpose));
  });

  const byDayHTML = renderUsageTable("By Day (UTC)", "Day", data.by_day, (r) => {
    return `<span class="mono">${escHTML(r.day)}</span>`;
  });

  return `${toolbar}${summary}${estNote}${byModelHTML}${byBotHTML}${byPurposeHTML}${byDayHTML}`;
}
