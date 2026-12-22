// Ratchet tile grid: the pure split-tree model behind the chat grid in #main.
//
// Loaded by app.js as an ES module (import ... from "/tiles.js"); it touches no
// DOM, no storage and no app state, so it is tested directly with node --test
// (web/tiles.test.mjs, run by internal/ui's TestTilesModuleNodeTests).

export const CHAT_TILE_RATIO_MIN = 0.15;
export const CHAT_TILE_RATIO_MAX = 0.85;

// Counter behind node ids; isChatTileDropNoOp restores it after a dry run.
let tileNodeSeq = 0;

// Tree node contract:
//   Chat leaf: { type: "leaf", id: string, botId: string, podId?: string }
//              (no `kind`: every layout stored before tool tiles existed is all
//              chat leaves and loads unchanged; a chat leaf with no botId and a
//              podId is a locked Pod's lock screen.)
//   Tool leaf: { type: "leaf", id: string, kind: "terminal" | "files" | "preview",
//                podId: string, file?: { podId: string, path: string } }
//              Bound to `podId` in its workspace (never follows chat focus).
//              A Files leaf's optional `file` is the file its preview showed
//              (a path only, never its contents), with the Pod it belongs to:
//              it is reopened after a reload or a workspace switch only while
//              the tile shows that same Pod (filesTilePreviewPath). Layouts
//              stored before it load unchanged, and a build that does not
//              know it drops it, losing nothing but the reopened file.
//   Webview leaf: { type: "leaf", id: string, kind: "webview", podId: string, view: string }
//              A tool leaf bound to a Pod and to the name of one of its
//              [[view]]s (/workspace/etc/services.toml).
//   Split: { type: "split", id: string, dir: "horizontal" | "vertical", ratio: number, a: TileNode, b: TileNode }
//
// Rules the functions below keep:
//   - One chat tile per bot per workspace. Terminal and Files tiles may repeat
//     for a Pod; at most one Preview tile per Pod (the server has one viewport
//     per Pod), and at most one Webview tile per Pod and view.
//   - The focused tile id handed in and returned is always a chat leaf (""
//     when the tree holds no chat leaves); a tool tile's focus is the app's
//     own business.
//   - Any tile, including the last chat leaf, may be closed, leaving `null`
//     when no tiles remain in the workspace.
//
// Split direction (`dir`) convention (layout axis of children `a` -> `b`):
//   - dir === "horizontal": side-by-side columns — `a` is LEFT, `b` is RIGHT
//                           (CSS flex-direction: row, col-resize vertical divider).
//   - dir === "vertical":   stacked rows        — `a` is TOP,  `b` is BOTTOM
//                           (CSS flex-direction: column, row-resize horizontal divider).
//   `ratio` is clamped to [0.15, 0.85] and represents `a`'s share (`b` gets `1 - ratio`).

export const TOOL_TILE_KINDS = Object.freeze(["terminal", "files", "preview", "webview"]);

// The tools the old right sidebar had (see migrateSidebarLayout).
const SIDEBAR_TOOL_KINDS = Object.freeze(["terminal", "files", "preview"]);

// A view name as services.toml allows it ([a-z0-9][a-z0-9_-]{0,31}).
const VIEW_NAME_RE = /^[a-z0-9][a-z0-9_-]{0,31}$/;

export function isValidViewName(name) {
  return typeof name === "string" && VIEW_NAME_RE.test(name);
}

// The key a tool leaf is unique by within a tree, or "" when its kind may
// repeat: one Preview per Pod, one Webview per Pod and view.
function toolLeafUniqueKey(kind, podId, view) {
  if (kind === "preview") return `preview:${podId}`;
  if (kind === "webview") return `webview:${podId}:${view}`;
  return "";
}

// "chat" for a chat leaf (no kind, or an explicit "chat"), else the tool kind.
export function tileLeafKind(leaf) {
  const k = leaf && typeof leaf.kind === "string" ? leaf.kind : "";
  return TOOL_TILE_KINDS.includes(k) ? k : "chat";
}

export function isToolTileLeaf(leaf) {
  return Boolean(leaf && leaf.type === "leaf" && tileLeafKind(leaf) !== "chat");
}

export function isChatTileLeaf(leaf) {
  return Boolean(leaf && leaf.type === "leaf" && tileLeafKind(leaf) === "chat");
}

export function clampTileRatio(raw) {
  const n = Number(raw);
  if (!Number.isFinite(n)) return 0.5;
  return Math.min(CHAT_TILE_RATIO_MAX, Math.max(CHAT_TILE_RATIO_MIN, n));
}

export function nextTileNodeId(prefix = "tile") {
  tileNodeSeq += 1;
  return `${prefix}-${tileNodeSeq}-${Math.random().toString(36).slice(2, 7)}`;
}

export function createTileLeaf(botId, podId = "", id = "") {
  const leaf = {
    type: "leaf",
    id: String(id || nextTileNodeId("leaf")),
    botId: String(botId || ""),
  };
  if (podId) leaf.podId = String(podId);
  return leaf;
}

export function createToolTileLeaf(kind, podId, opts = {}) {
  const leaf = {
    type: "leaf",
    id: String(opts.id || nextTileNodeId(String(kind || "tool"))),
    kind: String(kind),
    podId: String(podId || ""),
  };
  if (leaf.kind === "webview") leaf.view = String(opts.view || "");
  if (leaf.kind === "files") {
    const file = cleanFilesTilePreview(opts.file);
    if (file) leaf.file = file;
  }
  return leaf;
}

// ---- A Files tile's previewed file ------------------------------------------

export const MAX_FILES_TILE_PREVIEW_PATH = 4096;

// `raw` as a Files leaf's `file` ({ podId, path }), or null when it is not
// one: a Pod id and an absolute path under /workspace with no "." or ".."
// segment, no control character and no trailing slash.
export function cleanFilesTilePreview(raw) {
  if (!raw || typeof raw !== "object" || Array.isArray(raw)) return null;
  const podId = typeof raw.podId === "string" ? raw.podId.trim() : "";
  const path = typeof raw.path === "string" ? raw.path : "";
  if (!podId || !isFilesTilePreviewPath(path)) return null;
  return { podId, path };
}

export function isFilesTilePreviewPath(path) {
  if (typeof path !== "string" || path.length > MAX_FILES_TILE_PREVIEW_PATH) return false;
  if (!path.startsWith("/workspace/") || path.endsWith("/")) return false;
  // eslint-disable-next-line no-control-regex
  if (/[\u0000-\u001f\u007f]/.test(path)) return false;
  return path.slice("/workspace/".length).split("/").every((seg) => seg !== "" && seg !== "." && seg !== "..");
}

// The file a Files leaf reopens while it shows `podId`, or "" (none stored,
// or stored for another Pod: a path is never opened against another Pod).
export function filesTilePreviewPath(leaf, podId) {
  if (!leaf || tileLeafKind(leaf) !== "files" || !podId) return "";
  const file = cleanFilesTilePreview(leaf.file);
  return file && file.podId === podId ? file.path : "";
}

// A Files leaf's `file` after its view of `podId` shows `path` ("" for no
// file): that file, or with no file the stored one cleared when it was this
// Pod's and kept when it was another's. Returns `current` itself when nothing
// changes.
export function nextFilesTilePreview(current, podId, path) {
  const cur = cleanFilesTilePreview(current);
  if (podId && isFilesTilePreviewPath(path)) {
    return cur && cur.podId === podId && cur.path === path ? current : { podId, path };
  }
  if (!cur || cur.podId === podId) return null;
  return current;
}

export function collectTileLeaves(node, out = []) {
  if (!node || typeof node !== "object") return out;
  if (node.type === "leaf") {
    out.push(node);
    return out;
  }
  if (node.type === "split") {
    collectTileLeaves(node.a, out);
    collectTileLeaves(node.b, out);
  }
  return out;
}

export function collectChatTileLeaves(node) {
  return collectTileLeaves(node).filter(isChatTileLeaf);
}

export function collectToolTileLeaves(node, kind = "") {
  return collectTileLeaves(node).filter((l) => isToolTileLeaf(l) && (!kind || l.kind === kind));
}

export function firstChatTileLeaf(node) {
  return collectChatTileLeaves(node)[0] || null;
}

// The tool leaf of `kind` pinned to `podId` (the first, for kinds that repeat).
export function findToolTileLeaf(node, kind, podId) {
  return collectToolTileLeaves(node, kind).find((l) => l.podId === podId) || null;
}

// The Webview leaf of `podId`'s view `view`, or null.
export function findWebviewTileLeaf(node, podId, view) {
  return collectToolTileLeaves(node, "webview").find((l) => l.podId === podId && l.view === view) || null;
}

// The names in `viewNames` (a Pod's configured views, in file order) that have
// no Webview tile for `podId` in the tree, or in any of the trees when `root`
// is an array of them: in the shown workspace's tree, what "Restore views"
// adds there; in every workspace's, what no workspace shows (the dot).
export function missingViewNames(root, podId, viewNames) {
  const roots = Array.isArray(root) ? root : [root];
  const open = new Set(roots.flatMap((r) => collectToolTileLeaves(r, "webview")).filter((l) => l.podId === podId).map((l) => l.view));
  const out = [];
  for (const n of viewNames || []) if (isValidViewName(n) && !open.has(n) && !out.includes(n)) out.push(n);
  return out;
}

// A balanced split of `nodes` in direction `dir`, each split's ratio its share
// of the nodes, so each gets about the same size.
function balancedSplit(nodes, dir) {
  if (nodes.length === 0) return null;
  if (nodes.length === 1) return nodes[0];
  const half = Math.ceil(nodes.length / 2);
  return {
    type: "split",
    id: nextTileNodeId("split"),
    dir,
    ratio: clampTileRatio(half / nodes.length),
    a: balancedSplit(nodes.slice(0, half), dir),
    b: balancedSplit(nodes.slice(half), dir),
  };
}

// The sizes of `n` tiles laid along `len` px by balancedSplit (a resizer of
// TILE_RESIZER_PX in each split), in order.
function balancedSplitSizesPx(n, len) {
  if (n <= 1) return [len];
  const half = Math.ceil(n / 2);
  const r = clampTileRatio(half / n);
  const avail = Math.max(0, len - TILE_RESIZER_PX);
  return [...balancedSplitSizesPx(half, avail * r), ...balancedSplitSizesPx(n - half, avail * (1 - r))];
}

// The columns for `n` tiles in a box `w` x `h` px (resizers of TILE_RESIZER_PX
// between them), laid out as webviewLeafGrid does. Of the counts whose every
// tile keeps the tools' floors (MIN_TOOL_TILE_PX x MIN_TOOL_TILE_HEIGHT_PX),
// the one whose smallest tile is largest against a 4:3 page (320 x 240); when
// no count keeps them, that count among all (the floors then tuck the group).
// A few views fill the box in a grid rather than in slivers. Rows follow
// (ceil(n / cols)).
export function restoreGridColumns(n, w, h) {
  if (!(n > 1)) return 1;
  const W = Number(w) > 0 ? Number(w) : 0;
  const H = Number(h) > 0 ? Number(h) : 0;
  if (!W || !H) return 1;
  let best = 1;
  let bestScore = -Infinity;
  let fitBest = 0;
  let fitScore = -Infinity;
  for (let cols = 1; cols <= n; cols++) {
    const rows = Math.ceil(n / cols);
    const tw = (W - (cols - 1) * TILE_RESIZER_PX) / cols;
    const th = (H - (rows - 1) * TILE_RESIZER_PX) / rows;
    const score = Math.min(tw / 320, th / 240);
    if (score > bestScore + 1e-9) {
      bestScore = score;
      best = cols;
    }
    const minW = Math.min(...balancedSplitSizesPx(cols, W));
    const minH = Math.min(...balancedSplitSizesPx(rows, H));
    if (minW >= MIN_TOOL_TILE_PX - 0.5 && minH >= MIN_TOOL_TILE_HEIGHT_PX - TILE_FIT_EPS_PX) {
      const s = Math.min(minW / 320, minH / 240);
      if (s > fitScore + 1e-9) {
        fitScore = s;
        fitBest = cols;
      }
    }
  }
  return fitBest || best;
}

// The group of new Webview leaves for `podId`, one per name, as rows of
// `cols` (the rows stacked, each row's tiles side by side; balanced splits).
function webviewLeafGrid(podId, names, cols) {
  const leaves = names.map((n) => createToolTileLeaf("webview", podId, { view: n }));
  const c = Math.max(1, Math.min(cols, leaves.length));
  const rows = [];
  for (let i = 0; i < leaves.length; i += c) rows.push(balancedSplit(leaves.slice(i, i + c), "horizontal"));
  return balancedSplit(rows, "vertical");
}

// ---- One-shot tile arrangement algorithms -----------------------------------

export const DEFAULT_TILE_ARRANGE_ALGO = "grid";

export const TILE_ARRANGE_ALGORITHMS = Object.freeze([
  Object.freeze({ id: "grid", label: "Grid" }),
  Object.freeze({ id: "columns", label: "Columns" }),
  Object.freeze({ id: "rows", label: "Rows" }),
  Object.freeze({ id: "main-stack", label: "Main + stack" }),
]);

export function normalizeTileArrangeAlgo(algoId) {
  if (typeof algoId !== "string") return DEFAULT_TILE_ARRANGE_ALGO;
  const hit = TILE_ARRANGE_ALGORITHMS.find((a) => a.id === algoId);
  return hit ? hit.id : DEFAULT_TILE_ARRANGE_ALGO;
}

export function tileArrangeAlgoInfo(algoId) {
  const id = normalizeTileArrangeAlgo(algoId);
  return TILE_ARRANGE_ALGORITHMS.find((a) => a.id === id) || TILE_ARRANGE_ALGORITHMS[0];
}

// Leaves of `root` in visual reading order (top-to-bottom, then left-to-right,
// using unit-square split boxes; tree order breaks ties).
function visualOrderTileLeaves(root) {
  const items = [];
  const walk = (n, x, y, w, h) => {
    if (!n || typeof n !== "object") return;
    if (n.type === "leaf") {
      items.push({ leaf: n, y: Math.round(y * 1e6), x: Math.round(x * 1e6), idx: items.length });
      return;
    }
    if (n.type !== "split") return;
    const r = clampTileRatio(n.ratio);
    if (n.dir === "vertical") {
      walk(n.a, x, y, w, h * r);
      walk(n.b, x, y + h * r, w, h * (1 - r));
    } else {
      walk(n.a, x, y, w * r, h);
      walk(n.b, x + w * r, y, w * (1 - r), h);
    }
  };
  walk(root, 0, 0, 1, 1);
  items.sort((a, b) => a.y - b.y || a.x - b.x || a.idx - b.idx);
  return items.map((it) => it.leaf);
}

function buildArrangeGrid(leaves, cols) {
  const n = leaves.length;
  const c = Math.max(1, Math.min(cols, n));
  const rowCount = Math.ceil(n / c);
  const base = Math.floor(n / rowCount);
  const extra = n % rowCount;
  const rows = [];
  let offset = 0;
  for (let r = 0; r < rowCount; r++) {
    const count = base + (r < extra ? 1 : 0);
    rows.push(balancedSplit(leaves.slice(offset, offset + count), "horizontal"));
    offset += count;
  }
  return balancedSplit(rows, "vertical");
}

// Column count for Grid arrangement in a box `w` x `h` px: prefers column
// counts whose resulting grid stays in `wide` layout mode
// (tileTreeFitsWideInBox, the same predicate tileLayoutMode uses), choosing
// the best 4:3 aspect score among those and falling back to the best aspect
// score overall only when no column count fits `wide`.
function chooseArrangeGridColumns(leaves, w, h) {
  const n = leaves.length;
  if (!(n > 1)) return 1;
  if (!(w > 0 && h > 0)) return Math.ceil(Math.sqrt(n));
  const savedSeq = tileNodeSeq;
  try {
    let bestCols = 1;
    let bestScore = -Infinity;
    let wideCols = 0;
    let wideScore = -Infinity;
    const seenRows = new Set();
    for (let cols = 1; cols <= n; cols++) {
      const rowCount = Math.ceil(n / cols);
      if (seenRows.has(rowCount)) continue;
      seenRows.add(rowCount);
      const maxCols = Math.ceil(n / rowCount);
      const tw = (w - (maxCols - 1) * TILE_RESIZER_PX) / maxCols;
      const th = (h - (rowCount - 1) * TILE_RESIZER_PX) / rowCount;
      const score = Math.min(tw / 320, th / 240);
      if (score > bestScore + 1e-9) {
        bestScore = score;
        bestCols = maxCols;
      }
      const cand = buildArrangeGrid(leaves, maxCols);
      if (tileTreeFitsWideInBox(cand, w, h, true) && score > wideScore + 1e-9) {
        wideScore = score;
        wideCols = maxCols;
      }
    }
    return wideCols || bestCols;
  } finally {
    tileNodeSeq = savedSeq;
  }
}

// Rebuilds `root` with every existing leaf kept exactly once (same objects,
// ids and fields intact) according to `algoId`:
//   - "grid": even rows and columns sized to `opts.width` x `opts.height`
//     (preferring layouts that stay in `wide` mode by tileLayoutMode's floors,
//     else ceil(sqrt(n)) without a box).
//   - "columns": all tiles side by side in equal shares.
//   - "rows": all tiles stacked in equal shares.
//   - "main-stack": the focused chat tile (`opts.focusedTileId`) takes the
//     left half (0.5); all other tiles stack equally in a column on the right.
//     With no focused chat tile, the first tile in visual order is main.
// Unknown `algoId` falls back to "grid". Trees with 0 or 1 tile return null /
// that leaf unchanged.
export function arrangeTileTree(root, algoId, opts = {}) {
  if (!root || typeof root !== "object") return null;
  const leaves = visualOrderTileLeaves(root);
  if (leaves.length === 0) return null;
  if (leaves.length === 1) return leaves[0];
  const algo = normalizeTileArrangeAlgo(algoId);
  if (algo === "columns") return balancedSplit(leaves, "horizontal");
  if (algo === "rows") return balancedSplit(leaves, "vertical");
  if (algo === "main-stack") {
    const fid = opts && typeof opts.focusedTileId === "string" ? opts.focusedTileId : "";
    const main = (fid && leaves.find((l) => l.id === fid && isChatTileLeaf(l))) || leaves[0];
    const rest = leaves.filter((l) => l !== main);
    return {
      type: "split",
      id: nextTileNodeId("split"),
      dir: "horizontal",
      ratio: clampTileRatio(0.5),
      a: main,
      b: balancedSplit(rest, "vertical"),
    };
  }
  const w = opts && Number(opts.width) > 0 ? Number(opts.width) : 0;
  const h = opts && Number(opts.height) > 0 ? Number(opts.height) : 0;
  const cols = chooseArrangeGridColumns(leaves, w, h);
  return buildArrangeGrid(leaves, cols);
}

// "Restore views": adds a Webview tile for every name of `viewNames` that has
// none for `podId` (missingViewNames), as one group beside `anchorTileId` (on
// `zone` "right" or "bottom"). `box` ({ width, height } px), the anchor's size
// on screen (the grid's when nothing anchors it), lays the group out: a chat anchor keeps at least
// MIN_CHAT_TILE_BESIDE_TOOLS_PX when the group can still have MIN_TOOL_TILE_PX
// beside it (else each takes half), and the group is a grid fitted to its
// share (restoreGridColumns). Without a box the group takes half the anchor's
// place, in one column on the right or one row below. With no anchor in the
// tree the group is the whole tree (or goes beside it). The tools' floors
// (tileLayoutMode) tuck a group too big for the window behind the switcher.
// Returns { root, added: [leaf ids], changed }.
export function restoreViewTiles(root, anchorTileId, podId, viewNames, zone = "right", box = null) {
  const names = podId ? missingViewNames(root, podId, viewNames) : [];
  if (names.length === 0) return { root, added: [], changed: false };
  const anchor = root ? findTileLeafById(root, anchorTileId) : null;
  const side = zone !== "bottom";
  const bw = box && Number(box.width) > 0 ? Number(box.width) : 0;
  const bh = box && Number(box.height) > 0 ? Number(box.height) : 0;
  let ratio = 0.5;
  if (side && anchor && isChatTileLeaf(anchor) && bw) {
    const avail = bw - TILE_RESIZER_PX;
    const keep = (MIN_CHAT_TILE_BESIDE_TOOLS_PX + 0.5) / avail;
    if (keep > 0.5 && avail * (1 - keep) >= MIN_TOOL_TILE_PX) ratio = clampTileRatio(keep);
  }
  let cols;
  if (bw && bh) {
    // The group's own box: all of it in an empty workspace, else its share
    // beside (or below) the anchor, or the whole tree when there is none.
    const gw = !root ? bw : side ? (bw - TILE_RESIZER_PX) * (1 - ratio) : bw;
    const gh = !root ? bh : side ? bh : (bh - TILE_RESIZER_PX) * (1 - ratio);
    cols = restoreGridColumns(names.length, gw, gh);
  } else cols = side ? 1 : names.length;
  const group = webviewLeafGrid(podId, names, cols);
  const added = collectTileLeaves(group).map((l) => l.id);
  if (!root) return { root: group, added, changed: true };
  const dir = side ? "horizontal" : "vertical";
  if (!anchor) {
    return { root: { type: "split", id: nextTileNodeId("split"), dir, ratio: 0.5, a: root, b: group }, added, changed: true };
  }
  const splitNode = { type: "split", id: nextTileNodeId("split"), dir, ratio, a: anchor, b: group };
  return { root: replaceTileNodeById(root, anchor.id, splitNode), added, changed: true };
}

// Where "Restore views" puts its group ({ anchorId, zone, box } for
// restoreViewTiles) in a window `viewportWidth` x `viewportHeight` with the
// left sidebar open or not. First choice: beside `focusedId` (the focused
// tile; `focusedBox` is its size on screen when known, else its size with
// every tile side by side), on the right, or below when it is taller than
// wide. A layout shown wide is not tucked by the Restore when it need not
// be: if the first choice would tuck it, the group goes beside the first
// other tile, largest first, where every tile stays shown, else beside the
// whole grid where that does; when nothing keeps it wide, beside the focused
// tile all the same (the group tucks behind the switcher). An empty
// workspace's group fills the grid.
export function restoreViewsPlacement(root, focusedId, podId, viewNames, viewportWidth, leftSidebarOpen, viewportHeight, focusedBox = null) {
  const shell = workspaceShellPx(viewportWidth, leftSidebarOpen);
  const gridH = workspaceGridHeightPx(viewportHeight);
  const grid = { width: shell, height: gridH };
  const place = (anchorId, box) => ({ anchorId, zone: box.height > box.width ? "bottom" : "right", box });
  const boxOf = (id) => tileLeafBoxPx(root, id, shell, gridH);
  const focused = root && focusedId ? findTileLeafById(root, focusedId) : null;
  const first = focused ? place(focused.id, focusedBox && focusedBox.width > 0 && focusedBox.height > 0 ? focusedBox : boxOf(focused.id)) : place("", grid);
  if (!root || tileLayoutMode(root, viewportWidth, leftSidebarOpen, viewportHeight) !== "wide") return first;
  const savedSeq = tileNodeSeq;
  try {
    const staysWide = (p) => {
      const res = restoreViewTiles(root, p.anchorId, podId, viewNames, p.zone, p.box);
      return !res.changed || tileLayoutMode(res.root, viewportWidth, leftSidebarOpen, viewportHeight) === "wide";
    };
    if (staysWide(first)) return first;
    const others = collectTileLeaves(root)
      .filter((l) => !focused || l.id !== focused.id)
      .map((l) => place(l.id, boxOf(l.id)))
      .sort((x, y) => y.box.width * y.box.height - x.box.width * x.box.height);
    for (const p of [...others, place("", grid)]) if (staysWide(p)) return p;
    return first;
  } finally {
    tileNodeSeq = savedSeq;
  }
}

// Where a new tool tile (`item`, as for applyToolTileDrop) goes when it is
// added beside `anchorId` ({ anchorId, zone } for applyToolTileDrop), in a
// window `viewportWidth` x `viewportHeight` with the left sidebar open or not.
// First choice: beside the anchor, on the right, or below it when the anchor
// is taller than wide. `anchorBox` is the anchor's size on screen; it counts
// only while the layout is wide (tucked, the tile on screen is the
// switcher's, drawn at the whole grid's width, which says nothing of where
// it sits in the tree), else the anchor's size with every tile side by side
// is used. A layout shown wide is not tucked by the new tile when it need
// not be: if the first choice would tuck it (a tool under MIN_TOOL_TILE_PX,
// say two 160 px Files tiles at 1600 px), the anchor's other side is tried,
// then each other tile, largest first (its preferred side, then the other),
// and the first that keeps every tile shown wins; when none does, the first
// choice all the same (the tools tuck behind the switcher, as before).
export function toolTilePlacement(root, anchorId, item, viewportWidth, leftSidebarOpen, viewportHeight, anchorBox = null) {
  const anchor = root ? findTileLeafById(root, anchorId) : null;
  if (!anchor) return { anchorId: anchorId || "", zone: "right" };
  const shell = workspaceShellPx(viewportWidth, leftSidebarOpen);
  const gridH = workspaceGridHeightPx(viewportHeight);
  const wide = tileLayoutMode(root, viewportWidth, leftSidebarOpen, viewportHeight) === "wide";
  const zoneOf = (box) => (box && box.height > box.width ? "bottom" : "right");
  const other = (zone) => (zone === "bottom" ? "right" : "bottom");
  const boxOf = (id) => tileLeafBoxPx(root, id, shell, gridH);
  const ownBox = wide && anchorBox && anchorBox.width > 0 && anchorBox.height > 0 ? anchorBox : boxOf(anchor.id);
  const first = { anchorId: anchor.id, zone: zoneOf(ownBox) };
  if (!wide) return first;
  const savedSeq = tileNodeSeq;
  try {
    // A drop that changes nothing (a Preview or Webview already open, which
    // the drop moves rather than adds) counts only as the first choice: a
    // later candidate that is where the tile already sits must not win.
    const staysWide = (p, i) => {
      const res = applyToolTileDrop(root, "", p.anchorId, p.zone, item);
      if (!res.changed) return i === 0;
      return tileLayoutMode(res.root, viewportWidth, leftSidebarOpen, viewportHeight) === "wide";
    };
    const candidates = [first, { anchorId: anchor.id, zone: other(first.zone) }];
    const others = collectTileLeaves(root)
      .filter((l) => l.id !== anchor.id)
      .map((l) => ({ id: l.id, box: boxOf(l.id) }))
      .filter((x) => x.box)
      .sort((x, y) => y.box.width * y.box.height - x.box.width * x.box.height);
    for (const o of others) {
      const z = zoneOf(o.box);
      candidates.push({ anchorId: o.id, zone: z }, { anchorId: o.id, zone: other(z) });
    }
    for (const [i, p] of candidates.entries()) if (staysWide(p, i)) return p;
    return first;
  } finally {
    tileNodeSeq = savedSeq;
  }
}

// Where an auto-opened chat tile (a bot-started open-ended task) lands relative
// to its parent `anchorId`: prefers beside (`"right"`) when that keeps a usable
// wide layout with every chat above the app's width/height floors
// (`MIN_CHAT_TILE_BESIDE_TOOLS_PX`, `MIN_CHAT_TILE_HEIGHT_PX`), else below
// (`"bottom"`) or the best available zone so chats are never squeezed narrower
// than the floor when an alternative zone exists. Never mutates `root` or
// `tileNodeSeq`.
export function chatTileAutoPlacement(root, anchorId, botId, podId, viewportWidth, leftSidebarOpen, viewportHeight) {
  const anchor = root ? findTileLeafById(root, anchorId) : null;
  if (!anchor) return { anchorId: anchorId || "", zone: "right" };
  const vw = Number(viewportWidth) || 0;
  if (vw <= 0) return { anchorId: anchor.id, zone: "right" };
  const vh = Number(viewportHeight);
  const hasHeight = Number.isFinite(vh) && vh > 0;
  const shell = workspaceShellPx(vw, leftSidebarOpen);
  const gridH = hasHeight ? workspaceGridHeightPx(vh) : 0;
  const startMode = tileLayoutMode(root, vw, leftSidebarOpen, hasHeight ? vh : 0);
  const startWide = startMode === "wide";
  const first = { anchorId: anchor.id, zone: "right" };
  const candidates = [first, { anchorId: anchor.id, zone: "bottom" }];
  const startTree = startMode === "tucked" ? chatOnlyTileTree(root) : root;
  const others = collectChatTileLeaves(root)
    .filter((l) => l.id !== anchor.id)
    .map((l) => ({ id: l.id, box: tileLeafBoxPx(startTree, l.id, shell, gridH) }))
    .filter((x) => x.box)
    .sort((x, y) => y.box.width * y.box.height - x.box.width * x.box.height);
  for (const o of others) {
    candidates.push({ anchorId: o.id, zone: "right" }, { anchorId: o.id, zone: "bottom" });
  }
  const savedSeq = tileNodeSeq;
  try {
    const evaluated = [];
    for (const p of candidates) {
      const res = applyTileDrop(root, "", p.anchorId, p.zone, botId, podId);
      if (!res.changed) continue;
      const mode = tileLayoutMode(res.root, vw, leftSidebarOpen, hasHeight ? vh : 0);
      if (mode === "narrow") continue;
      const displayTree = mode === "tucked" ? chatOnlyTileTree(res.root) : res.root;
      const chats = collectChatTileLeaves(displayTree);
      let minW = Infinity;
      let minH = Infinity;
      for (const c of chats) {
        const box = tileLeafBoxPx(displayTree, c.id, shell, gridH);
        if (!box) continue;
        if (box.width < minW) minW = box.width;
        if (box.height < minH) minH = box.height;
      }
      const fitsW = minW >= MIN_CHAT_TILE_BESIDE_TOOLS_PX - 0.5;
      const fitsH = !hasHeight || minH >= MIN_CHAT_TILE_HEIGHT_PX - 0.5;
      const fitsFloors = fitsW && fitsH;
      const score = hasHeight
        ? Math.min(minW / MIN_CHAT_TILE_BESIDE_TOOLS_PX, minH / MIN_CHAT_TILE_HEIGHT_PX)
        : minW / MIN_CHAT_TILE_BESIDE_TOOLS_PX;
      evaluated.push({ p, mode, fitsFloors, score });
    }
    if (!evaluated.length) return first;
    if (startWide) {
      const wideFit = evaluated.find((e) => e.mode === "wide" && e.fitsFloors);
      if (wideFit) return wideFit.p;
    }
    const floorFit = evaluated.find((e) => e.fitsFloors);
    if (floorFit) return floorFit.p;
    let best = evaluated[0];
    for (let i = 1; i < evaluated.length; i++) {
      if (evaluated[i].score > best.score + 1e-6) best = evaluated[i];
    }
    return best.p;
  } finally {
    tileNodeSeq = savedSeq;
  }
}

// A terminal tile's tmux view id: the tile id itself when it is a valid view id
// ([A-Za-z0-9_-], 1 to 40), otherwise a cleaned, shortened copy. The terminal
// migrated from the old right sidebar has the id "sidebar", so it keeps the
// sidebar's view ("v-sidebar" in the Pod) and the window it was on.
export function terminalViewIdForTile(tileId) {
  let v = String(tileId || "").replace(/[^A-Za-z0-9_-]/g, "_").slice(0, 40);
  if (!v) v = "tile";
  return v;
}

// The id of the terminal tile migrated from the old right sidebar (its tmux
// view was "sidebar"); see migrateSidebarLayout.
export const SIDEBAR_TERMINAL_TILE_ID = "sidebar";

// The old right sidebar's width, as the app before tool tiles laid it out
// (its applyWorkspaceSplit and #workspace-pane rules, both gone since), so the
// migrated grid matches the screen the user had:
//   - below a 1100 px shell the sidebar was a single pane behind the switcher
//     (no side-by-side width), so the width is worked out for a 1600 px window;
//   - a dragged width was clamped to [220 | 300 stacked | 480 side by side,
//     shell - 380] (here shell - 386, so the chat keeps 380 px beside the
//     6 px resizer, which the grid's MIN_CHAT_TILE_BESIDE_TOOLS_PX asks for);
//   - with no dragged width: Files alone clamp(236px, 16.5vw, 288px), Terminal,
//     Preview or a stack clamp(420px, 34vw, 620px), a side-by-side split
//     clamp(640px, 54vw, 1080px), never more than shell - 420;
//   - either is raised to what the tools need to be shown (toolTreeMinWidthPx,
//     MIN_TOOL_TILE_PX a tool tile) as far as the chat keeps 380 px.
const SIDEBAR_SIDE_BY_SIDE_SHELL_PX = 1100;
const SIDEBAR_REFERENCE_VIEWPORT_PX = 1600;
const SIDEBAR_RESIZER_PX = 6; // the old sidebar's resizer, and the grid's
// The chat side's floor in the migrated split, whatever was stored.
export const MIGRATED_CHAT_RATIO_MIN = 0.25;

function leftSidebarPx(viewportWidth, leftSidebarOpen) {
  if (!leftSidebarOpen) return 0;
  return viewportWidth <= 860 ? 230 : 288;
}

function sidebarTreeHasHorizontalSplit(node) {
  if (!node || typeof node !== "object" || node.type !== "split") return false;
  return node.dir === "horizontal" || sidebarTreeHasHorizontalSplit(node.a) || sidebarTreeHasHorizontalSplit(node.b);
}

// "files" (Files alone), "single" (Terminal or Preview alone), "stack" (tools
// above one another) or "wide" (a side-by-side split), for the migrated tools.
function toolTreeLayoutKind(node) {
  if (!node) return "single";
  if (node.type === "leaf") return node.kind === "files" ? "files" : "single";
  return sidebarTreeHasHorizontalSplit(node) ? "wide" : "stack";
}

// The width (px) the old sidebar had, for the tools as migrated (`tools`), its
// dragged width `splitPx` (or null), in a window `viewportWidth` wide with the
// left sidebar open or not. Returns { px, shell }.
export function oldSidebarWidthPx(tools, splitPx, viewportWidth, leftSidebarOpen) {
  let vw = Number(viewportWidth);
  if (!Number.isFinite(vw) || vw <= 0) vw = SIDEBAR_REFERENCE_VIEWPORT_PX;
  let shell = vw - leftSidebarPx(vw, leftSidebarOpen);
  if (vw <= 640 || shell < SIDEBAR_SIDE_BY_SIDE_SHELL_PX) {
    vw = Math.max(vw, SIDEBAR_REFERENCE_VIEWPORT_PX);
    shell = vw - leftSidebarPx(vw, leftSidebarOpen);
  }
  const kind = toolTreeLayoutKind(tools);
  const clamp = (lo, v, hi) => Math.min(hi, Math.max(lo, v));
  // Never narrower than the tools need to be shown at all (MIN_TOOL_TILE_PX
  // each, which is a little over the sidebar's own floors), as far as the
  // chat keeps its 380 px: otherwise the migrated tools would be tucked away
  // on the very screen the sidebar showed them on.
  const fit = (v) => Math.max(v, Math.min(toolTreeMinWidthPx(tools), shell - 380 - SIDEBAR_RESIZER_PX));
  const px = Number(splitPx);
  if (Number.isFinite(px) && px > 0) {
    const minPx = kind === "wide" ? 480 : kind === "stack" ? 300 : 220;
    return { px: fit(clamp(minPx, px, Math.max(minPx, shell - 380 - SIDEBAR_RESIZER_PX))), shell };
  }
  const def =
    kind === "files" ? clamp(236, 0.165 * vw, 288) : kind === "wide" ? clamp(640, 0.54 * vw, 1080) : clamp(420, 0.34 * vw, 620);
  return { px: fit(Math.min(def, Math.max(0, shell - 420))), shell };
}

// The narrowest width (px) at which no tool tile of `node` is under
// MIN_TOOL_TILE_PX, with a resizer per side-by-side split.
export function toolTreeMinWidthPx(node) {
  if (!node || typeof node !== "object") return 0;
  if (node.type === "leaf") return isToolTileLeaf(node) ? MIN_TOOL_TILE_PX : 0;
  if (node.type !== "split") return 0;
  const a = toolTreeMinWidthPx(node.a);
  const b = toolTreeMinWidthPx(node.b);
  if (node.dir !== "horizontal") return Math.max(a, b);
  const r = clampTileRatio(node.ratio);
  return SIDEBAR_RESIZER_PX + Math.max(a / r, b / (1 - r));
}

// The old right sidebar's tool tree ({type:"leaf", id, tool} leaves, splits as
// here) as tool tile leaves bound to `podId` (a tool leaf always names one).
// Unknown tools, a tool seen twice, and Preview when `allowPreview` is false
// or `skipPreview` is set are dropped; single-child splits collapse.
function sidebarTreeToToolTiles(node, ctx) {
  if (!node || typeof node !== "object" || Array.isArray(node)) return null;
  if (node.type === "leaf") {
    const tool = typeof node.tool === "string" ? node.tool : "";
    if (!SIDEBAR_TOOL_KINDS.includes(tool) || ctx.seen.has(tool)) return null;
    if (tool === "preview" && (!ctx.allowPreview || ctx.skipPreview)) return null;
    ctx.seen.add(tool);
    const id = tool === "terminal" && !ctx.ids.has(SIDEBAR_TERMINAL_TILE_ID) ? SIDEBAR_TERMINAL_TILE_ID : undefined;
    return createToolTileLeaf(tool, ctx.podId, { id });
  }
  if (node.type === "split") {
    const a = sidebarTreeToToolTiles(node.a, ctx);
    const b = sidebarTreeToToolTiles(node.b, ctx);
    if (!a || !b) return a || b;
    return {
      type: "split",
      id: nextTileNodeId("split"),
      // The old sidebar read a split with no direction as stacked.
      dir: node.dir === "horizontal" ? "horizontal" : "vertical",
      ratio: clampTileRatio(node.ratio),
      a,
      b,
    };
  }
  return null;
}

// One-time move of the old right sidebar's tools into the grid. `rawLayout` is
// the stored value of ratchet.wsTileLayout ({ root, lastFocusedTool } as JSON,
// or null), `chatRoot` the grid as it is. Opts: `podId` (the focused chat's Pod,
// which the migrated tiles follow), `splitPx` (the sidebar's dragged width, or
// null), `viewportWidth` and `leftSidebarOpen` (the window now; see
// oldSidebarWidthPx), `allowPreview` (false only when the server is known to
// have Preview off).
// Returns { root, status }:
//   - "moved": the sidebar's tools sit on the right of the grid in a horizontal
//     split, in their old arrangement, the chat side keeping the share it had
//     (oldSidebarWidthPx), at least MIGRATED_CHAT_RATIO_MIN; but lowered
//     further (down to CHAT_TILE_RATIO_MIN) when the tools need more room to
//     be shown in the window the migration runs in, as long as the chat keeps
//     MIN_CHAT_TILE_BESIDE_TOOLS_PX there;
//   - "none": nothing to move (no stored layout, the sidebar hidden, unreadable
//     JSON, no usable tool); `root` is `chatRoot`;
//   - "wait": the sidebar had tools but no Pod is known yet to show them; call
//     again once the Pods are loaded.
// A Preview the grid already has for `podId` is kept and the sidebar's dropped
// (one Preview tile per Pod); the terminal takes the id "sidebar" so it keeps
// the sidebar's tmux view.
export function migrateSidebarLayout(chatRoot, rawLayout, opts = {}) {
  const none = { root: chatRoot || null, status: "none" };
  if (rawLayout === null || rawLayout === undefined || rawLayout === "") return none;
  let parsed;
  try {
    parsed = typeof rawLayout === "string" ? JSON.parse(rawLayout) : rawLayout;
  } catch {
    return none;
  }
  if (!parsed || typeof parsed !== "object" || Array.isArray(parsed)) return none;
  const oldRoot = parsed.root;
  if (!oldRoot || typeof oldRoot !== "object") return none;
  const podId = String(opts.podId || "");
  const ids = new Set(collectTileLeaves(chatRoot).map((l) => l.id));
  const ctx = {
    podId: podId || "pending",
    allowPreview: opts.allowPreview !== false,
    skipPreview: Boolean(podId) && Boolean(findToolTileLeaf(chatRoot, "preview", podId)),
    seen: new Set(),
    ids,
  };
  const tools = sidebarTreeToToolTiles(oldRoot, ctx);
  if (!tools) return none;
  if (!podId) return { root: chatRoot || null, status: "wait" };
  if (!chatRoot) return { root: tools, status: "moved" };
  const { px, shell } = oldSidebarWidthPx(tools, opts.splitPx, opts.viewportWidth, opts.leftSidebarOpen);
  let chatRatio = Math.min(CHAT_TILE_RATIO_MAX, Math.max(MIGRATED_CHAT_RATIO_MIN, CHAT_TILE_RATIO_MIN, 1 - px / (shell - SIDEBAR_RESIZER_PX)));
  // The share is worked out for the sidebar's window (a 1600 px one below a
  // 1100 px shell); in the window the migration runs in, the tools are also
  // given what they need to be shown, as far as the chat keeps 380 px there,
  // so the default Files (16.5vw of 1600: 264 of 1306 px) is not 199.3 px and
  // tucked at 1280 with the left sidebar open.
  const vwNow = Number(opts.viewportWidth);
  if (Number.isFinite(vwNow) && vwNow > 0) {
    const availNow = workspaceShellPx(vwNow, opts.leftSidebarOpen) - SIDEBAR_RESIZER_PX;
    const need = toolTreeMinWidthPx(tools);
    if (availNow > 0 && availNow - need >= MIN_CHAT_TILE_BESIDE_TOOLS_PX) {
      chatRatio = Math.max(CHAT_TILE_RATIO_MIN, Math.min(chatRatio, 1 - need / availNow));
    }
  }
  return {
    root: { type: "split", id: nextTileNodeId("split"), dir: "horizontal", ratio: chatRatio, a: chatRoot, b: tools },
    status: "moved",
  };
}

// The narrowest chat tile (px) when the grid is `width` wide, with `gutterPx`
// taken by each side-by-side split's resizer; Infinity without a chat.
export function minChatTileWidthPx(node, width, gutterPx = 0) {
  if (!node) return Infinity;
  if (node.type === "leaf") return isChatTileLeaf(node) ? width : Infinity;
  if (node.type !== "split") return Infinity;
  if (node.dir !== "horizontal") {
    return Math.min(minChatTileWidthPx(node.a, width, gutterPx), minChatTileWidthPx(node.b, width, gutterPx));
  }
  const ratio = clampTileRatio(node.ratio);
  const avail = Math.max(0, width - gutterPx);
  return Math.min(minChatTileWidthPx(node.a, avail * ratio, gutterPx), minChatTileWidthPx(node.b, avail * (1 - ratio), gutterPx));
}

// ---- Where the grid tiles ---------------------------------------------------
// Decided from settled inputs only: the window's width, whether the left
// sidebar is open (its target state, not its width mid-animation) and the tree.
// Nothing here reads the page, so the answer is the same during the left
// sidebar's width animation as after it.
export const TILE_RESIZER_PX = SIDEBAR_RESIZER_PX;
// A tool tile never leaves a chat narrower than this (the old right sidebar
// kept the chat at shell - 380 px).
export const MIN_CHAT_TILE_BESIDE_TOOLS_PX = 380;
// A tool tile beside chats is never narrower than this; below it the tools
// tuck away (the switcher shows one at full width). At 200 px each tool is
// still usable: Files in its single-column layout (tree or file, with its
// toolbar), the Preview tile's compact bar (its container rules drop the
// extra controls under 320 px and the bar wraps, never overflowing), and
// about 25 columns of terminal. It is under the old right sidebar's
// narrowest (a 220 px drag, Files' default 16.5vw: 225 px at 1366), so the
// default Files tile stays shown on a laptop, while slivers of 91-189 px
// beside chats tuck away.
export const MIN_TOOL_TILE_PX = 200;
// A tool tile is never shorter than this (its title bar included); below it
// the tools tuck away as for MIN_TOOL_TILE_PX. At 180 px each tool is still
// usable: a terminal keeps about 8 rows under its title bar, Files its
// toolbar and three or four rows, the Preview tile its bar (two lines when
// it wraps) and a strip of the page, and a Webview tile about 145 px of its
// page. The usual layouts keep well over it: two tools stacked beside a chat
// get 331 px each at 1280x720 and three get 219 px; only four or more
// stacked tools on a window under about 820 px high, or a Restore of many
// views, tuck.
export const MIN_TOOL_TILE_HEIGHT_PX = 180;
// The height fit (fitTileTreeHeights) never takes a chat under this or under
// its stored height, whichever is less (its title bar, about three lines of
// the thread and the composer); it never pushes a chat up to it for its own
// sake (a chat grows only with a row or split a tool's floor makes grow).
export const MIN_CHAT_TILE_HEIGHT_PX = 200;
// The window's height the grid does not get: the app header (styles.css
// --header-h, which holds the workspace tabs too).
export const TILE_GRID_CHROME_PX = 52;
const MIN_CHAT_TILING_VIEWPORT_PX = 720;
const MIN_CHAT_TILING_SHELL_PX = 640;

// The grid's width: the window less the left sidebar when it is open (288 px,
// 230 px at 860 px and under), as styles.css lays it out once settled.
export function workspaceShellPx(viewportWidth, leftSidebarOpen) {
  const vw = Math.max(0, Number(viewportWidth) || 0);
  return Math.max(0, vw - leftSidebarPx(vw, leftSidebarOpen));
}

// The grid's height: the window less the header.
export function workspaceGridHeightPx(viewportHeight) {
  return Math.max(0, (Number(viewportHeight) || 0) - TILE_GRID_CHROME_PX);
}

// The grid as it is with every tool tile taken out (splits left with one side
// give way to it; split ids are kept), or null when it has no chat.
export function chatOnlyTileTree(root) {
  return pruneTileTree(root, (leaf) => (isChatTileLeaf(leaf) ? leaf : null));
}

// Each leaf's width (px) by tile id, for the leaves `keep` accepts, when the
// grid is `width` wide, with `gutterPx` taken by each side-by-side split's
// resizer.
function tileLeafWidthsPx(node, width, gutterPx, keep, out) {
  if (!node) return out;
  if (node.type === "leaf") {
    if (keep(node)) out.set(node.id, width);
    return out;
  }
  if (node.type !== "split") return out;
  if (node.dir !== "horizontal") {
    tileLeafWidthsPx(node.a, width, gutterPx, keep, out);
    tileLeafWidthsPx(node.b, width, gutterPx, keep, out);
    return out;
  }
  const ratio = clampTileRatio(node.ratio);
  const avail = Math.max(0, width - gutterPx);
  tileLeafWidthsPx(node.a, avail * ratio, gutterPx, keep, out);
  tileLeafWidthsPx(node.b, avail * (1 - ratio), gutterPx, keep, out);
  return out;
}

// Each leaf's height (px) by tile id, for the leaves `keep` accepts, when the
// grid is `height` high, with `gutterPx` taken by each stacked split's resizer.
function tileLeafHeightsPx(node, height, gutterPx, keep, out) {
  if (!node) return out;
  if (node.type === "leaf") {
    if (keep(node)) out.set(node.id, height);
    return out;
  }
  if (node.type !== "split") return out;
  if (node.dir === "horizontal") {
    tileLeafHeightsPx(node.a, height, gutterPx, keep, out);
    tileLeafHeightsPx(node.b, height, gutterPx, keep, out);
    return out;
  }
  const ratio = clampTileRatio(node.ratio);
  const avail = Math.max(0, height - gutterPx);
  tileLeafHeightsPx(node.a, avail * ratio, gutterPx, keep, out);
  tileLeafHeightsPx(node.b, avail * (1 - ratio), gutterPx, keep, out);
  return out;
}

// Each tool tile's height (px) by tile id when the grid is `height` high.
export function toolTileHeightsPx(node, height, gutterPx = 0, out = new Map()) {
  return tileLeafHeightsPx(node, height, gutterPx, isToolTileLeaf, out);
}

// True when a tool tile of `root` would be shorter than
// MIN_TOOL_TILE_HEIGHT_PX in a grid `height` high (half a pixel of slack),
// with the split ratios as they are (no fitting).
export function toolTilesTooShort(root, height) {
  for (const h of toolTileHeightsPx(root, height, TILE_RESIZER_PX).values()) {
    if (h < MIN_TOOL_TILE_HEIGHT_PX - 0.5) return true;
  }
  return false;
}

// Float slack (px) for the height fit: a ratio stored to leave a tool exactly
// at its floor must read as meeting it.
const TILE_FIT_EPS_PX = 1e-6;

// True when a tool tile of `root` is under MIN_TOOL_TILE_HEIGHT_PX (no slack
// beyond float rounding) in a grid `height` high, with the ratios as stored.
function toolTilesUnderHeightFloor(root, height) {
  for (const h of toolTileHeightsPx(root, height, TILE_RESIZER_PX).values()) {
    if (h < MIN_TOOL_TILE_HEIGHT_PX - TILE_FIT_EPS_PX) return true;
  }
  return false;
}

// What the height fit may not take from each chat of `root` in a grid
// `height` high, by tile id: its height under the stored ratios, or
// MIN_CHAT_TILE_HEIGHT_PX when that is less. A chat stored shorter keeps what
// it has and is never pushed up to it.
function chatHeightLimitsPx(root, height) {
  const out = tileLeafHeightsPx(root, height, TILE_RESIZER_PX, isChatTileLeaf, new Map());
  for (const [id, h] of out) out.set(id, Math.min(h, MIN_CHAT_TILE_HEIGHT_PX));
  return out;
}

// The least height `node` needs for every tool tile in it to have
// MIN_TOOL_TILE_HEIGHT_PX and every chat its limit (`limits`), its stacked
// splits within the ratio bounds (neither side over CHAT_TILE_RATIO_MAX).
// Memoised per node in `memo`. The fit gives each side of a split it moves
// exactly this much (or more), so a parent never counts on a child for room
// the child would not draw.
function tileNodeHeightNeedPx(node, limits, memo) {
  if (!node) return 0;
  if (memo.has(node)) return memo.get(node);
  let need = 0;
  if (node.type === "leaf") {
    need = isToolTileLeaf(node) ? MIN_TOOL_TILE_HEIGHT_PX : Math.max(0, limits.get(node.id) ?? 0);
  } else if (node.type === "split") {
    const a = tileNodeHeightNeedPx(node.a, limits, memo);
    const b = tileNodeHeightNeedPx(node.b, limits, memo);
    need = node.dir === "horizontal" ? Math.max(a, b) : TILE_RESIZER_PX + Math.max(a + b, a / CHAT_TILE_RATIO_MAX, b / CHAT_TILE_RATIO_MAX);
  }
  memo.set(node, need);
  return need;
}

// The least grid height in which `root`, shown in a grid `height` high, can
// give every tool tile MIN_TOOL_TILE_HEIGHT_PX without taking any chat under
// its limit (chatHeightLimitsPx: its stored height, at most
// MIN_CHAT_TILE_HEIGHT_PX), its stacked splits within the ratio bounds. The
// grid fits the floors exactly when this is no more than `height`
// (fitTileTreeHeights then draws them; tileLayoutMode tucks otherwise).
export function minTileTreeHeightPx(root, height) {
  const h = Math.max(0, Number(height) || 0);
  return tileNodeHeightNeedPx(root, chatHeightLimitsPx(root, h), new Map());
}

// The tree as it is shown in a grid `height` high. The fit exists only to give
// every tool tile MIN_TOOL_TILE_HEIGHT_PX where the grid can afford it:
//   - a layout whose stored ratios already give every tool its floor is
//     returned as it is (the same object);
//   - otherwise, when the grid is high enough (minTileTreeHeightPx), each
//     stacked split, from the top down, keeps its stored ratio if both sides
//     get what they need (tileNodeHeightNeedPx) and else is moved just to the
//     nearest ratio that gives them that, within the ratio bounds. A chat is
//     never taken under its height as stored or MIN_CHAT_TILE_HEIGHT_PX,
//     whichever is less. It is drawn taller than stored only where a tool's
//     floor makes the room it sits in grow: a side-by-side row has one
//     height (a chat beside a tool grows with it), and a stacked split gives
//     a side at most CHAT_TILE_RATIO_MAX (a chat under a tool gets the rest);
//   - when the grid is too short it is returned as it is (the tools tuck).
// Drawn heights follow the window's height continuously; side by side splits
// never move. The fit never changes the stored tree. The drawn tree is stored
// only by the user: a drag's first accepted move on a divider, or an accepted
// double-click, stores it with that split moved (the app's
// setupChatTileResizers), and from then on every ratio the drag stores keeps
// the whole tree drawn as stored (tileTreeShownAsStored).
export function fitTileTreeHeights(root, height) {
  const h = Math.max(0, Number(height) || 0);
  if (!root || root.type !== "split" || !toolTilesUnderHeightFloor(root, h)) return root;
  const memo = new Map();
  const limits = chatHeightLimitsPx(root, h);
  if (tileNodeHeightNeedPx(root, limits, memo) > h + TILE_FIT_EPS_PX) return root;
  return fitTileNodeHeight(root, h, limits, memo);
}

function fitTileNodeHeight(node, height, limits, memo) {
  if (!node || node.type !== "split") return node;
  if (node.dir === "horizontal") {
    const a = fitTileNodeHeight(node.a, height, limits, memo);
    const b = fitTileNodeHeight(node.b, height, limits, memo);
    return a === node.a && b === node.b ? node : { ...node, a, b };
  }
  const avail = Math.max(0, height - TILE_RESIZER_PX);
  const stored = clampTileRatio(node.ratio);
  let ratio = stored;
  if (avail > 0) {
    const needA = tileNodeHeightNeedPx(node.a, limits, memo);
    const needB = tileNodeHeightNeedPx(node.b, limits, memo);
    if (avail * stored < needA - TILE_FIT_EPS_PX || avail * (1 - stored) < needB - TILE_FIT_EPS_PX) {
      const lo = Math.max(CHAT_TILE_RATIO_MIN, needA / avail);
      const hi = Math.min(CHAT_TILE_RATIO_MAX, 1 - needB / avail);
      ratio = Math.min(Math.max(stored, lo), Math.max(lo, hi));
    }
  }
  const a = fitTileNodeHeight(node.a, avail * ratio, limits, memo);
  const b = fitTileNodeHeight(node.b, avail * (1 - ratio), limits, memo);
  if (ratio === stored && a === node.a && b === node.b) return node;
  return { ...node, ratio, a, b };
}

// True when every split of `root` is drawn at its stored ratio in a grid
// `height` high (fitTileTreeHeights leaves the whole tree as it is). A drag
// works on the drawn tree (fitTileTreeHeights), which its first accepted move
// stores with the dragged split moved (a click or a refused move stores
// nothing), and every ratio it stores must keep this so: then no other
// divider moves while one is dragged, and release stores what is shown.
export function tileTreeShownAsStored(root, height) {
  return fitTileTreeHeights(root, height) === root;
}

// The ratio a drag (or a double-click reset) of split `splitId` of `root`
// takes for a pointer asking `target`: `target` (clamped to the ratio bounds)
// when `allowed(tree with it)`, else the allowed ratio nearest to it on the
// way from the split's current ratio (the allowed ratios of one split, the
// others fixed, are a range, so a fast pointer stops at its edge rather than
// short of it). Null when the current ratio itself is not allowed or there is
// no such split: the drag does not move.
export function tileSplitDragRatio(root, splitId, target, allowed) {
  const split = findTileSplitById(root, splitId);
  if (!split) return null;
  const from = clampTileRatio(split.ratio);
  const to = clampTileRatio(target);
  if (allowed(setTileSplitRatio(root, splitId, to))) return to;
  if (!allowed(root)) return null;
  let ok = from;
  let bad = to;
  for (let i = 0; i < 40 && Math.abs(bad - ok) > 1e-9; i++) {
    const mid = (ok + bad) / 2;
    if (allowed(setTileSplitRatio(root, splitId, mid))) ok = mid;
    else bad = mid;
  }
  return ok;
}

// The box ({ width, height } px) of the leaf `tileId` of `root` laid out in a
// grid `width` x `height` with every tile side by side (resizers included),
// or null when it is not in the tree: a tile's size when it is not on screen
// (the tools tucked away, or one tile shown).
export function tileLeafBoxPx(root, tileId, width, height) {
  const keep = (leaf) => leaf.id === tileId;
  const w = tileLeafWidthsPx(root, width, TILE_RESIZER_PX, keep, new Map()).get(tileId);
  const h = tileLeafHeightsPx(root, height, TILE_RESIZER_PX, keep, new Map()).get(tileId);
  return w === undefined || h === undefined ? null : { width: w, height: h };
}

// Each chat tile's width (px) by tile id when the grid is `width` wide, with
// `gutterPx` taken by each side-by-side split's resizer.
export function chatTileWidthsPx(node, width, gutterPx = 0, out = new Map()) {
  return tileLeafWidthsPx(node, width, gutterPx, isChatTileLeaf, out);
}

// Each tool tile's width (px) by tile id, as chatTileWidthsPx.
export function toolTileWidthsPx(node, width, gutterPx = 0, out = new Map()) {
  return tileLeafWidthsPx(node, width, gutterPx, isToolTileLeaf, out);
}

// True when a tool tile of `root` would be narrower than MIN_TOOL_TILE_PX in
// a grid `width` wide (half a pixel of slack, as for chats).
export function toolTilesTooNarrow(root, width) {
  for (const w of toolTileWidthsPx(root, width, TILE_RESIZER_PX).values()) {
    if (w < MIN_TOOL_TILE_PX - 0.5) return true;
  }
  return false;
}

// True when showing the tool tiles of `root` in a grid `width` wide pushes a
// chat under MIN_CHAT_TILE_BESIDE_TOOLS_PX that is wider without them (half a
// pixel of slack, so a split made to leave exactly the minimum holds). Chats
// that are as narrow without the tools are no reason to tuck them away.
export function toolTilesSqueezeChats(root, width) {
  const withTools = chatTileWidthsPx(root, width, TILE_RESIZER_PX);
  const without = chatTileWidthsPx(chatOnlyTileTree(root), width, TILE_RESIZER_PX);
  for (const [id, w] of withTools) {
    if (w < MIN_CHAT_TILE_BESIDE_TOOLS_PX - 0.5 && w < (without.get(id) ?? Infinity) - 0.5) return true;
  }
  return false;
}

// The grid's layout mode for the tree `root` in a window `viewportWidth` wide
// (and `viewportHeight` high, when given) with the left sidebar open or not:
//   - "narrow" (phones and narrow windows: 720 px and under, or a grid under
//     640 px): one tile at a time, picked in the header's tile switcher;
//   - "tucked" (the tools do not fit: showing them would push a chat under
//     MIN_CHAT_TILE_BESIDE_TOOLS_PX that is wider without them, or a tool tile
//     would be narrower than MIN_TOOL_TILE_PX or shorter than
//     MIN_TOOL_TILE_HEIGHT_PX; nothing else tucks them, so
//     wherever every chat keeps that width and every tool its own they are
//     shown, and a chat split narrow enough to be under it without the tools
//     too never keeps them tucked): the chats are laid out as the grid with its tool tiles
//     taken out (chatOnlyTileTree, under the chat-only rules), and the header's
//     switcher shows one tool tile in place of them;
//   - "wide": every tile side by side.
// A grid of only tool tiles squeezes no chat, but its tool tiles keep their
// floors too: one too narrow or too short tucks them (the switcher shows one).
// Heights are those of the tree as drawn (fitTileTreeHeights): a tool short
// only because of a stacked split's ratio is given its floor and stays shown;
// only a grid too short for the floors (minTileTreeHeightPx: no ratios within
// the bounds could give every tool its floor without taking a chat under its
// limit) tucks them.
// Without a height (an older caller), only widths decide.
// True when `root` fits wide inside a grid box `width` x `height` (no tool
// tile squeezed under MIN_TOOL_TILE_PX x MIN_TOOL_TILE_HEIGHT_PX and no chat
// squeezed under MIN_CHAT_TILE_BESIDE_TOOLS_PX by tools).
function tileTreeFitsWideInBox(root, width, height, checkHeight = true) {
  const leaves = collectTileLeaves(root);
  if (!leaves.some(isToolTileLeaf)) return true;
  const tooShort = checkHeight && minTileTreeHeightPx(root, height) > height + TILE_FIT_EPS_PX;
  if (!leaves.some(isChatTileLeaf)) return !tooShort && !toolTilesTooNarrow(root, width);
  return !toolTilesSqueezeChats(root, width) && !toolTilesTooNarrow(root, width) && !tooShort;
}

export function tileLayoutMode(root, viewportWidth, leftSidebarOpen, viewportHeight) {
  const vw = Math.max(0, Number(viewportWidth) || 0);
  const shell = workspaceShellPx(vw, leftSidebarOpen);
  if (vw <= MIN_CHAT_TILING_VIEWPORT_PX || shell < MIN_CHAT_TILING_SHELL_PX) return "narrow";
  const vh = Number(viewportHeight);
  const hasHeight = Number.isFinite(vh) && vh > 0;
  return tileTreeFitsWideInBox(root, shell, hasHeight ? workspaceGridHeightPx(vh) : 0, hasHeight) ? "wide" : "tucked";
}

export function findTileLeafById(node, tileId) {
  if (!node || !tileId) return null;
  if (node.type === "leaf") return node.id === tileId ? node : null;
  if (node.type === "split") {
    return findTileLeafById(node.a, tileId) || findTileLeafById(node.b, tileId);
  }
  return null;
}

export function findTileLeafByBotId(node, botId) {
  if (!node || !botId) return null;
  if (node.type === "leaf") return node.botId === botId ? node : null;
  if (node.type === "split") {
    return findTileLeafByBotId(node.a, botId) || findTileLeafByBotId(node.b, botId);
  }
  return null;
}

export function findTileSplitById(node, splitId) {
  if (!node || !splitId || node.type !== "split") return null;
  if (node.id === splitId) return node;
  return findTileSplitById(node.a, splitId) || findTileSplitById(node.b, splitId);
}

export function replaceTileNodeById(node, targetId, replacement) {
  if (!node) return null;
  if (node.id === targetId) return replacement;
  if (node.type !== "split") return node;
  const nextA = replaceTileNodeById(node.a, targetId, replacement);
  const nextB = replaceTileNodeById(node.b, targetId, replacement);
  if (nextA === node.a && nextB === node.b) return node;
  return { ...node, a: nextA, b: nextB };
}

// Applies `fn` to every leaf, keeping untouched subtrees (and the root) identical.
export function mapTileLeaves(node, fn) {
  if (!node) return null;
  if (node.type === "leaf") return fn(node);
  if (node.type !== "split") return node;
  const nextA = mapTileLeaves(node.a, fn);
  const nextB = mapTileLeaves(node.b, fn);
  if (nextA === node.a && nextB === node.b) return node;
  return { ...node, a: nextA, b: nextB };
}

// Swaps the positions of two leaves (each keeps its id, so its DOM moves with it).
export function swapTileLeavesById(root, idA, idB) {
  const a = findTileLeafById(root, idA);
  const b = findTileLeafById(root, idB);
  if (!a || !b || a === b) return root;
  return mapTileLeaves(root, (l) => (l.id === idA ? b : l.id === idB ? a : l));
}

// Removes the leaf with `id === tileId` and lifts its surviving sibling in place
// of the parent split so no orphaned/single-child split ever remains.
export function removeTileLeafById(node, tileId) {
  if (!node) return null;
  if (node.type === "leaf") return node.id === tileId ? null : node;
  if (node.type !== "split") return null;
  const nextA = removeTileLeafById(node.a, tileId);
  const nextB = removeTileLeafById(node.b, tileId);
  if (!nextA && !nextB) return null;
  if (!nextA) return nextB;
  if (!nextB) return nextA;
  if (nextA === node.a && nextB === node.b) return node;
  return { ...node, a: nextA, b: nextB };
}

export function setTileSplitRatio(node, splitId, ratio) {
  if (!node) return null;
  const clamped = clampTileRatio(ratio);
  if (node.type === "split") {
    if (node.id === splitId) return { ...node, ratio: clamped };
    const nextA = setTileSplitRatio(node.a, splitId, clamped);
    const nextB = setTileSplitRatio(node.b, splitId, clamped);
    if (nextA === node.a && nextB === node.b) return node;
    return { ...node, a: nextA, b: nextB };
  }
  return node;
}

// Directional drop-zone math over a tile bounding rect:
//   - Center ~50% (nx in [0.25, 0.75] AND ny in [0.25, 0.75]) -> "center"
//   - Outer ~25% edges (with mitered corners choosing nearest edge) -> "top" | "bottom" | "left" | "right"
export function detectTileDropZone(rect, clientX, clientY) {
  if (!rect) return "center";
  const w = Math.max(1, Number(rect.width) || 1);
  const h = Math.max(1, Number(rect.height) || 1);
  const nx = Math.min(1, Math.max(0, (clientX - (Number(rect.left) || 0)) / w));
  const ny = Math.min(1, Math.max(0, (clientY - (Number(rect.top) || 0)) / h));
  if (nx >= 0.25 && nx <= 0.75 && ny >= 0.25 && ny <= 0.75) {
    return "center";
  }
  const dists = [
    ["top", ny],
    ["bottom", 1 - ny],
    ["left", nx],
    ["right", 1 - nx],
  ];
  let bestZone = "center";
  let bestDist = Infinity;
  for (const [z, d] of dists) {
    if (d < bestDist) {
      bestDist = d;
      bestZone = z;
    }
  }
  return bestZone;
}

// Canonical structural shape of a chat tile tree: compares split `dir` and ordered
// children (flattening collinear same-direction splits, which share the exact same
// 2D pane topology up to ratios) and leaf identity (`botId`, or `podId` for
// locked-pod placeholder leaves), ignoring ephemeral node `id`s and split `ratio`s.
export function chatTileTreeShape(node) {
  if (!node || typeof node !== "object") return "";
  if (node.type === "leaf") {
    // A tool tile is itself (two terminals of one Pod are two tmux views).
    if (isToolTileLeaf(node)) return `L(tool:${node.id})`;
    const botId = typeof node.botId === "string" ? node.botId.trim() : "";
    const podId = typeof node.podId === "string" ? node.podId.trim() : "";
    const ident = botId ? `bot:${botId}` : podId ? `pod:${podId}` : "";
    return `L(${ident})`;
  }
  if (node.type === "split") {
    const dir = node.dir === "vertical" ? "vertical" : "horizontal";
    const parts = [];
    const collect = (n) => {
      if (n && typeof n === "object" && n.type === "split") {
        const nDir = n.dir === "vertical" ? "vertical" : "horizontal";
        if (nDir === dir) {
          collect(n.a);
          collect(n.b);
          return;
        }
      }
      parts.push(chatTileTreeShape(n));
    };
    collect(node.a);
    collect(node.b);
    return `S(${dir},${parts.join(",")})`;
  }
  return "";
}

// Pure drop mutation on `root`:
//   - Dropping a bot onto its own tile (any zone) is a no-op (keeps focus on that tile).
//   - Dropping onto `zone === "center"` of another tile swaps if `botId` is already
//     open in a different tile, or replaces `targetTile`'s bot if not yet open.
//     A tool tile is never replaced: an open chat swaps places with it, and a
//     chat that is not open yet cannot be dropped on its center (a no-op).
//   - Dropping onto `"top" | "bottom" | "left" | "right"` moves `botId` (pruning its
//     old leaf first if already open elsewhere) into a new 50/50 split on that edge,
//     unless the resulting layout is structurally isomorphic to `root` (a no-op that
//     preserves `root`, `focusedTileId`, and existing split ratios untouched).
// Never leaves duplicate botIds in the tree.
export function applyTileDrop(root, focusedTileId, targetTileId, zone, botId, podId = "") {
  const bid = String(botId || "");
  if (!bid) return { root, focusedTileId, changed: false };
  if (!root) {
    const leaf = createTileLeaf(bid, podId);
    return { root: leaf, focusedTileId: leaf.id, changed: true };
  }
  const target = findTileLeafById(root, targetTileId);
  if (!target) return { root, focusedTileId, changed: false };
  if (isChatTileLeaf(target) && target.botId === bid) {
    return { root, focusedTileId: target.id, changed: false };
  }
  const existing = findTileLeafByBotId(root, bid);
  if (zone === "center" && isToolTileLeaf(target)) {
    if (!existing) return { root, focusedTileId, changed: false };
    const swapped = swapTileLeavesById(root, existing.id, target.id);
    if (chatTileTreeShape(swapped) === chatTileTreeShape(root)) {
      return { root, focusedTileId, changed: false };
    }
    return { root: swapped, focusedTileId: existing.id, changed: true };
  }
  if (zone === "center") {
    let nextRoot = root;
    if (existing && existing.id !== target.id) {
      // Swap the two open tiles cleanly without losing either pane or duplicating.
      const swappedExisting = { ...existing, botId: target.botId };
      if (target.podId) swappedExisting.podId = target.podId;
      else delete swappedExisting.podId;
      const swappedTarget = { ...target, botId: bid };
      if (podId) swappedTarget.podId = String(podId);
      else if (existing.podId) swappedTarget.podId = existing.podId;
      else delete swappedTarget.podId;
      nextRoot = replaceTileNodeById(nextRoot, existing.id, swappedExisting);
      nextRoot = replaceTileNodeById(nextRoot, target.id, swappedTarget);
    } else {
      const replaced = { ...target, botId: bid };
      if (podId) replaced.podId = String(podId);
      else delete replaced.podId;
      nextRoot = replaceTileNodeById(nextRoot, target.id, replaced);
    }
    if (chatTileTreeShape(nextRoot) === chatTileTreeShape(root)) {
      return { root, focusedTileId, changed: false };
    }
    return { root: nextRoot, focusedTileId: target.id, changed: true };
  }

  // Directional edge split: "left" | "right" | "top" | "bottom"
  const workingRoot = existing ? removeTileLeafById(root, existing.id) : root;
  const targetNow = findTileLeafById(workingRoot, targetTileId);
  if (!targetNow) {
    const fallback = createTileLeaf(bid, podId);
    if (chatTileTreeShape(fallback) === chatTileTreeShape(root)) {
      return { root, focusedTileId, changed: false };
    }
    return { root: fallback, focusedTileId: fallback.id, changed: true };
  }
  const dir = zone === "left" || zone === "right" ? "horizontal" : "vertical";
  const newFirst = zone === "left" || zone === "top";
  if (existing) {
    const simSplit = {
      type: "split",
      id: "sim-split",
      dir,
      ratio: 0.5,
      a: newFirst ? existing : targetNow,
      b: newFirst ? targetNow : existing,
    };
    const simRoot = replaceTileNodeById(workingRoot, targetTileId, simSplit);
    if (chatTileTreeShape(simRoot) === chatTileTreeShape(root)) {
      return { root, focusedTileId, changed: false };
    }
  }
  // Preserve existing leaf ID when moving an already-open tile so its mounted DOM
  // (scroll state, rendered visuals, unsent composer state) can re-parent intact.
  const newLeaf = createTileLeaf(bid, podId || (existing && existing.podId) || "", existing ? existing.id : "");
  const splitNode = {
    type: "split",
    id: nextTileNodeId("split"),
    dir,
    ratio: 0.5,
    a: newFirst ? newLeaf : targetNow,
    b: newFirst ? targetNow : newLeaf,
  };
  const nextRoot = replaceTileNodeById(workingRoot, targetTileId, splitNode);
  if (chatTileTreeShape(nextRoot) === chatTileTreeShape(root)) {
    return { root, focusedTileId, changed: false };
  }
  return { root: nextRoot, focusedTileId: newLeaf.id, changed: true };
}

// Pure simulation helper: returns true whenever dropping `draggedBotId` onto
// `(targetTileId, zone)` does not change the layout or produces a tree structurally
// isomorphic to `root` (without mutating state, ID counters, or localStorage).
export function isChatTileDropNoOp(root, draggedBotId, targetTileId, zone, podId = "") {
  const savedSeq = tileNodeSeq;
  try {
    const res = applyTileDrop(root, "", targetTileId, zone, draggedBotId, podId);
    return !res.changed || chatTileTreeShape(res.root) === chatTileTreeShape(root);
  } finally {
    tileNodeSeq = savedSeq;
  }
}

// Pure drop of a tool tile. `item` is either an open tool tile to move
// ({ tileId }) or a new one ({ kind, podId, follow? }, or { kind: "webview",
// podId, view }).
//   - Center of another tile: an open tool tile swaps places with it; a new
//     one is refused (it never replaces a tile, so nothing is closed by a drop).
//   - An edge: the tile goes there in a new 50/50 split (an open one keeps its
//     leaf id, so its terminal and DOM survive the move).
//   - A new Preview for a Pod that already has one moves that one instead, as
//     does a new Webview for a Pod and view that has one.
//   - Isomorphic results are no-ops, as for chats.
// The chat focus (`focusedTileId`) is returned unchanged; `toolTileId` names
// the tile that was moved or added.
export function applyToolTileDrop(root, focusedTileId, targetTileId, zone, item) {
  const unchanged = (toolTileId = "") => ({ root, focusedTileId, toolTileId, changed: false });
  const it = item || {};
  let moving = it.tileId ? findTileLeafById(root, it.tileId) : null;
  if (it.tileId && (!moving || !isToolTileLeaf(moving))) return unchanged();
  if (!moving) {
    if (!TOOL_TILE_KINDS.includes(it.kind) || !it.podId) return unchanged();
    if (it.kind === "webview" && !isValidViewName(it.view)) return unchanged();
    if (it.kind === "preview") moving = findToolTileLeaf(root, "preview", it.podId);
    if (it.kind === "webview") moving = findWebviewTileLeaf(root, it.podId, it.view);
  }
  if (!root) {
    const leaf = createToolTileLeaf(it.kind, it.podId, { view: it.view });
    return { root: leaf, focusedTileId, toolTileId: leaf.id, changed: true };
  }
  const target = findTileLeafById(root, targetTileId);
  if (!target) return unchanged();
  if (moving && moving.id === target.id) return unchanged(moving.id);
  if (zone === "center") {
    if (!moving) return unchanged();
    const swapped = swapTileLeavesById(root, moving.id, target.id);
    if (chatTileTreeShape(swapped) === chatTileTreeShape(root)) return unchanged(moving.id);
    return { root: swapped, focusedTileId, toolTileId: moving.id, changed: true };
  }
  const workingRoot = moving ? removeTileLeafById(root, moving.id) : root;
  const targetNow = findTileLeafById(workingRoot, targetTileId);
  if (!targetNow) return unchanged();
  const dir = zone === "left" || zone === "right" ? "horizontal" : "vertical";
  const newFirst = zone === "left" || zone === "top";
  const newLeaf = moving || createToolTileLeaf(it.kind, it.podId, { view: it.view });
  const splitNode = {
    type: "split",
    id: nextTileNodeId("split"),
    dir,
    ratio: 0.5,
    a: newFirst ? newLeaf : targetNow,
    b: newFirst ? targetNow : newLeaf,
  };
  const nextRoot = replaceTileNodeById(workingRoot, targetTileId, splitNode);
  if (chatTileTreeShape(nextRoot) === chatTileTreeShape(root)) return unchanged(moving ? moving.id : "");
  return { root: nextRoot, focusedTileId, toolTileId: newLeaf.id, changed: true };
}

// Dry run of applyToolTileDrop (restores the id counter, never mutates).
export function isToolTileDropNoOp(root, item, targetTileId, zone) {
  const savedSeq = tileNodeSeq;
  try {
    const res = applyToolTileDrop(root, "", targetTileId, zone, item);
    return !res.changed || chatTileTreeShape(res.root) === chatTileTreeShape(root);
  } finally {
    tileNodeSeq = savedSeq;
  }
}

// Makes sure `root` holds at least one chat leaf: when it has none (only tool
// tiles, or nothing), a chat leaf for `botId` is added on the left. Returns the
// tree and the id of a chat leaf to focus ("" when there is no bot to show).
export function ensureChatTileLeaf(root, botId, podId = "") {
  const first = firstChatTileLeaf(root);
  if (first) return { root, chatTileId: first.id, added: false };
  if (!botId) return { root, chatTileId: "", added: false };
  const leaf = createTileLeaf(botId, podId);
  if (!root) return { root: leaf, chatTileId: leaf.id, added: true };
  return {
    root: { type: "split", id: nextTileNodeId("split"), dir: "horizontal", ratio: 0.5, a: leaf, b: root },
    chatTileId: leaf.id,
    added: true,
  };
}

// A tool leaf checked against the Pods that exist (`ctx.podExists(podId)`):
//   - Deleted Pod: the leaf goes.
//   - Locked Pod: the leaf stays, as the sidebar's tools and chat tiles do; the
//     app shows the lock screen in it and drops its connection.
//   - A second Preview for one Pod, or a second Webview for one Pod and view,
//     goes (`seenKeys` is shared with the pass). A Webview whose view is no
//     longer configured stays: the app says so in it.
export function reconcileToolTileLeaf(leaf, ctx, seenKeys = new Set()) {
  if (!isToolTileLeaf(leaf)) return null;
  const exists = (id) => Boolean(id) && Boolean(ctx && ctx.podExists && ctx.podExists(id));
  const podId = leaf.podId || "";
  if (!exists(podId)) return null;
  const key = toolLeafUniqueKey(leaf.kind, podId, leaf.view);
  if (key) {
    if (seenKeys.has(key)) return null;
    seenKeys.add(key);
  }
  // A Files leaf's previewed file goes with its Pod (it would never be opened
  // again).
  const dropFile = Boolean(leaf.file) && !exists(leaf.file.podId);
  if (!dropFile && !leaf.follow) return leaf;
  const next = { ...leaf, podId };
  delete next.follow;
  if (dropFile) delete next.file;
  return next;
}

// Sidebar / link selection rule within a workspace's tree:
//   - If `botId` is already open in any leaf, focus that existing leaf (no duplicate).
//   - If `root` is empty, create a single chat leaf for `botId`.
//   - If only tool tiles are open, place the chat leaf beside them.
//   - Otherwise, open a new chat leaf beside the focused (or first) chat leaf so
//     existing conversations stay in their workspace until closed.
export function selectBotInTileTree(root, focusedTileId, botId, podId = "") {
  const bid = String(botId || "");
  if (!bid) return { root, focusedTileId, focusedExisting: false, prevBotId: "" };
  if (!root) {
    const leaf = createTileLeaf(bid, podId);
    return { root: leaf, focusedTileId: leaf.id, focusedExisting: false, prevBotId: "" };
  }
  const existing = findTileLeafByBotId(root, bid);
  if (existing) {
    if (podId && existing.podId !== podId) {
      const stamped = { ...existing, podId: String(podId) };
      return {
        root: replaceTileNodeById(root, existing.id, stamped),
        focusedTileId: existing.id,
        focusedExisting: true,
        prevBotId: existing.botId,
      };
    }
    return { root, focusedTileId: existing.id, focusedExisting: true, prevBotId: existing.botId };
  }
  const focusedLeaf = findTileLeafById(root, focusedTileId);
  const target = (isChatTileLeaf(focusedLeaf) && focusedLeaf) || firstChatTileLeaf(root);
  if (!target) {
    // Only tool tiles are open: the chat goes beside them.
    const res = ensureChatTileLeaf(root, bid, podId);
    return { root: res.root, focusedTileId: res.chatTileId, focusedExisting: false, prevBotId: "" };
  }
  const newLeaf = createTileLeaf(bid, podId);
  const splitNode = {
    type: "split",
    id: nextTileNodeId("split"),
    dir: "horizontal",
    ratio: 0.5,
    a: target,
    b: newLeaf,
  };
  return {
    root: replaceTileNodeById(root, target.id, splitNode),
    focusedTileId: newLeaf.id,
    focusedExisting: false,
    prevBotId: "",
  };
}

// Closes `tileId`, lifting its sibling (or leaving `null` when the last tile
// closes). Closing a chat tile moves focus to an adjacent chat leaf, or `""`
// when no chat leaf remains; closing a tool tile leaves the chat focus alone.
export function closeTileInTree(root, focusedTileId, tileId) {
  const target = findTileLeafById(root, tileId);
  if (!target) return { root, focusedTileId, closedLeaf: null };
  if (isToolTileLeaf(target)) {
    return { root: removeTileLeafById(root, tileId), focusedTileId, closedLeaf: target };
  }
  const leaves = collectChatTileLeaves(root);
  const idx = leaves.findIndex((l) => l.id === tileId);
  if (idx === -1) return { root, focusedTileId, closedLeaf: null };
  const closedLeaf = leaves[idx];
  const nextRoot = removeTileLeafById(root, tileId);
  const nextLeaves = collectChatTileLeaves(nextRoot);
  let nextFocusId = nextLeaves.length ? focusedTileId : "";
  if (nextLeaves.length && !nextLeaves.some((l) => l.id === nextFocusId)) {
    const pick = nextLeaves[Math.min(idx, nextLeaves.length - 1)] || nextLeaves[0];
    nextFocusId = pick ? pick.id : "";
  }
  return { root: nextRoot, focusedTileId: nextFocusId, closedLeaf };
}

// Validates and normalizes every leaf with `mapValidLeaf(leaf) -> Leaf | null`,
// pruning any leaf that returns null and lifting surviving siblings cleanly.
export function pruneTileTree(node, mapValidLeaf) {
  if (!node || typeof node !== "object") return null;
  if (node.type === "leaf") {
    return mapValidLeaf(node) || null;
  }
  if (node.type === "split") {
    const nextA = pruneTileTree(node.a, mapValidLeaf);
    const nextB = pruneTileTree(node.b, mapValidLeaf);
    if (!nextA && !nextB) return null;
    if (!nextA) return nextB;
    if (!nextB) return nextA;
    const dir = node.dir === "vertical" ? "vertical" : "horizontal";
    const ratio = clampTileRatio(node.ratio);
    if (nextA === node.a && nextB === node.b && dir === node.dir && ratio === node.ratio) {
      return node;
    }
    return {
      type: "split",
      id: String(node.id || nextTileNodeId("split")),
      dir,
      ratio,
      a: nextA,
      b: nextB,
    };
  }
  return null;
}

export function sanitizeTileTreeFromJSON(rawNode, seenNodeIds = new Set(), seenKeys = new Set()) {
  if (!rawNode || typeof rawNode !== "object") return null;
  if (rawNode.type === "leaf") {
    const kind = typeof rawNode.kind === "string" ? rawNode.kind.trim() : "";
    if (kind && kind !== "chat") {
      if (!TOOL_TILE_KINDS.includes(kind)) return null;
      const toolPodId = typeof rawNode.podId === "string" ? rawNode.podId.trim() : "";
      if (!toolPodId) return null;
      const view = kind === "webview" && typeof rawNode.view === "string" ? rawNode.view.trim() : "";
      if (kind === "webview" && !isValidViewName(view)) return null;
      const key = toolLeafUniqueKey(kind, toolPodId, view);
      if (key) {
        if (seenKeys.has(key)) return null;
        seenKeys.add(key);
      }
      // A tool leaf keeps its stored id only when that id is its own tmux view
      // id and no other node has it: ids that clean to the same view id
      // ("x.y" and "x_y", "sidebar" and "g-sidebar", long ids sharing their
      // first 40 characters) would otherwise share one controller and view.
      let toolId = typeof rawNode.id === "string" ? rawNode.id.trim() : "";
      if (!toolId || terminalViewIdForTile(toolId) !== toolId || seenNodeIds.has(toolId)) {
        do toolId = nextTileNodeId(kind);
        while (seenNodeIds.has(toolId));
      }
      seenNodeIds.add(toolId);
      return createToolTileLeaf(kind, toolPodId, { id: toolId, view, file: rawNode.file });
    }
    const botId = typeof rawNode.botId === "string" ? rawNode.botId.trim() : "";
    const podId = typeof rawNode.podId === "string" ? rawNode.podId.trim() : "";
    if (!botId && !podId) return null;
    const dedupeKey = botId ? `bot:${botId}` : `pod:${podId}`;
    if (seenKeys.has(dedupeKey)) return null;
    seenKeys.add(dedupeKey);
    let id = typeof rawNode.id === "string" ? rawNode.id.trim() : "";
    if (!id || seenNodeIds.has(id)) id = nextTileNodeId("leaf");
    seenNodeIds.add(id);
    return createTileLeaf(botId, podId, id);
  }
  if (rawNode.type === "split") {
    let id = typeof rawNode.id === "string" ? rawNode.id.trim() : "";
    if (!id || seenNodeIds.has(id)) id = nextTileNodeId("split");
    seenNodeIds.add(id);
    const dir = rawNode.dir === "vertical" ? "vertical" : "horizontal";
    const ratio = clampTileRatio(rawNode.ratio);
    const a = sanitizeTileTreeFromJSON(rawNode.a, seenNodeIds, seenKeys);
    const b = sanitizeTileTreeFromJSON(rawNode.b, seenNodeIds, seenKeys);
    if (!a && !b) return null;
    if (!a) return b;
    if (!b) return a;
    return { type: "split", id, dir, ratio, a, b };
  }
  return null;
}
