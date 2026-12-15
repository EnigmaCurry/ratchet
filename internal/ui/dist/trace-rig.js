// TRACE's animation rig: turns the shared avatar render state into the
// position of every moving part of the head and the activity of its
// circuitry, with no drawing in it.
//
// traceChannels(state, sim) returns independent channels:
//
//   head     { yaw, pitch, roll }
//   eyes[]   { gazeX, gazeY, lid, aperture }    lid 0 shut .. 1.1 wide; aperture
//                                               scales the pupil
//   brows[]  { raise, tilt }                    tilt > 0 lowers the inner end
//   mouth    { jaw, cornerL, cornerR, width, press }
//                                               jaw 0..1; corners -1..1 (up);
//                                               width < 0 rounds, > 0 widens
//   ears[]   { tilt, swivel, extend }           tilt > 0 perks, swivel > 0 turns forward
//   circuit  four numbers per signal group (GROUP_* below): how many pulses
//            have gone by, pulses per unit length, brightness, and the share
//            of pulses that are lit
//   burst    0..1, a synchronised flash across every board
//   led, ledHue   brightness and colour (HUE_*) of each diagnostic LED (LED_*)
//   iris     { outer, inner } ring brightness
//
// Index 0 is the part on the viewer's left.
//
// Layers, all running at once: an emotion pose (several can mix), speech
// visemes on the jaw and lips, the blink, the tracked gaze, the shared head
// pose, and the circuit mode that goes with what it is doing.
//
// The emotion comes from what the avatar is doing, or state.emotion (a name
// from EMOTIONS, with state.intensity 0..1) sets it directly; that is the only
// way to reach "error", which nothing in the app reports yet.
//
// `sim`, from createTraceSim(), gives the parts weight (damped springs), keeps
// the signals flowing smoothly when their speed changes, powers the boards up
// in sequence when the head first appears, and lets it doze off. Without it
// (thumbnails) every channel is exactly its target.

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

const HEAD_TURN = 1.1; // how much of the shared head pose the head takes

// ---------------------------------------------------------------------------
// Circuitry
// ---------------------------------------------------------------------------

// Signal groups: sets of traces that carry pulses together.
export const GROUP_BUS = 0; // long runs between the boards
export const GROUP_EARS = 1; // from the fins in to the head
export const GROUP_CPU = 2; // branching runs across the processor boards
export const GROUP_MEMORY = 3; // along the memory bank
export const GROUP_JAW = 4; // down the face to the jaw and audio circuitry
export const GROUP_LOOPS = 5; // closed loops round the processors
export const GROUP_TORSO = 6;
export const GROUPS = 7;

// What each group does in each mode: [brightness, speed, spacing between
// pulses, share of pulses lit]. A missing group is dark.
const MODES = {
  idle: { [GROUP_BUS]: [0.8, 0.45, 1.8, 0.4], [GROUP_CPU]: [0.25, 0.45, 1.5, 0.2], [GROUP_TORSO]: [0.5, 0.4, 1.6, 0.3] },
  listening: { [GROUP_EARS]: [1, 1.3, 0.5, 0.9], [GROUP_BUS]: [0.3, 0.5, 1.6, 0.3], [GROUP_CPU]: [0.2, 0.6, 1.2, 0.2] },
  thinking: { [GROUP_CPU]: [1, 1.7, 0.45, 0.85], [GROUP_BUS]: [0.7, 1.2, 0.8, 0.7], [GROUP_MEMORY]: [0.5, 1.0, 0.9, 0.5], [GROUP_TORSO]: [0.8, 1.2, 0.6, 0.7] },
  speaking: { [GROUP_JAW]: [1, 1.5, 0.42, 0.8], [GROUP_BUS]: [0.3, 0.6, 1.4, 0.3], [GROUP_CPU]: [0.3, 0.8, 1.0, 0.3], [GROUP_TORSO]: [0.6, 1.0, 0.7, 0.5] },
  remembering: { [GROUP_MEMORY]: [1, 0.8, 2.4, 1], [GROUP_BUS]: [0.2, 0.4, 1.8, 0.3] },
  excited: Object.fromEntries(Array.from({ length: GROUPS }, (_, g) => [g, [1, 3, 0.7, 1]])),
  confused: { [GROUP_LOOPS]: [1, 0.9, 0.5, 1], [GROUP_BUS]: [0.2, 0.4, 1.8, 0.3] },
  error: {},
  sleeping: { [GROUP_BUS]: [0.3, 0.22, 3, 0.2] },
};
// Startup: the point in the power-up at which each group comes alive.
const POWER_ON = [0.4, 0.55, 0.7, 0.85, 0.25, 0.7, 0.1];

// Diagnostic LEDs.
export const LED_ACTIVITY = 0; // three amber, processor board
export const LED_STATUS = 3; // green when well, red on error
export const LED_HEART = 4; // heartbeat
export const LED_BUS = 5;
export const LED_AUDIO = 6; // amber, follows the voice
export const LED_INPUT = 7; // green while listening
export const LED_EAR = 8; // four up each fin: left 8..11, right 12..15
export const LED_TORSO = 16; // two amber
export const LED_MEMORY = 18; // one per memory chip, 18..21
export const LED_STANDBY = 22;
export const LED_COUNT = 23;
export const HUE_GREEN = 0, HUE_AMBER = 1, HUE_RED = 2, HUE_TEAL = 3;
const LED_HUES = [1, 1, 1, 0, 0, 0, 1, 0, 0, 0, 0, 0, 0, 0, 0, 0, 1, 1, 3, 3, 3, 3, 1];

// ---------------------------------------------------------------------------
// Emotions: each is the pose it moves the neutral face toward. Keys left out
// stay neutral. `circuit` names the mode of the circuitry that goes with it.
// ---------------------------------------------------------------------------

const NEUTRAL = {
  lidL: 0.75, lidR: 0.73, apert: 1, glow: 0.8,
  browRL: 0, browRR: 0, browTL: 0, browTR: 0, // raise and tilt
  gazeX: 0, gazeY: 0, gazeMix: 0, shift: 0, // shift: the gaze darts from side to side
  jaw: 0.03, cornL: 0.1, cornR: 0.1, width: 0, press: 0,
  tiltL: 0, tiltR: 0, swivL: 0, swivR: 0, extL: 0, extR: 0, twitch: 0,
  yaw: 0, pitch: 0, roll: 0,
};
const KEYS = Object.keys(NEUTRAL);

export const EMOTIONS = {
  curious: { lidL: 0.95, lidR: 1, apert: 1.3, browRR: 0.85, browTR: -0.2, browRL: 0.1, jaw: 0.22, tiltL: 0.32, tiltR: 0.36, swivL: 0.35, swivR: 0.35, roll: 0.1, circuit: "listening" },
  analytical: { lidL: 0.55, lidR: 0.52, apert: 0.78, browRL: -0.4, browRR: -0.4, browTL: 0.15, browTR: 0.15, cornL: 0, cornR: 0, press: 0.2, circuit: "remembering" },
  amused: { lidL: 0.55, lidR: 0.72, browRR: 0.3, cornL: 0.25, cornR: 0.95, width: 0.3, jaw: 0.08, twitch: 1, roll: 0.05, circuit: "idle" },
  surprised: { lidL: 1.1, lidR: 1.1, apert: 1.45, browRL: 1, browRR: 1, jaw: 0.8, width: -0.3, extL: 0.13, extR: 0.13, tiltL: 0.3, tiltR: 0.3, pitch: -0.04, glow: 1, circuit: "excited" },
  skeptical: { lidL: 0.7, lidR: 0.6, browRL: 1, browTL: -0.15, browRR: -0.3, browTR: 0.25, press: 0.8, width: -0.2, cornL: 0, cornR: -0.1, tiltL: 0.3, tiltR: -0.2, yaw: -0.08, circuit: "idle" },
  determined: { lidL: 0.7, lidR: 0.7, apert: 0.7, browRL: -0.3, browRR: -0.3, browTL: 0.42, browTR: 0.42, press: 0.5, cornL: -0.1, cornR: -0.1, extL: -0.06, extR: -0.06, swivL: -0.2, swivR: -0.2, pitch: 0.04, circuit: "thinking" },
  confused: { browRL: 0.65, browTL: -0.2, browRR: -0.2, browTR: 0.3, shift: 1, cornL: -0.4, cornR: 0.3, jaw: 0.1, tiltL: 0.35, tiltR: -0.35, roll: -0.1, circuit: "confused" },
  listening: { lidL: 0.96, lidR: 0.94, apert: 1.15, browRL: 0.2, browRR: 0.25, swivL: 0.4, swivR: 0.4, tiltL: 0.15, tiltR: 0.15, pitch: 0.03, circuit: "listening" },
  thinking: { lidL: 0.76, lidR: 0.7, apert: 0.85, browRL: 0.1, browRR: 0.45, browTR: -0.1, gazeX: 0.5, gazeY: 0.7, gazeMix: 0.85, press: 0.25, pitch: -0.04, circuit: "thinking" },
  speaking: { lidL: 0.8, lidR: 0.78, circuit: "speaking" },
  sleeping: { lidL: 0.1, lidR: 0.06, apert: 0.6, glow: 0.25, browRL: -0.35, browRR: -0.3, cornL: 0, cornR: 0, tiltL: -0.55, tiltR: -0.5, pitch: 0.1, roll: 0.04, circuit: "sleeping" },
  // Circuit states with barely a face of their own.
  remembering: { gazeX: -0.4, gazeY: 0.5, gazeMix: 0.8, lidL: 0.7, lidR: 0.68, circuit: "remembering" },
  excited: { lidL: 1.05, lidR: 1.05, apert: 1.3, browRL: 0.6, browRR: 0.6, cornL: 0.7, cornR: 0.7, jaw: 0.3, tiltL: 0.3, tiltR: 0.3, glow: 1, circuit: "excited" },
  error: { lidL: 0.6, lidR: 0.9, browRL: -0.3, browTL: -0.3, browRR: 0.5, cornL: -0.5, cornR: -0.3, tiltL: -0.3, tiltR: 0.1, glow: 0.4, circuit: "error" },
};

// Left alone, it works through these moods, one every MOOD_EVERY seconds.
const MOODS = ["curious", "analytical", "amused", "skeptical", "determined", "confused"];
const MOOD_FIRST = 6; // seconds on the clock at the first mood
const MOOD_EVERY = 11;
const MOOD_LEN = 4.5;
// And every NAP_EVERY seconds without company it dozes for NAP_LEN.
const NAP_EVERY = 100;
const NAP_LEN = 18;
const STARTUP_LEN = 2.6; // seconds for the boards to power up in sequence

// One smooth move lasting `len` seconds, once every `period` seconds.
function perk(t, period, len, seed) {
  const ph = ((((t / period + seed) % 1) + 1) % 1) * period;
  return ph < len ? Math.sin((ph / len) * Math.PI) ** 2 : 0;
}

// ---------------------------------------------------------------------------
// The weight of the parts
// ---------------------------------------------------------------------------

export function createTraceSim() {
  return { lastT: null, x: {}, v: {}, hold: { yaw: 0, pitch: 0, roll: 0 }, idleSince: 0, asleep: 0, wake: 0, power: 0, phase: new Float32Array(GROUPS) };
}

// A damped spring toward `target`: `omega` is its speed, `zeta` < 1 overshoots.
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

// ---------------------------------------------------------------------------
// Channels
// ---------------------------------------------------------------------------

const out = {
  head: { yaw: 0, pitch: 0, roll: 0 },
  eyes: [{ gazeX: 0, gazeY: 0, lid: 1, aperture: 1 }, { gazeX: 0, gazeY: 0, lid: 1, aperture: 1 }],
  brows: [{ raise: 0, tilt: 0 }, { raise: 0, tilt: 0 }],
  mouth: { jaw: 0, cornerL: 0, cornerR: 0, width: 0, press: 0 },
  ears: [{ tilt: 0, swivel: 0, extend: 0 }, { tilt: 0, swivel: 0, extend: 0 }],
  circuit: new Float32Array(GROUPS * 4),
  burst: 0,
  led: new Float32Array(LED_COUNT),
  ledHue: new Float32Array(LED_COUNT),
  iris: { outer: 1, inner: 1 },
  weights: {},
  modes: {},
};
const pose = {};

// state: { t, compact, open, wide, round, blinkSmooth, browSmooth, gazeSmoothX,
//          gazeSmoothY, yaw, pitch, roll, talk, busy, hover, emotion, intensity }
export function traceChannels(state, sim) {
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
    if (dt < 0 || dt > 0.5) dt = -1; // a jump in the clock: start again from cold
    sim.lastT = t;
  }

  // --- How much of each emotion ------------------------------------------------
  const w = out.weights;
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
      w.sleeping = sim.asleep;
      w.surprised = Math.max(w.surprised, sim.wake);
    }
    if (!st.compact) {
      const turn = Math.floor((t - MOOD_FIRST) / MOOD_EVERY);
      const u = t - MOOD_FIRST - turn * MOOD_EVERY;
      if (turn >= 0 && u < MOOD_LEN) w[MOODS[turn % MOODS.length]] += alone * (1 - w.sleeping) * smooth(0, 0.3, u) * smooth(MOOD_LEN, MOOD_LEN - 0.4, u);
    }
  }

  // --- The pose and the circuit mode they add up to -----------------------------
  const modes = out.modes;
  for (const name in MODES) modes[name] = 0;
  for (const name in EMOTIONS) if (w[name] > 0) modes[EMOTIONS[name].circuit] += w[name];
  let claimed = 0;
  for (const name in MODES) if (name !== "idle") claimed += modes[name];
  if (claimed > 1) for (const name in MODES) modes[name] /= claimed;
  modes.idle = Math.max(0, 1 - claimed);
  for (const key of KEYS) {
    let val = NEUTRAL[key];
    for (const name in EMOTIONS) {
      const target = EMOTIONS[name][key];
      if (target != null && w[name] > 0) val += w[name] * (target - NEUTRAL[key]);
    }
    pose[key] = val;
  }
  const move = (key, want, omega, zeta) => (sim ? spring(sim, key, want, dt, omega, zeta) : want);

  // --- Startup: the boards power up one after another -----------------------------
  let power = 1;
  if (sim) {
    sim.power = dt < 0 ? 0 : Math.min(1, sim.power + dt / STARTUP_LEN);
    power = sim.power;
  }

  // --- Head: the shared pose, taken in deliberate steps, plus the emotion's lean ----
  let yaw = HEAD_TURN * (st.yaw || 0), pitch = HEAD_TURN * (st.pitch || 0), roll = st.roll || 0;
  if (sim) {
    const band = lerp(0.04, 0.012, Math.max(hover, talk));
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
  out.head.yaw = move("yaw", yaw + pose.yaw, 9, 0.62);
  out.head.pitch = move("pitch", pitch + pose.pitch, 9, 0.62);
  out.head.roll = move("roll", roll + pose.roll, 7, 0.6);

  // --- Eyes and brows ------------------------------------------------------------
  const dart = pose.shift * 0.6 * Math.sign(Math.sin(t * 2.4)); // confused: the gaze jumps from side to side
  for (let e = 0; e < 2; e++) {
    const eye = out.eyes[e], brow = out.brows[e], side = e ? "R" : "L";
    const mix = clamp(pose.gazeMix + pose.shift * 0.9, 0, 1);
    eye.lid = move("lid" + side, pose["lid" + side] * (1 - blink) * smooth(0, 0.5, power), e ? 24 : 30, 0.7);
    eye.gazeX = move("gx" + side, lerp(gazeX, pose.gazeX + dart, mix), e ? 16 : 20, 0.75);
    eye.gazeY = move("gy" + side, lerp(gazeY, pose.gazeY, mix), e ? 16 : 20, 0.75);
    // The iris opens for interest and surprise, and tightens a little under a loud voice.
    eye.aperture = move("ap" + side, clamp(pose.apert - 0.12 * open, 0.5, 1.5), 12, 0.6);
    brow.raise = move("br" + side, pose["browR" + side] + 0.25 * startle * talk, e ? 13 : 15, 0.65);
    brow.tilt = move("bt" + side, pose["browT" + side], 12, 0.7);
  }
  out.iris.outer = clamp(pose.glow * (0.9 + 0.2 * startle), 0, 1.3) * smooth(0.2, 0.6, power);
  out.iris.inner = clamp(pose.glow * (0.7 + 0.5 * Math.max(busy, hover)), 0, 1.3) * smooth(0.3, 0.7, power);

  // --- Mouth: the emotion's shape, with the visemes working the jaw and corners ---
  const speech = smooth(0.02, 0.15, talk);
  const m = out.mouth;
  m.jaw = move("jaw", clamp(lerp(pose.jaw, 0.06 + 0.95 * open, speech), 0, 1), 30, 0.7);
  m.width = move("mw", clamp(pose.width + speech * (0.8 * wide - 1.0 * round), -1, 1), 22, 0.7);
  m.press = move("mp", clamp(pose.press * (1 - speech), 0, 1), 14, 0.7);
  const lift = speech * (0.25 * wide - 0.2 * round);
  m.cornerL = move("cl", clamp(pose.cornL + lift, -1, 1), 16, 0.7);
  m.cornerR = move("cr", clamp(pose.cornR + lift, -1, 1), 14, 0.7);

  // --- Ears ------------------------------------------------------------------------
  for (let e = 0; e < 2; e++) {
    const ear = out.ears[e], side = e ? "R" : "L", s = e ? 1 : -1;
    let tilt = pose["tilt" + side], swivel = pose["swiv" + side];
    swivel += w.listening * 0.3 * s * gazeX; // both turn toward the pointer
    tilt += w.listening * 0.1 * gazeY;
    tilt += w.thinking * 0.12 * Math.sin(t * 1.1 + e * 2.1);
    if (e) tilt += pose.twitch * 0.2 * perk(t, 2.4, 0.5, 0.3);
    tilt += talk * 0.05 * Math.sin(t * 2.2 + e * Math.PI); // a slow sway while speaking
    ear.tilt = move("tilt" + side, tilt, e ? 9 : 10.5, 0.72);
    ear.swivel = move("swiv" + side, swivel, e ? 8 : 9, 0.75);
    ear.extend = move("ext" + side, pose["ext" + side], 11, 0.72);
  }

  // --- Circuitry ---------------------------------------------------------------------
  const voice = 0.55 + 0.9 * open;
  for (let g = 0; g < GROUPS; g++) {
    let level = 0, speed = 0, spacing = 0, share = 0;
    for (const name in MODES) {
      const p = MODES[name][g], k = modes[name];
      if (!p || k <= 0) continue;
      level += k * p[0];
      speed += k * p[0] * p[1];
      spacing += k * p[0] * p[2];
      share += k * p[0] * p[3];
    }
    if (level > 1e-4) {
      speed /= level;
      spacing /= level;
      share /= level;
    } else {
      speed = 0.5;
      spacing = 1;
    }
    if (g === GROUP_JAW) level *= lerp(1, voice, modes.speaking); // the voice drives the audio lines
    const on = smooth(POWER_ON[g], POWER_ON[g] + 0.1, power);
    // A group flashes as it comes alive.
    level = level * on + 1.2 * Math.max(0, 1 - Math.abs(power - POWER_ON[g] - 0.05) / 0.06) * (power < 1 ? 1 : 0);
    // Count pulses rather than distance, so a change of spacing never makes the
    // pattern jump; wrapped to keep the numbers small for the shader.
    const density = 1 / Math.max(0.1, spacing);
    let phase = (t * speed * density) % 64;
    if (sim) {
      if (dt > 0) sim.phase[g] = (sim.phase[g] + speed * density * dt) % 64;
      phase = sim.phase[g];
    }
    out.circuit[g * 4] = phase;
    out.circuit[g * 4 + 1] = density;
    out.circuit[g * 4 + 2] = level;
    out.circuit[g * 4 + 3] = power < 1 ? Math.max(share, 0.9 * (1 - on) + share * on) : share;
  }
  out.burst = modes.excited * (0.5 + 0.5 * Math.sign(Math.sin(t * 26)));

  // --- Diagnostic LEDs -------------------------------------------------------------------
  const led = out.led, hue = out.ledHue;
  const tick = (rate, i) => hash(Math.floor(t * rate) * 1.7 + i * 9.1); // a new random value `rate` times a second
  const awake = 1 - modes.sleeping, ok = awake * (1 - modes.error);
  for (let i = 0; i < LED_COUNT; i++) hue[i] = LED_HUES[i];
  for (let i = 0; i < 3; i++) {
    const rate = lerp(1.5, 12, modes.thinking);
    led[LED_ACTIVITY + i] = ok * (tick(rate, i) > lerp(0.7, 0.4, modes.thinking) ? 1 : 0.06) + modes.error * (i === 1 ? 0.9 : 0);
  }
  led[LED_STATUS] = ok * 0.7 + modes.error * (Math.sin(t * 16) > 0 ? 1.2 : 0.05);
  hue[LED_STATUS] = modes.error > 0.5 ? HUE_RED : HUE_GREEN;
  led[LED_HEART] = ok * (((t % 1.6) < 0.12 ? 1 : 0.08) + 0);
  led[LED_BUS] = ok * (tick(4, 7) > 0.6 ? 0.8 : 0.1);
  led[LED_AUDIO] = ok * clamp(0.05 + modes.speaking * 1.6 * open, 0, 1.2);
  led[LED_INPUT] = ok * (0.06 + 0.9 * modes.listening);
  // The fins' LEDs are level meters: the voice when speaking, a sweep running in
  // toward the head when listening, a chase when thinking.
  for (let e = 0; e < 2; e++) {
    for (let i = 0; i < 4; i++) {
      const meter = modes.speaking * (open * 5.5 > i + 0.4 ? 1 : 0);
      const sweep = modes.listening * Math.max(0, Math.cos((3 - i) * 1.1 - t * 7 + e)) ** 4;
      const chase = modes.thinking * (Math.floor(t * 9 + e * 2) % 4 === i ? 1 : 0);
      led[LED_EAR + e * 4 + i] = ok * clamp(Math.max(meter, sweep, chase, i === 0 ? 0.35 : 0.05), 0, 1) + modes.error * (e === 0 && i === 3 ? 0.8 : 0);
      if (modes.error > 0.5) hue[LED_EAR + e * 4 + i] = HUE_AMBER;
    }
  }
  for (let i = 0; i < 2; i++) led[LED_TORSO + i] = ok * (tick(lerp(0.8, 5, modes.thinking), 20 + i) > 0.5 ? 0.9 : 0.1);
  // Remembering: the memory chips light one after another.
  for (let i = 0; i < 4; i++) {
    const seq = modes.remembering * (Math.floor(t * 3.3) % 4 === i ? 1 : 0.1);
    led[LED_MEMORY + i] = ok * clamp(Math.max(seq, modes.thinking * (tick(8, 30 + i) > 0.55 ? 0.9 : 0), 0.05), 0, 1);
  }
  led[LED_STANDBY] = modes.sleeping * (0.25 + 0.75 * Math.max(0, Math.sin(t * 1.4)) ** 2);
  // Excited: every LED blinks together.
  if (modes.excited > 0.01) for (let i = 0; i < LED_COUNT; i++) led[i] = lerp(led[i], out.burst > 0.5 ? 1.2 : 0.1, modes.excited);
  // Startup: each LED comes on in turn with a flash.
  if (power < 1) {
    for (let i = 0; i < LED_COUNT; i++) {
      const at = 0.1 + (0.8 * ((i * 7) % LED_COUNT)) / LED_COUNT;
      led[i] = power < at ? 0 : Math.max(led[i], 1.3 * Math.max(0, 1 - (power - at) / 0.08));
    }
  }
  return out;
}
