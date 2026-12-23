// Ratchet avatar "TV set" — a faithful, zero-dependency raw-WebGL port of the
// wireframe talking-head prototype, structured as a multi-bot channel display.
//
// No CDN, no three.js, no external imports. WebGL2 is requested first, then
// WebGL1 with OES_standard_derivatives, then a clean 2D-canvas pixelated
// wireframe fallback so headless / software-GL environments never crash.
//
// The SPA embeds this as a plain ES module (web/avatar.js). It exposes:
//   avatarTV             — mount/setVisible/setSampleSpeech/syncMeta/...
//   registerAvatarHead   — register a per-bot head builder by id
//   resolveBotChannel    — channel number / head id for a bot

import {
  GoldeneyeSharedRenderer,
  normalizeGoldeneyeConfig,
  GOLDENEYE_PRESETS,
  GOLDENEYE_SHAPES,
} from "./goldeneye.js";
import {
  RATCHET_GLYPHS,
  normalizeRatchetTitleText,
  measureRatchetTitle,
  emitRatchetTitle,
} from "./ratchet-font.js";
import {
  RATCHET_THEMES,
  RATCHET_HEAD_SHAPES,
  RATCHET_TORSO_SHAPES,
  RATCHET_CHEST_STYLES,
  RATCHET_CHEST_ICONS,
  pickRandomRatchetTheme,
  normalizeRatchetConfig,
  resolveRatchetPalette,
  resolveRatchetMorph,
  morphHead3D,
  morphTorso2D,
  emitRatchetChestPlate,
  compileSvgToBeams,
} from "./ratchet-custom.js";
import { MorseKeyer, emitMorsePaddle } from "./morse-paddle.js";
import { emitOscilloscope } from "./oscilloscope.js";
import { CrtHeadRenderer, drawCrtHead2D, CRT_RES, CRT_COMPACT_RES } from "./crt-head.js";
import { NixieHeadRenderer, drawNixieHead2D, NIXIE_COMPACT_RES } from "./nixie-head.js";
import { TraceHeadRenderer, drawTraceHead2D, TRACE_COMPACT_RES } from "./trace-head.js";
import { CreaseHeadRenderer, drawCreaseHead2D, CREASE_COMPACT_RES, creaseTurning } from "./crease-head.js";
import { ShaderHeadPresenter, drawShaderHead2D, shaderLookKey, shaderState, shaderInfo, setShadersAllowed, onShaderResult } from "./shader-head.js";
import { emitEcho } from "./echo.js";
import { emitAxiom } from "./axiom.js";
import { PHOSPHOR_THEME_KEYS, phosphorThemesFor, phosphorThemeId } from "./phosphor-themes.js";

// ---------------------------------------------------------------------------
// Tiny vector / matrix math (three.js is intentionally not imported)
// ---------------------------------------------------------------------------

class V3 {
  constructor(x = 0, y = 0, z = 0) {
    this.x = x;
    this.y = y;
    this.z = z;
  }
  set(x, y, z) {
    this.x = x;
    this.y = y;
    this.z = z;
    return this;
  }
  copy(v) {
    this.x = v.x;
    this.y = v.y;
    this.z = v.z;
    return this;
  }
  clone() {
    return new V3(this.x, this.y, this.z);
  }
  length() {
    return Math.hypot(this.x, this.y, this.z);
  }
  lengthSq() {
    return this.x * this.x + this.y * this.y + this.z * this.z;
  }
  normalize() {
    const l = this.length();
    if (l > 1e-12) {
      this.x /= l;
      this.y /= l;
      this.z /= l;
    } else {
      this.x = this.y = this.z = 0;
    }
    return this;
  }
  distanceToSquared(v) {
    const dx = this.x - v.x;
    const dy = this.y - v.y;
    const dz = this.z - v.z;
    return dx * dx + dy * dy + dz * dz;
  }
  dot(v) {
    return this.x * v.x + this.y * v.y + this.z * v.z;
  }
  subVectors(a, b) {
    this.x = a.x - b.x;
    this.y = a.y - b.y;
    this.z = a.z - b.z;
    return this;
  }
  crossVectors(a, b) {
    const ax = a.x, ay = a.y, az = a.z;
    const bx = b.x, by = b.y, bz = b.z;
    this.x = ay * bz - az * by;
    this.y = az * bx - ax * bz;
    this.z = ax * by - ay * bx;
    return this;
  }
  addScaledVector(v, s) {
    this.x += v.x * s;
    this.y += v.y * s;
    this.z += v.z * s;
    return this;
  }
  add(v) {
    this.x += v.x;
    this.y += v.y;
    this.z += v.z;
    return this;
  }
  sub(v) {
    this.x -= v.x;
    this.y -= v.y;
    this.z -= v.z;
    return this;
  }
  cross(v) {
    return this.crossVectors(this.clone(), v);
  }
}

const ss = (a, b, x) => {
  const t = Math.min(1, Math.max(0, (x - a) / (b - a)));
  return t * t * (3 - 2 * t);
};
const G = (v) => Math.exp(-v);
const lerp = (a, b, t) => a + (b - a) * t;
const clamp = (x, a, b) => Math.min(b, Math.max(a, x));

// Mulberry32-style RNG, identical to the prototype's `rng`.
function rng(a) {
  return () => {
    a |= 0;
    a = (a + 0x6d2b79f5) | 0;
    let t = Math.imul(a ^ (a >>> 15), 1 | a);
    t = (t + Math.imul(t ^ (t >>> 7), 61 | t)) ^ t;
    return ((t ^ (t >>> 14)) >>> 0) / 4294967296;
  };
}

// Euler 'XYZ' rotation matrix (column-major 3x3), matching three.js
// Matrix4.makeRotationFromEuler for the default 'XYZ' order (R = Rx*Ry*Rz).
function mat3FromEulerXYZ(rx, ry, rz) {
  const a = Math.cos(rx), b = Math.sin(rx);
  const c = Math.cos(ry), d = Math.sin(ry);
  const e = Math.cos(rz), f = Math.sin(rz);
  const ae = a * e, af = a * f, be = b * e, bf = b * f;
  const m = new Float32Array(9);
  m[0] = c * e;
  m[1] = af + be * d;
  m[2] = bf - ae * d;
  m[3] = -c * f;
  m[4] = ae - bf * d;
  m[5] = be + af * d;
  m[6] = d;
  m[7] = -b * c;
  m[8] = a * c;
  return m;
}

// Perspective projection (column-major 4x4), matching three.js PerspectiveCamera.
function makePerspective(fov, aspect, near, far) {
  const top = near * Math.tan(fov / 2);
  const height = 2 * top;
  const width = height * aspect;
  const m = new Float32Array(16);
  m[0] = (2 * near) / width;
  m[5] = (2 * near) / height;
  m[10] = -(far + near) / (far - near);
  m[11] = -1;
  m[14] = (-2 * far * near) / (far - near);
  m[15] = 0;
  return m;
}

function makeTranslation(tx, ty, tz) {
  const m = new Float32Array(16);
  m[0] = m[5] = m[10] = m[15] = 1;
  m[12] = tx;
  m[13] = ty;
  m[14] = tz;
  return m;
}

// Pivot model matrix = T(p) * R * T(-p), i.e. rotate about the pivot point.
function makePivotModel(R9, px, py, pz) {
  const m = new Float32Array(16);
  m[0] = R9[0]; m[1] = R9[1]; m[2] = R9[2]; m[3] = 0;
  m[4] = R9[3]; m[5] = R9[4]; m[6] = R9[5]; m[7] = 0;
  m[8] = R9[6]; m[9] = R9[7]; m[10] = R9[8]; m[11] = 0;
  const tx = px - (R9[0] * px + R9[3] * py + R9[6] * pz);
  const ty = py - (R9[1] * px + R9[4] * py + R9[7] * pz);
  const tz = pz - (R9[2] * px + R9[5] * py + R9[8] * pz);
  m[12] = tx; m[13] = ty; m[14] = tz; m[15] = 1;
  return m;
}

function quatFromUnitVectors(from, to) {
  let r = from.dot(to) + 1;
  let q;
  if (r < 1e-6) {
    if (Math.abs(from.x) < 0.9) q = { x: 1, y: 0, z: 0, w: 0 };
    else if (Math.abs(from.y) < 0.9) q = { x: 0, y: 1, z: 0, w: 0 };
    else q = { x: 0, y: 0, z: 1, w: 0 };
  } else {
    q = {
      x: from.y * to.z - from.z * to.y,
      y: from.z * to.x - from.x * to.z,
      z: from.x * to.y - from.y * to.x,
      w: r,
    };
  }
  const l = Math.hypot(q.x, q.y, q.z, q.w) || 1;
  q.x /= l; q.y /= l; q.z /= l; q.w /= l;
  return q;
}

function rotateByQuat(v, q) {
  const ux = q.x, uy = q.y, uz = q.z, w = q.w;
  const cx = uy * v.z - uz * v.y, cy = uz * v.x - ux * v.z, cz = ux * v.y - uy * v.x;
  const dx = uy * cz - uz * cy, dy = uz * cx - ux * cz, dz = ux * cy - uy * cx;
  return new V3(v.x + 2 * (w * cx + dx), v.y + 2 * (w * cy + dy), v.z + 2 * (w * cz + dz));
}

// ---------------------------------------------------------------------------
// Exact prototype constants
// ---------------------------------------------------------------------------

const RES = 80; // offscreen/canvas internal resolution in pixels
const PIVOT = { x: 0, y: -0.7, z: -0.12 };
const EYE = { x: 0.29, y: -0.01, hw: 0.165, up: 0.072, lo: 0.05 };
const MOUTH = { y: -0.551, w: 0.25 };
const CREASE = Math.cos(0.8);
const LINE = [0.25, 0.94, 1.0]; // CYAN outline
const LINE2 = [0.1, 0.52, 0.72]; // TEAL outline (neck)
const GREEN = [0.3, 1.0, 0.69];
const NECK_Z = -0.14;
const REST = [0, 0.3, 0];

const ID3 = new Float32Array([1, 0, 0, 0, 1, 0, 0, 0, 1]);
const ID4 = new Float32Array([1, 0, 0, 0, 0, 1, 0, 0, 0, 0, 1, 0, 0, 0, 0, 1]);

// Camera: PerspectiveCamera(20, 1, 0.1, 100) at (0,-0.1,6.66) looking at (0,-0.1,0).
const PROJ = makePerspective((20 * Math.PI) / 180, 1, 0.1, 100);
const VIEW = makeTranslation(0, 0.1, -6.66);

// ---------------------------------------------------------------------------
// Head profile and geometry
// ---------------------------------------------------------------------------

function prof(T) {
  return (y) => {
    let i = 0;
    while (i < T.length - 2 && y < T[i + 1][0]) i++;
    const A = T[i], B = T[i + 1];
    const h = B[0] - A[0];
    const t = clamp((y - A[0]) / h, 0, 1);
    const P = T[Math.max(i - 1, 0)];
    const N = T[Math.min(i + 2, T.length - 1)];
    const out = [];
    const t2 = t * t, t3 = t2 * t;
    for (let k = 1; k < A.length; k++) {
      const mA = (B[k] - P[k]) / (B[0] - P[0]);
      const mB = (N[k] - A[k]) / (N[0] - A[0]);
      out.push(
        (2 * t3 - 3 * t2 + 1) * A[k] + (t3 - 2 * t2 + t) * h * mA + (-2 * t3 + 3 * t2) * B[k] + (t3 - t2) * h * mB
      );
    }
    return out;
  };
}

// rows: [y, half-width, front z, back z, z of widest point]
const HEAD = prof([
  [1.0, 0.0, -0.1, -0.1, -0.1],
  [0.97, 0.27, 0.16, -0.38, -0.1],
  [0.91, 0.46, 0.36, -0.58, -0.1],
  [0.82, 0.58, 0.52, -0.72, -0.1],
  [0.73, 0.655, 0.6, -0.79, -0.1],
  [0.6, 0.715, 0.68, -0.86, -0.1],
  [0.49, 0.75, 0.73, -0.9, -0.1],
  [0.37, 0.76, 0.76, -0.92, -0.1],
  [0.22, 0.745, 0.785, -0.92, -0.1],
  [0.12, 0.72, 0.8, -0.91, -0.1],
  [0.02, 0.68, 0.75, -0.88, -0.09],
  [-0.1, 0.64, 0.755, -0.83, -0.08],
  [-0.22, 0.61, 0.765, -0.76, -0.08],
  [-0.35, 0.59, 0.78, -0.66, -0.07],
  [-0.45, 0.575, 0.8, -0.57, -0.06],
  [-0.55, 0.555, 0.79, -0.5, -0.05],
  [-0.65, 0.525, 0.75, -0.42, -0.03],
  [-0.72, 0.49, 0.75, -0.15, 0.0],
  [-0.8, 0.455, 0.77, 0.05, 0.14],
  [-0.87, 0.4, 0.76, 0.2, 0.26],
  [-0.93, 0.32, 0.73, 0.36, 0.4],
  [-0.98, 0.21, 0.67, 0.48, 0.52],
  [-1.0, 0.0, 0.58, 0.58, 0.58],
]);

const NECK = prof([
  [-0.5, 0.46, 0.22, -0.56],
  [-0.8, 0.47, 0.25, -0.57],
  [-0.97, 0.48, 0.28, -0.59],
  [-1.05, 0.5, 0.29, -0.61],
  [-1.15, 0.7, 0.3, -0.64],
  [-1.25, 0.96, 0.32, -0.67],
  [-1.39, 1.27, 0.36, -0.7],
  [-1.6, 1.7, 0.44, -0.72],
  [-1.85, 2.0, 0.52, -0.7],
  [-2.6, 2.1, 0.6, -0.66],
]);

function feat(x, y) {
  const ax = Math.abs(x);
  let d =
    0.05 * G(((y - 0.14) / 0.055) ** 2) * ss(0.58, 0.36, ax) * ss(0.03, 0.14, ax) -
    0.09 * G(((ax - EYE.x) / 0.14) ** 2 + ((y - EYE.y) / 0.085) ** 2) +
    0.05 * G(((ax - 0.41) / 0.11) ** 2 + ((y + 0.18) / 0.09) ** 2) -
    0.03 * G(((ax - 0.37) / 0.1) ** 2 + ((y + 0.46) / 0.13) ** 2) +
    0.045 * G((x / 0.2) ** 2 + ((y + 0.505) / 0.04) ** 2) +
    0.045 * G((x / 0.17) ** 2 + ((y + 0.605) / 0.04) ** 2) -
    0.02 * G((x / 0.2) ** 2 + ((y + 0.69) / 0.035) ** 2) +
    0.03 * G((x / 0.16) ** 2 + ((y + 0.82) / 0.07) ** 2);
  const t = clamp((0.05 - y) / 0.38, 0, 1);
  const h = y > -0.33 ? 0.28 * t ** 1.15 : 0.28 * ss(-0.44, -0.33, y);
  return d + h * G((x / (0.045 + 0.075 * t)) ** 2);
}

const pw = (y) => lerp(2.0, 2.4, ss(0.3, -0.5, y));

function headPt(th, y) {
  const [w, f, b, c] = HEAD(y);
  const e = 2 / pw(y);
  const s = Math.sin(th), co = Math.cos(th);
  const x = Math.max(w, 0) * Math.sign(s) * Math.abs(s) ** e;
  const cz = Math.sign(co) * Math.abs(co) ** e;
  let z = c + (co >= 0 ? f - c : c - b) * cz;
  if (co > 0) z += feat(x, y) * ss(0.15, 0.6, cz);
  return new V3(x, y, z);
}

function front(x, y) {
  const [w, f, , c] = HEAD(y);
  const p = pw(y);
  const s = clamp(Math.abs(x) / Math.max(w, 1e-4), 0, 1) ** (p / 2);
  const cz = Math.sqrt(1 - s * s) ** (2 / p);
  return new V3(x, y, c + (f - c) * cz + feat(x, y) * ss(0.15, 0.6, cz));
}

const lidUp = (u) => 0.012 * u + EYE.up * Math.max(1 - u * u, 0) ** 0.75;
const lidLo = (u) => 0.012 * u - EYE.lo * Math.max(1 - u * u, 0);

function delaunay(P) {
  const n = P.length;
  let x0 = 1e9, x1 = -1e9, y0 = 1e9, y1 = -1e9;
  for (const [x, y] of P) {
    x0 = Math.min(x0, x); x1 = Math.max(x1, x);
    y0 = Math.min(y0, y); y1 = Math.max(y1, y);
  }
  const d = Math.max(x1 - x0, y1 - y0) * 20;
  const mx = (x0 + x1) / 2, my = (y0 + y1) / 2;
  const Q = P.concat([[mx - d, my - d], [mx + d, my - d], [mx, my + d]]);
  const mk = (a, b, c) => {
    const [ax, ay] = Q[a], [bx, by] = Q[b], [cx, cy] = Q[c];
    const D = 2 * (ax * (by - cy) + bx * (cy - ay) + cx * (ay - by));
    const a2 = ax * ax + ay * ay, b2 = bx * bx + by * by, c2 = cx * cx + cy * cy;
    const ux = (a2 * (by - cy) + b2 * (cy - ay) + c2 * (ay - by)) / D;
    const uy = (a2 * (cx - bx) + b2 * (ax - cx) + c2 * (bx - ax)) / D;
    return { a, b, c, ux, uy, r: (ax - ux) ** 2 + (ay - uy) ** 2 };
  };
  let T = [mk(n, n + 1, n + 2)];
  for (let i = 0; i < n; i++) {
    const [px, py] = Q[i];
    const E = new Map();
    const keep = [];
    for (const t of T) {
      if ((px - t.ux) ** 2 + (py - t.uy) ** 2 < t.r) {
        for (const [u, v] of [[t.a, t.b], [t.b, t.c], [t.c, t.a]]) {
          const k = u < v ? u * 4096 + v : v * 4096 + u;
          if (E.has(k)) E.delete(k);
          else E.set(k, [u, v]);
        }
      } else keep.push(t);
    }
    for (const [u, v] of E.values()) keep.push(mk(u, v, i));
    T = keep;
  }
  return T.filter((t) => t.a < n && t.b < n && t.c < n).map((t) => [t.a, t.b, t.c]);
}

function buildHead(coarse) {
  const rnd = rng(coarse ? 7 : 11);
  const pts = [];
  const add = (p, tag = 0) => {
    p.tag = tag;
    pts.push(p);
    return p;
  };
  const F = (x, y, tag = 0) => {
    add(front(x, y), tag);
    if (x > 0) add(front(-x, y), tag);
  };
  add(new V3(0, 1, -0.1));
  add(new V3(0, -1, 0.58));
  const xs = coarse ? [0, 0.09, 0.18] : [0, 0.062, 0.124, 0.186];
  if (coarse) {
    [[0, 0.04], [0, -0.15], [0, -0.33], [0, -0.43], [0.065, -0.07], [0.13, -0.37], [0.17, -0.2]].forEach((p) => F(...p));
    for (const u of [-1, -0.35, 0.35, 1]) F(EYE.x + u * EYE.hw * 1.06, EYE.y + lidUp(u) + 0.012);
    for (const u of [-0.35, 0.35]) F(EYE.x + u * EYE.hw, EYE.y + lidLo(u) - 0.012);
    [[0.12, 0.17], [0.33, 0.24], [0.54, 0.15], [0.44, -0.17], [0.3, -0.24]].forEach((p) => F(...p));
    [[0, -0.485], [0.14, -0.495], [0, -0.645], [0.15, -0.61], [0, -0.75], [0, -0.87], [0.2, -0.82]].forEach((p) => F(...p));
  } else {
    [[0, 0.04], [0, -0.09], [0, -0.21], [0, -0.33], [0, -0.43], [0.05, -0.06], [0.085, -0.2], [0.125, -0.37], [0.06, -0.42], [0.17, -0.28]].forEach((p) => F(...p));
    for (const u of [-1, -0.5, 0, 0.5, 1]) F(EYE.x + u * EYE.hw * 1.04, EYE.y + lidUp(u) + 0.008);
    for (const u of [-0.5, 0, 0.5]) F(EYE.x + u * EYE.hw, EYE.y + lidLo(u) - 0.008);
    [[0.13, 0.14], [0.25, 0.19], [0.38, 0.2], [0.5, 0.15]].forEach((p) => F(...p));
    [[0, -0.495], [0.07, -0.48], [0.16, -0.505], [0, -0.635], [0.1, -0.625], [0.19, -0.595], [0, -0.74], [0, -0.86]].forEach((p) => F(...p));
  }
  for (const x of xs) {
    F(x, MOUTH.y + 0.008, 1);
    F(x, MOUTH.y - 0.008, 2);
  }
  F(MOUTH.w, MOUTH.y, 3);
  const R = coarse ? [0.3, 0.25, 0.17] : [0.22, 0.14, 0.075];
  const rad = (p) => {
    const ax = Math.abs(p.x), y = p.y, z = p.z;
    let r = lerp(R[0], R[1], ss(0.05, 0.45, z) * ss(0.45, 0.2, y));
    if (z > 0.3) {
      r = lerp(
        r, R[2],
        Math.max(
          G(((ax - EYE.x) / 0.2) ** 2 + ((y - EYE.y) / 0.14) ** 2),
          G((ax / 0.2) ** 2 + ((y + 0.28) / 0.2) ** 2),
          G((ax / 0.3) ** 2 + ((y + 0.56) / 0.13) ** 2)
        )
      );
    }
    return r;
  };
  const skip = (p) => {
    if (p.y / p.length() < -0.97) return true;
    if (p.z > 0.3) {
      const ax = Math.abs(p.x), u = (ax - EYE.x) / EYE.hw, ey = p.y - EYE.y;
      if (Math.abs(u) < 1.07 && ey < lidUp(u) + 0.02 && ey > lidLo(u) - 0.02) return true;
      if (ax < MOUTH.w + 0.02 && Math.abs(p.y - MOUTH.y) < 0.03) return true;
    }
    return false;
  };
  const far = (p, r) => {
    const r2 = r * r;
    for (const q of pts) if (q.distanceToSquared(p) < r2) return false;
    return true;
  };
  for (let i = 0; i < 800; i++) {
    const p = headPt(rnd() < 0.5 ? 0 : Math.PI, lerp(-1, 1, rnd()));
    p.x = 0;
    if (!skip(p) && far(p, rad(p))) add(p);
  }
  for (let i = 0; i < 16000; i++) {
    const p = headPt(rnd() * Math.PI, lerp(-1, 1, rnd()));
    const r = rad(p);
    if (p.x < r * 0.5 || skip(p) || !far(p, r)) continue;
    add(p);
    add(new V3(-p.x, p.y, p.z));
  }
  const tris = delaunay(
    pts.map((p) => {
      const d = p.clone().normalize();
      const k = 1 / (1 + d.y);
      return [d.x * k + (rnd() - 0.5) * 1e-6, d.z * k + (rnd() - 0.5) * 1e-6];
    })
  );
  const jawW = (p) => {
    if (p.tag === 1 || p.tag === 3) return 0;
    if (p.tag === 2) return lerp(1, 0.55, ss(0.1, 0.2, Math.abs(p.x)));
    const zt = clamp((p.z + 0.1) / 0.8, 0, 1);
    const yb = lerp(-0.28, MOUTH.y, zt);
    const band = lerp(0.16, 0.03, zt * zt);
    return ss(yb, yb - band, p.y) * ss(-0.15, 0.1, p.z) * lerp(0.5, 1, ss(0, 0.14, Math.hypot(Math.abs(p.x) - MOUTH.w, p.y - MOUTH.y)));
  };
  const n = tris.length * 3;
  const pos = new Float32Array(n * 3);
  const jaw = new Float32Array(n);
  const strip = new Float32Array(n);
  const row = new Float32Array(n);
  const ab = new V3(), ac = new V3(), nn = new V3();
  tris.forEach((t, ti) => {
    let [a, b, c] = t.map((i) => pts[i]);
    nn.crossVectors(ab.subVectors(b, a), ac.subVectors(c, a));
    if (nn.dot(a) + nn.dot(b) + nn.dot(c) < 0) [b, c] = [c, b];
    const v = [a, b, c];
    const tags = v.map((p) => p.tag);
    const isStrip = tags.every((g) => g > 0) && tags.includes(1) && tags.includes(2);
    v.forEach((p, k) => {
      const o = ti * 3 + k;
      pos.set([p.x, p.y, p.z], o * 3);
      jaw[o] = jawW(p);
      strip[o] = isStrip ? 1 : 0;
      row[o] = p.tag === 2 ? 1 : p.tag === 3 ? 0.5 : 0;
    });
  });
  return { position: pos, aJaw: jaw, aStrip: strip, aRow: row, count: n };
}

// Vertex-welded smooth normals, light slots, and (for faceted) barycentric
// edge coordinates + single-owner edge weights. All geometry is non-indexed.
function prep(geo, flat) {
  const pos = geo.position;
  const n = geo.count;
  const keys = new Array(n);
  for (let i = 0; i < n; i++) {
    keys[i] = Math.round(pos[i * 3] * 1e4) + "," + Math.round(pos[i * 3 + 1] * 1e4) + "," + Math.round(pos[i * 3 + 2] * 1e4);
  }
  const acc = new Map();
  const a = new V3(), b = new V3(), c = new V3();
  for (let t = 0; t < n; t += 3) {
    a.set(pos[t * 3], pos[t * 3 + 1], pos[t * 3 + 2]);
    b.set(pos[(t + 1) * 3], pos[(t + 1) * 3 + 1], pos[(t + 1) * 3 + 2]);
    c.set(pos[(t + 2) * 3], pos[(t + 2) * 3 + 1], pos[(t + 2) * 3 + 2]);
    const cr = b.clone().sub(a).cross(c.clone().sub(a));
    for (let k = 0; k < 3; k++) {
      const key = keys[t + k];
      let v = acc.get(key);
      if (!v) {
        v = new V3();
        acc.set(key, v);
      }
      v.add(cr);
    }
  }
  const normal = new Float32Array(n * 3);
  for (let i = 0; i < n; i++) {
    const v = acc.get(keys[i]).clone().normalize();
    normal[i * 3] = v.x;
    normal[i * 3 + 1] = v.y;
    normal[i * 3 + 2] = v.z;
  }
  geo.normal = normal;
  geo.aAO = new Float32Array(n).fill(1);
  geo.aSh = new Float32Array(n).fill(1);
  geo.keys = keys;
  geo.flat = !!flat;
  if (flat) {
    const bary = new Float32Array(n * 3);
    const aEdge = new Float32Array(n * 3);
    const first = new Map();
    const fn = [];
    const ek = (t, k) => {
      const p = keys[t + ((k + 1) % 3)];
      const q = keys[t + ((k + 2) % 3)];
      return p < q ? p + "|" + q : q + "|" + p;
    };
    for (let t = 0; t < n; t += 3) {
      a.set(pos[t * 3], pos[t * 3 + 1], pos[t * 3 + 2]);
      b.set(pos[(t + 1) * 3], pos[(t + 1) * 3 + 1], pos[(t + 1) * 3 + 2]);
      c.set(pos[(t + 2) * 3], pos[(t + 2) * 3 + 1], pos[(t + 2) * 3 + 2]);
      const fnormal = b.clone().sub(a).cross(c.clone().sub(a)).normalize();
      fn[t] = fnormal;
      for (let k = 0; k < 3; k++) {
        const e = ek(t, k);
        const f = first.get(e);
        if (f) f.fold = f.n.dot(fnormal);
        else first.set(e, { t, n: fnormal.clone(), fold: 1 });
      }
    }
    for (let t = 0; t < n; t += 3) {
      for (let k = 0; k < 3; k++) {
        bary[(t + k) * 3 + k] = 1;
        const f = first.get(ek(t, k));
        if (f.t === t) {
          for (let j = 0; j < 3; j++) aEdge[(t + j) * 3 + k] = f.fold < CREASE ? 1 : 0.5;
        }
      }
    }
    geo.bary = bary;
    geo.aEdge = aEdge;
  }
  return geo;
}

// Three.js-compatible UV sphere, non-indexed, outward wound.
function sphereGeo(radius, wSeg, hSeg) {
  const phiStart = 0, phiLength = Math.PI * 2, thetaStart = 0, thetaLength = Math.PI;
  const grid = [];
  for (let iy = 0; iy <= hSeg; iy++) {
    const v = iy / hSeg;
    const row = [];
    for (let ix = 0; ix <= wSeg; ix++) {
      const u = ix / wSeg;
      const x = -radius * Math.cos(phiStart + u * phiLength) * Math.sin(thetaStart + v * thetaLength);
      const y = radius * Math.cos(thetaStart + v * thetaLength);
      const z = radius * Math.sin(phiStart + u * phiLength) * Math.sin(thetaStart + v * thetaLength);
      row.push(new V3(x, y, z));
    }
    grid.push(row);
  }
  const tris = [];
  const push = (a, b, c) => {
    const ab = b.clone().sub(a), ac = c.clone().sub(a);
    const nrm = ab.cross(ac);
    const cent = new V3((a.x + b.x + c.x) / 3, (a.y + b.y + c.y) / 3, (a.z + b.z + c.z) / 3);
    if (nrm.dot(cent) < 0) {
      const tmp = b;
      b = c;
      c = tmp;
    }
    tris.push(a, b, c);
  };
  for (let iy = 0; iy < hSeg; iy++) {
    for (let ix = 0; ix < wSeg; ix++) {
      const a = grid[iy][ix + 1], b = grid[iy][ix], c = grid[iy + 1][ix], d = grid[iy + 1][ix + 1];
      if (iy !== 0) push(a, b, d);
      if (iy !== hSeg - 1) push(b, c, d);
    }
  }
  const pos = new Float32Array(tris.length * 3);
  let o = 0;
  for (const p of tris) {
    pos[o++] = p.x;
    pos[o++] = p.y;
    pos[o++] = p.z;
  }
  return { position: pos, count: tris.length };
}

function earGeo(flat, s) {
  const geo = sphereGeo(1, flat ? 5 : 8, flat ? 4 : 6);
  const pos = geo.position;
  for (let i = 0; i < geo.count; i++) {
    const ox = pos[i * 3], oy = pos[i * 3 + 1], oz = pos[i * 3 + 2];
    pos[i * 3] = ox * 0.05;
    pos[i * 3 + 1] = oy * 0.25;
    pos[i * 3 + 2] = oz * 0.17 * (1 + 0.3 * oy);
  }
  const Re = mat3FromEulerXYZ(0, -s * 0.8, -s * 0.08);
  const tx = s * 0.645, ty = -0.2, tz = -0.15;
  for (let i = 0; i < geo.count; i++) {
    const x = pos[i * 3], y = pos[i * 3 + 1], z = pos[i * 3 + 2];
    const rx = Re[0] * x + Re[3] * y + Re[6] * z;
    const ry = Re[1] * x + Re[4] * y + Re[7] * z;
    const rz = Re[2] * x + Re[5] * y + Re[8] * z;
    pos[i * 3] = rx + tx;
    pos[i * 3 + 1] = ry + ty;
    pos[i * 3 + 2] = rz + tz;
  }
  return prep(geo, flat);
}

function neckPt(th, y) {
  const [w, f, b] = NECK(y);
  const e = 2 / (2.3 - 0.95 * ss(-1.0, -1.12, y) + 0.65 * ss(-1.3, -1.8, y));
  const s = Math.sin(th), co = Math.cos(th);
  return new V3(w * Math.sign(s) * Math.abs(s) ** e, y, NECK_Z + (co >= 0 ? f - NECK_Z : NECK_Z - b) * Math.sign(co) * Math.abs(co) ** e);
}

function collarPt(th, v, k = 1) {
  const h = ((1 + Math.cos(th)) / 2) ** 1.5;
  const p = neckPt(th, -0.97);
  k *= lerp(1.06, 1.3, v);
  return new V3(p.x * k, lerp(-0.98 - 0.12 * h, -1.09 - 0.27 * h, v), NECK_Z + (p.z - NECK_Z) * k);
}

function ringGeo(rows, N, pt) {
  const out = [];
  const ab = new V3(), ac = new V3(), nn = new V3(), ax = new V3();
  const tri = (a, b, c) => {
    nn.crossVectors(ab.subVectors(b, a), ac.subVectors(c, a));
    ax.set(a.x + b.x + c.x, 0.6, a.z + b.z + c.z - 3 * NECK_Z);
    out.push(a, ...(nn.dot(ax) < 0 ? [c, b] : [b, c]));
  };
  const ring = (j) => Array.from({ length: N + 1 }, (_, i) => pt(((i + (j % 2) * 0.5) / N) * Math.PI * 2, rows[j]));
  for (let j = 0; j < rows.length - 1; j++) {
    const A = ring(j), B = ring(j + 1);
    for (let i = 0; i < N; i++) {
      if (j % 2 === 0) {
        tri(A[i], B[i], A[i + 1]);
        tri(A[i + 1], B[i], B[i + 1]);
      } else {
        tri(A[i], B[i], B[i + 1]);
        tri(A[i], B[i + 1], A[i + 1]);
      }
    }
  }
  const pos = new Float32Array(out.length * 3);
  let o = 0;
  for (const v of out) {
    pos[o++] = v.x;
    pos[o++] = v.y;
    pos[o++] = v.z;
  }
  return { position: pos, count: out.length };
}

// ---------------------------------------------------------------------------
// Ray-triangle helpers (Möller–Trumbore) for on-surface accents
// ---------------------------------------------------------------------------

function rayTriangle(ox, oy, oz, dx, dy, dz, ax, ay, az, bx, by, bz, cx, cy, cz) {
  const e1x = bx - ax, e1y = by - ay, e1z = bz - az;
  const e2x = cx - ax, e2y = cy - ay, e2z = cz - az;
  const px = dy * e2z - dz * e2y, py = dz * e2x - dx * e2z, pz = dx * e2y - dy * e2x;
  const det = e1x * px + e1y * py + e1z * pz;
  if (det > -1e-10 && det < 1e-10) return null;
  const inv = 1 / det;
  const tx = ox - ax, ty = oy - ay, tz = oz - az;
  const u = (tx * px + ty * py + tz * pz) * inv;
  if (u < 0 || u > 1) return null;
  const qx = ty * e1z - tz * e1y, qy = tz * e1x - tx * e1z, qz = tx * e1y - ty * e1x;
  const v = (dx * qx + dy * qy + dz * qz) * inv;
  if (v < 0 || u + v > 1) return null;
  return (e2x * qx + e2y * qy + e2z * qz) * inv;
}

function onHead(headGeo, x, y, lift = 0.016) {
  const P = front(x, y);
  const dir = new V3(0, clamp(y, -0.5, 0.4) * 0.6, -0.1).sub(P).normalize();
  const ox = P.x - 0.5 * dir.x, oy = P.y - 0.5 * dir.y, oz = P.z - 0.5 * dir.z;
  const pos = headGeo.position;
  const n = headGeo.count;
  let bestT = Infinity;
  let hitN = null;
  for (let t = 0; t < n; t += 3) {
    const ax = pos[t * 3], ay = pos[t * 3 + 1], az = pos[t * 3 + 2];
    const bx = pos[(t + 1) * 3], by = pos[(t + 1) * 3 + 1], bz = pos[(t + 1) * 3 + 2];
    const cx = pos[(t + 2) * 3], cy = pos[(t + 2) * 3 + 1], cz = pos[(t + 2) * 3 + 2];
    const tt = rayTriangle(ox, oy, oz, dir.x, dir.y, dir.z, ax, ay, az, bx, by, bz, cx, cy, cz);
    if (tt !== null && tt > 1e-6 && tt < bestT) {
      bestT = tt;
      const e1x = bx - ax, e1y = by - ay, e1z = bz - az;
      const e2x = cx - ax, e2y = cy - ay, e2z = cz - az;
      const nx = e1y * e2z - e1z * e2y, ny = e1z * e2x - e1x * e2z, nz = e1x * e2y - e1y * e2x;
      const nl = Math.hypot(nx, ny, nz) || 1;
      hitN = new V3(nx / nl, ny / nl, nz / nl);
    }
  }
  if (!hitN) return null;
  return {
    p: new V3(ox + (bestT - lift) * dir.x, oy + (bestT - lift) * dir.y, oz + (bestT - lift) * dir.z),
    n: hitN,
  };
}

// ---------------------------------------------------------------------------
// Unlit accent geometry (green tubes, amber LEDs)
// ---------------------------------------------------------------------------

function catmullRomPoint(points, closed, tension, t, outP, outT) {
  const n = points.length;
  if (n === 1) {
    outP.copy(points[0]);
    outT.set(0, 0, 1);
    return;
  }
  const seg = closed ? n : n - 1;
  let f = t * seg;
  let i = Math.floor(f);
  let w = f - i;
  if (i >= seg) {
    i = seg - 1;
    w = 1;
  }
  const idx = (k) => (closed ? (((k % n) + n) % n) : clamp(k, 0, n - 1));
  const p0 = points[idx(i - 1)], p1 = points[idx(i)], p2 = points[idx(i + 1)], p3 = points[idx(i + 2)];
  const m1x = (p2.x - p0.x) * tension, m1y = (p2.y - p0.y) * tension, m1z = (p2.z - p0.z) * tension;
  const m2x = (p3.x - p1.x) * tension, m2y = (p3.y - p1.y) * tension, m2z = (p3.z - p1.z) * tension;
  const w2 = w * w, w3 = w2 * w;
  const h00 = 2 * w3 - 3 * w2 + 1, h10 = w3 - 2 * w2 + w, h01 = -2 * w3 + 3 * w2, h11 = w3 - w2;
  outP.set(
    h00 * p1.x + h10 * m1x + h01 * p2.x + h11 * m2x,
    h00 * p1.y + h10 * m1y + h01 * p2.y + h11 * m2y,
    h00 * p1.z + h10 * m1z + h01 * p2.z + h11 * m2z
  );
  const d00 = 6 * w2 - 6 * w, d10 = 3 * w2 - 4 * w + 1, d01 = -6 * w2 + 6 * w, d11 = 3 * w2 - 2 * w;
  outT.set(
    d00 * p1.x + d10 * m1x + d01 * p2.x + d11 * m2x,
    d00 * p1.y + d10 * m1y + d01 * p2.y + d11 * m2y,
    d00 * p1.z + d10 * m1z + d01 * p2.z + d11 * m2z
  );
}

function tubeVerts(points, r, closed) {
  if (points.length < 2) return { position: new Float32Array(0), count: 0 };
  const radial = 4;
  const N = points.length;
  const upRef = new V3(0, 1, 0);
  const rings = [];
  const p = new V3(), tan = new V3();
  for (let s = 0; s <= N; s++) {
    catmullRomPoint(points, closed, 0.05, s / N, p, tan);
    if (tan.lengthSq() < 1e-12) tan.set(0, 0, 1);
    tan.normalize();
    let nrm = new V3().crossVectors(tan, upRef);
    if (nrm.lengthSq() < 1e-6) nrm = new V3().crossVectors(tan, new V3(1, 0, 0));
    nrm.normalize();
    const bin = new V3().crossVectors(tan, nrm).normalize();
    const ring = [];
    for (let k = 0; k < radial; k++) {
      const a = (k / radial) * Math.PI * 2;
      const ca = Math.cos(a), sa = Math.sin(a);
      ring.push(
        new V3(
          p.x + r * (ca * nrm.x + sa * bin.x),
          p.y + r * (ca * nrm.y + sa * bin.y),
          p.z + r * (ca * nrm.z + sa * bin.z)
        )
      );
    }
    rings.push(ring);
  }
  const tri = [];
  for (let s = 0; s < N; s++) {
    const A = rings[s], B = rings[s + 1];
    for (let k = 0; k < radial; k++) {
      const k2 = (k + 1) % radial;
      tri.push(A[k], B[k], A[k2]);
      tri.push(A[k2], B[k], B[k2]);
    }
  }
  const pos = new Float32Array(tri.length * 3);
  let o = 0;
  for (const v of tri) {
    pos[o++] = v.x;
    pos[o++] = v.y;
    pos[o++] = v.z;
  }
  return { position: pos, count: tri.length };
}

function boxVerts(center, normal, w, h) {
  const q = quatFromUnitVectors(new V3(0, 0, 1), normal.clone().normalize());
  const hx = w / 2, hy = h / 2, hz = 0.01;
  const c = [];
  for (let i = 0; i < 8; i++) {
    const sx = i & 1 ? 1 : -1, sy = i & 2 ? 1 : -1, sz = i & 4 ? 1 : -1;
    c.push(rotateByQuat(new V3(sx * hx, sy * hy, sz * hz), q).add(center));
  }
  const F = [
    [4, 5, 7], [4, 7, 6],
    [0, 1, 3], [0, 3, 2],
    [1, 5, 7], [1, 7, 3],
    [0, 4, 6], [0, 6, 2],
    [2, 3, 7], [2, 7, 6],
    [0, 1, 5], [0, 5, 4],
  ];
  const pos = new Float32Array(F.length * 9);
  let o = 0;
  for (const f of F) {
    for (const idx of f) {
      const v = c[idx];
      pos[o++] = v.x;
      pos[o++] = v.y;
      pos[o++] = v.z;
    }
  }
  return { position: pos, count: F.length * 3 };
}

function tracePts(headGeo, pts) {
  const pp = [];
  for (let i = 0; i < pts.length - 1; i++) {
    for (let k = 0; k < 5; k++) {
      const h = onHead(headGeo, lerp(pts[i][0], pts[i + 1][0], k / 5), lerp(pts[i][1], pts[i + 1][1], k / 5));
      if (h) pp.push(h.p);
    }
  }
  const last = pts[pts.length - 1];
  const h = onHead(headGeo, last[0], last[1]);
  if (h) pp.push(h.p);
  return pp;
}

// ---------------------------------------------------------------------------
// Shaders (ESSL 3.00 `#version 300 es` on WebGL2; ESSL 1.00 + derivatives on WebGL1)
// ---------------------------------------------------------------------------

const DERIV_EXT = "#extension GL_OES_standard_derivatives : enable\n";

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
      .replace(/\bgl_FragColor\b/g, "fragColor")
  );
}

const wireVS = `
precision highp float;
uniform float uJaw;
uniform float uOpen;
uniform float uWide;
uniform float uRound;
uniform float uSmile;
uniform float uOutline;
uniform float uRes;
uniform mat4 uModel;
uniform mat4 uView;
uniform mat4 uProj;
uniform mat3 uNormalMat;
attribute vec3 position;
attribute vec3 normal;
attribute vec3 bary;
attribute vec3 aEdge;
attribute float aJaw;
attribute float aStrip;
attribute float aRow;
attribute float aAO;
attribute float aSh;
varying vec3 vN;
varying vec3 vV;
varying vec3 vO;
varying vec3 vB;
varying vec3 vE;
varying float vStrip;
varying float vRow;
varying float vAO;
varying float vSh;
varying float vWy;
void main(){
  vec3 q = position;
  vec3 nr = normal;
  vO = position;
  vStrip = aStrip;
  vRow = aRow;
  vAO = aAO;
  vSh = aSh;
  vB = bary;
  vE = aEdge;
  if (uJaw > 0.5) {
    float dyJaw = (q.y + 0.55) / 0.14;
    float m = exp(-(q.x*q.x)/0.09 - dyJaw*dyJaw) * smoothstep(0.3, 0.6, q.z);
    q.x *= 1.0 + (0.14*uWide - 0.22*uRound) * m;
    q.y += uSmile * 0.09 * smoothstep(0.06, 0.26, abs(position.x)) * m;
    float a = uOpen * 0.2 * aJaw;
    float ca = cos(a);
    float sa = sin(a);
    vec2 h = vec2(-0.22, -0.08);
    vec2 d = q.yz - h;
    q.yz = h + vec2(d.x*ca - d.y*sa, d.x*sa + d.y*ca);
    nr.yz = vec2(nr.y*ca - nr.z*sa, nr.y*sa + nr.z*ca);
  }
  vec4 world = uModel * vec4(q, 1.0);
  vWy = world.y;
  vec4 mv = uView * world;
  vV = mv.xyz;
  vN = uNormalMat * nr;
  gl_Position = uProj * mv;
  if (uOutline > 0.5) {
    float nl = length(vN.xy);
    if (nl > 1e-5) gl_Position.xy += (vN.xy / nl) * (2.1 / uRes) * gl_Position.w;
  }
}`;

const wireFS = `
precision highp float;
uniform vec2 uGaze;
uniform vec3 uLine;
uniform float uJaw;
uniform float uBlink;
uniform float uBrow;
uniform float uOpen;
uniform float uOutline;
uniform float uFlat;
uniform float uRes;
varying vec3 vN;
varying vec3 vV;
varying vec3 vO;
varying vec3 vB;
varying vec3 vE;
varying float vStrip;
varying float vRow;
varying float vAO;
varying float vSh;
varying float vWy;
const vec3 NAVY = vec3(0.05, 0.06, 0.24);
const vec3 INDIGO = vec3(0.17, 0.14, 0.5);
const vec3 VIOLET = vec3(0.36, 0.28, 0.77);
const vec3 LILAC = vec3(0.58, 0.49, 0.95);
const vec3 TEAL = vec3(0.1, 0.52, 0.72);
const vec3 DEEP = vec3(0.04, 0.2, 0.38);
const vec3 INK = vec3(0.02, 0.02, 0.1);
const vec3 CYAN = vec3(0.25, 0.94, 1.0);
const vec3 GREEN = vec3(0.3, 1.0, 0.69);
void main(){
  if (uOutline > 0.5) { gl_FragColor = vec4(uLine, 1.0); return; }
  bool flat_ = uFlat > 0.5;
  vec3 cr = cross(dFdx(vV), dFdy(vV));
  vec3 fwB = fwidth(vB);
  float fwOx = fwidth(vO.x);
  float fwOy = fwidth(vO.y);
  vec3 n = flat_ ? (dot(cr, cr) > 1e-12 ? normalize(cr) : normalize(vN)) : normalize(vN);
  vec3 V = normalize(-vV);
  vec3 L = normalize(vec3(-0.42, 0.55, 0.72));
  float k = smoothstep(-0.25, 0.9, dot(n, L)) * mix(0.3, 1.0, vSh) * (flat_ ? 0.5 + 0.5 * vAO : 0.3 + 0.7 * vAO);
  k *= mix(0.4, 1.0, smoothstep(-2.0, -1.15, vWy));
  float q = flat_ ? (k < 0.1 ? 0.0 : k < 0.36 ? 1.0 : k < 0.74 ? 2.0 : 3.0) : (k < 0.09 ? 0.0 : k < 0.4 ? 1.0 : k < 0.9 ? 2.0 : 3.0);
  vec3 col = q < 0.5 ? NAVY : q < 1.5 ? INDIGO : q < 2.5 ? VIOLET : LILAC;
  float rim = pow(max(1.0 - max(dot(n, V), 0.0), 0.0), 2.5) * smoothstep(-0.3, 0.7, dot(n, normalize(vec3(0.85, 0.15, -0.2))));
  if (rim > 0.42) col = q < 1.5 ? DEEP : TEAL;
  if (flat_ && uRes > 64.0) {
    vec3 hit = step(vB / max(fwB, vec3(1e-4)), vec3(1.0)) * vE;
    float m = max(hit.x, max(hit.y, hit.z));
    if (uJaw > 0.5 && vO.z > 0.5 && abs(vO.x) < 0.22 && vO.y > -0.2 && vO.y < 0.3) m = min(m, 0.5);
    if (m > 0.75) col = q < 0.5 ? DEEP : q < 1.5 ? TEAL : CYAN;
    else if (m > 0.25) col = q < 0.5 ? INDIGO : q < 1.5 ? vec3(0.26, 0.2, 0.63) : q < 2.5 ? vec3(0.47, 0.38, 0.86) : vec3(0.72, 0.65, 1.0);
  }
  if (uJaw > 0.5 && vO.z > 0.3) {
    float ax = abs(vO.x);
    float su = vO.x >= 0.0 ? 1.0 : -1.0;
    float dy = vO.y - (-0.551);
    float lx1 = ax / 0.25;
    float lx2 = ax / 0.2;
    float l1 = 1.0 - lx1 * lx1;
    float l2 = 1.0 - lx2 * lx2;
    if (dy > 0.0 && dy < 0.06 * l1) col = q < 1.5 ? vec3(0.27, 0.12, 0.42) : vec3(0.44, 0.2, 0.6);
    if (dy <= 0.0 && dy > -0.075 * l2) col = q < 1.5 ? vec3(0.4, 0.2, 0.56) : vec3(0.68, 0.4, 0.84);
    if (abs(dy) < 0.013 && ax < 0.25) col = INK;
    if (vO.z > 0.6) {
      if (!flat_) {
        float xl = 0.05 + 0.05 * clamp(-vO.y / 0.3, 0.0, 1.0);
        if (abs(vO.x - xl) < fwOx * 0.6 && vO.y < 0.0 && vO.y > -0.34 && q > 1.5) col = q > 2.5 ? VIOLET : INDIGO;
        if (length(vec2(vO.x + 0.025, vO.y + 0.3)) < 0.04 && q > 1.5) col = LILAC;
        if (ax < 0.1 && abs(vO.y + 0.425) < 0.014) col = q < 1.5 ? NAVY : INDIGO;
      }
      if (length(vec2(ax - 0.065, vO.y + 0.405)) < 0.024) col = NAVY;
    }
    float bx = (ax - 0.33) / 0.2;
    float by = 0.205 + 0.03 * uBrow - 0.055 * bx * bx;
    float bw = flat_ ? max(fwOy * 0.55, 0.012) : mix(0.03, 0.014, smoothstep(0.1, 0.52, ax));
    if (ax > 0.1 && ax < 0.52 && abs(vO.y - by) < bw) col = flat_ ? GREEN : INK;
    vec2 e = vec2(ax - 0.29, vO.y - (-0.01));
    float u = e.x / 0.165;
    if (abs(u) < 1.0 && abs(e.y) < 0.16) {
      float kk = max(1.0 - u * u, 0.0);
      float lo = 0.012 * u - 0.05 * kk;
      float up = mix(0.012 * u + 0.072 * pow(kk, 0.75), lo, uBlink);
      float px = fwOy;
      if (e.y < up && e.y > lo) {
        vec2 ic = e - vec2(uGaze.x * su * 0.045, uGaze.y * 0.02 + 0.004);
        float r = length(ic);
        col = (up - e.y) < px * 0.9 ? vec3(0.55, 0.7, 0.8) : vec3(0.9, 0.96, 0.97);
        if (r < 0.078) col = vec3(0.08, 0.58, 0.6);
        if (r < 0.04) col = vec3(0.0, 0.03, 0.06);
        if (length(ic - vec2(-0.03 * su, 0.03)) < max(px * 0.6, 0.016)) col = vec3(1.0);
      } else if (e.y >= up && e.y < up + px * 1.1) col = INK;
      else if (e.y <= lo && e.y > lo - px * 0.9) col = INDIGO;
    }
  }
  if (vStrip > 0.5) col = (uOpen > 0.3 && vRow < 0.34) ? vec3(0.88, 0.95, 0.97) : vRow > 0.68 ? vec3(0.36, 0.13, 0.42) : vec3(0.03, 0.0, 0.07);
  gl_FragColor = vec4(col, 1.0);
}`;

const backdropVS = `
precision highp float;
attribute vec2 position;
void main(){ gl_Position = vec4(position.xy, 0.0, 1.0); }`;

const backdropFS = `
precision highp float;
uniform float uTime;
uniform float uRes;
float b2(vec2 a){ a = floor(a); return fract(a.x / 2.0 + a.y * a.y * 0.75); }
float bayer(vec2 a){ return b2(0.5 * a) * 0.25 + b2(a); }
void main(){
  vec2 uv = gl_FragCoord.xy / uRes;
  vec3 col = vec3(0.012, 0.016, 0.045);
  float r = length(uv - vec2(0.5, 0.58));
  if (exp(-r * r * 7.0) > bayer(gl_FragCoord.xy) * 0.9 + 0.3) col = vec3(0.04, 0.05, 0.19);
  float h = 0.28;
  float dz = 1.0 / max(h - uv.y, 1e-3);
  vec2 f = vec2((uv.x - 0.5) * dz * 0.7, dz * 0.2 + uTime * 0.35);
  vec2 w = fwidth(f);
  if (uv.y < h) {
    vec2 a = abs(fract(f) - 0.5);
    float line = max(step(0.5 - w.x * 0.5, a.x) * step(w.x, 0.35), step(0.5 - w.y * 0.5, a.y) * step(w.y, 0.35));
    if (line > 0.5) col = vec3(0.04, 0.24, 0.4);
  }
  gl_FragColor = vec4(col, 1.0);
}`;

const unlitVS = `
precision highp float;
uniform mat4 uModel;
uniform mat4 uView;
uniform mat4 uProj;
attribute vec3 position;
void main(){ gl_Position = uProj * uView * uModel * vec4(position, 1.0); }`;

const unlitFS = `
precision highp float;
uniform vec3 uColor;
void main(){ gl_FragColor = vec4(uColor, 1.0); }`;

// ---------------------------------------------------------------------------
// "ratchet" vector-CRT phosphor beam shaders (ESSL 1.00, converted for WebGL2)
// ---------------------------------------------------------------------------

const ratchetVS = `
precision highp float;
attribute vec2 position;
attribute vec2 aUV;
attribute vec3 aColor;
attribute vec2 aBeam; // x = length, y = radius
uniform vec2 uCenter;
uniform float uScale;
varying vec2 vUV;
varying vec3 vRGB;
varying vec2 vBeam;
void main(){
  vUV = aUV;
  vRGB = aColor;
  vBeam = aBeam;
  gl_Position = vec4((position - uCenter) / uScale * vec2(1.0, -1.0), 0.0, 1.0);
}`;

const ratchetFS = `
precision highp float;
varying vec2 vUV;
varying vec3 vRGB;
varying vec2 vBeam; // x = len, y = radius
uniform float uTime;
uniform float uPixel;
void main(){
  float len = vBeam.x;
  float radius = vBeam.y;
  float r = length(vec2(vUV.x - clamp(vUV.x, 0.0, len), vUV.y));
  float w = max(0.55, uPixel * 0.60);
  float core = 1.0 - smoothstep(radius - w, radius + w, r);
  float halo = exp(-r / (radius * 1.8 + 1.5));
  float gain = 0.96 + 0.028 * sin(91.0 * uTime) + 0.035 * sin(gl_FragCoord.y * 2.1);
  gl_FragColor = vec4(gain * (vRGB * (core + 0.54 * halo) + 0.075 * core * core * vRGB.gbr), 1.0);
}`;

// ---------------------------------------------------------------------------
// Rig assembly (a rig = one head's full set of meshes + accents)
// ---------------------------------------------------------------------------

const ATTR_NAMES = ["position", "normal", "bary", "aEdge", "aJaw", "aStrip", "aRow", "aAO", "aSh"];
const ATTR_SIZE = { position: 3, normal: 3, bary: 3, aEdge: 3, aJaw: 1, aStrip: 1, aRow: 1, aAO: 1, aSh: 1 };

function buildRig(flat) {
  const meshes = [];
  const headGeo = prep(buildHead(flat), flat);
  meshes.push({ id: "head", kind: "shaded", space: "head", jaw: true, flat, outlineColor: LINE, geo: headGeo });
  for (const s of [-1, 1]) {
    meshes.push({ id: "ear" + (s < 0 ? "L" : "R"), kind: "shaded", space: "head", jaw: false, flat, outlineColor: LINE, geo: earGeo(flat, s) });
  }
  if (flat) {
    meshes.push({ id: "neck", kind: "shaded", space: "root", jaw: false, flat, outlineColor: LINE2, geo: prep(ringGeo([-0.5, -0.97, -1.1, -1.25, -1.45, -1.85, -2.6], 10, neckPt), true) });
    meshes.push({ id: "collar", kind: "shaded", space: "root", jaw: false, flat, outlineColor: null, geo: prep(ringGeo([0, 1], 12, collarPt), true) });
  } else {
    meshes.push({ id: "neck", kind: "shaded", space: "root", jaw: false, flat, outlineColor: LINE2, geo: prep(ringGeo([-0.5, -0.8, -0.97, -1.05, -1.15, -1.25, -1.39, -1.6, -1.85, -2.6], 16, neckPt), false) });
    meshes.push({ id: "collar", kind: "shaded", space: "root", jaw: false, flat, outlineColor: null, geo: prep(ringGeo([0, 0.5, 1], 20, collarPt), false) });
  }
  // Accents.
  const temple = tracePts(headGeo, [[0.33, 0.88], [0.33, 0.62], [0.39, 0.54], [0.39, 0.38]]);
  if (temple.length) {
    const tv = tubeVerts(temple, 0.02, false);
    meshes.push({ id: "temple-tube", kind: "accent", space: "head", color: "green", positions: tv.position, count: tv.count });
  }
  const templeHit = onHead(headGeo, 0.47, 0.5, 0.024);
  if (templeHit) {
    const bv = boxVerts(templeHit.p, templeHit.n, 0.075, 0.1);
    meshes.push({ id: "temple-led", kind: "accent", space: "head", color: "amber", positions: bv.position, count: bv.count });
  }
  if (flat) {
    const cheek = tracePts(headGeo, [[-0.53, -0.2], [-0.42, -0.3], [-0.33, -0.47]]);
    if (cheek.length) {
      const tv = tubeVerts(cheek, 0.02, false);
      meshes.push({ id: "cheek-tube", kind: "accent", space: "head", color: "green", positions: tv.position, count: tv.count });
    }
  }
  for (const v of flat ? [0, 0.5, 1] : [0, 1]) {
    const pts = Array.from({ length: 40 }, (_, i) => collarPt(((i / 40) * Math.PI) * 2, v, 1.02));
    const tv = tubeVerts(pts, 0.02, true);
    meshes.push({ id: "collar-ring-" + v, kind: "accent", space: "root", color: "green", positions: tv.position, count: tv.count });
  }
  const collarLedHit = { p: collarPt(-0.3, 0.75, 1.05), n: new V3(Math.sin(-0.3), 0, Math.cos(-0.3)) };
  const bv = boxVerts(collarLedHit.p, collarLedHit.n, 0.07, 0.07);
  meshes.push({ id: "collar-led", kind: "accent", space: "root", color: "amber", positions: bv.position, count: bv.count });
  return { flat, meshes, headGeo, baked: false };
}

// ---------------------------------------------------------------------------
// Baked ambient occlusion + key-light shadow (16-ray Hammersley + 5-ray key)
// ---------------------------------------------------------------------------

function bakeRig(rig) {
  const bakeR = mat3FromEulerXYZ(0, 0.12, -0.03);
  const meshes = rig.meshes.filter((m) => m.kind === "shaded");
  const nt = meshes.reduce((s, m) => s + m.geo.count / 3, 0);
  const T = new Float32Array(nt * 9);
  const S = new Float32Array(nt * 4);
  let o = 0;
  for (const m of meshes) {
    const pos = m.geo.position;
    for (let i = 0; i < m.geo.count; i++) {
      const x = pos[i * 3], y = pos[i * 3 + 1], z = pos[i * 3 + 2];
      let wx, wy, wz;
      if (m.space === "head") {
        const px = x - PIVOT.x, py = y - PIVOT.y, pz = z - PIVOT.z;
        wx = bakeR[0] * px + bakeR[3] * py + bakeR[6] * pz + PIVOT.x;
        wy = bakeR[1] * px + bakeR[4] * py + bakeR[7] * pz + PIVOT.y;
        wz = bakeR[2] * px + bakeR[5] * py + bakeR[8] * pz + PIVOT.z;
      } else {
        wx = x; wy = y; wz = z;
      }
      T[o++] = wx; T[o++] = wy; T[o++] = wz;
    }
  }
  for (let t = 0; t < nt; t++) {
    const a = t * 9;
    const cx = (T[a] + T[a + 3] + T[a + 6]) / 3;
    const cy = (T[a + 1] + T[a + 4] + T[a + 7]) / 3;
    const cz = (T[a + 2] + T[a + 5] + T[a + 8]) / 3;
    let r = 0;
    for (let k = 0; k < 9; k += 3) r = Math.max(r, Math.hypot(T[a + k] - cx, T[a + k + 1] - cy, T[a + k + 2] - cz));
    S.set([cx, cy, cz, r], t * 4);
  }
  const cast = (ox, oy, oz, dx, dy, dz, best, skip) => {
    for (let t = 0; t < nt; t++) {
      if (t === skip) continue;
      const s = t * 4;
      const mx = S[s] - ox, my = S[s + 1] - oy, mz = S[s + 2] - oz, r = S[s + 3];
      const pr = mx * dx + my * dy + mz * dz;
      if (pr < -r || pr > best + r || mx * mx + my * my + mz * mz - pr * pr > r * r) continue;
      const a = t * 9;
      const e1x = T[a + 3] - T[a], e1y = T[a + 4] - T[a + 1], e1z = T[a + 5] - T[a + 2];
      const e2x = T[a + 6] - T[a], e2y = T[a + 7] - T[a + 1], e2z = T[a + 8] - T[a + 2];
      const px = dy * e2z - dz * e2y, py = dz * e2x - dx * e2z, pz = dx * e2y - dy * e2x;
      const det = e1x * px + e1y * py + e1z * pz;
      if (det > -1e-10 && det < 1e-10) continue;
      const inv = 1 / det;
      const tx = ox - T[a], ty = oy - T[a + 1], tz = oz - T[a + 2];
      const u = (tx * px + ty * py + tz * pz) * inv;
      if (u < 0 || u > 1) continue;
      const qx = ty * e1z - tz * e1y, qy = tz * e1x - tx * e1z, qz = tx * e1y - ty * e1x;
      const w = (dx * qx + dy * qy + dz * qz) * inv;
      if (w < 0 || u + w > 1) continue;
      const dd = (e2x * qx + e2y * qy + e2z * qz) * inv;
      if (dd > 1e-4 && dd < best) best = dd;
    }
    return best;
  };
  const K = 16, R = 0.9, hemi = [];
  for (let i = 0; i < K; i++) {
    let ri = 0, f = 0.5;
    for (let j = i; j; j >>= 1, f /= 2) if (j & 1) ri += f;
    const u = (i + 0.5) / K;
    const r = Math.sqrt(u);
    const ph = ri * Math.PI * 2;
    hemi.push([r * Math.cos(ph), r * Math.sin(ph), Math.sqrt(1 - u)]);
  }
  const Lk = new V3(-0.5, 0.6, 0.62).normalize();
  const Lj = [[0, 0], [0.1, 0], [-0.1, 0], [0, 0.1], [0, -0.1]];
  const n = new V3(), tg = new V3(), bt = new V3(), e1 = new V3(), e2 = new V3(), d = new V3();
  const upY = new V3(0, 1, 0), upX = new V3(1, 0, 0);
  const AO = new Float32Array(nt), SH = new Float32Array(nt);
  for (let t = 0; t < nt; t++) {
    const a = t * 9, s = t * 4;
    e1.set(T[a + 3] - T[a], T[a + 4] - T[a + 1], T[a + 5] - T[a + 2]);
    e2.set(T[a + 6] - T[a], T[a + 7] - T[a + 1], T[a + 8] - T[a + 2]);
    n.crossVectors(e1, e2);
    if (n.lengthSq() < 1e-12) {
      AO[t] = SH[t] = 1;
      continue;
    }
    n.normalize();
    tg.crossVectors(n, Math.abs(n.y) < 0.9 ? upY : upX).normalize();
    bt.crossVectors(n, tg);
    const ox = S[s] + n.x * 0.004, oy = S[s + 1] + n.y * 0.004, oz = S[s + 2] + n.z * 0.004;
    let occ = 0;
    for (const h of hemi) {
      d.set(0, 0, 0).addScaledVector(tg, h[0]).addScaledVector(bt, h[1]).addScaledVector(n, h[2]);
      occ += 1 - cast(ox, oy, oz, d.x, d.y, d.z, R, t) / R;
    }
    AO[t] = clamp(1 - (1.7 * occ) / K, 0, 1);
    let lit = 0;
    for (const j of Lj) {
      d.copy(Lk);
      d.x += j[0];
      d.y += j[1];
      d.normalize();
      if (cast(ox, oy, oz, d.x, d.y, d.z, 5, t) >= 5) lit++;
    }
    SH[t] = lit / Lj.length;
  }
  let t0 = 0;
  for (const m of meshes) {
    const ao = m.geo.aAO, sh = m.geo.aSh, keys = m.geo.keys, sum = new Map();
    for (let i = 0; i < ao.length; i++) {
      const t = t0 + ((i / 3) | 0);
      if (!sum.has(keys[i])) sum.set(keys[i], [0, 0, 0]);
      const e = sum.get(keys[i]);
      e[0] += AO[t];
      e[1] += SH[t];
      e[2]++;
    }
    const flat = m.geo.flat;
    for (let i = 0; i < ao.length; i++) {
      const e = sum.get(keys[i]);
      const t = t0 + ((i / 3) | 0);
      ao[i] = flat ? AO[t] : e[0] / e[2];
      sh[i] = flat ? SH[t] : e[1] / e[2];
    }
    t0 += ao.length / 3;
  }
  rig.baked = true;
}

// ---------------------------------------------------------------------------
// Renderers (WebGL and a 2D-canvas fallback)
// ---------------------------------------------------------------------------

function compileShader(gl, type, src) {
  const s = gl.createShader(type);
  gl.shaderSource(s, src);
  gl.compileShader(s);
  if (!gl.getShaderParameter(s, gl.COMPILE_STATUS)) {
    const info = gl.getShaderInfoLog(s);
    gl.deleteShader(s);
    throw new Error("shader compile: " + info);
  }
  return s;
}

function linkProgram(gl, vsSrc, fsSrc) {
  const p = gl.createProgram();
  gl.attachShader(p, compileShader(gl, gl.VERTEX_SHADER, vsSrc));
  gl.attachShader(p, compileShader(gl, gl.FRAGMENT_SHADER, fsSrc));
  gl.bindAttribLocation(p, 0, "position");
  gl.linkProgram(p);
  if (!gl.getProgramParameter(p, gl.LINK_STATUS)) {
    const info = gl.getProgramInfoLog(p);
    gl.deleteProgram(p);
    throw new Error("shader link: " + info);
  }
  return p;
}

class WebGLRenderer {
  constructor(canvas, gl, isGL2) {
    this.canvas = canvas;
    this.gl = gl;
    this.isGL2 = isGL2;
    this.proj = PROJ;
    this.view = VIEW;
    this.rigs = new Map(); // headId -> { rig, uploaded }
    this.shadedAttr = {};
    this.shadedU = {};
    this.unlitU = {};
    this.backdropU = {};
    this.onBakeDone = null;
    this.initGL();
  }

  initGL() {
    const gl = this.gl;
    if (this.isGL2) {
      this.shadedProg = linkProgram(gl, toGLSL300VS(wireVS), toGLSL300FS(wireFS));
      this.backdropProg = linkProgram(gl, toGLSL300VS(backdropVS), toGLSL300FS(backdropFS));
      this.unlitProg = linkProgram(gl, toGLSL300VS(unlitVS), toGLSL300FS(unlitFS));
    } else {
      if (!gl.getExtension("OES_standard_derivatives")) {
        throw new Error("OES_standard_derivatives unavailable");
      }
      this.shadedProg = linkProgram(gl, wireVS, DERIV_EXT + wireFS);
      this.backdropProg = linkProgram(gl, backdropVS, DERIV_EXT + backdropFS);
      this.unlitProg = linkProgram(gl, unlitVS, unlitFS);
    }

    const u = this.shadedProg;
    this.shadedU = {
      uJaw: gl.getUniformLocation(u, "uJaw"),
      uOpen: gl.getUniformLocation(u, "uOpen"),
      uWide: gl.getUniformLocation(u, "uWide"),
      uRound: gl.getUniformLocation(u, "uRound"),
      uSmile: gl.getUniformLocation(u, "uSmile"),
      uOutline: gl.getUniformLocation(u, "uOutline"),
      uRes: gl.getUniformLocation(u, "uRes"),
      uGaze: gl.getUniformLocation(u, "uGaze"),
      uLine: gl.getUniformLocation(u, "uLine"),
      uBlink: gl.getUniformLocation(u, "uBlink"),
      uBrow: gl.getUniformLocation(u, "uBrow"),
      uFlat: gl.getUniformLocation(u, "uFlat"),
      uModel: gl.getUniformLocation(u, "uModel"),
      uView: gl.getUniformLocation(u, "uView"),
      uProj: gl.getUniformLocation(u, "uProj"),
      uNormalMat: gl.getUniformLocation(u, "uNormalMat"),
    };
    for (const name of ATTR_NAMES) this.shadedAttr[name] = gl.getAttribLocation(u, name);

    const uu = this.unlitProg;
    this.unlitU = {
      uModel: gl.getUniformLocation(uu, "uModel"),
      uView: gl.getUniformLocation(uu, "uView"),
      uProj: gl.getUniformLocation(uu, "uProj"),
      uColor: gl.getUniformLocation(uu, "uColor"),
    };
    this.unlitAPos = gl.getAttribLocation(uu, "position");

    const bu = this.backdropProg;
    this.backdropU = {
      uTime: gl.getUniformLocation(bu, "uTime"),
      uRes: gl.getUniformLocation(bu, "uRes"),
    };
    this.backdropAPos = gl.getAttribLocation(bu, "position");

    // Fullscreen quad.
    this.quadBuf = gl.createBuffer();
    gl.bindBuffer(gl.ARRAY_BUFFER, this.quadBuf);
    gl.bufferData(gl.ARRAY_BUFFER, new Float32Array([-1, -1, 1, -1, 1, 1, -1, -1, 1, 1, -1, 1]), gl.STATIC_DRAW);

    // Re-upload any already-built rigs onto this GL context (context restore path).
    for (const [headId, entry] of this.rigs) {
      entry.uploaded = false;
      entry.bakedUploaded = false;
      entry.meshBuffers = new Map();
      this.uploadRig(headId);
    }
  }

  ensureRig(headId) {
    if (!this.rigs.has(headId)) {
      this.rigs.set(headId, {
        rig: getRig(headId),
        uploaded: false,
        bakedUploaded: false,
        meshBuffers: new Map(),
      });
    }
    const entry = this.rigs.get(headId);
    const rig = entry.rig;
    if (!entry.uploaded) {
      this.uploadRig(headId);
    } else if (rig.baked && !entry.bakedUploaded) {
      this.refreshRig(headId);
    }
    if (!rig.baked) {
      if (!Array.isArray(rig.bakeWaiters)) rig.bakeWaiters = [];
      if (!rig.bakeWaiters.some((w) => w.renderer === this && w.headId === headId)) {
        rig.bakeWaiters.push({ renderer: this, headId });
      }
      if (!rig.baking) {
        rig.baking = true;
        setTimeout(() => {
          try {
            bakeRig(rig);
            const waiters = Array.isArray(rig.bakeWaiters) ? rig.bakeWaiters.splice(0) : [];
            for (const w of waiters) {
              try {
                w.renderer.refreshRig(w.headId);
                if (typeof w.renderer.onBakeDone === "function") w.renderer.onBakeDone();
              } catch {
                /* non-fatal if one context was disposed */
              }
            }
          } catch {
            /* bake failure only means flat lighting — non-fatal */
          } finally {
            rig.baking = false;
          }
        }, 30);
      }
    }
    return entry;
  }

  uploadRig(headId) {
    const entry = this.rigs.get(headId);
    if (!entry || entry.uploaded) return;
    const rig = entry.rig;
    const meshBuffers = new Map();
    for (const mesh of rig.meshes) {
      if (mesh.kind === "shaded") {
        const geo = mesh.geo;
        const count = geo.count;
        const fill1 = (name) => (geo[name] ? geo[name] : new Float32Array(count));
        const fill3 = (name) => (geo[name] ? geo[name] : new Float32Array(count * 3));
        const arrays = {
          position: geo.position,
          normal: geo.normal,
          bary: fill3("bary"),
          aEdge: fill3("aEdge"),
          aJaw: fill1("aJaw"),
          aStrip: fill1("aStrip"),
          aRow: fill1("aRow"),
          aAO: fill1("aAO"),
          aSh: fill1("aSh"),
        };
        const bufs = {};
        for (const name of ATTR_NAMES) {
          bufs[name] = this.makeBuffer(arrays[name]);
        }
        meshBuffers.set(mesh, bufs);
      } else {
        meshBuffers.set(mesh, { position: this.makeBuffer(mesh.positions) });
      }
    }
    entry.meshBuffers = meshBuffers;
    entry.uploaded = true;
    entry.bakedUploaded = !!rig.baked;
  }

  makeBuffer(data) {
    const gl = this.gl;
    const b = gl.createBuffer();
    gl.bindBuffer(gl.ARRAY_BUFFER, b);
    gl.bufferData(gl.ARRAY_BUFFER, data, gl.STATIC_DRAW);
    return b;
  }

  // Re-upload baked lighting (aAO/aSh) onto this context's VBOs after the
  // deferred bake mutates the shared CPU geometry arrays.
  refreshRig(headId) {
    const entry = this.rigs.get(headId);
    if (!entry || !entry.uploaded) return;
    const gl = this.gl;
    for (const mesh of entry.rig.meshes) {
      if (mesh.kind !== "shaded") continue;
      const bufs = entry.meshBuffers.get(mesh);
      if (!bufs) continue;
      for (const name of ["aAO", "aSh"]) {
        const buf = bufs[name];
        if (!buf || !mesh.geo[name]) continue;
        gl.bindBuffer(gl.ARRAY_BUFFER, buf);
        gl.bufferSubData(gl.ARRAY_BUFFER, 0, mesh.geo[name]);
      }
    }
    entry.bakedUploaded = !!entry.rig.baked;
  }

  render(state) {
    const gl = this.gl;
    gl.viewport(0, 0, RES, RES);
    gl.disable(gl.BLEND); // never leak the "ratchet" additive blend into this opaque pass
    gl.depthMask(true);
    gl.clearColor(0x03 / 255, 0x04 / 255, 0x0a / 255, 1);
    gl.clear(gl.COLOR_BUFFER_BIT | gl.DEPTH_BUFFER_BIT);

    // Backdrop (screen space, no depth).
    gl.disable(gl.DEPTH_TEST);
    gl.disable(gl.CULL_FACE);
    gl.depthMask(false);
    gl.useProgram(this.backdropProg);
    gl.uniform1f(this.backdropU.uTime, state.t);
    gl.uniform1f(this.backdropU.uRes, RES);
    gl.bindBuffer(gl.ARRAY_BUFFER, this.quadBuf);
    if (this.backdropAPos >= 0) {
      gl.enableVertexAttribArray(this.backdropAPos);
      gl.vertexAttribPointer(this.backdropAPos, 2, gl.FLOAT, false, 0, 0);
    }
    gl.drawArrays(gl.TRIANGLES, 0, 6);
    if (this.backdropAPos >= 0) gl.disableVertexAttribArray(this.backdropAPos);
    gl.depthMask(true);

    gl.enable(gl.DEPTH_TEST);
    gl.depthFunc(gl.LEQUAL);
    gl.enable(gl.CULL_FACE);

    const entry = this.ensureRig(state.headId);
    for (const mesh of entry.rig.meshes) {
      const bufs = entry.meshBuffers.get(mesh);
      if (!bufs) continue;
      // Seated (video/): only the head. Whoever asked for this form draws the
      // neck and collar, which the chin comes down over.
      if (state.form === "seated" && /^(neck|collar)/.test(mesh.id)) continue;
      if (mesh.kind === "shaded") {
        this.drawShaded(mesh, bufs, false, state);
        if (mesh.outlineColor) this.drawShaded(mesh, bufs, true, state);
      } else {
        this.drawAccent(mesh, bufs, state);
      }
    }
  }

  drawShaded(mesh, bufs, outline, state) {
    const gl = this.gl;
    gl.useProgram(this.shadedProg);
    const u = this.shadedU;
    gl.uniform1f(u.uJaw, mesh.jaw ? 1 : 0);
    gl.uniform1f(u.uOutline, outline ? 1 : 0);
    gl.uniform1f(u.uFlat, mesh.flat ? 1 : 0);
    gl.uniform1f(u.uRes, RES);
    gl.uniform1f(u.uOpen, state.open);
    gl.uniform1f(u.uWide, state.wide);
    gl.uniform1f(u.uRound, state.round);
    gl.uniform1f(u.uSmile, state.smile);
    gl.uniform1f(u.uBlink, state.blink);
    gl.uniform1f(u.uBrow, state.brow);
    gl.uniform2f(u.uGaze, state.gazeX, state.gazeY);
    if (outline) gl.uniform3fv(u.uLine, mesh.outlineColor);
    gl.uniformMatrix4fv(u.uProj, false, this.proj);
    gl.uniformMatrix4fv(u.uView, false, this.view);
    const isHead = mesh.space === "head";
    gl.uniformMatrix4fv(u.uModel, false, isHead ? state.MHead : ID4);
    gl.uniformMatrix3fv(u.uNormalMat, false, isHead ? state.R9 : ID3);
    if (outline) gl.cullFace(gl.FRONT);
    else gl.cullFace(gl.BACK);
    for (const name of ATTR_NAMES) {
      const loc = this.shadedAttr[name];
      if (loc < 0) continue;
      gl.bindBuffer(gl.ARRAY_BUFFER, bufs[name]);
      gl.enableVertexAttribArray(loc);
      gl.vertexAttribPointer(loc, ATTR_SIZE[name], gl.FLOAT, false, 0, 0);
    }
    gl.drawArrays(gl.TRIANGLES, 0, mesh.geo.count);
    for (const name of ATTR_NAMES) {
      const loc = this.shadedAttr[name];
      if (loc >= 0) gl.disableVertexAttribArray(loc);
    }
  }

  drawAccent(mesh, bufs, state) {
    const gl = this.gl;
    gl.useProgram(this.unlitProg);
    gl.disable(gl.CULL_FACE);
    gl.uniformMatrix4fv(this.unlitU.uProj, false, this.proj);
    gl.uniformMatrix4fv(this.unlitU.uView, false, this.view);
    gl.uniformMatrix4fv(this.unlitU.uModel, false, mesh.space === "head" ? state.MHead : ID4);
    const c = mesh.color === "green" ? GREEN : state.amber;
    gl.uniform3fv(this.unlitU.uColor, c);
    gl.bindBuffer(gl.ARRAY_BUFFER, bufs.position);
    if (this.unlitAPos >= 0) {
      gl.enableVertexAttribArray(this.unlitAPos);
      gl.vertexAttribPointer(this.unlitAPos, 3, gl.FLOAT, false, 0, 0);
    }
    gl.drawArrays(gl.TRIANGLES, 0, mesh.count);
    if (this.unlitAPos >= 0) gl.disableVertexAttribArray(this.unlitAPos);
    gl.enable(gl.CULL_FACE);
  }

  dispose() {
    const gl = this.gl;
    try {
      gl.getExtension("WEBGL_lose_context") && gl.getExtension("WEBGL_lose_context").loseContext();
    } catch {
      /* no-op */
    }
  }
}

class Canvas2DRenderer {
  constructor(canvas) {
    this.canvas = canvas;
    this.ctx = canvas.getContext("2d");
    if (this.ctx) this.ctx.imageSmoothingEnabled = false;
  }

  render(state) {
    const c = this.ctx;
    if (!c) return;
    const hid = normalizeAvatarHead(state.headId);
    if (hid === "cyber") this.renderCyber(state);
    else if (hid === "goldeneye") this.renderGoldeneye(state);
    else if (hid === "paddle") this.renderFlatBeams(state, emitMorsePaddle);
    else if (hid === "oscilloscope") this.renderFlatBeams(state, emitOscilloscope);
    else if (hid === "echo") this.renderFlatBeams(state, emitEcho);
    else if (hid === "axiom") this.renderFlatBeams(state, emitAxiom);
    else if (hid === "crt") drawCrtHead2D(c, this.canvas.width || RES, this.canvas.height || RES, state);
    else if (hid === "nixie") drawNixieHead2D(c, this.canvas.width || RES, this.canvas.height || RES, state);
    else if (hid === "trace") drawTraceHead2D(c, this.canvas.width || RES, this.canvas.height || RES, state);
    else if (hid === "crease") drawCreaseHead2D(c, this.canvas.width || RES, this.canvas.height || RES, state);
    else if (hid === "shader" && drawShaderHead2D(c, this.canvas.width || RES, this.canvas.height || RES, state)) return;
    else this.renderRatchet(state);
  }

  // Flat beam heads (Morse paddle, oscilloscope, echo, axiom): stroke the same vector beams
  // the WebGL path emits.
  renderFlatBeams(state, emitHead) {
    const c = this.ctx;
    const w = this.canvas.width || RES, h = this.canvas.height || RES;
    const ox = 640, oy = state.compact ? 365 : 690, sc = state.compact ? 425 : 700;
    const px = (p) => [((p[0] - ox) / sc + 1) * 0.5 * w, ((p[1] - oy) / sc + 1) * 0.5 * h];
    c.fillStyle = "#000";
    c.fillRect(0, 0, w, h);
    c.lineCap = "round";
    emitHead({
      beam: (a, b, col, r = 2.7, k = 1) => {
        const A = px(a), B = px(b);
        c.strokeStyle = `rgb(${col.map((v) => Math.round(255 * clamp(v * k, 0, 1))).join(",")})`;
        c.lineWidth = Math.max(1, (r * 2 * w) / (sc * 2));
        c.beginPath();
        c.moveTo(A[0], A[1]);
        c.lineTo(B[0] + 0.01, B[1]);
        c.stroke();
      },
    }, state);
  }

  renderGoldeneye(state) {
    const c = this.ctx;
    const w = this.canvas.width || RES, h = this.canvas.height || RES;
    const cfg = normalizeGoldeneyeConfig(state.avatarConfig);
    const p = GOLDENEYE_PRESETS[cfg.preset] || GOLDENEYE_PRESETS.agent;
    c.fillStyle = "#0e131b";
    c.fillRect(0, 0, w, h);
    const cx = w / 2, cy = h * 0.48, r = w * 0.30;
    const jaw = (state.open || 0) * r * 0.24;
    // Low-poly angular head silhouette
    c.fillStyle = p.skinBase;
    c.beginPath();
    c.moveTo(cx, cy - r * 1.05);
    c.lineTo(cx + r * 0.82, cy - r * 0.65);
    c.lineTo(cx + r * 0.90, cy + r * 0.12);
    c.lineTo(cx + r * 0.68, cy + r * 0.72 + jaw * 0.45);
    c.lineTo(cx, cy + r * 1.02 + jaw);
    c.lineTo(cx - r * 0.68, cy + r * 0.72 + jaw * 0.45);
    c.lineTo(cx - r * 0.90, cy + r * 0.12);
    c.lineTo(cx - r * 0.82, cy - r * 0.65);
    c.closePath();
    c.fill();
    // Hair cap
    c.fillStyle = p.hairColor;
    c.beginPath();
    c.moveTo(cx - r * 0.84, cy - r * 0.42);
    c.lineTo(cx - r * 0.80, cy - r * 0.72);
    c.lineTo(cx, cy - r * 1.06);
    c.lineTo(cx + r * 0.80, cy - r * 0.72);
    c.lineTo(cx + r * 0.84, cy - r * 0.42);
    c.lineTo(cx, cy - r * 0.56);
    c.closePath();
    c.fill();
    // Eyes
    const bl = state.blinkSmooth !== undefined ? state.blinkSmooth : (state.blink || 0);
    const eh = Math.max(1, r * 0.16 * (1 - bl));
    for (const s of [-1, 1]) {
      c.fillStyle = "#eee";
      c.fillRect(cx + s * r * 0.38 - r * 0.14, cy - r * 0.12, r * 0.28, eh);
      if (bl < 0.8) {
        c.fillStyle = cfg.eyeColor || p.eyeColor;
        c.fillRect(cx + s * r * 0.38 - r * 0.06, cy - r * 0.12, r * 0.12, eh);
      }
    }
    // Mouth
    c.fillStyle = jaw > 1 ? "#1a080a" : p.lipUpper;
    c.fillRect(cx - r * 0.28, cy + r * 0.48, r * 0.56, Math.max(2, jaw * 0.85));
  }

  renderCyber(state) {
    const c = this.ctx;
    const w = this.canvas.width || RES, h = this.canvas.height || RES;
    c.fillStyle = "#03040a";
    c.fillRect(0, 0, w, h);
    // Radial indigo glow.
    const g = c.createRadialGradient(w / 2, h * 0.58, 2, w / 2, h * 0.58, w * 0.5);
    g.addColorStop(0, "rgba(10,13,48,1)");
    g.addColorStop(1, "rgba(3,4,10,0)");
    c.fillStyle = g;
    c.fillRect(0, 0, w, h);
    // Wireframe head.
    const cx = w / 2, cy = h * 0.46, r = w * 0.3;
    c.strokeStyle = "#3ff0ff";
    c.lineWidth = 1;
    c.beginPath();
    c.arc(cx, cy, r, 0, Math.PI * 2);
    c.stroke();
    // Eyes.
    c.fillStyle = "#dcfbff";
    c.fillRect(cx - r * 0.42, cy - r * 0.15, 2, 2);
    c.fillRect(cx + r * 0.36, cy - r * 0.15, 2, 2);
    // Mouth: opens with state.open, widens with state.wide.
    const mw = 4 + Math.round(state.wide * 8);
    const mh = 1 + Math.round(state.open * 5);
    c.fillStyle = "#0aa";
    c.fillRect(cx - mw / 2, cy + r * 0.55, mw, mh);
  }

  renderRatchet(state) {
    const c = this.ctx;
    const w = this.canvas.width || RES, h = this.canvas.height || RES;
    const cfg = normalizeRatchetConfig(state.avatarConfig);
    const palette = resolveRatchetPalette(cfg);
    c.fillStyle = "#000";
    c.fillRect(0, 0, w, h);
    const cx = w / 2, cy = h * 0.42, R = w * 0.28;
    const open = state.open || 0, round = state.round || 0;
    const lw = Math.max(1, w * 0.012);
    // Sawtooth crown gear (secondary).
    c.strokeStyle = palette.secondaryHex;
    c.lineWidth = lw;
    c.beginPath();
    const teeth = 11, gy = cy - R * 1.18, grr = R * 0.34, gri = R * 0.24;
    for (let i = 0; i <= teeth * 2; i++) {
      const a = (i / (teeth * 2)) * Math.PI * 2 - Math.PI / 2;
      const rr = i % 2 === 0 ? grr : gri;
      const px = cx + rr * Math.cos(a), py = gy + rr * Math.sin(a);
      if (i === 0) c.moveTo(px, py); else c.lineTo(px, py);
    }
    c.closePath();
    c.stroke();
    // Head outline (primary).
    c.strokeStyle = palette.primaryHex;
    c.lineWidth = lw;
    c.beginPath();
    c.arc(cx, cy, R, 0, Math.PI * 2);
    c.stroke();
    // Eyes (highlight).
    c.fillStyle = palette.highlightHex;
    const ex = R * 0.44;
    c.fillRect(cx - ex - R * 0.1, cy - R * 0.18, R * 0.2, R * 0.2);
    c.fillRect(cx + ex - R * 0.1, cy - R * 0.18, R * 0.2, R * 0.2);
    // Mouth (opens with state.open, narrows with state.round).
    const mw = R * (0.5 + round * 0.5);
    const mh = Math.max(lw, R * open * 0.55);
    c.strokeStyle = palette.primaryHex;
    c.lineWidth = lw;
    c.beginPath();
    c.moveTo(cx - mw, cy + R * 0.5);
    c.lineTo(cx, cy + R * 0.5 + mh * 0.5);
    c.lineTo(cx + mw, cy + R * 0.5);
    c.stroke();
    if (!state.compact) {
      const title = resolveRatchetTitle(state.avatarConfig, state.titleText, "RATCHET");
      c.fillStyle = palette.accentHex;
      c.font = `700 ${Math.max(9, Math.round(w * 0.065))}px monospace`;
      c.textAlign = "center";
      c.textBaseline = "bottom";
      c.fillText(title, cx, h - Math.max(4, Math.round(h * 0.04)));
    }
  }

  dispose() {
    /* nothing to free */
  }
}

// ---------------------------------------------------------------------------
// "ratchet" vector-CRT phosphor beam renderer (WebGL2 + WebGL1)
// ---------------------------------------------------------------------------

const MAX_BEAMS = 4096;
// What the picture takes in when ratchet is seated: the head and its neck,
// in the head's own units. SEATED_RING: where the neck's rails end, one side.
const SEATED_VIEW = { center: [640, 480], scale: 460 };
const SEATED_RING = [[463, 690], [557, 725]];

function resolveRatchetTitle(avatarConfig, label, fallback = "RATCHET") {
  let cfgObj = null;
  if (typeof avatarConfig === "string" && avatarConfig.trim().startsWith("{")) {
    try {
      cfgObj = JSON.parse(avatarConfig);
    } catch {
      cfgObj = null;
    }
  } else if (avatarConfig && typeof avatarConfig === "object") {
    cfgObj = avatarConfig;
  }
  if (cfgObj && typeof cfgObj.title === "string" && cfgObj.title.trim() !== "") {
    return normalizeRatchetTitleText(cfgObj.title, fallback);
  }
  const cleanLabel = String(label || "").trim();
  if (cleanLabel && cleanLabel.toUpperCase() !== "STANDBY") {
    return normalizeRatchetTitleText(cleanLabel, fallback);
  }
  return normalizeRatchetTitleText(fallback, "RATCHET");
}

function mixArr(a, b, f) {
  return [a[0] + (b[0] - a[0]) * f, a[1] + (b[1] - a[1]) * f, a[2] + (b[2] - a[2]) * f];
}

class RatchetBeamRenderer {
  constructor(canvas, gl, isGL2) {
    this.canvas = canvas;
    this.gl = gl;
    this.isGL2 = isGL2;
    this.program = linkProgram(gl, isGL2 ? toGLSL300VS(ratchetVS) : ratchetVS, isGL2 ? toGLSL300FS(ratchetFS) : ratchetFS);
    this.uCenter = gl.getUniformLocation(this.program, "uCenter");
    this.uScale = gl.getUniformLocation(this.program, "uScale");
    this.uTime = gl.getUniformLocation(this.program, "uTime");
    this.uPixel = gl.getUniformLocation(this.program, "uPixel");
    this.aPos = gl.getAttribLocation(this.program, "position");
    this.aUV = gl.getAttribLocation(this.program, "aUV");
    this.aColor = gl.getAttribLocation(this.program, "aColor");
    this.aBeam = gl.getAttribLocation(this.program, "aBeam");
    this.vbo = gl.createBuffer();
    this.vert = new Float32Array(MAX_BEAMS * 6 * 9);
    this.vertCount = 0;
    this.head = 0;
    this.t = 0;
    this.openJaw = 0;
    this.roundness = 0;
    this.dispatch = 1.5;
    this.yaw = 0;
    this.pitch = 0;
    this.gazeX = 0;
    this.gazeY = 0;
    this.bobZ = 0;
    this.ratchetTeethAdvanced = 0.14;
    this.thickness = 1;
    this.cfg = normalizeRatchetConfig(null);
    this.palette = resolveRatchetPalette(this.cfg);
    this.headMorph = resolveRatchetMorph(this.cfg).head;
    this.torsoMorph = resolveRatchetMorph(this.cfg).torso;
  }

  // Rotate 3D head points about (621, 425, 0); leave 2D body/title points flat.
  project(p, isHead) {
    if (!isHead) return [p[0], p[1]];
    let q = p;
    if (this.headMorph) q = morphHead3D(p, this.headMorph);
    let vx = q[0] - 621, vy = q[1] - 425, vz = q[2] || 0;
    let s = Math.sin(this.yaw), c = Math.cos(this.yaw);
    const nx = c * vx - s * vz, nz = s * vx + c * vz;
    vx = nx; vz = nz;
    s = Math.sin(this.pitch); c = Math.cos(this.pitch);
    vy = c * vy - s * vz;
    return [vx + 621, vy + 425 + this.bobZ];
  }

  anchor(p) {
    const q = this.headMorph ? morphHead3D(p, this.headMorph) : p;
    const vx0 = q[0] - 621, vy0 = q[1] - 425, vz0 = q[2] || 0;
    const sy = Math.sin(this.yaw), cy = Math.cos(this.yaw);
    const nx = cy * vx0 - sy * vz0;
    const nz = sy * vx0 + cy * vz0;
    const sp = Math.sin(this.pitch), cp = Math.cos(this.pitch);
    const ny = cp * vy0 - sp * nz;
    return [nx + 621, ny + 425 + this.bobZ];
  }

  beam(a, b, c, r = 2.7, k = 1) {
    if (this.vertCount >= this.vert.length - 54) return;
    const start = this.project(a, this.head > 0.5);
    const end = this.project(b, this.head > 0.5);
    const dx = end[0] - start[0], dy = end[1] - start[1];
    const len = Math.hypot(dx, dy);
    const ux = len < 0.001 ? 1 : dx / len, uy = len < 0.001 ? 0 : dy / len;
    const rr = r * this.thickness;
    const pad = rr * 4 + 12;
    const cr = c[0] * k, cg = c[1] * k, cb = c[2] * k;
    const v = this.vert;
    let o = this.vertCount;
    // Four screen-space quad corners: (uvX, uvY) in {-pad, len+pad} x {-pad, +pad}.
    const q = [
      [start[0] + ux * -pad - uy * -pad, start[1] + uy * -pad + ux * -pad, -pad, -pad],
      [start[0] + ux * -pad - uy * pad, start[1] + uy * -pad + ux * pad, -pad, pad],
      [start[0] + ux * (len + pad) - uy * -pad, start[1] + uy * (len + pad) + ux * -pad, len + pad, -pad],
      [start[0] + ux * (len + pad) - uy * pad, start[1] + uy * (len + pad) + ux * pad, len + pad, pad],
    ];
    const put = (i) => {
      const p = q[i];
      v[o++] = p[0]; v[o++] = p[1]; v[o++] = p[2]; v[o++] = p[3];
      v[o++] = cr; v[o++] = cg; v[o++] = cb; v[o++] = len; v[o++] = rr;
    };
    put(0); put(1); put(2);
    put(2); put(1); put(3);
    this.vertCount = o;
  }

  line(c, p, r, k) { for (let i = 1; i < p.length; i++) this.beam(p[i - 1], p[i], c, r, k); }
  loop(c, p, r, k) { this.line(c, [...p, p[0]], r, k); }
  dot(p, c, r, k) { this.beam(p, p, c, r, k); }
  ring(x, y, r, m, angle = 0) {
    return Array.from({ length: m }, (_, i) => [x + r * Math.cos(angle + (2 * Math.PI * i) / m), y + r * Math.sin(angle + (2 * Math.PI * i) / m)]);
  }
  eye(a, b, c, d, h, side = 1) {
    const es = this.headMorph ? this.headMorph.eyeScale || 1 : 1;
    const ehs = this.headMorph ? this.headMorph.eyeHeightScale || 1 : 1;
    const ecx = (a[0] + b[0] + c[0] + d[0]) / 4;
    const ecy = (a[1] + b[1] + c[1] + d[1]) / 4;
    const gx = (this.gazeX || 0) * 14;
    const gy = -(this.gazeY || 0) * 9;
    const scaleP = (p) => [ecx + (p[0] - ecx) * es + gx, ecy + (p[1] - ecy) * es * ehs + gy, p[2]];
    const sa = scaleP(a), sb = scaleP(b), sc = scaleP(c), sd = scaleP(d);
    const mid = mixArr(mixArr(sa, sb, 0.5), mixArr(sd, sc, 0.5), 0.5)[1];
    const lift = (p) => [p[0], mid + (p[1] - mid) * h, p[2]];
    // u=0 is outer corner, u=1 is inner corner; slide pupil focus toward gazeX.
    const pupilU = clamp(0.5 - side * (this.gazeX || 0) * 0.34, 0.12, 0.88);
    const gazeMag = Math.min(1, Math.hypot(this.gazeX || 0, this.gazeY || 0));
    for (let i = 0; i <= 16; i++) {
      const u = i / 16;
      const focus = Math.exp(-(((u - pupilU) / 0.22) ** 2));
      const gain = 0.34 + 0.08 * (1 - gazeMag) + 0.48 * focus * (0.35 + 0.65 * gazeMag);
      this.beam(lift(mixArr(sa, sd, u)), lift(mixArr(sb, sc, u)), this.palette.highlight, 1.65 + 0.45 * focus * gazeMag, gain);
    }
  }

  // Exact physical sawtooth ratchet wheel + spring-loaded locking pawl on crown.
  crownRatchet(ratchetTeethAdvanced = 0.12) {
    const cx = 640, cy = 186, cz = 34;
    const N = 11;
    const pitchA = (2 * Math.PI) / N;
    const theta = ratchetTeethAdvanced * pitchA;
    const crownScale = this.headMorph ? this.headMorph.crownScale || 1 : 1;
    const Rroot = 76 * crownScale, Rtip = 105 * crownScale, Rrim = 54 * crownScale, Rhub = 24 * crownScale;
    const slotY = 192;
    const toothRadiusAt = (worldAngle) => {
      let rel = (worldAngle - theta) % pitchA;
      if (rel < 0) rel += pitchA;
      const u = rel / pitchA;
      if (u < 0.06) return Rtip - ((Rtip - Rroot) * u) / 0.06;
      if (u < 0.16) return Rroot;
      if (u < 0.92) return Rroot + ((Rtip - Rroot) * (u - 0.16)) / 0.76;
      return Rtip;
    };
    const emitClipped = (color, pts, rad, k = 1) => {
      for (let i = 1; i < pts.length; i++) {
        let A = pts[i - 1], B = pts[i];
        if (A[1] > slotY && B[1] > slotY) continue;
        if (A[1] > slotY) A = mixArr(B, A, (slotY - B[1]) / (A[1] - B[1]));
        else if (B[1] > slotY) B = mixArr(A, B, (slotY - A[1]) / (B[1] - A[1]));
        this.beam(A, B, color, rad, k);
      }
    };
    const wheelPts = [];
    for (let i = 0; i < N; i++) {
      const a0 = -Math.PI + i * pitchA + theta;
      const pt = (r, u) => [cx + r * Math.cos(a0 + u * pitchA), cy + r * Math.sin(a0 + u * pitchA), cz];
      wheelPts.push(pt(Rtip, 0.0), pt(Rroot, 0.05), pt(Rroot, 0.16), pt(Rtip, 0.92), pt(Rtip, 1.0));
    }
    emitClipped(this.palette.primary, wheelPts, 2.7, 1.0);
    const rimPts = Array.from({ length: 29 }, (_, i) => {
      const a = -Math.PI - 0.15 + (i / 28) * (Math.PI + 0.3);
      return [cx + Rrim * Math.cos(a), cy + Rrim * Math.sin(a), cz + 5];
    });
    emitClipped(this.palette.secondary, rimPts, 2.1, 0.92);
    for (let i = 0; i < 6; i++) {
      const a = theta + (i * 2 * Math.PI) / 6;
      emitClipped(this.palette.secondary, [
        [cx + Rhub * Math.cos(a), cy + Rhub * Math.sin(a), cz + 9],
        [cx + Rrim * Math.cos(a), cy + Rrim * Math.sin(a), cz + 5],
      ], 1.85, 0.78);
    }
    const hexHub = Array.from({ length: 7 }, (_, i) => {
      const a = theta + (i * 2 * Math.PI) / 6;
      return [cx + Rhub * Math.cos(a), cy + Rhub * Math.sin(a), cz + 11];
    });
    emitClipped(this.palette.accent, hexHub, 2.4, 0.96);
    this.dot([cx, cy - 3, cz + 13], this.palette.highlight, 4.5, 0.9);
    const pawlPivot = [cx - 148, 152, 26];
    const aEngage = -2.26;
    const rContact = toothRadiusAt(aEngage) + 2.5;
    const tip = [cx + rContact * Math.cos(aEngage), cy + rContact * Math.sin(aEngage), cz + 2];
    const spineMid = [pawlPivot[0] + 24, pawlPivot[1] - 38 - (rContact - Rroot) * 0.25, 30];
    const bellyMid = [pawlPivot[0] + 34, pawlPivot[1] - 18 - (rContact - Rroot) * 0.2, 30];
    this.line(this.palette.secondary, [[cx - 176, 185, 4], [pawlPivot[0] - 8, pawlPivot[1] + 6, 22], [cx - 124, 190, 36]], 2.1, 0.9);
    this.loop(this.palette.accent, this.ring(pawlPivot[0], pawlPivot[1], 10, 6).map(([x, y]) => [x, y, 28]), 2.1, 0.95);
    this.dot(pawlPivot, this.palette.highlight, 4.2, 0.95);
    this.line(this.palette.accent, [pawlPivot, spineMid, tip, bellyMid, pawlPivot], 2.5, 1.0);
    this.dot(tip, this.palette.highlight, 4.4, 0.95);
    for (const s of [-1, 1]) {
      const P = (x, y, z = 0) => [640 + s * x, y, z];
      this.line(this.palette.secondary, [P(0, slotY, 70), P(114, slotY, 52), P(150, 178, 22), P(230, 186, -47)], 2.25, 0.92);
      this.line(this.palette.secondary, [P(182, 198, -10), P(214, 196, -34), P(226, 212, -24)], 1.9, 0.82);
      this.dot(P(202, 204, -18), s < 0 ? this.palette.alert : this.palette.accent, 5.5, 0.95);
    }
  }

  face() {
    this.head = 1;
    const blink = 1;
    const jaw = 22 * this.openJaw;
    this.crownRatchet(this.ratchetTeethAdvanced);
    for (const s of [-1, 1]) {
      const P = (x, y, z = 0) => [640 + s * x, y, z];
      const trace = (color, pts, r, k) => this.line(color, pts.map((v) => P(...v)), r, k);
      trace(this.palette.secondary, [[230, 186, -47], [287, 262, 5], [281, 306, 38]]);
      trace(this.palette.primary, [[0, 224, 175], [125, 203, 56], [230, 186, -47]], 2.5);
      trace(this.palette.primary, [[0, 224, 175], [0, 340, 220]], 1.5, 0.44);
      trace(this.palette.primary, [[0, 340, 220], [281, 306, 38], [256, 350, 75], [219, 429, 125], [0, 456, 235]]);
      trace(this.palette.primary, [[0, 224, 175], [287, 262, 5], [281, 306, 38]]);
      trace(this.palette.secondary, [[287, 262, 5], [302, 320, -12], [302, 470, -12], [255, 558, 17], [173, 592 + jaw, 153]]);
      trace(this.palette.secondary, [[256, 350, 75], [267, 457, 75], [226, 515, 108], [219, 429, 125]]);
      trace(this.palette.secondary, [[300, 312, -15], [353, 312, -45], [368, 345, -62], [368, 443, -62], [351, 470, -45], [302, 470, -12]]);
      trace(this.palette.primary, [[312, 305, -21], [328, 277, -28], [361, 277, -53], [382, 309, -70], [382, 337, -71], [393, 337, -81], [393, 368, -86], [403, 368, -92], [403, 418, -92], [393, 418, -86], [393, 451, -81], [382, 451, -71], [382, 478, -70], [361, 510, -53], [328, 510, -28], [306, 474, -16]]);
      trace(this.palette.primary, [[302, 356, 0], [346, 356, -15], [346, 426, -15], [302, 426, 0]]);
      for (let j = 0; j < 3; j++) trace(this.palette.accent, [[316, 372 + j * 18], [333, 372 + j * 18]], 2, 0.38 + 0.6 * this.openJaw + 0.2 * Math.sin(this.t * 6 - j));
      this.eye(P(220, 335, 109), P(51, 358, 209), P(84, 397, 194), P(188, 382, 136), blink, s);
      trace(this.palette.primary, [[219, 429, 125], [226, 515, 108], [173, 592 + jaw, 153], [0, 610 + jaw, 214]]);
      trace(this.palette.secondary, [[173, 592 + jaw, 153], [135, 641 + jaw, 123], [0, 648 + jaw, 180]]);
      trace(this.palette.primary, [[255, 558, 17], [197, 612 + jaw * 0.48, 63], [135, 641 + jaw, 123]]);
      const w = 133 - 49 * this.roundness - 12 * this.openJaw, h = 67 * this.openJaw;
      trace(this.palette.primary, [[0, 495 - h * 0.18, 244], [w * 0.65, 491 - h * 0.1, 231], [w, 481 + h * 0.26, 213], [w + 8, 472 + h * 0.32, 211]], 3.5);
      if (this.openJaw > 0.012) {
        trace(this.palette.primary, [[w, 481 + h * 0.26, 213], [w * 0.72, 492 + h * 0.68, 228], [w * 0.4, 495 + h * 0.82, 241], [0, 495 + h * 0.82, 244]], 3, Math.min(1, this.openJaw * 6));
      }
    }
  }

  body() {
    this.head = 0;
    const T = (pt) => morphTorso2D(pt, this.torsoMorph);
    const j = this.openJaw;
    // The torso is drawn exactly left-right symmetric about the head's centre
    // line x = 640: only the viewer's-left half is written out and each beam
    // is drawn again mirrored (x -> 1280 - x). Head anchors are 3D points on
    // the jaw line, mirrored the same way so the neck follows yaw and jaw.
    for (const s of [-1, 1]) {
      const M = ([x, y]) => T([640 + s * (640 - x), y]);
      const A = ([x, y, z]) => this.anchor([640 + s * (640 - x), y, z]);
      // Neck: an outer strut from the jaw to the trapezius, which runs down
      // onto the shoulder pad, and an inner strut onto the collar.
      this.line(this.palette.secondary, [M([330, 660]), M([365, 635]), A([414, 585 + 5.28 * j, 40])]);
      this.line(this.palette.secondary, [M([365, 635]), M([568, 713])]);
      this.line(this.palette.secondary, [M([430, 660]), A([475, 625 + 15 * j, 92])]);
      // Shoulder pad: top face, front face and the inner edge down to the chest.
      this.line(this.palette.primary, [M([136, 1027]), M([38, 853]), M([123, 708]), M([302, 647]), M([415, 700])]);
      this.line(this.palette.secondary, [M([123, 708]), M([260, 752]), M([415, 700]), M([425, 749])]);
      this.line(this.palette.primary, [M([38, 853]), M([192, 936]), M([231, 1021])]);
      this.line(this.palette.secondary, [M([192, 936]), M([260, 752])]);
      // Chest cavity wall and lower bevel.
      this.line(this.palette.secondary, [M([229, 1020]), M([229, 950]), M([303, 780]), M([568, 713]), M([604, 692]), M([640, 692])]);
      this.line(this.palette.secondary, [M([238, 930]), M([308, 1026])]);
      this.line(this.palette.primary, [M([308, 1026]), M([488, 1006]), M([640, 1002])]);
    }
    emitRatchetChestPlate(this, this.cfg, this.palette, (this.torsoMorph && this.torsoMorph.chestScale) || 1, {
      t: this.t,
      openJaw: this.openJaw,
      roundness: this.roundness,
      dispatch: this.dispatch,
      torsoMorph: this.torsoMorph,
    });
  }

  // Seated in a row of seats (video/): only the head, on the rails of its neck.
  // The rails run from the jaw down to fixed points, where a body drawn by
  // whoever asked for this form has its mounting ring; they follow the head as
  // it turns and bobs. The picture is the frame SEATED_VIEW gives.
  seated() {
    this.head = 0;
    const j = this.openJaw;
    const { primary, secondary } = this.palette;
    for (const s of [-1, 1]) {
      const M = ([x, y]) => [640 + s * (640 - x), y];
      const A = ([x, y, z]) => this.anchor([640 + s * (640 - x), y, z]);
      this.line(secondary, [M(SEATED_RING[0]), A([414, 585 + 5.28 * j, 40])]);
      this.line(primary, [M(SEATED_RING[1]), A([475, 625 + 15 * j, 92])]);
    }
  }

  title(rawText) {
    emitRatchetTitle(this, rawText, { color: this.palette.accent });
  }

  emit(state) {
    const compact = !!state.compact;
    this.cfg = normalizeRatchetConfig(state.avatarConfig);
    this.palette = resolveRatchetPalette(this.cfg);
    const morphs = resolveRatchetMorph(this.cfg);
    this.headMorph = morphs.head;
    this.torsoMorph = morphs.torso;
    this.t = state.t || 0;
    this.openJaw = state.open || 0;
    this.roundness = state.round || 0;
    this.dispatch = state.dispatch != null ? state.dispatch : 1.5;
    // Match Cyber/Goldeneye screen-space orientation: +state.yaw turns right, -state.pitch tilts up.
    this.yaw = -(state.yaw || 0);
    this.pitch = -(state.pitch || 0);
    this.gazeX = clamp(Number(state.gazeSmoothX != null ? state.gazeSmoothX : state.gazeX) || 0, -1, 1);
    this.gazeY = clamp(Number(state.gazeSmoothY != null ? state.gazeSmoothY : state.gazeY) || 0, -1, 1);
    this.bobZ = state.bobZ != null ? state.bobZ : 0;
    this.ratchetTeethAdvanced = state.ratchetTeethAdvanced != null ? state.ratchetTeethAdvanced : 0.14;
    this.thickness = compact ? 1.22 : state.form === "seated" ? 1.5 : 1;
    this.vertCount = 0;
    const flatHead = normalizeAvatarHead(state.headId);
    if (flatHead === "paddle" || flatHead === "oscilloscope" || flatHead === "echo" || flatHead === "axiom") {
      // Flat pre-projected beams through the same phosphor pipeline.
      this.head = 0;
      this.thickness = 1;
      if (flatHead === "paddle") emitMorsePaddle(this, state);
      else if (flatHead === "echo") emitEcho(this, state);
      else if (flatHead === "axiom") emitAxiom(this, state);
      else emitOscilloscope(this, state);
      return;
    }
    if (compact) {
      this.face();
    } else if (state.form === "seated") {
      this.seated();
      this.face();
      this.head = 0;
    } else {
      this.body();
      this.face();
      this.head = 0;
      this.title(resolveRatchetTitle(state.avatarConfig, state.titleText, "RATCHET"));
    }
  }

  render(state) {
    const gl = this.gl;
    const compact = !!state.compact;
    const sz = compact ? 128 : Math.min(720, Math.max(320, Math.round(280 * (window.devicePixelRatio || 1))));
    const seated = !compact && state.form === "seated";
    const uCenter = compact ? [640, 365] : seated ? SEATED_VIEW.center : [640, 690];
    const uScale = compact ? 425 : seated ? SEATED_VIEW.scale : 700;
    const uPixel = (uScale * 2) / sz;

    gl.viewport(0, 0, sz, sz);
    gl.clearColor(0, 0, 0, 1);
    gl.clear(gl.COLOR_BUFFER_BIT);
    gl.disable(gl.DEPTH_TEST);
    gl.disable(gl.CULL_FACE);
    gl.enable(gl.BLEND);
    gl.blendFunc(gl.ONE, gl.ONE);

    this.emit(state);

    gl.useProgram(this.program);
    gl.uniform2f(this.uCenter, uCenter[0], uCenter[1]);
    gl.uniform1f(this.uScale, uScale);
    gl.uniform1f(this.uTime, this.t);
    gl.uniform1f(this.uPixel, uPixel);

    gl.bindBuffer(gl.ARRAY_BUFFER, this.vbo);
    gl.bufferData(gl.ARRAY_BUFFER, this.vert.subarray(0, this.vertCount), gl.DYNAMIC_DRAW);
    const stride = 9 * 4;
    if (this.aPos >= 0) { gl.enableVertexAttribArray(this.aPos); gl.vertexAttribPointer(this.aPos, 2, gl.FLOAT, false, stride, 0); }
    if (this.aUV >= 0) { gl.enableVertexAttribArray(this.aUV); gl.vertexAttribPointer(this.aUV, 2, gl.FLOAT, false, stride, 8); }
    if (this.aColor >= 0) { gl.enableVertexAttribArray(this.aColor); gl.vertexAttribPointer(this.aColor, 3, gl.FLOAT, false, stride, 16); }
    if (this.aBeam >= 0) { gl.enableVertexAttribArray(this.aBeam); gl.vertexAttribPointer(this.aBeam, 2, gl.FLOAT, false, stride, 28); }
    gl.drawArrays(gl.TRIANGLES, 0, this.vertCount / 9);
    for (const loc of [this.aPos, this.aUV, this.aColor, this.aBeam]) if (loc >= 0) gl.disableVertexAttribArray(loc);
    gl.disable(gl.BLEND);
  }
}

// ---------------------------------------------------------------------------
// Composite renderer: a single WebGL context drives both the "ratchet"
// vector-CRT beam head and the "cyber" pixel-wireframe head (plus 2D fallback).
// ---------------------------------------------------------------------------

class CompositeAvatarRenderer {
  constructor(canvas, opts = {}) {
    this.canvas = canvas;
    this.opts = opts || {};
    this.gl = null;
    this.isGL2 = false;
    this.cyber = null;
    this.ratchet = null;
    this.goldeneye = null;
    this.crt = null;
    this.nixie = null;
    this.trace = null;
    this.crease = null;
    this.shader = null;
    this.fallback2d = null;
    this.lastKey = "";
    this.onBakeDone = null;
    this.initGL();
  }

  initGL() {
    const attrs = {
      antialias: false,
      alpha: false,
      depth: true,
      stencil: false,
      powerPreference: "low-power",
      preserveDrawingBuffer: !!this.opts.preserve,
    };
    let gl = null;
    let isGL2 = false;
    try {
      gl = this.canvas.getContext("webgl2", attrs);
      if (gl) isGL2 = true;
    } catch {
      gl = null;
    }
    if (!gl) {
      try {
        gl = this.canvas.getContext("webgl", attrs) || this.canvas.getContext("experimental-webgl", attrs);
      } catch {
        gl = null;
      }
    }
    this.gl = gl;
    this.isGL2 = isGL2;
    this.lastKey = "";
    this.cyber = null;
    this.ratchet = null;
    this.goldeneye = null;
    this.crt = null;
    this.nixie = null;
    this.trace = null;
    this.crease = null;
    this.shader = null;
    this.fallback2d = null;
    if (gl) {
      try {
        this.cyber = new WebGLRenderer(this.canvas, gl, isGL2);
        this.cyber.onBakeDone = () => {
          if (typeof this.onBakeDone === "function") this.onBakeDone();
        };
      } catch (err) {
        if (typeof console !== "undefined" && console.warn) console.warn("[avatarTV] cyber head init failed:", err);
        this.cyber = null;
      }
      try {
        this.ratchet = new RatchetBeamRenderer(this.canvas, gl, isGL2);
      } catch (err) {
        if (typeof console !== "undefined" && console.warn) console.warn("[avatarTV] ratchet head init failed:", err);
        this.ratchet = null;
      }
      try {
        this.goldeneye = new GoldeneyeSharedRenderer(this.canvas, gl, isGL2, {
          onTextureLoaded: () => {
            if (typeof this.onBakeDone === "function") this.onBakeDone();
          },
        });
      } catch (err) {
        if (typeof console !== "undefined" && console.warn) console.warn("[avatarTV] goldeneye head init failed:", err);
        this.goldeneye = null;
      }
      try {
        this.crt = new CrtHeadRenderer(this.canvas, gl);
      } catch (err) {
        if (typeof console !== "undefined" && console.warn) console.warn("[avatarTV] crt head init failed:", err);
        this.crt = null;
      }
      try {
        this.nixie = new NixieHeadRenderer(this.canvas, gl);
      } catch (err) {
        if (typeof console !== "undefined" && console.warn) console.warn("[avatarTV] nixie head init failed:", err);
        this.nixie = null;
      }
      try {
        this.trace = new TraceHeadRenderer(this.canvas, gl);
      } catch (err) {
        if (typeof console !== "undefined" && console.warn) console.warn("[avatarTV] trace head init failed:", err);
        this.trace = null;
      }
      try {
        this.crease = new CreaseHeadRenderer(this.canvas, gl);
      } catch (err) {
        if (typeof console !== "undefined" && console.warn) console.warn("[avatarTV] crease head init failed:", err);
        this.crease = null;
      }
      try {
        this.shader = new ShaderHeadPresenter(this.canvas, gl);
      } catch (err) {
        if (typeof console !== "undefined" && console.warn) console.warn("[avatarTV] shader head init failed:", err);
        this.shader = null;
      }
    }
    if (!this.cyber && !this.ratchet && !this.goldeneye && !this.crt && !this.nixie && !this.trace && !this.crease) {
      this.fallback2d = new Canvas2DRenderer(this.canvas);
    }
  }

  isWebGL() {
    return !!(this.gl && (this.cyber || this.ratchet || this.goldeneye || this.crt || this.nixie || this.trace || this.crease));
  }

  render(state) {
    let headId = normalizeAvatarHead(state.headId);
    const compact = !!state.compact;
    if (this.fallback2d) {
      this.applySize(headId, compact);
      this.fallback2d.render(state);
      return;
    }
    if (headId === "shader") {
      // A bot's own shader is drawn in a context of its own and copied in at
      // whatever size it was given. With no frame to show (it is still being
      // tried, was switched off, or is not allowed here) the default head stands in.
      if (this.shader && this.shader.render(state)) {
        this.lastKey = "shader";
        this.canvas.classList.remove("is-pixelated");
        return;
      }
      headId = "ratchet";
      state = Object.assign({}, state, { headId });
    }
    this.applySize(headId, compact);
    if (headId === "cyber") {
      if (this.cyber) this.cyber.render(state);
    } else if (headId === "goldeneye") {
      if (this.goldeneye) this.goldeneye.renderAvatarState(state);
    } else if (headId === "crt") {
      if (this.crt) this.crt.render(state);
    } else if (headId === "nixie") {
      if (this.nixie) this.nixie.render(state);
    } else if (headId === "trace") {
      if (this.trace) this.trace.render(state);
    } else if (headId === "crease") {
      if (this.crease) this.crease.render(state);
    } else if (this.ratchet) {
      this.ratchet.render(state);
    }
  }

  // Resize the drawing buffer and toggle pixelation only when (headId, compact)
  // changes so frame-to-frame renders never reallocate.
  applySize(headId, compact) {
    const key = headId + "|" + (compact ? 1 : 0);
    if (key === this.lastKey) return;
    this.lastKey = key;
    if (headId === "cyber") {
      this.canvas.width = RES;
      this.canvas.height = RES;
      this.canvas.classList.add("is-pixelated");
    } else if (headId === "goldeneye") {
      const dpr = (typeof window !== "undefined" && window.devicePixelRatio) || 1;
      const sz = compact ? 128 : Math.min(512, Math.max(264, Math.round(264 * dpr)));
      this.canvas.width = sz;
      this.canvas.height = sz;
      this.canvas.classList.remove("is-pixelated");
    } else if (headId === "crt") {
      // Low-resolution pixel art on the full TV; smooth when shrunk to a badge.
      const sz = compact ? CRT_COMPACT_RES : CRT_RES;
      this.canvas.width = sz;
      this.canvas.height = sz;
      this.canvas.classList.toggle("is-pixelated", !compact);
    } else if (headId === "nixie") {
      // Smooth, and sharp enough for the mouth's electrodes to read.
      const sz = compact ? NIXIE_COMPACT_RES : Math.min(640, Math.max(320, Math.round(300 * (window.devicePixelRatio || 1))));
      this.canvas.width = sz;
      this.canvas.height = sz;
      this.canvas.classList.remove("is-pixelated");
    } else if (headId === "trace") {
      // Smooth, and sharp enough for the circuit traces to read.
      const sz = compact ? TRACE_COMPACT_RES : Math.min(640, Math.max(320, Math.round(300 * (window.devicePixelRatio || 1))));
      this.canvas.width = sz;
      this.canvas.height = sz;
      this.canvas.classList.remove("is-pixelated");
    } else if (headId === "crease") {
      // Smooth, and sharp enough for the crease lines to read.
      const sz = compact ? CREASE_COMPACT_RES : Math.min(720, Math.max(320, Math.round(320 * (window.devicePixelRatio || 1))));
      this.canvas.width = sz;
      this.canvas.height = sz;
      this.canvas.classList.remove("is-pixelated");
    } else {
      const sz = compact ? 128 : Math.min(720, Math.max(320, Math.round(280 * (window.devicePixelRatio || 1))));
      this.canvas.width = sz;
      this.canvas.height = sz;
      this.canvas.classList.remove("is-pixelated");
    }
  }

  dispose() {
    if (this.goldeneye) {
      try {
        this.goldeneye.dispose();
      } catch {
        /* no-op */
      }
    }
    const gl = this.gl;
    if (gl) {
      try {
        const ext = gl.getExtension("WEBGL_lose_context");
        if (ext) ext.loseContext();
      } catch {
        /* no-op */
      }
    }
  }
}

// ---------------------------------------------------------------------------
// Named avatar catalog & normalization
// ---------------------------------------------------------------------------

const AVATAR_HEADS = [
  { id: "ratchet", label: "ratchet (default)", hasOwnNameplate: true },
  { id: "cyber", label: "cyber", hasOwnNameplate: false },
  { id: "goldeneye", label: "goldeneye (3D low-poly)", hasOwnNameplate: false },
  { id: "paddle", label: "paddle (Morse iambic key)", hasOwnNameplate: false },
  { id: "oscilloscope", label: "oscilloscope (Lissajous trace)", hasOwnNameplate: false },
  { id: "crt", label: "crt (robot with a CRT head)", hasOwnNameplate: false },
  { id: "echo", label: "echo (sliced hologram head)", hasOwnNameplate: false },
  { id: "nixie", label: "nixie (vacuum-tube robot head)", hasOwnNameplate: false },
  { id: "trace", label: "trace (transparent circuitry head)", hasOwnNameplate: false },
  { id: "crease", label: "crease (kinetic origami sculpture)", hasOwnNameplate: false },
  { id: "axiom", label: "axiom (nested geometric solids)", hasOwnNameplate: false },
  { id: "shader", label: "shader (written by the bot)", hasOwnNameplate: false },
];

// Normalize any stored / legacy head id down to one of the catalog entries:
//   "goldeneye", "goldeneye-007", "lowpoly" -> "goldeneye"
//   "cyber", "wirehead-facet", "wirehead-smooth" -> "cyber"
//   "paddle" -> "paddle" (vector Morse iambic paddle)
//   "oscilloscope" -> "oscilloscope" (vector X-Y scope, voice as a Lissajous trace)
//   "crt", "crt-head" -> "crt" (low-poly robot with a pixel face on a CRT head)
//   "echo" -> "echo" (holographic head rebuilt from stacked scan slices)
//   "nixie" -> "nixie" (hanging electromechanical head with vacuum-tube eyes)
//   "trace" -> "trace" (transparent head with its circuitry on show)
//   "axiom" -> "axiom" (four nested Platonic solids, no face)
//   "crease" -> "crease" (folding origami sculpture, no face)
//   "shader" -> "shader" (a fragment shader the bot wrote, in avatar_config.shader)
//   "" (unset), "default", "ratchet", or anything unknown -> "ratchet" (default)
function normalizeAvatarHead(id) {
  const v = String(id || "").trim().toLowerCase();
  if (v === "goldeneye" || v === "goldeneye-007" || v === "lowpoly") return "goldeneye";
  if (v === "cyber" || v === "wirehead-facet" || v === "wirehead-smooth") return "cyber";
  if (v === "paddle") return "paddle";
  if (v === "oscilloscope") return "oscilloscope";
  if (v === "crt" || v === "crt-head") return "crt";
  if (v === "echo") return "echo";
  if (v === "nixie") return "nixie";
  if (v === "trace") return "trace";
  if (v === "crease") return "crease";
  if (v === "axiom") return "axiom";
  if (v === "shader") return "shader";
  return "ratchet";
}

// ---------------------------------------------------------------------------
// Head registry (plug-and-play per-bot heads)
// ---------------------------------------------------------------------------

const headRegistry = new Map();
const headMetaRegistry = new Map();
const rigCache = new Map();

// Returns true when an avatar shader/theme declares that it renders its own
// bot nameplate inside the shader canvas itself (e.g. "ratchet"), so the TV
// omits the default HTML lower-third nameplate. Shaders without an in-shader
// nameplate ("cyber", "goldeneye") return false and show the default nameplate.
function avatarHeadHasOwnNameplate(headId) {
  const raw = String(headId || "").trim().toLowerCase();
  if (raw && headMetaRegistry.has(raw)) {
    return Boolean(headMetaRegistry.get(raw).hasOwnNameplate);
  }
  const norm = normalizeAvatarHead(headId);
  if (headMetaRegistry.has(norm)) {
    return Boolean(headMetaRegistry.get(norm).hasOwnNameplate);
  }
  const entry = AVATAR_HEADS.find((h) => h.id === norm);
  return Boolean(entry && entry.hasOwnNameplate);
}

function getRig(headId) {
  // Only the "cyber" pixel-wireframe head uses the 3D mesh rig; "ratchet" is a
  // pure vector-CRT beam head and never touches this path.
  const id = "cyber";
  if (!rigCache.has(id)) {
    const builder = headRegistry.get(id);
    const rig = builder ? builder() : buildRig(true);
    rigCache.set(id, rig);
  }
  return rigCache.get(id);
}

function registerAvatarHead(id, builder, opts = {}) {
  if (typeof builder === "function") headRegistry.set(id, builder);
  if (opts && typeof opts === "object") {
    headMetaRegistry.set(String(id || "").trim().toLowerCase(), {
      hasOwnNameplate: Boolean(opts.hasOwnNameplate || opts.rendersOwnNameplate),
    });
  }
  if (rigCache.has(id)) rigCache.delete(id);
}

// Seed the cyber pixel-wireframe head (faceted = the original prototype
// default). "ratchet" is the vector-CRT beam head and needs no 3D rig.
registerAvatarHead("cyber", () => buildRig(true));
registerAvatarHead("wirehead-facet", () => buildRig(true));
registerAvatarHead("wirehead-smooth", () => buildRig(false));

function resolveBotChannel(bot, allBots) {
  const list = allBots || [];
  const idx = bot ? list.findIndex((b) => b.id === bot.id) : -1;
  return {
    channelNum: idx >= 0 ? idx + 1 : 1,
    botId: bot ? bot.id || "" : "",
    podId: bot ? bot.pod_id || "" : "",
    label: bot ? bot.display_name || bot.name || "Bot" : "STANDBY",
    headId: normalizeAvatarHead(bot && bot.avatar_head),
    avatarConfig: (bot && (bot.avatar_config || bot.avatarConfig)) || null,
  };
}

// ---------------------------------------------------------------------------
// Speech driving (real-time audio lip-sync + viseme fallback)
// ---------------------------------------------------------------------------

const VIS = {
  a: [1, 0.5, 0], e: [0.65, 0.9, 0], i: [0.5, 1, 0], o: [0.85, 0, 1], u: [0.55, 0, 1], y: [0.5, 0.8, 0],
  m: [0, 0.3, 0], b: [0, 0.3, 0], p: [0, 0.3, 0], f: [0.15, 0.6, 0], v: [0.15, 0.6, 0],
  w: [0.35, 0, 0.9], r: [0.4, 0, 0.5], q: [0.35, 0, 0.8],
};

function viseme(ch) {
  ch = (ch || " ").toLowerCase();
  if (VIS[ch]) return VIS[ch];
  return /[a-z0-9]/.test(ch) ? [0.38, 0.55, 0] : [0, 0.3, 0];
}

// ---------------------------------------------------------------------------
// The avatarTV stage (always docked in the top-left corner: big when the
// sidebar is open, small mini-TV when the sidebar is closed; click toggles).
// ---------------------------------------------------------------------------

let mounted = false;
let dockEl = null;
let tvEl = null;
let screenEl = null;
let nameEl = null;
let barEl = null;
let stopEl = null;
let liveEl = null;
let queueEl = null;
let captionShellEl = null;
let captionEl = null;
let captionTextEl = null;
let captionResizerEl = null;
let renderer = null;

const TV_CAPTION_STORAGE_KEY = "ratchet.tvCaptionHeight";
const TV_CAPTION_MIN_H = 47; // 1px divider + 4px/2px pad + 32px (2 lines @ 16px) + 8px resizer
const TV_CAPTION_MAX_H = 480;
const TV_CAPTION_LINE_H = 16;

let preferredCaptionH = TV_CAPTION_MIN_H;
let onWindowResizeCaption = null;
let lastCaptionRenderKey = null;
let lastMetaIsPreview = false;

// Rolling per-bot spoken transcription. Completed utterances are kept as plain
// strings (never DOM nodes) so the caption DOM stays bounded no matter how long
// a bot talks; each bot has its own bounded ring buffer so switching bots never
// mixes one bot's speech into another's caption.
const CAPTION_MAX_UTTERANCES = 12;
const CAPTION_MAX_CHARS = 1600;
let captionBufferBotId = ""; // bot whose rolling buffer is currently active
let captionBuffers = new Map(); // botId -> string[] (oldest first)
let captionLiveUtteranceId = ""; // stable id of the utterance being spoken now
let captionLiveRevealed = ""; // words actually revealed so far (normalized)
let captionLiveFinalized = false; // live utterance already committed to its buffer

let rafId = null;
let visibleFlag = true;
let sidebarCb = null;
let sampleSpeechFn = null;
let currentHeadId = "ratchet";
let currentAvatarConfig = null;
let currentTitleText = "RATCHET";
let lastAvatarConfigKey = "";
let last = 0;
let t = 0;

// Ratchet crown / chest-dispatch animation state, shared across the TV and
// (for the speaking thumbnail) the sidebar avatars.
let speakingBotId = "";
let botBusyFlag = false;
let busyMix = 0; // smoothed botBusyFlag for heads that animate "thinking"
let ratchetRun = 0; // continuously advancing crown rotation while talking/busy
let ratchetIdleT = 0; // idle clock driving the 1-tooth-per-2.2s detent click
let ratchetDispatch = 1.5; // chest hex-to-minibots dispatch wave phase (>=1 = settled)
let ratchetDispatchTimer = 0;
let wasSpeakingRatchet = false;
const paddleKeyer = new MorseKeyer(); // dit/dah squeeze amounts for the "paddle" head

const S = { open: 0, wide: 0, round: 0, brow: 0, talk: 0 };
const look = { x: 0, y: 0 };
const aim = { x: 0, y: 0 };
let lookT = 1.5;
let onCam = true;
let wasTalking = false;
let blinkT = 2.5;
let blink = 0;
let hold = 0;
const rot = { x: 0, y: 0, z: 0 };
const held = { x: 0, y: 0, z: 0 };
let glitchT = 0;
let channelSwitchUntil = 0;
let prevRms = 0;
let lastSpeakingBotId = null;
let fallbackViseme = { key: "", pos: 0, text: "" };
const reduce = typeof matchMedia !== "undefined" && matchMedia("(prefers-reduced-motion: reduce)").matches;
const snap = (v, q) => Math.round(v / q) * q;

// TV-confined pointer tracking: eyes and head track the mouse ONLY while the
// pointer hovers inside #avatar-tv (in both maximized and minimized TV modes).
let tvPointerInside = false;
let tvPointerClientX = -1;
let tvPointerClientY = -1;
const tvPointerTarget = { x: 0, y: 0 };
const tvPointerSmooth = { x: 0, y: 0 };
let tvHoverMix = 0;
let lastCompactState = null;
let lastRenderedGazeX = 0;
let lastRenderedGazeY = 0;

function updateTVPointerFromClient(clientX, clientY) {
  if (!tvEl || !Number.isFinite(clientX) || !Number.isFinite(clientY)) {
    tvPointerInside = false;
    return false;
  }
  const rect = tvEl.getBoundingClientRect();
  if (
    rect.width <= 0 ||
    rect.height <= 0 ||
    clientX < rect.left ||
    clientX > rect.right ||
    clientY < rect.top ||
    clientY > rect.bottom
  ) {
    tvPointerInside = false;
    return false;
  }
  tvPointerTarget.x = clamp(((clientX - rect.left) / rect.width) * 2 - 1, -1, 1);
  tvPointerTarget.y = clamp(1 - ((clientY - rect.top) / rect.height) * 2, -1, 1);
  tvPointerInside = true;
  return true;
}

function getTrackingState() {
  return {
    hovering: tvPointerInside,
    hoverMix: tvHoverMix,
    targetX: tvPointerTarget.x,
    targetY: tvPointerTarget.y,
    smoothX: tvPointerSmooth.x,
    smoothY: tvPointerSmooth.y,
    yaw: rot.y,
    pitch: rot.x,
    gazeX: lastRenderedGazeX,
    gazeY: lastRenderedGazeY,
  };
}

// Idle crown ratchet: step exactly one tooth every 2.2s via a crisp mechanical
// detent (ease-out over the first 16% of the cycle, then hold the settled tooth).
function ratchetIdleTeeth(T) {
  const cycle = T / 2.2;
  const whole = Math.floor(cycle);
  const frac = cycle - whole;
  const step = frac < 0.16 ? 1 - Math.pow(1 - frac / 0.16, 3) : 1;
  return whole + step;
}

// The TV set stays visible in the top-left corner in both expanded (big) and
// collapsed (mini) states; pause only when explicitly hidden or tab-hidden.
function isVisible() {
  return visibleFlag && (typeof document === "undefined" || !document.hidden);
}

function start() {
  if (rafId == null && isVisible()) rafId = requestAnimationFrame(frame);
}

function stop() {
  if (rafId != null) {
    cancelAnimationFrame(rafId);
    rafId = null;
  }
}

function triggerChannelSwitch() {
  if (reduce || !tvEl) return;
  tvEl.classList.add("is-channel-switch");
  channelSwitchUntil = performance.now() + 140;
}

function gaze(dt, talking) {
  lookT -= dt;
  if (talking && !wasTalking) {
    onCam = false;
    lookT = 0;
  }
  wasTalking = talking;
  if (lookT <= 0) {
    const r = Math.random;
    const side = r() < 0.5 ? -1 : 1;
    if (reduce) {
      look.x = 0; look.y = 0; lookT = 5;
    } else if (talking) {
      onCam = !onCam;
      if (onCam) {
        look.x = 0; look.y = 0;
        lookT = 1.6 + r() * 2.6;
      } else {
        look.x = side * (0.3 + r() * 0.4);
        look.y = -0.15 + r() * 0.5;
        lookT = 0.35 + r() * 0.6;
      }
    } else {
      onCam = r() < 0.3;
      if (onCam) look.x = look.y = 0;
      else {
        look.x = side * (0.35 + r() * 0.65);
        look.y = r() - 0.5;
      }
      lookT = 1.2 + r() * 3;
    }
  }
  const k = Math.min(1, dt * 3);
  aim.x += (look.x - aim.x) * k;
  aim.y += (look.y - aim.y) * k;
}

// Live, idle heads draw at a reduced rate to save power. The offline video
// renderer (video/) steps its own clock and turns that off, so that every
// frame it captures is a fresh one.
let frameThrottle = true;
// How the figure is posed. "" is the set's usual picture; "seated" is the
// figure for a row of seats (video/): a narrow torso that runs out of the
// bottom of the picture, and no nameplate.
let figureForm = "";

function frame(now) {
  rafId = null;
  if (!isVisible()) return;
  rafId = requestAnimationFrame(frame);
  // The Morse paddle keys 60 ms dits, and the oscilloscope trace and echo's
  // slices follow the voice directly, so they need full frame rate while talking.
  const fastHead = currentHeadId === "paddle" || currentHeadId === "oscilloscope" || currentHeadId === "echo" || currentHeadId === "nixie" || currentHeadId === "trace" || currentHeadId === "axiom" || currentHeadId === "crease";
  // Trace's and axiom's signals race round while they think, and crease's
  // folds circle its wings, which needs it too. So does crease turning right
  // round, which it also does when left alone.
  const racing = ((currentHeadId === "trace" || currentHeadId === "axiom" || currentHeadId === "crease") && busyMix > 0.05) || (currentHeadId === "crease" && creaseTurning());
  // A bot's own shader usually moves all the time, so it idles at 30 frames a second.
  const minFrameMs = !frameThrottle ? 0 : tvPointerInside || tvHoverMix > 0.01 || (wasTalking && (fastHead || currentHeadId === "shader")) || racing ? 16 : currentHeadId === "shader" ? 32 : 48;
  if (now - last < minFrameMs) return;
  const dt = Math.min((now - last) / 1000, 0.1);
  last = now;
  t += dt;
  const compact = sidebarCb ? !!sidebarCb() : false;
  if (compact !== lastCompactState) {
    lastCompactState = compact;
    if (tvPointerInside) {
      updateTVPointerFromClient(tvPointerClientX, tvPointerClientY);
    }
  }

  if (channelSwitchUntil && now >= channelSwitchUntil && tvEl) {
    tvEl.classList.remove("is-channel-switch");
    channelSwitchUntil = 0;
  }

  // Sample live speech.
  let sp = null;
  if (sampleSpeechFn) {
    try {
      sp = sampleSpeechFn();
    } catch {
      sp = null;
    }
  }

  // Drive the live word-by-word caption directly from the speech snapshot,
  // only while maximized and only for non-preview utterances. Completed
  // utterances accumulate into a bounded per-bot rolling buffer (via
  // finalizeCaptionLive) so a bot's recent spoken text is never cleared
  // between utterances; auditions replay history without polluting the buffer.
  if (sp && sp.speaking && !lastMetaIsPreview && captionEl && !captionEl.hidden) {
    const botId = sp.botId || "";
    const key = sp.utteranceKey || "";
    const words = Array.isArray(sp.words) ? sp.words : [];
    const count = sp.wordCount || 0;
    const track = sp.kind !== "audition";
    if (track) {
      const uid = captionUtteranceId(key);
      if (botId !== captionBufferBotId) {
        finalizeCaptionLive();
        captionBufferBotId = botId;
        captionLiveUtteranceId = "";
        captionLiveRevealed = "";
        captionLiveFinalized = false;
      }
      if (uid && uid !== captionLiveUtteranceId) {
        // A genuinely new utterance. The server may rewrite the same
        // utterance's summary text in place (Morse/chime normalization), which
        // changes the key's text but keeps the same id; keying on the id means
        // that rewrite is never treated as a second utterance.
        finalizeCaptionLive();
        captionLiveUtteranceId = uid;
        captionLiveRevealed = "";
        captionLiveFinalized = false;
      }
      if (uid && count > 0 && words.length) {
        captionLiveRevealed = words.slice(0, Math.min(count, words.length)).join(" ");
      }
    }
    renderCaptionLive(getCaptionBuffer(track ? captionBufferBotId : botId), words, count, {
      placeholder: "…",
      utteranceKey: key,
    });
  }

  let talking = false;
  let tgt = REST;
  speakingBotId = sp && sp.speaking && sp.botId ? sp.botId : "";
  if (sp && sp.speaking) {
    talking = true;
    // Back-to-back queue shifts to a new botId trigger a CRT channel switch.
    if (sp.botId !== lastSpeakingBotId) {
      if (lastSpeakingBotId !== null && sp.botId) triggerChannelSwitch();
      lastSpeakingBotId = sp.botId;
    }
    const visKey = (sp.botId || "") + "\u0000" + (sp.text || "");
    if (fallbackViseme.key !== visKey) fallbackViseme = { key: visKey, pos: 0, text: sp.text || "" };
    if (sp.hasActiveAudio && sp.analyserDead) {
      fallbackViseme.pos += 14 * dt;
      tgt = viseme((sp.text || "")[Math.floor(fallbackViseme.pos)]).slice();
    } else if (sp.hasActiveAudio && sp.rms > 0.011) {
      const rms = sp.rms;
      const open = Math.pow(clamp((rms - 0.011) * 5.8, 0, 1), 0.68) * (0.82 + 0.18 * Math.sin(t * 17));
      const bright = sp.highBand / (sp.lowBand + sp.highBand + 1e-4);
      const wide = lerp(0.1, 0.9, clamp(bright, 0, 1));
      const round = lerp(0.9, 0.05, clamp(bright, 0, 1));
      tgt = [open, wide, round];
      if (rms - prevRms > 0.075) S.brow = 1;
    } else {
      tgt = REST;
    }
    prevRms = sp.rms || 0;
  } else {
    lastSpeakingBotId = null;
    prevRms = 0;
  }

  paddleKeyer.update(dt, sp);

  const k = Math.min(1, dt * 22);
  S.open += (tgt[0] - S.open) * k;
  S.wide += (tgt[1] - S.wide) * k;
  S.round += (tgt[2] - S.round) * k;
  S.talk += ((talking ? 1 : 0) - S.talk) * Math.min(1, dt * 4);
  S.brow *= Math.exp(-dt * 3);
  busyMix += ((botBusyFlag ? 1 : 0) - busyMix) * Math.min(1, dt * 3);
  if (tvEl) tvEl.classList.toggle("talk", talking);
  if (dockEl) dockEl.classList.toggle("talk", talking);
  if (glitchT > 0 && (glitchT -= dt) <= 0) {
    if (tvEl) tvEl.classList.remove("gl");
  }

  // Ratchet crown ratchet + chest dispatch wave animation.
  const ratchetRunning = talking || botBusyFlag;
  if (ratchetRunning) {
    ratchetRun += dt * (2.6 + 2.8 * S.open);
  } else {
    ratchetIdleT += dt;
  }
  if (talking && !wasSpeakingRatchet) ratchetDispatch = 0;
  if (ratchetRunning) {
    ratchetDispatchTimer += dt;
    if (ratchetDispatch >= 1.5 && ratchetDispatchTimer > 2.0) {
      ratchetDispatch = 0;
      ratchetDispatchTimer = 0;
    }
  } else {
    ratchetDispatchTimer = 0;
  }
  ratchetDispatch = Math.min(ratchetDispatch + dt * 0.85, 1.5);
  wasSpeakingRatchet = talking;
  const ratchetTeethAdvanced = ratchetRun + ratchetIdleTeeth(ratchetIdleT);

  // Head pose (pixel-snapped, matching the prototype).
  if (!reduce && talking && hold <= 0 && Math.random() < dt * 0.8) {
    hold = 0.15 + Math.random() * 0.2;
    held.x = rot.x; held.y = rot.y; held.z = rot.z;
    if (tvEl) tvEl.classList.add("gl");
    glitchT = 0.12;
  }
  const m = reduce ? 0 : 1;
  gaze(dt, talking);
  let idleRotX = snap(m * (0.03 * Math.sin(t * 0.5) - aim.y * 0.06 - S.talk * 0.03 * Math.sin(t * 5.3)), 0.02);
  let idleRotY = snap(lerp(0.12, 0.03, S.talk) + m * (lerp(0.14, 0.05, S.talk) * Math.sin(t * 0.33) + aim.x * lerp(0.17, 0.1, S.talk) + S.talk * 0.04 * Math.sin(t * 2.7)), 0.03);
  let idleRotZ = snap(-0.03 + m * (0.03 * Math.sin(t * 0.27) + S.talk * 0.02 * Math.sin(t * 3.1)), 0.02);
  if (hold > 0) {
    hold -= dt;
    idleRotX = held.x;
    idleRotY = held.y + (Math.floor(hold * 18) % 2 ? 0.06 : 0);
    idleRotZ = held.z;
  }

  if (tvPointerInside && !reduce) {
    const kp = Math.min(1, dt * 15);
    tvPointerSmooth.x += (tvPointerTarget.x - tvPointerSmooth.x) * kp;
    tvPointerSmooth.y += (tvPointerTarget.y - tvPointerSmooth.y) * kp;
    tvHoverMix += (1 - tvHoverMix) * Math.min(1, dt * 12);
  } else {
    tvHoverMix += (0 - tvHoverMix) * Math.min(1, dt * 5.5);
    if (tvHoverMix < 0.002) tvHoverMix = 0;
  }

  const hoverPitch = -tvPointerSmooth.y * 0.26;
  const hoverYaw = tvPointerSmooth.x * 0.36;
  const hoverRoll = -tvPointerSmooth.x * 0.04;
  rot.x = lerp(idleRotX, hoverPitch, tvHoverMix);
  rot.y = lerp(idleRotY, hoverYaw, tvHoverMix);
  rot.z = lerp(idleRotZ, hoverRoll, tvHoverMix);

  blinkT -= dt;
  if (blinkT <= 0) {
    blink = 0.15;
    blinkT = 2 + Math.random() * 4;
  }
  blink = Math.max(0, blink - dt);
  const blinkU = blink > 0 ? 1 : 0;
  const blinkSmooth = blink > 0 ? Math.sin(clamp(blink / 0.15, 0, 1) * Math.PI) : 0;
  const idleGazeX = clamp(snap(look.x * 1.4 - idleRotY * 3, 0.5), -1, 1);
  const idleGazeY = clamp(snap(look.y + idleRotX * 4, 0.5), -1, 1);
  const idleGazeSmoothX = clamp(aim.x * 1.1 - idleRotY * 1.8, -1, 1);
  const idleGazeSmoothY = clamp(aim.y * 0.9 + idleRotX * 2.0, -1, 1);
  const hoverGazeX = clamp(tvPointerSmooth.x, -1, 1);
  const hoverGazeY = clamp(tvPointerSmooth.y, -1, 1);
  const gazeX = clamp(lerp(idleGazeX, hoverGazeX, tvHoverMix), -1, 1);
  const gazeY = clamp(lerp(idleGazeY, hoverGazeY, tvHoverMix), -1, 1);
  const gazeSmoothX = clamp(lerp(idleGazeSmoothX, hoverGazeX, tvHoverMix), -1, 1);
  const gazeSmoothY = clamp(lerp(idleGazeSmoothY, hoverGazeY, tvHoverMix), -1, 1);
  lastRenderedGazeX = gazeSmoothX;
  lastRenderedGazeY = gazeSmoothY;

  const lv = talking ? (Math.random() < 0.5 ? 1 : 0.45) : 0.6 + 0.4 * Math.round(0.5 + 0.5 * Math.sin(t * 2));
  const amber = [lv, 0.77 * lv, 0.19 * lv];
  const R9 = mat3FromEulerXYZ(rot.x, rot.y, rot.z);
  const MHead = makePivotModel(R9, PIVOT.x, PIVOT.y, PIVOT.z);

  try {
    renderer.render({
      t,
      headId: currentHeadId,
      avatarConfig: currentAvatarConfig,
      titleText: currentTitleText,
      form: figureForm,
      compact,
      open: S.open,
      wide: S.wide,
      round: S.round,
      smile: 0.7 - 0.3 * S.round,
      blink: blinkU,
      blinkSmooth,
      brow: S.brow > 0.4 ? 1 : 0,
      browSmooth: S.brow,
      gazeX,
      gazeY,
      gazeSmoothX,
      gazeSmoothY,
      R9,
      MHead,
      amber,
      yaw: rot.y,
      pitch: rot.x,
      roll: rot.z,
      bobZ: 4 * Math.sin(t * 2.2),
      ratchetTeethAdvanced,
      dispatch: ratchetDispatch,
      keyDit: paddleKeyer.dit,
      keyDah: paddleKeyer.dah,
      talk: S.talk,
      busy: busyMix,
      hover: tvHoverMix,
    });
  } catch {
    /* a transient GL error must never break the UI loop */
  }

  // Live sidebar thumbnails (~15 FPS) only while the sidebar is open & visible.
  if (!compact && now - lastThumb >= 66) {
    lastThumb = now;
    paintThumbnails();
  }
}

function paintCurrentState() {
  if (!renderer) return;
  const blinkU = blink > 0 ? 1 : 0;
  const blinkSmooth = blink > 0 ? Math.sin(clamp(blink / 0.15, 0, 1) * Math.PI) : 0;
  const idleGazeX = clamp(snap(look.x * 1.4 - rot.y * 3, 0.5), -1, 1);
  const idleGazeY = clamp(snap(look.y + rot.x * 4, 0.5), -1, 1);
  const idleGazeSmoothX = clamp(aim.x * 1.1 - rot.y * 1.8, -1, 1);
  const idleGazeSmoothY = clamp(aim.y * 0.9 + rot.x * 2.0, -1, 1);
  const hoverGazeX = clamp(tvPointerSmooth.x, -1, 1);
  const hoverGazeY = clamp(tvPointerSmooth.y, -1, 1);
  const gazeX = clamp(lerp(idleGazeX, hoverGazeX, tvHoverMix), -1, 1);
  const gazeY = clamp(lerp(idleGazeY, hoverGazeY, tvHoverMix), -1, 1);
  const gazeSmoothX = clamp(lerp(idleGazeSmoothX, hoverGazeX, tvHoverMix), -1, 1);
  const gazeSmoothY = clamp(lerp(idleGazeSmoothY, hoverGazeY, tvHoverMix), -1, 1);
  const lv = 0.6 + 0.4 * Math.round(0.5 + 0.5 * Math.sin(t * 2));
  const amber = [lv, 0.77 * lv, 0.19 * lv];
  const R9 = mat3FromEulerXYZ(rot.x, rot.y, rot.z);
  const MHead = makePivotModel(R9, PIVOT.x, PIVOT.y, PIVOT.z);
  const compact = sidebarCb ? !!sidebarCb() : false;
  try {
    renderer.render({
      t,
      headId: currentHeadId,
      avatarConfig: currentAvatarConfig,
      titleText: currentTitleText,
      form: figureForm,
      compact,
      open: S.open,
      wide: S.wide,
      round: S.round,
      smile: 0.7 - 0.3 * S.round,
      blink: blinkU,
      blinkSmooth,
      brow: S.brow > 0.4 ? 1 : 0,
      browSmooth: S.brow,
      gazeX,
      gazeY,
      gazeSmoothX,
      gazeSmoothY,
      R9,
      MHead,
      amber,
      yaw: rot.y,
      pitch: rot.x,
      roll: rot.z,
      bobZ: 4 * Math.sin(t * 2.2),
      ratchetTeethAdvanced: ratchetRun + ratchetIdleTeeth(ratchetIdleT),
      dispatch: ratchetDispatch,
      keyDit: paddleKeyer.dit,
      keyDah: paddleKeyer.dah,
      talk: S.talk,
      busy: busyMix,
      hover: tvHoverMix,
    });
  } catch {
    /* ignore transient GL error */
  }
}

// ---------------------------------------------------------------------------
// Sidebar thumbnails: one shared offscreen WebGL context stamps every bot-row
// avatar, so hundreds of bots never exhaust the browser's WebGL context cap.
// ---------------------------------------------------------------------------

let thumbSourceCanvas = null;
let thumbRenderer = null;
let lastThumb = 0;
let staticOutCanvas = null;
const staticAvatarCache = new Map();

function ensureThumbSource() {
  if (thumbSourceCanvas) return;
  thumbSourceCanvas = document.createElement("canvas");
  thumbRenderer = new CompositeAvatarRenderer(thumbSourceCanvas, { preserve: true });
  thumbRenderer.onBakeDone = () => {
    staticAvatarCache.clear();
    refreshStaticAvatarsInDOM();
    if (isVisible()) paintThumbnails();
  };
  thumbSourceCanvas.addEventListener("webglcontextlost", (e) => {
    e.preventDefault();
  });
  thumbSourceCanvas.addEventListener("webglcontextrestored", () => {
    try {
      thumbRenderer.initGL();
      staticAvatarCache.clear();
      refreshStaticAvatarsInDOM();
      if (isVisible()) paintThumbnails();
    } catch {
      /* no-op */
    }
  });
}

// The part of a bot's avatar_config that changes how its head is drawn, as a
// string: the whole config for the heavily customisable heads, only the colour
// theme for the phosphor heads (so bots that share a look share one cached
// render), and nothing for the rest.
function avatarLookConfig(headId, avatarConfig) {
  const norm = normalizeAvatarHead(headId);
  if (norm === "goldeneye" || norm === "ratchet") {
    if (typeof avatarConfig === "string") return avatarConfig;
    return avatarConfig && typeof avatarConfig === "object" ? JSON.stringify(avatarConfig) : "";
  }
  if (norm === "shader") return shaderLookKey(avatarConfig);
  const key = PHOSPHOR_THEME_KEYS[norm];
  if (key) {
    const theme = phosphorThemeId(avatarConfig, norm);
    return theme === phosphorThemesFor(norm)[0].id ? "" : JSON.stringify({ [key]: theme });
  }
  return "";
}

// Render and cache a static PNG data URL of any bot's avatar head (ratchet,
// cyber, or goldeneye + avatarConfig) using the shared offscreen synthesizer
// so inline chat cards show a zero-CPU static avatar image.
function getStaticAvatarDataURL(headId, avatarConfig = null) {
  if (typeof document === "undefined") return "";
  const norm = normalizeAvatarHead(headId);
  const cfgStr = avatarLookConfig(norm, avatarConfig);
  // (A shader head is the default head until its shader has been tried, and again if it fails.)
  const bakedKey = norm === "cyber" ? (getRig("cyber").baked ? "1" : "0") : norm === "shader" ? shaderState(cfgStr) : "1";
  const cacheKey = norm + "\u0000" + cfgStr + "\u0000" + bakedKey;
  if (staticAvatarCache.has(cacheKey)) {
    return staticAvatarCache.get(cacheKey);
  }
  ensureThumbSource();
  if (!thumbRenderer) return "";
  const st = thumbState(norm, 0, 0, 0, cfgStr || null);
  st.t = 0;
  try {
    thumbRenderer.render(st);
    const sz = norm === "cyber" ? 80 : 96;
    if (!staticOutCanvas) staticOutCanvas = document.createElement("canvas");
    staticOutCanvas.width = sz;
    staticOutCanvas.height = sz;
    const ctx = staticOutCanvas.getContext("2d");
    if (!ctx) return "";
    ctx.imageSmoothingEnabled = norm !== "cyber";
    ctx.clearRect(0, 0, sz, sz);
    ctx.drawImage(thumbSourceCanvas, 0, 0, sz, sz);
    const url = staticOutCanvas.toDataURL("image/png");
    if (staticAvatarCache.size > 128) staticAvatarCache.clear();
    staticAvatarCache.set(cacheKey, url);
    return url;
  } catch {
    return "";
  }
}

function refreshStaticAvatarsInDOM() {
  if (typeof document === "undefined") return;
  const imgs = document.querySelectorAll("img.bot-msg-avatar[data-head-id]");
  for (const img of imgs) {
    const url = getStaticAvatarDataURL(img.dataset.headId, img.dataset.avatarConfig || null);
    if (url && img.getAttribute("src") !== url) {
      img.setAttribute("src", url);
    }
  }
}

// A bot's shader has been tried: the still frame for thumbnails and chat
// avatars is ready, or it failed and they go back to the default head. Either
// way they are redrawn, and whoever is listening is told how it went.
let shaderReportFn = null;
onShaderResult((result) => {
  staticAvatarCache.clear();
  refreshStaticAvatarsInDOM();
  if (mounted && isVisible()) paintThumbnails();
  if (shaderReportFn) {
    try {
      shaderReportFn(result);
    } catch {
      /* no-op */
    }
  }
});

function thumbState(headId, open, wide, round, avatarConfig = null) {
  const norm = normalizeAvatarHead(headId);
  const cyber = norm === "cyber";
  const R9 = cyber ? mat3FromEulerXYZ(0, 0.14, -0.03) : ID3;
  const MHead = cyber ? makePivotModel(R9, PIVOT.x, PIVOT.y, PIVOT.z) : ID4;
  return {
    t,
    headId: norm,
    avatarConfig,
    compact: true,
    open,
    wide,
    round,
    smile: 0.7 - 0.3 * round,
    blink: 0,
    blinkSmooth: 0,
    brow: 0,
    browSmooth: 0,
    gazeX: 0,
    gazeY: 0,
    gazeSmoothX: 0,
    gazeSmoothY: 0,
    R9,
    MHead,
    amber: [0.7, 0.54, 0.13],
    yaw: norm === "goldeneye" ? 0.10 : norm === "crt" ? 0.24 : norm === "nixie" ? 0.2 : norm === "trace" ? 0.16 : 0,
    pitch: 0,
    roll: 0,
    bobZ: 0,
    ratchetTeethAdvanced: 0.14,
    dispatch: 1.5,
  };
}

function thumbCacheKeyForCanvas(cv) {
  const hid = normalizeAvatarHead(cv.dataset.headId);
  const cfg = avatarLookConfig(hid, cv.dataset.avatarConfig || "");
  return hid + "\u0000" + cfg;
}

function paintThumbnails() {
  if (typeof document === "undefined") return;
  const slot = document.getElementById("sidebar-pods-slot");
  if (!slot) return;
  const canvases = Array.from(slot.querySelectorAll("canvas.bot-row-avatar"));
  if (!canvases.length) return;
  ensureThumbSource();
  if (!thumbRenderer) return;

  const speakId = speakingBotId || "";
  const calmGroups = new Map(); // cacheKey -> { hid, cfg, list: [] }
  let speakingCanvas = null;
  for (const cv of canvases) {
    const bid = cv.dataset.botId || "";
    if (speakId && bid === speakId) {
      speakingCanvas = cv;
    } else {
      const hid = normalizeAvatarHead(cv.dataset.headId);
      const cfg = avatarLookConfig(hid, cv.dataset.avatarConfig || "");
      const key = hid + "\u0000" + cfg;
      let grp = calmGroups.get(key);
      if (!grp) {
        grp = { hid, cfg, list: [] };
        calmGroups.set(key, grp);
      }
      grp.list.push(cv);
    }
  }

  // Render each distinct (headId, avatarConfig) ONCE, then stamp every matching row.
  for (const grp of calmGroups.values()) {
    thumbRenderer.render(thumbState(grp.hid, 0, 0, 0, grp.cfg || null));
    for (const cv of grp.list) {
      stampThumb(cv);
    }
  }

  // The speaking bot gets a live mouth.
  if (speakingCanvas) {
    const hid = normalizeAvatarHead(speakingCanvas.dataset.headId);
    const cfg = avatarLookConfig(hid, speakingCanvas.dataset.avatarConfig || "") || null;
    const st = thumbState(hid, S.open, S.wide, S.round, cfg);
    st.keyDit = paddleKeyer.dit;
    st.keyDah = paddleKeyer.dah;
    st.talk = S.talk;
    thumbRenderer.render(st);
    stampThumb(speakingCanvas);
  }

  // Toggle the glowing "is-speaking" ring on each row's badge.
  for (const cv of canvases) {
    const badge = cv.closest(".bot-avatar-badge");
    if (!badge) continue;
    const bid = cv.dataset.botId || "";
    badge.classList.toggle("is-speaking", Boolean(speakId && bid === speakId));
  }
}

function stampThumb(dst) {
  const ctx = dst.getContext("2d");
  if (!ctx) return;
  ctx.imageSmoothingEnabled = normalizeAvatarHead(dst.dataset.headId) !== "cyber";
  ctx.clearRect(0, 0, dst.width, dst.height);
  ctx.drawImage(thumbSourceCanvas, 0, 0, dst.width, dst.height);
}

function makeAvatarCanvas() {
  const c = document.createElement("canvas");
  c.width = RES;
  c.height = RES;
  c.className = "avatar-tv-canvas";
  return c;
}

function createRenderer() {
  const canvas = makeAvatarCanvas();
  renderer = new CompositeAvatarRenderer(canvas);
  if (renderer.isWebGL()) {
    renderer.onBakeDone = () => {
      if (isVisible()) paintCurrentState();
    };
  }

  screenEl.innerHTML = "";
  screenEl.appendChild(canvas);

  // Clean context-loss handling so a GPU reset never breaks the UI.
  canvas.addEventListener("webglcontextlost", (e) => {
    e.preventDefault();
    stop();
  });
  canvas.addEventListener("webglcontextrestored", () => {
    try {
      renderer.initGL();
      paintCurrentState();
      start();
    } catch {
      /* no-op */
    }
  });
}

// --- Rolling caption buffer -------------------------------------------------

// utteranceKey is "<utteranceId>\0<text>"; the id prefix is stable across an
// in-place summary rewrite (Morse/chime normalization), so the same utterance
// is never counted twice.
function captionUtteranceId(key) {
  const k = String(key || "");
  const i = k.indexOf("\0");
  return i >= 0 ? k.slice(0, i) : k;
}

function getCaptionBuffer(botId) {
  if (!botId) return [];
  let buf = captionBuffers.get(botId);
  if (!buf) {
    buf = [];
    captionBuffers.set(botId, buf);
  }
  return buf;
}

function trimCaptionBuffer(buf) {
  while (buf.length > CAPTION_MAX_UTTERANCES) buf.shift();
  let chars = 0;
  for (const s of buf) chars += s.length + 1; // +1 for the joining newline
  while (buf.length > 1 && chars > CAPTION_MAX_CHARS) {
    chars -= buf[0].length + 1;
    buf.shift();
  }
}

function pushCaptionUtterance(botId, text) {
  const t = String(text || "").replace(/\s+/g, " ").trim();
  if (!t || !botId) return;
  const buf = getCaptionBuffer(botId);
  buf.push(t);
  trimCaptionBuffer(buf);
}

// Commit the in-progress utterance into its bot's rolling buffer. Only words
// that were actually revealed/spoken are committed, so a barge-in before the
// first word (or an interrupted summary) never commits unvoiced text.
function finalizeCaptionLive() {
  if (!captionLiveUtteranceId || captionLiveFinalized) return;
  if (captionLiveRevealed) pushCaptionUtterance(captionBufferBotId, captionLiveRevealed);
  captionLiveFinalized = true;
}

function readStoredCaptionHeight() {
  try {
    const raw = localStorage.getItem(TV_CAPTION_STORAGE_KEY);
    if (raw != null) {
      const n = Number(raw);
      if (Number.isFinite(n) && n >= TV_CAPTION_MIN_H) return Math.round(n);
    }
  } catch {
    /* ignore storage errors */
  }
  return TV_CAPTION_MIN_H;
}

function maxCaptionHeight() {
  const tvRect = tvEl ? tvEl.getBoundingClientRect() : null;
  const tvH = tvRect && tvRect.height > 60 ? tvRect.height : 283;
  const winH = typeof window !== "undefined" && window.innerHeight ? window.innerHeight : 800;
  return Math.max(TV_CAPTION_MIN_H, Math.min(TV_CAPTION_MAX_H, Math.floor(winH - tvH - 120)));
}

function applyCaptionHeight(h, { persist = false } = {}) {
  const maxH = maxCaptionHeight();
  const n = Number(h);
  const clamped = Number.isFinite(n)
    ? Math.max(TV_CAPTION_MIN_H, Math.min(maxH, Math.round(n)))
    : TV_CAPTION_MIN_H;
  if (typeof document !== "undefined" && document.documentElement) {
    document.documentElement.style.setProperty("--tv-caption-h", `${clamped}px`);
  }
  if (captionResizerEl) {
    captionResizerEl.setAttribute("aria-valuemin", String(TV_CAPTION_MIN_H));
    captionResizerEl.setAttribute("aria-valuemax", String(maxH));
    captionResizerEl.setAttribute("aria-valuenow", String(clamped));
  }
  if (persist) {
    preferredCaptionH = clamped;
    try {
      localStorage.setItem(TV_CAPTION_STORAGE_KEY, String(clamped));
    } catch {
      /* ignore storage errors */
    }
  }
  return clamped;
}

function bindCaptionResizer() {
  if (!captionResizerEl || !captionShellEl) return;

  let dragging = false;
  let activePointerId = null;
  let startY = 0;
  let startH = TV_CAPTION_MIN_H;

  const onMove = (e) => {
    if (!dragging || (activePointerId != null && e.pointerId !== activePointerId)) return;
    e.preventDefault();
    e.stopPropagation();
    applyCaptionHeight(startH + (e.clientY - startY), { persist: false });
  };

  const onUp = (e) => {
    if (!dragging || (activePointerId != null && e.pointerId !== activePointerId)) return;
    e.preventDefault();
    e.stopPropagation();
    endDrag(e.clientY, true);
  };

  const onCancel = (e) => {
    if (!dragging || (activePointerId != null && e.pointerId !== activePointerId)) return;
    endDrag(e.clientY, true);
  };

  const endDrag = (clientY, commit) => {
    if (!dragging) return;
    dragging = false;
    const pid = activePointerId;
    activePointerId = null;
    if (typeof window !== "undefined") {
      window.removeEventListener("pointermove", onMove);
      window.removeEventListener("pointerup", onUp);
      window.removeEventListener("pointercancel", onCancel);
    }
    if (pid != null && captionResizerEl && captionResizerEl.hasPointerCapture && captionResizerEl.hasPointerCapture(pid)) {
      try {
        captionResizerEl.releasePointerCapture(pid);
      } catch {
        /* ignore */
      }
    }
    if (typeof document !== "undefined" && document.body) {
      document.body.classList.remove("is-resizing-caption");
    }
    if (captionResizerEl) captionResizerEl.classList.remove("is-dragging");
    if (commit && Number.isFinite(clientY)) {
      applyCaptionHeight(startH + (clientY - startY), { persist: true });
    }
  };

  // Prevent touch-dragging the resize grip from triggering the mobile sidebar
  // swipe listener attached to #avatar-tv-dock.
  captionResizerEl.addEventListener("touchstart", (e) => {
    e.stopPropagation();
  }, { passive: true });

  captionResizerEl.addEventListener("pointerdown", (e) => {
    if (e.pointerType === "mouse" && e.button !== 0) return;
    e.preventDefault();
    e.stopPropagation();
    dragging = true;
    activePointerId = e.pointerId;
    startY = e.clientY;
    startH = captionShellEl.getBoundingClientRect().height || preferredCaptionH || TV_CAPTION_MIN_H;
    if (captionResizerEl.setPointerCapture) {
      try {
        captionResizerEl.setPointerCapture(e.pointerId);
      } catch {
        /* ignore */
      }
    }
    if (typeof window !== "undefined") {
      window.addEventListener("pointermove", onMove);
      window.addEventListener("pointerup", onUp);
      window.addEventListener("pointercancel", onCancel);
    }
    if (typeof document !== "undefined" && document.body) {
      document.body.classList.add("is-resizing-caption");
    }
    captionResizerEl.classList.add("is-dragging");
  });

  captionResizerEl.addEventListener("click", (e) => {
    e.preventDefault();
    e.stopPropagation();
  });

  captionResizerEl.addEventListener("dblclick", (e) => {
    e.preventDefault();
    e.stopPropagation();
    applyCaptionHeight(TV_CAPTION_MIN_H, { persist: true });
  });

  captionResizerEl.addEventListener("keydown", (e) => {
    const curH = captionShellEl.getBoundingClientRect().height || preferredCaptionH || TV_CAPTION_MIN_H;
    if (e.key === "ArrowDown") {
      e.preventDefault();
      applyCaptionHeight(curH + TV_CAPTION_LINE_H, { persist: true });
    } else if (e.key === "ArrowUp") {
      e.preventDefault();
      applyCaptionHeight(curH - TV_CAPTION_LINE_H, { persist: true });
    } else if (e.key === "Home") {
      e.preventDefault();
      applyCaptionHeight(TV_CAPTION_MIN_H, { persist: true });
    }
  });
}

// Render the caption safely (text nodes only, never innerHTML). The rolling
// buffer is a bounded array of completed utterances joined by newlines; the
// live utterance's already-revealed words follow it, with the latest word
// wrapped for highlight. DOM nodes stay bounded (one text node + one active
// word span).
function renderCaptionIdle(history, fallbackText, placeholder) {
  const text = history && history.length ? history.join("\n") : String(fallbackText || "").trim();
  const key = "I:" + placeholder + ":" + text;
  if (key === lastCaptionRenderKey) return;
  lastCaptionRenderKey = key;
  if (!captionEl || !captionTextEl) return;
  captionTextEl.textContent = "";
  captionTextEl.textContent = text || placeholder || "";
  captionEl.classList.toggle("is-waiting", false);
  captionEl.classList.toggle("is-empty", !text);
}

function renderCaptionLive(history, words, count, opts = {}) {
  const placeholder = opts.placeholder || "…";
  const key = "L:" + (opts.utteranceKey || "") + ":" + count + ":" + (history && history.length ? history.join("\u0001") : "");
  if (key === lastCaptionRenderKey) return;
  lastCaptionRenderKey = key;
  if (!captionEl || !captionTextEl) return;
  captionTextEl.textContent = "";
  const historyStr = history && history.length ? history.join("\n") : "";
  if (count === 0 || !Array.isArray(words) || !words.length) {
    captionTextEl.textContent = historyStr ? historyStr + "\n" + placeholder : placeholder;
    captionEl.classList.toggle("is-waiting", true);
    captionEl.classList.toggle("is-empty", false);
    return;
  }
  const shown = words.slice(0, Math.min(count, words.length));
  const prefix = shown.slice(0, -1);
  const activeWord = shown[shown.length - 1];
  const prefixStr = prefix.join(" ");
  const lead = historyStr ? (prefixStr ? historyStr + "\n" + prefixStr : historyStr + "\n") : prefixStr;
  if (lead) captionTextEl.appendChild(document.createTextNode(lead + (prefixStr ? " " : "")));
  const span = document.createElement("span");
  span.className = "avatar-tv-caption-word-active";
  span.textContent = activeWord;
  captionTextEl.appendChild(span);
  captionEl.classList.toggle("is-waiting", false);
  captionEl.classList.toggle("is-empty", false);
}

function mount(container) {
  if (!container || mounted) return;
  mounted = true;
  dockEl = container;
  container.innerHTML = `
    <div class="avatar-tv" id="avatar-tv" data-action="toggle-sidebar" role="button" tabindex="0" title="Toggle sidebar (Ctrl+B)" aria-label="Toggle sidebar">
      <div class="avatar-tv-screen"></div>
      <div class="avatar-tv-live" hidden><span class="avatar-tv-live-label">LIVE</span><span class="avatar-tv-queue"></span></div>
      <div class="avatar-tv-bar">
        <span class="avatar-tv-name">STANDBY</span>
        <button type="button" class="avatar-tv-stop" data-action="tts-stop" title="Stop speech" aria-label="Stop speech" hidden>■</button>
      </div>
    </div>
    <div class="avatar-tv-caption-shell" hidden>
      <button type="button" class="avatar-tv-caption" id="avatar-tv-caption" data-action="open-speech-history" hidden>
        <span class="avatar-tv-caption-live-dot" aria-hidden="true"></span>
        <span class="avatar-tv-caption-viewport">
          <span class="avatar-tv-caption-text"></span>
        </span>
      </button>
      <div class="avatar-tv-caption-resizer" id="avatar-tv-caption-resizer" role="separator" aria-orientation="horizontal" aria-label="Resize transcription area" title="Drag down to expand transcription (double-click to reset)" tabindex="0">
        <span class="avatar-tv-caption-grip" aria-hidden="true"></span>
      </div>
    </div>`;
  tvEl = container.querySelector(".avatar-tv");
  screenEl = container.querySelector(".avatar-tv-screen");
  nameEl = container.querySelector(".avatar-tv-name");
  barEl = container.querySelector(".avatar-tv-bar");
  stopEl = container.querySelector(".avatar-tv-stop");
  liveEl = container.querySelector(".avatar-tv-live");
  queueEl = container.querySelector(".avatar-tv-queue");
  captionShellEl = container.querySelector(".avatar-tv-caption-shell");
  captionEl = container.querySelector(".avatar-tv-caption");
  captionTextEl = container.querySelector(".avatar-tv-caption-text");
  captionResizerEl = container.querySelector(".avatar-tv-caption-resizer");
  lastCaptionRenderKey = null;

  preferredCaptionH = readStoredCaptionHeight();
  applyCaptionHeight(preferredCaptionH, { persist: false });
  bindCaptionResizer();
  if (typeof window !== "undefined") {
    onWindowResizeCaption = () => applyCaptionHeight(preferredCaptionH, { persist: false });
    window.addEventListener("resize", onWindowResizeCaption);
  }

  const initOwnPlate = avatarHeadHasOwnNameplate(currentHeadId);
  tvEl.classList.toggle("has-own-nameplate", initOwnPlate);
  nameEl.hidden = initOwnPlate;
  barEl.hidden = initOwnPlate;

  tvEl.addEventListener("keydown", (e) => {
    if (e.target !== tvEl) return;
    if (e.key === "Enter" || e.key === " ") {
      e.preventDefault();
      tvEl.click();
    }
  });

  const onTVPointer = (e) => {
    if (e.pointerType === "touch") return;
    tvPointerClientX = e.clientX;
    tvPointerClientY = e.clientY;
    if (updateTVPointerFromClient(e.clientX, e.clientY)) {
      start();
    }
  };
  tvEl.addEventListener("pointerenter", onTVPointer);
  tvEl.addEventListener("pointermove", onTVPointer);
  tvEl.addEventListener("pointerleave", () => {
    tvPointerInside = false;
  });
  tvEl.addEventListener("pointercancel", () => {
    tvPointerInside = false;
  });
  if (typeof window !== "undefined") {
    window.addEventListener("blur", () => {
      tvPointerInside = false;
    });
  }

  rot.x = 0;
  rot.y = 0.12;
  rot.z = -0.03;
  createRenderer();
  paintCurrentState();
  start();
}

let lastMetaChannelKey = null;
let lastIsMini = null;

function syncMeta(meta) {
  if (!mounted) return;
  meta = meta || {};
  const speaking = !!meta.speaking;
  const collapsed = !!meta.collapsed;
  const popped = !!meta.popped;
  const isMini = collapsed && !popped;
  const label = meta.label || "STANDBY";
  const channelNum = meta.channelNum || 1;
  const queueDepth = meta.queueDepth || 0;
  const jumpable = !isMini && !!meta.jumpable && !!meta.botId;
  const nextHead = normalizeAvatarHead(meta.headId || "ratchet");
  const nextCfg =
    meta.avatarConfig !== undefined
      ? meta.avatarConfig
      : meta.avatar_config !== undefined
        ? meta.avatar_config
        : null;
  const nextCfgKey =
    typeof nextCfg === "string"
      ? nextCfg
      : nextCfg && typeof nextCfg === "object"
        ? JSON.stringify(nextCfg)
        : "";
  const rawTitleText =
    meta.titleText !== undefined
      ? meta.titleText
      : meta.botId || meta.isPreview
        ? label
        : "";
  const nextTitleText = resolveRatchetTitle(nextCfg, rawTitleText, "RATCHET");
  const headOrCfgChanged =
    nextHead !== currentHeadId ||
    nextCfgKey !== lastAvatarConfigKey ||
    nextTitleText !== currentTitleText;
  if (nextHead === "ratchet" && currentHeadId !== "ratchet") ratchetDispatch = 0;
  currentHeadId = nextHead;
  currentAvatarConfig = nextCfg;
  currentTitleText = nextTitleText;
  lastAvatarConfigKey = nextCfgKey;
  botBusyFlag = !!meta.botBusy;
  const miniChanged = lastIsMini !== null && lastIsMini !== isMini;
  lastIsMini = isMini;
  if ((headOrCfgChanged || miniChanged) && isVisible()) {
    paintCurrentState();
  }

  const nextChannelKey = meta.isPreview ? "preview" : meta.botId || label;
  if (lastMetaChannelKey !== null && nextChannelKey && nextChannelKey !== lastMetaChannelKey) {
    triggerChannelSwitch();
  }
  lastMetaChannelKey = nextChannelKey;

  const hasOwnNameplate = avatarHeadHasOwnNameplate(currentHeadId);
  if (tvEl) {
    tvEl.classList.toggle("is-mini", isMini);
    tvEl.classList.toggle("has-own-nameplate", hasOwnNameplate);
    const tip = collapsed
      ? `${speaking ? `Speaking: ${label} — ` : ""}Click to expand sidebar (Ctrl+B)`
      : `Click to hide sidebar (Ctrl+B)`;
    tvEl.title = tip;
    tvEl.setAttribute("aria-label", tip);
    if (tvPointerInside) {
      requestAnimationFrame(() => {
        if (tvPointerInside) updateTVPointerFromClient(tvPointerClientX, tvPointerClientY);
      });
    }
  }

  nameEl.hidden = hasOwnNameplate;
  nameEl.classList.toggle("speaking", speaking);
  nameEl.textContent = label;

  if (jumpable && !hasOwnNameplate) {
    nameEl.dataset.action = "select-bot";
    nameEl.dataset.botId = meta.botId;
    nameEl.title = "Jump to " + label;
    nameEl.setAttribute("role", "button");
    nameEl.setAttribute("tabindex", "0");
  } else {
    delete nameEl.dataset.action;
    delete nameEl.dataset.botId;
    nameEl.title = "";
    nameEl.removeAttribute("role");
    nameEl.removeAttribute("tabindex");
  }

  stopEl.hidden = !speaking || isMini;
  if (barEl) {
    barEl.hidden = hasOwnNameplate && (!speaking || isMini);
  }
  liveEl.hidden = !speaking || isMini;
  queueEl.hidden = queueDepth <= 0;
  queueEl.textContent = queueDepth > 0 ? "+" + queueDepth : "";

  // Integrated live transcription strip inside the lower bezel of the TV set.
  // Shown only when the sidebar is maximized; the live dot pulses only while
  // speech is actively playing. Completed utterances accumulate into a bounded
  // per-bot buffer so a bot's recent spoken text is never cleared between
  // utterances, and switching bots shows that bot's own rolling transcription.
  const showCaption = !collapsed;
  const captionText = String(meta.captionText || "").trim();
  const captionLive = Boolean(meta.captionLive && captionText);
  const captionBotId = meta.captionBotId || "";
  lastMetaIsPreview = !!meta.isPreview;
  if (captionShellEl) captionShellEl.hidden = !showCaption;
  if (captionEl && captionTextEl) {
    captionEl.hidden = !showCaption;
    captionEl.classList.toggle("is-speaking", captionLive);
    captionEl.dataset.botId = captionBotId;
    captionEl.disabled = !captionBotId;
    if (!captionLive) {
      // Idle: commit the utterance that just finished, switch to the shown
      // bot's own buffer, then render its rolling spoken text (or a subtle
      // placeholder). The buffer is the source of truth; captionText is only a
      // fallback for a bot with no live speech this session (e.g. after a
      // reload, where history is loaded from the backend).
      finalizeCaptionLive();
      if (captionBotId !== captionBufferBotId) {
        captionBufferBotId = captionBotId;
        captionLiveUtteranceId = "";
        captionLiveRevealed = "";
        captionLiveFinalized = false;
      }
      const idlePlaceholder = captionBotId ? "No spoken statements yet" : "Standby";
      renderCaptionIdle(getCaptionBuffer(captionBotId), captionText, idlePlaceholder);
    } else if (captionBotId !== captionBufferBotId) {
      // Speech is live but the frame loop hasn't adopted this bot yet (e.g.
      // the caption was hidden when it began); adopt it without mixing buffers.
      captionBufferBotId = captionBotId;
      captionLiveUtteranceId = "";
      captionLiveRevealed = "";
      captionLiveFinalized = false;
    }
    if (captionText && captionBotId) {
      const tip = `${captionText} — Click to view spoken history`;
      captionEl.title = tip;
      captionEl.setAttribute("aria-label", tip);
    } else if (captionBotId) {
      const tip = "No spoken statements yet — Click to view spoken history";
      captionEl.title = tip;
      captionEl.setAttribute("aria-label", tip);
    } else {
      captionEl.title = "";
      captionEl.removeAttribute("aria-label");
    }
  }
}

function setVisible(v) {
  visibleFlag = !!v;
  if (visibleFlag) start();
  else stop();
}

function setSampleSpeech(fn) {
  sampleSpeechFn = typeof fn === "function" ? fn : null;
}

function setSidebarCollapsedCb(fn) {
  sidebarCb = typeof fn === "function" ? fn : null;
  if (isVisible()) start();
  else stop();
}

function destroy() {
  stop();
  tvPointerInside = false;
  tvHoverMix = 0;
  if (renderer && typeof renderer.dispose === "function") renderer.dispose();
  renderer = null;
  if (onWindowResizeCaption && typeof window !== "undefined") {
    window.removeEventListener("resize", onWindowResizeCaption);
    onWindowResizeCaption = null;
  }
  if (dockEl) dockEl.classList.remove("talk");
  if (tvEl && tvEl.parentNode) tvEl.parentNode.innerHTML = "";
  dockEl = null;
  captionShellEl = null;
  captionEl = null;
  captionTextEl = null;
  captionResizerEl = null;
  lastCaptionRenderKey = null;
  mounted = false;
}

const avatarTV = {
  mount,
  setVisible,
  setSampleSpeech,
  setSidebarCollapsedCb,
  syncMeta,
  paintThumbnails,
  getStaticAvatarDataURL,
  getTrackingState,
  destroy,
  isVisible,
  // Bots' own shaders: whether this server lets them run, who hears how each
  // one fared, and where the shader in an avatar_config stands.
  setShadersAllowed,
  setFrameThrottle(on) {
    frameThrottle = !!on;
  },
  setForm(form) {
    figureForm = form === "seated" ? form : "";
  },
  setShaderReportFn(fn) {
    shaderReportFn = typeof fn === "function" ? fn : null;
  },
  shaderInfo,
};

if (typeof window !== "undefined") {
  window.avatarTV = avatarTV;
  if (typeof document !== "undefined") {
    document.addEventListener("visibilitychange", () => {
      if (document.hidden) {
        tvPointerInside = false;
        stop();
      } else {
        start();
      }
    });
  }
}

export {
  avatarTV,
  getStaticAvatarDataURL,
  registerAvatarHead,
  avatarHeadHasOwnNameplate,
  resolveBotChannel,
  normalizeAvatarHead,
  resolveRatchetTitle,
  RATCHET_GLYPHS,
  normalizeRatchetTitleText,
  measureRatchetTitle,
  emitRatchetTitle,
  AVATAR_HEADS,
  GOLDENEYE_PRESETS,
  GOLDENEYE_SHAPES,
  RATCHET_THEMES,
  PHOSPHOR_THEME_KEYS,
  phosphorThemesFor,
  phosphorThemeId,
  RATCHET_HEAD_SHAPES,
  RATCHET_TORSO_SHAPES,
  RATCHET_CHEST_STYLES,
  RATCHET_CHEST_ICONS,
  pickRandomRatchetTheme,
  normalizeRatchetConfig,
  resolveRatchetPalette,
  resolveRatchetMorph,
  morphHead3D,
  morphTorso2D,
  emitRatchetChestPlate,
  compileSvgToBeams,
};
