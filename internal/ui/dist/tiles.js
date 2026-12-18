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
//   Leaf:  { type: "leaf", id: string, botId: string, podId?: string }
//   Split: { type: "split", id: string, dir: "horizontal" | "vertical", ratio: number, a: TileNode, b: TileNode }
//
// Split direction (`dir`) convention (layout axis of children `a` -> `b`):
//   - dir === "horizontal": side-by-side columns — `a` is LEFT, `b` is RIGHT
//                           (CSS flex-direction: row, col-resize vertical divider).
//   - dir === "vertical":   stacked rows        — `a` is TOP,  `b` is BOTTOM
//                           (CSS flex-direction: column, row-resize horizontal divider).
//   `ratio` is clamped to [0.15, 0.85] and represents `a`'s share (`b` gets `1 - ratio`).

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
  if (target.botId === bid) {
    return { root, focusedTileId: target.id, changed: false };
  }
  const existing = findTileLeafByBotId(root, bid);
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

// Sidebar / link selection rule:
//   - If `botId` is already open in any leaf, focus that existing leaf (no duplicate).
//   - Otherwise, load `botId` into the focused (or first) leaf.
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
  const leaves = collectTileLeaves(root);
  const target = findTileLeafById(root, focusedTileId) || leaves[0];
  if (!target) {
    const leaf = createTileLeaf(bid, podId);
    return { root: leaf, focusedTileId: leaf.id, focusedExisting: false, prevBotId: "" };
  }
  const updated = { ...target, botId: bid };
  if (podId) updated.podId = String(podId);
  else delete updated.podId;
  return {
    root: replaceTileNodeById(root, target.id, updated),
    focusedTileId: updated.id,
    focusedExisting: false,
    prevBotId: target.botId || "",
  };
}

// Closes `tileId` when >1 tiles exist, lifting its sibling and choosing an
// adjacent leaf when the closed tile held focus.
export function closeTileInTree(root, focusedTileId, tileId) {
  const leaves = collectTileLeaves(root);
  if (leaves.length <= 1) return { root, focusedTileId, closedLeaf: null };
  const idx = leaves.findIndex((l) => l.id === tileId);
  if (idx === -1) return { root, focusedTileId, closedLeaf: null };
  const closedLeaf = leaves[idx];
  const nextRoot = removeTileLeafById(root, tileId);
  const nextLeaves = collectTileLeaves(nextRoot);
  let nextFocusId = focusedTileId;
  if (!nextLeaves.some((l) => l.id === nextFocusId)) {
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
