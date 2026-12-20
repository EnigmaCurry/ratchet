// node --test web/shader-guard.test.mjs — the hang guard for bots' shaders
// (web/shader-guard.js), shared by the avatar's shader head and the live
// Shader view a Pod serves.
import { test } from "node:test";
import assert from "node:assert/strict";
import * as G from "./shader-guard.js";

test("guard trial: small probes end a trial that is far too slow", () => {
  assert.equal(G.probeSmall(16, 2), "");
  assert.match(G.probeSmall(64, 31), /too slow: 31 ms to draw 64 by 64 pixels/);
});

test("guard trial: the largest level within budget, and not the next when plainly too slow", () => {
  const px = [100, 400, 1600];
  assert.deepEqual(G.probeLevel(0, 2, 3, false, px), { keep: true, next: true, fail: "" });
  assert.deepEqual(G.probeLevel(1, 2, 7, true, px), { keep: true, next: false, fail: "" }, "7 ms x4 pixels is over 3 budgets");
  assert.deepEqual(G.probeLevel(2, 2, 2, true, px), { keep: true, next: false, fail: "" }, "the top level");
  assert.deepEqual(G.probeLevel(1, 2, 12, true, px), { keep: false, next: false, fail: "" }, "over budget with a best: keep the best");
  assert.deepEqual(G.probeLevel(0, 2, 12, false, px), { keep: true, next: false, fail: "" }, "the smallest a little over is let pass");
  const r = G.probeLevel(0, 2, 15, false, px, { describe: (l) => `at level ${l}` });
  assert.equal(r.fail, "too slow: 15 ms a frame at level 0, and the limit is 14");
  assert.equal(G.probeLevel(0, 2, 15, false, px, { budget: 10 }).keep, true, "a budget of its own");
});

test("guard watch: slow frames lower the level, and at the smallest it is switched off", () => {
  const px = [100, 400, 1600];
  const w = G.newWatch(2, 5);
  for (let i = 0; i < 60; i++) assert.equal(G.watchFrame(w, 5, px), "");
  assert.equal(w.level, 2);
  // Three very slow frames: fewer pixels, by the pixel ratio.
  G.watchFrame(w, 30, px);
  G.watchFrame(w, 30, px);
  assert.equal(w.level, 2);
  assert.equal(G.watchFrame(w, 30, px), "");
  assert.equal(w.level, 0, "30 ms at 1600 px is 7.5 at 400 (over), 1.9 at 100");
  // One frame over 400 ms counts as all the strikes; the smallest is off.
  const why = G.watchFrame(w, 500, px, { describe: (l) => `at level ${l}` });
  assert.equal(why, "it became too slow while running: 500 ms for a frame at level 0");
});

test("guard watch: being a little over for half a second lowers it too", () => {
  const px = [100, 400];
  const w = G.newWatch(1, 9);
  let why = "";
  for (let i = 0; i < 40 && w.level === 1; i++) why = G.watchFrame(w, 12, px);
  assert.equal(why, "");
  assert.equal(w.level, 0);
});

const memStorage = () => {
  const m = new Map();
  return { getItem: (k) => (m.has(k) ? m.get(k) : null), setItem: (k, v) => m.set(k, String(v)), removeItem: (k) => m.delete(k), m };
};

test("guard notes: a page that dies while a shader runs blocks it at the next load", () => {
  const st = memStorage();
  let now = 1000;
  const a = G.createGuardNotes("k", st, () => now);
  a.begin("s1");
  assert.equal(JSON.parse(st.getItem("k")).s1.s, "running");
  now += 1000;
  a.beat();
  assert.equal(JSON.parse(st.getItem("k")).s1.at, 2000);
  // The page dies (no end); a later page sweeps the stale note.
  now += G.GUARD_STALE_MS + 1;
  const b = G.createGuardNotes("k", st, () => now);
  assert.equal(b.blocked("s1"), true);
  assert.equal(b.blocked("s2"), false);
  b.reset();
  assert.equal(G.createGuardNotes("k", st, () => now).blocked("s1"), false, "Try again forgets");
});

test("guard notes: an ordinary end leaves nothing; block and endAll", () => {
  const st = memStorage();
  let now = 0;
  const n = G.createGuardNotes("k", st, () => now);
  n.begin("a");
  n.begin("b");
  n.end("a");
  assert.deepEqual(Object.keys(JSON.parse(st.getItem("k"))), ["b"]);
  n.block("c");
  n.endAll();
  assert.deepEqual(JSON.parse(st.getItem("k")), { c: { s: "blocked", at: 0 } });
  assert.equal(n.running.size, 0);
  // Old notes are dropped after a week.
  now = G.GUARD_KEEP_MS + 1;
  G.createGuardNotes("k", st, () => now).sweep();
  assert.deepEqual(JSON.parse(st.getItem("k")), {});
  // No storage at all: the guard is off, nothing throws.
  const off = G.createGuardNotes("k", null);
  off.begin("x");
  assert.equal(off.blocked("x"), false);
  off.reset();
});

test("hashOf is stable", () => {
  assert.equal(G.hashOf("abc"), G.hashOf("abc"));
  assert.notEqual(G.hashOf("abc"), G.hashOf("abd"));
  assert.match(G.hashOf(""), /^[0-9a-f]{16}$/);
});
