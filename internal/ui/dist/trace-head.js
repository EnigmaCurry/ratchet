// "trace" avatar head: a robot head in a faceted, smoky transparent shell,
// with its circuit boards, wiring and mechanisms on show.
//
// It is real 3D geometry built here in code, in separately moving parts: the
// head on its neck, each eye on its gimbal, its pupil, eyelid and eyebrow, the
// jaw, the four corner plates of the lips and the two circuit-board ears.
// trace-rig.js decides where every part is each frame and what the circuitry
// is doing; this file only draws them.
//
// Five passes: the backdrop; the painted parts (flat shaded, posterised, with
// the irises' lit rings drawn in the shader); the copper traces, along which
// pulses of light travel; the LEDs; and last the transparent shell over
// everything inside it.
//
// The components are copied into one fixed mesh when the head is built rather
// than drawn as GPU instances, because the shared context may be WebGL 1.
//
//   TraceHeadRenderer  draws into the shared avatar WebGL context
//   drawTraceHead2D    flat Canvas2D stand-in for when WebGL is unavailable

import {
  GROUPS, GROUP_BUS, GROUP_EARS, GROUP_CPU, GROUP_MEMORY, GROUP_JAW, GROUP_LOOPS, GROUP_TORSO,
  LED_ACTIVITY, LED_STATUS, LED_HEART, LED_BUS, LED_AUDIO, LED_INPUT, LED_EAR, LED_TORSO, LED_MEMORY, LED_STANDBY, LED_COUNT,
  createTraceSim, traceChannels,
} from "./trace-rig.js";

export const TRACE_COMPACT_RES = 128; // thumbnails and the collapsed TV

// ---------------------------------------------------------------------------
// Palette
// ---------------------------------------------------------------------------

const GRAPHITE = [0.29, 0.29, 0.31];
const GRAPHITE_HI = [0.43, 0.43, 0.45];
const DARK = [0.07, 0.07, 0.075];
const SOOT = [0.02, 0.02, 0.022];
const STEEL = [0.5, 0.5, 0.48];
const BRASS = [0.62, 0.47, 0.2];
const PCB = [0.06, 0.3, 0.13];
const PCB_EDGE = [0.04, 0.18, 0.08];
const CHIP = [0.06, 0.06, 0.065];
const RIBBON = [0.46, 0.45, 0.47];
const RIBBON_LO = [0.34, 0.33, 0.35];
const RED_WIRE = [0.6, 0.12, 0.1];
const TAN = [0.72, 0.6, 0.38];
const EYE_WHITE = [0.78, 0.68, 0.42];
const COPPER = [0.5, 0.3, 0.1];
const SIGNAL = [0.35, 1.0, 0.25];

// ---------------------------------------------------------------------------
// Layout. Units: the head is about 2 wide; +x right, +y up, +z toward the
// viewer. The origin is the middle of the head, level with the eyes.
// ---------------------------------------------------------------------------

const PIVOT = [0, -1.45, -0.1]; // the head turns on the top of the neck
const EYE = { x: 0.4, y: 0, z: 0.66, r: 0.19 };
const LID_R = 0.215;
const IRIS_R = 0.118; // the lit disc on the front of the eye
const PUPIL_R = 0.032; // at rest; the aperture channel scales it
const BROW = { x: 0.42, y: 0.41, z: 0.9, rest: 0.1 };
const JAW = { y: -0.6, z: 0.05 }; // the hinge the jaw swings on
const LIP = { x: 0.2, upper: -0.7, lower: -0.9, z: 0.68, len: 0.3, rest: 0.3 };
const EAR = { x: 1.03, y: 0.02, z: 0.12 };
// The shell as rings of [height, half width, half depth], top to bottom.
const SKULL = [[1.27, 0.52, 0.42], [1.06, 0.9, 0.7], [0.5, 1.08, 0.82], [-0.1, 1.0, 0.8], [-0.6, 0.8, 0.7], [-1.0, 0.6, 0.6], [-1.27, 0.4, 0.46]];
const SHOULDERS = [[-1.72, 0.62, 0.42], [-1.95, 1.55, 0.62], [-3.2, 1.75, 0.68]];
// Circuit boards: [x0, y0, x1, y1, z of the front face].
const BOARD_A = [-0.44, 0.92, 0.44, 1.16, 0.34];
const BOARD_B = [-0.64, 0.52, 0.64, 0.86, 0.42];
const BOARD_C = [-0.68, 0.2, 0.68, 0.48, 0.36];
const BOARD_FACE = [-0.72, -0.72, 0.72, 0.16, 0.22];
const BOARD_TORSO = [-0.82, -2.62, 0.82, -1.96, 0.3];
const VIEW_Y = 0.4; // the camera looks at a point a little below the eyes

// ---------------------------------------------------------------------------
// Matrices (column-major, as WebGL expects)
// ---------------------------------------------------------------------------

function perspective(fovY, near, far) {
  const f = 1 / Math.tan(fovY / 2);
  return new Float32Array([f, 0, 0, 0, 0, f, 0, 0, 0, 0, (far + near) / (near - far), -1, 0, 0, (2 * far * near) / (near - far), 0]);
}
const IDENT = new Float32Array([1, 0, 0, 0, 0, 1, 0, 0, 0, 0, 1, 0, 0, 0, 0, 1]);
const trans = (x, y, z) => new Float32Array([1, 0, 0, 0, 0, 1, 0, 0, 0, 0, 1, 0, x, y, z, 1]);
// +rotX tips the front down, +rotY turns it to the viewer's right, +rotZ is counter-clockwise.
const rotX = (a) => new Float32Array([1, 0, 0, 0, 0, Math.cos(a), Math.sin(a), 0, 0, -Math.sin(a), Math.cos(a), 0, 0, 0, 0, 1]);
const rotY = (a) => new Float32Array([Math.cos(a), 0, -Math.sin(a), 0, 0, 1, 0, 0, Math.sin(a), 0, Math.cos(a), 0, 0, 0, 0, 1]);
const rotZ = (a) => new Float32Array([Math.cos(a), Math.sin(a), 0, 0, -Math.sin(a), Math.cos(a), 0, 0, 0, 0, 1, 0, 0, 0, 0, 1]);
function mul(a, b) {
  const o = new Float32Array(16);
  for (let c = 0; c < 4; c++) {
    for (let r = 0; r < 4; r++) o[c * 4 + r] = a[r] * b[c * 4] + a[4 + r] * b[c * 4 + 1] + a[8 + r] * b[c * 4 + 2] + a[12 + r] * b[c * 4 + 3];
  }
  return o;
}
const chain = (...ms) => ms.reduce(mul);
const mat3of = (m) => new Float32Array([m[0], m[1], m[2], m[4], m[5], m[6], m[8], m[9], m[10]]);

const FOV = (22 * Math.PI) / 180;
const PROJ = perspective(FOV, 2, 30);
const VIEW_FULL = trans(0, VIEW_Y, -9.3); // head, neck and the tops of the shoulders
const VIEW_COMPACT = trans(0, 0.02, -8.3); // the head alone

// Where every moving part is, from the rig's channels.
function partMatrices(ch) {
  const h = ch.head, mo = ch.mouth;
  const head = chain(trans(PIVOT[0], PIVOT[1], PIVOT[2]), rotY(h.yaw), rotX(h.pitch), rotZ(h.roll), trans(-PIVOT[0], -PIVOT[1], -PIVOT[2]));
  const jaw = chain(head, trans(0, JAW.y, JAW.z), rotX(0.34 * mo.jaw - 0.085 * mo.press), trans(0, -JAW.y, -JAW.z));
  const m = { body: IDENT, head, jaw };
  for (let e = 0; e < 2; e++) {
    const s = e ? 1 : -1, side = e ? "R" : "L", eye = ch.eyes[e], brow = ch.brows[e], ear = ch.ears[e];
    const at = mul(head, trans(s * EYE.x, EYE.y, EYE.z));
    m["lid" + side] = mul(at, rotX((-(-50 + 100 * eye.lid) * Math.PI) / 180));
    const look = chain(at, rotY(0.45 * eye.gazeX), rotX(-0.4 * eye.gazeY));
    m["eye" + side] = look;
    m["brow" + side] = chain(head, trans(s * BROW.x, BROW.y + 0.13 * brow.raise, BROW.z), rotZ(s * (BROW.rest + 0.5 * brow.tilt)));
    m["ear" + side] = chain(head, trans(s * EAR.x, EAR.y, EAR.z), rotY(-s * ear.swivel), rotZ(s * ear.tilt), trans(s * ear.extend, 0, 0));
    // Lip corners: each plate hinges at its inner end and slides in to round the mouth.
    const corner = e ? mo.cornerR : mo.cornerL, flat = 1 - 0.6 * mo.press;
    const slide = s * (0.05 * Math.max(0, mo.width) - 0.08 * Math.max(0, -mo.width));
    m["lipU" + side] = chain(head, trans(s * LIP.x + slide, LIP.upper, LIP.z), rotZ(s * (-LIP.rest * flat + 0.4 * corner)));
    m["lipD" + side] = chain(jaw, trans(s * LIP.x + slide, LIP.lower, LIP.z), rotZ(s * (LIP.rest * flat + 0.4 * corner)));
  }
  return m;
}

// ---------------------------------------------------------------------------
// Geometry
// ---------------------------------------------------------------------------

const sub = (a, b) => [a[0] - b[0], a[1] - b[1], a[2] - b[2]];
const cross = (a, b) => [a[1] * b[2] - a[2] * b[1], a[2] * b[0] - a[0] * b[2], a[0] * b[1] - a[1] * b[0]];
const unit = (a) => {
  const l = Math.hypot(a[0], a[1], a[2]) || 1;
  return [a[0] / l, a[1] / l, a[2] / l];
};
// Eight-sided outline of a rectangle with its corners cut by `c`,
// counter-clockwise from the bottom right.
const octagon = (x0, y0, x1, y1, c) => [
  [x1 - c, y0], [x1, y0 + c], [x1, y1 - c], [x1 - c, y1],
  [x0 + c, y1], [x0, y1 - c], [x0, y0 + c], [x0 + c, y0],
];

// Painted parts: [position 3, normal 3, colour 3, kind 1]; kind 2 is circuit
// board and kind 3 the iris. Shell: [position 3, normal 3, then where the point
// is on its facet and the facet's size, for the edge lines]. Traces: [position 3, distance along 1, across 1,
// group 1, seed 1]. LEDs: [position 3, across 2, half length 1], one quad each,
// with `slot` picking its brightness and colour each frame.
const STRIDE = 10, SHELL_STRIDE = 10, WIRE_STRIDE = 7, LAMP_STRIDE = 6;
const MARGIN = 4.5; // how far a lamp's quad reaches past it, for the halo
const WIRE_HALF = 0.03; // half width of a trace's quad; the copper is the middle third

function buildTrace() {
  const v = [], sh = [], wi = [], la = [], slots = [];
  const meshes = { paint: {}, shell: {}, wire: {}, lamp: {} };
  // Everything `build` adds becomes the part `name` in each mesh.
  const part = (name, build) => {
    const at = [v.length / STRIDE, sh.length / SHELL_STRIDE, wi.length / WIRE_STRIDE, la.length / LAMP_STRIDE];
    build();
    meshes.paint[name] = { start: at[0], count: v.length / STRIDE - at[0] };
    meshes.shell[name] = { start: at[1], count: sh.length / SHELL_STRIDE - at[1] };
    meshes.wire[name] = { start: at[2], count: wi.length / WIRE_STRIDE - at[2] };
    meshes.lamp[name] = { start: at[3], count: la.length / LAMP_STRIDE - at[3] };
  };
  // Flip a part left to right (the left-hand parts are built as right-hand ones).
  const mirror = (name) => {
    for (const [arr, stride, p, nrm] of [[v, STRIDE, meshes.paint[name], 1], [sh, SHELL_STRIDE, meshes.shell[name], 1], [wi, WIRE_STRIDE, meshes.wire[name], 0], [la, LAMP_STRIDE, meshes.lamp[name], 0]]) {
      for (let i = p.start; i < p.start + p.count; i++) {
        arr[i * stride] *= -1;
        if (nrm) arr[i * stride + 3] *= -1;
      }
    }
  };

  const tri = (a, b, c, n, col, kind = 0) => {
    for (const p of [a, b, c]) v.push(p[0], p[1], p[2], n[0], n[1], n[2], col[0], col[1], col[2], kind);
  };
  const quad = (a, b, c, d, n, col, kind = 0) => {
    tri(a, b, c, n, col, kind);
    tri(a, c, d, n, col, kind);
  };
  const box = (x0, y0, z0, x1, y1, z1, col, kind = 0) => {
    quad([x0, y0, z1], [x1, y0, z1], [x1, y1, z1], [x0, y1, z1], [0, 0, 1], col, kind);
    quad([x0, y0, z0], [x1, y0, z0], [x1, y1, z0], [x0, y1, z0], [0, 0, -1], col, kind);
    quad([x1, y0, z0], [x1, y0, z1], [x1, y1, z1], [x1, y1, z0], [1, 0, 0], col, kind);
    quad([x0, y0, z0], [x0, y0, z1], [x0, y1, z1], [x0, y1, z0], [-1, 0, 0], col, kind);
    quad([x0, y1, z0], [x1, y1, z0], [x1, y1, z1], [x0, y1, z1], [0, 1, 0], col, kind);
    quad([x0, y0, z0], [x1, y0, z0], [x1, y0, z1], [x0, y0, z1], [0, -1, 0], col, kind);
  };
  const onFront = (x0, y0, x1, y1, z, col, kind = 0) => quad([x0, y0, z], [x1, y0, z], [x1, y1, z], [x0, y1, z], [0, 0, 1], col, kind);
  // A flat-fronted slab: `outline` (counter-clockwise) from z0 forward to z1.
  const slab = (outline, z0, z1, col, front = col, kind = 0) => {
    const n = outline.length;
    for (let i = 0; i < n; i++) {
      const a = outline[i], b = outline[(i + 1) % n], len = Math.hypot(b[0] - a[0], b[1] - a[1]) || 1;
      quad([a[0], a[1], z0], [b[0], b[1], z0], [b[0], b[1], z1], [a[0], a[1], z1], [(b[1] - a[1]) / len, -(b[0] - a[0]) / len, 0], col);
    }
    for (let i = 1; i < n - 1; i++) {
      tri([outline[0][0], outline[0][1], z1], [outline[i][0], outline[i][1], z1], [outline[i + 1][0], outline[i + 1][1], z1], [0, 0, 1], front, kind);
      tri([outline[0][0], outline[0][1], z0], [outline[i][0], outline[i][1], z0], [outline[i + 1][0], outline[i + 1][1], z0], [0, 0, -1], col);
    }
  };
  // A raised ring: the band between two outlines of the same length, from z0 to z1.
  const ring = (outer, inner, z0, z1, col, front) => {
    const n = outer.length;
    for (let i = 0; i < n; i++) {
      const j = (i + 1) % n, a = outer[i], b = outer[j], c = inner[j], d = inner[i], len = Math.hypot(b[0] - a[0], b[1] - a[1]) || 1;
      quad([a[0], a[1], z0], [b[0], b[1], z0], [b[0], b[1], z1], [a[0], a[1], z1], [(b[1] - a[1]) / len, -(b[0] - a[0]) / len, 0], col);
      quad([a[0], a[1], z1], [b[0], b[1], z1], [c[0], c[1], z1], [d[0], d[1], z1], [0, 0, 1], front);
      quad([d[0], d[1], z0], [c[0], c[1], z0], [c[0], c[1], z1], [d[0], d[1], z1], [-(b[1] - a[1]) / len, (b[0] - a[0]) / len, 0], DARK);
    }
  };
  // A cylinder or cone from a to b.
  const cyl = (a, b, r0, r1, sides, col, capA = true, capB = true) => {
    const d = unit(sub(b, a));
    const u = unit(cross(Math.abs(d[1]) < 0.9 ? [0, 1, 0] : [1, 0, 0], d)), w = cross(d, u);
    const at = (c, r, k) => {
      const ang = (k / sides) * Math.PI * 2, cs = Math.cos(ang), sn = Math.sin(ang);
      return [c[0] + r * (cs * u[0] + sn * w[0]), c[1] + r * (cs * u[1] + sn * w[1]), c[2] + r * (cs * u[2] + sn * w[2])];
    };
    for (let k = 0; k < sides; k++) {
      const ang = ((k + 0.5) / sides) * Math.PI * 2, cs = Math.cos(ang), sn = Math.sin(ang);
      quad(at(a, r0, k), at(a, r0, k + 1), at(b, r1, k + 1), at(b, r1, k), [cs * u[0] + sn * w[0], cs * u[1] + sn * w[1], cs * u[2] + sn * w[2]], col);
      if (capA) tri(a, at(a, r0, k), at(a, r0, k + 1), [-d[0], -d[1], -d[2]], col);
      if (capB) tri(b, at(b, r1, k), at(b, r1, k + 1), d, col);
    }
  };
  // Part of a sphere about `c`: `a` is the angle up from straight ahead (round
  // the x axis), and it runs the full width from side to side.
  const dome = (c, R, a0, a1, na, nb, col) => {
    const at = (a, b) => [c[0] + R * Math.sin(b), c[1] + R * Math.cos(b) * Math.sin(a), c[2] + R * Math.cos(b) * Math.cos(a)];
    for (let i = 0; i < na; i++) {
      for (let j = 0; j < nb; j++) {
        const p0 = a0 + ((a1 - a0) * i) / na, p1 = a0 + ((a1 - a0) * (i + 1)) / na;
        const b0 = -Math.PI / 2 + (Math.PI * j) / nb, b1 = -Math.PI / 2 + (Math.PI * (j + 1)) / nb;
        quad(at(p0, b0), at(p0, b1), at(p1, b1), at(p1, b0), unit(sub(at(0.5 * (p0 + p1), 0.5 * (b0 + b1)), c)), col);
      }
    }
  };
  const screw = (x, y, z, r = 0.03) => {
    cyl([x, y, z], [x, y, z + 0.015], r, r * 0.9, 6, STEEL, false, true);
    onFront(x - r * 0.7, y - r * 0.15, x + r * 0.7, y + r * 0.15, z + 0.017, DARK);
  };

  // The shell: eight-sided rings joined by flat facets, closed top and bottom.
  const shell = (rings) => {
    const pts = ([y, w, d]) => [[w, -0.45 * d], [w, 0.45 * d], [0.5 * w, d], [-0.5 * w, d], [-w, 0.45 * d], [-w, -0.45 * d], [-0.5 * w, -d], [0.5 * w, -d]].map(([x, z]) => [x, y, z]);
    // `uv` places each corner on its facet (0..1 each way), `size` is the facet's
    // width and height: the shader draws a line near the facet's edges.
    const face = (a, b, c, toward, uv, size) => {
      let n = unit(cross(sub(b, a), sub(c, a)));
      if (n[0] * toward[0] + n[1] * toward[1] + n[2] * toward[2] < 0) n = [-n[0], -n[1], -n[2]];
      [a, b, c].forEach((p, i) => sh.push(p[0], p[1], p[2], n[0], n[1], n[2], uv[i][0] * size[0], uv[i][1] * size[1], size[0], size[1]));
    };
    const dist = (a, b) => Math.hypot(a[0] - b[0], a[1] - b[1], a[2] - b[2]);
    for (let r = 0; r < rings.length - 1; r++) {
      const top = pts(rings[r]), bot = pts(rings[r + 1]);
      for (let k = 0; k < 8; k++) {
        const j = (k + 1) % 8, out = [top[k][0] + top[j][0], 0, top[k][2] + top[j][2]];
        const size = [0.5 * (dist(top[k], top[j]) + dist(bot[k], bot[j])), 0.5 * (dist(top[k], bot[k]) + dist(top[j], bot[j]))];
        face(top[k], top[j], bot[j], out, [[0, 1], [1, 1], [1, 0]], size);
        face(top[k], bot[j], bot[k], out, [[0, 1], [1, 0], [0, 0]], size);
      }
    }
    for (const [r, up] of [[0, 1], [rings.length - 1, -1]]) {
      const p = pts(rings[r]);
      for (let k = 1; k < 7; k++) face(p[0], p[k], p[k + 1], [0, up, 0], [[0.5, 0.5], [0.5, 0.5], [0.5, 0.5]], [9, 9]);
    }
  };

  // A copper trace along `pts` on the plane z, carrying group `g`'s pulses. A
  // branch passes its parent's `marks[k]` as s0 and its seed, so a pulse
  // reaching the junction carries on down both.
  let seeds = 0;
  const run = (g, pts, z, s0 = 0, seed = (seeds = (seeds + 0.618034) % 1), scale = 1) => {
    let s = s0;
    const marks = [s0];
    for (let i = 1; i < pts.length; i++) {
      const a = pts[i - 1], b = pts[i], len = Math.hypot(b[0] - a[0], b[1] - a[1]) || 1e-6;
      const d = [(b[0] - a[0]) / len, (b[1] - a[1]) / len], e = WIRE_HALF * 0.3;
      const at = (end, side) => {
        const p = end ? b : a, k = end ? e : -e;
        wi.push(p[0] + d[0] * k - d[1] * side * WIRE_HALF, p[1] + d[1] * k + d[0] * side * WIRE_HALF, z, s + (end ? len * scale : 0), side, g, seed);
      };
      at(0, -1); at(1, -1); at(1, 1); at(0, -1); at(1, 1); at(0, 1);
      s += len * scale;
      marks.push(s);
    }
    return { marks, seed };
  };
  // A closed loop, measured so that a whole lap is exactly one unit.
  const loop = (g, pts, z) => {
    let len = 0;
    for (let i = 1; i < pts.length; i++) len += Math.hypot(pts[i][0] - pts[i - 1][0], pts[i][1] - pts[i - 1][1]);
    run(g, pts, z, 0, undefined, 1 / len);
  };

  // A lamp from a to b, facing forward.
  const lamp = (a, b, th, slot) => {
    const len = Math.hypot(b[0] - a[0], b[1] - a[1]) || 1e-6;
    const d = [(b[0] - a[0]) / len, (b[1] - a[1]) / len], half = Math.max(0, len / (2 * th) - 1);
    for (const [sx, sy] of [[-1, -1], [1, -1], [1, 1], [-1, -1], [1, 1], [-1, 1]]) {
      const lx = sx * (half + MARGIN), ly = sy * MARGIN;
      la.push(0.5 * (a[0] + b[0]) + (d[0] * lx - d[1] * ly) * th, 0.5 * (a[1] + b[1]) + (d[1] * lx + d[0] * ly) * th, a[2], lx, ly, half);
    }
    slots.push(slot);
  };
  const led = (x, y, z, slot) => {
    box(x - 0.022, y - 0.022, z, x + 0.022, y + 0.022, z + 0.02, DARK);
    lamp([x - 0.006, y, z + 0.024], [x + 0.006, y, z + 0.024], 0.02, slot);
  };

  // Components, standing on a board whose front face is at z.
  const board = ([x0, y0, x1, y1, z]) => {
    box(x0, y0, z - 0.03, x1, y1, z, PCB_EDGE);
    onFront(x0, y0, x1, y1, z + 0.001, PCB, 2);
    for (const [sx, sy] of [[x0 + 0.04, y0 + 0.04], [x1 - 0.04, y0 + 0.04], [x0 + 0.04, y1 - 0.04], [x1 - 0.04, y1 - 0.04]]) screw(sx, sy, z, 0.018);
  };
  const chip = (x, y, z, w, h, legs = 6) => {
    box(x - w / 2, y - h / 2, z, x + w / 2, y + h / 2, z + 0.045, CHIP);
    onFront(x - w / 2 + 0.012, y - 0.012, x - w / 2 + 0.03, y + 0.012, z + 0.046, GRAPHITE);
    for (let k = 0; k < legs; k++) {
      const lx = x - w / 2 + ((k + 0.5) * w) / legs;
      for (const sy of [-1, 1]) box(lx - 0.008, y + sy * (h / 2 + 0.014) - 0.014, z, lx + 0.008, y + sy * (h / 2 + 0.014) + 0.014, z + 0.02, STEEL);
    }
  };
  const resistor = (x, y, z) => {
    box(x - 0.016, y - 0.05, z + 0.004, x + 0.016, y + 0.05, z + 0.034, TAN);
    for (const dy of [-0.02, 0.012]) onFront(x - 0.017, y + dy, x + 0.017, y + dy + 0.012, z + 0.035, RED_WIRE);
  };
  // A flat ribbon cable down the front of a surface, with its red marker stripe.
  const ribbon = (x0, y0, x1, y1, z) => {
    box(x0, y0, z - 0.02, x1, y1, z, RIBBON);
    const n = Math.max(2, Math.round((x1 - x0) / 0.025));
    for (let k = 1; k < n; k++) onFront(x0 + ((x1 - x0) * k) / n - 0.003, y0, x0 + ((x1 - x0) * k) / n + 0.003, y1, z + 0.001, RIBBON_LO);
    onFront(x0, y0, x0 + 0.012, y1, z + 0.002, RED_WIRE);
  };

  // --- Neck and shoulders (do not turn) --------------------------------------------
  part("body", () => {
    for (const s of [-1, 1]) cyl([s * 0.2, -2.0, -0.05], [s * 0.2, -1.38, -0.05], 0.07, 0.07, 6, GRAPHITE, false, false);
    cyl([0, -2.0, -0.12], [0, -1.4, -0.12], 0.14, 0.14, 8, DARK, false, false);
    ribbon(-0.09, -2.0, 0.09, -1.36, 0.12);
    for (const s of [-1, 1]) ribbon(s * 0.24 - 0.05, -2.0, s * 0.24 + 0.05, -1.4, 0.06);
    box(-0.32, -1.62, -0.2, 0.32, -1.54, 0.16, GRAPHITE_HI);
    box(-0.36, -1.9, -0.24, 0.36, -1.8, 0.2, GRAPHITE);
    shell(SHOULDERS);
    board(BOARD_TORSO);
    const z = BOARD_TORSO[4], zw = z + 0.004;
    ribbon(-0.09, -2.25, 0.09, -1.96, z + 0.03);
    chip(-0.38, -2.34, z, 0.26, 0.12);
    chip(0.42, -2.4, z, 0.22, 0.11, 5);
    for (const x of [-0.66, -0.58]) resistor(x, -2.12, z);
    resistor(0.24, -2.12, z);
    led(0.52, -2.1, z, LED_TORSO);
    led(0.6, -2.1, z, LED_TORSO + 1);
    led(-0.7, -2.42, z, LED_STANDBY);
    run(GROUP_TORSO, [[-0.2, -1.98], [-0.2, -2.12], [-0.3, -2.22], [-0.3, -2.27]], zw);
    const t1 = run(GROUP_TORSO, [[0.14, -1.98], [0.14, -2.2], [0.26, -2.32], [0.3, -2.4]], zw);
    run(GROUP_TORSO, [[0.14, -2.2], [0.05, -2.29], [-0.24, -2.29]], zw, t1.marks[1], t1.seed);
    run(GROUP_TORSO, [[-0.52, -2.34], [-0.62, -2.34], [-0.7, -2.26], [-0.7, -2.02]], zw);
    run(GROUP_TORSO, [[0.54, -2.4], [0.68, -2.4], [0.72, -2.34], [0.72, -2.16], [0.6, -2.14]], zw);
  });

  // --- Head ---------------------------------------------------------------------------
  part("head", () => {
    shell(SKULL);
    for (const b of [BOARD_A, BOARD_B, BOARD_C, BOARD_FACE]) board(b);
    // Standoffs holding the stack together, and ribbon cables round its sides.
    for (const s of [-1, 1]) {
      cyl([s * 0.5, 0.2, 0.3], [s * 0.5, 1.16, 0.3], 0.02, 0.02, 4, BRASS, false, false);
      ribbon(s * 0.74 - 0.05, 0.3, s * 0.74 + 0.05, 0.95, 0.3);
    }
    const [za, zb, zc, zf] = [BOARD_A[4], BOARD_B[4], BOARD_C[4], BOARD_FACE[4]];

    // Board A: the memory bank, four chips with a lamp over each.
    for (let i = 0; i < 4; i++) {
      chip(-0.3 + i * 0.2, 1.045, za, 0.14, 0.08, 4);
      led(-0.3 + i * 0.2, 1.13, za, LED_MEMORY + i);
    }
    const mem = run(GROUP_MEMORY, [[-0.4, 0.955], [-0.3, 0.955], [-0.1, 0.955], [0.1, 0.955], [0.3, 0.955], [0.4, 0.955]], za + 0.004);
    for (let i = 0; i < 4; i++) run(GROUP_MEMORY, [[-0.3 + i * 0.2, 0.955], [-0.3 + i * 0.2, 0.99]], za + 0.004, mem.marks[i + 1], mem.seed);

    // Board B: the processor, two support chips and the diagnostic lamps.
    chip(0, 0.69, zb, 0.34, 0.15, 9);
    chip(-0.44, 0.66, zb, 0.16, 0.1, 4);
    chip(0.44, 0.7, zb, 0.16, 0.1, 4);
    for (let i = 0; i < 3; i++) {
      led(-0.57 + i * 0.07, 0.81, zb, LED_ACTIVITY + i);
      resistor(0.2 + i * 0.05, 0.585, zb);
    }
    led(0.57, 0.81, zb, LED_STATUS);
    led(0.5, 0.58, zb, LED_HEART);
    led(0.57, 0.58, zb, LED_BUS);
    led(-0.57, 0.57, zb, LED_AUDIO);
    const zbw = zb + 0.004;
    const a = run(GROUP_CPU, [[-0.17, 0.72], [-0.28, 0.72], [-0.34, 0.66], [-0.36, 0.66]], zbw);
    run(GROUP_CPU, [[-0.28, 0.72], [-0.28, 0.82], [-0.22, 0.855]], zbw, a.marks[1], a.seed);
    const b = run(GROUP_CPU, [[0.17, 0.66], [0.3, 0.66], [0.35, 0.61], [0.47, 0.61], [0.5, 0.595]], zbw);
    run(GROUP_CPU, [[0.3, 0.66], [0.3, 0.535]], zbw, b.marks[1], b.seed);
    run(GROUP_CPU, [[-0.1, 0.61], [-0.1, 0.565], [-0.24, 0.565], [-0.29, 0.53]], zbw);
    const d = run(GROUP_CPU, [[0.06, 0.77], [0.06, 0.82], [0.06, 0.855]], zbw);
    run(GROUP_CPU, [[0.06, 0.82], [0.2, 0.82], [0.25, 0.77], [0.36, 0.77], [0.38, 0.75]], zbw, d.marks[1], d.seed);
    run(GROUP_CPU, [[-0.44, 0.6], [-0.44, 0.565], [-0.55, 0.565]], zbw);
    run(GROUP_CPU, [[-0.52, 0.69], [-0.6, 0.69], [-0.6, 0.78]], zbw);
    loop(GROUP_LOOPS, [[-0.21, 0.59], [0.21, 0.59], [0.21, 0.795], [-0.21, 0.795], [-0.21, 0.59]], zbw);

    // Board C: the bus chip, where the ears and the jaw lines meet.
    chip(0, 0.35, zc, 0.3, 0.12, 8);
    for (const x of [-0.5, -0.44, 0.38]) resistor(x, 0.4, zc);
    led(-0.3, 0.43, zc, LED_INPUT);
    const zcw = zc + 0.004;
    loop(GROUP_LOOPS, [[-0.2, 0.265], [0.2, 0.265], [0.2, 0.445], [-0.2, 0.445], [-0.2, 0.265]], zcw);
    run(GROUP_CPU, [[0.3, 0.48], [0.3, 0.4], [0.26, 0.36], [0.16, 0.36]], zcw, b.marks[1] + 0.125, b.seed);
    run(GROUP_BUS, [[-0.16, 0.36], [-0.34, 0.36], [-0.4, 0.3], [-0.6, 0.3], [-0.6, 0.22]], zcw);
    run(GROUP_BUS, [[0.16, 0.32], [0.44, 0.32], [0.5, 0.26], [0.62, 0.26], [0.62, 0.22]], zcw);
    // The ears' lines come in along the board from either edge.
    for (const s of [-1, 1]) run(GROUP_EARS, [[s * 0.67, 0.25], [s * 0.67, 0.4], [s * 0.62, 0.45], [s * 0.22, 0.45], [s * 0.16, 0.4]], zcw, 0.9);

    // Face board: lines run down either side of the nose to the jaw.
    const zfw = zf + 0.004;
    ribbon(-0.07, -0.6, 0.07, 0.2, zf + 0.05);
    for (const y of [-0.3, -0.02]) box(-0.1, y - 0.025, zf, 0.1, y + 0.025, zf + 0.06, STEEL);
    const jl = run(GROUP_JAW, [[-0.11, 0.15], [-0.11, -0.12], [-0.11, -0.36], [-0.2, -0.45], [-0.2, -0.68]], zfw);
    run(GROUP_JAW, [[-0.11, -0.12], [-0.3, -0.12], [-0.36, -0.18], [-0.36, -0.66]], zfw, jl.marks[1], jl.seed);
    const jr = run(GROUP_JAW, [[0.11, 0.15], [0.11, -0.2], [0.11, -0.38], [0.26, -0.53], [0.26, -0.68]], zfw);
    run(GROUP_JAW, [[0.11, -0.2], [0.24, -0.2], [0.3, -0.26], [0.44, -0.26], [0.5, -0.32], [0.5, -0.64]], zfw, jr.marks[1], jr.seed);
    run(GROUP_BUS, [[-0.6, 0.14], [-0.6, -0.3], [-0.5, -0.4], [-0.5, -0.66]], zfw, 0.52);
    run(GROUP_BUS, [[0.62, 0.14], [0.62, -0.22], [0.66, -0.26], [0.66, -0.6]], zfw, 0.62);
    chip(-0.48, -0.56, zf, 0.16, 0.08, 4);
    chip(0.44, -0.48, zf, 0.14, 0.08, 4);
    for (const x of [0.36, 0.42]) resistor(x, -0.06, zf);

    for (const s of [-1, 1]) {
      // Each eye sits in a graphite gimbal ring on brass pivots, over a fixed lower lid.
      const cx = s * EYE.x;
      ring(octagon(cx - 0.3, -0.3, cx + 0.3, 0.3, 0.1), octagon(cx - 0.23, -0.23, cx + 0.23, 0.23, 0.08), EYE.z - 0.14, EYE.z - 0.02, GRAPHITE, GRAPHITE_HI);
      box(cx - 0.24, -0.24, zf, cx + 0.24, 0.24, EYE.z - 0.13, DARK);
      for (const o of [-1, 1]) cyl([cx + o * 0.2, 0, EYE.z - 0.03], [cx + o * 0.31, 0, EYE.z - 0.03], 0.04, 0.04, 6, BRASS);
      dome([cx, EYE.y, EYE.z], LID_R, -1.75, -0.95, 3, 8, GRAPHITE);
      for (const [bx, by] of [[-0.27, -0.33], [0.27, -0.33]]) screw(cx + bx, by + 0.06, EYE.z - 0.02, 0.022);
      // The eyebrow's piston, and the ear's mount.
      cyl([s * 0.66, 0.1, 0.62], [s * 0.6, 0.27, 0.78], 0.03, 0.03, 6, BRASS);
      box(Math.min(s * 0.94, s * 1.05), -0.08, 0.02, Math.max(s * 0.94, s * 1.05), 0.12, 0.22, GRAPHITE);
      // The jaw's hinge.
      cyl([s * 0.5, JAW.y - 0.2, 0.44], [s * 0.6, JAW.y - 0.2, 0.44], 0.1, 0.1, 8, STEEL);
    }

    // Upper lip: a fixed centre plate under a small nose block; the mouth is dark behind.
    box(-0.46, -1.08, 0.34, 0.46, -0.7, 0.5, SOOT);
    slab([[0.21, -0.77], [0.21, -0.65], [0.1, -0.6], [-0.1, -0.6], [-0.21, -0.65], [-0.21, -0.77]], 0.54, 0.74, GRAPHITE, GRAPHITE_HI);
    slab([[0.1, -0.59], [0.06, -0.48], [-0.06, -0.48], [-0.1, -0.59]], 0.5, 0.72, GRAPHITE);
    onFront(-0.005, -0.77, 0.005, -0.6, 0.742, DARK);
  });

  // --- Eyes: the ball turns with the gaze; the pupil is a disc that grows and shrinks ---
  for (const side of ["L", "R"]) {
    part("eye" + side, () => {
      dome([0, 0, 0], EYE.r, -1.57, 1.57, 6, 8, EYE_WHITE);
      cyl([0, 0, 0.14], [0, 0, 0.194], IRIS_R + 0.012, IRIS_R + 0.012, 12, DARK, false, true);
      // The iris and pupil are drawn on this disc by the shader.
      const z = 0.196;
      for (let k = 0; k < 12; k++) {
        const a0 = (k / 12) * Math.PI * 2, a1 = ((k + 1) / 12) * Math.PI * 2;
        tri([0, 0, z], [IRIS_R * Math.cos(a0), IRIS_R * Math.sin(a0), z], [IRIS_R * Math.cos(a1), IRIS_R * Math.sin(a1), z], [0, 0, 1], DARK, 3);
      }
    });
    // Eyelid: a graphite dome on the eye's side-to-side axis.
    part("lid" + side, () => {
      dome([0, 0, 0], LID_R, 0, 2.3, 6, 8, GRAPHITE);
      dome([0, 0, 0], LID_R + 0.004, -0.07, 0.04, 1, 8, GRAPHITE_HI);
    });
  }

  // --- Parts built for the right-hand side, then flipped for the left ---------------------
  for (const [side, e] of [["L", 0], ["R", 1]]) {
    // Eyebrow: an angular plate with a rod down to its piston.
    part("brow" + side, () => {
      slab([[0.3, -0.035], [0.33, 0.03], [0.1, 0.1], [-0.28, 0.05], [-0.31, -0.04], [-0.22, -0.085], [0.1, -0.045]], -0.06, 0.05, GRAPHITE, GRAPHITE_HI);
      for (const x of [-0.22, 0.27]) screw(x, 0, 0.05, 0.024);
      cyl([0.2, -0.02, -0.04], [0.22, -0.22, -0.12], 0.016, 0.016, 4, STEEL, false, false);
    });
    // Lip corners: a plate hinged at its inner end.
    for (const name of ["lipU", "lipD"]) {
      part(name + side, () => {
        slab([[0, -0.07], [LIP.len - 0.05, -0.07], [LIP.len, -0.02], [LIP.len, 0.03], [LIP.len - 0.06, 0.07], [0, 0.07]], -0.1, 0.04, GRAPHITE, GRAPHITE_HI);
        cyl([0, 0, 0.04], [0, 0, 0.058], 0.032, 0.032, 6, STEEL, false, true);
      });
    }
    // Ear: a circuit-board fin on a pivot, with a meter of four LEDs up it.
    part("ear" + side, () => {
      cyl([0, 0, -0.06], [0, 0, 0.06], 0.075, 0.075, 8, GRAPHITE);
      box(0, -0.05, -0.02, 0.14, 0.05, 0.02, STEEL);
      const fin = [[0.08, -0.24], [0.27, -0.36], [0.5, 0.36], [0.43, 0.56], [0.16, 0.44]];
      slab(fin, -0.018, 0.012, PCB_EDGE, PCB, 2);
      for (let i = 0; i < 4; i++) led(0.27 + i * 0.035, 0.1 + i * 0.095, 0.012, LED_EAR + e * 4 + i);
      chip(0.28, -0.14, 0.012, 0.12, 0.07, 3);
      for (const [x, y] of [[0.19, 0.02], [0.25, 0.02]]) resistor(x, y, 0.012);
      run(GROUP_EARS, [[0.4, 0.43], [0.4, 0.2], [0.34, -0.02], [0.34, -0.24], [0.24, -0.3], [0.14, -0.22], [0.1, -0.1]], 0.016);
      box(-0.02, -0.3, -0.05, 0.08, -0.04, -0.03, RIBBON);
    });
  }
  for (const name of ["browL", "lipUL", "lipDL", "earL"]) mirror(name);

  // --- Jaw: swings on its hinge, carrying the lower lip ----------------------------------
  part("jaw", () => {
    slab([[0.21, -0.97], [0.21, -0.83], [-0.21, -0.83], [-0.21, -0.97]], 0.54, 0.74, GRAPHITE, GRAPHITE_HI);
    slab([[0.34, -1.2], [0.5, -1.02], [0.5, -0.95], [-0.5, -0.95], [-0.5, -1.02], [-0.34, -1.2]], 0.3, 0.7, GRAPHITE, GRAPHITE);
    slab(octagon(-0.17, -1.31, 0.17, -1.18, 0.04), 0.36, 0.68, GRAPHITE_HI);
    for (const s of [-1, 1]) {
      screw(s * 0.1, -1.245, 0.68, 0.026);
      box(Math.min(s * 0.48, s * 0.58), -1.02, 0.1, Math.max(s * 0.48, s * 0.58), -0.72, 0.5, GRAPHITE);
    }
    onFront(-0.005, -0.97, 0.005, -0.83, 0.742, DARK);
  });

  return { paint: new Float32Array(v), shell: new Float32Array(sh), wire: new Float32Array(wi), lamp: new Float32Array(la), slots, meshes };
}

// ---------------------------------------------------------------------------
// Shaders (GLSL ES 1.00, valid in both WebGL 1 and 2 contexts)
// ---------------------------------------------------------------------------

const paintVS = `
attribute vec3 aPos;
attribute vec3 aNrm;
attribute vec3 aCol;
attribute float aKind;
uniform mat4 uProj;
uniform mat4 uView;
uniform mat4 uModel;
uniform mat3 uRot;
varying vec3 vN;
varying vec3 vCol;
varying vec3 vObj;
varying float vKind;
void main() {
  vN = uRot * aNrm;
  vCol = aCol;
  vObj = aPos;
  vKind = aKind;
  gl_Position = uProj * uView * uModel * vec4(aPos, 1.0);
}`;

const paintFS = `
precision mediump float;
uniform float uPower;
uniform vec4 uIris; // outer ring, inner ring, pupil radius, which side (-1 left, 1 right)
varying vec3 vN;
varying vec3 vCol;
varying vec3 vObj;
varying float vKind;
float hash(vec3 p) { return fract(sin(dot(p, vec3(12.9898, 78.233, 37.719))) * 43758.5453); }
void main() {
  if (vKind > 2.5) {
    // Iris: a ring of amber segments round a second ring that is teal on its
    // outer, lower side, round a dark pupil that opens and closes.
    float r = length(vObj.xy);
    float turn = atan(vObj.y, vObj.x) / 6.2832;
    float outer = step(0.082, r) * step(r, 0.112) * step(abs(fract(turn * 16.0) - 0.5), 0.4);
    float inner = step(uIris.z + 0.012, r) * step(r, 0.072) * step(abs(fract(turn * 10.0 + 0.3) - 0.5), 0.42);
    float teal = step(0.15 * r, dot(vec2(vObj.x * uIris.w, vObj.y), vec2(0.8, -0.6)));
    vec3 amber = mix(vec3(1.0, 0.5, 0.06), vec3(1.0, 0.72, 0.2), smoothstep(-0.1, 0.1, vObj.y));
    vec3 iris = vec3(0.025) + amber * outer * uIris.x + mix(amber * 0.75, vec3(0.08, 0.92, 0.6), teal) * inner * uIris.y;
    iris = mix(iris, vec3(0.006), step(r, uIris.z));
    iris += vec3(0.5) * step(length(vObj.xy - vec2(-0.012, 0.014)), 0.006);
    gl_FragColor = vec4(iris, 1.0);
    return;
  }
  vec3 N = normalize(vN);
  vec3 L = normalize(vec3(-0.35, 0.7, 0.62));
  float lum = 0.34 + 0.8 * max(dot(N, L), 0.0);
  // Posterise to flat bands.
  lum = floor(lum * 9.0 + 0.5) / 9.0;
  vec3 col = vCol * lum * (0.96 + 0.08 * hash(floor(vObj * 30.0)));
  if (vKind > 1.5) {
    // Circuit board: a fine hatch in the solder mask, and a little glow of its own when powered.
    float hatch = step(0.5, fract((vObj.x + vObj.y) * 34.0));
    col = vCol * (0.8 + 0.12 * hatch) * (0.55 + 0.5 * lum) * (0.55 + 0.45 * uPower);
  }
  float spec = pow(max(dot(N, normalize(L + vec3(0.0, 0.0, 1.0))), 0.0), 22.0);
  col += vec3(1.0, 0.97, 0.92) * step(0.6, spec) * 0.09;
  // Warm light from the lamp behind on the left.
  col += vec3(0.16, 0.1, 0.04) * max(dot(N, normalize(vec3(-0.8, 0.35, -0.3))), 0.0);
  gl_FragColor = vec4(col, 1.0);
}`;

const wireVS = `
attribute vec3 aPos;
attribute vec4 aWire;
uniform mat4 uProj;
uniform mat4 uView;
uniform mat4 uModel;
uniform vec4 uGroup[${GROUPS}];
varying float vPhase;
varying float vLevel;
varying float vShare;
varying float vAcross;
varying float vSeed;
void main() {
  vec4 g = uGroup[int(aWire.z + 0.5)];
  vSeed = aWire.w;
  vPhase = aWire.x * g.y - g.x + aWire.w * 13.0 + 70.0;
  vLevel = g.z;
  vShare = g.w;
  vAcross = aWire.y;
  gl_Position = uProj * uView * uModel * vec4(aPos, 1.0);
}`;

const wireFS = `
precision mediump float;
uniform vec3 uCopper;
uniform vec3 uSignal;
uniform float uBurst;
varying float vPhase;
varying float vLevel;
varying float vShare;
varying float vAcross;
varying float vSeed;
float hash(float n) { return fract(sin(n * 91.345 + 7.1) * 4745.5453); }
void main() {
  float a = abs(vAcross);
  float core = smoothstep(0.42, 0.24, a);
  // A pulse is brightest at its head and trails off behind it; only some are lit.
  float f = fract(vPhase);
  float lit = step(1.0 - vShare, hash(floor(vPhase) + vSeed * 57.0));
  float pulse = pow(f, 4.0) * lit;
  float glow = vLevel * (pulse * 1.8 + 0.2) + uBurst * 0.7 * vLevel;
  float halo = (1.0 - a) * (1.0 - a);
  vec3 col = uCopper * core + uSignal * glow * (core * 1.2 + halo * 0.8) + vec3(1.0) * core * pulse * pulse * vLevel * 0.5;
  gl_FragColor = vec4(col, core);
}`;

const lampVS = `
attribute vec3 aPos;
attribute vec3 aLoc;
attribute vec2 aLvl;
uniform mat4 uProj;
uniform mat4 uView;
uniform mat4 uModel;
varying vec3 vLoc;
varying vec2 vLvl;
void main() {
  vLoc = aLoc;
  vLvl = aLvl;
  gl_Position = uProj * uView * uModel * vec4(aPos, 1.0);
}`;

const lampFS = `
precision mediump float;
varying vec3 vLoc;
varying vec2 vLvl;
void main() {
  float l = vLvl.x;
  vec3 hue = vLvl.y < 0.5 ? vec3(0.25, 1.0, 0.2) : vLvl.y < 1.5 ? vec3(1.0, 0.55, 0.08) : vLvl.y < 2.5 ? vec3(1.0, 0.12, 0.08) : vec3(0.1, 0.9, 0.62);
  float d = abs(vLoc.y) + max(abs(vLoc.x) - vLoc.z, 0.0);
  float core = smoothstep(1.25, 0.8, d);
  float halo = exp(-max(d - 0.8, 0.0) * 1.2) * smoothstep(${MARGIN.toFixed(1)}, ${(MARGIN - 1.5).toFixed(1)}, max(abs(vLoc.y), abs(vLoc.x) - vLoc.z));
  vec3 col = hue * l * (core + 0.5 * l * halo) + vec3(1.0, 1.0, 0.9) * core * 0.2 * l * l;
  gl_FragColor = vec4(col, 0.0);
}`;

const shellVS = `
attribute vec3 aPos;
attribute vec3 aNrm;
attribute vec4 aEdge;
uniform mat4 uProj;
uniform mat4 uView;
uniform mat4 uModel;
uniform mat3 uRot;
varying vec3 vN;
varying vec3 vObj;
varying vec4 vEdge;
void main() {
  vN = uRot * aNrm;
  vObj = aNrm;
  vEdge = aEdge;
  gl_Position = uProj * uView * uModel * vec4(aPos, 1.0);
}`;

// Smoky polycarbonate: nearly clear where you look straight through a facet,
// darker and warm-tinted where it turns away. Each facet catches the light a
// little differently, and its edges show as fine pale lines.
const shellFS = `
precision mediump float;
varying vec3 vN;
varying vec3 vObj;
varying vec4 vEdge;
void main() {
  vec3 N = normalize(vN);
  if (N.z < 0.0) N = -N;
  float facing = N.z;
  float tone = fract(sin(dot(vObj, vec3(12.3, 7.1, 3.3))) * 43.7);
  float a = mix(0.36, 0.03 + 0.07 * tone, facing);
  vec3 tint = mix(vec3(0.6, 0.48, 0.4), vec3(0.56, 0.53, 0.7), facing);
  float sheen = pow(max(dot(N, normalize(vec3(-0.32, 0.55, 0.77))), 0.0), 12.0) * 0.22;
  float d = min(min(vEdge.x, vEdge.z - vEdge.x), min(vEdge.y, vEdge.w - vEdge.y));
  float line = smoothstep(0.018, 0.006, d) * 0.2;
  vec3 col = tint * a * 0.9 + vec3(0.9, 0.86, 1.0) * sheen + vec3(0.85, 0.78, 0.9) * line;
  gl_FragColor = vec4(col, a * 0.8 + sheen * 0.4 + line * 0.3);
}`;

const backdropVS = `
attribute vec2 aPos;
varying vec2 vP;
void main() {
  vP = aPos;
  gl_Position = vec4(aPos, 0.0, 1.0);
}`;

// A dark workshop: a warm desk lamp over drawers on the left, and a scope on a
// bench to the right.
const backdropFS = `
precision mediump float;
uniform float uTime;
uniform float uPlain;
varying vec2 vP;
void main() {
  vec2 uv = vP * 0.5 + 0.5;
  vec3 col = vec3(0.03, 0.032, 0.036) * (1.0 - 0.3 * dot(vP, vP));
  if (uPlain < 0.5) {
    vec2 l = uv - vec2(0.1, 0.84);
    float depth = max(-l.y - 0.03, 0.0);
    float cw = 0.07 + depth * 0.55;
    col += vec3(0.95, 0.6, 0.2) * smoothstep(cw, cw * 0.4, abs(l.x)) * step(0.0001, depth) * 0.1 * exp(-depth * 2.2);
    col = mix(col, vec3(0.05, 0.055, 0.065), step(abs(l.x), 0.085 - l.y * 0.9) * step(-0.03, l.y) * step(l.y, 0.05));
    col = mix(col, vec3(0.95, 0.62, 0.22), step(abs(l.x), 0.07) * step(abs(l.y + 0.036), 0.008));
    float chest = step(uv.x, 0.2) * step(uv.y, 0.34);
    col = mix(col, vec3(0.03, 0.033, 0.042), chest);
    col = mix(col, vec3(0.05, 0.053, 0.062), chest * step(abs(uv.x - 0.1), 0.035) * step(abs(fract(uv.y * 11.0) - 0.5), 0.07));
    col = mix(col, vec3(0.03, 0.03, 0.033), step(0.76, uv.x) * step(uv.y, 0.3));
    vec2 s = (uv - vec2(0.86, 0.34)) / vec2(0.12, 0.12);
    if (s.x > -0.15 && s.x < 1.15 && s.y > -0.5 && s.y < 1.15) col = vec3(0.07, 0.07, 0.065);
    if (s.x > 0.0 && s.x < 1.0 && s.y > 0.0 && s.y < 1.0) {
      float wave = 0.5 + 0.3 * sin(s.x * 17.0 + uTime * 2.2) * sin(s.x * 2.9 + uTime * 0.6);
      col = vec3(0.01, 0.05, 0.03) + vec3(0.15, 0.55, 0.2) * smoothstep(0.1, 0.0, abs(s.y - wave));
    }
  }
  gl_FragColor = vec4(col, 1.0);
}`;

function compile(gl, type, src) {
  const sh = gl.createShader(type);
  gl.shaderSource(sh, src);
  gl.compileShader(sh);
  if (!gl.getShaderParameter(sh, gl.COMPILE_STATUS)) {
    const log = gl.getShaderInfoLog(sh);
    gl.deleteShader(sh);
    throw new Error("trace head shader: " + log);
  }
  return sh;
}
function link(gl, vs, fs) {
  const p = gl.createProgram();
  gl.attachShader(p, compile(gl, gl.VERTEX_SHADER, vs));
  gl.attachShader(p, compile(gl, gl.FRAGMENT_SHADER, fs));
  gl.linkProgram(p);
  if (!gl.getProgramParameter(p, gl.LINK_STATUS)) throw new Error("trace head program: " + gl.getProgramInfoLog(p));
  return p;
}
const uniforms = (gl, prog, names) => Object.fromEntries(names.map((n) => [n, gl.getUniformLocation(prog, n)]));

// Brightness and colour of every lamp slot this frame, from the rig's channels.
function slotLevels(ch, level, hue) {
  for (let i = 0; i < LED_COUNT; i++) {
    level[i] = ch.led[i];
    hue[i] = ch.ledHue[i];
  }
}

// ---------------------------------------------------------------------------
// WebGL renderer (shares the avatar canvas's context with the other heads, so
// it sets every piece of GL state it relies on and leaves none enabled)
// ---------------------------------------------------------------------------

const PAINT_ORDER = ["body", "head", "eyeL", "eyeR", "lidL", "lidR", "browL", "browR", "jaw", "lipUL", "lipUR", "lipDL", "lipDR", "earL", "earR"];
const WIRE_ORDER = ["body", "head", "earL", "earR"];
const LAMP_ORDER = ["body", "head", "earL", "earR"];
const SHELL_ORDER = ["body", "head"];

export class TraceHeadRenderer {
  constructor(canvas, gl) {
    this.canvas = canvas;
    this.gl = gl;
    this.sim = createTraceSim();

    this.paintProg = link(gl, paintVS, paintFS);
    this.paintU = uniforms(gl, this.paintProg, ["uProj", "uView", "uModel", "uRot", "uPower", "uIris"]);
    this.paintA = ["aPos", "aNrm", "aCol", "aKind"].map((n) => gl.getAttribLocation(this.paintProg, n));
    this.wireProg = link(gl, wireVS, wireFS);
    this.wireU = uniforms(gl, this.wireProg, ["uProj", "uView", "uModel", "uGroup", "uCopper", "uSignal", "uBurst"]);
    this.wireA = ["aPos", "aWire"].map((n) => gl.getAttribLocation(this.wireProg, n));
    this.lampProg = link(gl, lampVS, lampFS);
    this.lampU = uniforms(gl, this.lampProg, ["uProj", "uView", "uModel"]);
    this.lampA = ["aPos", "aLoc", "aLvl"].map((n) => gl.getAttribLocation(this.lampProg, n));
    this.shellProg = link(gl, shellVS, shellFS);
    this.shellU = uniforms(gl, this.shellProg, ["uProj", "uView", "uModel", "uRot"]);
    this.shellA = ["aPos", "aNrm", "aEdge"].map((n) => gl.getAttribLocation(this.shellProg, n));
    this.backdropProg = link(gl, backdropVS, backdropFS);
    this.backdropU = uniforms(gl, this.backdropProg, ["uTime", "uPlain"]);
    this.backdropA = gl.getAttribLocation(this.backdropProg, "aPos");

    const mesh = buildTrace();
    this.mesh = mesh;
    const buffer = (data, usage = gl.STATIC_DRAW) => {
      const b = gl.createBuffer();
      gl.bindBuffer(gl.ARRAY_BUFFER, b);
      gl.bufferData(gl.ARRAY_BUFFER, data, usage);
      return b;
    };
    this.paintBuf = buffer(mesh.paint);
    this.shellBuf = buffer(mesh.shell);
    this.wireBuf = buffer(mesh.wire);
    this.lampBuf = buffer(mesh.lamp);
    // [level, colour] for each of a lamp's six vertices, rewritten every frame.
    this.levels = new Float32Array(mesh.slots.length * 12);
    this.levelBuf = buffer(this.levels, gl.DYNAMIC_DRAW);
    this.slotLevel = new Float32Array(LED_COUNT);
    this.slotHue = new Float32Array(LED_COUNT);
    this.quadBuf = buffer(new Float32Array([-1, -1, 1, -1, 1, 1, -1, -1, 1, 1, -1, 1]));
  }

  render(state) {
    const gl = this.gl;
    const compact = !!state.compact;
    // Thumbnails share this renderer, so only the full-size head has weight.
    const ch = traceChannels(state, compact ? null : this.sim);
    const m = partMatrices(ch);
    const view = compact ? VIEW_COMPACT : VIEW_FULL;
    const power = compact ? 1 : this.sim.power;

    gl.viewport(0, 0, this.canvas.width, this.canvas.height);
    gl.disable(gl.BLEND);
    gl.disable(gl.CULL_FACE);
    gl.depthMask(true);
    gl.clearColor(0, 0, 0, 1);
    gl.clear(gl.COLOR_BUFFER_BIT | gl.DEPTH_BUFFER_BIT);

    // Backdrop, behind everything.
    gl.disable(gl.DEPTH_TEST);
    gl.useProgram(this.backdropProg);
    gl.uniform1f(this.backdropU.uTime, state.t || 0);
    gl.uniform1f(this.backdropU.uPlain, compact ? 1 : 0);
    gl.bindBuffer(gl.ARRAY_BUFFER, this.quadBuf);
    gl.enableVertexAttribArray(this.backdropA);
    gl.vertexAttribPointer(this.backdropA, 2, gl.FLOAT, false, 0, 0);
    gl.drawArrays(gl.TRIANGLES, 0, 6);
    gl.disableVertexAttribArray(this.backdropA);

    gl.enable(gl.DEPTH_TEST);
    gl.depthFunc(gl.LEQUAL);
    const bind = (locs, sizes, stride) => {
      let offset = 0;
      locs.forEach((loc, i) => {
        if (loc >= 0) {
          gl.enableVertexAttribArray(loc);
          gl.vertexAttribPointer(loc, sizes[i], gl.FLOAT, false, stride * 4, offset);
        }
        offset += sizes[i] * 4;
      });
    };
    const release = (locs) => {
      for (const loc of locs) if (loc >= 0) gl.disableVertexAttribArray(loc);
    };
    // Draw each named part of one mesh with its own matrix.
    const draw = (order, parts, U, withRot, before) => {
      for (const name of order) {
        const p = parts[name];
        if (!p || !p.count) continue;
        if (before) before(name);
        gl.uniformMatrix4fv(U.uModel, false, m[name]);
        if (withRot) gl.uniformMatrix3fv(U.uRot, false, mat3of(m[name]));
        gl.drawArrays(gl.TRIANGLES, p.start, p.count);
      }
    };
    const meshes = this.mesh.meshes;

    // Painted parts.
    gl.useProgram(this.paintProg);
    gl.uniformMatrix4fv(this.paintU.uProj, false, PROJ);
    gl.uniformMatrix4fv(this.paintU.uView, false, view);
    gl.uniform1f(this.paintU.uPower, power);
    gl.bindBuffer(gl.ARRAY_BUFFER, this.paintBuf);
    bind(this.paintA, [3, 3, 3, 1], STRIDE);
    draw(PAINT_ORDER, meshes.paint, this.paintU, true, (name) => {
      const e = name === "eyeL" ? 0 : name === "eyeR" ? 1 : -1;
      if (e >= 0) gl.uniform4f(this.paintU.uIris, ch.iris.outer, ch.iris.inner, PUPIL_R * ch.eyes[e].aperture, e ? 1 : -1);
    });
    release(this.paintA);

    // Traces: opaque copper down the middle, with the signal's glow added round it.
    gl.enable(gl.BLEND);
    gl.blendFunc(gl.ONE, gl.ONE_MINUS_SRC_ALPHA);
    gl.depthMask(false);
    gl.useProgram(this.wireProg);
    gl.uniformMatrix4fv(this.wireU.uProj, false, PROJ);
    gl.uniformMatrix4fv(this.wireU.uView, false, view);
    gl.uniform4fv(this.wireU.uGroup, ch.circuit);
    gl.uniform3fv(this.wireU.uCopper, COPPER);
    gl.uniform3fv(this.wireU.uSignal, SIGNAL);
    gl.uniform1f(this.wireU.uBurst, ch.burst);
    gl.bindBuffer(gl.ARRAY_BUFFER, this.wireBuf);
    bind(this.wireA, [3, 4], WIRE_STRIDE);
    draw(WIRE_ORDER, meshes.wire, this.wireU, false);
    release(this.wireA);

    // LEDs and iris rings, added on top.
    slotLevels(ch, this.slotLevel, this.slotHue);
    const slots = this.mesh.slots;
    for (let i = 0; i < slots.length; i++) {
      const l = this.slotLevel[slots[i]], h = this.slotHue[slots[i]];
      for (let k = 0; k < 6; k++) {
        this.levels[i * 12 + k * 2] = l;
        this.levels[i * 12 + k * 2 + 1] = h;
      }
    }
    gl.blendFunc(gl.ONE, gl.ONE);
    gl.useProgram(this.lampProg);
    gl.uniformMatrix4fv(this.lampU.uProj, false, PROJ);
    gl.uniformMatrix4fv(this.lampU.uView, false, view);
    gl.bindBuffer(gl.ARRAY_BUFFER, this.lampBuf);
    bind(this.lampA.slice(0, 2), [3, 3], LAMP_STRIDE);
    gl.bindBuffer(gl.ARRAY_BUFFER, this.levelBuf);
    gl.bufferData(gl.ARRAY_BUFFER, this.levels, gl.DYNAMIC_DRAW);
    bind(this.lampA.slice(2), [2], 2);
    draw(LAMP_ORDER, meshes.lamp, this.lampU, false);
    release(this.lampA);

    // The shell, over everything inside it.
    gl.blendFunc(gl.ONE, gl.ONE_MINUS_SRC_ALPHA);
    gl.useProgram(this.shellProg);
    gl.uniformMatrix4fv(this.shellU.uProj, false, PROJ);
    gl.uniformMatrix4fv(this.shellU.uView, false, view);
    gl.bindBuffer(gl.ARRAY_BUFFER, this.shellBuf);
    bind(this.shellA, [3, 3, 4], SHELL_STRIDE);
    draw(SHELL_ORDER, meshes.shell, this.shellU, true);
    release(this.shellA);

    gl.depthMask(true);
    gl.disable(gl.BLEND);
    gl.disable(gl.DEPTH_TEST);
  }
}

// ---------------------------------------------------------------------------
// Canvas2D fallback: the same head seen flat from the front, with the same
// channels moving the eyes, brows, jaw, lips and ears. The traces are drawn as
// plain copper lines, brighter in whichever groups are active.
// ---------------------------------------------------------------------------

let fallbackSim = null;
let fallbackWires = null;
const LED_AT = [];

export function drawTraceHead2D(ctx, w, h, state) {
  const compact = !!state.compact;
  if (!fallbackSim) fallbackSim = createTraceSim();
  if (!fallbackWires) {
    // Keep each trace segment's ends and group from the real mesh.
    const mesh = buildTrace(), head = mesh.meshes.wire.head, wires = [];
    for (let i = head.start; i < head.start + head.count; i += 6) {
      const a = i * WIRE_STRIDE, b = (i + 2) * WIRE_STRIDE, c = (i + 5) * WIRE_STRIDE;
      wires.push([0.5 * (mesh.wire[a] + mesh.wire[c]), 0.5 * (mesh.wire[a + 1] + mesh.wire[c + 1]), 0.5 * (mesh.wire[b] + mesh.wire[a + WIRE_STRIDE]), 0.5 * (mesh.wire[b + 1] + mesh.wire[a + WIRE_STRIDE + 1]), mesh.wire[a + 5]]);
    }
    fallbackWires = wires;
  }
  const ch = traceChannels(state, compact ? null : fallbackSim);
  const u = w / (compact ? 3.2 : 3.7); // one model unit, in pixels
  const css = (c, k = 1) => `rgb(${c.map((x) => Math.round(255 * Math.min(1, x * k))).join(",")})`;
  ctx.save();
  ctx.fillStyle = "#07080a";
  ctx.fillRect(0, 0, w, h);
  ctx.translate(w / 2, h / 2 - (compact ? 0 : VIEW_Y * u));
  ctx.scale(u, -u);
  const rect = (x0, y0, x1, y1, col, k) => {
    ctx.fillStyle = css(col, k);
    ctx.fillRect(x0, y0, x1 - x0, y1 - y0);
  };
  const poly = (pts, col, k, alpha = 1) => {
    ctx.globalAlpha = alpha;
    ctx.fillStyle = css(col, k);
    ctx.beginPath();
    pts.forEach((p, i) => (i ? ctx.lineTo(p[0], p[1]) : ctx.moveTo(p[0], p[1])));
    ctx.closePath();
    ctx.fill();
    ctx.globalAlpha = 1;
  };
  const outline = (rings) => [...rings.map(([y, hw]) => [hw, y]), ...rings.slice().reverse().map(([y, hw]) => [-hw, y])];
  // Neck and shoulders.
  rect(-0.3, -2, 0.3, -1.3, GRAPHITE);
  rect(-0.09, -2, 0.09, -1.3, RIBBON);
  rect(...BOARD_TORSO.slice(0, 4), PCB);
  poly(outline(SHOULDERS), [0.5, 0.48, 0.6], 1, 0.22);
  // The head swings on the neck and slides a little as it turns.
  ctx.translate(PIVOT[0], PIVOT[1]);
  ctx.rotate(ch.head.roll);
  ctx.translate(-PIVOT[0] + ch.head.yaw * 0.4, -PIVOT[1] - ch.head.pitch * 0.25);
  for (const b of [BOARD_FACE, BOARD_A, BOARD_B, BOARD_C]) rect(b[0], b[1], b[2], b[3], PCB, b === BOARD_FACE ? 0.7 : 1);
  ctx.lineWidth = 0.012;
  for (const [x0, y0, x1, y1, g] of fallbackWires) {
    const level = Math.min(1, ch.circuit[g * 4 + 2]);
    ctx.strokeStyle = css(COPPER.map((c, i) => c + (SIGNAL[i] - c) * level), 0.7 + 0.3 * level);
    ctx.beginPath();
    ctx.moveTo(x0, y0);
    ctx.lineTo(x1, y1);
    ctx.stroke();
  }
  rect(-0.17, 0.615, 0.17, 0.765, CHIP);
  rect(-0.15, 0.29, 0.15, 0.41, CHIP);
  for (let i = 0; i < 4; i++) rect(-0.37 + i * 0.2, 1.005, -0.23 + i * 0.2, 1.085, CHIP);
  // Ears.
  for (let e = 0; e < 2; e++) {
    const s = e ? 1 : -1, ear = ch.ears[e];
    ctx.save();
    ctx.translate(s * (EAR.x + ear.extend), EAR.y);
    ctx.rotate(s * ear.tilt);
    ctx.scale(s, 1);
    poly([[0.08, -0.24], [0.27, -0.36], [0.5, 0.36], [0.43, 0.56], [0.16, 0.44]], PCB);
    for (let i = 0; i < 4; i++) rect(0.25 + i * 0.035, 0.08 + i * 0.095, 0.29 + i * 0.035, 0.12 + i * 0.095, [0.25, 1, 0.2], 0.15 + 0.85 * Math.min(1, ch.led[LED_EAR + e * 4 + i]));
    ctx.restore();
  }
  // Eyes, lids and brows.
  for (let e = 0; e < 2; e++) {
    const s = e ? 1 : -1, eye = ch.eyes[e], brow = ch.brows[e], cx = s * EYE.x;
    poly(octagon(cx - 0.3, -0.3, cx + 0.3, 0.3, 0.1), GRAPHITE);
    ctx.save();
    ctx.beginPath();
    ctx.arc(cx, EYE.y, EYE.r, 0, Math.PI * 2);
    ctx.fillStyle = css(EYE_WHITE);
    ctx.fill();
    ctx.clip();
    const px = cx + 0.07 * eye.gazeX, py = EYE.y + 0.06 * eye.gazeY;
    for (const [r, col] of [[0.115, DARK], [0.1, [1, 0.55, 0.08].map((c) => c * ch.iris.outer)], [0.075, DARK], [0.066, [0.1, 0.9, 0.62].map((c) => c * ch.iris.inner)], [PUPIL_R * eye.aperture, SOOT]]) {
      ctx.beginPath();
      ctx.arc(px, py, r, 0, Math.PI * 2);
      ctx.fillStyle = css(col);
      ctx.fill();
    }
    rect(cx - 0.3, EYE.y + Math.sin(((-50 + 100 * eye.lid) * Math.PI) / 180) * LID_R, cx + 0.3, 0.3, GRAPHITE);
    ctx.restore();
    ctx.save();
    ctx.translate(s * BROW.x, BROW.y + 0.13 * brow.raise);
    ctx.rotate(s * (BROW.rest + 0.5 * brow.tilt));
    rect(-0.27, -0.05, 0.27, 0.05, GRAPHITE_HI);
    ctx.restore();
  }
  // Mouth: the jaw drops, and the corner plates tilt.
  const mo = ch.mouth, drop = 0.2 * mo.jaw;
  rect(-0.4, -1.0 - drop, 0.4, -0.72, SOOT);
  rect(-0.21, -0.78, 0.21, -0.64, GRAPHITE_HI);
  poly([[0.34, -1.2 - drop], [0.46, -1.0 - drop], [0.46, -0.92 - drop], [-0.46, -0.92 - drop], [-0.46, -1.0 - drop], [-0.34, -1.2 - drop]], GRAPHITE);
  rect(-0.21, -0.94 - drop, 0.21, -0.8 - drop, GRAPHITE_HI);
  for (let e = 0; e < 2; e++) {
    const s = e ? 1 : -1, corner = e ? mo.cornerR : mo.cornerL, flat = 1 - 0.6 * mo.press;
    for (const [y, rest] of [[LIP.upper, -LIP.rest], [LIP.lower - drop, LIP.rest]]) {
      ctx.save();
      ctx.translate(s * LIP.x, y);
      ctx.rotate(s * (rest * flat + 0.4 * corner));
      ctx.scale(s, 1);
      rect(0, -0.055, LIP.len, 0.055, GRAPHITE);
      ctx.restore();
    }
  }
  poly(outline(SKULL), [0.5, 0.48, 0.6], 1, 0.14);
  ctx.restore();
}
