// "oscilloscope" avatar head: the TV set becomes the CRT of a scope in X-Y
// mode, and the trace is the bot's voice.
//
// It is a static, straight-on shot: the graticule fills the whole screen and
// only the beam moves. The trace is one closed curve made of two layers:
//
//   figure   a Lissajous base, blended between three states
//              idle     -> a precessing 1:2 bow-tie
//              thinking -> a tumbling 3:2 knot
//              talking  -> a 1:1 ellipse that acts as a mouth: it opens with
//                          loudness, narrows toward a circle on round vowels,
//                          and a 1:2 component bends it into a smile on
//                          bright ones
//   squiggle a stack of travelling harmonics riding on the figure. It is a
//            steady wobble at rest and grows with loudness; brighter speech
//            moves its energy into the higher harmonics.
//
// Two dimmer copies of the trace from a few hundredths of a second earlier
// stand in for phosphor afterglow.
//
// Idle character, all of it a pure function of the clock and the pose:
//   gaze       the figure drifts toward where the avatar is looking (the
//              pointer, when it is over the TV), as if the position knobs
//              were being nudged
//   blink      the shared blink squashes the figure flat for an instant
//   retuning   the idle figure holds one frequency ratio for a while, then
//              tumbles and morphs into the next (IDLE_FIGURES)
//   interlude  every so often the idle figure gives way for a few seconds
//              to the next entry of INTERLUDES, either
//                the self-test: the figure collapses to a spot, the spot
//                  sweeps out a flat line, a square calibration wave runs
//                  along it, and the figure comes back
//                a doodle: the beam draws a star, a beating heart, a clicking
//                  ratchet wheel or a winking face (DOODLES)
//
// A scope has one beam and cannot lift it, so every shape is a single closed
// path. Where a doodle jumps between features (the face's eyes and mouth) the
// beam crosses fast enough that the jump all but disappears.
//
// Like the Morse paddle, it is emitted as phosphor beams through whatever
// renderer is passed in: the only thing required of `R` is
// `R.beam([x0, y0], [x1, y1], [r, g, b], radius, gain)` in the same 1400-unit
// ("ratchet") beam coordinate space the vector-CRT head uses.

import { phosphorThemeId } from "./phosphor-themes.js";

const clamp = (x, a, b) => Math.min(b, Math.max(a, x));
const lerp = (a, b, f) => a + (b - a) * f;
const mix3 = (a, b, f) => [lerp(a[0], b[0], f), lerp(a[1], b[1], f), lerp(a[2], b[2], f)];
const TAU = Math.PI * 2;

// Colours per theme (avatar_config "scopeTheme"): the graticule, the trace,
// and the trace at its loudest.
const PALETTES = {
  green: { grid: [0.06, 0.55, 0.62], trace: [0.22, 1.0, 0.5], hot: [0.9, 1.0, 0.72] },
  amber: { grid: [0.62, 0.3, 0.05], trace: [1.0, 0.6, 0.12], hot: [1.0, 0.93, 0.66] },
  greyscale: { grid: [0.36, 0.38, 0.4], trace: [0.8, 0.84, 0.82], hot: [1.0, 1.0, 1.0] },
  purple: { grid: [0.3, 0.2, 0.68], trace: [0.72, 0.36, 1.0], hot: [0.97, 0.84, 1.0] },
};

// Squiggle harmonics: [cycles around the figure, travel speed (rad/s),
// x phase, y phase, weight in dull speech, weight in bright speech].
const HARMONICS = [
  [3, 2.3, 0.0, 1.7, 1.0, 0.35],
  [5, -3.9, 2.1, 0.4, 0.7, 0.6],
  [8, 5.7, 4.0, 2.9, 0.35, 0.8],
  [13, -9.1, 1.2, 5.1, 0.12, 0.7],
  [21, 14.3, 3.3, 0.9, 0.04, 0.45],
];

// Idle figures as [x, y] frequency ratios, visited in order.
const IDLE_FIGURES = [[1, 2], [2, 3], [1, 3], [3, 4], [3, 5]];
const FIGURE_HOLD = 22; // seconds per idle figure, including the morph out of it
const FIGURE_MORPH = 2.5; // seconds spent morphing into the next figure
const INTERLUDES = ["test", "star", "test", "heart", "test", "ratchet", "test", "face"];
const INTERLUDE_FIRST = 31; // seconds on the clock at the first interlude
const INTERLUDE_EVERY = 40; // seconds between interludes
const SELF_TEST_LEN = 5; // seconds a self-test lasts
const DOODLE_LEN = 6; // seconds a doodle lasts

const smooth = (x) => {
  const u = clamp(x, 0, 1);
  return u * u * (3 - 2 * u);
};

// Doodles: (u, tu) -> [x, y], where u in [0, 1) runs once around the closed
// path, tu is seconds since the doodle began, and x / y are in -1..1 with y
// pointing down.
const DOODLES = {
  // Five-point star that rocks from side to side and twinkles.
  star(u, tu) {
    const rock = 0.22 * Math.sin(tu * 1.7);
    const tip = 0.95 * (1 + 0.05 * Math.sin(tu * 7));
    const k = u * 10;
    const i = Math.floor(k);
    const corner = (j) => {
      const a = -Math.PI / 2 + (j * Math.PI) / 5 + rock;
      const r = j % 2 ? 0.4 : tip;
      return [r * Math.cos(a), r * Math.sin(a)];
    };
    const a = corner(i), b = corner(i + 1);
    return [lerp(a[0], b[0], k - i), lerp(a[1], b[1], k - i)];
  },
  // Heart with a double "lub-dub" beat.
  heart(u, tu) {
    const s = u * TAU;
    const phase = (tu * 1.15) % 1;
    const beat = Math.exp(-40 * phase * phase) + 0.6 * Math.exp(-40 * (phase - 0.22) * (phase - 0.22));
    const k = 0.056 * (1 + 0.09 * beat);
    const sn = Math.sin(s);
    return [16 * sn * sn * sn * k, -(13 * Math.cos(s) - 5 * Math.cos(2 * s) - 2 * Math.cos(3 * s) - Math.cos(4 * s) + 2.5) * k];
  },
  // Ratchet wheel: ten saw teeth that advance one tooth at a time.
  ratchet(u, tu) {
    const click = Math.floor(tu / 0.5);
    const turn = ((click + smooth((tu / 0.5 - click) / 0.3)) * TAU) / 10;
    const tooth = (u * 10) % 1;
    const r = 0.6 + 0.32 * (tooth < 0.88 ? tooth / 0.88 : (1 - tooth) / 0.12);
    return [r * Math.cos(u * TAU + turn), r * Math.sin(u * TAU + turn)];
  },
  // Face: left eye, right eye, then the smile out and back. The right eye
  // winks halfway through.
  face(u, tu) {
    if (u < 0.5) {
      const right = u >= 0.25;
      const a = (right ? u - 0.25 : u) * 4 * TAU;
      const wink = right ? 1 - 0.88 * smooth((tu - 2.5) / 0.25) * (1 - smooth((tu - 3.1) / 0.25)) : 1;
      return [(right ? 0.4 : -0.4) + 0.15 * Math.cos(a), -0.32 + 0.15 * wink * Math.sin(a)];
    }
    const tri = 1 - 2 * Math.abs(4 * (u - 0.5) - 1);
    return [0.55 * tri, 0.2 + 0.3 * (1 - tri * tri)];
  },
};

// state: { t, compact, open, wide, round, browSmooth, blinkSmooth, gazeSmoothX,
//          gazeSmoothY, talk, busy, avatarConfig }
export function emitOscilloscope(R, state) {
  const st = state || {};
  const compact = !!st.compact;
  const t = st.t || 0;
  const open = clamp(st.open || 0, 0, 1);
  const wide = clamp(st.wide || 0, 0, 1);
  const round = clamp(st.round || 0, 0, 1);
  const brow = clamp(st.browSmooth || 0, 0, 1);
  // Without an explicit talk level (thumbnails), any mouth opening counts.
  const talk = clamp(st.talk != null ? st.talk : open * 4, 0, 1);
  const busy = clamp(st.busy || 0, 0, 1);
  const blink = clamp(st.blinkSmooth || 0, 0, 1);
  const gazeX = clamp(st.gazeSmoothX || 0, -1, 1);
  const gazeY = clamp(st.gazeSmoothY || 0, -1, 1); // positive looks up

  const { grid: GRID, trace: TRACE, hot: HOT } = PALETTES[phosphorThemeId(st.avatarConfig, "oscilloscope")] || PALETTES.green;

  const W = compact ? 1.25 : 1;
  const seg = (a, b, c, r = 2.4, k = 1) => R.beam(a, b, c, r * W, k);

  // --- Graticule, edge to edge ----------------------------------------------
  // Visible beam space is 1400 units square around (640, 690) on the full TV
  // and 850 units square around (640, 365) on the compact one.
  const cx = 640, cy = compact ? 365 : 640;
  if (compact) {
    seg([215, cy], [1065, cy], GRID, 1.6, 0.4);
    seg([cx, -60], [cx, 790], GRID, 1.6, 0.4);
  } else {
    const div = 140;
    for (let i = -4; i <= 5; i++) {
      const k = i === 0 ? 0.5 : 0.22;
      if (i < 5) seg([cx + i * div, -10], [cx + i * div, 1390], GRID, 1.3, k);
      seg([-60, cy + i * div], [1340, cy + i * div], GRID, 1.3, k);
    }
    // Minor ticks along the centre axes, five per division.
    for (let i = -24; i <= 26; i++) {
      if (i % 5 === 0) continue;
      const d = (i * div) / 5;
      if (i < 25) seg([cx + d, cy - 10], [cx + d, cy + 10], GRID, 1.1, 0.36);
      seg([cx - 10, cy + d], [cx + 10, cy + d], GRID, 1.1, 0.36);
    }
  }

  // --- Trace ----------------------------------------------------------------
  const Ax = compact ? 330 : 520;
  const Ay = compact ? 300 : 440;
  const on = clamp(open * 1.5, 0, 1);
  // Mouth: closed it is a thin ellipse; open it fills the screen.
  const mAx = Ax * lerp(1, 0.62, round * on);
  const smile = Ay * 0.26 * wide * on;
  const wMouth = talk;
  const wThink = (1 - talk) * busy;
  const wIdle = (1 - talk) * (1 - busy);
  // Squiggle size as a fraction of the figure, and its harmonic mix.
  const energy = lerp(lerp(0.07, 0.11, busy), 0.08 + 0.34 * Math.pow(open, 0.8), talk);
  const harmonics = compact ? HARMONICS.slice(0, 4) : HARMONICS;
  let wSum = 0;
  const weights = harmonics.map((h) => {
    const w = lerp(h[4], h[5], wide);
    wSum += w;
    return w;
  });

  // Gaze nudges the whole figure; a blink squashes it (not while talking).
  const offX = 0.2 * Ax * gazeX;
  const offY = -0.16 * Ay * gazeY;
  const lid = 1 - 0.9 * blink * (1 - talk);

  const n = compact ? 144 : 336;
  const tracePoints = (tt) => {
    const mAy = Ay * 0.85 * lerp(0.1 + 0.04 * Math.sin(tt * 1.3), 1, open);
    const phiThink = tt * 1.6;

    // Idle retuning: hold a figure, then morph into the next one over the
    // last FIGURE_MORPH seconds while its phase tumbles ahead.
    const slot = Math.floor(tt / FIGURE_HOLD);
    const morph = smooth((tt - slot * FIGURE_HOLD - (FIGURE_HOLD - FIGURE_MORPH)) / FIGURE_MORPH);
    const pick = (i) => IDLE_FIGURES[((i % IDLE_FIGURES.length) + IDLE_FIGURES.length) % IDLE_FIGURES.length];
    const figA = pick(slot), figB = pick(slot + 1);
    const phiIdle = tt * 0.9 + 2.2 * (slot + morph);

    // Interlude: which one is playing, how far in (tu, seconds), and how much
    // of the idle figure it has replaced (show).
    const turn = Math.floor((tt - INTERLUDE_FIRST) / INTERLUDE_EVERY);
    const tu = tt - INTERLUDE_FIRST - turn * INTERLUDE_EVERY;
    const doodle = DOODLES[INTERLUDES[((turn % INTERLUDES.length) + INTERLUDES.length) % INTERLUDES.length]];
    const len = doodle ? DOODLE_LEN : SELF_TEST_LEN;
    const fadeIn = doodle ? 0.8 : 0.5;
    const fadeOut = doodle ? 1 : 0.8;
    const show = tu < len ? wIdle * smooth(tu / fadeIn) * (1 - smooth((tu - (len - fadeOut)) / fadeOut)) : 0;
    // Self-test timeline: 0-0.5 collapse to a spot, 0.5-1.1 the spot slides
    // left, 1.1-2 it sweeps out a line, 2-4.2 a square wave runs along the
    // line, 4.2-5 the figure returns.
    const spotX = -0.9 * Ax * smooth((tu - 0.5) / 0.6);
    const sweep = 0.9 * Ax * smooth((tu - 1.1) / 0.9);
    const square = 0.34 * Ay * smooth((tu - 2) / 0.3) * (1 - smooth((tu - 3.9) / 0.3));
    const wobble = energy * (1 - 0.85 * show);

    const pts = [];
    for (let i = 0; i < n; i++) {
      const s = (i / n) * TAU;
      const ix = lerp(Math.sin(figA[0] * s + phiIdle), Math.sin(figB[0] * s + phiIdle), morph);
      const iy = lerp(Math.sin(figA[1] * s), Math.sin(figB[1] * s), morph);
      // cos 2s = 1 - 2x^2 here: a parabola that lifts both corners of the mouth.
      let x = wMouth * mAx * Math.sin(s) + wIdle * 0.8 * Ax * ix + wThink * 0.82 * Ax * Math.sin(3 * s + phiThink);
      let y = wMouth * (mAy * Math.cos(s) + smile * Math.cos(2 * s)) + wIdle * 0.72 * Ay * iy + wThink * 0.82 * Ay * Math.sin(2 * s);
      if (show > 0 && doodle) {
        // Doodles keep their proportions: both axes use the shorter one.
        const d = doodle(i / n, tu);
        x = lerp(x, 0.95 * Ay * d[0], show);
        y = lerp(y, 0.95 * Ay * d[1], show);
      } else if (show > 0) {
        // The test signal is drawn out and back along the same line.
        const tri = 1 - 2 * Math.abs(s / Math.PI - 1);
        x = lerp(x, spotX + sweep * (tri + 1), show);
        y = lerp(y, square * clamp(8 * Math.sin(4 * Math.PI * tri + tt * 1.5), -1, 1), show);
      }
      let qx = 0, qy = 0;
      for (let h = 0; h < harmonics.length; h++) {
        const a = harmonics[h][0] * s + harmonics[h][1] * tt;
        qx += weights[h] * Math.sin(a + harmonics[h][2]);
        qy += weights[h] * Math.sin(a + harmonics[h][3]);
      }
      x += (wobble * Ax * qx) / wSum;
      y += (wobble * Ay * qy) / wSum;
      pts.push([cx + offX + x, cy + offY + y * lid]);
    }
    return pts;
  };
  const traceC = mix3(TRACE, HOT, 0.55 * open + 0.3 * brow);
  const traceR = (compact ? 3.4 : 3.0) + 1.2 * brow;
  const drawTrace = (pts, r, gain) => {
    let total = 0;
    for (let i = 0; i < n; i++) {
      const a = pts[i], b = pts[(i + 1) % n];
      total += Math.hypot(b[0] - a[0], b[1] - a[1]);
    }
    // When the figure collapses toward a spot its beams pile up on each other:
    // join every few points instead, so the spot glows rather than floods.
    const stride = clamp(Math.round((n * 4) / Math.max(total, 1e-6)), 1, 48);
    const kept = [];
    for (let i = 0; i < n; i += stride) kept.push(pts[i]);
    const m = kept.length;
    const lens = [];
    let sum = 0;
    for (let i = 0; i < m; i++) {
      const a = kept[i], b = kept[(i + 1) % m];
      const len = Math.hypot(b[0] - a[0], b[1] - a[1]);
      lens.push(len);
      sum += len;
    }
    // A scope beam is brightest where it moves slowest, and a jump many times
    // faster than the rest of the path (between a doodle's features, or up a
    // square wave's edge) leaves only a faint streak.
    const fast = Math.max(2.5 * (sum / m), 1e-6);
    for (let i = 0; i < m; i++) {
      const jump = lens[i] > fast ? Math.pow(fast / lens[i], 1.5) : 1;
      seg(kept[i], kept[(i + 1) % m], traceC, r, gain * jump * (1.08 - 0.5 * Math.min(1, lens[i] / fast)));
    }
  };
  if (!compact) {
    drawTrace(tracePoints(t - 0.07), traceR * 0.8, 0.14);
    drawTrace(tracePoints(t - 0.035), traceR * 0.9, 0.32);
  }
  drawTrace(tracePoints(t), traceR, 1);
}
