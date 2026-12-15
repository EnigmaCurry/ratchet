// ---------------------------------------------------------------------------
// The "shader" head: a picture drawn by a fragment shader that the bot itself
// wrote (configure_avatar's shader_source), kept in avatar_config.shader.
//
// The source is untrusted: a bot can be talked into writing anything. A
// fragment shader cannot read the page, its storage or the network, so what it
// can do is cost: freeze the graphics card, and with it the tab. Everything
// here is about bounding that.
//
//   * It runs in a WebGL context of its own, never the one the built-in heads
//     share, so losing that context loses nothing else.
//   * It is WebGL 1 (GLSL ES 1.00), where every loop has a constant bound. The
//     bot writes mainImage(); the uniforms and main() are ours, and there are
//     no textures to read.
//   * Before it is shown it is compiled off the main thread where the browser
//     can, then drawn at 16 pixels square, then 64, then larger, each step
//     timed, and it gets the largest size it can draw within BUDGET_MS.
//   * Every frame after that is timed too. One that slows down is given fewer
//     pixels, and at the smallest size it is switched off.
//   * While one is being tried or shown, that is noted in localStorage. A page
//     that froze or crashed leaves the note behind, and the next page to load
//     will not run that shader again.
//   * Thumbnails and chat avatars show one still frame, taken once.
//
// A shader that is switched off, still being tried, or not allowed on this
// server draws nothing here: the caller shows a built-in head instead.
// ---------------------------------------------------------------------------

export const SHADER_MAX_BYTES = 12288;

const BUDGET_MS = 7; // what a frame may take to draw
const PROBE_FAIL_MS = 30; // a 16 or 64 pixel probe slower than this ends the trial
const COMPILE_MS = 5000; // how long compiling may take
const SMALL = [16, 64]; // probe sizes that are never shown
const LEVELS = [128, 192, 256, 384, 512]; // sizes it may be shown at
const STILL = 128; // the size of the still frame for thumbnails
const MAX_PROGRAMS = 4; // compiled shaders kept at once
const MAX_ENTRIES = 32;
const STRIKES = 3; // slow frames in a row, more or less, before it is given fewer pixels
const GUARD_KEY = "ratchet.shaderGuard";
const GUARD_STALE_MS = 10000; // a "running" note older than this was left by a page that died
const GUARD_KEEP_MS = 7 * 24 * 3600 * 1000;

const VERTEX = "attribute vec2 p;\nvoid main() { gl_Position = vec4(p, 0.0, 1.0); }\n";

// What the bot's source is given. Keep in step with configure_avatar's
// description of it (internal/actor/tools.go).
const UNIFORMS = `#ifdef GL_FRAGMENT_PRECISION_HIGH
precision highp float;
#else
precision mediump float;
#endif
uniform vec3 iResolution;
uniform float iTime;
uniform vec3 uMouth;
uniform float uTalk;
uniform float uBusy;
uniform float uListen;
uniform vec2 uGaze;
uniform vec3 uHead;
uniform float uBlink;
uniform float uBrow;
`;
const MAIN = `
void main() {
  vec4 c = vec4(0.0, 0.0, 0.0, 1.0);
  mainImage(c, gl_FragCoord.xy);
  gl_FragColor = vec4(clamp(c.rgb, 0.0, 1.0), 1.0);
}
`;
const UNIFORM_NAMES = ["iResolution", "iTime", "uMouth", "uTalk", "uBusy", "uListen", "uGaze", "uHead", "uBlink", "uBrow"];

// ---------------------------------------------------------------------------
// The source
// ---------------------------------------------------------------------------

// What is wrong with a shader's source before it is ever compiled, or "" if
// nothing. The server makes the same checks (model.ValidateAvatarShader).
export function checkShaderSource(src) {
  if (typeof src !== "string" || !src.trim()) return "the shader source is empty";
  if (src.length > SHADER_MAX_BYTES) return `the shader source is ${src.length} bytes; the limit is ${SHADER_MAX_BYTES}`;
  for (let i = 0, line = 1; i < src.length; i++) {
    const c = src.charCodeAt(i);
    if (c === 10) line++;
    else if (c !== 9 && c !== 13 && (c < 32 || c > 126)) return `line ${line} has a character that GLSL does not allow (only plain ASCII is)`;
  }
  if (/^[ \t]*#[ \t]*(version|extension|pragma|line|include)\b/m.test(src)) return "#version, #extension, #pragma, #line and #include are not allowed";
  if (/\bsampler\w*/.test(src)) return "textures are not available: remove the sampler";
  if (/\bvoid\s+main\s*\(/.test(src)) return "do not define main(): write void mainImage(out vec4 fragColor, in vec2 fragCoord)";
  if (!/\bvoid\s+mainImage\s*\(/.test(src)) return "the shader must define void mainImage(out vec4 fragColor, in vec2 fragCoord)";
  return "";
}

// A short name for a source, for the note in localStorage.
function hashOf(s) {
  let a = 0xdeadbeef, b = 0x41c6ce57;
  for (let i = 0; i < s.length; i++) {
    const c = s.charCodeAt(i);
    a = Math.imul(a ^ c, 2654435761);
    b = Math.imul(b ^ c, 1597334677);
  }
  a = Math.imul(a ^ (a >>> 16), 2246822507) ^ Math.imul(b ^ (b >>> 13), 3266489909);
  b = Math.imul(b ^ (b >>> 16), 2246822507) ^ Math.imul(a ^ (a >>> 13), 3266489909);
  return (b >>> 0).toString(16).padStart(8, "0") + (a >>> 0).toString(16).padStart(8, "0");
}

// The shader in an avatar_config (a JSON string or an object): { src, id }, or
// null. The id is the server's name for this version of the source, which the
// report of how it fared is filed under.
const parsed = new Map();
function shaderOf(avatarConfig) {
  if (!avatarConfig) return null;
  if (typeof avatarConfig === "object") {
    return typeof avatarConfig.shader === "string" && avatarConfig.shader ? { src: avatarConfig.shader, id: String(avatarConfig.shaderId || "") } : null;
  }
  if (typeof avatarConfig !== "string" || avatarConfig.indexOf('"shader"') < 0) return null;
  if (parsed.has(avatarConfig)) return parsed.get(avatarConfig);
  let found = null;
  try {
    const cfg = JSON.parse(avatarConfig);
    if (cfg && typeof cfg.shader === "string" && cfg.shader) found = { src: cfg.shader, id: String(cfg.shaderId || "") };
  } catch {
    found = null;
  }
  if (parsed.size > 24) parsed.clear();
  parsed.set(avatarConfig, found);
  return found;
}

// The part of an avatar_config that decides what the shader head looks like,
// as a string: the same for every bot with the same shader.
export function shaderLookKey(avatarConfig) {
  const sh = shaderOf(avatarConfig);
  return sh ? JSON.stringify({ shader: sh.src, shaderId: sh.id }) : "";
}

// ---------------------------------------------------------------------------
// The note of what is running, in localStorage
// ---------------------------------------------------------------------------

const running = new Set(); // the shaders this page has a "running" note for
let guardTimer = null;
let guardSwept = false;

function guardRead() {
  try {
    const g = JSON.parse(localStorage.getItem(GUARD_KEY) || "{}");
    return g && typeof g === "object" ? g : {};
  } catch {
    return {};
  }
}
function guardWrite(g) {
  try {
    localStorage.setItem(GUARD_KEY, JSON.stringify(g));
  } catch {
    /* no storage: the guard is off */
  }
}
// Once a page: a "running" note that nothing has renewed was left by a page
// that froze or crashed, and becomes "blocked".
function guardSweep() {
  if (guardSwept) return;
  guardSwept = true;
  const g = guardRead(), now = Date.now();
  let changed = false;
  for (const k of Object.keys(g)) {
    const n = g[k] || {};
    if (n.s === "running" && now - (n.at || 0) > GUARD_STALE_MS) {
      g[k] = { s: "blocked", at: now };
      changed = true;
    } else if (now - (n.at || 0) > GUARD_KEEP_MS) {
      delete g[k];
      changed = true;
    }
  }
  if (changed) guardWrite(g);
}
function guardBlocked(key) {
  guardSweep();
  const n = guardRead()[key];
  return !!n && n.s === "blocked";
}
function guardBeat() {
  if (!running.size) return;
  const g = guardRead(), now = Date.now();
  for (const k of running) if (!g[k] || g[k].s !== "blocked") g[k] = { s: "running", at: now };
  guardWrite(g);
}
function guardBegin(key) {
  if (running.has(key)) return;
  running.add(key);
  guardBeat();
  if (!guardTimer && typeof setInterval === "function") guardTimer = setInterval(guardTick, 2000);
}
function guardEnd(key) {
  if (!running.delete(key)) return;
  const g = guardRead();
  if (g[key] && g[key].s === "running") {
    delete g[key];
    guardWrite(g);
  }
}
function guardEndAll() {
  for (const k of Array.from(running)) guardEnd(k);
}
function guardBlock(key) {
  running.delete(key);
  const g = guardRead();
  g[key] = { s: "blocked", at: Date.now() };
  guardWrite(g);
}
// Every two seconds: renew the notes, and drop those for shaders no longer in use.
function guardTick() {
  const now = performance.now();
  for (const e of entries.values()) if (running.has(e.key) && e !== vetting && now - e.lastDrawn > 3000) guardEnd(e.key);
  guardBeat();
  if (!running.size && guardTimer) {
    clearInterval(guardTimer);
    guardTimer = null;
  }
}
// Forget which shaders froze the page, so that they are tried again.
export function resetShaderGuard() {
  try {
    localStorage.removeItem(GUARD_KEY);
  } catch {
    /* no storage */
  }
  for (const e of entries.values()) if (e.stage === "blocked") requeue(e);
}

// ---------------------------------------------------------------------------
// The context of its own
// ---------------------------------------------------------------------------

let allowed = false;
let canvas = null;
let gl = null;
let parallel = null; // KHR_parallel_shader_compile, where there is one
let derivatives = false;
let quad = null;
let glFailed = false;
let losses = 0;
let lastProgram = null; // whose frame is on the canvas

const entries = new Map(); // source -> entry
let vetting = null; // the one entry being compiled or timed
let driver = null; // the animation frame that carries a trial forward
const listeners = [];

function ensureGL() {
  if (gl) return true;
  if (glFailed || typeof document === "undefined") return false;
  if (!canvas) {
    canvas = document.createElement("canvas");
    canvas.width = canvas.height = STILL;
    canvas.addEventListener("webglcontextlost", (ev) => {
      ev.preventDefault();
      contextLost();
    });
    canvas.addEventListener("webglcontextrestored", () => {
      gl = null;
      kick();
    });
  }
  const attrs = { alpha: false, antialias: false, depth: false, stencil: false, preserveDrawingBuffer: true, powerPreference: "low-power" };
  let ctx = null;
  try {
    ctx = canvas.getContext("webgl", attrs) || canvas.getContext("experimental-webgl", attrs);
  } catch {
    ctx = null;
  }
  if (!ctx || (ctx.isContextLost && ctx.isContextLost())) {
    if (!ctx) glFailed = true;
    return false;
  }
  gl = ctx;
  parallel = gl.getExtension("KHR_parallel_shader_compile");
  derivatives = !!gl.getExtension("OES_standard_derivatives");
  quad = gl.createBuffer();
  gl.bindBuffer(gl.ARRAY_BUFFER, quad);
  gl.bufferData(gl.ARRAY_BUFFER, new Float32Array([-1, -1, 1, -1, -1, 1, -1, 1, 1, -1, 1, 1]), gl.STATIC_DRAW);
  gl.disable(gl.DEPTH_TEST);
  gl.disable(gl.BLEND);
  return true;
}

// The driver gave up. Whatever was being drawn is to blame and does not run
// again; everything else is compiled afresh when it is next wanted.
function contextLost() {
  losses++;
  gl = null;
  quad = null;
  const guilty = vetting || lastProgram;
  lastProgram = null;
  vetting = null;
  for (const e of entries.values()) {
    e.program = null;
    if (e === guilty) {
      guardBlock(e.key);
      fail(e, "runtime", "the graphics driver reset while this shader was running");
    } else if (e.status === "compiling" || e.status === "probing") {
      e.status = "queued";
    }
  }
  if (losses >= 3) glFailed = true;
}

// ---------------------------------------------------------------------------
// One shader's trial
// ---------------------------------------------------------------------------

function entryFor(sh) {
  let e = entries.get(sh.src);
  if (e) {
    if (sh.id) e.id = sh.id;
    return e;
  }
  if (entries.size >= MAX_ENTRIES) {
    let oldest = null;
    for (const x of entries.values()) if (x !== vetting && (!oldest || x.lastUsed < oldest.lastUsed)) oldest = x;
    if (oldest) {
      release(oldest);
      guardEnd(oldest.key);
      entries.delete(oldest.src);
    }
  }
  e = {
    src: sh.src, id: sh.id, key: hashOf(sh.src),
    status: "queued", // queued, compiling, probing, ok, failed
    stage: "", message: "", // why it failed: source, webgl, compile, cost, runtime, blocked
    program: null, vs: null, fs: null, u: null, loc: -1,
    step: 0, deadline: 0, best: 0, before: 0,
    res: 0, ms: 0, strikes: 0, good: 0, frames: 0,
    still: null, told: "", lastUsed: 0, lastDrawn: 0,
  };
  entries.set(sh.src, e);
  return e;
}

function release(e) {
  if (gl && e.program) {
    try {
      gl.deleteProgram(e.program);
      if (e.vs) gl.deleteShader(e.vs);
      if (e.fs) gl.deleteShader(e.fs);
    } catch {
      /* a lost context has already dropped them */
    }
  }
  if (lastProgram === e) lastProgram = null;
  e.program = e.vs = e.fs = e.u = null;
}

function requeue(e) {
  release(e);
  e.status = "queued";
  e.stage = e.message = "";
  e.told = "";
  kick();
}

function tell(e) {
  const what = e.status + "|" + e.stage + "|" + e.res;
  if (e.told === what) return;
  e.told = what;
  const result = {
    shaderId: e.id, ok: e.status === "ok", stage: e.stage, message: e.message,
    resolution: e.status === "ok" ? e.res : 0, frameMs: e.status === "ok" ? Math.round(e.ms * 10) / 10 : 0,
  };
  for (const fn of listeners) {
    try {
      fn(result);
    } catch {
      /* a listener's trouble is its own */
    }
  }
}

function fail(e, stage, message) {
  release(e);
  e.status = "failed";
  e.stage = stage;
  e.message = String(message || "").slice(0, 2000);
  if (vetting === e) vetting = null;
  guardEnd(e.key);
  tell(e);
}

// Compiler messages name lines of the whole fragment shader: renumber them to
// lines of the bot's own source.
function ownLines(log, before) {
  return String(log || "")
    .replace(/\0/g, "")
    .replace(/(ERROR|WARNING): (\d+):(\d+)/g, (m, kind, file, line) => `${kind}: line ${Math.max(1, Number(line) - before)}`)
    .trim();
}

function uniformsFrom(state) {
  return {
    time: Number(state.t) || 0,
    open: Number(state.open) || 0, wide: Number(state.wide) || 0, round: Number(state.round) || 0,
    talk: Number(state.talk) || 0, busy: Number(state.busy) || 0, listen: Number(state.hover) || 0,
    gazeX: Number(state.gazeSmoothX) || 0, gazeY: Number(state.gazeSmoothY) || 0,
    yaw: Number(state.yaw) || 0, pitch: Number(state.pitch) || 0, roll: Number(state.roll) || 0,
    blink: Number(state.blinkSmooth) || 0, brow: Number(state.browSmooth) || 0,
  };
}
// The trial draws it with everything going at once, and the still with nothing.
const BUSIEST = { time: 12.9, open: 1, wide: 0.6, round: 0.4, talk: 1, busy: 1, listen: 1, gazeX: 0.5, gazeY: -0.5, yaw: 0.2, pitch: 0.1, roll: 0.05, blink: 0.5, brow: 1 };
const AT_REST = { time: 2, open: 0, wide: 0, round: 0, talk: 0, busy: 0, listen: 0, gazeX: 0, gazeY: 0, yaw: 0, pitch: 0, roll: 0, blink: 0, brow: 0 };

// Draw one frame and wait for it: the milliseconds it took.
function draw(e, size, v) {
  if (canvas.width !== size || canvas.height !== size) {
    canvas.width = size;
    canvas.height = size;
  }
  const t0 = performance.now();
  gl.viewport(0, 0, size, size);
  gl.useProgram(e.program);
  const u = e.u;
  gl.uniform3f(u.iResolution, size, size, 1);
  gl.uniform1f(u.iTime, v.time);
  gl.uniform3f(u.uMouth, v.open, v.wide, v.round);
  gl.uniform1f(u.uTalk, v.talk);
  gl.uniform1f(u.uBusy, v.busy);
  gl.uniform1f(u.uListen, v.listen);
  gl.uniform2f(u.uGaze, v.gazeX, v.gazeY);
  gl.uniform3f(u.uHead, v.yaw, v.pitch, v.roll);
  gl.uniform1f(u.uBlink, v.blink);
  gl.uniform1f(u.uBrow, v.brow);
  gl.bindBuffer(gl.ARRAY_BUFFER, quad);
  gl.enableVertexAttribArray(e.loc);
  gl.vertexAttribPointer(e.loc, 2, gl.FLOAT, false, 0, 0);
  gl.drawArrays(gl.TRIANGLES, 0, 6);
  gl.readPixels(0, 0, 1, 1, gl.RGBA, gl.UNSIGNED_BYTE, PIXEL); // nothing returns until the frame is drawn
  lastProgram = e;
  e.lastDrawn = performance.now();
  return e.lastDrawn - t0;
}
const PIXEL = new Uint8Array(4);

// The largest size the page would show it at.
function wanted() {
  const dpr = (typeof window !== "undefined" && window.devicePixelRatio) || 1;
  const want = Math.min(512, Math.max(256, Math.round(300 * dpr)));
  let last = LEVELS.length - 1;
  while (last > 0 && LEVELS[last] > want) last--;
  return last;
}

// One step of a trial. Each step is short, and there is a frame between steps.
function advance(e) {
  if (e.status === "queued") {
    if (vetting && vetting !== e) return;
    const wrong = checkShaderSource(e.src);
    if (wrong) return fail(e, "source", wrong);
    if (guardBlocked(e.key)) return fail(e, "blocked", "this shader froze or crashed the page the last time it ran, so it is switched off");
    if (!ensureGL()) {
      if (glFailed) fail(e, "webgl", "this browser has no WebGL context to spare for a custom shader");
      return;
    }
    // Room for it: drop the compiled shader that was used longest ago.
    let have = 0, oldest = null;
    for (const x of entries.values()) {
      if (!x.program || x === e) continue;
      have++;
      if (!oldest || x.lastUsed < oldest.lastUsed) oldest = x;
    }
    if (have >= MAX_PROGRAMS && oldest) release(oldest);
    vetting = e;
    guardBegin(e.key);
    const head = (derivatives ? "#extension GL_OES_standard_derivatives : enable\n" : "") + UNIFORMS;
    e.before = head.split("\n").length - 1;
    e.vs = gl.createShader(gl.VERTEX_SHADER);
    gl.shaderSource(e.vs, VERTEX);
    gl.compileShader(e.vs);
    e.fs = gl.createShader(gl.FRAGMENT_SHADER);
    try {
      gl.shaderSource(e.fs, head + e.src + MAIN);
    } catch (err) {
      return fail(e, "compile", String((err && err.message) || err));
    }
    gl.compileShader(e.fs);
    e.program = gl.createProgram();
    gl.attachShader(e.program, e.vs);
    gl.attachShader(e.program, e.fs);
    gl.linkProgram(e.program);
    e.status = "compiling";
    e.deadline = performance.now() + COMPILE_MS;
    return;
  }
  if (e.status === "compiling") {
    if (parallel && !gl.getProgramParameter(e.program, parallel.COMPLETION_STATUS_KHR)) {
      if (performance.now() > e.deadline) fail(e, "compile", `the shader took more than ${COMPILE_MS / 1000} seconds to compile`);
      return;
    }
    if (!gl.getProgramParameter(e.program, gl.LINK_STATUS)) {
      const log = gl.getShaderParameter(e.fs, gl.COMPILE_STATUS) ? gl.getProgramInfoLog(e.program) : gl.getShaderInfoLog(e.fs);
      return fail(e, "compile", ownLines(log, e.before) || "the shader did not compile");
    }
    e.u = {};
    for (const name of UNIFORM_NAMES) e.u[name] = gl.getUniformLocation(e.program, name);
    e.loc = gl.getAttribLocation(e.program, "p");
    e.status = "probing";
    e.step = 0;
    e.best = 0;
    return;
  }
  if (e.status === "probing") {
    guardBeat();
    // The small sizes first: a shader too slow at these is never drawn larger.
    if (e.step < SMALL.length) {
      const size = SMALL[e.step];
      draw(e, size, BUSIEST); // the first frame at a size pays for setting it up
      const ms = draw(e, size, BUSIEST);
      if (ms > PROBE_FAIL_MS) return fail(e, "cost", `too slow: ${ms.toFixed(0)} ms to draw ${size} by ${size} pixels`);
      e.step++;
      return;
    }
    const level = e.step - SMALL.length, top = wanted();
    if (level <= top) {
      const size = LEVELS[level];
      draw(e, size, BUSIEST);
      const ms = Math.min(draw(e, size, BUSIEST), draw(e, size, BUSIEST)); // the lower of two, for a steadier reading
      if (ms <= BUDGET_MS + 1) {
        e.best = size;
        e.ms = ms;
        // Not the next size up if that would plainly be too slow.
        const next = LEVELS[level + 1];
        if (level < top && ms * ((next * next) / (size * size)) <= 3 * BUDGET_MS) {
          e.step++;
          return;
        }
      } else if (!e.best) {
        // Even the smallest size is over: a little is let pass, more is not.
        if (ms > 2 * BUDGET_MS) return fail(e, "cost", `too slow: ${ms.toFixed(0)} ms a frame at ${size} by ${size} pixels, and the limit is ${2 * BUDGET_MS}`);
        e.best = size;
        e.ms = ms;
      }
    }
    // The still frame for thumbnails, and it is ready.
    draw(e, STILL, AT_REST);
    if (!e.still) {
      e.still = document.createElement("canvas");
      e.still.width = e.still.height = STILL;
    }
    const c2 = e.still.getContext("2d");
    if (c2) c2.drawImage(canvas, 0, 0, STILL, STILL);
    e.res = e.best;
    e.strikes = e.good = e.frames = 0;
    e.status = "ok";
    e.stage = e.message = "";
    vetting = null;
    tell(e);
  }
}

// Carry trials forward, one step a frame, until none is waiting.
function kick() {
  if (driver || typeof requestAnimationFrame !== "function") return;
  driver = requestAnimationFrame(step);
}
function step() {
  driver = null;
  if (!allowed) return;
  let next = vetting;
  if (!next) for (const e of entries.values()) if (e.status === "queued" && performance.now() - e.lastUsed < 5000) { next = e; break; }
  if (!next) return;
  try {
    advance(next);
  } catch (err) {
    fail(next, "compile", String((err && err.message) || err));
  }
  if (vetting || Array.from(entries.values()).some((e) => e.status === "queued" && performance.now() - e.lastUsed < 5000)) kick();
}

// A frame it has just drawn. A few very slow frames count against it, and so
// does being a little over for a second or so: either way it is given fewer pixels.
function watch(e, ms) {
  e.ms += (ms - e.ms) * 0.1;
  e.frames++;
  if (ms > 3 * BUDGET_MS) {
    e.strikes += ms > 400 ? STRIKES : 1;
    e.good = 0;
  } else if (++e.good >= 60) {
    e.good = 0;
    if (e.strikes > 0) e.strikes--;
  }
  if (e.strikes >= STRIKES) lower(e, ms);
  else if (e.frames > 30 && e.ms > (e.res === LEVELS[0] ? 2 : 1.5) * BUDGET_MS) lower(e, e.ms); // (the smallest size has the slack its trial gave it)
}

// Give it the largest smaller size at which a frame that took `ms` would have
// been quick enough, going by its pixels. If even the smallest would not be,
// it is switched off.
function lower(e, ms) {
  const was = e.res;
  e.strikes = e.good = e.frames = 0;
  for (let at = LEVELS.indexOf(was) - 1; at >= 0; at--) {
    const guess = ms * ((LEVELS[at] * LEVELS[at]) / (was * was));
    if (guess <= (at ? 1 : 2) * BUDGET_MS) {
      e.res = LEVELS[at];
      e.ms = guess;
      tell(e);
      return;
    }
  }
  fail(e, "runtime", `it became too slow while running: ${ms.toFixed(0)} ms for a frame at ${was} by ${was} pixels`);
}

// ---------------------------------------------------------------------------
// What the avatar asks for
// ---------------------------------------------------------------------------

// Whether this server lets bots' shaders run at all. Off until told otherwise.
export function setShadersAllowed(on) {
  on = !!on;
  if (on === allowed) return;
  allowed = on;
  if (on) kick();
  else guardEndAll();
}
export function shadersAllowed() {
  return allowed;
}

// Be told how each shader fares: { shaderId, ok, stage, message, resolution, frameMs }.
export function onShaderResult(fn) {
  if (typeof fn === "function") listeners.push(fn);
}

// This frame of the shader in `state.avatarConfig`, as a canvas to copy from,
// or null if there is none to show. A compact state gets the still frame.
export function shaderFrame(state) {
  if (!allowed) return null;
  const sh = shaderOf(state.avatarConfig);
  if (!sh) return null;
  const e = entryFor(sh);
  e.lastUsed = performance.now();
  if (state.compact) {
    if (e.status === "queued") kick();
    return e.status === "ok" ? e.still : null;
  }
  if (e.status === "ok" && !e.program) e.status = "queued"; // its place was given to another: compile it again
  if (e.status !== "ok") {
    if (e.status !== "failed") kick();
    return null;
  }
  if (!gl) return null;
  guardBegin(e.key);
  let ms;
  try {
    ms = draw(e, e.res, uniformsFrom(state));
  } catch {
    return null;
  }
  watch(e, ms);
  return e.status === "ok" ? canvas : null;
}

// Where a config's shader stands: "off" (none, or not allowed here),
// "pending", "ok" or "failed".
export function shaderState(avatarConfig) {
  const sh = shaderOf(avatarConfig);
  if (!allowed || !sh) return "off";
  const e = entries.get(sh.src);
  if (!e) return "pending";
  return e.status === "ok" || e.status === "failed" ? e.status : "pending";
}

// The same, with the detail: { state, stage, message, resolution, frameMs }.
export function shaderInfo(avatarConfig) {
  const sh = shaderOf(avatarConfig), state = shaderState(avatarConfig);
  const e = sh ? entries.get(sh.src) : null;
  return {
    state,
    stage: e && state === "failed" ? e.stage : "",
    message: e && state === "failed" ? e.message : "",
    resolution: e && state === "ok" ? e.res : 0,
    frameMs: e && state === "ok" ? Math.round(e.ms * 10) / 10 : 0,
  };
}

// The 2D fallback: copy the frame onto a 2D canvas. False if there was none.
export function drawShaderHead2D(ctx, w, h, state) {
  const frame = shaderFrame(state);
  if (!frame) return false;
  ctx.imageSmoothingEnabled = true;
  ctx.drawImage(frame, 0, 0, w, h);
  return true;
}

// Copies the shader's frame into the WebGL context the built-in heads share.
export class ShaderHeadPresenter {
  constructor(target, ctx) {
    this.canvas = target;
    this.gl = ctx;
    const make = (type, src) => {
      const s = ctx.createShader(type);
      ctx.shaderSource(s, src);
      ctx.compileShader(s);
      if (!ctx.getShaderParameter(s, ctx.COMPILE_STATUS)) throw new Error(ctx.getShaderInfoLog(s) || "shader presenter failed to compile");
      return s;
    };
    this.prog = ctx.createProgram();
    ctx.attachShader(this.prog, make(ctx.VERTEX_SHADER, "attribute vec2 p;\nvarying vec2 uv;\nvoid main() { uv = vec2(0.5 + 0.5 * p.x, 0.5 - 0.5 * p.y); gl_Position = vec4(p, 0.0, 1.0); }\n"));
    ctx.attachShader(this.prog, make(ctx.FRAGMENT_SHADER, "precision mediump float;\nvarying vec2 uv;\nuniform sampler2D frame;\nvoid main() { gl_FragColor = vec4(texture2D(frame, uv).rgb, 1.0); }\n"));
    ctx.linkProgram(this.prog);
    if (!ctx.getProgramParameter(this.prog, ctx.LINK_STATUS)) throw new Error(ctx.getProgramInfoLog(this.prog) || "shader presenter failed to link");
    this.loc = ctx.getAttribLocation(this.prog, "p");
    this.uFrame = ctx.getUniformLocation(this.prog, "frame");
    this.buf = ctx.createBuffer();
    ctx.bindBuffer(ctx.ARRAY_BUFFER, this.buf);
    ctx.bufferData(ctx.ARRAY_BUFFER, new Float32Array([-1, -1, 1, -1, -1, 1, -1, 1, 1, -1, 1, 1]), ctx.STATIC_DRAW);
    this.tex = ctx.createTexture();
    ctx.bindTexture(ctx.TEXTURE_2D, this.tex);
    ctx.texParameteri(ctx.TEXTURE_2D, ctx.TEXTURE_MIN_FILTER, ctx.LINEAR);
    ctx.texParameteri(ctx.TEXTURE_2D, ctx.TEXTURE_MAG_FILTER, ctx.LINEAR);
    ctx.texParameteri(ctx.TEXTURE_2D, ctx.TEXTURE_WRAP_S, ctx.CLAMP_TO_EDGE);
    ctx.texParameteri(ctx.TEXTURE_2D, ctx.TEXTURE_WRAP_T, ctx.CLAMP_TO_EDGE);
    ctx.bindTexture(ctx.TEXTURE_2D, null);
  }

  // Draw the frame, sizing the canvas to it. False if there was no frame, and
  // then nothing has been touched.
  render(state) {
    const frame = shaderFrame(state);
    if (!frame) return false;
    const g = this.gl, cv = this.canvas;
    if (cv.width !== frame.width || cv.height !== frame.height) {
      cv.width = frame.width;
      cv.height = frame.height;
    }
    g.viewport(0, 0, cv.width, cv.height);
    g.disable(g.BLEND);
    g.disable(g.CULL_FACE);
    g.disable(g.DEPTH_TEST);
    g.useProgram(this.prog);
    g.activeTexture(g.TEXTURE0);
    g.bindTexture(g.TEXTURE_2D, this.tex);
    g.texImage2D(g.TEXTURE_2D, 0, g.RGBA, g.RGBA, g.UNSIGNED_BYTE, frame);
    g.uniform1i(this.uFrame, 0);
    g.bindBuffer(g.ARRAY_BUFFER, this.buf);
    g.enableVertexAttribArray(this.loc);
    g.vertexAttribPointer(this.loc, 2, g.FLOAT, false, 0, 0);
    g.drawArrays(g.TRIANGLES, 0, 6);
    g.disableVertexAttribArray(this.loc);
    g.bindTexture(g.TEXTURE_2D, null);
    return true;
  }
}

// A page that is closed or hidden in the ordinary way takes its notes with it,
// so that only a page that died leaves one behind.
if (typeof window !== "undefined" && typeof window.addEventListener === "function") {
  window.addEventListener("pagehide", guardEndAll);
  if (typeof document !== "undefined") {
    document.addEventListener("visibilitychange", () => {
      if (document.hidden) guardEndAll();
    });
  }
}
