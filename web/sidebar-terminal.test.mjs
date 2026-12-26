// node --test web/sidebar-terminal.test.mjs — a click on a Pod row's >_ goes to the Pod's terminal tile by the rule
// of a click on a chat: here, else in the workspace that has it, else a new tile here
import assert from "node:assert/strict";
import { readFileSync } from "node:fs";
import { dirname, join } from "node:path";
import { test } from "node:test";
import { fileURLToPath } from "node:url";
import vm from "node:vm";
import * as tiles from "./tiles.js";
import * as tileWorkspaces from "./tile-workspaces.js";

const appJS = readFileSync(join(dirname(fileURLToPath(import.meta.url)), "app.js"), "utf8");
function slice(from, to) {
  const i = appJS.indexOf(from);
  assert.ok(i >= 0, `missing start anchor: ${from}`);
  const j = appJS.indexOf(to, i);
  assert.ok(j > i, `missing end anchor: ${to}`);
  return appJS.slice(i, j);
}
const code = [
  slice("const ESC_MAP =", "function num("),
  slice("const CHAT_TILE_LAYOUT_KEY = ", "const CHAT_TILE_RESIZER_PX"),
  `const WS_TILE_LAYOUT_KEY = "ratchet.wsTileLayout"; const SIDEBAR_MIGRATED_KEY = "ratchet.sidebarMigrated"; var sidebarMigrationFlagPending = false;`,
  slice("// The workspaces this tab knows", "// ---------------------------------------------------------------------------\n// 1c."),
  slice("// 1d. Tile workspaces", "// ---------------------------------------------------------------------------\n// 2. Markdown"),
  slice("function getVisibleTileLeaves()", "// The focused tile id always names a chat leaf"),
  slice("function toolTilePodId(leaf)", "// Responsive layout mode sync."),
  slice("function openTerminalTileForPod(", "// Adds a Files tile for podId"),
  slice("// The Pod's terminal tiles, in the order", "// ---- Files tiles ----"),
  slice("function syncTileFocusClasses()", "// The Files view a narrow window shows now"),
  slice("function focusTile(", "function closeTile("),
  slice("function selectBot(botId)", "async function stopBot("),
  slice("function getTerminalTileCtrl(tileId)", "// The controllers of every terminal tile"),
  slice("// The terminal tile the >_ button went to", "function renderTerminalActive("),
].join("\n");

const chat = (id, botId) => ({ type: "leaf", id, botId, podId: "" });
const term = (id, podId) => ({ type: "leaf", id, kind: "terminal", podId });
const split = (id, a, b) => ({ type: "split", id, dir: "horizontal", ratio: 0.5, a, b });

// A tab over the browser's storage `store`, showing the workspace it (or the last tab) showed.
function open(store, sess = new Map()) {
  const noop = () => {};
  const pods = ["p1", "p2", "p3"].map((id) => ({ id, slug: id, bots: [] }));
  pods[0].bots = [{ id: "bot-a" }, { id: "bot-b" }, { id: "bot-c" }];
  const sb = {
    ...tiles,
    ...tileWorkspaces,
    console,
    calls: [],
    state: { tileRoot: null, focusedTileId: "", focusedToolTileId: "", narrowTileId: "", selectedBotId: "", mountedBotId: null, pods, tileMode: "wide", tileCollapsed: false, unreadCountByBot: new Map(), botToolDots: new Map(), terminalsByTile: new Map(), logs: [] },
    voice: { state: "idle", target: null },
    document: { activeElement: null, querySelector: () => null, hidden: false },
    window: { innerWidth: 1400 },
    queueMicrotask: noop,
    requestAnimationFrame: (fn) => fn(),
    storageGet: (k) => store.get(k) ?? null,
    storageSet: (k, v) => store.set(k, String(v)),
    storageRemove: (k) => store.delete(k),
    sessionStorageGet: (k) => sess.get(k) ?? null,
    sessionStorageSet: (k, v) => sess.set(k, String(v)),
    findBot: (id) => pods[0].bots.find((b) => b.id === id) || null,
    findPodForBot: () => pods[0],
    isPodLocked: () => false,
    botLabel: (b) => b.id,
    isTaskBot: () => false,
    isMobileDrawerViewport: () => false,
    sidebarCollapsed: () => false,
    currentToolTilePlacement: (_root, anchor) => ({ anchorId: anchor ? anchor.id : "", zone: "right" }),
    applyTileLayoutMode: () => ({ mode: "wide", collapsed: false }),
    reconcileTileTreeWithPods: () => vm.runInContext("persistTileLayout()", sb),
    pushMobileBackLayer: (k) => sb.calls.push("back+" + k),
    popMobileBackLayer: noop,
    $$: () => [],
  };
  for (const n of ["captureComposerDraft", "closePaneMenu", "closeContextMenu", "finishVoice", "syncBotHash", "clearBotHash", "pruneUnfocusedAutoTts", "renderSidebar", "renderMain", "renderHeader", "ensureVisibleTileThreadsLoaded", "markShownChatsRead", "syncTwaPttArm", "sendPresence", "toast", "persistSelectedBot", "syncFocusedSelectionFromTileTree", "ensureSpeechHistoryLoaded", "markBotRead", "getTileElById", "scheduleAdoptStoredTileLayout", "setSidebarCollapsed", "openUnlockPodModal"]) sb[n] = noop;
  sb.getThread = () => ({ loaded: true });
  sb.loadThread = noop;
  vm.createContext(sb);
  vm.runInContext(code, sb);
  sb.run = (src) => vm.runInContext(src, sb);
  sb.active = () => sb.run("activeTileWorkspaceId");
  sb.click = (podId, opts = {}) => sb.run(`focusOrOpenTerminalTileForPod(${JSON.stringify(podId)}, ${JSON.stringify(opts)})`);
  // The terminal tiles of each workspace, as "tile@pod".
  sb.terms = () => Object.fromEntries(sb.run("currentTileWorkspaces()").workspaces.map((w) => [w.id, tiles.collectToolTileLeaves(w.tileRoot, "terminal").map((l) => `${l.id}@${l.podId}`).join(" ")]));
  return sb;
}

// ws1 (shown): bot-a, a terminal of p3. w2: bot-b, terminals t2a (p2), t1a and t1b (p1). w3: bot-b, bot-c, t1c (p1).
function browser({ active = "ws1", tree = null } = {}) {
  const store = new Map([["ratchet.sidebarMigrated", "1"]]);
  const ws = (id, tileRoot, focusedTileId) => ({ id, name: id, tileRoot, focusedTileId });
  const doc = {
    v: 1,
    closed: [],
    workspaces: [
      ws("ws1", tree || split("s1", chat("a", "bot-a"), term("t3", "p3")), "a"),
      ws("w2", split("s2", split("s3", chat("b", "bot-b"), term("t2a", "p2")), split("s4", term("t1a", "p1"), term("t1b", "p1"))), "b"),
      ws("w3", split("s5", split("s6", chat("b2", "bot-b"), chat("c", "bot-c")), term("t1c", "p1")), "c"),
    ],
  };
  store.set("ratchet.tileWorkspaces.v1", JSON.stringify(doc));
  const sess = new Map();
  const t = open(store, sess);
  if (active !== "ws1") t.run(`switchTileWorkspace(${JSON.stringify(active)})`);
  assert.equal(t.active(), active);
  return Object.assign(t, { store, sess });
}

test("a terminal tile here is focused, though other workspaces have one too", () => {
  const t = browser({ active: "w3" });
  const before = t.terms();
  t.click("p1");
  assert.equal(t.active(), "w3");
  assert.equal(t.state.focusedToolTileId, "t1c");
  assert.deepEqual(t.terms(), before);
  // Of several here: the one with the focus, else the first.
  const u = browser({ active: "w2" });
  u.click("p1");
  assert.equal(u.state.focusedToolTileId, "t1a");
  u.run('focusToolTile("t1b")');
  u.click("p1");
  assert.equal(u.state.focusedToolTileId, "t1b");
});

test("one open only in another workspace is shown and focused there: no second tile, none moved", () => {
  const t = browser();
  const before = t.terms();
  t.click("p2");
  assert.equal(t.active(), "w2");
  assert.equal(t.state.focusedToolTileId, "t2a");
  assert.deepEqual(t.terms(), before);
  // And back.
  t.click("p3");
  assert.equal(t.active(), "ws1");
  assert.equal(t.state.focusedToolTileId, "t3");
  assert.deepEqual(t.terms(), before);
});

test("open in several other workspaces: the first in tab order wins, as for a chat, and its first tile", () => {
  const byChat = browser();
  byChat.run('selectBot("bot-b")');
  const t = browser();
  t.click("p1");
  assert.equal(t.active(), byChat.active());
  assert.equal(t.active(), "w2");
  assert.equal(t.state.focusedToolTileId, "t1a");
});

test("open nowhere: a new tile in the workspace shown; Shift+click always adds one here", () => {
  const t = browser({ tree: chat("a", "bot-a") });
  t.click("p3");
  assert.equal(t.active(), "ws1");
  assert.match(t.terms().ws1, /^\S+@p3$/);
  assert.equal(t.state.focusedToolTileId + "@p3", t.terms().ws1);
  const u = browser();
  const before = u.terms();
  u.click("p1", { newTile: true });
  assert.equal(u.active(), "ws1");
  assert.match(u.terms().ws1, /^t3@p3 \S+@p1$|^\S+@p1 t3@p3$/);
  assert.equal(u.terms().w2, before.w2);
});

test("from a maximized tile (the gold tab), as for a chat", () => {
  // A terminal of the workspace under it: the maximize ends.
  const here = browser();
  assert.equal(here.run('maximizeTile("a")'), true);
  here.click("p3");
  assert.equal(here.run("isAnyTileMaximized()"), false);
  assert.equal(here.active(), "ws1");
  assert.equal(here.state.focusedToolTileId, "t3");
  // So it does when the maximized tile is that terminal.
  assert.equal(here.run('maximizeTile("t3")'), true);
  here.click("p3");
  assert.equal(here.run("isAnyTileMaximized()"), false);
  assert.equal(here.state.focusedToolTileId, "t3");
  // In another workspace: the maximize ends and that workspace shows, exactly as for a chat.
  const t = browser();
  const c = browser();
  for (const x of [t, c]) assert.equal(x.run('maximizeTile("a")'), true);
  t.renders = c.renders = 0;
  for (const x of [t, c]) x.renderMain = () => x.renders++;
  t.click("p2");
  c.run('selectBot("bot-b")');
  for (const x of [t, c]) {
    assert.equal(x.run("maximizedTile"), null);
    assert.equal(x.active(), "w2");
  }
  assert.equal(t.renders, 1, "the workspace left is not drawn again first");
  assert.equal(t.state.focusedToolTileId, "t2a");
  // Nowhere: the maximize ends and the new tile goes to the workspace under it.
  const n = browser({ tree: split("s1", chat("a", "bot-a"), chat("c0", "bot-c")) });
  assert.equal(n.run('maximizeTile("a")'), true);
  n.click("p3");
  assert.equal(n.run("isAnyTileMaximized()"), false);
  assert.match(n.terms().ws1, /@p3$/);
});

test("after a reload the stored workspaces are searched", () => {
  const t = browser();
  const u = open(t.store, t.sess);
  assert.equal(u.active(), "ws1");
  u.click("p2");
  assert.equal(u.active(), "w2");
  assert.equal(u.state.focusedToolTileId, "t2a");
});

test("on a narrow window the terminal tile of the other workspace is the one shown", () => {
  const t = browser();
  t.state.tileMode = "narrow";
  t.state.tileCollapsed = true;
  t.showNarrowChat = () => { t.state.narrowTileId = ""; };
  t.click("p2");
  assert.equal(t.active(), "w2");
  assert.equal(t.state.narrowTileId, "t2a");
});

test("the tile gone to keeps the keyboard while the other terminals there connect", () => {
  const t = browser();
  const ready = (tileId) => {
    const ctrl = { tileId, term: { focus: () => { typed = tileId; t.run(`focusToolTile("${tileId}")`); } } };
    t.run("takeTerminalKeyboard")(ctrl);
  };
  let typed = "";
  t.click("p1");
  ready("t1a");
  ready("t2a");
  ready("t1b");
  assert.equal(typed, "t1a");
  assert.equal(t.state.focusedToolTileId, "t1a");
  // Once another tile has the focus, a terminal that is ready takes the keyboard as ever.
  t.run('focusToolTile("t2a")');
  ready("t1b");
  assert.equal(typed, "t1b");
});
