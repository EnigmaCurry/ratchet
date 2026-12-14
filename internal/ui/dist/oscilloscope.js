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
// Like the Morse paddle, it is emitted as phosphor beams through whatever
// renderer is passed in: the only thing required of `R` is
// `R.beam([x0, y0], [x1, y1], [r, g, b], radius, gain)` in the same 1400-unit
// ("ratchet") beam coordinate space the vector-CRT head uses.

const clamp = (x, a, b) => Math.min(b, Math.max(a, x));
const lerp = (a, b, f) => a + (b - a) * f;
const mix3 = (a, b, f) => [lerp(a[0], b[0], f), lerp(a[1], b[1], f), lerp(a[2], b[2], f)];
const TAU = Math.PI * 2;

const GRID = [0.06, 0.55, 0.62];
const TRACE = [0.22, 1.0, 0.5];
const HOT = [0.9, 1.0, 0.72];

// Squiggle harmonics: [cycles around the figure, travel speed (rad/s),
// x phase, y phase, weight in dull speech, weight in bright speech].
const HARMONICS = [
  [3, 2.3, 0.0, 1.7, 1.0, 0.35],
  [5, -3.9, 2.1, 0.4, 0.7, 0.6],
  [8, 5.7, 4.0, 2.9, 0.35, 0.8],
  [13, -9.1, 1.2, 5.1, 0.12, 0.7],
  [21, 14.3, 3.3, 0.9, 0.04, 0.45],
];

// state: { t, compact, open, wide, round, browSmooth, talk, busy }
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

  const n = compact ? 144 : 336;
  const tracePoints = (tt) => {
    const mAy = Ay * 0.85 * lerp(0.1 + 0.04 * Math.sin(tt * 1.3), 1, open);
    const phiIdle = tt * 0.9;
    const phiThink = tt * 1.6;
    const pts = [];
    for (let i = 0; i < n; i++) {
      const s = (i / n) * TAU;
      const s2 = Math.sin(2 * s);
      // cos 2s = 1 - 2x^2 here: a parabola that lifts both corners of the mouth.
      let x = wMouth * mAx * Math.sin(s) + wIdle * 0.8 * Ax * Math.sin(s + phiIdle) + wThink * 0.82 * Ax * Math.sin(3 * s + phiThink);
      let y = wMouth * (mAy * Math.cos(s) + smile * Math.cos(2 * s)) + (wIdle * 0.72 + wThink * 0.82) * Ay * s2;
      let qx = 0, qy = 0;
      for (let h = 0; h < harmonics.length; h++) {
        const a = harmonics[h][0] * s + harmonics[h][1] * tt;
        qx += weights[h] * Math.sin(a + harmonics[h][2]);
        qy += weights[h] * Math.sin(a + harmonics[h][3]);
      }
      x += (energy * Ax * qx) / wSum;
      y += (energy * Ay * qy) / wSum;
      pts.push([cx + x, cy + y]);
    }
    return pts;
  };
  const traceC = mix3(TRACE, HOT, 0.55 * open + 0.3 * brow);
  const traceR = (compact ? 3.4 : 3.0) + 1.2 * brow;
  const drawTrace = (pts, r, gain) => {
    const lens = [];
    let maxLen = 1e-6;
    for (let i = 0; i < n; i++) {
      const a = pts[i], b = pts[(i + 1) % n];
      const len = Math.hypot(b[0] - a[0], b[1] - a[1]);
      lens.push(len);
      if (len > maxLen) maxLen = len;
    }
    // A scope beam is brightest where it moves slowest.
    for (let i = 0; i < n; i++) seg(pts[i], pts[(i + 1) % n], traceC, r, gain * (1.08 - 0.5 * (lens[i] / maxLen)));
  };
  if (!compact) {
    drawTrace(tracePoints(t - 0.07), traceR * 0.8, 0.14);
    drawTrace(tracePoints(t - 0.035), traceR * 0.9, 0.32);
  }
  drawTrace(tracePoints(t), traceR, 1);
}
