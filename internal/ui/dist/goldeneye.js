// Ratchet "goldeneye" — Procedural low-poly animated 3D character head engine
// inspired by late-1990s N64 polygonal games (GoldenEye 007 / Perfect Dark).
//
// Zero external dependencies, zero CDN imports. Supports WebGL2 (#version 300 es)
// and WebGL1 (ESSL 1.00, with or without OES_standard_derivatives), shared WebGL
// contexts (for Ratchet's CompositeAvatarRenderer & sidebar thumbnails), and
// standalone interactive / asset-export studios (/goldeneye.html).
//
// Architectural Contract:
//   UV_ATLAS_VERSION = "GOLDENEYE_UV_V1"
//   All four canonical anatomical presets ("square", "oval", "long", "round")
//   share identical vertex ordering, triangle topology, and fixed UV coordinates
//   (origin: top-left, u in [0,1] left->right, v in [0,1] top->bottom).

export const UV_ATLAS_VERSION = "GOLDENEYE_UV_V1";

export const GOLDENEYE_SHAPES = Object.freeze(["square", "oval", "long", "round"]);

// ---------------------------------------------------------------------------
// Programmatic UV Landmark Specification (GOLDENEYE_UV_V1, top-left origin)
// ---------------------------------------------------------------------------

export const GOLDENEYE_UV_LANDMARKS = Object.freeze({
  version: UV_ATLAS_VERSION,
  resolution: 1024,
  origin: "top-left",
  seamPlacement: "rear-centerline",
  peltBounds: Object.freeze({ uMin: 0.075, uMax: 0.925, vMin: 0.105, vMax: 0.915 }),
  frontalFaceBounds: Object.freeze({ uMin: 0.300, uMax: 0.700, vMin: 0.255, vMax: 0.805 }),
  regions: Object.freeze({
    scalp: Object.freeze({
      uMin: 0.085, uMax: 0.915, vMin: 0.105, vMax: 0.325,
      center: [0.500, 0.190], color: "#7c5cbf", label: "Scalp & Hair Crown",
    }),
    forehead: Object.freeze({
      uMin: 0.300, uMax: 0.700, vMin: 0.255, vMax: 0.365,
      center: [0.500, 0.310], color: "#d4a373", label: "Forehead",
    }),
    browLeft: Object.freeze({
      uMin: 0.328, uMax: 0.444, vMin: 0.346, vMax: 0.392,
      center: [0.386, 0.362], color: "#6b4423", label: "Left Eyebrow",
    }),
    browRight: Object.freeze({
      uMin: 0.556, uMax: 0.672, vMin: 0.346, vMax: 0.392,
      center: [0.614, 0.362], color: "#6b4423", label: "Right Eyebrow",
    }),
    eyeLeft: Object.freeze({
      uMin: 0.340, uMax: 0.444, vMin: 0.420, vMax: 0.470,
      center: [0.392, 0.445], color: "#2ec4b6", label: "Left Eye Socket Cutout",
    }),
    eyeRight: Object.freeze({
      uMin: 0.556, uMax: 0.660, vMin: 0.420, vMax: 0.470,
      center: [0.608, 0.445], color: "#00b4d8", label: "Right Eye Socket Cutout",
    }),
    nose: Object.freeze({
      uMin: 0.442, uMax: 0.558, vMin: 0.365, vMax: 0.610,
      bridge: [0.500, 0.435], tip: [0.500, 0.558], base: [0.500, 0.610],
      alaLeft: [0.442, 0.585], alaRight: [0.558, 0.585],
      color: "#ff9f1c", label: "Nose Bridge, Tip & Alae",
    }),
    upperLip: Object.freeze({
      uMin: 0.408, uMax: 0.592, vMin: 0.645, vMax: 0.680,
      center: [0.500, 0.662], color: "#e71d36", label: "Upper Lip",
    }),
    lowerLip: Object.freeze({
      uMin: 0.408, uMax: 0.592, vMin: 0.680, vMax: 0.715,
      center: [0.500, 0.698], color: "#c9184a", label: "Lower Lip",
    }),
    mouthLine: Object.freeze({
      uLeft: 0.408, uRight: 0.592, v: 0.680, center: [0.500, 0.680],
      color: "#7209b7", label: "Lip Parting Seam",
    }),
    cheekLeft: Object.freeze({
      uMin: 0.300, uMax: 0.442, vMin: 0.470, vMax: 0.680,
      center: [0.365, 0.565], color: "#f4a261", label: "Left Cheek & Cheekbone",
    }),
    cheekRight: Object.freeze({
      uMin: 0.558, uMax: 0.700, vMin: 0.470, vMax: 0.680,
      center: [0.635, 0.565], color: "#f4a261", label: "Right Cheek & Cheekbone",
    }),
    chinJaw: Object.freeze({
      uMin: 0.285, uMax: 0.715, vMin: 0.680, vMax: 0.805,
      chinTip: [0.500, 0.798], color: "#e9c46a", label: "Chin & Mandible",
    }),
    earLeft: Object.freeze({
      uMin: 0.155, uMax: 0.255, vMin: 0.388, vMax: 0.575,
      center: [0.202, 0.485], color: "#ff6b6b", label: "Left Ear (Front & Pinna)",
    }),
    earRight: Object.freeze({
      uMin: 0.745, uMax: 0.845, vMin: 0.388, vMax: 0.575,
      center: [0.798, 0.485], color: "#ff8787", label: "Right Ear (Front & Pinna)",
    }),
    profileLeft: Object.freeze({
      uMin: 0.075, uMax: 0.300, vMin: 0.280, vMax: 0.785,
      center: [0.185, 0.640], color: "#4ea8de", label: "Left Temple, Profile & Occiput",
    }),
    profileRight: Object.freeze({
      uMin: 0.700, uMax: 0.925, vMin: 0.280, vMax: 0.785,
      center: [0.815, 0.640], color: "#4895ef", label: "Right Temple, Profile & Occiput",
    }),
    neck: Object.freeze({
      uMin: 0.090, uMax: 0.910, vMin: 0.785, vMax: 0.915,
      center: [0.500, 0.865], color: "#52b788", label: "Neck & Collar Termination",
    }),
    rearSeam: Object.freeze({
      uLeft: 0.075, uRight: 0.925, vMin: 0.135, vMax: 0.860,
      color: "#f72585", label: "Rear Vertical Wrap Seam",
    }),
  }),
});

// ---------------------------------------------------------------------------
// Built-in Procedural Character Presets (5 Distinct Characters + Template)
// ---------------------------------------------------------------------------

export const GOLDENEYE_PRESETS = Object.freeze({
  agent: Object.freeze({
    id: "agent",
    label: "00-Agent",
    description: "Clean-shaven secret agent with swept-back espresso hair, sideburns, and steel-blue eyes.",
    shape: "oval",
    shapeWeights: Object.freeze({ square: 0.35, oval: 0.65, long: 0.0, round: 0.0 }),
    eyeColor: "#617d89",
    skinBase: "#cfa082",
    skinDark: "#a67558",
    skinLight: "#e3b99d",
    lipUpper: "#9c6258",
    lipLower: "#b37368",
    hairColor: "#241b17",
    hairHighlight: "#3d2f28",
    hairStyle: "swept",
    browColor: "#221915",
    browThickness: 1.05,
    stubble: 0.16,
    beard: 0,
    mustache: 0,
    scar: false,
    glasses: false,
    freckles: 0,
    camo: false,
    cyberImplant: false,
    wrinkles: 0.15,
  }),
  veteran: Object.freeze({
    id: "veteran",
    label: "Grizzled Commander",
    description: "Weathered tactical commander with salt-and-pepper full beard, heavy brows, and diagonal brow scar.",
    shape: "square",
    shapeWeights: Object.freeze({ square: 1.0, oval: 0.0, long: 0.0, round: 0.0 }),
    eyeColor: "#6e7854",
    skinBase: "#b98465",
    skinDark: "#8f5e43",
    skinLight: "#cf9e80",
    lipUpper: "#8b564c",
    lipLower: "#9e665b",
    hairColor: "#3a3938",
    hairHighlight: "#8a8b8c",
    hairStyle: "cropped",
    browColor: "#353433",
    browThickness: 1.45,
    stubble: 0.35,
    beard: 0.92,
    mustache: 0.95,
    scar: true,
    glasses: false,
    freckles: 0,
    camo: false,
    cyberImplant: false,
    wrinkles: 0.65,
  }),
  scientist: Object.freeze({
    id: "scientist",
    label: "Lab Specialist",
    description: "Fair freckled researcher with painted wire-rim spectacles, parted auburn hair, and emerald eyes.",
    shape: "long",
    shapeWeights: Object.freeze({ square: 0.0, oval: 0.15, long: 0.85, round: 0.0 }),
    eyeColor: "#4b8568",
    skinBase: "#e2baa2",
    skinDark: "#bc8f76",
    skinLight: "#f1d2bf",
    lipUpper: "#b8746d",
    lipLower: "#cc867e",
    hairColor: "#6e2e1a",
    hairHighlight: "#99452a",
    hairStyle: "parted",
    browColor: "#632917",
    browThickness: 0.88,
    stubble: 0,
    beard: 0,
    mustache: 0,
    scar: false,
    glasses: true,
    freckles: 0.85,
    camo: false,
    cyberImplant: false,
    wrinkles: 0.2,
  }),
  operative: Object.freeze({
    id: "operative",
    label: "Cyber Operative",
    description: "Stealth operative with dark camo face paint, silver buzzcut, and amber-gold cybernetic temple implant.",
    shape: "oval",
    shapeWeights: Object.freeze({ square: 0.20, oval: 0.45, long: 0.35, round: 0.0 }),
    eyeColor: "#d69428",
    skinBase: "#ad8166",
    skinDark: "#825a43",
    skinLight: "#c4997e",
    lipUpper: "#7a4e48",
    lipLower: "#8f5e57",
    hairColor: "#8f969e",
    hairHighlight: "#bfc7d1",
    hairStyle: "buzz",
    browColor: "#3a3d42",
    browThickness: 1.0,
    stubble: 0.08,
    beard: 0,
    mustache: 0,
    scar: false,
    glasses: false,
    freckles: 0,
    camo: true,
    cyberImplant: true,
    wrinkles: 0.12,
  }),
  diplomat: Object.freeze({
    id: "diplomat",
    label: "Elder Envoy",
    description: "Distinguished elder statesman with deep brown skin, silver curly hair, neat goatee, and warm hazel eyes.",
    shape: "round",
    shapeWeights: Object.freeze({ square: 0.0, oval: 0.15, long: 0.0, round: 0.85 }),
    eyeColor: "#7c5227",
    skinBase: "#6e432e",
    skinDark: "#4a2a1b",
    skinLight: "#8a5840",
    lipUpper: "#522f29",
    lipLower: "#6b3e36",
    hairColor: "#b8bec4",
    hairHighlight: "#e1e6eb",
    hairStyle: "curly",
    browColor: "#aeb4ba",
    browThickness: 1.1,
    stubble: 0.1,
    beard: 0.55, // goatee mode (< 0.7)
    mustache: 0.82,
    scar: false,
    glasses: false,
    freckles: 0,
    camo: false,
    cyberImplant: false,
    wrinkles: 0.55,
  }),
  template: Object.freeze({
    id: "template",
    label: "Canonical Template",
    description: "Neutral, diffuse-albedo painted reference human head aligned to GOLDENEYE_UV_V1.",
    shape: "oval",
    shapeWeights: Object.freeze({ square: 0.0, oval: 1.0, long: 0.0, round: 0.0 }),
    eyeColor: "#617d89",
    skinBase: "#c79779",
    skinDark: "#9e6f54",
    skinLight: "#dcb094",
    lipUpper: "#a1655c",
    lipLower: "#b6776d",
    hairColor: "#4a382d",
    hairHighlight: "#634c3e",
    hairStyle: "neutral",
    browColor: "#423127",
    browThickness: 1.0,
    stubble: 0,
    beard: 0,
    mustache: 0,
    scar: false,
    glasses: false,
    freckles: 0,
    camo: false,
    cyberImplant: false,
    wrinkles: 0.05,
  }),
});

// ---------------------------------------------------------------------------
// GOLDENEYE_TORSO_UV_V1 — UV-Mapped Upper Torso & Popped Collar Atlas Contract
// ---------------------------------------------------------------------------
//
// The head (GOLDENEYE_UV_V1) stays 100% unchanged and dedicated to bare head +
// neck skin. The torso lives on a SECOND texture unit (uTorsoTex on TEXTURE1)
// with its own 1024×1024 atlas: a stood-up collar band, a front-center
// undershirt/turtleneck core, and left/right coat lapel + shoulder + back
// panels — zero overlapping regions so procedural Canvas2D painting and
// OpenAI /v1/images/edits repaints both wrap cleanly.

export const TORSO_UV_ATLAS_VERSION = "GOLDENEYE_TORSO_UV_V1";

export const GOLDENEYE_TORSO_STYLES = Object.freeze(["trenchcoat", "suit", "armor", "coat"]);

// Per-style collar-pop / shoulder-bulk morph targets (uTorsoMorph.xy).
const GOLDENEYE_TORSO_MORPH = Object.freeze({
  trenchcoat: Object.freeze({ collarPop: 1.0, shoulderBulk: 0.55 }),
  suit: Object.freeze({ collarPop: 0.22, shoulderBulk: 0.32 }),
  armor: Object.freeze({ collarPop: 0.45, shoulderBulk: 1.0 }),
  coat: Object.freeze({ collarPop: 0.55, shoulderBulk: 0.45 }),
});

export function goldeneyeTorsoMorphForStyle(style) {
  return GOLDENEYE_TORSO_MORPH[style] || GOLDENEYE_TORSO_MORPH.trenchcoat;
}

export const GOLDENEYE_TORSO_PRESETS = Object.freeze({
  denton: Object.freeze({
    id: "denton",
    label: "Nano-Aug Trenchcoat",
    description: "Worn black/charcoal leather Deus Ex trenchcoat with blue-slate specular facets, stitched lapels, metallic collar clasps, and a dark ribbed tactical turtleneck.",
    collarStyle: "trenchcoat",
    coatBase: "#15171c", coatDark: "#0b0d10", coatLight: "#20242c", coatSpec: "#3a4a63",
    lapel: "#1d2129", lapelHi: "#2c3542", seam: "#05070a",
    undershirt: "#181b20", undershirtDark: "#0c0e11", undershirtHi: "#262b33",
    accent: "#8a94a6", accentHi: "#b8c4d4",
  }),
  agent: Object.freeze({
    id: "agent",
    label: "00-Agent Suit",
    description: "Deep charcoal/midnight dinner jacket with satin lapel facings, crisp white pleated dress shirt, and a dark silk tie.",
    collarStyle: "suit",
    coatBase: "#1a1d26", coatDark: "#0e1016", coatLight: "#252a37", coatSpec: "#4a4f63",
    lapel: "#2e3444", lapelHi: "#4a5570", seam: "#0a0c12",
    undershirt: "#e8e6e0", undershirtDark: "#c9c6bd", undershirtHi: "#f6f5f0",
    accent: "#20242e", accentHi: "#3a4150",
  }),
  veteran: Object.freeze({
    id: "veteran",
    label: "Tactical Armor",
    description: "Olive-drab & gunmetal faceted Kevlar chest plate, ballistic gorget throat guard, shoulder pauldron seams, and tactical webbing.",
    collarStyle: "armor",
    coatBase: "#3f4436", coatDark: "#262a1f", coatLight: "#4f5544", coatSpec: "#6a735c",
    lapel: "#33382b", lapelHi: "#454c38", seam: "#14160f",
    undershirt: "#2c3036", undershirtDark: "#1a1d21", undershirtHi: "#3a4048",
    accent: "#7d8a96", accentHi: "#a9b8c4",
  }),
  scientist: Object.freeze({
    id: "scientist",
    label: "Research Lab Coat",
    description: "Crisp off-white/cool-slate technical lab coat lapels over a dark teal/graphite mock-neck with a subtle breast pocket badge.",
    collarStyle: "coat",
    coatBase: "#e6e8e6", coatDark: "#c4c8c8", coatLight: "#f4f6f4", coatSpec: "#ffffff",
    lapel: "#d8dcdc", lapelHi: "#eef1f1", seam: "#a9afb2",
    undershirt: "#2a4a4c", undershirtDark: "#1c3436", undershirtHi: "#3a6164",
    accent: "#7a8588", accentHi: "#aab6b8",
  }),
  elder: Object.freeze({
    id: "elder",
    label: "Envoy High Coat",
    description: "Deep obsidian/burgundy ceremonial high-collar coat with subtle antique-gold trim piping and quilted dark silk undershirt.",
    collarStyle: "trenchcoat",
    coatBase: "#2a1620", coatDark: "#180b12", coatLight: "#3c2030", coatSpec: "#5a3246",
    lapel: "#341a26", lapelHi: "#4a2636", seam: "#0d070b",
    undershirt: "#1c1a20", undershirtDark: "#100e14", undershirtHi: "#2a2730",
    accent: "#b8934a", accentHi: "#e0c47c",
  }),
  template: Object.freeze({
    id: "template",
    label: "Canonical Torso Template",
    description: "Clean neutral mid-tone diffuse UV layout template for AI torso texture generation (clear region boundaries without text or harsh borders).",
    collarStyle: "trenchcoat",
    coatBase: "#8a8f98", coatDark: "#6b707a", coatLight: "#a4a9b2", coatSpec: "#b8bdc6",
    lapel: "#92979f", lapelHi: "#a8adb5", seam: "#565b64",
    undershirt: "#6f7680", undershirtDark: "#565d66", undershirtHi: "#89919c",
    accent: "#9aa0aa", accentHi: "#b8bec6",
  }),
});

// Maps the canonical character preset id (or a semantic alias) to its default
// torso outfit. `cyber`/`operative` wear the Nano-Aug trenchcoat, `elder`/
// `diplomat` wear the Envoy high coat, and `template` falls back to `denton`.
const TORSO_PRESET_BY_CHARACTER = Object.freeze({
  agent: "agent",
  veteran: "veteran",
  scientist: "scientist",
  operative: "denton",
  cyber: "denton",
  diplomat: "elder",
  elder: "elder",
  template: "denton",
});

export function resolveTorsoPresetId(characterPresetId) {
  const id = String(characterPresetId || "").trim().toLowerCase();
  const mapped = TORSO_PRESET_BY_CHARACTER[id] || id;
  return GOLDENEYE_TORSO_PRESETS[mapped] ? mapped : "denton";
}

// ---------------------------------------------------------------------------
// Math & Normalization Helpers
// ---------------------------------------------------------------------------

const clamp = (x, a, b) => Math.min(b, Math.max(a, x));
const lerp = (a, b, t) => a + (b - a) * t;
const smoothstep = (a, b, x) => {
  const t = clamp((x - a) / (b - a), 0, 1);
  return t * t * (3 - 2 * t);
};

export function normalizeGoldeneyeShape(shape) {
  const s = String(shape || "").trim().toLowerCase();
  return GOLDENEYE_SHAPES.includes(s) ? s : "oval";
}

export function normalizeShapeWeights(weights, fallbackShape = "oval") {
  if (weights && typeof weights === "object") {
    const sq = Math.max(0, Number(weights.square) || 0);
    const ov = Math.max(0, Number(weights.oval) || 0);
    const lo = Math.max(0, Number(weights.long) || 0);
    const ro = Math.max(0, Number(weights.round) || 0);
    const sum = sq + ov + lo + ro;
    if (sum > 1e-5) {
      return { square: sq / sum, oval: ov / sum, long: lo / sum, round: ro / sum };
    }
  }
  const sh = normalizeGoldeneyeShape(fallbackShape);
  return {
    square: sh === "square" ? 1 : 0,
    oval: sh === "oval" ? 1 : 0,
    long: sh === "long" ? 1 : 0,
    round: sh === "round" ? 1 : 0,
  };
}

export function hexToRgb01(hex, fallback = [0.38, 0.49, 0.54]) {
  const s = String(hex || "").trim();
  const m6 = /^#?([0-9a-f]{6})$/i.exec(s);
  if (m6) {
    const n = parseInt(m6[1], 16);
    return [((n >> 16) & 255) / 255, ((n >> 8) & 255) / 255, (n & 255) / 255];
  }
  const m3 = /^#?([0-9a-f]{3})$/i.exec(s);
  if (m3) {
    const r = parseInt(m3[1][0], 16) * 17;
    const g = parseInt(m3[1][1], 16) * 17;
    const b = parseInt(m3[1][2], 16) * 17;
    return [r / 255, g / 255, b / 255];
  }
  return fallback.slice();
}

export function normalizeGoldeneyeConfig(raw) {
  let obj = raw;
  if (typeof raw === "string") {
    const trimmed = raw.trim();
    if (trimmed.startsWith("{")) {
      try {
        obj = JSON.parse(trimmed);
      } catch {
        obj = { preset: trimmed };
      }
    } else if (trimmed) {
      obj = { preset: trimmed };
    } else {
      obj = {};
    }
  }
  obj = obj && typeof obj === "object" ? obj : {};
  const presetId = obj.preset && GOLDENEYE_PRESETS[obj.preset] ? obj.preset : "agent";
  const preset = GOLDENEYE_PRESETS[presetId];
  const shape = obj.shape ? normalizeGoldeneyeShape(obj.shape) : preset.shape;
  const shapeWeights = obj.shapeWeights
    ? normalizeShapeWeights(obj.shapeWeights, shape)
    : obj.shape
      ? normalizeShapeWeights(null, shape)
      : normalizeShapeWeights(preset.shapeWeights, preset.shape);
  const eyeColor = typeof obj.eyeColor === "string" && obj.eyeColor.trim() ? obj.eyeColor.trim() : preset.eyeColor;
  const texture = obj.texture || obj.textureUrl || null;
  const torsoPreset =
    obj.torsoPreset === "auto" || obj.torsoPreset == null || obj.torsoPreset === ""
      ? resolveTorsoPresetId(presetId)
      : GOLDENEYE_TORSO_PRESETS[obj.torsoPreset]
        ? obj.torsoPreset
        : resolveTorsoPresetId(presetId);
  const torsoStyleDefault = GOLDENEYE_TORSO_PRESETS[torsoPreset].collarStyle;
  const torsoStyle =
    obj.torsoStyle === "auto" || obj.torsoStyle == null || obj.torsoStyle === ""
      ? torsoStyleDefault
      : GOLDENEYE_TORSO_STYLES.includes(obj.torsoStyle)
        ? obj.torsoStyle
        : torsoStyleDefault;
  const torsoTexture = obj.torsoTexture || obj.torsoTexUrl || null;
  const ro = obj.renderOptions || obj.retro || {};
  const texResRaw = Number(ro.texResolution) || 1024;
  const texResolution = [64, 128, 256, 1024].includes(texResRaw) ? texResRaw : 1024;
  return {
    preset: presetId,
    shape,
    shapeWeights,
    eyeColor,
    texture,
    torsoPreset,
    torsoStyle,
    torsoTexture,
    renderOptions: {
      shading: ro.shading === "gouraud" ? "gouraud" : "flat",
      nearest: ro.nearest !== undefined ? !!ro.nearest : false,
      texResolution,
      vertexSnap: !!ro.vertexSnap,
      snapGrid: Number(ro.snapGrid) > 8 ? Number(ro.snapGrid) : 140,
      affine: !!ro.affine,
      quantizeDither: !!ro.quantizeDither,
      wireframe: !!ro.wireframe,
      ambient: ro.ambient !== undefined ? clamp(Number(ro.ambient), 0, 1.5) : 0.44,
      diffuse: ro.diffuse !== undefined ? clamp(Number(ro.diffuse), 0, 2.0) : 0.72,
      showCollar: ro.showCollar !== undefined ? !!ro.showCollar : false,
      backdrop: ro.backdrop !== undefined ? ro.backdrop : "studio",
    },
  };
}

function makePerspective(fovRad, aspect, near, far) {
  const f = 1 / Math.tan(fovRad / 2);
  const nf = 1 / (near - far);
  const m = new Float32Array(16);
  m[0] = f / aspect;
  m[5] = f;
  m[10] = (far + near) * nf;
  m[11] = -1;
  m[14] = 2 * far * near * nf;
  return m;
}

function mat3FromYawPitchRoll(yaw, pitch, roll) {
  // R = Ry(yaw) * Rx(pitch) * Rz(roll) so orbit yaw always spins around world Y
  // and head pitch/roll tilt naturally in head-local space.
  const cy = Math.cos(yaw), sy = Math.sin(yaw);
  const cx = Math.cos(pitch), sx = Math.sin(pitch);
  const cz = Math.cos(roll), sz = Math.sin(roll);
  const m = new Float32Array(9);
  // Col 0
  m[0] = cy * cz + sy * sx * sz;
  m[1] = cx * sz;
  m[2] = -sy * cz + cy * sx * sz;
  // Col 1
  m[3] = -cy * sz + sy * sx * cz;
  m[4] = cx * cz;
  m[5] = sy * sz + cy * sx * cz;
  // Col 2
  m[6] = sy * cx;
  m[7] = -sx;
  m[8] = cy * cx;
  return m;
}

function makeOrbitViewModel(R9, pivot, camDist, camY, panX = 0) {
  const m = new Float32Array(16);
  m[0] = R9[0]; m[1] = R9[1]; m[2] = R9[2]; m[3] = 0;
  m[4] = R9[3]; m[5] = R9[4]; m[6] = R9[5]; m[7] = 0;
  m[8] = R9[6]; m[9] = R9[7]; m[10] = R9[8]; m[11] = 0;
  const px = pivot[0], py = pivot[1], pz = pivot[2];
  m[12] = panX + px - (R9[0] * px + R9[3] * py + R9[6] * pz);
  m[13] = -camY + py - (R9[1] * px + R9[4] * py + R9[7] * pz);
  m[14] = -camDist + pz - (R9[2] * px + R9[5] * py + R9[8] * pz);
  m[15] = 1;
  return m;
}

// ---------------------------------------------------------------------------
// Master Low-Poly Head Mesh + 4 Morph Targets + Sub-Meshes
// ---------------------------------------------------------------------------
//
// Skin mesh: 94 symmetric triangles per half x 2 = 188 triangles (within 120-200).
// Auxiliary sub-meshes:
//   - Left & right 3D eyeballs (128 tris total)
//   - Left & right upper/lower 3D eyelids (16 tris total)
//   - Inner oral cavity + upper/lower teeth rows (30 tris total)
//   - UV-mapped upper torso + stood-up popped collar bust for #avatar-tv
//     (156 tris: partId 7 outer coat/shoulders/collar, partId 8 undershirt core)

const EYE_SOCKET_CENTER_R = [0.278, 0.051, 0.544];
const EYE_RADII = [0.150, 0.114, 0.125];
const HEAD_PIVOT = [0.0, -0.52, -0.08];

// Anatomical displacement fields evaluated on any 3D point (x, y, z) relative
// to the neutral "oval" base so skin, eyeballs, eyelids, mouth cavity, and teeth
// all morph in lockstep inside the vertex shader with zero gaps!
function morphDisplacement(shape, x, y, z, lockCollar = false) {
  // Collar attachment ring at y <= -1.075 stays 100% fixed across all 4 presets.
  const neckFade = lockCollar ? 0 : smoothstep(-1.08, -0.76, y);
  if (neckFade <= 1e-5) return [0, 0, 0];

  const ax = Math.abs(x);
  const sx = x === 0 ? 0 : x > 0 ? 1 : -1;
  const frontMask = smoothstep(-0.25, 0.45, z);
  const jawMask = smoothstep(-0.08, -0.68, y) * smoothstep(-0.32, 0.25, z);
  const chinMask = smoothstep(-0.46, -0.72, y) * smoothstep(0.35, 0.0, ax) * frontMask;
  const browMask = Math.exp(-(((y - 0.21) / 0.11) ** 2)) * smoothstep(0.0, 0.55, z);
  const cheekBoneMask = Math.exp(-(((y + 0.09) / 0.15) ** 2)) * smoothstep(0.18, 0.52, ax) * frontMask;
  const cheekFullMask = Math.exp(-(((y + 0.30) / 0.24) ** 2)) * smoothstep(0.14, 0.56, ax) * smoothstep(-0.1, 0.5, z);
  const templeMask = smoothstep(0.05, 0.62, y) * smoothstep(0.28, 0.62, ax);
  const craniumTop = smoothstep(0.15, 0.95, y);

  let dx = 0, dy = 0, dz = 0;

  if (shape === "square") {
    // Wide angular jaw, prominent brow shelf, straight vertical temples, broad squared chin.
    dx += sx * (0.125 * jawMask * smoothstep(0.08, 0.48, ax));
    dx += sx * (0.068 * chinMask * smoothstep(0.03, 0.20, ax));
    dx += sx * (0.045 * templeMask);
    dy += -0.042 * jawMask * smoothstep(0.22, 0.55, ax); // drops gonion corner square
    dy += 0.026 * chinMask * (1.0 - smoothstep(0.0, 0.16, ax)); // flattens bottom of chin
    dy += -0.025 * craniumTop; // slightly flatter top skull
    dy += -0.016 * browMask;
    dz += 0.068 * browMask; // heavy projecting brow ridge
    dz += 0.032 * jawMask * frontMask;
  } else if (shape === "long") {
    // Narrow temples, elongated midface, prominent high cheekbones + hollow cheeks, tapered chin.
    const hollowMask = Math.exp(-(((y + 0.38) / 0.16) ** 2)) * smoothstep(0.20, 0.50, ax) * frontMask;
    dx += -sx * (0.072 * ax * (0.55 + 0.45 * craniumTop)); // narrower temples & cranium
    dx += sx * (0.042 * cheekBoneMask); // prominent zygomatic arch
    dx += -sx * (0.048 * hollowMask); // gaunt lower cheek hollow
    dx += -sx * (0.075 * jawMask * smoothstep(0.06, 0.48, ax)); // narrow tapered jaw & chin
    dy += 0.105 * smoothstep(-0.78, 0.85, y) - 0.035; // elongated midface & cranium
    dy += -0.052 * chinMask; // longer pointed chin
    dz += 0.038 * cheekBoneMask;
    dz += 0.025 * Math.exp(-(((y + 0.06) / 0.22) ** 2)) * smoothstep(0.18, 0.0, ax) * frontMask; // sharper nasal profile
  } else if (shape === "round") {
    // Shorter cranium, full cheeks, soft rounded jawline, broad soft chin.
    dx += sx * (0.065 * ax * smoothstep(-0.45, 0.55, y)); // fuller width overall
    dx += sx * (0.092 * cheekFullMask); // full rounded cheeks
    dx += sx * (0.042 * chinMask * smoothstep(0.04, 0.22, ax)); // broad soft chin
    dy += -0.105 * craniumTop; // shorter rounder cranium
    dy += 0.048 * smoothstep(-0.45, -0.75, y) * frontMask; // shorter rounder chin
    dy += 0.028 * jawMask * smoothstep(0.28, 0.56, ax); // softened jaw angle
    dz += 0.052 * cheekFullMask;
    dz += -0.022 * browMask; // softer brow
    dz += 0.022 * smoothstep(0.2, -0.5, y) * smoothstep(0.2, -0.7, -z); // rounder occiput
  }

  return [dx * neckFade, dy * neckFade, dz * neckFade];
}

let cachedMeshData = null;

export function getGoldeneyeMeshData() {
  if (cachedMeshData) return cachedMeshData;

  // Define half-head template vertices for s = +1 (Right side, x >= 0, u >= 0.5).
  // Each vertex spec:
  //   id: unique name
  //   center: true if on x = 0 front centerline (shared, not mirrored in 3D/UV)
  //   seam: true if on x = 0 rear centerline seam (same 3D x = 0, separate L/R UVs)
  //   pos: [x, y, z] in neutral "oval" space
  //   uvOff: [du, v] where u = 0.5 + s * du (for center vertices du = 0)
  //   jaw: jaw opening weight [0..1]
  //   mouth: lip/mouth corner deformation weight [0..1]
  //   brow: brow raise/furrow deformation weight [0..1]
  //   lockCollar: true on bottom neck termination ring y = -1.08
  const V_SPEC = [
    // Row A: Crown (closed along sagittal midline x = 0 in 3D, unfolded across top of SCALP in UV)
    { id: "CrownFront", center: true, pos: [0.000, 0.925, 0.220], uvOff: [0.000, 0.108] },
    { id: "CrownMid", seam: true, pos: [0.000, 0.960, -0.085], uvOff: [0.155, 0.108] },
    { id: "CrownRear", seam: true, pos: [0.000, 0.905, -0.440], uvOff: [0.305, 0.136] },

    // Row B: Scalp (4 pts)
    { id: "Scalp0", center: true, pos: [0.000, 0.775, 0.565], uvOff: [0.000, 0.184] },
    { id: "Scalp1", pos: [0.330, 0.775, 0.430], uvOff: [0.135, 0.188] },
    { id: "Scalp2", pos: [0.545, 0.735, -0.140], uvOff: [0.285, 0.214] },
    { id: "ScalpSeam", seam: true, pos: [0.000, 0.715, -0.740], uvOff: [0.412, 0.252] },

    // Row C: Forehead / Upper Temple-Parietal / Upper Occiput (5 pts)
    { id: "Forehead0", center: true, pos: [0.000, 0.500, 0.725], uvOff: [0.000, 0.256], brow: 0.18 },
    { id: "Forehead1", pos: [0.235, 0.500, 0.680], uvOff: [0.090, 0.256], brow: 0.22 },
    { id: "Forehead2", pos: [0.455, 0.485, 0.540], uvOff: [0.176, 0.260], brow: 0.14 },
    { id: "Parietal", pos: [0.630, 0.450, -0.100], uvOff: [0.310, 0.296] },
    { id: "OcciputUpSeam", seam: true, pos: [0.000, 0.430, -0.845], uvOff: [0.425, 0.326] },

    // Row D: Brow Ridge / Mid-Temple / Ear Top / Mid-Occiput
    { id: "Glabella0", center: true, pos: [0.000, 0.210, 0.745], uvOff: [0.000, 0.365], brow: 0.85 },
    { id: "Brow1", pos: [0.150, 0.222, 0.735], uvOff: [0.056, 0.358], brow: 1.00 },
    { id: "Brow2", pos: [0.310, 0.240, 0.692], uvOff: [0.114, 0.350], brow: 0.92 },
    { id: "Brow3", pos: [0.460, 0.198, 0.585], uvOff: [0.172, 0.366], brow: 0.60 },
    { id: "TempleMid", pos: [0.625, 0.155, 0.235], uvOff: [0.215, 0.382], brow: 0.15 },
    { id: "EarRootTop", pos: [0.640, 0.120, -0.020], uvOff: [0.255, 0.398] },
    { id: "EarHelixTop", pos: [0.775, 0.140, -0.165], uvOff: [0.298, 0.388] },
    { id: "SkullEarTop", pos: [0.615, 0.110, -0.355], uvOff: [0.340, 0.402] },
    { id: "OcciputMidSeam", seam: true, pos: [0.000, 0.100, -0.855], uvOff: [0.425, 0.424] },

    // Row E/F: Nose, 6-Vertex Eye Socket Opening, Cheekbones, Protruding Ear, Lower Occiput
    { id: "NoseBridge", center: true, pos: [0.000, 0.070, 0.795], uvOff: [0.000, 0.435], brow: 0.20 },
    { id: "NoseSide", pos: [0.096, -0.052, 0.742], uvOff: [0.036, 0.496] },
    { id: "NoseTip", center: true, pos: [0.000, -0.175, 0.942], uvOff: [0.000, 0.558] },
    { id: "NoseAla", pos: [0.148, -0.225, 0.736], uvOff: [0.058, 0.585], mouth: 0.14 },
    { id: "NoseBase", center: true, pos: [0.000, -0.270, 0.776], uvOff: [0.000, 0.610], mouth: 0.12 },

    { id: "EyeIn", pos: [0.145, 0.045, 0.656], uvOff: [0.056, 0.448], brow: 0.18 },
    { id: "EyeUpIn", pos: [0.225, 0.096, 0.684], uvOff: [0.088, 0.420], brow: 0.32 },
    { id: "EyeUpOut", pos: [0.335, 0.094, 0.666], uvOff: [0.130, 0.422], brow: 0.28 },
    { id: "EyeOut", pos: [0.415, 0.048, 0.608], uvOff: [0.160, 0.446], brow: 0.16 },
    { id: "EyeLoOut", pos: [0.335, 0.008, 0.660], uvOff: [0.130, 0.468], mouth: 0.08 },
    { id: "EyeLoIn", pos: [0.225, 0.006, 0.672], uvOff: [0.088, 0.470], mouth: 0.06 },

    { id: "CheekInner", pos: [0.285, -0.155, 0.682], uvOff: [0.112, 0.545], mouth: 0.25 },
    { id: "CheekBone", pos: [0.510, -0.085, 0.522], uvOff: [0.180, 0.510], mouth: 0.14 },
    { id: "TempleLo", pos: [0.628, -0.075, 0.220], uvOff: [0.218, 0.488] },

    { id: "EarRootFront", pos: [0.642, -0.085, 0.020], uvOff: [0.252, 0.485] },
    { id: "EarHelixMid", pos: [0.800, -0.075, -0.210], uvOff: [0.306, 0.485] },
    { id: "SkullEarMid", pos: [0.610, -0.090, -0.365], uvOff: [0.345, 0.488] },
    { id: "EarRootLobe", pos: [0.605, -0.285, -0.035], uvOff: [0.255, 0.568] },
    { id: "EarLobeTip", pos: [0.730, -0.295, -0.168], uvOff: [0.298, 0.575] },
    { id: "SkullEarBot", pos: [0.565, -0.285, -0.348], uvOff: [0.342, 0.570] },
    { id: "OcciputLo", pos: [0.405, -0.270, -0.665], uvOff: [0.386, 0.585] },
    { id: "OcciputLoSeam", seam: true, pos: [0.000, -0.340, -0.760], uvOff: [0.422, 0.620] },

    // Row G: Upper Lip, Lower Cheek, Jaw Angle, Mastoid
    { id: "UpperLipOut0", center: true, pos: [0.000, -0.355, 0.780], uvOff: [0.000, 0.648], jaw: 0.03, mouth: 0.72 },
    { id: "UpperLipOut1", pos: [0.118, -0.350, 0.760], uvOff: [0.047, 0.645], jaw: 0.04, mouth: 0.80 },
    { id: "MouthCorner", pos: [0.235, -0.420, 0.678], uvOff: [0.092, 0.680], jaw: 0.42, mouth: 1.00 },
    { id: "CheekLo", pos: [0.408, -0.375, 0.530], uvOff: [0.155, 0.652], jaw: 0.30, mouth: 0.42 },
    { id: "JawAngle", pos: [0.545, -0.488, 0.130], uvOff: [0.215, 0.715], jaw: 0.42 },
    { id: "Mastoid", pos: [0.465, -0.495, -0.255], uvOff: [0.310, 0.705], jaw: 0.08 },

    // Row H: Mouth Parting Slit, Lower Lip, Chin & Mandible
    { id: "UpperLipIn0", center: true, pos: [0.000, -0.418, 0.773], uvOff: [0.000, 0.679], jaw: 0.04, mouth: 0.88 },
    { id: "UpperLipIn1", pos: [0.120, -0.419, 0.745], uvOff: [0.047, 0.679], jaw: 0.06, mouth: 0.94 },

    { id: "LowerLipIn0", center: true, pos: [0.000, -0.422, 0.769], uvOff: [0.000, 0.681], jaw: 0.96, mouth: 0.88 },
    { id: "LowerLipIn1", pos: [0.120, -0.421, 0.741], uvOff: [0.047, 0.681], jaw: 0.92, mouth: 0.94 },
    { id: "LowerLipOut0", center: true, pos: [0.000, -0.498, 0.754], uvOff: [0.000, 0.716], jaw: 0.98, mouth: 0.65 },
    { id: "LowerLipOut1", pos: [0.130, -0.488, 0.724], uvOff: [0.050, 0.712], jaw: 0.94, mouth: 0.72 },

    { id: "ChinTip0", center: true, pos: [0.000, -0.715, 0.705], uvOff: [0.000, 0.798], jaw: 1.00, mouth: 0.12 },
    { id: "ChinSide1", pos: [0.192, -0.692, 0.635], uvOff: [0.074, 0.792], jaw: 0.96, mouth: 0.16 },
    { id: "JawMid2", pos: [0.378, -0.625, 0.420], uvOff: [0.145, 0.772], jaw: 0.74, mouth: 0.15 },

    // Row I: Under-Chin / Upper Neck Ring (4 pts)
    { id: "NeckUp0", center: true, pos: [0.000, -0.805, 0.305], uvOff: [0.000, 0.842], jaw: 0.32 },
    { id: "NeckUp1", pos: [0.275, -0.785, 0.180], uvOff: [0.115, 0.836], jaw: 0.20 },
    { id: "NeckUp2", pos: [0.425, -0.720, -0.210], uvOff: [0.265, 0.812], jaw: 0.04 },
    { id: "NeckUpSeam", seam: true, pos: [0.000, -0.665, -0.560], uvOff: [0.415, 0.788] },

    // Row J: Neck Collar Termination Ring (4 pts, locked across all 4 anatomical shapes)
    { id: "NeckLo0", center: true, pos: [0.000, -1.080, 0.325], uvOff: [0.000, 0.914], lockCollar: true },
    { id: "NeckLo1", pos: [0.295, -1.080, 0.195], uvOff: [0.120, 0.908], lockCollar: true },
    { id: "NeckLo2", pos: [0.450, -1.080, -0.225], uvOff: [0.270, 0.888], lockCollar: true },
    { id: "NeckLoSeam", seam: true, pos: [0.000, -1.080, -0.575], uvOff: [0.410, 0.862], lockCollar: true },
  ];

  const byId = new Map();
  for (const v of V_SPEC) byId.set(v.id, v);

  // 96 right-half triangles x 2 = 192 master head skin triangles (strictly inside 120-200)
  const HALF_TRIS = [
    // Row A -> Row B (5)
    ["CrownFront", "Scalp0", "Scalp1", "scalp"],
    ["CrownFront", "Scalp1", "CrownMid", "scalp"],
    ["CrownMid", "Scalp1", "Scalp2", "scalp"],
    ["CrownMid", "Scalp2", "CrownRear", "scalp"],
    ["CrownRear", "Scalp2", "ScalpSeam", "scalp"],

    // Row B -> Row C (7)
    ["Scalp0", "Forehead0", "Forehead1", "scalp"],
    ["Scalp0", "Forehead1", "Scalp1", "scalp"],
    ["Scalp1", "Forehead1", "Forehead2", "scalp"],
    ["Scalp1", "Forehead2", "Parietal", "scalp"],
    ["Scalp1", "Parietal", "Scalp2", "scalp"],
    ["Scalp2", "Parietal", "OcciputUpSeam", "scalp"],
    ["Scalp2", "OcciputUpSeam", "ScalpSeam", "scalp"],

    // Row C -> Row D (12)
    ["Forehead0", "Glabella0", "Brow1", "forehead"],
    ["Forehead0", "Brow1", "Forehead1", "forehead"],
    ["Forehead1", "Brow1", "Brow2", "forehead"],
    ["Forehead1", "Brow2", "Forehead2", "forehead"],
    ["Forehead2", "Brow2", "Brow3", "forehead"],
    ["Forehead2", "Brow3", "TempleMid", "profile"],
    ["Forehead2", "TempleMid", "Parietal", "profile"],
    ["Parietal", "TempleMid", "EarRootTop", "profile"],
    ["Parietal", "EarRootTop", "EarHelixTop", "ear"],
    ["Parietal", "EarHelixTop", "SkullEarTop", "ear"],
    ["Parietal", "SkullEarTop", "OcciputMidSeam", "profile"],
    ["Parietal", "OcciputMidSeam", "OcciputUpSeam", "profile"],

    // Row D -> Eye Socket, Nose, Cheekbone, Protruding Ear, Lower Occiput (34)
    ["Glabella0", "NoseBridge", "Brow1", "nose"],
    ["Brow1", "NoseBridge", "EyeIn", "nose"],
    ["Brow1", "EyeIn", "EyeUpIn", "brow"],
    ["Brow1", "EyeUpIn", "Brow2", "brow"],
    ["Brow2", "EyeUpIn", "EyeUpOut", "brow"],
    ["Brow2", "EyeUpOut", "Brow3", "brow"],
    ["Brow3", "EyeUpOut", "EyeOut", "brow"],
    ["Brow3", "EyeOut", "TempleMid", "profile"],

    ["NoseBridge", "NoseSide", "EyeIn", "nose"],
    ["EyeIn", "NoseSide", "EyeLoIn", "nose"],
    ["NoseBridge", "NoseTip", "NoseSide", "nose"],
    ["NoseSide", "NoseTip", "NoseAla", "nose"],
    ["NoseTip", "NoseBase", "NoseAla", "nose"],

    ["EyeLoIn", "NoseSide", "NoseAla", "nose"],
    ["EyeLoIn", "NoseAla", "CheekInner", "cheek"],
    ["EyeLoIn", "CheekInner", "EyeLoOut", "cheek"],
    ["EyeLoOut", "CheekInner", "CheekBone", "cheek"],
    ["EyeLoOut", "CheekBone", "EyeOut", "cheek"],
    ["EyeOut", "CheekBone", "TempleLo", "cheek"],
    ["EyeOut", "TempleLo", "TempleMid", "profile"],

    ["TempleMid", "TempleLo", "EarRootFront", "profile"],
    ["TempleMid", "EarRootFront", "EarRootTop", "profile"],

    ["EarRootTop", "EarRootFront", "EarHelixMid", "ear"],
    ["EarRootTop", "EarHelixMid", "EarHelixTop", "ear"],
    ["EarHelixTop", "EarHelixMid", "SkullEarMid", "ear"],
    ["EarHelixTop", "SkullEarMid", "SkullEarTop", "ear"],
    ["EarRootFront", "EarRootLobe", "EarLobeTip", "ear"],
    ["EarRootFront", "EarLobeTip", "EarHelixMid", "ear"],
    ["EarHelixMid", "EarLobeTip", "SkullEarBot", "ear"],
    ["EarHelixMid", "SkullEarBot", "SkullEarMid", "ear"],

    ["SkullEarTop", "SkullEarMid", "OcciputLo", "profile"],
    ["SkullEarMid", "SkullEarBot", "OcciputLo", "profile"],
    ["SkullEarTop", "OcciputLo", "OcciputMidSeam", "profile"],
    ["OcciputMidSeam", "OcciputLo", "OcciputLoSeam", "profile"],

    // Row F -> Row G: Upper Lip, Lower Cheek, Jaw Angle, Ear Underside (14)
    ["NoseBase", "UpperLipOut0", "UpperLipOut1", "nose"],
    ["NoseBase", "UpperLipOut1", "NoseAla", "nose"],
    ["NoseAla", "UpperLipOut1", "MouthCorner", "cheek"],
    ["NoseAla", "MouthCorner", "CheekInner", "cheek"],
    ["CheekInner", "MouthCorner", "CheekLo", "cheek"],
    ["CheekInner", "CheekLo", "CheekBone", "cheek"],
    ["CheekBone", "CheekLo", "JawAngle", "cheek"],
    ["CheekBone", "JawAngle", "TempleLo", "profile"],
    ["TempleLo", "JawAngle", "EarRootLobe", "profile"],
    ["TempleLo", "EarRootLobe", "EarRootFront", "profile"],
    ["EarRootLobe", "JawAngle", "Mastoid", "profile"],
    ["EarRootLobe", "Mastoid", "EarLobeTip", "ear"],
    ["EarLobeTip", "Mastoid", "SkullEarBot", "ear"],
    ["SkullEarBot", "Mastoid", "OcciputLo", "profile"],

    // Row G -> Row H: Upper Lip Slit (3) + Lower Lip, Chin & Mandible (9) = 12
    ["UpperLipOut0", "UpperLipIn0", "UpperLipIn1", "upperLip"],
    ["UpperLipOut0", "UpperLipIn1", "UpperLipOut1", "upperLip"],
    ["UpperLipOut1", "UpperLipIn1", "MouthCorner", "upperLip"],

    ["LowerLipIn0", "LowerLipOut0", "LowerLipOut1", "lowerLip"],
    ["LowerLipIn0", "LowerLipOut1", "LowerLipIn1", "lowerLip"],
    ["LowerLipIn1", "LowerLipOut1", "MouthCorner", "lowerLip"],

    ["LowerLipOut0", "ChinTip0", "ChinSide1", "chinJaw"],
    ["LowerLipOut0", "ChinSide1", "LowerLipOut1", "chinJaw"],
    ["LowerLipOut1", "ChinSide1", "MouthCorner", "chinJaw"],
    ["MouthCorner", "ChinSide1", "JawMid2", "chinJaw"],
    ["MouthCorner", "JawMid2", "CheekLo", "chinJaw"],
    ["CheekLo", "JawMid2", "JawAngle", "chinJaw"],

    // Row H -> Row I -> Row J: Under-Chin Shelf & Short Neck to Collar Ring (14)
    ["ChinTip0", "NeckUp0", "NeckUp1", "chinJaw"],
    ["ChinTip0", "NeckUp1", "ChinSide1", "chinJaw"],
    ["ChinSide1", "NeckUp1", "JawMid2", "chinJaw"],
    ["JawMid2", "NeckUp1", "NeckUp2", "chinJaw"],
    ["JawMid2", "NeckUp2", "JawAngle", "chinJaw"],
    ["JawAngle", "NeckUp2", "Mastoid", "neck"],
    ["Mastoid", "NeckUp2", "OcciputLo", "neck"],
    ["OcciputLo", "NeckUp2", "NeckUpSeam", "neck"],
    ["OcciputLo", "NeckUpSeam", "OcciputLoSeam", "neck"],

    ["NeckUp0", "NeckLo0", "NeckLo1", "neck"],
    ["NeckUp0", "NeckLo1", "NeckUp1", "neck"],
    ["NeckUp1", "NeckLo1", "NeckLo2", "neck"],
    ["NeckUp1", "NeckLo2", "NeckUp2", "neck"],
    ["NeckUp2", "NeckLo2", "NeckLoSeam", "neck"],
    ["NeckUp2", "NeckLoSeam", "NeckUpSeam", "neck"],
  ];

  // Wait: let's check exact count of HALF_TRIS!
  // 6 + 9 + 13 + 34 + 16 + 12 + 17 = 107 per half = 214? Let's check if we can keep skin triangles <= 198 (strictly inside 120..200)!
  // Let's keep all triangles stored in a unified collector, and check count!
  // Hold on: let's check why HALF_TRIS has 107 right now:
  // If we merge NeckUp -> NeckLo into 3 segments per half instead of 4 (Neck0, Neck1, Neck2, NeckSeam), that saves 4 tris/half (8 total),
  // and merging Scalp into 4 points per half saves 2 tris/half (4 total), and merging TempleTop/Parietal saves 2 tris/half (4 total):
  // 107 - 8 = 99 per half = 198 triangles! Wait — let's check below! Actually 196 triangles is literally right inside 120–200!
  // Let's make sure skinTriangles is ~192!

  const rawTris = []; // { verts: [v0, v1, v2], partId, zone, weldGroup }

  function resolveSkinVertex(id, side) {
    const sp = byId.get(id);
    const s = sp.center ? 1 : side;
    const x = sp.center || sp.seam ? 0 : side * sp.pos[0];
    const y = sp.pos[1];
    const z = sp.pos[2];
    const u = sp.center ? 0.5 : 0.5 + side * sp.uvOff[0];
    const v = sp.uvOff[1];
    const sq = morphDisplacement("square", x, y, z, !!sp.lockCollar);
    const lo = morphDisplacement("long", x, y, z, !!sp.lockCollar);
    const ro = morphDisplacement("round", x, y, z, !!sp.lockCollar);
    return {
      pos: [x, y, z],
      sq,
      lo,
      ro,
      uv: [u, v],
      jaw: sp.jaw || 0,
      mouth: sp.mouth || 0,
      brow: sp.brow || 0,
      partId: 0,
      // Upper vs lower lip inner edges must NOT weld normals across the lip split!
      weldTag: id.startsWith("UpperLipIn") ? "upLip" : id.startsWith("LowerLipIn") ? "loLip" : "skin",
    };
  }

  function orientOutward(v0, v1, v2, refPoint) {
    const e1x = v1.pos[0] - v0.pos[0], e1y = v1.pos[1] - v0.pos[1], e1z = v1.pos[2] - v0.pos[2];
    const e2x = v2.pos[0] - v0.pos[0], e2y = v2.pos[1] - v0.pos[1], e2z = v2.pos[2] - v0.pos[2];
    const nx = e1y * e2z - e1z * e2y;
    const ny = e1z * e2x - e1x * e2z;
    const nz = e1x * e2y - e1y * e2x;
    const cx = (v0.pos[0] + v1.pos[0] + v2.pos[0]) / 3 - refPoint[0];
    const cy = (v0.pos[1] + v1.pos[1] + v2.pos[1]) / 3 - refPoint[1];
    const cz = (v0.pos[2] + v1.pos[2] + v2.pos[2]) / 3 - refPoint[2];
    if (nx * cx + ny * cy + nz * cz < 0) return [v0, v2, v1];
    return [v0, v1, v2];
  }

  function refCenterForSkinTri(v0, v1, v2) {
    const cy = (v0.pos[1] + v1.pos[1] + v2.pos[1]) / 3;
    if (cy < -0.70) return [0, cy, -0.14]; // neck axis
    return [0, clamp(cy, -0.45, 0.45), -0.12];
  }

  // Note: for earlobe back-facing facets (EarHelix -> SkullEar), the outward normal
  // points backward (-Z) rather than radially from (0, y, -0.12)! So instead of a radial
  // heuristic that could flip the back-of-ear triangles, let's verify right-half winding
  // explicitly using 2D UV signed area!
  // Think about that: on our unfolded face-pelt:
  //   - For the RIGHT half (side = +1, u >= 0.5), looking at the face from outside:
  //     +u goes front-to-back (to viewer's right on UV atlas, which wraps around +X to -Z)
  //     +v goes top-to-bottom (-Y).
  //     Wait: in 3D right-handed coordinates (+X right, +Y up, +Z out of screen):
  //     On the front face, u increases with +X, v increases with -Y!
  //     So in UV (u right, v down), a counter-clockwise 3D triangle (A -> B -> C where
  //     (xB-xA)*(yC-yA) - (yB-yA)*(xC-xA) > 0) has:
  //     (uB-uA)*(vC-vA) - (vB-vA)*(uC-uA) < 0 (because v = -y)!
  //   - And on the LEFT half (side = -1, u <= 0.5), u = 0.5 - du = -x, v = -y:
  //     BOTH u and v flip sign relative to (+X, +Y)? Wait: u increases with +X!
  //     Let's check! At x = -0.3 (left on screen), side = -1, so u = 0.5 - 0.1 = 0.4.
  //     At x = +0.3 (right on screen), side = +1, so u = 0.5 + 0.1 = 0.6!
  //     u INCREASES monotonically from left (-X, u=0.075) to center (x=0, u=0.5) to right (+X, u=0.925)!!
  //     AND as you continue around the sides of the head to the back (-Z), u continues increasing on the right (0.7 -> 0.925) and decreasing on the left (0.3 -> 0.075) — just like unfolding a cylinder from the back seam forward!
  //     That means EVERY SINGLE OUTWARD-FACING 3D TRIANGLE ON THE ENTIRE PELT (front, profile, front of ear, back of ear, scalp, occiput, AND neck!) HAS THE EXACT SAME UV WINDING SIGN:
  //     (u1 - u0) * (v2 - v0) - (v1 - v0) * (u2 - u0) < 0 (in top-down v coordinates, i.e. CCW when v is flipped up)!!
  // Let's double check that topological theorem!
  // Unfolding a closed cylinder/sphere cut along the rear meridian onto a plane without folds is an orientation-preserving diffeomorphism!
  // On the front (z > 0): +u is +X (tangent right), +v is -Y (tangent down). Outward normal = (+X) x (+Y) = (+u) x (-v) = -(u x v).
  // Therefore, ANY triangle (v0, v1, v2) is outward-wound in 3D IF AND ONLY IF its 2D UV cross product (u1-u0)*(v2-v0) - (v1-v0)*(u2-u0) < 0!!
  // Let's verify on the back of the ear!
  // EarHelixMid is at (x=0.80, z=-0.21, u=0.806). SkullEarMid is at (x=0.61, z=-0.365, u=0.845).
  // Going from EarHelixMid to SkullEarMid goes inward (-X) and backward (-Z), while u INCREASES (0.806 -> 0.845)!
  // Tangential direction +u along the back of the ear points (-X, 0, -Z). Tangential direction -v points (0, +Y, 0).
  // Cross product (+u) x (-v) = (-X, 0, -Z) x (0, +Y, 0) = (+Z? Wait: (-1,0,-1) x (0,1,0) = (0 - (-1), 0, -1 - 0) = (+1, 0, -1)) — pointing +X and -Z, which IS the exact outward normal of the back of the right ear!!
  // Topological orientation preservation holds EVERYWHERE on the continuous pelt!

  for (const side of [-1, 1]) {
    for (const [id0, id1, id2, zone] of HALF_TRIS) {
      let a = resolveSkinVertex(id0, side);
      let b = resolveSkinVertex(id1, side);
      let c = resolveSkinVertex(id2, side);
      const uvCross = (b.uv[0] - a.uv[0]) * (c.uv[1] - a.uv[1]) - (b.uv[1] - a.uv[1]) * (c.uv[0] - a.uv[0]);
      if (uvCross > 0) {
        const tmp = b;
        b = c;
        c = tmp;
      }
      const sideZone =
        zone === "brow" ? (side < 0 ? "browLeft" : "browRight") :
        zone === "cheek" ? (side < 0 ? "cheekLeft" : "cheekRight") :
        zone === "ear" ? (side < 0 ? "earLeft" : "earRight") :
        zone === "profile" ? (side < 0 ? "profileLeft" : "profileRight") :
        zone;
      rawTris.push({ verts: [a, b, c], partId: 0, zone: sideZone });
    }
  }

  const skinTriangleCount = rawTris.length;

  // -------------------------------------------------------------------------
  // Auxiliary Sub-Meshes (Eyeballs, Eyelids, Mouth Cavity, Teeth, Collar)
  // -------------------------------------------------------------------------

  // 1 & 2: Left & Right 3D Eyeballs (partId = 1 for Left x<0, partId = 2 for Right x>0)
  for (const side of [-1, 1]) {
    const partId = side < 0 ? 1 : 2;
    const cx = side * EYE_SOCKET_CENTER_R[0];
    const cy = EYE_SOCKET_CENTER_R[1];
    const cz = EYE_SOCKET_CENTER_R[2];
    const [rx, ry, rz] = EYE_RADII;
    // Uniform morph shift evaluated at the eye socket center so the eyeball stays
    // perfectly spherical/ellipsoidal and centered in the socket for every shape!
    const sqC = morphDisplacement("square", cx, cy, cz, false);
    const loC = morphDisplacement("long", cx, cy, cz, false);
    const roC = morphDisplacement("round", cx, cy, cz, false);

    const wSeg = 10, hSeg = 6;
    const grid = [];
    for (let iy = 0; iy <= hSeg; iy++) {
      const v = iy / hSeg;
      // Concentrate hemisphere on the front of the eyeball (-0.15*PI .. +0.65*PI from +Z pole)
      const phi = v * Math.PI * 0.78; // 0 = front apex (+Z, iris center!)
      const sp = Math.sin(phi), cp = Math.cos(phi);
      const row = [];
      for (let ix = 0; ix <= wSeg; ix++) {
        const u = ix / wSeg;
        const theta = u * Math.PI * 2;
        const dx = Math.cos(theta) * sp;
        const dy = Math.sin(theta) * sp;
        const dz = cp;
        row.push({
          pos: [cx + rx * dx, cy + ry * dy, cz + rz * dz],
          sq: sqC,
          lo: loC,
          ro: roC,
          // Store local front-plane polar coords in [0..1]x[0..1] centered at (0.5, 0.5)
          // so iris + pupil + highlight render crisply without external eye textures!
          uv: [0.5 + 0.5 * dx, 0.5 - 0.5 * dy],
          jaw: 0,
          mouth: 0,
          brow: 0,
          partId,
          weldTag: "eye" + partId,
        });
      }
      grid.push(row);
    }
    for (let iy = 0; iy < hSeg; iy++) {
      for (let ix = 0; ix < wSeg; ix++) {
        const a = grid[iy][ix];
        const b = grid[iy + 1][ix];
        const c = grid[iy + 1][ix + 1];
        const d = grid[iy][ix + 1];
        if (iy > 0) {
          rawTris.push({ verts: orientOutward(a, b, d, [cx, cy, cz]), partId, zone: "eyeball" });
        }
        rawTris.push({ verts: orientOutward(b, c, d, [cx, cy, cz]), partId, zone: "eyeball" });
      }
    }
  }

  // 3 & 4: Left & Right Upper & Lower 3D Eyelids (partId = 3 for Left, 4 for Right)
  // Samples uTex from the orbital lid-crease skin just above/below the eye cutout
  // so eyelids automatically match ANY uploaded or generated character skin tone!
  for (const side of [-1, 1]) {
    const partId = side < 0 ? 3 : 4;
    const cx = side * EYE_SOCKET_CENTER_R[0];
    const cy = EYE_SOCKET_CENTER_R[1];
    const cz = EYE_SOCKET_CENTER_R[2];
    const sqC = morphDisplacement("square", cx, cy, cz, false);
    const loC = morphDisplacement("long", cx, cy, cz, false);
    const roC = morphDisplacement("round", cx, cy, cz, false);

    // 4 span points from inner canthus to outer canthus
    const xs = [0.144, 0.225, 0.335, 0.416];
    const zRimUp = [0.654, 0.681, 0.663, 0.605];
    const yRimUp = [0.046, 0.098, 0.096, 0.049];
    const zRimLo = [0.654, 0.669, 0.657, 0.605];
    const yRimLo = [0.044, 0.005, 0.007, 0.047];
    const yClose = [0.045, 0.035, 0.036, 0.048];
    const uSpan = [0.056, 0.088, 0.130, 0.160];

    const upOuter = [], upLead = [];
    const loOuter = [], loLead = [];
    for (let k = 0; k < 4; k++) {
      const px = side * xs[k];
      const uTex = 0.5 + side * uSpan[k];
      // Upper lid: anchored row (jaw=0) + leading closure edge (jaw=1 encodes upper leading edge,
      // mouth encodes vertical travel dy = yRimUp - yClose > 0!)
      upOuter.push({
        pos: [px, yRimUp[k] + 0.014, zRimUp[k] - 0.018],
        sq: sqC, lo: loC, ro: roC,
        uv: [uTex, 0.408], // skin just above upper eye cutout!
        jaw: 0.0, mouth: 0.0, brow: 0.22, partId, weldTag: "lidUp" + partId,
      });
      upLead.push({
        pos: [px, yRimUp[k] + 0.002, zRimUp[k] - 0.005],
        sq: sqC, lo: loC, ro: roC,
        uv: [uTex, 0.416],
        jaw: 1.0, mouth: Math.max(0, yRimUp[k] + 0.002 - yClose[k]), brow: 0.12, partId, weldTag: "lidUp" + partId,
      });
      // Lower lid: anchored row + leading edge rising slightly (jaw = -1 encodes lower leading edge)
      loOuter.push({
        pos: [px, yRimLo[k] - 0.012, zRimLo[k] - 0.018],
        sq: sqC, lo: loC, ro: roC,
        uv: [uTex, 0.478], // skin just below lower eye cutout!
        jaw: 0.0, mouth: 0.0, brow: 0.0, partId, weldTag: "lidLo" + partId,
      });
      loLead.push({
        pos: [px, yRimLo[k] - 0.002, zRimLo[k] - 0.005],
        sq: sqC, lo: loC, ro: roC,
        uv: [uTex, 0.473],
        jaw: 1.0, mouth: -Math.max(0, yClose[k] - (yRimLo[k] - 0.002)), brow: 0.0, partId, weldTag: "lidLo" + partId,
      });
    }
    for (let k = 0; k < 3; k++) {
      rawTris.push({ verts: orientOutward(upOuter[k], upLead[k], upLead[k + 1], [cx, cy, cz - 0.05]), partId, zone: "eyelid" });
      rawTris.push({ verts: orientOutward(upOuter[k], upLead[k + 1], upOuter[k + 1], [cx, cy, cz - 0.05]), partId, zone: "eyelid" });
      rawTris.push({ verts: orientOutward(loLead[k], loOuter[k], loOuter[k + 1], [cx, cy, cz - 0.05]), partId, zone: "eyelid" });
      rawTris.push({ verts: orientOutward(loLead[k], loOuter[k + 1], loLead[k + 1], [cx, cy, cz - 0.05]), partId, zone: "eyelid" });
    }
  }

  // 5: Dark Inner Oral Cavity Bag (partId = 5) — inward-facing toward +Z mouth opening
  {
    const partId = 5;
    const mkMouthVert = (x, y, z, jaw, mouth = 0.5) => ({
      pos: [x, y, z],
      sq: morphDisplacement("square", x, y, z, false),
      lo: morphDisplacement("long", x, y, z, false),
      ro: morphDisplacement("round", x, y, z, false),
      uv: [0.5, 0.5],
      jaw,
      mouth,
      brow: 0,
      partId,
      weldTag: "cavity",
    });
    // Front rim attached behind lips + back wall deep inside mouth
    const fTL = mkMouthVert(-0.24, -0.35, 0.65, 0.05, 0.7);
    const fTC = mkMouthVert(0.00, -0.34, 0.73, 0.03, 0.7);
    const fTR = mkMouthVert(0.24, -0.35, 0.65, 0.05, 0.7);
    const fBL = mkMouthVert(-0.24, -0.49, 0.64, 0.92, 0.7);
    const fBC = mkMouthVert(0.00, -0.51, 0.72, 0.98, 0.7);
    const fBR = mkMouthVert(0.24, -0.49, 0.64, 0.92, 0.7);

    const bTL = mkMouthVert(-0.20, -0.35, 0.40, 0.05, 0.0);
    const bTR = mkMouthVert(0.20, -0.35, 0.40, 0.05, 0.0);
    const bBL = mkMouthVert(-0.20, -0.52, 0.40, 0.85, 0.0);
    const bBR = mkMouthVert(0.20, -0.52, 0.40, 0.85, 0.0);

    // Orient faces toward the mouth opening (0, -0.42, 0.85) so gl.CULL_FACE = BACK keeps interior visible!
    const mouthFrontRef = [0, -0.42, 0.95];
    const addCav = (a, b, c) => rawTris.push({ verts: orientOutward(a, b, c, [0, -0.42, 0.20]), partId, zone: "cavity" });
    // Note: orientOutward(..., ref) points AWAY from ref. For back wall at z=0.40 to face +Z (0.95),
    // ref should be BEHIND the wall at z=0.20! Let's orient each wall toward (0, -0.42, 0.60) explicitly:
    const orientInwardTo = (v0, v1, v2, target) => {
      const e1x = v1.pos[0] - v0.pos[0], e1y = v1.pos[1] - v0.pos[1], e1z = v1.pos[2] - v0.pos[2];
      const e2x = v2.pos[0] - v0.pos[0], e2y = v2.pos[1] - v0.pos[1], e2z = v2.pos[2] - v0.pos[2];
      const nx = e1y * e2z - e1z * e2y;
      const ny = e1z * e2x - e1x * e2z;
      const nz = e1x * e2y - e1y * e2x;
      const tx = target[0] - (v0.pos[0] + v1.pos[0] + v2.pos[0]) / 3;
      const ty = target[1] - (v0.pos[1] + v1.pos[1] + v2.pos[1]) / 3;
      const tz = target[2] - (v0.pos[2] + v1.pos[2] + v2.pos[2]) / 3;
      return nx * tx + ny * ty + nz * tz < 0 ? [v0, v2, v1] : [v0, v1, v2];
    };
    const pushIn = (a, b, c) => rawTris.push({ verts: orientInwardTo(a, b, c, mouthFrontRef), partId, zone: "cavity" });
    // Back throat wall
    pushIn(bTL, bBL, bBR);
    pushIn(bTL, bBR, bTR);
    // Palate roof (faces down/+Z)
    pushIn(fTL, bTL, bTR);
    pushIn(fTL, bTR, fTR);
    pushIn(fTL, fTR, fTC);
    // Tongue/floor (faces up/+Z)
    pushIn(fBL, bBR, bBL);
    pushIn(fBL, fBR, bBR);
    pushIn(fBL, fBC, fBR);
    // Left & right inner cheek walls
    pushIn(fTL, fBL, bBL);
    pushIn(fTL, bBL, bTL);
    pushIn(fTR, bTR, bBR);
    pushIn(fTR, bBR, fBR);
    void addCav;
  }

  // 6: Upper & Lower 3D Teeth Arches (partId = 6)
  {
    const partId = 6;
    const xs = [-0.185, -0.095, 0.0, 0.095, 0.185];
    const zs = [0.648, 0.715, 0.742, 0.715, 0.648];
    const mkTooth = (x, y, z, u, v, jaw) => ({
      pos: [x, y, z],
      sq: morphDisplacement("square", x, y, z, false),
      lo: morphDisplacement("long", x, y, z, false),
      ro: morphDisplacement("round", x, y, z, false),
      uv: [u, v],
      jaw,
      mouth: 0.75,
      brow: 0,
      partId,
      weldTag: jaw > 0.5 ? "teethLo" : "teethUp",
    });
    const upTop = [], upBot = [], loTop = [], loBot = [];
    for (let i = 0; i < xs.length; i++) {
      const u = i / (xs.length - 1);
      upTop.push(mkTooth(xs[i], -0.372, zs[i], u, 0.0, 0.04));
      upBot.push(mkTooth(xs[i], -0.419, zs[i] - 0.004, u, 1.0, 0.04));
      loTop.push(mkTooth(xs[i], -0.421, zs[i] - 0.008, u, 1.0, 0.94));
      loBot.push(mkTooth(xs[i], -0.468, zs[i] - 0.004, u, 0.0, 0.96));
    }
    for (let i = 0; i < xs.length - 1; i++) {
      rawTris.push({ verts: orientOutward(upTop[i], upBot[i], upBot[i + 1], [0, -0.40, 0.40]), partId, zone: "teeth" });
      rawTris.push({ verts: orientOutward(upTop[i], upBot[i + 1], upTop[i + 1], [0, -0.40, 0.40]), partId, zone: "teeth" });
      rawTris.push({ verts: orientOutward(loTop[i], loBot[i], loBot[i + 1], [0, -0.44, 0.40]), partId, zone: "teeth" });
      rawTris.push({ verts: orientOutward(loTop[i], loBot[i + 1], loTop[i + 1], [0, -0.44, 0.40]), partId, zone: "teeth" });
    }
  }

  const headTotalTriangleCount = rawTris.length;

  // 7 & 8: Sculpted UV-Mapped Upper Torso + Stood-Up Popped Collar
  //   partId 7 = outer coat / shoulders / collar outer + inner lining + top rim
  //   partId 8 = undershirt turtleneck throat & chest V-core (inner-cavity AO)
  // The bare skin neck cylinder (terminating y ~ -1.075, r ~0.45 around z ~ -0.12)
  // penetrates cleanly into the undershirt turtleneck ring (y = -1.04) so there is
  // never a sky/background gap at the neck junction regardless of head pose.
  {
    const N = 12;
    const th = (i) => (i / N) * Math.PI * 2;

    // Front V-notch: the coat front recedes toward the body, letting the
    // undershirt chest core show through a real 3D V-opening between the lapels.
    const coatNotch = (t) => {
      const a = Math.min(Math.abs(t), 2 * Math.PI - Math.abs(t));
      return lerp(0.52, 1.0, smoothstep(0.28, 1.2, a));
    };
    // Coat pelts unfold like the head: front lapel edge (u 0.66 / 0.34) -> back
    // centerline seam (u 1.0 / 0.0).
    const coatU = (t) => (t <= Math.PI ? lerp(0.66, 1.0, t / Math.PI) : lerp(0.34, 0.0, (t - Math.PI) / Math.PI));

    const mk = (x, y, z, u, v, partId, weldTag, sq, lo) => ({
      pos: [x, y, z],
      sq: sq || [0, 0, 0],
      lo: lo || [0, 0, 0],
      ro: [0, 0, 0],
      uv: [u, v],
      jaw: 0, mouth: 0, brow: 0, partId, weldTag,
    });

    const addTri = (a, b, c, partId, zone, ref) => {
      rawTris.push({ verts: orientOutward(a, b, c, ref), partId, zone });
    };

    // ---- Coat body (partId 7): full watertight lathe with faceted front V ----
    {
      const partId = 7;
      const rings = [
        { y: -1.08, rx: 0.52, zc: -0.12, rz: 0.52, v: 0.30, notch: false },
        { y: -1.26, rx: 1.30, zc: -0.02, rz: 0.58, v: 0.55, notch: true },
        { y: -1.76, rx: 1.32, zc: -0.02, rz: 0.58, v: 1.00, notch: true },
      ];
      const ringPts = [];
      for (const spec of rings) {
        const ring = [];
        for (let i = 0; i <= N; i++) {
          const t = th(i);
          const s = Math.sin(t), c = Math.cos(t);
          const nf = spec.notch ? coatNotch(t) : 1.0;
          const x = s * spec.rx;
          const z = spec.zc + c * spec.rz * nf;
          const u = coatU(t);
          const bulk = spec.y <= -1.26 ? 0.14 : 0.0;
          const lo = [Math.sign(x) * bulk, 0, 0];
          ring.push(mk(x, spec.y, z, u, spec.v, partId, "torsoCoat", null, lo));
        }
        ringPts.push(ring);
      }
      for (let r = 0; r < ringPts.length - 1; r++) {
        const A = ringPts[r], B = ringPts[r + 1];
        const yMid = (A[0].pos[1] + B[0].pos[1]) / 2;
        for (let i = 0; i < N; i++) {
          addTri(A[i], B[i], B[i + 1], partId, "torsoCoat", [0, yMid, -0.12]);
          addTri(A[i], B[i + 1], A[i + 1], partId, "torsoCoat", [0, yMid, -0.12]);
        }
      }
    }

    // ---- Popped collar (partId 7): outer + inner + top rim, open in front V ----
    // The collar base sits on the coat neckline (y = -1.08). The top rim is
    // authored "laid flat" and the aMorphSquare delta pops it up to y ~ -0.66.
    {
      const partId = 7;
      const zc = -0.12;
      const baseY = -1.08, baseR = 0.52;
      const flatY = -0.98, flatR = 0.50;
      const popY = -0.66, popR = 0.58;
      const flatYIn = -0.96, flatRIn = 0.42;
      const popYIn = -0.66, popRIn = 0.46;

      const base = [], outerTop = [], innerTop = [];
      for (let i = 1; i <= N - 1; i++) {
        const t = th(i);
        const s = Math.sin(t), c = Math.cos(t);
        const u = lerp(0.92, 0.08, (i - 1) / (N - 2));
        base.push(mk(s * baseR, baseY, zc + c * baseR, u, 0.28, partId, "torsoCollarOut"));

        const fx = s * flatR, fz = zc + c * flatR;
        const px = s * popR, pz = zc + c * popR;
        outerTop.push(mk(fx, flatY, fz, u, 0.02, partId, "torsoCollarOut", [px - fx, popY - flatY, pz - fz], null));

        const fxi = s * flatRIn, fzi = zc + c * flatRIn;
        const pxi = s * popRIn, pzi = zc + c * popRIn;
        innerTop.push(mk(fxi, flatYIn, fzi, u, 0.03, partId, "torsoCollarIn", [pxi - fxi, popYIn - flatYIn, pzi - fzi], null));
      }
      const M = base.length; // N - 2 = 10 collar segments
      for (let k = 0; k < M - 1; k++) {
        addTri(base[k], outerTop[k], outerTop[k + 1], partId, "torsoCollarOut", [0, -0.9, zc]);
        addTri(base[k], outerTop[k + 1], base[k + 1], partId, "torsoCollarOut", [0, -0.9, zc]);
        addTri(base[k], innerTop[k + 1], innerTop[k], partId, "torsoCollarIn", [0, -0.9, 2.0]);
        addTri(base[k], base[k + 1], innerTop[k + 1], partId, "torsoCollarIn", [0, -0.9, 2.0]);
        addTri(outerTop[k], innerTop[k], innerTop[k + 1], partId, "torsoCollarRim", [0, -2.0, zc]);
        addTri(outerTop[k], innerTop[k + 1], outerTop[k + 1], partId, "torsoCollarRim", [0, -2.0, zc]);
      }
    }

    // ---- Undershirt turtleneck + chest V-core (partId 8): watertight core ----
    {
      const partId = 8;
      const rings = [
        { y: -1.04, rx: 0.47, zc: -0.12, rz: 0.47, v: 0.30 },
        { y: -1.25, rx: 0.85, zc: -0.02, rz: 0.44, v: 0.46 },
        { y: -1.74, rx: 1.34, zc: -0.02, rz: 0.48, v: 0.76 },
      ];
      const ringPts = [];
      for (const spec of rings) {
        const ring = [];
        for (let i = 0; i <= N; i++) {
          const t = th(i);
          const s = Math.sin(t), c = Math.cos(t);
          const x = s * spec.rx;
          const z = spec.zc + c * spec.rz;
          const u = 0.5 + 0.16 * Math.sin(t);
          ring.push(mk(x, spec.y, z, u, spec.v, partId, "torsoUnder"));
        }
        ringPts.push(ring);
      }
      for (let r = 0; r < ringPts.length - 1; r++) {
        const A = ringPts[r], B = ringPts[r + 1];
        const yMid = (A[0].pos[1] + B[0].pos[1]) / 2;
        for (let i = 0; i < N; i++) {
          addTri(A[i], B[i], B[i + 1], partId, "undershirt", [0, yMid, -0.12]);
          addTri(A[i], B[i + 1], A[i + 1], partId, "undershirt", [0, yMid, -0.12]);
        }
      }
    }
  }

  // -------------------------------------------------------------------------
  // Assemble Non-Indexed 8-Attribute Buffers + Welded Smooth & Flat Normals
  // -------------------------------------------------------------------------

  const triCount = rawTris.length;
  const vertCount = triCount * 3;

  const aPos = new Float32Array(vertCount * 3);
  const aMorphSquare = new Float32Array(vertCount * 3);
  const aMorphLong = new Float32Array(vertCount * 3);
  const aMorphRound = new Float32Array(vertCount * 3);
  const aNormalSmooth = new Float32Array(vertCount * 3);
  const aNormalFlat = new Float32Array(vertCount * 3);
  const aUvBary = new Float32Array(vertCount * 4);
  const aAnim = new Float32Array(vertCount * 4);

  const smoothAcc = new Map();
  const keys = new Array(vertCount);
  const skinUVTris = [];
  const torsoUVTris = [];

  for (let t = 0; t < triCount; t++) {
    const tri = rawTris[t];
    const [v0, v1, v2] = tri.verts;
    const e1x = v1.pos[0] - v0.pos[0], e1y = v1.pos[1] - v0.pos[1], e1z = v1.pos[2] - v0.pos[2];
    const e2x = v2.pos[0] - v0.pos[0], e2y = v2.pos[1] - v0.pos[1], e2z = v2.pos[2] - v0.pos[2];
    let nx = e1y * e2z - e1z * e2y;
    let ny = e1z * e2x - e1x * e2z;
    let nz = e1x * e2y - e1y * e2x;
    const nl = Math.hypot(nx, ny, nz) || 1;
    const fnx = nx / nl, fny = ny / nl, fnz = nz / nl;

    if (tri.partId === 0) {
      skinUVTris.push({
        uv: [v0.uv, v1.uv, v2.uv],
        zone: tri.zone,
      });
    } else if (tri.partId === 7 || tri.partId === 8) {
      torsoUVTris.push({
        uv: [v0.uv, v1.uv, v2.uv],
        partId: tri.partId,
        zone: tri.zone,
      });
    }

    for (let k = 0; k < 3; k++) {
      const v = tri.verts[k];
      const vi = t * 3 + k;
      aPos[vi * 3] = v.pos[0];
      aPos[vi * 3 + 1] = v.pos[1];
      aPos[vi * 3 + 2] = v.pos[2];

      aMorphSquare[vi * 3] = v.sq[0];
      aMorphSquare[vi * 3 + 1] = v.sq[1];
      aMorphSquare[vi * 3 + 2] = v.sq[2];

      aMorphLong[vi * 3] = v.lo[0];
      aMorphLong[vi * 3 + 1] = v.lo[1];
      aMorphLong[vi * 3 + 2] = v.lo[2];

      aMorphRound[vi * 3] = v.ro[0];
      aMorphRound[vi * 3 + 1] = v.ro[1];
      aMorphRound[vi * 3 + 2] = v.ro[2];

      aNormalFlat[vi * 3] = fnx;
      aNormalFlat[vi * 3 + 1] = fny;
      aNormalFlat[vi * 3 + 2] = fnz;

      aUvBary[vi * 4] = v.uv[0];
      aUvBary[vi * 4 + 1] = v.uv[1];
      aUvBary[vi * 4 + 2] = k === 0 ? 1 : 0;
      aUvBary[vi * 4 + 3] = k === 1 ? 1 : 0;

      aAnim[vi * 4] = v.jaw;
      aAnim[vi * 4 + 1] = v.mouth;
      aAnim[vi * 4 + 2] = v.brow;
      aAnim[vi * 4 + 3] = v.partId;

      const wKey =
        v.weldTag + "|" +
        Math.round(v.pos[0] * 1e4) + "," +
        Math.round(v.pos[1] * 1e4) + "," +
        Math.round(v.pos[2] * 1e4);
      keys[vi] = wKey;
      let acc = smoothAcc.get(wKey);
      if (!acc) {
        acc = [0, 0, 0];
        smoothAcc.set(wKey, acc);
      }
      // Area-weighted normal accumulation
      acc[0] += nx;
      acc[1] += ny;
      acc[2] += nz;
    }
  }

  for (let vi = 0; vi < vertCount; vi++) {
    const acc = smoothAcc.get(keys[vi]);
    const l = Math.hypot(acc[0], acc[1], acc[2]) || 1;
    aNormalSmooth[vi * 3] = acc[0] / l;
    aNormalSmooth[vi * 3 + 1] = acc[1] / l;
    aNormalSmooth[vi * 3 + 2] = acc[2] / l;
  }

  // Precompute morphed eye centers for left (-1) and right (+1) eyeballs so the
  // vertex shader can rotate each eyeball accurately around its morphed center!
  const eyeCenterMorph = {
    ovalR: EYE_SOCKET_CENTER_R.slice(),
    squareDeltaR: morphDisplacement("square", EYE_SOCKET_CENTER_R[0], EYE_SOCKET_CENTER_R[1], EYE_SOCKET_CENTER_R[2], false),
    longDeltaR: morphDisplacement("long", EYE_SOCKET_CENTER_R[0], EYE_SOCKET_CENTER_R[1], EYE_SOCKET_CENTER_R[2], false),
    roundDeltaR: morphDisplacement("round", EYE_SOCKET_CENTER_R[0], EYE_SOCKET_CENTER_R[1], EYE_SOCKET_CENTER_R[2], false),
  };

  cachedMeshData = {
    uvVersion: UV_ATLAS_VERSION,
    skinTriangleCount,
    headTotalTriangleCount,
    totalTriangleCount: triCount,
    headVertexCount: headTotalTriangleCount * 3,
    totalVertexCount: vertCount,
    skinUVTris,
    torsoUVTris,
    eyeCenterMorph,
    attributes: {
      aPos,
      aMorphSquare,
      aMorphLong,
      aMorphRound,
      aNormalSmooth,
      aNormalFlat,
      aUvBary,
      aAnim,
    },
  };
  return cachedMeshData;
}

// ---------------------------------------------------------------------------
// Procedural 1024x1024 UV Atlas Generators (template, presets, wireframe, landmarks)
// ---------------------------------------------------------------------------

function make2DCanvas(size) {
  if (typeof document !== "undefined" && document.createElement) {
    const c = document.createElement("canvas");
    c.width = size;
    c.height = size;
    return c;
  }
  if (typeof OffscreenCanvas !== "undefined") {
    return new OffscreenCanvas(size, size);
  }
  throw new Error("Canvas 2D context unavailable in this environment");
}

function seededRandom(seed) {
  let a = seed | 0;
  return () => {
    a = (a + 0x6d2b79f5) | 0;
    let t = Math.imul(a ^ (a >>> 15), 1 | a);
    t = (t + Math.imul(t ^ (t >>> 7), 61 | t)) ^ t;
    return ((t ^ (t >>> 14)) >>> 0) / 4294967296;
  };
}

function rgbaStr(hex, alpha = 1) {
  const [r, g, b] = hexToRgb01(hex);
  return `rgba(${Math.round(r * 255)},${Math.round(g * 255)},${Math.round(b * 255)},${alpha})`;
}

const presetCanvasCache = new Map();

export function paintGoldeneyePreset(presetId = "agent", size = 1024, useCache = true) {
  const id = GOLDENEYE_PRESETS[presetId] ? presetId : "agent";
  const cacheKey = id + "@" + size;
  if (useCache && presetCanvasCache.has(cacheKey)) {
    return presetCanvasCache.get(cacheKey);
  }

  const spec = GOLDENEYE_PRESETS[id];
  const canvas = make2DCanvas(size);
  const ctx = canvas.getContext("2d");
  const S = size;
  const px = (u) => u * S;
  const py = (v) => v * S;

  // 1. Base dilated pelt fill (matches skinBase across entire canvas so zero dark
  // seam bleed ever occurs at rear wrap seam or collar boundary even at 64x64!).
  ctx.fillStyle = spec.skinBase;
  ctx.fillRect(0, 0, S, S);

  // Subtle vertical anatomical warmth gradient (forehead slightly lighter, jaw/neck grounded).
  const baseGrad = ctx.createLinearGradient(0, py(0.10), 0, py(0.95));
  baseGrad.addColorStop(0.0, spec.skinLight);
  baseGrad.addColorStop(0.28, spec.skinLight);
  baseGrad.addColorStop(0.55, spec.skinBase);
  baseGrad.addColorStop(0.82, spec.skinBase);
  baseGrad.addColorStop(1.0, spec.skinDark);
  ctx.fillStyle = baseGrad;
  ctx.fillRect(0, 0, S, S);

  // 2. Subtle N64 skin micro-grain / pore texture (symmetric across rear seam!).
  const rnd = seededRandom(id.charCodeAt(0) * 977 + id.length * 131);
  for (let i = 0; i < 1600; i++) {
    const u = 0.06 + rnd() * 0.44;
    const v = 0.22 + rnd() * 0.68;
    const rad = (0.0018 + rnd() * 0.0038) * S;
    const light = rnd() > 0.5;
    ctx.fillStyle = light ? rgbaStr(spec.skinLight, 0.075) : rgbaStr(spec.skinDark, 0.075);
    for (const uu of [u, 1 - u]) {
      ctx.beginPath();
      ctx.arc(px(uu), py(v), rad, 0, Math.PI * 2);
      ctx.fill();
    }
  }

  // Helper for symmetric soft radial shading blobs
  const softBlob = (uOff, v, rx, ry, color, alpha) => {
    const sides = uOff === 0 ? [0] : [-1, 1];
    for (const s of sides) {
      const cx = px(0.5 + s * uOff);
      const cy = py(v);
      const rMax = Math.max(rx, ry) * S;
      ctx.save();
      ctx.translate(cx, cy);
      ctx.scale(rx / Math.max(rx, ry), ry / Math.max(rx, ry));
      const g = ctx.createRadialGradient(0, 0, 0, 0, 0, rMax);
      g.addColorStop(0, rgbaStr(color, alpha));
      g.addColorStop(0.55, rgbaStr(color, alpha * 0.42));
      g.addColorStop(1, rgbaStr(color, 0));
      ctx.fillStyle = g;
      ctx.beginPath();
      ctx.arc(0, 0, rMax, 0, Math.PI * 2);
      ctx.fill();
      ctx.restore();
    }
  };

  // 3. Diffuse Albedo Anatomical Facial Contours (zero harsh directional shadows!)
  // Cheekbone highlights & sub-malar contours
  softBlob(0.145, 0.505, 0.065, 0.038, spec.skinLight, 0.34);
  softBlob(0.150, 0.625, 0.068, 0.055, spec.skinDark, 0.22);
  // Forehead center & brow bone highlight
  softBlob(0.0, 0.305, 0.14, 0.048, spec.skinLight, 0.26);
  // Eye socket soft ambient recess
  softBlob(0.106, 0.442, 0.066, 0.042, spec.skinDark, 0.38);
  // Nasal bridge highlight + nasal sidewall contours + nostril shading
  softBlob(0.038, 0.485, 0.022, 0.075, spec.skinDark, 0.26);
  softBlob(0.0, 0.495, 0.017, 0.078, spec.skinLight, 0.42);
  softBlob(0.0, 0.556, 0.024, 0.022, spec.skinLight, 0.45); // nose tip albedo warmth
  softBlob(0.042, 0.592, 0.015, 0.010, "#24120d", 0.52); // nostrils
  softBlob(0.056, 0.578, 0.016, 0.018, spec.skinDark, 0.32); // alar crease
  // Philtrum dimple + mentolabial chin crease + chin highlight + submental neck shade
  softBlob(0.0, 0.630, 0.018, 0.018, spec.skinDark, 0.22);
  softBlob(0.0, 0.735, 0.050, 0.016, spec.skinDark, 0.28);
  softBlob(0.0, 0.780, 0.055, 0.028, spec.skinLight, 0.26);
  softBlob(0.0, 0.835, 0.180, 0.035, spec.skinDark, 0.32);

  // Subtle cheek/nose warmth
  softBlob(0.118, 0.545, 0.052, 0.034, spec.lipLower, 0.14);
  softBlob(0.0, 0.558, 0.028, 0.020, spec.lipLower, 0.12);

  // 4. Detailed Painted Ears in Left (u~0.202) & Right (u~0.798) Profile Zones
  for (const s of [-1, 1]) {
    const eu = 0.5 + s * 0.298;
    const ev = 0.484;
    // Outer helix highlight
    softBlob(0.298, ev, 0.046, 0.092, spec.skinLight, 0.30);
    // Concha bowl recess
    ctx.save();
    ctx.strokeStyle = rgbaStr(spec.skinDark, 0.62);
    ctx.lineWidth = S * 0.006;
    ctx.lineCap = "round";
    ctx.beginPath();
    ctx.ellipse(px(eu - s * 0.014), py(ev), S * 0.022, S * 0.055, 0, 0, Math.PI * 2);
    ctx.stroke();
    // Deep ear canal / concha shadow
    ctx.fillStyle = rgbaStr(spec.skinDark, 0.55);
    ctx.beginPath();
    ctx.ellipse(px(eu - s * 0.020), py(ev + 0.006), S * 0.012, S * 0.028, 0, 0, Math.PI * 2);
    ctx.fill();
    // Antihelix inner ridge highlight
    ctx.strokeStyle = rgbaStr(spec.skinLight, 0.55);
    ctx.lineWidth = S * 0.0045;
    ctx.beginPath();
    ctx.arc(px(eu - s * 0.010), py(ev), S * 0.032, -Math.PI * 0.42, Math.PI * 0.42, s < 0);
    ctx.stroke();
    ctx.restore();
  }

  // 5. Reference Eye Artwork & Palpebral Lash Rim (around & inside eye socket cutouts)
  // Note: in 3D the eye opening polygon is cut out to reveal the live 3D eyeballs & eyelids,
  // while the surrounding orbital lid crease/lashes sit on the skin mesh AND the painted
  // inner eye makes template.png / 2D previews complete, unmistakable human face atlases!
  for (const s of [-1, 1]) {
    const pIn = [px(0.5 + s * 0.056), py(0.448)];
    const pUpIn = [px(0.5 + s * 0.088), py(0.420)];
    const pUpOut = [px(0.5 + s * 0.130), py(0.422)];
    const pOut = [px(0.5 + s * 0.160), py(0.446)];
    const pLoOut = [px(0.5 + s * 0.130), py(0.468)];
    const pLoIn = [px(0.5 + s * 0.088), py(0.470)];

    // Upper eyelid fold line just above socket
    ctx.save();
    ctx.strokeStyle = rgbaStr(spec.skinDark, 0.58);
    ctx.lineWidth = S * 0.0032;
    ctx.lineCap = "round";
    ctx.beginPath();
    ctx.moveTo(px(0.5 + s * 0.054), py(0.436));
    ctx.quadraticCurveTo(px(0.5 + s * 0.108), py(0.398), px(0.5 + s * 0.164), py(0.434));
    ctx.stroke();

    // Reference sclera + iris inside the 2D eye polygon
    ctx.beginPath();
    ctx.moveTo(pIn[0], pIn[1]);
    ctx.lineTo(pUpIn[0], pUpIn[1]);
    ctx.lineTo(pUpOut[0], pUpOut[1]);
    ctx.lineTo(pOut[0], pOut[1]);
    ctx.lineTo(pLoOut[0], pLoOut[1]);
    ctx.lineTo(pLoIn[0], pLoIn[1]);
    ctx.closePath();
    ctx.fillStyle = "#ebe9e4";
    ctx.fill();

    ctx.save();
    ctx.clip();
    const icx = px(0.5 + s * 0.107);
    const icy = py(0.444);
    ctx.fillStyle = spec.eyeColor;
    ctx.beginPath();
    ctx.arc(icx, icy, S * 0.021, 0, Math.PI * 2);
    ctx.fill();
    ctx.fillStyle = "#12151a";
    ctx.beginPath();
    ctx.arc(icx, icy, S * 0.0095, 0, Math.PI * 2);
    ctx.fill();
    ctx.fillStyle = "rgba(255,255,255,0.85)";
    ctx.beginPath();
    ctx.arc(icx - s * S * 0.006, icy - S * 0.006, S * 0.0035, 0, Math.PI * 2);
    ctx.fill();
    ctx.restore();

    // Lash / lid rim framing the socket cutout (visible on skin mesh border!)
    ctx.strokeStyle = rgbaStr("#261a15", 0.68);
    ctx.lineWidth = S * 0.0042;
    ctx.beginPath();
    ctx.moveTo(pIn[0], pIn[1]);
    ctx.lineTo(pUpIn[0], pUpIn[1]);
    ctx.lineTo(pUpOut[0], pUpOut[1]);
    ctx.lineTo(pOut[0], pOut[1]);
    ctx.stroke();

    ctx.strokeStyle = rgbaStr(spec.skinDark, 0.55);
    ctx.lineWidth = S * 0.0026;
    ctx.beginPath();
    ctx.moveTo(pIn[0], pIn[1]);
    ctx.lineTo(pLoIn[0], pLoIn[1]);
    ctx.lineTo(pLoOut[0], pLoOut[1]);
    ctx.lineTo(pOut[0], pOut[1]);
    ctx.stroke();
    ctx.restore();
  }

  // 6. Character Freckles / Tactical Camo / Facial Wrinkles / Scars
  if (spec.freckles > 0) {
    const frRnd = seededRandom(4242);
    ctx.fillStyle = rgbaStr("#9c5c3c", 0.34 * spec.freckles);
    for (let i = 0; i < 190; i++) {
      const uOff = frRnd() * 0.175;
      const v = 0.465 + frRnd() * 0.145;
      if (uOff > 0.06 && uOff < 0.15 && v < 0.48) continue;
      const r = (0.0012 + frRnd() * 0.0018) * S;
      const side = frRnd() > 0.5 ? 1 : -1;
      ctx.beginPath();
      ctx.arc(px(0.5 + side * uOff), py(v), r, 0, Math.PI * 2);
      ctx.fill();
    }
  }

  if (spec.camo) {
    // Tactical stealth camo stripes across cheekbones & nose bridge
    ctx.save();
    ctx.lineCap = "round";
    const stripes = [
      [[0.33, 0.525], [0.43, 0.552], "#2b3329", 0.017],
      [[0.34, 0.562], [0.42, 0.585], "#1e221e", 0.013],
      [[0.57, 0.552], [0.67, 0.525], "#2b3329", 0.017],
      [[0.58, 0.585], [0.66, 0.562], "#1e221e", 0.013],
      [[0.46, 0.488], [0.54, 0.495], "#272e26", 0.012],
    ];
    for (const [p0, p1, col, w] of stripes) {
      ctx.strokeStyle = rgbaStr(col, 0.72);
      ctx.lineWidth = S * w;
      ctx.beginPath();
      ctx.moveTo(px(p0[0]), py(p0[1]));
      ctx.lineTo(px(p1[0]), py(p1[1]));
      ctx.stroke();
    }
    ctx.restore();
  }

  if (spec.wrinkles > 0.08) {
    const a = 0.38 * spec.wrinkles;
    ctx.save();
    ctx.strokeStyle = rgbaStr(spec.skinDark, a);
    ctx.lineCap = "round";
    // Forehead lines
    for (const vv of [0.295, 0.320]) {
      ctx.lineWidth = S * 0.0022;
      ctx.beginPath();
      ctx.moveTo(px(0.39), py(vv));
      ctx.quadraticCurveTo(px(0.50), py(vv + 0.007), px(0.61), py(vv));
      ctx.stroke();
    }
    // Nasolabial smile/character creases & crow's feet
    for (const s of [-1, 1]) {
      ctx.lineWidth = S * 0.0028;
      ctx.beginPath();
      ctx.moveTo(px(0.5 + s * 0.062), py(0.588));
      ctx.quadraticCurveTo(px(0.5 + s * 0.110), py(0.635), px(0.5 + s * 0.106), py(0.692));
      ctx.stroke();

      ctx.lineWidth = S * 0.0018;
      for (const dv of [-0.010, 0.002, 0.013]) {
        ctx.beginPath();
        ctx.moveTo(px(0.5 + s * 0.164), py(0.446));
        ctx.lineTo(px(0.5 + s * 0.192), py(0.446 + dv));
        ctx.stroke();
      }
    }
    ctx.restore();
  }

  if (spec.scar) {
    // Diagonal healed battle scar across left brow & upper cheek (avoiding eye cutout)
    ctx.save();
    ctx.lineCap = "round";
    for (const seg of [
      [[0.392, 0.320], [0.408, 0.406]],
      [[0.418, 0.484], [0.434, 0.565]],
    ]) {
      ctx.strokeStyle = rgbaStr(spec.skinDark, 0.55);
      ctx.lineWidth = S * 0.0065;
      ctx.beginPath();
      ctx.moveTo(px(seg[0][0]), py(seg[0][1]));
      ctx.lineTo(px(seg[1][0]), py(seg[1][1]));
      ctx.stroke();

      ctx.strokeStyle = rgbaStr(spec.skinLight, 0.78);
      ctx.lineWidth = S * 0.0032;
      ctx.beginPath();
      ctx.moveTo(px(seg[0][0] + 0.0015), py(seg[0][1]));
      ctx.lineTo(px(seg[1][0] + 0.0015), py(seg[1][1]));
      ctx.stroke();
    }
    ctx.restore();
  }

  // 7. Facial Hair: Stubble, Full Beard / Goatee, Mustache
  if (spec.stubble > 0 || spec.beard > 0) {
    const isFullBeard = spec.beard >= 0.7;
    const isGoatee = spec.beard > 0.2 && spec.beard < 0.7;
    const jawGrad = ctx.createRadialGradient(px(0.5), py(0.73), S * 0.03, px(0.5), py(0.70), S * 0.27);
    const shadeAlpha = Math.max(spec.stubble * 0.45, isFullBeard ? 0.82 : 0.16);
    jawGrad.addColorStop(0, rgbaStr(spec.hairColor, shadeAlpha));
    jawGrad.addColorStop(0.75, rgbaStr(spec.hairColor, shadeAlpha * 0.78));
    jawGrad.addColorStop(1, rgbaStr(spec.hairColor, 0));

    ctx.save();
    ctx.beginPath();
    if (isGoatee) {
      ctx.ellipse(px(0.5), py(0.725), S * 0.095, S * 0.092, 0, 0, Math.PI * 2);
    } else {
      ctx.moveTo(px(0.245), py(0.470));
      ctx.quadraticCurveTo(px(0.265), py(0.680), px(0.350), py(0.790));
      ctx.quadraticCurveTo(px(0.500), py(0.840), px(0.650), py(0.790));
      ctx.quadraticCurveTo(px(0.735), py(0.680), px(0.755), py(0.470));
      ctx.lineTo(px(0.720), py(0.470));
      ctx.quadraticCurveTo(px(0.685), py(0.635), px(0.605), py(0.655));
      ctx.quadraticCurveTo(px(0.500), py(0.635), px(0.395), py(0.655));
      ctx.quadraticCurveTo(px(0.315), py(0.635), px(0.280), py(0.470));
      ctx.closePath();
    }
    ctx.fillStyle = jawGrad;
    ctx.fill();

    // Hair-strand texture strokes for beard/stubble
    const bRnd = seededRandom(7717 + id.charCodeAt(0));
    const count = isFullBeard ? 1100 : isGoatee ? 420 : 340;
    ctx.clip();
    for (let i = 0; i < count; i++) {
      const u = 0.24 + bRnd() * 0.52;
      const v = 0.48 + bRnd() * 0.35;
      const hi = bRnd() > 0.62;
      ctx.strokeStyle = rgbaStr(hi ? spec.hairHighlight : spec.hairColor, isFullBeard || isGoatee ? 0.55 : 0.22);
      ctx.lineWidth = S * (isFullBeard || isGoatee ? 0.0022 : 0.0014);
      ctx.beginPath();
      ctx.moveTo(px(u), py(v));
      ctx.lineTo(px(u + (0.5 - u) * 0.015), py(v + 0.010));
      ctx.stroke();
    }
    ctx.restore();
  }

  // 8. Closed Neutral Lips (Upper Lip strictly v <= 0.680, Lower Lip strictly v >= 0.680!)
  {
    ctx.save();
    // Upper lip (Cupid's bow -> corners at u = 0.5 +- 0.092, v = 0.680)
    ctx.beginPath();
    ctx.moveTo(px(0.408), py(0.680));
    ctx.quadraticCurveTo(px(0.440), py(0.646), px(0.476), py(0.647));
    ctx.lineTo(px(0.500), py(0.654));
    ctx.lineTo(px(0.524), py(0.647));
    ctx.quadraticCurveTo(px(0.560), py(0.646), px(0.592), py(0.680));
    ctx.closePath();
    ctx.fillStyle = spec.lipUpper;
    ctx.fill();

    // Lower lip (v = 0.680 -> 0.715)
    ctx.beginPath();
    ctx.moveTo(px(0.408), py(0.680));
    ctx.quadraticCurveTo(px(0.452), py(0.718), px(0.500), py(0.717));
    ctx.quadraticCurveTo(px(0.548), py(0.718), px(0.592), py(0.680));
    ctx.closePath();
    const lipGrad = ctx.createLinearGradient(0, py(0.680), 0, py(0.718));
    lipGrad.addColorStop(0.0, spec.lipUpper);
    lipGrad.addColorStop(0.45, spec.lipLower);
    lipGrad.addColorStop(1.0, spec.lipUpper);
    ctx.fillStyle = lipGrad;
    ctx.fill();

    // Subtle center lip highlight + crisp closed lip parting line at exact v = 0.680
    softBlob(0.0, 0.696, 0.036, 0.009, "#ffffff", 0.14);
    ctx.strokeStyle = rgbaStr("#2a1412", 0.68);
    ctx.lineWidth = S * 0.0028;
    ctx.beginPath();
    ctx.moveTo(px(0.408), py(0.680));
    ctx.quadraticCurveTo(px(0.455), py(0.682), px(0.500), py(0.680));
    ctx.quadraticCurveTo(px(0.545), py(0.682), px(0.592), py(0.680));
    ctx.stroke();
    ctx.restore();
  }

  // Mustache (drawn over philtrum above upper lip v = 0.618..0.660)
  if (spec.mustache > 0) {
    ctx.save();
    ctx.beginPath();
    ctx.moveTo(px(0.395), py(0.682));
    ctx.quadraticCurveTo(px(0.425), py(0.622), px(0.500), py(0.626));
    ctx.quadraticCurveTo(px(0.575), py(0.622), px(0.605), py(0.682));
    ctx.quadraticCurveTo(px(0.555), py(0.654), px(0.500), py(0.656));
    ctx.quadraticCurveTo(px(0.445), py(0.654), px(0.395), py(0.682));
    ctx.closePath();
    ctx.fillStyle = rgbaStr(spec.hairColor, 0.88 * spec.mustache);
    ctx.fill();
    ctx.clip();
    const mRnd = seededRandom(9001);
    for (let i = 0; i < 180; i++) {
      const u = 0.395 + mRnd() * 0.21;
      const v = 0.620 + mRnd() * 0.055;
      ctx.strokeStyle = rgbaStr(mRnd() > 0.5 ? spec.hairHighlight : spec.hairColor, 0.65);
      ctx.lineWidth = S * 0.002;
      ctx.beginPath();
      ctx.moveTo(px(u), py(v));
      ctx.lineTo(px(u + (u - 0.5) * 0.06), py(v + 0.014));
      ctx.stroke();
    }
    ctx.restore();
  }

  // 9. Eyebrows (anchored precisely along Brow1 -> Brow2 -> Brow3 at v ~ 0.350..0.370)
  for (const s of [-1, 1]) {
    ctx.save();
    const th = 0.013 * spec.browThickness;
    ctx.beginPath();
    ctx.moveTo(px(0.5 + s * 0.048), py(0.372 + th * 0.6));
    ctx.lineTo(px(0.5 + s * 0.050), py(0.366 - th * 0.7));
    ctx.quadraticCurveTo(px(0.5 + s * 0.116), py(0.344 - th * 0.8), px(0.5 + s * 0.176), py(0.370));
    ctx.quadraticCurveTo(px(0.5 + s * 0.116), py(0.354 + th * 0.6), px(0.5 + s * 0.048), py(0.372 + th * 0.6));
    ctx.closePath();
    ctx.fillStyle = rgbaStr(spec.browColor, 0.86);
    ctx.fill();

    // Individual brow hair strokes
    for (let k = 0; k < 22; k++) {
      const f = k / 21;
      const u0 = 0.5 + s * lerp(0.050, 0.170, f);
      const v0 = lerp(0.370, 0.356, Math.sin(f * Math.PI * 0.78));
      ctx.strokeStyle = rgbaStr(k % 3 === 0 ? spec.hairHighlight : spec.browColor, 0.7);
      ctx.lineWidth = S * 0.0018;
      ctx.beginPath();
      ctx.moveTo(px(u0), py(v0 + th * 0.45));
      ctx.lineTo(px(u0 + s * 0.007), py(v0 - th * 0.55));
      ctx.stroke();
    }
    ctx.restore();
  }

  // 10. Scalp, Hairline, Sideburns & Seamless Rear-Occiput Hair Cap
  {
    ctx.save();
    const isBuzz = spec.hairStyle === "buzz";
    const isParted = spec.hairStyle === "parted";
    const isCurly = spec.hairStyle === "curly";
    const isSwept = spec.hairStyle === "swept";

    ctx.beginPath();
    // Top of canvas down around rear occiput (u < 0.16 and u > 0.84 down to v = 0.62 nape),
    // behind ears, sideburns in front of ears (u ~ 0.24 / 0.76), and across forehead hairline!
    ctx.moveTo(0, 0);
    ctx.lineTo(S, 0);
    ctx.lineTo(S, py(0.625));
    // Right nape -> behind right ear -> over right ear -> right sideburn -> right temple -> forehead
    ctx.quadraticCurveTo(px(0.865), py(0.625), px(0.842), py(0.565));
    ctx.lineTo(px(0.835), py(0.395));
    ctx.quadraticCurveTo(px(0.795), py(0.365), px(0.758), py(0.395));
    // Right sideburn tab
    ctx.lineTo(px(0.752), py(isBuzz ? 0.445 : 0.495));
    ctx.lineTo(px(0.724), py(isBuzz ? 0.440 : 0.488));
    ctx.quadraticCurveTo(px(0.715), py(0.310), px(0.675), py(0.258));
    if (isParted) {
      ctx.quadraticCurveTo(px(0.610), py(0.228), px(0.565), py(0.242));
      ctx.quadraticCurveTo(px(0.490), py(0.272), px(0.390), py(0.244));
    } else if (isSwept) {
      ctx.quadraticCurveTo(px(0.580), py(0.232), px(0.500), py(0.254)); // classic subtle widow's peak
      ctx.quadraticCurveTo(px(0.420), py(0.232), px(0.325), py(0.258));
    } else {
      ctx.quadraticCurveTo(px(0.500), py(0.244), px(0.325), py(0.258));
    }
    // Left temple -> left sideburn -> over left ear -> behind left ear -> left nape
    ctx.quadraticCurveTo(px(0.285), py(0.310), px(0.276), py(isBuzz ? 0.440 : 0.488));
    ctx.lineTo(px(0.248), py(isBuzz ? 0.445 : 0.495));
    ctx.lineTo(px(0.242), py(0.395));
    ctx.quadraticCurveTo(px(0.205), py(0.365), px(0.165), py(0.395));
    ctx.lineTo(px(0.158), py(0.565));
    ctx.quadraticCurveTo(px(0.135), py(0.625), 0, py(0.625));
    ctx.closePath();

    ctx.fillStyle = rgbaStr(spec.hairColor, isBuzz ? 0.62 : 0.96);
    ctx.fill();

    // Hair strands / curls / buzz stipple inside clipped hair silhouette (symmetric at rear seam!)
    ctx.clip();
    const hRnd = seededRandom(31337 + id.charCodeAt(0));
    if (isCurly) {
      for (let i = 0; i < 900; i++) {
        const u = hRnd() * 0.5;
        const v = hRnd() * 0.62;
        const r = (0.004 + hRnd() * 0.007) * S;
        ctx.strokeStyle = rgbaStr(hRnd() > 0.45 ? spec.hairHighlight : spec.hairColor, 0.55);
        ctx.lineWidth = S * 0.0022;
        for (const uu of [u, 1 - u]) {
          ctx.beginPath();
          ctx.arc(px(uu), py(v), r, 0, Math.PI * 1.5);
          ctx.stroke();
        }
      }
    } else {
      const strokes = isBuzz ? 1200 : 850;
      for (let i = 0; i < strokes; i++) {
        const u = hRnd() * 0.5;
        const v = hRnd() * 0.62;
        const hi = hRnd() > 0.55;
        ctx.strokeStyle = rgbaStr(hi ? spec.hairHighlight : "#110d0b", isBuzz ? 0.32 : 0.46);
        ctx.lineWidth = S * (isBuzz ? 0.0016 : 0.0025);
        const len = isBuzz ? 0.005 : 0.024;
        for (const uu of [u, 1 - u]) {
          ctx.beginPath();
          ctx.moveTo(px(uu), py(v));
          ctx.lineTo(px(uu + (0.5 - uu) * 0.04), py(v - len));
          ctx.stroke();
        }
      }
    }
    ctx.restore();
  }

  // 11. Accessories / Implants Painted Directly onto the UV Atlas
  if (spec.glasses) {
    // Painted metallic wire-rim spectacles framing the left & right eye cutouts + temple arms
    ctx.save();
    ctx.strokeStyle = "#333942";
    ctx.lineWidth = S * 0.0052;
    ctx.lineJoin = "round";
    for (const s of [-1, 1]) {
      // Lens frame around eye cutout
      ctx.beginPath();
      ctx.roundRect
        ? ctx.roundRect(px(0.5 + (s < 0 ? -0.172 : 0.046)), py(0.402), S * 0.126, S * 0.082, S * 0.018)
        : ctx.rect(px(0.5 + (s < 0 ? -0.172 : 0.046)), py(0.402), S * 0.126, S * 0.082);
      ctx.stroke();
      // Subtle gold/steel highlight on upper frame
      ctx.strokeStyle = "#8d99ae";
      ctx.lineWidth = S * 0.0018;
      ctx.stroke();
      ctx.strokeStyle = "#333942";
      ctx.lineWidth = S * 0.0052;
      // Temple arm running back to top of ear root!
      ctx.beginPath();
      ctx.moveTo(px(0.5 + s * 0.172), py(0.432));
      ctx.lineTo(px(0.5 + s * 0.258), py(0.402));
      ctx.stroke();
    }
    // Nose bridge bar connecting the two lenses
    ctx.beginPath();
    ctx.moveTo(px(0.454), py(0.434));
    ctx.quadraticCurveTo(px(0.500), py(0.422), px(0.546), py(0.434));
    ctx.stroke();
    ctx.restore();
  }

  if (spec.cyberImplant) {
    // Right-temple cybernetic titanium plate & amber-gold data trace
    ctx.save();
    ctx.fillStyle = "#2b3038";
    ctx.strokeStyle = "#5b6472";
    ctx.lineWidth = S * 0.003;
    ctx.beginPath();
    ctx.moveTo(px(0.635), py(0.305));
    ctx.lineTo(px(0.735), py(0.320));
    ctx.lineTo(px(0.742), py(0.405));
    ctx.lineTo(px(0.675), py(0.420));
    ctx.lineTo(px(0.625), py(0.365));
    ctx.closePath();
    ctx.fill();
    ctx.stroke();

    // Glowing amber circuit trace & LED nodes
    ctx.strokeStyle = "#f59e0b";
    ctx.lineWidth = S * 0.0035;
    ctx.beginPath();
    ctx.moveTo(px(0.642), py(0.352));
    ctx.lineTo(px(0.688), py(0.352));
    ctx.lineTo(px(0.718), py(0.382));
    ctx.stroke();
    ctx.fillStyle = "#fbbf24";
    for (const [u, v] of [[0.642, 0.352], [0.718, 0.382], [0.722, 0.340]]) {
      ctx.beginPath();
      ctx.arc(px(u), py(v), S * 0.0045, 0, Math.PI * 2);
      ctx.fill();
    }
    ctx.restore();
  }

  // 12. Bare-neck guard for the canonical AI template. GOLDENEYE_UV_V1's neck
  // termination ring lives at v = 0.80..1.00; keep that entire band 100%
  // continuous bare skin — no collar, hem, dark border, or seam — so the
  // browser-supplied template_data_url never hints a collar to /v1/images/edits.
  if (id === "template") {
    const neckTop = py(0.80);
    const neckFeather = ctx.createLinearGradient(0, py(0.76), 0, neckTop);
    neckFeather.addColorStop(0, rgbaStr(spec.skinBase, 0));
    neckFeather.addColorStop(1, rgbaStr(spec.skinBase, 1));
    ctx.fillStyle = neckFeather;
    ctx.fillRect(0, py(0.76), S, neckTop - py(0.76));
    ctx.fillStyle = spec.skinBase;
    ctx.fillRect(0, neckTop, S, S - neckTop);
  }

  if (useCache) presetCanvasCache.set(cacheKey, canvas);
  return canvas;
}

export function paintGoldeneyeTemplate(size = 1024) {
  return paintGoldeneyePreset("template", size, false);
}

export function paintGoldeneyeWireframe(size = 1024, opts = {}) {
  const mesh = getGoldeneyeMeshData();
  const canvas = make2DCanvas(size);
  const ctx = canvas.getContext("2d");
  // Transparent background per Section 3 ("Exact UV mesh wireframe on a transparent background")
  ctx.clearRect(0, 0, size, size);

  if (opts.background) {
    ctx.fillStyle = opts.background;
    ctx.fillRect(0, 0, size, size);
  }

  ctx.save();
  ctx.strokeStyle = opts.strokeColor || "rgba(56, 239, 255, 0.88)";
  ctx.lineWidth = Math.max(1, size * 0.0014);
  ctx.lineJoin = "round";

  for (const tri of mesh.skinUVTris) {
    const [[u0, v0], [u1, v1], [u2, v2]] = tri.uv;
    ctx.beginPath();
    ctx.moveTo(u0 * size, v0 * size);
    ctx.lineTo(u1 * size, v1 * size);
    ctx.lineTo(u2 * size, v2 * size);
    ctx.closePath();
    ctx.stroke();
  }

  // Highlight eye socket cutouts & lip parting seam slightly crisper
  ctx.strokeStyle = opts.featureColor || "rgba(255, 210, 74, 0.95)";
  ctx.lineWidth = Math.max(1.5, size * 0.0024);
  const L = GOLDENEYE_UV_LANDMARKS.regions;
  ctx.beginPath();
  ctx.moveTo(L.mouthLine.uLeft * size, L.mouthLine.v * size);
  ctx.lineTo(L.mouthLine.uRight * size, L.mouthLine.v * size);
  ctx.stroke();

  ctx.restore();
  return canvas;
}

export function paintGoldeneyeLandmarks(size = 1024) {
  const mesh = getGoldeneyeMeshData();
  const canvas = make2DCanvas(size);
  const ctx = canvas.getContext("2d");
  const S = size;
  const R = GOLDENEYE_UV_LANDMARKS.regions;

  ctx.fillStyle = "#12151c";
  ctx.fillRect(0, 0, S, S);

  // 1. Fill every skin UV triangle with its exact color-coded anatomical region
  for (const tri of mesh.skinUVTris) {
    const reg = R[tri.zone];
    const col = reg && reg.color ? reg.color : "#888888";
    const [[u0, v0], [u1, v1], [u2, v2]] = tri.uv;
    ctx.beginPath();
    ctx.moveTo(u0 * S, v0 * S);
    ctx.lineTo(u1 * S, v1 * S);
    ctx.lineTo(u2 * S, v2 * S);
    ctx.closePath();
    ctx.fillStyle = col;
    ctx.fill();
    ctx.strokeStyle = "rgba(18, 21, 28, 0.32)";
    ctx.lineWidth = Math.max(1, S * 0.001);
    ctx.stroke();
  }

  // 2. Explicitly fill Left & Right 6-vertex Eye Socket Cutout masks
  for (const s of [-1, 1]) {
    const col = s < 0 ? R.eyeLeft.color : R.eyeRight.color;
    const pts = [
      [0.5 + s * 0.056, 0.448],
      [0.5 + s * 0.088, 0.420],
      [0.5 + s * 0.130, 0.422],
      [0.5 + s * 0.160, 0.446],
      [0.5 + s * 0.130, 0.468],
      [0.5 + s * 0.088, 0.470],
    ];
    ctx.beginPath();
    pts.forEach(([u, v], idx) => (idx === 0 ? ctx.moveTo(u * S, v * S) : ctx.lineTo(u * S, v * S)));
    ctx.closePath();
    ctx.fillStyle = col;
    ctx.fill();
    ctx.strokeStyle = "#ffffff";
    ctx.lineWidth = Math.max(1.5, S * 0.0022);
    ctx.stroke();
  }

  // 3. Mark Lip Parting Seam & Rear Wrap Seam Boundary
  ctx.save();
  ctx.strokeStyle = R.mouthLine.color;
  ctx.lineWidth = Math.max(2, S * 0.0035);
  ctx.beginPath();
  ctx.moveTo(R.mouthLine.uLeft * S, R.mouthLine.v * S);
  ctx.lineTo(R.mouthLine.uRight * S, R.mouthLine.v * S);
  ctx.stroke();

  // Rear wrap seam alignment markers on left & right pelt outer boundaries
  ctx.strokeStyle = R.rearSeam.color;
  ctx.lineWidth = Math.max(2, S * 0.0035);
  ctx.setLineDash([S * 0.010, S * 0.006]);
  for (const s of [-1, 1]) {
    const seamPts = [
      [0.5 + s * 0.155, 0.108],
      [0.5 + s * 0.305, 0.136],
      [0.5 + s * 0.412, 0.252],
      [0.5 + s * 0.425, 0.326],
      [0.5 + s * 0.425, 0.424],
      [0.5 + s * 0.422, 0.620],
      [0.5 + s * 0.415, 0.788],
      [0.5 + s * 0.410, 0.862],
    ];
    ctx.beginPath();
    seamPts.forEach(([u, v], idx) => (idx === 0 ? ctx.moveTo(u * S, v * S) : ctx.lineTo(u * S, v * S)));
    ctx.stroke();
  }
  ctx.setLineDash([]);

  // 4. Clean zone labels for human & AI pipeline readability
  ctx.font = `bold ${Math.max(10, Math.round(S * 0.018))}px monospace`;
  ctx.textAlign = "center";
  ctx.textBaseline = "middle";
  const labels = [
    ["SCALP", 0.500, 0.175],
    ["FOREHEAD", 0.500, 0.305],
    ["L.BROW", 0.386, 0.365],
    ["R.BROW", 0.614, 0.365],
    ["L.EYE", 0.392, 0.445],
    ["R.EYE", 0.608, 0.445],
    ["NOSE", 0.500, 0.525],
    ["LIPS", 0.500, 0.680],
    ["CHIN / JAW", 0.500, 0.760],
    ["L.EAR", 0.202, 0.485],
    ["R.EAR", 0.798, 0.485],
    ["LEFT PROFILE", 0.215, 0.650],
    ["RIGHT PROFILE", 0.785, 0.650],
    ["NECK", 0.500, 0.865],
    ["GOLDENEYE_UV_V1", 0.500, 0.048],
  ];
  for (const [txt, u, v] of labels) {
    ctx.fillStyle = "rgba(10, 12, 18, 0.78)";
    const w = ctx.measureText(txt).width + S * 0.016;
    const h = S * 0.026;
    ctx.fillRect(u * S - w / 2, v * S - h / 2, w, h);
    ctx.fillStyle = "#f8fafc";
    ctx.fillText(txt, u * S, v * S);
  }
  ctx.restore();
  return canvas;
}

// ---------------------------------------------------------------------------
// Procedural 1024x1024 GOLDENEYE_TORSO_UV_V1 Atlas Generators
// ---------------------------------------------------------------------------

const torsoPresetCanvasCache = new Map();

// 2D atlas layout (top-left origin, [0,1]x[0,1], zero overlapping regions):
//   v 0.00..0.30  — stood-up outer & inner collar band (u 0.06..0.94)
//   u 0.34..0.66  — front-center undershirt / turtleneck / shirt-tie core
//   u 0.00..0.34 / 0.66..1.00 — left/right coat lapel, shoulder & back panels
const TORSO_UV_REGIONS = Object.freeze({
  collar: Object.freeze({ u0: 0.06, u1: 0.94, v0: 0.00, v1: 0.30 }),
  undershirt: Object.freeze({ u0: 0.34, u1: 0.66, v0: 0.30, v1: 0.76 }),
  leftCoat: Object.freeze({ u0: 0.00, u1: 0.34, v0: 0.30, v1: 1.00 }),
  rightCoat: Object.freeze({ u0: 0.66, u1: 1.00, v0: 0.30, v1: 1.00 }),
});

export function paintGoldeneyeTorsoPreset(id = "denton", size = 1024, useCache = true) {
  const pid = GOLDENEYE_TORSO_PRESETS[id] ? id : "denton";
  const cacheKey = pid + "@" + size;
  if (useCache && torsoPresetCanvasCache.has(cacheKey)) {
    return torsoPresetCanvasCache.get(cacheKey);
  }

  const spec = GOLDENEYE_TORSO_PRESETS[pid];
  const canvas = make2DCanvas(size);
  const ctx = canvas.getContext("2d");
  const S = size;
  const px = (u) => u * S;
  const py = (v) => v * S;
  const R = TORSO_UV_REGIONS;

  // 1. Base coat fill + vertical body gradient (shoulders light -> hem dark)
  ctx.fillStyle = spec.coatBase;
  ctx.fillRect(0, 0, S, S);
  const baseGrad = ctx.createLinearGradient(0, py(0.28), 0, py(1.0));
  baseGrad.addColorStop(0.0, spec.coatLight);
  baseGrad.addColorStop(0.28, spec.coatBase);
  baseGrad.addColorStop(0.72, spec.coatBase);
  baseGrad.addColorStop(1.0, spec.coatDark);
  ctx.fillStyle = baseGrad;
  ctx.fillRect(0, 0, S, S);

  // 2. Subtle late-90s micro-grain noise (symmetric across back seam u=0.5)
  const rnd = seededRandom(pid.charCodeAt(0) * 991 + pid.length * 197);
  ctx.save();
  for (let i = 0; i < 1400; i++) {
    const u = rnd() * 0.5;
    const v = rnd();
    const rad = (0.0014 + rnd() * 0.003) * S;
    const light = rnd() > 0.5;
    ctx.fillStyle = light ? rgbaStr(spec.coatLight, 0.06) : rgbaStr(spec.coatDark, 0.07);
    for (const uu of [u, 1 - u]) {
      if (v < 0.30 && (uu < 0.06 || uu > 0.94)) continue;
      ctx.beginPath();
      ctx.arc(px(uu), py(v), rad, 0, Math.PI * 2);
      ctx.fill();
    }
  }
  ctx.restore();

  // 3. Diagonal leather/fabric folds radiating across shoulder panels
  ctx.save();
  ctx.lineCap = "round";
  const foldSpec = (u0, u1, dir) => {
    for (let k = 0; k < 9; k++) {
      const t = k / 8;
      const uu = lerp(u0, u1, t);
      const vTop = 0.34 + 0.05 * Math.sin(t * 2.1);
      const vBot = 0.98;
      const x0 = px(uu);
      const x1 = px(uu + dir * 0.16);
      const y0 = py(vTop);
      const y1 = py(vBot);
      const grad = ctx.createLinearGradient(x0, y0, x1, y1);
      grad.addColorStop(0, rgbaStr(spec.coatDark, 0));
      grad.addColorStop(0.5, rgbaStr(spec.coatDark, 0.34));
      grad.addColorStop(1, rgbaStr(spec.coatDark, 0));
      ctx.strokeStyle = grad;
      ctx.lineWidth = S * (0.006 + 0.010 * (1 - t));
      ctx.beginPath();
      ctx.moveTo(x0, y0);
      ctx.lineTo(x1, y1);
      ctx.stroke();
      // Occasional crisp specular facet (blue-slate leather sheen)
      if (k % 3 === 0) {
        ctx.strokeStyle = rgbaStr(spec.coatSpec, 0.22);
        ctx.lineWidth = S * 0.0025;
        ctx.beginPath();
        ctx.moveTo(x0 + dir * S * 0.006, y0);
        ctx.lineTo(x1 + dir * S * 0.010, y1);
        ctx.stroke();
      }
    }
  };
  foldSpec(0.02, 0.31, +1); // left shoulder folds
  foldSpec(0.69, 0.98, -1); // right shoulder folds
  ctx.restore();

  // 4. Stood-up collar band (u 0.06..0.94, v 0.00..0.30)
  {
    ctx.save();
    // Outer band base with a top-rim highlight at v=0.02
    const collarGrad = ctx.createLinearGradient(0, py(0.0), 0, py(0.30));
    collarGrad.addColorStop(0.0, spec.coatDark);
    collarGrad.addColorStop(0.06, spec.coatLight);
    collarGrad.addColorStop(0.28, spec.coatBase);
    collarGrad.addColorStop(1.0, spec.coatDark);
    ctx.fillStyle = collarGrad;
    ctx.fillRect(px(R.collar.u0), py(R.collar.v0), px(R.collar.u1 - R.collar.u0), py(R.collar.v1 - R.collar.v0));

    // Inner collar hint (slightly darker AO just inside the rim)
    ctx.fillStyle = rgbaStr(spec.coatDark, 0.35);
    ctx.fillRect(px(R.collar.u0 + 0.015), py(0.045), px(0.88 - 0.015), py(0.14));

    // Collar stitching lines (top rim + collar-to-shoulder seam)
    ctx.strokeStyle = rgbaStr(spec.seam, 0.75);
    ctx.lineWidth = Math.max(1, S * 0.0016);
    ctx.setLineDash([S * 0.010, S * 0.006]);
    ctx.beginPath();
    ctx.moveTo(px(R.collar.u0), py(0.035));
    ctx.lineTo(px(R.collar.u1), py(0.035));
    ctx.stroke();
    ctx.setLineDash([]);
    ctx.strokeStyle = rgbaStr(spec.seam, 0.9);
    ctx.lineWidth = Math.max(1.2, S * 0.002);
    ctx.beginPath();
    ctx.moveTo(px(R.collar.u0), py(0.28));
    ctx.lineTo(px(R.collar.u1), py(0.28));
    ctx.stroke();

    // Lapel notch marks at u 0.08 / 0.92 and metallic clasp accents (trenchcoat)
    if (spec.collarStyle === "trenchcoat" || spec.collarStyle === "coat") {
      for (const s of [-1, 1]) {
        const cu = 0.5 + s * 0.415;
        ctx.fillStyle = rgbaStr(spec.accent, 0.9);
        ctx.strokeStyle = rgbaStr(spec.accentHi, 0.9);
        ctx.lineWidth = S * 0.0025;
        ctx.beginPath();
        ctx.roundRect
          ? ctx.roundRect(px(cu - 0.018), py(0.135), S * 0.036, S * 0.05, S * 0.008)
          : ctx.rect(px(cu - 0.018), py(0.135), S * 0.036, S * 0.05);
        ctx.fill();
        ctx.stroke();
      }
    }
    ctx.restore();
  }

  // 5. Front-center undershirt / turtleneck / shirt-tie core (u 0.34..0.66)
  {
    ctx.save();
    const su0 = R.undershirt.u0, su1 = R.undershirt.u1;
    ctx.beginPath();
    ctx.rect(px(su0), py(R.undershirt.v0), px(su1 - su0), py(R.undershirt.v1 - R.undershirt.v0));
    ctx.clip();

    // Base undershirt gradient
    const underGrad = ctx.createLinearGradient(0, py(0.30), 0, py(0.76));
    underGrad.addColorStop(0.0, spec.undershirtDark);
    underGrad.addColorStop(0.24, spec.undershirt);
    underGrad.addColorStop(1.0, spec.undershirtDark);
    ctx.fillStyle = underGrad;
    ctx.fillRect(px(su0), py(0.30), px(su1 - su0), py(0.46));

    const isSuit = spec.collarStyle === "suit";
    const isArmor = spec.collarStyle === "armor";

    if (isSuit) {
      // White pleated dress shirt front V
      const shirtGrad = ctx.createLinearGradient(0, py(0.46), 0, py(0.76));
      shirtGrad.addColorStop(0.0, spec.undershirtHi);
      shirtGrad.addColorStop(1.0, spec.undershirtDark);
      ctx.fillStyle = shirtGrad;
      ctx.fillRect(px(su0), py(0.46), px(su1 - su0), py(0.30));
      // Pleat lines
      ctx.strokeStyle = rgbaStr("#b7b3a8", 0.5);
      ctx.lineWidth = S * 0.0016;
      for (let k = 1; k <= 4; k++) {
        const uu = 0.5 + (k - 2.5) * 0.052;
        ctx.beginPath();
        ctx.moveTo(px(uu), py(0.50));
        ctx.lineTo(px(uu), py(0.72));
        ctx.stroke();
      }
      // Dark silk tie / knot (V center)
      ctx.fillStyle = spec.accent;
      ctx.beginPath();
      ctx.moveTo(px(0.47), py(0.44));
      ctx.lineTo(px(0.53), py(0.44));
      ctx.lineTo(px(0.545), py(0.56));
      ctx.lineTo(px(0.455), py(0.56));
      ctx.closePath();
      ctx.fill();
      ctx.fillStyle = rgbaStr(spec.accentHi, 0.35);
      ctx.beginPath();
      ctx.moveTo(px(0.475), py(0.44));
      ctx.lineTo(px(0.49), py(0.44));
      ctx.lineTo(px(0.49), py(0.60));
      ctx.lineTo(px(0.475), py(0.60));
      ctx.closePath();
      ctx.fill();
    } else {
      // Ribbed turtleneck (vertical ribs) for the throat band v 0.30..0.46
      ctx.strokeStyle = rgbaStr(spec.undershirtDark, 0.7);
      ctx.lineWidth = Math.max(1, S * 0.003);
      for (let k = 0; k < 22; k++) {
        const uu = 0.34 + (k + 0.5) * ((0.66 - 0.34) / 22);
        ctx.beginPath();
        ctx.moveTo(px(uu), py(0.30));
        ctx.lineTo(px(uu), py(0.46));
        ctx.stroke();
      }
      ctx.strokeStyle = rgbaStr(spec.undershirtHi, 0.16);
      ctx.lineWidth = Math.max(1, S * 0.0014);
      for (let k = 0; k < 22; k++) {
        const uu = 0.34 + (k + 0.5) * ((0.66 - 0.34) / 22) + 0.0025;
        ctx.beginPath();
        ctx.moveTo(px(uu), py(0.30));
        ctx.lineTo(px(uu), py(0.46));
        ctx.stroke();
      }

      // Visible chest V-opening (v 0.46..0.76)
      const chestGrad = ctx.createLinearGradient(0, py(0.46), 0, py(0.76));
      chestGrad.addColorStop(0.0, spec.undershirt);
      chestGrad.addColorStop(1.0, spec.undershirtDark);
      ctx.fillStyle = chestGrad;
      ctx.fillRect(px(su0), py(0.46), px(su1 - su0), py(0.30));

      if (isArmor) {
        // Ballistic gorget plates / tactical webbing
        ctx.strokeStyle = rgbaStr(spec.accent, 0.55);
        ctx.lineWidth = S * 0.003;
        for (let k = 0; k < 3; k++) {
          const vv = 0.52 + k * 0.07;
          ctx.beginPath();
          ctx.moveTo(px(0.345), py(vv));
          ctx.lineTo(px(0.655), py(vv));
          ctx.stroke();
        }
      }
    }

    // Subtle collar-ring shadow right where the neck tucks in (top of v=0.30)
    const ringShadow = ctx.createLinearGradient(0, py(0.30), 0, py(0.34));
    ringShadow.addColorStop(0, rgbaStr("#000000", 0.55));
    ringShadow.addColorStop(1, rgbaStr("#000000", 0));
    ctx.fillStyle = ringShadow;
    ctx.fillRect(px(su0), py(0.30), px(su1 - su0), py(0.04));
    ctx.restore();
  }

  // 6. Lapel bevel highlights along the coat/undershirt boundary (u ~0.33 / 0.67)
  ctx.save();
  for (const s of [-1, 1]) {
    const lu = 0.5 + s * 0.168;
    const lapelGrad = ctx.createLinearGradient(px(lu - s * 0.02), 0, px(lu + s * 0.02), 0);
    lapelGrad.addColorStop(0, rgbaStr(spec.lapelHi, 0.55));
    lapelGrad.addColorStop(1, rgbaStr(spec.lapelHi, 0));
    ctx.fillStyle = lapelGrad;
    ctx.fillRect(px(lu - s * 0.02), py(0.32), px(0.04), py(0.53));
    // Stitched lapel seam
    ctx.strokeStyle = rgbaStr(spec.seam, 0.85);
    ctx.lineWidth = Math.max(1.2, S * 0.002);
    ctx.setLineDash([S * 0.007, S * 0.005]);
    ctx.beginPath();
    ctx.moveTo(px(lu), py(0.34));
    ctx.lineTo(px(lu + s * 0.015), py(0.84));
    ctx.stroke();
    ctx.setLineDash([]);
  }
  ctx.restore();

  // 7. Elder ceremonial gold trim piping
  if (pid === "elder") {
    ctx.save();
    ctx.strokeStyle = rgbaStr(spec.accent, 0.7);
    ctx.lineWidth = S * 0.004;
    ctx.beginPath();
    ctx.moveTo(px(0.30), py(0.30));
    ctx.lineTo(px(0.13), py(0.86));
    ctx.stroke();
    ctx.beginPath();
    ctx.moveTo(px(0.70), py(0.30));
    ctx.lineTo(px(0.87), py(0.86));
    ctx.stroke();
    ctx.restore();
  }

  // 8. Template mode: keep it a clean neutral diffuse layout with no text
  if (pid === "template") {
    ctx.fillStyle = spec.coatBase;
    ctx.fillRect(0, 0, S, S);
    ctx.fillStyle = spec.undershirt;
    ctx.fillRect(px(R.undershirt.u0), py(R.undershirt.v0), px(R.undershirt.u1 - R.undershirt.u0), py(R.undershirt.v1 - R.undershirt.v0));
    ctx.fillStyle = spec.coatLight;
    ctx.fillRect(px(R.collar.u0), py(R.collar.v0), px(R.collar.u1 - R.collar.u0), py(R.collar.v1 - R.collar.v0));
  }

  if (useCache) torsoPresetCanvasCache.set(cacheKey, canvas);
  return canvas;
}

export function paintGoldeneyeTorsoTemplate(size = 1024) {
  return paintGoldeneyeTorsoPreset("template", size, false);
}

export function paintGoldeneyeTorsoWireframe(size = 1024, opts = {}) {
  const mesh = getGoldeneyeMeshData();
  const canvas = make2DCanvas(size);
  const ctx = canvas.getContext("2d");
  ctx.clearRect(0, 0, size, size);

  if (opts.background) {
    ctx.fillStyle = opts.background;
    ctx.fillRect(0, 0, size, size);
  }

  ctx.save();
  ctx.strokeStyle = opts.strokeColor || "rgba(190, 128, 255, 0.9)";
  ctx.lineWidth = Math.max(1, size * 0.0016);
  ctx.lineJoin = "round";
  for (const tri of mesh.torsoUVTris || []) {
    const [[u0, v0], [u1, v1], [u2, v2]] = tri.uv;
    ctx.beginPath();
    ctx.moveTo(u0 * size, v0 * size);
    ctx.lineTo(u1 * size, v1 * size);
    ctx.lineTo(u2 * size, v2 * size);
    ctx.closePath();
    ctx.stroke();
  }

  // Region boundary guide (violet for collar, amber for undershirt)
  ctx.strokeStyle = "rgba(255, 190, 74, 0.7)";
  ctx.lineWidth = Math.max(1.5, size * 0.0025);
  ctx.setLineDash([size * 0.012, size * 0.008]);
  const R = TORSO_UV_REGIONS;
  ctx.strokeRect(R.collar.u0 * size, R.collar.v0 * size, (R.collar.u1 - R.collar.u0) * size, (R.collar.v1 - R.collar.v0) * size);
  ctx.strokeRect(R.undershirt.u0 * size, R.undershirt.v0 * size, (R.undershirt.u1 - R.undershirt.u0) * size, (R.undershirt.v1 - R.undershirt.v0) * size);
  ctx.setLineDash([]);
  ctx.restore();
  return canvas;
}

// ---------------------------------------------------------------------------
// Shaders (WebGL2 `#version 300 es` + WebGL1 ESSL 1.00)
// ---------------------------------------------------------------------------

function toGLSL300VS(src) {
  return (
    "#version 300 es\n" +
    src
      .trimStart()
      .replace(/\battribute\b/g, "in")
      .replace(/\bvarying\b/g, "out")
  );
}

function toGLSL300FS(src) {
  return (
    "#version 300 es\n" +
    src
      .trimStart()
      .replace("precision highp float;", "precision highp float;\nout vec4 fragColor;")
      .replace(/\bvarying\b/g, "in")
      .replace(/\btexture2D\b/g, "texture")
      .replace(/\bgl_FragColor\b/g, "fragColor")
  );
}

const goldeneyeVS = `
precision highp float;

attribute vec3 aPos;
attribute vec3 aMorphSquare;
attribute vec3 aMorphLong;
attribute vec3 aMorphRound;
attribute vec3 aNormalSmooth;
attribute vec3 aNormalFlat;
attribute vec4 aUvBary;
attribute vec4 aAnim;

uniform mat4 uViewModel;
uniform mat4 uProj;
uniform mat3 uNormalMat;

// Torso (partId > 6.5) — independent transform + collar-pop/shoulder-bulk morph
uniform mat4 uTorsoViewModel;
uniform mat3 uTorsoNormalMat;
uniform vec2 uTorsoMorph; // x = collarPop, y = shoulderBulk

// x = square, y = oval, z = long, w = round
uniform vec4 uShapeWeights;

// Facial animation uniforms
uniform vec4 uExprA; // x=jawOpen, y=mouthWide, z=mouthRound, w=smile
uniform vec4 uExprB; // x=blinkLeft, y=blinkRight, z=browRaise, w=browFurrow
uniform vec2 uGaze;  // x=gazeX (-1..1), y=gazeY (-1..1)

// Morphed right-eye center (x>0); left-eye center mirrors x -> -x
uniform vec3 uEyeCenterR;

// Lighting & retro vertex options
uniform vec3 uLightDir;
uniform float uAmbient;
uniform float uDiffuse;
uniform float uFlat;
uniform float uSnapRes;

varying vec2 vUV;
varying vec2 vAffineUV;
varying float vAffineW;
varying vec3 vBary;
varying vec3 vNormalSmooth;
varying vec3 vNormalFlat;
varying vec3 vViewPos;
varying vec3 vGouraud;
varying float vPartId;
varying float vLidEdge;

void main() {
  float jawW = aAnim.x;
  float mouthW = aAnim.y;
  float browW = aAnim.z;
  float partId = aAnim.w;

  // 1. Blend 4 anatomical head presets in vertex shader (identical topology & UVs).
  //    Torso vertices (partId > 6.5) store collar-pop in aMorphSquare and
  //    shoulder-bulk in aMorphLong instead — no shape/expression morphing there.
  vec3 q = aPos;
  if (partId > 6.5) {
    q += uTorsoMorph.x * aMorphSquare + uTorsoMorph.y * aMorphLong;
  } else {
    q += uShapeWeights.x * aMorphSquare
       + uShapeWeights.z * aMorphLong
       + uShapeWeights.w * aMorphRound;
  }

  vec3 nSmooth = aNormalSmooth;
  vec3 nFlat = aNormalFlat;

  float jawOpen = uExprA.x;
  float mouthWide = uExprA.y;
  float mouthRound = uExprA.z;
  float smile = uExprA.w;
  float blinkL = uExprB.x;
  float blinkR = uExprB.y;
  float browRaise = uExprB.z;
  float browFurrow = uExprB.w;

  vLidEdge = 0.0;

  if (partId < 0.5 || (partId > 4.5 && partId < 6.5)) {
    // Skin (0), Mouth Cavity (5), or Teeth (6)
    if (partId < 0.5 && browW > 0.001) {
      float medial = 1.0 - smoothstep(0.05, 0.42, abs(aPos.x));
      q.y += browRaise * 0.055 * browW;
      q.z += browRaise * 0.012 * browW;
      q.y -= browFurrow * 0.038 * browW * (0.35 + 0.65 * medial);
      q.x -= sign(aPos.x) * browFurrow * 0.028 * browW * medial;
      q.z += browFurrow * 0.018 * browW * medial;
    }

    if (mouthW > 0.001 && partId < 0.5) {
      float cornerFactor = smoothstep(0.04, 0.23, abs(aPos.x));
      q.x *= 1.0 + (0.24 * mouthWide - 0.30 * mouthRound) * mouthW;
      q.z += 0.055 * mouthRound * mouthW * (1.0 - 0.55 * cornerFactor);
      q.z -= 0.016 * mouthWide * mouthW * cornerFactor;
      q.y += smile * 0.058 * mouthW * cornerFactor;
      q.x += sign(aPos.x) * smile * 0.022 * mouthW * cornerFactor;
      q.z -= smile * 0.014 * mouthW * cornerFactor;
    }

    if (jawW > 0.001 && jawOpen > 0.0005) {
      // Hinge rotation around temporomandibular joint (TMJ)
      float ang = jawOpen * 0.30 * jawW;
      float ca = cos(ang);
      float sa = sin(ang);
      vec2 tmj = vec2(-0.10, -0.04);
      vec2 d = q.yz - tmj;
      // Rotate downward: y decreases, z swings slightly back
      q.yz = tmj + vec2(d.x * ca - d.y * sa, d.x * sa + d.y * ca);
      nSmooth.yz = vec2(nSmooth.y * ca - nSmooth.z * sa, nSmooth.y * sa + nSmooth.z * ca);
      nFlat.yz = vec2(nFlat.y * ca - nFlat.z * sa, nFlat.y * sa + nFlat.z * ca);
    }
  } else if (partId > 0.5 && partId < 2.5) {
    // 3D Eyeballs: Left (1.0) or Right (2.0) — rotate cleanly around morphed socket center
    float side = partId < 1.5 ? -1.0 : 1.0;
    vec3 cEye = vec3(side * uEyeCenterR.x, uEyeCenterR.y, uEyeCenterR.z);
    vec3 rel = q - cEye;
    float yawE = uGaze.x * 0.38;
    float pitchE = -uGaze.y * 0.28;
    float cy = cos(yawE), sy = sin(yawE);
    float cp = cos(pitchE), sp = sin(pitchE);
    // Pitch then yaw around eyeball center
    vec3 r1 = vec3(rel.x, rel.y * cp - rel.z * sp, rel.y * sp + rel.z * cp);
    vec3 r2 = vec3(r1.x * cy + r1.z * sy, r1.y, -r1.x * sy + r1.z * cy);
    q = cEye + r2;
    vec3 ns1 = vec3(nSmooth.x, nSmooth.y * cp - nSmooth.z * sp, nSmooth.y * sp + nSmooth.z * cp);
    nSmooth = vec3(ns1.x * cy + ns1.z * sy, ns1.y, -ns1.x * sy + ns1.z * cy);
    vec3 nf1 = vec3(nFlat.x, nFlat.y * cp - nFlat.z * sp, nFlat.y * sp + nFlat.z * cp);
    nFlat = vec3(nf1.x * cy + nf1.z * sy, nf1.y, -nf1.x * sy + nf1.z * cy);
  } else if (partId > 2.5 && partId < 4.5) {
    // 3D Eyelids: Left (3.0) or Right (4.0)
    float bl = partId < 3.5 ? blinkL : blinkR;
    q.y += browRaise * 0.020 * browW;
    if (jawW > 0.5) {
      // Leading edge sweeps smoothly over curved cornea apex
      q.y -= bl * mouthW;
      q.z += sin(bl * 3.14159265) * 0.017 + bl * 0.005;
      vLidEdge = 1.0;
    }
  }

  mat4 viewModel = uViewModel;
  mat3 normalMat = uNormalMat;
  if (partId > 6.5) {
    viewModel = uTorsoViewModel;
    normalMat = uTorsoNormalMat;
  }

  vec4 mv = viewModel * vec4(q, 1.0);
  vViewPos = mv.xyz;
  vNormalSmooth = normalize(normalMat * nSmooth);
  vNormalFlat = normalize(normalMat * nFlat);

  // Per-vertex Gouraud lighting (used when uFlat < 0.5)
  vec3 L = normalize(uLightDir);
  vec3 F = normalize(vec3(0.45, -0.15, 0.55));
  float ndl = max(dot(vNormalSmooth, L), 0.0);
  float fill = max(dot(vNormalSmooth, F), 0.0) * 0.22;
  vGouraud = vec3(uAmbient + uDiffuse * ndl + fill);

  vec4 clip = uProj * mv;
  if (uSnapRes > 1.0) {
    vec2 ndc = clip.xy / max(abs(clip.w), 1e-5);
    ndc = floor(ndc * uSnapRes + 0.5) / uSnapRes;
    clip.xy = ndc * clip.w;
  }
  gl_Position = clip;

  vUV = aUvBary.xy;
  vAffineUV = aUvBary.xy * clip.w;
  vAffineW = clip.w;
  vBary = vec3(aUvBary.zw, 1.0 - aUvBary.z - aUvBary.w);
  vPartId = partId;
}
`;

function buildGoldeneyeFS(hasDerivatives) {
  return (
    (hasDerivatives === "ext" ? "#extension GL_OES_standard_derivatives : enable\n" : "") +
    `
precision highp float;

uniform sampler2D uTex;
uniform sampler2D uTorsoTex;
uniform vec3 uEyeColor;
uniform vec3 uLightDir;
uniform float uAmbient;
uniform float uDiffuse;
uniform float uFlat;
uniform float uAffine;
uniform float uQuantize;
uniform float uWireframe;

varying vec2 vUV;
varying vec2 vAffineUV;
varying float vAffineW;
varying vec3 vBary;
varying vec3 vNormalSmooth;
varying vec3 vNormalFlat;
varying vec3 vViewPos;
varying vec3 vGouraud;
varying float vPartId;
varying float vLidEdge;

float bayer4x4(vec2 p) {
  vec2 m = mod(floor(p), 4.0);
  float x = m.x;
  float y = m.y;
  // 4x4 ordered Bayer threshold in [-0.5, +0.5]
  float v = 0.0;
  if (y < 0.5) {
    v = (x < 0.5) ? 0.0 : (x < 1.5) ? 8.0 : (x < 2.5) ? 2.0 : 10.0;
  } else if (y < 1.5) {
    v = (x < 0.5) ? 12.0 : (x < 1.5) ? 4.0 : (x < 2.5) ? 14.0 : 6.0;
  } else if (y < 2.5) {
    v = (x < 0.5) ? 3.0 : (x < 1.5) ? 11.0 : (x < 2.5) ? 1.0 : 9.0;
  } else {
    v = (x < 0.5) ? 15.0 : (x < 1.5) ? 7.0 : (x < 2.5) ? 13.0 : 5.0;
  }
  return (v / 16.0) - 0.46875;
}

void main() {
  vec2 uv = mix(vUV, vAffineUV / max(vAffineW, 1e-5), uAffine);

  // Compute lighting: Flat faceted vs Gouraud vertex lighting
  vec3 lightFactor = vGouraud;
  if (uFlat > 0.5) {
    vec3 n = normalize(vNormalFlat);
    ${
      hasDerivatives
        ? `
    vec3 dpx = dFdx(vViewPos);
    vec3 dpy = dFdy(vViewPos);
    vec3 cr = cross(dpx, dpy);
    if (dot(cr, cr) > 1e-11) {
      vec3 nf = normalize(cr);
      if (dot(nf, vNormalFlat) < 0.0) nf = -nf;
      n = nf;
    }`
        : ""
    }
    vec3 L = normalize(uLightDir);
    vec3 F = normalize(vec3(0.45, -0.15, 0.55));
    float ndl = max(dot(n, L), 0.0);
    float fill = max(dot(n, F), 0.0) * 0.22;
    lightFactor = vec3(uAmbient + uDiffuse * ndl + fill);
  }

  vec3 albedo = vec3(0.75);

  if (vPartId < 0.5) {
    // Master head skin mesh
    albedo = texture2D(uTex, clamp(uv, 0.001, 0.999)).rgb;
  } else if (vPartId < 2.5) {
    // 3D Eyeball (procedural sclera + iris + pupil + specular glint)
    vec2 p = (vUV - vec2(0.5)) * 2.0;
    float r = length(p);
    vec3 sclera = vec3(0.93, 0.92, 0.90) * (1.0 - 0.16 * smoothstep(0.25, 0.85, r));
    // Upper orbital shadow across top of eyeball
    sclera *= 1.0 - 0.22 * smoothstep(0.05, 0.48, -p.y);
    float irisOuter = 0.42;
    float pupilOuter = 0.185;
    vec3 col = sclera;
    if (r < irisOuter) {
      float ir = r / irisOuter;
      vec3 irisCol = uEyeColor * (0.72 + 0.48 * (1.0 - ir));
      // Subtle radial limbal ring darkening at outer edge of iris
      irisCol *= mix(1.0, 0.42, smoothstep(0.78, 1.0, ir));
      col = mix(irisCol, sclera, smoothstep(irisOuter - 0.035, irisOuter, r));
    }
    if (r < pupilOuter + 0.025) {
      col = mix(vec3(0.04, 0.05, 0.07), col, smoothstep(pupilOuter - 0.015, pupilOuter + 0.025, r));
    }
    // Crisp N64 corneal catchlight
    float glint = 1.0 - smoothstep(0.045, 0.085, length(p - vec2(-0.13, -0.13)));
    albedo = col + vec3(0.85) * glint;
  } else if (vPartId < 4.5) {
    // 3D Eyelid — inherits character skin tone from orbital UV + lash rim shade
    albedo = texture2D(uTex, clamp(uv, 0.001, 0.999)).rgb;
    albedo *= mix(0.94, 0.58, smoothstep(0.65, 1.0, vLidEdge));
  } else if (vPartId < 5.5) {
    // Dark oral cavity interior (unlit/deep)
    albedo = vec3(0.11, 0.035, 0.045);
    lightFactor = vec3(0.55);
  } else if (vPartId < 6.5) {
    // 3D Upper & Lower Teeth rows with subtle tooth-gap shading
    float toothDiv = abs(fract(vUV.x * 6.0) - 0.5) * 2.0;
    float gap = 1.0 - 0.22 * (1.0 - smoothstep(0.0, 0.22, toothDiv));
    float gum = mix(0.82, 1.0, smoothstep(0.0, 0.35, vUV.y));
    albedo = vec3(0.91, 0.89, 0.84) * gap * gum;
  } else {
    // UV-mapped upper torso + popped collar (partId 7 outer, 8 inner/throat)
    vec3 torsoCol = texture2D(uTorsoTex, clamp(uv, 0.001, 0.999)).rgb;
    if (vPartId > 7.5) torsoCol *= 0.80; // inner collar lining & throat cavity AO
    albedo = torsoCol;
  }

  vec3 color = albedo * lightFactor;

  if (uQuantize > 0.5) {
    float levels = 20.0;
    float d = bayer4x4(gl_FragCoord.xy) / levels;
    color = clamp(floor((color + d) * levels + 0.5) / levels, 0.0, 1.0);
  }

  if (uWireframe > 0.5) {
    float edge = 0.0;
    ${
      hasDerivatives
        ? `
    vec3 fw = max(fwidth(vBary), vec3(1e-4));
    vec3 e3 = smoothstep(vec3(0.0), fw * 1.35, vBary);
    edge = 1.0 - min(e3.x, min(e3.y, e3.z));`
        : `
    float minB = min(vBary.x, min(vBary.y, vBary.z));
    edge = 1.0 - smoothstep(0.012, 0.032, minB);`
    }
    vec3 wireCol = vPartId < 0.5 ? vec3(0.24, 0.95, 0.85)
      : vPartId > 6.5 ? vec3(0.78, 0.42, 0.95)
      : vec3(1.0, 0.82, 0.30);
    color = mix(color, wireCol, edge * 0.82);
  }

  gl_FragColor = vec4(color, 1.0);
}
`
  );
}

const backdropVS = `
precision highp float;
attribute vec2 aQuadPos;
varying vec2 vScreenUV;
void main() {
  vScreenUV = aQuadPos * 0.5 + 0.5;
  gl_Position = vec4(aQuadPos, 0.999, 1.0);
}
`;

const backdropFS = `
precision highp float;
uniform float uTime;
uniform float uMode; // 0 = clean studio, 1 = retro N64 dossier radar grid
varying vec2 vScreenUV;
void main() {
  vec2 p = vScreenUV - vec2(0.5, 0.52);
  float r = length(p);
  if (uMode < 0.5) {
    vec3 bg = mix(vec3(0.11, 0.14, 0.19), vec3(0.05, 0.06, 0.09), smoothstep(0.05, 0.72, r));
    gl_FragColor = vec4(bg, 1.0);
    return;
  }
  // N64 MI6 dossier / watch-menu subtle amber-teal radial grid
  vec3 base = mix(vec3(0.06, 0.09, 0.13), vec3(0.015, 0.022, 0.038), smoothstep(0.0, 0.72, r));
  vec2 g = abs(fract(vScreenUV * 12.0 - vec2(0.0, uTime * 0.06)) - 0.5);
  float gridLine = 1.0 - smoothstep(0.46, 0.495, max(g.x, g.y));
  float ring = 1.0 - smoothstep(0.004, 0.012, abs(r - 0.34));
  float crossH = (1.0 - smoothstep(0.002, 0.007, abs(p.y))) * step(0.26, abs(p.x));
  vec3 accent = vec3(0.12, 0.34, 0.38) * (gridLine * 0.22 + (ring + crossH) * 0.35);
  gl_FragColor = vec4(base + accent, 1.0);
}
`;

function compileShader(gl, type, src) {
  const s = gl.createShader(type);
  gl.shaderSource(s, src);
  gl.compileShader(s);
  if (!gl.getShaderParameter(s, gl.COMPILE_STATUS)) {
    const log = gl.getShaderInfoLog(s);
    gl.deleteShader(s);
    throw new Error("Goldeneye shader compile error: " + log);
  }
  return s;
}

function linkProgram(gl, vsSrc, fsSrc, attribBindings) {
  const p = gl.createProgram();
  const vs = compileShader(gl, gl.VERTEX_SHADER, vsSrc);
  const fs = compileShader(gl, gl.FRAGMENT_SHADER, fsSrc);
  gl.attachShader(p, vs);
  gl.attachShader(p, fs);
  if (attribBindings) {
    for (const [loc, name] of attribBindings) {
      gl.bindAttribLocation(p, loc, name);
    }
  }
  gl.linkProgram(p);
  gl.deleteShader(vs);
  gl.deleteShader(fs);
  if (!gl.getProgramParameter(p, gl.LINK_STATUS)) {
    const log = gl.getProgramInfoLog(p);
    gl.deleteProgram(p);
    throw new Error("Goldeneye shader link error: " + log);
  }
  return p;
}

// ---------------------------------------------------------------------------
// Shared-GL & Standalone WebGL Renderer (`GoldeneyeSharedRenderer`)
// ---------------------------------------------------------------------------

const HEAD_ATTRIB_LAYOUT = [
  [0, "aPos", 3],
  [1, "aMorphSquare", 3],
  [2, "aMorphLong", 3],
  [3, "aMorphRound", 3],
  [4, "aNormalSmooth", 3],
  [5, "aNormalFlat", 3],
  [6, "aUvBary", 4],
  [7, "aAnim", 4],
];

export class GoldeneyeSharedRenderer {
  constructor(canvas, gl, isGL2, opts = {}) {
    this.canvas = canvas;
    this.gl = gl;
    this.isGL2 = !!isGL2;
    this.opts = opts;
    this.onTextureLoaded = opts.onTextureLoaded || null;

    this.program = null;
    this.backdropProg = null;
    this.buffers = {};
    this.quadBuf = null;
    this.uniforms = {};
    this.backdropU = {};

    // Texture cache keyed by (sourceKey + "@" + texResolution + "@" + nearest)
    this.texEntries = new Map();
    this.maxTexEntries = 48;
    this.downsampleCanvas = null;
    this.initGL();
  }

  initGL() {
    const gl = this.gl;
    const mesh = getGoldeneyeMeshData();
    this.mesh = mesh;

    let vsSrc, fsSrc, bgVS, bgFS;
    if (this.isGL2) {
      vsSrc = toGLSL300VS(goldeneyeVS);
      fsSrc = toGLSL300FS(buildGoldeneyeFS("gl2"));
      bgVS = toGLSL300VS(backdropVS);
      bgFS = toGLSL300FS(backdropFS);
    } else {
      const hasDeriv = !!gl.getExtension("OES_standard_derivatives");
      vsSrc = goldeneyeVS;
      fsSrc = buildGoldeneyeFS(hasDeriv ? "ext" : false);
      bgVS = backdropVS;
      bgFS = backdropFS;
    }

    this.program = linkProgram(
      gl,
      vsSrc,
      fsSrc,
      HEAD_ATTRIB_LAYOUT.map(([loc, name]) => [loc, name])
    );
    this.backdropProg = linkProgram(gl, bgVS, bgFS, [[0, "aQuadPos"]]);

    const uNames = [
      "uViewModel", "uTorsoViewModel", "uProj", "uNormalMat", "uTorsoNormalMat", "uTorsoMorph", "uShapeWeights",
      "uExprA", "uExprB", "uGaze", "uEyeCenterR",
      "uLightDir", "uAmbient", "uDiffuse", "uFlat", "uSnapRes",
      "uTex", "uTorsoTex", "uEyeColor", "uAffine", "uQuantize", "uWireframe",
    ];
    this.uniforms = {};
    for (const name of uNames) {
      this.uniforms[name] = gl.getUniformLocation(this.program, name);
    }
    this.backdropU = {
      uTime: gl.getUniformLocation(this.backdropProg, "uTime"),
      uMode: gl.getUniformLocation(this.backdropProg, "uMode"),
    };

    this.buffers = {};
    for (const [, name] of HEAD_ATTRIB_LAYOUT) {
      const buf = gl.createBuffer();
      gl.bindBuffer(gl.ARRAY_BUFFER, buf);
      gl.bufferData(gl.ARRAY_BUFFER, mesh.attributes[name], gl.STATIC_DRAW);
      this.buffers[name] = buf;
    }

    this.quadBuf = gl.createBuffer();
    gl.bindBuffer(gl.ARRAY_BUFFER, this.quadBuf);
    gl.bufferData(
      gl.ARRAY_BUFFER,
      new Float32Array([-1, -1, 1, -1, 1, 1, -1, -1, 1, 1, -1, 1]),
      gl.STATIC_DRAW
    );
    gl.bindBuffer(gl.ARRAY_BUFFER, null);

    // Clear GPU texture handles on context re-init
    this.texEntries.clear();
  }

  resolveSourceToTexture(source, presetFallback, texResolution, nearest) {
    const gl = this.gl;
    const filter = nearest ? gl.NEAREST : gl.LINEAR;
    const res = [64, 128, 256, 1024].includes(texResolution) ? texResolution : 1024;

    let key = "";
    let urlKey = "";
    let readySource = null;

    if (!source) {
      const pid = GOLDENEYE_PRESETS[presetFallback] ? presetFallback : "agent";
      key = `preset:${pid}`;
      readySource = paintGoldeneyePreset(pid, 1024, true);
    } else if (typeof source === "string") {
      if (GOLDENEYE_PRESETS[source]) {
        key = `preset:${source}`;
        readySource = paintGoldeneyePreset(source, 1024, true);
      } else {
        key = `url:${source}`;
        urlKey = key;
        const existing = this.texEntries.get(key);
        if (existing && existing.loadedImage) {
          readySource = existing.loadedImage;
        } else {
          if (!existing || (!existing.loading && !existing.failed)) {
            this.startAsyncImageLoad(key, source);
          }
          // Keep procedural fallback preset visible while URL loads!
          const pid = GOLDENEYE_PRESETS[presetFallback] ? presetFallback : "agent";
          key = `preset:${pid}`;
          readySource = paintGoldeneyePreset(pid, 1024, true);
        }
      }
    } else if (typeof source === "object") {
      // HTMLCanvasElement, HTMLImageElement, ImageBitmap, OffscreenCanvas
      if (!source.__goldeneyeUid) {
        Object.defineProperty(source, "__goldeneyeUid", {
          value: "obj_" + Math.random().toString(36).slice(2, 10) + "_" + Date.now(),
          enumerable: false,
          configurable: true,
        });
      }
      const isImg = typeof HTMLImageElement !== "undefined" && source instanceof HTMLImageElement;
      if (isImg && (!source.complete || source.naturalWidth === 0)) {
        const pid = GOLDENEYE_PRESETS[presetFallback] ? presetFallback : "agent";
        key = `preset:${pid}`;
        readySource = paintGoldeneyePreset(pid, 1024, true);
      } else {
        key = `dom:${source.__goldeneyeUid}:${source.__goldeneyeVer || 0}`;
        readySource = source;
      }
    }

    const gpuKey = `${key}@${res}`;
    let entry = this.texEntries.get(gpuKey);
    if (!entry || !entry.glTex) {
      let uploadImg = readySource;
      if (res < 1024) {
        if (!this.downsampleCanvas) this.downsampleCanvas = make2DCanvas(res);
        this.downsampleCanvas.width = res;
        this.downsampleCanvas.height = res;
        const dctx = this.downsampleCanvas.getContext("2d");
        dctx.imageSmoothingEnabled = true;
        dctx.imageSmoothingQuality = "medium";
        dctx.clearRect(0, 0, res, res);
        dctx.drawImage(readySource, 0, 0, res, res);
        uploadImg = this.downsampleCanvas;
      }
      const tex = gl.createTexture();
      gl.bindTexture(gl.TEXTURE_2D, tex);
      gl.pixelStorei(gl.UNPACK_FLIP_Y_WEBGL, false);
      gl.texParameteri(gl.TEXTURE_2D, gl.TEXTURE_WRAP_S, gl.CLAMP_TO_EDGE);
      gl.texParameteri(gl.TEXTURE_2D, gl.TEXTURE_WRAP_T, gl.CLAMP_TO_EDGE);
      gl.texParameteri(gl.TEXTURE_2D, gl.TEXTURE_MIN_FILTER, filter);
      gl.texParameteri(gl.TEXTURE_2D, gl.TEXTURE_MAG_FILTER, filter);
      gl.texImage2D(gl.TEXTURE_2D, 0, gl.RGBA, gl.RGBA, gl.UNSIGNED_BYTE, uploadImg);
      entry = { glTex: tex, filter };
      this.texEntries.set(gpuKey, entry);
    } else if (entry.filter !== filter) {
      gl.bindTexture(gl.TEXTURE_2D, entry.glTex);
      gl.texParameteri(gl.TEXTURE_2D, gl.TEXTURE_MIN_FILTER, filter);
      gl.texParameteri(gl.TEXTURE_2D, gl.TEXTURE_MAG_FILTER, filter);
      entry.filter = filter;
    }

    // A freshly regenerated/aligned texture arrives under a new `?t=…` URL.
    // It was looked up above under its own key (miss -> async load started
    // immediately, procedural preset shown for a frame). Bound the cache now so
    // long regenerate/align sessions cannot accumulate WebGL textures forever.
    this.pruneTextureCache(gpuKey, urlKey);

    return entry.glTex;
  }

  // Torso texture resolver — mirrors resolveSourceToTexture but keys everything
  // with `torso-preset:` / `torso-url:` / `torso-dom:` so head and torso entries
  // never collide inside the shared this.texEntries cache.
  resolveTorsoSourceToTexture(torsoSource, torsoPresetFallback, texResolution, nearest) {
    const gl = this.gl;
    const filter = nearest ? gl.NEAREST : gl.LINEAR;
    const res = [64, 128, 256, 1024].includes(texResolution) ? texResolution : 1024;

    let key = "";
    let urlKey = "";
    let readySource = null;

    if (!torsoSource) {
      const pid = GOLDENEYE_TORSO_PRESETS[torsoPresetFallback] ? torsoPresetFallback : "denton";
      key = `torso-preset:${pid}`;
      readySource = paintGoldeneyeTorsoPreset(pid, 1024, true);
    } else if (typeof torsoSource === "string") {
      if (GOLDENEYE_TORSO_PRESETS[torsoSource]) {
        key = `torso-preset:${torsoSource}`;
        readySource = paintGoldeneyeTorsoPreset(torsoSource, 1024, true);
      } else {
        key = `torso-url:${torsoSource}`;
        urlKey = key;
        const existing = this.texEntries.get(key);
        if (existing && existing.loadedImage) {
          readySource = existing.loadedImage;
        } else {
          if (!existing || (!existing.loading && !existing.failed)) {
            this.startAsyncImageLoad(key, torsoSource);
          }
          const pid = GOLDENEYE_TORSO_PRESETS[torsoPresetFallback] ? torsoPresetFallback : "denton";
          key = `torso-preset:${pid}`;
          readySource = paintGoldeneyeTorsoPreset(pid, 1024, true);
        }
      }
    } else if (typeof torsoSource === "object") {
      if (!torsoSource.__goldeneyeUid) {
        Object.defineProperty(torsoSource, "__goldeneyeUid", {
          value: "obj_" + Math.random().toString(36).slice(2, 10) + "_" + Date.now(),
          enumerable: false,
          configurable: true,
        });
      }
      const isImg = typeof HTMLImageElement !== "undefined" && torsoSource instanceof HTMLImageElement;
      if (isImg && (!torsoSource.complete || torsoSource.naturalWidth === 0)) {
        const pid = GOLDENEYE_TORSO_PRESETS[torsoPresetFallback] ? torsoPresetFallback : "denton";
        key = `torso-preset:${pid}`;
        readySource = paintGoldeneyeTorsoPreset(pid, 1024, true);
      } else {
        key = `torso-dom:${torsoSource.__goldeneyeUid}:${torsoSource.__goldeneyeVer || 0}`;
        readySource = torsoSource;
      }
    }

    const gpuKey = `${key}@${res}`;
    let entry = this.texEntries.get(gpuKey);
    if (!entry || !entry.glTex) {
      let uploadImg = readySource;
      if (res < 1024) {
        if (!this.downsampleCanvas) this.downsampleCanvas = make2DCanvas(res);
        this.downsampleCanvas.width = res;
        this.downsampleCanvas.height = res;
        const dctx = this.downsampleCanvas.getContext("2d");
        dctx.imageSmoothingEnabled = true;
        dctx.imageSmoothingQuality = "medium";
        dctx.clearRect(0, 0, res, res);
        dctx.drawImage(readySource, 0, 0, res, res);
        uploadImg = this.downsampleCanvas;
      }
      const tex = gl.createTexture();
      gl.bindTexture(gl.TEXTURE_2D, tex);
      gl.pixelStorei(gl.UNPACK_FLIP_Y_WEBGL, false);
      gl.texParameteri(gl.TEXTURE_2D, gl.TEXTURE_WRAP_S, gl.CLAMP_TO_EDGE);
      gl.texParameteri(gl.TEXTURE_2D, gl.TEXTURE_WRAP_T, gl.CLAMP_TO_EDGE);
      gl.texParameteri(gl.TEXTURE_2D, gl.TEXTURE_MIN_FILTER, filter);
      gl.texParameteri(gl.TEXTURE_2D, gl.TEXTURE_MAG_FILTER, filter);
      gl.texImage2D(gl.TEXTURE_2D, 0, gl.RGBA, gl.RGBA, gl.UNSIGNED_BYTE, uploadImg);
      entry = { glTex: tex, filter };
      this.texEntries.set(gpuKey, entry);
    } else if (entry.filter !== filter) {
      gl.bindTexture(gl.TEXTURE_2D, entry.glTex);
      gl.texParameteri(gl.TEXTURE_2D, gl.TEXTURE_MIN_FILTER, filter);
      gl.texParameteri(gl.TEXTURE_2D, gl.TEXTURE_MAG_FILTER, filter);
      entry.filter = filter;
    }

    this.pruneTextureCache(gpuKey, urlKey);

    return entry.glTex;
  }

  // Evict the oldest URL-backed cache records and release their GL textures once
  // the cache grows past maxTexEntries. Presets/DOM sources and the keys active
  // in this frame are never touched; in-flight image records are kept until they
  // settle so the loader is not duplicated.
  pruneTextureCache(activeGpuKey, activeUrlKey) {
    const max = Number(this.maxTexEntries) > 0 ? Number(this.maxTexEntries) : 48;
    if (this.texEntries.size <= max) return;
    const gl = this.gl;
    for (const [key, entry] of this.texEntries) {
      if (this.texEntries.size <= max) break;
      if (!key.startsWith("url:") && !key.startsWith("torso-url:")) continue;
      if (key === activeGpuKey || key === activeUrlKey) continue;
      if (entry && entry.loading) continue;
      this.texEntries.delete(key);
      if (entry && entry.glTex && gl) {
        // Deleting a currently-bound texture is legal (freed on unbind), but
        // clear the unit first so no later draw samples a zombie handle.
        gl.bindTexture(gl.TEXTURE_2D, null);
        gl.deleteTexture(entry.glTex);
        entry.glTex = null;
      }
    }
  }

  startAsyncImageLoad(cacheKey, url) {
    if (typeof Image === "undefined") return;
    const record = { loading: true, failed: false, loadedImage: null };
    this.texEntries.set(cacheKey, record);
    const img = new Image();
    if (/^https?:\/\//i.test(url)) {
      img.crossOrigin = "anonymous";
    }
    img.onload = () => {
      record.loading = false;
      record.loadedImage = img;
      if (typeof this.onTextureLoaded === "function") {
        this.onTextureLoaded(url);
      }
    };
    img.onerror = () => {
      record.loading = false;
      record.failed = true;
    };
    img.src = url;
  }

  invalidateSource(source) {
    if (source && typeof source === "object") {
      source.__goldeneyeVer = (source.__goldeneyeVer || 0) + 1;
    }
  }

  renderScene(params) {
    const gl = this.gl;
    const w = this.canvas.width || 264;
    const h = this.canvas.height || 264;
    const aspect = w / Math.max(1, h);

    const cfg = params.config || normalizeGoldeneyeConfig(null);
    const ro = cfg.renderOptions || {};
    const sw = normalizeShapeWeights(cfg.shapeWeights, cfg.shape);
    const expr = params.expression || {};
    const gazeX = clamp(Number(params.gazeX) || 0, -1, 1);
    const gazeY = clamp(Number(params.gazeY) || 0, -1, 1);
    const yaw = Number(params.yaw) || 0;
    const pitch = Number(params.pitch) || 0;
    const roll = Number(params.roll) || 0;

    const camDist = Number(params.camDist) > 0 ? Number(params.camDist) : 4.35;
    const camY = params.camY !== undefined ? Number(params.camY) : -0.05;
    const fovDeg = Number(params.fovDeg) > 5 ? Number(params.fovDeg) : 30;

    gl.viewport(0, 0, w, h);
    gl.disable(gl.BLEND);
    gl.depthMask(true);
    gl.clearColor(0.06, 0.08, 0.11, 1.0);
    gl.clear(gl.COLOR_BUFFER_BIT | gl.DEPTH_BUFFER_BIT);

    // 1. Optional atmospheric backdrop
    if (ro.backdrop !== "none") {
      gl.disable(gl.DEPTH_TEST);
      gl.disable(gl.CULL_FACE);
      gl.depthMask(false);
      gl.useProgram(this.backdropProg);
      gl.uniform1f(this.backdropU.uTime, Number(params.time) || 0);
      gl.uniform1f(this.backdropU.uMode, ro.backdrop === "dossier" ? 1.0 : 0.0);
      gl.bindBuffer(gl.ARRAY_BUFFER, this.quadBuf);
      gl.enableVertexAttribArray(0);
      gl.vertexAttribPointer(0, 2, gl.FLOAT, false, 0, 0);
      gl.drawArrays(gl.TRIANGLES, 0, 6);
      gl.disableVertexAttribArray(0);
      gl.depthMask(true);
    }

    // 2. 3D Low-Poly Head + Sub-Meshes
    gl.enable(gl.DEPTH_TEST);
    gl.depthFunc(gl.LEQUAL);
    gl.enable(gl.CULL_FACE);
    gl.cullFace(gl.BACK);

    const tex = this.resolveSourceToTexture(
      cfg.texture,
      cfg.preset,
      ro.texResolution || 1024,
      !!ro.nearest
    );

    const torsoTex = this.resolveTorsoSourceToTexture(
      cfg.torsoTexture,
      cfg.torsoPreset,
      ro.texResolution || 1024,
      !!ro.nearest
    );

    const proj = makePerspective((fovDeg * Math.PI) / 180, aspect, 0.1, 50.0);
    const pivot = params.pivot || HEAD_PIVOT;
    const R9 = mat3FromYawPitchRoll(yaw, pitch, roll);
    const viewModel = makeOrbitViewModel(R9, pivot, camDist, camY, Number(params.panX) || 0);

    // Independent torso transform: 360° orbit follow by default (Studio), or a
    // subtle damped sway when `torsoFollow` is supplied (#avatar-tv keeps the
    // world-space neck junction pinned under HEAD_PIVOT while the head turns).
    let R9Torso = R9;
    if (params.torsoFollow !== undefined) {
      const tFollow = clamp(Number(params.torsoFollow), 0, 1);
      R9Torso = mat3FromYawPitchRoll(yaw * tFollow, pitch * 0.18 * tFollow, roll * 0.12 * tFollow);
    }
    const torsoViewModel = makeOrbitViewModel(R9Torso, pivot, camDist, camY, Number(params.panX) || 0);
    const torsoMorph = goldeneyeTorsoMorphForStyle(cfg.torsoStyle || "trenchcoat");

    const ec = this.mesh.eyeCenterMorph;
    const eyeRx = ec.ovalR[0] + sw.square * ec.squareDeltaR[0] + sw.long * ec.longDeltaR[0] + sw.round * ec.roundDeltaR[0];
    const eyeRy = ec.ovalR[1] + sw.square * ec.squareDeltaR[1] + sw.long * ec.longDeltaR[1] + sw.round * ec.roundDeltaR[1];
    const eyeRz = ec.ovalR[2] + sw.square * ec.squareDeltaR[2] + sw.long * ec.longDeltaR[2] + sw.round * ec.roundDeltaR[2];

    const eyeRgb = hexToRgb01(cfg.eyeColor);
    const lightDir = params.lightDir || [-0.36, 0.48, 0.80];

    gl.useProgram(this.program);
    const u = this.uniforms;
    gl.uniformMatrix4fv(u.uProj, false, proj);
    gl.uniformMatrix4fv(u.uViewModel, false, viewModel);
    gl.uniformMatrix3fv(u.uNormalMat, false, R9);
    gl.uniformMatrix4fv(u.uTorsoViewModel, false, torsoViewModel);
    gl.uniformMatrix3fv(u.uTorsoNormalMat, false, R9Torso);
    gl.uniform2f(u.uTorsoMorph, torsoMorph.collarPop, torsoMorph.shoulderBulk);
    gl.uniform4f(u.uShapeWeights, sw.square, sw.oval, sw.long, sw.round);
    gl.uniform4f(
      u.uExprA,
      clamp(Number(expr.jawOpen) || 0, 0, 1),
      clamp(Number(expr.mouthWide) || 0, 0, 1),
      clamp(Number(expr.mouthRound) || 0, 0, 1),
      clamp(Number(expr.smile) || 0, 0, 1)
    );
    gl.uniform4f(
      u.uExprB,
      clamp(Number(expr.blinkLeft) || 0, 0, 1),
      clamp(Number(expr.blinkRight) || 0, 0, 1),
      clamp(Number(expr.browRaise) || 0, 0, 1),
      clamp(Number(expr.browFurrow) || 0, 0, 1)
    );
    gl.uniform2f(u.uGaze, gazeX, gazeY);
    gl.uniform3f(u.uEyeCenterR, eyeRx, eyeRy, eyeRz);
    gl.uniform3f(u.uLightDir, lightDir[0], lightDir[1], lightDir[2]);
    gl.uniform1f(u.uAmbient, ro.ambient !== undefined ? ro.ambient : 0.44);
    gl.uniform1f(u.uDiffuse, ro.diffuse !== undefined ? ro.diffuse : 0.72);
    gl.uniform1f(u.uFlat, ro.shading === "gouraud" ? 0.0 : 1.0);
    gl.uniform1f(u.uSnapRes, ro.vertexSnap ? (Number(ro.snapGrid) || 140.0) : 0.0);
    gl.uniform3f(u.uEyeColor, eyeRgb[0], eyeRgb[1], eyeRgb[2]);
    gl.uniform1f(u.uAffine, ro.affine ? 1.0 : 0.0);
    gl.uniform1f(u.uQuantize, ro.quantizeDither ? 1.0 : 0.0);
    gl.uniform1f(u.uWireframe, ro.wireframe ? 1.0 : 0.0);

    gl.activeTexture(gl.TEXTURE0);
    gl.bindTexture(gl.TEXTURE_2D, tex);
    gl.uniform1i(u.uTex, 0);

    gl.activeTexture(gl.TEXTURE1);
    gl.bindTexture(gl.TEXTURE_2D, torsoTex);
    gl.uniform1i(u.uTorsoTex, 1);

    for (const [loc, name, size] of HEAD_ATTRIB_LAYOUT) {
      gl.bindBuffer(gl.ARRAY_BUFFER, this.buffers[name]);
      gl.enableVertexAttribArray(loc);
      gl.vertexAttribPointer(loc, size, gl.FLOAT, false, 0, 0);
    }

    const vertCount = ro.showCollar ? this.mesh.totalVertexCount : this.mesh.headVertexCount;
    gl.drawArrays(gl.TRIANGLES, 0, vertCount);

    // Cleanly restore all shared GL state so CompositeAvatarRenderer ("ratchet" / "cyber")
    // never experiences leaked depth/cull/blend/attrib state!
    for (const [loc] of HEAD_ATTRIB_LAYOUT) {
      gl.disableVertexAttribArray(loc);
    }
    gl.bindBuffer(gl.ARRAY_BUFFER, null);
    // Unbind BOTH texture units and restore TEXTURE0 so CompositeAvatarRenderer
    // in avatar.js stays 100% clean.
    gl.activeTexture(gl.TEXTURE1);
    gl.bindTexture(gl.TEXTURE_2D, null);
    gl.activeTexture(gl.TEXTURE0);
    gl.bindTexture(gl.TEXTURE_2D, null);
    gl.disable(gl.DEPTH_TEST);
    gl.disable(gl.CULL_FACE);
    gl.disable(gl.BLEND);
    gl.depthMask(true);
  }

  // Adapter used directly by Ratchet's CompositeAvatarRenderer in web/avatar.js
  renderAvatarState(state) {
    const compact = !!state.compact;
    const baseCfg = normalizeGoldeneyeConfig(state.avatarConfig);
    baseCfg.renderOptions.showCollar = !compact;
    baseCfg.renderOptions.backdrop = compact ? "studio" : "dossier";

    // Subtract Ratchet's silent baseline (REST = [0, 0.3, 0]) so rest mouth is relaxed
    const open = clamp((Number(state.open) || 0) * 1.06, 0, 1);
    const rawWide = Number(state.wide) || 0;
    const wide = open > 0.015 ? clamp((rawWide - 0.25) * 1.15, 0, 1) : 0;
    const round = open > 0.015 ? clamp(Number(state.round) || 0, 0, 1) : 0;
    const smile = 0.06 + 0.22 * wide * smoothstep(0.02, 0.25, open);
    const blinkVal = state.blinkSmooth !== undefined ? state.blinkSmooth : (state.blink || 0);
    const browVal = state.browSmooth !== undefined ? clamp(state.browSmooth * 0.75, 0, 1) : (state.brow || 0) * 0.6;

    this.renderScene({
      time: state.t || 0,
      config: baseCfg,
      expression: {
        jawOpen: open,
        mouthWide: wide,
        mouthRound: round,
        smile,
        blinkLeft: blinkVal,
        blinkRight: blinkVal,
        browRaise: browVal,
        browFurrow: 0,
      },
      gazeX: state.gazeSmoothX !== undefined ? state.gazeSmoothX : (state.gazeX || 0),
      gazeY: state.gazeSmoothY !== undefined ? state.gazeSmoothY : (state.gazeY || 0),
      yaw: state.yaw !== undefined ? state.yaw : 0.08,
      pitch: state.pitch !== undefined ? state.pitch : 0,
      roll: state.roll !== undefined ? state.roll : 0,
      camDist: compact ? 3.85 : 5.15,
      camY: compact ? -0.02 : -0.34,
      fovDeg: compact ? 29 : 31,
      torsoFollow: 0.25,
      pivot: HEAD_PIVOT,
    });
  }

  dispose() {
    const gl = this.gl;
    if (!gl) return;
    for (const entry of this.texEntries.values()) {
      if (entry && entry.glTex) gl.deleteTexture(entry.glTex);
    }
    this.texEntries.clear();
    for (const buf of Object.values(this.buffers)) {
      if (buf) gl.deleteBuffer(buf);
    }
    if (this.quadBuf) gl.deleteBuffer(this.quadBuf);
    if (this.program) gl.deleteProgram(this.program);
    if (this.backdropProg) gl.deleteProgram(this.backdropProg);
  }
}

// ---------------------------------------------------------------------------
// Section 6 Character Interface (`createGoldeneyeHead`)
// ---------------------------------------------------------------------------

function acquireStandaloneGL(canvas, preserveDrawingBuffer = true) {
  const attrs = {
    antialias: false,
    alpha: false,
    depth: true,
    stencil: false,
    preserveDrawingBuffer: !!preserveDrawingBuffer,
  };
  let gl = null;
  let isGL2 = false;
  try {
    gl = canvas.getContext("webgl2", attrs);
    if (gl) isGL2 = true;
  } catch {
    gl = null;
  }
  if (!gl) {
    gl = canvas.getContext("webgl", attrs) || canvas.getContext("experimental-webgl", attrs);
  }
  if (!gl) {
    throw new Error("WebGL unavailable on target canvas");
  }
  return { gl, isGL2 };
}

export function createGoldeneyeHead(target, initialConfig = {}) {
  let canvas = null;
  let ownsCanvas = false;
  if (typeof HTMLCanvasElement !== "undefined" && target instanceof HTMLCanvasElement) {
    canvas = target;
  } else if (target && typeof target.getContext === "function") {
    canvas = target;
  } else if (target && typeof target.appendChild === "function") {
    canvas = make2DCanvas(512);
    canvas.style.width = "100%";
    canvas.style.height = "100%";
    canvas.style.display = "block";
    target.appendChild(canvas);
    ownsCanvas = true;
  } else {
    canvas = make2DCanvas(512);
    ownsCanvas = true;
  }

  const config = normalizeGoldeneyeConfig(initialConfig);
  const expression = {
    jawOpen: 0,
    mouthWide: 0,
    mouthRound: 0,
    smile: 0,
    blinkLeft: 0,
    blinkRight: 0,
    browRaise: 0,
    browFurrow: 0,
  };
  const pose = {
    gazeX: 0,
    gazeY: 0,
    yaw: 0,
    pitch: 0,
    roll: 0,
    camDist: 4.30,
    camY: -0.04,
    fovDeg: 30,
  };

  let dirty = true;
  const { gl, isGL2 } = acquireStandaloneGL(canvas, true);
  const core = new GoldeneyeSharedRenderer(canvas, gl, isGL2, {
    onTextureLoaded: () => {
      dirty = true;
      renderNow();
    },
  });

  function renderNow(timeSec = 0) {
    dirty = false;
    core.renderScene({
      time: timeSec,
      config,
      expression,
      gazeX: pose.gazeX,
      gazeY: pose.gazeY,
      yaw: pose.yaw,
      pitch: pose.pitch,
      roll: pose.roll,
      camDist: pose.camDist,
      camY: pose.camY,
      fovDeg: pose.fovDeg,
      pivot: [0, -0.08, -0.05], // orbit about head center for 360° studio inspection
    });
  }

  const api = {
    canvas,
    renderer: core,
    getMeshData: getGoldeneyeMeshData,

    setTexture(imageOrUrlOrCanvas) {
      if (imageOrUrlOrCanvas && typeof imageOrUrlOrCanvas === "object") {
        core.invalidateSource(imageOrUrlOrCanvas);
      }
      config.texture = imageOrUrlOrCanvas || null;
      dirty = true;
      renderNow();
      return api;
    },

    setPreset(presetId) {
      const id = GOLDENEYE_PRESETS[presetId] ? presetId : "agent";
      const p = GOLDENEYE_PRESETS[id];
      config.preset = id;
      config.texture = null;
      config.shape = p.shape;
      config.shapeWeights = normalizeShapeWeights(p.shapeWeights, p.shape);
      config.eyeColor = p.eyeColor;
      dirty = true;
      renderNow();
      return api;
    },

    setTorsoPreset(presetId) {
      const id = GOLDENEYE_TORSO_PRESETS[presetId] ? presetId : "denton";
      const p = GOLDENEYE_TORSO_PRESETS[id];
      config.torsoPreset = id;
      config.torsoStyle = p.collarStyle;
      config.torsoTexture = null;
      dirty = true;
      renderNow();
      return api;
    },

    setTorsoStyle(style) {
      if (GOLDENEYE_TORSO_STYLES.includes(style)) {
        config.torsoStyle = style;
        dirty = true;
        renderNow();
      }
      return api;
    },

    setTorsoTexture(imageOrUrlOrCanvas) {
      if (imageOrUrlOrCanvas && typeof imageOrUrlOrCanvas === "object") {
        core.invalidateSource(imageOrUrlOrCanvas);
      }
      config.torsoTexture = imageOrUrlOrCanvas || null;
      dirty = true;
      renderNow();
      return api;
    },

    getTorsoState() {
      return {
        torsoPreset: config.torsoPreset,
        torsoStyle: config.torsoStyle,
        hasTorsoTexture: !!config.torsoTexture,
      };
    },

    setShape(shapeName) {
      const sh = normalizeGoldeneyeShape(shapeName);
      config.shape = sh;
      config.shapeWeights = normalizeShapeWeights(null, sh);
      dirty = true;
      renderNow();
      return api;
    },

    setShapeWeights(weights) {
      config.shapeWeights = normalizeShapeWeights(weights, config.shape);
      dirty = true;
      renderNow();
      return api;
    },

    setEyeColor(hex) {
      if (typeof hex === "string" && hex.trim()) {
        config.eyeColor = hex.trim();
        dirty = true;
        renderNow();
      }
      return api;
    },

    setExpression(nextExpr = {}) {
      for (const k of Object.keys(expression)) {
        if (nextExpr[k] !== undefined) {
          expression[k] = clamp(Number(nextExpr[k]) || 0, 0, 1);
        }
      }
      dirty = true;
      renderNow();
      return api;
    },

    setGaze(x, y) {
      pose.gazeX = clamp(Number(x) || 0, -1, 1);
      pose.gazeY = clamp(Number(y) || 0, -1, 1);
      dirty = true;
      renderNow();
      return api;
    },

    setRotation(yaw = 0, pitch = 0, roll = 0) {
      pose.yaw = Number(yaw) || 0;
      pose.pitch = Number(pitch) || 0;
      pose.roll = Number(roll) || 0;
      dirty = true;
      renderNow();
      return api;
    },

    setCamera({ dist, y, fovDeg } = {}) {
      if (dist !== undefined) pose.camDist = clamp(Number(dist) || 4.3, 2.2, 10.0);
      if (y !== undefined) pose.camY = clamp(Number(y) || 0, -1.2, 1.2);
      if (fovDeg !== undefined) pose.fovDeg = clamp(Number(fovDeg) || 30, 15, 65);
      dirty = true;
      renderNow();
      return api;
    },

    setRenderOptions(opts = {}) {
      const ro = config.renderOptions;
      if (opts.shading !== undefined) ro.shading = opts.shading === "gouraud" ? "gouraud" : "flat";
      if (opts.nearest !== undefined) ro.nearest = !!opts.nearest;
      if (opts.texResolution !== undefined) {
        const tr = Number(opts.texResolution);
        if ([64, 128, 256, 1024].includes(tr)) ro.texResolution = tr;
      }
      if (opts.vertexSnap !== undefined) ro.vertexSnap = !!opts.vertexSnap;
      if (opts.snapGrid !== undefined) ro.snapGrid = clamp(Number(opts.snapGrid) || 140, 24, 512);
      if (opts.affine !== undefined) ro.affine = !!opts.affine;
      if (opts.quantizeDither !== undefined) ro.quantizeDither = !!opts.quantizeDither;
      if (opts.wireframe !== undefined) ro.wireframe = !!opts.wireframe;
      if (opts.ambient !== undefined) ro.ambient = clamp(Number(opts.ambient), 0, 1.5);
      if (opts.diffuse !== undefined) ro.diffuse = clamp(Number(opts.diffuse), 0, 2.0);
      if (opts.showCollar !== undefined) ro.showCollar = !!opts.showCollar;
      if (opts.backdrop !== undefined) ro.backdrop = opts.backdrop;
      dirty = true;
      renderNow();
      return api;
    },

    getState() {
      return {
        uvVersion: UV_ATLAS_VERSION,
        config: JSON.parse(JSON.stringify({
          preset: config.preset,
          shape: config.shape,
          shapeWeights: config.shapeWeights,
          eyeColor: config.eyeColor,
          torsoPreset: config.torsoPreset,
          torsoStyle: config.torsoStyle,
          renderOptions: config.renderOptions,
        })),
        expression: { ...expression },
        pose: { ...pose },
        dirty,
      };
    },

    render(timeSec = 0) {
      renderNow(timeSec);
      return api;
    },

    exportReferenceAssets(opts = {}) {
      return exportGoldeneyeReferenceAssets({
        shape: opts.shape || config.shape,
        shapeWeights: opts.shapeWeights || (opts.shape ? null : config.shapeWeights),
        atlasSize: opts.atlasSize || 1024,
        renderSize: opts.renderSize || 1024,
        texture: opts.useActiveTexture ? (config.texture || config.preset) : "template",
        eyeColor: opts.useActiveTexture ? config.eyeColor : GOLDENEYE_PRESETS.template.eyeColor,
      });
    },

    destroy() {
      core.dispose();
      if (ownsCanvas && canvas.parentNode) {
        canvas.parentNode.removeChild(canvas);
      }
    },
  };

  renderNow(0);
  return api;
}

// ---------------------------------------------------------------------------
// Section 3 Canonical Reference Asset Exporter (`exportGoldeneyeReferenceAssets`)
// ---------------------------------------------------------------------------

async function canvasToAssetRecord(canvas) {
  let dataUrl = "";
  let blob = null;
  if (typeof canvas.toDataURL === "function") {
    dataUrl = canvas.toDataURL("image/png");
  }
  if (typeof canvas.toBlob === "function") {
    blob = await new Promise((resolve) => canvas.toBlob(resolve, "image/png"));
  } else if (typeof canvas.convertToBlob === "function") {
    blob = await canvas.convertToBlob({ type: "image/png" });
  }
  return { canvas, dataUrl, blob };
}

export async function exportGoldeneyeReferenceAssets(opts = {}) {
  const shape = normalizeGoldeneyeShape(opts.shape || "oval");
  const shapeWeights = opts.shapeWeights
    ? normalizeShapeWeights(opts.shapeWeights, shape)
    : normalizeShapeWeights(null, shape);
  const atlasSize = Number(opts.atlasSize) || 1024;
  const renderSize = Number(opts.renderSize) || 1024;

  // 1. 2D UV Atlases derived directly from the mesh geometry
  const templateCanvas =
    opts.texture && typeof opts.texture === "object"
      ? opts.texture
      : typeof opts.texture === "string" && GOLDENEYE_PRESETS[opts.texture]
        ? paintGoldeneyePreset(opts.texture, atlasSize, false)
        : paintGoldeneyeTemplate(atlasSize);
  const wireframeCanvas = paintGoldeneyeWireframe(atlasSize);
  const landmarksCanvas = paintGoldeneyeLandmarks(atlasSize);

  // 2. 4 Canonical WebGL Renders (front, profile, three-quarter, back)
  const glCanvas = make2DCanvas(renderSize);
  const { gl, isGL2 } = acquireStandaloneGL(glCanvas, true);
  const renderer = new GoldeneyeSharedRenderer(glCanvas, gl, isGL2);

  const refConfig = {
    preset: "template",
    shape,
    shapeWeights,
    eyeColor: opts.eyeColor || GOLDENEYE_PRESETS.template.eyeColor,
    texture: templateCanvas,
    renderOptions: {
      shading: opts.shading || "flat",
      nearest: false,
      texResolution: 1024,
      vertexSnap: false,
      affine: false,
      quantizeDither: false,
      wireframe: false,
      ambient: 0.46,
      diffuse: 0.68,
      showCollar: false,
      backdrop: "studio",
    },
  };

  const views = [
    ["front.png", 0, 0.0],
    ["profile.png", Math.PI * 0.5, 0.0],
    ["three-quarter.png", Math.PI * 0.22, 0.04],
    ["back.png", Math.PI, 0.0],
  ];

  const files = {};
  files["template.png"] = await canvasToAssetRecord(templateCanvas);
  files["wireframe.png"] = await canvasToAssetRecord(wireframeCanvas);
  files["landmarks.png"] = await canvasToAssetRecord(landmarksCanvas);

  for (const [fileName, yaw, pitch] of views) {
    renderer.renderScene({
      time: 0,
      config: refConfig,
      expression: {
        jawOpen: 0, mouthWide: 0, mouthRound: 0, smile: 0,
        blinkLeft: 0, blinkRight: 0, browRaise: 0, browFurrow: 0,
      },
      gazeX: 0,
      gazeY: 0,
      yaw,
      pitch,
      roll: 0,
      camDist: 4.35,
      camY: -0.06,
      fovDeg: 30,
      pivot: [0, -0.08, -0.05],
    });
    const shotCanvas = make2DCanvas(renderSize);
    const sctx = shotCanvas.getContext("2d");
    sctx.drawImage(glCanvas, 0, 0);
    files[fileName] = await canvasToAssetRecord(shotCanvas);
  }

  renderer.dispose();
  try {
    const lose = gl.getExtension("WEBGL_lose_context");
    if (lose) lose.loseContext();
  } catch {
    /* ignore */
  }

  return {
    uvVersion: UV_ATLAS_VERSION,
    shape,
    shapeWeights,
    landmarks: GOLDENEYE_UV_LANDMARKS,
    files,
  };
}
