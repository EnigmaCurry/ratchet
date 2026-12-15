// "crease" avatar head: a kinetic origami sculpture with no face. Four folding
// wings stand round a square aperture with a warm light in the cavity behind
// it. crease-rig.js decides the angle of every hinge each frame; this file
// folds the sheet and draws it.
//
// The sheet is thin rigid panels, ivory on the side that faces the viewer when
// it lies flat and copper on the other. Each wing is a chain of them:
//
//   flap    a triangle hinged on one side of the aperture, which covers a
//           quarter of it (the four together are the iris)
//   root    a quadrilateral hinged on the same side, reaching outward
//   pleats  six triangles of a fan, hinged to the root and then to one another
//           along rays from the fan's apex
//   blade   a long triangle on the last ray
//
// A panel moves only by turning about the crease it shares with its parent:
// M_child = M_parent * T(a) R_u(theta) T(-a), where the crease runs from a
// along the unit vector u (hinge() below is Rodrigues' formula as a matrix).
// So every fold starts at a real crease and the sheet never tears.
//
// Behind the aperture is the cavity: a short triangulated collar (after the
// Kresling pattern) which shortens as the wings are twisted on it, a floor with
// the glowing core on it, and four sepals that show between the wings and
// close up round them when the sculpture folds right up.
//
// The folded sheet is worked out here on the CPU each frame (it is under 200
// vertices), so the WebGL renderer, the Canvas2D fallback and the collision
// test all use the same foldCrease().
//
//   CreaseHeadRenderer  draws into the shared avatar WebGL context
//   drawCreaseHead2D    flat-shaded Canvas2D stand-in for when WebGL is unavailable
//   foldCrease          the folded sheet as triangles, for both and for tests

import { WINGS, HINGES, createCreaseSim, creaseChannels } from "./crease-rig.js";

export const CREASE_COMPACT_RES = 160; // thumbnails and the collapsed TV

const DEG = Math.PI / 180;

// ---------------------------------------------------------------------------
// The crease pattern. Units: the open sculpture is about 3.6 across. A wing is
// laid out flat in its own frame: the origin is the middle of its side of the
// aperture, +x runs along that side, +y points outward and +z at the viewer.
// ---------------------------------------------------------------------------

const A = 0.3; // half a side of the aperture
const APEX = [-0.18, 0.14]; // where the fan's rays meet
const RAY0 = 19 * DEG, PLEAT = 17 * DEG; // the first ray's direction and the angle of each pleat
const RAY_LEN = [0.86, 1.06, 0.92, 1.16, 0.98, 1.2, 1.0];
const BLADE = { angle: 14 * DEG, len: 1.42 };
const RING = A * Math.SQRT2; // the aperture's corners, from the centre
// The collar: its lower ring is turned COLLAR.offset from the upper one, and the
// creases between them keep their length, so twisting the wings shortens it.
const COLLAR = { offset: 25 * DEG, depth: 0.42, ring: 0.4 };
const COLLAR_CREASE2 = COLLAR.depth * COLLAR.depth + RING * RING + COLLAR.ring * COLLAR.ring - 2 * RING * COLLAR.ring * Math.cos(COLLAR.offset);
const CORE = { half: 0.17, height: 0.55 }; // the pyramid's base, and its height as a share of the collar's
const SEPAL = { first: 128 * DEG, half: 36 * DEG, inner: 0.5, ridge: 0.4, tip: 1.26, drop: 0.16, fold: 74 * DEG };

export const PANELS = 9; // per wing: flap, root, six pleats, blade
const PANEL_FLAP = 0, PANEL_ROOT = 1, PANEL_PLEAT = 2, PANEL_BLADE = 8;
// Part ids, one per rigid body: wing j's panel p is j * PANELS + p.
export const PART_COLLAR = WINGS * PANELS, PART_FLOOR = PART_COLLAR + 1, PART_CORE = PART_COLLAR + 2, PART_SEPAL = PART_COLLAR + 3;

const rayDir = (k) => [Math.cos(RAY0 + k * PLEAT), Math.sin(RAY0 + k * PLEAT)];
const rayEnd = (k) => [APEX[0] + RAY_LEN[k] * rayDir(k)[0], APEX[1] + RAY_LEN[k] * rayDir(k)[1]];
const BLADE_TIP = [APEX[0] + BLADE.len * Math.cos(RAY0 + 6 * PLEAT + BLADE.angle), APEX[1] + BLADE.len * Math.sin(RAY0 + 6 * PLEAT + BLADE.angle)];

// What a corner is, for the shading: SHADE_RAY + k is the outer end of ray k.
const SHADE_HINGE = -1, SHADE_APEX = -2, SHADE_TIP = -3, SHADE_RAY = 0;
const BIG = 10; // added to an edge distance to say "this side is not an edge of the panel"

// One wing's panels as flat triangles: { panel, pts[3], edge[3][3], shade[3] }.
// `edge` is each corner's distance to each side of its triangle, for drawing
// the crease lines; a convex panel is cut into a fan of triangles from its
// first corner, and the cuts are not creases.
function wingPattern() {
  const tris = [];
  const panel = (id, pts, shade) => {
    const n = pts.length;
    for (let i = 1; i < n - 1; i++) {
      const p = [pts[0], pts[i], pts[i + 1]];
      const area2 = Math.abs((p[1][0] - p[0][0]) * (p[2][1] - p[0][1]) - (p[1][1] - p[0][1]) * (p[2][0] - p[0][0]));
      const side = (a, b) => Math.hypot(b[0] - a[0], b[1] - a[1]) || 1e-6;
      // Sides opposite corners 0, 1, 2, and whether each is an edge of the panel.
      const height = [area2 / side(p[1], p[2]), area2 / side(p[2], p[0]), area2 / side(p[0], p[1])];
      const real = [true, i + 1 === n - 1, i === 1];
      const edge = [0, 1, 2].map((c) => [0, 1, 2].map((s) => (s === c ? height[s] : 0) + (real[s] ? 0 : BIG)));
      tris.push({ panel: id, pts: p, edge, shade: [shade[0], shade[i], shade[i + 1]] });
    }
  };
  panel(PANEL_FLAP, [[-A, 0], [0, -A], [A, 0]], [SHADE_HINGE, SHADE_TIP, SHADE_HINGE]);
  panel(PANEL_ROOT, [[-A, 0], [A, 0], rayEnd(0), APEX], [SHADE_HINGE, SHADE_HINGE, SHADE_RAY, SHADE_APEX]);
  for (let k = 0; k < 6; k++) panel(PANEL_PLEAT + k, [APEX, rayEnd(k), rayEnd(k + 1)], [SHADE_APEX, SHADE_RAY + k, SHADE_RAY + k + 1]);
  panel(PANEL_BLADE, [APEX, rayEnd(6), BLADE_TIP], [SHADE_APEX, SHADE_RAY + 6, SHADE_TIP]);
  return tris;
}
const WING_TRIS = wingPattern();

// ---------------------------------------------------------------------------
// Folding. A transform is twelve numbers, the top three rows of a 4x4 matrix.
// ---------------------------------------------------------------------------

// o = a * b (o must be neither of them).
function compose(a, b, o) {
  for (let r = 0; r < 12; r += 4) {
    const x = a[r], y = a[r + 1], z = a[r + 2];
    o[r] = x * b[0] + y * b[4] + z * b[8];
    o[r + 1] = x * b[1] + y * b[5] + z * b[9];
    o[r + 2] = x * b[2] + y * b[6] + z * b[10];
    o[r + 3] = x * b[3] + y * b[7] + z * b[11] + a[r + 3];
  }
  return o;
}
// T(a) R_u(theta) T(-a): a turn of theta about the crease through (ax, ay, 0)
// along the unit vector (ux, uy, 0). A positive turn lifts whatever lies
// counter-clockwise of the crease toward the viewer.
function hinge(ax, ay, ux, uy, theta, o) {
  const c = Math.cos(theta), s = Math.sin(theta), t = 1 - c;
  o[0] = c + ux * ux * t; o[1] = ux * uy * t; o[2] = uy * s;
  o[4] = ux * uy * t; o[5] = c + uy * uy * t; o[6] = -ux * s;
  o[8] = -uy * s; o[9] = ux * s; o[10] = c;
  o[3] = ax - o[0] * ax - o[1] * ay;
  o[7] = ay - o[4] * ax - o[5] * ay;
  o[11] = -o[8] * ax - o[9] * ay;
  return o;
}

// Whether the full-size sculpture is part way through a full turn, which wants
// the full frame rate.
let turning = false;
export const creaseTurning = () => turning;

// Vertex layout: position 3, normal 3, distance to each side of the triangle 3,
// place on the flat sheet 2 (for the grain), shade seen from the front and from
// the back 2, kind 1 (0 sheet, 1 collar and sepals, 2 core).
export const STRIDE = 14;
const MAX_TRIS = WINGS * WING_TRIS.length + 8 + 2 + 4 + 8;

// Memory for foldCrease(): the triangles, which part each belongs to, and where
// the core is.
export function createFold() {
  return {
    verts: new Float32Array(MAX_TRIS * 3 * STRIDE),
    parts: new Int16Array(MAX_TRIS),
    tris: 0,
    depth: COLLAR.depth,
    core: [0, 0, 0],
    m: Array.from({ length: PANELS }, () => new Float64Array(12)),
    base: new Float64Array(12),
    joint: new Float64Array(12),
  };
}

const P3 = [[0, 0, 0], [0, 0, 0], [0, 0, 0]];
const ALL_EDGES = [[0, 0, 0], [0, 0, 0], [0, 0, 0]];
const SHADE = [[1, 1], [1, 1], [1, 1]];
const FLAT = [[0, 0], [0, 0], [0, 0]];

// Fold the sheet to the rig's channels. Fills f.verts and f.parts and returns
// the number of triangles. Everything is in the sculpture's own frame, before
// its attitude (ch.orient) is applied.
export function foldCrease(ch, f) {
  const v = f.verts;
  let n = 0;
  // One triangle. Its normal is taken from its corners, counter-clockwise seen
  // from the front; `flip` turns it over.
  const tri = (part, p, edge, flat, shade, kind, flip) => {
    const ax = p[1][0] - p[0][0], ay = p[1][1] - p[0][1], az = p[1][2] - p[0][2];
    const bx = p[2][0] - p[0][0], by = p[2][1] - p[0][1], bz = p[2][2] - p[0][2];
    let nx = ay * bz - az * by, ny = az * bx - ax * bz, nz = ax * by - ay * bx;
    const len = (flip ? -1 : 1) / (Math.hypot(nx, ny, nz) || 1);
    nx *= len; ny *= len; nz *= len;
    // Its true heights, when the caller has not worked out the edges.
    let h = null;
    if (edge === ALL_EDGES) {
      const area2 = Math.hypot(ay * bz - az * by, az * bx - ax * bz, ax * by - ay * bx);
      const cx = p[2][0] - p[1][0], cy = p[2][1] - p[1][1], cz = p[2][2] - p[1][2];
      h = [area2 / (Math.hypot(cx, cy, cz) || 1e-6), area2 / (Math.hypot(bx, by, bz) || 1e-6), area2 / (Math.hypot(ax, ay, az) || 1e-6)];
    }
    for (let c = 0; c < 3; c++) {
      const o = (n * 3 + c) * STRIDE;
      v[o] = p[c][0]; v[o + 1] = p[c][1]; v[o + 2] = p[c][2];
      v[o + 3] = nx; v[o + 4] = ny; v[o + 5] = nz;
      for (let s = 0; s < 3; s++) v[o + 6 + s] = h ? (s === c ? h[s] : 0) : edge[c][s];
      v[o + 9] = flat[c][0]; v[o + 10] = flat[c][1];
      v[o + 11] = shade[c][0]; v[o + 12] = shade[c][1];
      v[o + 13] = kind;
    }
    f.parts[n++] = part;
  };

  // --- The wings ----------------------------------------------------------------------------
  const m = f.m, base = f.base, joint = f.joint;
  for (let j = 0; j < WINGS; j++) {
    const wing = ch.wings[j], turn = ch.twist + (j * Math.PI) / 2, c = Math.cos(turn), s = Math.sin(turn);
    // Out to this wing's side of the aperture, turned to face its way.
    base[0] = c; base[1] = -s; base[2] = 0; base[3] = -s * A;
    base[4] = s; base[5] = c; base[6] = 0; base[7] = c * A;
    base[8] = 0; base[9] = 0; base[10] = 1; base[11] = 0;
    // The flap and the root both turn on the side of the aperture.
    compose(base, hinge(0, 0, 1, 0, -wing.iris, joint), m[PANEL_FLAP]);
    compose(base, hinge(0, 0, 1, 0, wing.lift, joint), m[PANEL_ROOT]);
    // Each pleat turns on its ray, carried by the one before it.
    for (let k = 0; k < HINGES; k++) {
      const u = rayDir(k);
      compose(m[PANEL_ROOT + k], hinge(APEX[0], APEX[1], u[0], u[1], -wing.hinge[k], joint), m[PANEL_PLEAT + k]);
    }
    // Shade: a fold is darker in its valley, which the odd rays are from the
    // front and the even ones from behind, and darker the tighter it is.
    const tight = (k) => Math.min(1, Math.abs(wing.hinge[k]) / (120 * DEG));
    let mean = 0;
    for (let k = 0; k < HINGES; k++) mean += tight(k) / HINGES;
    for (const t of WING_TRIS) {
      const mat = m[t.panel];
      for (let i = 0; i < 3; i++) {
        const x = t.pts[i][0], y = t.pts[i][1], role = t.shade[i], sh = SHADE[i];
        P3[i][0] = mat[0] * x + mat[1] * y + mat[3];
        P3[i][1] = mat[4] * x + mat[5] * y + mat[7];
        P3[i][2] = mat[8] * x + mat[9] * y + mat[11];
        FLAT[i][0] = x + 7 * j;
        FLAT[i][1] = y;
        if (role === SHADE_HINGE) {
          sh[0] = t.panel === PANEL_FLAP ? 0.86 : 0.7;
          sh[1] = 0.82;
        } else if (role === SHADE_APEX) {
          sh[0] = 0.86 - 0.3 * mean;
          sh[1] = 0.86 - 0.3 * mean;
        } else if (role === SHADE_TIP) {
          sh[0] = 1;
          sh[1] = t.panel === PANEL_FLAP ? 1 : 0.95;
        } else {
          const k = role - SHADE_RAY, valley = 0.5 * tight(k);
          sh[0] = k % 2 ? 1 - valley : 1;
          sh[1] = k % 2 ? 1 : 1 - valley;
        }
      }
      tri(j * PANELS + t.panel, P3, t.edge, FLAT, SHADE, 0, false);
    }
  }

  // --- The collar, floor, core and sepals -------------------------------------------------------
  const chord2 = RING * RING + COLLAR.ring * COLLAR.ring - 2 * RING * COLLAR.ring * Math.cos(COLLAR.offset + ch.twist);
  const depth = Math.sqrt(Math.max(0.04, COLLAR_CREASE2 - chord2));
  f.depth = depth;
  const top = (i) => [RING * Math.cos(ch.twist + (45 + 90 * i) * DEG), RING * Math.sin(ch.twist + (45 + 90 * i) * DEG), 0];
  const low = (i) => [COLLAR.ring * Math.cos((45 + 90 * i) * DEG - COLLAR.offset), COLLAR.ring * Math.sin((45 + 90 * i) * DEG - COLLAR.offset), -depth];
  const plain = (part, a, b, c2, kind, flip, shA, shB, shC) => {
    const pts = [a, b, c2];
    for (let i = 0; i < 3; i++) {
      FLAT[i][0] = pts[i][0] + 40;
      FLAT[i][1] = pts[i][1] + pts[i][2];
    }
    tri(part, pts, ALL_EDGES, FLAT, [shA, shB, shC], kind, flip);
  };
  const WALL_TOP = [0.8, 0.55], WALL_LOW = [0.6, 1];
  for (let i = 0; i < 4; i++) {
    // Seen from outside these run counter-clockwise, so the dark side faces out
    // and the copper side faces the core.
    plain(PART_COLLAR, top(i), low(i), top(i + 1), 1, false, WALL_TOP, WALL_LOW, WALL_TOP);
    plain(PART_COLLAR, top(i + 1), low(i), low(i + 1), 1, false, WALL_TOP, WALL_LOW, WALL_LOW);
  }
  const FLOOR = [0.5, 0.9];
  plain(PART_FLOOR, low(0), low(1), low(2), 1, true, FLOOR, FLOOR, FLOOR);
  plain(PART_FLOOR, low(0), low(2), low(3), 1, true, FLOOR, FLOOR, FLOOR);
  // The core: a pyramid on the floor, its point toward the aperture.
  const peak = [0, 0, -depth + CORE.height * depth];
  const corner = (i) => [CORE.half * Math.cos(90 * i * DEG - COLLAR.offset), CORE.half * Math.sin(90 * i * DEG - COLLAR.offset), -depth + 0.005];
  for (let i = 0; i < 4; i++) plain(PART_CORE, corner(i), corner(i + 1), peak, 2, false, [0, 0], [0, 0], [1, 1]);
  f.core[0] = 0;
  f.core[1] = 0;
  f.core[2] = -depth + 0.5 * CORE.height * depth;
  // Sepals: a creased kite between each pair of wings, hinged to the foot of
  // the collar along the line between its two inner corners. One half shows
  // its dark side and the other its copper. Closing, a sepal turns up about
  // that line toward the viewer.
  const SEPAL_IN = [0.55, 0.6], SEPAL_OUT = [1, 1];
  const turn = SEPAL.fold * (ch.sepal || 0), turnC = Math.cos(turn), turnS = Math.sin(turn);
  const hingeR = SEPAL.inner * Math.cos(SEPAL.half), hingeZ = -0.02;
  for (let i = 0; i < 4; i++) {
    const at = SEPAL.first + (i * Math.PI) / 2;
    const pt = (r, da, dz) => [r * Math.cos(at + da), r * Math.sin(at + da), -depth + dz];
    // A point on the sepal's centre line, turned about the hinge.
    const mid = (r, dz) => pt(hingeR + (r - hingeR) * turnC - (dz - hingeZ) * turnS, 0, hingeZ + (r - hingeR) * turnS + (dz - hingeZ) * turnC);
    const ridge = mid(SEPAL.ridge, 0.03), tip = mid(SEPAL.tip, -SEPAL.drop);
    plain(PART_SEPAL + i, ridge, pt(SEPAL.inner, -SEPAL.half, -0.02), tip, 1, false, SEPAL_IN, SEPAL_IN, SEPAL_OUT);
    plain(PART_SEPAL + i, ridge, pt(SEPAL.inner, SEPAL.half, -0.02), tip, 1, false, SEPAL_IN, SEPAL_IN, SEPAL_OUT);
  }
  f.tris = n;
  return n;
}

// ---------------------------------------------------------------------------
// Camera and attitude (matrices column-major, as WebGL expects)
// ---------------------------------------------------------------------------

const FOV = 22 * DEG, NEAR = 2, FAR = 30;
const PROJ = (() => {
  const t = 1 / Math.tan(FOV / 2);
  return new Float32Array([t, 0, 0, 0, 0, t, 0, 0, 0, 0, (FAR + NEAR) / (NEAR - FAR), -1, 0, 0, (2 * FAR * NEAR) / (NEAR - FAR), 0]);
})();
// Where the sculpture hangs in front of the camera: [up, distance].
const HANG_FULL = [0.16, 10.8], HANG_COMPACT = [0, 9.2];

// The rig's [w, x, y, z] as a rotation: nine numbers, column-major.
function attitude(q, o) {
  const w = q[0], x = q[1], y = q[2], z = q[3];
  o[0] = 1 - 2 * (y * y + z * z); o[1] = 2 * (x * y + w * z); o[2] = 2 * (x * z - w * y);
  o[3] = 2 * (x * y - w * z); o[4] = 1 - 2 * (x * x + z * z); o[5] = 2 * (y * z + w * x);
  o[6] = 2 * (x * z + w * y); o[7] = 2 * (y * z - w * x); o[8] = 1 - 2 * (x * x + y * y);
  return o;
}

// ---------------------------------------------------------------------------
// Shaders (GLSL ES 1.00, valid in both WebGL 1 and 2 contexts)
// ---------------------------------------------------------------------------

const IVORY = [0.894, 0.847, 0.757], COPPER = [0.714, 0.506, 0.31], REVERSE = [0.349, 0.298, 0.251], AMBER = [1, 0.71, 0.282], VOID = [0.035, 0.035, 0.035];
const glsl = (c) => `vec3(${c.map((x) => x.toFixed(3)).join(", ")})`;
const KEY = [-0.5, 0.62, 0.6], FILL = [0.7, -0.15, 0.5]; // where the two lights are

const sheetVS = `
attribute vec3 aPos;
attribute vec3 aNrm;
attribute vec3 aEdge;
attribute vec2 aFlat;
attribute vec2 aShade;
attribute float aKind;
uniform mat4 uProj;
uniform mat3 uRot;
uniform vec3 uHang;
varying vec3 vAt;
varying vec3 vN;
varying vec3 vEdge;
varying vec2 vFlat;
varying vec2 vShade;
varying float vKind;
void main() {
  vAt = uRot * aPos + uHang;
  vN = uRot * aNrm;
  vEdge = aEdge;
  vFlat = aFlat;
  vShade = aShade;
  vKind = aKind;
  gl_Position = uProj * vec4(vAt, 1.0);
}`;

// Flat shaded, under a warm key light from the upper left and a cool fill. The
// side of a panel you are looking at is found from its normal, so the sheet is
// ivory on one side and copper on the other with no thickness. The core lights
// what faces it, and what faces the aperture once the iris lets it out.
const sheetFS = `
precision mediump float;
uniform vec3 uCorePos;
uniform vec3 uMouth;
uniform float uCore;
uniform float uSpill;
uniform float uLine;
varying vec3 vAt;
varying vec3 vN;
varying vec3 vEdge;
varying vec2 vFlat;
varying vec2 vShade;
varying float vKind;
float hash(vec2 p) { return fract(sin(dot(p, vec2(12.9898, 78.233))) * 43758.5453); }
void main() {
  vec3 N = normalize(vN);
  vec3 V = normalize(-vAt);
  float back = step(dot(N, V), 0.0);
  N = mix(N, -N, back);
  if (vKind > 1.5) {
    // The core: hottest at its point, and each face a little different.
    float facet = 0.75 + 0.35 * max(dot(N, normalize(${glsl(KEY)})), 0.0);
    vec3 hot = mix(vec3(0.8, 0.34, 0.05), vec3(1.0, 0.88, 0.55), vShade.x * vShade.x);
    gl_FragColor = vec4(hot * facet * (0.22 + 1.0 * uCore), 1.0);
    return;
  }
  float sheet = step(vKind, 0.5);
  float metal = mix(1.0, back, sheet);
  vec3 base = mix(mix(${glsl(REVERSE)}, ${glsl(COPPER)} * 0.9, back), mix(${glsl(IVORY)}, ${glsl(COPPER)}, back), sheet);
  float shade = mix(vShade.x, vShade.y, back);
  vec3 L = normalize(${glsl(KEY)});
  float key = max(dot(N, L), 0.0);
  float fill = max(dot(N, normalize(${glsl(FILL)})), 0.0);
  vec3 light = vec3(1.0, 0.97, 0.92) * (0.15 + 0.9 * key) + vec3(0.72, 0.8, 1.0) * 0.15 * fill;
  float grain = 0.965 + 0.07 * hash(floor(vFlat * 140.0));
  vec3 col = base * light * shade * grain;
  // Satin on the ivory, a brighter brushed sheen on the copper.
  float sheen = pow(max(dot(N, normalize(L + V)), 0.0), mix(12.0, 26.0, metal));
  col += mix(vec3(0.06), ${glsl(COPPER)} * 0.6, metal) * sheen * shade;
  // The core, and the light that gets out through the aperture.
  vec3 toCore = uCorePos - vAt;
  float inner = max(dot(N, normalize(toCore)), 0.0) / (1.0 + 9.0 * dot(toCore, toCore));
  vec3 toMouth = uMouth - vAt;
  float outer = (0.25 + 0.75 * max(dot(N, normalize(toMouth)), 0.0)) / (1.0 + 2.2 * dot(toMouth, toMouth));
  col += ${glsl(AMBER)} * base * (2.6 * uCore * inner + 1.5 * uSpill * outer);
  // Crease lines: a fine line of bright metal along every edge of a panel.
  float d = min(vEdge.x, min(vEdge.y, vEdge.z));
  float line = 1.0 - smoothstep(uLine * 0.45, uLine, d);
  vec3 lineCol = mix(vec3(0.86, 0.5, 0.22), vec3(0.98, 0.76, 0.5), metal) * (0.4 + 0.75 * key + 0.5 * uSpill * outer);
  col = mix(col, lineCol, line * 0.8);
  gl_FragColor = vec4(col, 1.0);
}`;

const glowVS = `
attribute vec2 aPos;
uniform mat4 uProj;
uniform vec3 uAt;
uniform float uSize;
varying vec2 vP;
void main() {
  vP = aPos;
  gl_Position = uProj * vec4(uAt + vec3(aPos * uSize, 0.0), 1.0);
}`;

const glowFS = `
precision mediump float;
uniform float uGain;
varying vec2 vP;
void main() {
  float r2 = dot(vP, vP);
  float g = exp(-r2 * 5.5) * (1.0 - smoothstep(0.7, 1.0, r2));
  gl_FragColor = vec4(${glsl(AMBER)} * g * uGain, 0.0);
}`;

function compile(gl, type, src) {
  const sh = gl.createShader(type);
  gl.shaderSource(sh, src);
  gl.compileShader(sh);
  if (!gl.getShaderParameter(sh, gl.COMPILE_STATUS)) {
    const log = gl.getShaderInfoLog(sh);
    gl.deleteShader(sh);
    throw new Error("crease head shader: " + log);
  }
  return sh;
}
function link(gl, vs, fs) {
  const p = gl.createProgram();
  gl.attachShader(p, compile(gl, gl.VERTEX_SHADER, vs));
  gl.attachShader(p, compile(gl, gl.FRAGMENT_SHADER, fs));
  gl.linkProgram(p);
  if (!gl.getProgramParameter(p, gl.LINK_STATUS)) throw new Error("crease head program: " + gl.getProgramInfoLog(p));
  return p;
}
const uniforms = (gl, prog, names) => Object.fromEntries(names.map((n) => [n, gl.getUniformLocation(prog, n)]));

// ---------------------------------------------------------------------------
// WebGL renderer (shares the avatar canvas's context with the other heads, so
// it sets every piece of GL state it relies on and leaves none enabled)
// ---------------------------------------------------------------------------

const ATTR_SIZES = [3, 3, 3, 2, 2, 1];

export class CreaseHeadRenderer {
  constructor(canvas, gl) {
    this.canvas = canvas;
    this.gl = gl;
    this.sim = createCreaseSim();
    this.fold = createFold();
    this.rot = new Float32Array(9);

    this.sheetProg = link(gl, sheetVS, sheetFS);
    this.sheetU = uniforms(gl, this.sheetProg, ["uProj", "uRot", "uHang", "uCorePos", "uMouth", "uCore", "uSpill", "uLine"]);
    this.sheetA = ["aPos", "aNrm", "aEdge", "aFlat", "aShade", "aKind"].map((n) => gl.getAttribLocation(this.sheetProg, n));
    this.glowProg = link(gl, glowVS, glowFS);
    this.glowU = uniforms(gl, this.glowProg, ["uProj", "uAt", "uSize", "uGain"]);
    this.glowA = gl.getAttribLocation(this.glowProg, "aPos");

    this.sheetBuf = gl.createBuffer();
    gl.bindBuffer(gl.ARRAY_BUFFER, this.sheetBuf);
    gl.bufferData(gl.ARRAY_BUFFER, this.fold.verts, gl.DYNAMIC_DRAW);
    this.quadBuf = gl.createBuffer();
    gl.bindBuffer(gl.ARRAY_BUFFER, this.quadBuf);
    gl.bufferData(gl.ARRAY_BUFFER, new Float32Array([-1, -1, 1, -1, 1, 1, -1, -1, 1, 1, -1, 1]), gl.STATIC_DRAW);
  }

  render(state) {
    const gl = this.gl;
    const compact = !!state.compact;
    // Thumbnails share this renderer, so only the full-size sculpture has weight.
    const ch = creaseChannels(state, compact ? null : this.sim);
    if (!compact) turning = ch.turning;
    const f = this.fold, tris = foldCrease(ch, f);
    const R = attitude(ch.orient, this.rot);
    const [up, dist] = compact ? HANG_COMPACT : HANG_FULL;
    const at = (p) => [R[0] * p[0] + R[3] * p[1] + R[6] * p[2], R[1] * p[0] + R[4] * p[1] + R[7] * p[2] + up, R[2] * p[0] + R[5] * p[1] + R[8] * p[2] - dist];
    const core = at(f.core), mouth = at([0, 0, 0.32]);
    const spill = ch.core * (0.2 + 0.8 * ch.aperture);

    gl.viewport(0, 0, this.canvas.width, this.canvas.height);
    gl.disable(gl.BLEND);
    gl.disable(gl.CULL_FACE);
    gl.enable(gl.DEPTH_TEST);
    gl.depthFunc(gl.LEQUAL);
    gl.depthMask(true);
    gl.clearColor(VOID[0], VOID[1], VOID[2], 1);
    gl.clear(gl.COLOR_BUFFER_BIT | gl.DEPTH_BUFFER_BIT);

    gl.useProgram(this.sheetProg);
    gl.uniformMatrix4fv(this.sheetU.uProj, false, PROJ);
    gl.uniformMatrix3fv(this.sheetU.uRot, false, R);
    gl.uniform3f(this.sheetU.uHang, 0, up, -dist);
    gl.uniform3fv(this.sheetU.uCorePos, core);
    gl.uniform3fv(this.sheetU.uMouth, mouth);
    gl.uniform1f(this.sheetU.uCore, ch.core);
    gl.uniform1f(this.sheetU.uSpill, spill);
    // A crease line is never thinner than about a pixel and a half.
    const pixel = (2 * dist * Math.tan(FOV / 2)) / (this.canvas.height || 1);
    gl.uniform1f(this.sheetU.uLine, Math.max(0.013, 1.5 * pixel));
    gl.bindBuffer(gl.ARRAY_BUFFER, this.sheetBuf);
    gl.bufferSubData(gl.ARRAY_BUFFER, 0, f.verts.subarray(0, tris * 3 * STRIDE));
    let offset = 0;
    this.sheetA.forEach((loc, i) => {
      if (loc >= 0) {
        gl.enableVertexAttribArray(loc);
        gl.vertexAttribPointer(loc, ATTR_SIZES[i], gl.FLOAT, false, STRIDE * 4, offset);
      }
      offset += ATTR_SIZES[i] * 4;
    });
    gl.drawArrays(gl.TRIANGLES, 0, tris * 3);
    for (const loc of this.sheetA) if (loc >= 0) gl.disableVertexAttribArray(loc);

    // The core's glow: one that the sheet can hide, and a bloom over the
    // aperture that grows as the iris opens.
    gl.enable(gl.BLEND);
    gl.blendFunc(gl.ONE, gl.ONE);
    gl.depthMask(false);
    gl.useProgram(this.glowProg);
    gl.uniformMatrix4fv(this.glowU.uProj, false, PROJ);
    gl.bindBuffer(gl.ARRAY_BUFFER, this.quadBuf);
    gl.enableVertexAttribArray(this.glowA);
    gl.vertexAttribPointer(this.glowA, 2, gl.FLOAT, false, 0, 0);
    gl.uniform3fv(this.glowU.uAt, core);
    gl.uniform1f(this.glowU.uSize, 0.62);
    gl.uniform1f(this.glowU.uGain, 0.75 * ch.core);
    gl.drawArrays(gl.TRIANGLES, 0, 6);
    gl.disable(gl.DEPTH_TEST);
    gl.uniform3fv(this.glowU.uAt, at([0, 0, 0.05]));
    gl.uniform1f(this.glowU.uSize, 0.75 + 0.5 * ch.aperture);
    // (None of it from behind: R[8] is how squarely the aperture faces the viewer.)
    gl.uniform1f(this.glowU.uGain, 0.3 * spill * Math.max(0, R[8]) * (1 - 0.9 * ch.tuck));
    gl.drawArrays(gl.TRIANGLES, 0, 6);
    gl.disableVertexAttribArray(this.glowA);

    gl.depthMask(true);
    gl.disable(gl.BLEND);
  }
}

// ---------------------------------------------------------------------------
// Canvas2D fallback: the same folded sheet, flat shaded and painted from the
// back forward.
// ---------------------------------------------------------------------------

let fallbackSim = null, fallbackFold = null;
const fallbackRot = new Float32Array(9);
const dot3 = (a, b) => a[0] * b[0] + a[1] * b[1] + a[2] * b[2];
const unit3 = (a) => {
  const l = Math.hypot(a[0], a[1], a[2]) || 1;
  return [a[0] / l, a[1] / l, a[2] / l];
};
const KEY_DIR = unit3(KEY);

export function drawCreaseHead2D(ctx, w, h, state) {
  const compact = !!state.compact;
  if (!fallbackSim) {
    fallbackSim = createCreaseSim();
    fallbackFold = createFold();
  }
  const ch = creaseChannels(state, compact ? null : fallbackSim);
  if (!compact) turning = ch.turning;
  const f = fallbackFold, tris = foldCrease(ch, f), v = f.verts;
  const R = attitude(ch.orient, fallbackRot);
  const [up, dist] = compact ? HANG_COMPACT : HANG_FULL;
  const scale = (0.5 * h) / Math.tan(FOV / 2);
  const turn = (x, y, z) => [R[0] * x + R[3] * y + R[6] * z, R[1] * x + R[4] * y + R[7] * z, R[2] * x + R[5] * y + R[8] * z];
  ctx.save();
  ctx.fillStyle = "#090909";
  ctx.fillRect(0, 0, w, h);
  ctx.lineJoin = "round";
  const list = [];
  for (let i = 0; i < tris; i++) {
    const pts = [], o = i * 3 * STRIDE;
    let depth = 0;
    for (let c = 0; c < 3; c++) {
      const p = turn(v[o + c * STRIDE], v[o + c * STRIDE + 1], v[o + c * STRIDE + 2]);
      p[1] += up;
      p[2] -= dist;
      depth += p[2];
      pts.push(p);
    }
    list.push({ o, pts, depth });
  }
  list.sort((a, b) => a.depth - b.depth);
  const glow = (z, size, gain) => {
    const cz = z - dist, x = w / 2, y = h / 2 - (up * scale) / -cz, r = (size * scale) / -cz;
    const g = ctx.createRadialGradient(x, y, 0, x, y, r);
    g.addColorStop(0, `rgba(255,181,72,${Math.min(1, gain)})`);
    g.addColorStop(1, "rgba(255,181,72,0)");
    ctx.globalCompositeOperation = "lighter";
    ctx.fillStyle = g;
    ctx.fillRect(x - r, y - r, 2 * r, 2 * r);
    ctx.globalCompositeOperation = "source-over";
  };
  let lit = false;
  for (const t of list) {
    const o = t.o, kind = v[o + 13];
    let N = turn(v[o + 3], v[o + 4], v[o + 5]);
    const mid = [(t.pts[0][0] + t.pts[1][0] + t.pts[2][0]) / 3, (t.pts[0][1] + t.pts[1][1] + t.pts[2][1]) / 3, (t.pts[0][2] + t.pts[1][2] + t.pts[2][2]) / 3];
    const back = dot3(N, mid) > 0;
    if (back) N = [-N[0], -N[1], -N[2]];
    const shade = (v[o + 11 + (back ? 1 : 0)] + v[o + STRIDE + 11 + (back ? 1 : 0)] + v[o + 2 * STRIDE + 11 + (back ? 1 : 0)]) / 3;
    let col;
    if (kind > 1.5) col = AMBER.map((c) => c * (0.3 + 0.9 * ch.core));
    else {
      const base = kind > 0.5 ? (back ? COPPER : REVERSE) : back ? COPPER : IVORY;
      const light = (0.2 + 0.85 * Math.max(0, dot3(N, KEY_DIR))) * shade;
      col = base.map((c) => c * light);
    }
    const xy = t.pts.map((p) => [w / 2 + (p[0] * scale) / -p[2], h / 2 - (p[1] * scale) / -p[2]]);
    ctx.fillStyle = `rgb(${col.map((c) => Math.round(255 * Math.min(1, c))).join(",")})`;
    ctx.beginPath();
    ctx.moveTo(xy[0][0], xy[0][1]);
    ctx.lineTo(xy[1][0], xy[1][1]);
    ctx.lineTo(xy[2][0], xy[2][1]);
    ctx.closePath();
    ctx.fill();
    ctx.strokeStyle = ctx.fillStyle; // closes the hairline gap between neighbours
    ctx.lineWidth = 0.6;
    ctx.stroke();
    if (kind < 1.5) {
      // Crease lines along the triangle's sides that are edges of its panel.
      ctx.strokeStyle = "rgba(214,132,62,0.85)";
      ctx.lineWidth = Math.max(0.8, w / 420);
      for (let s = 0; s < 3; s++) {
        if (v[o + 6 + s] >= BIG || v[o + STRIDE + 6 + s] >= BIG) continue;
        const a = xy[(s + 1) % 3], b = xy[(s + 2) % 3];
        ctx.beginPath();
        ctx.moveTo(a[0], a[1]);
        ctx.lineTo(b[0], b[1]);
        ctx.stroke();
      }
    } else if (!lit) {
      // The core's own glow, over the first of its faces to be painted.
      lit = true;
      glow(f.core[2], 0.6, 0.5 * ch.core);
    }
  }
  glow(0.05, 0.75 + 0.5 * ch.aperture, 0.3 * ch.core * (0.2 + 0.8 * ch.aperture) * Math.max(0, R[8]) * (1 - 0.9 * ch.tuck));
  ctx.restore();
}
