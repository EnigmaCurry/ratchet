// CREASE's folding rig: turns the shared avatar render state into the angle of
// every hinge of the sculpture, with no drawing in it.
//
// The sculpture is four wings round a central aperture. Each wing is a chain
// of rigid panels: a root panel hinged to the aperture's frame, six pleats of
// a fan hinged to one another along rays from the fan's apex, and a long blade
// on the last ray. An iris flap on each side of the frame covers the aperture.
//
// creaseChannels(state, sim) returns:
//
//   orient   [w, x, y, z], the attitude of the whole sculpture
//   twist    radians the wings and aperture are turned on the collar beneath
//   wings[]  { iris, lift, hinge[7] }, radians: how far the iris flap stands
//            open, how far the root panel lifts toward the viewer, and the
//            signed fold at each ray (0..5 the pleats, 6 the blade)
//   core     brightness of the light in the cavity
//   aperture 0..1, how open the iris is on average
//   turning  whether the whole sculpture is part way through a full turn
//   tuck     0..1, how far it is folded up into itself
//   sepal    0..1, how far the sepals have closed up round the folded wings
//
// A wing's pose is a few numbers (how open its fan is, its lift, its curl) and
// its hinges follow from them: the pleats fold alternately mountain and
// valley, theta_k = (-1)^k alpha, with alpha running from FOLD_CLOSED to
// FOLD_OPEN as the wing opens. A shut fan lies folded flat on its root panel
// with the blade on top; an open one zigzags evenly either side of it.
//
// Layers, all running at once: an emotion pose (EMOTIONS, several can mix);
// the voice, which reaches each successive hinge HINGE_DELAY later so that a
// fold travels outward from the centre; a fold figure (FIGURES), one after
// another while it thinks and a gentler one now and then while it idles; a
// full turn of the whole sculpture about one axis or another (TURNS), at the
// same times; an idle sway; and the shared head pose. Every hinge is on its own damped spring, slower for the large inner
// panels than for the small outer ones. Limits keep panels from passing
// through one another.
//
// Inputs are the shared avatar state (open/wide/round, talk, busy, hover,
// browSmooth, gaze, yaw/pitch/roll). It also takes, when given: `emotion` as a
// name from EMOTIONS (with `intensity`) or as { valence, arousal, dominance };
// `openness`, `twist`, `asymmetry`, `tension`; `wingOpenness` [4];
// `orientation` [x, y, z, w]; `audio` { rms, bass, mid, treble }; and
// `speaking`, `listening`, `thinking`, `sleeping`.
//
// `sim`, from createCreaseSim(), holds the springs and the recent voice.
// Without it (thumbnails) every hinge is exactly at its target.

const DEG = Math.PI / 180;
const clamp = (x, lo, hi) => Math.min(hi, Math.max(lo, x));
const lerp = (a, b, t) => a + (b - a) * t;
const smooth = (a, b, x) => {
  const t = clamp((x - a) / (b - a), 0, 1);
  return t * t * (3 - 2 * t);
};
const hash = (n) => {
  const s = Math.sin(n * 127.1 + 311.7) * 43758.5453;
  return s - Math.floor(s);
};

export const WINGS = 4;
export const HINGES = 7; // rays 0..5 between the pleats, and 6 for the blade

// All in degrees.
const FOLD_CLOSED = 172, FOLD_OPEN = 26; // the fold at each ray when a fan is shut and when it is spread
// Limits, found by folding thousands of random poses and testing every panel
// against every other: with the lift and the curl kept inside these, no two
// panels pass through one another whatever each wing is doing.
const LIFT_MIN = -16, LIFT_MAX = 40;
const CURL_MAX = 14, HINGE_MAX = 174;
const IRIS_MAX = 105;
const BUD = { lift: 30, iris: 0 }; // the pose it unfolds from at the start
const UNFURL = 0.85, UNFURL_STAGGER = 0.22; // seconds each wing takes to open at the start, and between one and the next
// Folding right up: the fans shut and the wings come level with one another,
// then all four fold in over the aperture together to TUCK_LIFT, and last the
// sepals close up round them. The wings can pass the usual limit on the lift
// only like this, shut and in step; the same tests put the most they can
// reach at 136 degrees.
const TUCK_LIFT = 126, TUCK_TIME = 2; // degrees, and seconds to fold up or open out

const HINGE_DELAY = 0.022; // seconds the voice takes from one hinge to the next
const ATTACK = 0.03, RELEASE = 0.16; // seconds, for the voice envelope
const VOICE_REF = 0.18; // state.audio.rms that counts as full voice
const DAMPING = 0.75;
const MAJOR_HZ = 6, MINOR_HZ = 14; // spring speed of the big folds and of the small ones
// No two wings answer the voice quite alike.
const WING_GAIN = [1, 0.82, 1.12, 0.9], WING_LAG = [0, 0.014, 0.008, 0.02];
const WING_BIAS = [0, -0.03, 0.02, -0.025]; // how open each is at rest, relative to the others
const SKEW_OPEN = [0.25, -0.25, 0.1, -0.2], SKEW_LIFT = [-10, 16, -4, 12]; // what `asymmetry` does to each

// ---------------------------------------------------------------------------
// Emotions: each is the pose it moves the neutral sculpture toward. Keys left
// out stay neutral.
//
//   open     how far the fans are spread, 0..1     lift    degrees the wings lift toward the viewer
//   curl     degrees every pleat curls inward       iris    how open the aperture is, 0..1
//   o0..o3   more or less open, wing by wing        l0..l3  more or less lift, wing by wing
//   tilt nod turn   lean of the whole (radians)     twist   radians on the collar
//   wave     how strongly the fold figures play     flutter a brief quick shake of two wings
//   jitter   abrupt changes of pose                 tension stiffer springs
//   order    0: each wing a little different; 1: perfectly regular and still
//   glow     the light in the cavity
//   tuck     0..1, how far it is folded up into itself
// ---------------------------------------------------------------------------

const NEUTRAL = {
  open: 0.55, lift: 16, curl: 0, iris: 0.45, twist: 0, tilt: 0, nod: 0, turn: 0, glow: 0.6,
  tension: 0, order: 0, wave: 0, flutter: 0, jitter: 0, tuck: 0,
  o0: 0, o1: 0, o2: 0, o3: 0, l0: 0, l1: 0, l2: 0, l3: 0,
};
const KEYS = Object.keys(NEUTRAL);

export const EMOTIONS = {
  listening: { lift: 28, iris: 0.6, open: 0.6, glow: 0.75 },
  curious: { o0: 0.38, l0: -16, o2: -0.12, tilt: 0.3, nod: -0.06, iris: 0.55, glow: 0.75 },
  thinking: { wave: 1, open: 0.5, iris: 0.45, glow: 0.7 },
  amused: { flutter: 1, open: 0.68, lift: 10, iris: 0.6, glow: 0.85 },
  happy: { open: 0.96, lift: 3, iris: 0.92, glow: 1 },
  surprised: { open: 1, lift: -14, iris: 1, glow: 1.2 },
  skeptical: { o1: -0.42, o2: -0.42, l1: 22, l2: 22, o0: 0.15, o3: 0.15, tilt: -0.16, turn: 0.12, iris: 0.2, glow: 0.5 },
  frustrated: { open: 0.14, lift: 30, iris: 0.08, tension: 1, jitter: 1, glow: 0.5 },
  concerned: { curl: 14, lift: 38, open: 0.42, iris: 0.18, nod: 0.12, glow: 0.42 },
  confident: { open: 0.82, lift: 7, iris: 0.62, order: 1, tension: 0.4, glow: 0.9 },
  sleeping: { tuck: 1, open: 0, lift: 30, iris: 0, nod: 0.2, glow: 0.14 },
  speaking: { open: 0.62, iris: 0.5, glow: 0.8 },
};

// The three continuous dimensions, laid over whatever else is going on.
function applyAffect(p, e) {
  const v = clamp(Number(e.valence) || 0, -1, 1), a = clamp(Number(e.arousal) || 0, 0, 1), d = clamp(e.dominance != null ? Number(e.dominance) || 0 : 0.5, 0, 1);
  p.open += 0.3 * v + 0.15 * a + 0.1 * (d - 0.5);
  p.curl += 12 * Math.max(0, -v);
  p.lift += 14 * Math.max(0, -v) - 8 * (d - 0.5);
  p.iris += 0.3 * v + 0.2 * a;
  p.glow += 0.3 * v + 0.2 * a;
  p.flutter += 0.6 * a * Math.max(0, v);
  p.jitter += 0.8 * a * Math.max(0, -v);
  p.tension += 0.5 * a + 0.4 * Math.max(0, -v);
  p.order += clamp((d - 0.5) * 2, 0, 1);
}

// ---------------------------------------------------------------------------
// Fold figures: ways of folding that repeat. Each gives, for wing j (which
// faces `b` radians round from the first) at time t, what to add to its
// spread, lift (degrees) and iris, a ripple along its fan (`amp` degrees, the
// crest moving `speed` radians a second and `step` radians later at each ray
// out), a twist of the collar, and how far to fold the whole sculpture up.
// ---------------------------------------------------------------------------

const sin = Math.sin, cos = Math.cos;
export const FIGURES = [
  // Circle: each wing folds in turn, so that a wave runs round the centre
  // without the sculpture itself turning.
  (t, j, b, o) => {
    o.spread = 0.3 * sin(2.6 * t - b);
    o.lift = 14 * sin(2.6 * t - b - 0.7);
    o.iris = 0.25 * sin(2.6 * t - b - 1.4);
    o.amp = 6; o.speed = 2.6; o.phase = b; o.step = 0.5;
    o.twist = 0.2 * sin(0.9 * t);
  },
  // Counter: the other way round, slower and deeper, each fan all but shutting as it passes.
  (t, j, b, o) => {
    const s = sin(1.7 * t + b);
    o.spread = -0.2 + 0.4 * s;
    o.lift = 10 * sin(1.7 * t + b + 1.2);
    o.iris = 0.3 * s;
    o.amp = 4; o.speed = 1.7; o.phase = -b; o.step = 0.4;
    o.twist = -0.25 * sin(0.85 * t);
  },
  // Pairs: two opposite wings open as the other two shut.
  (t, j, b, o) => {
    const side = j % 2 ? -1 : 1, s = side * sin(2.1 * t);
    o.spread = 0.38 * s;
    o.lift = -9 * s;
    o.iris = 0.3 * side * sin(2.1 * t - 0.8);
    o.amp = 0; o.speed = 0; o.phase = 0; o.step = 0;
    o.twist = 0.12 * sin(2.1 * t);
  },
  // Bloom: all four shut to a pinwheel and open again together, the collar twisting as they go.
  (t, j, b, o) => {
    const s = sin(1.4 * t);
    o.spread = 0.42 * s;
    o.lift = -8 * s;
    o.iris = 0.45 * s;
    o.amp = 3; o.speed = 1.4; o.phase = 0; o.step = 0.3;
    o.twist = 0.3 * s;
  },
  // Cascade: a deep ripple runs out along every fan, from its root to its blade.
  (t, j, b, o) => {
    o.spread = 0.06 * sin(0.9 * t + b);
    o.lift = 4 * sin(4.2 * t - 0.5 * b);
    o.iris = 0.15 * sin(4.2 * t);
    o.amp = 22; o.speed = 4.2; o.phase = 0.5 * b; o.step = 0.9;
    o.twist = 0.1 * sin(0.7 * t);
  },
  // Shutter: the iris opens flap after flap round the aperture while the collar turns under it.
  (t, j, b, o) => {
    o.spread = 0.1 * sin(1.2 * t);
    o.lift = 6 * sin(3.4 * t - b - 0.6);
    o.iris = 0.5 * sin(3.4 * t - b);
    o.amp = 0; o.speed = 0; o.phase = 0; o.step = 0;
    o.twist = 0.32 * sin(1.1 * t);
  },
  // Snap: one wing at a time folds shut and fans open again, crossing the centre each time.
  (t, j, b, o) => {
    const beat = t / 0.95, u = beat - Math.floor(beat), mine = [0, 2, 1, 3][Math.floor(beat) % 4] === j ? 1 : 0;
    const p = mine * smooth(0, 0.22, u) * smooth(1, 0.5, u);
    o.spread = -0.52 * p;
    o.lift = 13 * p;
    o.iris = -0.3 * p;
    o.amp = 5 * p; o.speed = 9; o.phase = 0; o.step = 0.8;
    o.twist = 0;
  },
  // Seesaw: one side lifts as the other falls, about a line that itself swings round.
  (t, j, b, o) => {
    const s = cos(b - 0.5 * t) * sin(2.3 * t);
    o.spread = -0.22 * s;
    o.lift = 15 * s;
    o.iris = 0.2 * s;
    o.amp = 4; o.speed = 2.3; o.phase = b; o.step = 0.6;
    o.twist = 0.15 * sin(1.15 * t);
  },
  // Fold: the whole sculpture folds up into itself, holds there, and opens out again.
  (t, j, b, o) => {
    o.spread = 0; o.lift = 0; o.iris = 0;
    o.amp = 0; o.speed = 0; o.phase = 0; o.step = 0;
    o.twist = 0.3 * sin(0.8 * t);
    o.tuck = 1;
  },
];
const THINK_SEG = 5.5, THINK_FADE = 0.8; // seconds it keeps to one figure while thinking, and to change to the next

// Full turns of the whole sculpture: about a fixed axis of the room, or about
// one of its own. Each is exactly one revolution, eased in and out.
const R2 = Math.SQRT1_2;
const TURNS = [
  { axis: [0, 1, 0], own: false }, // round like a turntable, showing its copper back
  { axis: [0, 0, 1], own: true }, // spinning in its own plane like a pinwheel
  { axis: [1, 0, 0], own: false }, // tumbling forward
  { axis: [R2, R2, 0], own: false }, // over a diagonal
  { axis: [0, 1, 0], own: true }, // about its own upright, which leans
  { axis: [R2, -R2, 0], own: false }, // over the other diagonal
  { axis: [0.48, 0.6, 0.64], own: true }, // a skew axis of its own: every side comes round
];
const TURN_LEN_THINK = 3.8, TURN_REST_THINK = 1.9; // seconds a turn takes while thinking, and between turns
const TURN_LEN_IDLE = 4.8, TURN_REST_IDLE = 9;
const ease = (p) => p * p * p * (p * (6 * p - 15) + 10);

// Left alone it works through these in turn: every SLOT seconds a gentle fold
// figure, then a mood.
const MOODS = ["curious", "happy", "amused", "skeptical", "concerned", "confident", "frustrated"];
const SLOT_FIRST = 2.6, SLOT = 13; // when the first slot starts, and how long each is
const IDLE_FIGURE = { from: 0, len: 5.6, gain: 0.6 }, MOOD_FROM = 6.4, MOOD_LEN = 4.6; // within a slot
const NAP_EVERY = 110, NAP_LEN = 18;

// ---------------------------------------------------------------------------
// Memory between frames
// ---------------------------------------------------------------------------

export function createCreaseSim() {
  return {
    lastT: null, bootAt: 0, x: {}, v: {}, env: 0, bass: 0, mid: 0, treble: 0, phrase: 0, hist: [], idleSince: 0, asleep: 0, wake: 0,
    thinkSince: 0, thinkCount: 0, wasThinking: false, // which figure it is on while it thinks
    tuck: 1, // how far it is folded up into itself
    turnPhase: 1, turnLen: TURN_LEN_IDLE, turnCount: 0, turnRest: TURN_REST_IDLE - 3.5, // the full turn in progress, if any
  };
}

// A damped spring toward `target`, starting from `from` the first time.
function spring(sim, key, target, dt, omega, from) {
  if (!(key in sim.x) || dt < 0) {
    sim.x[key] = from != null ? from : target;
    sim.v[key] = 0;
    return sim.x[key];
  }
  let x = sim.x[key], v = sim.v[key];
  const steps = Math.max(1, Math.ceil(dt * 120)), h = dt / steps;
  for (let i = 0; i < steps; i++) {
    v += (omega * omega * (target - x) - 2 * DAMPING * omega * v) * h;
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

const qAxis = (x, y, z, angle) => {
  const s = Math.sin(angle / 2);
  return [Math.cos(angle / 2), x * s, y * s, z * s];
};
const qMul = (a, b) => [
  a[0] * b[0] - a[1] * b[1] - a[2] * b[2] - a[3] * b[3],
  a[0] * b[1] + a[1] * b[0] + a[2] * b[3] - a[3] * b[2],
  a[0] * b[2] - a[1] * b[3] + a[2] * b[0] + a[3] * b[1],
  a[0] * b[3] + a[1] * b[2] - a[2] * b[1] + a[3] * b[0],
];

// ---------------------------------------------------------------------------
// Channels
// ---------------------------------------------------------------------------

const out = {
  orient: [1, 0, 0, 0],
  twist: 0,
  wings: Array.from({ length: WINGS }, () => ({ iris: 0, lift: 0, hinge: new Float32Array(HINGES) })),
  core: 0,
  aperture: 0,
  turning: false,
  tuck: 0,
  sepal: 0,
  weights: {},
};
const pose = {};
const NOW = { t: 0, env: 0, bass: 0, mid: 0, treble: 0 };
const FOLDS = new Float64Array(WINGS * HINGES), CURL = new Float64Array(WINGS);
// The fold figures playing this frame, at most three: [which, how strongly].
const PLAYING = [[0, 0], [0, 0], [0, 0]];
const FIG = Array.from({ length: 3 }, () => ({ spread: 0, lift: 0, iris: 0, amp: 0, speed: 0, phase: 0, step: 0, twist: 0, tuck: 0 }));
const OWN_LIFT = new Float64Array(WINGS), OWN_IRIS = new Float64Array(WINGS);
const BASE_ROLL = 0.3; // the wings sit a little off the square

export function creaseChannels(state, sim) {
  const st = state || {};
  const t = st.t != null ? st.t : st.time || 0;
  const open = clamp(st.open || 0, 0, 1), wide = clamp(st.wide || 0, 0, 1), round = clamp(st.round || 0, 0, 1);
  const talk = clamp(st.talk != null ? st.talk : st.speaking ? 1 : open * 4, 0, 1);
  const busy = clamp(Math.max(st.busy || 0, st.thinking ? 1 : 0), 0, 1);
  const hover = clamp(Math.max(st.hover || 0, st.listening ? 1 : 0), 0, 1);
  const emphasis = clamp(st.browSmooth || 0, 0, 1);
  const gazeX = clamp(st.gazeSmoothX || 0, -1, 1), gazeY = clamp(st.gazeSmoothY || 0, -1, 1);

  let dt = 0;
  if (sim) {
    dt = sim.lastT == null ? -1 : t - sim.lastT;
    if (dt < 0 || dt > 0.5) dt = -1; // a jump in the clock: start again from the bud
    if (dt < 0) {
      sim.bootAt = t;
      sim.wasThinking = false;
    }
    sim.lastT = t;
  }

  // --- The voice: level and three bands, and the slow rise and fall of a phrase ---------
  const au = st.audio;
  const level = au ? clamp((Number(au.rms) || 0) / VOICE_REF, 0, 1) : open;
  const bands = au
    ? [clamp(Number(au.bass) || 0, 0, 1), clamp(Number(au.mid) || 0, 0, 1), clamp(Number(au.treble) || 0, 0, 1)]
    : [open * (0.35 + 0.65 * round), open, open * wide];
  let phrase = 0;
  if (sim) {
    const follow = (key, want, up, down) => {
      sim[key] = dt < 0 ? want : sim[key] + (1 - Math.exp(-dt / (want > sim[key] ? up : down))) * (want - sim[key]);
    };
    follow("env", level, ATTACK, RELEASE);
    follow("bass", bands[0], ATTACK, RELEASE);
    follow("mid", bands[1], ATTACK, RELEASE);
    follow("treble", bands[2], ATTACK, RELEASE);
    follow("phrase", Math.min(1, level * 1.6), 0.5, 1.3);
    phrase = sim.phrase;
    sim.hist.push({ t, env: sim.env, bass: sim.bass, mid: sim.mid, treble: sim.treble });
    while (sim.hist.length > 2 && sim.hist[1].t < t - 0.4) sim.hist.shift();
  } else {
    NOW.env = level;
    NOW.bass = bands[0];
    NOW.mid = bands[1];
    NOW.treble = bands[2];
  }

  // --- How much of each emotion ---------------------------------------------------------------
  const w = out.weights;
  for (const name in EMOTIONS) w[name] = 0;
  if (typeof st.emotion === "string" && EMOTIONS[st.emotion]) {
    w[st.emotion] = clamp(st.intensity != null ? st.intensity : 1, 0, 1);
  } else {
    const alone = (1 - talk) * (1 - busy) * (1 - hover);
    w.speaking = talk;
    w.thinking = busy * (1 - talk);
    w.listening = hover * (1 - busy) * (1 - talk);
    if (st.sleeping) w.sleeping = 1;
    if (sim) {
      if (dt < 0 || alone < 0.5) sim.idleSince = t;
      const nap = (t - sim.idleSince) % NAP_EVERY > NAP_EVERY - NAP_LEN;
      const was = sim.asleep;
      sim.asleep = dt < 0 ? 0 : clamp(sim.asleep + (nap ? dt / 3 : -dt / 0.3), 0, 1);
      if (was > 0.5 && !nap) sim.wake = 1; // it wakes with a start
      sim.wake = dt < 0 ? 0 : sim.wake * Math.exp(-dt / 0.35);
      w.sleeping = Math.max(w.sleeping, sim.asleep);
      w.surprised = sim.wake;
      const slot = Math.floor((t - SLOT_FIRST) / SLOT), u = t - SLOT_FIRST - slot * SLOT - MOOD_FROM;
      if (slot >= 0 && u > 0 && u < MOOD_LEN) w[MOODS[slot % MOODS.length]] += alone * (1 - w.sleeping) * smooth(0, 0.3, u) * smooth(MOOD_LEN, MOOD_LEN - 0.4, u);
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
  if (st.openness != null) pose.open = clamp(Number(st.openness) || 0, 0, 1);
  if (st.tension != null) pose.tension = clamp(Number(st.tension) || 0, 0, 1);
  const skew = clamp(Number(st.asymmetry) || 0, 0, 1);
  const order = clamp(pose.order, 0, 1), tension = clamp(pose.tension, 0, 1), wave = clamp(pose.wave, 0, 1);
  const stiff = 1 + 0.8 * tension;
  const move = (key, want, hz, from) => (sim ? spring(sim, key, want, dt, hz * stiff, from) : want);

  // --- Which fold figures are playing --------------------------------------------------------
  // While it thinks it keeps to one figure for THINK_SEG seconds and then
  // changes to another, a different run of them each time it starts to think.
  // Left alone it plays a gentler one at the start of each slot.
  for (const f of PLAYING) f[1] = 0;
  const alone = typeof st.emotion === "string" ? 0 : (1 - talk) * (1 - busy) * (1 - hover) * (1 - w.sleeping);
  if (sim) {
    const thinking = wave > 0.05;
    if (thinking && !sim.wasThinking) {
      sim.thinkSince = t;
      sim.thinkCount++;
    }
    sim.wasThinking = thinking;
    const seg = Math.floor((t - sim.thinkSince) / THINK_SEG), u = t - sim.thinkSince - seg * THINK_SEG;
    const fade = smooth(THINK_SEG - THINK_FADE, THINK_SEG, u), first = sim.thinkCount * 2 + 1 + Math.max(0, seg) * 5;
    PLAYING[0][0] = first % FIGURES.length;
    PLAYING[0][1] = wave * (1 - fade);
    PLAYING[1][0] = (first + 5) % FIGURES.length;
    PLAYING[1][1] = wave * fade;
    const slot = Math.floor((t - SLOT_FIRST) / SLOT), v = t - SLOT_FIRST - slot * SLOT - IDLE_FIGURE.from;
    if (slot >= 0 && v > 0 && v < IDLE_FIGURE.len) {
      PLAYING[2][0] = (slot * 5 + 3) % FIGURES.length;
      PLAYING[2][1] = IDLE_FIGURE.gain * alone * smooth(0, 0.9, v) * smooth(IDLE_FIGURE.len, IDLE_FIGURE.len - 0.9, v);
    }
  } else PLAYING[0][1] = wave;

  // --- Folding right up -------------------------------------------------------------------------
  // One number for the whole sculpture, so that the wings go over together.
  let tuckWant = pose.tuck;
  for (let i = 0; i < PLAYING.length; i++) {
    FIG[i].tuck = 0;
    if (PLAYING[i][1] <= 0) continue;
    FIGURES[PLAYING[i][0]](t, 0, 0, FIG[i]);
    tuckWant += FIG[i].tuck * Math.min(1, 2 * PLAYING[i][1]);
  }
  tuckWant = clamp(tuckWant, 0, 1);
  let tuck = tuckWant;
  if (sim) {
    // It starts folded up. It opens out faster if it is called on to speak.
    if (dt < 0) sim.tuck = 1;
    else sim.tuck += clamp(tuckWant - sim.tuck, -(dt / TUCK_TIME) * (1 + talk), dt / TUCK_TIME);
    tuck = sim.tuck;
  }
  // First the fans shut, then the wings come level, then they fold over.
  const shut = smooth(0, 0.3, tuck), even = smooth(0.3, 0.42, tuck), over = smooth(0.42, 0.8, tuck), loose = 1 - shut;

  // --- The wings ---------------------------------------------------------------------------------
  const pointer = Math.hypot(gazeX, gazeY), pointerAt = Math.atan2(gazeY, gazeX);
  let aperture = 0, widest = 0, room = 1;
  for (let j = 0; j < WINGS; j++) {
    const wing = out.wings[j], beta = (j * Math.PI) / 2, gain = WING_GAIN[j];
    let spread = pose.open + pose["o" + j] + (WING_BIAS[j] + 0.012 * Math.sin(t * 0.61 + j * 2.3)) * (1 - order) + skew * SKEW_OPEN[j];
    let lift = pose.lift + pose["l" + j] + 1.6 * (1 - order) * Math.sin(t * 0.83 + j * 1.7) + skew * SKEW_LIFT[j];
    let iris = pose.iris;
    // The fold figures.
    for (let i = 0; i < PLAYING.length; i++) {
      const gain = PLAYING[i][1];
      if (gain <= 0) continue;
      FIGURES[PLAYING[i][0]](t, j, beta, FIG[i]);
      spread += gain * FIG[i].spread;
      lift += gain * FIG[i].lift;
      iris += gain * FIG[i].iris;
    }
    // Listening: the wings nearest the speaker reach out toward them.
    const toward = w.listening * pointer * Math.max(0, Math.cos(beta + BASE_ROLL + 0.12 - pointerAt));
    spread += 0.3 * toward;
    lift -= 14 * toward;
    // Frustration: the pose changes abruptly, a few times a second.
    if (pose.jitter > 0.01) {
      const n = Math.floor(t * 3.4) * 4 + j;
      spread += 0.16 * pose.jitter * (hash(n) - 0.5);
      lift += 22 * pose.jitter * (hash(n + 0.5) - 0.5);
    }
    // Emphasis throws the wings wide; a phrase swells and sinks as a whole.
    spread += (0.28 * emphasis + 0.14 * phrase) * gain;
    lift -= (12 * emphasis + 6 * phrase) * gain;
    iris += 0.2 * phrase;
    if (Array.isArray(st.wingOpenness) && st.wingOpenness[j] != null) spread = Number(st.wingOpenness[j]) || 0;
    // At the start the wings open out of the bud one after another.
    if (sim) {
      const furl = smooth(UNFURL, 0, t - sim.bootAt - 0.9 - UNFURL_STAGGER * j);
      spread = lerp(spread, 0, furl);
      lift = lerp(lift, BUD.lift, furl);
      iris = lerp(iris, 0, furl);
    }

    lift = clamp(lerp(lift, BUD.lift, shut), LIFT_MIN, LIFT_MAX);
    spread = clamp(spread, 0, 1) * loose;
    iris *= loose;
    const alpha = lerp(FOLD_CLOSED, FOLD_OPEN, spread);
    // The fold at the root is none when the fan is shut, so that it lies flat on
    // the root panel, and half of the rest when it is open, so that it zigzags
    // evenly either side of it.
    const half = 0.5 * smooth(0, 0.5, spread);

    const ear = sim ? heard(sim, t, WING_LAG[j]) : NOW;
    // Large folds move slowly and small ones quickly.
    let lifted = move("lift" + j, lift, MAJOR_HZ, BUD.lift) - 4 * ear.bass * gain * loose;
    let irisAt = move("iris" + j, clamp(iris, 0, 1) * IRIS_MAX, MINOR_HZ, BUD.iris);
    // Syllables: quick small folds at the aperture, wider with the low end of the voice.
    irisAt += (16 * ear.env + 14 * ear.bass) * gain * loose;
    // Amusement: two wings shake briefly, out of step with each other.
    const shake = loose * pose.flutter * (j < 2 ? 1 : 0.25) * smooth(0, 0.08, (t + j * 0.21) % 1.3) * smooth(0.55, 0.3, (t + j * 0.21) % 1.3);
    lifted += 7 * shake * Math.sin(t * 38 + j * 2);
    OWN_LIFT[j] = clamp(lifted, LIFT_MIN, LIFT_MAX);
    OWN_IRIS[j] = irisAt;

    let folded = 0;
    for (let k = 0; k < HINGES; k++) {
      const part = k ? 1 : half;
      // A figure's ripple runs out along the fan.
      let ripple = 0;
      for (let i = 0; i < PLAYING.length; i++) if (PLAYING[i][1] > 0) ripple += loose * PLAYING[i][1] * FIG[i].amp * Math.sin(FIG[i].speed * t - FIG[i].phase - FIG[i].step * k);
      let fold = move("h" + j + "_" + k, alpha * part + ripple, lerp(8, MINOR_HZ, k / (HINGES - 1)), k ? FOLD_CLOSED : 0);
      // The voice opens each fold a little, each a moment after the one before
      // it: the level at the centre, the middle of the voice in the middle of
      // the fan and the top of the voice at the tips.
      const then = sim ? heard(sim, t, WING_LAG[j] + HINGE_DELAY * (k + 1)) : NOW;
      fold -= (k < 2 ? 5.5 * then.env : k < 5 ? 7 * then.mid : 9 * then.treble) * gain * loose;
      if (k >= 4) fold += 11 * shake * Math.sin(t * 52 + j * 2 + k);
      fold = clamp(fold, k ? 12 : 0, k ? FOLD_CLOSED : FOLD_CLOSED / 2);
      FOLDS[j * HINGES + k] = fold;
      if (k) folded += fold / (HINGES - 1);
    }
    // A fan may curl only while it and the others are all partly open: with
    // any of them shut or spread wide, a curl would carry it into a neighbour.
    const openNow = (FOLD_CLOSED - folded) / (FOLD_CLOSED - FOLD_OPEN);
    widest = Math.max(widest, openNow);
    room = Math.min(room, smooth(0.05, 0.3, openNow) * smooth(0.85, 0.5, openNow));
    CURL[j] = move("curl" + j, clamp(pose.curl, 0, CURL_MAX), MAJOR_HZ, 0);
  }
  for (let j = 0; j < WINGS; j++) {
    const curl = Math.min(CURL[j], CURL_MAX * room);
    for (let k = 0; k < HINGES; k++) out.wings[j].hinge[k] = clamp((k % 2 ? -1 : 1) * FOLDS[j * HINGES + k] - curl, -HINGE_MAX, HINGE_MAX) * DEG;
  }
  // The wings fold over only once every fan is really shut, and all at one angle.
  const mean = (OWN_LIFT[0] + OWN_LIFT[1] + OWN_LIFT[2] + OWN_LIFT[3]) / WINGS;
  const gone = over * smooth(0.1, 0.03, widest);
  // The sepals close only when the wings are out of their way.
  out.sepal = smooth(0.7, 1, tuck) * smooth(95, 118, lerp(mean, TUCK_LIFT, gone));
  for (let j = 0; j < WINGS; j++) {
    const lifted = lerp(lerp(OWN_LIFT[j], mean, even), TUCK_LIFT, gone);
    const irisAt = clamp(OWN_IRIS[j], 0, Math.min(IRIS_MAX * (1 - even), 172 - lifted));
    out.wings[j].lift = lifted * DEG;
    out.wings[j].iris = irisAt * DEG;
    aperture += irisAt / IRIS_MAX / WINGS;
  }
  out.aperture = aperture;
  out.tuck = tuck;
  out.core = clamp(pose.glow, 0, 1.5) * (0.8 + 0.5 * (sim ? sim.env : level)) * (w.sleeping > 0.5 ? 0.7 + 0.3 * Math.sin(t * 1.1) : 1);

  // --- The collar and the attitude of the whole ---------------------------------------------------
  let twist = pose.twist + (Number(st.twist) || 0) + 0.08 * phrase;
  for (let i = 0; i < PLAYING.length; i++) if (PLAYING[i][1] > 0) twist += PLAYING[i][1] * FIG[i].twist;
  // (Folded up it sits square on its collar, where the sepals have room to close.)
  out.twist = clamp(move("twist", twist, MAJOR_HZ), -0.5, 0.5) * (1 - smooth(0.4, 0.7, tuck));
  const sway = 1 - order;
  const yaw = 0.8 * (st.yaw || 0) + 0.22 + move("turn", pose.turn + 0.3 * w.listening * gazeX, MAJOR_HZ);
  const pitch = 0.8 * (st.pitch || 0) - 0.16 + move("nod", pose.nod - 0.25 * w.listening * gazeY, MAJOR_HZ, 0.5);
  const roll = (st.roll || 0) + BASE_ROLL + move("tilt", pose.tilt, MAJOR_HZ) + 0.03 * sway * Math.sin(t * 0.47);
  let q = qMul(qMul(qAxis(0, 1, 0, yaw), qAxis(1, 0, 0, pitch)), qAxis(0, 0, 1, roll));
  // Full turns: one starts when it has been thinking, or left alone, for long
  // enough since the last, and once started it always comes all the way round.
  out.turning = false;
  if (sim) {
    if (dt < 0) {
      sim.turnPhase = 1;
      sim.turnRest = TURN_REST_IDLE - 3.5;
    } else if (sim.turnPhase >= 1) {
      sim.turnRest += dt;
      const thinks = wave > 0.6, settled = t - sim.bootAt > 2.8;
      if (settled && ((thinks && sim.turnRest > TURN_REST_THINK) || (alone > 0.9 && sim.turnRest > TURN_REST_IDLE))) {
        sim.turnPhase = 0;
        sim.turnRest = 0;
        sim.turnLen = thinks ? TURN_LEN_THINK : TURN_LEN_IDLE;
        sim.turnCount++;
      }
    } else {
      // It hurries round if it is called on to speak or listen meanwhile.
      sim.turnPhase = Math.min(1, sim.turnPhase + (dt / sim.turnLen) * (1 + 1.2 * Math.max(talk, hover)));
    }
    if (sim.turnPhase < 1) {
      const turn = TURNS[sim.turnCount % TURNS.length], way = hash(sim.turnCount * 3.7) < 0.5 ? -1 : 1;
      const about = qAxis(turn.axis[0], turn.axis[1], turn.axis[2], way * 2 * Math.PI * ease(sim.turnPhase));
      q = turn.own ? qMul(q, about) : qMul(about, q);
      out.turning = true;
    }
  }
  const o = st.orientation;
  if (Array.isArray(o) && o.length === 4) q = qMul([Number(o[3]) || 0, Number(o[0]) || 0, Number(o[1]) || 0, Number(o[2]) || 0], q);
  const len = Math.hypot(q[0], q[1], q[2], q[3]) || 1;
  out.orient[0] = q[0] / len;
  out.orient[1] = q[1] / len;
  out.orient[2] = q[2] / len;
  out.orient[3] = q[3] / len;
  return out;
}
