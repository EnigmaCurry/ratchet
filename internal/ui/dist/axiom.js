// "axiom" avatar head: AXIOM, an intelligence with no face. It is four nested
// Platonic solids drawn as glowing wireframes, and everything it expresses is
// a change in how those solids turn, breathe, deform and reorganise.
//
//   layer      solid          radius   what it shows
//   core       tetrahedron    0.15     vitality: swells with the low end of the voice
//   voice      octahedron     0.32     speech
//   cognition  dodecahedron   0.62     thinking
//   envelope   icosahedron    1.00     mood
//
// What moves, all at once:
//
//   rotation   each layer turns about its own slowly wandering axis; the
//              orientation is a quaternion advanced a little every frame, so
//              a change of speed never makes it jump
//   breathing  a 3% swell that runs outward from the core
//   speech     the voice level displaces every vertex along its own direction
//              in a wave that travels round each solid, reaching each layer a
//              little later than the one inside it
//   emotion    a pose of the whole structure (EMOTIONS), reached on damped
//              springs so that it overshoots and settles
//   duals      on a real change of state a layer turns into its dual solid:
//              the new vertices rise through the old faces while the old edges
//              break up. Thinking swaps the cognition and envelope solids,
//              listening turns the voice octahedron into a cube, and the core
//              flips to its other tetrahedron at each idle mood
//   signals    pulses of light run along edges and branch at vertices: few
//              when idle, many when thinking, in bursts on each syllable
//   faces      now and then one face lights up as a set of nested outlines
//
// Inputs are the shared avatar state (open/wide/round, talk, busy, hover,
// browSmooth, gaze, yaw/pitch/roll). It also takes, when given: `emotion` as a
// name from EMOTIONS (with `intensity` 0..1) or as { valence, arousal,
// dominance }; `audio` { rms, bass, mid, treble }; `speaking`, `listening`,
// `thinking`, `sleeping`; `cognition` 0..1; `gaze` [x, y, z]; and `palette`
// { core, voice, cognition, envelope } as #RRGGBB.
//
// The app measures the voice's level and its low/high balance, not three
// bands, so without `audio` the bands are estimated from the mouth shapes.
//
// avatar_config {"axiomTheme": ...} picks the colours (PALETTES) and
// {"axiomProjection": "perspective"} swaps the flat projection for a camera
// with depth.
//
// Like the oscilloscope and echo this is a flat beam head: it only needs
// `R.beam([x0, y0], [x1, y1], [r, g, b], radius, gain)` in the 1400-unit beam
// space, so the WebGL phosphor renderer and the Canvas2D fallback share it.
// Thumbnails (state.compact) get the four solids turning, with no memory.

import { phosphorThemeId } from "./phosphor-themes.js";

const PHI = (1 + Math.sqrt(5)) / 2;
const TAU = Math.PI * 2;
const clamp = (x, a, b) => Math.min(b, Math.max(a, x));
const lerp = (a, b, f) => a + (b - a) * f;
const mix3 = (a, b, f) => [lerp(a[0], b[0], f), lerp(a[1], b[1], f), lerp(a[2], b[2], f)];
const smooth = (a, b, x) => {
  const f = clamp((x - a) / (b - a), 0, 1);
  return f * f * (3 - 2 * f);
};
const hash = (n) => {
  const s = Math.sin(n * 127.1 + 311.7) * 43758.5453;
  return s - Math.floor(s);
};

// ---------------------------------------------------------------------------
// Vectors and quaternions ([w, x, y, z])
// ---------------------------------------------------------------------------

const dot = (a, b) => a[0] * b[0] + a[1] * b[1] + a[2] * b[2];
const sub = (a, b) => [a[0] - b[0], a[1] - b[1], a[2] - b[2]];
const cross = (a, b) => [a[1] * b[2] - a[2] * b[1], a[2] * b[0] - a[0] * b[2], a[0] * b[1] - a[1] * b[0]];
const unit = (a) => {
  const l = Math.hypot(a[0], a[1], a[2]) || 1;
  return [a[0] / l, a[1] / l, a[2] / l];
};
const qAxis = (axis, angle) => {
  const s = Math.sin(angle / 2);
  return [Math.cos(angle / 2), axis[0] * s, axis[1] * s, axis[2] * s];
};
const qMul = (a, b) => [
  a[0] * b[0] - a[1] * b[1] - a[2] * b[2] - a[3] * b[3],
  a[0] * b[1] + a[1] * b[0] + a[2] * b[3] - a[3] * b[2],
  a[0] * b[2] - a[1] * b[3] + a[2] * b[0] + a[3] * b[1],
  a[0] * b[3] + a[1] * b[2] - a[2] * b[1] + a[3] * b[0],
];
const qUnit = (q) => {
  const l = Math.hypot(q[0], q[1], q[2], q[3]) || 1;
  return [q[0] / l, q[1] / l, q[2] / l, q[3] / l];
};
// Part of the way from a to b, the short way round.
const qToward = (a, b, f) => {
  const s = a[0] * b[0] + a[1] * b[1] + a[2] * b[2] + a[3] * b[3] < 0 ? -1 : 1;
  return qUnit([lerp(a[0], s * b[0], f), lerp(a[1], s * b[1], f), lerp(a[2], s * b[2], f), lerp(a[3], s * b[3], f)]);
};
// Rotate (x, y, z) by q.
const qRot = (q, x, y, z) => {
  const w = q[0], a = q[1], b = q[2], c = q[3];
  const tx = 2 * (b * z - c * y), ty = 2 * (c * x - a * z), tz = 2 * (a * y - b * x);
  return [x + w * tx + (b * tz - c * ty), y + w * ty + (c * tx - a * tz), z + w * tz + (a * ty - b * tx)];
};

// ---------------------------------------------------------------------------
// The Platonic solids. A solid is its vertices on the unit sphere, the edges
// between nearest vertices, the neighbours of each vertex, and its faces (the
// vertices on each supporting plane, in order round it).
// ---------------------------------------------------------------------------

function makeSolid(raw) {
  const verts = raw.map(unit);
  const n = verts.length;
  let nearest = Infinity;
  for (let i = 0; i < n; i++) for (let j = i + 1; j < n; j++) nearest = Math.min(nearest, Math.hypot(...sub(verts[i], verts[j])));
  const edges = [], adj = verts.map(() => []);
  for (let i = 0; i < n; i++) {
    for (let j = i + 1; j < n; j++) {
      if (Math.hypot(...sub(verts[i], verts[j])) < nearest * 1.001) {
        adj[i].push(j);
        adj[j].push(i);
        edges.push([i, j]);
      }
    }
  }
  // A face is a plane through a vertex and two of its neighbours that has the
  // whole solid on one side.
  const faces = [], normals = [];
  let inradius = 1;
  for (let a = 0; a < n; a++) {
    for (const b of adj[a]) {
      for (const c of adj[a]) {
        if (c <= b) continue;
        let nrm = unit(cross(sub(verts[b], verts[a]), sub(verts[c], verts[a])));
        if (dot(nrm, verts[a]) < 0) nrm = [-nrm[0], -nrm[1], -nrm[2]];
        const h = dot(nrm, verts[a]);
        if (verts.some((v) => dot(nrm, v) > h + 1e-6) || normals.some((m) => dot(m, nrm) > 0.9999)) continue;
        // Order the vertices on the plane by their angle round its normal.
        const on = [];
        for (let i = 0; i < n; i++) if (dot(nrm, verts[i]) > h - 1e-6) on.push(i);
        const ex = unit(sub(verts[on[0]], [nrm[0] * h, nrm[1] * h, nrm[2] * h])), ey = cross(nrm, ex);
        on.sort((p, q) => Math.atan2(dot(verts[p], ey), dot(verts[p], ex)) - Math.atan2(dot(verts[q], ey), dot(verts[q], ex)));
        faces.push(on);
        normals.push(nrm);
        inradius = h;
      }
    }
  }
  return { verts, edges, adj, faces, inradius };
}

// The dual: one vertex at the centre of every face.
function dualOf(solid) {
  return makeSolid(solid.faces.map((f) => f.reduce((c, i) => [c[0] + solid.verts[i][0], c[1] + solid.verts[i][1], c[2] + solid.verts[i][2]], [0, 0, 0])));
}

const signs = (x, y, z) => {
  const out = [];
  for (const sx of x ? [1, -1] : [1]) for (const sy of y ? [1, -1] : [1]) for (const sz of z ? [1, -1] : [1]) out.push([sx * x, sy * y, sz * z]);
  return out;
};
const TETRAHEDRON = makeSolid([[1, 1, 1], [1, -1, -1], [-1, 1, -1], [-1, -1, 1]]);
const CUBE = makeSolid(signs(1, 1, 1));
const OCTAHEDRON = makeSolid([...signs(1, 0, 0), ...signs(0, 1, 0), ...signs(0, 0, 1)]);
const ICOSAHEDRON = makeSolid([...signs(0, 1, PHI), ...signs(1, PHI, 0), ...signs(PHI, 0, 1)]);
const DODECAHEDRON = makeSolid([...signs(1, 1, 1), ...signs(0, 1 / PHI, PHI), ...signs(1 / PHI, PHI, 0), ...signs(PHI, 0, 1 / PHI)]);

export const AXIOM_SOLIDS = { tetrahedron: TETRAHEDRON, cube: CUBE, octahedron: OCTAHEDRON, dodecahedron: DODECAHEDRON, icosahedron: ICOSAHEDRON };
export const axiomDual = dualOf;

// ---------------------------------------------------------------------------
// The four layers, innermost first. `a` is the solid a layer normally is and
// `b` its dual; `axis` and `omega` (radians a second) are its own rotation;
// `delay` is how long the voice takes to reach it; `alpha` is how far the
// voice may push its vertices, as a share of its radius; `asleep` is the
// radius it shrinks to in sleep.
// ---------------------------------------------------------------------------

const CORE = 0, VOICE = 1, COGNITION = 2, ENVELOPE = 3;
const LAYERS = [
  { key: "core", r: 0.15, a: TETRAHEDRON, axis: unit([1, 1, 1]), omega: 0.85, delay: 0, alpha: 0.05, line: 2.3, dotR: 3.2, gain: 1.3, asleep: 0.13 },
  { key: "voice", r: 0.32, a: OCTAHEDRON, axis: unit([1, 0, 0.4]), omega: -0.45, delay: 0.03, alpha: 0.13, line: 2.0, dotR: 3.5, gain: 1.0, asleep: 0.26 },
  { key: "cognition", r: 0.62, a: DODECAHEDRON, axis: unit([0.3, 1, 0]), omega: 0.25, delay: 0.07, alpha: 0.1, line: 1.9, dotR: 3.4, gain: 1.05, asleep: 0.36 },
  { key: "envelope", r: 1.0, a: ICOSAHEDRON, axis: unit([0, 1, 0.2]), omega: -0.12, delay: 0.12, alpha: 0.1, line: 2.2, dotR: 4.2, gain: 0.9, asleep: 0.47 },
];
for (const L of LAYERS) L.b = dualOf(L.a);
const MAX_VERTS = 20;

const BREATH_HZ = 0.17, BREATH_AMP = 0.03, BREATH_LAG = 0.9; // radians of lag per layer
const WAVE_K = 2, WAVE_SPEED = 11; // the travelling wave of speech: lobes round a solid, radians a second
const ATTACK = 0.03, RELEASE = 0.16; // seconds, for the voice envelope
const VOICE_REF = 0.18; // state.audio.rms that counts as full voice
const SPRING_HZ = 8, SPRING_DAMP = 0.7;
const MORPH_LEN = [1.2, 1.2, 1.4, 2.0]; // seconds for each layer to turn into its dual
const SEGMENTS = 5; // pieces an edge breaks into as its solid dissolves
const MAX_PULSES = 48, MAX_HOPS = 7;
const STARTUP_STAGGER = 0.28; // seconds between layers unfolding at the start
const MOODS = ["curious", "confident", "amused", "skeptical", "excited", "frustrated"];
const MOOD_FIRST = 7, MOOD_EVERY = 12, MOOD_LEN = 4.5;
const NAP_EVERY = 110, NAP_LEN = 18;

// ---------------------------------------------------------------------------
// Emotions: each is the pose it moves the neutral structure toward. Keys left
// out stay neutral.
//
//   speed    all rotation                   cog      the cognition layer's rotation on top
//   order    layers lock into one aligned   align    layers turn about one shared axis
//            nest that turns as a whole
//   scale    overall size                   sx sy sz squash of the envelope (and, less, the rest)
//   tilt nod lean of the whole (roll and    lean     inner layers drift off centre toward the gaze
//            pitch, radians)
//   jitter   jerky, irregular rotation      wobble   playful swaying and pulsing
//   bright   luminosity                     signals  how busy the edges are, 0..1
//   contract shrink toward the core         warmth   colour temperature, -1 cool .. 1 warm
//   stiff    how rigid: stiffer springs and less deformation by the voice
// ---------------------------------------------------------------------------

const NEUTRAL = { speed: 1, cog: 1, order: 0, align: 0, scale: 1, sx: 1, sy: 1, sz: 1, tilt: 0, nod: 0, lean: 0, jitter: 0, wobble: 0, bright: 1, signals: 0.12, contract: 0, warmth: 0, stiff: 1 };
const KEYS = Object.keys(NEUTRAL);

export const EMOTIONS = {
  listening: { speed: 0.25, order: 1, bright: 1.1, signals: 0.08 },
  thinking: { cog: 5, speed: 1.2, signals: 1, bright: 1.1 },
  curious: { tilt: 0.34, nod: -0.14, lean: 1, speed: 0.8, scale: 1.04, signals: 0.3 },
  amused: { wobble: 1, speed: 1.7, warmth: 0.6, bright: 1.15, signals: 0.4 },
  excited: { scale: 1.14, bright: 1.45, speed: 3.2, signals: 0.8, warmth: 0.3 },
  skeptical: { sx: 1.12, sy: 0.8, sz: 1.12, speed: 0.5, tilt: -0.2, warmth: -0.5, bright: 0.9 },
  frustrated: { jitter: 1, speed: 1.8, scale: 0.95, warmth: 0.9, signals: 0.5 },
  surprised: { scale: 1.3, bright: 1.5, speed: 1.6 },
  confident: { align: 1, scale: 1.08, speed: 1.4, stiff: 1.7, bright: 1.2 },
  sleeping: { contract: 1, bright: 0.32, speed: 0.15, signals: 0 },
  speaking: { signals: 0.3 },
};

// The three continuous dimensions, laid over whatever else is going on.
// Valence: coherence and colour temperature. Arousal: speed, size, pulsation
// and luminosity. Dominance: size, rigidity and alignment.
function applyAffect(p, e) {
  const v = clamp(Number(e.valence) || 0, -1, 1), a = clamp(Number(e.arousal) || 0, 0, 1), d = clamp(e.dominance != null ? Number(e.dominance) || 0 : 0.5, 0, 1);
  p.order += 0.6 * Math.max(0, v);
  p.lean += 0.8 * Math.max(0, -v);
  p.jitter += 0.9 * Math.max(0, -v) * a;
  p.warmth += 0.7 * v;
  p.speed *= lerp(0.5, 2.6, a);
  p.bright *= lerp(0.8, 1.4, a);
  p.wobble += 0.5 * a * Math.max(0, v);
  p.signals += 0.6 * a;
  p.scale *= lerp(0.97, 1.07, a) * lerp(0.93, 1.08, d);
  p.stiff *= lerp(0.7, 1.7, d);
  p.align += clamp((d - 0.5) * 2, 0, 1);
}

// ---------------------------------------------------------------------------
// Colours
// ---------------------------------------------------------------------------

const hex = (s) => [parseInt(s.slice(1, 3), 16) / 255, parseInt(s.slice(3, 5), 16) / 255, parseInt(s.slice(5, 7), 16) / 255];
const PALETTES = {
  spectrum: [hex("#F3FCFF"), hex("#EDB760"), hex("#6788DC"), hex("#45C9FF")], // core, voice, cognition, envelope
  green: [[0.92, 1.0, 0.9], [0.75, 1.0, 0.35], [0.1, 0.72, 0.55], [0.2, 1.0, 0.45]],
  amber: [[1.0, 0.97, 0.85], [1.0, 0.85, 0.35], [0.85, 0.38, 0.1], [1.0, 0.6, 0.12]],
  purple: [[0.98, 0.92, 1.0], [1.0, 0.5, 0.85], [0.42, 0.4, 0.95], [0.7, 0.4, 1.0]],
  crimson: [[1.0, 0.93, 0.88], [1.0, 0.6, 0.25], [0.75, 0.15, 0.35], [1.0, 0.2, 0.25]],
  greyscale: [[1.0, 1.0, 1.0], [0.95, 0.95, 0.92], [0.5, 0.52, 0.54], [0.8, 0.82, 0.82]],
};
const WARM = [1.0, 0.5, 0.2], COOL = [0.3, 0.5, 1.0], WHITE = [1, 1, 1];

let customKey = "", customPal = null;
// state.palette: { core, voice, cognition, envelope } as #RRGGBB over `base`.
function customPalette(p, base) {
  const key = LAYERS.map((L) => p[L.key] || "").join();
  if (key !== customKey) {
    customKey = key;
    customPal = LAYERS.map((L, i) => (/^#[0-9a-f]{6}$/i.test(p[L.key] || "") ? hex(p[L.key]) : base[i]));
  }
  return customPal;
}

let cfgRaw = null, cfgObj = null;
function configOf(avatarConfig) {
  if (!avatarConfig) return null;
  if (typeof avatarConfig === "object") return avatarConfig;
  if (avatarConfig !== cfgRaw) {
    cfgRaw = avatarConfig;
    cfgObj = null;
    try {
      cfgObj = JSON.parse(avatarConfig);
    } catch {
      /* not JSON: no options */
    }
  }
  return cfgObj;
}

// ---------------------------------------------------------------------------
// Memory between frames (the full-size head only)
// ---------------------------------------------------------------------------

function createSim() {
  return {
    lastT: null,
    q: LAYERS.map((L) => qAxis(L.axis, 0)), // each layer's orientation
    nest: qAxis([1, 0, 0], 0.3), // the orientation they share when ordered
    x: {}, v: {}, // springs
    env: 0, bass: 0, mid: 0, treble: 0, slow: 0, lastOnset: -1, // the voice
    hist: [], // recent { t, env, bass, mid, treble }, for the delays
    morph: [0, 0, 0, 0], morphDir: [1, 1, 1, 1], form: [0, 0, 0, 0], // 0: the solid, 1: its dual
    coreFlip: 0, mood: -1,
    pulses: [], spawn: 0, glow: LAYERS.map(() => new Float32Array(MAX_VERTS)),
    faces: [], faceIn: 3,
    world: LAYERS.map(() => []), // last frame's vertices, for hops between layers
    seed: 0x2f6e2b1,
    idleSince: 0, asleep: 0, wake: 0, born: null,
    trail: [], // recent frames of edges, for the afterglow
  };
}
let SIM = createSim();
// Start again from cold (the solids unfold from the core).
export function resetAxiom() {
  SIM = createSim();
}

function random(sim) {
  sim.seed = (Math.imul(sim.seed, 1664525) + 1013904223) >>> 0;
  return sim.seed / 4294967296;
}

function spring(sim, key, target, dt, omega, zeta) {
  if (!(key in sim.x) || dt < 0) {
    sim.x[key] = target;
    sim.v[key] = 0;
    return target;
  }
  let x = sim.x[key], v = sim.v[key];
  const steps = Math.max(1, Math.ceil(dt * 90)), h = dt / steps;
  for (let i = 0; i < steps; i++) {
    v += (omega * omega * (target - x) - 2 * zeta * omega * v) * h;
    x += v * h;
  }
  sim.x[key] = x;
  sim.v[key] = v;
  return x;
}

// The voice as it was `delay` seconds ago.
function heard(sim, t, delay) {
  const h = sim.hist;
  for (let k = h.length - 1; k >= 0; k--) if (h[k].t <= t - delay) return h[k];
  return h[0];
}

// Start a pulse from vertex `a` of `layer` along a random edge (not back to `from`).
function launch(sim, layer, a, from, hops) {
  if (sim.pulses.length >= MAX_PULSES) return;
  const solid = sim.form[layer] ? LAYERS[layer].b : LAYERS[layer].a;
  const next = solid.adj[a].filter((b) => b !== from);
  if (!next.length) return;
  sim.pulses.push({ la: layer, a, lb: layer, b: next[Math.floor(random(sim) * next.length)], u: 0, speed: 1.8 + 1.4 * random(sim), hops });
}
const launchAnywhere = (sim, layer) => {
  const solid = sim.form[layer] ? LAYERS[layer].b : LAYERS[layer].a;
  launch(sim, layer, Math.floor(random(sim) * solid.verts.length), -1, 0);
};

// ---------------------------------------------------------------------------
// Drawing
// ---------------------------------------------------------------------------

const pose = {}, weights = {};
const QUIET = { t: 0, env: 0, bass: 0, mid: 0, treble: 0 };

export function emitAxiom(R, state) {
  const st = state || {};
  const compact = !!st.compact;
  let sim = compact ? null : SIM;
  const t = st.t != null ? st.t : st.time || 0;
  const open = clamp(st.open || 0, 0, 1), wide = clamp(st.wide || 0, 0, 1), round = clamp(st.round || 0, 0, 1);
  const talk = clamp(st.talk != null ? st.talk : st.speaking ? 1 : open * 4, 0, 1);
  const busy = clamp(Math.max(st.busy || 0, st.cognition || 0, st.thinking ? 1 : 0), 0, 1);
  const hover = clamp(Math.max(st.hover || 0, st.listening ? 1 : 0), 0, 1);
  const startle = clamp(st.browSmooth || 0, 0, 1);
  const gazeX = clamp(Array.isArray(st.gaze) ? st.gaze[0] : st.gazeSmoothX || 0, -1, 1);
  const gazeY = clamp(Array.isArray(st.gaze) ? st.gaze[1] : st.gazeSmoothY || 0, -1, 1);
  const cfg = configOf(st.avatarConfig);
  const perspective = !!cfg && String(cfg.axiomProjection || "").toLowerCase() === "perspective";
  let pal = PALETTES[phosphorThemeId(st.avatarConfig, "axiom")] || PALETTES.spectrum;
  if (st.palette && typeof st.palette === "object") pal = customPalette(st.palette, pal);

  let dt = 0;
  if (sim) {
    dt = sim.lastT == null ? -1 : t - sim.lastT;
    if (dt < 0 || dt > 0.5) {
      // A jump in the clock: start again from cold.
      if (sim.lastT != null) sim = SIM = createSim();
      dt = -1;
      sim.born = t;
    }
    sim.lastT = t;
  }

  // --- The voice: level and three bands, each with a fast attack and a slower release ---
  const au = st.audio;
  const level = au ? clamp((Number(au.rms) || 0) / VOICE_REF, 0, 1) : open;
  const bands = au
    ? [clamp(Number(au.bass) || 0, 0, 1), clamp(Number(au.mid) || 0, 0, 1), clamp(Number(au.treble) || 0, 0, 1)]
    : [open * (0.35 + 0.65 * round), open, open * wide];
  let onset = false;
  if (sim) {
    const follow = (key, want) => {
      sim[key] = dt < 0 ? want : sim[key] + (1 - Math.exp(-dt / (want > sim[key] ? ATTACK : RELEASE))) * (want - sim[key]);
    };
    follow("env", level);
    follow("bass", bands[0]);
    follow("mid", bands[1]);
    follow("treble", bands[2]);
    sim.slow = dt < 0 ? sim.env : sim.slow + (1 - Math.exp(-dt / 0.25)) * (sim.env - sim.slow);
    if (sim.env - sim.slow > 0.16 && t - sim.lastOnset > 0.14) {
      onset = true; // a syllable
      sim.lastOnset = t;
    }
    sim.hist.push({ t, env: sim.env, bass: sim.bass, mid: sim.mid, treble: sim.treble });
    while (sim.hist.length > 2 && sim.hist[1].t < t - 0.3) sim.hist.shift();
  } else {
    QUIET.env = level;
    QUIET.bass = bands[0];
    QUIET.mid = bands[1];
    QUIET.treble = bands[2];
  }

  // --- How much of each emotion ------------------------------------------------------------
  const w = weights;
  for (const name in EMOTIONS) w[name] = 0;
  const named = typeof st.emotion === "string" && EMOTIONS[st.emotion];
  let newMood = false;
  if (named) {
    w[st.emotion] = clamp(st.intensity != null ? st.intensity : 1, 0, 1);
  } else {
    const alone = (1 - talk) * (1 - busy) * (1 - hover);
    w.speaking = talk;
    w.thinking = busy * (1 - talk);
    w.listening = hover * (1 - busy) * (1 - talk);
    w.surprised = startle * (1 - 0.6 * talk);
    if (st.sleeping) w.sleeping = 1;
    if (sim) {
      if (dt < 0 || alone < 0.5) sim.idleSince = t;
      const nap = (t - sim.idleSince) % NAP_EVERY > NAP_EVERY - NAP_LEN;
      const was = sim.asleep;
      sim.asleep = dt < 0 ? 0 : clamp(sim.asleep + (nap ? dt / 3 : -dt / 0.3), 0, 1);
      if (was > 0.5 && !nap) sim.wake = 1; // it wakes with a start
      sim.wake = dt < 0 ? 0 : sim.wake * Math.exp(-dt / 0.3);
      w.sleeping = Math.max(w.sleeping, sim.asleep);
      w.surprised = Math.max(w.surprised, sim.wake);
      const turn = Math.floor((t - MOOD_FIRST) / MOOD_EVERY), u = t - MOOD_FIRST - turn * MOOD_EVERY;
      if (turn >= 0 && u < MOOD_LEN) {
        w[MOODS[turn % MOODS.length]] += alone * (1 - w.sleeping) * smooth(0, 0.3, u) * smooth(MOOD_LEN, MOOD_LEN - 0.4, u);
        if (turn !== sim.mood && alone > 0.5 && w.sleeping < 0.1) {
          sim.mood = turn;
          newMood = true;
        }
      }
    }
  }
  for (const key of KEYS) {
    let val = NEUTRAL[key];
    for (const name in EMOTIONS) {
      const target = EMOTIONS[name][key];
      if (target != null && w[name] > 0) val += w[name] * (target - NEUTRAL[key]);
    }
    pose[key] = val;
  }
  if (st.emotion && typeof st.emotion === "object") applyAffect(pose, st.emotion);
  pose.signals = clamp(pose.signals, 0, 1);

  const omega = SPRING_HZ * clamp(pose.stiff, 0.5, 2);
  const move = (key, want, zeta = SPRING_DAMP) => (sim ? spring(sim, key, want, dt, omega, zeta) : want);
  const scale = move("scale", pose.scale);
  const sx = move("sx", pose.sx), sy = move("sy", pose.sy), sz = move("sz", pose.sz);
  const lean = move("lean", pose.lean), contract = clamp(move("contract", pose.contract, 1), 0, 1);
  const bright = sim ? clamp(spring(sim, "bright", pose.bright, dt, 5, 1), 0, 2) : pose.bright;
  const sway = pose.wobble * Math.sin(t * 4.2);
  const tilt = move("tilt", pose.tilt + 0.16 * sway), nod = move("nod", pose.nod);

  // --- Orientation of every layer ---------------------------------------------------------------
  const shared = unit([0.15, 1, 0.1]);
  const quats = [];
  for (let i = 0; i < LAYERS.length; i++) {
    const L = LAYERS[i];
    if (!sim) {
      quats.push(qAxis(L.axis, L.omega * t));
      continue;
    }
    // Each axis wanders slowly, on periods that never line up.
    let axis = unit([
      L.axis[0] + 0.45 * Math.sin(t * 0.071 + i * 1.3),
      L.axis[1] + 0.45 * Math.sin(t * 0.053 + i * 2.1 + 1),
      L.axis[2] + 0.45 * Math.sin(t * 0.089 + i * 0.7 + 2),
    ]);
    const align = clamp(pose.align, 0, 1);
    if (align > 0) axis = unit([lerp(axis[0], shared[0], align), lerp(axis[1], shared[1], align), lerp(axis[2], shared[2], align)]);
    let speed = L.omega * pose.speed * (i === COGNITION ? pose.cog : 1) * (i === VOICE ? 1 + 1.5 * sim.env : 1);
    // Frustration: the speed lurches, and sometimes reverses.
    speed *= 1 + pose.jitter * 2.5 * (2 * hash(Math.floor(t * 3) + i * 17) - 1);
    if (dt > 0) {
      let q = qUnit(qMul(qAxis(axis, speed * dt), sim.q[i]));
      const order = clamp(pose.order, 0, 1);
      if (order > 0) q = qToward(q, sim.nest, 1 - Math.exp(-dt * 3 * order));
      sim.q[i] = q;
    }
    let q = sim.q[i];
    if (pose.jitter > 0.01) {
      const n = Math.floor(t * 20) + i * 31;
      q = qMul(qAxis(unit([hash(n) - 0.5, hash(n + 7) - 0.5, hash(n + 13) - 0.5]), 0.18 * pose.jitter * (hash(n + 3) - 0.5)), q);
    }
    quats.push(q);
  }
  if (sim && dt > 0) sim.nest = qUnit(qMul(qAxis(shared, 0.1 * dt), sim.nest));

  // The whole structure turns with the shared head pose and leans with its mood.
  const head = qMul(qMul(qAxis([0, 1, 0], 0.9 * (st.yaw || 0) + 0.1 * gazeX * hover), qAxis([1, 0, 0], 0.9 * (st.pitch || 0) + nod)), qAxis([0, 0, 1], (st.roll || 0) + tilt));
  const leanDir = unit([0.6 + gazeX, 0.5 + gazeY, 0.4]);

  // --- Duals --------------------------------------------------------------------------------------
  if (sim) {
    if (newMood) sim.coreFlip = 1 - sim.coreFlip;
    const amusedFlash = pose.wobble > 0.5 && t % 2.4 < 0.9;
    const want = [sim.coreFlip, w.listening > 0.5 || amusedFlash ? 1 : 0, w.thinking > 0.5 ? 1 : 0, w.thinking > 0.5 ? 1 : 0];
    for (let i = 0; i < LAYERS.length; i++) {
      if (dt < 0) continue;
      const m = sim.morph[i];
      if (m !== want[i]) {
        sim.morphDir[i] = want[i] > m ? 1 : -1;
        sim.morph[i] = clamp(m + (sim.morphDir[i] * dt) / MORPH_LEN[i], 0, 1);
      }
      const form = sim.morph[i] > 0.5 ? 1 : 0;
      if (form !== sim.form[i]) {
        // The edges the signals were on are gone.
        sim.form[i] = form;
        sim.pulses = sim.pulses.filter((p) => p.la !== i && p.lb !== i);
        sim.faces = sim.faces.filter((f) => f.layer !== i);
        sim.glow[i].fill(0);
      }
    }
  }

  // --- Where every vertex is ----------------------------------------------------------------------
  const CX = 640, CY = compact ? 366 : 670, S = (compact ? 300 : 500) * (perspective ? 0.82 : 1);
  const thick = compact ? 1.7 : 1;
  const breathAmp = BREATH_AMP * (1 + contract), breathHz = BREATH_HZ * (1 - 0.35 * contract);
  // At the start the layers unfold one after another, from the core outward.
  const boot = LAYERS.map((L, i) => (sim ? clamp(spring(sim, "boot" + i, t - sim.born > i * STARTUP_STAGGER ? 1 : 0, dt, 9, 0.5), 0, 1.3) : 1));
  // One vertex of a layer: [beam x, beam y, depth -1..1 within the layer, then its place in space].
  const place = (i, solid, grow) => {
    const L = LAYERS[i], q = quats[i], ear = sim ? heard(sim, t, L.delay) : QUIET;
    let radius = lerp(L.r, L.asleep, contract) * scale * boot[i] * grow;
    radius *= 1 + breathAmp * Math.sin(TAU * breathHz * t - i * BREATH_LAG);
    radius *= 1 + 0.07 * pose.wobble * Math.sin(t * 6.5 + i * Math.PI);
    radius *= i === CORE ? 1 + 0.5 * ear.bass : 1 + 0.03 * ear.env;
    const k = i === ENVELOPE ? 1 : 0.4; // the squash is the envelope's; the rest follow a little
    const ax = lerp(1, sx, k), ay = lerp(1, sy, k), az = lerp(1, sz, k);
    const drift = lean * (1 - L.r) * 0.13;
    const push = (L.alpha * ear.mid) / clamp(pose.stiff, 0.6, 2);
    const out = [];
    for (const v of solid.verts) {
      // The voice moves each vertex along its own direction, in a wave that travels round the solid.
      const d = push ? push * Math.sin(WAVE_K * (Math.atan2(v[2], v[0]) + 1.7 * v[1]) - WAVE_SPEED * t) : 0;
      const rr = radius * (1 + d);
      let p = qRot(q, v[0] * rr, v[1] * rr, v[2] * rr);
      p = qRot(head, p[0] * ax + drift * leanDir[0], p[1] * ay + drift * leanDir[1], p[2] * az + drift * leanDir[2]);
      const persp = perspective ? 4.2 / (4.2 - p[2]) : 1;
      out.push([CX + S * p[0] * persp, CY - S * p[1] * persp, clamp(p[2] / (radius || 1), -1, 1), p[0], p[1], p[2]]);
    }
    return out;
  };
  const depthGain = (z) => 0.28 + 0.72 * Math.pow(0.5 * (z + 1), 1.3);

  // --- Afterglow: the edges of a moment ago, fainter ------------------------------------------------
  let frame = null;
  if (sim) {
    const old = sim.trail;
    for (const [age, gain] of [[0.045, 0.22], [0.095, 0.1]]) {
      let best = null;
      for (const f of old) if (t - f.t >= age && (!best || f.t > best.t)) best = f;
      if (!best) continue;
      for (let k = 0; k < best.n; k++) {
        const o = k * 6, c = pal[best.data[o + 5]];
        R.beam([best.data[o], best.data[o + 1]], [best.data[o + 2], best.data[o + 3]], c, 2.4, best.data[o + 4] * gain);
      }
    }
    frame = old.length >= 8 ? old.shift() : { t: 0, n: 0, data: new Float32Array(6 * 160) };
    frame.t = t;
    frame.n = 0;
    old.push(frame);
  }

  // --- The solids --------------------------------------------------------------------------------------
  const tint = pose.warmth >= 0 ? WARM : COOL, tinted = 0.3 * clamp(Math.abs(pose.warmth), 0, 1);
  const colours = pal.map((c, i) => (i === CORE ? c : mix3(c, tint, tinted)));
  const flicker = Math.floor(t * 24);
  for (let i = 0; i < LAYERS.length; i++) {
    const L = LAYERS[i], ear = sim ? heard(sim, t, L.delay) : QUIET;
    const m = sim ? sim.morph[i] : 0;
    // [solid, size, brightness, how much of it has broken up]
    let parts;
    if (m <= 0) parts = [[L.a, 1, 1, 0]];
    else if (m >= 1) parts = [[L.b, 1, 1, 0]];
    else if (sim.morphDir[i] > 0) parts = [[L.a, 1, 1 - m, m], [L.b, lerp(L.a.inradius, 1, smooth(0, 1, m)), m, 0]];
    else parts = [[L.b, 1, m, 1 - m], [L.a, lerp(L.b.inradius, 1, smooth(0, 1, 1 - m)), 1 - m, 0]];
    const lit = L.gain * bright * (1 + 0.4 * ear.env + 0.6 * ear.treble) * (compact && i === COGNITION ? 1 + 0.5 * busy : 1);
    for (const [solid, grow, show, broken] of parts) {
      const P = place(i, solid, grow);
      const current = sim && solid === (sim.form[i] ? L.b : L.a);
      if (current) sim.world[i] = P;
      // A solid that is arriving glows white at first.
      const col = show < 1 && !broken ? mix3(colours[i], WHITE, 0.6 * (1 - show)) : colours[i];
      for (let e = 0; e < solid.edges.length; e++) {
        const a = P[solid.edges[e][0]], b = P[solid.edges[e][1]];
        const g = lit * show * depthGain(0.5 * (a[2] + b[2]));
        if (!broken) {
          R.beam([a[0], a[1]], [b[0], b[1]], col, L.line * thick, g);
        } else {
          // A solid that is leaving breaks into dashes, which go out one by one.
          for (let s = 0; s < SEGMENTS; s++) {
            if (hash(e * 7.3 + s * 3.1 + i) < broken * 0.85) continue;
            const u0 = (s + 0.15) / SEGMENTS, u1 = (s + 0.85) / SEGMENTS;
            R.beam([lerp(a[0], b[0], u0), lerp(a[1], b[1], u0)], [lerp(a[0], b[0], u1), lerp(a[1], b[1], u1)], col, L.line * thick, g);
          }
        }
        if (frame && frame.n < 160) {
          frame.data.set([a[0], a[1], b[0], b[1], g, i], frame.n * 6);
          frame.n++;
        }
      }
      // Vertices: points of light that sparkle with the top end of the voice and flash as a signal arrives.
      for (let k = 0; k < P.length; k++) {
        const flash = current ? sim.glow[i][k] : 0;
        const sparkle = 1 + 1.6 * ear.treble * hash(flicker * 7.1 + k * 13.7 + i * 5.3);
        R.beam([P[k][0], P[k][1]], [P[k][0] + 0.6, P[k][1]], mix3(col, WHITE, 0.35 + 0.5 * flash), L.dotR * thick * (1 + 0.6 * flash), lit * show * depthGain(P[k][2]) * sparkle * (0.9 + 1.4 * flash));
      }
    }
  }
  // The white-hot heart of the core.
  const beat = sim ? sim.bass : QUIET.bass;
  R.beam([CX, CY], [CX + 0.6, CY], pal[CORE], S * LAYERS[CORE].r * scale * (0.3 + 0.3 * beat), (compact ? 0.16 : 0.32) * bright * clamp(boot[CORE], 0, 1) * (1 + 0.8 * beat));

  if (!sim) return;

  // --- Signals along the edges ------------------------------------------------------------------------------
  if (dt > 0) {
    const density = pose.signals;
    sim.spawn += dt * lerp(0.3, 10, Math.pow(density, 1.5));
    while (sim.spawn >= 1) {
      sim.spawn -= 1;
      launchAnywhere(sim, w.thinking > 0.5 && random(sim) < 0.7 ? COGNITION : 1 + Math.floor(random(sim) * 3));
    }
    if (onset) {
      // Each syllable sends a burst out from the voice.
      for (let k = 0; k < 3; k++) launchAnywhere(sim, VOICE);
      for (let k = 0; k < 2; k++) launchAnywhere(sim, COGNITION);
      launchAnywhere(sim, ENVELOPE);
    }
    const branch = lerp(0.12, 0.6, density), hop = 0.3 * density;
    const arrived = [];
    sim.pulses = sim.pulses.filter((p) => {
      p.u += p.speed * dt * (1 + 0.5 * density);
      if (p.u < 1) return true;
      arrived.push(p);
      return false;
    });
    for (const p of arrived) {
      sim.glow[p.lb][p.b] = 1;
      if (p.hops >= MAX_HOPS) continue;
      const from = p.la === p.lb ? p.a : -1;
      launch(sim, p.lb, p.b, from, p.hops + 1);
      if (random(sim) < branch) launch(sim, p.lb, p.b, from, p.hops + 2);
      if (random(sim) < hop) {
        // Jump to the nearest vertex of the next layer in or out.
        const to = p.lb === ENVELOPE ? COGNITION : p.lb === CORE ? VOICE : p.lb + (random(sim) < 0.5 ? 1 : -1);
        const here = sim.world[p.lb][p.b], there = sim.world[to];
        if (here && there.length && sim.pulses.length < MAX_PULSES) {
          let best = 0, bestD = Infinity;
          for (let k = 0; k < there.length; k++) {
            const d = Math.hypot(there[k][3] - here[3], there[k][4] - here[4], there[k][5] - here[5]);
            if (d < bestD) {
              bestD = d;
              best = k;
            }
          }
          sim.pulses.push({ la: p.lb, a: p.b, lb: to, b: best, u: 0, speed: 3, hops: p.hops + 2 });
        }
      }
    }
    for (const g of sim.glow) for (let k = 0; k < g.length; k++) g[k] *= Math.exp(-dt * 5);

    // Now and then a face lights: mostly the cognition layer while thinking,
    // and one of the voice's on a syllable.
    sim.faceIn -= dt * (1 + 6 * w.thinking);
    if ((sim.faceIn <= 0 || onset) && sim.faces.length < 4 && w.sleeping < 0.3) {
      const layer = onset ? VOICE : w.thinking > 0.5 ? COGNITION : 2 + Math.floor(random(sim) * 2);
      const solid = sim.form[layer] ? LAYERS[layer].b : LAYERS[layer].a;
      sim.faces.push({ layer, face: Math.floor(random(sim) * solid.faces.length), age: 0, life: onset ? 0.45 : 1.3 + random(sim) });
      if (sim.faceIn <= 0) sim.faceIn = 2.5 + 4 * random(sim);
    }
    for (const f of sim.faces) f.age += dt;
    sim.faces = sim.faces.filter((f) => f.age < f.life);
  }

  for (const p of sim.pulses) {
    const A = sim.world[p.la][p.a], B = sim.world[p.lb][p.b];
    if (!A || !B) continue;
    const u1 = clamp(p.u, 0, 1), u0 = clamp(p.u - 0.22, 0, 1);
    const col = mix3(colours[p.lb], WHITE, 0.7), g = bright * depthGain(lerp(A[2], B[2], u1));
    // A jump between layers shows the line it is travelling along.
    if (p.la !== p.lb) R.beam([A[0], A[1]], [B[0], B[1]], colours[p.lb], 1.4, 0.3 * g * Math.sin(Math.PI * u1));
    R.beam([lerp(A[0], B[0], u0), lerp(A[1], B[1], u0)], [lerp(A[0], B[0], u1), lerp(A[1], B[1], u1)], col, 2.6, 1.5 * g);
    R.beam([lerp(A[0], B[0], u1), lerp(A[1], B[1], u1)], [lerp(A[0], B[0], u1) + 0.6, lerp(A[1], B[1], u1)], WHITE, 4.4, 1.3 * g);
  }
  for (const f of sim.faces) {
    const L = LAYERS[f.layer], solid = sim.form[f.layer] ? L.b : L.a, P = sim.world[f.layer], ring = solid.faces[f.face];
    if (!ring || !P.length) continue;
    let cx = 0, cy = 0, cz = 0;
    for (const k of ring) {
      cx += P[k][0] / ring.length;
      cy += P[k][1] / ring.length;
      cz += P[k][2] / ring.length;
    }
    const g = 0.55 * bright * Math.sin((Math.PI * f.age) / f.life) * depthGain(cz);
    // The face shows as its own outline repeated inward.
    for (const inset of [0.74, 0.48, 0.22]) {
      for (let k = 0; k < ring.length; k++) {
        const a = P[ring[k]], b = P[ring[(k + 1) % ring.length]];
        R.beam([lerp(cx, a[0], inset), lerp(cy, a[1], inset)], [lerp(cx, b[0], inset), lerp(cy, b[1], inset)], colours[f.layer], 1.7, g);
      }
    }
  }
}
