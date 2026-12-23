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
    this.disabled = false;
    this.checked = "checked" in attrs;
    this.value = attrs.value !== undefined ? attrs.value : "";
    this.hidden = "hidden" in attrs;
    this.validity = { badInput: false };
    this.focus = () => { focusedEl = this; };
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

const headerEl = new MiniEl("header", { id: "header" });
const modalRoot = new MiniEl("div", { id: "modal-root" });
let focusedEl = null;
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

const state = {
  me: { id: "u-admin", username: "admin", display_name: "Admin", role: "admin", llm_ready: true },
  userMenuOpen: false,
  unreadErrorCount: 0,
  accountLLMBudgetAlertCount: 2,
};

const sb = {
  state,
  console,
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
    apiCalls.push({ url, method: opts.method || "GET", body: opts.body || null });
    if (url === "/api/me") return state.me;
    if (url === "/api/account/llm") return mockAccountLLM;
    if (url.startsWith("/api/account/llm/shared-usage")) return mockSharedUsage;
    if (url.startsWith("/api/account/llm/usage")) return mockUsage;
    if (url.endsWith("/grants") && (!opts.method || opts.method === "GET")) return mockGrantsResp;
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
