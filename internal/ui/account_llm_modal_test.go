package ui

import (
	"encoding/json"
	"os"
	"os/exec"
	"strings"
	"testing"
)

// TestAccountLLMModalBudgetAndShareVM executes the real Account -> Models &
// Endpoints modal, header alert pill, live Shared Usage refresh, and Share
// modal budget validation code from web/app.js in Node's vm.
//
// Guards regressions for:
//   - D1: admin & non-admin opening Account -> Models & Endpoints (no bare
//     accountLLMBudgetAlertCount ReferenceError in ensureAccountLLMModalShell)
//   - D2: Share modal refuses invalid text ("500k", badInput, blank on edit)
//     with an inline field error and 0 API writes; explicit Remove Budget
//     sends token_limit=0
//   - D4: closed #user-email-btn renders a visible budget alert pill; open
//     Shared Usage tab refreshes live on llm_budget_notice / account_llm_updated
//   - D5: openAccountLLMModal opens with wide: true
func TestAccountLLMModalBudgetAndShareVM(t *testing.T) {
	_, slice := appJSForVM(t)
	llmUsageRaw, err := os.ReadFile("../../web/llm-usage.js")
	if err != nil {
		t.Fatalf("read web/llm-usage.js: %v", err)
	}
	// Strip ESM export keywords so llm-usage.js helpers evaluate cleanly in vm.
	llmUsageCode := strings.ReplaceAll(string(llmUsageRaw), "export function ", "function ")
	llmUsageCode = strings.ReplaceAll(llmUsageCode, "export const ", "const ")

	nodeBin := findNodeBinary()
	if nodeBin == "" {
		t.Skip("node binary not available for account LLM modal VM test")
	}

	code := strings.Join([]string{
		llmUsageCode,
		slice("const ESC_MAP =", "function num("),
		slice("function renderHeader()", "function headerNameBelowFloor(h)"),
		`let llmRemoteSyncInFlight = false;`,
		`let llmRemoteSyncPending = false;`,
		`var accountLLMCache = null;`,
		`const accountLLMUsageGuard = createUsageRequestGuard();`,
		slice("async function handleAccountLLMChangedRemote()", "if (llmSyncChannel)"),
		slice("let accountLLMUsageRange =", "async function confirmAccountLLMDelete("),
		slice("function handleLLMBudgetNoticeEvent(ev)", "function handleSSEConnected("),
	}, "\n")

	script := `
const assert = require("node:assert/strict");
const vm = require("node:vm");

// Minimal DOM tree supporting querySelector/querySelectorAll/innerHTML/outerHTML/events
// sufficient to exercise ensureAccountLLMModalShell, reloadAccountLLMModalBody,
// reloadAccountLLMSharedUsageTab, and reloadLLMModelSharingModalBody.
function parseAttrs(raw) {
  const attrs = {};
  const re = /([a-zA-Z0-9_:-]+)(?:\s*=\s*(?:"([^"]*)"|'([^']*)'|([^\s"'>]+)))?/g;
  let m;
  while ((m = re.exec(raw))) {
    attrs[m[1]] = m[2] !== undefined ? m[2] : (m[3] !== undefined ? m[3] : (m[4] !== undefined ? m[4] : ""));
  }
  return attrs;
}

class MiniEl {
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
    this.focus = () => { if (!this._disabled) focusedEl = this; };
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
  removeAttribute(k) {
    delete this.attrs[k];
    if (k === "hidden") this.hidden = false;
  }
  contains(node) {
    let cur = node;
    while (cur) {
      if (cur === this) return true;
      cur = cur.parent;
    }
    return false;
  }
  get id() { return this.attrs.id || ""; }
  get dataset() {
    const out = {};
    for (const [k, v] of Object.entries(this.attrs)) {
      if (!k.startsWith("data-")) continue;
      const camel = k.slice(5).replace(/-([a-z])/g, (_, c) => c.toUpperCase());
      out[camel] = v;
    }
    return out;
  }
  setAttribute(k, v) {
    this.attrs[k] = String(v);
    if (k === "value") this.value = String(v);
    if (k === "hidden") this.hidden = true;
  }
  getAttribute(k) { return this.attrs[k] ?? null; }
  addEventListener(ev, fn) {
    (this.listeners[ev] ||= []).push(fn);
  }
  dispatch(ev) {
    for (const fn of this.listeners[ev] || []) fn({ target: this, preventDefault() {} });
  }
  get textContent() { return this._text; }
  set textContent(v) { this._text = String(v ?? ""); this.children = []; this._rawHTML = this._text; }
  get innerHTML() { return this._rawHTML; }
  set innerHTML(html) {
    if (focusedEl && this.contains(focusedEl) && focusedEl !== this) {
      focusedEl = bodyEl;
    }
    this._rawHTML = String(html ?? "");
    this.children = parseMiniHTML(this._rawHTML, this);
    // Pick first option's value for <select> elements.
    if (this.tagName === "SELECT" && !this.value) {
      const opt = this.querySelector("option[selected]") || this.querySelector("option");
      if (opt) this.value = opt.value;
    }
  }
  set outerHTML(html) {
    if (!this.parent) return;
    const idx = this.parent.children.indexOf(this);
    const repl = parseMiniHTML(String(html ?? ""), this.parent);
    if (idx >= 0) this.parent.children.splice(idx, 1, ...repl);
  }
  matches(sel) {
    sel = sel.trim();
    if (sel.startsWith("#")) return this.id === sel.slice(1);
    if (sel.startsWith(".")) return this.classList.contains(sel.slice(1));
    const attrM = sel.match(/^([a-zA-Z0-9_-]*)\[([a-zA-Z0-9_-]+)(?:="([^"]*)")?\]$/);
    if (attrM) {
      if (attrM[1] && this.tagName !== attrM[1].toUpperCase()) return false;
      if (!(attrM[2] in this.attrs)) return false;
      if (attrM[3] !== undefined) return this.attrs[attrM[2]] === attrM[3];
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
  querySelector(sel) {
    return this.querySelectorAll(sel)[0] || null;
  }
}

const VOID_TAGS = new Set(["input", "br", "hr", "img", "meta", "link"]);
function parseMiniHTML(html, rootParent) {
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
        if (stack[i].el.tagName === tag.toUpperCase()) {
          stack.length = i;
          break;
        }
      }
      continue;
    }
    const top = stack[stack.length - 1];
    const el = new MiniEl(tag, parseAttrs(rawAttrs), top.el);
    top.list.push(el);
    if (!VOID_TAGS.has(tag) && !rawAttrs.trim().endsWith("/")) {
      stack.push({ el, list: el.children });
    }
  }
  // Propagate default <select> value from selected/first <option>.
  const fixSelects = (list) => {
    for (const el of list) {
      if (el.tagName === "SELECT") {
        const opt = el.querySelector("option[selected]") || el.querySelector("option");
        if (opt) el.value = opt.value;
      }
      fixSelects(el.children);
    }
  };
  fixSelects(roots);
  return roots;
}

const bodyEl = new MiniEl("body", {});
const headerEl = new MiniEl("header", { id: "header" });
const modalRoot = new MiniEl("div", { id: "modal-root" });
let focusedEl = bodyEl;
let confirmAnswer = true;
const confirmPrompts = [];
let activeModal = null;
let lastOpenModalOpts = null;
const apiCalls = [];
const toasts = [];
let mockAccountLLM = {};
let mockSharedUsage = {};
let mockUsage = {};
let mockGrantsResp = {};
let grantsGetHook = null;
let onGrantMutation = null;

const state = {
  me: { id: "u-admin", username: "admin", display_name: "Admin", role: "admin", llm_ready: true },
  userMenuOpen: false,
  unreadErrorCount: 0,
  accountLLMBudgetAlertCount: 2,
};

const sb = {
  state,
  console,
  document: {
    body: bodyEl,
    createElement: (tag) => new MiniEl(tag, {}),
    get activeElement() { return focusedEl || bodyEl; },
  },
  CSS: { escape: (s) => String(s) },
  confirm: (msg) => {
    confirmPrompts.push(String(msg));
    return confirmAnswer;
  },
  $: (sel) => (sel === "#header" ? headerEl : sel === "#modal-root" ? modalRoot : null),
  displayNameForMe: (m) => (m && (m.display_name || m.username)) || "User",
  isAdmin: () => Boolean(state.me && String(state.me.role || "").toLowerCase() === "admin"),
  unreadErrorCount: () => 0,
  chatTextScale: 1,
  peekIsPrimaryAudioTab: () => true,
  updateTtsSpeakingPill: () => {},
  fitHeaderToWidth: () => {},
  getNotificationStatusSummary: () => "Off",
  renderTileWorkspaceTabs: () => "",
  allThreads: () => [],
  selectedBot: () => null,
  selectedPod: () => null,
  securityKeySummary: () => ({ menu: "Configured" }),
  isPodLocked: () => false,
  isLLMReady: () => true,
  updateMe: (m) => { state.me = m; },
  renderSidebar: () => {},
  updateThreadHead: () => {},
  syncLLMGateUI: () => {},
  closeModal: () => { activeModal = null; modalRoot.children = []; },
  toast: (msg, lvl) => toasts.push({ msg, lvl }),
  fmtDate: () => "Dec 23",
  formatShareAllToast: () => "Shared with all",
  escAttr: (s) => String(s ?? "").replace(/&/g, "&amp;").replace(/"/g, "&quot;").replace(/</g, "&lt;"),
  resolveModalElement: () => activeModal,
  isActiveModalElement: (el) => Boolean(el && activeModal),
  setModalFooter: () => {},
  openModal: (title, bodyHTML, opts = {}) => {
    lastOpenModalOpts = opts;
    const modal = new MiniEl("div", { class: opts.wide ? "modal wide" : "modal" }, modalRoot);
    const mb = new MiniEl("div", { class: "modal-body" }, modal);
    mb.innerHTML = bodyHTML;
    modal.children.push(mb);
    modalRoot.children = [modal];
    activeModal = modal;
    if (opts.onMount) opts.onMount(modalRoot, modal);
  },
  refreshAccountLLMCache: async () => {
    sb.accountLLMCache = mockAccountLLM;
    return mockAccountLLM;
  },
  api: async (url, opts = {}) => {
    const method = opts.method || "GET";
    apiCalls.push({ url, method, body: opts.body || null });
    if (url === "/api/me") return state.me;
    if (url === "/api/account/llm") return mockAccountLLM;
    if (url.startsWith("/api/account/llm/shared-usage")) return mockSharedUsage;
    if (url.startsWith("/api/account/llm/usage")) return mockUsage;
    if (url.endsWith("/grants") && method === "GET") {
      if (grantsGetHook) return await grantsGetHook(url);
      return mockGrantsResp;
    }
    if (onGrantMutation && url.includes("/grants") && method !== "GET") {
      onGrantMutation({ url, method, body: opts.body || null });
    }
    return { ok: true };
  },
};

vm.createContext(sb);
vm.runInContext(codeFromGo, sb);

(async () => {
  mockAccountLLM = {
    can_share_models: true,
    budget_alert_count: 2,
    default_llm_model_id: "m1",
    endpoints: [{ id: "ep1", name: "Local", base_url: "http://127.0.0.1:8080/v1", enabled: true }],
    models: [{ id: "m1", endpoint_id: "ep1", model_id: "qwen", display_name: "Model Shared Primary", enabled: true, grant_count: 1 }],
    granted_models: [],
  };
  mockUsage = { range: "30d", totals: { calls: 1, prompt_tokens: 100, completion_tokens: 50, total_tokens: 150, duration_ms: 100 }, by_model: [], by_bot: [], by_purpose: [], by_day: [] };
  mockSharedUsage = { range: "30d", totals: { calls: 1, prompt_tokens: 200, completion_tokens: 50, total_tokens: 250, duration_ms: 50 }, by_model: [{ llm_model_id: "m1", model_label: "Model Shared Primary", totals: { calls: 1, total_tokens: 250 }, grantees: [] }], by_purpose: [], by_day: [] };

  // D4: Closed Account header button MUST show visible budget alert pill.
  sb.renderHeader();
  assert.match(headerEl.innerHTML, /header-budget-alert-pill/);
  assert.match(headerEl.innerHTML, />2</);

  // D1 + D5: Admin opens Account -> Models & Endpoints without ReferenceError and with wide: true.
  await sb.openAccountLLMModal();
  assert.equal(lastOpenModalOpts.wide, true, "openAccountLLMModal must pass wide: true");
  const mb = activeModal.querySelector(".modal-body");
  assert.ok(!mb.innerHTML.includes("is not defined"), "admin modal must not render ReferenceError");
  assert.ok(mb.querySelector('[data-llm-modal-tab="shared_usage"]'), "admin must see Shared Usage tab");

  // Switch tabs: My Usage -> Shared Usage -> Models (must not throw).
  await sb.reloadAccountLLMUsageTab(activeModal);
  await sb.reloadAccountLLMSharedUsageTab(activeModal);
  const sharedCallsBefore = apiCalls.filter((c) => c.url.startsWith("/api/account/llm/shared-usage")).length;
  assert.equal(sharedCallsBefore, 1);

  // D4: Incoming llm_budget_notice while Shared Usage tab is open refreshes Shared Usage live!
  sb.handleLLMBudgetNoticeEvent({ payload: { threshold: "limit", grantee_username: "bob", model_label: "Model Shared Primary", budget_period: "day", tokens_used: 500, token_limit: 500 } });
  await new Promise((r) => setImmediate(r));
  const sharedCallsAfterNotice = apiCalls.filter((c) => c.url.startsWith("/api/account/llm/shared-usage")).length;
  assert.ok(sharedCallsAfterNotice > sharedCallsBefore, "llm_budget_notice must reload open Shared Usage tab");

  // D4: account_llm_updated while Shared Usage tab is open also refreshes Shared Usage live!
  await sb.handleAccountLLMChangedRemote();
  const sharedCallsAfterRemote = apiCalls.filter((c) => c.url.startsWith("/api/account/llm/shared-usage")).length;
  assert.ok(sharedCallsAfterRemote > sharedCallsAfterNotice, "account_llm_updated must reload open Shared Usage tab");

  // D1 (Non-admin): Non-admin opens Account -> Models & Endpoints cleanly without Shared Usage tab.
  state.me = { id: "u-bob", username: "bob", display_name: "Bob", role: "user", llm_ready: true };
  state.accountLLMBudgetAlertCount = 0;
  mockAccountLLM = { can_share_models: false, budget_alert_count: 0, endpoints: [], models: [], granted_models: [] };
  await sb.openAccountLLMModal();
  const nonAdminMB = activeModal.querySelector(".modal-body");
  assert.ok(!nonAdminMB.innerHTML.includes("is not defined"), "non-admin modal must not throw");
  assert.equal(nonAdminMB.querySelector('[data-llm-modal-tab="shared_usage"]'), null, "non-admin must not see Shared Usage tab");

  // D2: Share modal rejects "500k", badInput, and blank-on-edit with inline error & 0 API writes;
  // Save Budget restores focus; Remove Budget requires confirm and restores focus.
  state.me = { id: "u-admin", username: "admin", display_name: "Admin", role: "admin", llm_ready: true };
  mockAccountLLM = {
    can_share_models: true,
    models: [{ id: "m1", display_name: "Model Shared Primary", model_id: "qwen", enabled: true }],
  };
  sb.accountLLMCache = mockAccountLLM;
  mockGrantsResp = {
    grants: [{ grantee_user_id: "u-bob", grantee_username: "bob", grantee_display_name: "Bob", bot_count: 1, token_limit: 500, budget_period: "day", period_used_tokens: 100, created_at: "2026-06-10T00:00:00Z" }],
    users: [{ id: "u-charlie", username: "charlie", display_name: "Charlie" }],
  };
  apiCalls.length = 0;
  sb.openLLMModelSharingModal("m1");
  await new Promise((r) => setImmediate(r));
  await new Promise((r) => setImmediate(r));
  const shareMB = activeModal.querySelector(".modal-body");
  const limInput = shareMB.querySelector('[data-budget-limit-for="u-bob"]');
  const saveBtn = shareMB.querySelector('[data-llm-save-budget="u-bob"]');
  const removeBtn = shareMB.querySelector('[data-llm-remove-budget="u-bob"]');
  const errEl = shareMB.querySelector('[data-budget-error-for="u-bob"]');
  assert.ok(limInput && saveBtn && removeBtn && errEl, "Share modal grant row controls missing");
  assert.equal(limInput.attrs.type, "text", "budget limit input should be type=text with inputmode=numeric");
  assert.ok(removeBtn.classList.contains("llm-remove-budget-btn"), "Remove Budget must use distinct llm-remove-budget-btn styling");

  // Invalid "500k" -> 0 PUTs, inline error shown.
  limInput.value = "500k";
  saveBtn.dispatch("click");
  await new Promise((r) => setImmediate(r));
  assert.equal(apiCalls.filter((c) => c.method === "PUT").length, 0, "500k must NOT send PUT");
  assert.equal(errEl.hidden, false, "inline error must be shown for 500k");
  assert.match(errEl.textContent, /digits only/i);

  // Blank on edit -> 0 PUTs, inline error tells user to click Remove Budget.
  limInput.value = "";
  saveBtn.dispatch("click");
  await new Promise((r) => setImmediate(r));
  assert.equal(apiCalls.filter((c) => c.method === "PUT").length, 0, "blank on edit must NOT silently remove budget");
  assert.match(errEl.textContent, /Remove Budget/);

  // Invalid initial budget "500k" on new share -> 0 POSTs, inline error shown.
  const newLimEl = shareMB.querySelector("#llm-share-new-budget-limit");
  const newErrEl = shareMB.querySelector("#llm-share-new-budget-error");
  const addBtn = shareMB.querySelector("#llm-share-add-btn");
  newLimEl.value = "500k";
  addBtn.dispatch("click");
  await new Promise((r) => setImmediate(r));
  assert.equal(apiCalls.filter((c) => c.method === "POST").length, 0, "invalid initial budget must NOT send POST");
  assert.equal(newErrEl.hidden, false, "inline error must be shown for invalid initial budget");

  // Valid digits "2500" -> sends PUT token_limit: 2500 AND restores focus to Save Budget button on that row.
  focusedEl = null;
  limInput.value = "2500";
  saveBtn.dispatch("click");
  await new Promise((r) => setImmediate(r));
  await new Promise((r) => setImmediate(r));
  const puts = apiCalls.filter((c) => c.method === "PUT");
  assert.equal(puts.length, 1);
  assert.deepEqual({ ...puts[0].body }, { token_limit: 2500, budget_period: "day" });
  assert.ok(focusedEl && focusedEl.dataset.llmSaveBudget === "u-bob", "focus must be restored to Save Budget on acted-on row after Save");
  // Unrelated Save Budget on Bob's row must preserve the Initial budget input in place.
  assert.equal(newLimEl.value, "500k", "unrelated row save must preserve Initial budget draft");
  newLimEl.value = "";
  newLimEl.dispatch("input");

  // Remove Budget canceled via confirm() -> 0 PUTs, prompt names user and model.
  confirmPrompts.length = 0;
  confirmAnswer = false;
  const removeBtn2 = activeModal.querySelector(".modal-body").querySelector('[data-llm-remove-budget="u-bob"]');
  removeBtn2.dispatch("click");
  await new Promise((r) => setImmediate(r));
  assert.equal(confirmPrompts.length, 1);
  assert.equal(confirmPrompts[0], "Remove the budget for Bob (@bob) on Model Shared Primary? Their bots can then use it without limit.");
  assert.equal(apiCalls.filter((c) => c.method === "PUT").length, 1, "declined confirm must NOT send PUT");

  // Remove Budget confirmed -> sends PUT token_limit: 0 AND restores focus to row's budget limit input (since Remove Budget disappears).
  confirmAnswer = true;
  mockGrantsResp.grants[0].token_limit = 0;
  mockGrantsResp.grants[0].budget_period = "";
  focusedEl = null;
  removeBtn2.dispatch("click");
  await new Promise((r) => setImmediate(r));
  await new Promise((r) => setImmediate(r));
  const puts2 = apiCalls.filter((c) => c.method === "PUT");
  assert.equal(puts2.length, 2);
  assert.deepEqual({ ...puts2[1].body }, { token_limit: 0, budget_period: "" });
  assert.ok(focusedEl && focusedEl.dataset.budgetLimitFor === "u-bob", "focus must be restored to row's budget limit input after Remove Budget");

  // Browser R3 regression: overlapping Share modal reloads (click-handler reload
  // with focusSelectors + SSE account_llm_updated reload with empty opts) in
  // EVERY start/resolution order must keep focus on the intended control AND
  // render the newer grant data (never stale data, never drop focus to <body>).
  const makeDeferred = () => {
    let resolve, reject;
    const promise = new Promise((res, rej) => { resolve = res; reject = rej; });
    return { promise, resolve, reject };
  };
  const grantSnapshot = (limit, period = "day", includeCharlie = false) => ({
    grants: [
      { grantee_user_id: "u-bob", grantee_username: "bob", grantee_display_name: "Bob", bot_count: 1, token_limit: limit, budget_period: period, period_used_tokens: 100, created_at: "2026-06-10T00:00:00Z" },
      ...(includeCharlie ? [{ grantee_user_id: "u-charlie", grantee_username: "charlie", grantee_display_name: "Charlie", bot_count: 0, token_limit: 0, budget_period: "", period_used_tokens: 0, created_at: "2026-06-10T00:00:00Z" }] : []),
    ],
    users: includeCharlie ? [] : [{ id: "u-charlie", username: "charlie", display_name: "Charlie" }],
  });

  // Case 1a: Click handler reload starts first (WITH focusSelectors), SSE reload
  // starts second (NO focusSelectors). Click GET resolves FIRST, SSE GET resolves SECOND.
  {
    const dClick = makeDeferred();
    const dSSE = makeDeferred();
    let getIdx = 0;
    grantsGetHook = () => (++getIdx === 1 ? dClick.promise : dSSE.promise);
    focusedEl = bodyEl; // simulates btn.disabled = true dropping focus to <body>
    const pClick = sb.reloadLLMModelSharingModalBody("m1", activeModal, {
      focusSelectors: ['[data-llm-save-budget="u-bob"]', '[data-budget-limit-for="u-bob"]'],
    });
    const pSSE = sb.reloadLLMModelSharingModalBody("m1");
    dClick.resolve(grantSnapshot(2500, "day"));
    await pClick;
    dSSE.resolve(grantSnapshot(3500, "day"));
    await pSSE;
    grantsGetHook = null;
    const curLim = activeModal.querySelector('[data-budget-limit-for="u-bob"]');
    assert.equal(curLim && curLim.value, "3500", "Case 1a: newer SSE reload data must win");
    assert.ok(focusedEl && focusedEl.dataset.llmSaveBudget === "u-bob",
      "Case 1a: focus must land on Save Budget (not BODY) when SSE reload resolves second");
  }

  // Case 1b: Click handler reload starts first (WITH focusSelectors), SSE reload
  // starts second (NO focusSelectors). SSE GET resolves FIRST, stale Click GET resolves SECOND.
  {
    const dClick = makeDeferred();
    const dSSE = makeDeferred();
    let getIdx = 0;
    grantsGetHook = () => (++getIdx === 1 ? dClick.promise : dSSE.promise);
    focusedEl = bodyEl;
    const pClick = sb.reloadLLMModelSharingModalBody("m1", activeModal, {
      focusSelectors: ['[data-llm-save-budget="u-bob"]', '[data-budget-limit-for="u-bob"]'],
    });
    const pSSE = sb.reloadLLMModelSharingModalBody("m1");
    dSSE.resolve(grantSnapshot(4500, "day"));
    await pSSE;
    dClick.resolve(grantSnapshot(2500, "day"));
    await pClick;
    grantsGetHook = null;
    const curLim = activeModal.querySelector('[data-budget-limit-for="u-bob"]');
    assert.equal(curLim && curLim.value, "4500", "Case 1b: stale earlier GET must not overwrite newer SSE render");
    assert.ok(focusedEl && focusedEl.dataset.llmSaveBudget === "u-bob",
      "Case 1b: focus must stay on Save Budget when earlier GET resolves late");
  }

  // Case 2a: Pre-mutation SSE reload starts FIRST (stale 500), post-mutation Click
  // reload starts SECOND (fresh 6000, WITH focusSelectors). Click resolves FIRST, stale SSE resolves SECOND.
  {
    const dStaleSSE = makeDeferred();
    const dFreshClick = makeDeferred();
    let getIdx = 0;
    grantsGetHook = () => (++getIdx === 1 ? dStaleSSE.promise : dFreshClick.promise);
    focusedEl = bodyEl;
    const pSSE = sb.reloadLLMModelSharingModalBody("m1");
    const pClick = sb.reloadLLMModelSharingModalBody("m1", activeModal, {
      focusSelectors: ['[data-llm-save-budget="u-bob"]', '[data-budget-limit-for="u-bob"]'],
    });
    dFreshClick.resolve(grantSnapshot(6000, "day"));
    await pClick;
    dStaleSSE.resolve(grantSnapshot(500, "day"));
    await pSSE;
    grantsGetHook = null;
    const curLim = activeModal.querySelector('[data-budget-limit-for="u-bob"]');
    assert.equal(curLim && curLim.value, "6000", "Case 2a: stale pre-mutation SSE GET must be discarded");
    assert.ok(focusedEl && focusedEl.dataset.llmSaveBudget === "u-bob",
      "Case 2a: stale pre-mutation SSE GET resolving late must not drop focus to BODY");
  }

  // Case 2b: Pre-mutation SSE reload starts FIRST (stale 500), post-mutation Click
  // reload starts SECOND (fresh 6500, WITH focusSelectors). Stale SSE resolves FIRST, Click resolves SECOND.
  {
    const dStaleSSE = makeDeferred();
    const dFreshClick = makeDeferred();
    let getIdx = 0;
    grantsGetHook = () => (++getIdx === 1 ? dStaleSSE.promise : dFreshClick.promise);
    focusedEl = bodyEl;
    const pSSE = sb.reloadLLMModelSharingModalBody("m1");
    const pClick = sb.reloadLLMModelSharingModalBody("m1", activeModal, {
      focusSelectors: ['[data-llm-save-budget="u-bob"]', '[data-budget-limit-for="u-bob"]'],
    });
    dStaleSSE.resolve(grantSnapshot(500, "day"));
    await pSSE;
    dFreshClick.resolve(grantSnapshot(6500, "day"));
    await pClick;
    grantsGetHook = null;
    const curLim = activeModal.querySelector('[data-budget-limit-for="u-bob"]');
    assert.equal(curLim && curLim.value, "6500", "Case 2b: post-mutation Click GET must win");
    assert.ok(focusedEl && focusedEl.dataset.llmSaveBudget === "u-bob",
      "Case 2b: focus must land on Save Budget");
  }

  // Case 3: Background SSE reload snapshots document.activeElement AFTER await
  // (right before innerHTML replacement), so focus moved during the GET is preserved.
  {
    const dBg = makeDeferred();
    grantsGetHook = () => dBg.promise;
    // Focus starts on body before the GET starts, then user focuses Bob's limit input while GET is in flight.
    focusedEl = bodyEl;
    const pBg = sb.reloadLLMModelSharingModalBody("m1");
    const bobInput = activeModal.querySelector('[data-budget-limit-for="u-bob"]');
    assert.ok(bobInput, "Bob limit input must exist before background SSE resolves");
    bobInput.focus();
    dBg.resolve(grantSnapshot(7000, "day"));
    await pBg;
    grantsGetHook = null;
    assert.ok(focusedEl && focusedEl.dataset.budgetLimitFor === "u-bob",
      "Case 3: focus moved into modal while GET was in flight must be preserved across innerHTML replacement");
  }

  // Case 4: Real click on Share with User (last unshared user) while server emits
  // SSE account_llm_updated -> handleAccountLLMChangedRemote overlaps reload.
  {
    const d1 = makeDeferred();
    const d2 = makeDeferred();
    let getIdx = 0;
    grantsGetHook = () => (++getIdx === 1 ? d1.promise : d2.promise);
    let ssePromise = null;
    onGrantMutation = () => {
      // Server emits SSE account_llm_updated right as POST /grants commits.
      ssePromise = sb.handleAccountLLMChangedRemote();
    };
    const addBtnLive = activeModal.querySelector("#llm-share-add-btn");
    assert.ok(addBtnLive, "Share with User button must exist before sharing last user");
    addBtnLive.focus();
    addBtnLive.dispatch("click");
    // Let both click handler and SSE handler reach GET /grants.
    for (let i = 0; i < 8; i++) await new Promise((r) => setImmediate(r));
    assert.equal(getIdx, 2, "Case 4: both click handler and SSE reload should issue GET /grants");
    // Resolve first GET, then second GET (simulating SSE resolving last).
    d1.resolve(grantSnapshot(7000, "day", true));
    await new Promise((r) => setImmediate(r));
    d2.resolve(grantSnapshot(7000, "day", true));
    if (ssePromise) await ssePromise;
    for (let i = 0; i < 8; i++) await new Promise((r) => setImmediate(r));
    grantsGetHook = null;
    onGrantMutation = null;
    assert.equal(activeModal.querySelector("#llm-share-user-select"), null, "last user shared -> select removed");
    assert.ok(focusedEl && focusedEl.dataset.budgetLimitFor === "u-charlie",
      "Case 4: sharing last user under live SSE must focus newly shared user's budget input (not BODY)");
  }

  // Case 4b: Real click on Save Budget under live SSE with reverse resolution
  // order (second GET resolves first with newer data, first GET resolves last).
  {
    const d1 = makeDeferred();
    const d2 = makeDeferred();
    let getIdx = 0;
    grantsGetHook = () => (++getIdx === 1 ? d1.promise : d2.promise);
    let ssePromise = null;
    onGrantMutation = () => {
      ssePromise = sb.handleAccountLLMChangedRemote();
    };
    const bobLim = activeModal.querySelector('[data-budget-limit-for="u-bob"]');
    const bobSave = activeModal.querySelector('[data-llm-save-budget="u-bob"]');
    assert.ok(bobLim && bobSave, "Bob Save Budget controls must exist");
    bobLim.value = "9000";
    bobSave.focus();
    bobSave.dispatch("click");
    for (let i = 0; i < 8; i++) await new Promise((r) => setImmediate(r));
    assert.equal(getIdx, 2, "Case 4b: both click handler and SSE reload should issue GET /grants");
    // Resolve second (newest) GET first with 9000, then first (older) GET with stale 7000.
    d2.resolve(grantSnapshot(9000, "day", true));
    await new Promise((r) => setImmediate(r));
    d1.resolve(grantSnapshot(7000, "day", true));
    if (ssePromise) await ssePromise;
    for (let i = 0; i < 8; i++) await new Promise((r) => setImmediate(r));
    grantsGetHook = null;
    onGrantMutation = null;
    const curLim = activeModal.querySelector('[data-budget-limit-for="u-bob"]');
    assert.equal(curLim && curLim.value, "9000", "Case 4b: newer GET data must win over late-resolving older GET");
    assert.ok(focusedEl && focusedEl.dataset.llmSaveBudget === "u-bob",
      "Case 4b: Save Budget under live SSE must focus Save Budget button (not BODY)");
  }

  // #205 Item 1: In-place row patching preserves half-typed value, caret/selection,
  // and DOM node identity while updating untouched rows/fields to server values;
  // a grant revoked elsewhere while being edited stays visible with a clear notice
  // and refuses save truthfully without sending PUT.
  {
    const bobLimBefore = activeModal.querySelector('[data-budget-limit-for="u-bob"]');
    const charlieLimBefore = activeModal.querySelector('[data-budget-limit-for="u-charlie"]');
    const charliePerBefore = activeModal.querySelector('[data-budget-period-for="u-charlie"]');
    assert.ok(bobLimBefore && charlieLimBefore && charliePerBefore, "both grant rows must exist");

    // Simulate owner half-typing "777" in Bob's input with caret at position 2.
    bobLimBefore.focus();
    bobLimBefore.value = "777";
    bobLimBefore.dispatch("input");
    bobLimBefore.setSelectionRange(2, 2);

    // Live SSE update arrives: another admin changed Charlie to 8888/month and Bob to 5555/day.
    mockGrantsResp = {
      grants: [
        { grantee_user_id: "u-bob", grantee_username: "bob", grantee_display_name: "Bob", bot_count: 1, token_limit: 5555, budget_period: "day", period_used_tokens: 100, created_at: "2026-06-10T00:00:00Z" },
        { grantee_user_id: "u-charlie", grantee_username: "charlie", grantee_display_name: "Charlie", bot_count: 2, token_limit: 8888, budget_period: "month", period_used_tokens: 200, created_at: "2026-06-10T00:00:00Z" },
      ],
      users: [],
    };
    await sb.reloadLLMModelSharingModalBody("m1");

    const bobLimAfter = activeModal.querySelector('[data-budget-limit-for="u-bob"]');
    const charlieLimAfter = activeModal.querySelector('[data-budget-limit-for="u-charlie"]');
    const charliePerAfter = activeModal.querySelector('[data-budget-period-for="u-charlie"]');
    assert.strictEqual(bobLimAfter, bobLimBefore, "Bob input DOM node must stay in place");
    assert.strictEqual(charlieLimAfter, charlieLimBefore, "Charlie input DOM node must stay in place");
    assert.equal(bobLimAfter.value, "777", "half-typed value must survive live SSE reload");
    assert.equal(bobLimAfter.selectionStart, 2, "caret start must survive live SSE reload");
    assert.equal(bobLimAfter.selectionEnd, 2, "caret end must survive live SSE reload");
    assert.strictEqual(focusedEl, bobLimAfter, "focus must remain on Bob input");
    assert.equal(charlieLimAfter.value, "8888", "untouched field must take server's new value");
    assert.equal(charliePerAfter.value, "month", "untouched period select must take server's new value");
    assert.ok(activeModal.querySelector('[data-llm-remove-budget="u-charlie"]'), "untouched row gaining budget must mount Remove Budget");

    // Another admin revokes Bob's grant while owner is still editing "777" at caret 2.
    mockGrantsResp = {
      grants: [
        { grantee_user_id: "u-charlie", grantee_username: "charlie", grantee_display_name: "Charlie", bot_count: 2, token_limit: 8888, budget_period: "month", period_used_tokens: 200, created_at: "2026-06-10T00:00:00Z" },
      ],
      users: [{ id: "u-bob", username: "bob", display_name: "Bob" }],
    };
    await sb.reloadLLMModelSharingModalBody("m1");

    const bobRowRemoved = activeModal.querySelector('[data-grant-user-id="u-bob"]');
    const bobErr = activeModal.querySelector('[data-budget-error-for="u-bob"]');
    const bobSaveBtn = activeModal.querySelector('[data-llm-save-budget="u-bob"]');
    assert.ok(bobRowRemoved && bobRowRemoved.dataset.grantRemoved === "1", "dirty row revoked elsewhere must remain visible and marked removed");
    assert.strictEqual(activeModal.querySelector('[data-budget-limit-for="u-bob"]'), bobLimBefore, "input node kept while showing removed notice");
    assert.equal(bobLimBefore.value, "777", "unsaved text kept visible when grant revoked elsewhere");
    assert.equal(bobLimBefore.selectionStart, 2, "caret kept when grant revoked elsewhere");
    assert.equal(bobErr.hidden, false, "removed-grant notice must be visible");
    assert.match(bobErr.textContent, /no longer exists/i);
    assert.equal(activeModal.querySelector('[data-llm-remove-budget="u-bob"]'), null, "Remove Budget removed on deleted grant row");
    assert.equal(activeModal.querySelector('[data-llm-revoke-user="u-bob"]'), null, "Revoke removed on deleted grant row");
    assert.ok(activeModal.querySelector('[data-llm-dismiss-removed="u-bob"]'), "Dismiss button shown on deleted grant row");

    // Clicking Save Budget on the removed row must refuse truthfully with 0 PUT requests.
    const putsBeforeRefusal = apiCalls.filter((c) => c.method === "PUT").length;
    bobSaveBtn.dispatch("click");
    await new Promise((r) => setImmediate(r));
    assert.equal(apiCalls.filter((c) => c.method === "PUT").length, putsBeforeRefusal, "Save on removed grant must send 0 PUTs");
    assert.equal(bobErr.hidden, false);
    assert.match(bobErr.textContent, /no longer exists/i);
    assert.equal(bobLimBefore.value, "777", "refused save must still keep user text visible");

    // Dismissing the removed draft row removes it cleanly and moves focus inside modal.
    const dismissBtn = activeModal.querySelector('[data-llm-dismiss-removed="u-bob"]');
    dismissBtn.dispatch("click");
    assert.equal(activeModal.querySelector('[data-grant-user-id="u-bob"]'), null, "Dismiss must remove stale row");
    assert.ok(focusedEl && focusedEl !== bodyEl, "Dismiss must keep focus inside modal");
  }

  // #205 Item 2: GET /grants failure after mutation keeps data-llm-share-model-id,
  // renders a focused Retry button, and Retry reloads the dialog cleanly in place.
  {
    const modalBefore = activeModal;
    const charlieLim = activeModal.querySelector('[data-budget-limit-for="u-charlie"]');
    const charlieSave = activeModal.querySelector('[data-llm-save-budget="u-charlie"]');
    charlieLim.value = "7500";
    charlieLim.dispatch("input");
    mockGrantsResp = {
      grants: [
        { grantee_user_id: "u-charlie", grantee_username: "charlie", grantee_display_name: "Charlie", bot_count: 2, token_limit: 7500, budget_period: "month", period_used_tokens: 200, created_at: "2026-06-10T00:00:00Z" },
      ],
      users: [{ id: "u-bob", username: "bob", display_name: "Bob" }],
    };
    let failOnce = true;
    grantsGetHook = async () => {
      if (failOnce) {
        failOnce = false;
        throw new Error("simulated GET /grants 500");
      }
      return mockGrantsResp;
    };
    charlieSave.dispatch("click");
    for (let i = 0; i < 6; i++) await new Promise((r) => setImmediate(r));
    assert.strictEqual(activeModal, modalBefore, "dialog must remain open");
    assert.ok(activeModal.querySelector('[data-llm-share-model-id="m1"]'), "error view must preserve data-llm-share-model-id");
    assert.match(activeModal.querySelector(".ws-error").textContent, /simulated GET \/grants 500/);
    const retryBtn = activeModal.querySelector("#llm-share-retry-btn");
    assert.ok(retryBtn && !retryBtn.disabled, "Retry button must be present and enabled");
    assert.strictEqual(focusedEl, retryBtn, "Retry button must be focused");

    retryBtn.dispatch("click");
    for (let i = 0; i < 6; i++) await new Promise((r) => setImmediate(r));
    grantsGetHook = null;
    assert.strictEqual(activeModal, modalBefore, "Retry must keep the same dialog");
    assert.equal(activeModal.querySelector(".ws-error"), null, "error must clear after Retry succeeds");
    assert.equal(activeModal.querySelector('[data-budget-limit-for="u-charlie"]').value, "7500", "Retry must show persisted 7500");
    assert.ok(focusedEl && focusedEl !== bodyEl, "Retry must focus a control inside the reloaded dialog");
  }

  // #205 R2 Item 1: Reverting an edited field back to its server value clears data-dirty
  // so subsequent remote updates apply and a remote revoke removes the row cleanly.
  {
    const chLim = activeModal.querySelector('[data-budget-limit-for="u-charlie"]');
    const chPer = activeModal.querySelector('[data-budget-period-for="u-charlie"]');
    chLim.value = "75000";
    chLim.dispatch("input");
    chLim.value = "7500";
    chLim.dispatch("input");
    chPer.value = "day";
    chPer.dispatch("change");
    chPer.value = "month";
    chPer.dispatch("change");
    assert.equal(chLim.dataset.dirty, "", "reverted limit must clear data-dirty");
    assert.equal(chPer.dataset.dirty, "", "reverted period must clear data-dirty");

    mockGrantsResp = {
      grants: [
        { grantee_user_id: "u-charlie", grantee_username: "charlie", grantee_display_name: "Charlie", bot_count: 2, token_limit: 6666, budget_period: "day", period_used_tokens: 200, created_at: "2026-06-10T00:00:00Z" },
      ],
      users: [{ id: "u-bob", username: "bob", display_name: "Bob" }],
    };
    await sb.reloadLLMModelSharingModalBody("m1");
    assert.equal(chLim.value, "6666", "reverted limit must take remote update");
    assert.equal(chPer.value, "day", "reverted period must take remote update");
  }

  // #205 R2 Item 2: Inserting a newly shared user while a kept removed row sits at index 0
  // must preserve API order for active rows rather than prepending above everyone.
  {
    const chLim = activeModal.querySelector('[data-budget-limit-for="u-charlie"]');
    chLim.value = "1234";
    chLim.dispatch("input");
    mockGrantsResp = {
      grants: [
        { grantee_user_id: "u-bob", grantee_username: "bob", grantee_display_name: "Bob", bot_count: 1, token_limit: 1000, budget_period: "day", period_used_tokens: 0, created_at: "2026-06-10T00:00:00Z" },
        { grantee_user_id: "u-dave", grantee_username: "dave", grantee_display_name: "Dave", bot_count: 0, token_limit: 2000, budget_period: "day", period_used_tokens: 0, created_at: "2026-06-10T00:00:00Z" },
      ],
      users: [{ id: "u-charlie", username: "charlie", display_name: "Charlie" }],
    };
    await sb.reloadLLMModelSharingModalBody("m1");
    const ids = activeModal.querySelectorAll(".llm-share-grant-row").map((r) => r.dataset.grantUserId);
    assert.deepEqual(ids, ["u-charlie", "u-bob", "u-dave"], "active rows [bob, dave] must stay in API order after kept removed row");
    activeModal.querySelector('[data-llm-dismiss-removed="u-charlie"]').dispatch("click");
    const idsAfterDismiss = activeModal.querySelectorAll(".llm-share-grant-row").map((r) => r.dataset.grantUserId);
    assert.deepEqual(idsAfterDismiss, ["u-bob", "u-dave"], "after dismiss, DOM order matches API order");
  }

  // #205 R2 Item 3: Dirty field hiding a newer server value shows a polite plain-text hint.
  {
    const bobLim = activeModal.querySelector('[data-budget-limit-for="u-bob"]');
    const bobHint = activeModal.querySelector('[data-budget-hint-for="u-bob"]');
    assert.ok(bobHint && bobHint.getAttribute("aria-live") === "polite", "polite hint element must exist");
    bobLim.value = "7777";
    bobLim.dispatch("input");
    assert.equal(bobHint.hidden, true, "no hint before remote change");
    mockGrantsResp = {
      grants: [
        { grantee_user_id: "u-bob", grantee_username: "bob", grantee_display_name: "Bob", bot_count: 1, token_limit: 8888, budget_period: "day", period_used_tokens: 0, created_at: "2026-06-10T00:00:00Z" },
        { grantee_user_id: "u-dave", grantee_username: "dave", grantee_display_name: "Dave", bot_count: 0, token_limit: 2000, budget_period: "day", period_used_tokens: 0, created_at: "2026-06-10T00:00:00Z" },
      ],
      users: [{ id: "u-charlie", username: "charlie", display_name: "Charlie" }],
    };
    await sb.reloadLLMModelSharingModalBody("m1");
    assert.equal(bobLim.value, "7777");
    assert.equal(bobHint.hidden, false);
    assert.equal(bobHint.textContent, "Changed elsewhere to 8,888 per day");
  }

  // #205 R3 Item 1: Counterexample 2 — revoke dirty row, share later user, re-share dirty row ->
  // active DOM order MUST equal API order without moving the focused row.
  {
    const daveLim = activeModal.querySelector('[data-budget-limit-for="u-dave"]');
    const bobLim = activeModal.querySelector('[data-budget-limit-for="u-bob"]');
    const bobRow = activeModal.querySelector('[data-grant-user-id="u-bob"]');
    daveLim.value = "9123";
    daveLim.dispatch("input");
    bobLim.focus();

    // Revoke dave elsewhere (kept removed), share erin (after bob), then re-share dave (between bob and erin).
    mockGrantsResp = {
      grants: [
        { grantee_user_id: "u-bob", grantee_username: "bob", grantee_display_name: "Bob", bot_count: 1, token_limit: 8888, budget_period: "day", period_used_tokens: 0, created_at: "2026-06-10T00:00:00Z" },
        { grantee_user_id: "u-erin", grantee_username: "erin", grantee_display_name: "Erin", bot_count: 0, token_limit: 1000, budget_period: "day", period_used_tokens: 0, created_at: "2026-06-10T00:00:00Z" },
      ],
      users: [{ id: "u-dave", username: "dave", display_name: "Dave" }],
    };
    await sb.reloadLLMModelSharingModalBody("m1");

    mockGrantsResp = {
      grants: [
        { grantee_user_id: "u-bob", grantee_username: "bob", grantee_display_name: "Bob", bot_count: 1, token_limit: 8888, budget_period: "day", period_used_tokens: 0, created_at: "2026-06-10T00:00:00Z" },
        { grantee_user_id: "u-dave", grantee_username: "dave", grantee_display_name: "Dave", bot_count: 0, token_limit: 2000, budget_period: "day", period_used_tokens: 0, created_at: "2026-06-10T00:00:00Z" },
        { grantee_user_id: "u-erin", grantee_username: "erin", grantee_display_name: "Erin", bot_count: 0, token_limit: 1000, budget_period: "day", period_used_tokens: 0, created_at: "2026-06-10T00:00:00Z" },
      ],
      users: [],
    };
    await sb.reloadLLMModelSharingModalBody("m1");

    const activeIDs = activeModal.querySelectorAll(".llm-share-grant-row")
      .filter((r) => r.dataset.grantRemoved !== "1")
      .map((r) => r.dataset.grantUserId);
    assert.deepEqual(activeIDs, ["u-bob", "u-dave", "u-erin"], "active DOM order must match API order after re-share");
    assert.strictEqual(focusedEl, bobLim, "focused bob input must stay focused");
    assert.strictEqual(activeModal.querySelector('[data-grant-user-id="u-bob"]'), bobRow, "bob row identity unchanged");
  }

  // #205 R3 Item 2: Focused clean field taking a new server value keeps selection clamped to new length.
  {
    const erinLim = activeModal.querySelector('[data-budget-limit-for="u-erin"]');
    erinLim.focus();
    erinLim.setSelectionRange(2, 2);
    mockGrantsResp = {
      grants: [
        { grantee_user_id: "u-bob", grantee_username: "bob", grantee_display_name: "Bob", bot_count: 1, token_limit: 8888, budget_period: "day", period_used_tokens: 0, created_at: "2026-06-10T00:00:00Z" },
        { grantee_user_id: "u-dave", grantee_username: "dave", grantee_display_name: "Dave", bot_count: 0, token_limit: 2000, budget_period: "day", period_used_tokens: 0, created_at: "2026-06-10T00:00:00Z" },
        { grantee_user_id: "u-erin", grantee_username: "erin", grantee_display_name: "Erin", bot_count: 0, token_limit: 7777, budget_period: "day", period_used_tokens: 0, created_at: "2026-06-10T00:00:00Z" },
      ],
      users: [],
    };
    await sb.reloadLLMModelSharingModalBody("m1");
    assert.equal(erinLim.value, "7777");
    assert.equal(erinLim.selectionStart, 2);
    assert.equal(erinLim.selectionEnd, 2);

    erinLim.setSelectionRange(4, 4);
    mockGrantsResp.grants[2].token_limit = 55;
    await sb.reloadLLMModelSharingModalBody("m1");
    assert.equal(erinLim.value, "55");
    assert.equal(erinLim.selectionStart, 2);
    assert.equal(erinLim.selectionEnd, 2);
  }
})().catch((e) => {
  console.error(e);
  process.exit(1);
});
`

	codeJSON, err := json.Marshal(code)
	if err != nil {
		t.Fatalf("marshal code: %v", err)
	}
	fullScript := "const codeFromGo = " + string(codeJSON) + ";\n" + script
	cmd := exec.Command(nodeBin, "-e", fullScript)
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("Account LLM modal VM test failed: %v\n%s", err, string(out))
	}
}
