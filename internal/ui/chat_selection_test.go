package ui

import (
	"os"
	"os/exec"
	"strings"
	"testing"
)

// TestChatSelectionStabilityVM verifies that incremental timeline reconciliation
// and text-node-preserving streaming updates keep DOM nodes and user selections
// stable across token streaming, reasoning streaming, tool calls, turn
// finalization, and idle re-renders without breaking auto-scroll when idle.
func TestChatSelectionStabilityVM(t *testing.T) {
	_, slice := appJSForVM(t)
	nodeBin := findNodeBinary()
	if nodeBin == "" {
		t.Skip("node binary not available for chat-selection VM test")
	}

	code := strings.Join([]string{
		slice("const ESC_MAP =", "function num("),
		slice("function isStepMessage(m)", "function renderActivityStrip("),
		slice("function renderActivityStrip(steps, opts = {})", "function toolIcon("),
		slice("function toolIcon(name)", "function resolveSenderBotForMessage("),
		slice("function renderEventMessage(m, pod)", "function shortModel("),
		slice("function isNearBottom(el)", "function toolTileKindLabel("),
		slice("function smartScroll(", "function handleBotState("),
	}, "\n")

	script := `
const assert = require("node:assert/strict");
const vm = require("node:vm");

// Minimal faithful DOM + Selection mock with real Node/Text identity,
// appendData/deleteData/replaceData, simple HTML parsing, and Range selection.
function decodeEntities(s) {
  return String(s || "")
    .replace(/&lt;/g, "<")
    .replace(/&gt;/g, ">")
    .replace(/&quot;/g, '"')
    .replace(/&#39;/g, "'")
    .replace(/&amp;/g, "&");
}

function makeClassList(el) {
  const set = new Set();
  const sync = () => { el._className = [...set].join(" "); };
  return {
    _set: set,
    _reset(str) {
      set.clear();
      for (const c of String(str || "").split(/\s+/).filter(Boolean)) set.add(c);
      sync();
    },
    add(...cs) { cs.forEach((c) => c && set.add(c)); sync(); },
    remove(...cs) { cs.forEach((c) => set.delete(c)); sync(); },
    contains(c) { return set.has(c); },
    toggle(c, force) {
      if (force === undefined) {
        if (set.has(c)) { set.delete(c); sync(); return false; }
        set.add(c); sync(); return true;
      }
      if (force) set.add(c); else set.delete(c);
      sync();
      return Boolean(force);
    },
  };
}

function camelKey(attr) {
  return attr.slice(5).replace(/-([a-z])/g, (_, ch) => ch.toUpperCase());
}

function makeTextNode(data) {
  return {
    nodeType: 3,
    data: String(data ?? ""),
    parentNode: null,
    get textContent() { return this.data; },
    set textContent(v) { this.data = String(v ?? ""); },
    get nextSibling() {
      if (!this.parentNode) return null;
      const a = this.parentNode.childNodes;
      const i = a.indexOf(this);
      return i >= 0 ? a[i + 1] || null : null;
    },
    get previousSibling() {
      if (!this.parentNode) return null;
      const a = this.parentNode.childNodes;
      const i = a.indexOf(this);
      return i > 0 ? a[i - 1] || null : null;
    },
    appendData(str) { this.data += String(str ?? ""); },
    deleteData(off, count) { this.data = this.data.slice(0, off) + this.data.slice(off + count); },
    replaceData(off, count, str) { this.data = this.data.slice(0, off) + String(str ?? "") + this.data.slice(off + count); },
    remove() {
      if (!this.parentNode) return;
      const a = this.parentNode.childNodes;
      const i = a.indexOf(this);
      if (i >= 0) a.splice(i, 1);
      this.parentNode = null;
    },
  };
}

function parseHTMLInto(parent, html) {
  parent.childNodes.length = 0;
  const s = String(html || "");
  const stack = [parent];
  const voidTags = new Set(["br", "hr", "img", "input", "meta", "link"]);
  const tagRe = /<!--[\s\S]*?-->|<\/([a-zA-Z0-9-]+)\s*>|<([a-zA-Z0-9-]+)((?:\s+[^<>]*?)?)\s*(\/?)>/g;
  let last = 0;
  let m;
  while ((m = tagRe.exec(s)) !== null) {
    if (m.index > last) {
      const txt = decodeEntities(s.slice(last, m.index));
      if (txt) stack[stack.length - 1].appendChild(makeTextNode(txt));
    }
    last = tagRe.lastIndex;
    if (m[0].startsWith("<!--")) continue;
    if (m[1]) {
      const closeTag = m[1].toUpperCase();
      for (let i = stack.length - 1; i > 0; i--) {
        if (stack[i].tagName === closeTag) { stack.length = i; break; }
      }
      continue;
    }
    const tag = m[2];
    const attrStr = m[3] || "";
    const selfClose = Boolean(m[4]) || voidTags.has(tag.toLowerCase());
    const el = makeElement(tag);
    const attrRe = /([a-zA-Z0-9_:-]+)(?:\s*=\s*(?:"([^"]*)"|'([^']*)'|([^\s"'=<>]+)))?/g;
    let am;
    while ((am = attrRe.exec(attrStr)) !== null) {
      const name = am[1];
      const val = am[2] !== undefined ? decodeEntities(am[2]) : am[3] !== undefined ? decodeEntities(am[3]) : am[4] !== undefined ? decodeEntities(am[4]) : "";
      if (name === "class") el.className = val;
      else if (name === "id") el.id = val;
      else if (name === "hidden") el.hidden = true;
      else if (name.startsWith("data-")) el.dataset[camelKey(name)] = val;
      else el.attrs[name] = val;
    }
    stack[stack.length - 1].appendChild(el);
    if (!selfClose) stack.push(el);
  }
  if (last < s.length) {
    const txt = decodeEntities(s.slice(last));
    if (txt) stack[stack.length - 1].appendChild(makeTextNode(txt));
  }
}

function matchesSelectorPart(el, sel) {
  if (!el || el.nodeType !== 1) return false;
  let rest = sel.trim();
  if (!rest) return false;
  // Support descendant combinator "a b"
  const parts = rest.split(/\s+/);
  if (parts.length > 1) {
    if (!matchesSelectorPart(el, parts[parts.length - 1])) return false;
    let cur = el.parentNode;
    for (let i = parts.length - 2; i >= 0; i--) {
      while (cur && !matchesSelectorPart(cur, parts[i])) cur = cur.parentNode;
      if (!cur) return false;
      cur = cur.parentNode;
    }
    return true;
  }
  const attrRe = /\[([a-zA-Z0-9_-]+)(?:="([^"]*)")?\]/g;
  const attrs = [];
  rest = rest.replace(attrRe, (_, k, v) => { attrs.push([k, v]); return ""; });
  const tagMatch = rest.match(/^([a-zA-Z0-9-]+)/);
  if (tagMatch) {
    if (el.tagName !== tagMatch[1].toUpperCase()) return false;
    rest = rest.slice(tagMatch[1].length);
  }
  const classes = rest.split(".").filter(Boolean);
  for (const c of classes) {
    if (!el.classList.contains(c)) return false;
  }
  for (const [k, v] of attrs) {
    if (k.startsWith("data-")) {
      const dk = camelKey(k);
      if (!(dk in el.dataset)) return false;
      if (v !== undefined && String(el.dataset[dk]) !== v) return false;
    } else if (k === "id") {
      if (v !== undefined && el.id !== v) return false;
    } else {
      if (!(k in el.attrs)) return false;
      if (v !== undefined && String(el.attrs[k]) !== v) return false;
    }
  }
  return true;
}

function matchesSelector(el, sel) {
  return String(sel || "").split(",").some((p) => matchesSelectorPart(el, p));
}

function makeElement(tag) {
  const el = {
    nodeType: 1,
    tagName: String(tag || "div").toUpperCase(),
    id: "",
    _className: "",
    dataset: {},
    attrs: {},
    style: {},
    hidden: false,
    isConnected: true,
    parentNode: null,
    childNodes: [],
    scrollTop: 0,
    clientTop: 0,
    clientHeight: 500,
    scrollHeight: 1500,
    get parentElement() { return this.parentNode && this.parentNode.nodeType === 1 ? this.parentNode : null; },
    get className() { return this._className; },
    set className(v) { this.classList._reset(v); },
    get children() { return this.childNodes.filter((c) => c.nodeType === 1); },
    get firstChild() { return this.childNodes[0] || null; },
    get lastChild() { return this.childNodes[this.childNodes.length - 1] || null; },
    get firstElementChild() { return this.children[0] || null; },
    get nextSibling() {
      if (!this.parentNode) return null;
      const a = this.parentNode.childNodes;
      const i = a.indexOf(this);
      return i >= 0 ? a[i + 1] || null : null;
    },
    get previousSibling() {
      if (!this.parentNode) return null;
      const a = this.parentNode.childNodes;
      const i = a.indexOf(this);
      return i > 0 ? a[i - 1] || null : null;
    },
    get nextElementSibling() {
      let n = this.nextSibling;
      while (n && n.nodeType !== 1) n = n.nextSibling;
      return n;
    },
    get textContent() {
      return this.childNodes.map((c) => c.textContent).join("");
    },
    set textContent(v) {
      this.childNodes.length = 0;
      const s = String(v ?? "");
      if (s) this.appendChild(makeTextNode(s));
    },
    get innerHTML() {
      return this.childNodes.map((c) => {
        if (c.nodeType === 3) return c.data;
        const cls = c._className ? " class=\"" + c._className + "\"" : "";
        const data = Object.entries(c.dataset).map(([k, v]) => " data-" + k.replace(/[A-Z]/g, (m) => "-" + m.toLowerCase()) + "=\"" + v + "\"").join("");
        return "<" + c.tagName.toLowerCase() + cls + data + (c.hidden ? " hidden" : "") + ">" + c.innerHTML + "</" + c.tagName.toLowerCase() + ">";
      }).join("");
    },
    set innerHTML(v) {
      parseHTMLInto(this, v);
    },
    appendChild(child) {
      if (child.parentNode) child.remove();
      child.parentNode = this;
      this.childNodes.push(child);
      return child;
    },
    insertBefore(child, ref) {
      if (child.parentNode) child.remove();
      child.parentNode = this;
      if (!ref) { this.childNodes.push(child); return child; }
      const i = this.childNodes.indexOf(ref);
      if (i >= 0) this.childNodes.splice(i, 0, child);
      else this.childNodes.push(child);
      return child;
    },
    replaceChild(fresh, old) {
      if (fresh.parentNode) fresh.remove();
      const i = this.childNodes.indexOf(old);
      if (i >= 0) {
        old.parentNode = null;
        fresh.parentNode = this;
        this.childNodes[i] = fresh;
      }
      return old;
    },
    removeChild(child) {
      const i = this.childNodes.indexOf(child);
      if (i >= 0) {
        this.childNodes.splice(i, 1);
        child.parentNode = null;
      }
      return child;
    },
    remove() {
      if (!this.parentNode) return;
      this.parentNode.removeChild(this);
    },
    contains(node) {
      let cur = node;
      while (cur) {
        if (cur === this) return true;
        cur = cur.parentNode;
      }
      return false;
    },
    closest(sel) {
      let cur = this;
      while (cur) {
        if (matchesSelector(cur, sel)) return cur;
        cur = cur.parentNode;
      }
      return null;
    },
    querySelectorAll(sel) {
      const out = [];
      const walk = (n) => {
        for (const c of n.childNodes) {
          if (c.nodeType === 1) {
            if (matchesSelector(c, sel)) out.push(c);
            walk(c);
          }
        }
      };
      walk(this);
      return out;
    },
    querySelector(sel) { return this.querySelectorAll(sel)[0] || null; },
    getBoundingClientRect() { return { top: 0, bottom: this.clientHeight }; },
    setAttribute(k, v) {
      if (k.startsWith("data-")) this.dataset[camelKey(k)] = String(v);
      else this.attrs[k] = String(v);
    },
    removeAttribute(k) {
      if (k === "id") this.id = "";
      else delete this.attrs[k];
    },
  };
  el.classList = makeClassList(el);
  return el;
}

// Selection mock that collapses automatically if anchorNode or focusNode is
// detached from the document root — exactly matching real browser behavior!
function makeSelection(docRoot) {
  let range = null;
  function isAttached(node) {
    return Boolean(node && docRoot.contains(node));
  }
  function liveRange() {
    if (!range) return null;
    if (!isAttached(range.startContainer) || !isAttached(range.endContainer)) {
      range = null;
      return null;
    }
    return range;
  }
  return {
    get rangeCount() { return liveRange() ? 1 : 0; },
    get isCollapsed() {
      const r = liveRange();
      return !r || (r.startContainer === r.endContainer && r.startOffset === r.endOffset);
    },
    get anchorNode() { const r = liveRange(); return r ? r.startContainer : null; },
    get anchorOffset() { const r = liveRange(); return r ? r.startOffset : 0; },
    get focusNode() { const r = liveRange(); return r ? r.endContainer : null; },
    get focusOffset() { const r = liveRange(); return r ? r.endOffset : 0; },
    getRangeAt(i) {
      const r = liveRange();
      if (!r || i !== 0) throw new Error("no range");
      return r;
    },
    removeAllRanges() { range = null; },
    addRange(r) { range = { ...r }; },
    setBaseAndExtent(an, ao, fn, fo) {
      range = { startContainer: an, startOffset: ao, endContainer: fn, endOffset: fo };
    },
    toString() {
      const r = liveRange();
      if (!r) return "";
      if (r.startContainer === r.endContainer && r.startContainer.nodeType === 3) {
        return r.startContainer.data.slice(r.startOffset, r.endOffset);
      }
      // Walk text nodes in docRoot between startContainer and endContainer
      const tns = [];
      const walk = (n) => {
        for (const c of n.childNodes || []) {
          if (c.nodeType === 3) tns.push(c);
          else if (c.nodeType === 1) walk(c);
        }
      };
      walk(docRoot);
      const si = tns.indexOf(r.startContainer);
      const ei = tns.indexOf(r.endContainer);
      if (si < 0 || ei < 0 || si > ei) return "";
      let out = "";
      for (let i = si; i <= ei; i++) {
        const s = i === si ? r.startOffset : 0;
        const e = i === ei ? r.endOffset : tns[i].data.length;
        out += tns[i].data.slice(s, e);
      }
      return out;
    },
  };
}

const docListeners = new Map();
const winListeners = new Map();
function addListener(map, type, fn) {
  if (!map.has(type)) map.set(type, []);
  map.get(type).push(fn);
}
function fireListeners(map, type, ev) {
  for (const fn of map.get(type) || []) fn(ev);
}

const rootDoc = makeElement("body");
const tileEl = makeElement("section");
tileEl.className = "chat-tile";
tileEl.dataset.tileId = "tile-1";
tileEl.dataset.botId = "bot-1";
const scrollEl = makeElement("div");
scrollEl.className = "thread-scroll";
tileEl.appendChild(scrollEl);
rootDoc.appendChild(tileEl);

const selection = makeSelection(rootDoc);
const documentMock = {
  createElement: (tag) => makeElement(tag),
  createTextNode: (t) => makeTextNode(t),
  createRange: () => ({
    startContainer: null, startOffset: 0, endContainer: null, endOffset: 0,
    setStart(n, o) { this.startContainer = n; this.startOffset = o; },
    setEnd(n, o) { this.endContainer = n; this.endOffset = o; },
  }),
  addEventListener: (type, fn) => addListener(docListeners, type, fn),
  activeElement: null,
};
const windowMock = {
  getSelection: () => selection,
  addEventListener: (type, fn) => addListener(winListeners, type, fn),
};

const threads = new Map();
const streams = new Map();
const botStates = new Map();
const bot = { id: "bot-1", pod_id: "pod-1", name: "coder", display_name: "Coder", kind: "bot", state: "sleeping" };
const pod = { id: "pod-1", slug: "dev", bots: [bot] };
threads.set("bot-1", {
  messages: [
    { seq: 1, role: "user", event_type: "user_message", content: "Hello bot", created_at: "2026-12-21T10:00:00Z" },
    { seq: 2, role: "assistant", event_type: "assistant_reply", content: "Earlier **important** answer to select.", reasoning_content: "Earlier thought", created_at: "2026-12-21T10:00:05Z" },
  ],
  checkpoints: [],
  hasMore: false,
  loading: false,
});

let hydrateCalls = 0;
let renderMarkdownCalls = 0;

const tileRuntimeState = new WeakMap();
const sandbox = {
  window: windowMock,
  document: documentMock,
  Map, Set, WeakMap, Date, Math, Number, String, Boolean, Array, Object, JSON, RegExp, Error,
  setTimeout: () => 0,
  clearTimeout: () => {},
  requestAnimationFrame: (fn) => { fn(); return 1; },
  cancelAnimationFrame: () => {},
  state: {
    pods: [pod],
    threads,
    streams,
    openGroups: new Set(),
    openThoughts: new Set(),
    tallDrawers: false,
    dismissingAlerts: new Set(),
    selectedBotId: "bot-1",
    tileRoot: { type: "leaf", id: "tile-1", botId: "bot-1" },
  },
  tileRuntimeState,
  getTileRuntime(el) {
    let rt = tileRuntimeState.get(el);
    if (!rt) { rt = {}; tileRuntimeState.set(el, rt); }
    return rt;
  },
  resolveTileEl: () => tileEl,
  findTileElForBot: (id) => (id === "bot-1" ? tileEl : null),
  findTileLeafById: () => ({ id: "tile-1", botId: "bot-1" }),
  findBot: (id) => (id === "bot-1" ? bot : null),
  findPodForBot: () => pod,
  getThread: (id) => threads.get(id),
  getStream: (id) => streams.get(id) || null,
  getOrCreateStream(id) {
    let s = streams.get(id);
    if (!s) {
      s = { botId: id, content: "", reasoning: "", seq: 0, hydrated: true, pendingDeltas: [] };
      streams.set(id, s);
    }
    return s;
  },
  botStateOf: (b) => botStates.get(b.id) || { state: b.state || "sleeping", current_activity: "" },
  applyBotState: (id, st, act) => botStates.set(id, { state: st, current_activity: act || "" }),
  touchBotActivity: () => {},
  ssePodLocked: () => false,
  isPodLocked: () => false,
  isTaskBot: () => false,
  taskTitle: () => "",
  isAnyPodPreviewEnabled: () => false,
  podPreviewIframeAllowed: () => false,
  prettyArgs: (a) => String(a || ""),
  unwrapEventContent: (c) => String(c || ""),
  extractEventAttr: () => "",
  parseInterviewPrompt: () => null,
  parseSecretPrompt: () => null,
  parseUserAlert: () => null,
  parseModelUnavailableNotice: () => null,
  getSecretDraft: () => ({}),
  fmtShortWhen: () => "10:00 AM",
  fmtDate: () => "Dec 21, 10:00 AM",
  renderMarkdown: (md) => {
    renderMarkdownCalls++;
    return String(md || "")
      .split(/\n{2,}/)
      .map((p) => "<p>" + p.replace(/\*\*([^*]+)\*\*/g, "<strong>$1</strong>") + "</p>")
      .join("\n");
  },
  hydrateVisuals: () => { hydrateCalls++; },
  wireInterviews: () => {},
  wireSecrets: () => {},
  syncSinglePaneLegacyIds: () => {},
  syncLatestPill: () => {},
  showLatestPill: () => {},
  updateTurnNav: () => {},
  scheduleUpdateTurnNav: () => {},
  updateTileHeadEl: () => {},
  renderHeader: () => {},
  renderSidebar: () => {},
  emptyState: () => "<div>empty</div>",
  renderLockedThreadScreen: () => "<div>locked</div>",
  podForTileEl: () => pod,
  botForTileEl: () => bot,
};
sandbox.globalThis = sandbox;
vm.createContext(sandbox);
vm.runInContext(process.env.TEST_CODE, sandbox);

// 1. Initial mount
sandbox.updateTileTimeline(tileEl, bot, pod, { scroll: "bottom" });
const msg1Before = scrollEl.querySelector('.msg.user[data-msg-seq="1"]');
const msg2Before = scrollEl.querySelector('.msg.assistant.final[data-msg-seq="2"]');
assert.ok(msg1Before && msg2Before, "initial messages rendered");

// Select "important" inside completed message 2
const strongEl = msg2Before.querySelector("strong");
assert.ok(strongEl && strongEl.firstChild && strongEl.firstChild.nodeType === 3);
const r1 = documentMock.createRange();
r1.setStart(strongEl.firstChild, 0);
r1.setEnd(strongEl.firstChild, 9);
selection.removeAllRanges();
selection.addRange(r1);
assert.equal(selection.toString(), "important");

// 2. Idle re-renders must be no-ops (zero markdown re-parses, identical DOM nodes)
const mdBeforeIdle = renderMarkdownCalls;
const hydBeforeIdle = hydrateCalls;
sandbox.updateTileTimeline(tileEl, bot, pod, { scroll: "keep" });
sandbox.updateTileTimeline(tileEl, bot, pod, { scroll: "keep" });
assert.equal(renderMarkdownCalls, mdBeforeIdle, "idle re-render must not re-parse markdown");
assert.equal(hydrateCalls, hydBeforeIdle, "idle re-render must not re-hydrate visuals");
assert.strictEqual(scrollEl.querySelector('.msg.assistant.final[data-msg-seq="2"]'), msg2Before);
assert.equal(selection.toString(), "important", "selection survives idle re-renders");

// 3. Stream reasoning + tool call + 50 token_delta events into the same thread
botStates.set("bot-1", { state: "thinking", current_activity: "" });
sandbox.updateTileTimeline(tileEl, bot, pod, { scroll: "bottom" });
for (let i = 1; i <= 10; i++) {
  sandbox.handleReasoningDelta({ bot_id: "bot-1", payload: { delta: "step" + i + " ", seq: i } });
}
// Tool call arrives mid-turn
threads.get("bot-1").messages.push(
  { seq: 3, role: "assistant", event_type: "assistant_reply", content: "", tool_calls: [{ id: "tc-1", type: "function", function: { name: "bash", arguments: '{"command":"echo hi"}' } }] },
  { seq: 4, role: "tool", event_type: "tool_result", tool_call_id: "tc-1", content: "hi\n" }
);
sandbox.updateTileTimeline(tileEl, bot, pod, { scroll: "bottom" });

// Stream 50 tokens
for (let i = 1; i <= 50; i++) {
  sandbox.handleTokenDelta({ bot_id: "bot-1", payload: { delta: (i === 1 ? "Alpha beta gamma " : "tok" + i + " "), seq: 100 + i } });
}
assert.strictEqual(scrollEl.querySelector('.msg.user[data-msg-seq="1"]'), msg1Before, "user msg DOM node identical across streaming");
assert.strictEqual(scrollEl.querySelector('.msg.assistant.final[data-msg-seq="2"]'), msg2Before, "completed assistant msg DOM node identical across streaming");
assert.equal(selection.toString(), "important", "selection in earlier completed message survived reasoning + tool + 50 tokens");

// 4. Select text INSIDE the streaming message mid-stream; more tokens arrive -> selection + DOM node preserved!
const streamEl = scrollEl.querySelector(".msg-stream");
const paraEl = streamEl.querySelector("p.stream-para");
assert.ok(paraEl && paraEl.firstChild && paraEl.firstChild.nodeType === 3);
const paraTextNodeBefore = paraEl.firstChild;
const r2 = documentMock.createRange();
r2.setStart(paraTextNodeBefore, 6); // "beta"
r2.setEnd(paraTextNodeBefore, 10);
selection.removeAllRanges();
selection.addRange(r2);
assert.equal(selection.toString(), "beta");

// Also verify auto-scroll does NOT yank scrollTop while selection is active!
scrollEl.scrollTop = 120;
for (let i = 51; i <= 80; i++) {
  sandbox.handleTokenDelta({ bot_id: "bot-1", payload: { delta: "more" + i + " ", seq: 100 + i } });
}
assert.strictEqual(streamEl.querySelector("p.stream-para"), paraEl, "streaming <p> node must not be replaced on token_delta");
assert.strictEqual(paraEl.firstChild, paraTextNodeBefore, "streaming Text node must be extended in place via appendData");
assert.equal(selection.toString(), "beta", "selection inside streaming message survived 30 more tokens");
assert.equal(scrollEl.scrollTop, 120, "auto-scroll must not yank scrollTop while user has active selection");

// Also verify a new paragraph arriving preserves selection in paragraph 1
sandbox.handleTokenDelta({ bot_id: "bot-1", payload: { delta: "\n\nSecond paragraph starts here.", seq: 200 } });
assert.strictEqual(streamEl.querySelectorAll("p.stream-para")[0], paraEl, "paragraph 1 stays identical when paragraph 2 starts");
assert.equal(selection.toString(), "beta", "selection in paragraph 1 survives paragraph 2 creation");

// 5. Active pointer drag inside .msg-stream defers finalization until pointerup, then restores selection!
fireListeners(docListeners, "pointerdown", { pointerType: "mouse", button: 0, target: paraEl });
const finalContent = streams.get("bot-1").content;
streams.delete("bot-1");
botStates.set("bot-1", { state: "sleeping", current_activity: "" });
threads.get("bot-1").messages.push({
  seq: 5,
  role: "assistant",
  event_type: "assistant_reply",
  content: finalContent,
  created_at: "2026-12-21T10:01:00Z",
});
sandbox.updateTileTimeline(tileEl, bot, pod, { scroll: "assistant", targetMsgSeq: 5 });
assert.ok(scrollEl.querySelector(".msg-stream"), "finalization deferred while pointer button is held inside .msg-stream");
assert.equal(selection.toString(), "beta", "selection undisturbed while dragging");

// Release pointer -> deferred finalization flushes and restores selection in finalized markdown!
fireListeners(winListeners, "pointerup", {});
assert.equal(scrollEl.querySelector(".msg-stream"), null, "stream replaced once pointer released");
const finalMsgEl = scrollEl.querySelector('.msg.assistant.final[data-msg-seq="5"]');
assert.ok(finalMsgEl, "finalized assistant turn mounted");
assert.strictEqual(scrollEl.querySelector('.msg.assistant.final[data-msg-seq="2"]'), msg2Before, "earlier completed message STILL identical after finalization");
assert.equal(selection.toString(), "beta", "selection inside streaming message restored onto finalized markdown");

// 6. Final rendered DOM of the finalized message matches a full renderTimeline render!
const fullTmp = makeElement("div");
fullTmp.innerHTML = sandbox.renderTimeline(bot, threads.get("bot-1"), pod);
const fullFinalEl = fullTmp.querySelector('.msg.assistant.final[data-msg-seq="5"]');
assert.equal(finalMsgEl.innerHTML, fullFinalEl.innerHTML, "finalized message DOM must match full renderTimeline output");

// 7. Reasoning stream inside .stream-thought-live preserves Text node & selection across reasoning_delta!
selection.removeAllRanges();
botStates.set("bot-1", { state: "thinking", current_activity: "" });
sandbox.handleReasoningDelta({ bot_id: "bot-1", payload: { delta: "First thought phrase ", seq: 301 } });
const liveThoughtEl = scrollEl.querySelector(".stream-thought-live");
assert.ok(liveThoughtEl && liveThoughtEl.firstChild && liveThoughtEl.firstChild.nodeType === 3);
const ltTextNode = liveThoughtEl.firstChild;
const r3 = documentMock.createRange();
r3.setStart(ltTextNode, 6); // "thought"
r3.setEnd(ltTextNode, 13);
selection.addRange(r3);
assert.equal(selection.toString(), "thought");
for (let i = 2; i <= 15; i++) {
  sandbox.handleReasoningDelta({ bot_id: "bot-1", payload: { delta: "more" + i + " ", seq: 300 + i } });
}
assert.strictEqual(liveThoughtEl.firstChild, ltTextNode, "live thought Text node preserved via appendData");
assert.equal(selection.toString(), "thought", "selection inside live thought box survived 14 reasoning deltas");

// 8. Multi-paragraph selection inside .msg-stream (including **strong** markdown) survives stream finalization!
selection.removeAllRanges();
streams.delete("bot-1");
botStates.set("bot-1", { state: "thinking", current_activity: "" });
const multiParaMd = "Alpha paragraph with unique phrase.\n\nBeta paragraph with **strong emphasis** and end.";
sandbox.handleTokenDelta({ bot_id: "bot-1", payload: { delta: multiParaMd, seq: 401 } });
const mpStreamEl = scrollEl.querySelector(".msg-stream");
const mpParas = mpStreamEl.querySelectorAll("p.stream-para");
assert.equal(mpParas.length, 2, "two streaming paragraphs rendered");
const mpRange = documentMock.createRange();
mpRange.setStart(mpParas[0].firstChild, mpParas[0].firstChild.data.indexOf("unique phrase."));
mpRange.setEnd(mpParas[1].firstChild, mpParas[1].firstChild.data.indexOf(" and end."));
selection.removeAllRanges();
selection.addRange(mpRange);
assert.ok(selection.toString().includes("unique phrase.") && selection.toString().includes("**strong emphasis**"));

streams.delete("bot-1");
botStates.set("bot-1", { state: "sleeping", current_activity: "" });
threads.get("bot-1").messages.push({
  seq: 20,
  role: "assistant",
  event_type: "assistant_reply",
  content: multiParaMd,
  created_at: "2026-12-21T10:02:00Z",
});
sandbox.updateTileTimeline(tileEl, bot, pod, { scroll: "assistant", targetMsgSeq: 20 });
assert.equal(selection.isCollapsed, false, "multi-paragraph selection must not collapse on stream finalization");
const mpFinalSel = selection.toString();
assert.ok(mpFinalSel.includes("unique phrase."), "restored multi-para selection keeps first-para start: " + mpFinalSel);
assert.ok(mpFinalSel.includes("Beta paragraph with strong emphasis"), "restored multi-para selection keeps second-para strong text: " + mpFinalSel);

// 9. Cross-message selection (starts in earlier msg 2, ends in .msg-stream) survives finalization!
selection.removeAllRanges();
botStates.set("bot-1", { state: "thinking", current_activity: "" });
const crossMd = "Fresh stream start.\n\nTail **marker** word continues.";
sandbox.handleTokenDelta({ bot_id: "bot-1", payload: { delta: crossMd, seq: 501 } });
const crossStream = scrollEl.querySelector(".msg-stream");
const crossParas = crossStream.querySelectorAll("p.stream-para");
const msg2Strong = msg2Before.querySelector("strong").firstChild;
const crossRange = documentMock.createRange();
crossRange.setStart(msg2Strong, 0);
crossRange.setEnd(crossParas[1].firstChild, crossParas[1].firstChild.data.indexOf(" word"));
selection.removeAllRanges();
selection.addRange(crossRange);
assert.ok(selection.toString().startsWith("important") && selection.toString().includes("Tail **marker**"));

streams.delete("bot-1");
botStates.set("bot-1", { state: "sleeping", current_activity: "" });
threads.get("bot-1").messages.push({
  seq: 21,
  role: "assistant",
  event_type: "assistant_reply",
  content: crossMd,
  created_at: "2026-12-21T10:03:00Z",
});
sandbox.updateTileTimeline(tileEl, bot, pod, { scroll: "assistant", targetMsgSeq: 21 });
assert.equal(selection.isCollapsed, false, "cross-message selection must survive finalization");
assert.strictEqual(selection.anchorNode, msg2Strong, "earlier message anchor node preserved untouched");
const crossFinalSel = selection.toString();
assert.ok(crossFinalSel.startsWith("important"), "cross-message selection keeps earlier start");
assert.ok(crossFinalSel.includes("Tail marker"), "cross-message selection preserves finalized tail: " + crossFinalSel);

// 10. Activity step & interim note signatures stay in WeakMaps (never written to data-step-sig / data-note-text)
sandbox.state.openGroups.add("act:bot-1:30");
botStates.set("bot-1", { state: "running_tool", current_activity: "bash" });
threads.get("bot-1").messages.push(
  { seq: 30, role: "assistant", event_type: "assistant_reply", content: "Interim note body", tool_calls: [{ id: "tc-big", type: "function", function: { name: "bash", arguments: '{"command":"echo big"}' } }] },
  { seq: 31, role: "tool", event_type: "tool_result", tool_call_id: "tc-big", content: "HUGE_OUTPUT_PAYLOAD" }
);
sandbox.updateTileTimeline(tileEl, bot, pod, { scroll: "bottom" });
const bigStepEl = scrollEl.querySelector('.activity-step[data-step-key="tool:tc-big"]');
const bigNoteEl = scrollEl.querySelector('.turn-interim-note[data-step-seq="30"]');
assert.ok(bigStepEl && bigNoteEl, "step and interim note mounted");
assert.equal("stepSig" in bigStepEl.dataset, false, "large step signature must not be duplicated into data-step-sig DOM attribute");
assert.equal("noteText" in bigNoteEl.dataset, false, "interim note text must not be duplicated into data-note-text DOM attribute");
`

	cmd := exec.Command(nodeBin, "-e", script)
	cmd.Env = append(os.Environ(), "TEST_CODE="+code)
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("chat selection stability VM test failed: %v\n%s", err, string(out))
	}
}

// TestChatSelectionMarkdownFinalizeVM runs the real bundled marked.min.js +
// configureMarkdown + renderMarkdown + processAlerts + captureSelectionSnapshot +
// restoreSelectionSnapshot across all multi-line markdown, inline formatting,
// partial code fences, tables, nested lists, literal syntax, repeated text,
// cross-message, and fallback cases on stream finalization.
func TestChatSelectionMarkdownFinalizeVM(t *testing.T) {
	_, slice := appJSForVM(t)
	nodeBin := findNodeBinary()
	if nodeBin == "" {
		t.Skip("node binary not available for markdown selection finalize VM test")
	}

	markedBytes, err := os.ReadFile("../../web/vendor/marked.min.js")
	if err != nil {
		t.Fatalf("read web/vendor/marked.min.js: %v", err)
	}

	code := strings.Join([]string{
		slice("const ESC_MAP =", "function num("),
		slice("// 2. Markdown + Mermaid", "// ---- Code blocks:"),
		slice("function estimateTableCols(", "function renderStreaming("),
		slice("function nodeInsideContainer(", "function hydrateTimelineNode("),
	}, "\n")

	script := `
const assert = require("node:assert/strict");
const vm = require("node:vm");

function decodeEntities(s) {
  return String(s || "")
    .replace(/&lt;/g, "<")
    .replace(/&gt;/g, ">")
    .replace(/&quot;/g, '"')
    .replace(/&#39;|&apos;/g, "'")
    .replace(/&amp;/g, "&");
}

function makeClassList(el) {
  const set = new Set();
  const sync = () => { el._className = [...set].join(" "); };
  return {
    _reset(str) {
      set.clear();
      for (const c of String(str || "").split(/\s+/).filter(Boolean)) set.add(c);
      sync();
    },
    add(...cs) { cs.forEach((c) => c && set.add(c)); sync(); },
    remove(...cs) { cs.forEach((c) => set.delete(c)); sync(); },
    contains(c) { return set.has(c); },
  };
}

function camelKey(attr) {
  return attr.slice(5).replace(/-([a-z])/g, (_, ch) => ch.toUpperCase());
}

function makeTextNode(data) {
  return {
    nodeType: 3,
    data: String(data ?? ""),
    parentNode: null,
    get textContent() { return this.data; },
    set textContent(v) { this.data = String(v ?? ""); },
    get nextSibling() {
      if (!this.parentNode) return null;
      const a = this.parentNode.childNodes;
      const i = a.indexOf(this);
      return i >= 0 ? a[i + 1] || null : null;
    },
    get previousSibling() {
      if (!this.parentNode) return null;
      const a = this.parentNode.childNodes;
      const i = a.indexOf(this);
      return i > 0 ? a[i - 1] || null : null;
    },
    appendData(str) { this.data += String(str ?? ""); },
    deleteData(off, count) { this.data = this.data.slice(0, off) + this.data.slice(off + count); },
    replaceData(off, count, str) { this.data = this.data.slice(0, off) + String(str ?? "") + this.data.slice(off + count); },
    remove() {
      if (!this.parentNode) return;
      const a = this.parentNode.childNodes;
      const i = a.indexOf(this);
      if (i >= 0) a.splice(i, 1);
      this.parentNode = null;
    },
  };
}

function parseHTMLInto(parent, html) {
  parent.childNodes.length = 0;
  const s = String(html || "");
  const stack = [parent];
  const voidTags = new Set(["br", "hr", "img", "input", "meta", "link"]);
  const tagRe = /<!--[\s\S]*?-->|<\/([a-zA-Z0-9-]+)\s*>|<([a-zA-Z0-9-]+)((?:\s+[^<>]*?)?)\s*(\/?)>/g;
  let last = 0;
  let m;
  while ((m = tagRe.exec(s)) !== null) {
    if (m.index > last) {
      const txt = decodeEntities(s.slice(last, m.index));
      if (txt) stack[stack.length - 1].appendChild(makeTextNode(txt));
    }
    last = tagRe.lastIndex;
    if (m[0].startsWith("<!--")) continue;
    if (m[1]) {
      const closeTag = m[1].toUpperCase();
      for (let i = stack.length - 1; i > 0; i--) {
        if (stack[i].tagName === closeTag) { stack.length = i; break; }
      }
      continue;
    }
    const tag = m[2];
    const attrStr = m[3] || "";
    const selfClose = Boolean(m[4]) || voidTags.has(tag.toLowerCase());
    const el = makeElement(tag);
    const attrRe = /([a-zA-Z0-9_:-]+)(?:\s*=\s*(?:"([^"]*)"|'([^']*)'|([^\s"'=<>]+)))?/g;
    let am;
    while ((am = attrRe.exec(attrStr)) !== null) {
      const name = am[1];
      const val = am[2] !== undefined ? decodeEntities(am[2]) : am[3] !== undefined ? decodeEntities(am[3]) : am[4] !== undefined ? decodeEntities(am[4]) : "";
      if (name === "class") el.className = val;
      else if (name === "id") el.id = val;
      else if (name === "hidden") el.hidden = true;
      else if (name.startsWith("data-")) el.dataset[camelKey(name)] = val;
      else el.attrs[name] = val;
    }
    stack[stack.length - 1].appendChild(el);
    if (!selfClose) stack.push(el);
  }
  if (last < s.length) {
    const txt = decodeEntities(s.slice(last));
    if (txt) stack[stack.length - 1].appendChild(makeTextNode(txt));
  }
}

function matchesSelectorPart(el, sel) {
  if (!el || el.nodeType !== 1) return false;
  let rest = sel.trim();
  if (!rest) return false;
  if (rest.startsWith(":scope >")) rest = rest.slice(":scope >".length).trim();
  const parts = rest.split(/\s+/);
  if (parts.length > 1) {
    if (!matchesSelectorPart(el, parts[parts.length - 1])) return false;
    let cur = el.parentNode;
    for (let i = parts.length - 2; i >= 0; i--) {
      while (cur && !matchesSelectorPart(cur, parts[i])) cur = cur.parentNode;
      if (!cur) return false;
      cur = cur.parentNode;
    }
    return true;
  }
  const attrRe = /\[([a-zA-Z0-9_-]+)(?:="([^"]*)")?\]/g;
  const attrs = [];
  rest = rest.replace(attrRe, (_, k, v) => { attrs.push([k, v]); return ""; });
  const tagMatch = rest.match(/^([a-zA-Z0-9-]+)/);
  if (tagMatch) {
    if (el.tagName !== tagMatch[1].toUpperCase()) return false;
    rest = rest.slice(tagMatch[1].length);
  }
  const classes = rest.split(".").filter(Boolean);
  for (const c of classes) if (!el.classList.contains(c)) return false;
  for (const [k, v] of attrs) {
    if (k.startsWith("data-")) {
      const dk = camelKey(k);
      if (!(dk in el.dataset)) return false;
      if (v !== undefined && String(el.dataset[dk]) !== v) return false;
    } else if (!(k in el.attrs) || (v !== undefined && String(el.attrs[k]) !== v)) return false;
  }
  return true;
}

function matchesSelector(el, sel) {
  return String(sel || "").split(",").some((p) => matchesSelectorPart(el, p));
}

function makeElement(tag) {
  const el = {
    nodeType: 1,
    tagName: String(tag || "div").toUpperCase(),
    id: "",
    _className: "",
    dataset: {},
    attrs: {},
    hidden: false,
    isConnected: true,
    parentNode: null,
    childNodes: [],
    get className() { return this._className; },
    set className(v) { this.classList._reset(v); },
    get children() { return this.childNodes.filter((c) => c.nodeType === 1); },
    get firstChild() { return this.childNodes[0] || null; },
    get lastChild() { return this.childNodes[this.childNodes.length - 1] || null; },
    get firstElementChild() { return this.children[0] || null; },
    get nextSibling() {
      if (!this.parentNode) return null;
      const a = this.parentNode.childNodes;
      const i = a.indexOf(this);
      return i >= 0 ? a[i + 1] || null : null;
    },
    get previousSibling() {
      if (!this.parentNode) return null;
      const a = this.parentNode.childNodes;
      const i = a.indexOf(this);
      return i > 0 ? a[i - 1] || null : null;
    },
    get textContent() { return this.childNodes.map((c) => c.textContent).join(""); },
    set textContent(v) { this.childNodes.length = 0; const s = String(v ?? ""); if (s) this.appendChild(makeTextNode(s)); },
    get innerHTML() {
      return this.childNodes.map((c) => {
        if (c.nodeType === 3) return c.data;
        const cls = c._className ? ' class="' + c._className + '"' : "";
        return "<" + c.tagName.toLowerCase() + cls + ">" + c.innerHTML + "</" + c.tagName.toLowerCase() + ">";
      }).join("");
    },
    set innerHTML(v) { parseHTMLInto(this, v); },
    get outerHTML() {
      const cls = this._className ? ' class="' + this._className + '"' : "";
      return "<" + this.tagName.toLowerCase() + cls + ">" + this.innerHTML + "</" + this.tagName.toLowerCase() + ">";
    },
    appendChild(child) { if (child.parentNode) child.remove(); child.parentNode = this; this.childNodes.push(child); return child; },
    insertBefore(child, ref) {
      if (child.parentNode) child.remove();
      child.parentNode = this;
      if (!ref) { this.childNodes.push(child); return child; }
      const i = this.childNodes.indexOf(ref);
      if (i >= 0) this.childNodes.splice(i, 0, child); else this.childNodes.push(child);
      return child;
    },
    replaceChild(fresh, old) {
      if (fresh.parentNode) fresh.remove();
      const i = this.childNodes.indexOf(old);
      if (i >= 0) { old.parentNode = null; fresh.parentNode = this; this.childNodes[i] = fresh; }
      return old;
    },
    replaceWith(fresh) { if (this.parentNode) this.parentNode.replaceChild(fresh, this); },
    removeChild(child) { const i = this.childNodes.indexOf(child); if (i >= 0) { this.childNodes.splice(i, 1); child.parentNode = null; } return child; },
    remove() { if (this.parentNode) this.parentNode.removeChild(this); },
    contains(node) { let cur = node; while (cur) { if (cur === this) return true; cur = cur.parentNode; } return false; },
    querySelectorAll(sel) {
      const out = [];
      const direct = String(sel).startsWith(":scope >");
      const walk = (n) => {
        for (const c of n.childNodes) {
          if (c.nodeType === 1) {
            if (matchesSelector(c, sel)) out.push(c);
            if (!direct) walk(c);
          }
        }
      };
      walk(this);
      return out;
    },
    querySelector(sel) { return this.querySelectorAll(sel)[0] || null; },
  };
  el.classList = makeClassList(el);
  return el;
}

function makeSelection(docRoot) {
  let range = null;
  let anchor = null;
  let focus = null;
  function isAttached(n) { return Boolean(n && docRoot.contains(n)); }
  function liveRange() {
    if (!range) return null;
    if (!isAttached(range.startContainer) || !isAttached(range.endContainer)) { range = null; anchor = null; focus = null; return null; }
    return range;
  }
  function docOrderNodes() {
    const tns = [];
    const walk = (n) => {
      for (const c of n.childNodes || []) {
        if (c.nodeType === 3) tns.push(c);
        else if (c.nodeType === 1) walk(c);
      }
    };
    walk(docRoot);
    return tns;
  }
  return {
    get rangeCount() { return liveRange() ? 1 : 0; },
    get isCollapsed() { const r = liveRange(); return !r || (r.startContainer === r.endContainer && r.startOffset === r.endOffset); },
    get anchorNode() { return liveRange() ? (anchor ? anchor.node : range.startContainer) : null; },
    get anchorOffset() { return liveRange() ? (anchor ? anchor.offset : range.startOffset) : 0; },
    get focusNode() { return liveRange() ? (focus ? focus.node : range.endContainer) : null; },
    get focusOffset() { return liveRange() ? (focus ? focus.offset : range.endOffset) : 0; },
    getRangeAt(i) { const r = liveRange(); if (!r || i !== 0) throw new Error("no range"); return r; },
    removeAllRanges() { range = null; anchor = null; focus = null; },
    addRange(r) {
      range = { ...r };
      anchor = { node: r.startContainer, offset: r.startOffset };
      focus = { node: r.endContainer, offset: r.endOffset };
    },
    setBaseAndExtent(an, ao, fn, fo) {
      anchor = { node: an, offset: ao };
      focus = { node: fn, offset: fo };
      const tns = docOrderNodes();
      const ai = tns.indexOf(an);
      const fi = tns.indexOf(fn);
      if (ai > fi || (ai === fi && ao > fo)) {
        range = { startContainer: fn, startOffset: fo, endContainer: an, endOffset: ao };
      } else {
        range = { startContainer: an, startOffset: ao, endContainer: fn, endOffset: fo };
      }
    },
    toString() {
      const r = liveRange();
      if (!r) return "";
      if (r.startContainer === r.endContainer && r.startContainer.nodeType === 3) {
        return r.startContainer.data.slice(r.startOffset, r.endOffset);
      }
      const tns = docOrderNodes();
      const si = tns.indexOf(r.startContainer);
      const ei = tns.indexOf(r.endContainer);
      if (si < 0 || ei < 0 || si > ei) return "";
      let out = "";
      for (let i = si; i <= ei; i++) {
        const s = i === si ? r.startOffset : 0;
        const e = i === ei ? r.endOffset : tns[i].data.length;
        const chunk = tns[i].data.slice(s, e);
        if (i > si && chunk && out && !out.endsWith("\n") && !out.endsWith(" ")) {
          const prevP = tns[i - 1].parentNode;
          const curP = tns[i].parentNode;
          if (prevP !== curP) out += "\n";
        }
        out += chunk;
      }
      return out;
    },
  };
}

const rootDoc = makeElement("body");
const selection = makeSelection(rootDoc);
const documentMock = {
  createElement: (tag) => makeElement(tag),
  createTextNode: (t) => makeTextNode(t),
  createRange: () => ({
    startContainer: null, startOffset: 0, endContainer: null, endOffset: 0,
    setStart(n, o) { this.startContainer = n; this.startOffset = o; },
    setEnd(n, o) { this.endContainer = n; this.endOffset = o; },
  }),
  addEventListener: () => {},
  activeElement: null,
};
const windowMock = {
  getSelection: () => selection,
  addEventListener: () => {},
};
const sandbox = {
  window: windowMock,
  globalThis: null,
  self: null,
  document: documentMock,
  location: { origin: "http://localhost:8080" },
  URL,
  Map, Set, WeakMap, Date, Math, Number, String, Boolean, Array, Object, JSON, RegExp, Error,
  decodeURIComponent,
};
sandbox.globalThis = sandbox;
sandbox.self = sandbox;
vm.createContext(sandbox);
vm.runInContext(process.env.MARKED_CODE, sandbox);
sandbox.window.marked = sandbox.marked || sandbox.window.marked;
vm.runInContext(process.env.TEST_CODE, sandbox);
sandbox.configureMarkdown();

// Helper: wrap <pre><code> in .code-block with .code-block-head just like hydrateVisuals does.
function finalizeMessageEl(md) {
  const msg = makeElement("div");
  msg.className = "msg assistant final";
  const content = makeElement("div");
  content.className = "msg-content";
  content.innerHTML = sandbox.renderMarkdown(md);
  sandbox.processAlerts(content);
  for (const pre of [...content.querySelectorAll("pre")]) {
    const code = pre.querySelector("code");
    if (!code) continue;
    const langM = (code.className || "").match(/language-([\w#+\-./]+)/);
    const lang = langM ? langM[1] : "code";
    const wrap = makeElement("div");
    wrap.className = "code-block";
    const head = makeElement("div");
    head.className = "code-block-head";
    head.innerHTML = '<span class="code-lang">' + lang + '</span><button class="code-copy">Copy</button>';
    const preParent = pre.parentNode;
    preParent.replaceChild(wrap, pre);
    wrap.appendChild(head);
    wrap.appendChild(pre);
  }
  msg.appendChild(content);
  return msg;
}

function streamMessageEl(md) {
  const msg = makeElement("div");
  msg.className = "msg assistant final msg-stream";
  const content = makeElement("div");
  content.className = "msg-content";
  const sc = makeElement("div");
  sc.className = "stream-content stream-blocks";
  sandbox.reconcileStreamContent(sc, md);
  content.appendChild(sc);
  msg.appendChild(content);
  return msg;
}

// Select exact substring [needle] (occurrence idx) across text nodes in streamEl.
function selectSubstringIn(rootEl, needle, occurrence = 0) {
  const tns = [];
  const walk = (n) => {
    for (const c of n.childNodes || []) {
      if (c.nodeType === 3) tns.push(c);
      else if (c.nodeType === 1 && !sandbox.isSelectionSkippedElement(c)) walk(c);
    }
  };
  walk(rootEl);
  // Build raw string joining text nodes across distinct <p class="stream-para"> with \n\n
  // and within rendered tables with space, matching DOM text structure.
  let raw = "";
  const spans = [];
  let prevPara = null;
  for (const tn of tns) {
    let para = tn.parentNode;
    while (para && para !== rootEl && !para.classList.contains("stream-para") && para.tagName !== "TR" && para.tagName !== "TD" && para.tagName !== "TH") {
      para = para.parentNode;
    }
    if (prevPara && para !== prevPara && raw.length > 0) {
      const sep = para && para.classList.contains("stream-para") ? "\n\n" : " ";
      raw += sep;
    }
    const start = raw.length;
    raw += tn.data;
    spans.push({ node: tn, start, end: raw.length });
    prevPara = para;
  }
  let pos = -1;
  let from = 0;
  for (let k = 0; k <= occurrence; k++) {
    pos = raw.indexOf(needle, from);
    assert.ok(pos >= 0, "could not find test needle " + JSON.stringify(needle) + " in " + JSON.stringify(raw));
    from = pos + 1;
  }
  const endPos = pos + needle.length;
  let startB = null;
  let endB = null;
  for (const sp of spans) {
    if (!startB && pos >= sp.start && pos < sp.end) startB = { node: sp.node, offset: pos - sp.start };
    if (endPos > sp.start && endPos <= sp.end) endB = { node: sp.node, offset: endPos - sp.start };
  }
  assert.ok(startB && endB, "could not map test needle bounds for " + JSON.stringify(needle));
  const r = documentMock.createRange();
  r.setStart(startB.node, startB.offset);
  r.setEnd(endB.node, endB.offset);
  selection.removeAllRanges();
  selection.addRange(r);
}

function normSelText() {
  const r = selection.getRangeAt(0);
  const content = r.startContainer.parentNode;
  let scope = content;
  while (scope && !scope.classList.contains("msg-content")) scope = scope.parentNode;
  const aPt = { node: r.startContainer, offset: r.startOffset, normOffset: -1 };
  const fPt = { node: r.endContainer, offset: r.endOffset, normOffset: -1 };
  const map = sandbox.buildNormalizedTextMap(scope, [aPt, fPt]);
  return map.norm.slice(aPt.normOffset, fPt.normOffset).trim();
}

function verifyFinalizeCase(name, md, rawNeedle, expectedNorm, opts = {}) {
  rootDoc.childNodes.length = 0;
  const streamEl = streamMessageEl(md);
  rootDoc.appendChild(streamEl);
  selectSubstringIn(streamEl.querySelector(".msg-content"), rawNeedle, opts.occurrence || 0);
  const snap = sandbox.captureSelectionSnapshot(streamEl);
  assert.ok(snap, name + ": captureSelectionSnapshot returned null");
  const finalEl = finalizeMessageEl(md);
  rootDoc.replaceChild(finalEl, streamEl);
  const ok = sandbox.restoreSelectionSnapshot(finalEl, snap);
  assert.equal(ok, true, name + ": restoreSelectionSnapshot returned false");
  assert.equal(selection.isCollapsed, false, name + ": selection collapsed");
  const got = normSelText();
  if (typeof expectedNorm === "string") {
    assert.equal(got, expectedNorm, name + ": restored text mismatch");
  } else if (typeof expectedNorm === "function") {
    expectedNorm(got, finalEl);
  }
}

// Checker repro 1: bullet list (partial line 1 + lines 2-3, and full list)
verifyFinalizeCase(
  "bullet-list-partial-start",
  "- First bullet item\n- Second bullet item\n- Third bullet item",
  "First bullet item\n- Second bullet item\n- Third bullet item",
  "First bullet item Second bullet item Third bullet item"
);
verifyFinalizeCase(
  "bullet-list-full",
  "- First bullet item\n- Second bullet item\n- Third bullet item",
  "- First bullet item\n- Second bullet item\n- Third bullet item",
  "First bullet item Second bullet item Third bullet item"
);

// Checker repro 2: numbered list (full list + starting after "1. " + starting mid-item 1)
verifyFinalizeCase(
  "numbered-list-full",
  "1. Step alpha\n2. Step beta\n3. Step gamma",
  "1. Step alpha\n2. Step beta\n3. Step gamma",
  "Step alpha Step beta Step gamma"
);
verifyFinalizeCase(
  "numbered-list-after-marker",
  "1. Step alpha\n2. Step beta\n3. Step gamma",
  "Step alpha\n2. Step beta\n3. Step gamma",
  "Step alpha Step beta Step gamma"
);
verifyFinalizeCase(
  "numbered-list-mid-first",
  "1. Step alpha\n2. Step beta\n3. Step gamma",
  "alpha\n2. Step beta\n3. Step gamma",
  "alpha Step beta Step gamma"
);

// Checker repro 3: heading + blockquote + paragraphs
verifyFinalizeCase(
  "heading-quote-full",
  "Intro line.\n\n## Big Heading\n\n> Quoted line\n\nOutro line.",
  "Intro line.\n\n## Big Heading\n\n> Quoted line\n\nOutro line.",
  "Intro line. Big Heading Quoted line Outro line."
);
verifyFinalizeCase(
  "heading-only-no-hashes",
  "Intro line.\n\n## Big Heading\n\nOutro line.",
  "Big Heading",
  "Big Heading"
);

// Checker repro 4: bold + link + inline code with snake_case underscores
verifyFinalizeCase(
  "bold-link-inline-code-underscores",
  "Lead **bold text** and [Ratchet Docs](https://example.com/docs) with \x60inline_fn()\x60 tail.",
  "**bold text** and [Ratchet Docs](https://example.com/docs) with \x60inline_fn()\x60 ",
  "bold text and Ratchet Docs with inline_fn()"
);

// Checker repro 5: fenced code block with info string
const FENCE = "\x60\x60\x60";
verifyFinalizeCase(
  "fenced-code-with-info-string",
  "Before code.\n\n" + FENCE + "js\nconst val = 42;\n" + FENCE + "\n\nAfter code.",
  "Before code.\n\n" + FENCE + "js\nconst val = 42;\n" + FENCE + "\n\nAfter code.",
  "Before code. const val = 42; After code."
);

// Extra 6: nested list (full, 4-space indented start, after nested bullet marker)
verifyFinalizeCase(
  "nested-list-full",
  "- Parent\n  - Child one\n    - Grandchild\n  - Child two",
  "- Parent\n  - Child one\n    - Grandchild\n  - Child two",
  "Parent Child one Grandchild Child two"
);
verifyFinalizeCase(
  "nested-list-4space-subitem",
  "- Parent\n  - Child one\n    - Grandchild\n  - Child two",
  "    - Grandchild\n  - Child two",
  "Grandchild Child two"
);
verifyFinalizeCase(
  "nested-list-after-child-marker",
  "- Parent\n  - Child one\n    - Grandchild\n  - Child two",
  "Child one\n    - Grandchild\n  - Child two",
  "Child one Grandchild Child two"
);

// Extra 7: GFM table (already-rendered table-done segment + raw table body rows)
{
  const tableMd = "Summary:\n\n| Name | Score |\n| --- | --- |\n| Alpha | 100 |\n| Beta | 200 |\n\nDone.";
  rootDoc.childNodes.length = 0;
  const streamEl = streamMessageEl(tableMd);
  rootDoc.appendChild(streamEl);
  const tds = streamEl.querySelectorAll("td");
  assert.equal(tds.length, 4, "streamed table-done has 4 body cells");
  const r = documentMock.createRange();
  r.setStart(tds[0].firstChild, 0);
  r.setEnd(tds[3].firstChild, tds[3].firstChild.data.length);
  selection.removeAllRanges();
  selection.addRange(r);
  const snap = sandbox.captureSelectionSnapshot(streamEl);
  const finalEl = finalizeMessageEl(tableMd);
  rootDoc.replaceChild(finalEl, streamEl);
  assert.equal(sandbox.restoreSelectionSnapshot(finalEl, snap), true, "gfm-table-done restore");
  assert.equal(normSelText(), "Alpha 100 Beta 200");
}
{
  // Also test raw markdown table body rows (before table-done parsing)
  const rawTableMd = "| Name | Score |\n| --- | --- |\n| Alpha | 100 |\n| Beta | 200 |";
  rootDoc.childNodes.length = 0;
  const streamEl = makeElement("div");
  streamEl.className = "msg assistant final msg-stream";
  const content = makeElement("div");
  content.className = "msg-content";
  const sc = makeElement("div");
  sc.className = "stream-content stream-blocks";
  const seg = makeElement("div");
  seg.className = "stream-seg";
  seg.dataset.segKind = "text";
  const p = makeElement("p");
  p.className = "stream-para";
  p.appendChild(makeTextNode(rawTableMd));
  seg.appendChild(p);
  sc.appendChild(seg);
  content.appendChild(sc);
  streamEl.appendChild(content);
  rootDoc.appendChild(streamEl);
  selectSubstringIn(content, "| Alpha | 100 |\n| Beta | 200 |");
  const snap = sandbox.captureSelectionSnapshot(streamEl);
  const finalEl = finalizeMessageEl(rawTableMd);
  rootDoc.replaceChild(finalEl, streamEl);
  assert.equal(sandbox.restoreSelectionSnapshot(finalEl, snap), true, "raw table body rows restore");
  assert.equal(normSelText(), "Alpha 100 Beta 200");
}

// Extra 8: partially selected code fences (before->inside, inside->after, inside->inside, open-line->inside)
const pyCodeMd = "Intro.\n\n" + FENCE + "python\n# keep_comment\ndef foo_bar():\n    return 42 * 2\n" + FENCE + "\n\nOutro.";
verifyFinalizeCase(
  "partial-fence-before-to-inside",
  pyCodeMd,
  "Intro.\n\n" + FENCE + "python\n# keep_comment\ndef foo_bar():",
  "Intro. # keep_comment def foo_bar():"
);
verifyFinalizeCase(
  "partial-fence-inside-to-after",
  pyCodeMd,
  "return 42 * 2\n" + FENCE + "\n\nOutro.",
  "return 42 * 2 Outro."
);
verifyFinalizeCase(
  "partial-fence-strictly-inside",
  pyCodeMd,
  "# keep_comment\ndef foo_bar():",
  "# keep_comment def foo_bar():"
);
verifyFinalizeCase(
  "partial-fence-open-line-to-inside",
  pyCodeMd,
  FENCE + "python\n# keep_comment",
  "# keep_comment"
);

// Extra 9: link text only + partial links
verifyFinalizeCase(
  "link-text-only",
  "See [Ratchet Docs](https://example.com/docs) now.",
  "Ratchet Docs",
  "Ratchet Docs"
);
verifyFinalizeCase(
  "link-partial-open",
  "See [Ratchet Docs](https://example.com/docs) now.",
  "See [Ratchet Docs",
  "See Ratchet Docs"
);
verifyFinalizeCase(
  "link-partial-close",
  "See [Ratchet Docs](https://example.com/docs) now.",
  "Docs](https://example.com/docs) now.",
  "Docs now."
);

// Extra 10: inline delimiter boundary combinations (**, *, ~~, backtick code):
// starts-before/ends-inside, starts-inside/ends-after, both-inside, and spanning two spans.
{
  const boldMd = "See **bold text** here with more trailing words.";
  verifyFinalizeCase("bold-before-to-inside", boldMd, "See **bold", "See bold");
  verifyFinalizeCase("bold-inside-to-after", boldMd, "text** here", "text here");
  verifyFinalizeCase("bold-both-inside", boldMd, "old te", "old te");

  const italicMd = "See *italic words* here with trailing text.";
  verifyFinalizeCase("italic-before-to-inside", italicMd, "See *ital", "See ital");
  verifyFinalizeCase("italic-inside-to-after", italicMd, "words* here", "words here");
  verifyFinalizeCase("italic-both-inside", italicMd, "talic wo", "talic wo");

  const strikeMd = "Use ~~old_api deprecated~~ new_api here.";
  verifyFinalizeCase("strike-full", strikeMd, "~~old_api deprecated~~ new_api", "old_api deprecated new_api");
  verifyFinalizeCase("strike-before-to-inside", strikeMd, "Use ~~old_api", "Use old_api");
  verifyFinalizeCase("strike-inside-to-after", strikeMd, "deprecated~~ new_api", "deprecated new_api");
  verifyFinalizeCase("strike-both-inside", strikeMd, "api dep", "api dep");

  const codeMd = "Call \x60inline_fn_name()\x60 right now.";
  verifyFinalizeCase("code-before-to-inside", codeMd, "Call \x60inline_fn", "Call inline_fn");
  verifyFinalizeCase("code-inside-to-after", codeMd, "name()\x60 right", "name() right");
  verifyFinalizeCase("code-both-inside", codeMd, "line_fn_n", "line_fn_n");

  const twoSpansMd = "This is ~~old deprecated~~ and **new active** text.";
  verifyFinalizeCase("two-inline-spans-strike-to-bold", twoSpansMd, "deprecated~~ and **new", "deprecated and new");

  const codeToItalicMd = "Compare \x60first_fn()\x60 with *second option* today.";
  verifyFinalizeCase("two-inline-spans-code-to-italic", codeToItalicMd, "fn()\x60 with *second", "fn() with second");

  // Nested inline formatting: bold in italic, italic in bold, code inside either, links with emphasis, strikethrough.
  const boldInItalic = "See *italic **bold text** more* end.";
  verifyFinalizeCase("nested-bold-in-italic-before-to-inside", boldInItalic, "See *italic **bold", "See italic bold");
  verifyFinalizeCase("nested-bold-in-italic-inside-to-after", boldInItalic, "text** more* end.", "text more end.");

  const italicInBold = "See **bold *italic text* more** end.";
  verifyFinalizeCase("nested-italic-in-bold-before-to-inside", italicInBold, "See **bold *ital", "See bold ital");
  verifyFinalizeCase("nested-italic-in-bold-inside-to-after", italicInBold, "text* more** end.", "text more end.");

  const codeInItalic = "See *italic \x60code_fn()\x60 more* end.";
  verifyFinalizeCase("nested-code-in-italic-before-to-inside", codeInItalic, "See *italic \x60code_fn", "See italic code_fn");

  const linkWithEm = "See [**bold text** and *italic*](https://example.com) now.";
  verifyFinalizeCase("nested-link-with-emphasis-inside", linkWithEm, "text** and *ital", "text and ital");

  const strikeNested = "See ~~strike **bold** and *italic* more~~ end.";
  verifyFinalizeCase("nested-strike-with-bold-italic", strikeNested, "ld** and *it", "ld and it");
}

// Extra 11: literal asterisks and underscores that are NOT markup
verifyFinalizeCase(
  "literal-asterisks-and-underscores",
  "Compute 2 * 3 * 4 and my_var_name_1 = a_b * c_d today.",
  "2 * 3 * 4 and my_var_name_1 = a_b * c_d",
  "2 * 3 * 4 and my_var_name_1 = a_b * c_d"
);

// Extra 12: repeated phrase picks the occurrence nearest relative position (2nd occurrence)
verifyFinalizeCase(
  "repeated-phrase-second-occurrence",
  "Header.\n\nThe quick **fox** jumps.\n\nMiddle filler text here.\n\nThe quick **fox** jumps.",
  "The quick **fox** jumps.",
  (got, finalEl) => {
    assert.equal(got, "The quick fox jumps.");
    const ps = finalEl.querySelectorAll("p");
    assert.ok(ps[3].contains(selection.anchorNode), "must restore inside the 4th <p> (2nd occurrence), not the 1st");
  },
  { occurrence: 1 }
);

// Extra 13: heading "# Title" vs literal "# Title" inside code fence must not cross-match
verifyFinalizeCase(
  "heading-vs-code-fence-heading-selected",
  "# Title\n\nMiddle paragraph.\n\n" + FENCE + "sh\n# Title\n" + FENCE,
  "# Title",
  (got, finalEl) => {
    assert.equal(got, "Title");
    const h1 = finalEl.querySelector("h1");
    assert.ok(h1 && h1.contains(selection.anchorNode), "must anchor in <h1>, not in code block");
  },
  { occurrence: 0 }
);
verifyFinalizeCase(
  "heading-vs-code-fence-code-selected",
  "# Title\n\nMiddle paragraph.\n\n" + FENCE + "sh\n# Title\n" + FENCE,
  "# Title",
  (got, finalEl) => {
    assert.equal(got, "# Title");
    const pre = finalEl.querySelector("pre");
    assert.ok(pre && pre.contains(selection.anchorNode), "must anchor in <pre> code block, not in <h1>");
  },
  { occurrence: 1 }
);

// Extra 14: unmatched / syntax-only selections MUST collapse cleanly (never select unrelated text!)
function verifyCollapsesOnFinalize(name, streamMd, finalMd, rawNeedle) {
  rootDoc.childNodes.length = 0;
  const streamEl = streamMessageEl(streamMd);
  rootDoc.appendChild(streamEl);
  selectSubstringIn(streamEl.querySelector(".msg-content"), rawNeedle, 0);
  const snap = sandbox.captureSelectionSnapshot(streamEl);
  assert.ok(snap, name + ": captureSelectionSnapshot returned null");
  const finalEl = finalizeMessageEl(finalMd);
  rootDoc.replaceChild(finalEl, streamEl);
  const ok = sandbox.restoreSelectionSnapshot(finalEl, snap);
  assert.equal(ok, false, name + ": restoreSelectionSnapshot must return false when unmatched");
  assert.equal(selection.isCollapsed, true, name + ": selection must collapse instead of selecting unrelated text");
}
verifyCollapsesOnFinalize(
  "server-replaced-text-collapses",
  "Original streamed paragraph alpha beta gamma.\n\nSecond streamed paragraph.",
  "Completely unrelated server replacement text that shares zero words.",
  "alpha beta gamma."
);
verifyCollapsesOnFinalize(
  "opening-code-fence-only-collapses",
  "Intro paragraph.\n\n" + FENCE + "js\nconst a = 1;\n" + FENCE + "\n\nOutro paragraph.",
  "Intro paragraph.\n\n" + FENCE + "js\nconst a = 1;\n" + FENCE + "\n\nOutro paragraph.",
  FENCE + "js"
);
verifyCollapsesOnFinalize(
  "link-url-only-collapses",
  "Visit [Docs](https://example.com/secret-path) today.\n\nSecond unrelated paragraph.",
  "Visit [Docs](https://example.com/secret-path) today.\n\nSecond unrelated paragraph.",
  "https://example.com/secret-path"
);
{
  // Cross-message selection where finalized message is completely replaced must collapse cleanly.
  rootDoc.childNodes.length = 0;
  const prevMsg = finalizeMessageEl("Earlier message anchor text.");
  const streamEl = streamMessageEl("Original streamed tail alpha beta.");
  rootDoc.appendChild(prevMsg);
  rootDoc.appendChild(streamEl);
  const outText = prevMsg.querySelector("p").firstChild;
  const inPara = streamEl.querySelector("p.stream-para").firstChild;
  const r = documentMock.createRange();
  r.setStart(outText, 8);
  r.setEnd(inPara, inPara.data.length);
  selection.removeAllRanges();
  selection.addRange(r);
  const snap = sandbox.captureSelectionSnapshot(streamEl);
  assert.equal(snap.mode, "cross");
  const finalEl = finalizeMessageEl("Totally different finalized replacement with zero overlap.");
  rootDoc.replaceChild(finalEl, streamEl);
  assert.equal(sandbox.restoreSelectionSnapshot(finalEl, snap), false, "unmatched cross-message must return false");
  assert.equal(selection.isCollapsed, true, "unmatched cross-message must collapse rather than selecting unrelated text");
}

// Extra 15: cross-message selection starting in earlier msg and ending in markdown list + inline_fn()
{
  rootDoc.childNodes.length = 0;
  const prevMsg = finalizeMessageEl("Earlier message anchor text.");
  const crossMd = "## Summary\n\n- First item\n- Second \x60inline_fn()\x60 item\n- Third item";
  const streamEl = streamMessageEl(crossMd);
  rootDoc.appendChild(prevMsg);
  rootDoc.appendChild(streamEl);
  const outText = prevMsg.querySelector("p").firstChild;
  const inPara = streamEl.querySelectorAll("p.stream-para")[1].firstChild;
  const endOff = inPara.data.indexOf(" item", inPara.data.indexOf("inline_fn()"));
  const r = documentMock.createRange();
  r.setStart(outText, 8);
  r.setEnd(inPara, endOff);
  selection.removeAllRanges();
  selection.addRange(r);
  const snap = sandbox.captureSelectionSnapshot(streamEl);
  assert.equal(snap.mode, "cross");
  const finalEl = finalizeMessageEl(crossMd);
  rootDoc.replaceChild(finalEl, streamEl);
  assert.equal(sandbox.restoreSelectionSnapshot(finalEl, snap), true);
  assert.equal(selection.isCollapsed, false);
  assert.strictEqual(selection.anchorNode, outText, "outside anchor node untouched");
  assert.equal(selection.anchorOffset, 8, "outside anchor offset untouched");
  const selStr = selection.toString();
  assert.ok(selStr.includes("inline_fn()"), "cross-message tail includes inline_fn(): " + selStr);
  assert.ok(!selStr.includes("Third item"), "cross-message tail stops before Third item: " + selStr);
}
`

	cmd := exec.Command(nodeBin, "-e", script)
	cmd.Env = append(os.Environ(), "TEST_CODE="+code, "MARKED_CODE="+string(markedBytes))
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("markdown selection finalize VM test failed: %v\n%s", err, string(out))
	}
}
