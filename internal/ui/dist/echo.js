// "echo" avatar head: ECHO, a disembodied holographic head that is never
// simply drawn but always being rebuilt from a stack of horizontal scan slices.
//
// The head is a height field (depth toward the viewer as a function of x and
// y) cut into slices. Each slice is one phosphor polyline following the face
// at that height, seen from slightly above so the lines sag over the nose and
// cheeks, with a faint arc behind it closing the slice into a plane. Slices
// are placed independently, which is where all of the character comes from:
//
//   idle      slices drift a few units and now and then one tears sideways,
//             splitting into its colour fringes before snapping back; a faint
//             refresh sweep runs down the head every few seconds; and every
//             GESTURE_EVERY seconds it plays the next of IDLE_GESTURES
//   speaking  the jaw, lips and mouth cavity follow the live visemes, and the
//             slices flicker with the voice
//   thinking  its eyes wander up and aside while it works through
//             THINK_GESTURES, a new one every THINK_LEN seconds
//   listening (pointer over the TV) the drift, tearing and gestures stop and
//             the eyes open and sharpen
//   surprised (a loud onset in speech) about half the slices jump out of
//             register
//   standby   left alone for STANDBY_AFTER seconds, the head breaks into flat
//             traces and collapses into one oscillating waveform (shutdown);
//             STANDBY_LEN seconds later, or as soon as anything happens, it is
//             rebuilt slice by slice from the chin up (startup)
// Startup also plays whenever the head first appears.
//
// avatar_config {"echoTheme": ...} picks the colours; see PALETTES.
//
// Like the oscilloscope and the Morse paddle this is a flat beam head: it only
// needs `R.beam([x0, y0], [x1, y1], [r, g, b], radius, gain)` in the 1400-unit
// beam space, so the WebGL phosphor renderer and the Canvas2D fallback share
// it. Thumbnails (state.compact) get a simpler, always-present head.

import { phosphorThemeId } from "./phosphor-themes.js";

const clamp = (x, a, b) => Math.min(b, Math.max(a, x));
const lerp = (a, b, f) => a + (b - a) * f;
const mix3 = (a, b, f) => [lerp(a[0], b[0], f), lerp(a[1], b[1], f), lerp(a[2], b[2], f)];
// Smooth 0..1 ramp between two edges (a may be above b).
const smooth = (a, b, x) => {
  const f = clamp((x - a) / (b - a), 0, 1);
  return f * f * (3 - 2 * f);
};
const bell = (d, s) => Math.exp(-(d * d) / (s * s));
// Stable 0..1 hash of a number.
const hash = (n) => {
  const s = Math.sin(n * 127.1 + 311.7) * 43758.5453;
  return s - Math.floor(s);
};

// main / pale: slice colours; hot: highlights; fringeA / fringeB: the colour
// fringes of a torn slice; scan: the thinking scan line.
const PALETTES = {
  cyan: { main: [0.2, 0.88, 1.0], pale: [0.4, 0.72, 1.0], hot: [0.92, 1.0, 1.0], fringeA: [1.0, 0.25, 0.6], fringeB: [0.25, 0.4, 1.0], scan: [1.0, 0.45, 0.92] },
  green: { main: [0.2, 1.0, 0.5], pale: [0.15, 0.82, 0.8], hot: [0.9, 1.0, 0.86], fringeA: [1.0, 0.9, 0.2], fringeB: [0.15, 0.45, 1.0], scan: [1.0, 0.45, 0.92] },
  amber: { main: [1.0, 0.62, 0.12], pale: [1.0, 0.42, 0.1], hot: [1.0, 0.95, 0.76], fringeA: [1.0, 0.15, 0.1], fringeB: [1.0, 0.9, 0.3], scan: [1.0, 0.95, 0.72] },
  greyscale: { main: [0.78, 0.82, 0.8], pale: [0.52, 0.55, 0.57], hot: [1.0, 1.0, 1.0], fringeA: [0.6, 0.6, 0.6], fringeB: [0.4, 0.4, 0.4], scan: [1.0, 1.0, 1.0] },
  purple: { main: [0.72, 0.38, 1.0], pale: [0.45, 0.45, 1.0], hot: [0.97, 0.86, 1.0], fringeA: [1.0, 0.3, 0.7], fringeB: [0.3, 0.5, 1.0], scan: [1.0, 0.6, 1.0] },
  crimson: { main: [1.0, 0.2, 0.25], pale: [1.0, 0.4, 0.2], hot: [1.0, 0.88, 0.82], fringeA: [1.0, 0.7, 0.2], fringeB: [0.7, 0.1, 0.5], scan: [1.0, 0.85, 0.7] },
};

const STANDBY_AFTER = 45; // seconds left alone before standby
const STANDBY_LEN = 12; // seconds spent as a waveform
const STARTUP_LEN = 2.4; // seconds to rebuild the head
const SHUTDOWN_LEN = 1.7; // seconds to collapse it
const SCAN_PERIOD = 1.7; // seconds per thinking scan
const THINK_LEN = 4.2; // seconds per thinking gesture
const GESTURE_FIRST = 6; // seconds on the clock at the first idle gesture
const GESTURE_EVERY = 9; // seconds between idle gestures
const REFRESH_EVERY = 7; // seconds between idle refresh sweeps
const REFRESH_LEN = 1.2;
const TILT = 0.26; // radians the head is seen from above
const TURN = 0.6; // how much of the shared head pose it takes: it stays nearly frontal

// ---------------------------------------------------------------------------
// The head. Units: half the width at the cheekbones is about 1; x right, y up,
// z toward the viewer.
// ---------------------------------------------------------------------------

const TOP = 1.38, CHIN = -1.38;
const SLICE_LO = -1.57, SLICE_HI = 1.38; // slices reach below the chin for the dropped jaw
const MOUTH_Y = -0.635;
const EYE_X = 0.4, EYE_Y = 0.27, EYE_HALF = 0.19;

function table(rows, y) {
  if (y <= rows[0][0]) return rows[0][1];
  for (let i = 1; i < rows.length; i++) {
    if (y <= rows[i][0]) {
      const a = rows[i - 1], b = rows[i];
      return lerp(a[1], b[1], (y - a[0]) / (b[0] - a[0]));
    }
  }
  return rows[rows.length - 1][1];
}

// Half-width of the head at each height: a round skull over an angular jaw.
const OUTLINE = [[-1.38, 0], [-1.33, 0.24], [-1.12, 0.45], [-0.76, 0.72], [-0.1, 0.93], [0.35, 0.92]];
function halfWidth(y) {
  if (y >= TOP || y <= CHIN) return 0;
  if (y > 0.35) return 0.92 * Math.sqrt(Math.max(0, 1 - ((y - 0.35) / 1.03) ** 2));
  return table(OUTLINE, y);
}

// Depth of the face down its centre line, without the nose.
const PROFILE = [[-1.38, 0], [-1.28, 0.52], [-1.1, 0.72], [-0.86, 0.66], [-0.64, 0.76], [-0.4, 0.73], [0.3, 0.7], [0.46, 0.79], [0.7, 0.72], [1.0, 0.6], [1.25, 0.36], [1.38, 0]];

function depth(x, y) {
  const w = halfWidth(y);
  if (w <= 0) return 0;
  const u = clamp(x / w, -1, 1), ax = Math.abs(x);
  let z = table(PROFILE, y) * Math.pow(1 - Math.pow(Math.abs(u), 2.4), 0.62);
  z += 0.05 * bell(y - 0.46, 0.07) * (1 - u * u); // brow ridge
  if (y < 0.4 && y > -0.45) {
    // Nose: a ridge that grows from the bridge to the tip, then tucks under.
    const k = clamp((0.32 - y) / 0.56, 0, 1);
    const h = (0.04 + 0.26 * Math.pow(k, 1.3)) * smooth(0.4, 0.3, y) * smooth(-0.4, -0.25, y);
    z += h * bell(x, lerp(0.075, 0.17, k));
    z += 0.05 * bell(ax - 0.14, 0.07) * bell(y + 0.3, 0.06);
  }
  z -= 0.12 * bell(ax - EYE_X, 0.23) * bell(y - 0.29, 0.13); // eye sockets
  z += 0.05 * bell(ax - EYE_X, 0.12) * bell(y - EYE_Y, 0.07); // eyeballs
  z += 0.07 * bell(ax - 0.6, 0.2) * bell(y + 0.08, 0.15); // cheekbones
  z -= 0.045 * bell(ax - 0.52, 0.18) * bell(y + 0.52, 0.2); // hollow cheeks
  z += 0.045 * bell(x, 0.3) * (bell(y + 0.575, 0.045) + bell(y + 0.7, 0.05)); // lips
  z += 0.05 * bell(x, 0.24) * bell(y + 1.12, 0.14); // chin
  return Math.max(z, 0);
}

// How deep the back of the head is at each height (no neck: the jaw is thin).
const backDepth = (y, w) => (0.14 + 0.78 * smooth(-1.1, -0.1, y)) * (w / 0.93);

// ---------------------------------------------------------------------------
// Gestures. Each one moves the slices for this frame through the context `c`:
// per slice, c.off (beam units sideways), c.yaw (radians), c.lift (head units
// up), c.gain and c.wide (multipliers, starting at 1) and c.hot (0..1 toward
// white); c.pose for the face; and c.extra for the overlays drawn afterwards.
// c.w runs 0..1 through the gesture, c.amt is how strongly to apply it, c.seed
// changes each time it comes round, and c.y(i) is the height of slice i.
// ---------------------------------------------------------------------------

const arc = (w) => Math.sin(Math.PI * clamp(w, 0, 1)); // out and back
const hold = (w) => smooth(0, 0.2, w) * smooth(1, 0.8, w); // out, stay, back

// A sideways wave runs down the stack.
function ripple(c) {
  const a = 30 * arc(c.w) * c.amt;
  for (let i = 0; i < c.N; i++) c.off[i] += a * Math.sin(i * 0.5 - c.w * 15);
}

// A curious tilt of the head, brows up.
function tilt(c) {
  const e = hold(c.w) * c.amt, side = c.seed % 2 ? 1 : -1;
  c.pose.roll += 0.13 * e * side;
  c.pose.brow += 0.5 * e;
  c.pose.lid += 0.18 * e;
  c.pose.gazeX = 0.35 * side;
  c.pose.gazeY = 0.1;
  c.pose.gazeMix = Math.max(c.pose.gazeMix, e);
}

// Three slices slide right out of the stack, one after another, and back in.
function pull(c) {
  for (let q = 0; q < 3; q++) {
    const j = 4 + Math.floor(hash(c.seed * 3.1 + q * 5.7) * (c.N - 8));
    const wq = (c.w - q * 0.28) / 0.44;
    if (wq <= 0 || wq >= 1) continue;
    const out = Math.sqrt(arc(wq)) * c.amt;
    c.off[j] += (q % 2 ? -300 : 300) * out;
    c.gain[j] += 1.2 * out;
    c.hot[j] += out;
  }
}

// The head flashes and two outlines of it spread outward and fade: an echo.
function ping(c) {
  c.extra.ping = c.w;
  c.extra.pingAmt = c.amt;
  const flash = bell(c.w - 0.06, 0.07) * c.amt;
  for (let i = 0; i < c.N; i++) {
    c.gain[i] += 0.6 * flash;
    c.hot[i] += 0.5 * flash;
  }
}

// A double take: it looks one way and then the other, the turn starting at
// the chin and wringing up through the slices.
function twist(c) {
  const e = arc(c.w) * c.amt;
  for (let i = 0; i < c.N; i++) c.yaw[i] += 0.5 * e * Math.sin(2 * Math.PI * (c.w - (0.3 * i) / c.N));
  c.pose.gazeX = 0.8 * Math.sin(2 * Math.PI * (c.w - 0.05));
  c.pose.gazeY = 0;
  c.pose.gazeMix = Math.max(c.pose.gazeMix, e);
}

// A gap travels down the head, and the slices are laid back in behind it.
function rescan(c) {
  const pos = lerp(c.N + 2, -14, c.w);
  for (let i = 0; i < c.N; i++) {
    const d = i - pos;
    if (d >= 0 && d < 4) c.gain[i] *= 1 - c.amt;
    else if (d >= 4 && d < 14) {
      const glow = Math.exp(-(d - 4) * 0.5) * c.amt;
      c.gain[i] += 1.5 * glow;
      c.hot[i] += glow;
      c.off[i] += (hash(i * 4.4 + c.seed) - 0.5) * 150 * Math.exp(-(d - 4) * 0.8) * c.amt;
    }
  }
}

// Odd and even slices part to either side, showing it is two interlaced fields.
function interlace(c) {
  const a = 44 * hold(c.w) * c.amt;
  for (let i = 0; i < c.N; i++) c.off[i] += i % 2 ? a : -a;
}

// The stack stretches apart like a bellows, widening the gaps.
function bellows(c) {
  const e = arc(c.w) * c.amt;
  for (let i = 0; i < c.N; i++) {
    c.lift[i] += c.y(i) * 0.15 * e;
    c.gain[i] += 0.3 * e;
  }
}

// Vertical hold slips: the picture rolls once down through the frame.
function holdSlip(c) {
  if (c.amt < 0.5) return;
  const span = SLICE_HI - SLICE_LO, r = span * smooth(0, 1, c.w);
  for (let i = 0; i < c.N; i++) {
    c.lift[i] += c.y(i) - r < SLICE_LO ? span - r : -r;
    c.gain[i] *= 1 - 0.3 * arc(c.w);
  }
}

// [gesture, seconds], played in this order.
const IDLE_GESTURES = [[ripple, 2.6], [tilt, 3.2], [pull, 3.4], [ping, 2.4], [twist, 3.2], [rescan, 2.6], [interlace, 2.2], [bellows, 3.0], [holdSlip, 1.1]];

// A bright scan line climbs the head, swelling each slice it passes.
function scan(c) {
  const y0 = lerp(-1.5, 1.45, (c.t / SCAN_PERIOD) % 1);
  c.extra.scan = c.amt;
  c.extra.scanY = y0;
  for (let i = 0; i < c.N; i++) {
    const g = bell(c.y(i) - y0, 0.11) * c.amt;
    c.gain[i] += 1.4 * g;
    c.wide[i] += 0.05 * g;
    c.hot[i] += g;
  }
}

// A binary search through the slices: a marker halves its way to one slice,
// which lights up when found, and then starts again.
function search(c) {
  const stepLen = 0.2, steps = 7, len = steps * stepLen + 0.6;
  const n = Math.floor(c.t / len), u = c.t - n * len;
  const target = 3 + Math.floor(hash(n * 7.3) * (c.N - 6));
  let lo = 0, hi = c.N - 1, mid = (lo + hi) >> 1;
  for (let k = Math.min(steps, Math.floor(u / stepLen)); k > 0 && lo < hi; k--) {
    if (mid < target) lo = mid + 1;
    else hi = mid;
    mid = (lo + hi) >> 1;
  }
  const found = lo >= hi;
  for (let i = 0; i < c.N; i++) c.gain[i] *= 1 - 0.35 * c.amt;
  c.gain[mid] += (found ? 2.4 : 1.5) * c.amt;
  c.hot[mid] += c.amt;
  if (found) c.wide[mid] += 0.08 * c.amt * (0.6 + 0.4 * Math.sin(c.t * 20));
  c.extra.cursor = mid;
  c.extra.cursorAmt = c.amt;
}

// The stack winds into a turning corkscrew.
function helix(c) {
  for (let i = 0; i < c.N; i++) {
    const s = Math.sin(i * 0.32 - c.t * 3.4);
    c.yaw[i] += 0.45 * c.amt * s;
    c.gain[i] += 0.3 * c.amt * Math.max(0, s);
  }
}

// An upright scan line sweeps from side to side, lighting the face where it crosses.
function column(c) {
  c.extra.col = c.amt;
  c.extra.colX = 1.05 * Math.sin(c.t * 2.6);
}

// Slices pump in and out in width like the bars of a spectrum analyser.
function equaliser(c) {
  for (let i = 0; i < c.N; i++) {
    const n = Math.sin(c.t * 7.1 + i * 1.9) * Math.sin(c.t * 3.3 + i * 0.7);
    c.wide[i] += 0.2 * c.amt * n;
    c.gain[i] += 0.5 * c.amt * Math.max(0, n);
    c.hot[i] += 0.4 * c.amt * Math.max(0, n);
  }
}

// A band of parted slices shuttles up the head, over and over.
function shuttle(c) {
  for (let i = 0; i < c.N; i++) {
    const ph = (((i / c.N - c.t * 0.5) % 1) + 1) % 1;
    const b = bell(ph - 0.5, 0.13) * c.amt;
    c.off[i] += (i % 2 ? 42 : -42) * b;
    c.gain[i] += 0.8 * b;
    c.hot[i] += 0.6 * b;
  }
}

const THINK_GESTURES = [scan, search, helix, column, equaliser, shuttle];

// ---------------------------------------------------------------------------
// Standby: remembers how present the full-size head is, between frames
// ---------------------------------------------------------------------------

const live = { p: 0, rising: true, lastT: -1, idleSince: 0 };

function stepPresence(t, active) {
  const dt = t - live.lastT;
  let step = clamp(dt, 0, 0.1);
  if (live.lastT < 0 || dt < 0 || dt > 0.6) {
    // The head has just appeared (or come back): start it up from nothing.
    live.p = 0;
    live.rising = true;
    live.idleSince = t;
    step = 0;
  }
  live.lastT = t;
  if (active) live.idleSince = t;
  const idle = t - live.idleSince;
  const standby = idle > STANDBY_AFTER && (idle - STANDBY_AFTER) % (STANDBY_AFTER + STANDBY_LEN) < STANDBY_LEN;
  if (!standby && live.p < 1) {
    live.rising = true;
    live.p = Math.min(1, live.p + (step / STARTUP_LEN) * (active ? 1.6 : 1));
  } else if (standby && live.p > 0) {
    live.rising = false;
    live.p = Math.max(0, live.p - step / SHUTDOWN_LEN);
  }
  return live;
}

// ---------------------------------------------------------------------------
// Entry point
// ---------------------------------------------------------------------------

// state: { t, compact, open, wide, round, browSmooth, blinkSmooth, gazeSmoothX,
//          gazeSmoothY, yaw, pitch, roll, talk, busy, hover, avatarConfig }
export function emitEcho(R, state) {
  const st = state || {};
  const compact = !!st.compact;
  const t = st.t || 0;
  const open = clamp(st.open || 0, 0, 1);
  const wide = clamp(st.wide || 0, 0, 1);
  const round = clamp(st.round || 0, 0, 1);
  const talk = clamp(st.talk != null ? st.talk : open * 4, 0, 1);
  const busy = clamp(st.busy || 0, 0, 1);
  const hover = clamp(st.hover || 0, 0, 1);
  const surprise = clamp(st.browSmooth || 0, 0, 1);
  const blink = clamp(st.blinkSmooth != null ? st.blinkSmooth : st.blink ? 1 : 0, 0, 1);
  const gazeX = clamp(st.gazeSmoothX || 0, -1, 1);
  const gazeY = clamp(st.gazeSmoothY || 0, -1, 1); // positive looks up
  const pal = PALETTES[phosphorThemeId(st.avatarConfig, "echo")] || PALETTES.cyan;

  const CX = 640, CY = compact ? 366 : 650, S = compact ? 268 : 410;
  const N = compact ? 18 : 46; // slices
  const M = compact ? 16 : 32; // segments across a slice (even)
  const lineR = compact ? 3.2 : 1.9, featR = compact ? 3.6 : 2.3;
  const calm = 1 - 0.9 * hover;
  const flicker = 0.95 + 0.05 * Math.sin(t * 23);

  // --- Presence: 1 is the whole head, 0 the standby waveform ----------------
  let p = 1, rising = true;
  if (!compact) ({ p, rising } = stepPresence(t, talk > 0.05 || busy > 0.05 || hover > 0.05));
  let zScale = 1, yScale = 1, fade = 1, featFade = 1, wave = 0, scatter = 0, dropout = 0;
  const front = p * (N + 7); // startup: slices below this index exist
  if (p < 1 && rising) {
    wave = clamp(1 - p * 3, 0, 1);
  } else if (p < 1) {
    const q = 1 - p;
    scatter = smooth(0, 0.45, q);
    zScale = 1 - scatter; // slices flatten into straight traces,
    yScale = 1 - smooth(0.5, 1, q); // then fall into the centre line
    fade = 1 - smooth(0.7, 1, q);
    featFade = 1 - smooth(0, 0.22, q);
    dropout = (q - 0.2) * 1.1;
    wave = smooth(0.6, 1, q);
  }

  // --- Gestures -----------------------------------------------------------------
  const sliceY = (i) => lerp(SLICE_LO, SLICE_HI, (i + 0.5) / N);
  const fx = {
    N, t, y: sliceY, w: 0, amt: 0, seed: 0,
    off: new Float32Array(N), yaw: new Float32Array(N), lift: new Float32Array(N),
    gain: new Float32Array(N).fill(1), wide: new Float32Array(N).fill(1), hot: new Float32Array(N),
    pose: { roll: 0, brow: 0, lid: 0, gazeX: 0, gazeY: 0, gazeMix: 0 },
    extra: { scan: 0, scanY: 0, col: 0, colX: 0, cursor: -1, cursorAmt: 0, ping: -1, pingAmt: 0 },
  };
  if (compact) {
    if (busy > 0.03) {
      fx.amt = busy;
      scan(fx);
    }
  } else if (p >= 1) {
    if (busy > 0.03) {
      const n = Math.floor(t / THINK_LEN), u = t - n * THINK_LEN;
      fx.w = u / THINK_LEN;
      fx.seed = n;
      fx.amt = busy * smooth(0, 0.3, u) * smooth(THINK_LEN, THINK_LEN - 0.3, u);
      fx.pose.gazeX = 0.75 * Math.sin(t * 0.7);
      fx.pose.gazeY = 0.55 + 0.2 * Math.sin(t * 1.3);
      fx.pose.gazeMix = 0.8 * busy;
      THINK_GESTURES[n % THINK_GESTURES.length](fx);
    }
    const idle = (1 - hover) * (1 - busy) * (1 - talk);
    const turn = Math.floor((t - GESTURE_FIRST) / GESTURE_EVERY);
    if (turn >= 0 && idle > 0.05) {
      const [gesture, len] = IDLE_GESTURES[turn % IDLE_GESTURES.length];
      const u = t - GESTURE_FIRST - turn * GESTURE_EVERY;
      if (u < len) {
        fx.w = u / len;
        fx.seed = turn;
        fx.amt = idle;
        gesture(fx);
      }
    }
  }
  const pose = fx.pose, extra = fx.extra;
  const lookX = lerp(gazeX, pose.gazeX, pose.gazeMix), lookY = lerp(gazeY, pose.gazeY, pose.gazeMix);

  // --- Projection: orthographic, from slightly above ------------------------
  const yaw = TURN * (st.yaw || 0), tilt = TILT + TURN * (st.pitch || 0), roll = (st.roll || 0) + pose.roll;
  const cy = Math.cos(yaw), sy = Math.sin(yaw), ct = Math.cos(tilt), sT = Math.sin(tilt), cr = Math.cos(roll), sr = Math.sin(roll);
  const projAt = (x, y, z, c, s) => {
    const zz = (z - 0.3) * zScale;
    const x1 = x * c + zz * s;
    const y1 = (y * ct - (zz * c - x * s) * sT) * yScale;
    return [CX + S * (x1 * cr - y1 * sr), CY - S * (x1 * sr + y1 * cr)];
  };
  // Each slice can be turned and lifted on its own.
  const cyA = new Float32Array(N), syA = new Float32Array(N);
  for (let i = 0; i < N; i++) {
    cyA[i] = Math.cos(yaw + fx.yaw[i]);
    syA[i] = Math.sin(yaw + fx.yaw[i]);
  }
  const proj = (x, y, z, i) => projAt(x, y + fx.lift[i], z, cyA[i], syA[i]);

  // --- Mouth and eyes, in head units ----------------------------------------
  const op = Math.max(0, open - 0.03);
  const drop = 0.17 * op; // the jaw drops this far
  const warp = (y) => (y < -0.62 ? y + drop * smooth(-0.62, -1.0, y) : y);
  const mouthW = 0.29 + 0.07 * wide - 0.11 * round;
  const lipMid = (x) => MOUTH_Y + 0.012 * (x / mouthW) ** 2;
  const lipUp = (x) => lipMid(x) + (0.004 + 0.035 * op) * (1 - (x / mouthW) ** 2);
  const lipDown = (x) => lipMid(x) - (0.004 + 0.21 * op) * (1 - (x / mouthW) ** 2);
  const inMouth = (x, y) => op > 0.05 && Math.abs(x) < mouthW && y < lipUp(x) - 0.004 && y > lipDown(x) + 0.004;
  const eyeOpen = clamp((1 - blink) * (1 + 0.16 * hover + 0.3 * surprise - 0.12 * busy + pose.lid), 0, 1.4);
  const lidUp = (dx) => EYE_Y + 0.075 * eyeOpen * (1 - (dx / EYE_HALF) ** 2);
  const lidDown = (dx) => EYE_Y - 0.038 * Math.min(1, eyeOpen * 2) * (1 - (dx / EYE_HALF) ** 2);
  const inEye = (x, y) => {
    const dx = Math.abs(x) - EYE_X;
    return Math.abs(dx) < EYE_HALF && y < lidUp(dx) && y > lidDown(dx);
  };

  // --- Where each slice sits this frame --------------------------------------
  const offs = new Float32Array(N), gains = new Float32Array(N), torn = new Uint8Array(N);
  const refreshAt = (t % REFRESH_EVERY) / REFRESH_LEN;
  const refreshY = refreshAt < 1 ? lerp(1.5, -1.6, refreshAt) : 99;
  for (let i = 0; i < N; i++) {
    const y = sliceY(i);
    let off = 0;
    if (compact) {
      off = 1.5 * Math.sin(t * 0.7 + i * 1.7);
    } else {
      off = calm * (5 * Math.sin(t * 0.7 + i * 1.7) + 3 * Math.sin(t * 1.93 + i * 4.1));
      // A tear lasts one sixth of a second.
      const bucket = Math.floor(t * 6 + hash(i) * 7);
      if (hash(i * 13.1 + bucket * 7.7) > 1 - 0.012 * calm) {
        off += (hash(i * 3.7 + bucket * 1.9) - 0.5) * 150;
        torn[i] = 1;
      }
      if (surprise > 0.02 && hash(i * 3.3 + Math.floor(t * 2) * 5.1) > 0.5) {
        off += (hash(i * 9.9) - 0.5) * 2 * (40 + 70 * hash(i * 2.2)) * surprise;
        if (surprise > 0.3) torn[i] = 1;
      }
    }
    off += fx.off[i];
    let gain = Math.max(0, fx.gain[i]) + 0.45 * bell(y - refreshY, 0.1);
    gain *= 1 + 0.28 * open * Math.sin(t * 31 + i * 2.1);
    if (p < 1 && rising) {
      const age = front - i;
      if (age <= 0) gain = 0;
      else {
        // A new slice lands well out of place and white hot, then settles.
        off += (hash(i * 4.4) - 0.5) * 260 * Math.exp(-age * 0.8);
        gain += 1.6 * Math.exp(-age * 0.6);
      }
    } else if (p < 1) {
      off += (hash(i * 6.1 + Math.floor(t * 12)) - 0.5) * 160 * scatter;
      if (hash(i * 5.5) < dropout) gain = 0;
    }
    offs[i] = off;
    gains[i] = gain * fade * flicker;
  }
  const sliceAt = (y) => clamp(Math.floor(((y - SLICE_LO) / (SLICE_HI - SLICE_LO)) * N), 0, N - 1);

  // --- Slices ------------------------------------------------------------------
  const LIGHT = [-0.36, 0.46, 0.81];
  const px = new Float32Array(M + 1), py = new Float32Array(M + 1), lum = new Float32Array(M + 1), heat = new Float32Array(M + 1);
  const xs = new Float32Array(M + 1), zs = new Float32Array(M + 1), zUp = new Float32Array(M + 1);
  for (let i = 0; i < N; i++) {
    if (gains[i] <= 0.01) continue;
    const y = sliceY(i), ys = warp(y), w = halfWidth(ys);
    if (w < 0.03) continue;
    const bulge = fx.wide[i];
    for (let k = 0; k <= M; k++) {
      xs[k] = (-1 + (2 * k) / M) * w;
      zs[k] = depth(xs[k], ys);
      zUp[k] = depth(xs[k], ys + 0.03);
    }
    for (let k = 0; k <= M; k++) {
      const a = Math.max(0, k - 1), b = Math.min(M, k + 1);
      const dzdx = (zs[b] - zs[a]) / (xs[b] - xs[a]), dzdy = (zUp[k] - zs[k]) / 0.03;
      const len = Math.hypot(dzdx, dzdy, 1);
      const facing = Math.max(0, (-dzdx * LIGHT[0] - dzdy * LIGHT[1] + LIGHT[2]) / len);
      const rim = 1 - 1 / len; // edge-on surfaces glow, as holograms do
      let l = 0.2 + 0.62 * facing * facing + 0.5 * rim * rim;
      let z = zs[k];
      if (inMouth(xs[k], y)) {
        z -= 0.2;
        l *= 0.12;
      } else if (inEye(xs[k], y)) {
        l *= 0.3;
      }
      // The upright scan line lights the surface where it crosses.
      const lit = extra.col > 0 ? extra.col * bell(xs[k] - extra.colX, 0.09) : 0;
      lum[k] = l * (1 + 2 * lit);
      heat[k] = clamp(facing * facing * facing * 0.7 + fx.hot[i] + lit + (gains[i] - 1.2) * 0.5, 0, 1);
      const q = proj(xs[k] * bulge, y, z, i);
      px[k] = q[0];
      py[k] = q[1];
    }
    // The ends of a slice break up now and then.
    let k0 = 0, k1 = M;
    if (!compact) {
      const frag = Math.floor(t * 4);
      const hl = hash(i * 2.3 + frag * 3.1), hr = hash(i * 5.7 + frag * 1.3);
      if (hl > 0.78) k0 = 1 + Math.floor(hl * 3);
      if (hr > 0.78) k1 = M - 1 - Math.floor(hr * 3);
    }
    const base = i % 3 === 0 ? pal.pale : pal.main;
    const dy = compact ? 0 : calm * 1.5 * Math.sin(t * 1.1 + i * 2.9);
    // `stride` 2 draws the slice coarser, with half the beams.
    const draw = (off, col, gain, hot, stride) => {
      for (let k = k0; k + stride <= k1; k += stride) {
        const g = gain * 0.5 * (lum[k] + lum[k + stride]);
        if (g < 0.02) continue;
        const c = hot ? mix3(col, pal.hot, 0.5 * (heat[k] + heat[k + stride])) : col;
        R.beam([px[k] + off, py[k] + dy], [px[k + stride] + off, py[k + stride] + dy], c, lineR, g);
      }
    };
    if (torn[i]) {
      draw(offs[i] + 9, pal.fringeA, gains[i] * 0.55, false, 2);
      draw(offs[i] - 9, pal.fringeB, gains[i] * 0.55, false, 2);
    }
    draw(offs[i], base, gains[i], true, 1);
    // The far side of the slice, faintly, closes it into a plane.
    if (!compact && i % 2 === 0) {
      const back = backDepth(ys, w), half = M / 2;
      let prev = null;
      for (let k = 0; k <= half; k++) {
        const u = -1 + (2 * k) / half;
        const q = proj(u * w * bulge, y, -back * Math.sqrt(Math.max(0, 1 - u * u)), i);
        if (prev) R.beam([prev[0] + offs[i], prev[1] + dy], [q[0] + offs[i], q[1] + dy], pal.pale, lineR * 0.8, 0.075 * gains[i]);
        prev = q;
      }
    }
  }

  // --- Features: drawn on the surface and carried along with their slices -----
  // pts: [[x, y], ...] in head units; `lift` raises them off the surface.
  // A stroke is cut where it crosses to a slice that has been moved far away.
  const path = (pts, col, gain, r = featR, lift = 0.02) => {
    let prev = null, prevG = 0, prevI = 0;
    for (const [x, y] of pts) {
      const i = sliceAt(y);
      const g = gain * featFade * Math.min(1, gains[i]) * (gains[i] > 0.01 ? 1 : 0);
      const q = proj(x, y, depth(x, warp(y)) + lift, i);
      q[0] += offs[i];
      const apart = Math.abs(offs[i] - offs[prevI]) > 70 || Math.abs(fx.lift[i] - fx.lift[prevI]) > 0.3;
      if (prev && !apart && g > 0.02 && prevG > 0.02) R.beam(prev, q, col, r, 0.5 * (g + prevG));
      prev = q;
      prevG = g;
      prevI = i;
    }
  };
  const steps = compact ? 6 : 12;

  for (const s of [-1, 1]) {
    const ex = s * EYE_X;
    // Lids.
    const upper = [], lower = [];
    for (let k = 0; k <= steps; k++) {
      const dx = (-1 + (2 * k) / steps) * EYE_HALF;
      upper.push([ex + dx, lidUp(dx)]);
      lower.push([ex + dx, lidDown(dx)]);
    }
    // At thumbnail size the glow of the eye lines runs together, so they are dimmer.
    const small = compact ? 0.6 : 1;
    path(upper, pal.hot, (1.0 + 0.3 * hover) * small);
    path(lower, pal.main, 0.7 * small);
    // Iris and pupil follow the gaze, and tighten when it is listening.
    if (eyeOpen > 0.35) {
      const ix = ex + 0.075 * lookX, iy = EYE_Y + 0.014 + 0.03 * lookY * eyeOpen;
      const ir = (0.062 - 0.008 * hover) * Math.min(1, eyeOpen), sides = compact ? 6 : 10;
      const iris = [];
      for (let k = 0; k <= sides; k++) {
        const a = (k / sides) * Math.PI * 2;
        iris.push([ix + ir * Math.cos(a), iy + ir * 0.92 * Math.sin(a)]);
      }
      if (!compact) path(iris, pal.main, 0.9 + 0.5 * hover, featR * 0.9);
      const pr = 0.02 - 0.006 * hover;
      path([[ix - pr, iy], [ix, iy + pr], [ix + pr, iy], [ix, iy - pr], [ix - pr, iy]], pal.hot, 1.3 + 0.4 * hover, featR);
    }
    // Brow: lifts on surprise, and one cocks while thinking.
    const lift = 0.07 * surprise + 0.06 * pose.brow + (s > 0 ? 0.05 : -0.012) * busy + 0.015 * hover;
    path([[s * 0.17, 0.468 + lift * 0.5], [s * 0.3, 0.515 + lift], [s * 0.44, 0.53 + lift], [s * 0.57, 0.505 + lift * 0.8], [s * 0.67, 0.455 + lift * 0.4]], pal.main, 0.85, featR * 1.1);
  }

  // Nose: the underside of the tip, and the edge of the bridge on the shaded side.
  path([[-0.15, -0.275], [-0.09, -0.325], [0, -0.345], [0.09, -0.325], [0.15, -0.275]], pal.main, 0.75, featR * 0.9);
  if (!compact) path([[0.075, 0.3], [0.1, 0.05], [0.14, -0.16], [0.16, -0.25]], pal.pale, 0.4, featR * 0.8, 0);

  // Lips: the parting line splits into an upper and a lower lip as it opens.
  const up = [], down = [], upOut = [], downOut = [];
  for (let k = 0; k <= steps; k++) {
    const x = (-1 + (2 * k) / steps) * mouthW, e = 1 - (x / mouthW) ** 2;
    up.push([x, lipUp(x)]);
    down.push([x, lipDown(x)]);
    upOut.push([x, lipUp(x) + 0.042 * e + 0.014 * bell(Math.abs(x) - 0.075, 0.05)]);
    downOut.push([x, lipDown(x) - 0.058 * e]);
  }
  const lipGlow = 1.0 + 0.5 * open;
  path(up, pal.hot, lipGlow);
  path(down, pal.hot, lipGlow);
  if (!compact) {
    path(upOut, pal.main, 0.5, featR * 0.85);
    path(downOut, pal.main, 0.45, featR * 0.85);
  }

  // --- Overlays the gestures ask for ----------------------------------------------
  // A four-pointed glint.
  const glint = (gx, gy, g) => {
    const ray = 20 + 9 * Math.sin(t * 9);
    R.beam([gx - ray, gy], [gx + ray, gy], pal.hot, 2.2, g);
    R.beam([gx, gy - ray], [gx, gy + ray], pal.hot, 2.2, g);
    R.beam([gx - ray * 0.4, gy - ray * 0.4], [gx + ray * 0.4, gy + ray * 0.4], pal.hot, 1.6, 0.7 * g);
    R.beam([gx - ray * 0.4, gy + ray * 0.4], [gx + ray * 0.4, gy - ray * 0.4], pal.hot, 1.6, 0.7 * g);
  };
  // Level scan line, right across the screen, with a glint riding its right end.
  if (extra.scan > 0.03 && fade > 0.05) {
    const g = extra.scan * fade;
    const y = CY - S * extra.scanY * ct * yScale, reach = compact ? 1.5 : 1.72;
    const w = halfWidth(clamp(extra.scanY, CHIN + 0.01, TOP - 0.01)) + 0.12;
    R.beam([CX - S * reach, y], [CX + S * reach, y], pal.scan, lineR * 0.9, 0.5 * g);
    R.beam([CX - S * w, y], [CX + S * w, y], pal.hot, lineR * 1.2, 0.95 * g);
    if (!compact) glint(CX + S * 1.34, y, g);
  }
  // Upright scan line, with the glint at its top.
  if (extra.col > 0.03) {
    const x = CX + S * extra.colX;
    R.beam([x, CY - S * 1.6], [x, CY + S * 1.6], pal.scan, lineR * 0.9, 0.5 * extra.col);
    glint(x, CY - S * 1.5, extra.col);
  }
  // Pointers either side of the slice the search is looking at.
  if (extra.cursor >= 0 && extra.cursorAmt > 0.03) {
    const i = extra.cursor, y = sliceY(i), w = halfWidth(clamp(warp(y), CHIN + 0.02, TOP - 0.02)) * fx.wide[i];
    for (const s of [-1, 1]) {
      const at = (dx, dy) => {
        const q = proj(s * (w + dx), y + dy, 0.3, i);
        q[0] += offs[i];
        return q;
      };
      const tip = at(0.09, 0);
      R.beam(at(0.26, 0), tip, pal.hot, 2.4, 1.2 * extra.cursorAmt);
      R.beam(at(0.15, 0.04), tip, pal.hot, 2.0, 1.2 * extra.cursorAmt);
      R.beam(at(0.15, -0.04), tip, pal.hot, 2.0, 1.2 * extra.cursorAmt);
    }
  }
  // Echo: two outlines of the head spreading outward.
  if (extra.ping >= 0) {
    for (const lag of [0, 0.3]) {
      const wr = extra.ping * 1.3 - lag;
      if (wr <= 0 || wr >= 1) continue;
      const grow = 1 + 0.5 * wr, g = Math.pow(1 - wr, 1.6) * 0.6 * extra.pingAmt, n = 14;
      let prev = null, first = null;
      for (let k = 0; k <= 2 * n; k++) {
        const y = lerp(CHIN + 0.03, TOP - 0.03, k <= n ? k / n : (2 * n - k) / n);
        const q = projAt((k <= n ? 1 : -1) * halfWidth(y) * grow, y * grow, 0.3, cy, sy);
        if (prev) R.beam(prev, q, pal.pale, lineR, g);
        else first = q;
        prev = q;
      }
      R.beam(prev, first, pal.pale, lineR, g);
    }
  }

  // --- Fragments drifting off the edges ---------------------------------------
  if (!compact && p > 0.5) {
    for (let i = 0; i < 26; i++) {
      const turn = t / (2.4 + 3 * hash(i * 3.1)) + hash(i * 7.7);
      const gen = Math.floor(turn), life = turn - gen;
      const side = hash(i * 1.3 + gen * 9.1) < 0.5 ? -1 : 1;
      const y0 = lerp(-1.2, 1.25, hash(i * 5.9 + gen * 3.3));
      const x = side * halfWidth(y0) * (0.94 + 0.55 * life);
      const y = y0 + 0.14 * life * (hash(i * 2.9) - 0.3);
      const q = proj(x, y, 0.3, sliceAt(y0));
      q[0] += offs[sliceAt(y0)] * (1 - life);
      const r = S * (0.012 + 0.016 * hash(i * 11.3)) * (1 - 0.4 * life);
      const g = Math.pow(1 - life, 1.5) * 0.8 * fade * (p - 0.5) * 2 * (rising && p < 1 ? 0.3 : 1);
      if (g < 0.03) continue;
      const col = i % 4 === 0 ? pal.hot : pal.main;
      if (i % 3 === 0) {
        R.beam([q[0] - r, q[1] - r], [q[0] + r, q[1] - r], col, 1.5, g);
        R.beam([q[0] + r, q[1] - r], [q[0] + r, q[1] + r], col, 1.5, g);
        R.beam([q[0] + r, q[1] + r], [q[0] - r, q[1] + r], col, 1.5, g);
        R.beam([q[0] - r, q[1] + r], [q[0] - r, q[1] - r], col, 1.5, g);
      } else if (i % 3 === 1) {
        R.beam([q[0] - r * 1.6, q[1]], [q[0] + r * 1.6, q[1]], col, 1.5, g);
      } else {
        R.beam([q[0], q[1] - r], [q[0] + r, q[1] + r], col, 1.5, g);
        R.beam([q[0] + r, q[1] + r], [q[0] - r, q[1] + r], col, 1.5, g);
        R.beam([q[0] - r, q[1] + r], [q[0], q[1] - r], col, 1.5, g);
      }
    }
  }

  // --- Standby waveform ----------------------------------------------------------
  if (wave > 0.02) {
    const amp = S * 0.075 * (0.6 + 0.4 * Math.sin(t * 0.8)), n = 56;
    let prev = null;
    for (let k = 0; k <= n; k++) {
      const u = -1 + (2 * k) / n;
      const v = 0.5 * Math.sin(u * 3.1 + t * 2.2) + 0.3 * Math.sin(u * 7.3 - t * 3.1) + 0.2 * Math.sin(u * 13 + t * 5);
      const q = [CX + S * 0.98 * u, CY - amp * v * Math.sqrt(1 - u * u)];
      if (prev) R.beam(prev, q, mix3(pal.main, pal.hot, 0.35), 2.4, wave * flicker);
      prev = q;
    }
  }
}
