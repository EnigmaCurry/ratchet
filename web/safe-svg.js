// Ratchet: drawings from a bot or a file, made safe to put into the page.
//
// Loaded by app.js as an ES module (import ... from "/safe-svg.js"); tested with
// node --test (web/safe-svg.test.mjs).
//
// sanitizeSVG reads the source as XML, but the page reads what it returns as
// HTML (innerHTML), and the two languages disagree: a comment, a CDATA section
// or the text of a <style> of one can hold live tags of the other. So nothing of
// the source's markup is passed on. The XML tree is only looked at, and new
// markup is written from it here, of so few parts that both languages read it
// the same way:
//   - tags: only the names in ELEMENTS, always closed (none of them is a name at
//     which the HTML parser leaves the drawing, or reads its content as raw text);
//   - attributes: only the names below, always in double quotes, & < > " ' escaped;
//   - text: only inside text elements, <title> and <desc>, escaped too, with no
//     tags inside <title> and <desc> (where the HTML parser reads HTML);
//   - no comments, CDATA, processing instructions, doctypes, entities or
//     namespace prefixes.

const words = (s) => s.trim().split(/\s+/);
// In XML a name's case matters, in HTML it does not: a name is taken in any case
// and written in the right one.
const names = (s) => new Map(words(s).map((n) => [n.toLowerCase(), n]));

const ELEMENTS = names(`
  svg g defs symbol use a title desc
  path rect circle ellipse line polyline polygon image
  text tspan textPath
  linearGradient radialGradient stop pattern clipPath mask marker
  filter feBlend feColorMatrix feComponentTransfer feComposite feConvolveMatrix feDiffuseLighting
  feDisplacementMap feDistantLight feDropShadow feFlood feFuncA feFuncB feFuncG feFuncR feGaussianBlur
  feMerge feMergeNode feMorphology feOffset fePointLight feSpecularLighting feSpotLight feTile feTurbulence
  animate animateMotion animateTransform mpath set`);
const TEXT = new Set(["text", "tspan", "textPath"]);
const ANIMATIONS = new Set(["animate", "animateMotion", "animateTransform", "set"]);

// What a style may say of a drawing's parts. All of these are attributes too.
const STYLES = names(`
  fill fill-opacity fill-rule stroke stroke-dasharray stroke-dashoffset stroke-linecap stroke-linejoin
  stroke-miterlimit stroke-opacity stroke-width color opacity display visibility overflow clip-path clip-rule
  mask filter marker-start marker-mid marker-end font-family font-size font-style font-weight font-variant
  font-stretch letter-spacing word-spacing text-anchor text-decoration text-rendering dominant-baseline
  alignment-baseline baseline-shift writing-mode direction unicode-bidi stop-color stop-opacity flood-color
  flood-opacity lighting-color color-interpolation color-interpolation-filters shape-rendering image-rendering
  vector-effect paint-order transform transform-origin`);
const ATTRIBUTES = names(`
  viewBox preserveAspectRatio x y x1 y1 x2 y2 cx cy r rx ry fx fy fr dx dy width height d points pathLength
  offset rotate textLength lengthAdjust startOffset method spacing side gradientTransform gradientUnits
  spreadMethod patternTransform patternUnits patternContentUnits clipPathUnits maskUnits maskContentUnits
  markerWidth markerHeight markerUnits refX refY orient filterUnits primitiveUnits in in2 result stdDeviation
  mode type values tableValues slope intercept amplitude exponent operator k1 k2 k3 k4 scale xChannelSelector
  yChannelSelector radius order kernelMatrix divisor bias targetX targetY edgeMode preserveAlpha surfaceScale
  diffuseConstant specularConstant specularExponent azimuth elevation z pointsAtX pointsAtY pointsAtZ
  limitingConeAngle baseFrequency numOctaves seed stitchTiles role`);
const ANIMATION_ATTRIBUTES = names(`
  dur min max restart repeatCount repeatDur calcMode keyTimes keySplines keyPoints from to by additive
  accumulate path`);
// Not on the outermost <svg>: with these it could paint outside of its card.
const NOT_ON_ROOT = new Set(["overflow", "filter", "transform", "transform-origin", "width", "height", "x", "y", "display"]);

const FUNCTIONS = new Set(
  words(`rgb rgba hsl hsla hwb lab lch oklab oklch matrix translate translatex translatey scale scalex scaley
    rotate skewx skewy calc min max clamp blur brightness contrast drop-shadow grayscale hue-rotate invert
    opacity saturate sepia`)
);

const escapeText = (s) => String(s).replace(/[&<>"']/g, (c) => ({ "&": "&amp;", "<": "&lt;", ">": "&gt;", '"': "&quot;", "'": "&#39;" })[c]);

// The value of an attribute or a style, or null when it could load something
// from outside of the drawing: url() only of a part of the drawing, no function
// that is not known, no CSS escape or comment that could hide one.
function cleanValue(value, renameId) {
  if (/[\\@]|\/\*/.test(value)) return null;
  let ok = true;
  const out = value.replace(/([a-z][\w-]*)?\(/gi, (m, name, at) => {
    const fn = String(name || "").toLowerCase();
    if (fn === "url") {
      if (!/^url\(\s*(["']?)#[^"'()\s]+\1\s*\)/i.test(value.slice(at))) ok = false;
    } else if (fn && !FUNCTIONS.has(fn)) ok = false;
    return m;
  });
  if (!ok) return null;
  return out.replace(/url\(\s*(["']?)#([^"'()\s]+)\1\s*\)/gi, (_m, _q, id) => `url(#${renameId(id)})`);
}

// An address: of a part of the drawing or, where `web` allows it, http(s). A
// browser drops tabs, line ends and leading control characters from an address,
// so they are dropped before it is looked at, and stay dropped.
function cleanHref(value, renameId, web) {
  const v = value.replace(/[\u0000-\u0020\u007f-\u00a0\u00ad\u200b-\u200f\u2028-\u202e\u2060-\u2064\ufeff]/g, "");
  if (/^#./.test(v)) return `#${renameId(v.slice(1))}`;
  return web && /^https?:\/\/[^/]/i.test(v) ? v : "";
}

// A short name for the drawing. The ids in it start with it, so they never are
// those of the page's own elements or of another drawing.
function drawingName(source) {
  let h = 0x811c9dc5;
  for (let i = 0; i < source.length; i++) h = Math.imul(h ^ source.charCodeAt(i), 0x01000193);
  return `svg-${(h >>> 0).toString(36)}-`;
}

// The declarations of a style attribute, [name, value] each.
function declarations(style) {
  const out = [];
  if (/(^|[;\s])(font|marker)\s*:/i.test(style) && typeof CSSStyleSheet === "function") {
    // Shorthands: the browser knows what they say.
    try {
      const sheet = new CSSStyleSheet();
      sheet.replaceSync(`x{${style}}`);
      const said = sheet.cssRules[0].style;
      return [...said].map((name) => [name, said.getPropertyValue(name)]);
    } catch {
      /* read below */
    }
  }
  for (const part of String(style || "").split(";")) {
    const at = part.indexOf(":");
    if (at > 0) out.push([part.slice(0, at).trim().toLowerCase(), part.slice(at + 1).replace(/!\s*important\s*$/i, "").trim()]);
  }
  return out;
}

const MAX_RULES = 500;

// What the drawing's own <style> elements say of each of its elements. A
// <style> in the page would style the whole page, so none is passed on: its
// simple rules are looked up here and become attributes of the elements they
// match. Media queries, animations and the like are left out.
function styledElements(root, isStyle) {
  const found = new Map();
  if (typeof CSSStyleSheet !== "function") return found;
  const rules = [];
  for (const el of root.querySelectorAll("*")) {
    if (!isStyle(el)) continue;
    try {
      const sheet = new CSSStyleSheet();
      sheet.replaceSync(el.textContent);
      for (const rule of sheet.cssRules) if (rule.selectorText && rule.style && rules.length < MAX_RULES) rules.push(rule);
    } catch {
      /* not a style sheet, or a browser that cannot read one here */
    }
  }
  const weight = (sel) => (sel.match(/#/g) || []).length * 100 + (sel.match(/[.[:]/g) || []).length * 10;
  rules.map((rule) => ({ rule, w: weight(rule.selectorText) })).sort((a, b) => a.w - b.w).forEach(({ rule }) => {
    let hit = [];
    try {
      hit = [...(root.matches(rule.selectorText) ? [root] : []), ...root.querySelectorAll(rule.selectorText)];
    } catch {
      return;
    }
    const says = [...rule.style].map((name) => [name, rule.style.getPropertyValue(name)]);
    for (const el of hit) found.set(el, [...(found.get(el) || []), ...says]);
  });
  return found;
}

// sanitizeSVG returns the drawing in `source` as markup for innerHTML, or null
// when it is not an SVG drawing.
export function sanitizeSVG(source) {
  try {
    const text = String(source);
    const doc = new DOMParser().parseFromString(text, "image/svg+xml");
    if (doc.querySelector("parsererror")) return null;
    const root = doc.documentElement;
    const SVG = "http://www.w3.org/2000/svg";
    // A drawing without xmlns (bots leave it out) is one of no namespace throughout.
    const ns = root && root.namespaceURI ? SVG : null;
    if (!root || (root.namespaceURI || null) !== ns || root.localName.toLowerCase() !== "svg") return null;
    const own = (el) => (el.namespaceURI || null) === ns;
    const styled = styledElements(root, (el) => own(el) && el.localName.toLowerCase() === "style");
    const prefix = drawingName(text);
    const renameId = (id) => prefix + id;

    const attributesOf = (el, name) => {
      const out = new Map();
      const put = (key, value) => {
        const v = cleanValue(String(value), renameId);
        if (v !== null && v !== "") out.set(key, v);
      };
      let background = "";
      const style = (list) => {
        for (const [prop, value] of list) {
          if (STYLES.has(prop)) put(STYLES.get(prop), value);
          else if (/^background(-color)?$/.test(prop) && /^(#[0-9a-f]{3,8}|[a-z]+|rgba?\([\d\s.,%/]*\)|hsla?\([\d\s.,%/a-z]*\))$/i.test(value)) background = value;
        }
      };
      const animation = ANIMATIONS.has(name);
      let href = "";
      let inline = "";
      for (const attr of [...el.attributes]) {
        const key = attr.localName.toLowerCase();
        const value = attr.value;
        if (attr.namespaceURI) {
          if (key === "href" && attr.namespaceURI === "http://www.w3.org/1999/xlink") href = href || value;
          else if (key === "space" && attr.prefix === "xml" && value === "preserve") out.set("xml:space", value);
        } else if (key === "href") href = value;
        else if (key === "style") inline = value;
        else if (key === "id") {
          if (value) out.set("id", renameId(value));
        } else if (key === "aria-label" || key === "aria-hidden") out.set(key, value);
        else if (animation && (key === "begin" || key === "end")) {
          // Times only: anything else names an event of an element.
          if (value.split(";").every((t) => /^(indefinite|[+-]?\d[\d.:]*(h|min|s|ms)?)$/.test(t.trim()))) out.set(key, value);
        } else if (animation && key === "attributename") {
          const target = value.trim().toLowerCase();
          const to = STYLES.get(target) || ATTRIBUTES.get(target);
          if (to) out.set("attributeName", to);
        } else {
          const to = STYLES.get(key) || ATTRIBUTES.get(key) || (animation && ANIMATION_ATTRIBUTES.get(key));
          if (to) put(to, value);
        }
      }
      style(styled.get(el) || []);
      style(declarations(inline));
      if (href) {
        const to = cleanHref(href, renameId, name === "a" || name === "image");
        if (to) out.set("href", to);
        if (to && name === "a" && !to.startsWith("#")) {
          out.set("target", "_blank");
          out.set("rel", "noopener noreferrer");
        }
      }
      if (el === root) {
        for (const key of NOT_ON_ROOT) out.delete(key);
        out.set("xmlns", SVG);
        out.set("width", "100%");
        out.set("overflow", "hidden");
        if (!out.has("preserveAspectRatio")) out.set("preserveAspectRatio", "xMidYMid meet");
        if (background) out.set("style", `background-color:${background}`);
      }
      return out;
    };

    const write = (el, inText) => {
      if (!own(el)) return "";
      const lower = el.localName.toLowerCase();
      // <switch> picks one of its children by what a viewer can do: here, what is left of them.
      const name = lower === "switch" ? "g" : ELEMENTS.get(lower);
      if (!name) return "";
      const attrs = attributesOf(el, name);
      // An animation of something that is not allowed to change does nothing.
      if ((name === "animate" || name === "set" || name === "animateTransform") && !attrs.has("attributeName")) return "";
      // Nor may one change the outermost <svg> (NOT_ON_ROOT).
      if (ANIMATIONS.has(name) && (attrs.has("href") ? attrs.get("href") === `#${renameId(root.getAttribute("id") || "")}` : el.parentNode === root)) return "";
      const label = name === "title" || name === "desc";
      const textHere = label || inText || TEXT.has(name);
      let inner = "";
      for (const child of el.childNodes) {
        if (child.nodeType === 1) inner += label ? "" : write(child, textHere);
        else if ((child.nodeType === 3 || child.nodeType === 4) && textHere) inner += escapeText(child.nodeValue);
      }
      const list = [...attrs].map(([k, v]) => ` ${k}="${escapeText(v)}"`).join("");
      return `<${name}${list}>${inner}</${name}>`;
    };
    return write(root, false);
  } catch {
    return null;
  }
}

// svgImageHTML shows a drawing as an image. In an <img> a browser runs no
// script, loads nothing and keeps its styles to itself, whatever the drawing
// says; so this takes any SVG, but its links cannot be clicked.
export function svgImageHTML(svg, alt = "") {
  const box = /^<svg\b[^>]*?\sviewBox="\s*[-\d.e]+[\s,]+[-\d.e]+[\s,]+([\d.e]+)[\s,]+([\d.e]+)\s*"/i.exec(svg) || [];
  const [w, h] = [Math.round(Number(box[1])), Math.round(Number(box[2]))];
  const size = w > 0 && h > 0 ? ` width="${w}" height="${h}"` : "";
  return `<img class="svg-image" src="${escapeText("data:image/svg+xml," + encodeURIComponent(svg))}"${size} alt="${escapeText(alt)}">`;
}
