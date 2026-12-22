// node --test web/chat-selection-nested.test.mjs — unit tests for nested inline markdown selection restoration
import assert from "node:assert/strict";
import { readFileSync } from "node:fs";
import { dirname, join } from "node:path";
import { test } from "node:test";
import { fileURLToPath } from "node:url";
import vm from "node:vm";

const here = dirname(fileURLToPath(import.meta.url));
const appJS = readFileSync(join(here, "app.js"), "utf8");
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
  slice("function estimateTableCols(", "function renderStreaming("),
  slice("function nodeInsideContainer(", "function hydrateTimelineNode("),
].join("\n");

const NAMED_TEST_ENTITIES = {
  "&lt;": "<",
  "&gt;": ">",
  "&quot;": '"',
  "&apos;": "'",
  "&amp;": "&",
  "&mdash;": "\u2014",
  "&ndash;": "\u2013",
  "&copy;": "\u00A9",
  "&nbsp;": "\u00A0",
  "&hellip;": "\u2026",
};

function decodeEntities(s) {
  return String(s || "").replace(/&(?:#(\d+)|#[xX]([0-9a-fA-F]+)|[a-zA-Z][a-zA-Z0-9]*);/g, (m, dec, hex) => {
    if (dec || hex) {
      const cp = dec ? parseInt(dec, 10) : parseInt(hex, 16);
      if (!Number.isFinite(cp) || cp === 0 || cp > 0x10ffff || (cp >= 0xd800 && cp <= 0xdfff)) return "\uFFFD";
      return String.fromCodePoint(cp);
    }
    return Object.prototype.hasOwnProperty.call(NAMED_TEST_ENTITIES, m) ? NAMED_TEST_ENTITIES[m] : m;
  });
}

function camelKey(attr) {
  return attr.slice(5).replace(/-([a-z])/g, (_, ch) => ch.toUpperCase());
}

function makeClassList(el) {
  const set = new Set();
  const sync = () => { el._className = [...set].join(" "); };
  return {
    _reset(str) {
      set.clear();
      for (const c of String(str || "").split(/\s+/).filter(Boolean)) set.add(c);
      sync();
    },
    add(...cs) { cs.forEach((c) => c && set.add(c)); sync(); },
    remove(...cs) { cs.forEach((c) => set.delete(c)); sync(); },
    contains(c) { return set.has(c); },
  };
}

function makeTextNode(data) {
  return {
    nodeType: 3,
    data: String(data ?? ""),
    parentNode: null,
    get textContent() { return this.data; },
    set textContent(v) { this.data = String(v ?? ""); },
    get nextSibling() {
      if (!this.parentNode) return null;
      const a = this.parentNode.childNodes;
      const i = a.indexOf(this);
      return i >= 0 ? a[i + 1] || null : null;
    },
    get previousSibling() {
      if (!this.parentNode) return null;
      const a = this.parentNode.childNodes;
      const i = a.indexOf(this);
      return i > 0 ? a[i - 1] || null : null;
    },
    appendData(str) { this.data += String(str ?? ""); },
    deleteData(off, count) { this.data = this.data.slice(0, off) + this.data.slice(off + count); },
    replaceData(off, count, str) { this.data = this.data.slice(0, off) + String(str ?? "") + this.data.slice(off + count); },
    remove() {
      if (!this.parentNode) return;
      const a = this.parentNode.childNodes;
      const i = a.indexOf(this);
      if (i >= 0) a.splice(i, 1);
      this.parentNode = null;
    },
  };
}

function parseHTMLInto(parent, html) {
  parent.childNodes.length = 0;
  const s = String(html || "");
  const stack = [parent];
  const voidTags = new Set(["br", "hr", "img", "input", "meta", "link"]);
  const tagRe = /<!--[\s\S]*?-->|<\/([a-zA-Z0-9-]+)\s*>|<([a-zA-Z0-9-]+)((?:\s+[^<>]*?)?)\s*(\/?)>/g;
  let last = 0;
  let m;
  while ((m = tagRe.exec(s)) !== null) {
    if (m.index > last) {
      const txt = decodeEntities(s.slice(last, m.index));
      if (txt) stack[stack.length - 1].appendChild(makeTextNode(txt));
    }
    last = tagRe.lastIndex;
    if (m[0].startsWith("<!--")) continue;
    if (m[1]) {
      const closeTag = m[1].toUpperCase();
      for (let i = stack.length - 1; i > 0; i--) {
        if (stack[i].tagName === closeTag) { stack.length = i; break; }
      }
      continue;
    }
    const tag = m[2];
    const attrStr = m[3] || "";
    const selfClose = Boolean(m[4]) || voidTags.has(tag.toLowerCase());
    const el = makeElement(tag);
    const attrRe = /([a-zA-Z0-9_:-]+)(?:\s*=\s*(?:"([^"]*)"|'([^']*)'|([^\s"'=<>]+)))?/g;
    let am;
    while ((am = attrRe.exec(attrStr)) !== null) {
      const name = am[1];
      const val = am[2] !== undefined ? decodeEntities(am[2]) : am[3] !== undefined ? decodeEntities(am[3]) : am[4] !== undefined ? decodeEntities(am[4]) : "";
      if (name === "class") el.className = val;
      else if (name === "id") el.id = val;
      else if (name === "hidden") el.hidden = true;
      else if (name.startsWith("data-")) el.dataset[camelKey(name)] = val;
      else el.attrs[name] = val;
    }
    stack[stack.length - 1].appendChild(el);
    if (!selfClose) stack.push(el);
  }
  if (last < s.length) {
    const txt = decodeEntities(s.slice(last));
    if (txt) stack[stack.length - 1].appendChild(makeTextNode(txt));
  }
}

function matchesSelectorPart(el, sel) {
  if (!el || el.nodeType !== 1) return false;
  let rest = sel.trim();
  if (!rest) return false;
  if (rest.startsWith(":scope >")) rest = rest.slice(":scope >".length).trim();
  const parts = rest.split(/\s+/);
  if (parts.length > 1) {
    if (!matchesSelectorPart(el, parts[parts.length - 1])) return false;
    let cur = el.parentNode;
    for (let i = parts.length - 2; i >= 0; i--) {
      while (cur && !matchesSelectorPart(cur, parts[i])) cur = cur.parentNode;
      if (!cur) return false;
      cur = cur.parentNode;
    }
    return true;
  }
  const attrRe = /\[([a-zA-Z0-9_-]+)(?:="([^"]*)")?\]/g;
  const attrs = [];
  rest = rest.replace(attrRe, (_, k, v) => { attrs.push([k, v]); return ""; });
  const tagMatch = rest.match(/^([a-zA-Z0-9-]+)/);
  if (tagMatch) {
    if (el.tagName !== tagMatch[1].toUpperCase()) return false;
    rest = rest.slice(tagMatch[1].length);
  }
  const classes = rest.split(".").filter(Boolean);
  for (const c of classes) if (!el.classList.contains(c)) return false;
  for (const [k, v] of attrs) {
    if (k.startsWith("data-")) {
      const dk = camelKey(k);
      if (!(dk in el.dataset)) return false;
      if (v !== undefined && String(el.dataset[dk]) !== v) return false;
    } else if (!(k in el.attrs) || (v !== undefined && String(el.attrs[k]) !== v)) return false;
  }
  return true;
}

function matchesSelector(el, sel) {
  return String(sel || "").split(",").some((p) => matchesSelectorPart(el, p));
}

function makeElement(tag) {
  const el = {
    nodeType: 1,
    tagName: String(tag || "div").toUpperCase(),
    id: "",
    _className: "",
    dataset: {},
    attrs: {},
    hidden: false,
    isConnected: true,
    parentNode: null,
    childNodes: [],
    get className() { return this._className; },
    set className(v) { this.classList._reset(v); },
    get children() { return this.childNodes.filter((c) => c.nodeType === 1); },
    get firstChild() { return this.childNodes[0] || null; },
    get lastChild() { return this.childNodes[this.childNodes.length - 1] || null; },
    get firstElementChild() { return this.children[0] || null; },
    get nextSibling() {
      if (!this.parentNode) return null;
      const a = this.parentNode.childNodes;
      const i = a.indexOf(this);
      return i >= 0 ? a[i + 1] || null : null;
    },
    get previousSibling() {
      if (!this.parentNode) return null;
      const a = this.parentNode.childNodes;
      const i = a.indexOf(this);
      return i > 0 ? a[i - 1] || null : null;
    },
    get textContent() { return this.childNodes.map((c) => c.textContent).join(""); },
    set textContent(v) { this.childNodes.length = 0; const s = String(v ?? ""); if (s) this.appendChild(makeTextNode(s)); },
    get innerHTML() {
      return this.childNodes.map((c) => {
        if (c.nodeType === 3) return c.data;
        const cls = c._className ? ` class="${c._className}"` : "";
        return `<${c.tagName.toLowerCase()}${cls}>${c.innerHTML}</${c.tagName.toLowerCase()}>`;
      }).join("");
    },
    set innerHTML(v) { parseHTMLInto(this, v); },
    get outerHTML() {
      const cls = this._className ? ` class="${this._className}"` : "";
      return `<${this.tagName.toLowerCase()}${cls}>${this.innerHTML}</${this.tagName.toLowerCase()}>`;
    },
    appendChild(child) { if (child.parentNode) child.remove(); child.parentNode = this; this.childNodes.push(child); return child; },
    insertBefore(child, ref) {
      if (child.parentNode) child.remove();
      child.parentNode = this;
      if (!ref) { this.childNodes.push(child); return child; }
      const i = this.childNodes.indexOf(ref);
      if (i >= 0) this.childNodes.splice(i, 0, child); else this.childNodes.push(child);
      return child;
    },
    replaceChild(fresh, old) {
      if (fresh.parentNode) fresh.remove();
      const i = this.childNodes.indexOf(old);
      if (i >= 0) { old.parentNode = null; fresh.parentNode = this; this.childNodes[i] = fresh; }
      return old;
    },
    replaceWith(fresh) { if (this.parentNode) this.parentNode.replaceChild(fresh, this); },
    removeChild(child) { const i = this.childNodes.indexOf(child); if (i >= 0) { this.childNodes.splice(i, 1); child.parentNode = null; } return child; },
    remove() { if (this.parentNode) this.parentNode.removeChild(this); },
    contains(node) { let cur = node; while (cur) { if (cur === this) return true; cur = cur.parentNode; } return false; },
    querySelectorAll(sel) {
      const out = [];
      const direct = String(sel).startsWith(":scope >");
      const walk = (n) => {
        for (const c of n.childNodes) {
          if (c.nodeType === 1) {
            if (matchesSelector(c, sel)) out.push(c);
            if (!direct) walk(c);
          }
        }
      };
      walk(this);
      return out;
    },
    querySelector(sel) { return this.querySelectorAll(sel)[0] || null; },
  };
  el.classList = makeClassList(el);
  return el;
}

function makeHarness() {
  const rootDoc = makeElement("body");
  let range = null;
  let anchor = null;
  let focus = null;

  function isAttached(n) { return Boolean(n && rootDoc.contains(n)); }
  function liveRange() {
    if (!range) return null;
    if (!isAttached(range.startContainer) || !isAttached(range.endContainer)) {
      range = null; anchor = null; focus = null;
      return null;
    }
    return range;
  }
  function docOrderNodes() {
    const tns = [];
    const walk = (n) => {
      for (const c of n.childNodes || []) {
        if (c.nodeType === 3) tns.push(c);
        else if (c.nodeType === 1) walk(c);
      }
    };
    walk(rootDoc);
    return tns;
  }

  const selection = {
    get rangeCount() { return liveRange() ? 1 : 0; },
    get isCollapsed() { const r = liveRange(); return !r || (r.startContainer === r.endContainer && r.startOffset === r.endOffset); },
    get anchorNode() { return liveRange() ? (anchor ? anchor.node : range.startContainer) : null; },
    get anchorOffset() { return liveRange() ? (anchor ? anchor.offset : range.startOffset) : 0; },
    get focusNode() { return liveRange() ? (focus ? focus.node : range.endContainer) : null; },
    get focusOffset() { return liveRange() ? (focus ? focus.offset : range.endOffset) : 0; },
    getRangeAt(i) { const r = liveRange(); if (!r || i !== 0) throw new Error("no range"); return r; },
    removeAllRanges() { range = null; anchor = null; focus = null; },
    addRange(r) {
      range = { ...r };
      anchor = { node: r.startContainer, offset: r.startOffset };
      focus = { node: r.endContainer, offset: r.endOffset };
    },
    setBaseAndExtent(an, ao, fn, fo) {
      anchor = { node: an, offset: ao };
      focus = { node: fn, offset: fo };
      const tns = docOrderNodes();
      const ai = tns.indexOf(an);
      const fi = tns.indexOf(fn);
      if (ai > fi || (ai === fi && ao > fo)) {
        range = { startContainer: fn, startOffset: fo, endContainer: an, endOffset: ao };
      } else {
        range = { startContainer: an, startOffset: ao, endContainer: fn, endOffset: fo };
      }
    },
    toString() {
      const r = liveRange();
      if (!r) return "";
      if (r.startContainer === r.endContainer && r.startContainer.nodeType === 3) {
        return r.startContainer.data.slice(r.startOffset, r.endOffset);
      }
      const tns = docOrderNodes();
      const si = tns.indexOf(r.startContainer);
      const ei = tns.indexOf(r.endContainer);
      if (si < 0 || ei < 0 || si > ei) return "";
      let out = "";
      for (let i = si; i <= ei; i++) {
        const s = i === si ? r.startOffset : 0;
        const e = i === ei ? r.endOffset : tns[i].data.length;
        const chunk = tns[i].data.slice(s, e);
        if (i > si && chunk && out && !out.endsWith("\n") && !out.endsWith(" ")) {
          if (tns[i - 1].parentNode !== tns[i].parentNode) out += "\n";
        }
        out += chunk;
      }
      return out;
    },
  };

  const documentMock = {
    createElement: (tag) => {
      const el = makeElement(tag);
      if (String(tag).toLowerCase() === "textarea") {
        Object.defineProperty(el, "value", {
          get() { return this.textContent; },
          enumerable: true,
        });
      }
      return el;
    },
    createTextNode: (t) => makeTextNode(t),
    createRange: () => ({
      startContainer: null, startOffset: 0, endContainer: null, endOffset: 0,
      setStart(n, o) { this.startContainer = n; this.startOffset = o; },
      setEnd(n, o) { this.endContainer = n; this.endOffset = o; },
    }),
    addEventListener: () => {},
    activeElement: null,
  };
  const windowMock = { getSelection: () => selection, addEventListener: () => {} };

  const sandbox = {
    window: windowMock,
    globalThis: null,
    self: null,
    document: documentMock,
    location: { origin: "http://localhost:8080" },
    URL,
    Map, Set, WeakMap, Date, Math, Number, String, Boolean, Array, Object, JSON, RegExp, Error,
    decodeURIComponent,
  };
  sandbox.globalThis = sandbox;
  sandbox.self = sandbox;
  vm.createContext(sandbox);
  vm.runInContext(markedJS, sandbox);
  sandbox.window.marked = sandbox.marked || sandbox.window.marked;
  vm.runInContext(code, sandbox);
  sandbox.configureMarkdown();

  function streamMessageEl(md, { rawOnly = false } = {}) {
    const msg = makeElement("div");
    msg.className = "msg assistant final msg-stream";
    const content = makeElement("div");
    content.className = "msg-content";
    const sc = makeElement("div");
    sc.className = "stream-content stream-blocks";
    if (rawOnly) {
      const seg = makeElement("div");
      seg.className = "stream-seg";
      seg.dataset.segKind = "text";
      for (const para of String(md).split(/\n{2,}/)) {
        const p = makeElement("p");
        p.className = "stream-para";
        p.appendChild(makeTextNode(para));
        seg.appendChild(p);
      }
      sc.appendChild(seg);
    } else {
      sandbox.reconcileStreamContent(sc, md);
    }
    content.appendChild(sc);
    msg.appendChild(content);
    return msg;
  }

  function finalizeMessageEl(md) {
    const msg = makeElement("div");
    msg.className = "msg assistant final";
    const content = makeElement("div");
    content.className = "msg-content";
    content.innerHTML = sandbox.renderMarkdown(md);
    sandbox.processAlerts(content);
    for (const pre of [...content.querySelectorAll("pre")]) {
      const codeEl = pre.querySelector("code");
      if (!codeEl) continue;
      const langM = (codeEl.className || "").match(/language-([\w#+\-./]+)/);
      const lang = langM ? langM[1] : "code";
      const wrap = makeElement("div");
      wrap.className = "code-block";
      const head = makeElement("div");
      head.className = "code-block-head";
      head.innerHTML = `<span class="code-lang">${lang}</span><button class="code-copy">Copy</button>`;
      pre.parentNode.replaceChild(wrap, pre);
      wrap.appendChild(head);
      wrap.appendChild(pre);
    }
    msg.appendChild(content);
    return msg;
  }

  function selectSubstringIn(rootEl, needle) {
    const tns = [];
    const walk = (n) => {
      for (const c of n.childNodes || []) {
        if (c.nodeType === 3) tns.push(c);
        else if (c.nodeType === 1 && !sandbox.isSelectionSkippedElement(c)) walk(c);
      }
    };
    walk(rootEl);
    let raw = "";
    const spans = [];
    let prevPara = null;
    for (const tn of tns) {
      let para = tn.parentNode;
      while (para && para !== rootEl && !para.classList.contains("stream-para")) para = para.parentNode;
      if (prevPara && para !== prevPara && raw.length > 0) raw += "\n\n";
      const start = raw.length;
      raw += tn.data;
      spans.push({ node: tn, start, end: raw.length });
      prevPara = para;
    }
    const pos = raw.indexOf(needle);
    assert.ok(pos >= 0, `needle ${JSON.stringify(needle)} not found in ${JSON.stringify(raw)}`);
    const endPos = pos + needle.length;
    let startB = null;
    let endB = null;
    for (const sp of spans) {
      if (!startB && pos >= sp.start && pos < sp.end) startB = { node: sp.node, offset: pos - sp.start };
      if (endPos > sp.start && endPos <= sp.end) endB = { node: sp.node, offset: endPos - sp.start };
    }
    assert.ok(startB && endB, `failed to map needle bounds for ${JSON.stringify(needle)}`);
    const r = documentMock.createRange();
    r.setStart(startB.node, startB.offset);
    r.setEnd(endB.node, endB.offset);
    selection.removeAllRanges();
    selection.addRange(r);
  }

  function normSelText() {
    const r = selection.getRangeAt(0);
    let scope = r.startContainer.parentNode;
    while (scope && !scope.classList.contains("msg-content")) scope = scope.parentNode;
    const aPt = { node: r.startContainer, offset: r.startOffset, normOffset: -1 };
    const fPt = { node: r.endContainer, offset: r.endOffset, normOffset: -1 };
    const map = sandbox.buildNormalizedTextMap(scope, [aPt, fPt]);
    return map.norm.slice(aPt.normOffset, fPt.normOffset).trim();
  }

  function expectRestore(md, rawNeedle, expectedNorm, opts = {}) {
    rootDoc.childNodes.length = 0;
    const streamEl = streamMessageEl(md, opts);
    rootDoc.appendChild(streamEl);
    selectSubstringIn(streamEl.querySelector(".msg-content"), rawNeedle);
    const snap = sandbox.captureSelectionSnapshot(streamEl);
    assert.ok(snap, `captureSelectionSnapshot returned null for ${JSON.stringify(rawNeedle)}`);
    const finalEl = finalizeMessageEl(md);
    rootDoc.replaceChild(finalEl, streamEl);
    const ok = sandbox.restoreSelectionSnapshot(finalEl, snap);
    assert.equal(ok, true, `restoreSelectionSnapshot failed for ${JSON.stringify(rawNeedle)}`);
    assert.equal(selection.isCollapsed, false, `selection collapsed for ${JSON.stringify(rawNeedle)}`);
    assert.equal(normSelText(), expectedNorm);
  }

  function expectCollapse(streamMd, finalMd, rawNeedle, opts = {}) {
    rootDoc.childNodes.length = 0;
    const streamEl = streamMessageEl(streamMd, opts);
    rootDoc.appendChild(streamEl);
    selectSubstringIn(streamEl.querySelector(".msg-content"), rawNeedle);
    const snap = sandbox.captureSelectionSnapshot(streamEl);
    assert.ok(snap, `captureSelectionSnapshot returned null for ${JSON.stringify(rawNeedle)}`);
    const finalEl = finalizeMessageEl(finalMd);
    rootDoc.replaceChild(finalEl, streamEl);
    const ok = sandbox.restoreSelectionSnapshot(finalEl, snap);
    assert.equal(ok, false, `expected restore to fail and collapse for ${JSON.stringify(rawNeedle)}`);
    assert.equal(selection.isCollapsed, true, `expected collapsed selection for ${JSON.stringify(rawNeedle)}`);
  }

  return { expectRestore, expectCollapse, sandbox };
}

const h = makeHarness();

test("bold nested inside italic (*...**...**...* and _...__...__..._) restores across finalization", () => {
  const star = "See *italic **bold text** more* end.";
  h.expectRestore(star, "See *italic **bold", "See italic bold");
  h.expectRestore(star, "text** more* end.", "text more end.");
  h.expectRestore(star, "bold te", "bold te");
  h.expectRestore(star, "italic **bold text**", "italic bold text");

  const under = "See _italic __bold text__ more_ end.";
  h.expectRestore(under, "See _italic __bold", "See italic bold");
  h.expectRestore(under, "text__ more_ end.", "text more end.");

  const mixed = "See _italic **bold text** more_ and *em __strong__ tail* end.";
  h.expectRestore(mixed, "See _italic **bold", "See italic bold");
  h.expectRestore(mixed, "text** more_ and *em __str", "text more and em str");

  const snakeInEm = "See _italic my_var_name more_ end.";
  h.expectRestore(snakeInEm, "See _italic my_var", "See italic my_var");
  h.expectRestore(snakeInEm, "var_name more_ end.", "var_name more end.");
});

test("italic nested inside bold (**...*...*...**) and triple delimiters (*** / ___) restore", () => {
  const md = "See **bold *italic text* more** end.";
  h.expectRestore(md, "See **bold *ital", "See bold ital");
  h.expectRestore(md, "text* more** end.", "text more end.");
  h.expectRestore(md, "italic te", "italic te");

  h.expectRestore("See ***bold italic*** end.", "See ***bold", "See bold");
  h.expectRestore("See ***bold italic*** end.", "italic*** end.", "italic end.");
  h.expectRestore("See ___bold italic___ end.", "See ___bold", "See bold");
  h.expectRestore("See ***bold** and italic* end.", "See ***bold", "See bold");
  h.expectRestore("See ***bold** and italic* end.", "ld** and it", "ld and it");
  h.expectRestore("See **bold *italic*** end.", "See **bold *it", "See bold it");
  h.expectRestore("See *italic **bold*** end.", "italic **bo", "italic bo");
});

test("inline code nested inside bold, italic, and bold-in-italic restores (including * inside code)", () => {
  const inEm = "See *italic `code_fn()` more* end.";
  h.expectRestore(inEm, "See *italic `code_fn", "See italic code_fn");
  h.expectRestore(inEm, "fn()` more* end.", "fn() more end.");

  const inStrong = "See **bold `a**b` more** end.";
  h.expectRestore(inStrong, "See **bold `a**", "See bold a**");
  h.expectRestore(inStrong, "b` more** end.", "b more end.");

  const deep = "See *italic **bold `x_y()`** more* end.";
  h.expectRestore(deep, "See *italic **bold `x_y", "See italic bold x_y");
  h.expectRestore(deep, "y()`** more* end.", "y() more end.");
});

test("links containing emphasis/code/strike and emphasis containing links restore; URL-only collapses", () => {
  const linkMd = "See [**bold text** and *italic* and `fn()`](https://example.com/docs) now.";
  h.expectRestore(linkMd, "**bold", "bold");
  h.expectRestore(linkMd, "text** and *ital", "text and ital");
  h.expectRestore(linkMd, "See [**bold", "See bold");
  h.expectRestore(linkMd, "text** and *italic* and `fn()`](https://example.com/docs) now.", "text and italic and fn() now.");
  h.expectCollapse(linkMd, linkMd, "https://example.com/docs");

  const emLink = "See *italic [link **bold**](https://example.com) more* end.";
  h.expectRestore(emLink, "See *italic [link **bo", "See italic link bo");
  h.expectRestore(emLink, "ld**](https://example.com) more* end.", "ld more end.");
});

test("strikethrough nested with bold, italic, code, and links restores", () => {
  const strikeMd = "See ~~strike **bold** and *italic* more~~ end.";
  h.expectRestore(strikeMd, "See ~~strike **bo", "See strike bo");
  h.expectRestore(strikeMd, "ld** and *it", "ld and it");
  h.expectRestore(strikeMd, "alic* more~~ end.", "alic more end.");

  const inBold = "See **bold ~~strike _ital_~~ end**.";
  h.expectRestore(inBold, "See **bold ~~strike _it", "See bold strike it");
  h.expectRestore(inBold, "al_~~ end**.", "al end.");

  // Even when marked leaves an outer literal '*' due to mixed '*' nesting inside ~~, AST matching still tracks the exact rendered DOM.
  const mixedStrikeStars = "See **bold ~~strike *ital*~~ end**.";
  h.expectRestore(mixedStrikeStars, "See **bold ~~strike *it", "See *bold strike it");
  h.expectRestore(mixedStrikeStars, "al*~~ end**.", "al end*.");

  const withLink = "See ~~strike [link `code_x` and **bold**](https://example.com) end~~.";
  h.expectRestore(withLink, "code_x` and **bo", "code_x and bo");
});

test("nested inline inside list items, table cells, multi-paragraph, and across code fences restores", () => {
  const listMd = "- First *italic **bold text** more*\n- Second ~~old **new**~~ item";
  h.expectRestore(listMd, "bold text** more*\n- Second ~~old", "bold text more Second old");

  const tableMd = "| Name | Notes |\n| --- | --- |\n| Alpha | *italic **bold** cell* |";
  h.expectRestore(tableMd, "Alpha | *italic **bo", "Alpha italic bo", { rawOnly: true });

  const multiPara = "See *italic **bold text** more*.\n\n```js\nconst val = 42;\n```\n\nAnd ~~old **new active**~~ end.";
  h.expectRestore(multiPara, "bold text** more*.\n\n```js\nconst val = 42;\n```\n\nAnd ~~old **new", "bold text more. const val = 42; And old new");
});

test("throwing marked.Lexer.lexInline is caught and falls back cleanly", () => {
  const local = makeHarness();
  const orig = local.sandbox.window.marked.Lexer.lexInline;
  local.sandbox.window.marked.Lexer.lexInline = () => {
    throw new Error("lexInline boom");
  };
  try {
    local.expectRestore("See *italic **bold text** more* end.", "See *italic **bold", "See italic bold");
    local.expectRestore("See *italic **bold text** more* end.", "text** more* end.", "text more end.");
    local.expectCollapse(
      "Original *italic **bold** text* here.",
      "Completely unrelated server replacement with zero overlap.",
      "italic **bold"
    );
  } finally {
    local.sandbox.window.marked.Lexer.lexInline = orig;
  }
});

test("HTML entities (named, decimal, hex, astral surrogate pair, invalid, delimiter-adjacent, and codespan literal) restore cleanly", () => {
  // Named + astral (checker repro 10b)
  const namedAstral = "See *italic **foo &mdash; bar &copy; &#x1F600;** more* end.";
  h.expectRestore(namedAstral, "See *italic **foo &mdash; bar &copy;", "See italic foo \u2014 bar \u00A9");
  h.expectRestore(namedAstral, "See *italic **foo &mdash; bar &copy; &#x1F600;", "See italic foo \u2014 bar \u00A9 \u{1F600}");
  h.expectRestore(namedAstral, "&#x1F600;** more* end.", "\u{1F600} more end.");

  // Decimal, uppercase hex, &nbsp;
  const decHex = "See *italic **a &#8212; b &#X2013; c &nbsp; d** more* end.";
  h.expectRestore(decHex, "See *italic **a &#8212; b &#X2013; c", "See italic a \u2014 b \u2013 c");
  h.expectRestore(decHex, "&#X2013; c &nbsp; d** more* end.", "\u2013 c d more end.");

  // Invalid / unknown entities stay literal; zero / out-of-range within CommonMark digit limits decode to U+FFFD;
  // CommonMark leaves >7 decimal digits and >6 hex digits literal.
  const invalid = "See *italic **keep &bogusentity; and &#; and &#99999999999; and &#x1234567; and &#1114112; and &#x110000; and &#0;** more* end.";
  h.expectRestore(invalid, "See *italic **keep &bogusentity; and &#; and &#99999999999; and &#x1234567;", "See italic keep &bogusentity; and &#; and &#99999999999; and &#x1234567;");
  h.expectRestore(invalid, "&#1114112; and &#x110000; and &#0;** more* end.", "\uFFFD and \uFFFD and \uFFFD more end.");

  // Entities immediately adjacent to opening and closing delimiters
  const adj = "See *italic **&mdash;bold&copy;** more* end.";
  h.expectRestore(adj, "See *italic **&mdash;bold", "See italic \u2014bold");
  h.expectRestore(adj, "bold&copy;** more* end.", "bold\u00A9 more end.");
  const adjOutside = "See *italic **bold**&hellip;more* end.";
  h.expectRestore(adjOutside, "bold**&hellip;more* end.", "bold\u2026more end.");

  // Entities inside inline code stay literal (not decoded)
  const inCode = "See *italic `a &mdash; b` more* end.";
  h.expectRestore(inCode, "See *italic `a &mdash;", "See italic a &mdash;");

  // Non-DOM fallback (textarea without string .value) still decodes numeric & basic entities safely
  const nonDom = makeHarness();
  nonDom.sandbox.document.createElement = (tag) => makeElement(tag);
  nonDom.expectRestore(
    "See *italic **a &#8212; &#x1F600; &amp; &notarealentity;** more* end.",
    "See *italic **a &#8212; &#x1F600; &amp; &notarealentity;",
    "See italic a \u2014 \u{1F600} & &notarealentity;"
  );
});

test("no-match and syntax-only selections collapse cleanly without selecting unrelated text", () => {
  h.expectCollapse(
    "Original *italic **bold** text* here.",
    "Completely unrelated replacement text with zero overlap.",
    "italic **bold"
  );
  h.expectCollapse(
    "Intro.\n\n```js\nconst a = 1;\n```\n\nOutro.",
    "Intro.\n\n```js\nconst a = 1;\n```\n\nOutro.",
    "```js"
  );
  h.expectCollapse(
    "See *italic **bold text** more* end.",
    "See *italic **bold text** more* end.",
    "**"
  );
});
