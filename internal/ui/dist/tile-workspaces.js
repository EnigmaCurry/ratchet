// Ratchet tile workspaces: named tile trees, one shown at a time, and moving
// the keyboard focus between tiles.
//
// Loaded by app.js as an ES module (import ... from "/tile-workspaces.js"). Like
// /tiles.js it touches no DOM, no storage and no app state, so it is tested
// directly with node --test (web/tile-workspaces.test.mjs, run by internal/ui's
// TestTileWorkspacesModuleNodeTests). "Workspace" here is the grid's; a Pod's
// /workspace folder (the Files tile) is another thing.
//
// Stored document (app.js keeps it in localStorage under its own key):
//   { v: 1 | 2,
//     workspaces: [{ id, name, tileRoot, focusedTileId, arrangeAlgo? }], // in tab order
//     closed: [id, ...] }                                      // newest last
// `closed` lists the ids of recently closed workspaces (bounded), for a tab
// whose own close has not stuck yet. What keeps a closed workspace closed is
// not that list but the rule that a tab adds to the stored document only the
// workspaces it created itself and has never seen stored (its "pending" ids,
// app.js): a workspace that was stored once and is gone was closed, however
// long ago, and no tab brings it back.

import { sanitizeTileTreeFromJSON, collectTileLeaves, collectChatTileLeaves, findTileLeafByBotId, findToolTileLeaf, removeTileLeafById, DEFAULT_TILE_ARRANGE_ALGO, normalizeTileArrangeAlgo } from "./tiles.js";

export const TILE_WORKSPACES_VERSION = 1;
// The version a document is stored as while any of its trees has a Webview
// leaf. A build before Webview tiles drops a leaf kind it does not know when
// it reads a tree, and writes the whole document back at its next save, so it
// would delete every Webview tile of every workspace; it treats a version it
// does not know as a newer build's and only reads it (it shows what it can and
// saves nothing). A document with no Webview leaf stays at version 1, which
// every build since workspaces reads and writes as before.
export const TILE_WORKSPACES_WEBVIEW_VERSION = 2;

// Whether this build reads and writes a document of version `v`.
export function isKnownTileWorkspacesVersion(v) {
  return v === TILE_WORKSPACES_VERSION || v === TILE_WORKSPACES_WEBVIEW_VERSION;
}

// The version `doc` must be stored as (see TILE_WORKSPACES_WEBVIEW_VERSION).
export function tileWorkspacesVersionFor(doc) {
  const workspaces = doc && Array.isArray(doc.workspaces) ? doc.workspaces : [];
  return workspaces.some((w) => collectTileLeaves(w.tileRoot).some((l) => l.kind === "webview")) ? TILE_WORKSPACES_WEBVIEW_VERSION : TILE_WORKSPACES_VERSION;
}

// `doc` as it is written to storage: with the version its trees need. (In
// memory every document says TILE_WORKSPACES_VERSION.)
export function tileWorkspacesForStorage(doc) {
  return doc ? { ...doc, v: tileWorkspacesVersionFor(doc) } : doc;
}
// The workspace the single tree of the app before workspaces becomes. Fixed, so
// two tabs that migrate at the same time make the same workspace.
export const FIRST_TILE_WORKSPACE_ID = "ws1";
export const MAX_TILE_WORKSPACES = 12;
export const MAX_CLOSED_TILE_WORKSPACE_IDS = 64;
export const MAX_TILE_WORKSPACE_NAME = 40;

const WORKSPACE_ID_RE = /^[A-Za-z0-9_-]{1,40}$/;

export function isTileWorkspaceId(id) {
  return typeof id === "string" && WORKSPACE_ID_RE.test(id);
}

// A name as shown: whitespace collapsed, at most MAX_TILE_WORKSPACE_NAME
// characters; "" when nothing is left.
export function cleanTileWorkspaceName(raw) {
  if (typeof raw !== "string") return "";
  return Array.from(raw.replace(/\s+/g, " ").trim()).slice(0, MAX_TILE_WORKSPACE_NAME).join("").trim();
}

// "Workspace N" with the smallest N no workspace is called.
export function nextTileWorkspaceName(doc) {
  const used = new Set((doc && Array.isArray(doc.workspaces) ? doc.workspaces : []).map((w) => String(w.name || "").toLowerCase()));
  let n = 1;
  while (used.has(`workspace ${n}`)) n += 1;
  return `Workspace ${n}`;
}

function focusedChatIdIn(root, want) {
  const chats = collectChatTileLeaves(root);
  const hit = chats.find((l) => l.id === want) || chats[0] || null;
  return hit ? hit.id : "";
}

// The document a browser starts with: the one tree it had, as workspace 1.
export function seedTileWorkspaces(tileRoot, focusedTileId = "") {
  const root = tileRoot || null;
  return {
    v: TILE_WORKSPACES_VERSION,
    workspaces: [{ id: FIRST_TILE_WORKSPACE_ID, name: "Workspace 1", tileRoot: root, focusedTileId: focusedChatIdIn(root, focusedTileId) }],
    closed: [],
  };
}

export function workspaceArrangeAlgo(ws) {
  return normalizeTileArrangeAlgo(ws && ws.arrangeAlgo);
}

function withArrangeAlgo(ws, algo) {
  const clean = normalizeTileArrangeAlgo(algo);
  if (clean === DEFAULT_TILE_ARRANGE_ALGO) {
    if (!("arrangeAlgo" in ws)) return ws;
    const copy = { ...ws };
    delete copy.arrangeAlgo;
    return copy;
  }
  return { ...ws, arrangeAlgo: clean };
}

// The stored document cleaned (version 1 or 2; the result says version 1, as
// every document in memory does), or null when it is not one (another version, no
// usable workspace). Each tree is cleaned as /tiles.js cleans a stored tree:
// one chat tile per bot and one Preview tile per Pod in each workspace, and a
// node id used twice anywhere, in one workspace or across two, is replaced (a
// terminal tile's id is its tmux view's, which must not be shared).
export function sanitizeTileWorkspaces(raw) {
  if (!raw || typeof raw !== "object" || !isKnownTileWorkspacesVersion(raw.v) || !Array.isArray(raw.workspaces)) return null;
  const seenNodeIds = new Set();
  const ids = new Set();
  const workspaces = [];
  for (const w of raw.workspaces) {
    if (workspaces.length >= MAX_TILE_WORKSPACES) break;
    if (!w || typeof w !== "object" || !isTileWorkspaceId(w.id) || ids.has(w.id)) continue;
    ids.add(w.id);
    const tileRoot = sanitizeTileTreeFromJSON(w.tileRoot, seenNodeIds, new Set());
    const name = cleanTileWorkspaceName(w.name) || `Workspace ${workspaces.length + 1}`;
    const want = typeof w.focusedTileId === "string" ? w.focusedTileId : "";
    workspaces.push(withArrangeAlgo({ id: w.id, name, tileRoot, focusedTileId: focusedChatIdIn(tileRoot, want) }, w.arrangeAlgo));
  }
  if (!workspaces.length) return null;
  const closed = [];
  for (const id of Array.isArray(raw.closed) ? raw.closed : []) {
    if (isTileWorkspaceId(id) && !ids.has(id) && !closed.includes(id)) closed.push(id);
  }
  return { v: TILE_WORKSPACES_VERSION, workspaces, closed: closed.slice(-MAX_CLOSED_TILE_WORKSPACE_IDS) };
}

export function findTileWorkspace(doc, id) {
  return (doc && Array.isArray(doc.workspaces) && doc.workspaces.find((w) => w.id === id)) || null;
}

function withWorkspaces(doc, workspaces, closed = doc.closed) {
  return { v: TILE_WORKSPACES_VERSION, workspaces, closed: closed.slice(-MAX_CLOSED_TILE_WORKSPACE_IDS) };
}

// Saves one workspace's tree into `doc`, keeping its stored name and place (a
// rename or a move made in another tab stands). A workspace `doc` lacks is
// added at the end only when `mayAdd` (this tab created it and has not seen
// it stored) and it is not listed as closed; otherwise `doc` comes back
// unchanged: it was closed in another tab.
export function putTileWorkspaceTree(doc, ws, mayAdd = true) {
  if (!doc || !ws || !isTileWorkspaceId(ws.id)) return doc;
  const tileRoot = ws.tileRoot || null;
  const focusedTileId = focusedChatIdIn(tileRoot, ws.focusedTileId || "");
  const at = doc.workspaces.findIndex((w) => w.id === ws.id);
  if (at >= 0) {
    const next = doc.workspaces.slice();
    const updated = { ...next[at], tileRoot, focusedTileId };
    next[at] = "arrangeAlgo" in ws ? withArrangeAlgo(updated, ws.arrangeAlgo) : updated;
    return withWorkspaces(doc, next);
  }
  if (!mayAdd || doc.closed.includes(ws.id) || doc.workspaces.length >= MAX_TILE_WORKSPACES) return doc;
  const name = cleanTileWorkspaceName(ws.name) || nextTileWorkspaceName(doc);
  return withWorkspaces(doc, [...doc.workspaces, withArrangeAlgo({ id: ws.id, name, tileRoot, focusedTileId }, ws.arrangeAlgo)]);
}

// The stored document with what only this tab knows: the workspaces it added
// whose save has not stuck yet (a full storage), which are the ids in
// `pending` (a Set; this tab created them and has never seen them stored),
// unless the stored document says they were closed; and the closes it made
// that have not stuck, whose workspaces leave the stored list. A workspace of
// `local` that is not pending and not stored was closed elsewhere and stays
// out. The stored names, order and trees win for every workspace both have.
// Either document may be null.
export function mergeTileWorkspaces(stored, local, pending = new Set()) {
  if (!stored) return local || null;
  if (!local) return stored;
  const localClosed = new Set(local.closed);
  const storedIds = new Set(stored.workspaces.map((w) => w.id));
  const workspaces = stored.workspaces.filter((w) => !localClosed.has(w.id));
  for (const w of local.workspaces) {
    if (workspaces.length >= MAX_TILE_WORKSPACES) break;
    if (!storedIds.has(w.id) && pending.has(w.id) && !stored.closed.includes(w.id)) workspaces.push(w);
  }
  if (!workspaces.length) return stored;
  const closed = [...stored.closed, ...local.closed.filter((id) => !stored.closed.includes(id))];
  return withWorkspaces(stored, workspaces, closed);
}

// A new, empty workspace after `afterId` (else at the end); null when there
// are MAX_TILE_WORKSPACES or the id is taken or was closed.
export function addTileWorkspace(doc, id, name = "", afterId = "") {
  if (!doc || !isTileWorkspaceId(id) || findTileWorkspace(doc, id) || doc.closed.includes(id)) return null;
  if (doc.workspaces.length >= MAX_TILE_WORKSPACES) return null;
  const ws = { id, name: cleanTileWorkspaceName(name) || nextTileWorkspaceName(doc), tileRoot: null, focusedTileId: "" };
  const after = doc.workspaces.findIndex((w) => w.id === afterId);
  const next = doc.workspaces.slice();
  next.splice(after >= 0 ? after + 1 : next.length, 0, ws);
  return withWorkspaces(doc, next);
}

// Renames a workspace; null when it is not there or the name is empty.
export function renameTileWorkspace(doc, id, name) {
  const clean = cleanTileWorkspaceName(name);
  const at = doc ? doc.workspaces.findIndex((w) => w.id === id) : -1;
  if (at < 0 || !clean) return null;
  const next = doc.workspaces.slice();
  next[at] = { ...next[at], name: clean };
  return withWorkspaces(doc, next);
}

// Closes a workspace: { doc, nextId } (nextId is the workspace that takes its
// place on screen: the one after it, else the one before), or null when it is
// the last one or not there.
export function closeTileWorkspace(doc, id) {
  const at = doc ? doc.workspaces.findIndex((w) => w.id === id) : -1;
  if (at < 0 || doc.workspaces.length <= 1) return null;
  const next = doc.workspaces.filter((w) => w.id !== id);
  const nextId = (next[at] || next[at - 1]).id;
  return { doc: withWorkspaces(doc, next, [...doc.closed.filter((c) => c !== id), id]), nextId };
}

// Moves a workspace to index `toIndex` (clamped); null when nothing moves.
export function moveTileWorkspace(doc, id, toIndex) {
  const at = doc ? doc.workspaces.findIndex((w) => w.id === id) : -1;
  if (at < 0) return null;
  const to = Math.max(0, Math.min(doc.workspaces.length - 1, Math.trunc(Number(toIndex) || 0)));
  if (to === at) return null;
  const next = doc.workspaces.slice();
  const [ws] = next.splice(at, 1);
  next.splice(to, 0, ws);
  return withWorkspaces(doc, next);
}

// The workspace `delta` places from `id`, wrapping around ("" when alone).
export function adjacentTileWorkspaceId(doc, id, delta) {
  const list = doc && Array.isArray(doc.workspaces) ? doc.workspaces : [];
  if (list.length < 2) return "";
  const at = Math.max(0, list.findIndex((w) => w.id === id));
  const n = list.length;
  return list[(((at + Math.trunc(delta)) % n) + n) % n].id;
}

// The first candidate id `doc` has, else its first workspace.
export function pickTileWorkspaceId(doc, ...candidates) {
  for (const c of candidates) if (findTileWorkspace(doc, c)) return c;
  return doc && doc.workspaces.length ? doc.workspaces[0].id : "";
}

// What each workspace other than the active one has waiting: the unread
// replies of the chats in it (each bot counted once) and whether one of
// those bots showed a file or page that is waiting behind a dot.
// Returns Map id -> { unread, dot } for the hidden workspaces only.
export function tileWorkspaceMarks(doc, activeId, { unreadOf = () => 0, hasDot = () => false } = {}) {
  const out = new Map();
  for (const w of doc && Array.isArray(doc.workspaces) ? doc.workspaces : []) {
    if (w.id === activeId) continue;
    const bots = new Set(collectChatTileLeaves(w.tileRoot).map((l) => l.botId).filter(Boolean));
    let unread = 0;
    let dot = false;
    for (const b of bots) {
      unread += Math.max(0, Number(unreadOf(b)) || 0);
      if (hasDot(b)) dot = true;
    }
    out.set(w.id, { unread, dot });
  }
  return out;
}

// The tiles of a workspace, for closing it (its terminal tiles' tmux views).
export function tileWorkspaceLeaves(doc, id) {
  const w = findTileWorkspace(doc, id);
  return w ? collectTileLeaves(w.tileRoot) : [];
}

// Finds the first workspace in tab order (other than `skipId`, when given) in
// whose tree `findLeaf(tileRoot)` finds a tile, returning
// `{ workspace, leaf }` or `null`: the rule by which a click in the sidebar
// goes to a tile that is open in a workspace not shown.
function findTileWorkspaceWithLeaf(doc, findLeaf, skipId) {
  if (!doc || !Array.isArray(doc.workspaces)) return null;
  for (const w of doc.workspaces) {
    if (skipId && w.id === skipId) continue;
    const leaf = findLeaf(w.tileRoot);
    if (leaf) return { workspace: w, leaf };
  }
  return null;
}

// The workspace holding a chat tile for `botId` (findTileWorkspaceWithLeaf).
export function findTileWorkspaceForBot(doc, botId, skipId = "") {
  const bid = String(botId || "");
  return bid ? findTileWorkspaceWithLeaf(doc, (root) => findTileLeafByBotId(root, bid), skipId) : null;
}

// The workspace holding a tool tile of `kind` for the Pod `podId`, by the same
// rule; `leaf` is the first such tile in the tree.
export function findTileWorkspaceForTool(doc, kind, podId, skipId = "") {
  const pid = String(podId || "");
  return kind && pid ? findTileWorkspaceWithLeaf(doc, (root) => findToolTileLeaf(root, kind, pid), skipId) : null;
}

// Removes any chat leaf for `botId` from every workspace in `doc` except
// `keepId`, so dragging a conversation onto another workspace moves it there.
export function removeBotFromOtherTileWorkspaces(doc, botId, keepId) {
  const bid = String(botId || "");
  if (!bid || !doc || !Array.isArray(doc.workspaces)) return doc;
  let changed = false;
  const next = doc.workspaces.map((w) => {
    if (w.id === keepId) return w;
    const leaf = findTileLeafByBotId(w.tileRoot, bid);
    if (!leaf) return w;
    changed = true;
    const tileRoot = removeTileLeafById(w.tileRoot, leaf.id);
    return { ...w, tileRoot, focusedTileId: focusedChatIdIn(tileRoot, w.focusedTileId) };
  });
  return changed ? withWorkspaces(doc, next) : doc;
}

// ---- Moving the keyboard focus between tiles ------------------------------

// Each leaf's box in a unit square, from the splits' ratios (the resizers'
// few pixels are left out: they never change which tile is beside which).
export function tileLeafRects(root) {
  const out = new Map();
  const walk = (n, x, y, w, h) => {
    if (!n) return;
    if (n.type === "leaf") {
      out.set(n.id, { x, y, w, h });
      return;
    }
    const r = Number(n.ratio) || 0.5;
    if (n.dir === "vertical") {
      walk(n.a, x, y, w, h * r);
      walk(n.b, x, y + h * r, w, h * (1 - r));
    } else {
      walk(n.a, x, y, w * r, h);
      walk(n.b, x + w * r, y, w * (1 - r), h);
    }
  };
  walk(root, 0, 0, 1, 1);
  return out;
}

const NAV_EPS = 1e-6;

// The tile beside `fromId` in direction dir ("left" | "right" | "up" |
// "down"): of the tiles wholly on that side that share some of its edge, the
// nearest, then the one sharing the most, then the one most in line with its
// centre. "" when there is none (no wrapping).
export function neighborTileId(root, fromId, dir) {
  const rects = tileLeafRects(root);
  const f = rects.get(fromId);
  if (!f) return "";
  const horizontal = dir === "left" || dir === "right";
  if (!horizontal && dir !== "up" && dir !== "down") return "";
  let best = null;
  for (const [id, r] of rects) {
    if (id === fromId) continue;
    let gap;
    if (dir === "left") gap = f.x - (r.x + r.w);
    else if (dir === "right") gap = r.x - (f.x + f.w);
    else if (dir === "up") gap = f.y - (r.y + r.h);
    else gap = r.y - (f.y + f.h);
    if (gap < -NAV_EPS) continue;
    const overlap = horizontal
      ? Math.min(f.y + f.h, r.y + r.h) - Math.max(f.y, r.y)
      : Math.min(f.x + f.w, r.x + r.w) - Math.max(f.x, r.x);
    if (overlap <= NAV_EPS) continue;
    const off = horizontal ? Math.abs(r.y + r.h / 2 - (f.y + f.h / 2)) : Math.abs(r.x + r.w / 2 - (f.x + f.w / 2));
    const cand = { id, gap: Math.max(0, gap), overlap, off };
    if (
      !best ||
      cand.gap < best.gap - NAV_EPS ||
      (Math.abs(cand.gap - best.gap) <= NAV_EPS &&
        (cand.overlap > best.overlap + NAV_EPS || (Math.abs(cand.overlap - best.overlap) <= NAV_EPS && cand.off < best.off)))
    ) {
      best = cand;
    }
  }
  return best ? best.id : "";
}

// The grid's keyboard shortcut a keydown is ("" when none):
//   Alt+Arrow           "focus-left" | "focus-right" | "focus-up" | "focus-down"
//   Alt+W               "close-tile"
//   Ctrl+Alt+PageUp     "workspace-prev"
//   Ctrl+Alt+PageDown   "workspace-next"
// Exactly those modifiers (Meta or an extra Shift makes it no shortcut; so
// does AltGraph, which types characters). W is the letter the key types, by
// e.key only, never its position (e.code): on Dvorak the key at QWERTY's W
// types "," and Alt+"," closes nothing; a dead key or an IME's "Process"
// closes nothing either. Where Alt turns W into another character (macOS
// Option+W types "∑") there is no Alt+W.
export function tileShortcutOf(e) {
  if (!e || e.metaKey || e.shiftKey || !e.altKey) return "";
  if (typeof e.getModifierState === "function" && e.getModifierState("AltGraph")) return "";
  if (e.ctrlKey) {
    if (e.key === "PageUp") return "workspace-prev";
    if (e.key === "PageDown") return "workspace-next";
    return "";
  }
  switch (e.key) {
    case "ArrowLeft":
      return "focus-left";
    case "ArrowRight":
      return "focus-right";
    case "ArrowUp":
      return "focus-up";
    case "ArrowDown":
      return "focus-down";
    case "w":
    case "W":
      return "close-tile";
    default:
      return "";
  }
}

// ---- Temporary workspace for a maximized tile ------------------------------
// A maximized tile is shown as a temporary workspace tab in the header without
// modifying or moving anything in the home workspace's stored tree. Its id sits
// outside WORKSPACE_ID_RE so storage and workspace mutations always refuse it.

export const MAXIMIZED_TILE_WORKSPACE_ID = "~maximized";

export function isMaximizedTileWorkspaceId(id) {
  return id === MAXIMIZED_TILE_WORKSPACE_ID;
}

function hasTileLeaf(root, tileId) {
  if (!root || !tileId) return false;
  return collectTileLeaves(root).some((l) => l.id === tileId);
}

// Builds an in-memory maximized-tile state `{ homeWorkspaceId, tileId }`, or
// `null` when the workspace or tile does not exist.
export function createMaximizedTileState(doc, homeWorkspaceId, tileId, liveTileRoot = undefined) {
  const ws = findTileWorkspace(doc, homeWorkspaceId);
  if (!ws || typeof tileId !== "string" || !tileId) return null;
  const root = liveTileRoot !== undefined ? liveTileRoot : ws.tileRoot;
  if (!hasTileLeaf(root, tileId)) return null;
  return { homeWorkspaceId: ws.id, tileId };
}

// Keeps `maxState` only while its home workspace still exists in `doc` and its
// tile still exists in that workspace's tree; returns `null` otherwise.
export function reconcileMaximizedTileState(maxState, doc, liveWorkspaceId = "", liveTileRoot = undefined) {
  if (!maxState || typeof maxState !== "object") return null;
  const ws = findTileWorkspace(doc, maxState.homeWorkspaceId);
  if (!ws) return null;
  const root = liveWorkspaceId && ws.id === liveWorkspaceId && liveTileRoot !== undefined ? liveTileRoot : ws.tileRoot;
  if (!hasTileLeaf(root, maxState.tileId)) return null;
  return maxState;
}

// The ordered tab entries for the workspace strip: every stored workspace,
// followed by the temporary maximized workspace when `maxState` is active.
export function workspaceTabEntries(doc, activeId, maxState = null, maxLabel = "") {
  const workspaces = doc && Array.isArray(doc.workspaces) ? doc.workspaces : [];
  const validMax = maxState && findTileWorkspace(doc, maxState.homeWorkspaceId) ? maxState : null;
  const entries = workspaces.map((w) => ({
    id: w.id,
    name: w.name,
    temporary: false,
    active: !validMax && w.id === activeId,
    workspace: w,
  }));
  if (validMax) {
    entries.push({
      id: MAXIMIZED_TILE_WORKSPACE_ID,
      name: cleanTileWorkspaceName(maxLabel) || "Maximized",
      temporary: true,
      active: true,
      homeWorkspaceId: validMax.homeWorkspaceId,
      tileId: validMax.tileId,
      workspace: null,
    });
  }
  return entries;
}

// Target permanent workspace when cycling with Ctrl+Alt+PageUp/PageDown from
// the temporary maximized tab (placed at the end of the strip).
export function cycleWorkspaceTargetFromMaximized(doc, delta) {
  const list = doc && Array.isArray(doc.workspaces) ? doc.workspaces : [];
  if (!list.length) return "";
  return Number(delta) < 0 ? list[list.length - 1].id : list[0].id;
}
