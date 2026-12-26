// node --test web/mermaid-frame.test.mjs — Mermaid draws in a frame that cannot reach the page, and its answer is shown as an image
import assert from "node:assert/strict";
import { readFileSync } from "node:fs";
import { dirname, join } from "node:path";
import { test } from "node:test";
import { fileURLToPath } from "node:url";
import vm from "node:vm";
import { mermaidRenderer, mermaidFrameHTML } from "./mermaid-frame.js";
import { svgImageHTML } from "./safe-svg.js";

const here = dirname(fileURLToPath(import.meta.url));
const appJS = readFileSync(join(here, "app.js"), "utf8");
const slice = (from, to) => {
  const i = appJS.indexOf(from);
  const j = appJS.indexOf(to, i);
  assert.ok(i >= 0 && j > i, `missing ${from} … ${to}`);
  return appJS.slice(i, j);
};

// A page whose frames answer by `answer(source, frame)`: a string, or undefined for none.
function page(answer) {
  const frames = [];
  globalThis.document = {
    createElement: () => {
      const f = { attrs: {}, style: {}, removed: false };
      f.setAttribute = (k, v) => (f.attrs[k] = v);
      f.addEventListener = (_t, fn) => (f.load = fn);
      f.remove = () => (f.removed = true);
      f.contentWindow = {
        postMessage: (data, _target, [port]) => {
          f.given = data;
          port.onmessage = ({ data: { id, source } }) => {
            const svg = answer(source, f);
            if (svg !== undefined) port.postMessage({ id, svg });
          };
          port.postMessage({ ready: true });
          f.port = port;
        },
      };
      return f;
    },
    body: {
      append: (f) => {
        frames.push(f);
        queueMicrotask(() => f.load());
      },
    },
  };
  return frames;
}
const closeAll = (frames) => frames.forEach((f) => f.port && f.port.close());

test("the frame has an origin of its own and may load nothing", async () => {
  const frames = page((s) => `<svg>${s}</svg>`);
  const r = mermaidRenderer({ loadLibrary: async () => "LIB", config: { a: 1 } });
  assert.deepEqual(await Promise.all([r.render("x"), r.render("y")]), ["<svg>x</svg>", "<svg>y</svg>"]);
  assert.equal(frames.length, 1, "one frame for all");
  const [f] = frames;
  assert.equal(f.attrs.sandbox, "allow-scripts", "never allow-same-origin");
  assert.deepEqual(f.given, { lib: "LIB", config: { a: 1 } });
  const nonce = /<script nonce="(\w{32})">/.exec(f.srcdoc)[1];
  assert.ok(f.srcdoc.includes(`content="default-src 'none'; script-src 'nonce-${nonce}'; style-src 'unsafe-inline'; img-src data:"`), f.srcdoc);
  assert.equal(f.srcdoc, mermaidFrameHTML(nonce));
  assert.equal(f.srcdoc.split("</script>").length, 2);
  closeAll(frames);
});

test("an answer that is not a drawing is none", async () => {
  const frames = page((s) => ({ a: "<img src=x onerror=1>", b: ["<svg>"], c: "" })[s] ?? null);
  const r = mermaidRenderer({ loadLibrary: async () => "", config: {} });
  for (const s of ["a", "b", "c", "d"]) assert.equal(await r.render(s).catch(() => "threw"), "", s);
  closeAll(frames);
});

test("a frame that does not answer is given up, and the next diagram gets another", async () => {
  const frames = page((s) => (s === "hang" ? undefined : "<svg></svg>"));
  const r = mermaidRenderer({ loadLibrary: async () => "", config: {}, timeoutMs: 30 });
  await assert.rejects(r.render("hang"), /did not answer/);
  assert.equal(frames[0].removed, true);
  assert.equal(await r.render("x"), "<svg></svg>");
  assert.equal(frames.length, 2);
  closeAll(frames);
});

test("a library that does not load is asked for again", async () => {
  let n = 0;
  const frames = page(() => "<svg></svg>");
  const r = mermaidRenderer({
    loadLibrary: async () => {
      if (!n++) throw new Error("offline");
      return "";
    },
    config: {},
  });
  await assert.rejects(r.render("x"), /offline/);
  assert.equal(await r.render("x"), "<svg></svg>");
  closeAll(frames);
});

test("the page itself has no Mermaid, and shows what comes back only as an image", () => {
  assert.doesNotMatch(appJS, /window\.mermaid/);
  assert.doesNotMatch(readFileSync(join(here, "index.html"), "utf8"), /mermaid/);
  const sb = { btoa, unescape, svgImageHTML };
  vm.createContext(sb);
  vm.runInContext(slice("function b64encode(", "function b64decode(") + slice("function paintMermaid(", "function paintMermaidError("), sb);
  const box = {};
  sb.paintMermaid({ dataset: {}, querySelector: () => box }, '<svg viewBox="0 0 9 9"><script>1</script></svg><img src=x onerror=1>');
  assert.match(box.innerHTML, /^<img class="svg-image" src="data:image\/svg\+xml,[^"<>\s]*" width="9" height="9" alt="Diagram">$/);
  let shown = "";
  const card = { classList: { contains: (c) => c === "mermaid-card" }, dataset: { mermaid: "x", svg: btoa("<svg><script>1</script></svg>") } };
  const lb = { b64: 1, atob, escape, svgImageHTML, openSVGLightbox: (h) => (shown = h), card, el: { closest: () => card } };
  vm.createContext(lb);
  vm.runInContext(slice("function b64decode(", "const LOGO_SVG") + slice("function visualSVGString(", "function downloadText(") + `switch ("expand-visual") {${slice('case "expand-visual": {', 'case "download-svg": {')}}`, lb);
  assert.match(shown, /^<img class="svg-image" [^<>]*>$/);
});

test("a frame of the page cannot pass itself off as the Android app", () => {
  const listeners = [];
  const adopted = [];
  const sb = { adoptTwaPort: (p) => adopted.push(p), addEventListener: (_t, fn) => listeners.push(fn) };
  sb.window = sb;
  vm.createContext(sb);
  vm.runInContext(slice("function setupTwaPttBridge(", "function setupMicHoldToTalk(") + "setupTwaPttBridge();", sb);
  const early = /<script>\s*([\s\S]*?__ratchetTwaPort[\s\S]*?)<\/script>/.exec(readFileSync(join(here, "index.html"), "utf8"))[1];
  vm.runInContext(early, sb);
  const frame = { parent: sb };
  const top = {};
  top.parent = top;
  for (const fn of listeners) fn({ ports: ["bad"], source: frame, data: "" });
  assert.deepEqual(adopted, []);
  assert.equal(sb.__ratchetTwaPort, undefined);
  for (const source of [null, top]) for (const fn of listeners) fn({ ports: ["app"], source, data: "" });
  assert.deepEqual(adopted, ["app", "app"]);
  assert.equal(sb.__ratchetTwaPort, "app");
});
