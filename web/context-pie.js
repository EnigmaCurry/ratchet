// Context usage pie: how full a bot's context is against its context window,
// as the server's compactor estimates it (internal/compaction ContextUsage, the
// same numbers its watermark check uses). Pure helpers, no DOM, so they are
// testable with `node --test web/context-pie.test.mjs`.

// normalizeContextUsage turns a `context_usage` payload ({tokens, window,
// compact_at, seq}; compact_at is the token count at which automatic
// compaction triggers) into {tokens, window, compactAt, seq}, or null when it
// carries nothing usable (no payload or no window).
export function normalizeContextUsage(raw) {
  if (!raw || typeof raw !== "object") return null;
  const window = Number(raw.window);
  const tokens = Number(raw.tokens);
  if (!Number.isFinite(window) || window <= 0 || !Number.isFinite(tokens) || tokens < 0) return null;
  const at = Number(raw.compact_at);
  return {
    tokens: Math.round(tokens),
    window: Math.round(window),
    compactAt: Number.isFinite(at) && at > 0 ? Math.round(at) : 0,
    seq: Number(raw.seq) || 0,
  };
}

// mergeContextUsage keeps the newer of two normalized usages by seq; a usage
// without a seq (0) never replaces one that has one.
export function mergeContextUsage(prev, next) {
  if (!next) return prev || null;
  if (!prev) return next;
  return next.seq >= prev.seq ? next : prev;
}

// formatTokens: 950 -> "950", 1234 -> "1.2k", 53000 -> "53k", 1048576 -> "1M".
export function formatTokens(n) {
  const v = Math.max(0, Math.round(Number(n) || 0));
  if (v < 1000) return String(v);
  if (v < 10_000) return `${trimZero((v / 1000).toFixed(1))}k`;
  if (v < 1_000_000) return `${Math.round(v / 1000)}k`;
  return `${trimZero((v / 1_000_000).toFixed(v < 10_000_000 ? 2 : 1))}M`;
}

function trimZero(s) {
  return s.includes(".") ? s.replace(/\.?0+$/, "") : s;
}

// How far before the compaction trigger the "near" colour starts, as a
// fraction of the window.
export const NEAR_MARGIN_FRACTION = 0.1;

// contextUsageView derives what the pie shows: the filled fraction (0..1), the
// whole percent, a level and the tooltip/aria label. The level compares tokens
// with the server's exact trigger (compactAt, in tokens): "due" at or past it
// (the compactor's own >=), "near" within NEAR_MARGIN_FRACTION of the window
// before it, else "ok".
export function contextUsageView(usage) {
  const u = usage && usage.window > 0 ? usage : null;
  if (!u) return null;
  const fraction = Math.min(1, Math.max(0, u.tokens / u.window));
  const pct = Math.round((u.tokens / u.window) * 100);
  const at = u.compactAt > 0 ? u.compactAt : 0;
  let level = "ok";
  if (at > 0 && u.tokens >= at) level = "due";
  else if (at > 0 && u.tokens >= at - u.window * NEAR_MARGIN_FRACTION) level = "near";
  const label =
    `Context ${pct}% — ~${formatTokens(u.tokens)} / ${formatTokens(u.window)} tokens` +
    (at > 0 ? ` · compacts at ~${formatTokens(at)} (${Math.round((at / u.window) * 100)}%)` : "");
  return { fraction, pct, level, label, thresholdFraction: at > 0 ? Math.min(1, at / u.window) : 0 };
}

const r2 = (n) => Math.round(n * 100) / 100;

// pointAt is the point at `fraction` of a full turn clockwise from 12 o'clock.
function pointAt(fraction, r, cx, cy) {
  const a = fraction * 2 * Math.PI;
  return [r2(cx + r * Math.sin(a)), r2(cy - r * Math.cos(a))];
}

// piePath is an SVG path for a wedge filling `fraction` of a circle clockwise
// from 12 o'clock: "" when empty, a full circle (two half arcs) when full.
export function piePath(fraction, r = 7, cx = 8, cy = 8) {
  const f = Math.min(1, Math.max(0, Number(fraction) || 0));
  if (f <= 0) return "";
  if (f >= 1) {
    return `M${cx} ${r2(cy - r)}A${r} ${r} 0 1 1 ${cx} ${r2(cy + r)}A${r} ${r} 0 1 1 ${cx} ${r2(cy - r)}Z`;
  }
  const [x, y] = pointAt(f, r, cx, cy);
  const large = f > 0.5 ? 1 : 0;
  return `M${cx} ${cy}L${cx} ${r2(cy - r)}A${r} ${r} 0 ${large} 1 ${x} ${y}Z`;
}

// tickPath is a short radial mark at the compaction threshold on the rim.
export function tickPath(fraction, r = 7, cx = 8, cy = 8) {
  const f = Number(fraction) || 0;
  if (f <= 0 || f >= 1) return "";
  const [x1, y1] = pointAt(f, r - 3, cx, cy);
  const [x2, y2] = pointAt(f, r + 1, cx, cy);
  return `M${x1} ${y1}L${x2} ${y2}`;
}

// contextPieSVG renders the 16x16 pie for a view (from contextUsageView):
// a faint full disc, the filled wedge, and the threshold tick.
export function contextPieSVG(view) {
  if (!view) return "";
  const wedge = piePath(view.fraction);
  const tick = tickPath(view.thresholdFraction);
  return (
    `<svg viewBox="0 0 16 16" width="16" height="16" aria-hidden="true" focusable="false">` +
    `<circle class="ctx-pie-bg" cx="8" cy="8" r="7"/>` +
    (wedge ? `<path class="ctx-pie-fill" d="${wedge}"/>` : "") +
    (tick ? `<path class="ctx-pie-tick" d="${tick}"/>` : "") +
    `</svg>`
  );
}
