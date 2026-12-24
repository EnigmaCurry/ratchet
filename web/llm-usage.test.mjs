import test from "node:test";
import assert from "node:assert/strict";
import { readFileSync } from "node:fs";
import { dirname, join } from "node:path";
import { fileURLToPath } from "node:url";
import vm from "node:vm";
import {
  budgetUsageStatus,
  createUsageRequestGuard,
  formatAccountLLMUsageError,
  formatBudgetNoticeToast,
  formatBudgetProgressLabel,
  formatBudgetResetTime,
  formatTokenCount,
  formatCachedTokens,
  formatDurationMS,
  formatUsagePurpose,
  formatUsageWindowLabel,
  normalizeUsageRange,
  parseGrantBudgetInput,
  renderAccountLLMSharedUsageHTML,
  renderAccountLLMUsageErrorHTML,
  renderAccountLLMUsageHTML,
  renderBudgetPauseCardHTML,
  renderBudgetQuotaBadgeHTML,
} from "./llm-usage.js";

test("formatters handle exact, estimated, unknown cached vs zero cached, and durations", () => {
  assert.equal(formatTokenCount(12345, false), "12,345");
  assert.equal(formatTokenCount(12345, true), "~12,345");
  assert.equal(formatCachedTokens(null), "—");
  assert.equal(formatCachedTokens(undefined), "—");
  assert.equal(formatCachedTokens(0), "0");
  assert.equal(formatCachedTokens(900), "900");
  assert.equal(formatDurationMS(450), "450ms");
  assert.equal(formatDurationMS(1500), "1.5s");
  assert.equal(formatDurationMS(125000), "2m 5s");
  assert.equal(formatUsagePurpose("task_title"), "Task title");
  assert.equal(formatUsagePurpose("tts_text"), "TTS summary");
  assert.equal(normalizeUsageRange("month"), "month");
  assert.equal(normalizeUsageRange("bogus"), "30d");
  assert.equal(formatUsageWindowLabel({ from: "2026-12-01", to: "2026-12-22" }), "2026-12-01 to 2026-12-22 UTC");
  assert.equal(formatUsageWindowLabel({ from: "2026-12-01" }), "From 2026-12-01 UTC");
  assert.equal(formatUsageWindowLabel({}), "All recorded UTC days");
});

test("renderAccountLLMUsageHTML renders empty state cleanly", () => {
  const html = renderAccountLLMUsageHTML({
    range: "7d",
    from: "2026-12-16",
    to: "2026-12-22",
    totals: { calls: 0 },
    by_model: [],
    by_bot: [],
    by_purpose: [],
    by_day: [],
  });
  assert.match(html, /No recorded model calls in this range yet/);
  assert.match(html, /2026-12-16 to 2026-12-22 UTC/);
});

test("renderAccountLLMUsageHTML suppresses Shared badge on unavailable rows, keeps badges outside ellipsis with title tooltips, and escapes HTML", () => {
  const longModelName = "Extremely Long Model Display Name That Would Clip Badges Without Flex Wrapping";
  const html = renderAccountLLMUsageHTML({
    range: "30d",
    from: "2026-11-23",
    to: "2026-12-22",
    totals: {
      calls: 4,
      estimated_calls: 2,
      prompt_tokens: 1700,
      completion_tokens: 350,
      total_tokens: 2050,
      cached_prompt_tokens: 600,
      cached_reported_calls: 1,
      duration_ms: 2650,
    },
    by_model: [
      {
        llm_model_id: "m1",
        model_label: "Shared <Qwen>",
        shared: true,
        shared_by: "@admin",
        calls: 2,
        estimated_calls: 0,
        prompt_tokens: 1000,
        completion_tokens: 200,
        total_tokens: 1200,
        cached_prompt_tokens: 600,
        duration_ms: 1800,
      },
      {
        llm_model_id: "m2",
        model_label: "unavailable model",
        // Even if a stale/mock payload sets shared:true alongside unavailable:true,
        // the UI must NEVER render a Shared badge on an unavailable row (B1).
        shared: true,
        shared_by: "@admin",
        unavailable: true,
        calls: 1,
        estimated_calls: 0,
        prompt_tokens: 200,
        completion_tokens: 50,
        total_tokens: 250,
        cached_prompt_tokens: null,
        duration_ms: 250,
      },
      {
        llm_model_id: "m3",
        model_label: longModelName,
        calls: 1,
        estimated_calls: 1,
        prompt_tokens: 500,
        completion_tokens: 100,
        total_tokens: 600,
        cached_prompt_tokens: null,
        duration_ms: 600,
      },
      {
        llm_model_id: "m4",
        model_label: "deleted model",
        deleted: true,
        calls: 1,
        estimated_calls: 1,
        prompt_tokens: 100,
        completion_tokens: 20,
        total_tokens: 120,
        cached_prompt_tokens: null,
        duration_ms: 100,
      },
    ],
    by_bot: [
      {
        bot_id: "b1",
        bot_name: "Coder",
        pod_slug: "dev",
        calls: 2,
        estimated_calls: 1,
        prompt_tokens: 1000,
        completion_tokens: 200,
        total_tokens: 1200,
        cached_prompt_tokens: 600,
        duration_ms: 1800,
      },
      {
        bot_id: "b2",
        bot_name: "encrypted bot (locked)",
        encrypted_locked: true,
        calls: 1,
        estimated_calls: 1,
        prompt_tokens: 500,
        completion_tokens: 100,
        total_tokens: 600,
        cached_prompt_tokens: null,
        duration_ms: 600,
      },
    ],
    by_purpose: [
      { purpose: "turn", calls: 2, estimated_calls: 0, prompt_tokens: 1000, completion_tokens: 200, total_tokens: 1200, cached_prompt_tokens: 600, duration_ms: 1800 },
      { purpose: "compaction", calls: 1, estimated_calls: 1, prompt_tokens: 500, completion_tokens: 100, total_tokens: 600, cached_prompt_tokens: null, duration_ms: 600 },
    ],
    by_day: [
      { day: "2026-12-22", calls: 4, estimated_calls: 2, prompt_tokens: 1700, completion_tokens: 350, total_tokens: 2050, cached_prompt_tokens: 600, duration_ms: 2650 },
    ],
  });

  // HTML escaping & active shared model badge.
  assert.match(html, /Shared &lt;Qwen&gt;/);
  assert.doesNotMatch(html, /<Qwen>/);
  assert.match(html, /@admin/);

  // B1: unavailable model row has Unavailable badge and NO Shared badge.
  const unavailRow = html.match(/<tr>(?:(?!<\/tr>)[\s\S])*?unavailable model(?:(?!<\/tr>)[\s\S])*?<\/tr>/);
  assert.ok(unavailRow, "expected unavailable model table row");
  assert.match(unavailRow[0], /Unavailable/);
  assert.doesNotMatch(unavailRow[0], />Shared</);
  assert.doesNotMatch(unavailRow[0], /@admin/);

  // B2: label text lives in inner span with title tooltip; badges sit in separate sibling span.
  assert.match(html, new RegExp(`<span class="llm-usage-label-text" title="${longModelName}">${longModelName}</span><span class="llm-usage-badges">`));
  assert.match(html, /<span class="llm-usage-label-text" title="dev\/Coder">/);
  assert.match(html, /deleted model/);
  assert.match(html, /Deleted/);
  assert.match(html, /encrypted bot \(locked\)/);
  assert.match(html, /llm-usage-est-badge/);
  assert.match(html, /~600/);
  assert.match(html, /~2,050/);
  assert.match(html, />—</);
  assert.match(html, /By Model/);
  assert.match(html, /By Bot/);
  assert.match(html, /By Purpose/);
  assert.match(html, /By Day \(UTC\)/);
});

test("createUsageRequestGuard blocks late responses/errors after tab switches or newer range requests (B3)", () => {
  const guard = createUsageRequestGuard();
  assert.equal(guard.getTab(), "models");

  // Switch to Usage and start request 1 (e.g. range=30d).
  guard.setTab("usage");
  const req1 = guard.nextRequest();
  assert.equal(guard.isCurrent(req1, "usage"), true);

  // User changes range to 7d -> request 2 starts, invalidating request 1.
  const req2 = guard.nextRequest();
  assert.equal(guard.isCurrent(req1, "usage"), false);
  assert.equal(guard.isCurrent(req2, "usage"), true);

  // User switches back to Models & Endpoints while request 2 is still in flight;
  // when request 2 rejects late, the catch guard must ignore it!
  guard.setTab("models");
  assert.equal(guard.isCurrent(req2, "usage"), false);
  assert.equal(guard.isCurrent(req2, "models"), false);

  const modelsReq = guard.nextRequest();
  assert.equal(guard.isCurrent(modelsReq, "models"), true);
});

test("formatAccountLLMUsageError and renderAccountLLMUsageErrorHTML handle 429, 503, and Retry button", () => {
  const e429 = Object.assign(new Error("raw 429"), { status: 429 });
  const e503 = Object.assign(new Error("raw 503"), { status: 503 });
  assert.match(formatAccountLLMUsageError(e429), /Too many usage requests/);
  assert.match(formatAccountLLMUsageError(e503), /timed out/i);

  const html = renderAccountLLMUsageErrorHTML(e503);
  assert.match(html, /Usage query timed out/);
  assert.match(html, /id="account-llm-usage-retry"/);
  assert.match(html, />Retry</);

  const xssHtml = renderAccountLLMUsageErrorHTML(new Error("<img src=x onerror=1>"));
  assert.doesNotMatch(xssHtml, /<img/);
  assert.match(xssHtml, /&lt;img/);
});

test("budget status, pause card, notice toast, and owner shared-usage view render cleanly without leaks", () => {
  assert.equal(budgetUsageStatus(500, 0), "none");
  assert.equal(budgetUsageStatus(799, 1000), "ok");
  assert.equal(budgetUsageStatus(800, 1000), "warn");
  assert.equal(budgetUsageStatus(1000, 1000), "limit");
  assert.equal(formatBudgetProgressLabel(500, 1000, "day"), "500 / 1,000 per day (50%)");
  assert.equal(formatBudgetProgressLabel(12635, 200, "day"), "12,635 / 200 per day (999%+)");
  assert.equal(formatBudgetProgressLabel(0, 0, ""), "Unlimited");
  assert.equal(formatBudgetResetTime("2026-06-11T00:00:00Z"), "2026-06-11 00:00 UTC");

  // D2: parseGrantBudgetInput refuses invalid/badInput/empty-on-edit and never silently clears to 0.
  assert.deepEqual(parseGrantBudgetInput("500000"), { ok: true, empty: false, limit: 500000 });
  assert.equal(parseGrantBudgetInput("500k").ok, false);
  assert.equal(parseGrantBudgetInput("abc").ok, false);
  assert.equal(parseGrantBudgetInput("-500").ok, false);
  assert.equal(parseGrantBudgetInput("1.5").ok, false);
  assert.equal(parseGrantBudgetInput("0").ok, false);
  assert.equal(parseGrantBudgetInput("").ok, false);
  assert.equal(parseGrantBudgetInput("", { badInput: true }).ok, false);
  assert.equal(parseGrantBudgetInput("", { allowEmpty: true, badInput: true }).ok, false);
  assert.deepEqual(parseGrantBudgetInput("", { allowEmpty: true }), { ok: true, empty: true, limit: 0 });
  assert.equal(parseGrantBudgetInput("0", { allowEmpty: true }).ok, false);
  assert.equal(parseGrantBudgetInput("1000000000000001").ok, false);
  assert.deepEqual(parseGrantBudgetInput("1000000000000000"), { ok: true, empty: false, limit: 1000000000000000 });

  const card = renderBudgetPauseCardHTML({
    model_label: "Shared <Qwen>",
    budget_period: "day",
    token_limit: 1000,
    tokens_used: 1050,
    reset_at: "2026-06-11T00:00:00Z",
  });
  assert.match(card, /Paused — model budget reached/);
  assert.match(card, /Shared &lt;Qwen&gt;/);
  assert.doesNotMatch(card, /<Qwen>/);
  assert.match(card, /1,050 \/ 1,000 tokens this day/);
  assert.match(card, /2026-06-11 00:00 UTC/);

  const inFlightCard = renderBudgetPauseCardHTML({
    model_label: "Shared Qwen",
    pause_reason: "in_flight",
    budget_period: "day",
    token_limit: 300,
    tokens_used: 0,
    reset_at: "2026-06-11T00:00:00Z",
  });
  assert.match(inFlightCard, /Paused — model budget held by running calls/);
  assert.doesNotMatch(inFlightCard, /model budget reached/);
  assert.match(inFlightCard, /0 \/ 300 tokens settled this day/);
  assert.match(inFlightCard, /data-budget-pause-reason="in_flight"/);

  const warnToast = formatBudgetNoticeToast({
    grantee_username: "alice",
    model_label: "Qwen",
    budget_period: "day",
    threshold: "warn80",
    tokens_used: 850,
    token_limit: 1000,
  });
  assert.equal(warnToast.level, "info");
  assert.match(warnToast.message, /80%/);
  assert.match(warnToast.message, /@alice/);

  const limToast = formatBudgetNoticeToast({
    grantee_username: "alice",
    model_label: "Qwen",
    budget_period: "month",
    threshold: "limit",
    tokens_used: 2000,
    token_limit: 2000,
    reset_at: "2026-07-01T00:00:00Z",
  });
  assert.equal(limToast.level, "error");
  assert.match(limToast.message, /budget reached/);
  assert.match(limToast.message, /2026-07-01 00:00 UTC/);

  const guard = createUsageRequestGuard();
  guard.setTab("shared_usage");
  const req = guard.nextRequest();
  assert.equal(guard.isCurrent(req, "shared_usage"), true);
  assert.equal(guard.isCurrent(req, "usage"), false);

  const sharedHTML = renderAccountLLMSharedUsageHTML({
    range: "30d",
    from: "2026-05-12",
    to: "2026-06-10",
    totals: { calls: 3, estimated_calls: 1, prompt_tokens: 1200, completion_tokens: 300, total_tokens: 1500, duration_ms: 2100 },
    by_model: [
      {
        llm_model_id: "m1",
        model_label: "Shared <Qwen>",
        totals: { calls: 3, estimated_calls: 1, prompt_tokens: 1200, completion_tokens: 300, total_tokens: 1500, duration_ms: 2100 },
        grantees: [
          {
            grantee_user_id: "u1",
            grantee_username: "alice",
            grantee_display_name: "Alice",
            grant_active: true,
            token_limit: 2000,
            budget_period: "day",
            period_used_tokens: 1700,
            period_reset_at: "2026-06-11T00:00:00Z",
            totals: { calls: 2, estimated_calls: 0, prompt_tokens: 900, completion_tokens: 200, total_tokens: 1100, duration_ms: 1500 },
            by_purpose: [
              { purpose: "turn", calls: 1, total_tokens: 800 },
              { purpose: "compaction", calls: 1, total_tokens: 300 },
            ],
          },
          {
            grantee_user_id: "u2",
            grantee_username: "bob",
            grant_active: false,
            totals: { calls: 1, estimated_calls: 1, prompt_tokens: 300, completion_tokens: 100, total_tokens: 400, duration_ms: 600 },
            by_purpose: [{ purpose: "vision", calls: 1, estimated_calls: 1, total_tokens: 400 }],
          },
        ],
      },
    ],
    by_purpose: [{ purpose: "turn", calls: 1, prompt_tokens: 600, completion_tokens: 200, total_tokens: 800, duration_ms: 1000 }],
    by_day: [{ day: "2026-06-10", calls: 3, prompt_tokens: 1200, completion_tokens: 300, total_tokens: 1500, duration_ms: 2100 }],
  });
  assert.match(sharedHTML, /Shared &lt;Qwen&gt;/);
  assert.match(sharedHTML, /Alice \(@alice\)/);
  assert.match(sharedHTML, /1,700 \/ 2,000 per day \(85%\)/);
  assert.match(sharedHTML, /llm-budget-warn/);
  assert.match(sharedHTML, /Bot turn:/);
  assert.match(sharedHTML, /Compaction:/);
  assert.match(sharedHTML, /Revoked/);
  assert.match(sharedHTML, /~400/);
  assert.match(sharedHTML, /1,500 tokens · 3 calls/);

  const singleCallHTML = renderAccountLLMSharedUsageHTML({
    range: "30d",
    totals: { calls: 1, estimated_calls: 0, prompt_tokens: 100, completion_tokens: 50, total_tokens: 150, duration_ms: 50 },
    by_model: [{
      llm_model_id: "m-one",
      model_label: "Single Call Model",
      totals: { calls: 1, estimated_calls: 0, prompt_tokens: 100, completion_tokens: 50, total_tokens: 150, duration_ms: 50 },
      grantees: [],
    }],
  });
  assert.match(singleCallHTML, /150 tokens · 1 call</);
  assert.doesNotMatch(singleCallHTML, /1 calls/);
});

// Harness running the real Share modal functions from web/app.js in a minimal
// DOM capable of tracking node identity, focus, selectionStart/selectionEnd,
// and in-place row reconciliation.
function createShareModalHarness(initialGrants, initialUsers) {
  const here = dirname(fileURLToPath(import.meta.url));
  const appJS = readFileSync(join(here, "app.js"), "utf8");
  const start = appJS.indexOf("function openLLMModelSharingModal(");
  const end = appJS.indexOf("async function confirmAccountLLMDelete(");
  assert.ok(start >= 0 && end > start, "could not locate Share modal functions in web/app.js");
  const slice = appJS.slice(start, end);

  function parseAttrs(raw) {
    const attrs = {};
    const re = /([a-zA-Z0-9_:-]+)(?:\s*=\s*(?:"([^"]*)"|'([^']*)'|([^\s"'>]+)))?/g;
    let m;
    while ((m = re.exec(raw))) {
      attrs[m[1]] = m[2] !== undefined ? m[2] : (m[3] !== undefined ? m[3] : (m[4] !== undefined ? m[4] : ""));
    }
    return attrs;
  }

  let focusedEl = null;
  let bodyEl = null;

  class El {
    constructor(tag, attrs = {}, parent = null) {
      this.tagName = tag.toUpperCase();
      this.attrs = { ...attrs };
      this.parent = parent;
      this.children = [];
      this.listeners = {};
      this._text = "";
      this._rawHTML = "";
      this._disabled = false;
      this.checked = "checked" in attrs;
      this._value = attrs.value !== undefined ? attrs.value : "";
      this.selectionStart = 0;
      this.selectionEnd = 0;
      this.hidden = "hidden" in attrs;
      this.validity = { badInput: false };
      this.classList = {
        toggle: (cls, force) => {
          const set = new Set(String(this.attrs.class || "").split(/\s+/).filter(Boolean));
          if (force === undefined ? !set.has(cls) : Boolean(force)) set.add(cls);
          else set.delete(cls);
          this.attrs.class = Array.from(set).join(" ");
        },
        contains: (cls) => String(this.attrs.class || "").split(/\s+/).includes(cls),
      };
    }
    get id() { return this.attrs.id || ""; }
    get dataset() {
      const out = {};
      for (const [k, v] of Object.entries(this.attrs)) {
        if (!k.startsWith("data-")) continue;
        out[k.slice(5).replace(/-([a-z])/g, (_, c) => c.toUpperCase())] = v;
      }
      return out;
    }
    get value() { return this._value; }
    set value(v) {
      this._value = String(v ?? "");
      this.selectionStart = 0;
      this.selectionEnd = 0;
    }
    setSelectionRange(start, end) {
      this.selectionStart = start;
      this.selectionEnd = end;
    }
    get disabled() { return this._disabled; }
    set disabled(v) {
      this._disabled = Boolean(v);
      if (this._disabled && focusedEl === this) focusedEl = bodyEl;
    }
    focus() { if (!this._disabled) focusedEl = this; }
    contains(node) {
      let cur = node;
      while (cur) {
        if (cur === this) return true;
        cur = cur.parent;
      }
      return false;
    }
    get firstElementChild() { return this.children[0] || null; }
    get nextElementSibling() {
      if (!this.parent) return null;
      const idx = this.parent.children.indexOf(this);
      return idx >= 0 ? (this.parent.children[idx + 1] || null) : null;
    }
    appendChild(child) {
      if (!child) return child;
      if (child.parent) child.remove();
      child.parent = this;
      this.children.push(child);
      return child;
    }
    insertBefore(child, ref) {
      if (!child) return child;
      if (child.parent) child.remove();
      child.parent = this;
      const idx = ref ? this.children.indexOf(ref) : -1;
      if (idx >= 0) this.children.splice(idx, 0, child);
      else this.children.push(child);
      return child;
    }
    remove() {
      if (focusedEl && this.contains(focusedEl)) focusedEl = bodyEl;
      if (!this.parent) return;
      const idx = this.parent.children.indexOf(this);
      if (idx >= 0) this.parent.children.splice(idx, 1);
      this.parent = null;
    }
    setAttribute(k, v) {
      this.attrs[k] = String(v);
      if (k === "value") this.value = String(v);
      if (k === "hidden") this.hidden = true;
    }
    removeAttribute(k) {
      delete this.attrs[k];
      if (k === "hidden") this.hidden = false;
    }
    getAttribute(k) { return this.attrs[k] ?? null; }
    addEventListener(ev, fn) { (this.listeners[ev] ||= []).push(fn); }
    dispatch(ev) { for (const fn of this.listeners[ev] || []) fn({ target: this, preventDefault() {} }); }
    get textContent() { return this._text; }
    set textContent(v) { this._text = String(v ?? ""); this.children = []; this._rawHTML = this._text; }
    get innerHTML() { return this._rawHTML; }
    set innerHTML(html) {
      if (focusedEl && this.contains(focusedEl) && focusedEl !== this) focusedEl = bodyEl;
      this._rawHTML = String(html ?? "");
      this.children = parseHTML(this._rawHTML, this);
    }
    matches(sel) {
      sel = sel.trim();
      if (sel.startsWith("#")) return this.id === sel.slice(1);
      if (sel.startsWith(".")) return this.classList.contains(sel.slice(1));
      const m = sel.match(/^([a-zA-Z0-9_-]*)\[([a-zA-Z0-9_-]+)(?:="([^"]*)")?\]$/);
      if (m) {
        if (m[1] && this.tagName !== m[1].toUpperCase()) return false;
        if (!(m[2] in this.attrs)) return false;
        if (m[3] !== undefined) return this.attrs[m[2]] === m[3];
        return true;
      }
      return this.tagName === sel.toUpperCase();
    }
    closest(sel) {
      let cur = this;
      while (cur) {
        if (cur.matches(sel)) return cur;
        cur = cur.parent;
      }
      return null;
    }
    querySelectorAll(sel) {
      const out = [];
      const walk = (n) => {
        for (const c of n.children) {
          if (c.matches(sel)) out.push(c);
          walk(c);
        }
      };
      walk(this);
      return out;
    }
    querySelector(sel) { return this.querySelectorAll(sel)[0] || null; }
  }

  const VOID = new Set(["input", "br", "hr", "img", "meta", "link"]);
  function parseHTML(html, rootParent) {
    const roots = [];
    const stack = [{ el: rootParent, list: roots }];
    const re = /<(\/?)([a-zA-Z0-9-]+)([^>]*)>|([^<]+)/g;
    let m;
    while ((m = re.exec(html))) {
      if (m[4] !== undefined) {
        const top = stack[stack.length - 1];
        if (top && top.el) top.el._text += m[4];
        continue;
      }
      const closing = m[1] === "/";
      const tag = m[2].toLowerCase();
      const rawAttrs = m[3] || "";
      if (closing) {
        for (let i = stack.length - 1; i >= 1; i--) {
          if (stack[i].el.tagName === tag.toUpperCase()) { stack.length = i; break; }
        }
        continue;
      }
      const top = stack[stack.length - 1];
      const el = new El(tag, parseAttrs(rawAttrs), top.el);
      top.list.push(el);
      if (!VOID.has(tag) && !rawAttrs.trim().endsWith("/")) stack.push({ el, list: el.children });
    }
    const fixSelects = (list) => {
      for (const el of list) {
        if (el.tagName === "SELECT") {
          const opt = el.querySelector("option[selected]") || el.querySelector("option");
          if (opt) el._value = opt.value;
        }
        fixSelects(el.children);
      }
    };
    fixSelects(roots);
    return roots;
  }

  bodyEl = new El("body");
  focusedEl = bodyEl;
  const modalRoot = new El("div", { id: "modal-root" });
  let activeModal = null;
  const apiCalls = [];
  const state = {
    grantsResp: { grants: initialGrants, users: initialUsers },
    nextGetError: null,
  };

  const sb = {
    console,
    document: {
      body: bodyEl,
      createElement: (tag) => new El(tag),
      get activeElement() { return focusedEl || bodyEl; },
    },
    CSS: { escape: (s) => String(s) },
    $: (sel) => (sel === "#modal-root" ? modalRoot : null),
    esc: (s) => String(s ?? "").replace(/&/g, "&amp;").replace(/</g, "&lt;").replace(/>/g, "&gt;"),
    escAttr: (s) => String(s ?? "").replace(/&/g, "&amp;").replace(/"/g, "&quot;").replace(/</g, "&lt;"),
    fmtDate: () => "Dec 24",
    toast: () => {},
    confirm: () => true,
    formatShareAllToast: () => "Shared",
    parseGrantBudgetInput,
    renderBudgetQuotaBadgeHTML,
    accountLLMCache: { models: [{ id: "m1", display_name: "Model Primary", model_id: "qwen" }] },
    refreshAccountLLMCache: async () => sb.accountLLMCache,
    resolveModalElement: () => activeModal,
    isActiveModalElement: (el) => Boolean(el && activeModal),
    openModal: (_title, html, opts = {}) => {
      const modal = new El("div", { class: "modal" }, modalRoot);
      const mb = new El("div", { class: "modal-body" }, modal);
      const foot = new El("div", { class: "modal-foot" }, modal);
      const backBtn = new El("button", { type: "button", "data-action": "open-account-llm" }, foot);
      foot.children.push(backBtn);
      mb.innerHTML = html;
      modal.children.push(mb, foot);
      modalRoot.children = [modal];
      activeModal = modal;
      if (opts.onMount) opts.onMount(modalRoot, modal);
    },
    api: async (url, opts = {}) => {
      const method = opts.method || "GET";
      apiCalls.push({ url, method, body: opts.body || null });
      if (url.endsWith("/grants") && method === "GET") {
        if (state.nextGetError) {
          const err = state.nextGetError;
          state.nextGetError = null;
          throw err;
        }
        return state.grantsResp;
      }
      return { ok: true };
    },
  };
  vm.createContext(sb);
  vm.runInContext(slice, sb);

  return {
    sb,
    state,
    apiCalls,
    get modal() { return activeModal; },
    get activeElement() { return focusedEl; },
    get body() { return bodyEl; },
  };
}

test("Share dialog keeps half-typed value and caret under live update while updating untouched fields", async () => {
  const h = createShareModalHarness(
    [
      { grantee_user_id: "u-bob", grantee_username: "bob", grantee_display_name: "Bob", bot_count: 1, token_limit: 5555, budget_period: "day", period_used_tokens: 100, created_at: "2026-06-10T00:00:00Z" },
      { grantee_user_id: "u-charlie", grantee_username: "charlie", grantee_display_name: "Charlie", bot_count: 1, token_limit: 4444, budget_period: "day", period_used_tokens: 50, created_at: "2026-06-10T00:00:00Z" },
    ],
    [{ id: "u-dave", username: "dave", display_name: "Dave" }],
  );
  h.sb.openLLMModelSharingModal("m1");
  await new Promise((r) => setImmediate(r));

  const bobInput = h.modal.querySelector('[data-budget-limit-for="u-bob"]');
  const charlieInput = h.modal.querySelector('[data-budget-limit-for="u-charlie"]');
  const charliePer = h.modal.querySelector('[data-budget-period-for="u-charlie"]');
  const newBudgetInput = h.modal.querySelector("#llm-share-new-budget-limit");

  // User types "777" in Bob's input with caret at 2, and starts typing an Initial budget.
  bobInput.focus();
  bobInput.value = "777";
  bobInput.dispatch("input");
  bobInput.setSelectionRange(2, 2);
  newBudgetInput.value = "123";
  newBudgetInput.dispatch("input");

  // Live update from another tab: Bob changed to 6666, Charlie changed to 8888/month.
  h.state.grantsResp = {
    grants: [
      { grantee_user_id: "u-bob", grantee_username: "bob", grantee_display_name: "Bob", bot_count: 1, token_limit: 6666, budget_period: "day", period_used_tokens: 100, created_at: "2026-06-10T00:00:00Z" },
      { grantee_user_id: "u-charlie", grantee_username: "charlie", grantee_display_name: "Charlie", bot_count: 2, token_limit: 8888, budget_period: "month", period_used_tokens: 200, created_at: "2026-06-10T00:00:00Z" },
    ],
    users: [{ id: "u-dave", username: "dave", display_name: "Dave" }],
  };
  await h.sb.reloadLLMModelSharingModalBody("m1");

  assert.strictEqual(h.modal.querySelector('[data-budget-limit-for="u-bob"]'), bobInput, "Bob input stays in place");
  assert.equal(bobInput.value, "777", "unsaved half-typed value preserved");
  assert.equal(bobInput.selectionStart, 2, "caret start preserved");
  assert.equal(bobInput.selectionEnd, 2, "caret end preserved");
  assert.strictEqual(h.activeElement, bobInput, "focus stays on Bob input");
  assert.equal(charlieInput.value, "8888", "untouched limit takes server value");
  assert.equal(charliePer.value, "month", "untouched period takes server value");
  assert.equal(newBudgetInput.value, "123", "unsaved Initial budget draft preserved");
});

test("Share dialog keeps unsaved row text with notice and refuses save when grant is revoked elsewhere", async () => {
  const h = createShareModalHarness(
    [
      { grantee_user_id: "u-bob", grantee_username: "bob", grantee_display_name: "Bob", bot_count: 1, token_limit: 5000, budget_period: "day", period_used_tokens: 100, created_at: "2026-06-10T00:00:00Z" },
      { grantee_user_id: "u-charlie", grantee_username: "charlie", grantee_display_name: "Charlie", bot_count: 1, token_limit: 3000, budget_period: "day", period_used_tokens: 0, created_at: "2026-06-10T00:00:00Z" },
    ],
    [],
  );
  h.sb.openLLMModelSharingModal("m1");
  await new Promise((r) => setImmediate(r));

  const bobInput = h.modal.querySelector('[data-budget-limit-for="u-bob"]');
  bobInput.focus();
  bobInput.value = "9999";
  bobInput.dispatch("input");
  bobInput.setSelectionRange(3, 3);

  // Another admin revokes BOTH Bob (being edited) and Charlie (untouched).
  h.state.grantsResp = {
    grants: [],
    users: [
      { id: "u-bob", username: "bob", display_name: "Bob" },
      { id: "u-charlie", username: "charlie", display_name: "Charlie" },
    ],
  };
  await h.sb.reloadLLMModelSharingModalBody("m1");

  // Untouched Charlie row is removed; edited Bob row stays with text, caret, and notice.
  assert.equal(h.modal.querySelector('[data-grant-user-id="u-charlie"]'), null, "untouched revoked row removed");
  const bobRow = h.modal.querySelector('[data-grant-user-id="u-bob"]');
  assert.ok(bobRow && bobRow.dataset.grantRemoved === "1", "edited revoked row kept and marked removed");
  assert.equal(bobInput.value, "9999", "unsaved text preserved");
  assert.equal(bobInput.selectionStart, 3, "caret preserved");
  const errEl = bobRow.querySelector('[data-budget-error-for="u-bob"]');
  assert.equal(errEl.hidden, false);
  assert.match(errEl.textContent, /no longer exists/i);
  assert.equal(h.modal.querySelector("#llm-share-grants-heading").textContent, "Shared With (0)");

  // Clicking Save Budget refuses truthfully with 0 PUTs and keeps text visible.
  const saveBtn = bobRow.querySelector('[data-llm-save-budget="u-bob"]');
  saveBtn.dispatch("click");
  await new Promise((r) => setImmediate(r));
  assert.equal(h.apiCalls.filter((c) => c.method === "PUT").length, 0, "no PUT sent for revoked grant");
  assert.equal(errEl.hidden, false);
  assert.match(errEl.textContent, /no longer exists/i);
  assert.equal(bobInput.value, "9999");

  // If the user re-shares with Bob, Bob's row reactivates in place with their draft text still intact.
  h.state.grantsResp = {
    grants: [
      { grantee_user_id: "u-bob", grantee_username: "bob", grantee_display_name: "Bob", bot_count: 1, token_limit: 0, budget_period: "", period_used_tokens: 0, created_at: "2026-06-10T00:00:00Z" },
    ],
    users: [{ id: "u-charlie", username: "charlie", display_name: "Charlie" }],
  };
  await h.sb.reloadLLMModelSharingModalBody("m1");
  assert.ok(!bobRow.dataset.grantRemoved, "re-shared row clears removed flag");
  assert.equal(errEl.hidden, true, "removed notice cleared once re-shared");
  assert.equal(bobInput.value, "9999", "draft text still kept after re-share");
  assert.ok(bobRow.querySelector('[data-llm-revoke-user="u-bob"]'), "Revoke button restored");
});

test("Share dialog shows Retry on GET /grants failure after mutation and reloads without losing the dialog", async () => {
  const h = createShareModalHarness(
    [
      { grantee_user_id: "u-bob", grantee_username: "bob", grantee_display_name: "Bob", bot_count: 1, token_limit: 5000, budget_period: "day", period_used_tokens: 100, created_at: "2026-06-10T00:00:00Z" },
    ],
    [],
  );
  h.sb.openLLMModelSharingModal("m1");
  await new Promise((r) => setImmediate(r));

  const modalBefore = h.modal;
  const bobInput = h.modal.querySelector('[data-budget-limit-for="u-bob"]');
  const saveBtn = h.modal.querySelector('[data-llm-save-budget="u-bob"]');
  bobInput.value = "7500";
  bobInput.dispatch("input");

  // PUT succeeds, then post-mutation GET /grants fails with 500.
  h.state.grantsResp = {
    grants: [
      { grantee_user_id: "u-bob", grantee_username: "bob", grantee_display_name: "Bob", bot_count: 1, token_limit: 7500, budget_period: "day", period_used_tokens: 100, created_at: "2026-06-10T00:00:00Z" },
    ],
    users: [],
  };
  h.state.nextGetError = new Error("simulated GET /grants 500");
  saveBtn.dispatch("click");
  for (let i = 0; i < 6; i++) await new Promise((r) => setImmediate(r));

  assert.strictEqual(h.modal, modalBefore, "dialog must stay open on GET /grants failure");
  const errWrap = h.modal.querySelector('[data-llm-share-model-id="m1"]');
  assert.ok(errWrap, "error state must keep data-llm-share-model-id");
  assert.match(h.modal.querySelector(".ws-error").textContent, /simulated GET \/grants 500/);
  const retryBtn = h.modal.querySelector("#llm-share-retry-btn");
  assert.ok(retryBtn && !retryBtn.disabled, "Retry button must be shown and enabled");
  assert.strictEqual(h.activeElement, retryBtn, "Retry button must receive focus");

  // Click Retry -> GET /grants now succeeds and restores the full Share dialog with persisted 7500.
  retryBtn.dispatch("click");
  for (let i = 0; i < 6; i++) await new Promise((r) => setImmediate(r));

  assert.strictEqual(h.modal, modalBefore, "Retry reloads in the same dialog");
  assert.equal(h.modal.querySelector(".ws-error"), null, "error cleared after Retry succeeds");
  const reloadedBob = h.modal.querySelector('[data-budget-limit-for="u-bob"]');
  assert.ok(reloadedBob && reloadedBob.value === "7500", "reloaded dialog shows persisted 7500");
  assert.strictEqual(h.activeElement, reloadedBob, "focus restored inside reloaded dialog");
});

test("Share dialog clears dirty flag when field reverts to server value so live updates and revokes apply", async () => {
  const h = createShareModalHarness(
    [
      { grantee_user_id: "u-charlie", grantee_username: "charlie", grantee_display_name: "Charlie", bot_count: 1, token_limit: 3333, budget_period: "day", period_used_tokens: 0, created_at: "2026-06-10T00:00:00Z" },
    ],
    [],
  );
  h.sb.openLLMModelSharingModal("m1");
  await new Promise((r) => setImmediate(r));

  const lim = h.modal.querySelector('[data-budget-limit-for="u-charlie"]');
  const per = h.modal.querySelector('[data-budget-period-for="u-charlie"]');

  // Edit 3333 -> 33330 -> 3333 and day -> month -> day.
  lim.value = "33330";
  lim.dispatch("input");
  assert.equal(lim.dataset.dirty, "1");
  lim.value = "3333";
  lim.dispatch("input");
  assert.equal(lim.dataset.dirty, "", "reverted limit input must clear data-dirty");

  per.value = "month";
  per.dispatch("change");
  assert.equal(per.dataset.dirty, "1");
  per.value = "day";
  per.dispatch("change");
  assert.equal(per.dataset.dirty, "", "reverted period select must clear data-dirty");

  // Remote update to 6666/month must now apply to both reverted fields.
  h.state.grantsResp = {
    grants: [
      { grantee_user_id: "u-charlie", grantee_username: "charlie", grantee_display_name: "Charlie", bot_count: 1, token_limit: 6666, budget_period: "month", period_used_tokens: 0, created_at: "2026-06-10T00:00:00Z" },
    ],
    users: [],
  };
  await h.sb.reloadLLMModelSharingModalBody("m1");
  assert.equal(lim.value, "6666", "reverted limit must accept remote update");
  assert.equal(per.value, "month", "reverted period must accept remote update");

  // Edit 6666 -> 9999 -> 6666, then revoke elsewhere: row must be removed (not kept as ghost).
  lim.value = "9999";
  lim.dispatch("input");
  lim.value = "6666";
  lim.dispatch("input");
  h.state.grantsResp = {
    grants: [],
    users: [{ id: "u-charlie", username: "charlie", display_name: "Charlie" }],
  };
  await h.sb.reloadLLMModelSharingModalBody("m1");
  assert.equal(h.modal.querySelector('[data-grant-user-id="u-charlie"]'), null, "revoked row with reverted field must be removed, not kept as ghost");
});

test("Share dialog preserves API order for active rows when a kept removed row sits at the top", async () => {
  const mkGrant = (id, name, lim = 1000) => ({
    grantee_user_id: id,
    grantee_username: name,
    grantee_display_name: name,
    bot_count: 0,
    token_limit: lim,
    budget_period: "day",
    period_used_tokens: 0,
    created_at: "2026-06-10T00:00:00Z",
  });
  const h = createShareModalHarness(
    [mkGrant("u-alice", "alice"), mkGrant("u-bob", "bob"), mkGrant("u-charlie", "charlie")],
    [{ id: "u-dave", username: "dave", display_name: "dave" }],
  );
  h.sb.openLLMModelSharingModal("m1");
  await new Promise((r) => setImmediate(r));

  const domOrder = () => h.modal.querySelectorAll(".llm-share-grant-row").map((r) => r.dataset.grantUserId);
  const aliceInput = h.modal.querySelector('[data-budget-limit-for="u-alice"]');
  aliceInput.focus();
  aliceInput.value = "1234";
  aliceInput.dispatch("input");
  aliceInput.setSelectionRange(2, 2);

  // Revoke alice elsewhere (stays at index 0 as removed row).
  h.state.grantsResp = {
    grants: [mkGrant("u-bob", "bob"), mkGrant("u-charlie", "charlie")],
    users: [
      { id: "u-alice", username: "alice", display_name: "alice" },
      { id: "u-dave", username: "dave", display_name: "dave" },
    ],
  };
  await h.sb.reloadLLMModelSharingModalBody("m1");
  assert.deepEqual(domOrder(), ["u-alice", "u-bob", "u-charlie"]);

  // Share with dave elsewhere -> API returns [bob, charlie, dave].
  h.state.grantsResp = {
    grants: [mkGrant("u-bob", "bob"), mkGrant("u-charlie", "charlie"), mkGrant("u-dave", "dave")],
    users: [{ id: "u-alice", username: "alice", display_name: "alice" }],
  };
  await h.sb.reloadLLMModelSharingModalBody("m1");
  assert.deepEqual(domOrder(), ["u-alice", "u-bob", "u-charlie", "u-dave"], "dave must be placed after charlie, not above alice");
  assert.strictEqual(h.activeElement, aliceInput, "alice removed-draft input stays focused");
  assert.equal(aliceInput.selectionStart, 2, "alice caret stays intact");

  // Re-share with alice -> API order [alice, bob, charlie, dave] matches DOM order.
  h.state.grantsResp = {
    grants: [mkGrant("u-alice", "alice"), mkGrant("u-bob", "bob"), mkGrant("u-charlie", "charlie"), mkGrant("u-dave", "dave")],
    users: [],
  };
  await h.sb.reloadLLMModelSharingModalBody("m1");
  assert.deepEqual(domOrder(), ["u-alice", "u-bob", "u-charlie", "u-dave"]);

  // Also test inserting at the front while a removed row sits at index 0.
  aliceInput.value = "5678";
  aliceInput.dispatch("input");
  h.state.grantsResp = {
    grants: [mkGrant("u-aaron", "aaron"), mkGrant("u-bob", "bob"), mkGrant("u-charlie", "charlie"), mkGrant("u-dave", "dave")],
    users: [{ id: "u-alice", username: "alice", display_name: "alice" }],
  };
  await h.sb.reloadLLMModelSharingModalBody("m1");
  assert.deepEqual(domOrder(), ["u-alice", "u-aaron", "u-bob", "u-charlie", "u-dave"], "aaron inserted before bob while alice(removed) keeps its spot");

  // Dismiss alice -> active DOM order equals exact API order.
  h.modal.querySelector('[data-llm-dismiss-removed="u-alice"]').dispatch("click");
  assert.deepEqual(domOrder(), ["u-aaron", "u-bob", "u-charlie", "u-dave"]);
});

test("Share dialog announces polite plain-text hint when a dirty field hides a newer server value", async () => {
  const h = createShareModalHarness(
    [
      { grantee_user_id: "u-bob", grantee_username: "bob", grantee_display_name: "<img src=x>", bot_count: 1, token_limit: 5555, budget_period: "day", period_used_tokens: 0, created_at: "2026-06-10T00:00:00Z" },
    ],
    [],
  );
  h.sb.openLLMModelSharingModal("m1");
  await new Promise((r) => setImmediate(r));

  const bobInput = h.modal.querySelector('[data-budget-limit-for="u-bob"]');
  const hintEl = h.modal.querySelector('[data-budget-hint-for="u-bob"]');
  assert.ok(hintEl && hintEl.getAttribute("role") === "status" && hintEl.getAttribute("aria-live") === "polite",
    "hint element must have role=status and aria-live=polite");
  assert.equal(hintEl.hidden, true, "hint starts hidden");

  // User types a local draft (no remote change yet) -> hint stays hidden.
  bobInput.value = "7777";
  bobInput.dispatch("input");
  assert.equal(hintEl.hidden, true, "hint stays hidden before any remote change");

  // Another tab updates Bob to 8888 / day -> hint appears with plain text.
  h.state.grantsResp = {
    grants: [
      { grantee_user_id: "u-bob", grantee_username: "bob", grantee_display_name: "<img src=x>", bot_count: 1, token_limit: 8888, budget_period: "day", period_used_tokens: 0, created_at: "2026-06-10T00:00:00Z" },
    ],
    users: [],
  };
  await h.sb.reloadLLMModelSharingModalBody("m1");
  assert.equal(bobInput.value, "7777", "dirty value kept");
  assert.equal(hintEl.hidden, false, "hint shown when dirty field hides remote update");
  assert.equal(hintEl.textContent, "Changed elsewhere to 8,888 per day");
  assert.equal(hintEl.children.length, 0, "hint must be pure text with no child markup");

  // Another tab removes Bob's budget (unlimited) -> hint updates to unlimited.
  h.state.grantsResp = {
    grants: [
      { grantee_user_id: "u-bob", grantee_username: "bob", grantee_display_name: "<img src=x>", bot_count: 1, token_limit: 0, budget_period: "", period_used_tokens: 0, created_at: "2026-06-10T00:00:00Z" },
    ],
    users: [],
  };
  await h.sb.reloadLLMModelSharingModalBody("m1");
  assert.equal(hintEl.hidden, false);
  assert.equal(hintEl.textContent, "Changed elsewhere to unlimited");

  // User clears input to match unlimited -> hint hides automatically.
  bobInput.value = "";
  bobInput.dispatch("input");
  assert.equal(hintEl.hidden, true, "hint clears once user matches server value");
});

test("Share dialog counterexample 2: revoke dirty charlie -> share dave -> re-share charlie restores API order without moving focused row", async () => {
  const mkGrant = (id, name, lim = 1000) => ({
    grantee_user_id: id,
    grantee_username: name,
    grantee_display_name: name,
    bot_count: 0,
    token_limit: lim,
    budget_period: "day",
    period_used_tokens: 0,
    created_at: "2026-06-10T00:00:00Z",
  });
  const h = createShareModalHarness(
    [mkGrant("u-alice", "alice"), mkGrant("u-charlie", "charlie")],
    [{ id: "u-dave", username: "dave", display_name: "dave" }],
  );
  h.sb.openLLMModelSharingModal("m1");
  await new Promise((r) => setImmediate(r));

  const aliceRow = h.modal.querySelector('[data-grant-user-id="u-alice"]');
  const aliceInput = aliceRow.querySelector('[data-budget-limit-for="u-alice"]');
  const charlieInput = h.modal.querySelector('[data-budget-limit-for="u-charlie"]');

  // Dirty charlie, focus alice.
  charlieInput.value = "7777";
  charlieInput.dispatch("input");
  aliceInput.focus();

  // Spy on insertBefore to prove focused aliceRow is never moved.
  const listEl = h.modal.querySelector(".llm-share-grant-list");
  const movedNodes = [];
  const origInsertBefore = listEl.insertBefore.bind(listEl);
  listEl.insertBefore = (child, ref) => {
    movedNodes.push(child);
    return origInsertBefore(child, ref);
  };

  // 1. Revoke charlie elsewhere -> charlie kept as removed.
  h.state.grantsResp = {
    grants: [mkGrant("u-alice", "alice")],
    users: [
      { id: "u-charlie", username: "charlie", display_name: "charlie" },
      { id: "u-dave", username: "dave", display_name: "dave" },
    ],
  };
  await h.sb.reloadLLMModelSharingModalBody("m1");

  // 2. Share dave elsewhere -> [alice, dave, charlie(removed)].
  h.state.grantsResp = {
    grants: [mkGrant("u-alice", "alice"), mkGrant("u-dave", "dave")],
    users: [{ id: "u-charlie", username: "charlie", display_name: "charlie" }],
  };
  await h.sb.reloadLLMModelSharingModalBody("m1");

  // 3. Re-share charlie elsewhere -> API order [alice, charlie, dave].
  h.state.grantsResp = {
    grants: [mkGrant("u-alice", "alice"), mkGrant("u-charlie", "charlie"), mkGrant("u-dave", "dave")],
    users: [],
  };
  await h.sb.reloadLLMModelSharingModalBody("m1");

  const activeOrder = listEl
    .querySelectorAll(".llm-share-grant-row")
    .filter((r) => r.dataset.grantRemoved !== "1")
    .map((r) => r.dataset.grantUserId);
  assert.deepEqual(activeOrder, ["u-alice", "u-charlie", "u-dave"], "active DOM order must equal API order after re-share");
  assert.ok(!movedNodes.includes(aliceRow), "focused alice row must never be moved");
  assert.strictEqual(h.activeElement, aliceInput, "focus must remain on alice input");
  assert.equal(charlieInput.value, "7777", "re-shared charlie draft preserved");
});

test("Share dialog reconciliation property test: 300 seeded random sequences preserve API order, row integrity, and focused node identity", async () => {
  const allUsers = [
    { id: "u-alice", username: "alice", display_name: "Alice" },
    { id: "u-bob", username: "bob", display_name: "Bob" },
    { id: "u-charlie", username: "charlie", display_name: "Charlie" },
    { id: "u-dave", username: "dave", display_name: "Dave" },
    { id: "u-erin", username: "erin", display_name: "Erin" },
    { id: "u-frank", username: "frank", display_name: "Frank" },
  ];
  const mkGrant = (u, lim, per) => ({
    grantee_user_id: u.id,
    grantee_username: u.username,
    grantee_display_name: u.display_name,
    bot_count: 0,
    token_limit: lim,
    budget_period: lim > 0 ? per : "",
    period_used_tokens: 0,
    created_at: "2026-06-10T00:00:00Z",
  });

  // Deterministic Mulberry32 PRNG.
  let seed = 0x2052026;
  const rand = () => {
    seed = (seed + 0x6d2b79f5) | 0;
    let t = Math.imul(seed ^ (seed >>> 15), 1 | seed);
    t = (t + Math.imul(t ^ (t >>> 7), 61 | t)) ^ t;
    return ((t ^ (t >>> 14)) >>> 0) / 4294967296;
  };
  const pick = (arr) => arr[Math.floor(rand() * arr.length)];

  const SEQUENCES = 300;
  const STEPS_PER_SEQ = 20;

  for (let seq = 0; seq < SEQUENCES; seq++) {
    const serverGrants = new Map();
    for (const u of allUsers) {
      if (rand() < 0.5) serverGrants.set(u.id, { lim: 1000, per: "day" });
    }
    const buildResp = () => {
      const grants = [];
      const users = [];
      for (const u of allUsers) {
        const g = serverGrants.get(u.id);
        if (g) grants.push(mkGrant(u, g.lim, g.per));
        else users.push(u);
      }
      return { grants, users };
    };

    const init = buildResp();
    const h = createShareModalHarness(init.grants, init.users);
    h.sb.openLLMModelSharingModal("m1");
    await new Promise((r) => setImmediate(r));

    const listEl = h.modal.querySelector(".llm-share-grant-list");
    let movedThisStep = [];
    const origInsert = listEl.insertBefore.bind(listEl);
    listEl.insertBefore = (child, ref) => {
      movedThisStep.push(child);
      return origInsert(child, ref);
    };
    const origAppend = listEl.appendChild.bind(listEl);
    listEl.appendChild = (child) => {
      movedThisStep.push(child);
      return origAppend(child);
    };

    for (let step = 0; step < STEPS_PER_SEQ; step++) {
      const op = Math.floor(rand() * 7);
      const u = pick(allUsers);
      const existingRow = listEl.querySelector(`[data-grant-user-id="${u.id}"]`);

      if (op === 0) {
        // Share or re-share on server
        serverGrants.set(u.id, { lim: Math.floor(rand() * 5) * 1000, per: rand() < 0.5 ? "day" : "month" });
      } else if (op === 1) {
        // Revoke on server
        serverGrants.delete(u.id);
      } else if (op === 2 && serverGrants.has(u.id)) {
        // Update budget on server
        serverGrants.set(u.id, { lim: (1 + Math.floor(rand() * 9)) * 1111, per: rand() < 0.5 ? "day" : "month" });
      } else if (op === 3 && existingRow) {
        // Dirty or revert an input in the DOM
        const inp = existingRow.querySelector(`[data-budget-limit-for="${u.id}"]`);
        if (inp) {
          inp.value = rand() < 0.7 ? String(100 + Math.floor(rand() * 9000)) : (inp.dataset.serverValue || "");
          inp.dispatch("input");
        }
      } else if (op === 4 && existingRow && existingRow.dataset.grantRemoved === "1") {
        // Dismiss a kept removed row
        const dis = existingRow.querySelector(`[data-llm-dismiss-removed="${u.id}"]`);
        if (dis) dis.dispatch("click");
      } else if (op === 5 && existingRow) {
        // Move focus onto this row's input
        const inp = existingRow.querySelector(`[data-budget-limit-for="${u.id}"]`);
        if (inp) inp.focus();
      } else if (op === 6) {
        // Multi-mutation burst before reconcile (e.g. revoke one + share another)
        const u2 = pick(allUsers);
        if (rand() < 0.5) serverGrants.delete(u.id);
        else serverGrants.set(u.id, { lim: 2500, per: "day" });
        if (rand() < 0.5) serverGrants.set(u2.id, { lim: 3500, per: "month" });
        else serverGrants.delete(u2.id);
      }

      // Snapshot focused node & whether its row must stay in the DOM after reconcile.
      const focusedBefore = h.activeElement;
      const focusedRowBefore =
        focusedBefore && typeof focusedBefore.closest === "function"
          ? focusedBefore.closest(".llm-share-grant-row")
          : null;
      const focusedUID = focusedRowBefore ? focusedRowBefore.dataset.grantUserId : "";
      const focusedRowWillStay = Boolean(
        focusedRowBefore &&
        listEl.contains(focusedRowBefore) &&
        (serverGrants.has(focusedUID) ||
          (() => {
            const l = focusedRowBefore.querySelector("[data-budget-limit-for]");
            const p = focusedRowBefore.querySelector("[data-budget-period-for]");
            const dirtyL = l && String(l.value ?? "") !== (l.dataset.serverValue ?? "");
            const dirtyP = p && String(p.value ?? "") !== (p.dataset.serverValue ?? "");
            return dirtyL || dirtyP;
          })()),
      );

      movedThisStep = [];
      const resp = buildResp();
      h.state.grantsResp = resp;
      await h.sb.reloadLLMModelSharingModalBody("m1");

      const allRows = listEl.querySelectorAll(".llm-share-grant-row");
      const allUIDs = allRows.map((r) => r.dataset.grantUserId);
      // 1. No duplicate rows.
      assert.equal(new Set(allUIDs).size, allUIDs.length, `seq=${seq} step=${step}: duplicate rows ${allUIDs}`);

      // 2. Active DOM rows match exact API order (no lost or out-of-order active rows).
      const activeUIDs = allRows
        .filter((r) => r.dataset.grantRemoved !== "1")
        .map((r) => r.dataset.grantUserId);
      const apiUIDs = resp.grants.map((g) => g.grantee_user_id);
      assert.deepEqual(activeUIDs, apiUIDs, `seq=${seq} step=${step}: active DOM order != API order`);

      // 3. Focused row (when still present) was NEVER moved and kept exact DOM node identity.
      if (focusedRowWillStay) {
        assert.ok(!movedThisStep.includes(focusedRowBefore), `seq=${seq} step=${step}: focused row ${focusedUID} was moved`);
        assert.strictEqual(h.activeElement, focusedBefore, `seq=${seq} step=${step}: focused node identity changed for ${focusedUID}`);
      }
    }
  }
});

test("Share dialog preserves and clamps selection when a focused clean field takes a new server value", async () => {
  const h = createShareModalHarness(
    [
      { grantee_user_id: "u-bob", grantee_username: "bob", grantee_display_name: "Bob", bot_count: 1, token_limit: 6666, budget_period: "day", period_used_tokens: 0, created_at: "2026-06-10T00:00:00Z" },
      { grantee_user_id: "u-charlie", grantee_username: "charlie", grantee_display_name: "Charlie", bot_count: 1, token_limit: 1000, budget_period: "day", period_used_tokens: 0, created_at: "2026-06-10T00:00:00Z" },
    ],
    [],
  );
  h.sb.openLLMModelSharingModal("m1");
  await new Promise((r) => setImmediate(r));

  const bobInput = h.modal.querySelector('[data-budget-limit-for="u-bob"]');
  const charlieInput = h.modal.querySelector('[data-budget-limit-for="u-charlie"]');
  bobInput.focus();
  bobInput.setSelectionRange(2, 2);

  // 1. Same-length remote update (6666 -> 7777): caret stays at [2, 2].
  h.state.grantsResp = {
    grants: [
      { grantee_user_id: "u-bob", grantee_username: "bob", grantee_display_name: "Bob", bot_count: 1, token_limit: 7777, budget_period: "day", period_used_tokens: 0, created_at: "2026-06-10T00:00:00Z" },
      { grantee_user_id: "u-charlie", grantee_username: "charlie", grantee_display_name: "Charlie", bot_count: 1, token_limit: 2000, budget_period: "day", period_used_tokens: 0, created_at: "2026-06-10T00:00:00Z" },
    ],
    users: [],
  };
  await h.sb.reloadLLMModelSharingModalBody("m1");
  assert.equal(bobInput.value, "7777");
  assert.equal(bobInput.selectionStart, 2, "caret start kept at 2 on same-length update");
  assert.equal(bobInput.selectionEnd, 2, "caret end kept at 2 on same-length update");
  assert.strictEqual(h.activeElement, bobInput, "focus must remain on bob (charlie update must not steal focus)");
  assert.equal(charlieInput.value, "2000");

  // 2. Range selection [1, 4] with shorter remote update (7777 -> 99): clamps to [1, 2].
  bobInput.setSelectionRange(1, 4);
  h.state.grantsResp = {
    grants: [
      { grantee_user_id: "u-bob", grantee_username: "bob", grantee_display_name: "Bob", bot_count: 1, token_limit: 99, budget_period: "day", period_used_tokens: 0, created_at: "2026-06-10T00:00:00Z" },
      { grantee_user_id: "u-charlie", grantee_username: "charlie", grantee_display_name: "Charlie", bot_count: 1, token_limit: 2000, budget_period: "day", period_used_tokens: 0, created_at: "2026-06-10T00:00:00Z" },
    ],
    users: [],
  };
  await h.sb.reloadLLMModelSharingModalBody("m1");
  assert.equal(bobInput.value, "99");
  assert.equal(bobInput.selectionStart, 1, "selectionStart kept within bounds");
  assert.equal(bobInput.selectionEnd, 2, "selectionEnd clamped to new length");

  // 3. Caret [2, 2] with budget removed (99 -> ""): clamps to [0, 0].
  bobInput.setSelectionRange(2, 2);
  h.state.grantsResp = {
    grants: [
      { grantee_user_id: "u-bob", grantee_username: "bob", grantee_display_name: "Bob", bot_count: 1, token_limit: 0, budget_period: "", period_used_tokens: 0, created_at: "2026-06-10T00:00:00Z" },
      { grantee_user_id: "u-charlie", grantee_username: "charlie", grantee_display_name: "Charlie", bot_count: 1, token_limit: 2000, budget_period: "day", period_used_tokens: 0, created_at: "2026-06-10T00:00:00Z" },
    ],
    users: [],
  };
  await h.sb.reloadLLMModelSharingModalBody("m1");
  assert.equal(bobInput.value, "");
  assert.equal(bobInput.selectionStart, 0, "caret clamped to 0 on unlimited");
  assert.equal(bobInput.selectionEnd, 0, "caret clamped to 0 on unlimited");
});
