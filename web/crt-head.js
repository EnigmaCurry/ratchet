// "crt" avatar head: a low-poly robot with a CRT monitor for a head.
//
// The monitor is real 3D geometry that turns on its neck with the shared head
// pose (so it follows the pointer and sways while idle), drawn flat-shaded at
// a low resolution with posterised lighting for a pixel-art look.
// Its screen is a small texture painted each frame by crt-face.js: a pixel
// face with expressions and a lip-synced mouth, or a screensaver.
//
// avatar_config {"crtTheme": "green" | "amber" | "greyscale" | "purple"} picks
// the colour of the screen, the lamps, the chest stripes and the rim light;
// "greyscale" also drains the colour from the robot and the room.
//
//   CrtHeadRenderer  draws into the shared avatar WebGL context
//   drawCrtHead2D    flat Canvas2D stand-in for when WebGL is unavailable

import { CRT_COLS, CRT_ROWS, paintCrtScreen } from "./crt-face.js";
import { phosphorThemeId } from "./phosphor-themes.js";

export const CRT_RES = 144; // full-TV drawing buffer (shown pixelated)
export const CRT_COMPACT_RES = 128; // thumbnails and the collapsed TV

const HEAD_TURN = 1.35; // how much of the shared head pose the monitor takes

// ---------------------------------------------------------------------------
// Palette
// ---------------------------------------------------------------------------

const KHAKI = [0.56, 0.53, 0.41];
const KHAKI_HI = [0.68, 0.65, 0.51];
const KHAKI_LO = [0.4, 0.38, 0.3];
const GUN = [0.17, 0.19, 0.19];
const DARK = [0.075, 0.085, 0.085];
const SLOT = [0.025, 0.03, 0.03];
// Chest stripes and lamps take their colour from the theme: a stripe's vertex
// colour is only how bright it is.
const STRIPE = [1, 1, 1];
const STRIPE_LO = [0.58, 0.58, 0.58];
const LAMP = [1, 1, 1];

// Per-theme colours. `sat` 0 turns the whole picture grey.
const PALETTES = {
  green: { phosphor: [0.2, 1.0, 0.34], glass: [0.012, 0.062, 0.034], lamp: [0.3, 1.0, 0.36], accent: [0.15, 0.48, 0.38], rim: [0.04, 0.3, 0.24], rack: [0.12, 0.62, 0.24], rack2: [0.62, 0.58, 0.14], sat: 1 },
  amber: { phosphor: [1.0, 0.62, 0.12], glass: [0.06, 0.032, 0.008], lamp: [1.0, 0.66, 0.16], accent: [0.62, 0.33, 0.09], rim: [0.34, 0.17, 0.03], rack: [0.66, 0.4, 0.08], rack2: [0.7, 0.16, 0.08], sat: 1 },
  greyscale: { phosphor: [0.86, 0.9, 0.88], glass: [0.035, 0.037, 0.036], lamp: [0.9, 0.9, 0.9], accent: [0.34, 0.34, 0.34], rim: [0.2, 0.2, 0.2], rack: [0.45, 0.45, 0.45], rack2: [0.7, 0.7, 0.7], sat: 0 },
  purple: { phosphor: [0.74, 0.4, 1.0], glass: [0.034, 0.014, 0.062], lamp: [0.78, 0.46, 1.0], accent: [0.4, 0.22, 0.6], rim: [0.22, 0.08, 0.34], rack: [0.42, 0.2, 0.7], rack2: [0.75, 0.2, 0.55], sat: 1 },
};
const paletteFor = (state) => PALETTES[phosphorThemeId(state.avatarConfig, "crt")] || PALETTES.green;

// Screen glass, in head space.
const GLASS = { x: 0.75, y0: 0.52, y1: 1.645, z: 0.62 };

// ---------------------------------------------------------------------------
// Geometry. Units: the monitor is 2 wide; +x right, +y up, +z toward the
// viewer. The origin is the neck pivot. Each vertex is
// [position 3, normal 3, colour 3, head 1, kind 1]; "head" vertices turn with
// the monitor. Kind 0 is a painted surface, 1 a theme-coloured lamp, 2 the
// amber status lamp and 3 a theme-coloured stripe.
// ---------------------------------------------------------------------------

const STRIDE = 11;

function buildRobot() {
  const v = [];
  let head = 0;
  const vert = (p, n, c, emit) => v.push(p[0], p[1], p[2], n[0], n[1], n[2], c[0], c[1], c[2], head, emit);
  const tri = (a, b, c, n, col, emit = 0) => {
    vert(a, n, col, emit);
    vert(b, n, col, emit);
    vert(c, n, col, emit);
  };
  const quad = (a, b, c, d, n, col, emit = 0) => {
    tri(a, b, c, n, col, emit);
    tri(a, c, d, n, col, emit);
  };
  // Normal of a planar quad, flipped to agree with `toward`.
  const facing = (a, b, d, toward) => {
    const ux = b[0] - a[0], uy = b[1] - a[1], uz = b[2] - a[2];
    const wx = d[0] - a[0], wy = d[1] - a[1], wz = d[2] - a[2];
    let n = [uy * wz - uz * wy, uz * wx - ux * wz, ux * wy - uy * wx];
    const len = Math.hypot(n[0], n[1], n[2]) || 1;
    n = [n[0] / len, n[1] / len, n[2] / len];
    return n[0] * toward[0] + n[1] * toward[1] + n[2] * toward[2] < 0 ? [-n[0], -n[1], -n[2]] : n;
  };
  const box = (x0, y0, z0, x1, y1, z1, col, emit = 0) => {
    quad([x0, y0, z1], [x1, y0, z1], [x1, y1, z1], [x0, y1, z1], [0, 0, 1], col, emit);
    quad([x0, y0, z0], [x1, y0, z0], [x1, y1, z0], [x0, y1, z0], [0, 0, -1], col, emit);
    quad([x1, y0, z0], [x1, y0, z1], [x1, y1, z1], [x1, y1, z0], [1, 0, 0], col, emit);
    quad([x0, y0, z0], [x0, y0, z1], [x0, y1, z1], [x0, y1, z0], [-1, 0, 0], col, emit);
    quad([x0, y1, z0], [x1, y1, z0], [x1, y1, z1], [x0, y1, z1], [0, 1, 0], col, emit);
    quad([x0, y0, z0], [x1, y0, z0], [x1, y0, z1], [x0, y0, z1], [0, -1, 0], col, emit);
  };
  // Flat panels lying on a +z, +x or +y face.
  const onFront = (x0, y0, x1, y1, z, col, emit = 0) => quad([x0, y0, z], [x1, y0, z], [x1, y1, z], [x0, y1, z], [0, 0, 1], col, emit);
  const onSide = (x, y0, z0, y1, z1, col, sign = 1) => quad([x, y0, z0], [x, y0, z1], [x, y1, z1], [x, y1, z0], [sign, 0, 0], col);
  const onTop = (y, x0, z0, x1, z1, col) => quad([x0, y, z0], [x1, y, z0], [x1, y, z1], [x0, y, z1], [0, 1, 0], col);
  // Eight-sided outline of a rectangle with its corners cut by `c`,
  // counter-clockwise from the bottom right.
  const octagon = (x0, y0, x1, y1, c) => [
    [x1 - c, y0], [x1, y0 + c], [x1, y1 - c], [x1 - c, y1],
    [x0 + c, y1], [x0, y1 - c], [x0, y0 + c], [x0 + c, y0],
  ];
  // Side walls of an outline extruded from z0 to z1.
  const walls = (outline, z0, z1, col) => {
    for (let i = 0; i < outline.length; i++) {
      const a = outline[i], b = outline[(i + 1) % outline.length];
      const len = Math.hypot(b[0] - a[0], b[1] - a[1]) || 1;
      const n = [(b[1] - a[1]) / len, -(b[0] - a[0]) / len, 0];
      quad([a[0], a[1], z0], [b[0], b[1], z0], [b[0], b[1], z1], [a[0], a[1], z1], n, col);
    }
  };
  // A cap across an outline (a fan from its first vertex).
  const cap = (outline, z, n, col) => {
    for (let i = 1; i < outline.length - 1; i++) tri([outline[0][0], outline[0][1], z], [outline[i][0], outline[i][1], z], [outline[i + 1][0], outline[i + 1][1], z], n, col);
  };

  // --- Body (does not turn) -------------------------------------------------
  // Neck column and collar plate.
  box(-0.3, -0.5, -0.28, 0.3, 0.14, 0.28, DARK);
  box(-0.52, -0.34, -0.36, 0.52, -0.14, 0.4, KHAKI_LO);
  onFront(-0.4, -0.27, -0.34, -0.21, 0.403, SLOT);
  onFront(0.34, -0.27, 0.4, -0.21, 0.403, SLOT);
  // Chest block with a sloped top front edge.
  box(-0.98, -2.3, -0.55, 0.98, -0.5, 0.5, KHAKI);
  quad([-0.98, -0.5, 0.5], [0.98, -0.5, 0.5], [0.98, -0.66, 0.66], [-0.98, -0.66, 0.66], [0, 0.707, 0.707], KHAKI_HI);
  box(-0.98, -2.3, 0.5, 0.98, -0.66, 0.66, KHAKI);
  // Centre panel with three vent slots.
  onFront(-0.46, -2.3, 0.46, -0.78, 0.663, GUN);
  for (let i = 0; i < 3; i++) onFront(-0.3, -1.02 - i * 0.16, 0.3, -0.95 - i * 0.16, 0.666, SLOT);
  onFront(-0.4, -0.76, -0.34, -0.7, 0.663, SLOT);
  onFront(0.34, -0.76, 0.4, -0.7, 0.663, SLOT);
  // Teal stripes down each side of the chest, carried over the slope.
  for (const s of [-1, 1]) {
    for (const [a, b, col] of [[0.56, 0.66, STRIPE_LO], [0.68, 0.76, STRIPE], [0.78, 0.86, STRIPE_LO]]) {
      const x0 = Math.min(s * a, s * b), x1 = Math.max(s * a, s * b);
      onFront(x0, -2.3, x1, -0.66, 0.663, col, 3);
      quad([x0, -0.503, 0.503], [x1, -0.503, 0.503], [x1, -0.663, 0.663], [x0, -0.663, 0.663], [0, 0.707, 0.707], col, 3);
    }
  }
  // Shoulder pads.
  for (const s of [-1, 1]) {
    const x0 = Math.min(s * 1.02, s * 1.86), x1 = Math.max(s * 1.02, s * 1.86);
    const pad = octagon(x0, -2.3, x1, -0.58, 0.2);
    walls(pad, -0.6, 0.62, KHAKI);
    cap(pad, 0.62, [0, 0, 1], KHAKI_HI);
    onFront(x0 + 0.2, -2.3, x1 - 0.2, -1.2, 0.623, GUN);
    onFront(s * 1.2 - 0.035, -0.86, s * 1.2 + 0.035, -0.79, 0.623, SLOT);
  }

  // --- Monitor (turns with the head) ---------------------------------------
  head = 1;
  const zb = 0.12, zf = 0.76; // back and front of the khaki front shell
  const shell = octagon(-1, 0.1, 1, 1.85, 0.17);
  walls(shell, zb, zf, KHAKI);
  cap(shell, zb, [0, 0, -1], KHAKI_LO);
  // Front face: a ring between the shell outline and the screen opening.
  const ox = 0.8, oy0 = 0.47, oy1 = 1.71;
  const o = shell.map((p) => [p[0], p[1], zf]);
  const iBR = [ox, oy0, zf], iTR = [ox, oy1, zf], iTL = [-ox, oy1, zf], iBL = [-ox, oy0, zf];
  const front = [0, 0, 1];
  tri(o[0], o[1], iBR, front, KHAKI);
  quad(o[1], o[2], iTR, iBR, front, KHAKI);
  tri(o[2], o[3], iTR, front, KHAKI);
  quad(o[3], o[4], iTL, iTR, front, KHAKI);
  tri(o[4], o[5], iTL, front, KHAKI);
  quad(o[5], o[6], iBL, iTL, front, KHAKI);
  tri(o[6], o[7], iBL, front, KHAKI);
  quad(o[7], o[0], iBR, iBL, front, KHAKI);
  // Lighter lip around the opening.
  const lip = 0.045, zl = zf + 0.004;
  onFront(-ox - lip, oy1, ox + lip, oy1 + lip, zl, KHAKI_HI);
  onFront(-ox - lip, oy0 - lip, ox + lip, oy0, zl, KHAKI_HI);
  onFront(-ox - lip, oy0, -ox, oy1, zl, KHAKI_HI);
  onFront(ox, oy0, ox + lip, oy1, zl, KHAKI_HI);
  // Dark walls sloping in from the opening to the glass.
  const g = GLASS;
  const gBR = [g.x, g.y0, g.z], gTR = [g.x, g.y1, g.z], gTL = [-g.x, g.y1, g.z], gBL = [-g.x, g.y0, g.z];
  quad(iBL, iBR, gBR, gBL, facing(iBL, iBR, gBL, [0, 1, 1]), DARK);
  quad(iTL, iTR, gTR, gTL, facing(iTL, iTR, gTL, [0, -1, 1]), SLOT);
  quad(iBL, iTL, gTL, gBL, facing(iBL, iTL, gBL, [1, 0, 1]), DARK);
  quad(iBR, iTR, gTR, gBR, facing(iBR, iTR, gBR, [-1, 0, 1]), SLOT);
  // Bezel screws.
  for (const sx of [-0.9, 0.9]) {
    for (const sy of [0.42, 1.76]) onFront(sx - 0.03, sy - 0.03, sx + 0.03, sy + 0.03, zl, GUN);
  }
  // Control strip: power button, two lamps, speaker slots.
  onFront(-0.78, 0.18, -0.56, 0.38, zl, GUN);
  onFront(-0.72, 0.23, -0.62, 0.25, zl + 0.004, LAMP, 1);
  onFront(-0.72, 0.23, -0.7, 0.31, zl + 0.004, LAMP, 1);
  onFront(-0.64, 0.23, -0.62, 0.31, zl + 0.004, LAMP, 1);
  onFront(-0.68, 0.27, -0.66, 0.35, zl + 0.004, LAMP, 1);
  onFront(-0.44, 0.25, -0.38, 0.31, zl, LAMP, 1);
  onFront(-0.32, 0.25, -0.26, 0.31, zl, [1, 0.7, 0.15], 2);
  for (let i = 0; i < 9; i++) onFront(0.1 + i * 0.075, 0.19, 0.135 + i * 0.075, 0.37, zl, SLOT);
  // Gunmetal housing behind the shell, with vents on top and on its right side.
  box(-0.9, 0.2, -0.95, 0.9, 1.75, zb, GUN);
  for (let i = 0; i < 6; i++) onTop(1.753, 0.2 + i * 0.1, -0.7, 0.25 + i * 0.1, -0.15, SLOT);
  for (let i = 0; i < 5; i++) onSide(0.903, 0.9 + i * 0.12, -0.75, 0.96 + i * 0.12, -0.2, SLOT);
  for (let i = 0; i < 5; i++) onSide(-0.903, 0.9 + i * 0.12, -0.75, 0.96 + i * 0.12, -0.2, SLOT, -1);
  // Cable socket and a drooping cable on the right.
  box(0.9, 0.42, -0.42, 1.04, 0.6, -0.24, KHAKI_LO);
  const cable = [[1.04, 0.51, -0.33], [1.22, 0.44, -0.33], [1.3, 0.1, -0.36], [1.22, -0.3, -0.4], [1.02, -0.62, -0.44]];
  for (let i = 1; i < cable.length; i++) {
    const a = cable[i - 1], b = cable[i], r = 0.045;
    box(Math.min(a[0], b[0]) - r, Math.min(a[1], b[1]) - r, Math.min(a[2], b[2]) - r, Math.max(a[0], b[0]) + r, Math.max(a[1], b[1]) + r, Math.max(a[2], b[2]) + r, DARK);
  }
  return new Float32Array(v);
}

// ---------------------------------------------------------------------------
// Matrices (column-major, as WebGL expects)
// ---------------------------------------------------------------------------

function perspective(fovY, near, far) {
  const f = 1 / Math.tan(fovY / 2);
  return new Float32Array([f, 0, 0, 0, 0, f, 0, 0, 0, 0, (far + near) / (near - far), -1, 0, 0, (2 * far * near) / (near - far), 0]);
}
function translation(x, y, z) {
  return new Float32Array([1, 0, 0, 0, 0, 1, 0, 0, 0, 0, 1, 0, x, y, z, 1]);
}
// Head rotation: +yaw turns it to the viewer's right, +pitch tips it down.
function headRotation(yaw, pitch, roll) {
  const cy = Math.cos(yaw), sy = Math.sin(yaw);
  const cx = Math.cos(pitch), sx = Math.sin(pitch);
  const cz = Math.cos(roll), sz = Math.sin(roll);
  // R = Ry * Rx * Rz, written out by rows.
  const r = [
    cy * cz + sy * sx * sz, -cy * sz + sy * sx * cz, sy * cx,
    cx * sz, cx * cz, -sx,
    -sy * cz + cy * sx * sz, sy * sz + cy * sx * cz, cy * cx,
  ];
  return {
    mat3: new Float32Array([r[0], r[3], r[6], r[1], r[4], r[7], r[2], r[5], r[8]]),
    mat4: new Float32Array([r[0], r[3], r[6], 0, r[1], r[4], r[7], 0, r[2], r[5], r[8], 0, 0, 0, 0, 1]),
  };
}

const FOV = (22 * Math.PI) / 180;
const PROJ = perspective(FOV, 2, 20);
const VIEW_FULL = translation(0, -0.55, -7.7); // monitor, neck and shoulders
const VIEW_COMPACT = translation(0, -0.97, -6.5); // the monitor alone

// ---------------------------------------------------------------------------
// Shaders (GLSL ES 1.00, valid in both WebGL 1 and 2 contexts)
// ---------------------------------------------------------------------------

const bodyVS = `
attribute vec3 aPos;
attribute vec3 aNrm;
attribute vec3 aCol;
attribute vec2 aFlag;
uniform mat4 uProj;
uniform mat4 uView;
uniform mat4 uHead;
uniform mat3 uHeadRot;
varying vec3 vN;
varying vec3 vCol;
varying vec3 vObj;
varying float vEmit;
void main() {
  vec3 p = aPos;
  vec3 n = aNrm;
  if (aFlag.x > 0.5) {
    p = (uHead * vec4(aPos, 1.0)).xyz;
    n = uHeadRot * aNrm;
  }
  vN = n;
  vCol = aCol;
  vObj = aPos;
  vEmit = aFlag.y;
  gl_Position = uProj * uView * vec4(p, 1.0);
}`;

const bodyFS = `
precision mediump float;
uniform vec3 uAmber;
uniform vec3 uLamp;
uniform vec3 uAccent;
uniform vec3 uRim;
uniform float uSat;
varying vec3 vN;
varying vec3 vCol;
varying vec3 vObj;
varying float vEmit;
float hash(vec3 p) { return fract(sin(dot(p, vec3(12.9898, 78.233, 37.719))) * 43758.5453); }
vec3 tone(vec3 c) { return mix(vec3(dot(c, vec3(0.299, 0.587, 0.114))), c, uSat); }
void main() {
  if (vEmit > 0.5 && vEmit < 2.5) {
    gl_FragColor = vec4(tone(vEmit > 1.5 ? uAmber : uLamp), 1.0);
    return;
  }
  vec3 base = vEmit > 2.5 ? uAccent * vCol.r : vCol;
  vec3 N = normalize(vN);
  float diff = max(dot(N, normalize(vec3(-0.35, 0.8, 0.5))), 0.0);
  float lum = 0.36 + 0.8 * diff;
  // Posterise to a few flat bands.
  lum = floor(lum * 7.0 + 0.5) / 7.0;
  // Grit and the odd rust speck, fixed to the surface.
  float h = hash(floor(vObj * 24.0));
  vec3 col = base * lum * (0.96 + 0.08 * h);
  float khaki = step(0.07, vCol.r - vCol.b);
  if (h > 0.988) col = mix(col, vec3(0.5, 0.31, 0.14) * lum, 0.5 * khaki);
  // Coloured rim light from behind on the left.
  float rim = max(dot(N, normalize(vec3(-0.75, 0.45, -0.35))), 0.0);
  col += uRim * rim * 0.55;
  gl_FragColor = vec4(tone(col), 1.0);
}`;

const screenVS = `
attribute vec3 aPos;
attribute vec2 aUV;
uniform mat4 uProj;
uniform mat4 uView;
uniform mat4 uHead;
varying vec2 vUV;
void main() {
  vUV = aUV;
  gl_Position = uProj * uView * uHead * vec4(aPos, 1.0);
}`;

const screenFS = `
precision mediump float;
uniform sampler2D uTex;
uniform vec2 uGrid;
uniform vec2 uTap;
uniform float uTime;
uniform float uShine;
uniform vec3 uPhosphor;
uniform vec3 uGlass;
varying vec2 vUV;
float cell(vec2 uv) { return texture2D(uTex, uv).r; }
void main() {
  vec2 c = vUV - 0.5;
  vec2 uv = 0.5 + c * (1.0 + 0.1 * dot(c, c));
  // Four taps a quarter of a pixel apart keep thin cells steady as the head turns.
  float on = 0.25 * (cell(uv + uTap) + cell(uv - uTap) + cell(uv + vec2(uTap.x, -uTap.y)) + cell(uv + vec2(-uTap.x, uTap.y)));
  vec2 d = 1.4 / uGrid;
  float glow = 0.25 * (cell(uv + vec2(d.x, 0.0)) + cell(uv - vec2(d.x, 0.0)) + cell(uv + vec2(0.0, d.y)) + cell(uv - vec2(0.0, d.y)));
  float vig = 1.0 - 1.5 * dot(c, c);
  float scan = 0.84 + 0.16 * step(0.5, fract(uv.y * uGrid.y));
  vec3 col = uGlass * vig;
  col += uPhosphor * (on * scan + 0.24 * glow) * (0.95 + 0.05 * sin(uTime * 37.0));
  // Room light on the glass: a soft streak near the top that slides as he turns.
  float streak = max(0.0, 1.0 - abs(uv.x - 0.56 - uShine) * 5.5) * smoothstep(0.17, 0.05, uv.y) * step(0.02, uv.y);
  col += vec3(0.5, 0.62, 0.52) * streak * 0.3;
  gl_FragColor = vec4(col, 1.0);
}`;

const backdropVS = `
attribute vec2 aPos;
varying vec2 vP;
void main() {
  vP = aPos;
  gl_Position = vec4(aPos, 0.0, 1.0);
}`;

// A dim server room: two rack silhouettes with slowly blinking lamps.
const backdropFS = `
precision mediump float;
uniform float uTime;
uniform float uPlain;
uniform vec3 uRack;
uniform vec3 uRack2;
uniform float uSat;
varying vec2 vP;
float hash(vec2 p) { return fract(sin(dot(p, vec2(127.1, 311.7))) * 43758.5453); }
void main() {
  vec2 uv = vP * 0.5 + 0.5;
  vec3 col = vec3(0.012, 0.022, 0.02);
  float rack = (step(0.03, uv.x) * step(uv.x, 0.19) + step(0.83, uv.x) * step(uv.x, 0.98)) * step(0.1, uv.y) * step(uv.y, 0.93);
  col += rack * vec3(0.012, 0.022, 0.02);
  vec2 cells = uv * vec2(20.0, 24.0);
  float h = hash(floor(cells));
  vec2 f = fract(cells) - 0.5;
  float lamp = step(0.84, h) * rack * step(abs(f.x), 0.3) * step(abs(f.y), 0.22);
  float blink = 0.5 + 0.5 * step(0.5, fract(uTime * (0.15 + 0.5 * h) + h * 7.0));
  col += lamp * blink * mix(uRack, uRack2, step(0.95, h)) * 0.5 * (1.0 - uPlain);
  col *= 1.0 - 0.28 * dot(vP, vP);
  gl_FragColor = vec4(mix(vec3(dot(col, vec3(0.299, 0.587, 0.114))), col, uSat), 1.0);
}`;

function compile(gl, type, src) {
  const sh = gl.createShader(type);
  gl.shaderSource(sh, src);
  gl.compileShader(sh);
  if (!gl.getShaderParameter(sh, gl.COMPILE_STATUS)) {
    const log = gl.getShaderInfoLog(sh);
    gl.deleteShader(sh);
    throw new Error("crt head shader: " + log);
  }
  return sh;
}
function link(gl, vs, fs) {
  const p = gl.createProgram();
  gl.attachShader(p, compile(gl, gl.VERTEX_SHADER, vs));
  gl.attachShader(p, compile(gl, gl.FRAGMENT_SHADER, fs));
  gl.linkProgram(p);
  if (!gl.getProgramParameter(p, gl.LINK_STATUS)) throw new Error("crt head program: " + gl.getProgramInfoLog(p));
  return p;
}
const uniforms = (gl, prog, names) => Object.fromEntries(names.map((n) => [n, gl.getUniformLocation(prog, n)]));

// ---------------------------------------------------------------------------
// WebGL renderer (shares the avatar canvas's context with the other heads, so
// it sets every piece of GL state it relies on and leaves none enabled)
// ---------------------------------------------------------------------------

export class CrtHeadRenderer {
  constructor(canvas, gl) {
    this.canvas = canvas;
    this.gl = gl;
    this.cells = new Uint8Array(CRT_COLS * CRT_ROWS);

    this.bodyProg = link(gl, bodyVS, bodyFS);
    this.bodyU = uniforms(gl, this.bodyProg, ["uProj", "uView", "uHead", "uHeadRot", "uAmber", "uLamp", "uAccent", "uRim", "uSat"]);
    this.bodyA = ["aPos", "aNrm", "aCol", "aFlag"].map((n) => gl.getAttribLocation(this.bodyProg, n));
    this.screenProg = link(gl, screenVS, screenFS);
    this.screenU = uniforms(gl, this.screenProg, ["uProj", "uView", "uHead", "uTex", "uGrid", "uTap", "uTime", "uShine", "uPhosphor", "uGlass"]);
    this.screenA = ["aPos", "aUV"].map((n) => gl.getAttribLocation(this.screenProg, n));
    this.backdropProg = link(gl, backdropVS, backdropFS);
    this.backdropU = uniforms(gl, this.backdropProg, ["uTime", "uPlain", "uRack", "uRack2", "uSat"]);
    this.backdropA = gl.getAttribLocation(this.backdropProg, "aPos");

    const robot = buildRobot();
    this.robotCount = robot.length / STRIDE;
    this.robotBuf = gl.createBuffer();
    gl.bindBuffer(gl.ARRAY_BUFFER, this.robotBuf);
    gl.bufferData(gl.ARRAY_BUFFER, robot, gl.STATIC_DRAW);

    // Glass quad: [position 3, uv 2], with v = 0 on the top row of cells.
    const g = GLASS;
    this.glassBuf = gl.createBuffer();
    gl.bindBuffer(gl.ARRAY_BUFFER, this.glassBuf);
    gl.bufferData(gl.ARRAY_BUFFER, new Float32Array([
      -g.x, g.y0, g.z, 0, 1, g.x, g.y0, g.z, 1, 1, g.x, g.y1, g.z, 1, 0,
      -g.x, g.y0, g.z, 0, 1, g.x, g.y1, g.z, 1, 0, -g.x, g.y1, g.z, 0, 0,
    ]), gl.STATIC_DRAW);

    this.quadBuf = gl.createBuffer();
    gl.bindBuffer(gl.ARRAY_BUFFER, this.quadBuf);
    gl.bufferData(gl.ARRAY_BUFFER, new Float32Array([-1, -1, 1, -1, 1, 1, -1, -1, 1, 1, -1, 1]), gl.STATIC_DRAW);

    this.tex = gl.createTexture();
    gl.bindTexture(gl.TEXTURE_2D, this.tex);
    gl.texParameteri(gl.TEXTURE_2D, gl.TEXTURE_MIN_FILTER, gl.NEAREST);
    gl.texParameteri(gl.TEXTURE_2D, gl.TEXTURE_MAG_FILTER, gl.NEAREST);
    gl.texParameteri(gl.TEXTURE_2D, gl.TEXTURE_WRAP_S, gl.CLAMP_TO_EDGE);
    gl.texParameteri(gl.TEXTURE_2D, gl.TEXTURE_WRAP_T, gl.CLAMP_TO_EDGE);
    gl.bindTexture(gl.TEXTURE_2D, null);
  }

  render(state) {
    const gl = this.gl;
    const compact = !!state.compact;
    const size = compact ? CRT_COMPACT_RES : CRT_RES;
    const view = compact ? VIEW_COMPACT : VIEW_FULL;
    const yaw = HEAD_TURN * (state.yaw || 0);
    const rot = headRotation(yaw, HEAD_TURN * (state.pitch || 0), state.roll || 0);
    const pal = paletteFor(state);

    gl.viewport(0, 0, size, size);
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
    gl.uniform3fv(this.backdropU.uRack, pal.rack);
    gl.uniform3fv(this.backdropU.uRack2, pal.rack2);
    gl.uniform1f(this.backdropU.uSat, pal.sat);
    gl.bindBuffer(gl.ARRAY_BUFFER, this.quadBuf);
    gl.enableVertexAttribArray(this.backdropA);
    gl.vertexAttribPointer(this.backdropA, 2, gl.FLOAT, false, 0, 0);
    gl.drawArrays(gl.TRIANGLES, 0, 6);
    gl.disableVertexAttribArray(this.backdropA);

    gl.enable(gl.DEPTH_TEST);
    gl.depthFunc(gl.LEQUAL);

    // Robot.
    gl.useProgram(this.bodyProg);
    gl.uniformMatrix4fv(this.bodyU.uProj, false, PROJ);
    gl.uniformMatrix4fv(this.bodyU.uView, false, view);
    gl.uniformMatrix4fv(this.bodyU.uHead, false, rot.mat4);
    gl.uniformMatrix3fv(this.bodyU.uHeadRot, false, rot.mat3);
    gl.uniform3fv(this.bodyU.uAmber, state.amber || [0.7, 0.54, 0.13]);
    gl.uniform3fv(this.bodyU.uLamp, pal.lamp);
    gl.uniform3fv(this.bodyU.uAccent, pal.accent);
    gl.uniform3fv(this.bodyU.uRim, pal.rim);
    gl.uniform1f(this.bodyU.uSat, pal.sat);
    gl.bindBuffer(gl.ARRAY_BUFFER, this.robotBuf);
    const sizes = [3, 3, 3, 2];
    let offset = 0;
    this.bodyA.forEach((loc, i) => {
      if (loc >= 0) {
        gl.enableVertexAttribArray(loc);
        gl.vertexAttribPointer(loc, sizes[i], gl.FLOAT, false, STRIDE * 4, offset);
      }
      offset += sizes[i] * 4;
    });
    gl.drawArrays(gl.TRIANGLES, 0, this.robotCount);
    for (const loc of this.bodyA) if (loc >= 0) gl.disableVertexAttribArray(loc);

    // Screen.
    paintCrtScreen(this.cells, state);
    gl.activeTexture(gl.TEXTURE0);
    gl.bindTexture(gl.TEXTURE_2D, this.tex);
    gl.pixelStorei(gl.UNPACK_FLIP_Y_WEBGL, false);
    gl.texImage2D(gl.TEXTURE_2D, 0, gl.LUMINANCE, CRT_COLS, CRT_ROWS, 0, gl.LUMINANCE, gl.UNSIGNED_BYTE, this.cells);
    gl.useProgram(this.screenProg);
    gl.uniformMatrix4fv(this.screenU.uProj, false, PROJ);
    gl.uniformMatrix4fv(this.screenU.uView, false, view);
    gl.uniformMatrix4fv(this.screenU.uHead, false, rot.mat4);
    gl.uniform1i(this.screenU.uTex, 0);
    gl.uniform2f(this.screenU.uGrid, CRT_COLS, CRT_ROWS);
    // A quarter of a drawn pixel, in texture units (the glass is about 0.55 of the frame wide).
    const tap = 0.25 / (0.55 * size);
    gl.uniform2f(this.screenU.uTap, tap, tap * (CRT_COLS / CRT_ROWS));
    gl.uniform1f(this.screenU.uTime, state.t || 0);
    gl.uniform1f(this.screenU.uShine, -0.5 * yaw);
    gl.uniform3fv(this.screenU.uPhosphor, pal.phosphor);
    gl.uniform3fv(this.screenU.uGlass, pal.glass);
    gl.bindBuffer(gl.ARRAY_BUFFER, this.glassBuf);
    const [aPos, aUV] = this.screenA;
    if (aPos >= 0) {
      gl.enableVertexAttribArray(aPos);
      gl.vertexAttribPointer(aPos, 3, gl.FLOAT, false, 20, 0);
    }
    if (aUV >= 0) {
      gl.enableVertexAttribArray(aUV);
      gl.vertexAttribPointer(aUV, 2, gl.FLOAT, false, 20, 12);
    }
    gl.drawArrays(gl.TRIANGLES, 0, 6);
    if (aPos >= 0) gl.disableVertexAttribArray(aPos);
    if (aUV >= 0) gl.disableVertexAttribArray(aUV);
    gl.bindTexture(gl.TEXTURE_2D, null);
    gl.disable(gl.DEPTH_TEST);
  }
}

// ---------------------------------------------------------------------------
// Canvas2D fallback: the same robot seen flat from the front. The monitor
// slides a little with the head pose, and the screen is the same cell grid.
// ---------------------------------------------------------------------------

let fallbackCells = null;

export function drawCrtHead2D(ctx, w, h, state) {
  const compact = !!state.compact;
  const u = (compact ? 0.44 : 0.36) * w; // one model unit, in pixels
  const cx = w / 2 + (state.yaw || 0) * 0.25 * u;
  const baseY = (compact ? 0.94 : 0.74) * h - (state.pitch || 0) * 0.2 * u; // neck pivot
  const pal = paletteFor(state);
  const css = (c, k = 1) => {
    const grey = 0.299 * c[0] + 0.587 * c[1] + 0.114 * c[2];
    return `rgb(${c.map((x) => Math.round(255 * Math.min(1, (grey + (x - grey) * pal.sat) * k))).join(",")})`;
  };
  const rect = (x0, y0, x1, y1, col, k) => {
    ctx.fillStyle = css(col, k);
    ctx.fillRect(Math.round(cx + x0 * u), Math.round(baseY - y1 * u), Math.round((x1 - x0) * u), Math.round((y1 - y0) * u));
  };
  ctx.fillStyle = "#03060a";
  ctx.fillRect(0, 0, w, h);
  // Body.
  rect(-1.86, -2.3, 1.86, -0.58, KHAKI, 0.9);
  rect(-0.98, -2.3, 0.98, -0.5, KHAKI);
  rect(-0.46, -2.3, 0.46, -0.78, GUN);
  for (const s of [-1, 1]) rect(Math.min(s * 0.68, s * 0.76), -2.3, Math.max(s * 0.68, s * 0.76), -0.5, pal.accent);
  rect(-0.3, -0.5, 0.3, 0.14, DARK);
  rect(-0.52, -0.34, 0.52, -0.14, KHAKI_LO);
  // Monitor.
  rect(-1, 0.1, 1, 1.85, KHAKI);
  rect(-0.8, 0.47, 0.8, 1.71, DARK);
  rect(-0.78, 0.18, -0.56, 0.38, GUN);
  rect(-0.44, 0.25, -0.38, 0.31, pal.lamp);
  rect(-0.32, 0.25, -0.26, 0.31, state.amber || [0.7, 0.54, 0.13]);
  for (let i = 0; i < 9; i++) rect(0.1 + i * 0.075, 0.19, 0.135 + i * 0.075, 0.37, SLOT);
  rect(-GLASS.x, GLASS.y0, GLASS.x, GLASS.y1, pal.glass);
  // Screen cells.
  if (!fallbackCells) fallbackCells = new Uint8Array(CRT_COLS * CRT_ROWS);
  paintCrtScreen(fallbackCells, state);
  const gx = cx - GLASS.x * u, gy = baseY - GLASS.y1 * u;
  const cw = (2 * GLASS.x * u) / CRT_COLS, ch = ((GLASS.y1 - GLASS.y0) * u) / CRT_ROWS;
  for (let y = 0; y < CRT_ROWS; y++) {
    for (let x = 0; x < CRT_COLS; x++) {
      const val = fallbackCells[y * CRT_COLS + x];
      if (!val) continue;
      ctx.fillStyle = css(pal.phosphor, val / 255);
      ctx.fillRect(Math.floor(gx + x * cw), Math.floor(gy + y * ch), Math.ceil(cw), Math.ceil(ch));
    }
  }
}
