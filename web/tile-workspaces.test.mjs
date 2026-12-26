// node --test web/tile-workspaces.test.mjs — tile workspaces (web/tile-workspaces.js).
import { test } from "node:test";
import assert from "node:assert/strict";
import * as W from "./tile-workspaces.js";

const leaf = (id, botId, extra = {}) => ({ type: "leaf", id, botId, ...extra });
const split = (id, dir, ratio, a, b) => ({ type: "split", id, dir, ratio, a, b });
const term = (id, podId) => ({ type: "leaf", id, kind: "terminal", podId });
const prev = (id, podId) => ({ type: "leaf", id, kind: "preview", podId });
const ids = (doc) => doc.workspaces.map((w) => w.id);
const names = (doc) => doc.workspaces.map((w) => w.name);

test("the one tree becomes workspace 1 under a fixed id", () => {
  const root = split("s", "horizontal", 0.5, leaf("a", "bot-a"), term("t1", "pod-1"));
  const doc = W.seedTileWorkspaces(root, "a");
  assert.deepEqual(ids(doc), ["ws1"]);
  assert.equal(doc.workspaces[0].name, "Workspace 1");
  assert.equal(doc.workspaces[0].tileRoot, root);
  assert.equal(doc.workspaces[0].focusedTileId, "a");
  assert.deepEqual(doc.closed, []);
  assert.equal(doc.v, 1);
  // Focus is always a chat leaf: a tool tile's id is not kept.
  assert.equal(W.seedTileWorkspaces(root, "t1").workspaces[0].focusedTileId, "a");
  assert.equal(W.seedTileWorkspaces(null).workspaces[0].tileRoot, null);
  assert.equal(W.seedTileWorkspaces(null).workspaces[0].focusedTileId, "");
});

test("a stored document is cleaned, and a bad one is refused", () => {
  assert.equal(W.sanitizeTileWorkspaces(null), null);
  assert.equal(W.sanitizeTileWorkspaces({ v: 3, workspaces: [{ id: "ws1" }] }), null);
  assert.equal(W.sanitizeTileWorkspaces({ v: 0, workspaces: [{ id: "ws1" }] }), null);
  assert.equal(W.sanitizeTileWorkspaces({ v: 1, workspaces: "x" }), null);
  assert.equal(W.sanitizeTileWorkspaces({ v: 1, workspaces: [] }), null);
  assert.equal(W.sanitizeTileWorkspaces({ v: 1, workspaces: [{ id: "bad id" }, null, 7] }), null);
  const raw = {
    v: 1,
    workspaces: [
      { id: "ws1", name: "  Main \n desk ", tileRoot: split("s", "horizontal", 0.5, leaf("a", "bot-a"), leaf("b", "bot-a")), focusedTileId: "b" },
      { id: "ws1", name: "dupe" },
      { id: "w2", name: "", tileRoot: null },
    ],
    closed: ["w9", "ws1", "w9", "bad id", 3],
  };
  const doc = W.sanitizeTileWorkspaces(raw);
  assert.deepEqual(ids(doc), ["ws1", "w2"]);
  assert.deepEqual(names(doc), ["Main desk", "Workspace 2"]);
  // One chat per bot within a workspace: the second bot-a tile goes.
  assert.equal(doc.workspaces[0].tileRoot.type, "leaf");
  assert.equal(doc.workspaces[0].focusedTileId, "a");
  // Closed ids: no live ones, no repeats, no junk.
  assert.deepEqual(doc.closed, ["w9"]);
});

test("the same bot and the same Pod's Preview may be in two workspaces, but no tile id is shared", () => {
  const raw = {
    v: 1,
    workspaces: [
      { id: "ws1", name: "A", tileRoot: split("s1", "horizontal", 0.5, leaf("c1", "bot-a"), split("s2", "vertical", 0.5, prev("p1", "pod-1"), term("t1", "pod-1"))) },
      { id: "w2", name: "B", tileRoot: split("s3", "horizontal", 0.5, leaf("c2", "bot-a"), split("s4", "vertical", 0.5, prev("p2", "pod-1"), term("t1", "pod-1"))) },
    ],
  };
  const doc = W.sanitizeTileWorkspaces(raw);
  const leavesOf = (i) => W.tileWorkspaceLeaves(doc, doc.workspaces[i].id);
  assert.deepEqual(leavesOf(0).map((l) => l.id), ["c1", "p1", "t1"]);
  const b = leavesOf(1);
  assert.equal(b.length, 3);
  assert.equal(b[0].botId, "bot-a");
  assert.equal(b[1].kind, "preview");
  // The second workspace's terminal gets an id (and so a tmux view) of its own.
  assert.equal(b[2].kind, "terminal");
  assert.notEqual(b[2].id, "t1");
});

test("there are at most MAX_TILE_WORKSPACES, and at most MAX_CLOSED ids remembered", () => {
  const many = Array.from({ length: W.MAX_TILE_WORKSPACES + 3 }, (_, i) => ({ id: `w${i}`, name: `n${i}` }));
  const closed = Array.from({ length: W.MAX_CLOSED_TILE_WORKSPACE_IDS + 5 }, (_, i) => `c${i}`);
  const doc = W.sanitizeTileWorkspaces({ v: 1, workspaces: many, closed });
  assert.equal(doc.workspaces.length, W.MAX_TILE_WORKSPACES);
  assert.equal(doc.closed.length, W.MAX_CLOSED_TILE_WORKSPACE_IDS);
  assert.equal(doc.closed.at(-1), `c${W.MAX_CLOSED_TILE_WORKSPACE_IDS + 4}`);
  assert.equal(W.addTileWorkspace(doc, "new1"), null);
  assert.equal(W.putTileWorkspaceTree(doc, { id: "new2", tileRoot: null }), doc);
});

test("names are cleaned and numbered", () => {
  assert.equal(W.cleanTileWorkspaceName("  a \t b  "), "a b");
  assert.equal(W.cleanTileWorkspaceName("   "), "");
  assert.equal(W.cleanTileWorkspaceName(5), "");
  assert.equal(W.cleanTileWorkspaceName("x".repeat(60)).length, W.MAX_TILE_WORKSPACE_NAME);
  const doc = { v: 1, workspaces: [{ id: "a", name: "Workspace 1" }, { id: "b", name: "workspace 3" }], closed: [] };
  assert.equal(W.nextTileWorkspaceName(doc), "Workspace 2");
  assert.equal(W.nextTileWorkspaceName({ v: 1, workspaces: [], closed: [] }), "Workspace 1");
});

test("saving a tree keeps the stored name and place, and never brings back a closed workspace", () => {
  let doc = W.seedTileWorkspaces(leaf("a", "bot-a"), "a");
  doc = W.addTileWorkspace(doc, "w2", "Second");
  doc = W.renameTileWorkspace(doc, "ws1", "Renamed elsewhere");
  doc = W.moveTileWorkspace(doc, "w2", 0);
  const tree = split("s", "vertical", 0.4, leaf("x", "bot-x"), leaf("y", "bot-y"));
  const saved = W.putTileWorkspaceTree(doc, { id: "ws1", name: "Old name", tileRoot: tree, focusedTileId: "y" });
  assert.deepEqual(ids(saved), ["w2", "ws1"]);
  assert.equal(W.findTileWorkspace(saved, "ws1").name, "Renamed elsewhere");
  assert.equal(W.findTileWorkspace(saved, "ws1").tileRoot, tree);
  assert.equal(W.findTileWorkspace(saved, "ws1").focusedTileId, "y");
  assert.equal(W.findTileWorkspace(doc, "ws1").tileRoot.id, "a", "the input document is not changed");
  // A workspace the stored document lacks (its first save) is added at the end.
  const added = W.putTileWorkspaceTree(saved, { id: "w3", name: "", tileRoot: null });
  assert.deepEqual(ids(added), ["w2", "ws1", "w3"]);
  assert.equal(W.findTileWorkspace(added, "w3").name, "Workspace 1");
  // Closed elsewhere: the save changes nothing.
  const { doc: afterClose } = W.closeTileWorkspace(saved, "w2");
  assert.equal(W.putTileWorkspaceTree(afterClose, { id: "w2", tileRoot: tree }), afterClose);
  assert.equal(W.putTileWorkspaceTree(afterClose, { id: "bad id", tileRoot: tree }), afterClose);
  // Not this tab's own unsaved workspace: never added, listed as closed or not.
  assert.equal(W.putTileWorkspaceTree(saved, { id: "w9", tileRoot: tree }, false), saved);
});

test("what only this tab knows survives a stale stored document", () => {
  const stored = W.addTileWorkspace(W.seedTileWorkspaces(leaf("a", "bot-a"), "a"), "b", "B");
  assert.equal(W.mergeTileWorkspaces(null, stored), stored);
  assert.equal(W.mergeTileWorkspaces(stored, null), stored);
  assert.equal(W.mergeTileWorkspaces(null, null), null);
  // This tab added c and closed b, and neither write stuck.
  let local = W.addTileWorkspace(stored, "c", "C");
  local = W.closeTileWorkspace(local, "b").doc;
  const renamed = W.renameTileWorkspace(stored, "ws1", "Elsewhere");
  const pending = new Set(["c"]);
  const merged = W.mergeTileWorkspaces(renamed, local, pending);
  // Not pending (seen stored once, then gone): closed elsewhere, stays out,
  // with no tombstone needed.
  assert.deepEqual(ids(W.mergeTileWorkspaces(renamed, local)), ["ws1"]);
  assert.deepEqual(ids(W.mergeTileWorkspaces({ ...renamed, closed: [] }, local, new Set())), ["ws1"]);
  assert.deepEqual(ids(merged), ["ws1", "c"]);
  assert.equal(merged.workspaces[0].name, "Elsewhere", "the stored name wins");
  assert.deepEqual(merged.closed, ["b"]);
  // Another tab closed c: it is not brought back.
  const closedElsewhere = { ...renamed, closed: ["c"] };
  assert.deepEqual(ids(W.mergeTileWorkspaces(closedElsewhere, local, pending)), ["ws1"]);
  assert.deepEqual(W.mergeTileWorkspaces(closedElsewhere, local, pending).closed, ["c", "b"]);
  // Never fewer than one workspace.
  const onlyB = { v: 1, workspaces: [{ id: "b", name: "B", tileRoot: null, focusedTileId: "" }], closed: [] };
  assert.equal(W.mergeTileWorkspaces(onlyB, { v: 1, workspaces: [], closed: ["b"] }), onlyB);
  // Not over the cap.
  let full = W.seedTileWorkspaces(null);
  for (let i = 2; i <= W.MAX_TILE_WORKSPACES; i++) full = W.addTileWorkspace(full, `s${i}`);
  let mine = W.addTileWorkspace(W.seedTileWorkspaces(null), "mine");
  assert.equal(W.mergeTileWorkspaces(full, mine, new Set(["mine"])).workspaces.length, W.MAX_TILE_WORKSPACES);
});

test("add, rename, close and move", () => {
  let doc = W.seedTileWorkspaces(leaf("a", "bot-a"), "a");
  assert.equal(W.addTileWorkspace(doc, "ws1"), null, "id taken");
  assert.equal(W.addTileWorkspace(doc, "bad id"), null);
  doc = W.addTileWorkspace(doc, "w2");
  doc = W.addTileWorkspace(doc, "w3", "Third", "ws1");
  assert.deepEqual(ids(doc), ["ws1", "w3", "w2"]);
  assert.deepEqual(names(doc), ["Workspace 1", "Third", "Workspace 2"]);
  assert.equal(W.findTileWorkspace(doc, "w2").tileRoot, null);
  assert.equal(W.renameTileWorkspace(doc, "w2", "   "), null);
  assert.equal(W.renameTileWorkspace(doc, "nope", "x"), null);
  doc = W.renameTileWorkspace(doc, "w2", " Logs ");
  assert.equal(W.findTileWorkspace(doc, "w2").name, "Logs");
  assert.equal(W.moveTileWorkspace(doc, "w2", 2), null, "already there");
  assert.equal(W.moveTileWorkspace(doc, "nope", 0), null);
  assert.deepEqual(ids(W.moveTileWorkspace(doc, "w2", -5)), ["w2", "ws1", "w3"]);
  assert.deepEqual(ids(W.moveTileWorkspace(doc, "ws1", 99)), ["w3", "w2", "ws1"]);
  // Closing: the next one takes the place, else the one before; never the last one.
  const c1 = W.closeTileWorkspace(doc, "w3");
  assert.deepEqual(ids(c1.doc), ["ws1", "w2"]);
  assert.equal(c1.nextId, "w2");
  assert.deepEqual(c1.doc.closed, ["w3"]);
  const c2 = W.closeTileWorkspace(c1.doc, "w2");
  assert.equal(c2.nextId, "ws1");
  assert.deepEqual(c2.doc.closed, ["w3", "w2"]);
  assert.equal(W.closeTileWorkspace(c2.doc, "ws1"), null);
  assert.equal(W.closeTileWorkspace(c1.doc, "nope"), null);
  assert.equal(W.addTileWorkspace(c2.doc, "w3"), null, "a closed id is not used again");
});

test("switching steps through the tabs and wraps around", () => {
  let doc = W.seedTileWorkspaces(null);
  assert.equal(W.adjacentTileWorkspaceId(doc, "ws1", 1), "");
  doc = W.addTileWorkspace(W.addTileWorkspace(doc, "b"), "c");
  assert.equal(W.adjacentTileWorkspaceId(doc, "ws1", 1), "b");
  assert.equal(W.adjacentTileWorkspaceId(doc, "c", 1), "ws1");
  assert.equal(W.adjacentTileWorkspaceId(doc, "ws1", -1), "c");
  assert.equal(W.adjacentTileWorkspaceId(doc, "b", -1), "ws1");
  assert.equal(W.pickTileWorkspaceId(doc, "", "zz", "c", "b"), "c");
  assert.equal(W.pickTileWorkspaceId(doc, "zz"), "ws1");
  assert.equal(W.pickTileWorkspaceId(null, "zz"), "");
});

test("hidden workspaces show their chats' unread replies and waiting shows", () => {
  let doc = W.seedTileWorkspaces(split("s", "horizontal", 0.5, leaf("a", "bot-a"), leaf("b", "bot-b")), "a");
  doc = W.addTileWorkspace(doc, "w2");
  doc = W.putTileWorkspaceTree(doc, { id: "w2", tileRoot: split("s2", "horizontal", 0.5, leaf("c", "bot-c"), split("s3", "vertical", 0.5, leaf("a2", "bot-a"), term("t", "pod-1"))) });
  doc = W.addTileWorkspace(doc, "w3");
  const unread = { "bot-a": 2, "bot-b": 5, "bot-c": 1 };
  const marks = W.tileWorkspaceMarks(doc, "ws1", { unreadOf: (b) => unread[b], hasDot: (b) => b === "bot-a" });
  assert.equal(marks.has("ws1"), false, "the active workspace has no mark");
  assert.deepEqual(marks.get("w2"), { unread: 3, dot: true });
  assert.deepEqual(marks.get("w3"), { unread: 0, dot: false });
  const m2 = W.tileWorkspaceMarks(doc, "w2", { unreadOf: (b) => unread[b] });
  assert.deepEqual(m2.get("ws1"), { unread: 7, dot: false });
  assert.deepEqual(W.tileWorkspaceMarks(doc, "w2", { unreadOf: () => -4 }).get("ws1"), { unread: 0, dot: false });
});

test("focus moves to the tile beside, by the grid's geometry", () => {
  // +-----+-----+
  // |  a  |  b  |
  // |     +--+--+
  // |     | c| d|
  // +-----+--+--+
  // |      e    |
  // +-----------+
  const root = split("v", "vertical", 0.7, split("h", "horizontal", 0.5, leaf("a", "A"), split("r", "vertical", 0.6, leaf("b", "B"), split("cd", "horizontal", 0.5, leaf("c", "C"), term("d", "p")))), leaf("e", "E"));
  assert.equal(W.neighborTileId(root, "a", "right"), "b", "touching both: the one sharing more of the edge");
  assert.equal(W.neighborTileId(root, "a", "left"), "");
  assert.equal(W.neighborTileId(root, "a", "down"), "e");
  assert.equal(W.neighborTileId(root, "a", "up"), "");
  assert.equal(W.neighborTileId(root, "b", "left"), "a");
  assert.equal(W.neighborTileId(root, "c", "right"), "d");
  assert.equal(W.neighborTileId(root, "d", "left"), "c");
  assert.equal(W.neighborTileId(root, "c", "left"), "a");
  assert.equal(W.neighborTileId(root, "d", "up"), "b");
  assert.equal(W.neighborTileId(root, "d", "down"), "e");
  assert.equal(W.neighborTileId(root, "e", "up"), "a", "a shares most of e's top edge");
  assert.equal(W.neighborTileId(root, "e", "right"), "");
  assert.equal(W.neighborTileId(root, "nope", "up"), "");
  assert.equal(W.neighborTileId(root, "a", "sideways"), "");
  assert.equal(W.neighborTileId(leaf("x", "X"), "x", "left"), "");
});

test("with as much edge shared, focus goes to the tile most in line", () => {
  // | l |   t   | r |
  // |   x   | y | z |
  const top = split("tp", "horizontal", 0.25, leaf("l", "L"), split("tr", "horizontal", 2 / 3, leaf("t", "T"), leaf("r", "R")));
  const bottom = split("bt", "horizontal", 0.5, leaf("x", "X"), split("yz", "horizontal", 0.5, leaf("y", "Y"), leaf("z", "Z")));
  const root = split("v", "vertical", 0.5, top, bottom);
  assert.equal(W.neighborTileId(root, "t", "down"), "y");
  assert.equal(W.neighborTileId(root, "y", "up"), "t");
  assert.equal(W.neighborTileId(root, "x", "up"), "l", "l and t share as much of x: l is more in line");
});

test("focus prefers the nearer tile over the one with more edge", () => {
  // a | b (narrow, tall) | c ; from a rightwards, b is nearest.
  const root = split("s1", "horizontal", 0.4, leaf("a", "A"), split("s2", "horizontal", 0.2, leaf("b", "B"), leaf("c", "C")));
  assert.equal(W.neighborTileId(root, "a", "right"), "b");
  assert.equal(W.neighborTileId(root, "c", "left"), "b");
  const r = W.tileLeafRects(root);
  assert.equal(r.get("a").w, 0.4);
  assert.ok(Math.abs(r.get("b").x - 0.4) < 1e-9);
  assert.ok(Math.abs(r.get("c").w - 0.48) < 1e-9);
  assert.equal(r.get("c").h, 1);
  assert.equal(W.tileLeafRects(null).size, 0);
  const v = W.tileLeafRects(split("v", "vertical", 0.25, leaf("t", "T"), leaf("u", "U")));
  assert.deepEqual(v.get("u"), { x: 0, y: 0.25, w: 1, h: 0.75 });
});

test("the grid's shortcuts are exactly those keys", () => {
  const k = (key, mods = {}, code = "") => W.tileShortcutOf({ key, code, altKey: false, ctrlKey: false, metaKey: false, shiftKey: false, ...mods });
  assert.equal(k("ArrowLeft", { altKey: true }), "focus-left");
  assert.equal(k("ArrowRight", { altKey: true }), "focus-right");
  assert.equal(k("ArrowUp", { altKey: true }), "focus-up");
  assert.equal(k("ArrowDown", { altKey: true }), "focus-down");
  assert.equal(k("w", { altKey: true }, "KeyW"), "close-tile");
  assert.equal(k("W", { altKey: true }, "KeyW"), "close-tile", "Caps Lock");
  assert.equal(k("w", { altKey: true }, "KeyZ"), "close-tile", "the letter typed (AZERTY's W key)");
  assert.equal(k("z", { altKey: true }, "KeyW"), "", "a letter other than W, wherever the key is");
  assert.equal(k("∑", { altKey: true }, "KeyW"), "", "never by key position (macOS Option+W types another character)");
  assert.equal(k(",", { altKey: true }, "KeyW"), "", "Dvorak: the key at QWERTY's W types a comma");
  assert.equal(k("Dead", { altKey: true }, "KeyW"), "", "a dead key");
  assert.equal(k("Process", { altKey: true }, "KeyW"), "", "an IME's key");
  const altGr = { altKey: true, getModifierState: (m) => m === "AltGraph" };
  assert.equal(k("w", altGr, "KeyW"), "", "AltGraph types characters");
  assert.equal(k("ArrowLeft", altGr), "");
  assert.equal(k("w", { altKey: true, getModifierState: () => false }, "KeyW"), "close-tile");
  assert.equal(k("PageUp", { altKey: true, ctrlKey: true }), "workspace-prev");
  assert.equal(k("PageDown", { altKey: true, ctrlKey: true }), "workspace-next");
  assert.equal(k("PageDown", { ctrlKey: true }), "", "Ctrl+PageDown is the browser's");
  assert.equal(k("PageDown", { altKey: true }), "");
  assert.equal(k("ArrowLeft", { altKey: true, ctrlKey: true }), "");
  assert.equal(k("ArrowLeft", { altKey: true, shiftKey: true }), "");
  assert.equal(k("ArrowLeft", { altKey: true, metaKey: true }), "");
  assert.equal(k("ArrowLeft"), "");
  assert.equal(k("x", { altKey: true }, "KeyX"), "");
  assert.equal(W.tileShortcutOf(null), "");
});

test("a document is stored as version 2 while a tree has a Webview tile, and either version reads back", () => {
  const web = { type: "leaf", id: "wv1", kind: "webview", podId: "p1", view: "site" };
  const chat = { type: "leaf", id: "c1", botId: "b1", podId: "p1" };
  const plain = { v: 1, workspaces: [{ id: "a", name: "A", tileRoot: chat, focusedTileId: "c1" }, { id: "b", name: "B", tileRoot: null, focusedTileId: "" }], closed: [] };
  assert.equal(W.tileWorkspacesVersionFor(plain), 1);
  assert.equal(W.tileWorkspacesForStorage(plain).v, 1);
  // A Webview leaf in any workspace, the shown one or not, makes it version 2.
  const withWeb = { ...plain, workspaces: [plain.workspaces[0], { id: "b", name: "B", tileRoot: { type: "split", id: "s", dir: "vertical", ratio: 0.5, a: chat, b: web }, focusedTileId: "c1" }] };
  assert.equal(W.tileWorkspacesVersionFor(withWeb), 2);
  const stored = W.tileWorkspacesForStorage(withWeb);
  assert.equal(stored.v, 2);
  assert.equal(withWeb.v, 1, "the document itself is left as it was");
  assert.equal(W.tileWorkspacesVersionFor({ ...plain, workspaces: [{ id: "a", name: "A", tileRoot: { ...web, kind: "preview" } }] }), 1);
  assert.equal(W.tileWorkspacesVersionFor(null), 1);
  // Read back: the Webview leaf survives, and the document in memory says 1.
  const back = W.sanitizeTileWorkspaces(JSON.parse(JSON.stringify(stored)));
  assert.equal(back.v, 1);
  assert.equal(back.workspaces[1].tileRoot.b.kind, "webview");
  assert.equal(back.workspaces[1].tileRoot.b.view, "site");
  assert.ok(W.isKnownTileWorkspacesVersion(1) && W.isKnownTileWorkspacesVersion(2));
  assert.ok(!W.isKnownTileWorkspacesVersion(3) && !W.isKnownTileWorkspacesVersion("2"));
  // One tile per view per Pod in each workspace; the same view in two is kept.
  const twice = { v: 2, workspaces: [
    { id: "a", name: "A", tileRoot: { type: "split", id: "s1", dir: "vertical", ratio: 0.5, a: { ...web, id: "w1" }, b: { ...web, id: "w2" } } },
    { id: "b", name: "B", tileRoot: { ...web, id: "w3" } },
  ], closed: [] };
  const clean = W.sanitizeTileWorkspaces(twice);
  assert.equal(clean.workspaces[0].tileRoot.kind, "webview", "the second tile of the view in one workspace is dropped");
  assert.equal(clean.workspaces[1].tileRoot.kind, "webview", "the same view in another workspace stays");
});

test("a Files tile's previewed file keeps the document at version 1 and survives its cleaning", () => {
  const root = split("s", "horizontal", 0.5, leaf("a", "bot-a"), { type: "leaf", id: "f1", kind: "files", podId: "pod-1", file: { podId: "pod-1", path: "/workspace/a.md" } });
  const doc = W.seedTileWorkspaces(root, "a");
  assert.equal(W.tileWorkspacesVersionFor(doc), W.TILE_WORKSPACES_VERSION);
  const back = W.sanitizeTileWorkspaces(JSON.parse(JSON.stringify(W.tileWorkspacesForStorage(doc))));
  assert.deepEqual(back.workspaces[0].tileRoot.b.file, { podId: "pod-1", path: "/workspace/a.md" });
});

test("findTileWorkspaceForBot and removeBotFromOtherTileWorkspaces keep conversations sticky to their workspace", () => {
  let doc = W.seedTileWorkspaces(split("s1", "horizontal", 0.5, leaf("c1", "bot-a"), leaf("c2", "bot-b")), "c1");
  doc = W.addTileWorkspace(doc, "w2", "Second");
  doc = W.putTileWorkspaceTree(doc, { id: "w2", tileRoot: leaf("c3", "bot-c"), focusedTileId: "c3" });
  assert.equal(W.findTileWorkspaceForBot(doc, "bot-c").workspace.id, "w2");
  assert.equal(W.findTileWorkspaceForBot(doc, "bot-c", "w2"), null);
  assert.equal(W.findTileWorkspaceForBot(doc, "bot-a", "w2").workspace.id, "ws1");
  assert.equal(W.findTileWorkspaceForBot(doc, "bot-missing"), null);

  // Moving bot-b onto w2 removes bot-b from ws1 and keeps ws1's remaining leaf & focus intact.
  doc = W.putTileWorkspaceTree(doc, { id: "w2", tileRoot: split("s2", "horizontal", 0.5, leaf("c3", "bot-c"), leaf("c4", "bot-b")), focusedTileId: "c4" });
  const moved = W.removeBotFromOtherTileWorkspaces(doc, "bot-b", "w2");
  assert.equal(W.findTileWorkspace(moved, "ws1").tileRoot.id, "c1");
  assert.equal(W.findTileWorkspace(moved, "ws1").focusedTileId, "c1");
  assert.equal(W.findTileWorkspaceForBot(moved, "bot-b").workspace.id, "w2");
  assert.equal(W.removeBotFromOtherTileWorkspaces(moved, "bot-b", "w2"), moved, "already unique: unchanged");
});

test("findTileWorkspaceForTool finds a Pod's tool tile by the rule for chats", () => {
  const tool = (id, kind, podId) => ({ type: "leaf", id, kind, podId });
  const doc = {
    workspaces: [
      { id: "ws1", tileRoot: tool("f1", "files", "p1") },
      { id: "w2", tileRoot: split("s1", "horizontal", 0.5, tool("t1", "terminal", "p1"), tool("t2", "terminal", "p1")) },
      { id: "w3", tileRoot: tool("t3", "terminal", "p1") },
    ],
  };
  const hit = W.findTileWorkspaceForTool(doc, "terminal", "p1");
  assert.deepEqual([hit.workspace.id, hit.leaf.id], ["w2", "t1"]);
  assert.equal(W.findTileWorkspaceForTool(doc, "terminal", "p1", "w2").workspace.id, "w3");
  assert.equal(W.findTileWorkspaceForTool(doc, "terminal", "p2"), null);
  assert.equal(W.findTileWorkspaceForTool(doc, "terminal", ""), null);
  assert.equal(W.findTileWorkspaceForTool(null, "terminal", "p1"), null);
});

test("per-workspace arrangeAlgo persists, defaults to grid, and follows rename/move/close", () => {
  // Legacy workspaces without arrangeAlgo load unchanged and default to grid.
  const legacy = { v: 1, workspaces: [{ id: "ws1", name: "Main", tileRoot: leaf("a", "bot-a"), focusedTileId: "a" }], closed: [] };
  const cleaned = W.sanitizeTileWorkspaces(legacy);
  assert.equal(W.workspaceArrangeAlgo(cleaned.workspaces[0]), "grid");
  assert.equal("arrangeAlgo" in cleaned.workspaces[0], false);

  // Each workspace stores its own algorithm; invalid/default values normalize cleanly.
  let doc = W.addTileWorkspace(cleaned, "w2", "Second");
  doc = W.putTileWorkspaceTree(doc, { id: "ws1", tileRoot: leaf("a", "bot-a"), focusedTileId: "a", arrangeAlgo: "columns" });
  doc = W.putTileWorkspaceTree(doc, { id: "w2", tileRoot: leaf("b", "bot-b"), focusedTileId: "b", arrangeAlgo: "main-stack" });
  assert.equal(W.workspaceArrangeAlgo(W.findTileWorkspace(doc, "ws1")), "columns");
  assert.equal(W.workspaceArrangeAlgo(W.findTileWorkspace(doc, "w2")), "main-stack");
  // Document stays at version 1 (no Webviews) and survives JSON round-trip.
  assert.equal(W.tileWorkspacesVersionFor(doc), W.TILE_WORKSPACES_VERSION);
  const reloaded = W.sanitizeTileWorkspaces(JSON.parse(JSON.stringify(W.tileWorkspacesForStorage(doc))));
  assert.equal(W.workspaceArrangeAlgo(W.findTileWorkspace(reloaded, "ws1")), "columns");
  assert.equal(W.workspaceArrangeAlgo(W.findTileWorkspace(reloaded, "w2")), "main-stack");

  // Rename, move, and tree updates without arrangeAlgo keep the stored preference.
  let next = W.renameTileWorkspace(reloaded, "ws1", "Renamed");
  next = W.moveTileWorkspace(next, "w2", 0);
  next = W.putTileWorkspaceTree(next, { id: "ws1", tileRoot: split("s", "horizontal", 0.5, leaf("a", "bot-a"), leaf("c", "bot-c")), focusedTileId: "a" });
  assert.equal(W.workspaceArrangeAlgo(W.findTileWorkspace(next, "ws1")), "columns");
  assert.equal(W.workspaceArrangeAlgo(W.findTileWorkspace(next, "w2")), "main-stack");

  // Setting back to default "grid" clears the stored field.
  next = W.putTileWorkspaceTree(next, { id: "ws1", tileRoot: leaf("a", "bot-a"), focusedTileId: "a", arrangeAlgo: "grid" });
  assert.equal(W.workspaceArrangeAlgo(W.findTileWorkspace(next, "ws1")), "grid");
  assert.equal("arrangeAlgo" in W.findTileWorkspace(next, "ws1"), false);

  // Closing a workspace drops its preference; a new workspace defaults to grid.
  const closed = W.closeTileWorkspace(next, "w2");
  assert.equal(W.findTileWorkspace(closed.doc, "w2"), null);
  const withW3 = W.addTileWorkspace(closed.doc, "w3", "Third");
  assert.equal(W.workspaceArrangeAlgo(W.findTileWorkspace(withW3, "w3")), "grid");

  // Corrupt stored arrangeAlgo falls back to grid.
  const corrupt = W.sanitizeTileWorkspaces({
    v: 1,
    workspaces: [{ id: "ws1", name: "A", tileRoot: null, arrangeAlgo: "bogus" }],
  });
  assert.equal(W.workspaceArrangeAlgo(corrupt.workspaces[0]), "grid");
  assert.equal("arrangeAlgo" in corrupt.workspaces[0], false);
});

test("temporary maximized workspace id is rejected by every persistent workspace operation", () => {
  const doc = W.seedTileWorkspaces(leaf("c1", "bot-a"), "c1");
  assert.equal(W.isMaximizedTileWorkspaceId(W.MAXIMIZED_TILE_WORKSPACE_ID), true);
  assert.equal(W.isMaximizedTileWorkspaceId("ws1"), false);
  assert.equal(W.isTileWorkspaceId(W.MAXIMIZED_TILE_WORKSPACE_ID), false, "cannot enter stored document");
  assert.equal(W.addTileWorkspace(doc, W.MAXIMIZED_TILE_WORKSPACE_ID), null);
  assert.equal(W.putTileWorkspaceTree(doc, { id: W.MAXIMIZED_TILE_WORKSPACE_ID, tileRoot: leaf("c1", "bot-a") }), doc);
  assert.equal(W.renameTileWorkspace(doc, W.MAXIMIZED_TILE_WORKSPACE_ID, "Renamed"), null);
  assert.equal(W.closeTileWorkspace(doc, W.MAXIMIZED_TILE_WORKSPACE_ID), null);
  assert.equal(W.moveTileWorkspace(doc, W.MAXIMIZED_TILE_WORKSPACE_ID, 0), null);
  const cleaned = W.sanitizeTileWorkspaces({
    v: 1,
    workspaces: [
      { id: "ws1", name: "Workspace 1", tileRoot: leaf("c1", "bot-a"), focusedTileId: "c1" },
      { id: W.MAXIMIZED_TILE_WORKSPACE_ID, name: "Temp", tileRoot: leaf("c1", "bot-a") },
    ],
    closed: [W.MAXIMIZED_TILE_WORKSPACE_ID],
  });
  assert.deepEqual(ids(cleaned), ["ws1"]);
  assert.deepEqual(cleaned.closed, []);
});

test("createMaximizedTileState, reconcileMaximizedTileState, workspaceTabEntries, and cycle target", () => {
  let doc = W.seedTileWorkspaces(split("s1", "horizontal", 0.5, leaf("c1", "bot-a"), term("t1", "pod-1")), "c1");
  doc = W.addTileWorkspace(doc, "w2", "Second");

  // Creating state requires an existing workspace and an existing tile leaf.
  assert.equal(W.createMaximizedTileState(doc, "missing", "c1"), null);
  assert.equal(W.createMaximizedTileState(doc, "ws1", "nope"), null);
  assert.equal(W.createMaximizedTileState(doc, "w2", "c1"), null);
  const maxChat = W.createMaximizedTileState(doc, "ws1", "c1");
  assert.deepEqual(maxChat, { homeWorkspaceId: "ws1", tileId: "c1" });
  const maxTerm = W.createMaximizedTileState(doc, "ws1", "t1");
  assert.deepEqual(maxTerm, { homeWorkspaceId: "ws1", tileId: "t1" });

  // Live tree override works even before the home workspace is saved to doc.
  const liveRoot = split("s2", "vertical", 0.5, leaf("c1", "bot-a"), prev("p1", "pod-1"));
  const maxLive = W.createMaximizedTileState(doc, "ws1", "p1", liveRoot);
  assert.deepEqual(maxLive, { homeWorkspaceId: "ws1", tileId: "p1" });
  assert.equal(W.reconcileMaximizedTileState(maxLive, doc, "ws1", liveRoot), maxLive);
  assert.equal(W.reconcileMaximizedTileState(maxLive, doc, "ws1", leaf("c1", "bot-a")), null, "cleared when tile closes");

  // Deleting the home workspace invalidates the maximized state.
  const afterCloseHome = W.closeTileWorkspace(doc, "ws1").doc;
  assert.equal(W.reconcileMaximizedTileState(maxChat, afterCloseHome), null);

  // Tab entries show normal workspaces inactive and append the active temporary tab.
  const normalEntries = W.workspaceTabEntries(doc, "ws1", null, "");
  assert.equal(normalEntries.length, 2);
  assert.equal(normalEntries[0].active, true);
  assert.equal(normalEntries[0].temporary, false);
  assert.equal(normalEntries[1].active, false);

  const maxEntries = W.workspaceTabEntries(doc, "ws1", maxTerm, "  Terminal · Alpha  ");
  assert.equal(maxEntries.length, 3);
  assert.equal(maxEntries[0].active, false);
  assert.equal(maxEntries[1].active, false);
  assert.deepEqual(maxEntries[2], {
    id: W.MAXIMIZED_TILE_WORKSPACE_ID,
    name: "Terminal · Alpha",
    temporary: true,
    active: true,
    homeWorkspaceId: "ws1",
    tileId: "t1",
    workspace: null,
  });

  // Blank label falls back to "Maximized"; long label truncates to MAX_TILE_WORKSPACE_NAME.
  assert.equal(W.workspaceTabEntries(doc, "ws1", maxTerm, "   ")[2].name, "Maximized");
  assert.equal(W.workspaceTabEntries(doc, "ws1", maxTerm, "A".repeat(80))[2].name.length, W.MAX_TILE_WORKSPACE_NAME);

  // Cycling from temporary tab at end: prev -> last workspace, next -> first workspace.
  assert.equal(W.cycleWorkspaceTargetFromMaximized(doc, -1), "w2");
  assert.equal(W.cycleWorkspaceTargetFromMaximized(doc, 1), "ws1");
  const singleDoc = W.seedTileWorkspaces(leaf("c1", "bot-a"), "c1");
  assert.equal(W.cycleWorkspaceTargetFromMaximized(singleDoc, -1), "ws1");
  assert.equal(W.cycleWorkspaceTargetFromMaximized(singleDoc, 1), "ws1");
});
