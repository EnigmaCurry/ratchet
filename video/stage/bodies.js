// Bodies for the peanut gallery's cast: the upper body of somebody settled
// into a cinema seat, made for each head in that head's own manner of drawing.
//
//   cyber      a plum uniform with a crossing lapel, in pixels the size of the head's
//   goldeneye  a padded olive flight jacket, a flat-shaded mesh of triangles
//   ratchet    an armoured machine, dark facets with luminous edges
//
// All three sit the same way, on one skeleton, seen from a little above: the
// shoulders slope down from the neck and round over, and each arm either lies
// along an armrest, the forearm coming toward us with the hand on its end, or
// is drawn in across the lap, the hand lying there. Every arm ends in a whole
// hand, whatever it is doing. A hand on an armrest can be lifted to gesture.
// A body is measured in units: across, one unit is the room a body has; down,
// it runs from the foot of the neck (0) to the bottom of the picture (1);
// toward us is the third, which the picture shows as further down and larger.
//
// A body is two transparent pictures: `back` goes behind the head, and `front`,
// the lip of the collar, goes over the neck. They are drawn once and kept;
// draw(light) draws them again when the light from the screen has changed.
// The heads are not drawn here: they are the live avatars (stage/actor.js).

export const BODY_W = 156; // a body's picture, in stage pixels: this wide (its hands reach past its seat),
export const BODY_H = 184; // and as tall as the row of seats

// How each body is built and where its head goes. Sizes are stage pixels
// unless they are in body units (u).
//   head       the size of the avatar's square picture
//   neckAt     where the foot of the neck is in that picture (fractions)
//   neckY      and where on the body it is put (u)
//   headX/Y    a nudge for the head
//   neck       the width of the neck drawn behind the head (u)
//   shoulders  one unit across
//   height     one unit down
//   top        the foot of the neck, from the top of the row
//   collar     how much further up the collar's lip reaches, over the neck (u)
//   under      the collar's lip goes behind the head: for a head that draws
//              no neck of its own, whose chin comes down as far as the collar
//   arms       how this one sits: what the arm on our left and the arm on our
//              right are doing, each a name in ARM_POSES
//   gesture    which of them it gestures with, in turn (0 is on our left)
//   girth      how thick its arms are
export const RIG = {
  // Composed: one hand on the armrest, the other arm in her lap.
  cyber: { head: 86, neckAt: [0.5, 0.93], neckY: 0.044, headX: 0, headY: 0, neck: 0.22, under: true, shoulders: 99, height: 110, top: 74, collar: 0, arms: ["rest", "lap"], gesture: [0], girth: 0.88 },
  // Relaxed, elbows out, a hand on each armrest.
  goldeneye: { head: 100, neckAt: [0.49, 0.72], neckY: 0.02, headX: 0, headY: 0, neck: 0.2, shoulders: 103, height: 110, top: 76, collar: 0, arms: ["rest", "rest"], gesture: [1, 0], girth: 1.06 },
  // Shorter than a person: one arm in its lap, a hand on the outer armrest.
  ratchet: { head: 90, neckAt: [0.5, 0.773], neckY: 0.095, headX: 0, headY: 0, neck: 0.27, shoulders: 101, height: 94, top: 90, collar: 0, arms: ["lap", "rest"], gesture: [1], girth: 1 },
};

// ?silhouette: fill the bodies with one flat colour, to judge how they sit.
export const DEBUG = { silhouette: false };

// The light the screen throws on the row. color: the screen's average colour
// (0 to 1); intensity: how much of it shows on the bodies.
export function lightFrom(color, intensity = 1) {
  const lum = 0.2126 * color[0] + 0.7152 * color[1] + 0.0722 * color[2];
  const top = Math.max(color[0], color[1], color[2], 0.001);
  return {
    gain: Math.max(0.78, Math.min(1.25, 1 + intensity * (lum - 0.3) * 0.7)),
    tint: color.map((v) => 1 + (v / top - 1) * 0.14 * Math.min(1, intensity)),
  };
}

// ---- Shared

const hex = (h) => [parseInt(h.slice(1, 3), 16), parseInt(h.slice(3, 5), 16), parseInt(h.slice(5, 7), 16)];
const mix = (a, b, t) => a.map((v, i) => v + (b[i] - v) * t);
const css = (c, a = 1) => `rgba(${c.map((v) => Math.round(Math.max(0, Math.min(255, v)))).join(",")},${a})`;
const clamp = (v, lo = 0, hi = 1) => Math.max(lo, Math.min(hi, v));
const rand = (n) => {
  const x = Math.sin(n * 127.1 + 311.7) * 43758.5453;
  return x - Math.floor(x);
};
const flip = (pts) => pts.map(([x, y]) => [-x, y]);
const lit = (c, light) => c.map((v, i) => v * light.gain * light.tint[i]);
const CYAN_RIM = hex("#7fe6f2"); // the screen's light on the tops of shoulders
const BURGUNDY = hex("#6a1420"); // the seats' light on the sides
// The key light: in front, above, and a little to our left.
const KEY = (() => {
  const v = [-0.38, -0.55, 0.74];
  const n = Math.hypot(...v);
  return v.map((c) => c / n);
})();

// What an arm can be doing: where its elbow (e) and wrist (w) are, as
// [out from the middle, down, toward us], and what its hand is doing (a name
// in HANDS).
export const ARM_POSES = {
  rest: { e: [0.53, 0.47, 0.02], w: [0.52, 0.47, 0.26], hand: "flat" }, // along the armrest, the fingers over its front edge
  lap: { e: [0.36, 0.62, 0.02], w: [0.18, 0.6, 0.34], hand: "lap" }, // in across the lap, the hand lying on it
  palm: { e: [0.53, 0.47, 0.04], w: [0.45, 0.27, 0.2], hand: "palm" }, // lifted, the hand open and turned up
  point: { e: [0.53, 0.47, 0.04], w: [0.52, 0.2, 0.15], hand: "point" }, // lifted, a finger up at the screen
  fist: { e: [0.53, 0.47, 0.04], w: [0.52, 0.23, 0.16], hand: "fist" }, // lifted, and clenched
};

// What a hand can be doing. f: the way it points, and n: the way its back
// faces, both as [out from the middle, down, toward us]. curl: how far each
// finger (first to little) is bent at its knuckle and its two joints, in
// degrees. thumb: the way each of the thumb's three bones points, as [along
// the hand, out to the thumb's side, up from the back of the hand]. spread:
// how far the fingers fan. contact: 1 when it lies on the armrest.
export const HANDS = {
  flat: { f: [-0.14, 0.1, 0.98], n: [0, -1, 0], curl: [[12, 24, 22], [15, 30, 26], [19, 36, 30], [24, 42, 34]], thumb: [[0.74, 0.62, -0.26], [0.86, 0.44, -0.26], [0.94, 0.16, -0.3]], spread: 1, contact: 1 },
  lap: { f: [-0.76, 0.12, 0.64], n: [0, -1, 0.12], curl: [[12, 22, 18], [15, 27, 22], [18, 32, 26], [22, 38, 30]], thumb: [[0.74, 0.6, -0.3], [0.86, 0.42, -0.3], [0.94, 0.14, -0.32]], spread: 0.8, contact: 1 },
  palm: { f: [0.22, -0.76, -0.6], n: [0, 0.62, -0.78], curl: [[8, 12, 8], [13, 17, 10], [18, 23, 13], [24, 30, 16]], thumb: [[0.5, 0.84, -0.2], [0.66, 0.72, -0.2], [0.8, 0.55, -0.24]], spread: 1.7, contact: 0 },
  point: { f: [-0.03, -0.93, 0.36], n: [0.45, 0, -0.9], curl: [[4, 6, 4], [86, 100, 66], [89, 102, 68], [92, 104, 70]], thumb: [[0.56, 0.42, -0.72], [0.5, -0.42, -0.76], [0.3, -0.85, -0.44]], spread: 0.5, contact: 0 },
  fist: { f: [-0.03, -0.88, 0.47], n: [0.45, 0, -0.9], curl: [[84, 98, 64], [86, 100, 66], [89, 102, 68], [92, 104, 70]], thumb: [[0.56, 0.42, -0.72], [0.5, -0.42, -0.76], [0.3, -0.85, -0.44]], spread: 0.5, contact: 0 },
};
const handOf = (h) => (typeof h === "string" ? HANDS[h] : h);
// Part of the way from one hand to another, joint by joint.
function mixHand(a, b, k) {
  const m = (p, q) => (Array.isArray(p) ? p.map((v, i) => m(v, q[i])) : p + (q - p) * k);
  return { f: m(a.f, b.f), n: m(a.n, b.n), curl: m(a.curl, b.curl), thumb: m(a.thumb, b.thumb), spread: m(a.spread, b.spread), contact: m(a.contact, b.contact) };
}
// Part of the way from one of an arm's poses to another.
export function blendPose(a, b, k) {
  const between = (p, q) => p.map((v, i) => v + (q[i] - v) * k);
  const hand = a.hand && b.hand ? mixHand(handOf(a.hand), handOf(b.hand), k) : k > 0.5 ? b.hand : a.hand;
  return { e: between(a.e, b.e), w: between(a.w, b.w), hand };
}
// Where a point of the body is in the picture, seen from a little above:
// what is nearer us is lower, further out, and larger. [across, down, size].
const project = ([x, y, z]) => [x * (1 + 0.18 * z), y + 0.48 * z, 1 + 0.3 * z];

const SHOULDER = [0.372, 0.222, 0]; // the middle of the deltoid
// The arm's radius at each of its nine points, shoulder to hand.
const RADII = [0.058, 0.098, 0.088, 0.078, 0.085, 0.09, 0.076, 0.062, 0.056];
const ELBOW = 4; // where along it the elbow is

// One arm as a smooth run of points: { x, y, r, t (0 to 8 along it: 4 is the
// elbow, 7 the wrist), nx, ny (across the arm, pointing away from the body),
// tx, ty (along it) }. The run also carries .hand, when the hand shows: where
// the wrist is, how large the hand is, and its shape (as in HANDS).
// side: -1 for the arm on our left, 1 for the one on our right.
export function armPath(side, pose, girth = 1) {
  const between = (p, q, k) => p.map((v, i) => v + (q[i] - v) * k);
  const bow = ([x, y, z]) => [x + 0.016, y, z]; // the upper arm bows out a little
  const joints = [[SHOULDER[0] - 0.072, SHOULDER[1] - 0.067, 0], SHOULDER, bow(between(SHOULDER, pose.e, 0.4)), bow(between(SHOULDER, pose.e, 0.75)), pose.e, between(pose.e, pose.w, 0.33), between(pose.e, pose.w, 0.66), pose.w, between(pose.e, pose.w, 1.1)];
  const P = joints.map((j, i) => {
    const [x, y, k] = project(j);
    return [x, y, RADII[i] * girth * k];
  });
  const pts = [];
  const N = 8;
  for (let i = 0; i < P.length - 1; i++) {
    const [a, b, c, d] = [P[Math.max(0, i - 1)], P[i], P[i + 1], P[Math.min(P.length - 1, i + 2)]];
    for (let k = 0; k < (i === P.length - 2 ? N + 1 : N); k++) {
      const u = k / N;
      const at = (j) => 0.5 * (2 * b[j] + (c[j] - a[j]) * u + (2 * a[j] - 5 * b[j] + 4 * c[j] - d[j]) * u * u + (3 * b[j] - a[j] - 3 * c[j] + d[j]) * u * u * u);
      pts.push({ x: at(0) * side, y: at(1), r: at(2), t: i + u });
    }
  }
  pts.forEach((p, i) => {
    const [q, s] = [pts[Math.max(0, i - 1)], pts[Math.min(pts.length - 1, i + 1)]];
    const len = Math.hypot(s.x - q.x, s.y - q.y) || 1;
    p.tx = (s.x - q.x) / len;
    p.ty = (s.y - q.y) / len;
    p.nx = side * p.ty;
    p.ny = -side * p.tx;
  });
  const shape = handOf(pose.hand);
  pts.kind = !!shape;
  pts.hand = shape && { x: P[7][0] * side, y: P[7][1], k: project(pose.w)[2] * girth, shape };
  return pts;
}

const vec = {
  add: (a, b) => [a[0] + b[0], a[1] + b[1], a[2] + b[2]],
  sub: (a, b) => [a[0] - b[0], a[1] - b[1], a[2] - b[2]],
  mul: (a, k) => [a[0] * k, a[1] * k, a[2] * k],
  dot: (a, b) => a[0] * b[0] + a[1] * b[1] + a[2] * b[2],
  cross: (a, b) => [a[1] * b[2] - a[2] * b[1], a[2] * b[0] - a[0] * b[2], a[0] * b[1] - a[1] * b[0]],
  unit: (a) => {
    const n = Math.hypot(...a) || 1;
    return [a[0] / n, a[1] / n, a[2] / n];
  },
};
// The points round the outside of a set of points, in order.
function hull(points) {
  const p = [...points].sort((a, b) => a[0] - b[0] || a[1] - b[1]);
  const turn = (o, a, b) => (a[0] - o[0]) * (b[1] - o[1]) - (a[1] - o[1]) * (b[0] - o[0]);
  const half = (list) => {
    const out = [];
    for (const q of list) {
      while (out.length > 1 && turn(out[out.length - 2], out[out.length - 1], q) <= 0) out.pop();
      out.push(q);
    }
    out.pop();
    return out;
  };
  return [...half(p), ...half(p.reverse())];
}

// The hand everybody has, measured in middle fingers: [along it from the
// wrist, across toward the thumb, up from its back].
// Where each finger starts (its knuckles lie on an arc, not in a line), how
// long and how wide it is, and which way it fans.
const FINGERS = [
  { root: [1.12, 0.33, 0], len: 0.93, wide: 0.2, splay: 5 },
  { root: [1.17, 0.1, 0.01], len: 1, wide: 0.21, splay: 0 },
  { root: [1.1, -0.13, 0], len: 0.94, wide: 0.2, splay: -5 },
  { root: [0.96, -0.35, -0.02], len: 0.74, wide: 0.16, splay: -11 },
];
const PHALANGES = [0.45, 0.32, 0.23]; // a finger's three bones, as parts of its length
const THUMB = { root: [0.28, 0.4, -0.08], len: 0.72, wide: 0.25, bones: [0.42, 0.33, 0.25] };
// The palm: a wedge, narrow at the wrist and wide at the knuckles, round its
// edge from the wrist's thumb side. Each point is [along, across, the height
// of the back of the hand there, the depth of the palm under it].
const PALM = [
  [0, 0.3, 0.11, -0.17],
  [0.3, 0.5, 0.07, -0.24], // the ball of the thumb
  [0.72, 0.5, 0.08, -0.17],
  [1.06, 0.47, 0.1, -0.13],
  [1.21, 0.33, 0.17, -0.12], // the knuckles
  [1.27, 0.1, 0.2, -0.12],
  [1.19, -0.13, 0.17, -0.12],
  [1.03, -0.36, 0.12, -0.12],
  [0.88, -0.47, 0.05, -0.12],
  [0.45, -0.45, 0.04, -0.14], // the edge of the hand
  [0, -0.32, 0.09, -0.15],
];
const PALM_RIDGE = [0.62, 0.06, 0.21]; // the top of the back of the hand
const VIEW = vec.unit([0, -0.48, 1]); // toward where we watch from

// A hand as solid pieces: the palm, the web of the thumb, and three bones to
// each of the thumb and the fingers. Returns { pieces, hull, contact }, the
// pieces from the furthest to the nearest: { role (palm, web, thumb or
// finger), digit (0 the palm, 1 the thumb, 2 to 5 the fingers), bone, faces:
// [{ pts, shade }], hull }. Shade is 1 for a face in plain light. Points are
// in the body's units. sides: how many sides a finger has. plump: how much
// thicker than life its fingers are, and how much less they fan.
function handMesh(arm, side, tall, sides = 6, plump = 1) {
  const { x: wx, y: wy, k, shape } = arm.hand;
  const size = 0.132 * k; // a middle finger
  const f = vec.unit(shape.f);
  const n = vec.unit(vec.sub(shape.n, vec.mul(f, vec.dot(shape.n, f))));
  const a = vec.cross(n, f); // toward the thumb
  const world = ([u, v, w]) => vec.mul(vec.add(vec.add(vec.mul(f, u), vec.mul(a, v)), vec.mul(n, w)), size);
  const flat = (p) => {
    const z = 1 + 0.3 * p[2];
    return [wx + side * p[0] * z, wy + (p[1] + 0.48 * p[2]) * tall * z];
  };
  const pieces = [];
  // faces: lists of points in the hand's measure; inside: a point within the piece.
  const piece = (role, digit, bone, faces, inside, both = false) => {
    const mid = world(inside);
    const all = [];
    const out = [];
    for (const face of faces) {
      const p = face.map(world);
      all.push(...p);
      const c = vec.mul(p.reduce(vec.add), 1 / p.length);
      let normal = vec.unit(vec.cross(vec.sub(p[1], p[0]), vec.sub(p[p.length - 1], p[0])));
      if (vec.dot(normal, vec.sub(c, mid)) < 0) normal = vec.mul(normal, -1);
      if (both && vec.dot(normal, VIEW) < 0) normal = vec.mul(normal, -1);
      if (vec.dot(normal, VIEW) <= 0.02) continue;
      const bright = Math.max(0, normal[0] * side * KEY[0] + normal[1] * KEY[1] + normal[2] * KEY[2]);
      out.push({ pts: p.map(flat), shade: 0.44 + 0.74 * bright + 0.1 * Math.max(0, -normal[1]), depth: vec.dot(c, VIEW) });
    }
    out.sort((p, q) => p.depth - q.depth);
    pieces.push({ role, digit, bone, faces: out, hull: hull(all.map(flat)), depth: vec.dot(vec.mul(all.reduce(vec.add), 1 / all.length), VIEW) });
  };

  // The palm.
  const top = PALM.map(([u, v, h]) => [u, v, h]);
  const under = PALM.map(([u, v, , d]) => [u, v, d]);
  const faces = [];
  PALM.forEach((_, i) => {
    const j = (i + 1) % PALM.length;
    faces.push([PALM_RIDGE, top[i], top[j]], [[0.55, 0.05, -0.19], under[j], under[i]], [top[i], top[j], under[j], under[i]]);
  });
  piece("palm", 0, 0, faces, [0.6, 0, 0]);

  // A digit: rings round its joints, joined into bones, the last one capped.
  const digit = (role, id, root, dirs, lengths, wide, hint) => {
    const joints = [root];
    dirs.forEach((d, i) => joints.push(vec.add(joints[i], vec.mul(d, lengths[i]))));
    const taper = [1, 0.97, 0.87, 0.74];
    const ring = (at, dir, rx, ry) => {
      const up = vec.unit(vec.cross(dir, hint));
      const over = vec.cross(up, dir);
      return Array.from({ length: sides }, (_, i) => {
        const t = ((i + 0.5) / sides) * 2 * Math.PI;
        return vec.add(at, vec.add(vec.mul(over, rx * Math.cos(t)), vec.mul(up, ry * Math.sin(t))));
      });
    };
    const rings = joints.map((at, i) => {
      const dir = vec.unit(vec.add(dirs[Math.max(0, i - 1)], dirs[Math.min(dirs.length - 1, i)]));
      const bend = clamp(vec.dot(dir, dirs[Math.min(dirs.length - 1, i)]), 0.6, 1); // a bent joint is as thick as a straight one
      return ring(at, dir, (wide / 2) * taper[i], ((wide * 0.44) / bend) * taper[i]);
    });
    const last = dirs[dirs.length - 1];
    const tip = ring(vec.add(joints[3], vec.mul(last, wide * 0.22)), last, wide * 0.2, wide * 0.17);
    for (let b = 0; b < 3; b++) {
      const list = [];
      for (let i = 0; i < sides; i++) list.push([rings[b][i], rings[b][(i + 1) % sides], rings[b + 1][(i + 1) % sides], rings[b + 1][i]]);
      if (b === 2) {
        for (let i = 0; i < sides; i++) list.push([rings[3][i], rings[3][(i + 1) % sides], tip[(i + 1) % sides], tip[i]]);
        list.push(tip);
      }
      piece(role, id, b, list, vec.mul(vec.add(joints[b], joints[b + 1]), 0.5));
    }
    return joints;
  };
  const turn = Math.PI / 180;
  const ease = side < 0 ? 3 * shape.contact : 0; // no two hands lie quite alike
  FINGERS.forEach((fi, i) => {
    const s = (fi.splay * shape.spread * turn) / plump;
    let bent = 0;
    const dirs = shape.curl[i].map((c) => {
      bent += (c + ease) * turn;
      return [Math.cos(bent) * Math.cos(s), Math.cos(bent) * Math.sin(s), -Math.sin(bent)];
    });
    digit("finger", i + 2, fi.root, dirs, PHALANGES.map((p) => p * fi.len), fi.wide * plump, [-Math.sin(s), Math.cos(s), 0]);
  });
  const dirs = shape.thumb.map(vec.unit);
  const thumb = digit("thumb", 1, THUMB.root, dirs, THUMB.bones.map((p) => p * THUMB.len), THUMB.wide * plump, vec.unit(vec.cross([0, 0, 1], dirs[0])));
  // The web between the thumb and the first finger.
  piece("web", 0, 1, [[[0.3, 0.46, 0], thumb[1], [1.02, 0.46, 0]]], [0.5, 0.3, -0.3], true);

  pieces.sort((p, q) => p.depth - q.depth);
  return { pieces, hull: hull(pieces.flatMap((p) => p.hull)), contact: shape.contact };
}

// The outline of a stretch of an arm, as a shape. k: fatter or thinner.
// round: close the upper end with a round cap, as a shoulder has.
function armShape(path, t0, t1, { k = 1, round = false } = {}) {
  const run = path.filter((p) => p.t >= t0 - 1e-6 && p.t <= t1 + 1e-6);
  const outer = run.map((p) => [p.x + p.nx * p.r * k, p.y + p.ny * p.r * k]);
  const inner = run.map((p) => [p.x - p.nx * p.r * k, p.y - p.ny * p.r * k]).reverse();
  const cap = [];
  if (round) {
    const p = run[0];
    for (let a = 0.15; a < 1; a += 0.17) {
      const [co, si] = [Math.cos(a * Math.PI), Math.sin(a * Math.PI)];
      cap.push([p.x + (-p.nx * co - p.tx * si) * p.r * k, p.y + (-p.ny * co - p.ty * si) * p.r * k]);
    }
  }
  return [...outer, ...inner, ...cap];
}

// The point of an arm nearest (x, y), between t0 and t1: how far across the
// arm that is (-1 on the body's side, 0 in the middle, 1 on the outside; more
// is off the arm), and the arm there.
function across(path, x, y, t0 = 0, t1 = 8) {
  let best = null;
  let dist = Infinity;
  for (const p of path) {
    if (p.t < t0 || p.t > t1) continue;
    const d = (x - p.x) ** 2 + (y - p.y) ** 2;
    if (d < dist) (dist = d), (best = p);
  }
  const off = (x - best.x) * best.nx + (y - best.y) * best.ny;
  return { off: ((Math.sign(off) || 1) * Math.sqrt(dist)) / best.r, p: best, gap: Math.sqrt(dist) - best.r };
}

function canvases(scale, pixels) {
  return ["back", "front"].map((part) => {
    const c = document.createElement("canvas");
    c.className = "body " + part + (pixels ? " pixels" : "");
    c.width = Math.round(BODY_W * scale);
    c.height = Math.round(BODY_H * scale);
    return c;
  });
}

// For ?silhouette: what is drawn, in one flat colour.
function flatten(canvas) {
  if (!DEBUG.silhouette) return;
  const ctx = canvas.getContext("2d");
  ctx.globalCompositeOperation = "source-in";
  ctx.fillStyle = "#000";
  ctx.fillRect(0, 0, canvas.width, canvas.height);
  ctx.globalCompositeOperation = "source-over";
}

// ---- cyber: PixelUniformBody

function pixelUniformBody(rig, pixel) {
  const [back, front] = canvases(1 / pixel, true);
  const w = back.width;
  const h = back.height;
  const RAMP = ["#100B20", "#211337", "#352052", "#49306B", "#70509B", "#A580D8"].map(hex);
  const MINT = hex("#52F5D2");
  const BRIGHT = hex("#9FFFF0");
  const METAL = hex("#A8A0BC");
  const NECK = hex("#4a3aa6");
  const X = (x) => (BODY_W / 2 + x * rig.shoulders) / pixel;
  const Y = (y) => (rig.top + y * rig.height) / pixel;
  const ux = (px) => ((px + 0.5) * pixel - BODY_W / 2) / rig.shoulders;
  const uy = (py) => ((py + 0.5) * pixel - rig.top) / rig.height;
  const step = pixel / rig.shoulders; // one pixel, in units
  const SKIN = ["#3f3391", "#5a49bf", "#7b69e0", "#a596f5"].map(hex); // the head's violets
  const CREASE = hex("#2a2068"); // between the fingers
  const OUTLINE = hex("#4fe3ff"); // the head's line, where the light falls

  // A shade of the fabric: whole steps of the ramp in clean areas, the way a
  // sprite is shaded by hand. No dither.
  const tone = (lv) => RAMP[Math.round(clamp(lv, 0, 5))];
  const put = (d, px, py, c) => {
    if (px < 0 || py < 0 || px >= w || py >= h) return;
    const o = (py * w + px) * 4;
    d[o] = c[0];
    d[o + 1] = c[1];
    d[o + 2] = c[2];
    d[o + 3] = 255;
  };
  // Fill a shape, with no smoothing of its edges. shade(x, y, px, py) gives
  // the colour of a pixel, or nothing to leave it.
  const fill = (d, pts, shade) => {
    const P = pts.map(([x, y]) => [X(x), Y(y)]);
    const ys = P.map((p) => p[1]);
    for (let py = Math.max(0, Math.floor(Math.min(...ys))); py <= Math.min(h - 1, Math.ceil(Math.max(...ys))); py++) {
      const yc = py + 0.5;
      const xs = [];
      for (let i = 0; i < P.length; i++) {
        const a = P[i];
        const b = P[(i + 1) % P.length];
        if (a[1] <= yc !== b[1] <= yc) xs.push([a[0] + ((yc - a[1]) / (b[1] - a[1])) * (b[0] - a[0]), a[1] <= yc ? 1 : -1]);
      }
      xs.sort((a, b) => a[0] - b[0]);
      // An outline that crosses itself (a sharply bent arm) is filled all through.
      let wound = 0;
      for (let k = 0; k + 1 < xs.length; k++) {
        wound += xs[k][1];
        if (!wound) continue;
        for (let px = Math.max(0, Math.ceil(xs[k][0] - 0.5)); px <= Math.min(w - 1, Math.floor(xs[k + 1][0] - 0.5)); px++) {
          const c = shade(ux(px), uy(py), px, py);
          if (c) put(d, px, py, c);
        }
      }
    }
  };
  // A stepped line, one pixel thick, only over what is already drawn.
  const seg = (d, a, b, c) => {
    let [x0, y0, x1, y1] = [Math.round(X(a[0])), Math.round(Y(a[1])), Math.round(X(b[0])), Math.round(Y(b[1]))];
    const dx = Math.abs(x1 - x0);
    const dy = -Math.abs(y1 - y0);
    const sx = x0 < x1 ? 1 : -1;
    const sy = y0 < y1 ? 1 : -1;
    let err = dx + dy;
    for (;;) {
      if (x0 >= 0 && y0 >= 0 && x0 < w && y0 < h && d[(y0 * w + x0) * 4 + 3]) put(d, x0, y0, c);
      if (x0 === x1 && y0 === y1) break;
      const e2 = 2 * err;
      if (e2 >= dy) (err += dy), (x0 += sx);
      if (e2 <= dx) (err += dx), (y0 += sy);
    }
  };

  // The trunk: the neck's foot, the slope of the shoulder, and a chest that
  // narrows a little to the waist.
  const TORSO = [[0.115, 0.055], [0.2, 0.072], [0.3, 0.1], [0.345, 0.17], [0.35, 0.32], [0.335, 0.52], [0.315, 0.76], [0.31, 1.03]];
  // The free edge of the lapel that crosses over: from high on the wearer's
  // left of the chest down to the other side of the waist.
  const edgeX = (y) => 0.16 - ((y - 0.06) / 0.97) * 0.36;

  function draw(light, poses) {
    const arms = poses.map((pose, i) => armPath(i ? 1 : -1, pose, rig.girth));
    const L = (light.gain - 1) * 2.2; // the screen's light, in steps of the ramp
    const bctx = back.getContext("2d");
    const img = bctx.createImageData(w, h);
    const d = img.data;

    // The inside of the collar, behind the neck.
    fill(d, [[-0.125, 0.07], [-0.125, 0.02], [-0.095, 0.0], [0.095, 0.0], [0.125, 0.02], [0.125, 0.07]], () => RAMP[1]);
    // The jacket, and the lapel folded across it: a lighter plane of its own,
    // with a thick edge and a deep shadow under it.
    fill(d, [...TORSO, ...flip(TORSO).reverse()], (x, y) => {
      const round = clamp(Math.abs(x) / 0.36);
      let lv = 1.0 + 2.5 * (-0.38 * (x / 0.36) * 0.6 + 0.74 * Math.sqrt(1 - round * round)) - 0.9 * clamp((y - 0.5) / 0.5) + L;
      const e = (x - edgeX(y)) / step; // pixels to the right of the lapel's edge
      if (e < 0) lv = 3.6 - 0.9 * clamp((y - 0.25) / 0.75) - 1.1 * clamp((-x - 0.2) / 0.12) + L;
      if (y < 0.1) lv -= 1.2; // in under the collar
      if (e >= 0 && e < 2.2) lv = 0.6; // the lapel's shadow on the jacket
      else if (e >= 2.2 && e < 4.2) lv = Math.min(lv, 1.5);
      // The arms' shadows: beside the upper arm, and under the forearm.
      for (const arm of arms) {
        if (y < 0.62 && across(arm, x, y, 1.5, 4).gap < step * 2) lv -= 1.1;
        if (y > 0.62) {
          const a = across(arm, x, y - step * 2.5, 4.2, 8);
          if (a.gap < 0) lv -= 1.6;
        }
      }
      // Fabric gathered over the lap: broad shallow folds across the waist.
      const fold = Math.sin((y * 1.9 + x * 0.9) * 13);
      if (y > 0.66 && e > 6) lv += fold > 0.55 ? 0.7 : fold < -0.6 ? -0.8 : 0;
      if (e < 0 && e >= -1.2) return MINT; // the crisp edge
      if (e < -1.2 && e >= -3.4) return tone(4.8 + L); // the fold of the fabric, catching the light
      return tone(lv);
    });
    // Tailoring: a dart from each armpit toward the middle of the chest.
    for (const s of [-1, 1]) {
      seg(d, [s * 0.3, 0.4], [s * 0.17, 0.5], RAMP[1]);
      seg(d, [s * 0.3, 0.4 + step * 1.2], [s * 0.19, 0.5 + step * 1.2], RAMP[4]);
    }
    // The insignia: a triangle pointing down, bright above and dim below, in a silver edge.
    {
      const cx = Math.round(X(0.215));
      const top = Math.round(Y(0.3));
      const half = Math.max(3, Math.round(0.05 / step));
      for (let r = 0; r <= half; r++) {
        for (let k = -(half - r); k <= half - r; k++) {
          const rim = r === 0 || Math.abs(k) === half - r;
          put(d, cx + k, top + r, rim ? METAL : r === 1 ? BRIGHT : r <= half / 2 ? MINT : mix(MINT, RAMP[2], 0.5));
          if (r === half) put(d, cx + k, top + r + 1, RAMP[0]);
        }
      }
    }
    // Fasteners down the crossing edge.
    for (const y of [0.3, 0.46, 0.62]) {
      const px = Math.round(X(edgeX(y))) - 6;
      const py = Math.round(Y(y));
      put(d, px, py, METAL);
      put(d, px + 1, py, METAL);
      put(d, px, py + 1, RAMP[1]);
      put(d, px + 1, py + 1, RAMP[1]);
    }

    // An arm in two parts, each a rounded tube lit from the upper left: the
    // sleeve from the shoulder to the elbow, then the forearm over it and
    // over the body.
    const sleeve = (arm, t0, t1, round) => {
      // In short lengths: the outline of a sharply bent arm folds over itself.
      for (let a = t0; a < t1 - 0.01; a += 0.5) sleevePart(arm, a, Math.min(t1, a + 0.62), t0, t1, round && a === t0);
    };
    const sleevePart = (arm, from, to, t0, t1, round) => {
      fill(d, armShape(arm, from, to, { round }), (x, y) => {
        const a = across(arm, x, y, t0, t1);
        const o = clamp(a.off, -1, 1);
        const bright = o * (a.p.nx * KEY[0] + a.p.ny * KEY[1]) + KEY[2] * Math.sqrt(1 - o * o);
        let lv = 0.9 + 3.3 * bright - 0.8 * clamp((y - 0.55) / 0.45) + L;
        if (a.p.t < 1.2 && o > -0.3) lv += 0.7; // the ridge of the shoulder
        if (Math.abs(a.off) > 1 - (1.1 * step) / a.p.r) return a.off < 0 || y > 0.5 ? RAMP[0] : mix(MINT, RAMP[3], 0.3);
        // Fabric bunched inside the elbow: wedges of shadow and light.
        const bend = a.p.t - ELBOW;
        if (Math.abs(bend) < 0.9 && o < 0.25) {
          const k = Math.sin(bend * 7.5 + o * 2.2);
          lv += k > 0.5 ? 0.9 : k < -0.4 ? -1.2 : 0;
        }
        return tone(lv);
      });
    };
    arms.forEach((arm) => sleeve(arm, 0, ELBOW + 0.3, true));
    for (const s of [-1, 1]) {
      // The seam where the sleeve is set in, piped in mint.
      seg(d, [s * 0.29, 0.1], [s * 0.3, 0.2], mix(MINT, RAMP[3], 0.25));
      seg(d, [s * 0.3, 0.2], [s * 0.31, 0.34], mix(MINT, RAMP[3], 0.45));
    }
    arms.forEach((arm) => sleeve(arm, ELBOW - 0.25, 7.02, false));
    // Hands: the head's violet, built as one shape, the fingers told apart by
    // dark creases, the bright line only along the edges the light reaches.
    arms.forEach((arm, i) => {
      if (!arm.kind) return;
      // Larger than life, as the head is, and so that it reads in so few pixels.
      const mesh = handMesh({ hand: { ...arm.hand, k: arm.hand.k * 1.3 } }, i ? 1 : -1, rig.shoulders / rig.height, 6, 1.3);
      // A fitted cuff, trimmed in the uniform's mint; the hand comes out over it.
      fill(d, armShape(arm, 6.55, 7.05), () => RAMP[1]);
      fill(d, armShape(arm, 6.86, 7.05), () => MINT);
      if (mesh.contact > 0.5) fill(d, mesh.hull.map(([x, y]) => [x + step * 0.5, y + step * 1.6]), () => RAMP[0]); // its shadow on what it lies on
      const part = new Uint8Array(w * h);
      for (const piece of mesh.pieces) {
        for (const face of piece.faces) {
          fill(d, face.pts, (x, y, px, py) => {
            part[py * w + px] = piece.digit + 1;
            return SKIN[face.shade > 1.12 ? 3 : face.shade > 0.9 ? 2 : face.shade > 0.68 ? 1 : 0];
          });
        }
      }
      // The fingers are one shape: a gap a pixel wide between two is a crease.
      const gaps = [];
      for (let py = 1; py < h - 1; py++) {
        for (let px = 1; px < w - 1; px++) {
          if (part[py * w + px]) continue;
          if ((part[py * w + px - 1] && part[py * w + px + 1]) || (part[(py - 1) * w + px] && part[(py + 1) * w + px])) gaps.push(py * w + px);
        }
      }
      for (const at of gaps) {
        part[at] = 1;
        put(d, at % w, Math.floor(at / w), CREASE);
      }
      const gap = new Set(gaps);
      for (let py = 1; py < h - 1; py++) {
        for (let px = 1; px < w - 1; px++) {
          const id = part[py * w + px];
          if (!id || gap.has(py * w + px)) continue;
          const [left, right, up, down] = [part[py * w + px - 1], part[py * w + px + 1], part[(py - 1) * w + px], part[(py + 1) * w + px]];
          if (!left || !up) put(d, px, py, OUTLINE);
          else if (!right || !down) put(d, px, py, CREASE);
          else if (id > 1 && ((right !== id && right > 1) || (down !== id && down > 1))) put(d, px, py, CREASE);
        }
      }
    });

    // Edges: the screen's light along the tops of the shoulders.
    const solid = new Uint8Array(w * h);
    for (let p = 0; p < w * h; p++) solid[p] = d[p * 4 + 3] ? 1 : 0;
    for (let py = 1; py < h; py++) {
      for (let px = 0; px < w; px++) {
        if (solid[py * w + px] && !solid[(py - 1) * w + px] && Math.abs(ux(px)) > 0.14 && uy(py) < 0.3) put(d, px, py, mix(MINT, RAMP[4], 0.3));
      }
    }
    // The neck, in the shadow of the chin.
    fill(d, [[-rig.neck / 2, -0.14], [rig.neck / 2, -0.14], [rig.neck / 2, 0.09], [-rig.neck / 2, 0.09]], (x, y) => mix(NECK, RAMP[1], clamp(0.1 + (y + 0.14) * 1.4, 0, 0.4)));
    bctx.putImageData(img, 0, 0);
    flatten(back);

    // The lip of the standing collar, open in front, with mint along the opening.
    const fctx = front.getContext("2d");
    const fimg = fctx.createImageData(w, h);
    const f = fimg.data;
    const up = rig.collar;
    const HALF = [[0.13, 0.018 - up], [0.072, 0.04 - up], [0.02, 0.052 - up], [0, 0.118], [0.068, 0.104], [0.13, 0.078]];
    for (const s of [-1, 1]) {
      fill(f, s < 0 ? flip(HALF) : HALF, (x, y) => tone(3.6 - 0.35 * s - 1.5 * (x / 0.135) ** 2 - (y > 0.085 ? 0.9 : 0) + L));
      seg(f, [s * 0.13, 0.018 - up], [s * 0.072, 0.04 - up], RAMP[5]);
      seg(f, [s * 0.072, 0.04 - up], [s * 0.02, 0.052 - up], RAMP[5]);
      seg(f, [s * 0.02, 0.052 - up], [s * 0.004, 0.113], MINT);
      seg(f, [s * 0.13, 0.078], [s * 0.068, 0.104], RAMP[0]);
      seg(f, [s * 0.068, 0.104], [0, 0.118], RAMP[0]);
    }
    fctx.putImageData(fimg, 0, 0);
    flatten(front);
  }
  return { back, front, draw };
}

// ---- goldeneye: LowPolyFlightJacketBody

function lowPolyFlightJacketBody(rig) {
  const scale = Math.max(2, Math.ceil(window.devicePixelRatio || 1));
  const [back, front] = canvases(scale, false);
  // The jacket's colour at each brightness, where 1 is the chest facing us.
  const OLIVE = [[0.18, "#191A13"], [0.5, "#303326"], [1.0, "#484B34"], [1.2, "#5D6043"], [1.4, "#797B55"]].map(([t, c]) => [t, hex(c)]);
  const RIB = [[0.18, "#14150f"], [1.0, "#343923"], [1.4, "#565c3c"]].map(([t, c]) => [t, hex(c)]);
  const SHIRT = hex("#171820");
  const METAL = hex("#A59B82");
  const BRASS = hex("#C29A51");
  const SKIN = hex("#b98560");
  const X = (x) => (BODY_W / 2 + x * rig.shoulders) * scale;
  const Y = (y) => (rig.top + y * rig.height) * scale;
  const ramp = (stops, v) => {
    if (v <= stops[0][0]) return stops[0][1];
    for (let i = 1; i < stops.length; i++) if (v <= stops[i][0]) return mix(stops[i - 1][1], stops[i][1], (v - stops[i - 1][0]) / (stops[i][0] - stops[i - 1][0]));
    return stops[stops.length - 1][1];
  };
  const FLESH = [[0.5, "#633E30"], [0.64, "#895640"], [0.8, "#AD775A"], [0.96, "#CA9675"], [1.12, "#DFB18E"], [1.28, "#F1CDA9"]].map(([t, c]) => [t, hex(c)]);

  // The front half of a tube: rings of points round a centre line, joined
  // into triangles. Neighbouring quads are cut the opposite way now and then,
  // and the points wander a little, so the facets are not a grid.
  // sections: { c: [x, y, z], p: [x, y] across the tube, r, rz (its depth) }.
  // n: the points of a ring, less one.
  function tube(sections, n, seed, kind) {
    const rings = sections.map((s, i) =>
      Array.from({ length: n + 1 }, (_, j) => {
        const edge = j === 0 || j === n;
        const last = i === 0 || i === sections.length - 1;
        const a = (Math.PI * (j + (edge ? 0 : (rand(seed + i * 31 + j) - 0.5) * 0.45))) / n;
        const along = last ? 0 : (rand(seed + 7 + i * 17 + j * 3) - 0.5) * 0.02;
        const co = Math.cos(a);
        return [s.c[0] - s.p[0] * s.r * co - s.p[1] * along, s.c[1] - s.p[1] * s.r * co + s.p[0] * along, s.c[2] + s.rz * Math.sin(a)];
      }),
    );
    const tris = [];
    for (let i = 0; i + 1 < rings.length; i++) {
      for (let j = 0; j < n; j++) {
        const [a, b, c, e] = [rings[i][j], rings[i][j + 1], rings[i + 1][j + 1], rings[i + 1][j]];
        if (rand(seed + i * 13 + j * 5) > 0.5) tris.push([a, b, c], [a, c, e]);
        else tris.push([a, b, e], [b, c, e]);
      }
    }
    return tris.map((t) => ({ t, kind }));
  }

  // The trunk: a padded chest, full under the collarbones, pressed in a
  // little where he sits and gathered above the lap.
  const TORSO = [[0.035, 0.13, 0.07], [0.07, 0.25, 0.11], [0.115, 0.33, 0.16], [0.2, 0.365, 0.21], [0.33, 0.36, 0.235], [0.5, 0.345, 0.22], [0.68, 0.33, 0.205], [0.85, 0.325, 0.22], [1.03, 0.315, 0.2]].map(([y, r, rz]) => ({ c: [0, y, 0], p: [1, 0], r, rz }));
  const torso = tube(TORSO, 8, 1, "torso");
  // A sleeve: full round the upper arm, bunched either side of the elbow.
  const at = (arm, t) => arm.reduce((a, b) => (Math.abs(b.t - t) < Math.abs(a.t - t) ? b : a));
  const sleeveOf = (arm, ts, seed, kind, depth) => {
    const s = Math.sign(arm[0].x);
    return tube(
      ts.map((t, i) => {
        const p = at(arm, t);
        const bunch = Math.abs(t - ELBOW) < 1 ? (i & 1 ? 1.07 : 0.93) : 1;
        const r = p.r * bunch * (t < 0.2 ? 0.55 : 1);
        return { c: [p.x, p.y, depth(t)], p: [s * p.nx, s * p.ny], r, rz: r * 1.2 };
      }),
      6,
      seed,
      kind,
    );
  };

  // The collar: a ribbed band round the foot of the neck, lower in front and
  // open at the zip. Its front half, in strips: every other rib is in shade.
  const collar = (up) => {
    const quads = [];
    const N = 26;
    const pt = (j, top) => {
      const a = (Math.PI * j) / N;
      const s = Math.sin(a);
      return top ? [-0.147 * Math.cos(a), -0.015 - up + 0.045 * s, 0.11 * s] : [-0.172 * Math.cos(a), 0.05 + 0.062 * s, 0.15 * s];
    };
    for (let j = 0; j < N; j++) {
      if (j === N / 2 - 1 || j === N / 2) continue; // the opening
      quads.push({ t: [pt(j, true), pt(j + 1, true), pt(j + 1, false), pt(j, false)], kind: "rib", rib: j & 1 });
    }
    return quads;
  };

  // How bright a facet is: a key light from the upper left, a weaker light
  // from in front, more on what faces up. 1 is the chest.
  function shade(face, light) {
    const [a, b, c] = face.t;
    const u = [b[0] - a[0], b[1] - a[1], b[2] - a[2]];
    const v = [c[0] - a[0], c[1] - a[1], c[2] - a[2]];
    let n = [u[1] * v[2] - u[2] * v[1], u[2] * v[0] - u[0] * v[2], u[0] * v[1] - u[1] * v[0]];
    const len = Math.hypot(...n) || 1;
    n = n.map((k) => (k / len) * (n[2] < 0 ? -1 : 1));
    const cx = face.t.reduce((s, p) => s + p[0], 0) / face.t.length;
    const cy = face.t.reduce((s, p) => s + p[1], 0) / face.t.length;
    let val = 0.36 + 0.2 * n[2] + 0.64 * Math.max(0, n[0] * KEY[0] + n[1] * KEY[1] + n[2] * KEY[2]) + 0.32 * Math.max(0, -n[1]);
    // Less light reaches in under the collar, in beside the arms, and low down.
    val *= 1 - 0.25 * clamp((cy - 0.7) / 0.35);
    if (face.kind === "torso") val *= 1 - 0.55 * clamp((Math.abs(cx) - 0.25) / 0.09) * clamp((cy - 0.16) / 0.1) - 0.5 * clamp((0.13 - cy) / 0.08) * clamp(1 - Math.abs(cx) / 0.2);
    if (face.kind === "rib") val *= face.rib ? 0.72 : 1;
    let col = lit(ramp(face.kind === "rib" ? RIB : OLIVE, val), light);
    if (n[1] < -0.4) col = mix(col, CYAN_RIM, 0.2 * clamp((-n[1] - 0.4) / 0.5)); // the screen, on what faces up
    if (Math.abs(n[0]) > 0.6) col = mix(col, BURGUNDY, 0.16 * clamp((Math.abs(n[0]) - 0.6) / 0.4)); // the seats, on what faces sideways
    return col;
  }

  function draw(light, poses) {
    const arms = poses.map((pose, i) => armPath(i ? 1 : -1, pose, rig.girth));
    const uppers = arms.map((arm, i) => sleeveOf(arm, [0, 0.5, 1, 1.5, 2, 2.6, 3.2, 3.6, 4, 4.25], 40 + i * 50, "sleeve", () => 0.03));
    const fores = arms.map((arm, i) => sleeveOf(arm, [3.8, 4.15, 4.5, 5, 5.6, 6.2, 6.8], 140 + i * 50, "forearm", (t) => 0.07 + (t - 4) * 0.05));
    const ctx = back.getContext("2d");
    ctx.clearRect(0, 0, back.width, back.height);
    ctx.lineJoin = "round";
    const olive = (v) => lit(ramp(OLIVE, v), light);
    const poly = (c, pts, col, alpha = 1) => {
      c.beginPath();
      pts.forEach(([x, y], i) => (i ? c.lineTo(X(x), Y(y)) : c.moveTo(X(x), Y(y))));
      c.closePath();
      c.fillStyle = c.strokeStyle = css(col, alpha);
      c.lineWidth = 0.6 * scale;
      c.fill();
      if (alpha === 1) c.stroke(); // closes the hairline between neighbouring facets
    };
    const stroke = (pts, col, width) => {
      ctx.beginPath();
      pts.forEach(([x, y], i) => (i ? ctx.lineTo(X(x), Y(y)) : ctx.moveTo(X(x), Y(y))));
      ctx.strokeStyle = css(col);
      ctx.lineWidth = width * scale;
      ctx.stroke();
    };
    // A shadow that falls only on what is already drawn.
    const shadow = (pts, alpha) => {
      ctx.globalCompositeOperation = "source-atop";
      poly(ctx, pts, [6, 6, 4], alpha);
      ctx.globalCompositeOperation = "source-over";
    };
    // A fold: a dark valley with a lit ridge beside it.
    const fold = (a, b, wide, v = 0.42) => {
      const [dx, dy] = [b[0] - a[0], b[1] - a[1]];
      const len = Math.hypot(dx, dy) || 1;
      const [nx, ny] = [(-dy / len) * wide, (dx / len) * wide];
      poly(ctx, [a, [(a[0] + b[0]) / 2 + nx, (a[1] + b[1]) / 2 + ny], b], olive(v));
      poly(ctx, [a, [(a[0] + b[0]) / 2 - nx * 0.8, (a[1] + b[1]) / 2 - ny * 0.8], b], olive(1.24));
    };

    // Behind the neck: the inside of the collar, then the neck in the chin's shadow.
    poly(ctx, [[-0.148, 0.06], [-0.148, -0.015], [-0.1, -0.04], [0.1, -0.04], [0.148, -0.015], [0.148, 0.06]], lit(ramp(RIB, 0.42), light));
    poly(ctx, [[-rig.neck / 2, -0.16], [rig.neck / 2, -0.16], [rig.neck / 2, 0.08], [-rig.neck / 2, 0.08]], lit(mix(SKIN, hex("#3a2418"), 0.38), light));
    for (const face of torso) poly(ctx, face.t, shade(face, light));

    // The yoke: a seam across each collarbone, the panel above it catching more light.
    for (const s of [-1, 1]) {
      poly(ctx, [[s * 0.1, 0.075], [s * 0.3, 0.12], [s * 0.31, 0.2], [s * 0.075, 0.165]], olive(s < 0 ? 1.27 : 1.14));
      poly(ctx, [[s * 0.1, 0.075], [s * 0.2, 0.097], [s * 0.19, 0.185], [s * 0.075, 0.165]], olive(s < 0 ? 1.18 : 1.05));
      stroke([[s * 0.075, 0.167], [s * 0.19, 0.187], [s * 0.31, 0.202]], olive(0.45), 1.1);
      stroke([[s * 0.078, 0.177], [s * 0.19, 0.197], [s * 0.31, 0.212]], olive(1.25), 0.5);
      // Folds pulled from the armpit across the chest.
      fold([s * 0.315, 0.35], [s * 0.2, 0.43], 0.02);
      fold([s * 0.32, 0.4], [s * 0.24, 0.5], 0.016);
      // Hand pockets: a slanted welt, open toward the middle.
      poly(ctx, [[s * 0.1, 0.66], [s * 0.125, 0.652], [s * 0.225, 0.8], [s * 0.2, 0.808]], olive(1.22));
      poly(ctx, [[s * 0.12, 0.664], [s * 0.13, 0.66], [s * 0.224, 0.797], [s * 0.216, 0.801]], olive(0.34));
    }
    // The jacket gathered above the lap: broad shallow folds.
    fold([-0.26, 0.72], [-0.05, 0.86], 0.03, 0.55);
    fold([0.03, 0.83], [0.25, 0.73], 0.028, 0.55);
    fold([-0.2, 0.9], [0.02, 0.97], 0.026, 0.5);
    // The zip is open to the chest: the shirt shows, in two facets.
    poly(ctx, [[-0.1, 0.03], [0, 0.05], [0, 0.325]], lit(mix(SHIRT, [60, 62, 78], 0.24), light));
    poly(ctx, [[0.1, 0.03], [0, 0.05], [0, 0.325]], lit(SHIRT, light));
    poly(ctx, [[-0.1, 0.03], [0.1, 0.03], [0.06, 0.1], [-0.06, 0.1]], [8, 8, 10], 0.45); // under the chin
    for (const s of [-1, 1]) {
      poly(ctx, [[s * 0.1, 0.03], [s * 0.15, 0.06], [s * 0.02, 0.34], [0, 0.325]], olive(s < 0 ? 1.3 : 1.12)); // the turned edge, which has thickness
      poly(ctx, [[s * 0.15, 0.06], [s * 0.165, 0.075], [s * 0.03, 0.35], [s * 0.02, 0.34]], olive(0.4)); // and a shadow under it
    }
    // The zip: its tape, a bright edge either side, and teeth from each side in turn.
    poly(ctx, [[-0.02, 0.325], [0.02, 0.325], [0.02, 1.03], [-0.02, 1.03]], olive(0.3));
    stroke([[-0.021, 0.335], [-0.021, 1.03]], olive(1.2), 0.5);
    stroke([[0.021, 0.335], [0.021, 1.03]], olive(0.6), 0.5);
    for (let k = 0, y = 0.34; y < 1.03; y += 0.0105, k++) {
      const x = k & 1 ? 0 : -0.009;
      poly(ctx, [[x, y], [x + 0.009, y], [x + 0.009, y + 0.0062], [x, y + 0.0062]], lit(mix(METAL, [40, 38, 30], 0.5 * clamp((y - 0.55) / 0.5) + (k % 3 ? 0 : 0.15)), light));
    }
    for (const s of [-1, 1]) {
      for (let k = 0; k < 18; k++) {
        const t = k / 18;
        const x = s * (0.1 - 0.092 * t);
        const y = 0.035 + 0.285 * t;
        poly(ctx, [[x, y], [x + s * 0.008, y + 0.004], [x + s * 0.004, y + 0.012], [x - s * 0.004, y + 0.008]], lit(mix(METAL, [30, 28, 22], s > 0 ? 0.25 : 0), light));
      }
    }
    // The slider and its pull, hanging where the zip stops.
    poly(ctx, [[-0.024, 0.312], [0.024, 0.312], [0.02, 0.35], [-0.02, 0.35]], lit(mix(METAL, [0, 0, 0], 0.3), light));
    poly(ctx, [[-0.024, 0.312], [0.024, 0.312], [0.018, 0.328], [-0.018, 0.328]], lit(mix(METAL, [255, 255, 255], 0.3), light));
    poly(ctx, [[-0.006, 0.36], [0.022, 0.36], [0.026, 0.43], [-0.01, 0.43]], [6, 6, 4], 0.4);
    poly(ctx, [[-0.013, 0.35], [0.013, 0.35], [0.017, 0.418], [-0.017, 0.418]], lit(mix(METAL, [255, 255, 255], 0.2), light));
    poly(ctx, [[-0.013, 0.35], [0, 0.35], [0, 0.418], [-0.017, 0.418]], lit(mix(METAL, [0, 0, 0], 0.25), light));
    poly(ctx, [[-0.006, 0.385], [0.006, 0.385], [0.006, 0.406], [-0.006, 0.406]], olive(0.3));
    // The chest pocket on the wearer's left stands out from the jacket: its
    // shadow, its body with a lit edge and a dark one, a flap, and a snap.
    poly(ctx, [[0.108, 0.43], [0.31, 0.425], [0.306, 0.6], [0.118, 0.606]], [6, 6, 4], 0.45);
    poly(ctx, [[0.1, 0.415], [0.3, 0.41], [0.296, 0.582], [0.11, 0.588]], olive(0.98));
    poly(ctx, [[0.1, 0.415], [0.3, 0.41], [0.296, 0.582]], olive(1.08));
    stroke([[0.1, 0.415], [0.11, 0.588]], olive(1.3), 0.7);
    stroke([[0.11, 0.588], [0.296, 0.582], [0.3, 0.41]], olive(0.42), 0.9);
    poly(ctx, [[0.092, 0.412], [0.308, 0.406], [0.308, 0.478], [0.2, 0.512], [0.092, 0.484]], [6, 6, 4], 0.5); // under the flap
    poly(ctx, [[0.09, 0.395], [0.31, 0.389], [0.31, 0.458], [0.2, 0.49], [0.09, 0.464]], olive(1.2));
    poly(ctx, [[0.09, 0.395], [0.31, 0.389], [0.2, 0.49]], olive(1.32));
    stroke([[0.09, 0.464], [0.2, 0.49], [0.31, 0.458]], olive(0.6), 0.6);
    ctx.beginPath();
    ctx.arc(X(0.2), Y(0.452), 0.014 * rig.shoulders * scale, 0, 7);
    ctx.fillStyle = css(lit(BRASS, light));
    ctx.fill();
    ctx.beginPath();
    ctx.arc(X(0.196), Y(0.448), 0.006 * rig.shoulders * scale, 0, 7);
    ctx.fillStyle = css(lit(mix(BRASS, [255, 255, 255], 0.55), light));
    ctx.fill();

    // Arms. Each upper arm shades the body beside it; each forearm, bent in
    // across the lap, shades the body and the other arm under it.
    arms.forEach((arm, i) => {
      shadow(armShape(arm, 1.6, 4, { k: 1.18 }), 0.4);
      for (const face of uppers[i]) poly(ctx, face.t, shade(face, light));
      const s = i ? 1 : -1;
      stroke([[s * 0.3, 0.115], [s * 0.325, 0.22], [s * 0.318, 0.36]], olive(0.4), 0.9); // where the sleeve is set in
    });
    arms.forEach((arm, i) => {
      shadow(armShape(arm, 4.3, 8, { k: 1.25 }).map(([x, y]) => [x, y + 0.03]), 0.5);
      for (const face of fores[i]) poly(ctx, face.t, shade(face, light));
      // Fabric caught inside the elbow: wedges of shadow and light.
      const e = at(arm, ELBOW);
      if (at(arm, 7).y < e.y - 0.04) return; // a lifted forearm pulls them out
      const inside = [e.x - e.nx * e.r * 0.85, e.y - e.ny * e.r * 0.85];
      fold(inside, [e.x + e.nx * e.r * 0.25, e.y - 0.045], 0.016, 0.38);
      fold(inside, [e.x + e.nx * e.r * 0.45, e.y + 0.01], 0.015, 0.34);
      fold([inside[0], inside[1] + 0.03], [e.x + e.nx * e.r * 0.2, e.y + 0.07], 0.014, 0.4);
    });
    // Hands, out of knitted cuffs: solid, in flat facets of skin.
    arms.forEach((arm, i) => {
      if (!arm.kind) return;
      const mesh = handMesh(arm, i ? 1 : -1, rig.shoulders / rig.height, 6);
      // The knitted cuff ends at the wrist, and the hand comes out over it.
      poly(ctx, armShape(arm, 6.55, 7.0, { k: 1.08 }), lit(ramp(RIB, 1.05), light));
      for (const t of [6.7, 6.85]) {
        const p = at(arm, t);
        stroke([[p.x - p.nx * p.r * 1.08, p.y - p.ny * p.r * 1.08], [p.x + p.nx * p.r * 1.08, p.y + p.ny * p.r * 1.08]], lit(ramp(RIB, 0.6), light), 0.6);
      }
      if (mesh.contact > 0.02) poly(ctx, mesh.hull.map(([x, y]) => [x + 0.006, y + 0.026]), [10, 2, 4], 0.5 * mesh.contact); // its shadow on the armrest
      for (const piece of mesh.pieces) {
        for (const face of piece.faces) {
          const c = lit(ramp(FLESH, face.shade), light);
          poly(ctx, face.pts, c);
          stroke([...face.pts, face.pts[0]], c, 0.25);
        }
        if (piece.role !== "palm" && piece.role !== "web") stroke([...piece.hull, piece.hull[0]], lit(ramp(FLESH, 0.56), light), 0.3);
      }
    });
    // The row is darker toward the floor.
    const dark = ctx.createLinearGradient(0, Y(0.7), 0, Y(1.03));
    dark.addColorStop(0, "rgba(4,3,6,0)");
    dark.addColorStop(1, "rgba(4,3,6,0.3)");
    ctx.globalCompositeOperation = "source-atop";
    ctx.fillStyle = dark;
    ctx.fillRect(0, 0, back.width, back.height);
    ctx.globalCompositeOperation = "source-over";
    flatten(back);

    const fctx = front.getContext("2d");
    fctx.clearRect(0, 0, front.width, front.height);
    fctx.lineJoin = "round";
    for (const q of collar(rig.collar)) poly(fctx, q.t, shade(q, light));
    flatten(front);
  }
  return { back, front, draw };
}

// ---- ratchet: VectorRobotBody

function vectorRobotBody(rig) {
  const scale = Math.max(2, Math.ceil(window.devicePixelRatio || 1));
  const [back, front] = canvases(scale, false);
  // Armour: black, and steps of blue-grey for the planes that catch light.
  const FACET = ["#020506", "#071114", "#102127", "#19343A", "#24474f"].map(hex);
  const GLOW = { cyan: "#00F6FF", green: "#00FF66", dcyan: "#008F98", dgreen: "#008A42", amber: "#FFAC00", reactor: "#FFEA45" };
  const X = (x) => (BODY_W / 2 + x * rig.shoulders) * scale;
  const Y = (y) => (rig.top + y * rig.height) * scale;
  const tall = rig.shoulders / rig.height; // a unit across, in units down

  // What the machine is made of, in layers from the back. Facets are dark
  // plates; edges are the lines that light up, each one chosen: the plates'
  // other edges stay dark. A layer's plates hide the lines of those behind.
  let layers = [];
  let layer = null;
  const begin = () => layers.push((layer = { facets: [], edges: [] }));
  const F = (pts, f, m = false) => layer.facets.push({ pts, f }) && m && layer.facets.push({ pts: flip(pts), f });
  const E = (pts, c, m = false, thin = false) => layer.edges.push({ pts, c, thin }) && m && layer.edges.push({ pts: flip(pts), c, thin });

  // Everything is laid out again for each pose of the arms.
  const build = (arms) => {
  layers = [];
  // The trunk and its plates.
  begin();
  const HALF = [[0.13, 0.1], [0.3, 0.135], [0.34, 0.22], [0.335, 0.5], [0.305, 0.78], [0.295, 1.03]];
  F([...HALF, ...flip(HALF).reverse()], 0);
  E([[0.13, 0.1], [0.3, 0.135]], "green", true);
  // The abdomen: three plates, each over the next.
  for (let i = 2; i >= 0; i--) {
    const y = 0.7 + 0.11 * i;
    const half = 0.245 - 0.012 * i;
    F([[0, y + 0.02], [half, y], [half - 0.012, y + 0.12], [0, y + 0.15]], i & 1 ? 2 : 1, true);
    F([[half - 0.012, y + 0.12], [0, y + 0.15], [0, y + 0.172], [half - 0.01, y + 0.142]], 3, true); // its thickness
    E([[half, y], [half - 0.012, y + 0.12], [0, y + 0.15]], "dcyan", true);
  }
  // The lower plate, narrowing to the abdomen.
  F([[0, 0.55], [0.2, 0.535], [0.325, 0.45], [0.31, 0.6], [0.225, 0.685], [0, 0.705]], 2, true);
  F([[0.31, 0.6], [0.225, 0.685], [0, 0.705], [0, 0.73], [0.228, 0.71], [0.312, 0.625]], 3, true);
  E([[0.325, 0.45], [0.31, 0.6], [0.225, 0.685], [0, 0.705]], "cyan", true);
  // The breastplate: two broad plates with a bevelled lower edge, and the spine between.
  F([[0.065, 0.135], [0.2, 0.11], [0.2, 0.475], [0.07, 0.435]], 2, true);
  F([[0.2, 0.11], [0.32, 0.165], [0.33, 0.385], [0.2, 0.475]], 1, true);
  F([[0.07, 0.435], [0.2, 0.475], [0.33, 0.385], [0.33, 0.42], [0.2, 0.512], [0.07, 0.47]], 4, true);
  F([[0.2, 0.11], [0.32, 0.165], [0.3, 0.19], [0.2, 0.145]], 3, true); // the top edge, catching the light
  E([[0.065, 0.135], [0.2, 0.11], [0.32, 0.165], [0.33, 0.385], [0.2, 0.475], [0.07, 0.435]], "cyan", true);
  E([[0.07, 0.47], [0.2, 0.512], [0.33, 0.42]], "dcyan", true, true);
  F([[-0.065, 0.135], [0.065, 0.135], [0.07, 0.47], [0, 0.54], [-0.07, 0.47]], 1);
  E([[0.065, 0.135], [0.07, 0.47], [0, 0.54]], "green", true);
  // Power: a coupling under the collar, feeds across the chest, and a cube
  // of light hanging from it.
  const hexagon = Array.from({ length: 7 }, (_, k) => [0.042 * Math.cos((k * Math.PI) / 3), 0.215 + 0.042 * tall * Math.sin((k * Math.PI) / 3)]);
  E(hexagon, "amber");
  E([[0.042, 0.215], [0.09, 0.215], [0.125, 0.18], [0.27, 0.2]], "amber", true, true);
  E([[0, 0.215 + 0.042 * tall], [0, 0.325]], "amber");
  const cube = (k) => [0.04 * Math.sin((k * Math.PI) / 3), 0.375 - 0.04 * tall * Math.cos((k * Math.PI) / 3)];
  E(Array.from({ length: 7 }, (_, k) => cube(k)), "reactor");
  for (const k of [1, 3, 5]) E([[0, 0.375], cube(k)], "reactor", false, true);

  // An arm: the joint set into the body, the upper arm in two plates
  // tapering to a coupling at the elbow, and a forearm shell turned in.
  const middle = (arm, t0, t1) => arm.filter((p) => p.t >= t0 && p.t <= t1).map((p) => [p.x, p.y]);
  const edge = (arm, t0, t1, k) => arm.filter((p) => p.t >= t0 && p.t <= t1).map((p) => [p.x + p.nx * p.r * k, p.y + p.ny * p.r * k]);
  const band = (arm, t, k) => {
    const p = arm.reduce((a, b) => (Math.abs(b.t - t) < Math.abs(a.t - t) ? b : a));
    return [[p.x - p.nx * p.r * k, p.y - p.ny * p.r * k], [p.x + p.nx * p.r * k, p.y + p.ny * p.r * k]];
  };
  const upper = (arm, s) => {
    begin();
    // The joint: dark, with a ring, under the shell.
    const j = [s * 0.325, 0.2];
    F(Array.from({ length: 8 }, (_, k) => [j[0] + 0.05 * Math.cos((k * Math.PI) / 4), j[1] + 0.05 * tall * Math.sin((k * Math.PI) / 4)]), 0);
    E(Array.from({ length: 9 }, (_, k) => [j[0] + 0.032 * Math.cos((k * Math.PI) / 4), j[1] + 0.032 * tall * Math.sin((k * Math.PI) / 4)]), "dgreen", false, true);
    begin();
    F([...edge(arm, 2, 3.75, 1), ...middle(arm, 2, 3.75).reverse()], 2);
    F([...edge(arm, 2, 3.75, -1), ...middle(arm, 2, 3.75).reverse()], 1);
    E(edge(arm, 2, 3.75, 1), "green");
    E(edge(arm, 2, 3.75, -1), "green");
    E(middle(arm, 2.1, 3.7), "dcyan", false, true);
    // The shell over the shoulder: a round of facets about a ridge.
    const c = arm.find((p) => p.t >= 1);
    const rim = Array.from({ length: 9 }, (_, k) => {
      const a = -Math.PI * 0.95 + (k * Math.PI * 2) / 9 + (s < 0 ? 0 : Math.PI * 0.12);
      const r = 0.118 * (k & 1 ? 1 : 0.94);
      return [c.x + r * Math.cos(a), c.y + 0.02 + r * tall * 0.92 * Math.sin(a)];
    });
    const ridge = [c.x - s * 0.012, c.y - 0.035];
    rim.forEach((p, k) => {
      const q = rim[(k + 1) % 9];
      const up = -((p[1] + q[1]) / 2 - c.y) / 0.11; // how far up this facet faces
      const left = -((p[0] + q[0]) / 2 - c.x) / 0.11;
      F([p, q, ridge], clamp(Math.round(1.7 + 1.5 * up + 0.9 * left), 1, 4));
    });
    const runOf = (keep) => {
      const ks = rim.map((p, k) => k).filter((k) => keep(rim[k]));
      const start = ks.find((k) => !ks.includes((k + 8) % 9)) ?? ks[0];
      return Array.from({ length: ks.length }, (_, i) => rim[(start + i) % 9]);
    };
    const top = runOf((p) => p[1] < c.y + 0.04);
    const bottom = runOf((p) => p[1] >= c.y + 0.04);
    E([bottom[bottom.length - 1], ...top, bottom[0]], "cyan");
    E(bottom, "green");
    E([top[1], ridge, top[top.length - 2]], "dcyan", false, true);
  };
  const lower = (arm) => {
    begin();
    // The forearm's shadow on what is under it is drawn with this layer.
    layer.shadow = armShape(arm, 4.3, 7, { k: 1.3 }).map(([x, y]) => [x, y + 0.03]);
    F([...edge(arm, 4.45, 7.1, 1), ...middle(arm, 4.45, 7.1).reverse()], 1);
    F([...edge(arm, 4.45, 7.1, -1), ...middle(arm, 4.45, 7.1).reverse()], 2);
    E(edge(arm, 4.45, 7.1, 1), "green");
    E(edge(arm, 4.45, 7.1, -1), "green");
    E(middle(arm, 4.6, 7.1), "dcyan", false, true);
    E(band(arm, 7.05, 1.05), "cyan");
    // The coupling at the elbow: a collar with a lit ring at each end.
    F(armShape(arm, 3.7, 4.5, { k: 1.14 }), 3);
    E(band(arm, 3.72, 1.14), "cyan");
    E(band(arm, 4.48, 1.14), "cyan");
    E(edge(arm, 3.72, 4.48, 1.14), "dcyan", false, true);
  };
  arms.forEach((arm, i) => upper(arm, i ? 1 : -1));
  arms.forEach((arm) => lower(arm));
  // Hands: an armoured housing for a palm, with a plate set into its back,
  // and three armoured bones to each finger. The outline is bright; what is
  // inside it is dim.
  arms.forEach((arm, i) => {
    if (!arm.kind) return;
    for (const piece of handMesh(arm, i ? 1 : -1, tall, 4).pieces) {
      begin();
      for (const face of piece.faces) F(face.pts, face.shade > 1.05 ? 3 : face.shade > 0.8 ? 2 : 1);
      const round = [...piece.hull, piece.hull[0]];
      if (piece.role === "web") continue;
      if (piece.role === "palm") {
        E(round, "cyan");
        const c = piece.hull.reduce((p, q) => [p[0] + q[0], p[1] + q[1]]).map((v) => v / piece.hull.length);
        E(round.map(([x, y]) => [c[0] + (x - c[0]) * 0.55, c[1] + (y - c[1]) * 0.55]), "dcyan", false, true);
      } else {
        E(round, piece.bone === 0 ? "green" : "cyan", false, true);
      }
    }
  });
  };

  // The mounting ring the neck's rails come down to, and its lit collar.
  const ring = (up) => {
    const top = [[-0.165, 0.065 - up], [-0.085, 0.105 - up], [0, 0.115 - up], [0.085, 0.105 - up], [0.165, 0.065 - up]];
    const foot = [[0.19, 0.125], [0.095, 0.175], [0, 0.187], [-0.095, 0.175], [-0.19, 0.125]];
    return { top, foot };
  };

  const trace = (ctx, pts, close) => {
    ctx.beginPath();
    pts.forEach(([x, y], i) => (i ? ctx.lineTo(X(x), Y(y)) : ctx.moveTo(X(x), Y(y))));
    if (close) ctx.closePath();
  };
  const plate = (ctx, pts, f, light) => {
    // Dark armour, which shows a little of whatever the screen is showing.
    const col = FACET[f].map((v, i) => v * light.gain + f * 5 * (light.gain - 0.7) * light.tint[i]);
    trace(ctx, pts, true);
    ctx.fillStyle = ctx.strokeStyle = css(col);
    ctx.lineWidth = 0.5 * scale;
    ctx.fill();
    ctx.stroke();
  };
  // A lit line, as a vector monitor draws it: a wide faint glow, a narrower
  // saturated one, and a thin bright core. Widths are for a picture 1080 wide.
  const beams = (ctx, list) => {
    const k = scale / 3;
    ctx.globalCompositeOperation = "lighter";
    ctx.lineCap = ctx.lineJoin = "round";
    for (const [width, alpha, white] of [[8.5, 0.12, 0], [4, 0.36, 0], [2, 0.96, 0.3]]) {
      for (const e of list) {
        trace(ctx, e.pts, false);
        ctx.strokeStyle = css(mix(hex(GLOW[e.c]), [255, 255, 255], white), alpha);
        ctx.lineWidth = width * k * (e.thin ? 0.7 : 1);
        ctx.stroke();
      }
    }
    ctx.globalCompositeOperation = "source-over";
  };

  function draw(light, poses) {
    build(poses.map((pose, i) => armPath(i ? 1 : -1, pose, rig.girth)));
    const ctx = back.getContext("2d");
    ctx.clearRect(0, 0, back.width, back.height);
    ctx.lineJoin = "round";
    plate(ctx, [[-rig.neck / 2, -0.14], [rig.neck / 2, -0.14], [rig.neck / 2 + 0.02, 0.11], [-rig.neck / 2 - 0.02, 0.11]], 0, light); // the neck's black cylinder
    layers.forEach((l, i) => {
      if (l.shadow) {
        ctx.globalCompositeOperation = "source-atop";
        trace(ctx, l.shadow, true);
        ctx.fillStyle = "rgba(0,0,0,0.6)";
        ctx.fill();
        ctx.globalCompositeOperation = "source-over";
      }
      for (const f of l.facets) plate(ctx, f.pts, f.f, light);
      if (i === 0) {
        // The trunk is darker toward the floor, under its lines.
        const dark = ctx.createLinearGradient(0, Y(0.65), 0, Y(1.03));
        dark.addColorStop(0, "rgba(0,0,0,0)");
        dark.addColorStop(1, "rgba(0,0,0,0.5)");
        ctx.globalCompositeOperation = "source-atop";
        ctx.fillStyle = dark;
        ctx.fillRect(0, 0, back.width, back.height);
        ctx.globalCompositeOperation = "source-over";
      }
      beams(ctx, l.edges);
      if (i === 0) {
        // The cube's heart.
        const glow = ctx.createRadialGradient(X(0), Y(0.375), 0, X(0), Y(0.375), 0.05 * rig.shoulders * scale);
        glow.addColorStop(0, "rgba(255,234,69,0.55)");
        glow.addColorStop(1, "rgba(255,172,0,0)");
        ctx.globalCompositeOperation = "lighter";
        ctx.fillStyle = glow;
        ctx.fillRect(X(-0.07), Y(0.3), X(0.07) - X(-0.07), Y(0.45) - Y(0.3));
        ctx.globalCompositeOperation = "source-over";
      }
    });
    flatten(back);

    const fctx = front.getContext("2d");
    fctx.clearRect(0, 0, front.width, front.height);
    const { top, foot } = ring(rig.collar);
    for (let i = 0; i < 4; i++) plate(fctx, [top[i], top[i + 1], foot[3 - i], foot[4 - i]], i === 0 ? 3 : i === 1 ? 2 : 1, light);
    beams(fctx, [
      { pts: top, c: "dcyan" },
      { pts: foot, c: "green" },
      ...[1, 2, 3].map((i) => ({ pts: [top[i], foot[4 - i]], c: "dgreen", thin: true })),
      { pts: [top[0], foot[4]], c: "green" },
      { pts: [top[4], foot[0]], c: "green" },
    ]);
    flatten(front);
  }
  return { back, front, draw };
}

// The body for a head, or nothing if that head has none yet. pixel: the size
// of one pixel of cyber's head, in stage pixels.
export function makeBody(head, rig, { pixel = 1 } = {}) {
  if (head === "cyber") return pixelUniformBody(rig, pixel);
  if (head === "goldeneye") return lowPolyFlightJacketBody(rig);
  if (head === "ratchet") return vectorRobotBody(rig);
  return null;
}
