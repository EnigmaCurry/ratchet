package ui

import (
	"os"
	"os/exec"
	"strings"
	"testing"
)

func runTileOpenScrollVM(t *testing.T, testBody string) {
	t.Helper()
	_, slice := appJSForVM(t)
	nodeBin := findNodeBinary()
	if nodeBin == "" {
		t.Skip("node binary not available for tile-open-scroll VM test")
	}

	code := strings.Join([]string{
		tilesScriptForVM(t),
		slice("function flashTargetElement(", "function copyPermalinkBestEffort("),
		slice("const mountedTileEls = new Map();", "function updateTileHeadEl("),
		slice("function isNearBottom(el)", "function toolTileKindLabel("),
		slice("function replaceMainTree(", "function renderAll()"),
		slice("function jumpToAlertMsg(", "// ---------------------------------------------------------------------------\n// 9. Modals"),
		slice("async function loadThread(botId, opts = {})", "let resumeSyncPromise = null;"),
		slice("function smartScroll(", "function handleTokenDelta("),
	}, "\n")

	harness := `
const assert = require("node:assert/strict");
const vm = require("node:vm");

let nowMs = 1000;
let rafSeq = 0;
const rafQueue = [];
let timerSeq = 0;
const timers = new Map();
const resizeObservers = [];

function flushFrames(stepMs = 16, maxSteps = 20) {
  let steps = 0;
  while (rafQueue.length > 0 && steps < maxSteps) {
    steps++;
    nowMs += stepMs;
    const batch = rafQueue.splice(0, rafQueue.length);
    for (const item of batch) {
      if (!item.cancelled) item.fn(nowMs);
    }
  }
}

function advanceTime(ms) {
  const target = nowMs + ms;
  while (true) {
    let nextId = null;
    let nextAt = Infinity;
    for (const [id, entry] of timers) {
      if (entry.at <= target && entry.at < nextAt) {
        nextAt = entry.at;
        nextId = id;
      }
    }
    if (nextId === null) break;
    const entry = timers.get(nextId);
    timers.delete(nextId);
    nowMs = entry.at;
    entry.fn();
  }
  nowMs = target;
}

class MockResizeObserver {
  constructor(cb) {
    this.cb = cb;
    this.targets = new Set();
    resizeObservers.push(this);
  }
  observe(el) {
    this.targets.add(el);
  }
  disconnect() {
    this.targets.clear();
  }
}

function triggerResize(el) {
  for (const ro of resizeObservers) {
    if (ro.targets.has(el)) ro.cb([{ target: el }]);
  }
}

function makeClassList(initial = "") {
  const set = new Set(String(initial).split(/\s+/).filter(Boolean));
  return {
    add: (...cs) => cs.forEach((c) => set.add(c)),
    remove: (...cs) => cs.forEach((c) => set.delete(c)),
    contains: (c) => set.has(c),
    toggle: (c, force) => {
      if (force === undefined) {
        if (set.has(c)) { set.delete(c); return false; }
        set.add(c); return true;
      }
      if (force) set.add(c); else set.delete(c);
      return Boolean(force);
    },
  };
}

function makeBaseEl(tag) {
  const listeners = new Map();
  const el = {
    tagName: tag.toUpperCase(),
    id: "",
    dataset: {},
    style: {},
    hidden: false,
    disabled: false,
    textContent: "",
    offsetWidth: 40,
    parentNode: null,
    parentElement: null,
    childNodes: [],
    classList: makeClassList(),
    _connected: false,
    get isConnected() {
      return this._connected;
    },
    set className(v) {
      this.classList = makeClassList(v);
    },
    setAttribute() {},
    removeAttribute(name) {
      if (name === "id") this.id = "";
    },
    addEventListener(type, fn, capture) {
      const key = type + (capture === true ? ":cap" : "");
      if (!listeners.has(key)) listeners.set(key, []);
      listeners.get(key).push(fn);
    },
    dispatchEvent(type, ev = {}, capture = false) {
      const key = type + (capture ? ":cap" : "");
      for (const fn of listeners.get(key) || []) fn(ev);
    },
    appendChild(child) {
      if (child.parentNode) child.remove();
      child.parentNode = this;
      child.parentElement = this;
      this.childNodes.push(child);
      setConnectedDeep(child, this._connected);
      return child;
    },
    insertBefore(child, ref) {
      if (child.parentNode) child.remove();
      child.parentNode = this;
      child.parentElement = this;
      const idx = this.childNodes.indexOf(ref);
      if (idx >= 0) this.childNodes.splice(idx, 0, child);
      else this.childNodes.push(child);
      setConnectedDeep(child, this._connected);
      return child;
    },
    remove() {
      if (this.parentNode) {
        const i = this.parentNode.childNodes.indexOf(this);
        if (i >= 0) this.parentNode.childNodes.splice(i, 1);
      }
      this.parentNode = null;
      this.parentElement = null;
      setConnectedDeep(this, false);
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
        if (matchesSimple(cur, sel)) return cur;
        cur = cur.parentNode;
      }
      return null;
    },
    querySelector(sel) {
      return this.querySelectorAll(sel)[0] || null;
    },
    querySelectorAll(sel) {
      const parts = sel.split(",").map((s) => s.trim()).filter(Boolean);
      const out = [];
      const walk = (n) => {
        for (const c of n.childNodes || []) {
          if (parts.some((p) => matchesSimple(c, p))) out.push(c);
          walk(c);
        }
      };
      walk(this);
      return out;
    },
    get children() {
      return this.childNodes;
    },
  };
  return el;
}

function setConnectedDeep(node, connected) {
  node._connected = connected;
  if (!connected && node._resetScrollOnDetach) node._resetScrollOnDetach();
  for (const c of node.childNodes || []) setConnectedDeep(c, connected);
}

function matchesSimple(el, sel) {
  if (!el || !el.classList) return false;
  if (sel === "img") return el.tagName === "IMG";
  if (sel.startsWith("#main ")) sel = sel.slice("#main ".length);
  if (sel === '.mermaid-card:not([data-mermaid-done="1"])') {
    return el.classList.contains("mermaid-card") && el.dataset.mermaidDone !== "1";
  }
  const attrM = sel.match(/\[data-([a-z-]+)="([^"]+)"\]/);
  if (attrM) {
    const camel = attrM[1].replace(/-([a-z])/g, (_, ch) => ch.toUpperCase());
    if ((el.dataset && el.dataset[camel]) !== attrM[2]) return false;
    sel = sel.slice(0, attrM.index);
  }
  if (!sel) return true;
  const classes = sel.split(".").filter(Boolean);
  return classes.every((c) => el.classList.contains(c));
}

const botLayoutHeights = new Map();

function makeScrollEl() {
  const el = makeBaseEl("div");
  el.className = "thread-scroll";
  el._scrollTop = 0;
  el._clientHeight = 700;
  el._contentHeight = 0;
  el._html = "";
  el._timeline = null;
  el._streamEl = null;
  el._turnEls = [];
  el._imgs = [];
  el._headings = [];
  el._mermaidPending = false;
  el._alertSeqs = new Map();
  el._resetScrollOnDetach = () => {
    el._scrollTop = 0;
  };
  Object.defineProperty(el, "clientHeight", {
    get() { return this._connected ? this._clientHeight : 0; },
    set(v) { this._clientHeight = v; },
  });
  Object.defineProperty(el, "scrollHeight", {
    get() { return this._connected ? Math.max(this._clientHeight, this._contentHeight) : 0; },
    set(v) { this._contentHeight = v; },
  });
  Object.defineProperty(el, "scrollTop", {
    get() { return this._connected ? this._scrollTop : 0; },
    set(v) {
      if (!this._connected) { this._scrollTop = 0; return; }
      const max = Math.max(0, this.scrollHeight - this.clientHeight);
      this._scrollTop = Math.max(0, Math.min(max, Number(v) || 0));
    },
  });
  Object.defineProperty(el, "innerHTML", {
    get() { return this._html; },
    set(v) {
      this._html = String(v || "");
      this.childNodes = [];
      this._timeline = null;
      this._streamEl = null;
      this._turnEls = [];
      this._imgs = [];
      this._headings = [];
      this._mermaidPending = false;
      this._alertSeqs.clear();
      const m = this._html.match(/^TIMELINE:([^:]+):(.*)$/);
      if (m) {
        const botId = m[1];
        const mode = m[2];
        const timeline = makeBaseEl("div");
        timeline.className = "timeline";
        this.appendChild(timeline);
        this._timeline = timeline;
        if (mode === "loading") {
          this._contentHeight = 40;
          return;
        }
        const cfg = botLayoutHeights.get(botId) || { height: 20000, streaming: false, streamTop: 18000, turns: [20, 6000, 14000] };
        this._contentHeight = cfg.height;
        (cfg.turns || []).forEach((y, i) => {
          const t = makeBaseEl("div");
          t.className = "msg user";
          t.dataset.msgSeq = String((i + 1) * 10);
          t.dataset.createdAt = "";
          t.getBoundingClientRect = () => ({ top: 80 + y - el.scrollTop });
          t.scrollIntoView = () => { el.scrollTop = Math.max(0, y - 300); };
          timeline.appendChild(t);
          this._turnEls.push(t);
          this._alertSeqs.set(String((i + 1) * 10), t);
        });
        for (const hSpec of cfg.headings || []) {
          const h = makeBaseEl("h2");
          h.className = "md-heading";
          h.dataset.mdSlug = hSpec.slug;
          h.scrollIntoView = () => { el.scrollTop = hSpec.y; };
          timeline.appendChild(h);
          this._headings.push(h);
        }
        if (cfg.streaming) {
          const st = makeBaseEl("div");
          st.className = "msg assistant final msg-stream";
          st.getBoundingClientRect = () => ({ top: 80 + cfg.streamTop - el.scrollTop });
          timeline.appendChild(st);
          this._streamEl = st;
        }
        for (const imgSpec of cfg.imgs || []) {
          const img = makeBaseEl("img");
          img.complete = Boolean(imgSpec.complete);
          img.getBoundingClientRect = () => ({
            top: 80 + imgSpec.y - el.scrollTop,
            bottom: 80 + imgSpec.y + (imgSpec.h || 200) - el.scrollTop,
          });
          timeline.appendChild(img);
          this._imgs.push(img);
        }
        if (cfg.mermaidPending) {
          const card = makeBaseEl("div");
          card.className = "mermaid-card";
          card.dataset.mermaidDone = "0";
          timeline.appendChild(card);
          this._mermaidPending = true;
        }
      } else {
        this._contentHeight = 40;
      }
    },
  });
  el.clientTop = 0;
  el.getBoundingClientRect = () => ({ top: 80, bottom: 80 + el.clientHeight });
  return el;
}

function makeTileSection() {
  const sec = makeBaseEl("section");
  sec.className = "chat-tile";
  const head = makeBaseEl("div"); head.className = "chat-tile-head";
  const thread = makeBaseEl("div"); thread.className = "thread";
  const banner = makeBaseEl("div"); banner.className = "thread-banner-slot";
  const stage = makeBaseEl("div"); stage.className = "thread-stage";
  const scroll = makeScrollEl();
  const hud = makeBaseEl("div"); hud.className = "turn-nav-hud"; hud.hidden = true;
  const up = makeBaseEl("button"); up.className = "turn-nav-btn up"; up.hidden = true;
  const down = makeBaseEl("button"); down.className = "turn-nav-btn down"; down.hidden = true;
  const pill = makeBaseEl("button"); pill.className = "latest-pill"; pill.hidden = true;
  const comp = makeBaseEl("div"); comp.className = "thread-composer-slot";
  stage.appendChild(scroll);
  stage.appendChild(hud);
  stage.appendChild(up);
  stage.appendChild(down);
  stage.appendChild(pill);
  thread.appendChild(banner);
  thread.appendChild(stage);
  thread.appendChild(comp);
  sec.appendChild(head);
  sec.appendChild(thread);
  Object.defineProperty(sec, "innerHTML", { get: () => "", set: () => {} });
  return sec;
}

function makeToolTileSection(leaf) {
  const sec = makeBaseEl("section");
  sec.className = "chat-tile tool-tile kind-" + leaf.kind;
  sec.dataset.tileId = leaf.id;
  sec.dataset.toolKind = leaf.kind;
  return sec;
}

const bodyEl = makeBaseEl("body");
bodyEl._connected = true;
const mainEl = makeBaseEl("main");
mainEl.id = "main";
bodyEl.appendChild(mainEl);

const docListeners = new Map();
const docObj = {
  hidden: false,
  body: bodyEl,
  activeElement: bodyEl,
  createElement: (tag) => (tag === "section" ? makeTileSection() : makeBaseEl(tag)),
  querySelector: (sel) => mainEl.querySelector(sel),
  addEventListener: (type, fn) => {
    if (!docListeners.has(type)) docListeners.set(type, []);
    docListeners.get(type).push(fn);
  },
  dispatchEvent: (type, ev = {}) => {
    for (const fn of docListeners.get(type) || []) fn(ev);
  },
};

const pods = [{ id: "p1", slug: "alpha", locked: false, bots: [
  { id: "bot-long", pod_id: "p1", name: "long" },
  { id: "bot-reopen", pod_id: "p1", name: "reopen" },
  { id: "bot-stream", pod_id: "p1", name: "stream" },
  { id: "bot-other", pod_id: "p1", name: "other" },
]}];

const apiHandlers = new Map();
const sb = {
  WeakMap, Map, Set, Number, String, Boolean, Array, Math, Promise,
  CSS: { escape: (s) => String(s) },
  Date: { now: () => nowMs },
  performance: { now: () => nowMs },
  window: { matchMedia: () => ({ matches: true }) },
  ResizeObserver: MockResizeObserver,
  requestAnimationFrame: (fn) => {
    const id = ++rafSeq;
    rafQueue.push({ id, fn, cancelled: false });
    return id;
  },
  cancelAnimationFrame: (id) => {
    const hit = rafQueue.find((x) => x.id === id);
    if (hit) hit.cancelled = true;
  },
  setTimeout: (fn, delay) => {
    const id = ++timerSeq;
    timers.set(id, { fn, at: nowMs + Math.max(0, Number(delay) || 0) });
    return id;
  },
  clearTimeout: (id) => timers.delete(id),
  document: docObj,
  $: (sel) => (sel === "#main" ? mainEl : mainEl.querySelector(sel)),
  $$: (sel) => mainEl.querySelectorAll(sel),
  state: {
    pods,
    tileRoot: null,
    focusedTileId: "",
    focusedToolTileId: "",
    narrowTileId: "",
    selectedBotId: null,
    selectedLockedPodId: null,
    mountedBotId: null,
    tileMode: "wide",
    tileCollapsed: false,
    syncingOnResume: false,
    sse: "open",
    threads: new Map(),
    streams: new Map(),
    terminalsByTile: new Map(),
  },
  getThread: (id) => {
    if (!sb.state.threads.has(id)) {
      sb.state.threads.set(id, { messages: [], checkpoints: [], pausedEvents: [], loaded: false, loading: false, loadingOlder: false, hasMore: false, beforeSeq: 0 });
    }
    return sb.state.threads.get(id);
  },
  findBot: (id) => pods[0].bots.find((b) => b.id === id) || null,
  findPodForBot: () => pods[0],
  findParentBot: () => null,
  isTaskBot: () => false,
  isModalOpen: () => false,
  selectedBot: () => sb.findBot(sb.state.selectedBotId),
  selectedPod: () => pods[0],
  isPodLocked: () => false,
  isMultiTileActive: () => sb.getVisibleTileLeaves().length > 1,
  getVisibleTileLeaves: () => {
    if (!sb.state.tileRoot) return [];
    const leaves = sb.collectTileLeaves(sb.state.tileRoot);
    if (sb.state.tileCollapsed) {
      if (sb.state.narrowTileId) {
        const n = leaves.find((l) => l.id === sb.state.narrowTileId);
        if (n) return [n];
      }
      const f = leaves.find((l) => l.id === sb.state.focusedTileId) || leaves[0];
      return f ? [f] : [];
    }
    return leaves;
  },
  tiledRootNode: () => sb.state.tileRoot,
  applyTileLayoutMode: () => ({ mode: sb.state.tileMode, collapsed: sb.state.tileCollapsed }),
  noteTileLayoutChange: () => {},
  createToolTileShellEl: (leaf) => {
    const sec = makeToolTileSection(leaf);
    sb.mountedTileEls.set(leaf.id, sec);
    return sec;
  },
  reconcileToolTileEl: () => {},
  updateTileHeadEl: () => {},
  updateTileBanner: () => {},
  updateGlobalAutoLockBannerSlot: () => {},
  mountComposer: () => {},
  setComposerPlaceholder: () => {},
  composerPlaceholderText: () => "",
  renderHeader: () => {},
  renderSidebar: () => {},
  syncWorkspacePane: () => {},
  sendPresence: () => {},
  persistTileLayout: () => {},
  isBotVisibleInTiles: () => true,
  markBotRead: () => {},
  askApprovals: () => {},
  takeLoadedApprovals: () => {},
  applyBotState: () => {},
  setContextUsage: () => {},
  toast: () => {},
  emptyState: () => "<empty>",
  renderLockedThreadScreen: () => "<locked>",
  renderTimeline: (bot, thread) => {
    if (!bot) return "";
    if (!thread.loaded && thread.loading) return "TIMELINE:" + bot.id + ":loading";
    return "TIMELINE:" + bot.id + ":ready";
  },
  hydrateVisuals: () => {},
  wireInterviews: () => {},
  wireSecrets: () => {},
  fmtTurnElapsedAgo: () => "",
  api: (url) => {
    const fn = apiHandlers.get(url);
    if (fn) return fn();
    return Promise.resolve({ messages: [], checkpoints: [], paused_events: [] });
  },
};

vm.createContext(sb);
vm.runInContext(process.env.SEC_CODE, sb);
const run = (expr) => vm.runInContext(expr, sb);
sb.mountedTileEls = run("mountedTileEls");

function scrollOf(leafId) {
  return run('getTileElById("' + leafId + '").querySelector(".thread-scroll")');
}
function tileOf(leafId) {
  return run('getTileElById("' + leafId + '")');
}

(async () => {
` + testBody + `
  console.log("ok");
})().catch((err) => {
  console.error(err);
  process.exit(1);
});
`

	cmd := exec.Command(nodeBin, "-e", harness)
	cmd.Env = append(os.Environ(), "SEC_CODE="+code)
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("tile-open-scroll VM test failed: %v\n%s", err, out)
	}
	if !strings.HasSuffix(strings.TrimSpace(string(out)), "ok") {
		t.Fatalf("unexpected output: %s", out)
	}
}

// TestTileOpenScrollsToBottomVM exercises the real tile mounting, history
// loading, streaming, late-loading content settle, and user-scroll cancellation
// paths in web/app.js against a DOM mock that faithfully simulates detached
// zero-layout elements, scrollTop clamping, ResizeObserver, rAF, and timers.
func TestTileOpenScrollsToBottomVM(t *testing.T) {
	runTileOpenScrollVM(t, `
  // 1. Fresh open with long history + slow network fetch (> OPEN_BOTTOM_MAX_MS):
  botLayoutHeights.set("bot-long", { height: 24000, streaming: false, turns: [20, 8000, 18000] });
  let resolveFetchLong;
  apiHandlers.set("/api/bots/bot-long/messages?before_seq=0&limit=100", () => new Promise((r) => { resolveFetchLong = r; }));
  const leafLong = { type: "leaf", id: "L-long", botId: "bot-long", podId: "p1" };
  sb.state.tileRoot = leafLong;
  sb.state.focusedTileId = "L-long";
  sb.state.selectedBotId = "bot-long";
  run('renderMain({ scroll: "bottom" })');
  const loadP = run('loadThread("bot-long", { scroll: "bottom" })');
  advanceTime(6000);
  assert.equal(run('isOpenBottomPinActive(getTileElById("L-long"))'), true, "pin waits while history is still loading");
  resolveFetchLong({ messages: [{ seq: 10 }, { seq: 20 }, { seq: 30 }], checkpoints: [], paused_events: [] });
  await loadP;
  flushFrames();
  assert.equal(scrollOf("L-long").scrollTop, 24000 - 700, "fresh open lands at exact bottom after slow history load");
  assert.equal(tileOf("L-long").querySelector(".latest-pill").hidden, true, "↓ Latest hidden at bottom");

  // 2. Late-loading image + Mermaid diagram + container resize settling keeps tile pinned at bottom.
  const scLong = scrollOf("L-long");
  scLong._contentHeight = 24450;
  scLong.dispatchEvent("load", { target: { tagName: "IMG" } }, true);
  assert.equal(scLong.scrollTop, 24450 - 700, "image load re-pins to new bottom");
  scLong._contentHeight = 25000;
  triggerResize(scLong._timeline);
  assert.equal(scLong.scrollTop, 25000 - 700, "timeline ResizeObserver re-pins to new bottom");
  scLong._clientHeight = 620;
  triggerResize(scLong);
  assert.equal(scLong.scrollTop, 25000 - 620, "scrollEl ResizeObserver re-pins when composer/banner shrinks viewport");
  scLong._clientHeight = 700;
  triggerResize(scLong);

  // 3. Once the user scrolls UP after opening, do NOT yank them back!
  scLong.dispatchEvent("wheel", { deltaY: -120 });
  scLong.scrollTop = 10000;
  scLong.dispatchEvent("scroll");
  assert.equal(run('isOpenBottomPinActive(getTileElById("L-long"))'), false, "wheel up cancels pin immediately");
  scLong._contentHeight = 25600;
  triggerResize(scLong._timeline);
  scLong.dispatchEvent("load", { target: { tagName: "IMG" } }, true);
  assert.equal(scLong.scrollTop, 10000, "late content after user scroll-up does NOT yank user back");
  run('updateTileTimeline(getTileElById("L-long"), findBot("bot-long"), state.pods[0], { scroll: "bottom" })');
  assert.equal(scrollOf("L-long").scrollTop, 10000, "SSE message does not yank scrolled-up open tile");

  // 4. Reopening a previously closed tile whose thread.loaded is ALREADY true; sibling stays at 10000.
  botLayoutHeights.set("bot-reopen", { height: 18500, streaming: false, turns: [20, 9000] });
  const thReopen = sb.getThread("bot-reopen");
  thReopen.loaded = true;
  thReopen.messages = [{ seq: 10 }, { seq: 20 }];
  sb.state.tileRoot = {
    type: "split", id: "S1", dir: "horizontal", ratio: 0.5,
    a: leafLong,
    b: { type: "leaf", id: "L-reopen", botId: "bot-reopen", podId: "p1" },
  };
  sb.state.focusedTileId = "L-reopen";
  sb.state.selectedBotId = "bot-reopen";
  run('renderMain({ scroll: "bottom" })');
  flushFrames();
  assert.equal(scrollOf("L-reopen").scrollTop, 18500 - 700, "reopened already-loaded tile lands at exact bottom");
  assert.equal(scrollOf("L-long").scrollTop, 10000, "sibling already-open scrolled-up tile preserves its exact scrollTop");

  // 5. Scrollbar drag UP cancels pin!
  const scReopen = scrollOf("L-reopen");
  assert.equal(run('isOpenBottomPinActive(getTileElById("L-reopen"))'), true);
  scReopen.scrollTop = 17200;
  scReopen.dispatchEvent("scroll");
  assert.equal(run('isOpenBottomPinActive(getTileElById("L-reopen"))'), false, "scrollbar drag up cancels pin");
  scReopen._contentHeight = 19200;
  triggerResize(scReopen._timeline);
  assert.equal(scReopen.scrollTop, 17200, "after scrollbar drag up, resize does not yank back");

  // 6. Opening an actively streaming tile lands at exact bottom.
  botLayoutHeights.set("bot-stream", { height: 22000, streaming: true, streamTop: 19500, turns: [20, 12000] });
  apiHandlers.set("/api/bots/bot-stream/messages?before_seq=0&limit=100", () =>
    Promise.resolve({
      messages: [{ seq: 10 }, { seq: 20 }],
      checkpoints: [],
      paused_events: [],
      live: { state: "thinking", content: "streaming...", seq: 99 },
    })
  );
  const leafStream = { type: "leaf", id: "L-stream", botId: "bot-stream", podId: "p1" };
  sb.state.tileRoot = leafStream;
  sb.state.focusedTileId = "L-stream";
  sb.state.selectedBotId = "bot-stream";
  run('renderMain({ scroll: "bottom" })');
  await run('loadThread("bot-stream", { scroll: "bottom" })');
  flushFrames();
  assert.equal(scrollOf("L-stream").scrollTop, 22000 - 700, "opening a streaming conversation lands at exact bottom");
  scrollOf("L-stream")._contentHeight = 22300;
  run('smartScroll(getTileElById("L-stream"))');
  assert.equal(scrollOf("L-stream").scrollTop, 22300 - 700, "streaming growth during initial settle stays at bottom");
  advanceTime(5000);
  assert.equal(run('isOpenBottomPinActive(getTileElById("L-stream"))'), false, "pin disarms after settle window");

  // 7. Reusing the SAME tile in place ignores previous bot scroll and lands at bottom.
  scrollOf("L-stream").scrollTop = 500;
  botLayoutHeights.set("bot-other", { height: 15000, streaming: false, turns: [20, 5000, 12000] });
  const thOther = sb.getThread("bot-other");
  thOther.loaded = true;
  thOther.messages = [{ seq: 10 }, { seq: 20 }, { seq: 30 }];
  sb.state.tileRoot = { type: "leaf", id: "L-stream", botId: "bot-other", podId: "p1" };
  sb.state.selectedBotId = "bot-other";
  run('renderMain({ scroll: "bottom" })');
  flushFrames();
  assert.equal(scrollOf("L-stream").scrollTop, 15000 - 700, "same-topology bot replacement lands at bottom");

  // 8. Explicit turn-nav jump and jumpToAlertMsg cancel pin and win over late content.
  run('jumpUserTurn(-1, getTileElById("L-stream"))');
  flushFrames();
  assert.equal(run('isOpenBottomPinActive(getTileElById("L-stream"))'), false, "jumpUserTurn cancels open-bottom pin");
  assert.equal(scrollOf("L-stream").scrollTop, 12000 - 14, "jumpUserTurn lands on target turn");
  scrollOf("L-stream")._contentHeight = 15800;
  triggerResize(scrollOf("L-stream")._timeline);
  assert.equal(scrollOf("L-stream").scrollTop, 12000 - 14, "late resize does not override turn jump");

  run('armOpenBottomPin(getTileElById("L-stream"))');
  assert.equal(run('isOpenBottomPinActive(getTileElById("L-stream"))'), true);
  run('jumpToAlertMsg(20, getTileElById("L-stream"))');
  assert.equal(run('isOpenBottomPinActive(getTileElById("L-stream"))'), false, "jumpToAlertMsg cancels open-bottom pin");
  assert.equal(scrollOf("L-stream").scrollTop, 5000 - 300, "jumpToAlertMsg scroll position wins");

  // 9. Pending visible image extends settle past OPEN_BOTTOM_QUIET_MS; off-screen lazy image does not.
  botLayoutHeights.set("bot-reopen", {
    height: 18500,
    streaming: false,
    turns: [20, 9000],
    imgs: [
      { y: 100, h: 200, complete: false },
      { y: 18100, h: 200, complete: false },
    ],
  });
  sb.state.tileRoot = { type: "leaf", id: "L-reopen", botId: "bot-reopen", podId: "p1" };
  sb.state.focusedTileId = "L-reopen";
  sb.state.selectedBotId = "bot-reopen";
  run('renderMain({ scroll: "bottom" })');
  flushFrames();
  assert.equal(scrollOf("L-reopen").scrollTop, 18500 - 700);
  advanceTime(1200);
  assert.equal(run('isOpenBottomPinActive(getTileElById("L-reopen"))'), true, "pin stays armed while visible bottom image is loading");
  scrollOf("L-reopen")._imgs[1].complete = true;
  scrollOf("L-reopen")._contentHeight = 18900;
  scrollOf("L-reopen").dispatchEvent("load", { target: { tagName: "IMG" } }, true);
  assert.equal(scrollOf("L-reopen").scrollTop, 18900 - 700, "slow visible image load re-pins to new bottom");
  advanceTime(1100);
  assert.equal(run('isOpenBottomPinActive(getTileElById("L-reopen"))'), false, "pin disarms once visible images finish");

  // 10. loadThread({ older: true }) cancels an active open-bottom pin.
  run('armOpenBottomPin(getTileElById("L-reopen"))');
  assert.equal(run('isOpenBottomPinActive(getTileElById("L-reopen"))'), true);
  scrollOf("L-reopen").scrollTop = 200;
  apiHandlers.set("/api/bots/bot-reopen/messages?before_seq=10&limit=100", () =>
    Promise.resolve({ messages: [{ seq: 5 }], checkpoints: [], paused_events: [] })
  );
  sb.getThread("bot-reopen").beforeSeq = 10;
  await run('loadThread("bot-reopen", { older: true })');
  assert.equal(run('isOpenBottomPinActive(getTileElById("L-reopen"))'), false, "loadThread({ older: true }) cancels open-bottom pin");
  assert.equal(scrollOf("L-reopen").scrollTop, 200, "loading older messages does not yank to bottom");
`)
}

// TestTileOpenScrollDefectsVM pins regression tests for the four defects
// reproduced against 24c639d: slow upward scroll ratcheting, in-message heading
// scrollIntoView, BODY-focused keyboard disarm, and detached re-attach under
// renderMain({ scroll: "keep" }).
func TestTileOpenScrollDefectsVM(t *testing.T) {
	t.Run("Defect1_SlowUpwardScrollNoRatchet", func(t *testing.T) {
		runTileOpenScrollVM(t, `
  botLayoutHeights.set("bot-long", { height: 11000, streaming: false, turns: [20, 5000] });
  const th = sb.getThread("bot-long");
  th.loaded = true;
  th.messages = [{ seq: 10 }, { seq: 20 }];
  sb.state.tileRoot = { type: "leaf", id: "L1", botId: "bot-long", podId: "p1" };
  sb.state.focusedTileId = "L1";
  sb.state.selectedBotId = "bot-long";
  run('renderMain({ scroll: "bottom" })');
  flushFrames();
  const sc = scrollOf("L1");
  const startTop = sc.scrollTop;
  assert.equal(startTop, 11000 - 700);
  assert.equal(run('isOpenBottomPinActive(getTileElById("L1"))'), true);

  // Slow upward scroll: 1.5px per scroll event x 200 = 300px up (no wheel/touch/keydown).
  for (let i = 1; i <= 200; i++) {
    sc.scrollTop = startTop - i * 1.5;
    sc.dispatchEvent("scroll");
  }
  assert.equal(run('isOpenBottomPinActive(getTileElById("L1"))'), false, "slow 1.5px upward steps must disarm pin instead of ratcheting");
  // Next content settle / resize / token delta must NOT yank back to bottom.
  sc._contentHeight = 11400;
  triggerResize(sc._timeline);
  run('smartScroll(getTileElById("L1"))');
  flushFrames();
  assert.equal(sc.scrollTop, startTop - 300, "settle/resize/smartScroll must not yank user back after slow upward scroll");
`)
	})

	t.Run("Defect2_ScrollAndFlashHeadingAndSyncDrift", func(t *testing.T) {
		runTileOpenScrollVM(t, `
  botLayoutHeights.set("bot-long", {
    height: 11000,
    streaming: false,
    turns: [20, 5000],
    headings: [{ slug: "top-target-section", y: 7750 }],
  });
  const th = sb.getThread("bot-long");
  th.loaded = true;
  th.messages = [{ seq: 10 }, { seq: 20 }];
  sb.state.tileRoot = { type: "leaf", id: "L1", botId: "bot-long", podId: "p1" };
  sb.state.focusedTileId = "L1";
  sb.state.selectedBotId = "bot-long";
  run('renderMain({ scroll: "bottom" })');
  flushFrames();
  const sc = scrollOf("L1");
  assert.equal(sc.scrollTop, 11000 - 700);
  assert.equal(run('isOpenBottomPinActive(getTileElById("L1"))'), true);

  // Clicking an in-message #section anchor calls scrollAndFlashHeading(headingEl) without dispatching scroll yet.
  sb.__heading = sc._headings[0];
  run("scrollAndFlashHeading(__heading)");
  assert.equal(run('isOpenBottomPinActive(getTileElById("L1"))'), false, "scrollAndFlashHeading must cancel open-bottom pin");
  assert.equal(sc.scrollTop, 7750);
  // Even if resize / rAF fires before async scroll event, user stays at heading.
  sc._contentHeight = 11500;
  triggerResize(sc._timeline);
  flushFrames();
  assert.equal(sc.scrollTop, 7750, "settle after heading jump must not yank back to bottom");

  // Also test generic synchronous drift (e.g. Find-in-page or unknown scrollTop write without explicit cancel or scroll event):
  run('armOpenBottomPin(getTileElById("L1"))');
  flushFrames();
  assert.equal(sc.scrollTop, 11500 - 700);
  sc.scrollTop = 6200; // moved by browser/other code before async scroll event fires
  triggerResize(sc._timeline); // triggers scrollOpenTileToBottom before scroll event!
  flushFrames();
  assert.equal(run('isOpenBottomPinActive(getTileElById("L1"))'), false, "sync scrollTop drift must disarm pin before writing");
  assert.equal(sc.scrollTop, 6200, "sync drift must never be yanked back to bottom");
`)
	})

	t.Run("Defect3_BodyFocusKeyboardScrollDisarm", func(t *testing.T) {
		runTileOpenScrollVM(t, `
  botLayoutHeights.set("bot-long", { height: 11000, streaming: false, turns: [20, 5000] });
  const th = sb.getThread("bot-long");
  th.loaded = true;
  th.messages = [{ seq: 10 }, { seq: 20 }];
  sb.state.tileRoot = { type: "leaf", id: "L1", botId: "bot-long", podId: "p1" };
  sb.state.focusedTileId = "L1";
  sb.state.selectedBotId = "bot-long";
  run('renderMain({ scroll: "bottom" })');
  flushFrames();
  const sc = scrollOf("L1");
  const startTop = sc.scrollTop;
  assert.equal(startTop, 11000 - 700);
  assert.equal(run('isOpenBottomPinActive(getTileElById("L1"))'), true);

  // Focus stays on BODY (after clicking non-focusable .msg text). When a keyboard
  // scroll (e.g. Firefox smooth ArrowUp/PageUp/Home/Shift+Space) actually scrolls
  // .thread-scroll upward, scroll drift disarms the pin without needing a keydown
  // handler on document or focus on .thread-scroll.
  docObj.activeElement = bodyEl;
  for (const delta of [1.2, 2.5, 6, 18, 40]) {
    sc.scrollTop = startTop - delta;
    sc.dispatchEvent("scroll");
  }
  assert.equal(run('isOpenBottomPinActive(getTileElById("L1"))'), false, "smooth upward keyboard scroll with BODY focus must disarm pin");
  sc._contentHeight = 11500;
  triggerResize(sc._timeline);
  flushFrames();
  assert.equal(sc.scrollTop, startTop - 40, "late content must not yank back after BODY-focused keyboard scroll");

  // Non-scrolling keys (e.g. ArrowUp in composer textarea) must NOT disarm pin.
  run('armOpenBottomPin(getTileElById("L1"))');
  const ta = makeBaseEl("textarea");
  docObj.activeElement = ta;
  docObj.dispatchEvent("keydown", { key: "ArrowUp", target: ta });
  assert.equal(run('isOpenBottomPinActive(getTileElById("L1"))'), true, "ArrowUp in composer textarea must not disarm pin");
`)
	})

	t.Run("Defect4_DetachedReattachKeepScroll", func(t *testing.T) {
		runTileOpenScrollVM(t, `
  botLayoutHeights.set("bot-long", { height: 11000, streaming: false, turns: [20, 5000] });
  botLayoutHeights.set("bot-reopen", { height: 8000, streaming: false, turns: [20, 4000] });
  sb.getThread("bot-long").loaded = true;
  sb.getThread("bot-reopen").loaded = true;

  // 4a. Narrow mode: Chat B settled at bottom -> open Files tool tile -> showNarrowChat() via renderMain({ scroll: "keep" }).
  sb.state.tileCollapsed = true;
  sb.state.tileMode = "narrow";
  sb.state.tileRoot = {
    type: "split", id: "S-narrow", dir: "horizontal", ratio: 0.5,
    a: { type: "leaf", id: "L-B", botId: "bot-reopen", podId: "p1" },
    b: { type: "leaf", id: "T-files", kind: "files", podId: "p1" },
  };
  sb.state.focusedTileId = "L-B";
  sb.state.selectedBotId = "bot-reopen";
  run('renderMain({ scroll: "bottom" })');
  flushFrames();
  advanceTime(2000); // pin settled & disarmed
  assert.equal(scrollOf("L-B").scrollTop, 8000 - 700, "Chat B starts at bottom");
  assert.equal(run('isOpenBottomPinActive(getTileElById("L-B"))'), false);

  // Show Files tile (detaches L-B -> browser resets L-B scrollTop to 0).
  sb.state.narrowTileId = "T-files";
  run('renderMain({ scroll: "keep" })');
  assert.equal(sb.mountedTileEls.get("L-B").isConnected, false, "L-B detached while Files tile is shown");

  // Return to Chat B via showNarrowChat -> renderMain({ scroll: "keep" }).
  sb.state.narrowTileId = "";
  run('renderMain({ scroll: "keep" })');
  flushFrames();
  assert.equal(scrollOf("L-B").scrollTop, 8000 - 700, "Chat B returning from narrow tool tile must stay at bottom (not 0)");

  // 4b. Wide -> Narrow -> Wide round trip: Tile A scrolled up at 1500 stays at 1500; Tile B at bottom stays at bottom.
  sb.state.tileCollapsed = false;
  sb.state.tileMode = "wide";
  sb.state.tileRoot = {
    type: "split", id: "S-wide", dir: "horizontal", ratio: 0.5,
    a: { type: "leaf", id: "L-A", botId: "bot-long", podId: "p1" },
    b: { type: "leaf", id: "L-B", botId: "bot-reopen", podId: "p1" },
  };
  sb.state.focusedTileId = "L-B";
  sb.state.selectedBotId = "bot-reopen";
  run('renderMain({ scroll: "bottom" })');
  flushFrames();
  advanceTime(2000);
  scrollOf("L-A").scrollTop = 1500;
  scrollOf("L-A").dispatchEvent("scroll");
  assert.equal(scrollOf("L-A").scrollTop, 1500);
  assert.equal(scrollOf("L-B").scrollTop, 8000 - 700);

  // Shrink to narrow (L-B focused -> L-A detached).
  sb.state.tileCollapsed = true;
  sb.state.tileMode = "narrow";
  run('renderMain({ scroll: "keep" })');
  assert.equal(sb.mountedTileEls.get("L-A").isConnected, false, "L-A detached in narrow mode");

  // Widen back to wide via syncResponsiveChatTiling -> renderMain({ scroll: "keep" }).
  sb.state.tileCollapsed = false;
  sb.state.tileMode = "wide";
  run('renderMain({ scroll: "keep" })');
  flushFrames();
  assert.equal(scrollOf("L-A").scrollTop, 1500, "Wide->Narrow->Wide must preserve Tile A scrollTop=1500 (not 0)");
  assert.equal(scrollOf("L-B").scrollTop, 8000 - 700, "Tile B stays at bottom");
`)
	})
}

// TestTileOpenScrollRound2DefectsVM pins regression tests for the three defects
// reproduced against d0f2067: Alt+ArrowUp focus shortcut cancelling pin/turn-jump,
// context-menu ArrowUp cancelling pin, and CSS scroll anchoring shifting scrollTop
// on above-viewport shrink + below-viewport grow while pinned.
func TestTileOpenScrollRound2DefectsVM(t *testing.T) {
	t.Run("Defect1_AltArrowUpPreservesPinAndTurnJump", func(t *testing.T) {
		runTileOpenScrollVM(t, `
  botLayoutHeights.set("bot-long", { height: 11000, streaming: false, turns: [20, 4000, 9000] });
  const th = sb.getThread("bot-long");
  th.loaded = true;
  th.messages = [{ seq: 10 }, { seq: 20 }, { seq: 30 }];
  sb.state.tileRoot = { type: "leaf", id: "L1", botId: "bot-long", podId: "p1" };
  sb.state.focusedTileId = "L1";
  sb.state.selectedBotId = "bot-long";
  run('renderMain({ scroll: "bottom" })');
  flushFrames();
  const sc = scrollOf("L1");
  assert.equal(run('isOpenBottomPinActive(getTileElById("L1"))'), true);

  // (a) Alt+ArrowUp (focus-up shortcut) must NOT cancel openBottomPin.
  docObj.activeElement = bodyEl;
  docObj.dispatchEvent("keydown", { key: "ArrowUp", altKey: true, target: bodyEl });
  assert.equal(run('isOpenBottomPinActive(getTileElById("L1"))'), true, "Alt+ArrowUp must not cancel open-bottom pin");
  sc._contentHeight = 11500;
  sc.dispatchEvent("load", { target: { tagName: "IMG" } }, true);
  assert.equal(sc.scrollTop, 11500 - 700, "late image still re-pins to bottom after Alt+ArrowUp");

  // (b) Alt+ArrowUp must NOT abort an in-flight animated jumpUserTurn(-1).
  sb.window.matchMedia = () => ({ matches: false });
  run('jumpUserTurn(-1, getTileElById("L1"))');
  assert.equal(run('isTurnJumpActive(getTileElById("L1"))'), true, "turn jump is in flight");
  docObj.dispatchEvent("keydown", { key: "ArrowUp", altKey: true, target: bodyEl });
  assert.equal(run('isTurnJumpActive(getTileElById("L1"))'), true, "Alt+ArrowUp must not abort turnJumpPending");
`)
	})

	t.Run("Defect2_MenuArrowUpPreservesPin", func(t *testing.T) {
		runTileOpenScrollVM(t, `
  botLayoutHeights.set("bot-long", { height: 11000, streaming: false, turns: [20, 5000] });
  const th = sb.getThread("bot-long");
  th.loaded = true;
  th.messages = [{ seq: 10 }, { seq: 20 }];
  sb.state.tileRoot = { type: "leaf", id: "L1", botId: "bot-long", podId: "p1" };
  sb.state.focusedTileId = "L1";
  sb.state.selectedBotId = "bot-long";
  run('renderMain({ scroll: "bottom" })');
  flushFrames();
  const sc = scrollOf("L1");
  assert.equal(run('isOpenBottomPinActive(getTileElById("L1"))'), true);

  // Open context menu mounted under document.body (outside #main) and press ArrowUp.
  const menu = makeBaseEl("div");
  menu.className = "context-menu";
  const menuItem = makeBaseEl("button");
  menu.appendChild(menuItem);
  bodyEl.appendChild(menu);
  docObj.activeElement = menuItem;
  docObj.dispatchEvent("keydown", { key: "ArrowUp", target: menuItem });
  assert.equal(run('isOpenBottomPinActive(getTileElById("L1"))'), true, "ArrowUp inside context menu must not cancel focused chat pin");
  sc._contentHeight = 11400;
  sc.dispatchEvent("load", { target: { tagName: "IMG" } }, true);
  assert.equal(sc.scrollTop, 11400 - 700, "late image still re-pins to bottom after menu ArrowUp");
`)
	})

	t.Run("Defect3_ScrollAnchoringDisabledWhilePinnedAndRestored", func(t *testing.T) {
		runTileOpenScrollVM(t, `
  botLayoutHeights.set("bot-long", { height: 11000, streaming: false, turns: [20, 5000] });
  const th = sb.getThread("bot-long");
  th.loaded = true;
  th.messages = [{ seq: 10 }, { seq: 20 }];
  sb.state.tileRoot = { type: "leaf", id: "L1", botId: "bot-long", podId: "p1" };
  sb.state.focusedTileId = "L1";
  sb.state.selectedBotId = "bot-long";
  run('renderMain({ scroll: "bottom" })');
  flushFrames();
  const sc = scrollOf("L1");
  assert.equal(run('isOpenBottomPinActive(getTileElById("L1"))'), true);
  assert.equal(sc.style.overflowAnchor, "none", "overflow-anchor must be none while open-bottom pin is active");

  // Simulate above-viewport shrink (-300px) + below-viewport grow (+450px):
  // CSS scroll anchoring only shifts scrollTop when overflowAnchor !== "none".
  const shrinkAbove = 300;
  const growBelow = 450;
  sc._contentHeight = 11000 - shrinkAbove + growBelow;
  if (sc.style.overflowAnchor !== "none") {
    sc.scrollTop = sc.scrollTop - shrinkAbove;
    sc.dispatchEvent("scroll");
  }
  triggerResize(sc._timeline);
  flushFrames();
  assert.equal(run('isOpenBottomPinActive(getTileElById("L1"))'), true, "above-shrink + below-grow must not falsely disarm pin");
  assert.equal(sc.scrollTop, 11150 - 700, "tile stays pinned at new bottom");

  // Auto-disarm restores overflowAnchor cleanly so unpinned tiles keep normal scroll anchoring.
  advanceTime(2000);
  assert.equal(run('isOpenBottomPinActive(getTileElById("L1"))'), false);
  assert.equal(sc.style.overflowAnchor, "", "overflow-anchor must be restored on settle disarm");

  // Re-arming with a custom pre-existing overflowAnchor restores that exact value on user cancel and on dispose.
  sc.style.overflowAnchor = "auto";
  run('armOpenBottomPin(getTileElById("L1"))');
  assert.equal(sc.style.overflowAnchor, "none");
  sc.dispatchEvent("wheel", { deltaY: -100 });
  assert.equal(sc.style.overflowAnchor, "auto", "overflow-anchor restored on wheel cancel");

  run('armOpenBottomPin(getTileElById("L1"))');
  assert.equal(sc.style.overflowAnchor, "none");
  run('disposeMountedTileEl("L1")');
  assert.equal(sc.style.overflowAnchor, "auto", "overflow-anchor restored on tile dispose");
`)
	})
}
