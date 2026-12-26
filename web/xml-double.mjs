// A small XML DOM for node tests (node has no DOMParser): well-formed XML with namespaces, comments, CDATA,
// processing instructions and the entities of an internal DTD, and as much of the DOM as safe-svg.js uses.
const NS = { xml: "http://www.w3.org/XML/1998/namespace" };

class Node {
  constructor(nodeType, props) {
    Object.assign(this, { nodeType, childNodes: [], parentNode: null, nodeValue: null }, props);
  }
  get textContent() {
    return this.nodeType === 1 || this.nodeType === 9 ? this.childNodes.filter((c) => c.nodeType !== 8 && c.nodeType !== 7).map((c) => c.textContent).join("") : this.nodeValue;
  }
  get tagName() {
    return this.prefix ? `${this.prefix}:${this.localName}` : this.localName;
  }
  getAttribute(name) {
    const a = this.attributes.find((x) => x.name === name);
    return a ? a.value : null;
  }
  setAttribute(name, value) {
    this.removeAttribute(name);
    this.attributes.push({ name, localName: name, prefix: null, namespaceURI: null, value: String(value) });
  }
  removeAttribute(name) {
    this.attributes = this.attributes.filter((x) => x.name !== name);
  }
  remove() {
    this.parentNode.childNodes = this.parentNode.childNodes.filter((c) => c !== this);
  }
  descendants() {
    return this.childNodes.filter((c) => c.nodeType === 1).flatMap((c) => [c, ...c.descendants()]);
  }
  getElementsByTagName() {
    return this.descendants();
  }
  // "*", names, .class and #id, with commas; "a b" too, and any :has() is true.
  matches(sel) {
    return sel.split(",").some((s) => {
      const around = s.trim().split(/\s+/);
      const last = around.pop();
      if (around.length) {
        let up = this.parentNode;
        while (up && up.nodeType === 1 && !up.matches(around.join(" "))) up = up.parentNode;
        return Boolean(up && up.nodeType === 1) && this.matches(last);
      }
      const m = /^\s*(\*|[\w-]+)?(?:\.([\w-]+))?(?:#([\w-]+))?\s*$/.exec(s.replace(/:has\(.*?\)/g, ""));
      if (!m) throw new Error("selector " + s);
      return (!m[1] || m[1] === "*" || m[1] === this.localName) && (!m[2] || (this.getAttribute("class") || "").split(/\s+/).includes(m[2])) && (!m[3] || this.getAttribute("id") === m[3]);
    });
  }
  querySelectorAll(sel) {
    return this.descendants().filter((e) => e.matches(sel));
  }
  querySelector(sel) {
    return this.querySelectorAll(sel)[0] || null;
  }
}

function parse(text) {
  const entities = { lt: "<", gt: ">", amp: "&", quot: '"', apos: "'" };
  const doc = new Node(9, {});
  let src = text;
  const fail = (why) => {
    throw new Error(why);
  };
  const charRef = (r) => (r[1] === "x" ? String.fromCodePoint(parseInt(r.slice(2), 16)) : String.fromCodePoint(Number(r.slice(1))));
  const decode = (s) => s.replace(/&([^;&\s]*);?/g, (_m, r) => (r[0] === "#" ? charRef(r) : r in entities ? decode2(r) : fail("entity " + r)));
  const decode2 = (r) => (["lt", "gt", "amp", "quot", "apos"].includes(r) ? entities[r] : decode(entities[r]));
  src = src.replace(/^\ufeff?\s*(<\?xml[^>]*\?>)?/, "");
  let at = 0;
  const open = [[doc, { ...NS }]];
  const add = (n) => {
    n.parentNode = open.at(-1)[0];
    n.parentNode.childNodes.push(n);
  };
  while (at < src.length) {
    const rest = src.slice(at);
    let m;
    if ((m = /^<!--([\s\S]*?)-->/.exec(rest))) add(new Node(8, { nodeValue: m[1] }));
    else if ((m = /^<!\[CDATA\[([\s\S]*?)\]\]>/.exec(rest))) add(new Node(4, { nodeValue: m[1] }));
    else if ((m = /^<\?([\s\S]*?)\?>/.exec(rest))) add(new Node(7, { nodeValue: m[1] }));
    else if ((m = /^<!DOCTYPE[^[>]*(?:\[([\s\S]*?)\]\s*)?>/.exec(rest))) {
      for (const e of (m[1] || "").matchAll(/<!ENTITY\s+(\w+)\s+(?:"([^"]*)"|'([^']*)')\s*>/g)) entities[e[1]] = (e[2] ?? e[3]).replace(/&(#\w+);/g, (_m, r) => charRef(r));
    } else if ((m = /^<\/([^\s>]+)\s*>/.exec(rest))) {
      const [el] = open.pop();
      if (el.tagName !== m[1]) fail(`</${m[1]}> closes <${el.tagName}>`);
    } else if ((m = /^<([^\s/>!?]+)((?:\s+[^\s=>]+\s*=\s*(?:"[^"<]*"|'[^'<]*'))*)\s*(\/?)>/.exec(rest))) {
      const scope = { ...open.at(-1)[1] };
      const raw = [...m[2].matchAll(/([^\s=]+)\s*=\s*(?:"([^"]*)"|'([^']*)')/g)].map((a) => [a[1], decode((a[2] ?? a[3]).replace(/[\t\n\r]/g, " "))]);
      for (const [k, v] of raw) if (k === "xmlns") scope[""] = v;
      else if (k.startsWith("xmlns:")) scope[k.slice(6)] = v;
      const split = (name, plain) => {
        const [p, l] = name.includes(":") ? name.split(":") : ["", name];
        if (p && p !== "xmlns" && !(p in scope)) fail("prefix " + p);
        const uri = p === "xmlns" || name === "xmlns" ? "http://www.w3.org/2000/xmlns/" : p || !plain ? scope[p] || null : null;
        return { prefix: p || null, localName: l, namespaceURI: uri };
      };
      if (new Set(raw.map(([k]) => k)).size !== raw.length) fail("an attribute twice");
      const el = new Node(1, { ...split(m[1], false), attributes: raw.map(([name, value]) => ({ name, value, ...split(name, true) })) });
      if (open.length === 1 && doc.documentElement) fail("two roots");
      add(el);
      if (open.length === 1) doc.documentElement = el;
      if (!m[3]) open.push([el, scope]);
    } else if ((m = /^&(\w+);/.exec(rest)) && /</.test(entities[m[1]] || "") && m[1] !== "lt") {
      // An entity with markup in it is read as markup.
      src = src.slice(0, at) + entities[m[1]] + src.slice(at + m[0].length);
      continue;
    } else if ((m = /^(?:[^<&]|&#?\w+;)/.exec(rest))) {
      const t = open.at(-1)[0].childNodes.at(-1);
      if (t && t.nodeType === 3) t.nodeValue += decode(m[0]);
      else if (open.length > 1) add(new Node(3, { nodeValue: decode(m[0]) }));
      else if (m[0].trim()) fail("text outside");
    } else fail("at " + rest.slice(0, 30));
    at += m[0].length;
  }
  if (open.length !== 1 || !doc.documentElement) fail("not closed");
  return doc;
}

export class DOMParser {
  parseFromString(text) {
    try {
      return parse(text);
    } catch (err) {
      const doc = new Node(9, { why: err.message });
      doc.documentElement = new Node(1, { localName: "parsererror", attributes: [], parentNode: doc });
      doc.childNodes.push(doc.documentElement);
      return doc;
    }
  }
}

// What a browser's XMLSerializer writes, near enough: everything of the tree, comments and all.
export class XMLSerializer {
  serializeToString(n) {
    const e = (s) => s.replace(/&/g, "&amp;").replace(/</g, "&lt;").replace(/>/g, "&gt;");
    if (n.nodeType === 3) return e(n.nodeValue);
    if (n.nodeType === 4) return `<![CDATA[${n.nodeValue}]]>`;
    if (n.nodeType === 7) return `<?${n.nodeValue}?>`;
    if (n.nodeType === 8) return `<!--${n.nodeValue}-->`;
    const attrs = n.attributes.map((a) => ` ${a.name}="${e(a.value).replace(/"/g, "&quot;")}"`).join("");
    return `<${n.tagName}${attrs}>${n.childNodes.map((c) => this.serializeToString(c)).join("")}</${n.tagName}>`;
  }
}
