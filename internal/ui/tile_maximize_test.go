package ui

import (
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"strings"
	"testing"
)

// End-to-end VM coverage for maximizing any tile (chat, task, terminal, files,
// preview, webview) into a temporary gold workspace, restoring it via X /
// double-click / context menu / switching workspaces, closing the maximized
// tile, opening another tile while maximized, blocking drops/splits while
// maximized, and graceful exit when the home workspace changes in another tab.
func TestTileMaximizeTemporaryWorkspaceVM(t *testing.T) {
	appJS, slice := appJSForVM(t)

	// Verify gold CSS variables and temporary workspace styling exist in styles.css.
	rec := httptest.NewRecorder()
	Handler().ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/styles.css", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /styles.css: status = %d", rec.Code)
	}
	css := rec.Body.String()
	for _, wantCSS := range []string{
		"--ws-temp-bg:",
		"--ws-temp-border:",
		"--ws-temp-text:",
		".tile-ws-tab.is-temp {",
		".tile-ws-tab.is-temp .tile-ws-tab-btn",
		".tile-ws-tab.is-temp .tile-ws-close",
	} {
		if !strings.Contains(css, wantCSS) {
			t.Errorf("styles.css missing %q", wantCSS)
		}
	}

	// Verify event wiring in app.js (double-click, right-click, actions, drop block).
	for _, wantJS := range []string{
		`case "tile-menu":`,
		`case "tile-maximize":`,
		`case "tile-restore":`,
		`mainEl.addEventListener("dblclick"`,
		`toggleMaximizeTile(tileEl.dataset.tileId)`,
		`openTileMenu(`,
		`tab.dataset.wsTemp === "1"`,
	} {
		if !strings.Contains(appJS, wantJS) {
			t.Errorf("app.js missing %q", wantJS)
		}
	}

	nodeBin := findNodeBinary()
	if nodeBin == "" {
		t.Skip("node binary not available for tile maximize VM test")
	}

	code := strings.Join([]string{
		tilesScriptForVM(t),
		slice("const ESC_MAP =", "function num("),
		slice("const CHAT_TILE_LAYOUT_KEY = ", "const CHAT_TILE_RESIZER_PX"),
		`const WS_TILE_LAYOUT_KEY = "ratchet.wsTileLayout";`,
		`const SIDEBAR_MIGRATED_KEY = "ratchet.sidebarMigrated";`,
		`var sidebarMigrationFlagPending = false;`,
		slice("function persistSelectedBot()", "function filesTreeModeInitial()"),
		slice("// The workspaces this tab knows", "// ---------------------------------------------------------------------------\n// 1c."),
		slice("function getVisibleTileLeaves()", "// Responsive layout mode sync."),
		slice("// 1d. Tile workspaces", "// ---------------------------------------------------------------------------\n// 2. Markdown"),
		slice("function activePodBots(pod)", "function archivedPodBots("),
		slice("function isTaskBot(b)", "function openTasksOf("),
		slice("function selectedBot()", "function getThread("),
		slice("function isPodLocked(pod)", "// Fully scrub a locked encrypted Pod"),
		slice("function contextMenuItemHTML(", "// ---------------------------------------------------------------------------\n// 3d."),
		slice("function openBotMenu(", "// Right-click (or long-press)"),
		slice("function chatTitleTooltip(", "function createTileShellEl("),
		slice("function updateTileHeadEl(", "function updateGlobalAutoLockBannerSlot("),
		slice("function toolTileKindLabel(kind)", "function createToolTileShellEl("),
		slice("function terminalTileDotState(", "function refreshTerminalTileHead("),
		slice("function syncBotHash(botId)", "async function refreshPods()"),
		slice("// Highlights the tile holding keyboard focus", "async function stopBot("),
	}, "\n")

	script := `
const assert = require("node:assert/strict");
const vm = require("node:vm");

const store = new Map([["ratchet.sidebarMigrated", "1"]]);
const sess = new Map();
const pods = [
  {
    id: "pod-1",
    slug: "alpha",
    display_name: "Alpha Pod",
    member_role: "owner",
    bots: [
      {
        id: "bot-a",
        pod_id: "pod-1",
        display_name: "Ada",
        tasks: [{ id: "task-1", kind: "task", parent_bot_id: "bot-a", pod_id: "pod-1", task_title: "Fix bug", task_status: "open" }],
      },
      { id: "bot-b", pod_id: "pod-1", display_name: "Bob" },
    ],
  },
  { id: "pod-2", slug: "beta", display_name: "Beta Pod", member_role: "owner", bots: [{ id: "bot-c", pod_id: "pod-2", display_name: "Cy" }] },
];

const ctx = { lastMenu: "", lastTrigger: null };
const scrollByTile = new Map();
const mountedTileEls = new Map();
const microtasks = [];
const flush = () => { while (microtasks.length) microtasks.shift()(); };

function makeTileEl(id, scrollTop = 0) {
  const sc = { scrollTop, scrollHeight: 1000, clientHeight: 400 };
  const head = { hidden: false, innerHTML: "", dataset: {}, draggable: true };
  const el = {
    isConnected: true,
    dataset: { tileId: id },
    head,
    scrollEl: sc,
    querySelector: (sel) => (sel === ".thread-scroll" ? sc : sel === ".chat-tile-head" ? head : null),
  };
  mountedTileEls.set(id, el);
  scrollByTile.set(id, sc);
  return el;
}

const sb = {
  POD_LOCKED_EMOJI: "L",
  location: { pathname: "/", search: "", hash: "" },
  history: {
    replaceState: (_s, _t, url) => {
      const idx = String(url).indexOf("#");
      sb.location.hash = idx >= 0 ? String(url).slice(idx) : "";
    },
    pushState: () => {},
    go: () => {},
  },
  document: { hidden: false, activeElement: null, querySelector: () => null },
  queueMicrotask: (fn) => microtasks.push(fn),
  mountedTileEls,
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
    paneMenuOpen: false,
    userMenuOpen: false,
    unreadCountByBot: new Map(),
    botToolDots: new Map(),
    terminalsByTile: new Map(),
    podServices: new Map([["pod-1", { views: [{ name: "docs", title: "Docs Site" }] }]]),
  },
  voice: { state: "idle", target: null },
  renders: 0,
  disposed: [],
  storageGet: (k) => (store.has(k) ? store.get(k) : null),
  storageSet: (k, v) => store.set(k, String(v)),
  storageRemove: (k) => store.delete(k),
  sessionStorageGet: (k) => (sess.has(k) ? sess.get(k) : null),
  sessionStorageSet: (k, v) => sess.set(k, String(v)),
  findBot: (id) => {
    for (const p of pods) {
      for (const b of p.bots) {
        if (b.id === id) return b;
        for (const t of b.tasks || []) if (t.id === id) return t;
      }
    }
    return null;
  },
  findPodForBot: (id) => pods.find((p) => p.bots.some((b) => b.id === id || (b.tasks || []).some((t) => t.id === id))) || null,
  findParentBot: (id) => {
    for (const p of pods) {
      for (const b of p.bots) {
        if ((b.tasks || []).some((t) => t.id === id)) return b;
      }
    }
    return null;
  },
  botLabel: (b) => b.display_name || b.id,
  taskTitle: (b) => b.task_title || b.display_name || b.id,
  viewTitle: (v, fallback) => (v && v.title) || fallback,
  botStateOf: () => ({ state: "sleeping" }),
  isBotActive: () => false,
  chatStatusDotHTML: () => "",
  botToolDotHTML: () => "",
  contextPieHTML: () => "",
  renderStatePill: () => "",
  chatStopButtonHTML: () => "",
  taskStatusPillHTML: () => "",
  isPodOwner: () => true,
  isPodEditorOrOwner: () => true,
  podPreviewIframeAllowed: () => true,
  getTerminalTileCtrl: () => null,
  captureComposerDraft: () => {},
  closePaneMenu: () => {},
  closeContextMenu: () => {},
  openContextMenu: (trigger, items) => { ctx.lastTrigger = trigger; ctx.lastMenu = items; },
  finishVoice: () => { sb.voice.state = "idle"; },
  pruneUnfocusedAutoTts: () => {},
  renderSidebar: () => {},
  renderHeader: () => { sb.headerHTML = vm.runInContext("renderTileWorkspaceTabs()", sb); },
  renderMain: () => {
    sb.renders++;
    const vis = vm.runInContext("getVisibleTileLeaves()", sb);
    const visIds = new Set(vis.map((l) => l.id));
    // Mirror renderMainTiles's rt.detachedScrollSnap behavior on detach/re-attach.
    for (const [id, el] of mountedTileEls) {
      const wasConn = el.isConnected;
      const willConn = visIds.has(id);
      if (wasConn && !willConn) {
        el.detachedScrollSnap = el.scrollEl.scrollTop;
        el.isConnected = false;
        el.scrollEl.scrollTop = 0; // simulate browser scroll reset on detach
      } else if (!wasConn && willConn) {
        el.isConnected = true;
        if (el.detachedScrollSnap !== undefined) {
          el.scrollEl.scrollTop = el.detachedScrollSnap;
          delete el.detachedScrollSnap;
        }
      }
    }
    sb.renderHeader();
  },
  syncWorkspacePane: () => {},
  ensureVisibleTileThreadsLoaded: async () => {},
  syncTwaPttArm: () => {},
  sendPresence: () => {},
  markBotRead: (id) => sb.state.unreadCountByBot.delete(id),
  markShownChatsRead: () => {
    for (const id of vm.runInContext("getVisibleTileBotIds()", sb)) sb.state.unreadCountByBot.delete(id);
  },
  ensureSpeechHistoryLoaded: () => {},
  getThread: () => ({ loaded: true }),
  loadThread: async () => {},
  disposeMountedTileEl: (id) => { sb.disposed.push(id); mountedTileEls.delete(id); },
  getTileElById: (id) => {
    const el = mountedTileEls.get(id);
    return el && el.isConnected ? el : null;
  },
  isNearBottom: (sc) => sc.scrollHeight - sc.scrollTop - sc.clientHeight <= 48,
  $$: () => [],
  toast: () => {},
  prompt: () => "ShouldNotRename",
  confirm: () => true,
  api: () => Promise.resolve({}),
  scheduleAdoptStoredTileLayout: () => {},
};

vm.createContext(sb);
vm.runInContext(process.env.SEC_CODE, sb);
const run = (src) => vm.runInContext(src, sb);
const storedDoc = () => JSON.parse(store.get("ratchet.tileWorkspaces.v1"));
const shape = (n) => !n ? "-" : n.type === "split" ? n.dir[0] + "(" + shape(n.a) + "," + shape(n.b) + ")" : n.kind ? n.kind + "@" + n.podId : "chat:" + n.botId;

// Setup Workspace 1 with Chat (bot-a), Task (task-1), Terminal (t1), Files (f1), Preview (p1), Webview (wv1).
const tree1 = {
  type: "split",
  id: "s1",
  dir: "horizontal",
  ratio: 0.42,
  a: { type: "split", id: "s2", dir: "vertical", ratio: 0.6, a: { type: "leaf", id: "L-a", botId: "bot-a", podId: "pod-1" }, b: { type: "leaf", id: "L-t", botId: "task-1", podId: "pod-1" } },
  b: {
    type: "split",
    id: "s3",
    dir: "vertical",
    ratio: 0.5,
    a: { type: "split", id: "s4", dir: "horizontal", ratio: 0.5, a: { type: "leaf", id: "T-1", kind: "terminal", podId: "pod-1" }, b: { type: "leaf", id: "F-1", kind: "files", podId: "pod-1" } },
    b: { type: "split", id: "s5", dir: "horizontal", ratio: 0.5, a: { type: "leaf", id: "P-1", kind: "preview", podId: "pod-1" }, b: { type: "leaf", id: "W-1", kind: "webview", podId: "pod-1", view: "docs" } },
  },
};
sb.state.tileRoot = tree1;
sb.state.focusedTileId = "L-a";
sb.state.selectedBotId = "bot-a";
makeTileEl("L-a", 310);
makeTileEl("L-t", 145);
makeTileEl("T-1", 0);
makeTileEl("F-1", 0);
makeTileEl("P-1", 0);
makeTileEl("W-1", 0);
run("persistTileLayout()");
const homeBeforeJSON = JSON.stringify(storedDoc());

// 1. Tile context menus offer Maximize (not in sidebar menu!) for chat, task, and every tool tile.
run('openBotMenu({ dataset: { botId: "bot-a" } })');
assert.ok(!ctx.lastMenu.includes("tile-maximize"), "sidebar bot menu must NOT have Maximize");
run('openBotMenu({ dataset: { botId: "bot-a", tileId: "L-a" } })');
assert.ok(ctx.lastMenu.includes('data-action="tile-maximize" data-tile-id="L-a"'), "chat tile menu has Maximize");
run('openTaskMenu({ dataset: { taskId: "task-1", tileId: "L-t" } })');
assert.ok(ctx.lastMenu.includes('data-action="tile-maximize" data-tile-id="L-t"'), "task tile menu has Maximize");
for (const tid of ["T-1", "F-1", "P-1", "W-1"]) {
  run('openTileMenu({ dataset: { tileId: ' + JSON.stringify(tid) + ' } })');
  assert.ok(ctx.lastMenu.includes('data-action="tile-maximize" data-tile-id="' + tid + '"'), tid + " menu has Maximize");
}

// Tool tile heads render the ⋯ menu button.
assert.ok(run("renderToolTileHeadHTML")({ type: "leaf", id: "T-1", kind: "terminal", podId: "pod-1" }, pods[0]).includes('data-action="tile-menu" data-tile-id="T-1"'));
assert.ok(run("renderWebviewTileHeadHTML")({ type: "leaf", id: "W-1", kind: "webview", podId: "pod-1", view: "docs" }, pods[0], "Alpha Pod").includes('data-action="tile-menu" data-tile-id="W-1"'));

// 2. Maximize a tool tile (Terminal): fills workspace, gold temporary tab appears, nothing persisted!
assert.equal(run('maximizeTile("T-1")'), true);
assert.deepEqual([...run("getVisibleTileLeaves()").map((l) => l.id)], ["T-1"]);
assert.equal(sb.state.focusedToolTileId, "T-1");
assert.match(sb.headerHTML, /tile-ws-tab is-active is-temp/);
assert.match(sb.headerHTML, /data-ws-temp="1"/);
assert.match(sb.headerHTML, /draggable="false"/);
assert.match(sb.headerHTML, />Terminal · Alpha Pod</);
assert.match(sb.headerHTML, /data-action="tile-ws-close" data-ws-id="~maximized"/);
assert.equal(sb.headerHTML.includes("tile-ws-tabs is-single"), false, "strip has 2 tabs (home + temp)");
assert.equal(JSON.stringify(storedDoc()), homeBeforeJSON, "temporary workspace is NEVER persisted");
assert.equal(sess.get("ratchet.activeTileWorkspace"), undefined, "temp id not written to sessionStorage");
assert.equal(sb.disposed.length, 0, "no mounted tile disposed on maximize");

// While maximized, title bar is not draggable and menu offers Restore in place of Maximize.
const termHeadEl = mountedTileEls.get("T-1");
run("updateToolTileHeadEl")(termHeadEl, { type: "leaf", id: "T-1", kind: "terminal", podId: "pod-1" }, pods[0]);
assert.equal(termHeadEl.head.draggable, false);
run('openTileMenu({ dataset: { tileId: "T-1" } })');
assert.ok(ctx.lastMenu.includes('data-action="tile-restore"'), "maximized tile menu shows Restore");
assert.ok(!ctx.lastMenu.includes('data-action="tile-maximize"'), "Maximize not offered while already maximized");

// 3. Clicking X on the temporary workspace returns to home workspace with layout, focus, and sibling scrolls intact!
run('closeTileWorkspaceTab("~maximized")');
assert.equal(run("isAnyTileMaximized()"), false);
assert.equal(run("getVisibleTileLeaves()").length, 6);
assert.equal(sb.state.focusedToolTileId, "T-1", "focus stays on restored tile");
assert.equal(sb.state.tileRoot.ratio, 0.42, "home split ratio unchanged");
assert.equal(scrollByTile.get("L-a").scrollTop, 310, "sibling chat L-a scroll position preserved");
assert.equal(scrollByTile.get("L-t").scrollTop, 145, "sibling task L-t scroll position preserved");
assert.ok(!sb.headerHTML.includes("is-temp"), "gold tab removed on restore");

// 4. Double-click toggle on task tile & webview tile: labels match title bars and toggle restores!
assert.equal(run('toggleMaximizeTile("L-t")'), true);
assert.match(sb.headerHTML, />Ada › Fix bug</);
assert.equal(sb.state.focusedTileId, "L-t");
assert.equal(sb.state.selectedBotId, "task-1");
assert.equal(run('toggleMaximizeTile("L-t")'), true, "second toggle restores");
assert.equal(run("isAnyTileMaximized()"), false);
assert.equal(sb.state.focusedTileId, "L-t", "focus remains on restored chat tile");

assert.equal(run('toggleMaximizeTile("W-1")'), true);
assert.match(sb.headerHTML, />Docs Site · Alpha Pod</);
// Clicking home workspace tab in the strip also restores!
assert.equal(run('switchTileWorkspace("ws1")'), true);
assert.equal(run("isAnyTileMaximized()"), false);
assert.equal(run("getVisibleTileLeaves()").length, 6);

// 5. Choosing another workspace closes the temporary one and goes to that workspace.
run("addTileWorkspaceTab()");
const ws2 = run("activeTileWorkspaceId");
run('selectBot("bot-c")'); // sole tile in Workspace 2!
// Even a sole tile gets maximized into the gold temporary workspace.
const cLeafId = run('findTileLeafByBotId(state.tileRoot, "bot-c").id');
assert.equal(run('maximizeTile(' + JSON.stringify(cLeafId) + ')'), true);
assert.match(sb.headerHTML, /tile-ws-tab is-active is-temp/);
assert.match(sb.headerHTML, />Cy</);
assert.equal(run('switchTileWorkspace("ws1")'), true);
assert.equal(run("activeTileWorkspaceId"), "ws1");
assert.equal(run("isAnyTileMaximized()"), false);
assert.ok(!sb.headerHTML.includes("is-temp"));

// 6. Opening another chat while maximized leaves temporary workspace first, then acts on home workspace.
assert.equal(run('maximizeTile("P-1")'), true);
assert.equal(run("isAnyTileMaximized()"), true);
run('selectBot("bot-b")'); // bot-b is not open anywhere: opens in home workspace (ws1)
assert.equal(run("isAnyTileMaximized()"), false, "left temp workspace");
assert.equal(run("activeTileWorkspaceId"), "ws1");
assert.ok(run('findTileLeafByBotId(state.tileRoot, "bot-b")'), "bot-b opened in home workspace");

// 7. Closing the maximized tile itself closes it in home workspace too and returns there.
assert.equal(run('maximizeTile("F-1")'), true);
assert.equal(run("isTileMaximized('F-1')"), true);
run('closeTile("F-1")');
assert.equal(run("isAnyTileMaximized()"), false);
assert.equal(run('findTileLeafById(state.tileRoot, "F-1")'), null, "closed in home workspace too");
assert.ok(run("getVisibleTileLeaves()").length >= 5);

// 8. Another tab deleting home workspace leaves temporary workspace gracefully.
run('switchTileWorkspace(' + JSON.stringify(ws2) + ')');
const cLeafId2 = run('findTileLeafByBotId(state.tileRoot, "bot-c").id');
assert.equal(run('maximizeTile(' + JSON.stringify(cLeafId2) + ')'), true);
// Simulate another tab closing ws2 in localStorage.
const rawDoc = storedDoc();
const withoutWs2 = { ...rawDoc, workspaces: rawDoc.workspaces.filter((w) => w.id !== ws2), closed: [...rawDoc.closed, ws2] };
store.set("ratchet.tileWorkspaces.v1", JSON.stringify(withoutWs2));
run("adoptStoredTileWorkspaces()");
flush();
assert.equal(run("isAnyTileMaximized()"), false, "left temp workspace gracefully");
assert.equal(run("activeTileWorkspaceId"), "ws1", "rescued to surviving workspace");

// 9. Another tab removing the maximized tile from the home workspace leaves temporary workspace gracefully.
assert.equal(run('maximizeTile("P-1")'), true);
const docWithWs1 = storedDoc();
const ws1NoPreview = {
  ...docWithWs1,
  workspaces: docWithWs1.workspaces.map((w) => (w.id === "ws1" ? { ...w, tileRoot: run("removeTileLeafById")(w.tileRoot, "P-1") } : w)),
};
store.set("ratchet.tileWorkspaces.v1", JSON.stringify(ws1NoPreview));
run("adoptStoredTileWorkspaces()");
assert.equal(run("isAnyTileMaximized()"), false, "left temp workspace when maximized tile removed elsewhere");

// 10. Reload (re-hydrating from storage) never resurrects a temporary workspace.
assert.equal(run('maximizeTile("L-a")'), true);
assert.equal(storedDoc().workspaces.some((w) => w.id === "~maximized"), false);

console.log("ok");
`
	cmd := exec.Command(nodeBin, "-e", script)
	cmd.Env = append(os.Environ(), "SEC_CODE="+code)
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("tile maximize VM test failed: %v\n%s", err, out)
	}
	if !strings.Contains(string(out), "ok") {
		t.Fatalf("unexpected output: %s", out)
	}
}

// Defect 1: Restoring a maximized Preview/Webview tile with Element.moveBefore()
// must never remove the moved live tile from its new split branch.
func TestTileMaximizeDefect1PreviewRestoreMoveBeforeVM(t *testing.T) {
	_, slice := appJSForVM(t)
	nodeBin := findNodeBinary()
	if nodeBin == "" {
		t.Skip("node binary not available")
	}
	code := strings.Join([]string{
		tilesScriptForVM(t),
		slice("function replaceMainTree(", "function renderMain("),
	}, "\n")

	script := `
const assert = require("node:assert/strict");
const vm = require("node:vm");

function makeNode(tag, cls = "") {
  const node = {
    tagName: tag.toUpperCase(),
    className: cls,
    dataset: {},
    parentNode: null,
    childNodes: [],
    hidden: false,
    get isConnected() {
      let cur = this;
      while (cur) {
        if (cur === rootDoc) return true;
        cur = cur.parentNode;
      }
      return false;
    },
    contains(other) {
      let cur = other;
      while (cur) {
        if (cur === this) return true;
        cur = cur.parentNode;
      }
      return false;
    },
    appendChild(child) {
      if (child.parentNode) child.remove();
      child.parentNode = this;
      this.childNodes.push(child);
      return child;
    },
    insertBefore(child, ref) {
      if (child.parentNode) child.remove();
      const idx = ref ? this.childNodes.indexOf(ref) : -1;
      child.parentNode = this;
      if (idx >= 0) this.childNodes.splice(idx, 0, child);
      else this.childNodes.push(child);
      return child;
    },
    moveBefore(child, ref) {
      return this.insertBefore(child, ref);
    },
    remove() {
      if (!this.parentNode) return;
      const i = this.parentNode.childNodes.indexOf(this);
      if (i >= 0) this.parentNode.childNodes.splice(i, 1);
      this.parentNode = null;
    },
    querySelectorAll(sel) {
      const out = [];
      const walk = (n) => {
        for (const c of n.childNodes) {
          if (sel === ".chat-tile-live-slot" && c.className === "chat-tile-live-slot") out.push(c);
          walk(c);
        }
      };
      walk(this);
      return out;
    },
  };
  return node;
}

const rootDoc = makeNode("body");
const mainEl = makeNode("main");
rootDoc.appendChild(mainEl);

const chatEl = makeNode("section", "chat-tile");
chatEl.dataset.tileId = "L-a";
const prevEl = makeNode("section", "chat-tile tool-tile kind-preview");
prevEl.dataset.tileId = "P-1";
const mountedTileEls = new Map([["L-a", chatEl], ["P-1", prevEl]]);

const sb = {
  document: { createElement: (t) => makeNode(t) },
  mountedTileEls,
};
vm.createContext(sb);
vm.runInContext(process.env.SEC_CODE, sb);

// 1. Start in single-tile maximized state: prevEl is direct child of mainEl.
mainEl.appendChild(prevEl);
const visibleRestore = [
  { type: "leaf", id: "L-a", botId: "bot-a", podId: "pod-1" },
  { type: "leaf", id: "P-1", kind: "preview", podId: "pod-1" },
];
const liveRestore = sb.livePreviewTileEls(mainEl, visibleRestore);
assert.equal(liveRestore.get("P-1"), prevEl);

// Build split tree DOM with a live slot for P-1.
const splitEl = makeNode("div", "chat-tile-split");
const branchA = makeNode("div", "chat-tile-branch branch-a");
branchA.appendChild(chatEl);
const branchB = makeNode("div", "chat-tile-branch branch-b");
const slotB = makeNode("div", "chat-tile-live-slot");
slotB.dataset.liveSlot = "P-1";
branchB.appendChild(slotB);
splitEl.appendChild(branchA);
splitEl.appendChild(branchB);

sb.replaceMainTree(mainEl, splitEl, true, liveRestore);
assert.equal(prevEl.isConnected, true, "restored Preview tile must stay connected in DOM");
assert.equal(prevEl.parentNode, branchB, "restored Preview tile must stay inside branchB");
assert.deepEqual(branchB.childNodes, [prevEl], "branchB must not be left empty");
assert.equal(mainEl.contains(prevEl), true);

// 2. Multi -> single (maximize Preview): prevEl moves from branchB directly into mainEl.
const liveMax = sb.livePreviewTileEls(mainEl, [{ type: "leaf", id: "P-1", kind: "preview", podId: "pod-1" }]);
const singleSlot = makeNode("div", "chat-tile-live-slot");
singleSlot.dataset.liveSlot = "P-1";
sb.replaceMainTree(mainEl, singleSlot, false, liveMax);
assert.equal(prevEl.isConnected, true, "maximized Preview tile must stay connected");
assert.equal(prevEl.parentNode, mainEl, "maximized Preview tile must be direct child of #main");
assert.deepEqual(mainEl.childNodes, [prevEl]);

// 3. Single -> single same live tile: must stay in #main.
const liveSame = sb.livePreviewTileEls(mainEl, [{ type: "leaf", id: "P-1", kind: "preview", podId: "pod-1" }]);
const sameSlot = makeNode("div", "chat-tile-live-slot");
sameSlot.dataset.liveSlot = "P-1";
sb.replaceMainTree(mainEl, sameSlot, false, liveSame);
assert.equal(prevEl.isConnected, true);
assert.deepEqual(mainEl.childNodes, [prevEl]);

console.log("ok");
`
	cmd := exec.Command(nodeBin, "-e", script)
	cmd.Env = append(os.Environ(), "SEC_CODE="+code)
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("Defect 1 VM test failed: %v\n%s", err, out)
	}
	if !strings.Contains(string(out), "ok") {
		t.Fatalf("unexpected output: %s", out)
	}
}

// Defect 2: Mobile/narrow Browser Back (popstate) from a maximized tool tile
// exits maximize first (as its own mobileBackStack layer) and returns to the
// exact pre-maximize view without desyncing narrowTileId / focusedToolTileId.
func TestTileMaximizeDefect2MobileBackPopstateVM(t *testing.T) {
	_, slice := appJSForVM(t)
	nodeBin := findNodeBinary()
	if nodeBin == "" {
		t.Skip("node binary not available")
	}
	code := strings.Join([]string{
		tilesScriptForVM(t),
		slice("const ESC_MAP =", "function num("),
		slice("const CHAT_TILE_LAYOUT_KEY = ", "const CHAT_TILE_RESIZER_PX"),
		`const WS_TILE_LAYOUT_KEY = "ratchet.wsTileLayout";`,
		`const SIDEBAR_MIGRATED_KEY = "ratchet.sidebarMigrated";`,
		`var sidebarMigrationFlagPending = false;`,
		slice("function persistSelectedBot()", "function filesTreeModeInitial()"),
		slice("// The workspaces this tab knows", "// ---------------------------------------------------------------------------\n// 1c."),
		slice("function getVisibleTileLeaves()", "// Responsive layout mode sync."),
		slice("// 1d. Tile workspaces", "// ---------------------------------------------------------------------------\n// 2. Markdown"),
		slice("const mobileBackStack = [];", "function sidebarCollapsed()"),
		slice("function activePodBots(pod)", "function archivedPodBots("),
		slice("function isTaskBot(b)", "function openTasksOf("),
		slice("function selectedBot()", "function getThread("),
		slice("function isPodLocked(pod)", "// Fully scrub a locked encrypted Pod"),
		slice("function toolTileKindLabel(kind)", "function createToolTileShellEl("),
		slice("// Highlights the tile holding keyboard focus", "async function stopBot("),
		slice("function setupMobileSidebarGestures()", "if (!sidebar) return;"),
		`}`,
	}, "\n")

	script := `
const assert = require("node:assert/strict");
const vm = require("node:vm");

const store = new Map([["ratchet.sidebarMigrated", "1"]]);
const sess = new Map();
const pods = [{ id: "pod-1", slug: "alpha", display_name: "Alpha Pod", bots: [{ id: "bot-a", pod_id: "pod-1", display_name: "Ada" }] }];
const listeners = new Map();
const microtasks = [];
const flush = () => { while (microtasks.length) microtasks.shift()(); };
let historyPushes = 0;
let historyGos = [];

const sb = {
  window: {
    innerWidth: 390,
    addEventListener: (ev, fn) => {
      if (!listeners.has(ev)) listeners.set(ev, []);
      listeners.get(ev).push(fn);
    },
  },
  location: { pathname: "/", search: "", hash: "#/bot/bot-a", href: "http://localhost/#/bot/bot-a" },
  history: {
    pushState: () => { historyPushes++; },
    replaceState: (_s, _t, url) => {
      const idx = String(url).indexOf("#");
      sb.location.hash = idx >= 0 ? String(url).slice(idx) : "";
    },
    go: (n) => {
      historyGos.push(n);
      // Browser fires popstate asynchronously for history.go(-k).
      for (const fn of listeners.get("popstate") || []) fn();
    },
  },
  document: {
    hidden: false,
    activeElement: null,
    getElementById: () => null,
    querySelector: () => null,
  },
  queueMicrotask: (fn) => microtasks.push(fn),
  state: {
    pods,
    tileRoot: {
      type: "split", id: "s1", dir: "horizontal", ratio: 0.5,
      a: { type: "leaf", id: "L-a", botId: "bot-a", podId: "pod-1" },
      b: { type: "leaf", id: "T-1", kind: "terminal", podId: "pod-1" },
    },
    focusedTileId: "L-a",
    focusedToolTileId: "",
    narrowTileId: "",
    selectedBotId: "bot-a",
    selectedLockedPodId: null,
    mountedBotId: "bot-a",
    tileMode: "narrow",
    tileCollapsed: true,
    paneMenuOpen: false,
    userMenuOpen: false,
    unreadCountByBot: new Map(),
    botToolDots: new Map(),
    terminalsByTile: new Map(),
    podServices: new Map(),
  },
  voice: { state: "idle", target: null },
  storageGet: (k) => (store.has(k) ? store.get(k) : null),
  storageSet: (k, v) => store.set(k, String(v)),
  storageRemove: (k) => store.delete(k),
  sessionStorageGet: (k) => (sess.has(k) ? sess.get(k) : null),
  sessionStorageSet: (k, v) => sess.set(k, String(v)),
  isNarrowWorkspace: () => true,
  isModalOpen: () => false,
  closeModal: () => {},
  closeUserMenu: () => {},
  closePaneMenu: () => {},
  closeComposerMenus: () => {},
  sidebarCollapsed: () => true,
  setSidebarCollapsed: () => {},
  stepBackInMobileFiles: () => false,
  botLabel: (b) => b.display_name || b.id,
  taskTitle: (b) => b.display_name || b.id,
  isPodEditorOrOwner: () => true,
  getTerminalTileCtrl: () => null,
  captureComposerDraft: () => {},
  finishVoice: () => {},
  pruneUnfocusedAutoTts: () => {},
  renderSidebar: () => {},
  renderHeader: () => {},
  renderMain: () => {},
  ensureVisibleTileThreadsLoaded: async () => {},
  syncTwaPttArm: () => {},
  sendPresence: () => {},
  markBotRead: () => {},
  syncBotHash: () => {},
  ensureSpeechHistoryLoaded: () => {},
  getThread: () => ({ loaded: true }),
  loadThread: async () => {},
  disposeMountedTileEl: () => {},
  getTileElById: () => null,
  $$: () => [],
  toast: () => {},
  api: () => Promise.resolve({}),
  scheduleAdoptStoredTileLayout: () => {},
};
vm.createContext(sb);
vm.runInContext(process.env.SEC_CODE, sb);
const run = (src) => vm.runInContext(src, sb);

run("setupMobileSidebarGestures()");
const fireBack = () => { for (const fn of listeners.get("popstate") || []) fn(); };

// 1. Switch to Terminal T-1 in narrow mode -> pushes "tile".
run('showNarrowTile("T-1")');
assert.deepEqual([...run("mobileBackStack")], ["tile"]);
assert.equal(sb.state.narrowTileId, "T-1");
assert.equal(sb.state.focusedToolTileId, "T-1");

// 2. Maximize T-1 -> pushes "maximize" above "tile".
assert.equal(run('maximizeTile("T-1")'), true);
assert.deepEqual([...run("mobileBackStack")], ["tile", "maximize"]);

// 3. First Back (popstate) leaves maximize ONLY and returns to pre-maximize narrow T-1!
fireBack();
assert.equal(run("isAnyTileMaximized()"), false, "Back must leave maximize");
assert.equal(sb.state.narrowTileId, "T-1", "narrowTileId must stay on T-1");
assert.equal(sb.state.focusedToolTileId, "T-1", "focusedToolTileId must stay on T-1");
assert.deepEqual([...run("mobileBackStack")], ["tile"], "tile Back layer preserved");

// 4. Second Back (popstate) returns from narrow T-1 to Chat!
fireBack();
assert.equal(sb.state.narrowTileId, "", "second Back returns to Chat");
assert.equal(sb.state.focusedToolTileId, "");
assert.deepEqual([...run("mobileBackStack")], []);

// 5. Non-popstate restore (clicking X) pops "maximize" and unwinds 1 history step cleanly.
run('showNarrowTile("T-1")');
run('maximizeTile("T-1")');
historyGos.length = 0;
run('closeTileWorkspaceTab("~maximized")');
flush();
assert.equal(run("isAnyTileMaximized()"), false);
assert.equal(sb.state.narrowTileId, "T-1");
assert.deepEqual([...run("mobileBackStack")], ["tile"]);
assert.deepEqual(historyGos, [-1], "unwound exactly the maximize history entry");

console.log("ok");
`
	cmd := exec.Command(nodeBin, "-e", script)
	cmd.Env = append(os.Environ(), "SEC_CODE="+code)
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("Defect 2 VM test failed: %v\n%s", err, out)
	}
	if !strings.Contains(string(out), "ok") {
		t.Fatalf("unexpected output: %s", out)
	}
}

// Defect 3: hashchange to #/bot/<id> for the already-selected bot while a tool
// tile is maximized must exit maximize, focus/show the chat, scroll to latest,
// and only mark it read once visible.
func TestTileMaximizeDefect3HashchangeAlreadySelectedBotVM(t *testing.T) {
	_, slice := appJSForVM(t)
	nodeBin := findNodeBinary()
	if nodeBin == "" {
		t.Skip("node binary not available")
	}
	code := strings.Join([]string{
		tilesScriptForVM(t),
		slice("const ESC_MAP =", "function num("),
		slice("const CHAT_TILE_LAYOUT_KEY = ", "const CHAT_TILE_RESIZER_PX"),
		`const WS_TILE_LAYOUT_KEY = "ratchet.wsTileLayout";`,
		`const SIDEBAR_MIGRATED_KEY = "ratchet.sidebarMigrated";`,
		`var sidebarMigrationFlagPending = false;`,
		slice("function persistSelectedBot()", "function filesTreeModeInitial()"),
		slice("// The workspaces this tab knows", "// ---------------------------------------------------------------------------\n// 1c."),
		slice("function getVisibleTileLeaves()", "// Responsive layout mode sync."),
		slice("// 1d. Tile workspaces", "// ---------------------------------------------------------------------------\n// 2. Markdown"),
		slice("function activePodBots(pod)", "function archivedPodBots("),
		slice("function isTaskBot(b)", "function openTasksOf("),
		slice("function selectedBot()", "function getThread("),
		slice("function isPodLocked(pod)", "// Fully scrub a locked encrypted Pod"),
		slice("function deepLinkBotIdFromHash()", "// Dedupes identical consecutive payloads"),
		slice("// Highlights the tile holding keyboard focus", "async function stopBot("),
		`let ignoringBackPops = 0;`,
		`function registerHashchange() {`,
		slice(`window.addEventListener("hashchange", () => {`, `setInterval(() => {`),
		`}`,
	}, "\n")

	script := `
const assert = require("node:assert/strict");
const vm = require("node:vm");

const store = new Map([["ratchet.sidebarMigrated", "1"]]);
const sess = new Map();
const pods = [{ id: "pod-1", slug: "alpha", display_name: "Alpha Pod", bots: [{ id: "bot-a", pod_id: "pod-1", display_name: "Ada" }] }];
let onHash = null;
const readEvents = [];
const scrolledEls = [];
const tileAEl = { isConnected: true, dataset: { tileId: "L-a", botId: "bot-a" } };

const sb = {
  window: { addEventListener: (ev, fn) => { if (ev === "hashchange") onHash = fn; } },
  location: { pathname: "/", search: "", hash: "#/bot/bot-a" },
  history: { replaceState: () => {}, pushState: () => {}, go: () => {} },
  document: { hidden: false, activeElement: null, querySelector: () => null },
  queueMicrotask: (fn) => fn(),
  state: {
    pods,
    tileRoot: {
      type: "split", id: "s1", dir: "horizontal", ratio: 0.5,
      a: { type: "leaf", id: "L-a", botId: "bot-a", podId: "pod-1" },
      b: { type: "leaf", id: "T-1", kind: "terminal", podId: "pod-1" },
    },
    focusedTileId: "L-a",
    focusedToolTileId: "",
    narrowTileId: "",
    selectedBotId: "bot-a",
    selectedLockedPodId: null,
    mountedBotId: "bot-a",
    tileMode: "wide",
    tileCollapsed: false,
    paneMenuOpen: false,
    userMenuOpen: false,
    unreadCountByBot: new Map([["bot-a", 3]]),
    botToolDots: new Map(),
    terminalsByTile: new Map(),
    podServices: new Map(),
  },
  voice: { state: "idle", target: null },
  storageGet: (k) => (store.has(k) ? store.get(k) : null),
  storageSet: (k, v) => store.set(k, String(v)),
  storageRemove: (k) => store.delete(k),
  sessionStorageGet: (k) => (sess.has(k) ? sess.get(k) : null),
  sessionStorageSet: (k, v) => sess.set(k, String(v)),
  botLabel: (b) => b.display_name || b.id,
  taskTitle: (b) => b.display_name || b.id,
  isPodEditorOrOwner: () => true,
  getTerminalTileCtrl: () => null,
  captureComposerDraft: () => {},
  closeModal: () => {},
  closeUserMenu: () => {},
  closePaneMenu: () => {},
  closeComposerMenus: () => {},
  popMobileBackPredicate: () => {},
  isMobileDrawerViewport: () => false,
  sidebarCollapsed: () => false,
  setSidebarCollapsed: () => {},
  syncOnResume: () => {},
  finishVoice: () => {},
  pruneUnfocusedAutoTts: () => {},
  renderSidebar: () => {},
  renderHeader: () => {},
  renderMain: () => {
    const vis = vm.runInContext("getVisibleTileLeaves()", sb).map((l) => l.id);
    tileAEl.isConnected = vis.includes("L-a");
  },
  findTileElForBot: (id) => (id === "bot-a" && tileAEl.isConnected ? tileAEl : null),
  scrollToLatest: (el) => scrolledEls.push(el),
  markBotRead: (id) => {
    const vis = vm.runInContext("isBotVisibleInTiles(" + JSON.stringify(id) + ")", sb);
    readEvents.push({ id, vis });
    sb.state.unreadCountByBot.delete(id);
  },
  syncBotHash: () => {},
  ensureSpeechHistoryLoaded: () => {},
  ensureVisibleTileThreadsLoaded: async () => {},
  syncTwaPttArm: () => {},
  sendPresence: () => {},
  getThread: () => ({ loaded: true }),
  loadThread: async () => {},
  disposeMountedTileEl: () => {},
  getTileElById: (id) => (id === "L-a" && tileAEl.isConnected ? tileAEl : null),
  $$: () => [],
  toast: () => {},
  api: () => Promise.resolve({}),
  scheduleAdoptStoredTileLayout: () => {},
};
vm.createContext(sb);
vm.runInContext(process.env.SEC_CODE, sb);
const run = (src) => vm.runInContext(src, sb);

run("registerHashchange()");
assert.equal(run('maximizeTile("T-1")'), true);
assert.equal(sb.state.selectedBotId, "bot-a", "selectedBotId remains bot-a");
assert.equal(tileAEl.isConnected, false, "bot-a is hidden behind maximized T-1");
readEvents.length = 0;

onHash();
assert.equal(run("isAnyTileMaximized()"), false, "hashchange must exit maximize");
assert.equal(tileAEl.isConnected, true, "bot-a tile must now be visible");
assert.equal(sb.state.focusedToolTileId, "", "focus moves from tool tile to bot-a chat");
assert.deepEqual(scrolledEls, [tileAEl], "scrollToLatest receives the visible chat tile");
assert.ok(readEvents.length > 0 && readEvents.every((e) => e.vis === true), "bot-a must never be marked read while hidden");

console.log("ok");
`
	cmd := exec.Command(nodeBin, "-e", script)
	cmd.Env = append(os.Environ(), "SEC_CODE="+code)
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("Defect 3 VM test failed: %v\n%s", err, out)
	}
	if !strings.Contains(string(out), "ok") {
		t.Fatalf("unexpected output: %s", out)
	}
}

// Defect 4: Header tile switcher (#pane-dropdown-btn) reflects the maximized
// tile in both narrow and tucked modes (never stale "Chat" or "Chats >_ 2").
func TestTileMaximizeDefect4NarrowTuckedTileSwitcherVM(t *testing.T) {
	_, slice := appJSForVM(t)
	nodeBin := findNodeBinary()
	if nodeBin == "" {
		t.Skip("node binary not available")
	}
	code := strings.Join([]string{
		tilesScriptForVM(t),
		slice("const ESC_MAP =", "function num("),
		slice("const CHAT_TILE_LAYOUT_KEY = ", "const CHAT_TILE_RESIZER_PX"),
		`const WS_TILE_LAYOUT_KEY = "ratchet.wsTileLayout";`,
		`const SIDEBAR_MIGRATED_KEY = "ratchet.sidebarMigrated";`,
		`var sidebarMigrationFlagPending = false;`,
		slice("function persistSelectedBot()", "function filesTreeModeInitial()"),
		slice("// The workspaces this tab knows", "// ---------------------------------------------------------------------------\n// 1c."),
		slice("function getVisibleTileLeaves()", "// Responsive layout mode sync."),
		slice("// 1d. Tile workspaces", "// ---------------------------------------------------------------------------\n// 2. Markdown"),
		slice("function activePodBots(pod)", "function archivedPodBots("),
		slice("function isTaskBot(b)", "function openTasksOf("),
		slice("function selectedBot()", "function getThread("),
		slice("function isPodLocked(pod)", "// Fully scrub a locked encrypted Pod"),
		slice("// lastKnown marks", "const SPEAKER_ON_SVG"),
		slice("function toolTileKindLabel(kind)", "function createToolTileShellEl("),
		slice("function addToolTileKinds()", "function openAddTileMenu("),
		slice("// Highlights the tile holding keyboard focus", "async function stopBot("),
	}, "\n")

	script := `
const assert = require("node:assert/strict");
const vm = require("node:vm");

const store = new Map([["ratchet.sidebarMigrated", "1"]]);
const sess = new Map();
const pods = [{
  id: "pod-1", slug: "alpha", display_name: "Alpha Pod",
  vm_status: { state: "active", tmux_active: true },
  bots: [
    { id: "bot-a", pod_id: "pod-1", display_name: "Ada", tasks: [{ id: "task-1", kind: "task", parent_bot_id: "bot-a", pod_id: "pod-1", task_title: "Fix bug", task_status: "open" }] },
    { id: "bot-b", pod_id: "pod-1", display_name: "Bob" },
  ],
}];

const sb = {
  location: { pathname: "/", search: "", hash: "" },
  history: { replaceState: () => {}, pushState: () => {}, go: () => {} },
  document: { hidden: false, activeElement: null, querySelector: () => null },
  queueMicrotask: (fn) => fn(),
  state: {
    pods,
    tileRoot: {
      type: "split", id: "s1", dir: "horizontal", ratio: 0.5,
      a: {
        type: "split", id: "s2", dir: "vertical", ratio: 0.5,
        a: { type: "leaf", id: "L-a", botId: "bot-a", podId: "pod-1" },
        b: { type: "split", id: "s3", dir: "horizontal", ratio: 0.5, a: { type: "leaf", id: "L-b", botId: "bot-b", podId: "pod-1" }, b: { type: "leaf", id: "L-t", botId: "task-1", podId: "pod-1" } },
      },
      b: { type: "split", id: "s4", dir: "vertical", ratio: 0.5, a: { type: "leaf", id: "T-1", kind: "terminal", podId: "pod-1" }, b: { type: "leaf", id: "F-1", kind: "files", podId: "pod-1" } },
    },
    focusedTileId: "L-a",
    focusedToolTileId: "",
    narrowTileId: "",
    selectedBotId: "bot-a",
    selectedLockedPodId: null,
    mountedBotId: "bot-a",
    tileMode: "wide",
    tileCollapsed: false,
    paneMenuOpen: false,
    userMenuOpen: false,
    unreadCountByBot: new Map(),
    botToolDots: new Map(),
    terminalsByTile: new Map(),
    podServices: new Map(),
  },
  voice: { state: "idle", target: null },
  storageGet: (k) => (store.has(k) ? store.get(k) : null),
  storageSet: (k, v) => store.set(k, String(v)),
  storageRemove: (k) => store.delete(k),
  sessionStorageGet: (k) => (sess.has(k) ? sess.get(k) : null),
  sessionStorageSet: (k, v) => sess.set(k, String(v)),
  botLabel: (b) => b.display_name || b.id,
  taskTitle: (b) => b.task_title || b.display_name || b.id,
  isAnyPodPreviewEnabled: () => false,
  isPodEditorOrOwner: () => true,
  getTerminalTileCtrl: () => null,
  captureComposerDraft: () => {},
  closePaneMenu: () => {},
  finishVoice: () => {},
  pruneUnfocusedAutoTts: () => {},
  renderSidebar: () => {},
  renderHeader: () => {},
  renderMain: () => {},
  ensureVisibleTileThreadsLoaded: async () => {},
  syncTwaPttArm: () => {},
  sendPresence: () => {},
  markBotRead: () => {},
  syncBotHash: () => {},
  ensureSpeechHistoryLoaded: () => {},
  getThread: () => ({ loaded: true }),
  loadThread: async () => {},
  disposeMountedTileEl: () => {},
  getTileElById: () => null,
  $$: () => [],
  toast: () => {},
  api: () => Promise.resolve({}),
  scheduleAdoptStoredTileLayout: () => {},
};
vm.createContext(sb);
vm.runInContext(process.env.SEC_CODE, sb);
const run = (src) => vm.runInContext(src, sb);

// (a) Maximize Terminal T-1 in wide mode, then resize into narrow/collapsed (narrowTileId is still "").
assert.equal(run('maximizeTile("T-1")'), true);
sb.state.tileMode = "narrow";
sb.state.tileCollapsed = true;
const swTerm = run("renderTileSwitcher")(pods[0]);
assert.match(swTerm, /pane-dropdown-label">.*Terminal<\/span>/, "switcher label must show Terminal");
assert.ok(!swTerm.includes('pane-dropdown-label">💬'), "must NOT say Chat while Terminal is maximized");
assert.match(swTerm, /pane-dropdown-item active"[^>]*data-tile-id="T-1"/, "T-1 must be the active menu item");
assert.ok(!/pane-dropdown-item active"[^>]*data-tile-id="L-a"/.test(swTerm), "hidden L-a must NOT be active");

// (b) Tucked mode (3 chats + 2 tools): maximize task tile L-t -> singular "Chat", NO "Chats", NO tool badge!
run("restoreMaximizedTile()");
sb.state.tileMode = "tucked";
sb.state.tileCollapsed = true;
assert.equal(run('maximizeTile("L-t")'), true);
const swTask = run("renderTileSwitcher")(pods[0]);
assert.ok(!swTask.includes("Chats"), "must NOT say plural Chats while one task tile is maximized");
assert.ok(!swTask.includes("pane-tool-count"), "must NOT show tucked tool count badge while maximized");
assert.match(swTask, /pane-dropdown-label">💬<span class="pane-label"> Chat<\/span>/);
assert.match(swTask, /pane-dropdown-item active"[^>]*data-tile-id="L-t"/, "L-t must be the active menu item");

console.log("ok");
`
	cmd := exec.Command(nodeBin, "-e", script)
	cmd.Env = append(os.Environ(), "SEC_CODE="+code)
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("Defect 4 VM test failed: %v\n%s", err, out)
	}
	if !strings.Contains(string(out), "ok") {
		t.Fatalf("unexpected output: %s", out)
	}
}

// Defect 5 (+ Nits 1 & 2): Exiting maximize via opening a new chat, placing a
// new tool tile, restoring Pod views, or using the narrow switcher must restore
// sibling chat scroll positions AND measure home-layout anchor geometry (never
// full-screen maximized geometry). Also checks onPodServicesChanged refreshing
// header and pruneUnfocusedAutoTts running while multi-tile is still active.
func TestTileMaximizeDefect5ExitScrollsGeometryAndNitsVM(t *testing.T) {
	_, slice := appJSForVM(t)
	nodeBin := findNodeBinary()
	if nodeBin == "" {
		t.Skip("node binary not available")
	}
	code := strings.Join([]string{
		tilesScriptForVM(t),
		slice("const ESC_MAP =", "function num("),
		slice("const CHAT_TILE_LAYOUT_KEY = ", "const CHAT_TILE_RESIZER_PX"),
		`const WS_TILE_LAYOUT_KEY = "ratchet.wsTileLayout";`,
		`const SIDEBAR_MIGRATED_KEY = "ratchet.sidebarMigrated";`,
		`var sidebarMigrationFlagPending = false;`,
		slice("function persistSelectedBot()", "function filesTreeModeInitial()"),
		slice("// The workspaces this tab knows", "// ---------------------------------------------------------------------------\n// 1c."),
		slice("function getVisibleTileLeaves()", "// Responsive layout mode sync."),
		slice("// 1d. Tile workspaces", "// ---------------------------------------------------------------------------\n// 2. Markdown"),
		slice("function activePodBots(pod)", "function archivedPodBots("),
		slice("function isTaskBot(b)", "function openTasksOf("),
		slice("function selectedBot()", "function getThread("),
		slice("function isPodLocked(pod)", "// Fully scrub a locked encrypted Pod"),
		slice("function openTerminalTileForPod(", "function addToolTileKinds()"),
		slice("// The Pod's services changed:", "// ---- \"Restore views\""),
		slice("// Highlights the tile holding keyboard focus", "async function stopBot("),
	}, "\n")

	script := `
const assert = require("node:assert/strict");
const vm = require("node:vm");

const store = new Map([["ratchet.sidebarMigrated", "1"]]);
const sess = new Map();
const pods = [{
  id: "pod-1", slug: "alpha", display_name: "Alpha Pod",
  bots: [
    { id: "bot-a", pod_id: "pod-1", display_name: "Ada" },
    { id: "bot-b", pod_id: "pod-1", display_name: "Bob" },
    { id: "bot-d", pod_id: "pod-1", display_name: "Dan" },
  ],
}];

const mountedTileEls = new Map();
let measuredWidthsDuringPlacement = [];
let pruneCalledWhileMulti = [];
let headerRenderCount = 0;

function makeTileEl(id, scrollTop = 0) {
  const sc = { scrollTop, scrollHeight: 1000, clientHeight: 400 };
  const el = {
    isConnected: true,
    dataset: { tileId: id },
    scrollEl: sc,
    querySelector: (sel) => (sel === ".thread-scroll" ? sc : null),
    getBoundingClientRect: () => {
      // Simulate real layout: full-screen (1300px) when maximized, narrow (400px) in home multi-tile.
      const isMax = vm.runInContext("isAnyTileMaximized()", sb);
      const w = isMax ? 1300 : 400;
      return { width: w, height: 800, left: 0, top: 0, right: w, bottom: 800 };
    },
  };
  mountedTileEls.set(id, el);
  return el;
}

const sb = {
  window: { innerWidth: 1600, innerHeight: 900 },
  location: { pathname: "/", search: "", hash: "" },
  history: { replaceState: () => {}, pushState: () => {}, go: () => {} },
  document: { hidden: false, activeElement: null, querySelector: () => null, documentElement: { clientWidth: 1600, clientHeight: 900 } },
  queueMicrotask: (fn) => fn(),
  mountedTileEls,
  state: {
    pods,
    tileRoot: {
      type: "split", id: "s1", dir: "horizontal", ratio: 0.5,
      a: { type: "split", id: "s2", dir: "vertical", ratio: 0.5, a: { type: "leaf", id: "L-a", botId: "bot-a", podId: "pod-1" }, b: { type: "leaf", id: "L-b", botId: "bot-b", podId: "pod-1" } },
      b: { type: "split", id: "s3", dir: "vertical", ratio: 0.5, a: { type: "leaf", id: "T-1", kind: "terminal", podId: "pod-1" }, b: { type: "leaf", id: "W-1", kind: "webview", podId: "pod-1", view: "docs" } },
    },
    focusedTileId: "L-a",
    focusedToolTileId: "",
    narrowTileId: "",
    selectedBotId: "bot-a",
    selectedLockedPodId: null,
    mountedBotId: "bot-a",
    tileMode: "wide",
    tileCollapsed: false,
    paneMenuOpen: false,
    userMenuOpen: false,
    unreadCountByBot: new Map(),
    botToolDots: new Map(),
    terminalsByTile: new Map(),
    podServices: new Map([["pod-1", { views: [{ name: "docs", title: "Docs v1" }] }]]),
  },
  voice: { state: "idle", target: null },
  storageGet: (k) => (store.has(k) ? store.get(k) : null),
  storageSet: (k, v) => store.set(k, String(v)),
  storageRemove: (k) => store.delete(k),
  sessionStorageGet: (k) => (sess.has(k) ? sess.get(k) : null),
  sessionStorageSet: (k, v) => sess.set(k, String(v)),
  botLabel: (b) => b.display_name || b.id,
  taskTitle: (b) => b.display_name || b.id,
  isPodEditorOrOwner: () => true,
  releaseTerminalKeyboard: () => {},
  getTerminalTileCtrl: () => null,
  captureComposerDraft: () => {},
  closePaneMenu: () => {},
  closeContextMenu: () => {},
  finishVoice: () => {},
  pruneUnfocusedAutoTts: () => { pruneCalledWhileMulti.push(vm.runInContext("isMultiTileActive()", sb)); },
  renderSidebar: () => {},
  renderHeader: () => { headerRenderCount++; },
  renderMain: () => {
    const vis = vm.runInContext("getVisibleTileLeaves()", sb);
    const visIds = new Set(vis.map((l) => l.id));
    // Mirror real renderMainTiles: snapshot connected tiles, store detachedScrollSnap
    // on newly-detached tiles, and restore live or detachedScrollSnap on visible tiles.
    const snaps = new Map();
    for (const [id, el] of mountedTileEls) {
      if (el.isConnected) snaps.set(id, el.scrollEl.scrollTop);
    }
    for (const [id, el] of mountedTileEls) {
      const wasConn = el.isConnected;
      el.isConnected = visIds.has(id);
      if (wasConn && !el.isConnected) {
        el.detachedScrollSnap = snaps.get(id);
        el.scrollEl.scrollTop = 0; // browser resets detached scrollTop
      }
    }
    for (const leaf of vis) {
      const el = mountedTileEls.get(leaf.id);
      if (!el) continue;
      if (snaps.has(leaf.id)) el.scrollEl.scrollTop = snaps.get(leaf.id);
      else if (el.detachedScrollSnap !== undefined) {
        el.scrollEl.scrollTop = el.detachedScrollSnap;
        delete el.detachedScrollSnap;
      }
    }
  },
  currentToolTilePlacement: (_root, anchor, _item) => {
    const el = anchor ? sb.getTileElById(anchor.id) : null;
    if (el) measuredWidthsDuringPlacement.push(el.getBoundingClientRect().width);
    return { anchorId: anchor ? anchor.id : "", zone: "right" };
  },
  applyTileLayoutMode: () => ({ mode: "wide", collapsed: false }),
  noteTileLayoutChange: () => {},
  updateToolTileHeadEl: () => {},
  syncPreviewTiles: () => {},
  syncPodViewDots: () => {},
  paintPodServicesPanel: () => {},
  schedulePodServiceLogs: () => {},
  ensureVisibleTileThreadsLoaded: async () => {},
  syncTwaPttArm: () => {},
  sendPresence: () => {},
  markBotRead: () => {},
  syncBotHash: () => {},
  ensureSpeechHistoryLoaded: () => {},
  getThread: () => ({ loaded: true }),
  loadThread: async () => {},
  disposeMountedTileEl: (id) => mountedTileEls.delete(id),
  getTileElById: (id) => {
    const el = mountedTileEls.get(id);
    return el && el.isConnected ? el : null;
  },
  isNearBottom: (sc) => sc.scrollHeight - sc.scrollTop - sc.clientHeight <= 48,
  $$: () => [],
  toast: () => {},
  api: () => Promise.resolve({}),
  scheduleAdoptStoredTileLayout: () => {},
};
vm.createContext(sb);
vm.runInContext(process.env.SEC_CODE, sb);
const run = (src) => vm.runInContext(src, sb);

const elA = makeTileEl("L-a", 200);
const elB = makeTileEl("L-b", 340);
makeTileEl("T-1", 0);
makeTileEl("W-1", 0);

// 1. Opening a new Terminal tile via openTerminalTileForPod while T-1 is maximized:
//    - Must restore Bob's scrollTop = 340 (NOT 0!)
//    - Must measure anchor at home width (400), NOT maximized width (1300)!
assert.equal(run('maximizeTile("T-1")'), true);
assert.equal(elB.scrollEl.scrollTop, 0, "detached sibling reset to 0 while hidden");
measuredWidthsDuringPlacement.length = 0;
run('openTerminalTileForPod("pod-1")');
assert.equal(run("isAnyTileMaximized()"), false);
assert.equal(elB.scrollEl.scrollTop, 340, "Bob scrollTop preserved across + Tile -> Terminal");
assert.deepEqual(measuredWidthsDuringPlacement, [400], "placement measured home geometry (400), not maximized (1300)");

// 2. Opening a NEW chat (Dan) while T-1 is maximized: Bob's scrollTop = 340 must survive!
elB.scrollEl.scrollTop = 340;
assert.equal(run('maximizeTile("T-1")'), true);
run('selectBot("bot-d")');
assert.equal(run("isAnyTileMaximized()"), false);
assert.equal(elB.scrollEl.scrollTop, 340, "Bob scrollTop preserved across opening new bot Dan");

// 3. Nit 1: onPodServicesChanged refreshes header when a maximized Webview's title changes!
assert.equal(run('maximizeTile("W-1")'), true);
headerRenderCount = 0;
run('onPodServicesChanged("pod-1")');
assert.ok(headerRenderCount > 0, "onPodServicesChanged must call renderHeader when a Webview tile is maximized");
run("restoreMaximizedTile()");

// 4. Nit 2: pruneUnfocusedAutoTts runs while isMultiTileActive() is still true!
pruneCalledWhileMulti.length = 0;
assert.equal(run('maximizeTile("L-b")'), true);
assert.deepEqual(pruneCalledWhileMulti, [true], "pruneUnfocusedAutoTts called before maximizedTile hides siblings");

// 5. Arrange coherence: hidden and refused while maximized, visible again on restore!
assert.equal(run("isArrangeControlVisible()"), false, "Arrange must be hidden while maximized");
assert.equal(run("renderArrangeControl()"), "", "Arrange renders nothing while maximized");
const rootBeforeArrange = sb.state.tileRoot;
assert.equal(run('applyArrangeAlgo("columns")'), false, "Arrange must not act on a maximized view");
assert.equal(sb.state.tileRoot, rootBeforeArrange, "home tree unchanged");
run("restoreMaximizedTile()");
assert.equal(run("isArrangeControlVisible()"), true, "Arrange returns on restore with 2+ tiles");

console.log("ok");
`
	cmd := exec.Command(nodeBin, "-e", script)
	cmd.Env = append(os.Environ(), "SEC_CODE="+code)
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("Defect 5 VM test failed: %v\n%s", err, out)
	}
	if !strings.Contains(string(out), "ok") {
		t.Fatalf("unexpected output: %s", out)
	}
}

// Reconciling maximize/restore with openBottomPin + detachedScrollSnap:
// If a chat tile still has openBottomPin armed, the user scrolls up (e.g.
// scrollbar drag right before maximizing another tile, before the async scroll
// event fires), and the tile is detached and re-attached, renderMainTiles must
// disarm openBottomPin via hasOpenBottomPinDrifted and restore the user's
// scrollTop instead of snapping back to the bottom.
func TestTileMaximizeDetachedScrollReconcilesWithOpenBottomPinVM(t *testing.T) {
	runTileOpenScrollVM(t, `
  botLayoutHeights.set("bot-long", { height: 12000, streaming: false, turns: [20, 6000] });
  botLayoutHeights.set("bot-reopen", { height: 10000, streaming: false, turns: [20, 5000] });
  for (const id of ["bot-long", "bot-reopen"]) {
    const th = sb.getThread(id);
    th.loaded = true;
    th.messages = [{ seq: 10 }, { seq: 20 }];
  }
  const leafA = { type: "leaf", id: "L-a", botId: "bot-long", podId: "p1" };
  const leafB = { type: "leaf", id: "L-b", botId: "bot-reopen", podId: "p1" };
  const splitRoot = { type: "split", id: "S1", dir: "horizontal", ratio: 0.5, a: leafA, b: leafB };
  sb.state.tileRoot = splitRoot;
  sb.state.focusedTileId = "L-a";
  sb.state.selectedBotId = "bot-long";
  run('renderMain({ scroll: "bottom" })');
  flushFrames();
  assert.equal(run('isOpenBottomPinActive(getTileElById("L-b"))'), true, "L-b openBottomPin active right after open");
  assert.equal(scrollOf("L-b").scrollTop, 10000 - 700, "L-b starts at bottom");

  // User drags L-b scroll up to 340 and immediately maximizes L-a before the
  // async browser scroll event fires (L-b leaves the DOM while staying in tileRoot).
  scrollOf("L-b").scrollTop = 340;
  sb.state.tileCollapsed = true;
  sb.state.narrowTileId = "L-a";
  run('renderMain()');
  const elB = sb.mountedTileEls.get("L-b");
  assert.ok(elB, "L-b kept in mountedTileEls while hidden");
  assert.equal(elB.isConnected, false, "L-b detached while L-a is shown alone");
  assert.equal(run('isOpenBottomPinActive(mountedTileEls.get("L-b"))'), false, "drifted openBottomPin cancelled before detach");

  // Restore home split: L-b must return to 340, not snap to bottom; L-a stays at bottom.
  sb.state.tileCollapsed = false;
  sb.state.narrowTileId = "";
  run('renderMain()');
  flushFrames();
  assert.equal(tileOf("L-b").isConnected, true, "L-b re-attached");
  assert.equal(scrollOf("L-b").scrollTop, 340, "L-b restored to 340 instead of snapping to bottom");
  assert.equal(scrollOf("L-a").scrollTop, 12000 - 700, "L-a remains at bottom");
`)
}
