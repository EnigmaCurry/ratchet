// Zero-dependency hollow double-outline chamfered italic phosphor-beam typeface
// and responsive title layout engine for Ratchet's vector-CRT avatar shader.

export const RATCHET_CAP_HEIGHT = 165;
export const RATCHET_GLYPH_GAP = 13;
export const RATCHET_ITALIC_SHEAR = -0.44;
export const RATCHET_DEFAULT_CENTER_X = 640;
// Exact sheared span of "RATCHET" at 1.0x is 1152.0 - (-72.6) = 1224.6 world units
// (x in [27.7, 1252.3] within the [-60, 1340] full-TV viewport, matching original x=106).
export const RATCHET_DEFAULT_MAX_SPAN_X = 1226;
export const RATCHET_DEFAULT_TOP_Y = 1047;
export const RATCHET_DEFAULT_VERTICAL_SLACK = 72;
export const RATCHET_DEFAULT_BEAM_RADIUS = 3;
export const RATCHET_DEFAULT_MAX_CHARS = 26;
export const RATCHET_AMBER = Object.freeze([1, 0.48, 0.012]);

function defineGlyph(advance, paths) {
  const frozenPaths = paths.map((loop) => Object.freeze(loop.slice()));
  Object.defineProperties(frozenPaths, {
    advance: { value: advance, enumerable: false, writable: false },
    paths: { value: frozenPaths, enumerable: false, writable: false },
  });
  return Object.freeze(frozenPaths);
}

// Each glyph lives in a 0..advance x 0..165 design box (y=0 cap top, y=165 baseline).
// Closed polygon loops are flat [x0, y0, x1, y1, ...] arrays:
// - Original R, A, T, C, H, E coordinates are preserved verbatim from RatchetBeamRenderer.title().
// - All new letters, digits, and separators preserve the ~42-44 vertical stems,
//   ~35-40 horizontal bars, 45-degree industrial outer/inner chamfers, and simple non-intersecting loops.
export const RATCHET_GLYPHS = Object.freeze({
  // --- Letters A-Z ---
  A: defineGlyph(173, [
    [0, 165, 59, 0, 117, 0, 173, 165, 125, 165, 114, 135, 56, 135, 47, 165],
    [69, 98, 87, 47, 104, 98],
  ]),
  B: defineGlyph(156, [
    [0, 0, 124, 0, 150, 26, 150, 64, 132, 82, 156, 104, 156, 139, 130, 165, 0, 165],
    [43, 36, 98, 36, 108, 46, 108, 55, 98, 65, 43, 65],
    [43, 100, 103, 100, 113, 110, 113, 119, 103, 129, 43, 129],
  ]),
  C: defineGlyph(146, [
    [34, 0, 146, 0, 146, 40, 54, 40, 44, 50, 44, 116, 55, 126, 146, 126, 146, 165, 33, 165, 0, 134, 0, 32],
  ]),
  D: defineGlyph(154, [
    [0, 0, 120, 0, 154, 34, 154, 131, 120, 165, 0, 165],
    [44, 39, 98, 39, 110, 51, 110, 114, 98, 126, 44, 126],
  ]),
  E: defineGlyph(143, [
    [0, 0, 143, 0, 143, 38, 43, 38, 43, 64, 123, 64, 123, 101, 43, 101, 43, 127, 143, 127, 143, 165, 0, 165],
  ]),
  F: defineGlyph(139, [
    [0, 0, 139, 0, 139, 38, 43, 38, 43, 66, 121, 66, 121, 104, 43, 104, 43, 165, 0, 165],
  ]),
  G: defineGlyph(154, [
    [34, 0, 150, 0, 150, 38, 54, 38, 44, 48, 44, 118, 54, 128, 111, 128, 111, 102, 80, 102, 80, 68, 154, 68, 154, 141, 130, 165, 33, 165, 0, 134, 0, 32],
  ]),
  H: defineGlyph(153, [
    [0, 0, 44, 0, 44, 60, 109, 60, 109, 0, 153, 0, 153, 165, 109, 165, 109, 103, 44, 103, 44, 165, 0, 165],
  ]),
  I: defineGlyph(46, [
    [0, 0, 46, 0, 46, 165, 0, 165],
  ]),
  J: defineGlyph(138, [
    [94, 0, 138, 0, 138, 133, 106, 165, 32, 165, 0, 133, 0, 96, 43, 96, 43, 116, 53, 126, 84, 126, 94, 116],
  ]),
  K: defineGlyph(160, [
    [0, 0, 44, 0, 44, 68, 100, 0, 160, 0, 96, 75, 158, 165, 111, 165, 64, 101, 44, 101, 44, 165, 0, 165],
  ]),
  L: defineGlyph(136, [
    [0, 0, 44, 0, 44, 126, 136, 126, 136, 165, 0, 165],
  ]),
  M: defineGlyph(184, [
    [0, 0, 46, 0, 96, 84, 132, 0, 184, 0, 184, 165, 142, 165, 142, 70, 109, 144, 77, 144, 42, 80, 42, 165, 0, 165],
  ]),
  N: defineGlyph(158, [
    [0, 0, 45, 0, 115, 104, 115, 0, 158, 0, 158, 165, 113, 165, 43, 61, 43, 165, 0, 165],
  ]),
  O: defineGlyph(154, [
    [32, 0, 122, 0, 154, 32, 154, 133, 122, 165, 32, 165, 0, 133, 0, 32],
    [56, 39, 98, 39, 110, 51, 110, 114, 98, 126, 56, 126, 44, 114, 44, 51],
  ]),
  P: defineGlyph(158, [
    [0, 0, 132, 0, 158, 26, 158, 76, 126, 108, 43, 108, 43, 165, 0, 165],
    [43, 37, 114, 37, 114, 58, 99, 73, 43, 73],
  ]),
  Q: defineGlyph(168, [
    [32, 0, 118, 0, 150, 32, 150, 112, 138, 124, 168, 165, 120, 165, 107, 148, 91, 165, 32, 165, 0, 133, 0, 32],
    [56, 39, 94, 39, 106, 51, 106, 102, 86, 122, 56, 122, 44, 110, 44, 51],
  ]),
  R: defineGlyph(163, [
    [0, 0, 137, 0, 163, 25, 163, 73, 126, 107, 104, 107, 139, 165, 78, 165, 48, 110, 41, 110, 41, 165, 0, 165],
    [42, 37, 115, 37, 115, 56, 99, 72, 42, 72],
  ]),
  S: defineGlyph(148, [
    [28, 0, 146, 0, 146, 36, 50, 36, 42, 44, 42, 57, 50, 65, 120, 65, 148, 93, 148, 137, 120, 165, 2, 165, 2, 129, 98, 129, 106, 121, 106, 108, 98, 100, 28, 100, 0, 72, 0, 28],
  ]),
  T: defineGlyph(148, [
    [0, 0, 148, 0, 148, 40, 95, 40, 95, 165, 52, 165, 52, 40, 0, 40],
  ]),
  U: defineGlyph(152, [
    [0, 0, 44, 0, 44, 114, 56, 126, 96, 126, 108, 114, 108, 0, 152, 0, 152, 133, 120, 165, 32, 165, 0, 133],
  ]),
  V: defineGlyph(172, [
    [0, 0, 45, 0, 84, 114, 116, 0, 172, 0, 114, 165, 56, 165],
  ]),
  W: defineGlyph(202, [
    [0, 0, 43, 0, 66, 104, 83, 32, 111, 32, 133, 104, 150, 0, 202, 0, 160, 165, 115, 165, 99, 110, 84, 165, 40, 165],
  ]),
  X: defineGlyph(162, [
    [0, 0, 45, 0, 77, 46, 102, 0, 162, 0, 107, 83, 162, 165, 117, 165, 85, 119, 60, 165, 0, 165, 55, 83],
  ]),
  Y: defineGlyph(162, [
    [0, 0, 45, 0, 80, 54, 104, 0, 162, 0, 102, 96, 102, 165, 58, 165, 58, 96],
  ]),
  Z: defineGlyph(148, [
    [0, 0, 148, 0, 148, 38, 59, 127, 148, 127, 148, 165, 0, 165, 0, 127, 89, 38, 0, 38],
  ]),

  // --- Digits 0-9 ---
  "0": defineGlyph(144, [
    [30, 0, 114, 0, 144, 30, 144, 135, 114, 165, 30, 165, 0, 135, 0, 30],
    [40, 46, 50, 36, 81, 36, 40, 96],
    [104, 69, 104, 119, 94, 129, 63, 129],
  ]),
  "1": defineGlyph(116, [
    [8, 34, 42, 0, 84, 0, 84, 127, 116, 127, 116, 165, 0, 165, 0, 127, 42, 127, 42, 46, 8, 70],
  ]),
  "2": defineGlyph(146, [
    [22, 0, 118, 0, 146, 28, 146, 72, 118, 100, 50, 100, 42, 108, 42, 129, 146, 129, 146, 165, 0, 165, 0, 93, 28, 65, 96, 65, 104, 57, 104, 44, 96, 36, 4, 36, 4, 18],
  ]),
  "3": defineGlyph(146, [
    [22, 0, 120, 0, 146, 26, 146, 64, 128, 82, 146, 100, 146, 139, 120, 165, 22, 165, 4, 147, 4, 129, 94, 129, 104, 119, 104, 110, 94, 100, 34, 100, 34, 65, 94, 65, 104, 55, 104, 46, 94, 36, 4, 36, 4, 18],
  ]),
  "4": defineGlyph(154, [
    [62, 0, 138, 0, 138, 92, 154, 92, 154, 128, 138, 128, 138, 165, 96, 165, 96, 128, 0, 128, 0, 92],
    [46, 92, 96, 38, 96, 92],
  ]),
  "5": defineGlyph(146, [
    [0, 0, 142, 0, 142, 36, 42, 36, 42, 65, 118, 65, 146, 93, 146, 137, 118, 165, 22, 165, 2, 145, 2, 129, 96, 129, 104, 121, 104, 108, 96, 100, 0, 100],
  ]),
  "6": defineGlyph(148, [
    [28, 0, 140, 0, 140, 36, 50, 36, 42, 44, 42, 65, 120, 65, 148, 93, 148, 137, 120, 165, 28, 165, 0, 137, 0, 28],
    [50, 100, 98, 100, 106, 108, 106, 121, 98, 129, 50, 129, 42, 121, 42, 108],
  ]),
  "7": defineGlyph(144, [
    [0, 0, 144, 0, 144, 38, 78, 165, 32, 165, 96, 38, 0, 38],
  ]),
  "8": defineGlyph(148, [
    [26, 0, 122, 0, 148, 26, 148, 64, 130, 82, 148, 100, 148, 139, 122, 165, 26, 165, 0, 139, 0, 100, 18, 82, 0, 64, 0, 26],
    [52, 36, 96, 36, 106, 46, 106, 55, 96, 65, 52, 65, 42, 55, 42, 46],
    [52, 100, 96, 100, 106, 110, 106, 119, 96, 129, 52, 129, 42, 119, 42, 110],
  ]),
  "9": defineGlyph(148, [
    [28, 0, 120, 0, 148, 28, 148, 137, 120, 165, 8, 165, 8, 129, 98, 129, 106, 121, 106, 100, 28, 100, 0, 72, 0, 28],
    [50, 36, 98, 36, 106, 44, 106, 57, 98, 65, 50, 65, 42, 57, 42, 44],
  ]),

  // --- Common bot-name separators ---
  " ": defineGlyph(72, []),
  "-": defineGlyph(88, [
    [0, 65, 88, 65, 88, 101, 0, 101],
  ]),
  "_": defineGlyph(108, [
    [0, 130, 108, 130, 108, 165, 0, 165],
  ]),
  ".": defineGlyph(44, [
    [0, 123, 44, 123, 44, 165, 0, 165],
  ]),
  "/": defineGlyph(106, [
    [54, 0, 106, 0, 52, 165, 0, 165],
  ]),
  ":": defineGlyph(44, [
    [0, 32, 44, 32, 44, 74, 0, 74],
    [0, 123, 44, 123, 44, 165, 0, 165],
  ]),
  "+": defineGlyph(120, [
    [41, 23, 79, 23, 79, 64, 120, 64, 120, 102, 79, 102, 79, 143, 41, 143, 41, 102, 0, 102, 0, 64, 41, 64],
  ]),
  "#": defineGlyph(148, [
    [22, 0, 54, 0, 54, 33, 94, 33, 94, 0, 126, 0, 126, 33, 148, 33, 148, 63, 126, 63, 126, 102, 148, 102, 148, 132, 126, 132, 126, 165, 94, 165, 94, 132, 54, 132, 54, 165, 22, 165, 22, 132, 0, 132, 0, 102, 22, 102, 22, 63, 0, 63, 0, 33, 22, 33],
    [54, 63, 94, 63, 94, 102, 54, 102],
  ]),
});

function resolveGlyphSpec(entry) {
  if (!entry) return null;
  const paths = Array.isArray(entry.paths) ? entry.paths : Array.isArray(entry) ? entry : [];
  let advance = typeof entry.advance === "number" ? entry.advance : 0;
  if (!advance && paths.length > 0 && paths[0].length >= 2) {
    for (let i = 0; i < paths[0].length; i += 2) {
      if (paths[0][i] > advance) advance = paths[0][i];
    }
  }
  return { advance, paths };
}

/**
 * Normalizes arbitrary bot display names or IDs to a clean supported uppercase
 * wireframe title string, falling back to `fallback` ("RATCHET") if empty.
 */
export function normalizeRatchetTitleText(
  rawText,
  fallback = "RATCHET",
  maxChars = RATCHET_DEFAULT_MAX_CHARS
) {
  const limit = Number.isFinite(maxChars) && maxChars > 0 ? Math.floor(maxChars) : RATCHET_DEFAULT_MAX_CHARS;
  const cleanOne = (input) => {
    if (input == null) return "";
    const str = (typeof input === "string" ? input : String(input))
      .toUpperCase()
      .replace(/[\u2010-\u2015\u2212]+/g, "-")
      .replace(/\\/g, "/")
      .replace(/[\u00b7\u2022]+/g, ".")
      .replace(/[\s\u00a0]+/g, " ");
    let kept = "";
    for (const ch of str) {
      if (Object.prototype.hasOwnProperty.call(RATCHET_GLYPHS, ch)) {
        kept += ch;
      }
    }
    kept = kept.replace(/ {2,}/g, " ").trim();
    if (kept.length > limit) {
      kept = kept.slice(0, limit).trim();
    }
    return kept;
  };

  const primary = cleanOne(rawText);
  if (primary.length > 0) return primary;
  const secondary = cleanOne(fallback);
  return secondary.length > 0 ? secondary : "RATCHET";
}

/**
 * Measures the exact sheared bounding box, responsive scale factor, world placement,
 * phosphor beam radius, and closed world-space polygon loops for `rawText`.
 */
export function measureRatchetTitle(rawText, opts = {}) {
  const glyphs = opts.glyphs || RATCHET_GLYPHS;
  const fallback = opts.fallback !== undefined ? opts.fallback : "RATCHET";
  const maxChars = opts.maxChars ?? RATCHET_DEFAULT_MAX_CHARS;
  const text = normalizeRatchetTitleText(rawText, fallback, maxChars);

  const gap = opts.gap ?? RATCHET_GLYPH_GAP;
  const shear = opts.shear ?? RATCHET_ITALIC_SHEAR;
  const centerX = opts.centerX ?? RATCHET_DEFAULT_CENTER_X;
  const maxSpanX = opts.maxSpanX ?? RATCHET_DEFAULT_MAX_SPAN_X;
  const topY = opts.topY ?? RATCHET_DEFAULT_TOP_Y;
  const verticalSlack = opts.verticalSlack ?? RATCHET_DEFAULT_VERTICAL_SLACK;
  const baseRadius = opts.radius ?? RATCHET_DEFAULT_BEAM_RADIUS;

  let penX = 0;
  let rawMinX = Infinity;
  let rawMaxX = -Infinity;
  let rawMinY = Infinity;
  let rawMaxY = -Infinity;
  const rawLoops = [];
  let beamCount = 0;

  for (let i = 0; i < text.length; i++) {
    const ch = text[i];
    const spec = resolveGlyphSpec(glyphs[ch] || RATCHET_GLYPHS[ch]);
    if (!spec) continue;
    for (const path of spec.paths) {
      const pts = [];
      for (let j = 0; j < path.length; j += 2) {
        const gx = path[j];
        const gy = path[j + 1];
        const sx = penX + gx + shear * gy;
        if (sx < rawMinX) rawMinX = sx;
        if (sx > rawMaxX) rawMaxX = sx;
        if (gy < rawMinY) rawMinY = gy;
        if (gy > rawMaxY) rawMaxY = gy;
        pts.push([sx, gy]);
      }
      if (pts.length >= 3) {
        rawLoops.push(pts);
        beamCount += pts.length;
      }
    }
    penX += spec.advance + (i + 1 < text.length ? gap : 0);
  }

  if (!Number.isFinite(rawMinX) || !Number.isFinite(rawMaxX)) {
    rawMinX = 0;
    rawMaxX = Math.max(1, penX);
    rawMinY = 0;
    rawMaxY = RATCHET_CAP_HEIGHT;
  }

  const rawAdvanceWidth = penX;
  const rawSpanX = Math.max(1e-6, rawMaxX - rawMinX);
  const rawCenterX = 0.5 * (rawMinX + rawMaxX);
  const scale = rawSpanX > maxSpanX ? maxSpanX / rawSpanX : 1.0;
  const baseY = topY + (1 - scale) * verticalSlack;
  const originX = centerX - rawCenterX * scale;
  const beamRadius = baseRadius * Math.max(0.46, Math.pow(scale, 0.82));

  const loops = rawLoops.map((pts) =>
    pts.map(([sx, uy]) => [centerX + (sx - rawCenterX) * scale, baseY + uy * scale])
  );

  return {
    text,
    glyphCount: text.length,
    loopCount: loops.length,
    beamCount,
    rawAdvanceWidth,
    rawMinX,
    rawMaxX,
    rawSpanX,
    rawMinY,
    rawMaxY,
    scale,
    centerX,
    maxSpanX,
    originX,
    baseY,
    beamRadius,
    worldMinX: centerX + (rawMinX - rawCenterX) * scale,
    worldMaxX: centerX + (rawMaxX - rawCenterX) * scale,
    worldMinY: baseY + rawMinY * scale,
    worldMaxY: baseY + rawMaxY * scale,
    loops,
  };
}

/**
 * Emits all closed phosphor-beam contour loops for `rawText` into a RatchetBeamRenderer
 * (or any compatible target implementing `loop(color, pts, radius, gain)`).
 */
export function emitRatchetTitle(renderer, rawText, opts = {}) {
  const layout = measureRatchetTitle(rawText, opts);
  if (!renderer || typeof renderer.loop !== "function") {
    return layout;
  }
  const color = opts.color || RATCHET_AMBER;
  const gain = opts.gain ?? 1;
  for (const pts of layout.loops) {
    renderer.loop(color, pts, layout.beamRadius, gain);
  }
  return layout;
}
