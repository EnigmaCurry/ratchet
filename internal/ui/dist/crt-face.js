// What the "crt" avatar head shows on its screen: a pixel face with a set of
// expressions and a lip-synced mouth, or one of four screensavers when it has
// been left alone.
//
// paintCrtScreen() fills a CRT_COLS x CRT_ROWS grid of phosphor intensities
// (0..255, row 0 at the top). It keeps no state: everything is a pure function
// of the clock and the avatar state, so the WebGL head, the 2D fallback and
// the thumbnails all agree.
//
//   talking   -> neutral eyes, brows that jump on loud onsets, and a mouth
//                drawn from the live open / wide / round visemes
//   thinking  -> alternates between a "hmm" look up and to the side and a
//                squint
//   idle      -> neutral, with a different mood from MOODS every MOOD_EVERY
//                seconds
//   left alone-> every SAVER_EVERY seconds the face gives way to the next
//                screensaver from SAVERS; speech, thinking or the pointer
//                over the TV brings the face straight back
// Blinks and pupil gaze come from the shared avatar state.

export const CRT_COLS = 40; // keep a multiple of 4: uploaded as a byte texture
export const CRT_ROWS = 30;

const clamp = (x, a, b) => Math.min(b, Math.max(a, x));
const lerp = (a, b, f) => a + (b - a) * f;
const TAU = Math.PI * 2;

const ON = 255;
const DIM = 120;

// ---------------------------------------------------------------------------
// Cell drawing primitives (brightest value wins)
// ---------------------------------------------------------------------------

function put(b, x, y, v = ON) {
  x = Math.round(x);
  y = Math.round(y);
  if (x < 0 || y < 0 || x >= CRT_COLS || y >= CRT_ROWS) return;
  const i = y * CRT_COLS + x;
  if (v > b[i]) b[i] = v;
}
function hline(b, x0, x1, y, v) {
  for (let x = x0; x <= x1; x++) put(b, x, y, v);
}
function vline(b, x, y0, y1, v) {
  for (let y = Math.min(y0, y1); y <= Math.max(y0, y1); y++) put(b, x, y, v);
}
function fill(b, x0, y0, x1, y1, v) {
  for (let y = y0; y <= y1; y++) hline(b, x0, x1, y, v);
}
function line(b, x0, y0, x1, y1, v) {
  x0 = Math.round(x0); y0 = Math.round(y0); x1 = Math.round(x1); y1 = Math.round(y1);
  const dx = Math.abs(x1 - x0), dy = -Math.abs(y1 - y0);
  const sx = x0 < x1 ? 1 : -1, sy = y0 < y1 ? 1 : -1;
  let err = dx + dy;
  for (let guard = 0; guard < 200; guard++) {
    put(b, x0, y0, v);
    if (x0 === x1 && y0 === y1) break;
    const e2 = 2 * err;
    if (e2 >= dy) { err += dy; x0 += sx; }
    if (e2 <= dx) { err += dx; y0 += sy; }
  }
}
function circle(b, cx, cy, r, v) {
  let x = r, y = 0, err = 1 - r;
  while (x >= y) {
    for (const [px, py] of [[x, y], [y, x], [-y, x], [-x, y], [-x, -y], [-y, -x], [y, -x], [x, -y]]) put(b, cx + px, cy + py, v);
    y++;
    if (err < 0) err += 2 * y + 1;
    else { x--; err += 2 * (y - x) + 1; }
  }
}
// Stable 0..1 hash of a small integer.
const hash = (n) => {
  const s = Math.sin(n * 127.1 + 311.7) * 43758.5453;
  return s - Math.floor(s);
};

// ---------------------------------------------------------------------------
// Face layout (cells)
// ---------------------------------------------------------------------------

const EYE_W = 7;
const EYE_LX = 10; // left edge of the screen-left eye
const EYE_RX = 23; // left edge of the screen-right eye
const EYE_BOTTOM = 14;
const BROW_Y = 7;
const MOUTH_Y = 22;
const MID = 20; // the face is centred on the seam between columns 19 and 20

// Expressions. Brows are [outer, middle, inner] heights in cells (up is
// positive); "L" is the eye on the left of the screen.
//   eye:   open | happy | sleepy | solid      eyeH: open-eye height
//   lid:   0..1 how far the upper lid has come down
//   look:  [x, y] forces the pupils (-1..1, y up) instead of following gaze
//   mouth: line | short | smile | frown | smirk | slant | squiggle | grin |
//          o | teeth
const base = { browL: [0, 0, 0], browR: [0, 0, 0], eye: "open", eyeHL: 5, eyeHR: 5, lid: 0, look: null, mouth: "line", mouthX: 0 };
const X = (o) => Object.freeze({ ...base, ...o });
const EXPRESSIONS = {
  neutral: X({}),
  skeptical: X({ browR: [3, 2, 0], lid: 0.34, mouth: "smirk" }),
  happy: X({ browL: [1, 2, 1], browR: [1, 2, 1], eye: "happy", mouth: "grin" }),
  smug: X({ browR: [3, 2, 1], lid: 0.4, look: [0.7, 0], mouth: "slant" }),
  angry: X({ browL: [1, 0, -2], browR: [1, 0, -2], lid: 0.34, mouth: "frown" }),
  surprised: X({ browL: [2, 3, 2], browR: [2, 3, 2], eyeHL: 6, eyeHR: 6, mouth: "o" }),
  confused: X({ browR: [2, 3, 2], eyeHL: 4, eyeHR: 6, look: [-0.4, 0.2], mouth: "squiggle" }),
  grimace: X({ lid: 0.34, mouth: "teeth" }),
  sad: X({ browL: [-1, 0, 1], browR: [-1, 0, 1], look: [0, -0.8], mouth: "frown" }),
  unimpressed: X({ lid: 0.5, mouth: "slant" }),
  sleepy: X({ browL: [-1, -1, -1], browR: [-1, -1, -1], eye: "sleepy", mouth: "short" }),
  delighted: X({ browL: [2, 3, 2], browR: [2, 3, 2], mouth: "grin" }),
  deadpan: X({ eye: "solid" }),
  thinking: X({ browR: [3, 3, 2], look: [0.9, 0.9], mouth: "short", mouthX: 2 }),
  squint: X({ browL: [0, 0, -1], browR: [0, 0, -1], lid: 0.5, look: [-0.8, 0], mouth: "squiggle" }),
};

// Idle moods, visited in order.
const MOODS = ["skeptical", "happy", "smug", "surprised", "confused", "sleepy", "delighted", "unimpressed", "deadpan", "grimace", "sad", "angry"];
const MOOD_FIRST = 7; // seconds on the clock at the first mood
const MOOD_EVERY = 13; // seconds between moods
const MOOD_LEN = 3.5; // seconds a mood is held
const THINK_SWAP = 2.6; // seconds per thinking pose
const SWAP_BLINK = 0.12; // eyes close this long when the expression changes

function drawBrow(b, x0, heights, outerLeft, raise) {
  let prev = null;
  for (let i = 0; i < EYE_W; i++) {
    const u = i / (EYE_W - 1);
    const v = outerLeft ? u : 1 - u; // 0 at the outer end
    const h = v < 0.5 ? lerp(heights[0], heights[1], v * 2) : lerp(heights[1], heights[2], (v - 0.5) * 2);
    const y = BROW_Y - Math.round(h + raise);
    put(b, x0 + i, y);
    if (prev !== null && Math.abs(y - prev) > 1) vline(b, x0 + i, y, prev + Math.sign(y - prev));
    prev = y;
  }
}

function drawEye(b, x0, style, h, lid, gx, gy, shut) {
  const x1 = x0 + EYE_W - 1;
  if (style === "happy") {
    hline(b, x0 + 1, x1 - 1, EYE_BOTTOM - 3);
    put(b, x0, EYE_BOTTOM - 2);
    put(b, x1, EYE_BOTTOM - 2);
    return;
  }
  if (style === "sleepy") {
    hline(b, x0 + 1, x1 - 1, EYE_BOTTOM);
    put(b, x0, EYE_BOTTOM - 1);
    put(b, x1, EYE_BOTTOM - 1);
    return;
  }
  if (shut) {
    hline(b, x0, x1, EYE_BOTTOM - 1);
    return;
  }
  if (style === "solid") {
    fill(b, x0 + 1, EYE_BOTTOM - 2, x1 - 1, EYE_BOTTOM - 1);
    return;
  }
  const lidRows = Math.round(lid * (h - 2));
  const top = EYE_BOTTOM - h + 1 + lidRows;
  hline(b, x0, x1, EYE_BOTTOM);
  vline(b, x0, top, EYE_BOTTOM);
  vline(b, x1, top, EYE_BOTTOM);
  // A lowered lid is a heavier bar that overhangs the eye.
  if (lidRows > 0) hline(b, x0 - 1, x1 + 1, top);
  else hline(b, x0, x1, top);
  const innerH = EYE_BOTTOM - top - 1;
  const ph = Math.min(2, innerH);
  if (ph <= 0) return;
  const px = x0 + 1 + Math.round(1.5 + 1.5 * gx);
  const py = top + 1 + Math.round((innerH - ph) * (0.5 - 0.5 * gy));
  fill(b, px, py, px + 1, py + ph - 1);
}

// A mouth line `w` cells wide whose ends rise (or fall) by hl / hr cells.
function drawCurve(b, w, hl, hr, cx) {
  const x0 = cx - w / 2;
  let prev = null;
  for (let i = 0; i < w; i++) {
    const u = i / (w - 1);
    const k = (2 * u - 1) * (2 * u - 1);
    const y = MOUTH_Y - Math.round((u < 0.5 ? hl : hr) * k);
    put(b, x0 + i, y);
    if (prev !== null && Math.abs(y - prev) > 1) vline(b, x0 + i, y, prev + Math.sign(y - prev));
    prev = y;
  }
}

function drawBox(b, x0, y0, x1, y1, chamfer) {
  const c = chamfer ? 1 : 0;
  hline(b, x0 + c, x1 - c, y0);
  hline(b, x0 + c, x1 - c, y1);
  vline(b, x0, y0 + c, y1 - c);
  vline(b, x1, y0 + c, y1 - c);
}

function drawTeeth(b, x0, y0, x1, y1) {
  drawBox(b, x0, y0, x1, y1, false);
  for (let x = x0 + 3; x < x1; x += 3) vline(b, x, y0, y1);
}

function drawMouth(b, kind, dx) {
  const cx = MID + dx;
  if (kind === "short") hline(b, cx - 2, cx + 1, MOUTH_Y);
  else if (kind === "smile") drawCurve(b, 8, 1.4, 1.4, cx);
  else if (kind === "frown") drawCurve(b, 8, -1.4, -1.4, cx);
  else if (kind === "smirk") drawCurve(b, 8, 0, 1.6, cx);
  else if (kind === "slant") drawCurve(b, 8, 1, -1, cx);
  else if (kind === "squiggle") {
    [0, 0, 1, 1, 0, -1, 0].forEach((h, i) => put(b, cx - 4 + i, MOUTH_Y - h));
  } else if (kind === "grin") {
    hline(b, cx - 6, cx + 5, MOUTH_Y - 2);
    put(b, cx - 6, MOUTH_Y - 1); put(b, cx + 5, MOUTH_Y - 1);
    put(b, cx - 5, MOUTH_Y); put(b, cx + 4, MOUTH_Y);
    hline(b, cx - 4, cx + 3, MOUTH_Y + 1);
  } else if (kind === "o") drawBox(b, cx - 3, MOUTH_Y - 2, cx + 2, MOUTH_Y + 2, true);
  else if (kind === "teeth") drawTeeth(b, cx - 5, MOUTH_Y - 1, cx + 4, MOUTH_Y + 2);
  else hline(b, cx - 3, cx + 2, MOUTH_Y);
}

// The talking mouth: a box sized by the live visemes. Loudness sets its
// height, bright vowels widen it, round vowels narrow it, and a wide mouth
// that is barely open shows its teeth.
function drawViseme(b, open, wide, round) {
  const h = Math.round(1 + open * 6.4);
  if (h <= 1) {
    hline(b, MID - 3, MID + 2, MOUTH_Y);
    return;
  }
  const w = clamp(2 * Math.round(lerp(3.2, 6, wide) * (1 - 0.45 * round)), 4, 12);
  const x0 = MID - w / 2, x1 = x0 + w - 1;
  const y0 = MOUTH_Y - Math.floor(h / 2), y1 = y0 + h - 1;
  if (h === 2) fill(b, x0, y0, x1, y1);
  else if (wide > 0.6 && h <= 4 && w >= 10) drawTeeth(b, x0, y0, x1, y1);
  else drawBox(b, x0, y0, x1, y1, h >= 4 && w >= 6);
}

// ---------------------------------------------------------------------------
// Screensavers
// ---------------------------------------------------------------------------

const SAVER_FIRST = 45; // seconds on the clock at the first screensaver
const SAVER_EVERY = 70; // seconds between screensavers
const SAVER_LEN = 16; // seconds a screensaver runs
const SAVER_CUT = 0.18; // the screen collapses to a line this long at each end

const SAVERS = [
  // Tumbling wireframe cube.
  function cube(b, t) {
    const a = t * 0.8, c = t * 0.5;
    const ca = Math.cos(a), sa = Math.sin(a), cc = Math.cos(c), sc = Math.sin(c);
    const pts = [];
    for (let i = 0; i < 8; i++) {
      const x = i & 1 ? 1 : -1, y = i & 2 ? 1 : -1, z = i & 4 ? 1 : -1;
      const x1 = x * ca + z * sa, z1 = -x * sa + z * ca;
      const y2 = y * cc - z1 * sc, z2 = y * sc + z1 * cc;
      const f = 7.4 / (1 - z2 * 0.18);
      pts.push([19.5 + x1 * f, 14.5 + y2 * f]);
    }
    for (let i = 0; i < 8; i++) {
      for (const bit of [1, 2, 4]) {
        if (!(i & bit)) line(b, pts[i][0], pts[i][1], pts[i | bit][0], pts[i | bit][1]);
      }
    }
  },
  // Lissajous figure that changes ratio every few seconds.
  function lissajous(b, t) {
    const ratios = [[1, 2], [3, 2], [2, 3], [3, 4]];
    const [fx, fy] = ratios[Math.floor(t / 4) % ratios.length];
    const n = 200;
    let px = 0, py = 0;
    for (let i = 0; i <= n; i++) {
      const s = (i / n) * TAU;
      const x = 19.5 + 16 * Math.sin(fx * s + t * 0.9);
      const y = 14.5 + 11 * Math.sin(fy * s);
      if (i) line(b, px, py, x, y);
      px = x;
      py = y;
    }
  },
  // Columns of dotted rain, each led by a small glyph.
  function rain(b, t) {
    const span = CRT_ROWS + 16;
    for (let c = 0; c < 10; c++) {
      const x = 2 + c * 4;
      const fall = t * (4 + 5 * hash(c)) + hash(c + 40) * span;
      const y = Math.floor(fall % span) - 3;
      for (let k = 1; k <= 9; k++) put(b, x, y - 1 - 2 * k, clamp(230 - 20 * k, 60, 255));
      const glyph = Math.floor(hash(c * 7 + Math.floor(fall / span)) * 4);
      if (glyph === 0) { hline(b, x - 1, x + 1, y); vline(b, x, y - 1, y + 1); }
      else if (glyph === 1) drawBox(b, x - 1, y - 1, x + 1, y + 1, false);
      else if (glyph === 2) { hline(b, x - 1, x + 1, y - 1); vline(b, x - 1, y - 1, y + 1); }
      else hline(b, x - 1, x + 1, y);
    }
  },
  // Radar: three rings, a sweeping arm, and blips that fade after it passes.
  function radar(b, t) {
    const cx = 20, cy = 15;
    for (const r of [4, 8, 12]) circle(b, cx, cy, r, 200);
    const a = t * 1.7;
    line(b, cx, cy, cx + 12 * Math.cos(a), cy + 12 * Math.sin(a));
    for (const [r, th] of [[6, 0.6], [10, 2.3], [9, 3.9], [11, 5.4]]) {
      const since = (((a - th) % TAU) + TAU) % TAU;
      const v = 255 * (1 - since / 4.2);
      if (v > 40) fill(b, Math.round(cx + r * Math.cos(th)), Math.round(cy + r * Math.sin(th)), Math.round(cx + r * Math.cos(th)) + 1, Math.round(cy + r * Math.sin(th)) + 1, v);
    }
  },
];

// ---------------------------------------------------------------------------
// Entry point
// ---------------------------------------------------------------------------

// buf: Uint8Array(CRT_COLS * CRT_ROWS).
// state: { t, compact, open, wide, round, browSmooth, blink, gazeSmoothX,
//          gazeSmoothY, talk, busy, hover }
export function paintCrtScreen(buf, state) {
  buf.fill(0);
  const st = state || {};
  const t = st.t || 0;
  const open = clamp(st.open || 0, 0, 1);
  const wide = clamp(st.wide || 0, 0, 1);
  const round = clamp(st.round || 0, 0, 1);
  // Without an explicit talk level (thumbnails), any mouth opening counts.
  const talk = clamp(st.talk != null ? st.talk : open * 4, 0, 1);
  const busy = clamp(st.busy || 0, 0, 1);
  const hover = clamp(st.hover || 0, 0, 1);

  // Screensaver, only on the full TV and only when nothing is going on.
  const turn = Math.floor((t - SAVER_FIRST) / SAVER_EVERY);
  const su = t - SAVER_FIRST - turn * SAVER_EVERY;
  if (!st.compact && turn >= 0 && su < SAVER_LEN && talk < 0.05 && busy < 0.05 && hover < 0.05) {
    if (su < SAVER_CUT || su > SAVER_LEN - SAVER_CUT) hline(buf, 4, CRT_COLS - 5, 15);
    else SAVERS[turn % SAVERS.length](buf, su);
    return;
  }

  // Which expression, and whether it changed a moment ago.
  let name = "neutral";
  let swapped = false;
  if (talk > 0.5) {
    name = "neutral";
  } else if (busy > 0.5) {
    name = Math.floor(t / THINK_SWAP) % 2 ? "squint" : "thinking";
    swapped = t % THINK_SWAP < SWAP_BLINK;
  } else {
    const mood = Math.floor((t - MOOD_FIRST) / MOOD_EVERY);
    const mu = t - MOOD_FIRST - mood * MOOD_EVERY;
    if (mood >= 0 && mu < MOOD_LEN) name = MOODS[mood % MOODS.length];
    swapped = mood >= 0 && (mu < SWAP_BLINK || (mu >= MOOD_LEN && mu < MOOD_LEN + SWAP_BLINK));
  }
  const e = EXPRESSIONS[name];

  const raise = talk > 0.5 ? 1.7 * clamp(st.browSmooth || 0, 0, 1) : 0.8 * hover * (1 - busy);
  drawBrow(buf, EYE_LX, e.browL, true, raise);
  drawBrow(buf, EYE_RX, e.browR, false, raise);

  const gx = e.look ? e.look[0] : clamp(st.gazeSmoothX || 0, -1, 1);
  const gy = e.look ? e.look[1] : clamp(st.gazeSmoothY || 0, -1, 1);
  const shut = !!st.blink || swapped;
  drawEye(buf, EYE_LX, e.eye, e.eyeHL, e.lid, gx, gy, shut);
  drawEye(buf, EYE_RX, e.eye, e.eyeHR, e.lid, gx, gy, shut);

  if (talk > 0.5) drawViseme(buf, open, wide, round);
  else drawMouth(buf, e.mouth, e.mouthX);
}
