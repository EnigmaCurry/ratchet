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
