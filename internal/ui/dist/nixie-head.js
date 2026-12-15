// "nixie" avatar head: an ivory electromechanical head hanging from an
// overhead rod, with vacuum-tube eyes under servo eyelids, a segmented
// vacuum-display mouth and two ear modules on pivots.
//
// It is real 3D geometry built here in code, in separately moving parts: the
// rod, the head on its joint, each eyelid, each eye's electrode cage and each
// ear. nixie-rig.js decides where every part is each frame; this file only
// draws them.
//
// avatar_config {"nixieTheme": "amber" | "green" | "cyan" | "purple" |
// "crimson" | "greyscale"} picks the colour everything glows in; "greyscale"
// also drains the colour from the casing and the room.
//
// Three passes: the painted parts (flat shaded, posterised), then the glowing
// electrodes (added on top, each with its own brightness), then the glass.
//
//   NixieHeadRenderer  draws into the shared avatar WebGL context
//   drawNixieHead2D    flat Canvas2D stand-in for when WebGL is unavailable

import { MOUTH_SEGS, PUPIL_COUNT, createNixieSim, nixieChannels } from "./nixie-rig.js";
import { phosphorThemeId } from "./phosphor-themes.js";

export const NIXIE_COMPACT_RES = 128; // thumbnails and the collapsed TV

// ---------------------------------------------------------------------------
// Palette
// ---------------------------------------------------------------------------

const IVORY = [0.8, 0.75, 0.64];
const IVORY_HI = [0.9, 0.86, 0.76];
const IVORY_LO = [0.62, 0.58, 0.49];
const GRAPHITE = [0.14, 0.145, 0.15];
const DARK = [0.05, 0.05, 0.055];
const SOOT = [0.03, 0.022, 0.016];
const STEEL = [0.46, 0.46, 0.44];
const COPPER = [0.66, 0.3, 0.14];
const BRASS = [0.58, 0.44, 0.2];
const LAMP = [1, 1, 1]; // a lit surface: its colour is only how bright it is

// Per-theme colours: the glow of an electrode, the white heat at its core, and
// the tint the glass picks up. `sat` 0 turns the whole picture grey.
const PALETTES = {
  amber: { glow: [1.0, 0.42, 0.05], hot: [1.0, 0.86, 0.6], tint: [0.55, 0.42, 0.3], sat: 1 },
  green: { glow: [0.16, 1.0, 0.3], hot: [0.78, 1.0, 0.82], tint: [0.3, 0.5, 0.36], sat: 1 },
  cyan: { glow: [0.08, 0.72, 1.0], hot: [0.76, 0.95, 1.0], tint: [0.3, 0.45, 0.55], sat: 1 },
  purple: { glow: [0.7, 0.38, 1.0], hot: [0.92, 0.82, 1.0], tint: [0.42, 0.32, 0.55], sat: 1 },
  crimson: { glow: [1.0, 0.17, 0.2], hot: [1.0, 0.72, 0.66], tint: [0.55, 0.3, 0.3], sat: 1 },
  greyscale: { glow: [0.8, 0.82, 0.8], hot: [1.0, 1.0, 1.0], tint: [0.45, 0.45, 0.45], sat: 0 },
};
const paletteFor = (state) => PALETTES[phosphorThemeId(state.avatarConfig, "nixie")] || PALETTES.amber;

// ---------------------------------------------------------------------------
// Layout. Units: the head is about 2.6 wide; +x right, +y up, +z toward the
// viewer. The origin is the joint the head hangs from.
// ---------------------------------------------------------------------------

const ZF = 0.58, ZB = -0.72; // front and back of the casing
// Front outline of the casing, counter-clockwise from the bottom right.
const CASING = [[0.66, -2.3], [0.84, -2.12], [1.3, -0.5], [1.14, -0.25], [-1.14, -0.25], [-1.3, -0.5], [-0.84, -2.12], [-0.66, -2.3]];
const EYE = { x: 0.47, y: -1.03, z: ZF + 0.01, r: 0.29 };
const LID_R = 0.325;
const LID_SPAN = (140 * Math.PI) / 180; // how far round the eye a lid reaches
const PUPIL_Z = 0.17; // the pupil electrodes sit this far in front of the eye's centre
const PUPIL_HALF = 0.105;
const PUPIL_CUT = 0.052; // how much of each corner of the ring is cut off
const MOUTH = { y: -1.83, dx: 0.145, dy: 0.065, z: ZF + 0.022 };
const EAR = { x: 1.15, y: -1.0, z: -0.08 }; // ear pivots, either side
const VIEW_Y = 1.28; // the camera looks at the middle of the head

// ---------------------------------------------------------------------------
// Matrices (column-major, as WebGL expects)
// ---------------------------------------------------------------------------

function perspective(fovY, near, far) {
  const f = 1 / Math.tan(fovY / 2);
  return new Float32Array([f, 0, 0, 0, 0, f, 0, 0, 0, 0, (far + near) / (near - far), -1, 0, 0, (2 * far * near) / (near - far), 0]);
}
const trans = (x, y, z) => new Float32Array([1, 0, 0, 0, 0, 1, 0, 0, 0, 0, 1, 0, x, y, z, 1]);
const scaling = (x, y, z) => new Float32Array([x, 0, 0, 0, 0, y, 0, 0, 0, 0, z, 0, 0, 0, 0, 1]);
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
const VIEW_FULL = trans(0, VIEW_Y, -10.0);
const VIEW_COMPACT = trans(0, VIEW_Y + 0.02, -9.3);

// Where every moving part is, from the rig's channels.
function partMatrices(ch) {
  const h = ch.head;
  const lift = trans(0, h.lift, 0);
  const head = chain(lift, rotY(h.yaw), rotX(h.pitch), rotZ(h.roll));
  const m = { mount: lift, head };
  for (let e = 0; e < 2; e++) {
    const s = e ? 1 : -1, side = e ? "R" : "L", eye = ch.eyes[e], ear = ch.ears[e];
    const at = mul(head, trans(s * EYE.x, EYE.y, EYE.z));
    const lidAngle = ((-58 + 135 * eye.lid) * Math.PI) / 180; // how high the lid's edge is lifted
    m["lid" + side] = chain(at, rotZ(s * eye.slant), rotX(-lidAngle));
    const look = chain(at, rotY(0.5 * eye.gazeX), rotX(-0.45 * eye.gazeY));
    m["eye" + side] = look;
    m["pupil" + side] = chain(look, trans(0, 0, PUPIL_Z), scaling(eye.scale, eye.scale, 1));
    m["ear" + side] = chain(head, trans(s * EAR.x, EAR.y, EAR.z), rotY(-s * ear.swivel), rotZ(s * ear.tilt), trans(s * ear.extend, 0, 0));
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
// A rectangle with half-round ends, counter-clockwise from the bottom right.
function stadium(cx, cy, halfW, halfH, arc = 6) {
  const pts = [];
  for (const s of [1, -1]) {
    for (let k = 0; k <= arc; k++) {
      const a = (s > 0 ? -0.5 : 0.5) * Math.PI + (k / arc) * Math.PI;
      pts.push([cx + s * (halfW - halfH) + halfH * Math.cos(a), cy + halfH * Math.sin(a)]);
    }
  }
  return pts;
}
// A convex outline moved inward by `d`.
function inset(outline, d) {
  const n = outline.length, out = [];
  for (let i = 0; i < n; i++) {
    const p = outline[(i + n - 1) % n], q = outline[i], r = outline[(i + 1) % n];
    const l1 = Math.hypot(q[0] - p[0], q[1] - p[1]) || 1, l2 = Math.hypot(r[0] - q[0], r[1] - q[1]) || 1;
    const n1 = [(q[1] - p[1]) / l1, -(q[0] - p[0]) / l1], n2 = [(r[1] - q[1]) / l2, -(r[0] - q[0]) / l2];
    const k = d / (1 + n1[0] * n2[0] + n1[1] * n2[1]);
    out.push([q[0] - k * (n1[0] + n2[0]), q[1] - k * (n1[1] + n2[1])]);
  }
  return out;
}

// Painted parts: [position 3, normal 3, colour 3, kind 1] per vertex. Kind 0 is
// a painted surface and 1 a lit one. Glass: [position 3, normal 3].
const STRIDE = 10, GLASS_STRIDE = 6;
// Electrodes: one quad each, [position 3, across 2, half length 1] per vertex,
// measured in electrode half-thicknesses; a half length below zero is a soft
// round glow instead. `slot` picks its brightness each frame.
const GLOW_STRIDE = 6;
const MARGIN = 4.5; // how far a quad reaches past its electrode, for the halo

const SLOT_MOUTH = 0;
const SLOT_PUPIL = MOUTH_SEGS.length; // then the other eye's
const SLOT_EYE_GLOW = SLOT_PUPIL + 2 * PUPIL_COUNT;
const SLOT_EYE_MESH = SLOT_EYE_GLOW + 1;
const SLOT_EAR = SLOT_EYE_MESH + 1; // then the other ear's
const SLOTS = SLOT_EAR + 2;

function buildNixie() {
  const v = [], g = [], e = [], slots = [];
  const parts = {}, glassParts = {}, glowParts = {};
  // Everything `build` adds becomes the part `name` in each of the three meshes.
  const part = (name, build) => {
    const at = [v.length / STRIDE, g.length / GLASS_STRIDE, e.length / GLOW_STRIDE];
    build();
    parts[name] = { start: at[0], count: v.length / STRIDE - at[0] };
    glassParts[name] = { start: at[1], count: g.length / GLASS_STRIDE - at[1] };
    glowParts[name] = { start: at[2], count: e.length / GLOW_STRIDE - at[2] };
  };
  // Flip a part left to right (the ears are built pointing right).
  const mirror = (name) => {
    for (const [arr, stride, p] of [[v, STRIDE, parts[name]], [g, GLASS_STRIDE, glassParts[name]], [e, GLOW_STRIDE, glowParts[name]]]) {
      for (let i = p.start; i < p.start + p.count; i++) {
        arr[i * stride] *= -1;
        if (stride !== GLOW_STRIDE) arr[i * stride + 3] *= -1;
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
  // A planar quad whose normal is turned to agree with `toward`.
  const flat = (a, b, c, d, toward, col, kind = 0) => {
    let n = unit(cross(sub(b, a), sub(d, a)));
    if (n[0] * toward[0] + n[1] * toward[1] + n[2] * toward[2] < 0) n = [-n[0], -n[1], -n[2]];
    quad(a, b, c, d, n, col, kind);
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
  // Walls between two outlines of the same length at different depths.
  const loft = (o0, z0, o1, z1, col) => {
    const n = o0.length;
    let mx = 0, my = 0;
    for (const p of o0) {
      mx += p[0] / n;
      my += p[1] / n;
    }
    for (let i = 0; i < n; i++) {
      const j = (i + 1) % n;
      const a = [o0[i][0], o0[i][1], z0], b = [o0[j][0], o0[j][1], z0], c = [o1[j][0], o1[j][1], z1], d = [o1[i][0], o1[i][1], z1];
      flat(a, b, c, d, [0.5 * (a[0] + b[0]) - mx, 0.5 * (a[1] + b[1]) - my, (z1 - z0) * 4 * (Math.abs(o0[i][0] - o1[i][0]) + Math.abs(o0[i][1] - o1[i][1]) > 1e-6 ? 1 : 0)], col);
    }
  };
  const walls = (outline, z0, z1, col) => loft(outline, z0, outline, z1, col);
  // A cap across a convex outline (a fan from its first vertex).
  const cap = (outline, z, n, col, kind = 0) => {
    for (let i = 1; i < outline.length - 1; i++) tri([outline[0][0], outline[0][1], z], [outline[i][0], outline[i][1], z], [outline[i + 1][0], outline[i + 1][1], z], n, col, kind);
  };
  // The flat ring between two outlines of the same length.
  const band = (outer, inner, z, col) => {
    const n = outer.length;
    for (let i = 0; i < n; i++) {
      const j = (i + 1) % n;
      quad([outer[i][0], outer[i][1], z], [outer[j][0], outer[j][1], z], [inner[j][0], inner[j][1], z], [inner[i][0], inner[i][1], z], [0, 0, 1], col);
    }
  };
  // A raised frame: `outer` and `inner` outlines standing from z0 up to z1.
  const frame = (outer, inner, z0, z1, col, top) => {
    walls(outer, z0, z1, col);
    band(outer, inner, z1, top);
    loft(inner, z1, inner, z0, IVORY_LO);
  };
  // A cylinder or cone from a to b.
  const cyl = (a, b, r0, r1, sides, col, capA = true, capB = true, kind = 0) => {
    const d = unit(sub(b, a));
    const u = unit(cross(Math.abs(d[1]) < 0.9 ? [0, 1, 0] : [1, 0, 0], d)), w = cross(d, u);
    const at = (c, r, k) => {
      const ang = (k / sides) * Math.PI * 2, cs = Math.cos(ang), sn = Math.sin(ang);
      return [c[0] + r * (cs * u[0] + sn * w[0]), c[1] + r * (cs * u[1] + sn * w[1]), c[2] + r * (cs * u[2] + sn * w[2])];
    };
    for (let k = 0; k < sides; k++) {
      const ang = ((k + 0.5) / sides) * Math.PI * 2, cs = Math.cos(ang), sn = Math.sin(ang);
      quad(at(a, r0, k), at(a, r0, k + 1), at(b, r1, k + 1), at(b, r1, k), [cs * u[0] + sn * w[0], cs * u[1] + sn * w[1], cs * u[2] + sn * w[2]], col, kind);
      if (capA) tri(a, at(a, r0, k), at(a, r0, k + 1), [-d[0], -d[1], -d[2]], col, kind);
      if (capB) tri(b, at(b, r1, k), at(b, r1, k + 1), d, col, kind);
    }
  };
  const pipe = (pts, r, col) => {
    for (let i = 1; i < pts.length; i++) cyl(pts[i - 1], pts[i], r, r, 6, col, false, false);
  };
  // Part of a sphere about the origin: `a` is the angle up from straight ahead
  // (round the x axis), and it runs the full width from side to side.
  const shell = (R, a0, a1, na, nb, col) => {
    const at = (a, b) => [R * Math.sin(b), R * Math.cos(b) * Math.sin(a), R * Math.cos(b) * Math.cos(a)];
    for (let i = 0; i < na; i++) {
      for (let j = 0; j < nb; j++) {
        const p0 = a0 + ((a1 - a0) * i) / na, p1 = a0 + ((a1 - a0) * (i + 1)) / na;
        const b0 = -Math.PI / 2 + (Math.PI * j) / nb, b1 = -Math.PI / 2 + (Math.PI * (j + 1)) / nb;
        quad(at(p0, b0), at(p0, b1), at(p1, b1), at(p1, b0), unit(at(0.5 * (p0 + p1), 0.5 * (b0 + b1))), col);
      }
    }
  };
  const screw = (x, y, z, r = 0.04) => {
    cyl([x, y, z], [x, y, z + 0.018], r, r * 0.9, 8, STEEL, false, true);
    onFront(x - r * 0.7, y - r * 0.14, x + r * 0.7, y + r * 0.14, z + 0.02, DARK);
  };

  // A glass surface from pos(u, v) and normal(u, v), u and v from 0 to 1.
  const glass = (pos, nrm, nu, nv) => {
    const put = (u, w) => {
      const p = pos(u, w), n = nrm(u, w);
      g.push(p[0], p[1], p[2], n[0], n[1], n[2]);
    };
    for (let i = 0; i < nu; i++) {
      for (let j = 0; j < nv; j++) {
        const u0 = i / nu, u1 = (i + 1) / nu, w0 = j / nv, w1 = (j + 1) / nv;
        put(u0, w0); put(u1, w0); put(u1, w1);
        put(u0, w0); put(u1, w1); put(u0, w1);
      }
    }
  };
  const glassDome = (c, R) => glass(
    (u, w) => [c[0] + R * Math.sin(u * Math.PI * 0.5) * Math.cos(w * Math.PI * 2), c[1] + R * Math.sin(u * Math.PI * 0.5) * Math.sin(w * Math.PI * 2), c[2] + R * Math.cos(u * Math.PI * 0.5)],
    (u, w) => [Math.sin(u * Math.PI * 0.5) * Math.cos(w * Math.PI * 2), Math.sin(u * Math.PI * 0.5) * Math.sin(w * Math.PI * 2), Math.cos(u * Math.PI * 0.5)],
    6, 16,
  );
  const glassTube = (x, z, y0, y1, R) => glass(
    (u, w) => [x + R * Math.cos(w * Math.PI * 2), y0 + (y1 - y0) * u, z + R * Math.sin(w * Math.PI * 2)],
    (u, w) => [Math.cos(w * Math.PI * 2), 0, Math.sin(w * Math.PI * 2)],
    1, 14,
  );

  // An electrode from a to b, lying in the plane facing `n`.
  const electrode = (a, b, n, th, slot, gap = 0) => {
    const len = Math.hypot(b[0] - a[0], b[1] - a[1], b[2] - a[2]) || 1e-6;
    const d = [(b[0] - a[0]) / len, (b[1] - a[1]) / len, (b[2] - a[2]) / len], p = cross(n, d);
    const c = [0.5 * (a[0] + b[0]), 0.5 * (a[1] + b[1]), 0.5 * (a[2] + b[2])];
    const half = Math.max(0, (len / 2 - gap) / th - 1);
    for (const [sx, sy] of [[-1, -1], [1, -1], [1, 1], [-1, -1], [1, 1], [-1, 1]]) {
      const lx = sx * (half + MARGIN), ly = sy * MARGIN;
      e.push(c[0] + (d[0] * lx + p[0] * ly) * th, c[1] + (d[1] * lx + p[1] * ly) * th, c[2] + (d[2] * lx + p[2] * ly) * th, lx, ly, half);
    }
    slots.push(slot);
  };
  // A soft round glow of radius R at c, facing forward.
  const glow = (c, R, slot) => {
    for (const [sx, sy] of [[-1, -1], [1, -1], [1, 1], [-1, -1], [1, 1], [-1, 1]]) e.push(c[0] + sx * R, c[1] + sy * R, c[2], sx, sy, -1);
    slots.push(slot);
  };
  const FRONT = [0, 0, 1];

  // --- Rod and yoke (rise and fall with the head) ------------------------------
  part("mount", () => {
    box(-0.1, 0.32, -0.1, 0.1, 3.8, 0.1, IVORY_LO);
    box(-0.15, 0.52, -0.15, 0.15, 0.72, 0.15, GRAPHITE);
    box(-0.26, 0.2, -0.13, 0.26, 0.34, 0.13, STEEL);
    for (const s of [-1, 1]) box(Math.min(s * 0.17, s * 0.26), -0.13, -0.11, Math.max(s * 0.17, s * 0.26), 0.2, 0.11, STEEL);
    cyl([-0.32, 0, 0], [0.32, 0, 0], 0.055, 0.055, 8, BRASS);
  });

  // --- Head ----------------------------------------------------------------------
  part("head", () => {
    // Casing: an eight-sided slab with bevelled front and back edges.
    const face = inset(CASING, 0.06), back = inset(CASING, 0.1);
    walls(CASING, ZB + 0.1, ZF - 0.06, IVORY);
    loft(CASING, ZF - 0.06, face, ZF, IVORY_HI);
    cap(face, ZF, FRONT, IVORY);
    loft(CASING, ZB + 0.1, back, ZB, IVORY_LO);
    cap(back, ZB, [0, 0, -1], IVORY_LO);
    for (const s of [-1, 1]) {
      screw(s * 1.02, -0.6, ZF);
      screw(s * 0.6, -2.19, ZF);
    }
    box(-0.34, -2.36, -0.3, 0.34, -2.28, 0.5, GRAPHITE); // chin plate

    // Eye window: a raised frame around a dark recess.
    const winOut = stadium(0, EYE.y, 0.96, 0.42), winIn = stadium(0, EYE.y, 0.87, 0.33);
    frame(winOut, winIn, ZF, ZF + 0.07, IVORY, IVORY_HI);
    cap(winIn, ZF + 0.004, FRONT, DARK);
    for (const s of [-1, 1]) {
      // Each eye stands on a dark collar, with the lid's pivot bolt at its outer side.
      cyl([s * EYE.x, EYE.y, ZF], [s * EYE.x, EYE.y, ZF + 0.05], EYE.r + 0.03, EYE.r + 0.015, 14, GRAPHITE, false, true);
      cap(stadium(s * EYE.x, EYE.y, EYE.r - 0.02, EYE.r - 0.02, 7), ZF + 0.054, FRONT, SOOT);
      cyl([s * (EYE.x + LID_R + 0.005), EYE.y, EYE.z], [s * (EYE.x + LID_R + 0.07), EYE.y, EYE.z], 0.05, 0.05, 8, BRASS);
      glassDome([s * EYE.x, EYE.y, EYE.z], EYE.r);
      // Inside each tube: a warm glow and a fine wire mesh.
      glow([s * EYE.x, EYE.y, EYE.z + 0.06], 0.34, SLOT_EYE_GLOW);
      for (let k = -2; k <= 2; k++) {
        const o = k * 0.085, reach = Math.sqrt(Math.max(0, 0.235 * 0.235 - o * o));
        electrode([s * EYE.x + o, EYE.y - reach, EYE.z + 0.08], [s * EYE.x + o, EYE.y + reach, EYE.z + 0.08], FRONT, 0.004, SLOT_EYE_MESH);
        electrode([s * EYE.x - reach, EYE.y + o, EYE.z + 0.08], [s * EYE.x + reach, EYE.y + o, EYE.z + 0.08], FRONT, 0.004, SLOT_EYE_MESH);
      }
    }

    // Mouth: a raised frame, a dark recess, the electrode lattice and its glass.
    const mOut = octagon(-0.76, MOUTH.y - 0.24, 0.76, MOUTH.y + 0.24, 0.08), mIn = octagon(-0.68, MOUTH.y - 0.17, 0.68, MOUTH.y + 0.17, 0.06);
    frame(mOut, mIn, ZF, ZF + 0.06, IVORY, IVORY_HI);
    cap(mIn, ZF + 0.004, FRONT, SOOT);
    for (const sx of [-1, 1]) for (const sy of [-1, 1]) screw(sx * 0.715, MOUTH.y + sy * 0.2, ZF + 0.06, 0.028);
    const node = (c, r) => [(c - 4) * MOUTH.dx, MOUTH.y + (r - 2) * MOUTH.dy, MOUTH.z];
    MOUTH_SEGS.forEach(([c0, r0, c1, r1], i) => electrode(node(c0, r0), node(c1, r1), FRONT, 0.013, SLOT_MOUTH + i, 0.013));
    const mw = 0.68, mh = 0.17, bulge = 0.075;
    const lift = (x, y) => (1 - (y / mh) ** 2) * (1 - (x / mw) ** 6);
    glass(
      (u, w) => {
        const x = (u * 2 - 1) * mw, y = (w * 2 - 1) * mh;
        return [x, MOUTH.y + y, ZF + 0.03 + bulge * lift(x, y)];
      },
      (u, w) => {
        const x = (u * 2 - 1) * mw, y = (w * 2 - 1) * mh, h = 0.01;
        return unit([-(lift(x + h, y) - lift(x - h, y)) * bulge / (2 * h), -(lift(x, y + h) - lift(x, y - h)) * bulge / (2 * h), 1]);
      },
      12, 6,
    );

    // On top: a flange, the stem up to the joint, and two copper leads.
    cyl([0, -0.25, 0], [0, -0.18, 0], 0.32, 0.28, 12, GRAPHITE);
    cyl([0, -0.18, 0], [0, -0.02, 0], 0.1, 0.1, 8, STEEL);
    box(-0.12, -0.1, -0.1, 0.12, 0.1, 0.1, GRAPHITE);
    for (const s of [-1, 1]) pipe([[s * 0.2, -0.2, 0.02], [s * 0.36, -0.12, 0.02], [s * 0.38, 0.02, 0.02], [s * 0.24, 0.12, 0.02]], 0.022, COPPER);

    // Right side: a graphite bracket with a tuning knob.
    box(0.86, -1.88, -0.25, 1.14, -1.52, 0.3, GRAPHITE);
    cyl([1.04, -1.7, 0.3], [1.04, -1.7, 0.42], 0.1, 0.085, 12, STEEL);
    onFront(1.03, -1.69, 1.05, -1.62, 0.422, IVORY_HI);
    // Left side: two copper pipes run down into a brass port.
    cyl([-1.04, -1.76, 0.06], [-0.9, -1.76, 0.06], 0.085, 0.085, 8, BRASS);
    for (const z of [0.12, 0]) pipe([[-1.34, -1.3, z], [-1.34, -1.5, z], [-1.22, -1.7, z], [-1.03, -1.76, z * 0.5 + 0.03]], 0.026, COPPER);
  });

  // --- Eyelids: a dome on the eye's side-to-side axis, with a servo arm -------
  for (const [name, s] of [["lidL", -1], ["lidR", 1]]) {
    part(name, () => {
      shell(LID_R, 0, LID_SPAN, 7, 8, IVORY);
      shell(LID_R + 0.004, -0.06, 0.035, 1, 8, IVORY_LO); // its lip
      const x = s * (LID_R + 0.035), a = 0.45;
      cyl([x, 0, 0], [x, 0.31 * Math.sin(a), 0.31 * Math.cos(a)], 0.022, 0.022, 5, GRAPHITE);
      box(x - 0.03, 0.31 * Math.sin(a) - 0.03, 0.31 * Math.cos(a) - 0.03, x + 0.03, 0.31 * Math.sin(a) + 0.03, 0.31 * Math.cos(a) + 0.03, BRASS);
    });
  }

  // --- Eye cages (turn with the gaze) and their pupil electrodes -----------------
  for (const [side, slot] of [["L", SLOT_PUPIL], ["R", SLOT_PUPIL + PUPIL_COUNT]]) {
    part("eye" + side, () => {
      cyl([0, 0, 0.05], [0, 0, 0.075], 0.2, 0.2, 10, DARK, false, true);
      for (const [x, y] of [[-0.15, -0.14], [0.15, -0.14]]) cyl([x, y, 0.07], [x, y, PUPIL_Z - 0.01], 0.012, 0.012, 4, BRASS, false, false);
    });
    part("pupil" + side, () => {
      // Ring of eight clockwise from the top, then the centre dot and the bar.
      const a = PUPIL_HALF, c = PUPIL_CUT, th = 0.024, gap = 0.003; // tips all but touch, so the ring reads as one line
      const ring = [[-a + c, a], [a - c, a], [a, a - c], [a, -a + c], [a - c, -a], [-a + c, -a], [-a, -a + c], [-a, a - c]];
      for (let k = 0; k < 8; k++) {
        const p = ring[k], q = ring[(k + 1) % 8];
        electrode([p[0], p[1], 0], [q[0], q[1], 0], FRONT, th, slot + k, gap);
      }
      electrode([-0.012, 0, 0], [0.012, 0, 0], FRONT, th * 1.2, slot + 8);
      electrode([-a, 0, 0], [a, 0, 0], FRONT, th, slot + 9, gap);
    });
  }

  // --- Ears, built pointing right from their pivot ----------------------------------
  // The left one is a louvred box with a small tube on top.
  part("earL", () => {
    cyl([-0.06, 0, 0], [0.08, 0, 0], 0.1, 0.1, 8, GRAPHITE, false, false);
    const o = [[0.05, -0.3], [0.42, -0.3], [0.52, -0.2], [0.52, 0.2], [0.42, 0.3], [0.05, 0.3]];
    walls(o, -0.3, 0.28, IVORY);
    cap(o, 0.28, FRONT, IVORY_HI);
    cap(o, -0.3, [0, 0, -1], IVORY_LO);
    onFront(0.12, -0.21, 0.45, 0.21, 0.283, GRAPHITE);
    for (let i = 0; i < 5; i++) onFront(0.16, -0.165 + i * 0.075, 0.41, -0.135 + i * 0.075, 0.286, LAMP, 1);
    screw(0.09, -0.25, 0.28, 0.025);
    screw(0.09, 0.25, 0.28, 0.025);
    cyl([0.3, 0.3, 0], [0.3, 0.34, 0], 0.095, 0.095, 10, GRAPHITE);
    glassTube(0.3, 0, 0.34, 0.54, 0.075);
    glow([0.3, 0.43, 0.02], 0.15, SLOT_EAR);
    electrode([0.3, 0.36, 0.02], [0.3, 0.5, 0.02], FRONT, 0.012, SLOT_EAR);
    cyl([0.3, 0.54, 0], [0.3, 0.57, 0], 0.06, 0.03, 8, STEEL);
  });
  mirror("earL");
  // The right one holds a big tube in a bracket.
  part("earR", () => {
    cyl([-0.06, 0, 0], [0.08, 0, 0], 0.1, 0.1, 8, GRAPHITE, false, false);
    box(0.04, -0.4, -0.22, 0.2, 0.4, 0.22, IVORY);
    box(0.2, 0.28, -0.18, 0.54, 0.38, 0.18, IVORY);
    box(0.2, -0.38, -0.18, 0.54, -0.28, 0.18, IVORY);
    const x = 0.37;
    cyl([x, 0.2, 0], [x, 0.28, 0], 0.15, 0.15, 12, GRAPHITE);
    cyl([x, -0.28, 0], [x, -0.2, 0], 0.15, 0.15, 12, GRAPHITE);
    for (const y of [-0.09, 0.09]) cyl([x, y - 0.008, 0], [x, y + 0.008, 0], 0.142, 0.142, 12, GRAPHITE, false, false);
    box(x - 0.05, -0.17, -0.012, x + 0.05, 0.15, 0.012, DARK);
    glassTube(x, 0, -0.2, 0.2, 0.135);
    glow([x, 0, 0.03], 0.24, SLOT_EAR + 1);
    electrode([x - 0.065, -0.15, 0.03], [x - 0.065, 0.1, 0.03], FRONT, 0.011, SLOT_EAR + 1);
    electrode([x + 0.065, -0.15, 0.03], [x + 0.065, 0.1, 0.03], FRONT, 0.011, SLOT_EAR + 1);
    electrode([x - 0.065, 0.1, 0.03], [x, 0.16, 0.03], FRONT, 0.011, SLOT_EAR + 1);
    electrode([x, 0.16, 0.03], [x + 0.065, 0.1, 0.03], FRONT, 0.011, SLOT_EAR + 1);
    pipe([[0.36, 0.38, 0], [0.36, 0.5, 0], [0.22, 0.57, 0], [0.04, 0.5, -0.04]], 0.024, COPPER);
    pipe([[0.46, 0.38, 0], [0.46, 0.54, 0], [0.26, 0.64, 0], [0.04, 0.56, -0.08]], 0.024, COPPER);
  });

  return { paint: new Float32Array(v), glass: new Float32Array(g), glow: new Float32Array(e), slots, parts, glassParts, glowParts };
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
uniform vec3 uAmber;
uniform float uGlow;
uniform float uSat;
varying vec3 vN;
varying vec3 vCol;
varying vec3 vObj;
varying float vKind;
float hash(vec3 p) { return fract(sin(dot(p, vec3(12.9898, 78.233, 37.719))) * 43758.5453); }
vec3 tone(vec3 c) { return mix(vec3(dot(c, vec3(0.299, 0.587, 0.114))), c, uSat); }
void main() {
  if (vKind > 0.5) {
    gl_FragColor = vec4(uAmber * vCol.r * uGlow, 1.0);
    return;
  }
  vec3 N = normalize(vN);
  vec3 L = normalize(vec3(0.4, 0.75, 0.55));
  float diff = max(dot(N, L), 0.0);
  float lum = 0.3 + 0.82 * diff;
  // Posterise to flat bands.
  lum = floor(lum * 9.0 + 0.5) / 9.0;
  // Age: grit, and the odd soot speck on the enamel.
  float h = hash(floor(vObj * 30.0));
  vec3 col = vCol * lum * (0.97 + 0.06 * h);
  float enamel = step(0.5, vCol.r) * step(0.1, vCol.r - vCol.b);
  if (h > 0.994) col = mix(col, vec3(0.34, 0.24, 0.13) * lum, 0.45 * enamel);
  // A hard highlight where the lamp catches an edge.
  float spec = pow(max(dot(N, normalize(L + vec3(0.0, 0.0, 1.0))), 0.0), 26.0);
  col += vec3(1.0, 0.97, 0.9) * step(0.55, spec) * 0.12 * (0.4 + enamel);
  // Cool light from behind on the left.
  col += vec3(0.07, 0.1, 0.15) * max(dot(N, normalize(vec3(-0.8, 0.3, -0.3))), 0.0);
  gl_FragColor = vec4(tone(col), 1.0);
}`;

const glowVS = `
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

const glowFS = `
precision mediump float;
uniform vec3 uAmber;
uniform vec3 uHot;
varying vec3 vLoc;
varying vec2 vLvl;
void main() {
  float l = vLvl.x;
  if (vLoc.z < 0.0) {
    float g = max(0.0, 1.0 - length(vLoc.xy));
    gl_FragColor = vec4(uAmber * l * g * g, 0.0);
    return;
  }
  // Distance from an electrode with pointed ends.
  float d = abs(vLoc.y) + max(abs(vLoc.x) - vLoc.z, 0.0);
  float core = smoothstep(1.25, 0.8, d);
  float halo = exp(-max(d - 0.8, 0.0) * 1.2) * smoothstep(${MARGIN.toFixed(1)}, ${(MARGIN - 1.5).toFixed(1)}, max(abs(vLoc.y), abs(vLoc.x) - vLoc.z));
  vec3 col = uAmber * l * (core + 0.5 * l * halo) + uHot * core * (0.12 * l * l + 0.9 * vLvl.y);
  gl_FragColor = vec4(col, 0.0);
}`;

const glassVS = `
attribute vec3 aPos;
attribute vec3 aNrm;
uniform mat4 uProj;
uniform mat4 uView;
uniform mat4 uModel;
uniform mat3 uRot;
varying vec3 vN;
void main() {
  vN = uRot * aNrm;
  gl_Position = uProj * uView * uModel * vec4(aPos, 1.0);
}`;

const glassFS = `
precision mediump float;
uniform vec3 uTint;
uniform float uSat;
varying vec3 vN;
void main() {
  vec3 N = normalize(vN);
  if (N.z < 0.0) N = -N;
  float edge = pow(1.0 - N.z, 2.2);
  float spec = pow(max(dot(N, normalize(vec3(0.38, 0.6, 0.72))), 0.0), 60.0);
  float shine = step(0.5, spec) * 0.75 + step(0.12, spec) * 0.12;
  vec3 col = mix(vec3(0.95), vec3(1.0, 0.96, 0.88), uSat) * shine + uTint * edge * 0.4;
  gl_FragColor = vec4(col, clamp(shine + edge * 0.3 + 0.03, 0.0, 1.0));
}`;

const backdropVS = `
attribute vec2 aPos;
varying vec2 vP;
void main() {
  vP = aPos;
  gl_Position = vec4(aPos, 0.0, 1.0);
}`;

// A dark laboratory: a hanging lamp, a scope and indicator lamps on a rack to
// the left, and two warm tubes on a bench to the right.
const backdropFS = `
precision mediump float;
uniform float uTime;
uniform float uPlain;
uniform vec3 uLamp;
uniform float uSat;
varying vec2 vP;
float hash(vec2 p) { return fract(sin(dot(p, vec2(127.1, 311.7))) * 43758.5453); }
void main() {
  vec2 uv = vP * 0.5 + 0.5;
  vec3 col = vec3(0.034, 0.038, 0.046) * (1.0 - 0.32 * dot(vP, vP));
  if (uPlain < 0.5) {
    vec2 l = uv - vec2(0.87, 0.93);
    float depth = max(-l.y - 0.04, 0.0);
    float cw = 0.09 + depth * 0.5;
    col += vec3(0.75, 0.8, 0.9) * smoothstep(cw, cw * 0.5, abs(l.x)) * step(0.0001, depth) * 0.075 * exp(-depth * 1.7);
    float shade = step(abs(l.x), 0.1 - l.y * 0.9) * step(-0.035, l.y) * step(l.y, 0.05);
    col = mix(col, vec3(0.06, 0.07, 0.09) * (0.7 + 6.0 * max(0.0, 0.03 - l.y)), shade);
    col = mix(col, vec3(0.62, 0.63, 0.58), step(abs(l.x), 0.11) * step(abs(l.y + 0.042), 0.007));
    col = mix(col, vec3(0.018, 0.02, 0.026), step(abs(l.x), 0.006) * step(0.05, l.y));

    float rack = step(uv.x, 0.2) * step(uv.y, 0.36);
    col = mix(col, vec3(0.02, 0.023, 0.028), rack);
    vec2 s = (uv - vec2(0.03, 0.22)) / vec2(0.13, 0.1);
    if (s.x > 0.0 && s.x < 1.0 && s.y > 0.0 && s.y < 1.0) {
      float wave = 0.5 + 0.3 * sin(s.x * 15.0 + uTime * 2.0) * sin(s.x * 3.1 + uTime * 0.7);
      col = vec3(0.016, 0.04, 0.036) + vec3(0.16, 0.34, 0.2) * smoothstep(0.1, 0.0, abs(s.y - wave));
    }
    vec2 cells = uv * 26.0;
    vec2 id = floor(cells);
    vec2 f = fract(cells) - 0.5;
    float lamp = rack * step(1.0, id.y) * step(id.y, 4.0) * step(abs(f.x), 0.2) * step(abs(f.y), 0.2) * step(0.55, hash(id));
    col += uLamp * 0.9 * lamp * (0.3 + 0.25 * step(0.5, fract(uTime * (0.2 + 0.4 * hash(id + 3.0)))));

    col = mix(col, vec3(0.026, 0.027, 0.031), step(0.74, uv.x) * step(uv.y, 0.115));
    for (int i = 0; i < 2; i++) {
      vec2 d = uv - vec2(0.87 + 0.08 * float(i), 0.185);
      col = mix(col, vec3(0.05, 0.043, 0.036), 0.8 * step(abs(d.x), 0.028) * step(abs(d.y), 0.07));
      col += uLamp * 0.9 * exp(-dot(d * vec2(1.0, 0.6), d * vec2(1.0, 0.6)) * 900.0) * 0.45;
    }
  }
  gl_FragColor = vec4(mix(vec3(dot(col, vec3(0.299, 0.587, 0.114))), col, uSat), 1.0);
}`;

function compile(gl, type, src) {
  const sh = gl.createShader(type);
  gl.shaderSource(sh, src);
  gl.compileShader(sh);
  if (!gl.getShaderParameter(sh, gl.COMPILE_STATUS)) {
    const log = gl.getShaderInfoLog(sh);
    gl.deleteShader(sh);
    throw new Error("nixie head shader: " + log);
  }
  return sh;
}
function link(gl, vs, fs) {
  const p = gl.createProgram();
  gl.attachShader(p, compile(gl, gl.VERTEX_SHADER, vs));
  gl.attachShader(p, compile(gl, gl.FRAGMENT_SHADER, fs));
  gl.linkProgram(p);
  if (!gl.getProgramParameter(p, gl.LINK_STATUS)) throw new Error("nixie head program: " + gl.getProgramInfoLog(p));
  return p;
}
const uniforms = (gl, prog, names) => Object.fromEntries(names.map((n) => [n, gl.getUniformLocation(prog, n)]));

// Brightness of every electrode slot this frame, from the rig's channels.
function slotLevels(ch, level, hot) {
  hot.fill(0);
  const idle = 0.045 * (0.35 + 0.65 * ch.glow.mouth); // unlit electrodes still show faintly
  for (let i = 0; i < MOUTH_SEGS.length; i++) {
    level[SLOT_MOUTH + i] = Math.max(ch.mouth[i], idle);
    hot[SLOT_MOUTH + i] = ch.mouthHot[i];
  }
  for (let e = 0; e < 2; e++) {
    for (let i = 0; i < PUPIL_COUNT; i++) {
      level[SLOT_PUPIL + e * PUPIL_COUNT + i] = Math.max(ch.pupil[e][i], 0.035 * ch.glow.eyes);
      hot[SLOT_PUPIL + e * PUPIL_COUNT + i] = ch.pupilHot[e][i];
    }
    level[SLOT_EAR + e] = ch.ears[e].glow;
  }
  level[SLOT_EYE_GLOW] = 0.2 * ch.glow.eyes;
  level[SLOT_EYE_MESH] = 0.1 * ch.glow.eyes;
}

// ---------------------------------------------------------------------------
// WebGL renderer (shares the avatar canvas's context with the other heads, so
// it sets every piece of GL state it relies on and leaves none enabled)
// ---------------------------------------------------------------------------

const PAINT_ORDER = ["mount", "head", "eyeL", "eyeR", "lidL", "lidR", "earL", "earR"];
const GLOW_ORDER = ["head", "pupilL", "pupilR", "earL", "earR"];
const GLASS_ORDER = ["head", "earL", "earR"];

export class NixieHeadRenderer {
  constructor(canvas, gl) {
    this.canvas = canvas;
    this.gl = gl;
    this.sim = createNixieSim();

    this.paintProg = link(gl, paintVS, paintFS);
    this.paintU = uniforms(gl, this.paintProg, ["uProj", "uView", "uModel", "uRot", "uAmber", "uGlow", "uSat"]);
    this.paintA = ["aPos", "aNrm", "aCol", "aKind"].map((n) => gl.getAttribLocation(this.paintProg, n));
    this.glowProg = link(gl, glowVS, glowFS);
    this.glowU = uniforms(gl, this.glowProg, ["uProj", "uView", "uModel", "uAmber", "uHot"]);
    this.glowA = ["aPos", "aLoc", "aLvl"].map((n) => gl.getAttribLocation(this.glowProg, n));
    this.glassProg = link(gl, glassVS, glassFS);
    this.glassU = uniforms(gl, this.glassProg, ["uProj", "uView", "uModel", "uRot", "uTint", "uSat"]);
    this.glassA = ["aPos", "aNrm"].map((n) => gl.getAttribLocation(this.glassProg, n));
    this.backdropProg = link(gl, backdropVS, backdropFS);
    this.backdropU = uniforms(gl, this.backdropProg, ["uTime", "uPlain", "uLamp", "uSat"]);
    this.backdropA = gl.getAttribLocation(this.backdropProg, "aPos");

    const mesh = buildNixie();
    this.mesh = mesh;
    const buffer = (data, usage = gl.STATIC_DRAW) => {
      const b = gl.createBuffer();
      gl.bindBuffer(gl.ARRAY_BUFFER, b);
      gl.bufferData(gl.ARRAY_BUFFER, data, usage);
      return b;
    };
    this.paintBuf = buffer(mesh.paint);
    this.glassBuf = buffer(mesh.glass);
    this.glowBuf = buffer(mesh.glow);
    // [level, flash] for each of an electrode's six vertices, rewritten every frame.
    this.levels = new Float32Array(mesh.slots.length * 12);
    this.levelBuf = buffer(this.levels, gl.DYNAMIC_DRAW);
    this.slotLevel = new Float32Array(SLOTS);
    this.slotHot = new Float32Array(SLOTS);
    this.quadBuf = buffer(new Float32Array([-1, -1, 1, -1, 1, 1, -1, -1, 1, 1, -1, 1]));
  }

  render(state) {
    const gl = this.gl;
    const compact = !!state.compact;
    // Thumbnails share this renderer, so only the full-size head has weight.
    const ch = nixieChannels(state, compact ? null : this.sim);
    const m = partMatrices(ch);
    const view = compact ? VIEW_COMPACT : VIEW_FULL;
    const pal = paletteFor(state);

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
    gl.uniform3fv(this.backdropU.uLamp, pal.glow);
    gl.uniform1f(this.backdropU.uSat, pal.sat);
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

    // Painted parts.
    gl.useProgram(this.paintProg);
    gl.uniformMatrix4fv(this.paintU.uProj, false, PROJ);
    gl.uniformMatrix4fv(this.paintU.uView, false, view);
    gl.uniform3fv(this.paintU.uAmber, pal.glow);
    gl.uniform1f(this.paintU.uSat, pal.sat);
    gl.bindBuffer(gl.ARRAY_BUFFER, this.paintBuf);
    bind(this.paintA, [3, 3, 3, 1], STRIDE);
    for (const name of PAINT_ORDER) {
      const p = this.mesh.parts[name];
      if (!p.count) continue;
      gl.uniformMatrix4fv(this.paintU.uModel, false, m[name]);
      gl.uniformMatrix3fv(this.paintU.uRot, false, mat3of(m[name]));
      gl.uniform1f(this.paintU.uGlow, name === "earL" ? 0.25 + 0.6 * ch.ears[0].glow : 1);
      gl.drawArrays(gl.TRIANGLES, p.start, p.count);
    }
    release(this.paintA);

    // Electrodes: added on top of what is there, hidden by anything in front.
    slotLevels(ch, this.slotLevel, this.slotHot);
    const slots = this.mesh.slots;
    for (let i = 0; i < slots.length; i++) {
      const l = this.slotLevel[slots[i]], h = this.slotHot[slots[i]];
      for (let k = 0; k < 6; k++) {
        this.levels[i * 12 + k * 2] = l;
        this.levels[i * 12 + k * 2 + 1] = h;
      }
    }
    gl.enable(gl.BLEND);
    gl.blendFunc(gl.ONE, gl.ONE);
    gl.depthMask(false);
    gl.useProgram(this.glowProg);
    gl.uniformMatrix4fv(this.glowU.uProj, false, PROJ);
    gl.uniformMatrix4fv(this.glowU.uView, false, view);
    gl.uniform3fv(this.glowU.uAmber, pal.glow);
    gl.uniform3fv(this.glowU.uHot, pal.hot);
    gl.bindBuffer(gl.ARRAY_BUFFER, this.glowBuf);
    bind(this.glowA.slice(0, 2), [3, 3], GLOW_STRIDE);
    gl.bindBuffer(gl.ARRAY_BUFFER, this.levelBuf);
    gl.bufferData(gl.ARRAY_BUFFER, this.levels, gl.DYNAMIC_DRAW);
    bind(this.glowA.slice(2), [2], 2);
    for (const name of GLOW_ORDER) {
      const p = this.mesh.glowParts[name];
      if (!p.count) continue;
      gl.uniformMatrix4fv(this.glowU.uModel, false, m[name]);
      gl.drawArrays(gl.TRIANGLES, p.start, p.count);
    }
    release(this.glowA);

    // Glass, over the electrodes.
    gl.blendFunc(gl.ONE, gl.ONE_MINUS_SRC_ALPHA);
    gl.useProgram(this.glassProg);
    gl.uniformMatrix4fv(this.glassU.uProj, false, PROJ);
    gl.uniformMatrix4fv(this.glassU.uView, false, view);
    gl.uniform3fv(this.glassU.uTint, pal.tint);
    gl.uniform1f(this.glassU.uSat, pal.sat);
    gl.bindBuffer(gl.ARRAY_BUFFER, this.glassBuf);
    bind(this.glassA, [3, 3], GLASS_STRIDE);
    for (const name of GLASS_ORDER) {
      const p = this.mesh.glassParts[name];
      if (!p.count) continue;
      gl.uniformMatrix4fv(this.glassU.uModel, false, m[name]);
      gl.uniformMatrix3fv(this.glassU.uRot, false, mat3of(m[name]));
      gl.drawArrays(gl.TRIANGLES, p.start, p.count);
    }
    release(this.glassA);

    gl.depthMask(true);
    gl.disable(gl.BLEND);
    gl.disable(gl.DEPTH_TEST);
  }
}

// ---------------------------------------------------------------------------
// Canvas2D fallback: the same head seen flat from the front, with the same
// channels moving the lids, pupils, mouth and ears.
// ---------------------------------------------------------------------------

let fallbackSim = null;
const fallbackLevel = new Float32Array(SLOTS), fallbackHot = new Float32Array(SLOTS);

export function drawNixieHead2D(ctx, w, h, state) {
  const compact = !!state.compact;
  if (!fallbackSim) fallbackSim = createNixieSim();
  const ch = nixieChannels(state, compact ? null : fallbackSim);
  slotLevels(ch, fallbackLevel, fallbackHot);
  const u = w / (compact ? 3.7 : 4.2); // one model unit, in pixels
  const pal = paletteFor(state);
  const css = (c, k = 1) => {
    const grey = 0.299 * c[0] + 0.587 * c[1] + 0.114 * c[2];
    return `rgb(${c.map((x) => Math.round(255 * Math.min(1, (grey + (x - grey) * pal.sat) * k))).join(",")})`;
  };
  const lit = (level) => css(pal.glow.map((x, i) => x + (pal.hot[i] - x) * Math.max(0, level - 1)), Math.min(1, level));

  ctx.save();
  ctx.fillStyle = "#07080a";
  ctx.fillRect(0, 0, w, h);
  // Model space from here on: origin at the joint, y up.
  ctx.translate(w / 2, h / 2 - VIEW_Y * u);
  ctx.scale(u, -u);
  ctx.translate(0, ch.head.lift);
  const rect = (x0, y0, x1, y1, col, k) => {
    ctx.fillStyle = css(col, k);
    ctx.fillRect(x0, y0, x1 - x0, y1 - y0);
  };
  const poly = (pts, col, k) => {
    ctx.fillStyle = css(col, k);
    ctx.beginPath();
    pts.forEach((p, i) => (i ? ctx.lineTo(p[0], p[1]) : ctx.moveTo(p[0], p[1])));
    ctx.closePath();
    ctx.fill();
  };
  const line = (a, b, width, level) => {
    ctx.strokeStyle = lit(level);
    ctx.lineWidth = width;
    ctx.lineCap = "round";
    ctx.beginPath();
    ctx.moveTo(a[0], a[1]);
    ctx.lineTo(b[0], b[1]);
    ctx.stroke();
  };
  rect(-0.1, 0.3, 0.1, 4, IVORY_LO);
  rect(-0.26, -0.12, 0.26, 0.34, STEEL);
  // The head swings on its joint and slides a little as it turns.
  ctx.rotate(ch.head.roll);
  ctx.translate(ch.head.yaw * 0.45, -ch.head.pitch * 0.3);

  for (let e = 0; e < 2; e++) {
    const s = e ? 1 : -1, ear = ch.ears[e];
    ctx.save();
    ctx.translate(s * (EAR.x + ear.extend), EAR.y);
    ctx.rotate(s * ear.tilt);
    ctx.scale(s, 1);
    if (e) {
      rect(0, -0.4, 0.2, 0.4, IVORY, 0.9);
      rect(0.2, 0.28, 0.54, 0.38, IVORY);
      rect(0.2, -0.38, 0.54, -0.28, IVORY);
      rect(0.235, -0.2, 0.505, 0.2, SOOT);
      line([0.305, -0.15], [0.305, 0.1], 0.03, ear.glow);
      line([0.435, -0.15], [0.435, 0.1], 0.03, ear.glow);
    } else {
      poly([[0, -0.3], [0.42, -0.3], [0.52, -0.2], [0.52, 0.2], [0.42, 0.3], [0, 0.3]], IVORY_HI, 0.92);
      rect(0.12, -0.21, 0.45, 0.21, GRAPHITE);
      for (let i = 0; i < 5; i++) rect(0.16, -0.165 + i * 0.075, 0.41, -0.135 + i * 0.075, pal.glow, 0.25 + 0.6 * ear.glow);
    }
    ctx.restore();
  }

  poly(CASING, IVORY);
  rect(-0.34, -2.36, 0.34, -2.28, GRAPHITE);
  poly(stadium(0, EYE.y, 0.96, 0.42), IVORY_HI);
  poly(stadium(0, EYE.y, 0.87, 0.33), DARK);
  for (let e = 0; e < 2; e++) {
    const s = e ? 1 : -1, eye = ch.eyes[e], cx = s * EYE.x;
    ctx.save();
    ctx.beginPath();
    ctx.arc(cx, EYE.y, EYE.r, 0, Math.PI * 2);
    ctx.fillStyle = css(SOOT, 1 + 2 * ch.glow.eyes);
    ctx.fill();
    ctx.clip();
    // Pupil electrodes.
    const a = PUPIL_HALF * eye.scale, c = PUPIL_CUT * eye.scale;
    const px = cx + 0.08 * eye.gazeX, py = EYE.y + 0.07 * eye.gazeY;
    const ring = [[-a + c, a], [a - c, a], [a, a - c], [a, -a + c], [a - c, -a], [-a + c, -a], [-a, -a + c], [-a, a - c]];
    const slot = SLOT_PUPIL + e * PUPIL_COUNT;
    for (let k = 0; k < 8; k++) {
      const p = ring[k], q = ring[(k + 1) % 8];
      line([px + p[0], py + p[1]], [px + q[0], py + q[1]], 0.04, fallbackLevel[slot + k] + fallbackHot[slot + k]);
    }
    if (fallbackLevel[slot + 8] > 0.1) line([px - 0.01, py], [px + 0.01, py], 0.05, fallbackLevel[slot + 8]);
    if (fallbackLevel[slot + 9] > 0.1) line([px - a, py], [px + a, py], 0.04, fallbackLevel[slot + 9]);
    // The lid comes down from the top, tilted by its slant.
    const edge = Math.sin(((-58 + 135 * eye.lid) * Math.PI) / 180) * LID_R;
    ctx.translate(cx, EYE.y);
    ctx.rotate(s * eye.slant);
    rect(-0.4, edge, 0.4, 0.4, IVORY, 0.95);
    rect(-0.4, edge, 0.4, edge + 0.025, IVORY_LO);
    ctx.restore();
  }
  poly(octagon(-0.76, MOUTH.y - 0.24, 0.76, MOUTH.y + 0.24, 0.08), IVORY_HI);
  poly(octagon(-0.68, MOUTH.y - 0.17, 0.68, MOUTH.y + 0.17, 0.06), SOOT);
  MOUTH_SEGS.forEach(([c0, r0, c1, r1], i) => {
    const level = fallbackLevel[SLOT_MOUTH + i] + fallbackHot[SLOT_MOUTH + i];
    if (level < 0.1 && compact) return;
    const ax = (c0 - 4) * MOUTH.dx, ay = MOUTH.y + (r0 - 2) * MOUTH.dy, bx = (c1 - 4) * MOUTH.dx, by = MOUTH.y + (r1 - 2) * MOUTH.dy;
    line([ax + (bx - ax) * 0.15, ay + (by - ay) * 0.15], [bx - (bx - ax) * 0.15, by - (by - ay) * 0.15], level < 0.1 ? 0.008 : 0.028, level < 0.1 ? 0.25 : level);
  });
  ctx.restore();
}
