// Ratchet avatar customization engine — a zero-dependency ES module shared by
// web/avatar.js (the vector-CRT WebGL shader) and web/app.js (the bot settings
// studio). No CDN, no DOMParser requirement: the SVG compiler below ships its
// own tiny tag/attribute scanner plus a full SVG path grammar, so it runs
// identically in the browser and under Node (for `node --check` and tests).
//
// Exports:
//   RATCHET_THEMES / RATCHET_HEAD_SHAPES / RATCHET_TORSO_SHAPES
//   RATCHET_CHEST_STYLES / RATCHET_CHEST_ICONS
//   pickRandomRatchetTheme, normalizeRatchetConfig, resolveRatchetPalette
//   resolveRatchetMorph, morphHead3D, morphTorso2D, emitRatchetChestPlate
//   compileSvgToBeams

// ---------------------------------------------------------------------------
// Small math / color utilities
// ---------------------------------------------------------------------------

const clamp = (x, a, b) => (x < a ? a : x > b ? b : x);
const clamp01 = (v) => (v < 0 ? 0 : v > 1 ? 1 : v);
const smoothstep = (a, b, x) => {
  const t = clamp01((x - a) / (b - a));
  return t * t * (3 - 2 * t);
};
// 1 at x <= a, 0 at x >= b (smooth, kink-free falloff).
const falloff = (a, b, x) => 1 - smoothstep(a, b, x);
const mixPoint = (a, b, f) => [a[0] + (b[0] - a[0]) * f, a[1] + (b[1] - a[1]) * f];

const HEX_RE = /^#[0-9a-fA-F]{6}$/;
function hexToRgb(hex) {
  const h = String(hex || "").replace("#", "");
  if (h.length !== 6) return [1, 1, 1];
  return [
    parseInt(h.slice(0, 2), 16) / 255,
    parseInt(h.slice(2, 4), 16) / 255,
    parseInt(h.slice(4, 6), 16) / 255,
  ];
}

// ---------------------------------------------------------------------------
// 8 vector-CRT phosphor color themes
// ---------------------------------------------------------------------------

function theme(id, label, primaryHex, secondaryHex, accentHex, highlightHex, alertHex) {
  return Object.freeze({
    id,
    label,
    primaryHex,
    secondaryHex,
    accentHex,
    highlightHex,
    alertHex,
    primary: hexToRgb(primaryHex),
    secondary: hexToRgb(secondaryHex),
    accent: hexToRgb(accentHex),
    highlight: hexToRgb(highlightHex),
    alert: hexToRgb(alertHex),
  });
}

export const RATCHET_THEMES = Object.freeze([
  theme("classic", "Classic Phosphor", "#1fff4a", "#00c2ff", "#ff7a03", "#ffe803", "#ff1f03"),
  theme("amber-crt", "Vintage Amber CRT", "#ffb000", "#ff6a00", "#ffd447", "#fff2b2", "#ff2a1a"),
  theme("outrun", "Synthwave Outrun", "#ff2bd6", "#00e5ff", "#ff7b00", "#ffe600", "#ff1744"),
  theme("cobalt", "Cobalt Ice", "#38bdf8", "#6366f1", "#2dd4bf", "#e0f2fe", "#f43f5e"),
  theme("crimson", "Crimson Tactical", "#ff2a3c", "#ff7a1a", "#ffc400", "#ffe999", "#ff0055"),
  theme("emerald-gold", "Emerald & Gold", "#10b981", "#6ee7b7", "#f59e0b", "#fde047", "#ef4444"),
  theme("ultraviolet", "Ultraviolet Plasma", "#a855f7", "#ec4899", "#a3e635", "#22d3ee", "#fb7185"),
  theme("monochrome", "P4 White Phosphor", "#e2e8f0", "#94a3b8", "#38bdf8", "#ffffff", "#f87171"),
]);

export function pickRandomRatchetTheme() {
  return RATCHET_THEMES[Math.floor(Math.random() * RATCHET_THEMES.length)].id;
}

// ---------------------------------------------------------------------------
// Head & torso morph shapes
// ---------------------------------------------------------------------------

function headShape(id, label, morph) {
  return Object.freeze({ id, label, morph: Object.freeze(morph || {}) });
}
function torsoShape(id, label, morph) {
  return Object.freeze({ id, label, morph: Object.freeze(morph || {}) });
}

export const RATCHET_HEAD_SHAPES = Object.freeze([
  headShape("standard", "Standard Chassis", {}),
  headShape("warden", "Warden Tactician", { headHeight: 1.13, headWidth: 0.88, jawWidth: 0.85, crownScale: 1.12 }),
  headShape("titan", "Titan Heavy", { headWidth: 1.18, jawWidth: 1.24, headHeight: 0.92 }),
  headShape("scout", "Scout Drone", { headWidth: 0.91, headHeight: 0.93, eyeScale: 1.24, jawWidth: 0.8, crownScale: 0.88 }),
  headShape("visor", "Cyber Visor", { headWidth: 1.1, eyeHeightScale: 0.62, eyeScale: 1.12, jawWidth: 0.92 }),
  headShape("savant", "Savant Dome", { domeWidth: 1.22, headHeight: 1.1, jawWidth: 0.78, crownScale: 1.18 }),
]);

export const RATCHET_TORSO_SHAPES = Object.freeze([
  torsoShape("standard", "Standard Frame", {}),
  torsoShape("heavy", "Dreadnought Frame", { shoulderWidth: 1.18, chestScale: 1.08 }),
  torsoShape("sleek", "Stealth Frame", { shoulderWidth: 0.84, chestScale: 0.94 }),
  torsoShape("compact", "Utility Pod", { shoulderWidth: 0.9, torsoDrop: 24, chestScale: 1.12 }),
]);

export const RATCHET_CHEST_STYLES = Object.freeze([
  { id: "dispatch", label: "Mini-Bot Dispatch" },
  { id: "reactor", label: "Arc Reactor" },
  { id: "waveform", label: "Live Voice Waveform" },
  { id: "circuit", label: "Logic PCB Matrix" },
  { id: "icon", label: "Tech / Simple Icon" },
  { id: "svg", label: "Custom SVG Emblem" },
  { id: "none", label: "Minimalist Armor" },
]);

// ---------------------------------------------------------------------------
// 28 curated tech / simple-icons emblems (viewBox 0 0 24 24, stroke line-art)
// ---------------------------------------------------------------------------

function icon(id, label, svg) {
  return Object.freeze({ id, label, viewBox: "0 0 24 24", svg });
}

export const RATCHET_CHEST_ICONS = Object.freeze([
  icon("docker", "Docker", '<path d="M3 8h13.5a3 3 0 0 1 0 6H7.2l-2.7 2.9A4.6 4.6 0 0 1 3 8z"/><path d="M3 10.4h3.2M3 13h3.2M6.2 8v2.2M17 8v2.2M20.5 8v2.2M18.7 8v2.2"/>'),
  icon("kubernetes", "Kubernetes", '<path d="M12 3l8.2 4.7v8.6L12 21l-8.2-4.7V7.7L12 3z"/><path d="M12 3v9.3M12 12.3l8.2 4.7M12 12.3L3.8 17"/><circle cx="12" cy="12.3" r="2.7"/>'),
  icon("linux", "Linux", '<path d="M6 3h12v18H6z"/><path d="M9 6h6M9 9.2h6M9 12.4h6M9 15.6h6M9 18.4h4.5"/>'),
  icon("nixos", "NixOS", '<path d="M12 2l8.5 5v10L12 22l-8.5-5V7L12 2z"/><path d="M12 7l4.3 2.5v5L12 17l-4.3-2.5v-5L12 7z"/><path d="M12 2v5M12 17v5M3.5 7L12 12M20.5 7L12 12M3.5 17L12 12M20.5 17L12 12"/>'),
  icon("ubuntu", "Ubuntu", '<circle cx="12" cy="12" r="9"/><circle cx="12" cy="6.6" r="2.1"/><circle cx="6.6" cy="16" r="2.1"/><circle cx="17.4" cy="16" r="2.1"/>'),
  icon("git", "Git", '<path d="M3 4l9-2 9 2v16l-9 2-9-2V4z"/><path d="M12 2v20M3 4l6 6M6 8l3 2M6 10h3"/>'),
  icon("github", "GitHub", '<circle cx="12" cy="12" r="9"/><path d="M6.5 19c1-3 2.5-5 5.5-5s4.5 2 5.5 5M7.5 8.5c1.5 0 1.5 1.5 0 1.5s-1.5-1.5 0-1.5M16.5 8.5c-1.5 0-1.5 1.5 0 1.5s1.5-1.5 0-1.5"/>'),
  icon("gitlab", "GitLab", '<path d="M12 22L4.5 6.5l2.2-1 3 3.4L12 22z"/><path d="M12 22l7.5-15.5-2.2-1-3 3.4L12 22z"/><path d="M6.7 5.5l2.3-1 3 4.4M17.3 5.5L15 4.5l-3 4.4"/>'),
  icon("go", "Go", '<circle cx="12" cy="12" r="9"/><path d="M9 9c0-2 1.5-3 3-3s3 1 3 3-1 2-2 3h2M9 9c-2 0-2 2 0 2M12 15v1"/>'),
  icon("rust", "Rust", '<circle cx="12" cy="12" r="6.5"/><path d="M12 2v3M12 19v3M2 12h3M19 12h3M5 5l2 2M17 17l2 2M19 5l-2 2M7 17l-2 2"/>'),
  icon("python", "Python", '<path d="M9 3c-3 0-4 1.5-4 4v3h5v1H4c-2.5 0-4 1.5-4 4s1.5 4 4 4h2v-2.5c0-1.8 1.3-3.5 3-3.5h5c1.7 0 3-1.5 3-3V5c0-1.5-1-2-2-2H9z"/><circle cx="7.5" cy="7.5" r="1"/><circle cx="15" cy="15.5" r="1"/>'),
  icon("javascript", "JavaScript", '<rect x="3" y="3" width="18" height="18" rx="2"/><path d="M8 14v3h3M8 17l3-3M16 8v5c0 2 1 3 3 3"/>'),
  icon("typescript", "TypeScript", '<rect x="3" y="3" width="18" height="18" rx="2"/><path d="M8 14v3h3M8 17l3-3M15 8h3v8h-3"/>'),
  icon("postgresql", "PostgreSQL", '<ellipse cx="12" cy="6" rx="8" ry="3"/><path d="M4 6v6c0 1.7 3.6 3 8 3s8-1.3 8-3V6"/><path d="M4 12v6c0 1.7 3.6 3 8 3s8-1.3 8-3v-6"/>'),
  icon("sqlite", "SQLite", '<path d="M12 2c5 0 8 3 8 8 0 6-4 10-8 12-4-2-8-6-8-12 0-5 3-8 8-8z"/><path d="M12 6v12M8 9h8M9 13h6"/>'),
  icon("redis", "Redis", '<path d="M8 5l4-2 4 2v3l-4 2-4-2V5z"/><path d="M8 10l4 2 4-2v3l-4 2-4-2v-3z"/><path d="M8 15l4 2 4-2v3l-4 2-4-2v-3z"/>'),
  icon("nginx", "NGINX", '<path d="M4 4h16v16H4z"/><path d="M7 18V6l10 12V6"/>'),
  icon("cloudflare", "Cloudflare", '<path d="M6 17a4 4 0 0 1 0-8 5 5 0 0 1 9.6-1.4A4.5 4.5 0 0 1 17 17H6z"/><path d="M12 12l-1.5 3h3L12 18l-1-3h2z"/>'),
  icon("digitalocean", "DigitalOcean", '<path d="M12 2c4 4 8 8 8 12a8 8 0 0 1-16 0c0-1.2.3-2.3.7-3.3H8A5 5 0 1 0 12 7c-1.5-1.5-2.5-3.2-3-5h3z"/>'),
  icon("openai", "OpenAI", '<path d="M12 3l7.8 4.5v9L12 21l-7.8-4.5v-9L12 3z"/><path d="M12 7.5l4.5 2.6v5.2L12 17.9l-4.5-2.6V10.1L12 7.5z"/><path d="M12 12l-4.5-2.6M12 12l4.5-2.6M12 12v5.9"/>'),
  icon("terminal", "Terminal", '<rect x="3" y="4" width="18" height="16" rx="2"/><path d="M6.5 9l3 3-3 3M11.5 15h6"/>'),
  icon("shield", "Shield", '<path d="M12 2l8 3v6c0 5-3.4 9-8 11-4.6-2-8-6-8-11V5l8-3z"/><path d="M8.5 11.5l2.5 2.5 4.5-4.5"/>'),
  icon("bolt", "Bolt", '<path d="M13 2L4 14h6l-1 8 9-12h-6l1-8z"/>'),
  icon("wrench", "Wrench", '<path d="M14.5 5.5a4 4 0 0 0-5.6 4.9L4 15.3 6.7 18l4.9-4.9a4 4 0 0 0 4.9-5.6L14 10l-2-2 2.5-2.5z"/>'),
  icon("database", "Database", '<ellipse cx="12" cy="5" rx="8" ry="3"/><path d="M4 5v7c0 1.7 3.6 3 8 3s8-1.3 8-3V5"/><path d="M4 12v7c0 1.7 3.6 3 8 3s8-1.3 8-3v-7"/>'),
  icon("globe", "Globe", '<circle cx="12" cy="12" r="9"/><path d="M3 12h18M12 3c3 3 3 15 0 18M12 3c-3 3-3 15 0 18"/>'),
  icon("brain", "Brain", '<path d="M9 3a3 3 0 0 0-3 3c0 .6.2 1.2.5 1.7A3 3 0 0 0 5 11a3 3 0 0 0 1.5 5 3 3 0 0 0 5 2.4A3 3 0 0 0 16 16a3 3 0 0 0 1-5.3A3 3 0 0 0 16 6.5 3 3 0 0 0 15 3h-6z"/><path d="M9 7c1 0 2 1 2 2s-1 2-2 2M15 7c-1 0-2 1-2 2s1 2 2 2"/>'),
  icon("code", "Code", '<path d="M8 6L2 12l6 6M16 6l6 6-6 6M14 4l-4 16"/>'),
]);

// ---------------------------------------------------------------------------
// Config normalization & palette resolution
// ---------------------------------------------------------------------------

const FINE_MORPH_KEYS = ["headWidth", "headHeight", "jawWidth", "eyeScale", "crownScale", "shoulderWidth"];

function parseConfigObject(raw) {
  if (raw && typeof raw === "string") {
    const s = raw.trim();
    if (s.startsWith("{")) {
      try {
        const p = JSON.parse(s);
        if (p && typeof p === "object" && !Array.isArray(p)) return p;
      } catch {
        /* ignore */
      }
    }
    return {};
  }
  if (raw && typeof raw === "object" && !Array.isArray(raw)) return raw;
  return {};
}

/**
 * Normalizes a raw bot.avatar_config (JSON string or object) into the Ratchet
 * keys, accepting "theme" as a fallback alias for "ratchetTheme". Unknown or
 * missing keys fall back to safe defaults; fine morph multipliers are clamped
 * to [0.65, 1.45].
 */
export function normalizeRatchetConfig(raw, opts = {}) {
  const obj = parseConfigObject(raw);
  const themeId = obj.ratchetTheme || obj.theme || "classic";
  const ratchetTheme = RATCHET_THEMES.some((t) => t.id === themeId) ? themeId : "classic";
  const colors = obj.ratchetColors && typeof obj.ratchetColors === "object" ? obj.ratchetColors : {};
  const ratchetColors = {};
  for (const ch of ["primary", "secondary", "accent", "highlight"]) {
    const v = colors[ch];
    if (typeof v === "string" && HEX_RE.test(v.trim())) ratchetColors[ch] = v.trim().toLowerCase();
  }
  const headShape = RATCHET_HEAD_SHAPES.some((s) => s.id === obj.headShape) ? obj.headShape : "standard";
  const torsoShape = RATCHET_TORSO_SHAPES.some((s) => s.id === obj.torsoShape) ? obj.torsoShape : "standard";
  const chestStyle = RATCHET_CHEST_STYLES.some((s) => s.id === obj.chestStyle) ? obj.chestStyle : "dispatch";
  const chestIcon = typeof obj.chestIcon === "string" && obj.chestIcon.trim() ? obj.chestIcon : "docker";
  const chestSvg = typeof obj.chestSvg === "string" ? obj.chestSvg : "";
  const title = typeof obj.title === "string" ? obj.title : "";
  const fine = obj.ratchetMorph && typeof obj.ratchetMorph === "object" ? obj.ratchetMorph : {};
  const ratchetMorph = {};
  for (const k of FINE_MORPH_KEYS) {
    let v = Number(fine[k]);
    if (!Number.isFinite(v)) v = 1;
    ratchetMorph[k] = clamp(v, 0.65, 1.45);
  }
  return { ratchetTheme, ratchetColors, headShape, torsoShape, ratchetMorph, chestStyle, chestIcon, chestSvg, title };
}

/**
 * Resolves the final phosphor palette (float rgb triples + #RRGGBB hex) from a
 * normalized config: starts at the theme and overrides primary / secondary /
 * accent / highlight whenever ratchetColors supplies a valid #RRGGBB hex.
 */
export function resolveRatchetPalette(cfg) {
  const themeId = cfg && RATCHET_THEMES.some((t) => t.id === cfg.ratchetTheme) ? cfg.ratchetTheme : "classic";
  const t = RATCHET_THEMES.find((x) => x.id === themeId) || RATCHET_THEMES[0];
  const out = {
    primary: t.primary,
    secondary: t.secondary,
    accent: t.accent,
    highlight: t.highlight,
    alert: t.alert,
    primaryHex: t.primaryHex,
    secondaryHex: t.secondaryHex,
    accentHex: t.accentHex,
    highlightHex: t.highlightHex,
    alertHex: t.alertHex,
  };
  const colors = (cfg && cfg.ratchetColors) || {};
  for (const ch of ["primary", "secondary", "accent", "highlight"]) {
    const v = colors[ch];
    if (typeof v === "string" && HEX_RE.test(v.trim())) {
      out[ch] = hexToRgb(v.trim());
      out[ch + "Hex"] = v.trim().toLowerCase();
    }
  }
  return out;
}

/**
 * Combines a head/torso shape preset with the fine ratchetMorph multipliers
 * (already clamped by normalizeRatchetConfig) into the final morph factors.
 */
export function resolveRatchetMorph(cfg) {
  const hs = RATCHET_HEAD_SHAPES.find((s) => s.id === (cfg && cfg.headShape)) || RATCHET_HEAD_SHAPES[0];
  const ts = RATCHET_TORSO_SHAPES.find((s) => s.id === (cfg && cfg.torsoShape)) || RATCHET_TORSO_SHAPES[0];
  const fine = (cfg && cfg.ratchetMorph) || {};
  const f = (k) => (Number.isFinite(fine[k]) ? fine[k] : 1);
  const head = {
    headWidth: (hs.morph.headWidth || 1) * f("headWidth"),
    headHeight: (hs.morph.headHeight || 1) * f("headHeight"),
    jawWidth: (hs.morph.jawWidth || 1) * f("jawWidth"),
    eyeScale: (hs.morph.eyeScale || 1) * f("eyeScale"),
    crownScale: (hs.morph.crownScale || 1) * f("crownScale"),
    eyeHeightScale: hs.morph.eyeHeightScale || 1,
    domeWidth: hs.morph.domeWidth || 1,
  };
  const torso = {
    shoulderWidth: (ts.morph.shoulderWidth || 1) * f("shoulderWidth"),
    chestScale: ts.morph.chestScale || 1,
    torsoDrop: ts.morph.torsoDrop || 0,
  };
  return { head, torso };
}

// ---------------------------------------------------------------------------
// Head / torso morphs (smooth, kink-free region blending)
// ---------------------------------------------------------------------------

/**
 * Morphs a 3D head-space point around the head pivot (640, 425, 0): the upper
 * cranium (y < 360) scales by headHeight/headWidth (+ domeWidth near the top),
 * the lower jaw (y > 480) scales by jawWidth, and the mid-face (360..480)
 * blends smoothly so there are no kinks. Because the transformation is affine
 * in the crown region, crownRatchet coordinates and its slotY clip remain
 * consistent (the crown gear stays seated).
 */
export function morphHead3D(pt, morph) {
  if (!pt) return [0, 0, 0];
  if (!morph) return [pt[0], pt[1], pt[2] || 0];
  const PX = 640;
  const PY = 425;
  const dx = pt[0] - PX;
  const dy = pt[1] - PY;
  const z = pt[2] || 0;
  const craniumW = falloff(-65, 55, dy); // 1 cranium -> 0 jaw
  const jawW = smoothstep(-55, 65, dy); // 0 cranium -> 1 jaw
  const domeW = falloff(-140, -95, dy); // 1 near crown -> 0 by y ~330
  const headWidth = morph.headWidth || 1;
  const headHeight = morph.headHeight || 1;
  const jawWidth = morph.jawWidth || 1;
  const domeWidth = morph.domeWidth || 1;
  const xScale = (headWidth + (jawWidth - headWidth) * jawW) * (1 + (domeWidth - 1) * domeW);
  const yScale = 1 + (headHeight - 1) * craniumW;
  return [PX + dx * xScale, PY + dy * yScale, z];
}

/**
 * Morphs a 2D torso-space point: shoulderWidth widens/narrows the shoulder
 * band (y < ~900), chestScale scales the chest cavity around (645, 852), and
 * torsoDrop drops the shoulder assembly by N px.
 */
export function morphTorso2D(pt, morph) {
  if (!pt) return [0, 0];
  if (!morph) return [pt[0], pt[1]];
  const CX = 645;
  const CHEST_CY = 852;
  const dx = pt[0] - CX;
  const y = pt[1];
  const shoulderW = falloff(760, 900, y); // 1 at y <= 760 -> 0 at y >= 900
  const chestW = smoothstep(720, 780, y) * falloff(940, 1020, y); // 1 in chest, 0 outside
  const shoulderWidth = morph.shoulderWidth || 1;
  const chestScale = morph.chestScale || 1;
  const torsoDrop = morph.torsoDrop || 0;
  const x0 = CX + dx * (1 + (shoulderWidth - 1) * shoulderW);
  const xScale = 1 + (chestScale - 1) * chestW;
  const yScale = 1 + (chestScale - 1) * chestW;
  const x = CX + (x0 - CX) * xScale;
  const yy = CHEST_CY + (y - CHEST_CY) * yScale + torsoDrop * shoulderW;
  return [x, yy];
}

// ---------------------------------------------------------------------------
// Chest plate emitters (drawn into the RatchetBeamRenderer's beam budget)
// ---------------------------------------------------------------------------

function ringPtsAt(cx, cy, r, m, angle = 0) {
  return Array.from({ length: m }, (_, i) => [
    cx + r * Math.cos(angle + (2 * Math.PI * i) / m),
    cy + r * Math.sin(angle + (2 * Math.PI * i) / m),
  ]);
}

/**
 * Draws the chosen chest-plate style into a renderer exposing
 * line/loop/dot/ring/beam primitives (duck-typed like emitRatchetTitle).
 */
export function emitRatchetChestPlate(renderer, cfg, palette, chestScale, state = {}) {
  if (!renderer) return;
  const R = 108 * (chestScale || 1);
  const cx = 645;
  const cy = 852;
  const style = (cfg && cfg.chestStyle) || "dispatch";
  const P = palette || {};
  const primary = P.primary || [0.12, 1, 0.29];
  const secondary = P.secondary || [0, 0.76, 1];
  const accent = P.accent || [1, 0.48, 0.012];
  const highlight = P.highlight || [1, 0.91, 0.013];
  const t = state.t || 0;
  const open = state.openJaw || 0;
  const ring = (r, m, angle = 0) => ringPtsAt(cx, cy, r, m, angle);

  const drawBezel = (sides) => {
    renderer.loop(primary, ring(R * 0.92, sides, Math.PI / sides), 2.4, 0.88);
    renderer.line(secondary, [[cx - R * 0.92, cy - R * 0.32], [cx - R * 0.92 - 18, cy - R * 0.32]], 2.0, 0.68);
    renderer.line(secondary, [[cx + R * 0.92, cy - R * 0.32], [cx + R * 0.92 + 18, cy - R * 0.32]], 2.0, 0.68);
  };

  switch (style) {
    case "none":
      renderer.loop(primary, ring(R * 0.52, 6, Math.PI / 6), 2.2, 0.7);
      break;

    case "dispatch": {
      // Full-chest layout (restored from the pre-customization renderer): a
      // hexagon hub in the upper chest at (645, 757) fans three conduits out
      // to mini-bots spread across the chest cavity at x = 400 / 643 / 886,
      // y = 926. Unlike the centered badge styles it does not use the shared
      // (cx, cy, R) emblem frame; instead every anchor follows the chest
      // cavity through morphTorso2D, and each mini-bot is drawn rigidly
      // (uniform chestScale) around its morphed origin so shoulderWidth never
      // shears its antenna or ears. No bezel: the cavity frame is the bezel.
      const tm = state.torsoMorph || { shoulderWidth: 1, chestScale: chestScale || 1, torsoDrop: 0 };
      const T = (pt) => morphTorso2D(pt, tm);
      const cs = tm.chestScale || chestScale || 1;
      const phase = state.dispatch != null ? state.dispatch : 1.5;
      const hub = (r) => ringPtsAt(645, 757, r, 6).map(T);
      const hex = hub(55);
      renderer.loop(accent, hex, 3.4);
      // Conduit roots sit exactly on the drawn hex edges (lower-left, bottom,
      // lower-right) at the original y = 776 / 805 heights, so no gap opens
      // when shoulderWidth stretches the hub.
      const fEdge = (776 - 757) / (55 * Math.sin(Math.PI / 3));
      const roots = [mixPoint(hex[3], hex[2], fEdge), mixPoint(hex[1], hex[2], 0.5), mixPoint(hex[0], hex[1], fEdge)];
      if (phase < 1) renderer.loop(highlight, hub(8 + 35 * phase), 2, 1 - phase);
      for (let i = 0; i < 3; i++) {
        const o = T([400 + i * 243, 926]);
        const p = phase - i * 0.23;
        // Conduits land on the antenna cap (local y = -69, inside the cap's
        // -61..-71 band). The middle wire drops straight down the hub's
        // x = 645 axis, which crosses the cap of the x = 643 bot.
        const capY = o[1] - 69 * cs;
        const path = [
          [roots[0], T([574, 793]), T([424, 821]), [o[0], capY]],
          [roots[1], [roots[1][0], capY]],
          [roots[2], T([717, 793]), T([866, 821]), [o[0], capY]],
        ][i];
        renderer.line(accent, path, 2.15);
        if (p >= 0 && p < 0.65) {
          const u = (p / 0.65) * (path.length - 1);
          const j = Math.floor(u);
          renderer.dot(mixPoint(path[j], path[j + 1], u - j), highlight, 6);
        }
        const lit = Math.max(0, 1 - Math.abs(p - 0.74) * 1.9);
        const wire = lit > 0.5 ? highlight : primary;
        const L = ([a, b]) => [o[0] + a * cs, o[1] + b * cs];
        const bot = (pts) => pts.map(L);
        renderer.line(wire, bot([[-11, -61], [9, -61], [5, -71], [-5, -71], [-11, -61]]), 2);
        renderer.line(wire, bot([[0, -61], [0, -39]]), 2);
        renderer.loop(wire, bot([[-46, -23], [-32, -39], [31, -39], [46, -23], [46, 22], [32, 40], [-32, 40], [-46, 22]]), 2.3);
        renderer.line(wire, bot([[-46, -23], [0, -10], [46, -23]]), 2);
        for (const s of [-1, 1]) {
          renderer.line(wire, bot([[46 * s, -16], [63 * s, -13], [63 * s, 17], [46 * s, 21]]), 2);
          renderer.beam(L([13 * s, 7]), L([29 * s, 0]), highlight, 4 + lit * 2);
        }
        if (lit > 0) renderer.dot(L([0, 4]), accent, 20, 0.23 * lit);
      }
      break;
    }

    case "reactor": {
      const a1 = t * 1.2;
      const a2 = -t * 0.9;
      const seg = (r, n, angle) => {
        const pts = [];
        for (let i = 0; i < n; i++) {
          const a0 = angle + (2 * Math.PI * i) / n;
          const a1e = a0 + (2 * Math.PI) / n - 0.18;
          pts.push([cx + r * Math.cos(a0), cy + r * Math.sin(a0)], [cx + r * Math.cos(a1e), cy + r * Math.sin(a1e)]);
        }
        renderer.line(accent, pts, 2.4, 0.9);
      };
      seg(R * 0.62, 8, a1);
      seg(R * 0.44, 8, a2);
      for (let i = 0; i < 6; i++) {
        const a = a1 + (i * Math.PI) / 3;
        renderer.line(secondary, [[cx + R * 0.12 * Math.cos(a), cy + R * 0.12 * Math.sin(a)], [cx + R * 0.6 * Math.cos(a), cy + R * 0.6 * Math.sin(a)]], 1.7, 0.6);
      }
      const pulse = 0.8 + 0.2 * Math.sin(t * 4);
      renderer.loop(primary, ring(R * 0.2 * pulse, 6, t * 0.5), 2.6, 1);
      renderer.dot([cx, cy], highlight, 4.5, 0.9);
      break;
    }

    case "waveform": {
      renderer.loop(primary, ring(R * 0.85, 8, Math.PI / 8), 2.1, 0.75);
      const bars = 11;
      const bw = (R * 1.5) / bars;
      for (let i = 0; i < bars; i++) {
        const bx = cx - R * 0.75 + (i + 0.5) * bw;
        const env = Math.sin(i * 0.9 + t * 3) * 0.5 + 0.5;
        const amp = 0.15 + 0.55 * (0.25 + 0.75 * env) * (0.5 + 0.5 * open) * (0.7 + 0.3 * Math.sin(t * 5 - i));
        const h = R * amp;
        renderer.line(accent, [[bx, cy - h], [bx, cy + h]], 2.2, 0.85);
        renderer.dot([bx, cy + h], highlight, 2.2, 0.6);
      }
      renderer.line(secondary, [[cx - R * 0.75, cy], [cx + R * 0.75, cy]], 1.6, 0.5);
      break;
    }

    case "circuit": {
      renderer.loop(primary, ring(R * 0.34, 4, Math.PI / 4), 2.6, 1);
      renderer.loop(accent, ring(R * 0.16, 4, Math.PI / 4), 2.0, 0.8);
      renderer.dot([cx, cy], highlight, 3.5, 0.9);
      const pads = 8;
      for (let i = 0; i < pads; i++) {
        const a = (2 * Math.PI * i) / pads + Math.PI / pads;
        const x1 = cx + R * 0.34 * Math.cos(a);
        const y1 = cy + R * 0.34 * Math.sin(a);
        const x2 = cx + R * 0.8 * Math.cos(a);
        const y2 = cy + R * 0.8 * Math.sin(a);
        const midx = (x1 + x2) / 2;
        renderer.line(secondary, [[x1, y1], [midx, y1], [midx, y2], [x2, y2]], 1.8, 0.7);
      }
      for (let i = 0; i < pads; i++) {
        const a = (2 * Math.PI * i) / pads + Math.PI / pads;
        const blink = Math.floor(t * 2 + i * 0.5) % 2 ? highlight : accent;
        renderer.dot([cx + R * 0.82 * Math.cos(a), cy + R * 0.82 * Math.sin(a)], blink, 3.4, 0.9);
      }
      break;
    }

    case "icon":
    case "svg": {
      drawBezel(8);
      let polylines = [];
      if (style === "icon") {
        const iconDef = RATCHET_CHEST_ICONS.find((i) => i.id === (cfg && cfg.chestIcon)) || RATCHET_CHEST_ICONS[0];
        polylines = compileSvgToBeams(`<svg viewBox="${iconDef.viewBox}">${iconDef.svg}</svg>`, { cx, cy, R: R * 0.62 });
      } else {
        const svgText = (cfg && cfg.chestSvg) || "";
        if (svgText.trim()) polylines = compileSvgToBeams(svgText, { cx, cy, R: R * 0.62 });
      }
      for (const poly of polylines) {
        if (poly.length >= 2) renderer.line(highlight, poly, 1.9, 0.95);
      }
      break;
    }
  }
}

// ---------------------------------------------------------------------------
// Pure-JS SVG -> phosphor-beam polyline compiler (browser AND Node)
// ---------------------------------------------------------------------------

const IGNORED_CONTAINERS = new Set([
  "defs", "clippath", "mask", "style", "script", "title", "desc", "metadata",
  "symbol", "marker", "pattern", "filter", "lineargradient", "radialgradient",
  "stop", "font", "font-face", "text", "tspan",
]);

function decodeEntities(s) {
  return String(s).replace(/&#x([0-9a-fA-F]+);|&#(\d+);|&(amp|lt|gt|quot|apos);/g, (all, hex, dec, name) => {
    if (hex) return String.fromCodePoint(parseInt(hex, 16));
    if (dec) return String.fromCodePoint(parseInt(dec, 10));
    return { amp: "&", lt: "<", gt: ">", quot: '"', apos: "'" }[name] ?? all;
  });
}

function parseAttributes(s) {
  const out = {};
  const re = /([A-Za-z_:][A-Za-z0-9:._-]*)\s*=\s*(?:"([^"]*)"|'([^']*)')/g;
  let m;
  while ((m = re.exec(s))) {
    out[m[1].toLowerCase()] = decodeEntities(m[2] !== undefined ? m[2] : m[3]);
  }
  return out;
}

function scanTags(html) {
  const tags = [];
  const re = /<\s*(\/?)\s*([A-Za-z][A-Za-z0-9:._-]*)((?:"[^"]*"|'[^']*'|[^'">])*)>/g;
  let m;
  while ((m = re.exec(html))) {
    tags.push({
      closing: m[1] === "/",
      name: m[2].toLowerCase(),
      attrs: m[3],
      selfClosing: /\/\s*$/.test(m[3]),
    });
  }
  return tags;
}

function parseViewBox(vb, width, height) {
  if (vb) {
    const parts = String(vb).trim().split(/[\s,]+/).map(Number);
    if (parts.length === 4 && parts.every((n) => Number.isFinite(n))) {
      return { x: parts[0], y: parts[1], w: parts[2], h: parts[3] };
    }
  }
  const w = parseFloat(width);
  const h = parseFloat(height);
  if (Number.isFinite(w) && Number.isFinite(h) && w > 0 && h > 0) return { x: 0, y: 0, w, h };
  return null;
}

const IDENTITY = [1, 0, 0, 1, 0, 0]; // [a,b,c,d,e,f]
function applyMatrix(m, x, y) {
  return [m[0] * x + m[2] * y + m[4], m[1] * x + m[3] * y + m[5]];
}
function composeMatrix(m1, m2) {
  // m1 * m2 (apply m2 first, then m1)
  return [
    m1[0] * m2[0] + m1[2] * m2[1],
    m1[1] * m2[0] + m1[3] * m2[1],
    m1[0] * m2[2] + m1[2] * m2[3],
    m1[1] * m2[2] + m1[3] * m2[3],
    m1[0] * m2[4] + m1[2] * m2[5] + m1[4],
    m1[1] * m2[4] + m1[3] * m2[5] + m1[5],
  ];
}

function parseTransform(str) {
  if (!str) return IDENTITY.slice();
  let m = IDENTITY.slice();
  const re = /([A-Za-z]+)\s*\(([^)]*)\)/g;
  let match;
  while ((match = re.exec(str))) {
    const op = match[1].toLowerCase();
    const args = match[2].trim().split(/[\s,]+/).map(Number).filter((n) => Number.isFinite(n));
    let t;
    switch (op) {
      case "translate":
        t = [1, 0, 0, 1, args[0] || 0, args[1] || 0];
        break;
      case "scale":
        t = [args[0] ?? 1, 0, 0, args[1] !== undefined ? args[1] : args[0] ?? 1, 0, 0];
        break;
      case "rotate": {
        const rad = ((args[0] || 0) * Math.PI) / 180;
        const c = Math.cos(rad);
        const s = Math.sin(rad);
        if (args.length >= 3) {
          const cx = args[1];
          const cy = args[2];
          t = [c, s, -s, c, cx - cx * c + cy * s, cy - cx * s - cy * c];
        } else {
          t = [c, s, -s, c, 0, 0];
        }
        break;
      }
      case "skewx": {
        const k = Math.tan(((args[0] || 0) * Math.PI) / 180);
        t = [1, 0, k, 1, 0, 0];
        break;
      }
      case "skewy": {
        const k = Math.tan(((args[0] || 0) * Math.PI) / 180);
        t = [1, k, 0, 1, 0, 0];
        break;
      }
      case "matrix":
        t = [args[0] || 0, args[1] || 0, args[2] || 0, args[3] || 0, args[4] || 0, args[5] || 0];
        break;
      default:
        t = IDENTITY.slice();
    }
    m = composeMatrix(m, t);
  }
  return m;
}

function tokenizePath(d) {
  const tokens = [];
  const re = /[MmZzLlHhVvCcSsQqTtAa]|[-+]?(?:\d*\.\d+|\d+\.?)(?:[eE][-+]?\d+)?/g;
  let m;
  while ((m = re.exec(d))) {
    const tok = m[0];
    if (/[A-Za-z]/.test(tok)) tokens.push({ cmd: tok });
    else tokens.push({ num: parseFloat(tok) });
  }
  return tokens;
}

function midpoint(a, b) {
  return [(a[0] + b[0]) / 2, (a[1] + b[1]) / 2];
}

function controlDistance(a, b, c, d) {
  const dx = d[0] - a[0];
  const dy = d[1] - a[1];
  const len2 = dx * dx + dy * dy;
  const dist2 = (p) => {
    if (len2 < 1e-12) return (p[0] - a[0]) ** 2 + (p[1] - a[1]) ** 2;
    const tt = ((p[0] - a[0]) * dx + (p[1] - a[1]) * dy) / len2;
    const qx = a[0] + tt * dx;
    const qy = a[1] + tt * dy;
    return (p[0] - qx) ** 2 + (p[1] - qy) ** 2;
  };
  return Math.max(dist2(b), dist2(c));
}

function flattenCubic(p0, p1, p2, p3, tol = 0.5) {
  const out = [];
  const stack = [[p0, p1, p2, p3]];
  let guard = 0;
  while (stack.length && guard++ < 200000) {
    const [a, b, c, d] = stack.pop();
    if (controlDistance(a, b, c, d) <= tol * tol) {
      out.push([d[0], d[1]]);
    } else {
      const ab = midpoint(a, b);
      const bc = midpoint(b, c);
      const cd = midpoint(c, d);
      const abc = midpoint(ab, bc);
      const bcd = midpoint(bc, cd);
      const abcd = midpoint(abc, bcd);
      stack.push([abcd, bcd, cd, d]);
      stack.push([a, ab, abc, abcd]);
    }
  }
  return out;
}

function flattenQuad(p0, p1, p2, tol = 0.5) {
  // Degree-elevate the quadratic to a cubic, then reuse the cubic flattener.
  const c1 = [p0[0] + (2 / 3) * (p1[0] - p0[0]), p0[1] + (2 / 3) * (p1[1] - p0[1])];
  const c2 = [p2[0] + (2 / 3) * (p1[0] - p2[0]), p2[1] + (2 / 3) * (p1[1] - p2[1])];
  return flattenCubic(p0, c1, c2, p2, tol);
}

function endpointToCenterArc(x1, y1, x2, y2, rx, ry, phiDeg, fA, fS) {
  const phi = (phiDeg * Math.PI) / 180;
  const cosP = Math.cos(phi);
  const sinP = Math.sin(phi);
  const dx = (x1 - x2) / 2;
  const dy = (y1 - y2) / 2;
  const x1p = cosP * dx + sinP * dy;
  const y1p = -sinP * dx + cosP * dy;
  let rxx = Math.abs(rx);
  let ryy = Math.abs(ry);
  const lam = (x1p * x1p) / (rxx * rxx) + (y1p * y1p) / (ryy * ryy);
  if (lam > 1) {
    const s = Math.sqrt(lam);
    rxx *= s;
    ryy *= s;
  }
  const sign = fA !== fS ? 1 : -1;
  const num = rxx * rxx * ryy * ryy - rxx * rxx * y1p * y1p - ryy * ryy * x1p * x1p;
  const den = rxx * rxx * y1p * y1p + ryy * ryy * x1p * x1p;
  let coef = sign * Math.sqrt(Math.max(0, num / den));
  if (!Number.isFinite(coef)) coef = 0;
  const cxp = coef * ((rxx * y1p) / ryy);
  const cyp = coef * (-(ryy * x1p) / rxx);
  const cx = cosP * cxp - sinP * cyp + (x1 + x2) / 2;
  const cy = sinP * cxp + cosP * cyp + (y1 + y2) / 2;
  const angleOf = (ux, uy) => Math.atan2(uy, ux);
  const ux = (x1p - cxp) / rxx;
  const uy = (y1p - cyp) / ryy;
  const vx = (-x1p - cxp) / rxx;
  const vy = (-y1p - cyp) / ryy;
  let theta1 = angleOf(ux, uy);
  let delta = angleOf(vx, vy) - theta1;
  if (!fS && delta > 0) delta -= 2 * Math.PI;
  if (fS && delta < 0) delta += 2 * Math.PI;
  return { cx, cy, rx: rxx, ry: ryy, phi, theta1, delta };
}

function parsePathData(d) {
  const tokens = tokenizePath(d);
  const subpaths = [];
  let cur = [0, 0];
  let start = [0, 0];
  let sub = null;
  let prevCubicCtrl = null;
  let prevQuadCtrl = null;
  let i = 0;

  const addPt = (x, y) => {
    if (!sub) {
      sub = [[cur[0], cur[1]]];
      subpaths.push(sub);
    }
    sub.push([x, y]);
    cur = [x, y];
  };

  const num = () => (i < tokens.length && tokens[i].num !== undefined ? tokens[i++].num : NaN);
  const moreNums = () => i < tokens.length && tokens[i].cmd === undefined;

  while (i < tokens.length) {
    const t = tokens[i];
    if (t.cmd === undefined) {
      i++;
      continue;
    }
    const cmd = t.cmd;
    i++;
    const rel = cmd >= "a";
    const C = cmd.toUpperCase();

    if (C === "M") {
      let x = num();
      let y = num();
      if (rel) {
        x += cur[0];
        y += cur[1];
      }
      cur = [x, y];
      start = [x, y];
      sub = [[x, y]];
      subpaths.push(sub);
      while (moreNums()) {
        let px = num();
        let py = num();
        if (rel) {
          px += cur[0];
          py += cur[1];
        }
        addPt(px, py);
      }
      prevCubicCtrl = null;
      prevQuadCtrl = null;
    } else if (C === "L") {
      while (moreNums()) {
        let x = num();
        let y = num();
        if (rel) {
          x += cur[0];
          y += cur[1];
        }
        addPt(x, y);
      }
      prevCubicCtrl = null;
      prevQuadCtrl = null;
    } else if (C === "H") {
      while (moreNums()) {
        let x = num();
        if (rel) x += cur[0];
        addPt(x, cur[1]);
      }
      prevCubicCtrl = null;
      prevQuadCtrl = null;
    } else if (C === "V") {
      while (moreNums()) {
        let y = num();
        if (rel) y += cur[1];
        addPt(cur[0], y);
      }
      prevCubicCtrl = null;
      prevQuadCtrl = null;
    } else if (C === "C") {
      while (moreNums()) {
        const x1 = num();
        const y1 = num();
        const x2 = num();
        const y2 = num();
        const x = num();
        const y = num();
        const c1 = rel ? [x1 + cur[0], y1 + cur[1]] : [x1, y1];
        const c2 = rel ? [x2 + cur[0], y2 + cur[1]] : [x2, y2];
        const end = rel ? [x + cur[0], y + cur[1]] : [x, y];
        for (const p of flattenCubic(cur, c1, c2, end)) addPt(p[0], p[1]);
        prevCubicCtrl = c2;
        prevQuadCtrl = null;
      }
    } else if (C === "S") {
      while (moreNums()) {
        const x2 = num();
        const y2 = num();
        const x = num();
        const y = num();
        const c1 = prevCubicCtrl ? [2 * cur[0] - prevCubicCtrl[0], 2 * cur[1] - prevCubicCtrl[1]] : [cur[0], cur[1]];
        const c2 = rel ? [x2 + cur[0], y2 + cur[1]] : [x2, y2];
        const end = rel ? [x + cur[0], y + cur[1]] : [x, y];
        for (const p of flattenCubic(cur, c1, c2, end)) addPt(p[0], p[1]);
        prevCubicCtrl = c2;
        prevQuadCtrl = null;
      }
    } else if (C === "Q") {
      while (moreNums()) {
        const x1 = num();
        const y1 = num();
        const x = num();
        const y = num();
        const c = rel ? [x1 + cur[0], y1 + cur[1]] : [x1, y1];
        const end = rel ? [x + cur[0], y + cur[1]] : [x, y];
        for (const p of flattenQuad(cur, c, end)) addPt(p[0], p[1]);
        prevQuadCtrl = c;
        prevCubicCtrl = null;
      }
    } else if (C === "T") {
      while (moreNums()) {
        const x = num();
        const y = num();
        const c = prevQuadCtrl ? [2 * cur[0] - prevQuadCtrl[0], 2 * cur[1] - prevQuadCtrl[1]] : [cur[0], cur[1]];
        const end = rel ? [x + cur[0], y + cur[1]] : [x, y];
        for (const p of flattenQuad(cur, c, end)) addPt(p[0], p[1]);
        prevQuadCtrl = c;
        prevCubicCtrl = null;
      }
    } else if (C === "A") {
      while (moreNums()) {
        const rx = num();
        const ry = num();
        const rot = num();
        const laf = num();
        const sf = num();
        const x = num();
        const y = num();
        const end = rel ? [x + cur[0], y + cur[1]] : [x, y];
        if (rx === 0 || ry === 0 || (cur[0] === end[0] && cur[1] === end[1])) {
          addPt(end[0], end[1]);
        } else {
          const arc = endpointToCenterArc(cur[0], cur[1], end[0], end[1], rx, ry, rot, laf, sf);
          if (!arc) {
            addPt(end[0], end[1]);
          } else {
            const steps = Math.max(2, Math.ceil(Math.abs(arc.delta) / (Math.PI / 12)));
            const c = Math.cos(arc.phi);
            const s = Math.sin(arc.phi);
            for (let j = 1; j <= steps; j++) {
              const th = arc.theta1 + (arc.delta * j) / steps;
              const ex = arc.rx * Math.cos(th);
              const ey = arc.ry * Math.sin(th);
              addPt(arc.cx + c * ex - s * ey, arc.cy + s * ex + c * ey);
            }
          }
        }
        prevCubicCtrl = null;
        prevQuadCtrl = null;
      }
    } else if (C === "Z") {
      if (sub && sub.length) {
        const last = sub[sub.length - 1];
        if (last[0] !== start[0] || last[1] !== start[1]) sub.push([start[0], start[1]]);
      }
      cur = [start[0], start[1]];
      sub = null;
      prevCubicCtrl = null;
      prevQuadCtrl = null;
    }
  }
  return subpaths.filter((s) => s.length >= 2);
}

function parsePoints(str) {
  const nums = String(str || "").trim().split(/[\s,]+/).map(Number).filter((n) => Number.isFinite(n));
  const pts = [];
  for (let i = 0; i + 1 < nums.length; i += 2) pts.push([nums[i], nums[i + 1]]);
  return pts;
}

function ellipsePolygon(cx, cy, rx, ry) {
  const n = 24;
  const pts = [];
  for (let i = 0; i < n; i++) {
    const a = (2 * Math.PI * i) / n;
    pts.push([cx + rx * Math.cos(a), cy + ry * Math.sin(a)]);
  }
  pts.push(pts[0].slice());
  return pts;
}

function roundedRectPolygon(x, y, w, h, r) {
  const rr = clamp(r, 0, Math.min(w, h) / 2);
  const pts = [];
  const arc = (cx, cy, a0, a1) => {
    const steps = 6;
    for (let i = 0; i <= steps; i++) {
      const a = a0 + ((a1 - a0) * i) / steps;
      pts.push([cx + rr * Math.cos(a), cy + rr * Math.sin(a)]);
    }
  };
  pts.push([x + rr, y]);
  pts.push([x + w - rr, y]);
  arc(x + w - rr, y + rr, -Math.PI / 2, 0);
  pts.push([x + w, y + h - rr]);
  arc(x + w - rr, y + h - rr, 0, Math.PI / 2);
  pts.push([x + rr, y + h]);
  arc(x + rr, y + h - rr, Math.PI / 2, Math.PI);
  pts.push([x, y + rr]);
  arc(x + rr, y + rr, Math.PI, (3 * Math.PI) / 2);
  pts.push([x + rr, y]);
  return pts;
}

function buildShapePolyline(name, attrs, m) {
  const n = (v) => parseFloat(v);
  const mapM = (poly) => poly.map((p) => applyMatrix(m, p[0], p[1]));
  switch (name) {
    case "path": {
      const d = attrs.d;
      if (!d) return null;
      return parsePathData(d).map(mapM);
    }
    case "circle": {
      const cx = n(attrs.cx) || 0;
      const cy = n(attrs.cy) || 0;
      const r = n(attrs.r);
      if (!Number.isFinite(r) || r <= 0) return null;
      return [mapM(ellipsePolygon(cx, cy, r, r))];
    }
    case "ellipse": {
      const cx = n(attrs.cx) || 0;
      const cy = n(attrs.cy) || 0;
      const rx = n(attrs.rx);
      const ry = n(attrs.ry);
      if (!Number.isFinite(rx) || !Number.isFinite(ry) || rx <= 0 || ry <= 0) return null;
      return [mapM(ellipsePolygon(cx, cy, rx, ry))];
    }
    case "rect": {
      const x = n(attrs.x) || 0;
      const y = n(attrs.y) || 0;
      const w = n(attrs.width);
      const h = n(attrs.height);
      if (!Number.isFinite(w) || !Number.isFinite(h) || w <= 0 || h <= 0) return null;
      const rr = n(attrs.rx) || n(attrs.ry) || 0;
      const poly = rr > 0 ? roundedRectPolygon(x, y, w, h, rr) : [[x, y], [x + w, y], [x + w, y + h], [x, y + h], [x, y]];
      return [mapM(poly)];
    }
    case "line": {
      const x1 = n(attrs.x1) || 0;
      const y1 = n(attrs.y1) || 0;
      const x2 = n(attrs.x2) || 0;
      const y2 = n(attrs.y2) || 0;
      return [[applyMatrix(m, x1, y1), applyMatrix(m, x2, y2)]];
    }
    case "polyline":
    case "polygon": {
      const pts = parsePoints(attrs.points);
      if (pts.length < 2) return null;
      const poly = mapM(pts);
      if (name === "polygon") poly.push(poly[0].slice());
      return [poly];
    }
    default:
      return null;
  }
}

function collectPolylines(svgText) {
  const cleaned = String(svgText || "")
    .replace(/<!--[\s\S]*?-->/g, "")
    .replace(/<!DOCTYPE[\s\S]*?>/gi, "")
    .replace(/<\?[\s\S]*?\?>/g, "");
  const polylines = [];
  const stack = []; // { ignored, m }
  let viewBox = null;
  const curM = () => (stack.length && !stack[stack.length - 1].ignored ? stack[stack.length - 1].m : IDENTITY);

  for (const t of scanTags(cleaned)) {
    if (t.closing) {
      stack.pop();
      continue;
    }
    const attrs = parseAttributes(t.attrs);
    const name = t.name;
    const parentIgnored = stack.length > 0 && stack[stack.length - 1].ignored;

    if (name === "svg") {
      if (!viewBox) viewBox = parseViewBox(attrs.viewbox, attrs.width, attrs.height);
      const m = composeMatrix(parentIgnored ? IDENTITY : curM(), parseTransform(attrs.transform));
      stack.push({ ignored: parentIgnored, m });
      if (t.selfClosing) stack.pop();
      continue;
    }
    if (IGNORED_CONTAINERS.has(name) || parentIgnored) {
      stack.push({ ignored: true, m: null });
      if (t.selfClosing) stack.pop();
      continue;
    }
    if (name === "g") {
      const m = composeMatrix(curM(), parseTransform(attrs.transform));
      stack.push({ ignored: false, m });
      if (t.selfClosing) stack.pop();
      continue;
    }
    // Shape element (path/circle/ellipse/rect/line/polyline/polygon + others).
    const m = composeMatrix(curM(), parseTransform(attrs.transform));
    const shape = buildShapePolyline(name, attrs, m);
    if (shape) for (const poly of shape) polylines.push(poly);
    // Keep the tag stack balanced for a possible explicit </shape> close.
    stack.push({ ignored: false, m });
    if (t.selfClosing) stack.pop();
  }
  return { polylines, viewBox };
}

function dropDegenerate(polylines) {
  const out = [];
  for (const poly of polylines) {
    const cleaned = [];
    for (const p of poly) {
      const last = cleaned[cleaned.length - 1];
      if (!last || Math.hypot(p[0] - last[0], p[1] - last[1]) > 1e-6) cleaned.push([p[0], p[1]]);
    }
    if (cleaned.length >= 2) out.push(cleaned);
  }
  return out;
}

function decimate(polylines, maxSeg) {
  let total = 0;
  for (const p of polylines) total += Math.max(0, p.length - 1);
  if (total <= maxSeg) return polylines;
  const ratio = maxSeg / total;
  const out = [];
  for (const poly of polylines) {
    const segs = Math.max(0, poly.length - 1);
    if (segs === 0) {
      if (poly.length) out.push(poly.slice());
      continue;
    }
    const keep = Math.max(1, Math.round(segs * ratio));
    const res = [];
    const step = segs / keep;
    for (let j = 0; j <= keep; j++) {
      const idx = Math.min(poly.length - 1, Math.round(j * step));
      res.push(poly[idx]);
    }
    out.push(res);
  }
  return out;
}

function normalizePolylines(polylines, viewBox) {
  let minX = Infinity;
  let minY = Infinity;
  let maxX = -Infinity;
  let maxY = -Infinity;
  for (const poly of polylines) {
    for (const p of poly) {
      if (p[0] < minX) minX = p[0];
      if (p[1] < minY) minY = p[1];
      if (p[0] > maxX) maxX = p[0];
      if (p[1] > maxY) maxY = p[1];
    }
  }
  if (!Number.isFinite(minX) || !Number.isFinite(maxX)) return [];
  let bw = maxX - minX;
  let bh = maxY - minY;
  if (bw < 1e-6 || bh < 1e-6) {
    if (viewBox && viewBox.w > 0 && viewBox.h > 0) {
      bw = viewBox.w;
      bh = viewBox.h;
      minX = viewBox.x;
      minY = viewBox.y;
    } else {
      bw = Math.max(1, bw);
      bh = Math.max(1, bh);
    }
  }
  const scale = 2 / Math.max(bw, bh);
  const cx0 = (minX + maxX) / 2;
  const cy0 = (minY + maxY) / 2;
  return dropDegenerate(
    polylines.map((poly) => poly.map((p) => [(p[0] - cx0) * scale, (p[1] - cy0) * scale]))
  );
}

// Bounded cache keyed by svgText: 60 FPS rendering never re-parses a string.
const svgBeamCache = new Map();

/**
 * Compiles an SVG string (or fragment of shape elements) into phosphor-beam
 * polylines fitted into [cx-R, cx+R] x [cy-R, cy+R] (default around 645,852
 * with R=108*chestScale). Works in the browser and under Node without DOMParser.
 */
export function compileSvgToBeams(svgText, opts = {}) {
  const text = String(svgText || "").trim();
  const cx = opts.cx ?? 645;
  const cy = opts.cy ?? 852;
  const R = opts.R ?? 108;
  if (!text) return [];
  let canonical = svgBeamCache.get(text);
  if (!canonical) {
    const { polylines, viewBox } = collectPolylines(text);
    canonical = decimate(normalizePolylines(polylines, viewBox), 360);
    if (svgBeamCache.size >= 64) {
      const first = svgBeamCache.keys().next().value;
      if (first !== undefined) svgBeamCache.delete(first);
    }
    svgBeamCache.set(text, canonical);
  }
  return canonical.map((poly) => poly.map((p) => [cx + p[0] * R, cy + p[1] * R]));
}
