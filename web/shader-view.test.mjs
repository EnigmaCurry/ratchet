// node --test web/shader-view.test.mjs — the live Shader view a Pod serves
// (internal/shader/live/live.js). Its hang guard is web/shader-guard.test.mjs's.
import { test } from "node:test";
import assert from "node:assert/strict";
import { readFileSync } from "node:fs";
import { dirname, join } from "node:path";
import { fileURLToPath } from "node:url";
import * as L from "../internal/shader/live/live.js";
import * as G from "./shader-guard.js";

const root = join(dirname(fileURLToPath(import.meta.url)), "..");
const read = (...p) => readFileSync(join(root, ...p), "utf8");
const PREFIX = read("internal", "shader", "wrapper_prefix.glsl");
const SUFFIX = read("internal", "shader", "wrapper_suffix.glsl");
const PARITY = JSON.parse(read("internal", "shader", "testdata", "live_parity.json"));

test("wrap() and mapLog() give Go's shader.Wrap and shader.MapLog answers", () => {
  assert.ok(PARITY.length >= 5);
  for (const c of PARITY) {
    assert.equal(L.wrap(c.src, PREFIX, SUFFIX), c.wrapped, `wrap: ${c.name}`);
    assert.equal(L.mapLog(c.log, c.path, c.src), c.mapped, `mapLog: ${c.name}`);
  }
});

test("the Pod's copy of the guard is web/shader-guard.js", () => {
  assert.equal(read("internal", "shader", "live", "shader-guard.js"), read("web", "shader-guard.js"));
});

test("mapLog caps a long log", () => {
  const log = Array.from({ length: 2000 }, (_, i) => `ERROR: 0:1: message number ${i}`).join("\n");
  const out = L.mapLog(log, "/workspace/x.frag", "line one\n", 1000);
  assert.ok(out.endsWith("\n…(log truncated)"));
  assert.ok(out.length <= 1000 + "\n…(log truncated)".length);
});

test("checkSource is the tools' ValidateSource", () => {
  assert.match(L.checkSource(""), /empty/);
  assert.match(L.checkSource("void main() {}"), /mainImage/);
  assert.match(L.checkSource("mainImage\0"), /NUL/);
  assert.match(L.checkSource("void mainImage(){}" + "x".repeat(L.MAX_SOURCE_BYTES)), /limit is 65536/);
  assert.equal(L.checkSource("void mainImage(out vec4 c, in vec2 p) {}"), "");
});

test("srcFromSearch takes only a plain /workspace path", () => {
  assert.equal(L.srcFromSearch("?src=%2Fworkspace%2Fshaders%2Fwave.frag"), "/workspace/shaders/wave.frag");
  assert.equal(L.srcFromSearch("?src=/workspace/a%20b.glsl"), "/workspace/a b.glsl");
  assert.equal(L.srcFromSearch("?src=/workspace/a+b.glsl"), "/workspace/a b.glsl");
  for (const bad of ["", "?x=1", "?src=/etc/passwd", "?src=/workspace/../etc/passwd", "?src=/workspace/./a", "?src=workspace/a", "?src=/workspace/a%0Ab", "?src=/workspace/" + "a".repeat(1100)]) {
    assert.equal(L.srcFromSearch(bad), "", bad);
  }
});

test("uniforms are the shader tools' (iFrame = round(iTime*60), fixed iDate), with iMouse", () => {
  const u = L.uniformsAt(1.5, 640, 360, [1, 2, 3, 4]);
  assert.deepEqual(u, { iResolution: [640, 360, 1], iTime: 1.5, iTimeDelta: 1 / 60, iFrameRate: 60, iFrame: 90, iMouse: [1, 2, 3, 4], iDate: [2000, 0, 1, 1.5] });
  assert.equal(L.uniformsAt(0.0083, 16, 16).iFrame, 0);
  assert.equal(L.uniformsAt(0.0084, 16, 16).iFrame, 1);
  assert.deepEqual(L.uniformsAt(0, 16, 16).iMouse, [0, 0, 0, 0]);
});

test("the clock pauses, resumes and restarts", () => {
  const c = L.newClock(1000);
  assert.equal(L.clockTime(c, 3000), 2);
  L.clockPause(c, 3000);
  assert.equal(L.clockTime(c, 9000), 2, "paused time stands still");
  L.clockPause(c, 9500);
  assert.equal(L.clockTime(c, 9500), 2, "a second pause changes nothing");
  L.clockResume(c, 10000);
  assert.equal(L.clockTime(c, 11000), 3);
  L.clockRestart(c, 12000);
  assert.equal(L.clockTime(c, 12500), 0.5);
  L.clockPause(c, 13000);
  L.clockRestart(c, 20000);
  assert.equal(L.clockTime(c, 25000), 0, "restart while paused stays paused at 0");
});

test("iMouse follows Shadertoy: xy while down, zw the press, signs for released and new", () => {
  const m = L.newMouse();
  assert.deepEqual(L.mouseUniform(m), [0, 0, -0, -0]);
  assert.equal(L.mouseMove(m, 5, 5), false, "moving with no button is not a drag");
  L.mouseDown(m, 10, 20);
  assert.deepEqual(L.mouseUniform(m), [10, 20, 10, 20], "the first frame after the press");
  assert.deepEqual(L.mouseUniform(m), [10, 20, 10, -20], "w is negative after one frame");
  assert.equal(L.mouseMove(m, 30, 40), true);
  assert.deepEqual(L.mouseUniform(m), [30, 40, 10, -20]);
  L.mouseUp(m);
  assert.deepEqual(L.mouseUniform(m), [30, 40, -10, -20], "z is negative once released");
});

test("pointerToPixel maps CSS pixels to buffer pixels from the bottom left", () => {
  const rect = { left: 10, top: 20, width: 200, height: 100 };
  assert.deepEqual(L.pointerToPixel(10, 120, rect, 400, 200), [0, 0]);
  assert.deepEqual(L.pointerToPixel(210, 20, rect, 400, 200), [400, 200]);
  assert.deepEqual(L.pointerToPixel(110, 70, rect, 400, 200), [200, 100]);
  assert.deepEqual(L.pointerToPixel(-50, 500, rect, 400, 200), [0, 0], "clamped to the element");
});

test("the sizes it may be drawn at stay within the tools' limits, smallest first", () => {
  assert.deepEqual(L.targetSize(800, 450, 2), [1600, 900]);
  assert.deepEqual(L.targetSize(4000, 1000, 1), [1920, 480]);
  assert.deepEqual(L.targetSize(1000, 4000, 1), [270, 1080]);
  assert.deepEqual(L.targetSize(0, 0, 1), [16, 16]);
  const lv = L.levelsFor(1600, 900);
  assert.deepEqual(lv.map((l) => [l.w, l.h]), [[400, 225], [600, 338], [800, 450], [1200, 675], [1600, 900]]);
  for (let i = 1; i < lv.length; i++) assert.ok(lv[i].pixels > lv[i - 1].pixels);
  assert.deepEqual(L.levelsFor(16, 16).map((l) => [l.w, l.h]), [[16, 16]], "no repeated sizes");
});

const memStorage = () => {
  const m = new Map();
  return { getItem: (k) => (m.has(k) ? m.get(k) : null), setItem: (k, v) => m.set(k, String(v)), removeItem: (k) => m.delete(k), m };
};

// --- The page, on a stand-in DOM -----------------------------------------------

function fakePage(search, { fetchImpl, webgl = null } = {}) {
  const listeners = {};
  const el = (id) => ({
    id, textContent: "", hidden: false, width: 16, height: 16,
    addEventListener: (t, fn) => ((listeners[id + ":" + t] ||= []).push(fn)),
    getContext: () => webgl,
    getBoundingClientRect: () => ({ left: 0, top: 0, width: 320, height: 180 }),
    setPointerCapture() {},
  });
  const els = Object.fromEntries(["view", "status", "error", "note", "pause", "restart", "retry"].map((id) => [id, el(id)]));
  const timers = [];
  const win = {
    document: {
      title: "", hidden: false,
      getElementById: (id) => els[id],
      addEventListener: (t, fn) => ((listeners["doc:" + t] ||= []).push(fn)),
    },
    location: { search, reload() {} },
    localStorage: memStorage(),
    performance: { now: () => 0 },
    devicePixelRatio: 1,
    fetch: fetchImpl,
    setTimeout: (fn) => timers.push(fn),
    clearTimeout() {},
    setInterval: () => 1,
    requestAnimationFrame: () => 1,
    addEventListener: (t, fn) => ((listeners["win:" + t] ||= []).push(fn)),
  };
  return { win, els, listeners, timers };
}

test("the page without ?src says what it needs", () => {
  const p = fakePage("");
  L.start({ prefix: PREFIX, suffix: SUFFIX }, p.win);
  assert.match(p.els.note.textContent, /no shader file/);
  assert.equal(p.els.note.hidden, false);
  assert.equal(p.els.retry.hidden, true);
});

test("the page reads the file through the Pod's server and reports a browser without WebGL2", async () => {
  const asked = [];
  const p = fakePage("?src=%2Fworkspace%2Fw.frag", {
    fetchImpl: async (url, opts) => {
      asked.push([url, opts.headers]);
      return { status: 200, ok: true, headers: { get: () => '"1-2"' }, text: async () => "void mainImage(out vec4 c, in vec2 p) { c = vec4(1.0); }" };
    },
  });
  L.start({ prefix: PREFIX, suffix: SUFFIX }, p.win);
  await new Promise((r) => setTimeout(r, 0));
  assert.deepEqual(asked[0], ["./src?path=%2Fworkspace%2Fw.frag", {}]);
  assert.equal(p.win.document.title, "w.frag — shader");
  assert.match(p.els.note.textContent, /WebGL2 is not available/);
  // The next poll sends the ETag back.
  assert.equal(p.timers.length, 1);
  p.timers[0]();
  await new Promise((r) => setTimeout(r, 0));
  assert.deepEqual(asked[1][1], { "If-None-Match": '"1-2"' });
});

test("the page shows the server's answer for a missing file", async () => {
  const p = fakePage("?src=/workspace/gone.frag", {
    fetchImpl: async () => ({ status: 404, ok: false, headers: { get: () => "" }, text: async () => "file not found\n" }),
  });
  L.start({ prefix: PREFIX, suffix: SUFFIX }, p.win);
  await new Promise((r) => setTimeout(r, 0));
  assert.equal(p.els.error.textContent, "/workspace/gone.frag: file not found");
  assert.equal(p.els.error.hidden, false);
});

// The hang guard's note: a shader that froze or crashed this view last time
// (a "blocked" note, or a "running" note no page renewed) is not compiled
// again; Try again forgets the notes and reloads the view.
for (const [what, note] of [
  ["blocked", (now) => ({ s: "blocked", at: now })],
  ["left running by a page that died", (now) => ({ s: "running", at: now - G.GUARD_STALE_MS - 1 })],
]) {
  test(`the page does not run a shader the guard noted as ${what}`, async () => {
    const text = "void mainImage(out vec4 c, in vec2 p) { for (;;) {} }";
    let contexts = 0, reloads = 0;
    const p = fakePage("?src=/workspace/hang.frag", {
      fetchImpl: async () => ({ status: 200, ok: true, headers: { get: () => '"9-9"' }, text: async () => text }),
    });
    p.els.view.getContext = () => {
      contexts++;
      return null;
    };
    p.win.location.reload = () => reloads++;
    p.win.localStorage.setItem("ratchet.shaderViewGuard", JSON.stringify({ [G.hashOf(text)]: note(Date.now()) }));
    L.start({ prefix: PREFIX, suffix: SUFFIX }, p.win);
    await new Promise((r) => setTimeout(r, 0));
    assert.match(p.els.note.textContent, /froze or crashed this view the last time it ran/);
    assert.equal(p.els.note.hidden, false);
    assert.equal(p.els.retry.hidden, false, "Try again is offered");
    assert.equal(contexts, 0, "no WebGL context was even asked for");
    // Try again: the notes are forgotten and the view loads afresh.
    for (const fn of p.listeners["retry:click"]) fn();
    assert.equal(p.win.localStorage.getItem("ratchet.shaderViewGuard"), null);
    assert.equal(reloads, 1);
  });
}
