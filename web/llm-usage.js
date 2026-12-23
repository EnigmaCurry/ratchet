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

/**
 * Tracks active Account LLM modal tab and a monotonic request sequence counter
 * so late responses or errors from an earlier tab or range selection can never
 * overwrite newer UI state.
 */
export function createUsageRequestGuard() {
  let seq = 0;
  let activeTab = "models";
  return {
    getTab() {
      return activeTab;
    },
    setTab(tab) {
      if (tab === "usage" || tab === "shared_usage") {
        activeTab = tab;
      } else {
        activeTab = "models";
      }
      seq += 1;
      return seq;
    },
    nextRequest() {
      seq += 1;
      return seq;
    },
    isCurrent(reqSeq, expectedTab = "usage") {
      return reqSeq === seq && activeTab === expectedTab;
    },
  };
}

export function normalizeUsageRange(raw) {
  const v = String(raw || "").trim().toLowerCase();
  return USAGE_RANGES.some((r) => r.id === v) ? v : "30d";
}

export function formatUsagePurpose(purpose) {
  const key = String(purpose || "").trim();
  return USAGE_PURPOSE_LABELS[key] || key || "other";
}

export function formatUsageWindowLabel(data) {
  const from = (data && data.from) || "";
  const to = (data && data.to) || "";
  if (from && to) return `${from} to ${to} UTC`;
  if (from) return `From ${from} UTC`;
  if (to) return `Through ${to} UTC`;
  return "All recorded UTC days";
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

export function formatBudgetPeriod(period) {
  const p = String(period || "").trim().toLowerCase();
  if (p === "day") return "day";
  if (p === "month") return "month";
  return "";
}

export function formatBudgetResetTime(iso) {
  if (!iso) return "";
  const d = new Date(iso);
  if (Number.isNaN(d.getTime()) || d.getUTCFullYear() <= 1970) return "";
  const yyyy = d.getUTCFullYear();
  const mm = String(d.getUTCMonth() + 1).padStart(2, "0");
  const dd = String(d.getUTCDate()).padStart(2, "0");
  const hh = String(d.getUTCHours()).padStart(2, "0");
  const mi = String(d.getUTCMinutes()).padStart(2, "0");
  return `${yyyy}-${mm}-${dd} ${hh}:${mi} UTC`;
}

export function budgetUsageStatus(used, limit) {
  const lim = Number(limit) || 0;
  if (lim <= 0) return "none";
  const u = Math.max(0, Number(used) || 0);
  if (u >= lim) return "limit";
  if (u * 100 >= lim * 80) return "warn";
  return "ok";
}

export const MAX_GRANT_BUDGET_TOKENS = 1_000_000_000_000_000;

/**
 * Parses a Share-modal grant budget input (digits only, whole tokens).
 * Never treats invalid text (or browser badInput) as "remove budget".
 * When allowEmpty is true (initial budget on a new share), blank means
 * unlimited ({ ok: true, empty: true, limit: 0 }); when allowEmpty is false
 * (editing an existing grant), blank or "0" is refused so removing a budget
 * requires the explicit Remove Budget button.
 */
export function parseGrantBudgetInput(raw, { allowEmpty = false, badInput = false } = {}) {
  if (badInput) {
    return { ok: false, error: "Enter whole tokens as digits only (e.g. 500000)." };
  }
  const trimmed = String(raw ?? "").trim();
  if (trimmed === "") {
    if (allowEmpty) return { ok: true, empty: true, limit: 0 };
    return {
      ok: false,
      error: "Enter a positive whole number of tokens (digits only), or click Remove Budget for unlimited.",
    };
  }
  if (!/^[0-9]+$/.test(trimmed)) {
    return { ok: false, error: "Enter whole tokens as digits only (e.g. 500000)." };
  }
  const lim = Number(trimmed);
  if (!Number.isSafeInteger(lim) || lim > MAX_GRANT_BUDGET_TOKENS) {
    return { ok: false, error: `Token limit exceeds maximum (${MAX_GRANT_BUDGET_TOKENS.toLocaleString("en-US")}).` };
  }
  if (lim === 0) {
    return {
      ok: false,
      error: allowEmpty
        ? "Leave blank for unlimited, or enter a positive whole number of tokens (digits only)."
        : "Enter a positive whole number of tokens (digits only), or click Remove Budget for unlimited.",
    };
  }
  return { ok: true, empty: false, limit: lim };
}

export function formatBudgetProgressLabel(used, limit, period) {
  const lim = Number(limit) || 0;
  const per = formatBudgetPeriod(period);
  if (lim <= 0 || !per) return "Unlimited";
  const u = Math.max(0, Number(used) || 0);
  const rawPct = Math.round((u / lim) * 100);
  const pctLabel = rawPct > 999 ? "999%+" : `${rawPct}%`;
  return `${formatTokenCount(u, false)} / ${formatTokenCount(lim, false)} per ${per} (${pctLabel})`;
}

export function renderBudgetQuotaBadgeHTML(used, limit, period, resetAt = "") {
  const lim = Number(limit) || 0;
  const per = formatBudgetPeriod(period);
  if (lim <= 0 || !per) return "";
  const status = budgetUsageStatus(used, lim);
  const label = formatBudgetProgressLabel(used, lim, per);
  const reset = formatBudgetResetTime(resetAt);
  const title = reset ? `${label} · Resets ${reset}` : label;
  return `<span class="badge llm-budget-badge llm-budget-${escHTML(status)}" title="${escHTML(title)}">${escHTML(label)}</span>`;
}

export function renderBudgetPauseCardHTML(pause) {
  if (!pause || typeof pause !== "object") return "";
  const modelLabel = String(pause.model_label || "").trim() || "shared model";
  const period = formatBudgetPeriod(pause.budget_period);
  const limit = Number(pause.token_limit) || 0;
  const used = Math.max(0, Number(pause.tokens_used) || 0);
  const resetStr = formatBudgetResetTime(pause.reset_at);
  const inFlight = String(pause.pause_reason || "").trim().toLowerCase() === "in_flight";
  if (inFlight) {
    const quotaPart = limit > 0 && period
      ? ` (${formatTokenCount(used, false)} / ${formatTokenCount(limit, false)} tokens settled this ${period})`
      : "";
    const resetPart = resetStr ? ` Resets ${resetStr}.` : "";
    return `<div class="pause-banner budget-pause-banner" data-budget-pause="1" data-budget-pause-reason="in_flight">
    <span class="budget-pause-icon" aria-hidden="true">⏸</span>
    <span class="text">
      <strong>Paused — model budget held by running calls</strong> for <strong>${escHTML(modelLabel)}</strong>${escHTML(quotaPart)}.${escHTML(resetPart)}
      Other running calls are holding the remaining token budget headroom; this bot will resume automatically once they finish, or when the budget resets or is raised.
    </span>
  </div>`;
  }
  const quotaPart = limit > 0 && period
    ? ` (${formatTokenCount(used, false)} / ${formatTokenCount(limit, false)} tokens this ${period})`
    : "";
  const resetPart = resetStr ? ` Resets ${resetStr}.` : "";
  return `<div class="pause-banner budget-pause-banner" data-budget-pause="1" data-budget-pause-reason="exhausted">
    <span class="budget-pause-icon" aria-hidden="true">⏸</span>
    <span class="text">
      <strong>Paused — model budget reached</strong> for <strong>${escHTML(modelLabel)}</strong>${escHTML(quotaPart)}.${escHTML(resetPart)}
      Timers, webhooks, and monitors are held until the budget resets or is raised, or you switch this bot to another model.
    </span>
  </div>`;
}

export function formatBudgetNoticeToast(notice) {
  const n = notice && typeof notice === "object" ? notice : {};
  const who = n.grantee_username ? `@${n.grantee_username}` : (n.grantee_display_name || "A grantee");
  const mdl = n.model_label || "a shared model";
  const period = formatBudgetPeriod(n.budget_period) || "period";
  const used = formatTokenCount(n.tokens_used || 0, false);
  const lim = formatTokenCount(n.token_limit || 0, false);
  if (n.threshold === "limit") {
    const reset = formatBudgetResetTime(n.reset_at);
    return {
      level: "error",
      message: `Shared model budget reached: ${who} hit ${lim}/${period} on ${mdl}${reset ? ` (resets ${reset})` : ""}.`,
    };
  }
  return {
    level: "info",
    message: `Shared model budget at 80%: ${who} used ${used} / ${lim} this ${period} on ${mdl}.`,
  };
}

export function formatAccountLLMUsageError(err) {
  const status = err && typeof err === "object" ? Number(err.status) : 0;
  if (status === 429) {
    return "Too many usage requests. Please wait a moment and try again.";
  }
  if (status === 503) {
    return "Usage query timed out. Try a narrower date range or retry.";
  }
  const msg = err && typeof err === "object" && err.message ? String(err.message).trim() : String(err || "").trim();
  return msg || "Failed to load token usage.";
}

export function renderAccountLLMUsageErrorHTML(err) {
  return `<div class="llm-usage-error-box">
    <div class="ws-error">${escHTML(formatAccountLLMUsageError(err))}</div>
    <div class="llm-usage-error-actions">
      <button type="button" class="btn small" id="account-llm-usage-retry">Retry</button>
    </div>
  </div>`;
}

export function renderAccountLLMUsageToolbarHTML(range, windowLabel = "") {
  const selectedRange = normalizeUsageRange(range);
  const rangeOptions = USAGE_RANGES.map(
    (r) => `<option value="${escHTML(r.id)}" ${r.id === selectedRange ? "selected" : ""}>${escHTML(r.label)}</option>`
  ).join("");
  return `<div class="llm-usage-toolbar">
    <div class="llm-usage-range-wrap">
      <label for="account-llm-usage-range" class="small muted">Range</label>
      <select id="account-llm-usage-range">${rangeOptions}</select>
    </div>
    <span id="account-llm-usage-window" class="small muted">${escHTML(windowLabel)}</span>
  </div>`;
}

function renderEstimatedBadge(estimatedCalls) {
  const n = Number(estimatedCalls) || 0;
  if (n <= 0) return "";
  return `<span class="badge llm-usage-est-badge" title="Includes ${escHTML(n)} call(s) with estimated token counts">est.</span>`;
}

function renderUsageTable(title, colHeader, rows, describeLabel) {
  if (!Array.isArray(rows) || rows.length === 0) return "";
  const body = rows
    .map((r) => {
      const est = (Number(r.estimated_calls) || 0) > 0;
      const callsText = formatTokenCount(r.calls, false);
      const desc = describeLabel(r);
      const badges = Array.isArray(desc.badges) ? desc.badges.filter(Boolean) : [];
      const estBadge = renderEstimatedBadge(r.estimated_calls);
      if (estBadge) badges.push(estBadge);
      const badgesHTML = badges.length ? `<span class="llm-usage-badges">${badges.join("")}</span>` : "";
      const titleAttr = desc.title ? ` title="${escHTML(desc.title)}"` : "";
      return `<tr>
        <td class="llm-usage-label">
          <div class="llm-usage-label-cell">
            <span class="llm-usage-label-text"${titleAttr}>${desc.html}</span>${badgesHTML}
          </div>
        </td>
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
 * Renders the usage summary and breakdown tables (without the range toolbar),
 * so callers can keep the range <select> mounted across reloads and preserve
 * keyboard focus.
 */
export function renderAccountLLMUsageContentHTML(data) {
  const totals = (data && data.totals) || {};
  const calls = Number(totals.calls) || 0;
  const estCalls = Number(totals.estimated_calls) || 0;

  if (calls === 0) {
    return `<div class="llm-empty-box muted small">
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
    const plain = r.model_label || fallback;
    const badges = [];
    if (!r.unavailable) {
      if (r.shared && r.shared_by) badges.push(`<span class="badge">${escHTML(r.shared_by)}</span>`);
      else if (r.shared) badges.push(`<span class="badge">Shared</span>`);
      const quotaBadge = renderBudgetQuotaBadgeHTML(r.period_used_tokens, r.token_limit, r.budget_period, r.period_reset_at);
      if (quotaBadge) badges.push(quotaBadge);
    }
    if (r.deleted) badges.push(`<span class="badge role-disabled">Deleted</span>`);
    else if (r.unavailable) badges.push(`<span class="badge role-disabled">Unavailable</span>`);
    return { html: escHTML(plain), title: plain, badges };
  });

  const byBotHTML = renderUsageTable("By Bot", "Bot", data.by_bot, (r) => {
    if (r.encrypted_locked) {
      const plain = r.bot_name || "encrypted bot (locked)";
      return { html: `<span class="muted">🔒 ${escHTML(plain)}</span>`, title: plain, badges: [] };
    }
    if (r.deleted) {
      const plain = r.bot_name || "deleted bot";
      return { html: escHTML(plain), title: plain, badges: [`<span class="badge role-disabled">Deleted</span>`] };
    }
    if (r.pod_slug) {
      const plain = `${r.pod_slug}/${r.bot_name}`;
      return { html: `<span class="muted mono">${escHTML(r.pod_slug)}/</span>${escHTML(r.bot_name)}`, title: plain, badges: [] };
    }
    const plain = r.bot_name || "unattributed";
    return { html: escHTML(plain), title: plain, badges: [] };
  });

  const byPurposeHTML = renderUsageTable("By Purpose", "Purpose", data.by_purpose, (r) => {
    const plain = formatUsagePurpose(r.purpose);
    return { html: escHTML(plain), title: plain, badges: [] };
  });

  const byDayHTML = renderUsageTable("By Day (UTC)", "Day", data.by_day, (r) => {
    const plain = String(r.day || "");
    return { html: `<span class="mono">${escHTML(plain)}</span>`, title: plain, badges: [] };
  });

  return `${summary}${estNote}${byModelHTML}${byBotHTML}${byPurposeHTML}${byDayHTML}`;
}

/**
 * Renders the complete Account -> Models & Endpoints -> Usage panel HTML
 * (toolbar + content) from a GET /api/account/llm/usage payload.
 */
export function renderAccountLLMUsageHTML(data, opts = {}) {
  const selectedRange = normalizeUsageRange(opts.range || (data && data.range));
  const toolbar = renderAccountLLMUsageToolbarHTML(selectedRange, formatUsageWindowLabel(data));
  return `${toolbar}${renderAccountLLMUsageContentHTML(data)}`;
}

/**
 * Renders the owner's Shared Usage breakdown (per model -> per grantee ->
 * total and split by purpose; never shows grantee bot or Pod names).
 */
export function renderAccountLLMSharedUsageContentHTML(data) {
  const totals = (data && data.totals) || {};
  const calls = Number(totals.calls) || 0;
  const estCalls = Number(totals.estimated_calls) || 0;

  if (calls === 0) {
    return `<div class="llm-empty-box muted small">
      No grantee usage recorded on your shared models in this range yet. Totals are split by grantee and purpose only; grantee bot and Pod names are never shown.
    </div>`;
  }

  const summary = `<div class="llm-usage-summary">
    <div class="llm-usage-stat"><span class="small muted">Grantee tokens</span><strong class="mono">${escHTML(formatTokenCount(totals.total_tokens, estCalls > 0))}</strong></div>
    <div class="llm-usage-stat"><span class="small muted">Prompt</span><strong class="mono">${escHTML(formatTokenCount(totals.prompt_tokens, false))}</strong></div>
    <div class="llm-usage-stat"><span class="small muted">Completion</span><strong class="mono">${escHTML(formatTokenCount(totals.completion_tokens, false))}</strong></div>
    <div class="llm-usage-stat"><span class="small muted">Cached prompt</span><strong class="mono">${escHTML(formatCachedTokens(totals.cached_prompt_tokens))}</strong></div>
    <div class="llm-usage-stat"><span class="small muted">Calls</span><strong class="mono">${escHTML(formatTokenCount(calls, false))}${estCalls > 0 ? ` (${escHTML(formatTokenCount(estCalls, false))} est.)` : ""}</strong></div>
    <div class="llm-usage-stat"><span class="small muted">Duration</span><strong class="mono">${escHTML(formatDurationMS(totals.duration_ms))}</strong></div>
  </div>`;

  const note = `<div class="small muted llm-usage-note">Shows grantee usage on models you own, grouped by model, grantee, and purpose. Your own usage is excluded, and grantee bot or Pod names are never displayed.</div>`;

  const models = Array.isArray(data && data.by_model) ? data.by_model : [];
  const modelsHTML = models
    .map((m) => {
      const mTotals = m.totals || {};
      const mEst = (Number(mTotals.estimated_calls) || 0) > 0;
      const mLabel = m.model_label || "deleted model";
      const mBadges = [
        m.deleted ? `<span class="badge role-disabled">Deleted</span>` : "",
        renderEstimatedBadge(mTotals.estimated_calls),
      ].filter(Boolean).join("");
      const grantees = Array.isArray(m.grantees) ? m.grantees : [];
      const rows = grantees
        .map((g) => {
          const gTotals = g.totals || {};
          const gEst = (Number(gTotals.estimated_calls) || 0) > 0;
          const whoPlain = g.grantee_deleted
            ? "deleted user"
            : (g.grantee_display_name ? `${g.grantee_display_name} (@${g.grantee_username})` : `@${g.grantee_username}`);
          const badges = [];
          if (g.grantee_deleted) badges.push(`<span class="badge role-disabled">Deleted</span>`);
          else if (!g.grant_active) badges.push(`<span class="badge role-disabled">Revoked</span>`);
          const estBadge = renderEstimatedBadge(gTotals.estimated_calls);
          if (estBadge) badges.push(estBadge);
          const badgesHTML = badges.length ? `<span class="llm-usage-badges">${badges.join("")}</span>` : "";

          const budgetHTML = g.grant_active && (Number(g.token_limit) || 0) > 0
            ? renderBudgetQuotaBadgeHTML(g.period_used_tokens, g.token_limit, g.budget_period, g.period_reset_at)
            : `<span class="small muted">${g.grant_active ? "Unlimited" : "—"}</span>`;

          const purposes = Array.isArray(g.by_purpose) ? g.by_purpose : [];
          const purposeHTML = purposes.length
            ? `<div class="llm-purpose-chips">${purposes
                .map((p) => `<span class="badge llm-purpose-chip">${escHTML(formatUsagePurpose(p.purpose))}: <span class="mono">${escHTML(formatTokenCount(p.total_tokens, (Number(p.estimated_calls) || 0) > 0))}</span></span>`)
                .join("")}</div>`
            : `<span class="small muted">—</span>`;

          return `<tr>
            <td class="llm-usage-label">
              <div class="llm-usage-label-cell">
                <span class="llm-usage-label-text" title="${escHTML(whoPlain)}">${escHTML(whoPlain)}</span>${badgesHTML}
              </div>
            </td>
            <td>${budgetHTML}</td>
            <td class="mono num">${escHTML(formatTokenCount(gTotals.calls, false))}</td>
            <td class="mono num"><strong>${escHTML(formatTokenCount(gTotals.total_tokens, gEst))}</strong></td>
            <td class="llm-purpose-cell">${purposeHTML}</td>
            <td class="mono num">${escHTML(formatDurationMS(gTotals.duration_ms))}</td>
          </tr>`;
        })
        .join("");

      const mCalls = Number(mTotals.calls) || 0;
      return `<div class="llm-usage-section llm-shared-model-card">
        <div class="llm-shared-model-head">
          <div class="llm-usage-label-cell">
            <strong class="llm-usage-label-text" title="${escHTML(mLabel)}">${escHTML(mLabel)}</strong>
            ${mBadges ? `<span class="llm-usage-badges">${mBadges}</span>` : ""}
          </div>
          <span class="small muted mono">${escHTML(formatTokenCount(mTotals.total_tokens, mEst))} tokens · ${escHTML(formatTokenCount(mCalls, false))} ${mCalls === 1 ? "call" : "calls"}</span>
        </div>
        <div class="llm-usage-table-wrap">
          <table class="llm-usage-table">
            <thead>
              <tr>
                <th>Grantee</th>
                <th>Current Budget</th>
                <th class="num">Calls</th>
                <th class="num">Total</th>
                <th>By Purpose</th>
                <th class="num">Duration</th>
              </tr>
            </thead>
            <tbody>${rows}</tbody>
          </table>
        </div>
      </div>`;
    })
    .join("");

  const byPurposeHTML = renderUsageTable("All Grantees by Purpose", "Purpose", data.by_purpose, (r) => {
    const plain = formatUsagePurpose(r.purpose);
    return { html: escHTML(plain), title: plain, badges: [] };
  });

  const byDayHTML = renderUsageTable("All Grantees by Day (UTC)", "Day", data.by_day, (r) => {
    const plain = String(r.day || "");
    return { html: `<span class="mono">${escHTML(plain)}</span>`, title: plain, badges: [] };
  });

  return `${summary}${note}${modelsHTML}${byPurposeHTML}${byDayHTML}`;
}

export function renderAccountLLMSharedUsageHTML(data, opts = {}) {
  const selectedRange = normalizeUsageRange(opts.range || (data && data.range));
  const toolbar = renderAccountLLMUsageToolbarHTML(selectedRange, formatUsageWindowLabel(data));
  return `${toolbar}${renderAccountLLMSharedUsageContentHTML(data)}`;
}
