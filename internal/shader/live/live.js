// Ratchet's live Shader view: the page a Pod serves (through its services
// file, written by the shader_view bot tool) and a Webview tile shows, on the
// owner's own graphics card. It draws a bot's GLSL ES 3.00 mainImage file
// continuously and reloads it whenever the file changes.
//
// It compiles exactly what the shader tools compile: wrap() is Go's
// shader.Wrap, with the same wrapper_prefix.glsl and wrapper_suffix.glsl (the
// server writes them into config.js), and mapLog() is shader.MapLog; a shared
// fixture (internal/shader/testdata/live_parity.json) holds both to the same
// output. The uniforms are the tools' too (iFrame = round(iTime * 60), a fixed
// iDate), except iMouse, which follows the pointer here.
//
// The shader is untrusted. It runs on the Pod's isolated preview origin, in a
// WebGL context of its own, under the avatar's hang guard (shader-guard.js,
// a copy of web/shader-guard.js): a timed trial before it is shown, every
// frame timed after, fewer pixels when it slows, off when even the fewest are
// too slow, and a note in localStorage that keeps a shader that froze the page
// from running at the next load.
//
// Everything above start() is pure, for node --test (web/shader-view.test.mjs).

import { COMPILE_MS, SMALL, createGuardNotes, hashOf, newWatch, probeLevel, probeSmall, watchFrame } from "./shader-guard.js";

export const SOURCE_USER = 0;
export const SOURCE_MAIN = 1;
export const SOURCE_PREFIX = 2;
export const MAX_SOURCE_BYTES = 64 << 10;
export const MAX_LOG_BYTES = 16 << 10;
export const MAX_WIDTH = 1920;
export const MAX_HEIGHT = 1080;
export const FRAME_RATE = 60;
export const POLL_MS = 1000;
export const SCALES = Object.freeze([0.25, 0.375, 0.5, 0.75, 1]);
const GUARD_KEY = "ratchet.shaderViewGuard";

// ---------------------------------------------------------------------------
// The wrapper and the compile log (Go: shader.Wrap, shader.MapLog)
// ---------------------------------------------------------------------------

const VERSION_LINE = /^\s*#\s*version\b/;

// The bot's file as a complete fragment shader: a "#version" line is blanked
// (the wrapper supplies it), keeping line numbers, and "#line" markers make
// compiler messages carry the file's own line numbers.
export function wrap(src, prefix, suffix) {
  const lines = String(src).split("\n").map((l) => (VERSION_LINE.test(l) ? "" : l));
  let out = prefix;
  if (!prefix.endsWith("\n")) out += "\n";
  out += `#line 1 ${SOURCE_USER}\n`;
  out += lines.join("\n");
  out += `\n#line 1 ${SOURCE_MAIN}\n`;
  out += suffix;
  return out;
}

const LOG_LINE = /^(ERROR|WARNING):\s*(\d+):(\d+):\s?(.*)$/;
const goTrim = (s) => s.replace(/^[\s\x85\xa0]+|[\s\x85\xa0]+$/g, "");

// A GLSL info log with each message naming the bot's file and line, and that
// line quoted; messages in the wrapper are labelled as such.
export function mapLog(log, path, src, maxBytes = MAX_LOG_BYTES) {
  log = goTrim(String(log || "").replace(/\0/g, ""));
  if (!log) return "";
  const srcLines = String(src).split("\n");
  let b = "";
  for (const raw of log.split("\n")) {
    const line = raw.replace(/[\r ]+$/, "");
    if (!line) continue;
    const m = LOG_LINE.exec(line);
    if (!m) {
      b += line + "\n";
    } else {
      const kind = m[1].toLowerCase();
      const srcNo = Number(m[2]), lineNo = Number(m[3]);
      const msg = goTrim(m[4]);
      if (srcNo === SOURCE_USER) {
        if (lineNo >= 1 && lineNo <= srcLines.length) {
          b += `${path}:${lineNo}: ${kind}: ${msg}\n`;
          b += `${String(lineNo).padStart(6)} | ${srcLines[lineNo - 1].replace(/\r+$/, "")}\n`;
        } else {
          b += `${path}: ${kind}: ${msg}\n`;
        }
      } else if (srcNo === SOURCE_MAIN) {
        b += `(wrapper main(), which calls mainImage(fragColor, gl_FragCoord.xy)): ${kind}: ${msg}\n`;
      } else if (srcNo === SOURCE_PREFIX) {
        b += `(wrapper prefix, line ${lineNo}): ${kind}: ${msg}\n`;
      } else {
        b += line + "\n";
      }
    }
    if (b.length > maxBytes) break;
  }
  let out = b.replace(/\n+$/, "");
  if (out.length > maxBytes) out = out.slice(0, maxBytes) + "\n…(log truncated)";
  return out;
}

// What is wrong with the file before it is compiled (Go: shader.ValidateSource), or "".
export function checkSource(src) {
  if (!src) return "shader file is empty";
  const n = new TextEncoder().encode(src).length;
  if (n > MAX_SOURCE_BYTES) return `shader file is ${n} bytes; the limit is ${MAX_SOURCE_BYTES}`;
  if (src.indexOf("\0") >= 0) return "shader file contains a NUL byte (not a text file?)";
  if (src.indexOf("mainImage") < 0) return "shader file does not define mainImage: write `void mainImage(out vec4 fragColor, in vec2 fragCoord)` (see the shader convention)";
  return "";
}

// The shader file named by the page's ?src=, or "" when it is not a plain
// /workspace path (the Pod's server checks it again).
export function srcFromSearch(search) {
  let p = "";
  try {
    p = new URLSearchParams(search || "").get("src") || "";
  } catch {
    return "";
  }
  if (p.length > 1024 || !p.startsWith("/workspace/") || /[\0\r\n]/.test(p)) return "";
  if (p.split("/").some((seg) => seg === ".." || seg === ".")) return "";
  return p;
}

// ---------------------------------------------------------------------------
// The uniforms
// ---------------------------------------------------------------------------

// Every uniform for a frame at time `t` of `width` x `height` pixels, as the
// shader tools set them, with `mouse` (mouseUniform's) as iMouse.
export function uniformsAt(t, width, height, mouse) {
  return {
    iResolution: [width, height, 1],
    iTime: t,
    iTimeDelta: 1 / FRAME_RATE,
    iFrameRate: FRAME_RATE,
    iFrame: Math.round(t * FRAME_RATE),
    iMouse: mouse || [0, 0, 0, 0],
    iDate: [2000, 0, 1, t],
  };
}

// The clock: iTime runs while it is not paused.
export function newClock(now) {
  return { base: 0, since: now, paused: false };
}
export function clockTime(c, now) {
  return c.paused ? c.base : c.base + Math.max(0, now - c.since) / 1000;
}
export function clockPause(c, now) {
  if (!c.paused) {
    c.base = clockTime(c, now);
    c.paused = true;
  }
}
export function clockResume(c, now) {
  if (c.paused) {
    c.since = now;
    c.paused = false;
  }
}
export function clockRestart(c, now) {
  c.base = 0;
  c.since = now;
}

// The pointer as iMouse, Shadertoy's way: xy is where the pointer was while a
// button was down, zw where it was pressed; z is negative once it is released,
// and w is positive only in the first frame drawn after the press.
export function newMouse() {
  return { x: 0, y: 0, cx: 0, cy: 0, down: false, clicked: false };
}
export function mouseDown(m, x, y) {
  m.x = m.cx = x;
  m.y = m.cy = y;
  m.down = true;
  m.clicked = true;
}
export function mouseMove(m, x, y) {
  if (!m.down) return false;
  m.x = x;
  m.y = y;
  return true;
}
export function mouseUp(m) {
  m.down = false;
}
// iMouse for the next frame; a press is "new" for one frame only.
export function mouseUniform(m) {
  const u = [m.x, m.y, m.down ? m.cx : -m.cx, m.clicked ? m.cy : -m.cy];
  m.clicked = false;
  return u;
}

// A pointer at (clientX, clientY) over an element at `rect` drawn at bw x bh
// pixels: drawing-buffer pixels with the origin at the bottom left.
export function pointerToPixel(clientX, clientY, rect, bw, bh) {
  const w = rect.width || 1, h = rect.height || 1;
  const x = Math.min(Math.max(clientX - rect.left, 0), w);
  const y = Math.min(Math.max(clientY - rect.top, 0), h);
  return [(x * bw) / w, ((h - y) * bh) / h];
}

// ---------------------------------------------------------------------------
// The sizes it may be drawn at
// ---------------------------------------------------------------------------

// The full size for a view of cssW x cssH at `dpr`, within the tools' limits.
export function targetSize(cssW, cssH, dpr) {
  let w = Math.max(16, Math.round((cssW || 0) * (dpr || 1)));
  let h = Math.max(16, Math.round((cssH || 0) * (dpr || 1)));
  const k = Math.min(1, MAX_WIDTH / w, MAX_HEIGHT / h);
  return [Math.max(16, Math.round(w * k)), Math.max(16, Math.round(h * k))];
}

// The sizes for a full size of w x h, smallest first: { w, h, pixels }.
export function levelsFor(w, h) {
  const out = [];
  for (const s of SCALES) {
    const lw = Math.max(16, Math.round(w * s)), lh = Math.max(16, Math.round(h * s));
    if (out.length && lw * lh <= out[out.length - 1].pixels) continue;
    out.push({ w: lw, h: lh, pixels: lw * lh });
  }
  return out;
}

// ---------------------------------------------------------------------------
// The page
// ---------------------------------------------------------------------------

const VERTEX = "#version 300 es\nin vec2 ratchetPos;\nvoid main() { gl_Position = vec4(ratchetPos, 0.0, 1.0); }\n";
const UNIFORM_NAMES = ["iResolution", "iTime", "iTimeDelta", "iFrameRate", "iFrame", "iMouse", "iDate"];

export function start(cfg, win = window) {
  const doc = win.document;
  const $ = (id) => doc.getElementById(id);
  const canvas = $("view"), bar = $("status"), errEl = $("error"), noteEl = $("note");
  const pauseBtn = $("pause"), restartBtn = $("restart"), retryBtn = $("retry");
  const path = srcFromSearch(win.location.search);
  const name = path ? path.slice(path.lastIndexOf("/") + 1) : "";
  doc.title = name ? `${name} — shader` : "shader";

  let storage = null;
  try {
    storage = win.localStorage;
  } catch {
    storage = null;
  }
  const notes = createGuardNotes(GUARD_KEY, storage);
  const clock = newClock(win.performance.now());
  const mouse = newMouse();

  let gl = null, quad = null, parallel = null, lost = false;
  let current = null; // the shader on show: { key, src, program, u, watch, levels }
  let trial = null; // the one being compiled or tried
  let srcText = null, etag = "", pollTimer = 0, raf = 0, beatTimer = 0;
  let fileError = "", compileError = "", stopped = "", retryable = false;
  let fpsCount = 0, fpsAt = win.performance.now(), fps = 0, dirty = true;
  const PIXEL = new Uint8Array(4);

  const show = (el, text) => {
    el.textContent = text || "";
    el.hidden = !text;
  };
  const sizeWords = (lv) => (l) => (lv[l] ? `at ${lv[l].w} by ${lv[l].h} pixels` : "");

  function paintStatus() {
    const parts = [name || "(no file)"];
    if (current && current.program) {
      const lv = current.levels[current.watch.level];
      parts.push(`${lv.w}×${lv.h}`, `${current.watch.ms.toFixed(1)} ms`, `${fps} fps`, `t=${clockTime(clock, win.performance.now()).toFixed(1)}s`);
    } else if (trial) parts.push(trial.status === "compiling" ? "compiling…" : "trying…");
    if (clock.paused) parts.push("paused");
    bar.textContent = parts.join(" · ");
    pauseBtn.textContent = clock.paused ? "▶ Resume" : "⏸ Pause";
    show(errEl, fileError || compileError);
    show(noteEl, stopped);
    retryBtn.hidden = !(stopped && retryable);
  }

  function ensureGL() {
    if (gl) return true;
    if (lost) return false;
    const ctx = canvas.getContext("webgl2", { alpha: false, antialias: false, depth: false, stencil: false, preserveDrawingBuffer: false, powerPreference: "high-performance" });
    if (!ctx) {
      stopped = "WebGL2 is not available in this browser, so the shader cannot be shown here.";
      return false;
    }
    gl = ctx;
    parallel = gl.getExtension("KHR_parallel_shader_compile");
    quad = gl.createBuffer();
    gl.bindBuffer(gl.ARRAY_BUFFER, quad);
    gl.bufferData(gl.ARRAY_BUFFER, new Float32Array([-1, -1, 3, -1, -1, 3]), gl.STATIC_DRAW);
    return true;
  }

  function release(e) {
    if (!e || !gl) return;
    try {
      if (e.program) gl.deleteProgram(e.program);
      if (e.vs) gl.deleteShader(e.vs);
      if (e.fs) gl.deleteShader(e.fs);
    } catch {
      /* a lost context has dropped them already */
    }
    e.program = e.vs = e.fs = null;
  }

  // Take `e` (if any) off, and say why (with Try again when the guard did it).
  function stop(e, why, retry = false) {
    if (e) {
      release(e);
      notes.end(e.key);
      if (current === e) current = null;
      if (trial === e) trial = null;
    }
    stopped = why;
    retryable = retry;
    paintStatus();
  }

  function levelsNow() {
    const r = canvas.getBoundingClientRect();
    const [w, h] = targetSize(r.width, r.height, win.devicePixelRatio || 1);
    return levelsFor(w, h);
  }

  // Draw one frame of `e` at w x h and wait for it: the milliseconds it took.
  function draw(e, w, h) {
    if (canvas.width !== w || canvas.height !== h) {
      canvas.width = w;
      canvas.height = h;
    }
    const t0 = win.performance.now();
    const v = uniformsAt(clockTime(clock, t0), w, h, mouseUniform(mouse));
    gl.viewport(0, 0, w, h);
    gl.useProgram(e.program);
    const u = e.u;
    gl.uniform3f(u.iResolution, v.iResolution[0], v.iResolution[1], 1);
    gl.uniform1f(u.iTime, v.iTime);
    gl.uniform1f(u.iTimeDelta, v.iTimeDelta);
    gl.uniform1f(u.iFrameRate, v.iFrameRate);
    gl.uniform1i(u.iFrame, v.iFrame);
    gl.uniform4f(u.iMouse, v.iMouse[0], v.iMouse[1], v.iMouse[2], v.iMouse[3]);
    gl.uniform4f(u.iDate, v.iDate[0], v.iDate[1], v.iDate[2], v.iDate[3]);
    gl.bindBuffer(gl.ARRAY_BUFFER, quad);
    gl.enableVertexAttribArray(0);
    gl.vertexAttribPointer(0, 2, gl.FLOAT, false, 0, 0);
    gl.drawArrays(gl.TRIANGLES, 0, 3);
    gl.readPixels(0, 0, 1, 1, gl.RGBA, gl.UNSIGNED_BYTE, PIXEL); // nothing returns until the frame is drawn
    return win.performance.now() - t0;
  }

  // A new version of the file: compile it beside the one on show.
  function load(text) {
    const wrong = checkSource(text);
    if (wrong) {
      compileError = `${path}: ${wrong}`;
      paintStatus();
      return;
    }
    const key = hashOf(text);
    if (trial) stop(trial, "");
    if (notes.blocked(key)) {
      compileError = "";
      stop(null, "This version of the shader froze or crashed this view the last time it ran, so it is switched off. Change the file, or press Try again.", true);
      return;
    }
    if (!ensureGL()) {
      paintStatus();
      return;
    }
    const e = { key, src: text, program: null, vs: null, fs: null, u: null, status: "compiling", step: 0, best: -1, ms: 0, levels: levelsNow(), watch: null, deadline: 0 };
    trial = e;
    stopped = "";
    notes.begin(key);
    e.vs = gl.createShader(gl.VERTEX_SHADER);
    gl.shaderSource(e.vs, VERTEX);
    gl.compileShader(e.vs);
    e.fs = gl.createShader(gl.FRAGMENT_SHADER);
    gl.shaderSource(e.fs, wrap(text, cfg.prefix, cfg.suffix));
    gl.compileShader(e.fs);
    e.program = gl.createProgram();
    gl.attachShader(e.program, e.vs);
    gl.attachShader(e.program, e.fs);
    gl.bindAttribLocation(e.program, 0, "ratchetPos");
    gl.linkProgram(e.program);
    e.deadline = win.performance.now() + COMPILE_MS;
    paintStatus();
    kick();
  }

  // One step of the trial a frame (shader-guard.js), as the avatar's head does.
  function advance(e) {
    if (e.status === "compiling") {
      if (parallel && !gl.getProgramParameter(e.program, parallel.COMPLETION_STATUS_KHR)) {
        if (win.performance.now() > e.deadline) {
          compileError = `${path}: the shader took more than ${COMPILE_MS / 1000} seconds to compile`;
          stop(e, "");
        }
        return;
      }
      if (!gl.getProgramParameter(e.program, gl.LINK_STATUS)) {
        const compiled = gl.getShaderParameter(e.fs, gl.COMPILE_STATUS);
        const log = compiled ? gl.getProgramInfoLog(e.program) : gl.getShaderInfoLog(e.fs);
        compileError = `${path} did not ${compiled ? "link" : "compile"}${current ? " (still showing the last version that did)" : ""}:\n${mapLog(log, path, e.src) || "(the compiler gave no message)"}`;
        stop(e, "");
        return;
      }
      compileError = "";
      e.u = {};
      for (const n of UNIFORM_NAMES) e.u[n] = gl.getUniformLocation(e.program, n);
      e.status = "probing";
      return;
    }
    notes.beat();
    if (e.step < SMALL.length) {
      const size = SMALL[e.step];
      draw(e, size, size); // the first frame at a size pays for setting it up
      const why = probeSmall(size, draw(e, size, size));
      if (why) return stop(e, `Switched off: ${why}.`, true);
      e.step++;
      return;
    }
    const level = e.step - SMALL.length, top = e.levels.length - 1;
    if (level <= top) {
      const lv = e.levels[level];
      draw(e, lv.w, lv.h);
      const ms = Math.min(draw(e, lv.w, lv.h), draw(e, lv.w, lv.h)); // the lower of two, for a steadier reading
      const r = probeLevel(level, top, ms, e.best >= 0, e.levels.map((x) => x.pixels), { describe: sizeWords(e.levels) });
      if (r.fail) return stop(e, `Switched off: ${r.fail}.`, true);
      if (r.keep) {
        e.best = level;
        e.ms = ms;
      }
      if (r.next) {
        e.step++;
        return;
      }
    }
    // It passed: it replaces the one on show.
    if (current && current !== e) {
      release(current);
      if (current.key !== e.key) notes.end(current.key);
    }
    e.watch = newWatch(Math.max(0, e.best), e.ms);
    e.status = "ok";
    current = e;
    trial = null;
    dirty = true;
    paintStatus();
  }

  function frame() {
    raf = 0;
    if (!gl || lost) return;
    try {
      if (trial) advance(trial);
      else if (current && current.program && (!clock.paused || dirty)) {
        dirty = false;
        notes.begin(current.key);
        const lv = current.levels[current.watch.level];
        const ms = draw(current, lv.w, lv.h);
        const why = watchFrame(current.watch, ms, current.levels.map((x) => x.pixels), { describe: sizeWords(current.levels) });
        if (why) stop(current, `Switched off: ${why}.`, true);
        fpsCount++;
      }
    } catch (err) {
      stop(trial || current, `Switched off: ${String((err && err.message) || err)}`, true);
    }
    const now = win.performance.now();
    if (now - fpsAt >= 1000) {
      fps = Math.round((fpsCount * 1000) / (now - fpsAt));
      fpsCount = 0;
      fpsAt = now;
      paintStatus();
    }
    kick();
  }
  function kick() {
    if (raf || doc.hidden) return;
    if (!trial && !(current && current.program && (!clock.paused || dirty))) return;
    raf = win.requestAnimationFrame(frame);
  }

  async function poll() {
    pollTimer = 0;
    if (doc.hidden || !path) return;
    try {
      const headers = etag ? { "If-None-Match": etag } : {};
      const res = await win.fetch(`./src?path=${encodeURIComponent(path)}`, { cache: "no-store", headers });
      if (res.status === 304) {
        /* unchanged */
      } else if (res.ok) {
        etag = res.headers.get("ETag") || "";
        const text = await res.text();
        fileError = "";
        if (text !== srcText) {
          srcText = text;
          load(text);
        }
      } else {
        etag = "";
        fileError = `${path}: ${(await res.text()).trim() || `HTTP ${res.status}`}`;
      }
    } catch (err) {
      fileError = `Could not read ${path}: ${String((err && err.message) || err)}`;
    }
    paintStatus();
    pollTimer = win.setTimeout(poll, POLL_MS);
  }

  canvas.addEventListener("webglcontextlost", (ev) => {
    ev.preventDefault();
    lost = true;
    const guilty = trial || current;
    if (guilty) notes.block(guilty.key);
    trial = current = null;
    gl = null;
    stop(null, "The graphics driver reset while this shader was running, so it is switched off. Press Try again to reload the view.", true);
  });
  canvas.addEventListener("pointerdown", (ev) => {
    const [x, y] = pointerToPixel(ev.clientX, ev.clientY, canvas.getBoundingClientRect(), canvas.width, canvas.height);
    mouseDown(mouse, x, y);
    try {
      canvas.setPointerCapture(ev.pointerId);
    } catch {
      /* not capturable */
    }
    dirty = true;
    kick();
  });
  canvas.addEventListener("pointermove", (ev) => {
    const [x, y] = pointerToPixel(ev.clientX, ev.clientY, canvas.getBoundingClientRect(), canvas.width, canvas.height);
    if (mouseMove(mouse, x, y)) {
      dirty = true;
      kick();
    }
  });
  const up = () => {
    mouseUp(mouse);
    dirty = true;
    kick();
  };
  canvas.addEventListener("pointerup", up);
  canvas.addEventListener("pointercancel", up);

  const togglePause = () => {
    const now = win.performance.now();
    if (clock.paused) clockResume(clock, now);
    else clockPause(clock, now);
    dirty = true;
    paintStatus();
    kick();
  };
  pauseBtn.addEventListener("click", togglePause);
  restartBtn.addEventListener("click", () => {
    clockRestart(clock, win.performance.now());
    dirty = true;
    kick();
  });
  retryBtn.addEventListener("click", () => {
    notes.reset();
    win.location.reload();
  });
  doc.addEventListener("keydown", (ev) => {
    if (ev.key === " " && !ev.repeat) {
      ev.preventDefault();
      togglePause();
    }
  });
  win.addEventListener("resize", () => {
    for (const e of [current, trial]) {
      if (!e) continue;
      const lv = levelsNow();
      if (e.watch) e.watch.level = Math.min(e.watch.level, lv.length - 1);
      e.levels = lv;
    }
    dirty = true;
    kick();
  });
  // A page closed or hidden in the ordinary way takes its notes with it, so
  // that only a page that died leaves one behind.
  win.addEventListener("pagehide", () => notes.endAll());
  doc.addEventListener("visibilitychange", () => {
    if (doc.hidden) {
      notes.endAll();
      if (pollTimer) win.clearTimeout(pollTimer);
      pollTimer = 0;
    } else {
      if (!pollTimer) void poll();
      kick();
    }
  });
  beatTimer = win.setInterval(() => notes.beat(), 2000);

  if (!path) {
    stopped = "This view has no shader file: its address needs ?src=/workspace/... (the shader_view tool writes it).";
    paintStatus();
    return { notes, beatTimer };
  }
  paintStatus();
  void poll();
  return { notes, beatTimer };
}

// In the page (not under node): start with the wrapper the Pod's server wrote.
if (typeof document !== "undefined" && document.getElementById && document.getElementById("ratchet-shader-view")) {
  import("./config.js").then((c) => start({ prefix: c.WRAPPER_PREFIX, suffix: c.WRAPPER_SUFFIX }));
}
