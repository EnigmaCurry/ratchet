// node --test web/context-pie.test.mjs — context usage pie (web/context-pie.js).
import { test } from "node:test";
import assert from "node:assert/strict";
import * as P from "./context-pie.js";

test("normalizeContextUsage reads the server payload and rejects nothing usable", () => {
  assert.deepEqual(P.normalizeContextUsage({ tokens: 53000, window: 128000, compact_at: 89702, seq: 9 }), {
    tokens: 53000,
    window: 128000,
    compactAt: 89702,
    seq: 9,
  });
  assert.equal(P.normalizeContextUsage(null), null);
  assert.equal(P.normalizeContextUsage({ tokens: 5, window: 0 }), null);
  assert.equal(P.normalizeContextUsage({ tokens: -1, window: 10 }), null);
  assert.equal(P.normalizeContextUsage({ tokens: 1, window: 10, compact_at: 0 }).compactAt, 0);
  assert.equal(P.normalizeContextUsage({ tokens: 1, window: 10 }).compactAt, 0);
});

test("mergeContextUsage keeps the newest by seq", () => {
  const a = { tokens: 1, window: 10, compactAt: 75, seq: 5 };
  const b = { tokens: 2, window: 10, compactAt: 75, seq: 4 };
  const c = { tokens: 3, window: 10, compactAt: 75, seq: 6 };
  assert.equal(P.mergeContextUsage(a, b), a);
  assert.equal(P.mergeContextUsage(a, c), c);
  assert.equal(P.mergeContextUsage(null, b), b);
  assert.equal(P.mergeContextUsage(a, null), a);
});

test("formatTokens", () => {
  assert.equal(P.formatTokens(950), "950");
  assert.equal(P.formatTokens(1234), "1.2k");
  assert.equal(P.formatTokens(2000), "2k");
  assert.equal(P.formatTokens(53000), "53k");
  assert.equal(P.formatTokens(131072), "131k");
  assert.equal(P.formatTokens(1048576), "1.05M");
  assert.equal(P.formatTokens(1000000), "1M");
});

test("contextUsageView: percent, level and label against the exact trigger", () => {
  // compact_at is in tokens; the label also gives it as a share of the window.
  const v = P.contextUsageView({ tokens: 53000, window: 128000, compactAt: 72000 });
  assert.equal(v.pct, 41);
  assert.equal(v.level, "ok");
  assert.equal(v.label, "Context 41% — ~53k / 128k tokens · compacts at ~72k (56%)");
  assert.equal(v.thresholdFraction, 0.5625);
  // The >= boundary is the compactor's: one token short is not due.
  assert.equal(P.contextUsageView({ tokens: 12287, window: 32768, compactAt: 12288 }).level, "near");
  assert.equal(P.contextUsageView({ tokens: 12288, window: 32768, compactAt: 12288 }).level, "due");
  // A trigger that is not a whole percent of the window is honoured exactly
  // (37.5% here), where an int percent would have rounded it.
  assert.equal(P.contextUsageView({ tokens: 12450, window: 32768, compactAt: 12288 }).level, "due");
  // "near" starts 10% of the window before the trigger.
  assert.equal(P.contextUsageView({ tokens: 8999, window: 10000, compactAt: 10000 }).level, "ok");
  assert.equal(P.contextUsageView({ tokens: 9000, window: 10000, compactAt: 10000 }).level, "near");
  const over = P.contextUsageView({ tokens: 150, window: 100, compactAt: 75 });
  assert.equal(over.fraction, 1);
  assert.equal(over.pct, 150);
  assert.equal(P.contextUsageView({ tokens: 10, window: 100, compactAt: 0 }).label, "Context 10% — ~10 / 100 tokens");
  assert.equal(P.contextUsageView({ tokens: 10, window: 100, compactAt: 0 }).level, "ok");
  assert.equal(P.contextUsageView(null), null);
});

test("piePath fills clockwise from 12 o'clock", () => {
  assert.equal(P.piePath(0), "");
  assert.equal(P.piePath(0.25), "M8 8L8 1A7 7 0 0 1 15 8Z");
  assert.equal(P.piePath(0.5), "M8 8L8 1A7 7 0 0 1 8 15Z");
  assert.equal(P.piePath(0.75), "M8 8L8 1A7 7 0 1 1 1 8Z");
  assert.match(P.piePath(1), /^M8 1A7 7 0 1 1 8 15A7 7 0 1 1 8 1Z$/);
  assert.equal(P.piePath(2), P.piePath(1));
});

test("tickPath marks the threshold on the rim", () => {
  assert.equal(P.tickPath(0.75), "M4 8L0 8");
  assert.equal(P.tickPath(0), "");
  assert.equal(P.tickPath(1), "");
});

test("contextPieSVG", () => {
  assert.equal(P.contextPieSVG(null), "");
  const svg = P.contextPieSVG(P.contextUsageView({ tokens: 25, window: 100, compactAt: 75 }));
  assert.match(svg, /^<svg viewBox="0 0 16 16"[^>]*aria-hidden="true"/);
  assert.match(svg, /class="ctx-pie-fill" d="M8 8L8 1A7 7 0 0 1 15 8Z"/);
  assert.match(svg, /class="ctx-pie-tick" d="M4 8L0 8"/);
  assert.doesNotMatch(P.contextPieSVG(P.contextUsageView({ tokens: 0, window: 100, compactAt: 75 })), /ctx-pie-fill/);
});
