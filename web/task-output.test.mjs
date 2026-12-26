// node --test web/task-output.test.mjs — a task's deliverable is rendered as Markdown, as safely as a bot's reply
import assert from "node:assert/strict";
import { readFileSync } from "node:fs";
import { dirname, join } from "node:path";
import { test } from "node:test";
import { fileURLToPath } from "node:url";
import vm from "node:vm";

const here = dirname(fileURLToPath(import.meta.url));
const appJS = readFileSync(join(here, "app.js"), "utf8");
const css = readFileSync(join(here, "styles.css"), "utf8");
const markedJS = readFileSync(join(here, "vendor", "marked.min.js"), "utf8");

function slice(from, to) {
  const i = appJS.indexOf(from);
  assert.ok(i >= 0, `missing start anchor: ${from}`);
  const j = appJS.indexOf(to, i);
  assert.ok(j > i, `missing end anchor: ${to}`);
  return appJS.slice(i, j);
}

const code = [
  slice("const ESC_MAP =", "function num("),
  slice("// 2. Markdown + Mermaid", "// ---- Code blocks:"),
  slice("const COPY_ICON_SVG =", "function renderTurnInterimNotes("),
  slice("// --- task_event structured meta cards", "function renderMessage(m, pod, ctx = {}) {"),
].join("\n");

function load({ marked = true } = {}) {
  const sb = {
    URL,
    location: { origin: "http://ratchet.test" },
    navigator: {},
    findBot: (id) => (id === "task-1" ? { id } : null),
    taskTitle: () => "A task",
    isTaskBot: () => true,
    fmtShortWhen: () => "",
    fmtDate: () => "",
    unwrapEventContent: String,
  };
  sb.window = sb;
  vm.createContext(sb);
  if (marked) vm.runInContext(markedJS, sb);
  vm.runInContext(code, sb);
  if (marked) sb.configureMarkdown();
  return sb;
}

const message = (output, more = {}) => ({
  seq: 7,
  event_type: "task_event",
  content: JSON.stringify({ action: "completed", task_id: "task-1", summary: "Done", output, ...more }),
});
const closed = { id: "task-1", task_status: "closed", task_result: "Done" };

// Every place the deliverable shows: the card in the parent's chat and in the task's own thread, the
// same for a deleted task, and the card at the bottom of the task's thread.
const cards = {
  "the completion card": (sb, output) => sb.renderTaskEventCard(message(output), { id: "pod" }),
  "the card of a deleted task": (sb, output) => sb.renderTaskEventCard(message(output, { task_id: "gone" }), { id: "pod" }),
  "the card at the end of the task's thread": (sb, output) => sb.renderTaskBottomSummaryCard(closed, { messages: [message(output)] }),
};

// body is what the card shows of the deliverable.
function body(html) {
  const m = html.match(/<div class="task-(?:event|completion)-output-body msg-content">([\s\S]*?)<\/div><\/details>/);
  assert.ok(m, "no Markdown body in " + html);
  return m[1];
}

const REPORT = "# Report\n\n- one\n- **two**\n\n```go\nfmt.Println(1 < 2)\n```\n\n| a | b |\n|---|---|\n| 1 | 2 |\n\n[site](https://example.com) [file](/workspace/x.md)";

for (const [where, render] of Object.entries(cards)) {
  test(`${where} renders the deliverable as the chat does`, () => {
    const sb = load();
    const html = body(render(sb, REPORT));
    assert.match(html, /<h1[^>]*>[\s\S]*Report/);
    assert.match(html, /<li><strong>two<\/strong><\/li>|<li>\s*<strong>two/);
    assert.match(html, /<pre><code class="language-go">fmt\.Println\(1 &lt; 2\)/);
    assert.match(html, /<table>[\s\S]*<td>2<\/td>/);
    assert.match(html, /<a href="https:\/\/example\.com" target="_blank" rel="noopener noreferrer">site<\/a>/);
    assert.match(html, /<a href="\/workspace\/x\.md">file<\/a>/);
    assert.equal(html, sb.renderMarkdown(REPORT));
  });
}

const HOSTILE = [
  // as in the tests of the chat's renderer
  'Inspecting <script>alert("xss")</script> and <img src=x onerror=alert(1)> and [click](javascript:alert(2))',
  '</code></pre></div><img src=x onerror=alert(1)><script>alert(2)</script>',
  "</div></details><button data-action=\"task-reopen\" onclick=alert(1)>x</button>",
  "<svg/onload=alert(1)><iframe srcdoc='<script>alert(1)</script>'></iframe><style>*{display:none}</style>",
  "```\n</code></pre><script>alert(1)</script>\n```",
  '```"><img src=x onerror=alert(1)>\nx\n```',
  '[a](JaVaScRiPt:alert(1)) [b](java&#x09;script:alert(1)) [c](vbscript:x) [d](data:text/html;base64,PHNjcmlwdD4=) <javascript:alert(1)>',
  '[t](https://example.com "\\" onmouseover=alert(1) x=\\"") ![" onerror="alert(1)](x.png) ![s](javascript:alert(1))',
  "[ref]\n\n[ref]: javascript:alert(1)",
  "# <img src=x onerror=alert(1)>\n\n| <script>alert(1)</script> |\n|---|\n| <b onclick=x>y</b> |",
];
const TAGS = new Set("a blockquote br code del div em figure h1 h2 h3 h4 h5 h6 hr img input li ol p pre span strong table tbody td th thead tr ul".split(" "));
const ATTRS = new Set(["alt", "align", "aria-label", "aria-hidden", "class", "data-md-permalink", "data-md-slug", "href", "id", "loading", "rel", "src", "tabindex", "target", "title"]);

// checkSafe reads the tags as a browser would: outside of quotes a value ends at a blank.
function checkSafe(html, what) {
  for (const m of html.matchAll(/<\/?([a-zA-Z][^\s/>]*)((?:"[^"]*"|'[^']*'|[^"'>])*)>/g)) {
    assert.ok(TAGS.has(m[1].toLowerCase()), `${what}: <${m[1]}> in ${html}`);
    for (const a of m[2].matchAll(/([^\s=/"']+)(?:\s*=\s*("[^"]*"|'[^']*'|[^\s"']+))?/g)) {
      const name = a[1].toLowerCase();
      assert.ok(ATTRS.has(name), `${what}: attribute ${name} in ${m[0]}`);
      if (name === "href" || name === "src") {
        const url = new URL(a[2].slice(1, -1).replace(/&amp;/g, "&"), "http://ratchet.test");
        assert.ok(["http:", "https:"].includes(url.protocol), `${what}: ${m[0]}`);
      }
    }
  }
  assert.doesNotMatch(html.replace(/<\/?[a-zA-Z](?:"[^"]*"|[^">])*>/g, ""), /<[a-zA-Z/!?]/, `${what}: an open tag in ${html}`);
}

for (const [where, render] of Object.entries(cards)) {
  for (const marked of [true, false]) {
    test(`${where} lets nothing hostile through${marked ? "" : ", without the Markdown library"}`, () => {
      const sb = load({ marked });
      for (const bad of HOSTILE) {
        const html = render(sb, bad);
        const inner = body(html);
        checkSafe(inner, JSON.stringify(bad));
        assert.equal(inner, sb.renderMarkdown(bad), "not what the chat makes of it");
        assert.equal(html.split("<details").length, 2);
        assert.equal(html.split("</details>").length, 2, "it leaves its box");
      }
    });
  }
}

// Text that marked takes the square of its length for. Counted, not timed: how many characters it looked at.
for (const [what, piece] of [["bold", "**a "], ["italic", "_a "], ["links", "![a]("], ["code", "`a"], ["bold that ends", "**a**"]]) {
  test(`many marks of one kind cost no more than the bound: ${what}`, () => {
    for (const size of [24000, 200000]) {
      const sb = load();
      let looked = 0;
      const { emStrong, link } = sb.marked.Tokenizer.prototype;
      sb.marked.Tokenizer.prototype.emStrong = function (src, ...r) { const t = emStrong.call(this, src, ...r); if (!t && /^[*_]/.test(src)) looked += src.length; return t; };
      sb.marked.Tokenizer.prototype.link = function (src) { const t = link.call(this, src); if (!t && /^!?\[/.test(src)) looked += src.length; return t; };
      const text = piece.repeat(Math.ceil(size / piece.length));
      const t0 = performance.now();
      const html = body(cards["the completion card"](sb, text));
      const ms = performance.now() - t0;
      assert.ok(looked <= 3e6 + size + 1, `${size}: ${looked} characters looked at`);
      assert.ok(ms < 2500, `${size}: ${ms} ms`); // unbounded: 4 s for 24,000, minutes for 200,000
      checkSafe(html, what);
      assert.equal(html.match(/a/g).length >= text.length / piece.length, true, "text is lost");
    }
  });
}

test("past the bound the text is still escaped, and the next text is not affected", () => {
  const sb = load();
  const bad = "`a".repeat(60000) + " <img src=x onerror=alert(1)> **b**";
  const html = sb.renderMarkdown(bad);
  checkSafe(html, "past the bound");
  assert.ok(html.includes("&lt;img src=x onerror=alert(1)&gt; **b**"));
  assert.ok(sb.renderMarkdown("**a ".repeat(6000) + "\n\n**b**").includes("<p>**b**</p>"));
  assert.match(sb.renderMarkdown("**b** ~~c~~ [d](https://example.com)"), /<strong>b<\/strong> <del>c<\/del> <a href/);
});

test("a long real document is rendered as without the bound", () => {
  const doc = readFileSync(join(here, "..", "docs", "design.md"), "utf8");
  const sb = load();
  const free = load();
  const bounded = sb.renderMarkdown(doc);
  vm.runInContext("markdownSearched = markdownInline = -Infinity; createHeadingSlugger = ((own) => () => { markdownSearched = markdownInline = -Infinity; return own(); })(createHeadingSlugger)", free);
  assert.equal(bounded, free.renderMarkdown(doc));
  assert.ok(vm.runInContext("markdownSearched < MARKDOWN_SEARCH_LIMIT / 10 && markdownInline < MARKDOWN_INLINE_LIMIT / 10", sb));
});

test("Copy gives the Markdown source", () => {
  const sb = load();
  const thread = { messages: [message(REPORT)] };
  for (const kind of ["task-event-output", "task-bottom-output"]) {
    assert.equal(sb.resolveBotOutputCopyText({ copyKind: kind, msgSeq: "7" }, { thread, bot: closed }), REPORT);
  }
});

test("a click in the deliverable does nothing, but its buttons work", () => {
  const sb = load();
  const card = { name: "card", action: true };
  const output = { name: "output", parent: card, output: true };
  const text = { name: "text", parent: output };
  const copyCode = { name: "copy code", parent: output, action: true };
  const label = { name: "in the button", parent: copyCode };
  const title = { name: "title", parent: card };
  for (const n of [card, output, text, copyCode, label, title]) {
    n.contains = (o) => {
      for (; o; o = o.parent) if (o === n) return true;
      return false;
    };
    n.closest = (sel) => {
      const key = { ".task-event-output": "output", "[data-action]": "action" }[sel];
      assert.ok(key, sel);
      let e = n;
      while (e && !e[key]) e = e.parent;
      return e || null;
    };
  }
  const plain = [output, text, copyCode, label, title, card].filter((n) => sb.isPlainTaskOutputClick(n)).map((n) => n.name);
  assert.deepEqual(plain, ["output", "text"]);
  const handler = slice("Selecting/copying text or toggling <details> inside a task deliverable", 'const el = e.target.closest("[data-action]");');
  assert.match(handler, /if \(isPlainTaskOutputClick\(e\.target\)\) return;/);
});

test("the boxes keep their height, scroll by themselves and leave line breaks to the Markdown", () => {
  for (const cls of ["task-event-output-body", "task-completion-output-body"]) {
    const rule = css.match(new RegExp(`\\n\\.${cls} \\{([^}]*)\\}`));
    assert.ok(rule, cls);
    assert.match(rule[1], /max-height: 420px;/);
    assert.match(rule[1], /overflow-y: auto;/);
    assert.doesNotMatch(rule[1], /white-space/);
  }
});
