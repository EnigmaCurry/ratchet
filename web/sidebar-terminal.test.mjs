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
  slice("function closeModal(opts = {})", "\n}\n") + "\n}",
  slice("// The keyboard goes to the tile the user last asked for", "function renderTerminalHost("),
  slice("function handleTerminalTextMessage(", "function connectPodTerminal("),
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
    $: () => ({ childElementCount: 1, innerHTML: "" }),
    $$: () => [],
  };
  for (const n of ["flushBotAutosaveOnTeardown", "stopPodTopPolling", "stopPairCountdown", "stopSSHPairCountdown", "captureComposerDraft", "closePaneMenu", "closeContextMenu", "finishVoice", "syncBotHash", "clearBotHash", "pruneUnfocusedAutoTts", "renderSidebar", "renderMain", "renderHeader", "ensureVisibleTileThreadsLoaded", "markShownChatsRead", "syncTwaPttArm", "sendPresence", "toast", "persistSelectedBot", "syncFocusedSelectionFromTileTree", "ensureSpeechHistoryLoaded", "markBotRead", "getTileElById", "scheduleAdoptStoredTileLayout", "setSidebarCollapsed", "openUnlockPodModal"]) sb[n] = noop;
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

// The keyboard. A terminal of each terminal tile shown, not ready until it says so (ready); what the user types
// goes to the one that was focused last, while its tile is shown.
function withKeyboard(t) {
  const host = (view) => ({ isConnected: true, dataset: { termTile: view }, querySelector: () => ({ innerHTML: "" }) });
  const terms = t.state.terminalsByTile;
  let holder = "";
  t.document = {
    get activeElement() {
      return holder ? { closest: (sel) => (sel === ".term-tile-host" ? host(holder) : null), blur: () => (holder = "") } : null;
    },
    querySelector: () => null,
  };
  const mount = () => {
    const shown = tiles.collectToolTileLeaves(t.state.tileRoot, "terminal");
    for (const view of [...terms.keys()]) if (!shown.some((l) => l.id === view)) {
      terms.delete(view);
      if (holder === view) holder = "";
    }
    for (const l of shown) if (!terms.has(l.id)) terms.set(l.id, { tileId: l.id, podId: l.podId, term: null, ready: false });
  };
  // The page's own drawing gives the focus back to the element that had it, and so to its tile.
  t.renderMain = () => {
    mount();
    if (holder) t.run(`focusToolTile(${JSON.stringify(holder)})`);
  };
  mount();
  Object.assign(t, {
    refreshTerminalTileHead: () => {},
    terminalToolbarHTML: () => "",
    updateTerminalToolbar: () => {},
    fitTerminalCtrl: () => {},
    startTerminalCountdown: () => {},
    terminalSlot: () => ({ innerHTML: "" }),
    observeTerminalResize: () => {},
  });
  const podOf = (ctrl) => t.state.pods.find((p) => p.id === ctrl.podId);
  // The tiles' terminals get ready, those of `last` (Pods) after the others.
  t.ready = (last = [], only = [P, Q, R]) => {
    const all = [...terms.values()].filter((c) => !c.ready && only.includes(c.podId)).sort((a, b) => last.indexOf(a.podId) - last.indexOf(b.podId));
    for (const c of all) {
      c.ready = true;
      // As in the page: a tile's terminal that is focused makes it the focused tile.
      c.term = { focus: () => { holder = c.tileId; t.run(`focusToolTile(${JSON.stringify(c.tileId)})`); } };
      t.run("handleTerminalTextMessage")(podOf(c), c, '{"type":"ready"}');
    }
  };
  // A terminal drawn again (its tile was).
  t.redraw = (view) => t.run("renderTerminalActive")(host(view), podOf(terms.get(view)), terms.get(view));
  t.typed = () => (holder ? terms.get(holder).podId : "nobody");
  return t;
}
const P = "p1", Q = "p2", R = "p3";
const wsOf = (list, active) => {
  const store = new Map([["ratchet.sidebarMigrated", "1"], ["ratchet.tileWorkspaces.v1", JSON.stringify({ v: 1, closed: [], workspaces: list.map(([id, tileRoot, focusedTileId = ""]) => ({ id, name: id, tileRoot, focusedTileId })) })]]);
  const t = open(store);
  if (t.active() !== active) t.run(`switchTileWorkspace("${active}")`);
  assert.equal(t.active(), active);
  return withKeyboard(Object.assign(t, { store }));
};
const w0 = ["w0", chat("z", "bot-c"), "z"];
const w1 = ["w1", split("s1", chat("a", "bot-a"), term("t3", R)), "a"];
const w5 = ["w5", split("s5", term("q5", Q), term("r5", R))];

const sequences = {
  "a jump, then Shift+click of another Pod": [[w0, w1], "w0", (t) => { t.click(R); t.ready(); t.click(P, { newTile: true }); }, P],
  "a jump, then a Pod with no tile anywhere": [[w0, w1], "w0", (t) => { t.click(R); t.ready(); t.click(Q); }, Q],
  "a terminal here, then Shift+click of another Pod": [[w1], "w1", (t) => { t.click(R); t.ready(); t.click(P, { newTile: true }); }, P],
  "a jump, then another terminal there": [[w0, ["w1", split("s1", split("s9", chat("a", "bot-a"), term("pp", P)), term("t3", R)), "a"]], "w0", (t) => { t.click(R); t.ready(); t.click(P); }, P],
  "a jump, then a jump on": [[w0, w1, w5], "w0", (t) => { t.click(R); t.ready(); t.click(Q); }, Q],
  "a jump to a slow terminal beside a quick one": [[w0, w5], "w0", (t) => { t.click(Q); }, Q],
  "a jump, a slow new tile": [[w0, w1], "w0", (t) => { t.click(R); t.click(P, { newTile: true }); }, P],
};
for (const [what, [list, active, steps, want]] of Object.entries(sequences)) {
  test(`the keyboard goes to the tile asked for last: ${what}`, () => {
    for (const last of [[want], [P, Q, R].filter((p) => p !== want)]) {
      const t = wsOf(list, active);
      steps(t);
      assert.ok(["nobody", want].includes(t.typed()), `before it is ready, what is typed goes to ${t.typed()}`);
      t.ready(last);
      assert.equal(t.typed(), want, `${last} last`);
      assert.equal(t.terms()[t.active()].split(" ").find((x) => x.startsWith(t.state.focusedToolTileId + "@")).split("@")[1], want);
    }
  });
}

test("a terminal that only connects or is drawn again takes no keyboard", () => {
  // After a switch by the tab, a chat has the focus, or nothing has.
  for (const list of [[w0, w1], [w0, w5]]) {
    const t = wsOf(list, "w0");
    t.run(`switchTileWorkspace("${list[1][0]}")`);
    t.ready();
    assert.equal(t.typed(), "nobody");
  }
  const t = wsOf([w0, w5], "w0");
  t.click(Q);
  t.ready();
  t.redraw("r5");
  assert.equal(t.typed(), Q);
  t.redraw("q5");
  assert.equal(t.typed(), Q);
  // The user goes to the other one, and that is the one that keeps it.
  t.run('focusToolTile("r5")');
  t.redraw("q5");
  assert.equal(t.state.focusedToolTileId, "r5");
  t.redraw("r5");
  assert.equal(t.typed(), R);
});

test("the only tile of a workspace has the keyboard, unless a dialog is open", () => {
  const t = wsOf([w0, ["w1", term("t3", R)]], "w0");
  t.run('switchTileWorkspace("w1")');
  t.isModalOpen = () => true;
  t.ready();
  assert.equal(t.typed(), "nobody");
  t.isModalOpen = () => false;
  t.redraw("t3");
  assert.equal(t.typed(), R);
});

test("a terminal that gets ready behind a dialog has the keyboard when the dialog closes, if it is still the one asked for", () => {
  const behind = (between = () => {}) => {
    const t = wsOf([w0, w5], "w0");
    t.modal = false;
    t.isModalOpen = () => t.modal;
    t.click(Q);
    t.modal = true;
    t.ready();
    assert.equal(t.typed(), "nobody");
    between(t);
    t.modal = false;
    t.run("closeModal()");
    return t;
  };
  assert.equal(behind().typed(), Q);
  // The user went to the other terminal, or to a chat, or the tile is gone.
  assert.equal(behind((t) => { t.state.focusedToolTileId = "r5"; }).typed(), "nobody");
  assert.equal(behind((t) => t.state.terminalsByTile.delete("q5")).typed(), "nobody");
  // Once only: the next dialog leaves the keyboard where it is.
  const t = behind();
  t.run('focusToolTile("r5")');
  t.document.activeElement.blur();
  t.state.focusedToolTileId = "q5";
  t.run("closeModal()");
  assert.equal(t.typed(), "nobody");
});

test("a tile another tab has just closed is not gone to: a new one here", () => {
  for (const [name, now] of [
    ["its workspace too", [w1]],
    ["the tile only", [w1, ["w2", term("tq", Q)]]],
  ]) {
    const t = wsOf([w1, ["w2", split("s2", term("tq", Q), term("p2", P))]], "w1");
    const doc = JSON.parse(t.store.get("ratchet.tileWorkspaces.v1"));
    doc.workspaces = now.map(([id, tileRoot, focusedTileId = ""]) => ({ id, name: id, tileRoot, focusedTileId }));
    t.store.set("ratchet.tileWorkspaces.v1", JSON.stringify(doc));
    t.click(P);
    t.ready();
    assert.equal(t.active(), "w1", name);
    assert.match(t.terms().w1, /@p1\b/, name);
    assert.equal(t.typed(), P, name);
  }
});

test("a terminal here that is not ready yet: what is typed goes to no other meanwhile", () => {
  const t = wsOf([w5], "w5");
  t.click(R);
  t.ready([], [R]);
  assert.equal(t.typed(), R);
  t.click(Q);
  assert.equal(t.typed(), "nobody");
  t.ready();
  assert.equal(t.typed(), Q);
});

test("Shift+click adds a tile though the Pod has one here", () => {
  const t = wsOf([w1], "w1");
  t.click(R, { newTile: true });
  assert.equal(t.terms().w1.match(/@p3/g).length, 2);
  assert.notEqual(t.state.focusedToolTileId, "t3");
});
