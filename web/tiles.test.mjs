// node --test web/tiles.test.mjs — the tile grid model (web/tiles.js).
import { test } from "node:test";
import assert from "node:assert/strict";
import * as T from "./tiles.js";

const leaf = (id, botId, extra = {}) => ({ type: "leaf", id, botId, ...extra });
const split = (id, dir, ratio, a, b) => ({ type: "split", id, dir, ratio, a, b });

// Ported from internal/ui TestIsomorphicTileDropSuppression (the pure part).
test("isomorphic chat drops are no-ops", () => {
  const chat3TopSpan = split("cs1", "vertical", 0.45, leaf("ca", "bot-a"), split("cs2", "horizontal", 0.5, leaf("cb", "bot-b"), leaf("cc", "bot-c")));
  assert.equal(T.isChatTileDropNoOp(chat3TopSpan, "bot-a", "cb", "top"), false);
  assert.equal(T.isChatTileDropNoOp(chat3TopSpan, "bot-b", "cc", "left"), true);

  const chat3LeftCol = split("cs1", "horizontal", 0.5, split("cs2", "vertical", 0.6, leaf("ca", "bot-a"), leaf("cb", "bot-b")), leaf("cc", "bot-c"));
  assert.equal(T.isChatTileDropNoOp(chat3LeftCol, "bot-a", "cb", "top"), true);

  const two = split("cs-h", "horizontal", 0.7, leaf("ca", "bot-a", { podId: "pod-1" }), leaf("cb", "bot-b", { podId: "pod-1" }));
  assert.equal(T.isChatTileDropNoOp(two, "bot-a", "cb", "left"), true);
  assert.equal(T.isChatTileDropNoOp(two, "bot-a", "cb", "right"), false);
  assert.equal(T.isChatTileDropNoOp(two, "bot-a", "cb", "center"), false);
  // A dry run never advances the id counter.
  const before = T.nextTileNodeId("probe");
  T.isChatTileDropNoOp(two, "bot-a", "cb", "right");
  const after = T.nextTileNodeId("probe");
  assert.equal(Number(after.split("-")[1]), Number(before.split("-")[1]) + 1);
});

test("an edge drop moves an open chat and keeps its leaf id", () => {
  const two = split("s", "horizontal", 0.5, leaf("ca", "bot-a"), leaf("cb", "bot-b"));
  const res = T.applyTileDrop(two, "ca", "cb", "bottom", "bot-a");
  assert.equal(res.changed, true);
  assert.equal(res.focusedTileId, "ca");
  assert.equal(T.collectTileLeaves(res.root).length, 2);
  assert.equal(res.root.dir, "vertical");
  assert.equal(res.root.b.id, "ca");
});

const term = (id, podId, extra = {}) => ({ type: "leaf", id, kind: "terminal", podId, ...extra });
const prev = (id, podId) => ({ type: "leaf", id, kind: "preview", podId });

test("old stored layouts (no kind) load as chat leaves, unchanged", () => {
  const stored = {
    type: "split", id: "s1", dir: "horizontal", ratio: 0.6,
    a: { type: "leaf", id: "ca", botId: "bot-a", podId: "pod-1" },
    b: { type: "split", id: "s2", dir: "vertical", ratio: 0.3,
      a: { type: "leaf", id: "cb", botId: "bot-b" },
      b: { type: "leaf", id: "cl", botId: "", podId: "pod-locked" } },
  };
  const root = T.sanitizeTileTreeFromJSON(JSON.parse(JSON.stringify(stored)));
  assert.deepEqual(root, stored);
  assert.equal(JSON.stringify(root), JSON.stringify(stored));
  for (const l of T.collectTileLeaves(root)) {
    assert.equal(T.tileLeafKind(l), "chat");
    assert.equal("kind" in l, false);
  }
});

test("sanitize keeps tool leaves and their rules", () => {
  const raw = {
    type: "split", id: "s1", dir: "horizontal", ratio: 0.5,
    a: { type: "leaf", id: "ca", botId: "bot-a" },
    b: { type: "split", id: "s2", dir: "vertical", ratio: 0.5,
      a: { type: "split", id: "s3", dir: "vertical", ratio: 0.5,
        a: term("t1", "pod-1", { follow: true }),
        b: term("t2", "pod-1", { follow: "yes" }) },
      b: { type: "split", id: "s4", dir: "horizontal", ratio: 0.5,
        a: { type: "split", id: "s5", dir: "horizontal", ratio: 0.5, a: prev("p1", "pod-1"), b: prev("p2", "pod-1") },
        b: { type: "split", id: "s6", dir: "horizontal", ratio: 0.5,
          a: { type: "leaf", id: "x", kind: "bogus", podId: "pod-1" },
          b: { type: "leaf", id: "y", kind: "files" } } } },
  };
  const root = T.sanitizeTileTreeFromJSON(raw);
  const leaves = T.collectTileLeaves(root);
  assert.deepEqual(leaves.map((l) => [l.id, T.tileLeafKind(l)]), [["ca", "chat"], ["t1", "terminal"], ["t2", "terminal"], ["p1", "preview"]]);
  assert.deepEqual(leaves[1], { type: "leaf", id: "t1", kind: "terminal", podId: "pod-1" });
  assert.equal("follow" in leaves[1], false);
  assert.equal("follow" in leaves[2], false);
  // A terminal leaf with the id of a chat leaf gets a fresh id.
  const dup = T.sanitizeTileTreeFromJSON({ type: "split", id: "s", dir: "horizontal", ratio: 0.5, a: { type: "leaf", id: "z", botId: "b" }, b: term("z", "pod-1") });
  assert.notEqual(dup.b.id, "z");
});

test("terminal view ids are valid tmux view ids", () => {
  const ok = /^[A-Za-z0-9_-]{1,40}$/;
  for (const id of ["leaf-3-abc12", "terminal-12-x9y8z", "", "a b/c;d", "x".repeat(80), "sidebar"]) {
    const v = T.terminalViewIdForTile(id);
    assert.match(v, ok, id);
  }
  assert.equal(T.terminalViewIdForTile("terminal-12-x9y8z"), "terminal-12-x9y8z");
  // The terminal migrated from the old sidebar keeps the sidebar's view.
  assert.equal(T.terminalViewIdForTile(T.SIDEBAR_TERMINAL_TILE_ID), "sidebar");
});

test("tool drops: new tiles split, open ones move or swap, never replace", () => {
  const root = split("s", "horizontal", 0.5, leaf("ca", "bot-a"), leaf("cb", "bot-b"));
  // New terminal on the right of ca.
  let r = T.applyToolTileDrop(root, "ca", "ca", "right", { kind: "terminal", podId: "pod-1" });
  assert.equal(r.changed, true);
  assert.equal(r.focusedTileId, "ca"); // the chat keeps focus
  const t1 = T.findTileLeafById(r.root, r.toolTileId);
  assert.equal(t1.kind, "terminal");
  assert.equal(t1.podId, "pod-1");
  // A second terminal for the same Pod is allowed.
  r = T.applyToolTileDrop(r.root, "ca", "cb", "bottom", { kind: "terminal", podId: "pod-1" });
  assert.equal(r.changed, true);
  assert.equal(T.collectToolTileLeaves(r.root, "terminal").length, 2);
  const t2 = r.toolTileId;
  // New tool on a center: refused.
  assert.equal(T.isToolTileDropNoOp(r.root, { kind: "terminal", podId: "pod-1" }, "ca", "center"), true);
  // An open tool on another tile's center swaps places, ids kept.
  const sw = T.applyToolTileDrop(r.root, "ca", "ca", "center", { tileId: t2 });
  assert.equal(sw.changed, true);
  const order = T.collectTileLeaves(sw.root).map((l) => l.id);
  assert.deepEqual(order, T.collectTileLeaves(r.root).map((l) => (l.id === "ca" ? t2 : l.id === t2 ? "ca" : l.id)));
  // Dropping a tool on itself, or isomorphically, is a no-op.
  assert.equal(T.isToolTileDropNoOp(r.root, { tileId: t2 }, t2, "left"), true);
  const pair = split("s", "horizontal", 0.7, leaf("ca", "bot-a"), term("tt", "pod-1"));
  assert.equal(T.isToolTileDropNoOp(pair, { tileId: "tt" }, "ca", "right"), true);
  assert.equal(T.isToolTileDropNoOp(pair, { tileId: "tt" }, "ca", "left"), false);
  const moved = T.applyToolTileDrop(pair, "ca", "ca", "bottom", { tileId: "tt" });
  assert.equal(moved.root.dir, "vertical");
  assert.equal(moved.root.b.id, "tt");
  // No tree yet: the tool becomes the root.
  const fresh = T.applyToolTileDrop(null, "", "", "center", { kind: "terminal", podId: "pod-1" });
  assert.equal(fresh.root.kind, "terminal");
});

test("at most one preview per Pod: a second drop moves the first", () => {
  const root = split("s", "horizontal", 0.5, leaf("ca", "bot-a"), prev("pv", "pod-1"));
  const r = T.applyToolTileDrop(root, "ca", "ca", "left", { kind: "preview", podId: "pod-1" });
  assert.equal(r.changed, true);
  assert.equal(r.toolTileId, "pv");
  assert.equal(T.collectToolTileLeaves(r.root, "preview").length, 1);
  assert.equal(r.root.a.id, "pv");
  const other = T.applyToolTileDrop(root, "ca", "ca", "left", { kind: "preview", podId: "pod-2" });
  assert.equal(T.collectToolTileLeaves(other.root, "preview").length, 2);
});

test("chat drops against tool tiles", () => {
  const root = split("s", "horizontal", 0.5, leaf("ca", "bot-a"), split("s2", "vertical", 0.5, leaf("cb", "bot-b"), term("tt", "pod-1")));
  // A chat that is not open cannot replace a tool tile.
  assert.equal(T.isChatTileDropNoOp(root, "bot-c", "tt", "center"), true);
  // An open chat swaps places with it.
  const r = T.applyTileDrop(root, "ca", "tt", "center", "bot-a");
  assert.equal(r.changed, true);
  assert.equal(r.focusedTileId, "ca");
  assert.equal(r.root.a.id, "tt");
  assert.equal(r.root.b.b.id, "ca");
  // Edges split as usual.
  const e = T.applyTileDrop(root, "ca", "tt", "right", "bot-c");
  assert.equal(e.changed, true);
  assert.equal(T.findTileLeafByBotId(e.root, "bot-c").id, e.focusedTileId);
  assert.ok(T.findTileLeafById(e.root, "tt"));
});

test("one chat tile per bot, and select adds a new chat tile without replacing open ones", () => {
  const root = split("s", "horizontal", 0.5, leaf("ca", "bot-a"), term("tt", "pod-1"));
  const again = T.selectBotInTileTree(root, "ca", "bot-a");
  assert.equal(again.focusedExisting, true);
  assert.equal(again.root, root);
  // Selecting an unopened bot opens a new chat leaf beside the focused/first chat leaf, keeping ca and tt.
  const r = T.selectBotInTileTree(root, "tt", "bot-b", "pod-1");
  assert.notEqual(r.focusedTileId, "ca");
  assert.equal(T.findTileLeafById(r.root, "ca").botId, "bot-a");
  assert.equal(T.findTileLeafById(r.root, r.focusedTileId).botId, "bot-b");
  assert.equal(T.findTileLeafById(r.root, "tt").kind, "terminal");
  assert.equal(T.collectChatTileLeaves(r.root).length, 2);
  // Only tool tiles open: the chat goes beside them.
  const onlyTool = term("tt", "pod-1");
  const s = T.selectBotInTileTree(onlyTool, "", "bot-b", "pod-1");
  assert.equal(T.collectChatTileLeaves(s.root).length, 1);
  assert.equal(T.findTileLeafById(s.root, s.focusedTileId).botId, "bot-b");
  assert.ok(T.findTileLeafById(s.root, "tt"));
  // Empty workspace: becomes the sole chat leaf.
  const empty = T.selectBotInTileTree(null, "", "bot-c", "pod-1");
  assert.equal(empty.root.botId, "bot-c");
  assert.equal(empty.focusedTileId, empty.root.id);
});

test("closing: every tile (including the last chat) can close down to null", () => {
  const root = split("s", "horizontal", 0.5, leaf("ca", "bot-a"), split("s2", "vertical", 0.5, term("t1", "pod-1"), term("t2", "pod-1")));
  const lastChat = T.closeTileInTree(root, "ca", "ca");
  assert.equal(lastChat.closedLeaf.id, "ca");
  assert.equal(lastChat.focusedTileId, "");
  assert.deepEqual(T.collectTileLeaves(lastChat.root).map((l) => l.id), ["t1", "t2"]);
  const c = T.closeTileInTree(root, "ca", "t1");
  assert.equal(c.closedLeaf.id, "t1");
  assert.equal(c.focusedTileId, "ca");
  assert.deepEqual(T.collectTileLeaves(c.root).map((l) => l.id), ["ca", "t2"]);
  // Two chats and a tool: closing the focused chat moves focus to the other chat.
  const three = split("s", "horizontal", 0.5, leaf("ca", "bot-a"), split("s2", "vertical", 0.5, term("t1", "pod-1"), leaf("cb", "bot-b")));
  const c2 = T.closeTileInTree(three, "ca", "ca");
  assert.equal(c2.focusedTileId, "cb");
  // Lone chat or lone tool tile closes to an empty tree (null).
  assert.equal(T.closeTileInTree(leaf("ca", "bot-a"), "ca", "ca").root, null);
  assert.equal(T.closeTileInTree(leaf("ca", "bot-a"), "ca", "ca").focusedTileId, "");
  assert.equal(T.closeTileInTree(term("t", "pod-1"), "", "t").root, null);
});

test("reconcile: deleted Pod removes, locked Pod keeps, one preview per Pod", () => {
  const pods = new Set(["pod-1", "pod-locked"]);
  const ctx = { podExists: (id) => pods.has(id) };
  const seen = new Set();
  assert.equal(T.reconcileToolTileLeaf(term("t1", "pod-gone"), ctx, seen), null);
  const locked = term("t2", "pod-locked");
  assert.equal(T.reconcileToolTileLeaf(locked, ctx, seen), locked);
  // Even a legacy leaf with follow:true stays bound to its own Pod and drops when its Pod is deleted.
  assert.equal(T.reconcileToolTileLeaf(term("t3", "pod-gone", { follow: true }), ctx, seen), null);
  const stripped = T.reconcileToolTileLeaf(term("t4", "pod-1", { follow: true }), ctx, seen);
  assert.equal(stripped.podId, "pod-1");
  assert.equal(stripped.follow, undefined);
  assert.ok(T.reconcileToolTileLeaf(prev("p1", "pod-1"), ctx, seen));
  assert.equal(T.reconcileToolTileLeaf(prev("p2", "pod-1"), ctx, seen), null);
  assert.equal(T.reconcileToolTileLeaf(leaf("c", "bot"), ctx, seen), null);
  // Through pruneTileTree, the sibling takes the removed tile's space.
  const root = split("s", "horizontal", 0.5, leaf("ca", "bot-a"), term("tg", "pod-gone"));
  const pruned = T.pruneTileTree(root, (l) => (T.isToolTileLeaf(l) ? T.reconcileToolTileLeaf(l, ctx, new Set()) : l));
  assert.deepEqual(pruned, leaf("ca", "bot-a"));
});

test("ensureChatTileLeaf keeps a chat in the tree", () => {
  const withChat = split("s", "horizontal", 0.5, leaf("ca", "bot-a"), term("t", "pod-1"));
  assert.equal(T.ensureChatTileLeaf(withChat, "bot-b").root, withChat);
  assert.equal(T.ensureChatTileLeaf(withChat, "bot-b").chatTileId, "ca");
  const r = T.ensureChatTileLeaf(term("t", "pod-1"), "bot-b", "pod-1");
  assert.equal(r.added, true);
  assert.equal(r.root.a.botId, "bot-b");
  assert.equal(r.root.b.id, "t");
  assert.equal(T.ensureChatTileLeaf(term("t", "pod-1"), "").chatTileId, "");
  assert.equal(T.ensureChatTileLeaf(null, "bot-b").root.botId, "bot-b");
});

test("tree shape tells tool tiles apart by id", () => {
  assert.notEqual(T.chatTileTreeShape(term("t1", "p")), T.chatTileTreeShape(term("t2", "p")));
  assert.equal(T.chatTileTreeShape(leaf("x", "bot-a")), T.chatTileTreeShape(leaf("y", "bot-a")));
});

test("stored tool ids that clean to one view id get fresh ids", () => {
  const ok = /^[A-Za-z0-9_-]{1,40}$/;
  const long = "a".repeat(39);
  const ids = ["sidebar", "g-sidebar", "x.y", "x_y", long + "1" + "z".repeat(20), long + "1" + "y".repeat(20), "t1", "t1", "bad\"id"];
  let raw = null;
  for (const id of ids) {
    const l = term(id, "pod-1");
    raw = raw ? split("s" + Math.random(), "horizontal", 0.5, raw, l) : l;
  }
  const leaves = T.collectToolTileLeaves(T.sanitizeTileTreeFromJSON(raw));
  assert.equal(leaves.length, ids.length);
  const views = leaves.map((l) => T.terminalViewIdForTile(l.id));
  assert.equal(new Set(views).size, views.length, "every tile has its own view: " + views.join(" "));
  for (const l of leaves) {
    assert.equal(T.terminalViewIdForTile(l.id), l.id, "a kept or fresh id is its own view id");
    assert.match(l.id, ok);
  }
  // Valid, unique ids are kept as they are.
  const kept = leaves.map((l) => l.id);
  for (const id of ["sidebar", "g-sidebar", "x_y", "t1"]) assert.ok(kept.includes(id), id);
  for (const id of ["x.y", "bad\"id"]) assert.ok(!kept.includes(id), id);
});

// ---- Moving the old right sidebar's tools into the grid (stage 2) ----------
const wsLeaf = (id, tool) => ({ type: "leaf", id, tool });
const wsLayout = (root) => JSON.stringify({ root, lastFocusedTool: "files" });
const shape = (n) =>
  !n ? "" : n.type === "leaf" ? (n.kind ? `${n.kind}@${n.podId}` : `chat:${n.botId}`) : `${n.dir[0]}(${shape(n.a)},${shape(n.b)})`;
const chatOne = leaf("ca", "bot-a", { podId: "pod-1" });
const near = (a, b, msg) => assert.ok(Math.abs(a - b) < 1e-9, `${msg || ""} ${a} != ${b}`);
const at1600 = { viewportWidth: 1600, leftSidebarOpen: true };

test("sidebar migration: one tool goes on the right, fixed to the Pod, with the chat's width kept", () => {
  const r = T.migrateSidebarLayout(chatOne, wsLayout(wsLeaf("w1", "files")), { podId: "pod-1", splitPx: 400, ...at1600 });
  assert.equal(r.status, "moved");
  assert.equal(shape(r.root), "h(chat:bot-a,files@pod-1)");
  near(r.root.ratio, 1 - 400 / 1306);
  assert.equal(r.root.a, chatOne, "the chat tree is kept as it is");
  assert.equal(r.root.b.follow, undefined);
  // The left sidebar closed: the shell is the whole window.
  near(T.migrateSidebarLayout(chatOne, wsLayout(wsLeaf("w1", "files")), { podId: "pod-1", splitPx: 400, viewportWidth: 1600, leftSidebarOpen: false }).root.ratio, 1 - 400 / 1594);
});

test("sidebar migration: no dragged width takes master's default widths", () => {
  const mig = (old, o = at1600) => T.migrateSidebarLayout(chatOne, wsLayout(old), { podId: "pod-1", splitPx: null, ...o }).root.ratio;
  // Files alone: clamp(236px, 16.5vw, 288px) = 264 at 1600.
  near(mig(wsLeaf("w1", "files")), 1 - 264 / 1306, "files");
  // Terminal (or Preview) alone: clamp(420px, 34vw, 620px) = 544.
  near(mig(wsLeaf("w1", "terminal")), 1 - 544 / 1306, "terminal");
  // A stack of Preview and Files: 34vw as well.
  near(mig(split("s", "vertical", 0.5, wsLeaf("w1", "preview"), wsLeaf("w2", "files"))), 1 - 544 / 1306, "stack");
  // Side by side: clamp(640px, 54vw, 1080px) = 864.
  near(mig(split("s", "horizontal", 0.5, wsLeaf("w1", "files"), wsLeaf("w2", "terminal"))), 1 - 864 / 1306, "side by side");
  // Never more than shell - 420: side by side at 1400 (shell 1112) is 692, not 54vw = 756.
  near(mig(split("s", "horizontal", 0.5, wsLeaf("w1", "files"), wsLeaf("w2", "terminal")), { viewportWidth: 1400, leftSidebarOpen: true }), 1 - 692 / 1106, "max");
  // At 1920: 16.5vw is past the 288 px cap.
  near(mig(wsLeaf("w1", "files"), { viewportWidth: 1920, leftSidebarOpen: true }), 1 - 288 / 1626, "1920");
});

test("sidebar migration: the window it runs in cannot squeeze the chat", () => {
  const mig = (old, splitPx, o) => T.migrateSidebarLayout(chatOne, wsLayout(old), { podId: "pod-1", splitPx, ...o }).root.ratio;
  // A 700 px Files sidebar, first seen in a 1000 px window (shell 712, where
  // master showed one pane at a time): worked out for 1600, as master showed it there.
  near(mig(wsLeaf("w1", "files"), 700, { viewportWidth: 1000, leftSidebarOpen: true }), 1 - 700 / 1306, "1000");
  near(mig(wsLeaf("w1", "files"), 700, at1600), 1 - 700 / 1306, "1600");
  // Defaults too: a phone gets the 1600 px screen's shares.
  near(mig(wsLeaf("w1", "files"), null, { viewportWidth: 390, leftSidebarOpen: true }), 1 - 264 / 1306, "phone");
  // No window known: a 1600 px one (the left sidebar closed).
  near(mig(wsLeaf("w1", "files"), null, {}), 1 - 264 / 1594, "unknown");
  // A dragged width past the clamp (shell - 380, less the resizer) is cut to it.
  const big = mig(wsLeaf("w1", "files"), 5000, at1600);
  near(big, 1 - 926 / 1306, "clamped");
  assert.ok(big * 1306 >= 380 - 1e-6, "the chat keeps 380 px beside the resizer");
  // Below master's minimum (220; 300 stacked; 480 side by side) it is raised
  // (each over the 200 px tool minimum), and further to what the tools need
  // to be shown at all (200 px a tool tile), so they are not tucked on this
  // screen: two side by side at 0.3 need 6 + 200 / 0.3 px.
  near(mig(wsLeaf("w1", "files"), 50, at1600), 1 - 220 / 1306, "min");
  near(mig(split("s", "horizontal", 0.5, wsLeaf("a", "files"), wsLeaf("b", "terminal")), 50, at1600), 1 - 480 / 1306, "min wide");
  near(mig(split("s", "horizontal", 0.3, wsLeaf("a", "files"), wsLeaf("b", "terminal")), 50, at1600), 1 - (6 + 200 / 0.3) / 1306, "min wide, 0.3: Files 200");
  near(mig(split("s", "horizontal", 0.25, wsLeaf("a", "files"), wsLeaf("b", "terminal")), 50, at1600), 1 - 806 / 1306, "min wide, 0.25: Files 200");
  // As far as the chat keeps 380 px: at 0.2 the tools would need 1006 px.
  near(mig(split("s", "horizontal", 0.2, wsLeaf("a", "files"), wsLeaf("b", "terminal")), 50, at1600), 1 - 926 / 1306, "min wide, 0.2: the chat's 380 px first");
  // A default width too: side by side at 0.15 needs 1339 px, cut to 926.
  near(mig(split("s", "horizontal", 0.15, wsLeaf("a", "files"), wsLeaf("b", "terminal")), null, at1600), 1 - 926 / 1306, "default, 0.15");
  // Files' default floor (236 px) needs no raise.
  near(mig(wsLeaf("w1", "files"), null, { viewportWidth: 1300, leftSidebarOpen: false }), 1 - 236 / 1294, "files default floor");
  // The chat side never drops under its floor.
  const floor = mig(split("s", "horizontal", 0.5, wsLeaf("a", "files"), wsLeaf("b", "terminal")), 5000, { viewportWidth: 2400, leftSidebarOpen: false });
  assert.equal(floor, T.MIGRATED_CHAT_RATIO_MIN);
});

test("sidebar migration: the default Files is shown in the window it migrates in, 1280 with the left sidebar open included", () => {
  const mig = (o) => T.migrateSidebarLayout(chatOne, wsLayout(wsLeaf("w1", "files")), { podId: "pod-1", splitPx: null, ...o }).root;
  // Worked out for 1600 (264 of 1306 px), Files would be 986 x 264 / 1306 =
  // 199.3 px at 1280 with the left sidebar open (shell 992) and tuck: it is
  // raised to the 200 px it needs there, the chat keeping 786 px.
  const r = mig({ viewportWidth: 1280, leftSidebarOpen: true });
  near(r.ratio, 1 - 200 / 986, "Files 200 px at 1280, open");
  assert.equal(T.tileLayoutMode(r, 1280, true, 800), "wide");
  assert.ok([...T.toolTileWidthsPx(r, 992, 6).values()][0] >= 200 - 1e-9);
  // Where the 1600 share already gives 200 px nothing changes.
  near(mig({ viewportWidth: 1366, leftSidebarOpen: true }).ratio, 1 - 264 / 1306, "1366, open");
  near(mig(at1600).ratio, 1 - 264 / 1306, "1600");
  // The smallest grid that tiles (640 px) has room for both.
  const small = mig({ viewportWidth: 928, leftSidebarOpen: true });
  near(small.ratio, 1 - 200 / 634, "a 640 px grid");
  assert.equal(T.tileLayoutMode(small, 928, true, 800), "wide");
  // Never at the chat's 380 px: a phone's window gets the 1600 share.
  near(mig({ viewportWidth: 390, leftSidebarOpen: false }).ratio, 1 - 264 / 1594, "a phone");
  // Two side by side at 0.3 need 6 + 200 / 0.3 px: raised in a 1200 px window too.
  const wide = T.migrateSidebarLayout(chatOne, wsLayout(split("s", "horizontal", 0.3, wsLeaf("a", "files"), wsLeaf("b", "terminal"))), {
    podId: "pod-1",
    splitPx: 50,
    viewportWidth: 1200,
    leftSidebarOpen: false,
  }).root;
  assert.equal(T.tileLayoutMode(wide, 1200, false, 800), "wide");
});

test("sidebar migration: a side-by-side split of two keeps its arrangement and ratio", () => {
  const old = split("ws", "horizontal", 0.4, wsLeaf("w1", "files"), wsLeaf("w2", "terminal"));
  const r = T.migrateSidebarLayout(chatOne, wsLayout(old), { podId: "pod-1", splitPx: null, ...at1600 });
  assert.equal(shape(r.root), "h(chat:bot-a,h(files@pod-1,terminal@pod-1))");
  assert.equal(r.root.b.ratio, 0.4);
  // The terminal keeps the sidebar's tmux view.
  assert.equal(r.root.b.b.id, "sidebar");
  assert.equal(T.terminalViewIdForTile(r.root.b.b.id), "sidebar");
  // The result survives a save and load.
  const back = T.sanitizeTileTreeFromJSON(JSON.parse(JSON.stringify(r.root)));
  assert.equal(shape(back), shape(r.root));
  assert.equal(T.findTileLeafById(back, "sidebar").kind, "terminal");
  // A split with no direction was stacked in the old sidebar.
  const noDir = { type: "split", id: "nd", ratio: 0.5, a: wsLeaf("a", "files"), b: wsLeaf("b", "terminal") };
  assert.equal(shape(T.migrateSidebarLayout(chatOne, wsLayout(noDir), { podId: "pod-1", ...at1600 }).root.b), "v(files@pod-1,terminal@pod-1)");
});

test("sidebar migration: a stacked split of three, with a multi-chat grid", () => {
  const old = split("ws1", "vertical", 0.3, wsLeaf("w1", "preview"), split("ws2", "vertical", 0.5, wsLeaf("w2", "files"), wsLeaf("w3", "terminal")));
  const chats = split("cs", "vertical", 0.5, leaf("ca", "bot-a", { podId: "pod-1" }), leaf("cb", "bot-b", { podId: "pod-2" }));
  const r = T.migrateSidebarLayout(chats, wsLayout(old), { podId: "pod-1", splitPx: 500, ...at1600 });
  assert.equal(shape(r.root), "h(v(chat:bot-a,chat:bot-b),v(preview@pod-1,v(files@pod-1,terminal@pod-1)))");
  near(r.root.ratio, 1 - 500 / 1306);
  assert.equal(r.root.b.ratio, 0.3);
  // Preview is dropped only when the server is known to have it off.
  const noPv = T.migrateSidebarLayout(chats, wsLayout(old), { podId: "pod-1", allowPreview: false });
  assert.equal(shape(noPv.root.b), "v(files@pod-1,terminal@pod-1)");
  const unknown = T.migrateSidebarLayout(chats, wsLayout(old), { podId: "pod-1" });
  assert.equal(T.collectToolTileLeaves(unknown.root, "preview").length, 1);
  // A Preview tile the grid has for the Pod already wins (one per Pod).
  const withPv = split("g", "horizontal", 0.5, chats, { type: "leaf", id: "pv", kind: "preview", podId: "pod-1" });
  const r2 = T.migrateSidebarLayout(withPv, wsLayout(old), { podId: "pod-1" });
  assert.equal(T.collectToolTileLeaves(r2.root, "preview").length, 1);
  assert.equal(T.collectToolTileLeaves(r2.root, "preview")[0].id, "pv");
});

test("minChatTileWidthPx: the narrowest chat in the grid", () => {
  const term = { type: "leaf", id: "t", kind: "terminal", podId: "p" };
  assert.equal(T.minChatTileWidthPx(null, 1000), Infinity);
  assert.equal(T.minChatTileWidthPx(term, 1000), Infinity);
  assert.equal(T.minChatTileWidthPx(chatOne, 1000), 1000);
  near(T.minChatTileWidthPx(split("s", "horizontal", 0.25, chatOne, term), 1006, 6), 250);
  near(T.minChatTileWidthPx(split("s", "vertical", 0.25, chatOne, term), 1000, 6), 1000);
  const two = split("o", "horizontal", 0.5, split("i", "horizontal", 0.5, chatOne, leaf("cb", "bot-b")), term);
  near(T.minChatTileWidthPx(two, 1006, 6), (1000 * 0.5 - 6) * 0.5);
});

test("sidebar migration: hidden, empty, corrupt and Pod-less layouts", () => {
  for (const raw of [null, "", wsLayout(null), "{not json", "[]", JSON.stringify({ root: wsLeaf("w", "nonsense") }), JSON.stringify({ lastFocusedTool: "files" })]) {
    const r = T.migrateSidebarLayout(chatOne, raw, { podId: "pod-1" });
    assert.equal(r.status, "none", String(raw));
    assert.equal(r.root, chatOne, "the grid is left alone: " + raw);
  }
  // Tools but no Pod to show them yet: try again later.
  const w = T.migrateSidebarLayout(chatOne, wsLayout(wsLeaf("w1", "files")), { podId: "" });
  assert.equal(w.status, "wait");
  assert.equal(w.root, chatOne);
  // No chat yet: the tools alone (a chat is added on their left when a bot is selected).
  const solo = T.migrateSidebarLayout(null, wsLayout(wsLeaf("w1", "terminal")), { podId: "pod-1" });
  assert.equal(shape(solo.root), "terminal@pod-1");
  // Duplicate tools in a damaged tree are dropped.
  const dup = T.migrateSidebarLayout(chatOne, wsLayout(split("s", "horizontal", 0.5, wsLeaf("a", "files"), wsLeaf("b", "files"))), { podId: "pod-1" });
  assert.equal(shape(dup.root), "h(chat:bot-a,files@pod-1)");
  // A grid tile already named "sidebar" keeps its id; the terminal gets another.
  const taken = split("g", "horizontal", 0.5, chatOne, { type: "leaf", id: "sidebar", kind: "files", podId: "pod-2" });
  const t = T.migrateSidebarLayout(taken, wsLayout(wsLeaf("w", "terminal")), { podId: "pod-1" });
  const terms = T.collectToolTileLeaves(t.root, "terminal");
  assert.equal(terms.length, 1);
  assert.notEqual(terms[0].id, "sidebar");
});

test("the layout mode comes from settled inputs only", () => {
  const chat = (id) => leaf(id, "b-" + id, { podId: "p" });
  const tool = (id, kind) => ({ type: "leaf", id, kind, podId: "p", follow: true });
  assert.equal(T.workspaceShellPx(1600, true), 1312);
  assert.equal(T.workspaceShellPx(1600, false), 1600);
  assert.equal(T.workspaceShellPx(860, true), 630);
  assert.equal(T.workspaceShellPx(861, true), 573);
  const twoChatsFiles = split("o", "horizontal", 0.5, split("c", "horizontal", 0.5, chat("a"), chat("b")), tool("f", "files"));
  // [chat|chat] | Files at 1600: chats of 396 px with the left sidebar closed.
  assert.equal(T.tileLayoutMode(twoChatsFiles, 1600, false), "wide");
  assert.equal(T.tileLayoutMode(twoChatsFiles, 1600, true), "tucked", "324 px beside Files, 653 px without");
  // A chat-only grid: 720 px window, 640 px grid.
  const twoChats = split("c", "horizontal", 0.5, chat("a"), chat("b"));
  assert.equal(T.tileLayoutMode(twoChats, 721, false), "wide");
  assert.equal(T.tileLayoutMode(twoChats, 720, false), "narrow");
  assert.equal(T.tileLayoutMode(twoChats, 927, true), "narrow", "a grid of 639 px");
  assert.equal(T.tileLayoutMode(twoChats, 928, true), "wide", "a grid of 640 px");
  assert.equal(T.tileLayoutMode(null, 390, false), "narrow");
  assert.equal(T.tileLayoutMode(chat("a"), 1600, true), "wide");
});

test("tucked tools: the chats as without the tool tiles", () => {
  const chat = (id) => leaf(id, "b-" + id, { podId: "p" });
  const tool = (id, kind) => ({ type: "leaf", id, kind, podId: "p", follow: true });
  const three = split("c3", "horizontal", 1 / 3, chat("a"), split("c4", "horizontal", 0.5, chat("b"), chat("c")));
  const root = split("o", "horizontal", 0.8, three, split("t", "vertical", 0.5, tool("f", "files"), tool("x", "terminal")));
  // The chat-only tree keeps the chats' splits (ids and ratios) as they are.
  const only = T.chatOnlyTileTree(root);
  assert.equal(only, three);
  assert.equal(T.chatOnlyTileTree(split("s", "vertical", 0.4, chat("a"), tool("f", "files"))).id, "a");
  assert.equal(T.chatOnlyTileTree(tool("f", "files")), null);
  const mixed = split("m", "horizontal", 0.6, chat("a"), split("v", "vertical", 0.5, chat("b"), tool("f", "files")));
  const mixedOnly = T.chatOnlyTileTree(mixed);
  assert.equal(mixedOnly.id, "m");
  assert.equal(mixedOnly.ratio, 0.6);
  assert.equal(mixedOnly.b.id, "b");
  // Widths: each side-by-side split gives up its resizer; stacked ones none.
  const w = T.chatTileWidthsPx(root, 1312, 6);
  assert.deepEqual([...w.keys()], ["a", "b", "c"]);
  assert.ok(Math.abs(w.get("a") - (1306 * 0.8 - 6) / 3) < 1e-9);
  assert.ok(Math.abs(w.get("b") - ((1306 * 0.8 - 6) * (2 / 3) - 6) / 2) < 1e-9);
  assert.equal(T.chatTileWidthsPx(mixed, 1006, 6).get("b"), 400);
  // Three chats and Files at 1600 with the left sidebar open: 346 px beside
  // the tools, 435 without: the tools tuck away, the chats stay.
  assert.equal(T.toolTilesSqueezeChats(root, 1312), true);
  assert.equal(T.tileLayoutMode(root, 1600, true), "tucked");
  assert.equal(T.tileLayoutMode(root, 1600, false), "wide", "426 px each with the left sidebar closed");
  // Chats narrower than 380 px anyway are no reason: a tool below a chat
  // takes no width.
  const below = split("c3", "horizontal", 1 / 3, chat("a"), split("c4", "horizontal", 0.5, chat("b"), split("v", "vertical", 0.5, chat("c"), tool("f", "files"))));
  assert.equal(T.toolTilesSqueezeChats(below, 1100), false);
  assert.equal(T.tileLayoutMode(below, 1100, false), "wide");
  // Nothing else tucks them: not a grid under 1100 px (where the old sidebar
  // was a single pane).
  assert.equal(T.tileLayoutMode(below, 1099, false), "wide");
  assert.equal(T.tileLayoutMode(below, 1280, true), "wide");
  const oneFiles = split("o", "horizontal", 0.7, chat("a"), tool("f", "files"));
  // A tool tile narrower than 200 px tucks the tools too, whatever the chats.
  assert.equal(T.tileLayoutMode(oneFiles, 940, true), "tucked", "a chat of 452 px, Files 194 px");
  assert.equal(T.tileLayoutMode(oneFiles, 740, false), "wide", "a chat of 514 px, Files 220 px");
  assert.equal(T.tileLayoutMode(oneFiles, 958, true), "tucked", "Files 199.2 px");
  assert.equal(T.tileLayoutMode(oneFiles, 959, true), "wide", "Files 199.5 px (half a pixel of slack)");
  assert.equal(T.toolTilesTooNarrow(oneFiles, 670), true);
  assert.equal(T.toolTilesTooNarrow(oneFiles, 671), false);
  // Tools below each other each have the column's width; side by side they split it.
  const toolsRow = split("o", "horizontal", 0.6, chat("a"), split("t", "horizontal", 0.5, tool("f", "files"), tool("x", "terminal")));
  assert.equal(T.tileLayoutMode(toolsRow, 1600, true), "wide", "chat 784, tools 259 each");
  assert.equal(T.tileLayoutMode(toolsRow, 1000, false), "tucked", "chat 596 px, but tools of 196 px each");
  assert.equal(T.tileLayoutMode(toolsRow, 1100, false), "wide", "tools of 216 px each");
  assert.equal(T.tileLayoutMode(split("v", "vertical", 0.5, chat("a"), toolsRow.b), 1100, false), "wide", "tools below the chat: 544 px each");
  // Only tool tiles: no chat to squeeze, but each tool keeps its floors (the
  // switcher shows one at a time when one would be under them).
  assert.equal(T.tileLayoutMode(split("t", "horizontal", 0.15, tool("f", "files"), tool("x", "terminal")), 1000, false), "tucked", "Files 149 px, no chat");
  assert.equal(T.tileLayoutMode(split("t", "horizontal", 0.15, tool("f", "files"), tool("x", "terminal")), 721, false), "tucked", "Files 107 px at 721, no chat (backlog #80)");
  assert.equal(T.tileLayoutMode(split("t", "horizontal", 0.25, tool("f", "files"), tool("x", "terminal")), 1000, false), "wide", "Files 248 px, no chat");
  // A chat as narrow without the tools is not a tool under its minimum.
  const thinChat = split("o", "horizontal", 0.5, split("c", "horizontal", 0.15, chat("a"), chat("b")), split("v", "vertical", 0.5, chat("e"), tool("f", "files")));
  assert.equal(T.tileLayoutMode(thinChat, 1600, false), "wide", "chat a 118 px either way, Files 797 px");
  // Accepted (backlog #80): a chat dragged narrow while the tools were tucked
  // can sit under 380 px right beside a tool once they show. c | Files | c at
  // 1100, the chats' divider dragged to 0.15: c0 is 164 px beside Files, as
  // narrow without the tools, so they are no reason to tuck (the same drag
  // is allowed with every tile side by side).
  const cFc = split("o", "horizontal", 0.15, chat("c0"), split("i", "horizontal", 0.5, tool("f", "files"), chat("c1")));
  assert.equal(T.tileLayoutMode(cFc, 1100, false), "wide", "c0 164 px beside Files");
  assert.ok(Math.abs(T.chatTileWidthsPx(cFc, 1100, 6).get("c0") - 0.15 * 1094) < 1e-9);
  assert.equal(T.toolTilesSqueezeChats(cFc, 1100), false, "the squeeze rule: c0 is as narrow without the tools");
  // Phones stay one tile at a time; tool tiles alone squeeze no chat.
  assert.equal(T.tileLayoutMode(root, 390, false), "narrow");
  assert.equal(T.tileLayoutMode(split("t", "horizontal", 0.5, tool("f", "files"), tool("x", "terminal")), 1000, false), "wide");
  assert.equal(T.tileLayoutMode(split("t", "horizontal", 0.5, tool("f", "files"), tool("x", "terminal")), 720, false), "narrow");
  // A chat-only grid under 640 px is narrow, tools or not.
  assert.equal(T.tileLayoutMode(root, 927, true), "narrow");
  assert.equal(T.tileLayoutMode(root, 928, true), "tucked");
});

test("tools tuck away exactly where showing them would squeeze a chat under 380 px or a tool under 200 x 180 px", () => {
  const chat = (id) => leaf(id, "b-" + id, { podId: "p" });
  const tool = (id, kind) => ({ type: "leaf", id, kind, podId: "p", follow: true });
  const trees = [
    split("o", "horizontal", 0.7, chat("a"), tool("f", "files")),
    split("o", "horizontal", 0.66, split("c", "horizontal", 0.5, chat("a"), chat("b")), tool("f", "files")),
    split("o", "horizontal", 0.75, split("c", "horizontal", 0.33, chat("a"), split("d", "horizontal", 0.5, chat("b"), chat("e"))), tool("f", "files")),
    split("o", "horizontal", 0.6, split("c", "horizontal", 0.5, chat("a"), chat("b")), split("t", "vertical", 0.5, tool("f", "files"), tool("x", "terminal"))),
    split("o", "horizontal", 0.3, tool("f", "files"), split("c", "horizontal", 0.5, chat("a"), chat("b"))),
    split("o", "horizontal", 0.33, chat("a"), split("t", "horizontal", 0.5, tool("f", "files"), chat("b"))),
    split("o", "horizontal", 0.15, chat("a"), tool("f", "files")),
    split("o", "horizontal", 0.85, split("c", "horizontal", 0.15, chat("a"), chat("b")), tool("f", "files")),
    split("o", "horizontal", 0.5, chat("a"), split("t", "horizontal", 0.5, tool("f", "files"), split("u", "horizontal", 0.5, tool("x", "terminal"), tool("p", "preview")))),
    split("o", "vertical", 0.5, split("c", "horizontal", 0.5, chat("a"), tool("f", "files")), chat("b")),
    split("o", "horizontal", 0.6, chat("a"), split("t", "vertical", 0.5, split("u", "vertical", 0.5, tool("f", "files"), tool("x", "terminal")), split("w", "vertical", 0.5, tool("p", "preview"), tool("q", "terminal")))),
    split("o", "vertical", 0.75, chat("a"), tool("f", "files")),
    split("o", "horizontal", 0.5, tool("f", "files"), split("t", "vertical", 0.3, tool("x", "terminal"), tool("p", "preview"))),
    split("o", "vertical", 0.85, chat("a"), tool("f", "terminal")),
    split("o", "vertical", 0.15, tool("f", "terminal"), chat("a")),
    split("o", "horizontal", 0.5, split("l", "vertical", 0.85, chat("a"), tool("f", "terminal")), split("r", "vertical", 0.8, chat("b"), split("t", "vertical", 0.2, tool("x", "files"), tool("p", "preview")))),
  ];
  // Each chat's width as laid out: the tree's own splits less a 6 px resizer
  // per side-by-side split, worked out here independently of tiles.js.
  const widths = (node, w, out = {}, tools = false) => {
    if (!node) return out;
    if (node.type === "leaf") { if (Boolean(node.kind) === tools) out[node.id] = w; return out; }
    if (node.dir === "vertical") { widths(node.a, w, out, tools); widths(node.b, w, out, tools); return out; }
    const avail = Math.max(0, w - 6);
    widths(node.a, avail * node.ratio, out, tools); widths(node.b, avail * (1 - node.ratio), out, tools);
    return out;
  };
  // Each tool's height as drawn, worked out here independently: the tree's
  // own splits less a 6 px resizer per stacked split, in a grid the window
  // less the 52 px header high, where a stacked split whose ratio leaves a
  // tool under 180 px is moved (within 0.15-0.85) as little as gives every
  // tool on both sides 180 px and every chat 200 px, if its height allows.
  const need = (n) => (n.type === "leaf" ? (n.kind ? 180 : 200) : n.dir === "horizontal" ? Math.max(need(n.a), need(n.b)) : 6 + Math.max(need(n.a) + need(n.b), need(n.a) / 0.85, need(n.b) / 0.85));
  const raw = (node, h, out = {}) => {
    if (node.type === "leaf") { if (node.kind) out[node.id] = h; return out; }
    if (node.dir === "horizontal") { raw(node.a, h, out); raw(node.b, h, out); return out; }
    const avail = Math.max(0, h - 6);
    raw(node.a, avail * node.ratio, out); raw(node.b, avail * (1 - node.ratio), out);
    return out;
  };
  const short = (node, h) => Object.values(raw(node, h)).some((x) => x < 179.5);
  const heights = (node, h, out = {}) => {
    if (!node) return out;
    if (node.type === "leaf") { if (node.kind) out[node.id] = h; return out; }
    if (node.dir === "horizontal") { heights(node.a, h, out); heights(node.b, h, out); return out; }
    const avail = Math.max(0, h - 6);
    let r = node.ratio;
    if (short(node.a, avail * r) || short(node.b, avail * (1 - r))) {
      const lo = Math.max(0.15, need(node.a) / avail), hi = Math.min(0.85, 1 - need(node.b) / avail);
      if (lo <= hi + 1e-9) r = Math.min(Math.max(lo, hi), Math.max(lo, r));
    }
    heights(node.a, avail * r, out); heights(node.b, avail * (1 - r), out);
    return out;
  };
  for (const root of trees) {
    const only = T.chatOnlyTileTree(root);
    const hasChat = T.collectChatTileLeaves(root).length > 0;
    for (const open of [false, true]) {
      for (let vw = 600; vw <= 2600; vw += 10) {
        for (const vh of [undefined, 480, 600, 720, 768, 900, 1080, 1440]) {
          const mode = T.tileLayoutMode(root, vw, open, vh);
          if (mode === "narrow") continue;
          const shell = T.workspaceShellPx(vw, open);
          const beside = widths(root, shell), without = widths(only, shell);
          const squeezed = hasChat && Object.keys(beside).some((id) => beside[id] < 379.5 && beside[id] < without[id] - 0.5);
          const thinTool = Object.values(widths(root, shell, {}, true)).some((w) => w < 199.5);
          const shortTool = vh !== undefined && Object.values(heights(root, vh - 52)).some((h) => h < 179.5);
          const where = root.id + "/" + root.ratio + " at " + vw + "x" + vh + (open ? " open" : " closed");
          if (mode === "wide") {
            assert.equal(squeezed, false, "a chat under 380 px beside tools: " + where);
            assert.equal(thinTool, false, "a tool under 200 px: " + where);
            assert.equal(shortTool, false, "a tool under 180 px high: " + where);
          } else assert.equal(squeezed || thinTool || shortTool, true, "tucked though every chat keeps 380 px and every tool 200 x 180: " + where);
        }
      }
    }
  }
});

test("the old sidebar's dragged width keeps its minimum per arrangement", () => {
  const t = (kind) => ({ type: "leaf", id: kind, kind, podId: "p" });
  const stack = { type: "split", id: "s", dir: "vertical", ratio: 0.5, a: t("terminal"), b: t("files") };
  const wide = { type: "split", id: "s", dir: "horizontal", ratio: 0.5, a: t("terminal"), b: t("files") };
  assert.equal(T.oldSidebarWidthPx(stack, 250, 1600, false).px, 300, "stacked tools: 300 px at least");
  assert.equal(T.oldSidebarWidthPx(t("files"), 200, 1600, false).px, 220, "one tool: 220 px at least");
  assert.equal(T.oldSidebarWidthPx(wide, 300, 1600, false).px, 480, "side by side: 480 px at least");
  assert.equal(T.toolTreeMinWidthPx(wide), 406);
  assert.equal(T.toolTreeMinWidthPx(stack), 200);
  assert.equal(T.toolTreeMinWidthPx({ ...wide, ratio: 0.2 }), 6 + 200 / 0.2);
  assert.equal(T.oldSidebarWidthPx(stack, 310, 1600, false).px, 310);
});

// ---- Webview tiles ---------------------------------------------------------

const wv = (id, podId, view) => ({ type: "leaf", id, kind: "webview", podId, view });

test("a webview leaf is a tool leaf pinned to a Pod and a view, never following", () => {
  const l = T.createToolTileLeaf("webview", "p1", { view: "site", follow: true });
  assert.equal(T.tileLeafKind(l), "webview");
  assert.ok(T.isToolTileLeaf(l));
  assert.equal(l.view, "site");
  assert.equal(l.follow, undefined);
  assert.equal(T.createToolTileLeaf("files", "p1", { view: "site" }).view, undefined);
});

test("stored webview leaves load with a valid view name, once per Pod and view", () => {
  const raw = split("s1", "horizontal", 0.5,
    split("s2", "vertical", 0.5, leaf("c", "bot-a"), wv("w1", "p1", "site")),
    split("s3", "vertical", 0.5, wv("w2", "p1", "site"), split("s4", "vertical", 0.5, wv("w3", "p1", "Bad Name"), split("s5", "vertical", 0.5, wv("w4", "p2", "site"), { type: "leaf", id: "w5", kind: "webview", podId: "p1" }))));
  const out = T.sanitizeTileTreeFromJSON(JSON.parse(JSON.stringify(raw)));
  const views = T.collectToolTileLeaves(out, "webview").map((l) => `${l.id}:${l.podId}:${l.view}`);
  assert.deepEqual(views, ["w1:p1:site", "w4:p2:site"]);
  assert.equal(T.findWebviewTileLeaf(out, "p2", "site").id, "w4");
  assert.equal(T.findWebviewTileLeaf(out, "p2", "docs"), null);
});

test("reconcile keeps one webview per Pod and view and drops a deleted Pod's", () => {
  const root = split("s1", "horizontal", 0.5, wv("w1", "p1", "site"), split("s2", "vertical", 0.5, wv("w2", "p1", "site"), split("s3", "vertical", 0.5, wv("w3", "p1", "docs"), wv("w4", "gone", "site"))));
  const seen = new Set();
  const out = T.pruneTileTree(root, (l) => (T.isToolTileLeaf(l) ? T.reconcileToolTileLeaf(l, { podExists: (id) => id === "p1" }, seen) : l));
  assert.deepEqual(T.collectToolTileLeaves(out).map((l) => l.id), ["w1", "w3"]);
});

test("missingViewNames lists configured views of the Pod with no tile, in file order", () => {
  const root = split("s", "horizontal", 0.5, leaf("c", "bot-a"), split("s2", "vertical", 0.5, wv("w1", "p1", "docs"), wv("w2", "p2", "site")));
  assert.deepEqual(T.missingViewNames(root, "p1", ["site", "docs", "api", "site", "Bad"]), ["site", "api"]);
  assert.deepEqual(T.missingViewNames(root, "p2", ["site"]), []);
  assert.deepEqual(T.missingViewNames(null, "p1", ["a"]), ["a"]);
});

test("restoreViewTiles adds the missing views as one balanced group beside the anchor", () => {
  const root = split("s", "horizontal", 0.6, leaf("c", "bot-a"), wv("w1", "p1", "docs"));
  const res = T.restoreViewTiles(root, "c", "p1", ["site", "docs", "api", "admin"]);
  assert.equal(res.changed, true);
  assert.equal(res.added.length, 3);
  const views = T.collectToolTileLeaves(res.root, "webview").filter((l) => res.added.includes(l.id)).map((l) => l.view);
  assert.deepEqual(views, ["site", "api", "admin"]);
  // The anchor and the group share the anchor's old place, side by side.
  const top = res.root;
  assert.equal(top.a.type, "split");
  assert.equal(top.a.dir, "horizontal");
  assert.equal(top.a.a.id, "c");
  const group = top.a.b;
  assert.equal(group.dir, "vertical");
  assert.ok(Math.abs(group.ratio - 2 / 3) < 1e-9, `ratio ${group.ratio}`);
  assert.equal(top.b.id, "w1");
  // Again: nothing left to restore.
  const again = T.restoreViewTiles(res.root, "c", "p1", ["site", "docs", "api", "admin"]);
  assert.equal(again.changed, false);
  assert.equal(again.root, res.root);
});

test("restoreViewTiles below the anchor lays the group side by side; no anchor goes beside the tree", () => {
  const res = T.restoreViewTiles(leaf("c", "bot-a"), "c", "p1", ["a", "b"], "bottom");
  assert.equal(res.root.dir, "vertical");
  assert.equal(res.root.b.dir, "horizontal");
  assert.equal(res.root.b.ratio, 0.5);
  const none = T.restoreViewTiles(leaf("c", "bot-a"), "nope", "p1", ["a"]);
  assert.equal(none.root.type, "split");
  assert.equal(none.root.a.id, "c");
  assert.equal(none.root.b.view, "a");
  const empty = T.restoreViewTiles(null, "", "p1", ["a"]);
  assert.equal(empty.root.view, "a");
  assert.equal(T.restoreViewTiles(leaf("c", "bot-a"), "c", "", ["a"]).changed, false);
});

test("a new webview for a view that has a tile moves that tile instead", () => {
  const root = split("s", "horizontal", 0.5, leaf("c", "bot-a"), split("s2", "vertical", 0.5, wv("w1", "p1", "site"), leaf("d", "bot-b")));
  const res = T.applyToolTileDrop(root, "c", "c", "left", { kind: "webview", podId: "p1", view: "site" });
  assert.equal(res.toolTileId, "w1");
  assert.equal(T.collectToolTileLeaves(res.root, "webview").length, 1);
  const fresh = T.applyToolTileDrop(root, "c", "c", "left", { kind: "webview", podId: "p1", view: "docs" });
  assert.equal(T.findWebviewTileLeaf(fresh.root, "p1", "docs").id, fresh.toolTileId);
  assert.equal(T.applyToolTileDrop(root, "c", "c", "left", { kind: "webview", podId: "p1", view: "Bad" }).changed, false);
});

test("the old sidebar's layout never migrates a webview", () => {
  const raw = JSON.stringify({ root: { type: "split", id: "x", dir: "horizontal", ratio: 0.5, a: { type: "leaf", id: "t", tool: "webview" }, b: { type: "leaf", id: "f", tool: "files" } } });
  const res = T.migrateSidebarLayout(leaf("c", "bot-a"), raw, { podId: "p1", viewportWidth: 1600, leftSidebarOpen: true });
  assert.deepEqual(T.collectToolTileLeaves(res.root).map((l) => l.kind), ["files"]);
});

test("missing views across several trees: open in any of them is open", () => {
  const w = (id, view, podId = "p1") => ({ type: "leaf", id, kind: "webview", podId, view });
  const a = { type: "split", id: "s", dir: "vertical", ratio: 0.5, a: { type: "leaf", id: "c1", botId: "b1", podId: "p1" }, b: w("w1", "site") };
  const b = w("w2", "docs");
  const names = ["site", "docs", "api"];
  assert.deepEqual(T.missingViewNames(a, "p1", names), ["docs", "api"]);
  assert.deepEqual(T.missingViewNames([a, b], "p1", names), ["api"]);
  assert.deepEqual(T.missingViewNames([a, null, w("w3", "api", "p2")], "p1", names), ["docs", "api"], "another Pod's tile does not count");
  assert.deepEqual(T.missingViewNames([], "p1", names), names);
});

// The height floor: a tool tile under MIN_TOOL_TILE_HEIGHT_PX (title bar
// included) tucks the tools as a too narrow one does; chats keep their rules.
test("tools tuck away where a tool tile would be under the height floor", () => {
  const chat = (id) => leaf(id, "b-" + id, { podId: "p" });
  const tool = (id, kind) => ({ type: "leaf", id, kind, podId: "p" });
  const split = (id, dir, ratio, a, b) => ({ type: "split", id, dir, ratio, a, b });
  assert.equal(T.MIN_TOOL_TILE_HEIGHT_PX, 180);
  assert.equal(T.workspaceGridHeightPx(900), 848);
  assert.equal(T.workspaceGridHeightPx(10), 0);
  // A balanced stack of n tools beside a chat.
  const stack = (n, i = 0) => (n === 1 ? tool("t" + i, ["terminal", "files", "preview"][i % 3]) : split("s" + i + "-" + n, "vertical", Math.ceil(n / 2) / n, stack(Math.ceil(n / 2), i), stack(Math.floor(n / 2), i + Math.ceil(n / 2))));
  const beside = (n) => split("o", "horizontal", 0.6, chat("a"), stack(n));
  // The usual layouts stay as on master: one or two tools, at every common size.
  for (const [w, h] of [[1280, 720], [1366, 768], [1440, 900], [1920, 1080]]) {
    for (const n of [1, 2, 3]) {
      assert.equal(T.tileLayoutMode(beside(n), w, false, h), T.tileLayoutMode(beside(n), w, false), `${n} tools at ${w}x${h}`);
    }
  }
  // Heights: two stacked at 720 are 331 px each; three, 219/219/219 or so.
  const two = [...T.toolTileHeightsPx(stack(2), T.workspaceGridHeightPx(720), T.TILE_RESIZER_PX).values()];
  assert.deepEqual(two.map(Math.round), [331, 331]);
  // Four stacked: 165 px at 720 (tucked), 207 px at 900 (wide).
  assert.equal(T.tileLayoutMode(beside(4), 1440, false, 720), "tucked");
  assert.equal(T.tileLayoutMode(beside(4), 1440, false, 900), "wide");
  // The edge, with half a pixel of slack: two stacked need a grid of 365 px.
  assert.equal(T.toolTilesTooShort(stack(2), 365), false, "179.5 px each");
  assert.equal(T.toolTilesTooShort(stack(2), 364), true, "179 px each");
  assert.equal(T.toolTilesTooShort(stack(1), 180), false);
  assert.equal(T.toolTilesTooShort(stack(1), 179), true);
  // Side by side tools have the grid's height; a chat stacked over a tool shares it.
  assert.equal(T.toolTilesTooShort(split("h", "horizontal", 0.5, tool("f", "files"), tool("x", "terminal")), 200), false);
  // A tool short only because of its split's ratio is given its floor: Files
  // stored at 168 px under the chat is drawn at 180 and stays shown; a grid
  // too short for a 200 px chat and a 180 px tool tucks it.
  const chatOverTool = split("v", "vertical", 0.8, chat("a"), tool("f", "files"));
  assert.equal(T.tileLayoutMode(chatOverTool, 1440, false, 900), "wide", "Files given 180 px under the chat");
  assert.equal(T.tileLayoutMode(chatOverTool, 1440, false, 1080), "wide", "Files 204 px");
  assert.equal(T.tileLayoutMode(chatOverTool, 1440, false, 438), "wide", "386 px: 200 + 6 + 180");
  assert.equal(T.tileLayoutMode(chatOverTool, 1440, false, 437), "tucked", "385 px cannot hold both");
  // Chats have no height floor: a short chat beside tall tools is no reason.
  const shortChats = split("o", "horizontal", 0.5, split("c", "vertical", 0.1, chat("a"), chat("b")), tool("f", "files"));
  assert.equal(T.tileLayoutMode(shortChats, 1440, false, 720), "wide");
  // Without a height only widths decide, as before; a grid of only tools tucks too.
  assert.equal(T.tileLayoutMode(beside(8), 1440, false), "wide");
  assert.equal(T.tileLayoutMode(beside(8), 1440, false, 900), "tucked");
  assert.equal(T.tileLayoutMode(stack(8), 1440, false, 900), "tucked", "only tools, 101 px each");
  assert.equal(T.tileLayoutMode(stack(2), 1440, false, 900), "wide");
  // Narrow windows stay narrow whatever the height.
  assert.equal(T.tileLayoutMode(beside(8), 700, false, 900), "narrow");
});

test("a Restore fits a few views in a grid of usable tiles beside the chat, and a big one tucks", () => {
  // 1440x900 with the left sidebar open: the grid is 1152 x 848; one chat fills it.
  const vw = 1440, vh = 900;
  const shell = T.workspaceShellPx(vw, true), gh = T.workspaceGridHeightPx(vh);
  const names = Array.from({ length: 32 }, (_, i) => "v" + i);
  const tileBoxes = (root) => {
    const w = T.toolTileWidthsPx(root, shell, T.TILE_RESIZER_PX), h = T.toolTileHeightsPx(root, gh, T.TILE_RESIZER_PX);
    return [...w.keys()].map((id) => [w.get(id), h.get(id)]);
  };
  for (const n of [1, 2, 3, 4]) {
    const res = T.restoreViewTiles(leaf("c", "bot-a"), "c", "p1", names.slice(0, n), "right", { width: shell, height: gh });
    assert.equal(T.tileLayoutMode(res.root, vw, true, vh), "wide", n + " views stay shown");
    const chatW = T.chatTileWidthsPx(res.root, shell, T.TILE_RESIZER_PX).get("c");
    assert.ok(chatW >= 380, "the chat keeps 380 px: " + chatW);
    for (const [w, h] of tileBoxes(res.root)) assert.ok(w >= 280 && h >= 270, `${n} views: a tile of ${Math.round(w)} x ${Math.round(h)}`);
  }
  // Four views make a 2 x 2 grid, not a column of four.
  const four = T.restoreViewTiles(leaf("c", "bot-a"), "c", "p1", names.slice(0, 4), "right", { width: shell, height: gh });
  assert.equal(four.root.b.dir, "vertical");
  assert.equal(four.root.b.a.dir, "horizontal");
  assert.equal(T.restoreGridColumns(4, 573, 848), 2);
  assert.equal(T.restoreGridColumns(2, 573, 848), 1, "two stack in a tall box");
  assert.equal(T.restoreGridColumns(2, 1152, 421), 2, "and sit side by side in a wide one");
  assert.equal(T.restoreGridColumns(1, 10, 10), 1);
  assert.equal(T.restoreGridColumns(5, 0, 0), 1, "no box: one column");
  // A narrow chat gives up only what keeps it at 380 px.
  const narrow = T.restoreViewTiles(leaf("c", "bot-a"), "c", "p1", ["a"], "right", { width: 700, height: 848 });
  assert.ok(Math.abs(narrow.root.ratio - 380.5 / 694) < 1e-9, "ratio " + narrow.root.ratio);
  const mid = T.restoreViewTiles(leaf("c", "bot-a"), "c", "p1", ["a"], "right", { width: 900, height: 848 });
  assert.equal(mid.root.ratio, 0.5, "half already leaves the chat 447 px");
  const wide = T.restoreViewTiles(leaf("c", "bot-a"), "c", "p1", ["a"], "right", { width: 1600, height: 848 });
  assert.equal(wide.root.ratio, 0.5, "a wide chat shares half");
  const tooNarrow = T.restoreViewTiles(leaf("c", "bot-a"), "c", "p1", ["a"], "right", { width: 500, height: 848 });
  assert.equal(tooNarrow.root.ratio, 0.5, "no room for both: half each (the floors tuck)");
  // 32 views: too many for the window; the floors tuck them behind the switcher.
  const many = T.restoreViewTiles(leaf("c", "bot-a"), "c", "p1", names, "right", { width: shell, height: gh });
  assert.equal(many.added.length, 32);
  assert.equal(T.tileLayoutMode(many.root, vw, true, vh), "tucked");
  assert.equal(T.tileLayoutMode(many.root, 2560, false, 1440), "tucked", "even on a big screen");
  // Wherever a Restore is shown side by side, no tool tile is under a floor.
  for (let n = 1; n <= 32; n++) {
    for (const [w, h] of [[1280, 720], [1440, 900], [1920, 1080], [2560, 1440]]) {
      const s = T.workspaceShellPx(w, false), g = T.workspaceGridHeightPx(h);
      const r = T.restoreViewTiles(leaf("c", "bot-a"), "c", "p1", names.slice(0, n), "right", { width: s, height: g });
      if (T.tileLayoutMode(r.root, w, false, h) !== "wide") continue;
      const ws = T.toolTileWidthsPx(r.root, s, T.TILE_RESIZER_PX), hs = T.toolTileHeightsPx(r.root, g, T.TILE_RESIZER_PX);
      for (const id of ws.keys()) assert.ok(ws.get(id) >= 199.5 && hs.get(id) >= 179.5, `${n} at ${w}x${h}: ${ws.get(id)} x ${hs.get(id)}`);
    }
  }
});

test("a tool short only because of its stacked split's ratio is drawn at its floor, not tucked", () => {
  const chat = (id) => leaf(id, "b-" + id, { podId: "p" });
  const tool = (id, kind = "terminal") => ({ type: "leaf", id, kind, podId: "p" });
  const split = (id, dir, ratio, a, b) => ({ type: "split", id, dir, ratio, a, b });
  assert.equal(T.MIN_CHAT_TILE_HEIGHT_PX, 200);
  // A short terminal under a chat at 0.85 (master's layouts have them).
  const strip = split("v", "vertical", 0.85, chat("a"), tool("t"));
  const stored = JSON.stringify(strip);
  for (const [w, h] of [[1920, 1080], [1366, 768], [1280, 720]]) {
    const gh = T.workspaceGridHeightPx(h);
    const fit = T.fitTileTreeHeights(strip, gh);
    assert.ok(Math.abs(fit.ratio - (1 - 180 / (gh - 6))) < 1e-9, `${w}x${h}: ratio ${fit.ratio}`);
    assert.equal(Math.round(T.toolTileHeightsPx(fit, gh, T.TILE_RESIZER_PX).get("t")), 180, "the terminal at its floor");
    assert.equal(fit.id, "v", "the split keeps its id");
    assert.equal(T.tileLayoutMode(strip, w, true, h), "wide", `${w}x${h} stays wide`);
    assert.equal(T.tileTreeShownAsStored(strip, gh), false, "drawn otherwise than stored");
  }
  assert.equal(JSON.stringify(strip), stored, "the stored tree is never changed");
  // A layout where every tool has its floor is drawn as it is (the same object).
  const fine = split("v", "vertical", 0.6, chat("a"), tool("t"));
  assert.equal(T.fitTileTreeHeights(fine, 1028), fine);
  assert.equal(T.tileTreeShownAsStored(fine, 1028), true);
  // A drag may store only what is drawn: 0.8 leaves 204 px at 1920x1080; 0.83
  // would leave 174 px, so it stops before.
  const gh = T.workspaceGridHeightPx(1080);
  assert.equal(T.tileTreeShownAsStored(T.setTileSplitRatio(strip, "v", 0.8), gh), true);
  assert.equal(T.tileTreeShownAsStored(T.setTileSplitRatio(strip, "v", 0.83), gh), false);
  assert.equal(T.tileTreeShownAsStored(T.setTileSplitRatio(strip, "v", 1 - 180 / (gh - 6)), gh), true, "exactly the floor holds");
  // Side by side splits never move (the width rules are stage 2's).
  const thin = split("h", "horizontal", 0.85, chat("a"), tool("t"));
  assert.equal(T.fitTileTreeHeights(thin, 1028), thin);
  assert.equal(T.tileTreeShownAsStored(thin, 1028), true);
  // Tool over chat, nested stacks: each side gets its floors; a chat keeps 200.
  const top = split("v", "vertical", 0.15, tool("t"), chat("a"));
  const fitTop = T.fitTileTreeHeights(top, 716);
  assert.ok(Math.abs(fitTop.ratio - 180 / 710) < 1e-9, "the terminal over the chat gets 180 px");
  const nested = split("v", "vertical", 0.7, chat("a"), split("w", "vertical", 0.2, tool("x", "files"), tool("y", "preview")));
  const fitN = T.fitTileTreeHeights(nested, 1028);
  const hs = T.toolTileHeightsPx(fitN, 1028, T.TILE_RESIZER_PX);
  assert.ok(hs.get("x") >= 179.5 && hs.get("y") >= 179.5, `both tools at their floor: ${[...hs.values()].map(Math.round)}`);
  assert.equal(T.tileLayoutMode(nested, 1920, true, 1080), "wide");
  // Too short for the floors: drawn as stored, and the tools tuck.
  const fourUnder = split("v", "vertical", 0.5, chat("a"), split("w", "vertical", 0.5, split("w1", "vertical", 0.5, tool("a1"), tool("a2")), split("w2", "vertical", 0.5, tool("a3"), tool("a4"))));
  assert.equal(T.fitTileTreeHeights(fourUnder, 668), fourUnder, "200 + 4 x 180 + 24 > 668: nothing moves");
  assert.equal(T.tileLayoutMode(fourUnder, 1280, true, 720), "tucked");
  // Nothing short: a chat under 200 px is left as stored, never pushed to 200.
  const lowChat = split("v", "vertical", 0.15, chat("a"), tool("t"));
  assert.equal(T.fitTileTreeHeights(lowChat, 1028), lowChat);
  const stack = (p, n) => n === 1 ? tool(p) : split(p + "s", "vertical", Math.ceil(n / 2) / n, stack(p + "a", Math.ceil(n / 2)), stack(p + "b", Math.floor(n / 2)));
  const ratios = (n, out = []) => { if (n && n.type === "split") { out.push(n.ratio); ratios(n.a, out); ratios(n.b, out); } return out; };
  // The fit keeps every ratio within 0.15..0.85: a tool over a chat over five
  // tools needs 1335.4 px that way (180 over 1130, which may take only 85%);
  // a grid of 1335 tucks, though 1316 would do with the tool's split at 0.136.
  const overDeep = split("v", "vertical", 0.5, tool("x"), split("w", "vertical", 0.5, chat("c"), stack("k", 5)));
  near(T.minTileTreeHeightPx(overDeep, 1335), 6 + 1130 / 0.85, "the chat counted at 200 (its stored height is more)");
  assert.equal(T.tileLayoutMode(overDeep, 1920, true, 1387), "tucked", "grid 1335");
  assert.equal(T.tileLayoutMode(overDeep, 1920, true, 1388), "wide", "grid 1336");
  for (const h of [1335, 1336, 1400, 2000]) {
    for (const r of ratios(T.fitTileTreeHeights(overDeep, h))) assert.ok(r >= 0.15 - 1e-9 && r <= 0.85 + 1e-9, `ratio ${r} at ${h}`);
  }
  // A child that needs a split past 0.85 asks for more than its leaves' sum:
  // six tools over one tool need 6 + 1110 / 0.85 (1311.9), not 6 + 1290, so a
  // chat over them is given room for that and the tools keep their floors.
  const underDeep = split("v", "vertical", 0.5, chat("c"), split("w", "vertical", 0.5, stack("k", 6), tool("z")));
  near(T.minTileTreeHeightPx(underDeep.b, 1550), 6 + 1110 / 0.85);
  assert.equal(T.tileLayoutMode(underDeep, 1920, true, 1601), "tucked", "grid 1549");
  assert.equal(T.tileLayoutMode(underDeep, 1920, true, 1602), "wide", "grid 1550");
  for (const h of T.toolTileHeightsPx(T.fitTileTreeHeights(underDeep, 1552), 1552, T.TILE_RESIZER_PX).values()) assert.ok(h >= 179.5, "height " + h);
  // No flapping: the mode changes at most once as the window grows, tucked to wide.
  for (const tree of [strip, top, nested, fourUnder, overDeep, underDeep]) {
    let prev = null, changes = 0;
    for (let vh = 300; vh <= 1600; vh++) {
      const m = T.tileLayoutMode(tree, 1920, true, vh);
      if (prev && m !== prev) { changes++; assert.equal(prev + ">" + m, "tucked>wide", "at " + vh); }
      prev = m;
    }
    assert.ok(changes <= 1, "changes " + changes);
  }
});

test("Restore into an empty workspace fills the grid's box with a grid; the column choice counts the resizers", () => {
  const vw = 1280, vh = 720;
  const shell = T.workspaceShellPx(vw, true), gh = T.workspaceGridHeightPx(vh);
  const res = T.restoreViewTiles(null, "", "p1", ["a", "b", "c", "d"], "right", { width: shell, height: gh });
  assert.equal(res.added.length, 4);
  assert.equal(res.root.dir, "vertical", "two rows");
  assert.equal(res.root.a.dir, "horizontal", "of two");
  assert.equal(T.tileLayoutMode(res.root, vw, true, vh), "wide", "a 2 x 2 fits at 1280x720");
  for (const h of T.toolTileHeightsPx(res.root, gh, T.TILE_RESIZER_PX).values()) assert.ok(h >= 179.5, "height " + h);
  // Without a box, one column (and at 1280x720 the floors tuck four).
  const col = T.restoreViewTiles(null, "", "p1", ["a", "b", "c", "d"], "right");
  assert.equal(T.tileLayoutMode(col.root, vw, true, vh), "tucked");
  // The whole box, not a share of it: three views in 1600 x 400 make one row
  // (half of the width would give two rows).
  const row = T.restoreViewTiles(null, "", "p1", ["a", "b", "c"], "right", { width: 1600, height: 400 });
  assert.equal(row.root.dir, "horizontal", "one row");
  assert.equal(T.collectTileLeaves(row.root).length, 3);
  assert.equal(T.collectTileLeaves(row.root.a).length + T.collectTileLeaves(row.root.b).length, 3);
  assert.ok(row.root.a.dir !== "vertical" && row.root.b.dir !== "vertical", "no stacked row");
  // Two views in 300 x 225: side by side gives each 147 x 225, stacked 300 x
  // 109.5 (the 6 px resizer decides: without it the two would tie).
  assert.equal(T.restoreGridColumns(2, 300, 225), 2);
  assert.equal(T.restoreGridColumns(3, 300, 338), 2);
});

// ---- The height fit's contract, over random trees ---------------------------
// Seeded random trees (depth <= 5, mixed directions, 1-3 chats, 0-6 tools) and
// window sizes. TILE_PROPS_SCALE=N runs N times as many (the heavy run).
const PROP_SCALE = Math.max(1, Number(process.env.TILE_PROPS_SCALE) || 1);
function propRandom(seed) {
  let s = seed >>> 0;
  return () => {
    s = (Math.imul(s, 1103515245) + 12345) >>> 0;
    return s / 4294967296;
  };
}
function propTree(rnd, opts = {}) {
  for (;;) {
    let n = 0;
    const chats = opts.chats ?? 1 + Math.floor(rnd() * 3);
    const tools = opts.tools ?? Math.floor(rnd() * 7);
    const leaves = [];
    for (let i = 0; i < chats; i++) leaves.push({ type: "leaf", id: "c" + n++, botId: "bot" + i });
    for (let i = 0; i < tools; i++) leaves.push({ type: "leaf", id: "t" + n++, kind: ["terminal", "files", "preview", "webview"][i % 4], podId: "p" });
    for (let i = leaves.length - 1; i > 0; i--) {
      const j = Math.floor(rnd() * (i + 1));
      [leaves[i], leaves[j]] = [leaves[j], leaves[i]];
    }
    const pick = [0.15, 0.2, 0.3, 0.5, 0.7, 0.8, 0.85];
    const build = (arr) => {
      if (arr.length === 1) return arr[0];
      const k = 1 + Math.floor(rnd() * (arr.length - 1));
      const ratio = rnd() < 0.5 ? pick[Math.floor(rnd() * pick.length)] : 0.15 + rnd() * 0.7;
      return { type: "split", id: "s" + n++, dir: rnd() < 0.6 ? "vertical" : "horizontal", ratio, a: build(arr.slice(0, k)), b: build(arr.slice(k)) };
    };
    const depth = (t) => (t.type === "split" ? 1 + Math.max(depth(t.a), depth(t.b)) : 0);
    const tree = build(leaves);
    if (depth(tree) <= 5) return tree;
  }
}
// Each leaf's box { x, y, w, h, tool } as drawn from `node` in a w x h grid
// (written here apart from tiles.js).
function propBoxes(node, w, h, x = 0, y = 0, out = new Map()) {
  if (node.type === "leaf") {
    out.set(node.id, { x, y, w, h, tool: Boolean(node.kind) && node.kind !== "chat" });
    return out;
  }
  const r = Math.min(0.85, Math.max(0.15, node.ratio));
  if (node.dir === "vertical") {
    const av = Math.max(0, h - 6);
    propBoxes(node.a, w, av * r, x, y, out);
    propBoxes(node.b, w, av * (1 - r), x, y + av * r + 6, out);
  } else {
    const av = Math.max(0, w - 6);
    propBoxes(node.a, av * r, h, x, y, out);
    propBoxes(node.b, av * (1 - r), h, x + av * r + 6, y, out);
  }
  return out;
}
const propSplits = (n, out = new Map()) => {
  if (n.type === "split") {
    out.set(n.id, n);
    propSplits(n.a, out);
    propSplits(n.b, out);
  }
  return out;
};
// An independent answer to "can `node`, `h` high, give every tool 180 px and
// every chat its limit with each stacked ratio in 0.15..0.85?": the least such
// height found by bisection on an interval test of each split's ratios.
function propLeastHeight(node, limits, memo = new Map()) {
  if (memo.has(node)) return memo.get(node);
  let v;
  if (node.type === "leaf") v = node.kind ? 180 : limits.get(node.id);
  else {
    const a = propLeastHeight(node.a, limits, memo), b = propLeastHeight(node.b, limits, memo);
    if (node.dir === "horizontal") v = Math.max(a, b);
    else {
      const fits = (h) => {
        const av = h - 6;
        if (av <= 0) return a <= 0 && b <= 0;
        return Math.max(0.15, a / av) <= Math.min(0.85, 1 - b / av) + 1e-12;
      };
      let lo = 0, hi = 1e5;
      for (let i = 0; i < 80; i++) {
        const m = (lo + hi) / 2;
        if (fits(m)) hi = m;
        else lo = m;
      }
      v = hi;
    }
  }
  memo.set(node, v);
  return v;
}
const propLimits = (tree, gh) => {
  const out = new Map();
  for (const [id, b] of propBoxes(tree, 1000, gh)) if (!b.tool) out.set(id, Math.min(b.h, 200));
  return out;
};
const PROP_SIZES = [[1280, 720], [1366, 768], [1440, 900], [1920, 1080], [1024, 600], [2560, 1440], [800, 1280], [1100, 500]];

test("the height fit: wide means every tool has 200 x 180, a chat keeps its limit, tucked by height means no ratios could fit", () => {
  const rnd = propRandom(17);
  let wide = 0, heightTucked = 0, moved = 0;
  for (let t = 0; t < 400 * PROP_SCALE; t++) {
    const tree = propTree(rnd);
    const snap = JSON.stringify(tree);
    for (const [vw, vh] of PROP_SIZES) {
      for (const sb of [true, false]) {
        const mode = T.tileLayoutMode(tree, vw, sb, vh);
        const gw = T.workspaceShellPx(vw, sb), gh = T.workspaceGridHeightPx(vh);
        const fit = T.fitTileTreeHeights(tree, gh);
        const stored = propBoxes(tree, gw, gh), drawn = propBoxes(fit, gw, gh);
        const limits = propLimits(tree, gh);
        const where = `tree ${snap} at ${vw}x${vh} sidebar ${sb}`;
        // Widths and side by side splits are never touched.
        for (const [id, s] of propSplits(fit)) if (s.dir === "horizontal") assert.equal(s.ratio, propSplits(tree).get(id).ratio, where);
        for (const [id, b] of drawn) assert.ok(Math.abs(b.w - stored.get(id).w) < 1e-9 && Math.abs(b.x - stored.get(id).x) < 1e-9, where);
        // Stored ratios that give every tool its floor are drawn as stored.
        const storedFits = [...stored.values()].every((b) => !b.tool || b.h >= 180 - 1e-6);
        if (storedFits) assert.equal(fit, tree, "drawn as stored: " + where);
        else if (fit !== tree) moved++;
        // Idempotent.
        assert.equal(T.fitTileTreeHeights(fit, gh), fit, "idempotent: " + where);
        const least = propLeastHeight(tree, limits);
        if (fit !== tree) {
          // A drawn tree gives every tool 180 and takes no chat under its limit.
          for (const [id, b] of drawn) {
            if (b.tool) assert.ok(b.h >= 180 - 1e-6, `tool ${id} ${b.h}: ${where}`);
            else assert.ok(b.h >= limits.get(id) - 1e-6, `chat ${id} ${b.h} < ${limits.get(id)}: ${where}`);
          }
          // Each moved split moved as little as it could: back toward its
          // stored ratio by half a pixel, the side that shrinks cannot fit.
          const fitSplits = propSplits(fit);
          for (const [id, s] of propSplits(tree)) {
            const f = fitSplits.get(id);
            if (s.dir !== "vertical" || Math.abs(f.ratio - Math.min(0.85, Math.max(0.15, s.ratio))) < 1e-12) continue;
            const side = f.ratio < s.ratio ? f.b : f.a; // shrinks when moved back
            const ls = T.collectTileLeaves(side).map((l) => drawn.get(l.id));
            const h = Math.max(...ls.map((b) => b.y + b.h)) - Math.min(...ls.map((b) => b.y));
            assert.ok(propLeastHeight(side, limits) > h - 0.5 - 1e-6, `split ${id} moved more than needed: ${where}`);
          }
        }
        // The mode by height agrees with the independent search.
        const byWidth = T.toolTilesTooNarrow(tree, gw) || (T.collectChatTileLeaves(tree).length > 0 && T.toolTilesSqueezeChats(tree, gw));
        const hasTools = T.collectToolTileLeaves(tree).length > 0;
        if (mode === "wide") {
          wide++;
          for (const [id, b] of drawn) if (b.tool) assert.ok(b.w >= 199.5 && b.h >= 180 - 1e-6, `wide, tool ${id} ${b.w} x ${b.h}: ${where}`);
        }
        if (mode === "tucked" && !byWidth) {
          heightTucked++;
          assert.ok(least > gh - 1e-6, `tucked by height, yet ratios fit (${least} <= ${gh}): ${where}`);
        }
        if (mode !== "narrow" && hasTools && !byWidth && least < gh - 1e-6) assert.equal(mode, "wide", where);
      }
    }
    assert.equal(JSON.stringify(tree), snap, "the stored tree is never changed");
  }
  assert.ok(wide > 1000 && heightTucked > 100 && moved > 100, `cases: ${wide} wide, ${heightTucked} tucked by height, ${moved} moved`);
});

test("the height fit is continuous in the window's height and the mode changes at most once", () => {
  const rnd = propRandom(29);
  const edges = (boxes) => {
    const out = new Map();
    for (const [id, b] of boxes) out.set(id, [b.y, b.y + b.h]);
    return out;
  };
  let worst = 0;
  for (let t = 0; t < 60 * PROP_SCALE; t++) {
    const tree = propTree(rnd, { tools: 1 + Math.floor(rnd() * 6) });
    const vw = 1440 + Math.floor(rnd() * 1200);
    let prev = null, prevMode = null, changes = 0;
    for (let vh = 300; vh <= 1700; vh++) {
      const mode = T.tileLayoutMode(tree, vw, false, vh);
      if (prevMode && mode !== prevMode) {
        changes++;
        assert.equal(prevMode + ">" + mode, "tucked>wide", `at ${vh}: ${JSON.stringify(tree)}`);
      }
      const gh = T.workspaceGridHeightPx(vh);
      const cur = mode === "wide" ? edges(propBoxes(T.fitTileTreeHeights(tree, gh), vw, gh)) : null;
      if (cur && prev) {
        for (const [id, [y0, y1]] of cur) {
          const d = Math.max(Math.abs(y0 - prev.get(id)[0]), Math.abs(y1 - prev.get(id)[1]));
          worst = Math.max(worst, d);
          assert.ok(d <= 2, `an edge of ${id} moved ${d} px from ${vh - 1} to ${vh}: ${JSON.stringify(tree)}`);
        }
      }
      prev = cur;
      prevMode = mode;
    }
    assert.ok(changes <= 1);
  }
  assert.ok(worst > 0.5, "the scan saw tiles move: " + worst);
});

test("with no tool tiles the height changes nothing", () => {
  const rnd = propRandom(41);
  for (let t = 0; t < 300 * PROP_SCALE; t++) {
    const tree = propTree(rnd, { tools: 0 });
    for (const [vw, vh] of PROP_SIZES) {
      assert.equal(T.fitTileTreeHeights(tree, T.workspaceGridHeightPx(vh)), tree);
      for (const sb of [true, false]) assert.equal(T.tileLayoutMode(tree, vw, sb, vh), T.tileLayoutMode(tree, vw, sb));
    }
  }
});

test("the fit's worked case: a terminal over a short chat over Files moves smoothly", () => {
  // X 0.7: terminal T1 over Y 0.15 (chat C over Files T2), 1440 wide. The
  // chat keeps its stored height (under 200) and Files gets exactly 180.
  const tree = split("X", "vertical", 0.7, { type: "leaf", id: "T1", kind: "terminal", podId: "p" },
    split("Y", "vertical", 0.15, leaf("C", "bot-c"), { type: "leaf", id: "T2", kind: "files", podId: "p" }));
  const at = (vh) => {
    const gh = T.workspaceGridHeightPx(vh);
    const b = propBoxes(T.fitTileTreeHeights(tree, gh), 1440, gh);
    return Object.fromEntries([...b].map(([id, v]) => [id, v.h]));
  };
  const a = at(782), b = at(781);
  for (const id of ["T1", "C", "T2"]) assert.ok(Math.abs(a[id] - b[id]) < 1.5, `${id}: ${a[id]} -> ${b[id]}`);
  assert.ok(Math.abs(b.T2 - 180) < 1e-6, "Files at its floor: " + b.T2);
  const storedC = propBoxes(tree, 1440, T.workspaceGridHeightPx(781)).get("C").h;
  // The chat is not grown beyond what the 0.85 bound forces (Files may take
  // only 85% of Y: 180 / 0.85 for Y, so 31.8 px for the chat, stored 31.6).
  assert.ok(storedC < 180 * 0.15 / 0.85 && Math.abs(b.C - 180 * 0.15 / 0.85) < 1e-6, `the chat: ${b.C} (stored ${storedC})`);
  // The mode asks for the floor itself, as the fit gives it: two tools
  // stacked beside a chat need a 366 px grid (180 + 6 + 180); at 365 each
  // would be 179.5 px, which no ratio within the bounds lifts, so they tuck
  // (the drawn tree is never left wide with a tool under 180).
  const twoTools = split("o", "horizontal", 0.6, leaf("c2", "bot-c"), split("w", "vertical", 0.5,
    { type: "leaf", id: "w1", kind: "terminal", podId: "p" }, { type: "leaf", id: "w2", kind: "files", podId: "p" }));
  assert.equal(T.tileLayoutMode(twoTools, 1440, false, 52 + 365), "tucked", "179.5 px each");
  assert.equal(T.tileLayoutMode(twoTools, 1440, false, 52 + 366), "wide", "180 px each");
  // Taller, with Files over its floor as stored, nothing moves.
  assert.equal(T.fitTileTreeHeights(tree, T.workspaceGridHeightPx(900)), tree);
  assert.equal(T.tileLayoutMode(tree, 1440, false, 781), "wide");
});

test("Restore into an empty workspace picks a grid whose tiles keep the floors when one exists", () => {
  const names = (n) => Array.from({ length: n }, (_, i) => "v" + i);
  // 16 views at 1280x720 (sidebar closed): 6 x 3 (208 x 218), not 4 x 4 (163 high).
  // 25 at 1440x900: 7 x 4 (200 x 207), not 5 x 5.
  for (const [vw, vh, n, cols] of [[1280, 720, 16, 6], [1440, 900, 25, 7]]) {
    const w = T.workspaceShellPx(vw, false), h = T.workspaceGridHeightPx(vh);
    assert.equal(T.restoreGridColumns(n, w, h), cols, `${n} at ${vw}x${vh}`);
    const r = T.restoreViewTiles(null, "", "p", names(n), "right", { width: w, height: h });
    assert.equal(T.tileLayoutMode(r.root, vw, false, vh), "wide", `${n} at ${vw}x${vh}`);
  }
  // Wherever some column count keeps every tile at 200 x 180, the one picked
  // does (a grid built here as balanced rows of balanced tiles).
  const bal = (items, dir) => {
    if (items.length === 1) return items[0];
    const half = Math.ceil(items.length / 2);
    return { type: "split", id: "g" + Math.random(), dir, ratio: half / items.length, a: bal(items.slice(0, half), dir), b: bal(items.slice(half), dir) };
  };
  const grid = (n, c) => {
    const leaves = names(n).map((v) => ({ type: "leaf", id: v, kind: "webview", podId: "p", view: v }));
    const rows = [];
    for (let i = 0; i < n; i += c) rows.push(bal(leaves.slice(i, i + c), "horizontal"));
    return bal(rows, "vertical");
  };
  const fits = (tree, w, h) => [...propBoxes(tree, w, h).values()].every((b) => b.w >= 199.5 && b.h >= 180 - 1e-6);
  let rescued = 0;
  for (const [vw, vh] of [[1280, 720], [1366, 768], [1440, 900], [1920, 1080], [2560, 1440], [1024, 1366]]) {
    for (const sb of [true, false]) {
      const w = T.workspaceShellPx(vw, sb), h = T.workspaceGridHeightPx(vh);
      for (let n = 2; n <= 40; n++) {
        const any = Array.from({ length: n }, (_, i) => i + 1).some((c) => fits(grid(n, c), w, h));
        const picked = T.restoreGridColumns(n, w, h);
        assert.equal(fits(grid(n, picked), w, h), any, `${n} views at ${vw}x${vh} sidebar ${sb}: ${picked} columns`);
        if (any && !fits(grid(n, (() => { let best = 1, bs = -Infinity; for (let c = 1; c <= n; c++) { const rows = Math.ceil(n / c); const s = Math.min((w - (c - 1) * 6) / c / 320, (h - (rows - 1) * 6) / rows / 240); if (s > bs + 1e-9) { bs = s; best = c; } } return best; })()), w, h)) rescued++;
      }
    }
  }
  assert.ok(rescued > 5, "cases the floors decide: " + rescued);
  // Exactly at the height floor: five views in 1229 x 366 make two rows of
  // 180 px (3 columns); that counts as fitting.
  assert.equal(T.restoreGridColumns(5, 1229, 366), 3);
});

// ---- Dragging a divider in a fitted layout -----------------------------------
// The app's drag (setupChatTileResizers) modelled with tiles.js: each pointer
// move starts from the drawn tree (fitTileTreeHeights of the stored one) and
// asks tileSplitDragRatio with the app's rule (still wide, and the whole tree
// drawn as stored); a move that changes the split (by a millionth or more)
// stores the result, any other stores nothing. The pointer moves one pixel at
// a time.
function propSplitRect(node, id, x, y, w, h) {
  if (!node || node.type !== "split") return null;
  if (node.id === id) return { x, y, w, h };
  const r = Math.min(0.85, Math.max(0.15, node.ratio));
  if (node.dir === "vertical") {
    const av = Math.max(0, h - 6);
    return propSplitRect(node.a, id, x, y, w, av * r) || propSplitRect(node.b, id, x, y + av * r + 6, w, av * (1 - r));
  }
  const av = Math.max(0, w - 6);
  return propSplitRect(node.a, id, x, y, av * r, h) || propSplitRect(node.b, id, x + av * r + 6, y, av * (1 - r), h);
}
function propDrag(root, vw, vh, id, sign, span, onStep) {
  const gw = T.workspaceShellPx(vw, false), gh = T.workspaceGridHeightPx(vh);
  const allowed = (t) => T.tileLayoutMode(t, vw, false, vh) === "wide" && T.tileTreeShownAsStored(t, gh);
  let state = root; // pointerdown stores nothing
  const drawn0 = T.fitTileTreeHeights(root, gh);
  const s0 = T.findTileSplitById(drawn0, id);
  const rect0 = propSplitRect(drawn0, id, 0, 0, gw, gh);
  const vertical = s0.dir === "vertical";
  const len0 = (vertical ? rect0.h : rect0.w) - 6;
  const start = (vertical ? rect0.y : rect0.x) + len0 * s0.ratio + 3;
  for (let k = 1; k <= span; k++) {
    const p = start + sign * k;
    const before = T.fitTileTreeHeights(state, gh); // what is drawn
    const rc = propSplitRect(before, id, 0, 0, gw, gh); // the split's drawn box
    const raw = (p - (vertical ? rc.y : rc.x) - 3) / Math.max(1, (vertical ? rc.h : rc.w) - 6);
    const ratio = T.tileSplitDragRatio(before, id, raw, allowed);
    if (ratio !== null && Math.abs(ratio - T.findTileSplitById(before, id).ratio) >= 1e-6) state = T.setTileSplitRatio(before, id, ratio);
    onStep({ before, state, shown: T.fitTileTreeHeights(state, gh), raw: T.clampTileRatio(raw), allowed, gh });
  }
  return state;
}

test("a drag in a fitted layout works on what is drawn: the divider follows, nothing else moves, release stores what is shown", () => {
  // The checker's tree: R 0.7 [chat D, X 0.5 [chat C, files T2]] at 1440x652
  // is drawn D 322, C 86, T2 180.
  const tree = split("R", "vertical", 0.7, leaf("D", "bot-d"), split("X", "vertical", 0.5, leaf("C", "bot-c"), { type: "leaf", id: "T2", kind: "files", podId: "p" }));
  const ratioOf = (t, id) => T.findTileSplitById(t, id).ratio;
  const drawnR = ratioOf(T.fitTileTreeHeights(tree, 600), "R");
  const drawnX = ratioOf(T.fitTileTreeHeights(tree, 600), "X");
  // X up 200 px: X follows (to its 0.15 bound), R stays where it is drawn.
  let end = propDrag(tree, 1440, 652, "X", -1, 200, ({ state }) => assert.equal(ratioOf(state, "R"), drawnR, "R never moves"));
  assert.equal(ratioOf(end, "X"), 0.15);
  assert.ok(T.tileTreeShownAsStored(end, 600), "release stores what is shown");
  // R up 100 px: R follows, X keeps its drawn ratio, so T2 keeps its 180 px and C grows.
  end = propDrag(tree, 1440, 652, "R", -1, 100, ({ state }) => assert.equal(ratioOf(state, "X"), drawnX, "X never moves"));
  const rect = propBoxes(end, 1440, 600);
  assert.ok(rect.get("T2").h > 180 && rect.get("C").h > 86, JSON.stringify([...rect]));
  assert.ok(Math.abs(ratioOf(end, "R") - (drawnR - 100 / 594)) < 1e-9, "R under the pointer: " + ratioOf(end, "R"));
  // X down and R down: T2 is at its floor, so neither may move (no room),
  // and the stored tree stays as it was (the same object: nothing stored).
  for (const id of ["X", "R"]) {
    end = propDrag(tree, 1440, 652, id, 1, 50, () => {});
    assert.equal(end, tree, id + " down: refused, nothing stored");
  }
  // A click (no move) stores nothing either.
  assert.equal(propDrag(tree, 1440, 652, "X", 1, 0, () => {}), tree);
  // A strip stored at 0.85 under a chat at 1920x1080: drawn at 180, it drags
  // up at once from where it is drawn and stops at the floor going down.
  const strip = split("v", "vertical", 0.85, leaf("a", "bot-a"), { type: "leaf", id: "t", kind: "terminal", podId: "p" });
  const g = T.workspaceGridHeightPx(1080);
  end = propDrag(strip, 1920, 1080, "v", -1, 60, () => {});
  assert.ok(Math.abs(propBoxes(end, 1920, g).get("t").h - 240) < 1e-6, "60 px up: 240 px");
  end = propDrag(end, 1920, 1080, "v", 1, 100, () => {});
  assert.ok(Math.abs(propBoxes(end, 1920, g).get("t").h - 180) < 1e-6, "back down: stops at 180 px");
});

test("drags over random fitted layouts: no other divider moves, the dragged one follows wherever it legally can", () => {
  const rnd = propRandom(53);
  let drags = 0, fitted = 0, steps = 0, followed = 0, edged = 0, unmoved = 0;
  for (let t = 0; t < 50 * PROP_SCALE; t++) {
    const tree = propTree(rnd, { tools: 1 + Math.floor(rnd() * 5) });
    const vw = 1600 + Math.floor(rnd() * 900), vh = 500 + Math.floor(rnd() * 700);
    if (T.tileLayoutMode(tree, vw, false, vh) !== "wide") continue;
    const gh = T.workspaceGridHeightPx(vh);
    const drawn = T.fitTileTreeHeights(tree, gh);
    if (drawn !== tree) fitted++;
    for (const id of propSplits(tree).keys()) {
      for (const sign of [-1, 1]) {
        drags++;
        const where = `${JSON.stringify(tree)} at ${vw}x${vh}, ${id} ${sign}`;
        let moved = false;
        const end = propDrag(tree, vw, vh, id, sign, 80, ({ before, state, shown, raw, allowed }) => {
          steps++;
          if (state !== tree) moved = true;
          else assert.ok(!moved, "a stored move is never undone into the old tree");
          for (const [sid, s] of propSplits(drawn)) if (sid !== id) assert.equal(propSplits(shown).get(sid).ratio, s.ratio, `split ${sid} moved: ${where}`);
          if (moved) assert.ok(T.tileTreeShownAsStored(state, gh), "drawn as stored: " + where);
          const r = T.findTileSplitById(shown, id).ratio;
          if (allowed(T.setTileSplitRatio(before, id, raw))) {
            followed++;
            assert.ok(Math.abs(r - raw) < 1e-9, `the divider left the pointer: ${r} vs ${raw}: ${where}`);
          } else {
            // Frozen only at the edge: a step further toward the pointer is not allowed.
            edged++;
            const towards = raw > r ? 1 : -1;
            for (const d of [2e-4, 1e-3, 5e-3]) {
              const further = r + towards * d;
              if ((towards > 0 && further > raw) || (towards < 0 && further < raw)) break;
              assert.ok(!allowed(T.setTileSplitRatio(shown, id, further)), `room left at ${further} (stopped at ${r}): ${where}`);
            }
          }
        });
        if (moved) assert.ok(T.tileTreeShownAsStored(end, gh), "release stores what is shown: " + where);
        else { assert.equal(end, tree, "no move stored: the stored tree as it was: " + where); unmoved++; }
      }
    }
  }
  assert.ok(fitted > 10 && followed > 1000 && edged > 100 && unmoved > 5, `${drags} drags (${fitted} fitted trees): ${followed} followed, ${edged} at an edge, ${unmoved} refused throughout`);
});

test("a chat beside a tool in a short row grows with the row; the fit gives it nothing beyond", () => {
  // R 0.8 [chat D, H side by side [files T, chat C]] in a 600 px grid: the row
  // is stored at 118.8 px; T needs 180, so the row (and C in it) is 180.
  const tree = split("R", "vertical", 0.8, leaf("D", "bot-d"), split("H", "horizontal", 0.5, { type: "leaf", id: "T", kind: "files", podId: "p" }, leaf("C", "bot-c")));
  const stored = propBoxes(tree, 1440, 600), drawn = propBoxes(T.fitTileTreeHeights(tree, 600), 1440, 600);
  assert.ok(Math.abs(stored.get("C").h - 118.8) < 1e-9);
  assert.ok(Math.abs(drawn.get("C").h - 180) < 1e-6 && Math.abs(drawn.get("T").h - 180) < 1e-6, "the row at the tool's floor");
  assert.ok(Math.abs(drawn.get("D").h - (594 - 180)) < 1e-6, "the chat above gives up only that");
});

test("a drag ratio: the target when allowed, else the edge on the way, never a move from a disallowed start", () => {
  const tree = split("s", "vertical", 0.5, leaf("a", "bot-a"), leaf("b", "bot-b"));
  const upTo = (max) => (t) => T.findTileSplitById(t, "s").ratio <= max + 1e-12;
  assert.equal(T.tileSplitDragRatio(tree, "s", 0.6, upTo(0.7)), 0.6);
  assert.ok(Math.abs(T.tileSplitDragRatio(tree, "s", 0.8, upTo(0.7)) - 0.7) < 1e-9, "stops at the edge");
  assert.equal(T.tileSplitDragRatio(tree, "s", 0.95, () => true), 0.85, "the ratio bounds clamp");
  assert.equal(T.tileSplitDragRatio(tree, "s", 0.8, upTo(0.4)), null, "the current ratio is not allowed: no move");
  assert.equal(T.tileSplitDragRatio(tree, "nope", 0.8, () => true), null);
});

test("a leaf's box takes off each resizer between it and the grid's edges", () => {
  const tree = split("s1", "horizontal", 0.5, leaf("a", "bot-a"), split("s2", "vertical", 0.25, leaf("b", "bot-b"), leaf("c", "bot-c")));
  assert.equal(T.TILE_RESIZER_PX, 6);
  assert.deepEqual(T.tileLeafBoxPx(tree, "a", 1006, 606), { width: 500, height: 606 });
  assert.deepEqual(T.tileLeafBoxPx(tree, "b", 1006, 606), { width: 500, height: 150 });
  assert.deepEqual(T.tileLeafBoxPx(tree, "c", 1006, 606), { width: 500, height: 450 });
  assert.deepEqual(T.tileLeafBoxPx(leaf("a", "bot-a"), "a", 800, 600), { width: 800, height: 600 }, "a lone leaf is the grid");
  assert.equal(T.tileLeafBoxPx(tree, "nope", 1006, 606), null);
});

test("Restore views goes beside another tile when beside the focused one would tuck a wide layout", () => {
  const chat = leaf("c", "b", { podId: "p" });
  const files = { type: "leaf", id: "f", kind: "files", podId: "p" };
  const root = split("s", "horizontal", 0.7, chat, files);
  const names = (n) => Array.from({ length: n }, (_, i) => "v" + i);
  const placed = (focusedId, n, vw = 1280, open = true, vh = 720, r = root) => {
    const at = T.restoreViewsPlacement(r, focusedId, "p", names(n), vw, open, vh);
    const out = T.restoreViewTiles(r, at.anchorId, "p", names(n), at.zone, at.box).root;
    return { at, mode: T.tileLayoutMode(out, vw, open, vh) };
  };
  assert.equal(T.tileLayoutMode(root, 1280, true, 720), "wide");
  // Focus on Files (279 px wide): three views below it would tuck the tools;
  // beside the chat (689 px) they fit, so they go there.
  const r3 = placed("f", 3);
  assert.equal(r3.at.anchorId, "c");
  assert.equal(r3.mode, "wide");
  // Two views fit below Files itself: the focused tile stays the first choice.
  const r2 = placed("f", 2);
  assert.equal(r2.at.anchorId, "f");
  assert.equal(r2.mode, "wide");
  assert.equal(placed("c", 3).at.anchorId, "c", "focus on the chat: beside it");
  // Nothing keeps four views wide here: beside the focused tile all the same (they tuck).
  const r4 = placed("f", 4);
  assert.equal(r4.at.anchorId, "f");
  assert.equal(r4.mode, "tucked");
  // A layout already tucked is not searched: the focused tile.
  const tucked = split("s", "horizontal", 0.25, chat, files);
  assert.equal(T.tileLayoutMode(tucked, 1280, true, 720), "tucked");
  assert.equal(placed("f", 1, 1280, true, 720, tucked).at.anchorId, "f");
  // The focused tile's size on screen, when given, decides its side.
  assert.equal(T.restoreViewsPlacement(root, "f", "p", names(1), 1280, true, 720, { width: 600, height: 300 }).zone, "right");
  // An empty workspace: the grid's own box.
  const empty = T.restoreViewsPlacement(null, "", "p", names(3), 1440, false, 900);
  assert.deepEqual(empty, { anchorId: "", zone: "right", box: { width: 1440, height: 848 } });
  // The dry runs leave the id counter alone: the next new node id is the same.
  const before = T.nextTileNodeId("x").split("-")[1];
  T.restoreViewsPlacement(root, "f", "p", names(3), 1280, true, 720);
  assert.equal(Number(T.nextTileNodeId("x").split("-")[1]), Number(before) + 1);
});

// ---- A Files tile's previewed file (backlog #104) ---------------------------

const filesLeaf = (id, podId, extra = {}) => ({ type: "leaf", id, kind: "files", podId, ...extra });

test("a Files leaf's previewed file survives the stored layout's round trip", () => {
  const root = split("s", "horizontal", 0.5, leaf("c", "bot-a", { podId: "p1" }), filesLeaf("f1", "p1", { file: { podId: "p1", path: "/workspace/notes/a.md" } }));
  const back = T.sanitizeTileTreeFromJSON(JSON.parse(JSON.stringify(root)));
  assert.deepEqual(back.b.file, { podId: "p1", path: "/workspace/notes/a.md" });
  assert.equal(T.filesTilePreviewPath(back.b, "p1"), "/workspace/notes/a.md");
  // Only the path and its Pod are kept, nothing else that rode along.
  const extra = T.sanitizeTileTreeFromJSON(filesLeaf("f2", "p1", { file: { podId: "p1", path: "/workspace/a.md", content: "secret" } }));
  assert.deepEqual(Object.keys(extra.file).sort(), ["path", "podId"]);
});

test("layouts stored without a previewed file load unchanged (and strip legacy follow)", () => {
  const back = T.sanitizeTileTreeFromJSON(filesLeaf("f1", "p1", { follow: true }));
  assert.deepEqual(back, { type: "leaf", id: "f1", kind: "files", podId: "p1" });
  assert.equal(T.filesTilePreviewPath(back, "p1"), "");
});

test("only Files leaves keep a previewed file, and only a clean path", () => {
  assert.equal(T.sanitizeTileTreeFromJSON(term("t1", "p1", { file: { podId: "p1", path: "/workspace/a.md" } })).file, undefined);
  for (const bad of [
    null, "x", [], { podId: "", path: "/workspace/a.md" }, { podId: "p1" }, { podId: "p1", path: "" },
    { podId: "p1", path: "/etc/passwd" }, { podId: "p1", path: "/workspace" }, { podId: "p1", path: "/workspace/" },
    { podId: "p1", path: "/workspace/../etc/passwd" }, { podId: "p1", path: "/workspace/a/./b" },
    { podId: "p1", path: "/workspace//a" }, { podId: "p1", path: "/workspace/dir/" }, { podId: "p1", path: "/workspace/a\nb" },
    { podId: "p1", path: "/workspace/" + "x".repeat(T.MAX_FILES_TILE_PREVIEW_PATH) },
  ]) {
    const back = T.sanitizeTileTreeFromJSON(filesLeaf("f1", "p1", { file: bad }));
    assert.ok(back, "a bad file never drops the tile itself");
    assert.equal(back.file, undefined, JSON.stringify(bad));
  }
});

test("a previewed file is never opened against another Pod", () => {
  const f = T.sanitizeTileTreeFromJSON(filesLeaf("f1", "p2", { follow: true, file: { podId: "p1", path: "/workspace/a.md" } }));
  assert.equal(T.filesTilePreviewPath(f, "p2"), "", "the tile shows p2: p1's path is not for it");
  assert.equal(T.filesTilePreviewPath(f, "p1"), "/workspace/a.md");
  assert.equal(T.filesTilePreviewPath(f, ""), "");
  assert.equal(T.filesTilePreviewPath(term("t1", "p1", { file: { podId: "p1", path: "/workspace/a.md" } }), "p1"), "", "not a Files leaf");
});

test("nextFilesTilePreview: open, close, and another Pod's view", () => {
  const a = { podId: "p1", path: "/workspace/a.md" };
  assert.deepEqual(T.nextFilesTilePreview(undefined, "p1", "/workspace/a.md"), a, "opening stores the file");
  assert.equal(T.nextFilesTilePreview(a, "p1", "/workspace/a.md"), a, "the same file: unchanged");
  assert.deepEqual(T.nextFilesTilePreview(a, "p1", "/workspace/b.md"), { podId: "p1", path: "/workspace/b.md" });
  assert.deepEqual(T.nextFilesTilePreview(a, "p2", "/workspace/c.md"), { podId: "p2", path: "/workspace/c.md" }, "a file opened for another Pod replaces it");
  assert.equal(T.nextFilesTilePreview(a, "p1", ""), null, "closing the file forgets it");
  assert.equal(T.nextFilesTilePreview(a, "p2", ""), a, "another Pod's view with no file keeps it");
  assert.equal(T.nextFilesTilePreview(undefined, "p1", ""), null);
  assert.equal(T.nextFilesTilePreview(a, "p1", "/etc/passwd"), null, "a path outside /workspace is not stored");
});

test("a previewed file goes with its Pod; moves and reconciles keep it otherwise", () => {
  const file = { podId: "p1", path: "/workspace/a.md" };
  const pinned = filesLeaf("f1", "p1", { file });
  assert.equal(T.reconcileToolTileLeaf(pinned, { podExists: (id) => id === "p1" }), pinned, "unchanged leaf kept as is");
  const deadFile = filesLeaf("f2", "p2", { file });
  const dropped = T.reconcileToolTileLeaf(deadFile, { podExists: (id) => id === "p2" });
  assert.equal(dropped.podId, "p2");
  assert.equal(dropped.file, undefined, "p1 is gone: its file goes too");
  const otherPod = filesLeaf("f3", "p2", { file });
  const kept = T.reconcileToolTileLeaf(otherPod, { podExists: () => true });
  assert.deepEqual(kept.file, file, "p1 still exists: kept while the tile shows p2");
  // Dragging the tile elsewhere keeps the leaf, file and all.
  const root = split("s", "horizontal", 0.5, leaf("c", "bot-a", { podId: "p1" }), pinned);
  const res = T.applyToolTileDrop(root, "c", "c", "left", { tileId: "f1" });
  const after = T.collectToolTileLeaves(res.root, "files")[0];
  assert.deepEqual(after.file, file);
});

// #130: a second Files tile at 1600-1920 px must not tuck every tool away.
test("toolTilePlacement keeps a wide layout wide when the new tool fits elsewhere", () => {
  const tool = (id, kind) => ({ type: "leaf", id, kind, podId: "p" });
  const root = split("s1", "horizontal", 0.5, leaf("c", "bot-a", { podId: "p" }), split("s2", "horizontal", 0.5, tool("t", "terminal"), tool("f", "files")));
  const item = { kind: "files", podId: "p" };
  for (const vw of [1600, 1920]) {
    assert.equal(T.tileLayoutMode(root, vw, true, 1000), "wide");
    // The old placement: a Files tile reported as wide as the grid (or not on
    // screen) is split side by side, two ~160 px tiles that tuck every tool.
    const old = T.applyToolTileDrop(root, "c", "f", "right", item);
    assert.equal(T.tileLayoutMode(old.root, vw, true, 1000), "tucked", `old placement at ${vw}`);
    for (const box of [null, { width: 0, height: 0 }, { width: 1400, height: 900 }]) {
      const at = T.toolTilePlacement(root, "f", item, vw, true, 1000, box);
      const res = T.applyToolTileDrop(root, "c", at.anchorId, at.zone, item);
      assert.equal(res.changed, true);
      assert.equal(T.tileLayoutMode(res.root, vw, true, 1000), "wide", `${vw} ${JSON.stringify(box)} -> ${JSON.stringify(at)}`);
    }
  }
  // A tall anchor still goes below, and a wide one with room to the right.
  assert.deepEqual(T.toolTilePlacement(root, "f", item, 1600, true, 1000), { anchorId: "f", zone: "bottom" });
  const roomy = split("s1", "horizontal", 0.5, leaf("c", "bot-a"), tool("f", "files"));
  assert.deepEqual(T.toolTilePlacement(roomy, "f", item, 2400, false, 700, { width: 1200, height: 648 }), { anchorId: "f", zone: "right" });
  // When nothing keeps it wide, the first choice all the same.
  const cramped = split("s1", "horizontal", 0.5, leaf("c", "bot-a"), tool("f", "files"));
  const at = T.toolTilePlacement(cramped, "f", item, 1000, true, 420);
  assert.equal(at.anchorId, "f");
  // A dry run never advances the id counter.
  const before = T.nextTileNodeId("probe");
  T.toolTilePlacement(root, "f", item, 1600, true, 1000);
  const after = T.nextTileNodeId("probe");
  assert.equal(Number(after.split("-")[1]), Number(before.split("-")[1]) + 1);
});

// A drop that changes nothing wins only as the first choice: a Preview tile
// already open where a later candidate would put it is not "placed" there.
test("toolTilePlacement takes a no-op drop only as its first choice", () => {
  const tool = (id, kind) => ({ type: "leaf", id, kind, podId: "p" });
  const item = { kind: "preview", podId: "p" };
  for (let n = 0; n < 200; n++) {
    // Random trees of a chat and up to four tools, one of them the Pod's Preview.
    let root = leaf("c", "bot-a", { podId: "p" });
    const kinds = ["preview", "terminal", "files", "files"].slice(0, 1 + (n % 4));
    kinds.forEach((k, i) => {
      const dir = (n >> i) & 1 ? "horizontal" : "vertical";
      root = split(`s${i}`, dir, 0.5, root, tool(`${k}-${i}`, k));
    });
    for (const anchor of T.collectTileLeaves(root)) {
      for (const [vw, vh] of [[1600, 1000], [1920, 1080], [1280, 720], [1600, 700]]) {
        const at = T.toolTilePlacement(root, anchor.id, item, vw, true, vh);
        const res = T.applyToolTileDrop(root, "", at.anchorId, at.zone, item);
        if (res.changed || T.tileLayoutMode(root, vw, true, vh) !== "wide") continue;
        // A no-op is only ever the first choice (the anchor's preferred side).
        const box = T.tileLeafBoxPx(root, anchor.id, T.workspaceShellPx(vw, true), T.workspaceGridHeightPx(vh));
        assert.equal(at.anchorId, anchor.id, `no-op beside another tile: ${JSON.stringify(at)}`);
        assert.equal(at.zone, box.height > box.width ? "bottom" : "right", "no-op on the anchor's other side");
      }
    }
  }
});

// ---- One-shot tile arrangement algorithms -----------------------------------

function checkTreeInvariants(node, expectedLeaves) {
  const splitIds = new Set();
  const seen = [];
  const walk = (n) => {
    assert.ok(n && typeof n === "object");
    if (n.type === "leaf") {
      seen.push(n);
      return;
    }
    assert.equal(n.type, "split");
    assert.ok(n.dir === "horizontal" || n.dir === "vertical", `bad dir: ${n.dir}`);
    assert.ok(n.ratio >= T.CHAT_TILE_RATIO_MIN && n.ratio <= T.CHAT_TILE_RATIO_MAX, `ratio out of clamp: ${n.ratio}`);
    assert.ok(typeof n.id === "string" && n.id.length > 0 && !splitIds.has(n.id), `duplicate/empty split id: ${n.id}`);
    splitIds.add(n.id);
    assert.ok(n.a && n.b, "no single-child split");
    walk(n.a);
    walk(n.b);
  };
  walk(node);
  assert.equal(seen.length, expectedLeaves.length, "same leaf count");
  assert.deepEqual(new Set(seen.map((l) => l.id)), new Set(expectedLeaves.map((l) => l.id)), "same leaf ids, each once");
  for (const exp of expectedLeaves) {
    const got = seen.find((l) => l.id === exp.id);
    assert.equal(got, exp, `leaf ${exp.id} preserved with identity and all fields`);
  }
}

function unitRects(node, x = 0, y = 0, w = 1, h = 1, out = new Map()) {
  if (!node) return out;
  if (node.type === "leaf") {
    out.set(node.id, { x, y, w, h });
    return out;
  }
  const r = node.ratio;
  if (node.dir === "vertical") {
    unitRects(node.a, x, y, w, h * r, out);
    unitRects(node.b, x, y + h * r, w, h * (1 - r), out);
  } else {
    unitRects(node.a, x, y, w * r, h, out);
    unitRects(node.b, x + w * r, y, w * (1 - r), h, out);
  }
  return out;
}

test("TILE_ARRANGE_ALGORITHMS registry order and normalization", () => {
  assert.deepEqual(
    T.TILE_ARRANGE_ALGORITHMS.map((a) => [a.id, a.label]),
    [
      ["grid", "Grid"],
      ["columns", "Columns"],
      ["rows", "Rows"],
      ["main-stack", "Main + stack"],
    ]
  );
  assert.equal(T.DEFAULT_TILE_ARRANGE_ALGO, "grid");
  for (const algo of T.TILE_ARRANGE_ALGORITHMS) {
    assert.equal(T.normalizeTileArrangeAlgo(algo.id), algo.id);
    assert.deepEqual(T.tileArrangeAlgoInfo(algo.id), algo);
  }
  for (const bad of [undefined, null, "", "spiral", "GRID", 42, {}]) {
    assert.equal(T.normalizeTileArrangeAlgo(bad), "grid");
    assert.equal(T.tileArrangeAlgoInfo(bad).id, "grid");
  }
});

test("arrangeTileTree handles 0 and 1 tile trees", () => {
  assert.equal(T.arrangeTileTree(null, "grid"), null);
  assert.equal(T.arrangeTileTree(undefined, "columns"), null);
  const single = leaf("c1", "bot-a", { podId: "pod-1" });
  for (const id of ["grid", "columns", "rows", "main-stack", "unknown"]) {
    assert.equal(T.arrangeTileTree(single, id, { width: 1200, height: 800, focusedTileId: "c1" }), single);
  }
});

test("arrangeTileTree columns and rows produce equal shares and preserve visual order", () => {
  // Visual 2x2 built column-first: left col (a, c), right col (b, d).
  // Visual order (top-to-bottom, left-to-right) is [a, b, c, d].
  const a = leaf("a", "bot-a", { podId: "p1" });
  const b = { type: "leaf", id: "b", kind: "files", podId: "p1", file: { podId: "p1", path: "/workspace/README.md" } };
  const c = { type: "leaf", id: "c", kind: "terminal", podId: "p1" };
  const d = { type: "leaf", id: "d", kind: "webview", podId: "p1", view: "site" };
  const root = split("s1", "horizontal", 0.5, split("s2", "vertical", 0.5, a, c), split("s3", "vertical", 0.5, b, d));

  for (const algo of ["columns", "rows"]) {
    const out = T.arrangeTileTree(root, algo);
    checkTreeInvariants(out, [a, b, c, d]);
    assert.deepEqual(T.collectTileLeaves(out).map((l) => l.id), ["a", "b", "c", "d"]);
    const rects = unitRects(out);
    for (const id of ["a", "b", "c", "d"]) {
      const r = rects.get(id);
      if (algo === "columns") {
        near(r.w, 0.25, "equal column share");
        near(r.h, 1, "full height");
      } else {
        near(r.w, 1, "full width");
        near(r.h, 0.25, "equal row share");
      }
    }
  }

  // 3, 5, and 9 tiles: exact 1/n shares and all ratios within [0.15, 0.85].
  for (const count of [2, 3, 5, 9]) {
    const leaves = Array.from({ length: count }, (_, i) => leaf(`l${i}`, `bot-${i}`));
    let t = leaves[0];
    for (let i = 1; i < leaves.length; i++) t = split(`s${i}`, "horizontal", 0.5, t, leaves[i]);
    for (const algo of ["columns", "rows"]) {
      const out = T.arrangeTileTree(t, algo);
      checkTreeInvariants(out, leaves);
      const rects = unitRects(out);
      for (let i = 0; i < count; i++) {
        const r = rects.get(`l${i}`);
        near(algo === "columns" ? r.w : r.h, 1 / count, `${algo} n=${count} tile ${i}`);
      }
    }
  }
});

test("arrangeTileTree grid sizes rows and columns to the grid box and falls back cleanly", () => {
  const mkTree = (n) => {
    const leaves = Array.from({ length: n }, (_, i) => (i === n - 1 ? term(`t${i}`, "p1") : leaf(`c${i}`, `bot-${i}`, { podId: "p1" })));
    let r = leaves[0];
    for (let i = 1; i < leaves.length; i++) r = split(`s${i}`, "horizontal", 0.5, r, leaves[i]);
    return { root: r, leaves };
  };

  // 2 tiles: landscape -> 2 columns; portrait -> 2 rows.
  const two = mkTree(2);
  const twoWide = T.arrangeTileTree(two.root, "grid", { width: 1200, height: 800 });
  checkTreeInvariants(twoWide, two.leaves);
  assert.equal(twoWide.dir, "horizontal");
  const twoTall = T.arrangeTileTree(two.root, "grid", { width: 600, height: 1200 });
  checkTreeInvariants(twoTall, two.leaves);
  assert.equal(twoTall.dir, "vertical");

  // 3 tiles at 1200x800 -> 2x2 (top row 2, bottom row 1).
  const three = mkTree(3);
  const threeGrid = T.arrangeTileTree(three.root, "grid", { width: 1200, height: 800 });
  checkTreeInvariants(threeGrid, three.leaves);
  assert.equal(threeGrid.dir, "vertical");
  assert.equal(threeGrid.a.dir, "horizontal");
  assert.equal(threeGrid.b.type, "leaf");
  // Ultra-wide 3 tiles -> 3 columns in 1 row.
  const threeUltra = T.arrangeTileTree(three.root, "grid", { width: 1920, height: 500 });
  checkTreeInvariants(threeUltra, three.leaves);
  assert.equal(threeUltra.dir, "horizontal");

  // 5 tiles at 1312x848 -> 2 rows of 3 and 2.
  const five = mkTree(5);
  const fiveGrid = T.arrangeTileTree(five.root, "grid", { width: 1312, height: 848 });
  checkTreeInvariants(fiveGrid, five.leaves);
  assert.equal(fiveGrid.dir, "vertical");
  assert.equal(T.collectTileLeaves(fiveGrid.a).length, 3);
  assert.equal(T.collectTileLeaves(fiveGrid.b).length, 2);

  // 7 tiles with no box dimensions -> fallback ceil(sqrt(7)) = 3 cols -> balanced 3 rows [3, 2, 2].
  const seven = mkTree(7);
  const sevenGrid = T.arrangeTileTree(seven.root, "unknown-algo");
  checkTreeInvariants(sevenGrid, seven.leaves);
  assert.equal(sevenGrid.dir, "vertical");
  const rects7 = unitRects(sevenGrid);
  for (const l of seven.leaves) near(rects7.get(l.id).h, 1 / 3, "each row is 1/3 height");
});

test("arrangeTileTree main-stack puts focused chat on the left half and stacks the rest on the right", () => {
  const c1 = leaf("c1", "bot-a", { podId: "p1" });
  const c2 = leaf("c2", "bot-b", { podId: "p1" });
  const t1 = term("t1", "p1");
  const f1 = { type: "leaf", id: "f1", kind: "files", podId: "p1", file: { podId: "p1", path: "/workspace/x.txt" } };
  const root = split("s1", "horizontal", 0.5, split("s2", "vertical", 0.5, c1, t1), split("s3", "vertical", 0.5, c2, f1));

  // Focused chat c2 -> c2 on left half, [c1, t1, f1] stacked equally on right.
  const out = T.arrangeTileTree(root, "main-stack", { focusedTileId: "c2" });
  checkTreeInvariants(out, [c1, c2, t1, f1]);
  assert.equal(out.dir, "horizontal");
  near(out.ratio, 0.5);
  assert.equal(out.a, c2);
  assert.deepEqual(T.collectTileLeaves(out.b).map((l) => l.id), ["c1", "t1", "f1"]);
  const rects = unitRects(out);
  near(rects.get("c2").w, 0.5);
  near(rects.get("c2").h, 1);
  for (const id of ["c1", "t1", "f1"]) {
    near(rects.get(id).x, 0.5);
    near(rects.get(id).w, 0.5);
    near(rects.get(id).h, 1 / 3);
  }

  // Tool tile id as focusedTileId is not a chat leaf -> falls back to first tile in visual order (c1).
  const toolFocus = T.arrangeTileTree(root, "main-stack", { focusedTileId: "t1" });
  checkTreeInvariants(toolFocus, [c1, c2, t1, f1]);
  assert.equal(toolFocus.a, c1);
  assert.deepEqual(T.collectTileLeaves(toolFocus.b).map((l) => l.id), ["c2", "t1", "f1"]);

  // No focused chat tile (tool-only workspace) -> first tile in visual order is main.
  const toolsOnly = split("st", "horizontal", 0.5, t1, f1);
  const outTools = T.arrangeTileTree(toolsOnly, "main-stack", { focusedTileId: "" });
  checkTreeInvariants(outTools, [t1, f1]);
  assert.equal(outTools.dir, "horizontal");
  assert.equal(outTools.a, t1);
  assert.equal(outTools.b, f1);
});

test("arrangeTileTree grid stays wide for mixed chat+tool workspaces whenever any column count fits wide", () => {
  const files = (id) => ({ type: "leaf", id, kind: "files", podId: "p1" });
  const buildFrom = (leaves) => {
    let r = leaves[0];
    for (let i = 1; i < leaves.length; i++) r = split(`s${i}`, "horizontal", 0.5, r, leaves[i]);
    return r;
  };
  // Repro 1: 1440x900 with sidebar open -> #main = 1152x762 (vh=814); 5 tiles (2 chats + 3 tools).
  // 3x2 would give ~377px columns (< 380 chat floor) and tuck; Grid must pick 2x3 and stay wide.
  const fiveMixed = [leaf("c1", "bot-1", { podId: "p1" }), leaf("c2", "bot-2", { podId: "p1" }), files("f1"), term("t1", "p1"), files("f2")];
  const grid5 = T.arrangeTileTree(buildFrom(fiveMixed), "grid", { width: 1152, height: 762 });
  checkTreeInvariants(grid5, fiveMixed);
  assert.equal(T.tileLayoutMode(grid5, 1440, true, 762 + T.TILE_GRID_CHROME_PX), "wide", "5 mixed tiles at 1152x762 stay wide");

  // Repro 2: 6 tiles (2 chats + 4 tools) at 1152x762 and 1152x848 -> 2x3 stays wide.
  const sixMixed = [...fiveMixed, term("t2", "p1")];
  for (const gh of [762, 848]) {
    const grid6 = T.arrangeTileTree(buildFrom(sixMixed), "grid", { width: 1152, height: gh });
    checkTreeInvariants(grid6, sixMixed);
    assert.equal(T.tileLayoutMode(grid6, 1440, true, gh + T.TILE_GRID_CHROME_PX), "wide", `6 mixed tiles at 1152x${gh} stay wide`);
  }

  // Sweep across desktop viewports and 2..8 mixed chat+tool counts: whenever ANY
  // balanced grid column count stays wide, arrangeTileTree("grid") must stay wide.
  const balanced = (nodes, dir) => {
    if (nodes.length === 1) return nodes[0];
    const half = Math.ceil(nodes.length / 2);
    return split(`b-${nodes.length}-${dir}`, dir, T.clampTileRatio(half / nodes.length), balanced(nodes.slice(0, half), dir), balanced(nodes.slice(half), dir));
  };
  const manualGrid = (leaves, cols) => {
    const rowCount = Math.ceil(leaves.length / cols);
    const base = Math.floor(leaves.length / rowCount);
    const extra = leaves.length % rowCount;
    const rows = [];
    let off = 0;
    for (let r = 0; r < rowCount; r++) {
      const cnt = base + (r < extra ? 1 : 0);
      rows.push(balanced(leaves.slice(off, off + cnt), "horizontal"));
      off += cnt;
    }
    return balanced(rows, "vertical");
  };
  const viewports = [
    [960, 700, true],
    [1024, 768, true],
    [1280, 720, true],
    [1366, 768, true],
    [1440, 900, true],
    [1440, 900, false],
    [1600, 900, true],
    [1920, 1080, true],
  ];
  for (const [vw, vh, sidebarOpen] of viewports) {
    const shell = T.workspaceShellPx(vw, sidebarOpen);
    const gridH = T.workspaceGridHeightPx(vh);
    for (let total = 2; total <= 8; total++) {
      for (const chats of [1, 2, Math.min(3, total - 1)]) {
        if (chats >= total) continue;
        const leaves = [];
        for (let i = 0; i < total; i++) {
          leaves.push(i < chats ? leaf(`c${i}`, `bot-${i}`, { podId: "p1" }) : i % 2 === 0 ? files(`f${i}`) : term(`t${i}`, "p1"));
        }
        let anyWide = false;
        for (let cols = 1; cols <= total; cols++) {
          if (T.tileLayoutMode(manualGrid(leaves, cols), vw, sidebarOpen, vh) === "wide") {
            anyWide = true;
            break;
          }
        }
        if (!anyWide) continue;
        const out = T.arrangeTileTree(buildFrom(leaves), "grid", { width: shell, height: gridH });
        checkTreeInvariants(out, leaves);
        assert.equal(
          T.tileLayoutMode(out, vw, sidebarOpen, vh),
          "wide",
          `Grid tucked ${chats} chats + ${total - chats} tools at ${vw}x${vh} sidebar=${sidebarOpen} despite a wide grid existing`
        );
      }
    }
  }
});

test("chatTileAutoPlacement prefers beside when wide and falls back to below to avoid squeezing chats", () => {
  // 1. Wide 1280x900 with single chat (shell=992px): right gives 493px >= 380px.
  const oneChat = leaf("c1", "b1", { podId: "p1" });
  const p1 = T.chatTileAutoPlacement(oneChat, "c1", "t1", "p1", 1280, true, 900);
  assert.deepEqual(p1, { anchorId: "c1", zone: "right" });

  // 2. Wide 1280x900 with 2 side-by-side chats (493px each): right on c1 would
  // squeeze to 243px (<380), whereas bottom gives 493x421 (>=380x200).
  const twoChats = split("s1", "horizontal", 0.5, leaf("c1", "b1", { podId: "p1" }), leaf("c2", "t1", { podId: "p1" }));
  const p2 = T.chatTileAutoPlacement(twoChats, "c1", "t2", "p1", 1280, true, 900);
  assert.deepEqual(p2, { anchorId: "c1", zone: "bottom" });

  // 3. 1020x800 (shell=732px) with chat (60% = 436px) + terminal (40% = 290px):
  // right on c1 would tuck the terminal, while bottom keeps wide (436x371 chats + 290px terminal).
  const chatAndTerm = split("s1", "horizontal", 0.6, leaf("c1", "b1", { podId: "p1" }), term("tm1", "p1"));
  const p3 = T.chatTileAutoPlacement(chatAndTerm, "c1", "t1", "p1", 1020, true, 800);
  assert.deepEqual(p3, { anchorId: "c1", zone: "bottom" });
  const res3 = T.applyTileDrop(chatAndTerm, "c1", p3.anchorId, p3.zone, "t1", "p1");
  assert.equal(T.tileLayoutMode(res3.root, 1020, true, 800), "wide");

  // 4. 1020x800 (shell=732px) already tucked with 2 side-by-side chats (363px each) + terminal:
  // right on c1 would squeeze to 179px; bottom keeps 363x371 instead of squeezing!
  const tuckedTwo = split(
    "s0",
    "horizontal",
    0.6,
    split("s1", "horizontal", 0.5, leaf("c1", "b1", { podId: "p1" }), leaf("c2", "t1", { podId: "p1" })),
    term("tm1", "p1")
  );
  const p4 = T.chatTileAutoPlacement(tuckedTwo, "c1", "t2", "p1", 1020, true, 800);
  assert.deepEqual(p4, { anchorId: "c1", zone: "bottom" });
});
