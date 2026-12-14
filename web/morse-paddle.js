// "paddle" avatar head: a vector-drawn dual-lever (iambic) Morse paddle.
//
// The key is modelled as a handful of 3D line/arc primitives (heavy base, ring
// bearing frame, two pivoting lever arms with finger paddles, contact posts
// with adjusting screws) and emitted as phosphor beams through whatever
// renderer is passed in: the only thing required of `R` is
// `R.beam([x0, y0], [x1, y1], [r, g, b], radius, gain)` in the same
// 1400-unit ("ratchet") beam coordinate space the vector-CRT head uses.
//
// MorseKeyer turns the live speech snapshot into two squeeze amounts:
//   dit -> left (thumb) paddle pushed inward
//   dah -> right (index finger) paddle pushed inward

const clamp = (x, a, b) => Math.min(b, Math.max(a, x));
const mix3 = (a, b, f) => [a[0] + (b[0] - a[0]) * f, a[1] + (b[1] - a[1]) * f, a[2] + (b[2] - a[2]) * f];

// ---------------------------------------------------------------------------
// Keying
// ---------------------------------------------------------------------------

// Morse timing at 20 WPM (ms). Only the text-timeline fallback and the
// dit/dah run-length threshold depend on these.
export const MORSE_DIT_MS = 60;
const DAH_MS = 3 * MORSE_DIT_MS;
const LEAD_MS = 2 * MORSE_DIT_MS;
// Farnsworth spacing, matching internal/tone: characters at 20 WPM, gaps
// stretched for an overall 15 WPM.
const CHAR_GAP_MS = 337;
const WORD_GAP_MS = 788;
// A tone run at least this long is a dah (dit = 60 ms, dah = 180 ms; the
// envelope is only sampled once per animation frame, so leave slack).
const DAH_MIN_MS = 115;
// A continuous run this long cannot be 20 WPM Morse: treat it as speech.
const SPEECH_RUN_MS = 330;
const DIT_SHOW_MS = 66;
const DAH_TAIL_MS = 95;

const MORSE = {
  A: ".-", B: "-...", C: "-.-.", D: "-..", E: ".", F: "..-.", G: "--.", H: "....", I: "..", J: ".---",
  K: "-.-", L: ".-..", M: "--", N: "-.", O: "---", P: ".--.", Q: "--.-", R: ".-.", S: "...", T: "-",
  U: "..-", V: "...-", W: ".--", X: "-..-", Y: "-.--", Z: "--..",
  0: "-----", 1: ".----", 2: "..---", 3: "...--", 4: "....-", 5: ".....", 6: "-....", 7: "--...",
  8: "---..", 9: "----.", "?": "..--..", "/": "-..-.",
};

// Element schedule for `text`: [{ t0, t1, dah }] in ms plus the total length.
export function morseTimeline(text) {
  const els = [];
  let t = LEAD_MS;
  let pendingGap = 0;
  for (const word of String(text || "").toUpperCase().split(/\s+/)) {
    let any = false;
    for (const ch of word) {
      const code = MORSE[ch];
      if (!code) continue;
      t += pendingGap;
      for (let i = 0; i < code.length; i++) {
        if (i) t += MORSE_DIT_MS;
        const dah = code[i] === "-";
        els.push({ t0: t, t1: t + (dah ? DAH_MS : MORSE_DIT_MS), dah });
        t += dah ? DAH_MS : MORSE_DIT_MS;
      }
      pendingGap = CHAR_GAP_MS;
      any = true;
    }
    if (any) pendingGap = WORD_GAP_MS;
  }
  return { els, total: t + WORD_GAP_MS };
}

export class MorseKeyer {
  constructor() {
    this.dit = 0;
    this.dah = 0;
    this.key = null;
    this.clear();
  }

  clear() {
    this.on = false;
    this.run = 0;
    this.pending = false;
    this.dahHold = false;
    this.ditT = 0;
    this.dahT = 0;
    this.peak = 0;
    this.speech = false;
    this.side = 1;
    this.dip = 1;
    this.pos = 0;
    this.tlText = null;
    this.tl = null;
    this.tlIdx = 0;
  }

  // dt in seconds; sp is the avatarTV speech snapshot (or null when silent).
  // Returns this (dit / dah are smoothed 0..1 squeeze amounts).
  update(dt, sp) {
    const ms = dt * 1000;
    let tDit = 0;
    let tDah = 0;
    if (!sp || !sp.speaking) {
      if (this.key !== null) {
        this.key = null;
        this.clear();
      }
    } else {
      const key = (sp.botId || "") + "\u0000" + (sp.utteranceKey || "");
      if (key !== this.key) {
        this.key = key;
        this.clear();
      }
      if (sp.hasActiveAudio && sp.analyserDead) {
        // No usable analyser (native speech synthesis / muted graph): key the
        // spoken text itself as 20 WPM Morse, looping.
        const text = sp.text || "";
        if (text !== this.tlText) {
          this.tlText = text;
          this.tl = morseTimeline(text);
          this.tlIdx = 0;
        }
        const tl = this.tl;
        if (tl.els.length) {
          this.pos += ms;
          if (this.pos >= tl.total) {
            this.pos -= tl.total;
            this.tlIdx = 0;
          }
          while (this.tlIdx < tl.els.length && tl.els[this.tlIdx].t1 <= this.pos) this.tlIdx++;
          const el = tl.els[this.tlIdx];
          if (el && this.pos >= el.t0) {
            if (el.dah) tDah = 1;
            else tDit = 1;
          }
        }
      } else {
        const rms = sp.hasActiveAudio ? sp.rms || 0 : 0;
        this.peak = Math.max(rms, this.peak * Math.exp(-ms / 1500));
        const on = rms > Math.max(0.011, 0.3 * this.peak);
        if (on && !this.on) {
          this.run = -0.5 * ms;
          this.pending = true;
        }
        if (on) {
          this.run += ms;
          if (this.pending && this.run >= DAH_MIN_MS) {
            this.pending = false;
            this.dahHold = true;
          }
          if (this.run > SPEECH_RUN_MS) this.speech = true;
        } else if (this.on) {
          if (this.pending) {
            this.pending = false;
            this.ditT = DIT_SHOW_MS;
          }
          if (this.dahHold) {
            this.dahHold = false;
            this.dahT = DAH_TAIL_MS;
          }
        }
        this.on = on;
        if (this.speech) {
          // Ordinary speech: the levers twitch with the speech level, swapping
          // sides on each syllable-like swell.
          const level = on ? Math.pow(clamp((rms - 0.011) * 5.8, 0, 1), 0.68) : 0;
          this.dip = Math.min(this.dip, level);
          if (level > this.dip + 0.22) {
            this.side = 1 - this.side;
            this.dip = level;
          }
          const amt = 0.25 + 0.75 * level;
          if (on) {
            if (this.side) tDah = amt;
            else tDit = amt;
          }
        } else {
          if (this.ditT > 0) tDit = 1;
          if (this.dahHold || this.dahT > 0) tDah = 1;
        }
        this.ditT -= ms;
        this.dahT -= ms;
      }
    }
    const k = 1 - Math.exp(-ms / 14);
    this.dit += (tDit - this.dit) * k;
    this.dah += (tDah - this.dah) * k;
    if (this.dit < 0.002) this.dit = 0;
    if (this.dah < 0.002) this.dah = 0;
    return this;
  }
}

// ---------------------------------------------------------------------------
// Drawing
// ---------------------------------------------------------------------------

const BASE = [0.05, 0.5, 0.95];
const CHROME = [0.5, 0.95, 1.0];
const STEEL = [0.16, 0.72, 0.85];
const PADDLE = [1.0, 0.66, 0.03];
const HOT = [1.0, 0.95, 0.62];
const BRASS = [1.0, 0.44, 0.02];

const MAX_SWING = 0.13; // exaggerated lever rotation (rad) at full squeeze
const TAU = Math.PI * 2;

// state: { t, compact, yaw, pitch, keyDit, keyDah }
export function emitMorsePaddle(R, state) {
  const compact = !!(state && state.compact);
  const detail = !compact;
  const t = (state && state.t) || 0;
  const amt = [clamp((state && state.keyDit) || 0, 0, 1), clamp((state && state.keyDah) || 0, 0, 1)];

  // Oblique camera: paddles (+z) reach toward the lower right, as if the key
  // sat on the desk in front of the operator.
  const ya = clamp(0.61 + 0.5 * ((state && state.yaw) || 0), 0.32, 0.92);
  const pa = clamp(0.5 + 0.5 * ((state && state.pitch) || 0), 0.3, 0.72);
  const sa = Math.sin(ya), ca = Math.cos(ya), sp = Math.sin(pa), cp = Math.cos(pa);
  const cx = compact ? 625 : 630;
  const cy = compact ? 318 : 635;
  const S = compact ? 1.18 : 1.7;
  const P = (x, y, z) => {
    const x1 = x * ca + z * sa;
    const z1 = -x * sa + z * ca;
    const y2 = y * cp - z1 * sp;
    const z2 = y * sp + z1 * cp;
    const f = (S * 2600) / (2600 - z2);
    return [cx + x1 * f, cy - y2 * f];
  };
  const W = compact ? 1.25 : 1;
  const seg = (a, b, c, r = 2.5, k = 1) => R.beam(P(a[0], a[1], a[2]), P(b[0], b[1], b[2]), c, r * W, k);
  const path = (pts, c, r, k, closed) => {
    for (let i = 1; i < pts.length; i++) seg(pts[i - 1], pts[i], c, r, k);
    if (closed && pts.length > 2) seg(pts[pts.length - 1], pts[0], c, r, k);
  };
  const dot = (p, c, r = 4, k = 1) => seg(p, p, c, r, k);

  // Upright cylinder (posts, feet): rim(s) plus the two silhouette edges.
  const post = (x, z, y0, y1, r, c, { top = true, rad = 2.2, k = 1 } = {}) => {
    const n = compact ? 8 : 14;
    const ring = (y, half) => {
      for (let i = 0; i < n; i++) {
        const a0 = (i / n) * TAU, a1 = ((i + 1) / n) * TAU, am = (a0 + a1) / 2;
        // Near half of a rim faces the viewer when its radial points along (-sa, ca).
        if (half && -Math.cos(am) * sa + Math.sin(am) * ca < 0) continue;
        seg([x + r * Math.cos(a0), y, z + r * Math.sin(a0)], [x + r * Math.cos(a1), y, z + r * Math.sin(a1)], c, rad, k);
      }
    };
    if (top) ring(y1, false);
    ring(y0, true);
    for (const s of [-1, 1]) seg([x + s * r * ca, y0, z + s * r * sa], [x + s * r * ca, y1, z + s * r * sa], c, rad, k);
  };

  // Zigzag coil spring between two points.
  const coil = (a, b, turns, w, c, rad, k) => {
    const pts = [a];
    for (let i = 1; i < turns * 2; i++) {
      const u = i / (turns * 2);
      pts.push([a[0] + (b[0] - a[0]) * u, a[1] + (b[1] - a[1]) * u + (i % 2 ? w : -w), a[2] + (b[2] - a[2]) * u]);
    }
    pts.push(b);
    path(pts, c, rad, k);
  };

  // --- Heavy base ----------------------------------------------------------
  const bx = 300, bz = 260, bh = 50;
  if (detail) {
    for (const [fx, fz] of [[-1, -1], [-1, 1], [1, 1]]) {
      post(fx * (bx - 48), fz * (bz - 48), -bh - 26, -bh, 30, BASE, { top: false, rad: 2, k: 0.7 });
    }
  }
  const bk = compact ? 0.7 : 1;
  path([[-bx, 0, -bz], [bx, 0, -bz], [bx, 0, bz], [-bx, 0, bz]], BASE, 2.9, bk, true);
  path([[-bx, 0, -bz], [-bx, -bh, -bz], [-bx, -bh, bz], [bx, -bh, bz], [bx, 0, bz]], BASE, 2.6, 0.85 * bk);
  seg([-bx, 0, bz], [-bx, -bh, bz], BASE, 2.6, 0.85 * bk);
  if (detail) {
    // Nameplate keyed with "dit dah".
    path([[-275, 0, 150], [-120, 0, 150], [-120, 0, 222], [-275, 0, 222]], STEEL, 1.7, 0.6, true);
    dot([-247, 0, 186], PADDLE, 4.6, 0.75);
    seg([-212, 0, 186], [-148, 0, 186], PADDLE, 3.4, 0.75);
  }

  // --- Rear post and tension spring ---------------------------------------
  const RC = [0, 95, -22]; // ring centre
  if (detail) {
    post(-78, -190, 0, 150, 20, STEEL, { rad: 2.1, k: 0.85 });
    coil([-78, 128, -190], [-10, 172, -30], 9, 9, CHROME, 1.6, 0.6);
  }

  // --- Ring bearing frame (axis along z) ----------------------------------
  const ringZ = (z, r, c, rad, k, vis) => {
    const n = compact ? 20 : 36;
    for (let i = 0; i < n; i++) {
      const a0 = (i / n) * TAU, a1 = ((i + 1) / n) * TAU, am = (a0 + a1) / 2;
      if (vis && !vis(Math.cos(am), Math.sin(am))) continue;
      seg([RC[0] + r * Math.cos(a0), RC[1] + r * Math.sin(a0), z], [RC[0] + r * Math.cos(a1), RC[1] + r * Math.sin(a1), z], c, rad, k);
    }
  };
  // Viewer direction projected on the ring plane.
  const dvx = -cp * sa, dvy = sp;
  const zf = 0, zb = -44, Ro = 95, Ri = 60;
  ringZ(zb, Ro, CHROME, 2.2, 0.7, (ux, uy) => ux * dvx + uy * dvy > 0);
  if (detail) ringZ(zb, Ri, STEEL, 1.7, 0.45, (ux, uy) => ux * dvx + uy * dvy < -0.25);
  {
    const sl = Math.hypot(sp, cp * sa) || 1;
    const ux = sp / sl, uy = (cp * sa) / sl;
    for (const s of [-1, 1]) seg([RC[0] + s * ux * Ro, RC[1] + s * uy * Ro, zf], [RC[0] + s * ux * Ro, RC[1] + s * uy * Ro, zb], CHROME, 2.2, 0.7);
  }
  ringZ(zf, Ro, CHROME, 2.9, 1);
  ringZ(zf, Ri, CHROME, 2.4, 0.9);
  if (detail) {
    for (let i = 0; i < 6; i++) {
      const a = Math.PI / 6 + (i * TAU) / 6;
      dot([RC[0] + 78 * Math.cos(a), RC[1] + 78 * Math.sin(a), zf], HOT, 3.4, 0.5 + 0.12 * Math.sin(t * 1.7 + i));
    }
  }

  // --- Lever arms, finger paddles, contact posts --------------------------
  const inner = [];
  for (const s of [-1, 1]) {
    const a = s < 0 ? amt[0] : amt[1];
    const th = -s * a * MAX_SWING;
    const st = Math.sin(th), ct = Math.cos(th);
    const piv = [s * 38, 95, 8];
    // Arm-local -> world (rotation about the vertical pivot pin).
    const L = (x, y, z) => [piv[0] + x * ct + z * st, piv[1] + y, piv[2] - x * st + z * ct];
    const armC = mix3(CHROME, HOT, 0.5 * a);

    // Contact post + adjusting screw in front of the arm's outer tip.
    const tip = L(s * 152, 0, 26);
    const px = s * 190, pz = 112, gap = 152 * Math.sin(MAX_SWING);
    const screwEnd = [px, 95, 34 + gap + 3];
    post(px, pz, 0, 128, 19, STEEL, { rad: 2.2, k: 0.9 });
    seg(screwEnd, [px, 95, pz - 19], BRASS, 2.6, 0.95);
    if (detail) {
      seg([px - 13, 128, pz], [px + 13, 128, pz], STEEL, 1.6, 0.7);
      seg([px, 95, pz + 19], [px, 95, pz + 46], BRASS, 2.6, 0.9);
      for (let i = 0; i < 4; i++) {
        const z = screwEnd[2] + 9 + i * 10;
        seg([px, 89, z], [px, 101, z + 4], BRASS, 1.4, 0.7);
      }
    }

    // Pivot pin, outer wing and the bar running forward to the paddle.
    dot(piv, HOT, 4.6, 0.9);
    const hw = detail ? 6 : 0;
    for (const dy of detail ? [-hw, hw] : [0]) {
      path([L(0, dy, 0), L(s * 60, dy, 2), tip.map((v, i) => (i === 1 ? v + dy : v))], armC, 2.3, 0.95);
      path([L(0, dy, 0), L(s * 6, dy, 60), L(s * 14, dy, 122)], armC, 2.3, 0.95);
    }
    if (detail) seg(tip.map((v, i) => (i === 1 ? v - hw : v)), tip.map((v, i) => (i === 1 ? v + hw : v)), armC, 2.3, 0.95);
    dot(tip, a > 0.5 ? HOT : BRASS, 3.6 + 2 * a, 0.8 + 0.2 * a);
    inner.push(L(s * 4, 0, 44));

    // Finger paddle: a flat plate standing on edge, drooping past the base.
    const padC = mix3(PADDLE, HOT, 0.75 * a);
    const outline = [[102, 23], [327, 23], [327, -117], [297, -117], [102, -15]];
    const faces = detail ? [s * 9, s * 19] : [s * 14];
    for (const fxo of faces) {
      path(outline.map(([z, y]) => L(fxo, y, z)), padC, 2.7 + 0.9 * a, 0.9 + 0.1 * a, true);
    }
    if (detail) {
      for (const [z, y] of outline) seg(L(faces[0], y, z), L(faces[1], y, z), padC, 1.8, 0.75);
      dot(L(s * 19, 8, 122), HOT, 3.6, 0.8);
      dot(L(s * 19, -8, 150), HOT, 3.6, 0.8);
    }
    if (a > 0.04) {
      // Pressed: the plate lights up with a few hatch strokes.
      for (let i = 1; i <= 3; i++) {
        const z = 327 - i * 48;
        const yb = -117 + Math.max(0, (297 - z) * (102 / 195));
        seg(L(faces[0], 23, z), L(faces[0], yb, z), HOT, 2.0, 0.85 * a);
      }
    }

    // Contact spark where the arm tip meets the screw.
    if (a > 0.55) {
      const c = P(screwEnd[0], screwEnd[1], screwEnd[2]);
      const k = (a - 0.55) / 0.45;
      for (let i = 0; i < 5; i++) {
        const ang = i * 1.2566 + t * 23 + s;
        const len = (compact ? 20 : 30) * (0.55 + 0.45 * Math.sin(t * 61 + i * 2.1)) * k;
        R.beam(c, [c[0] + len * Math.cos(ang), c[1] + len * Math.sin(ang)], HOT, 1.8 * W, k);
      }
      R.beam(c, c, HOT, 6 * W, k);
    }
  }
  // Return spring between the two arms (compresses as either paddle closes).
  if (detail && inner.length === 2) coil(inner[0], inner[1], 5, 7, STEEL, 1.5, 0.75);
}
