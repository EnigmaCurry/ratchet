// node --test web/safe-svg.test.mjs — a bot's drawing cannot run script, load anything or reach the page around it
import assert from "node:assert/strict";
import { readFileSync } from "node:fs";
import { dirname, join } from "node:path";
import { test } from "node:test";
import { fileURLToPath } from "node:url";
import vm from "node:vm";
import { DOMParser, XMLSerializer } from "./xml-double.mjs";
import { SAMPLES, GOOD } from "./svg-samples.mjs";

Object.assign(globalThis, { DOMParser, XMLSerializer });
const { sanitizeSVG, svgImageHTML } = await import("./safe-svg.js");

const here = dirname(fileURLToPath(import.meta.url));
const read = (...p) => readFileSync(join(here, ...p), "utf8");
const appJS = read("app.js");
function slice(from, to) {
  const i = appJS.indexOf(from);
  assert.ok(i >= 0, `missing start anchor: ${from}`);
  const j = appJS.indexOf(to, i);
  assert.ok(j > i, `missing end anchor: ${to}`);
  return appJS.slice(i, j);
}

// The page as far as a card needs it: a <pre> of the rendered Markdown becomes what replaces it.
const unescape = (s) => s.replace(/&lt;/g, "<").replace(/&gt;/g, ">").replace(/&quot;/g, '"').replace(/&#39;/g, "'").replace(/&amp;/g, "&");
function rendered(html, cards) {
  const pres = [...html.matchAll(/<pre><code class="([^"]*)">([\s\S]*?)<\/code><\/pre>/g)].map((m) => ({
    closest: () => null,
    querySelector: () => ({ className: m[1], textContent: unescape(m[2]) }),
    replaceWith: (card) => cards.push(card),
  }));
  return { querySelectorAll: (sel) => (sel === "pre" ? pres : []) };
}
function page() {
  const sb = {
    URL,
    btoa,
    atob,
    unescape: globalThis.unescape,
    escape: globalThis.escape,
    location: { origin: "http://ratchet.test" },
    navigator: {},
    document: { createElement: () => ({ dataset: {}, innerHTML: "" }) },
    state: { svgCache: new Map() },
    sanitizeSVG,
    svgImageHTML,
    mermaidRenderer: () => ({ render: async () => "" }),
    findBot: () => ({ id: "task-1" }),
    taskTitle: () => "A task",
    fmtShortWhen: () => "",
    fmtDate: () => "",
    unwrapEventContent: String,
  };
  sb.window = sb;
  vm.createContext(sb);
  vm.runInContext(read("vendor", "marked.min.js"), sb);
  vm.runInContext(
    [
      slice("const ESC_MAP =", "const LOGO_SVG"),
      slice("// 2. Markdown + Mermaid", "// ---------------------------------------------------------------------------\n// 3. Header"),
      slice("function renderSVGPreview(content)", "function workspaceFileDownloadAttrs("),
      slice("const COPY_ICON_SVG =", "function renderTurnInterimNotes("),
      slice("// --- task_event structured meta cards", "function renderMessage(m, pod, ctx = {}) {"),
    ].join("\n"),
    sb
  );
  sb.configureMarkdown();
  return sb;
}
const drawing = (source) => "Here:\n\n```svg\n" + source.replace(/\n/g, " ") + "\n```\n";
// The card a drawing becomes, in a chat reply and in a task's deliverable.
const built = {
  chat: (sb, md) => sb.renderMarkdown(md),
  deliverable: (sb, md) => sb.renderTaskEventCard({ seq: 7, event_type: "task_event", content: JSON.stringify({ action: "completed", task_id: "task-1", summary: "s", output: md }) }, { id: "pod" }),
};
function graphicOf(where, source) {
  const sb = page();
  const cards = [];
  sb.hydrateVisuals(rendered(built[where](sb, drawing(source)), cards), { id: "pod" });
  assert.equal(cards.length, 1, "one card");
  const m = /<div class="visual-body graphic" data-body="graphic">([\s\S]*?)<\/div>\s*<div class="visual-body source"/.exec(cards[0].innerHTML);
  assert.ok(m, cards[0].innerHTML);
  const svg = /^<div class="svg-render">([\s\S]*)<\/div>$/.exec(m[1]);
  assert.ok(svg || /^<div class="visual-error">Could not parse this SVG\.<\/div>$/.test(m[1]), m[1]);
  if (svg) assert.equal(sb.b64decode(cards[0].dataset.svg), svg[1], "the one enlarged and downloaded is the same");
  return svg ? svg[1] : "";
}

const NAMES = "svg g defs symbol use a title desc path rect circle ellipse line polyline polygon image text tspan textPath linearGradient radialGradient stop pattern clipPath mask marker filter feGaussianBlur animate animateMotion animateTransform mpath set".split(" ");
// checkSafe: nothing in it but these tags, with quoted attributes, and escaped text. So little that an HTML
// parser reads it as an XML parser does (that they agree in a browser: docs/design.md, Visual Media).
function checkSafe(html, what) {
  const open = [];
  const token = /<(\/?)([A-Za-z]+)((?: [A-Za-z][\w:-]*="[^"<>]*")*)>|([^<>]+)/gy;
  let last = 0;
  for (let m; (m = token.exec(html)); last = token.lastIndex) {
    if (m[4]) {
      assert.ok(open.some((n) => /^(text|tspan|textPath|title|desc)$/.test(n)), `${what}: text ${m[4]}`);
      assert.doesNotMatch(m[4], /&(?!(amp|lt|gt|quot|#39);)/, what);
      continue;
    }
    assert.ok(NAMES.includes(m[2]), `${what}: <${m[2]}>`);
    if (m[1]) {
      assert.equal(open.pop(), m[2], what);
      continue;
    }
    assert.ok(!/^(title|desc)$/.test(open.at(-1)), `${what}: <${m[2]}> in a <${open.at(-1)}>`);
    open.push(m[2]);
    for (const [, name, value] of m[3].matchAll(/ ([\w:-]+)="([^"]*)"/g)) {
      assert.doesNotMatch(name, /^(on|data-|class$|name$|tabindex$|xlink|src)/i, `${what}: ${name}`);
      if (name === "id") assert.match(value, /^svg-/, what);
      if (name === "href") assert.match(value, m[2] === "a" || m[2] === "image" ? /^(#svg-|https?:\/\/)/ : /^#svg-/, what);
      if (name === "attributeName") assert.doesNotMatch(value, /href|^on|style|class/i, what);
      if (name === "style") assert.match(value, /^background-color:[#\w(),.% /]+$/, what);
      if (open.length === 1) assert.doesNotMatch(name, /^(transform|filter|x|y)$/, what);
      assert.doesNotMatch(value, /javascript:|url\((?!#svg-)|evil/i, `${what}: ${name}`);
    }
  }
  assert.equal(last, html.length, `${what}: not read to its end: ${html.slice(last, last + 80)}`);
  assert.equal(open.length, 0, what);
}

for (const where of Object.keys(built)) {
  for (const { name, source } of SAMPLES) {
    test(`${where}: ${name}`, () => checkSafe(graphicOf(where, source), name));
  }
}

test("a file of the workspace goes the same way", () => {
  const sb = page();
  for (const { name, source } of SAMPLES) {
    const html = sb.renderSVGPreview(source);
    if (!/^<div class="visual-error">/.test(html)) checkSafe(html.replace(/^<div class="ws-svg-preview">|<\/div>$/g, ""), name);
  }
});

test("the outermost element cannot be moved out of its card, nor animated out", () => {
  const cover = SAMPLES.find((s) => s.name === "cover").source;
  assert.match(sanitizeSVG(cover), /^<svg(?=[^>]* overflow="hidden")(?=[^>]* width="100%")(?![^>]* (style|transform|class)=)/);
  assert.doesNotMatch(sanitizeSVG(SAMPLES.find((s) => s.name === "cover_animate").source), /<(animate|set)/);
});

test("a drawing keeps its shapes, text, gradients, links and animations", () => {
  checkSafe(graphicOf("chat", GOOD), "good");
  const out = sanitizeSVG(GOOD);
  const p = /<linearGradient id="(svg-\w+-)g"/.exec(out)[1];
  for (const want of [
    '<svg viewBox="0 0 200 100" xmlns="http://www.w3.org/2000/svg" width="100%"',
    "<title>A &amp; B &lt;x&gt;</title>",
    '<stop offset="1" stop-color="blue" stop-opacity=".5">',
    `fill="url(#${p}g)" clip-path="url(#${p}c)"`,
    `<use stroke="black" href="#${p}p">`,
    '<a href="https://example.invalid/x?a=1&amp;b=2" target="_blank" rel="noopener noreferrer"><text x="10" y="20" font-size="12" text-anchor="middle">Hello <tspan font-weight="bold">you &lt;3</tspan></text></a>',
    '<animate attributeName="r" values="10;20;10" dur="2s" begin="0.5s" repeatCount="indefinite">',
  ]) assert.ok(out.includes(want), `${want}\nin ${out}`);
  // Names of another drawing are other names.
  assert.notEqual(/id="(svg-\w+-)g"/.exec(sanitizeSVG(GOOD.replace("Hello", "Bye")))[1], p);
});

test("a bot's shorter ways of writing one work: no xmlns, names in lower case, a background", () => {
  const out = sanitizeSVG('<svg viewbox="0 0 9 9" style="background: #fff"><lineargradient id="g"/><path d="M0 0"/></svg>');
  assert.match(out, /^<svg viewBox="0 0 9 9"[^>]* style="background-color:#fff"><linearGradient id="svg-\w+-g"><\/linearGradient><path d="M0 0"><\/path><\/svg>$/);
});

test("left out: an SVG name of another language, CSS escapes and comments, an animation that waits for an event", () => {
  const out = sanitizeSVG('<svg xmlns="http://www.w3.org/2000/svg"><path xmlns="http://www.w3.org/1999/xhtml" d="M1 1"/><g fill="r\\65 d" stroke="/**/red" color="@x"/><rect><animate attributeName="x" to="9" begin="g.click;1s" end="2.5s;indefinite"/></rect></svg>');
  assert.match(out, /<svg [^>]*><g><\/g><rect><animate attributeName="x" to="9" end="2\.5s;indefinite"><\/animate><\/rect><\/svg>$/);
});

test("what is not a drawing gives null", () => {
  for (const bad of ["", "x", "<p>x</p>", "<svg>", '<svg xmlns="http://www.w3.org/1999/xhtml"/>', "<svg xmlns='http://www.w3.org/2000/svg'><g></svg>"]) assert.equal(sanitizeSVG(bad), null, bad);
});

// As the browser's CSSStyleSheet gives them.
class StyleSheet {
  replaceSync(text) {
    this.cssRules = [...text.matchAll(/([^{}]+)\{([^{}]*)\}/g)].map((m) => {
      const said = new Map(m[2].split(";").filter((d) => d.trim()).map((d) => [d.split(":")[0].trim(), d.slice(d.indexOf(":") + 1).trim()]));
      return { selectorText: m[1].trim(), style: Object.assign([...said.keys()], { getPropertyValue: (n) => said.get(n) }) };
    });
  }
}

test("the drawing's own style sheet becomes attributes", () => {
  globalThis.CSSStyleSheet = StyleSheet;
  try {
    const out = sanitizeSVG(`<svg xmlns="http://www.w3.org/2000/svg"><style>.a{fill:red;position:fixed;stroke:url(//evil.invalid)} rect{fill:blue;stroke:green} #sidebar{fill:red} body *{fill:red}</style><rect class="a" style="opacity:.5"/><rect/></svg>`);
    assert.ok(out.includes('<rect fill="red" stroke="green" opacity=".5"></rect><rect fill="blue" stroke="green"></rect>'), out);
  } finally {
    delete globalThis.CSSStyleSheet;
  }
});

test("style sheets that cost too much are left out, the drawing stays", () => {
  globalThis.CSSStyleSheet = StyleSheet;
  try {
    const drawn = (rules, shapes, deep = 0) => sanitizeSVG(`<svg><style>${rules}</style>${"<g>".repeat(deep)}${'<rect class="a" width="1"/>'.repeat(shapes)}${"</g>".repeat(deep)}</svg>`);
    const many = (n, rule) => Array.from({ length: n }, (_, i) => rule(i)).join("");
    // An ordinary large drawing: 60 classes, 2,000 shapes.
    assert.equal(drawn(many(60, (i) => `.${i ? "c" + i : "a"}{fill:red}`), 2000).match(/<rect width="1" fill="red">/g).length, 2000);
    // More than 500 rules are no trouble by themselves.
    assert.match(drawn(many(600, (i) => `.c${i}{fill:blue}`) + ".a{fill:red}", 3), /fill="red"/);
    assert.match(drawn("g rect{fill:red}", 3, 5), /fill="red"/);
    for (const [what, out] of [
      ["500 rules for 1,000 shapes", drawn(many(500, (i) => `rect{fill:#${100000 + i}}`), 1000)],
      ["3,000 rules that name no shape", drawn(many(3000, () => ".zz{fill:red}") + ".a{fill:red}", 1000)],
      ["one with 3,000 selectors", drawn("a,".repeat(3000) + ".a{fill:red}", 1000)],
      ["one long value", drawn(`.a{font-family:${"x".repeat(5000)}}`, 1000)],
      ["shapes deep in others", drawn(many(80, () => "g rect{fill:red}"), 500, 700)],
      [":has()", drawn("rect:has(a){fill:red}", 1)],
    ]) {
      assert.doesNotMatch(out, /fill=|font-family=/, what);
      assert.ok(out.match(/<rect width="1">/g).length >= 1, what);
      checkSafe(out, what);
    }
  } finally {
    delete globalThis.CSSStyleSheet;
  }
});

test("a drawing of parts of parts of parts stays small", () => {
  const levels = (n, ten) => `<svg><defs><g id="l0">${"<rect/>".repeat(ten)}</g>${Array.from({ length: n }, (_, i) => `<g id="l${i + 1}">${`<use href="#l${i}"/>`.repeat(ten)}</g>`).join("")}</defs><use href="#l${n}"/><use href="#l0"/></svg>`;
  // How many elements a browser draws of it.
  const drawnBy = (out) => {
    const { documentElement: root } = new DOMParser().parseFromString(out);
    const all = root.descendants();
    const count = (el) => 1 + el.childNodes.reduce((n, c) => n + count(c), 0) + (el.localName === "use" ? count(all.find((e) => `#${e.getAttribute("id")}` === el.getAttribute("href"))) : 0);
    return count(root);
  };
  const small = sanitizeSVG(levels(2, 10));
  assert.equal(small.match(/<use/g).length, 22, "an ordinary one keeps them all");
  for (const n of [4, 6, 30]) {
    const out = sanitizeSVG(levels(n, 10));
    assert.ok(drawnBy(out) < 30000, `${n} levels: ${drawnBy(out)}`);
    assert.match(out, /<use href="#svg-\w+-l0"><\/use><\/svg>$/, "a small one after a large one stays");
  }
  // Two with one name (the first is not drawn, or is small), and parts that stand in themselves.
  const big = `<g id="x">${"<rect/>".repeat(300)}</g>`;
  for (const first of ['<foo id="x"/>', '<g id="x" ID="y"/>', '<g id="x"/>']) assert.ok((sanitizeSVG(`<svg>${first}${big}${'<use href="#x"/>'.repeat(300)}</svg>`).match(/<use/g) || []).length <= 67, first);
  assert.doesNotMatch(sanitizeSVG('<svg id="r"><g id="a"><use href="#b"/></g><g id="b"><use xlink:href="#a" xmlns:xlink="http://www.w3.org/1999/xlink"/></g><use href="#r"/></svg>'), /<use/);
});

test("no way of writing the outermost element's name lets it be animated", () => {
  const set = (id, href) => sanitizeSVG(`<svg ${id}><g id="g"><set ${href} attributeName="overflow" to="visible"/></g></svg>`);
  assert.match(set('id="r"', 'href="#g"'), /<set /, "another element may");
  for (const [id, href] of [
    ['id="r"', 'href="#r"'],
    ['ID="r"', 'href="#r"'],
    ['Id="r"', 'HREF="#r"'],
    ['id="q" ID="r"', 'href="#r"'],
    ['ID="r"', 'xlink:href="#r" xmlns:xlink="http://www.w3.org/1999/xlink"'],
    ['id="r"', 'href=" #\u200br"'],
    ['id="ü"', 'href="#ü"'],
  ]) assert.doesNotMatch(set(id, href), /<set/, `${id} ${href}`);
  // A name with a % is refused: the browser reads #r%78 as #rx.
  for (const [id, href] of [['id="rx"', "#r%78"], ['id="r"', "#%72"], ['id="r%78"', "#r%78"]]) assert.doesNotMatch(set(id, `href="${href}"`), /href=/, href);
});

test("Expand shows a diagram as an image, an empty one too", () => {
  const code = slice('case "expand-visual": {', 'case "download-svg": {');
  for (const [cls, source, want] of [["mermaid-card", "", "image"], ["mermaid-card", "eA==", "image"], ["svg-card", undefined, "markup"]]) {
    const shown = [];
    const card = { classList: { contains: (c) => c === cls }, dataset: { mermaid: source } };
    vm.runInNewContext(`switch ("expand-visual") { ${code} }`, { el: { closest: () => card }, visualSVGString: () => "<svg>", svgImageHTML: () => "image", openSVGLightbox: (x) => shown.push(x === "<svg>" ? "markup" : x) });
    assert.deepEqual(shown, [want], `${cls} ${source}`);
  }
});

test("svgImageHTML: whatever the drawing says stays inside of an image's address", () => {
  const html = svgImageHTML('<svg viewBox="0 0 120.4 60" onload="x">"\'><img src=x onerror=y></svg>', 'a "b"');
  assert.match(html, /^<img class="svg-image" src="data:image\/svg\+xml,[^"<>\s]*" width="120" height="60" alt="a &quot;b&quot;">$/);
  assert.doesNotMatch(svgImageHTML("<svg></svg>"), /width/);
});
