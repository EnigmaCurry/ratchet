// NIXIE's animation rig: turns the shared avatar render state into the
// positions of every moving part of the head, with no drawing in it.
//
// nixieChannels(state, sim) returns independent channels:
//
//   head    { yaw, pitch, roll, lift }            radians; lift in head units
//   eyes[]  { gazeX, gazeY, lid, slant, scale }   per eye; lid 0 shut .. 1.15 wide,
//                                                 slant > 0 lowers the inner edge
//   ears[]  { tilt, swivel, extend, glow }        per ear; tilt > 0 perks it up,
//                                                 swivel > 0 turns it forward
//   pupil[] levels of the ten electrodes in each eye (PUPIL_* below)
//   mouth   levels of the MOUTH_SEGS electrodes
//   hot     how much each electrode is flashing white as it strikes
//   glow    { eyes, mouth }
//
// Index 0 is the part on the viewer's left.
//
// The channels are built in layers that all run at once: an emotion pose
// (several can be mixed), then speech visemes on the mouth, the blink on the
// lids, the tracked gaze on the pupils, the shared head pose on the head, and
// small gestures (an ear twitch, a wag, tube flicker) on top.
//
// The emotion comes from what the avatar is doing, or state.emotion (a name
// from EMOTIONS, with state.intensity 0..1) sets it directly.
//
// `sim`, from createNixieSim(), gives the parts weight: springs that overshoot
// and settle, a head that moves in deliberate steps, electrodes that flash as
// they strike and leave an afterglow, and nodding off when left alone. Without
// it (thumbnails) every channel is exactly its target.

const clamp = (x, lo, hi) => Math.min(hi, Math.max(lo, x));
const lerp = (a, b, t) => a + (b - a) * t;
const smooth = (a, b, x) => {
  const t = clamp((x - a) / (b - a), 0, 1);
  return t * t * (3 - 2 * t);
};

const HEAD_TURN = 1.15; // how much of the shared head pose the head takes

// ---------------------------------------------------------------------------
// Electrodes
// ---------------------------------------------------------------------------

// The mouth is a lattice of MOUTH_COLS x MOUTH_ROWS nodes (row 0 at the
// bottom) with an electrode along every level, diagonal and upright link.
export const MOUTH_COLS = 9;
export const MOUTH_ROWS = 5;
const SPANS = MOUTH_COLS - 1, MID_COL = SPANS / 2, MID_ROW = (MOUTH_ROWS - 1) / 2;
const UP0 = SPANS * MOUTH_ROWS; // first rising diagonal
const DOWN0 = UP0 + SPANS * (MOUTH_ROWS - 1); // first falling diagonal
const POST0 = DOWN0 + SPANS * (MOUTH_ROWS - 1); // first upright
// Each electrode as [column, row, column, row].
export const MOUTH_SEGS = [];
for (let r = 0; r < MOUTH_ROWS; r++) for (let c = 0; c < SPANS; c++) MOUTH_SEGS.push([c, r, c + 1, r]);
for (let r = 0; r < MOUTH_ROWS - 1; r++) for (let c = 0; c < SPANS; c++) MOUTH_SEGS.push([c, r, c + 1, r + 1]);
for (let r = 0; r < MOUTH_ROWS - 1; r++) for (let c = 0; c < SPANS; c++) MOUTH_SEGS.push([c, r + 1, c + 1, r]);
for (let r = 0; r < MOUTH_ROWS - 1; r++) for (let c = 0; c < MOUTH_COLS; c++) MOUTH_SEGS.push([c, r, c, r + 1]);
// The electrode from node (c, ra) to node (c + 1, rb); the rows differ by at most one.
const link = (c, ra, rb) => (ra === rb ? ra * SPANS + c : rb === ra + 1 ? UP0 + ra * SPANS + c : DOWN0 + rb * SPANS + c);
const post = (c, r) => POST0 + r * MOUTH_COLS + c;

// Each eye has a ring of eight electrodes, clockwise from the top, a centre
// dot and a bar across the middle.
export const PUPIL_COUNT = 10;
const DOT = 8, BAR = 9;
const SHAPES = {
  pU: [0, 0, 1, 1, 1, 1, 1, 0, 0, 0], // a cup: the resting, faintly unimpressed look
  pRing: [1, 1, 1, 1, 1, 1, 1, 1, 0, 0],
  pArch: [1, 1, 1, 0, 0, 0, 1, 1, 0, 0], // an arch: a smiling eye
  pBar: [0, 0, 0, 0, 0, 0, 0, 0, 0, 1],
  pDot: [0, 0, 0, 0, 0, 0, 0, 0, 1, 0],
};

const mid = new Int8Array(MOUTH_COLS), upper = new Int8Array(MOUTH_COLS), lower = new Int8Array(MOUTH_COLS);

// Light the electrodes of one mouth shape into `out`.
//   curve  > 0 turns the ends up (a smile), < 0 down
//   skew   lifts the right-hand end alone (a smirk)
//   open   whole rows the lips part by, 0..2
//   reach  columns lit either side of the centre, 1..4
//   teeth  lights the uprights between parted lips
//   gain   brightness; colGain(c) scales it per column
function mouthShape(out, curve, skew, open, reach, teeth, gain, colGain) {
  if (gain <= 0.002) return;
  for (let c = 0; c < MOUTH_COLS; c++) {
    const xn = (c - MID_COL) / MID_COL;
    const rise = Math.max(0, Math.abs(xn) - 0.5) * 4;
    mid[c] = Math.round(MID_ROW - curve + curve * rise + skew * Math.max(0, xn - 0.25) * 1.33);
  }
  // Neighbouring nodes may differ by one row at most, working out from the centre.
  for (let c = MID_COL + 1; c < MOUTH_COLS; c++) mid[c] = clamp(mid[c], mid[c - 1] - 1, mid[c - 1] + 1);
  for (let c = MID_COL - 1; c >= 0; c--) mid[c] = clamp(mid[c], mid[c + 1] - 1, mid[c + 1] + 1);
  const c0 = MID_COL - reach, c1 = MID_COL + reach;
  for (let c = c0; c <= c1; c++) {
    mid[c] = clamp(mid[c], 0, MOUTH_ROWS - 1);
    const k = Math.min(open, c - c0, c1 - c);
    upper[c] = Math.min(MOUTH_ROWS - 1, mid[c] + k);
    lower[c] = Math.max(0, mid[c] - k);
  }
  for (let c = c0 + 1; c <= c1; c++) {
    upper[c] = Math.min(upper[c], upper[c - 1] + 1);
    lower[c] = Math.max(lower[c], lower[c - 1] - 1);
  }
  for (let c = c1 - 1; c >= c0; c--) {
    upper[c] = Math.min(upper[c], upper[c + 1] + 1);
    lower[c] = Math.max(lower[c], lower[c + 1] - 1);
  }
  const light = (i, v) => {
    if (v > out[i]) out[i] = v;
  };
  for (let c = c0; c < c1; c++) {
    const g = gain * (colGain ? 0.5 * (colGain(c) + colGain(c + 1)) : 1);
    light(link(c, upper[c], upper[c + 1]), g);
    light(link(c, lower[c], lower[c + 1]), g);
  }
  if (teeth > 0.02) {
    for (let c = c0 + 1; c < c1; c++) for (let r = lower[c]; r < upper[c]; r++) light(post(c, r), gain * teeth * 0.8);
  }
}

// ---------------------------------------------------------------------------
// Emotions: each is the pose it moves the neutral face toward. Keys left out
// stay neutral.
// ---------------------------------------------------------------------------

const NEUTRAL = {
  lidL: 0.64, lidR: 0.58, slantL: 0, slantR: 0, // the lids never quite match
  scale: 1, gazeX: 0, gazeY: 0, gazeMix: 0, // gazeMix: how far the pose overrides the tracked gaze
  pU: 1, pRing: 0, pArch: 0, pBar: 0, pDot: 0, pSpin: 0,
  curve: 0.3, skew: 0, open: 0, reach: 4, teeth: 0, mouthLvl: 1, pulse: 0,
  tiltL: 0, tiltR: 0, swivL: 0, swivR: 0, extL: 0, extR: 0,
  osc: 0, twitch: 0, art: 0, hum: 0, // ear gestures: playful wag, one-ear twitch, slow articulation; hum makes the tubes flicker harder
  yaw: 0, pitch: 0, roll: 0, lift: 0,
  glow: 0.55, eyeLvl: 1,
};
const KEYS = Object.keys(NEUTRAL);

export const EMOTIONS = {
  listening: { lidL: 0.84, lidR: 0.8, pU: 0, pRing: 1, pDot: 1, scale: 0.82, curve: 0, reach: 3, swivL: 0.4, swivR: 0.4, tiltL: 0.12, tiltR: 0.12, extL: 0.05, extR: 0.05, pitch: 0.035, glow: 0.7 },
  curious: { lidL: 0.6, lidR: 1.08, pU: 0, pRing: 1, scale: 1.08, open: 0.8, reach: 2, curve: 0, tiltL: 0.42, tiltR: -0.16, swivR: 0.25, extL: 0.06, roll: 0.13, yaw: 0.05, glow: 0.7 },
  sarcastic: { lidL: 0.4, lidR: 0.32, slantL: -0.06, slantR: 0.1, curve: 0.2, skew: 1.5, twitch: 1, roll: -0.07, yaw: -0.1, gazeX: 0.55, gazeY: 0.25, gazeMix: 0.8 },
  thinking: { lidL: 0.74, lidR: 0.66, pU: 0, pSpin: 1, gazeY: 0.8, gazeMix: 0.85, curve: 0, reach: 3, pulse: 1, art: 1, hum: 1, pitch: -0.05, glow: 0.95 },
  surprised: { lidL: 1.15, lidR: 1.15, pU: 0, pRing: 1, scale: 1.3, open: 2, reach: 2, curve: 0, extL: 0.14, extR: 0.14, tiltL: 0.3, tiltR: 0.3, lift: 0.09, pitch: -0.05, glow: 1 },
  frustrated: { lidL: 0.37, lidR: 0.3, slantL: 0.34, slantR: 0.34, pU: 0, pBar: 1, scale: 0.9, curve: -0.6, reach: 2, extL: -0.07, extR: -0.07, tiltL: -0.2, tiltR: -0.2, swivL: -0.35, swivR: -0.35, pitch: 0.06, hum: 0.5, glow: 0.8 },
  amused: { lidL: 0.47, lidR: 0.42, slantL: -0.14, slantR: -0.14, pU: 0, pArch: 1, curve: 1, open: 1, teeth: 1, osc: 1, tiltL: 0.18, tiltR: 0.18, roll: 0.05, glow: 0.85 },
  sleepy: { lidL: 0.1, lidR: 0.06, pU: 0, pBar: 1, eyeLvl: 0.35, mouthLvl: 0.22, curve: 0, tiltL: -0.55, tiltR: -0.5, lift: -0.1, pitch: 0.1, roll: 0.05, glow: 0.2 },
  bored: { lidL: 0.44, lidR: 0.4, curve: -0.3, reach: 3, tiltL: -0.28, tiltR: -0.24, gazeX: -0.7, gazeY: -0.2, gazeMix: 0.8, roll: 0.04, glow: 0.4 },
  speaking: { lidL: 0.7, lidR: 0.66 },
};

// Left alone, it works through these moods, one every MOOD_EVERY seconds.
const MOODS = ["curious", "sarcastic", "amused", "bored", "frustrated"];
const MOOD_FIRST = 5; // seconds on the clock at the first mood
const MOOD_EVERY = 11;
const MOOD_LEN = 4.5;
// And every NAP_EVERY seconds without company it nods off for NAP_LEN.
const NAP_EVERY = 90;
const NAP_LEN = 18;

// One smooth perk lasting `len` seconds, once every `period` seconds.
function perk(t, period, len, seed) {
  const ph = ((((t / period + seed) % 1) + 1) % 1) * period;
  return ph < len ? Math.sin((ph / len) * Math.PI) ** 2 : 0;
}

// ---------------------------------------------------------------------------
// The weight of the parts
// ---------------------------------------------------------------------------

export function createNixieSim() {
  return {
    lastT: null,
    x: {}, v: {}, // spring positions and speeds, by channel name
    hold: { yaw: 0, pitch: 0, roll: 0 }, // where the head last decided to point
    idleSince: 0,
    asleep: 0,
    wake: 0, // a start on waking, fading out
    mouth: new Float32Array(MOUTH_SEGS.length), mouthHot: new Float32Array(MOUTH_SEGS.length),
    pupil: [new Float32Array(PUPIL_COUNT), new Float32Array(PUPIL_COUNT)],
    pupilHot: [new Float32Array(PUPIL_COUNT), new Float32Array(PUPIL_COUNT)],
  };
}

// A damped spring toward `target`: `omega` is its speed, `zeta` < 1 overshoots.
function spring(sim, key, target, dt, omega, zeta) {
  if (!(key in sim.x) || dt <= 0) {
    if (!(key in sim.x) || dt < 0) {
      sim.x[key] = target;
      sim.v[key] = 0;
    }
    return sim.x[key];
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

// Electrodes strike fast with a flash and fade with an afterglow.
function strike(cur, hot, target, dt) {
  const up = 1 - Math.exp(-dt / 0.018), down = 1 - Math.exp(-dt / 0.1), cool = Math.exp(-dt / 0.07);
  for (let i = 0; i < cur.length; i++) {
    const want = target[i];
    if (want > cur[i] + 0.3) hot[i] = 1;
    cur[i] += (want - cur[i]) * (want > cur[i] ? up : down);
    hot[i] *= cool;
  }
}

// ---------------------------------------------------------------------------
// Channels
// ---------------------------------------------------------------------------

const scratch = {
  pose: {},
  mouth: new Float32Array(MOUTH_SEGS.length),
  pupil: [new Float32Array(PUPIL_COUNT), new Float32Array(PUPIL_COUNT)],
  zeroMouth: new Float32Array(MOUTH_SEGS.length),
  zeroPupil: new Float32Array(PUPIL_COUNT),
  out: {
    head: { yaw: 0, pitch: 0, roll: 0, lift: 0 },
    eyes: [{ gazeX: 0, gazeY: 0, lid: 1, slant: 0, scale: 1 }, { gazeX: 0, gazeY: 0, lid: 1, slant: 0, scale: 1 }],
    ears: [{ tilt: 0, swivel: 0, extend: 0, glow: 0 }, { tilt: 0, swivel: 0, extend: 0, glow: 0 }],
    pupil: null, pupilHot: null, mouth: null, mouthHot: null,
    glow: { eyes: 1, mouth: 1 },
    weights: {},
  },
};

// state: { t, compact, open, wide, round, blinkSmooth, browSmooth, gazeSmoothX,
//          gazeSmoothY, yaw, pitch, roll, talk, busy, hover, emotion, intensity }
export function nixieChannels(state, sim) {
  const st = state || {};
  const t = st.t || 0;
  const open = clamp(st.open || 0, 0, 1), wide = clamp(st.wide || 0, 0, 1), round = clamp(st.round || 0, 0, 1);
  const talk = clamp(st.talk != null ? st.talk : open * 4, 0, 1);
  const busy = clamp(st.busy || 0, 0, 1), hover = clamp(st.hover || 0, 0, 1);
  const startle = clamp(st.browSmooth || 0, 0, 1);
  const blink = clamp(st.blinkSmooth != null ? st.blinkSmooth : st.blink ? 1 : 0, 0, 1);
  const gazeX = clamp(st.gazeSmoothX || 0, -1, 1), gazeY = clamp(st.gazeSmoothY || 0, -1, 1);

  let dt = 0;
  if (sim) {
    dt = sim.lastT == null ? -1 : t - sim.lastT;
    if (dt < 0 || dt > 0.5) dt = -1; // a jump in the clock: start again from rest
    sim.lastT = t;
  }

  // --- How much of each emotion ------------------------------------------------
  const w = scratch.out.weights;
  for (const name in EMOTIONS) w[name] = 0;
  if (st.emotion && EMOTIONS[st.emotion]) {
    w[st.emotion] = clamp(st.intensity != null ? st.intensity : 1, 0, 1);
  } else {
    const alone = (1 - talk) * (1 - busy) * (1 - hover);
    w.speaking = talk;
    w.thinking = busy * (1 - talk);
    w.listening = hover * (1 - busy) * (1 - talk);
    w.surprised = startle * (1 - 0.65 * talk); // a loud word is emphasis, not a fright
    if (sim) {
      if (dt < 0 || alone < 0.5) sim.idleSince = t;
      const nap = (t - sim.idleSince) % NAP_EVERY > NAP_EVERY - NAP_LEN;
      const was = sim.asleep;
      sim.asleep = dt < 0 ? 0 : clamp(sim.asleep + (nap ? dt / 3 : -dt / 0.25), 0, 1);
      if (was > 0.5 && !nap) sim.wake = 1; // it wakes with a start
      sim.wake = dt < 0 ? 0 : sim.wake * Math.exp(-dt / 0.35);
      w.sleepy = sim.asleep;
      w.surprised = Math.max(w.surprised, sim.wake);
    }
    if (!st.compact) {
      const turn = Math.floor((t - MOOD_FIRST) / MOOD_EVERY);
      const u = t - MOOD_FIRST - turn * MOOD_EVERY;
      if (turn >= 0 && u < MOOD_LEN) w[MOODS[turn % MOODS.length]] += alone * (1 - w.sleepy) * smooth(0, 0.3, u) * smooth(MOOD_LEN, MOOD_LEN - 0.4, u);
    }
  }

  // --- The pose they add up to -------------------------------------------------
  const pose = scratch.pose;
  for (const key of KEYS) {
    let val = NEUTRAL[key];
    for (const name in EMOTIONS) {
      const target = EMOTIONS[name][key];
      if (target != null && w[name] > 0) val += w[name] * (target - NEUTRAL[key]);
    }
    pose[key] = val;
  }

  // --- Mouth: the emotion's shape, taken over by the visemes while speaking --------
  const speech = smooth(0.02, 0.15, talk);
  const parted = lerp(pose.open, clamp(Math.max(open * 2.8, round > 0.55 ? 1 : 0), 0, 2), speech);
  const reach = clamp(Math.round(lerp(pose.reach, round > 0.55 ? 2 : wide > 0.5 ? 4 : 3, speech)), 1, 4);
  const teeth = Math.max(pose.teeth * (1 - speech), speech * (wide > 0.6 ? 1 : 0));
  const target = scratch.mouth.fill(0);
  const level = clamp(pose.mouthLvl, 0, 1) * (1 + 0.25 * open);
  const pulse = clamp(pose.pulse, 0, 1);
  const colGain = pulse > 0.02 ? (c) => 1 - pulse * 0.7 * (0.5 + 0.5 * Math.sin(t * 7 - c * 1.1)) : null;
  const lo = Math.floor(parted), part = parted - lo;
  mouthShape(target, pose.curve, pose.skew, lo, reach, teeth, level * (1 - part), colGain);
  if (part > 0.02) mouthShape(target, pose.curve, pose.skew, lo + 1, reach, teeth, level * part, colGain);

  // --- Pupils -----------------------------------------------------------------------
  for (let e = 0; e < 2; e++) {
    const p = scratch.pupil[e];
    for (let i = 0; i < PUPIL_COUNT; i++) {
      let v = 0;
      for (const name in SHAPES) v += pose[name] * SHAPES[name][i];
      // An electrode is on or off: it switches as one shape overtakes another,
      // so a passing emotion never leaves half-lit stubs.
      v = smooth(0.35, 0.65, v);
      // Thinking: a lit electrode chases round the ring, the other way in the other eye.
      if (i < 8 && pose.pSpin > 0.01) v += pose.pSpin * (0.12 + 0.88 * Math.max(0, Math.cos(i * (Math.PI / 4) - (e ? -1 : 1) * t * 6.5)) ** 3);
      p[i] = clamp(v, 0, 1) * clamp(pose.eyeLvl, 0, 1.2);
    }
  }

  const out = scratch.out;
  if (sim) {
    if (dt < 0) {
      sim.mouth.set(target);
      sim.mouthHot.fill(0);
      for (let e = 0; e < 2; e++) {
        sim.pupil[e].set(scratch.pupil[e]);
        sim.pupilHot[e].fill(0);
      }
    } else {
      strike(sim.mouth, sim.mouthHot, target, dt);
      for (let e = 0; e < 2; e++) strike(sim.pupil[e], sim.pupilHot[e], scratch.pupil[e], dt);
    }
    out.mouth = sim.mouth;
    out.mouthHot = sim.mouthHot;
    out.pupil = sim.pupil;
    out.pupilHot = sim.pupilHot;
  } else {
    out.mouth = target;
    out.mouthHot = scratch.zeroMouth;
    out.pupil = scratch.pupil;
    out.pupilHot = [scratch.zeroPupil, scratch.zeroPupil];
  }
  // A channel moves through its spring, or straight to its target without one.
  const move = (key, want, omega, zeta) => (sim ? spring(sim, key, want, dt, omega, zeta) : want);

  // --- Head: the shared pose, taken in deliberate steps, plus the emotion's lean ----
  let yaw = HEAD_TURN * (st.yaw || 0), pitch = HEAD_TURN * (st.pitch || 0), roll = st.roll || 0;
  if (sim) {
    // It holds still until the pose has moved on by a few degrees.
    const band = lerp(0.05, 0.012, Math.max(hover, talk));
    const h = sim.hold;
    if (dt < 0 || Math.abs(yaw - h.yaw) > band || Math.abs(pitch - h.pitch) > band || Math.abs(roll - h.roll) > band) {
      h.yaw = yaw;
      h.pitch = pitch;
      h.roll = roll;
    }
    yaw = h.yaw;
    pitch = h.pitch;
    roll = h.roll;
  }
  out.head.yaw = move("yaw", yaw + pose.yaw, 9, 0.5);
  out.head.pitch = move("pitch", pitch + pose.pitch, 9, 0.5);
  out.head.roll = move("roll", roll + pose.roll, 7, 0.42);
  out.head.lift = move("lift", pose.lift, 11, 0.4);

  // --- Eyes --------------------------------------------------------------------------
  const wander = pose.pSpin * 0.5 * Math.sin(t * 0.6);
  for (let e = 0; e < 2; e++) {
    const eye = out.eyes[e], side = e ? "R" : "L";
    const lid = pose["lid" + side] * (1 - blink);
    // The two lids run at slightly different speeds, so they never move as one.
    eye.lid = move("lid" + side, lid, e ? 24 : 30, 0.6);
    eye.slant = move("slant" + side, pose["slant" + side], 14, 0.55);
    eye.gazeX = move("gx" + side, lerp(gazeX, pose.gazeX + wander, clamp(pose.gazeMix, 0, 1)), e ? 16 : 20, 0.75);
    eye.gazeY = move("gy" + side, lerp(gazeY, pose.gazeY, clamp(pose.gazeMix, 0, 1)), e ? 16 : 20, 0.75);
    eye.scale = move("scale" + side, pose.scale, 16, 0.5);
  }

  // --- Ears --------------------------------------------------------------------------
  const flicker = 1 - (0.1 + 0.15 * pose.hum) * (0.5 + 0.5 * Math.sin(t * 53) * Math.sin(t * 17.3));
  for (let e = 0; e < 2; e++) {
    const ear = out.ears[e], side = e ? "R" : "L", s = e ? 1 : -1;
    let tilt = pose["tilt" + side], swivel = pose["swiv" + side], extend = pose["ext" + side];
    // Thinking: they work slowly back and forth, out of step with each other.
    tilt += pose.art * 0.2 * Math.sin(t * 1.3 + e * 2.1);
    swivel += pose.art * 0.22 * Math.sin(t * 0.9 + 1 + e * 1.7);
    // Listening: both turn toward where the pointer is.
    swivel += w.listening * 0.3 * s * gazeX;
    tilt += w.listening * 0.1 * gazeY;
    // Gestures: an unhurried wag when amused, one ear twitching when sarcastic,
    // and now and then a perk for emphasis while speaking. Each is a single slow
    // move, so nothing trembles.
    tilt += pose.osc * 0.11 * Math.sin(t * 5 + e * Math.PI);
    if (e) tilt += pose.twitch * 0.26 * perk(t, 2.2, 0.45, 0.3);
    tilt += talk * 0.12 * perk(t, e ? 5.3 : 7.1, 0.7, e * 0.5);
    // Heavily damped: an ear arrives with one small overshoot and stops.
    tilt = move("tilt" + side, tilt, e ? 9 : 10.5, 0.72);
    swivel = move("swiv" + side, swivel, e ? 8 : 9, 0.75);
    extend = move("ext" + side, extend, 11, 0.72);
    ear.tilt = tilt;
    ear.swivel = swivel;
    ear.extend = extend;
    // The tubes pulse with the voice: one follows the jaw, the other the vowel.
    ear.glow = clamp((pose.glow + 0.55 * (e ? open : Math.max(wide, round) * talk) + 0.3 * startle) * flicker, 0.05, 1.5);
  }
  out.glow.eyes = clamp(pose.eyeLvl * (0.92 + 0.08 * flicker), 0, 1.2);
  out.glow.mouth = clamp(pose.mouthLvl, 0, 1);
  return out;
}
