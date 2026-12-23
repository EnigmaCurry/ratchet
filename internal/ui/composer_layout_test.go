package ui

import (
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// The chat composer adapts to the width of its own chat tile (backlog #74):
// full, compact and minimal layouts chosen by @container rules on the
// composer slot, with every control other than the input and Send listed
// once in COMPOSER_CONTROLS (its row button and its menu section).
//
// What this proves, in node, from the embedded app.js and styles.css:
//
//   - the controls and the actions each offers match a list written out
//     here, independently of the registry, both on the row and in the ⋯
//     menu (so dropping an action from the shared markup is caught);
//
//   - which controls are visible at each layout, by running the real
//     renderComposer and then resolving `display` for each control through
//     the real styles.css: every rule whose selector matches (a small
//     selector matcher over the rendered tree), @container rules evaluated
//     at a given slot width and @media rules at a given viewport, the
//     winner by !important, specificity and order. Minimal must be exactly
//     input, ⋯, Send; compact adds the mic; full is master's row. Phone
//     viewports add master's keyboard rules (focused: input alone; Send
//     only with text). The ⋯ menu shows the folded controls' sections;
//
//   - Send is labelled "Send" and shows the word at full width and ⏎ below;
//
//   - every control button of two composers carries its own bot's id, and
//     the markup has no id= attribute;
//
//   - the click handlers for the composer's actions act on the tile of the
//     element clicked, not on the selected bot: the real `case` bodies are
//     run with a clicked element in tile A while bot B is selected.
//
//   - the default-model notice is displayed only while the account has no
//     ready model;
//
//   - a bot rename and the interview prompt update the placeholder the
//     narrow layouts show (the wrapper's data-placeholder) as well as the
//     textarea's own.
//
// The cascade check fails closed: a rule that could match a composer
// element or one of its ancestors in some state (every state pseudo-class
// taken as possibly true) and that can hide or reveal an element (display,
// visibility, content-visibility, opacity 0, zero size, far negative
// offsets or translation, clip) makes the test fail when it uses a query
// feature or syntax, an @-block (e.g. @layer), native nesting or a state
// or relational pseudo-class (:hover, :has, ...) the evaluator does not
// model. Rules matching nothing in the composer are not checked. Hidden
// controls are found by display, inherited visibility, opacity 0, zero
// size, off-screen offsets and clipping on the control or its ancestors.
//
// What it does not prove: it lays nothing out (no measured widths,
// overflow or clipping), and classes set at run time on elements above the
// tile (body, #app) are not modelled. The widths, the menu's fit inside a
// tile and the voice bar were measured in headless Firefox on the real app
// (backlog #74 reports).
func TestComposerNarrowLayoutsVM(t *testing.T) {
	h := Handler()
	get := func(path string) string {
		t.Helper()
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, path, nil))
		if rec.Code != http.StatusOK {
			t.Fatalf("GET %s: status = %d", path, rec.Code)
		}
		return rec.Body.String()
	}
	appJS := get("/app.js")
	css := get("/styles.css")

	nodeBin := findNodeBinary()
	if nodeBin == "" {
		t.Skip("node binary not available for composer layout VM test")
	}
	slice := func(startMarker, endMarker string) string {
		t.Helper()
		s := strings.Index(appJS, startMarker)
		if s < 0 {
			t.Fatalf("app.js missing start marker %q", startMarker)
		}
		e := strings.Index(appJS[s:], endMarker)
		if e <= 0 {
			t.Fatalf("app.js missing end marker %q after %q", endMarker, startMarker)
		}
		return appJS[s : s+e]
	}
	code := slice("const ESC_MAP =", "function num(") +
		slice("function composerSettingsActive(bot)", "function updateInputSettingsButton(") +
		slice("function renderAttachmentChips(atts)", "function closeComposerMenus(")
	cases := slice("    // Composer & media\n", `    case "voice-auto-send":`)
	reconcile := slice("  updateTileTimeline(tileEl, bot, pod, opts);\n  if (composerSlot) {", "\n}\n")
	interview := slice("function startInterview(triggerEl = null) {", "async function postMessage(")

	dir := t.TempDir()
	write := func(name, body string) string {
		t.Helper()
		p := filepath.Join(dir, name)
		if err := os.WriteFile(p, []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
		return p
	}
	script := write("composer.js", composerLayoutScript)
	cmd := exec.Command(nodeBin, script)
	cmd.Env = append(os.Environ(),
		"SEC_CODE="+code,
		"SEC_CASES="+cases,
		"SEC_RECONCILE="+reconcile,
		"SEC_INTERVIEW="+interview,
		"CSS_PATH="+write("styles.css", css),
	)
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("node: %v\n%s", err, out)
	}
	if !strings.Contains(string(out), "ok") {
		t.Fatalf("node output: %s", out)
	}
}

const composerLayoutScript = `
const assert = require("node:assert/strict");
const vm = require("node:vm");
const fs = require("node:fs");

// ---- The expectation, written out independently of the registry. --------
const EXPECTED = {
  attach: ["open-draw", "open-image-picker", "open-file-picker"],
  settings: ["voice-auto-send", "voice-push-to-talk", "bot-tts-toggle", "open-bot-voice-settings", "open-tts-pronunciations"],
  voice: ["voice-toggle"],
};
const ROW_BUTTON = { attach: "composer-plus-btn", settings: "composer-settings-btn", voice: "voice-btn", more: "composer-more-btn", send: "composer-send-btn" };
const LAYOUT_ROW = {
  full: ["attach", "input", "settings", "voice", "send"],
  compact: ["input", "more", "voice", "send"],
  minimal: ["input", "more", "send"],
};
const LAYOUT_MENU = { compact: ["attach", "settings"], minimal: ["attach", "settings", "voice"] };

// ---- Render the real composer. -------------------------------------------
const sandbox = {
  getAttachments: (id) => (id === "bot-b" ? [{ kind: "file", name: "a.txt", path: "/workspace/a.txt", size: 3 }] : []),
  sttEnabled: () => true, voiceAutoSend: () => true, pushToTalkEnabled: () => false,
  ttsServerEnabled: () => true, ttsDefaultVoice: () => "default", isMobileDrawerViewport: () => false,
  twaMessagePort: null, window: {}, botLabel: (b) => b.display_name, fileIcon: () => "F", fmtBytes: (n) => n + " B",
};
vm.createContext(sandbox);
vm.runInContext(process.env.SEC_CODE + "\nthis.COMPOSER_CONTROLS = COMPOSER_CONTROLS;", sandbox);
const render = (id) => { sandbox.__b = { id, name: id, display_name: id, tts_enabled: id === "bot-b" }; return vm.runInContext("renderComposer(__b)", sandbox); };

// ---- A small DOM from markup. ---------------------------------------------
const VOID = new Set(["input", "img", "br", "path", "circle", "hr", "meta", "link"]);
function parseHTML(html) {
  const root = { tag: "#root", attrs: {}, classes: new Set(), children: [], parent: null };
  const re = /<(\/?)([a-zA-Z][\w-]*)((?:\s+[^\s=>\/]+(?:\s*=\s*(?:"[^"]*"|'[^']*'|[^\s>]+))?)*)\s*(\/?)>/g;
  let cur = root;
  let last = 0;
  for (let m; (m = re.exec(html)); ) {
    if (/\S/.test(html.slice(last, m.index))) cur.hasText = true;
    last = re.lastIndex;
    const [, close, tag, attrStr, self] = m;
    const t = tag.toLowerCase();
    if (close) {
      let n = cur;
      while (n && n.tag !== t) n = n.parent;
      if (n && n.parent) cur = n.parent;
      continue;
    }
    const attrs = {};
    for (const a of attrStr.matchAll(/([^\s=>\/]+)(?:\s*=\s*(?:"([^"]*)"|'([^']*)'|([^\s>]+)))?/g)) attrs[a[1].toLowerCase()] = a[2] ?? a[3] ?? a[4] ?? "";
    const el = { tag: t, attrs, classes: new Set((attrs.class || "").split(/\s+/).filter(Boolean)), children: [], parent: cur };
    cur.children.push(el);
    if (!(VOID.has(t) || self)) cur = el;
  }
  return root;
}
const all = (n, out = []) => { for (const c of n.children) { out.push(c); all(c, out); } return out; };
const byClass = (n, cls) => all(n).filter((e) => e.classes.has(cls));
const one = (n, cls) => { const r = byClass(n, cls); assert.equal(r.length, 1, "one ." + cls); return r[0]; };

// ---- Selectors. -------------------------------------------------------------
function splitTop(s, sep) {
  const out = []; let d = 0, cur = "";
  for (const ch of s) {
    if (ch === "(" || ch === "[") d++;
    else if (ch === ")" || ch === "]") d--;
    if (ch === sep && d === 0) { out.push(cur); cur = ""; } else cur += ch;
  }
  out.push(cur);
  return out.map((x) => x.trim()).filter(Boolean);
}
const PSEUDO_ELEMENTS = new Set(["before", "after", "first-line", "first-letter", "placeholder", "marker", "selection", "backdrop"]);
function parseCompound(c) {
  const cp = { tag: null, ids: [], classes: [], attrs: [], pseudos: [], pe: false };
  let k = 0;
  const ident = () => { const st = k; while (k < c.length && /[\w\-\\]/.test(c[k])) k += c[k] === "\\" ? 2 : 1; return c.slice(st, k).replace(/\\/g, ""); };
  if (c[0] === "*") k = 1; else if (/[a-zA-Z]/.test(c[0])) cp.tag = ident().toLowerCase();
  while (k < c.length) {
    const ch = c[k];
    if (ch === ".") { k++; cp.classes.push(ident()); }
    else if (ch === "#") { k++; cp.ids.push(ident()); }
    else if (ch === "[") {
      const e = c.indexOf("]", k); const body = c.slice(k + 1, e); k = e + 1;
      const m = body.match(/^\s*([\w-]+)\s*(?:([~^$*|]?=)\s*(?:"([^"]*)"|'([^']*)'|([^\s\]]+)))?\s*(?:i)?\s*$/);
      assert.ok(m, "attribute selector " + body);
      cp.attrs.push({ name: m[1].toLowerCase(), op: m[2] || null, val: m[3] ?? m[4] ?? m[5] ?? null });
    } else if (ch === ":") {
      const two = c[k + 1] === ":"; k += two ? 2 : 1;
      const name = ident().toLowerCase(); let arg = null;
      if (c[k] === "(") { let d = 1; const st = ++k; while (d) { if (c[k] === "(") d++; else if (c[k] === ")") d--; k++; } arg = c.slice(st, k - 1); }
      if (two || PSEUDO_ELEMENTS.has(name)) cp.pe = true; else cp.pseudos.push({ name, arg });
    } else throw new Error("selector " + c);
  }
  return cp;
}
const parsedSel = new Map();
function parseSelector(sel) {
  if (parsedSel.has(sel)) return parsedSel.get(sel);
  const toks = []; let cur = "", d = 0;
  for (const ch of sel.trim()) {
    if (ch === "(" || ch === "[") d++;
    if (ch === ")" || ch === "]") d--;
    if (d === 0 && (ch === ">" || ch === "+" || ch === "~" || /\s/.test(ch))) {
      if (cur) { toks.push(cur); cur = ""; }
      const c = /\s/.test(ch) ? " " : ch;
      const last = toks[toks.length - 1];
      if (c === " ") { if (last && ![" ", ">", "+", "~"].includes(last)) toks.push(" "); }
      else { if (last === " ") toks.pop(); toks.push(c); }
      continue;
    }
    cur += ch;
  }
  if (cur) toks.push(cur);
  if (toks[toks.length - 1] === " ") toks.pop();
  const parts = toks.map((x, i) => (i % 2 === 0 ? parseCompound(x) : x));
  parsedSel.set(sel, parts);
  return parts;
}
const prevSib = (el) => { const s = el.parent.children; const i = s.indexOf(el); return i > 0 ? s[i - 1] : null; };
// mode "exact": state pseudo-classes (:hover, :focus, :has, ...) are absent.
// mode "opt": any of them may hold; used to find rules that could apply.
const MODELLED = new Set(["not", "is", "where", "disabled", "first-child", "last-child", "root", "empty"]);
function unmodelledPseudos(sel) {
  const out = [];
  for (const cp of parseSelector(sel).filter((_, i) => i % 2 === 0))
    for (const p of cp.pseudos) {
      if (!MODELLED.has(p.name)) out.push(":" + p.name);
      else if (p.arg != null) for (const s of splitTop(p.arg, ",")) out.push(...unmodelledPseudos(s));
    }
  return out;
}
function matchCompound(el, cp, mode) {
  if (cp.pe || el.tag === "#root") return false;
  if (cp.tag && el.tag !== cp.tag) return false;
  if (cp.ids.some((i) => el.attrs.id !== i)) return false;
  if (cp.classes.some((c) => !el.classes.has(c))) return false;
  for (const a of cp.attrs) {
    const v = el.attrs[a.name];
    if (v === undefined) return false;
    if (a.op === "=" && v !== a.val) return false;
    if (a.op === "^=" && !v.startsWith(a.val)) return false;
    if (a.op === "$=" && !v.endsWith(a.val)) return false;
    if (a.op === "*=" && !v.includes(a.val)) return false;
    if (a.op === "~=" && !v.split(/\s+/).includes(a.val)) return false;
    if (a.op === "|=" && !(v === a.val || v.startsWith(a.val + "-"))) return false;
  }
  for (const p of cp.pseudos) {
    if (p.name === "not") { if (splitTop(p.arg, ",").some((s) => matchSelector(el, s, "exact") && (mode === "exact" || !unmodelledPseudos(s).length))) return false; }
    else if (p.name === "is" || p.name === "where") { if (!splitTop(p.arg, ",").some((s) => matchSelector(el, s, mode))) return false; }
    else if (p.name === "disabled") { if (el.attrs.disabled === undefined) return false; }
    else if (p.name === "first-child") { if (el.parent.children[0] !== el) return false; }
    else if (p.name === "last-child") { if (el.parent.children[el.parent.children.length - 1] !== el) return false; }
    else if (p.name === "root") { if (el.tag !== "html") return false; }
    else if (p.name === "empty") { if (el.children.length || el.hasText) return false; }
    else if (mode === "exact") return false;
  }
  return true;
}
function matchFrom(el, parts, i, mode) {
  if (!el || !matchCompound(el, parts[i], mode)) return false;
  if (i === 0) return true;
  const comb = parts[i - 1], j = i - 2;
  if (comb === ">") return matchFrom(el.parent, parts, j, mode);
  if (comb === " ") { for (let p = el.parent; p; p = p.parent) if (matchFrom(p, parts, j, mode)) return true; return false; }
  if (comb === "+") return matchFrom(prevSib(el), parts, j, mode);
  if (comb === "~") { for (let s = prevSib(el); s; s = prevSib(s)) if (matchFrom(s, parts, j, mode)) return true; return false; }
  throw new Error("combinator " + comb);
}
function matchSelector(el, sel, mode = "exact") { const parts = parseSelector(sel); return matchFrom(el, parts, parts.length - 1, mode); }
function specificity(sel) {
  let s = 0;
  for (const cp of parseSelector(sel).filter((_, i) => i % 2 === 0)) {
    s += cp.ids.length * 10000 + (cp.classes.length + cp.attrs.length) * 100 + (cp.tag ? 1 : 0);
    for (const p of cp.pseudos) {
      if (p.name === "where") continue;
      if (["not", "is", "has"].includes(p.name)) s += Math.max(...splitTop(p.arg, ",").map(specificity));
      else s += 100;
    }
  }
  return s;
}

// ---- styles.css: rules with their @media / @container conditions. ---------
// What the evaluator does not model is recorded on the rule (unknown) and
// refused below when the rule could touch a composer control.
const SKIP_AT = /^@(keyframes|-webkit-keyframes|font-face|property|page|counter-style|font-feature-values)\b/;
function parseDecls(body) {
  const decls = [];
  for (const dcl of splitTop(body, ";")) {
    const c = dcl.indexOf(":"); if (c < 0) continue;
    const v = dcl.slice(c + 1).trim();
    decls.push({ prop: dcl.slice(0, c).trim().toLowerCase(), val: v.replace(/!important\s*$/, "").trim(), imp: /!important\s*$/.test(v) });
  }
  return decls;
}
function blocks(src) {
  const out = []; let i = 0, flat = "";
  while (i < src.length) {
    const open = src.indexOf("{", i);
    if (open < 0) { flat += src.slice(i); break; }
    const semi = src.lastIndexOf(";", open);
    const st = Math.max(semi + 1, i);
    flat += src.slice(i, st);
    let d = 1, k = open + 1;
    while (d && k < src.length) { if (src[k] === "{") d++; else if (src[k] === "}") d--; k++; }
    out.push({ prelude: src.slice(st, open).trim(), body: src.slice(open + 1, k - 1) });
    i = k;
  }
  return { out, flat };
}
function parseCSS(text) {
  text = text.replace(/\/\*[\s\S]*?\*\//g, "");
  const rules = [];
  const walk = (src, conds, unknown) => {
    for (const { prelude, body } of blocks(src).out) {
      if (prelude.startsWith("@")) {
        if (SKIP_AT.test(prelude)) continue;
        const known = /^@(media|container|supports)\b/.test(prelude);
        walk(body, [...conds, prelude], unknown || (known ? null : prelude.split(/\s/)[0] + " block"));
        continue;
      }
      const inner = blocks(body);
      const nested = inner.out.length ? "native CSS nesting" : null;
      const decls = parseDecls(inner.flat);
      for (const b of inner.out) decls.push(...parseDecls(b.body).map((d) => ({ ...d, nestedOnly: true })));
      for (const sel of splitTop(prelude, ",")) rules.push({ sel, conds, decls: decls.filter((d) => !d.nestedOnly), allDecls: decls, order: rules.length, unknown: unknown || nested });
    }
  };
  walk(text, [], null);
  return rules;
}
// A query, at a slot width (container) and viewport: true, false, or null
// when it uses a feature or syntax the evaluator does not model.
function featureTrue(x, w, env) {
  let r;
  if ((r = x.match(/^(min|max)-(width|height):\s*(-?[\d.]+)px$/))) { const v = r[2] === "width" ? w : env.vh; return r[1] === "max" ? v <= +r[3] : v >= +r[3]; }
  if ((r = x.match(/^(any-)?hover:\s*(none|hover)$/))) return (r[2] === "none") === Boolean(env.touch);
  if ((r = x.match(/^(any-)?pointer:\s*(coarse|fine|none)$/))) return r[2] === "none" ? false : (r[2] === "coarse") === Boolean(env.touch);
  if ((r = x.match(/^orientation:\s*(portrait|landscape)$/))) return (r[1] === "portrait") === env.vh >= env.vw;
  if ((r = x.match(/^prefers-reduced-motion:\s*(reduce|no-preference)$/))) return r[1] === "no-preference";
  if ((r = x.match(/^prefers-color-scheme:\s*(dark|light)$/))) return r[1] === "dark";
  if ((r = x.match(/^prefers-contrast:\s*(more|less|custom|no-preference)$/))) return r[1] === "no-preference";
  if ((r = x.match(/^display-mode:\s*(standalone|fullscreen|minimal-ui|browser)$/))) return r[1] === "browser";
  return null;
}
function condValue(prelude, env) {
  const m = prelude.match(/^@(media|container|supports)\s*(.*)$/s);
  if (!m) return null;
  const kind = m[1]; let q = m[2].trim();
  if (kind === "supports") return true;
  if (kind === "container") { const n = q.match(/^([a-zA-Z][\w-]*)\s+/); if (n) { if (n[1] === "preview-tile" || n[1] === "pod-row") return false; /* a Preview tile's toolbar and a sidebar Pod row never hold a composer */ assert.equal(n[1], "composer", "only the composer, preview-tile and pod-row containers are queried"); q = q.slice(n[0].length); } }
  const w = kind === "container" ? env.slot : env.vw;
  let any = false;
  for (const alt of splitTop(q, ",")) {
    let all = true;
    for (let t of alt.replace(/^only\s+/, "").split(/\s+and\s+/)) {
      t = t.trim();
      let v;
      if (kind === "media" && /^(screen|all)$/.test(t)) v = true;
      else if (kind === "media" && t === "print") v = false;
      else if (/^\([^()]*\)$/.test(t)) v = featureTrue(t.slice(1, -1).trim(), w, env);
      else v = null;
      if (v === null) return null;
      all = all && v;
    }
    any = any || all;
  }
  return any;
}
const RULES = parseCSS(fs.readFileSync(process.env.CSS_PATH, "utf8"));
assert.ok(RULES.length > 1000, "styles.css parsed");
const BY_PROP = new Map();
for (const r of RULES) for (const d of r.decls) { if (!BY_PROP.has(d.prop)) BY_PROP.set(d.prop, []); BY_PROP.get(d.prop).push({ r, d }); }
// The winning declared value of a property on an element (not inherited).
function declared(el, prop, env) {
  let best = null;
  for (const { r, d } of BY_PROP.get(prop) || []) {
    if (!r.conds.every((c) => condValue(c, env) === true) || !matchSelector(el, r.sel)) continue;
    const key = [d.imp ? 1 : 0, specificity(r.sel), r.order];
    if (!best || key[0] > best.key[0] || (key[0] === best.key[0] && (key[1] > best.key[1] || (key[1] === best.key[1] && key[2] > best.key[2])))) best = { key, val: d.val.toLowerCase() };
  }
  return best ? best.val : null;
}
function display(el, env) {
  const v = declared(el, "display", env);
  if (v) return v;
  return el.attrs.hidden !== undefined ? "none" : "auto"; // the UA's [hidden]
}
// Declarations that can hide or reveal an element.
const ZERO = /^0(px|%|em|rem|vw|vh)?$/;
const FAR = /-\s*\d{3,}(\.\d+)?(px|vw|vh|%|em|rem)?\b/;
function hidingDecl(prop, v) {
  switch (prop) {
    case "display": case "visibility": case "content-visibility": return true;
    case "opacity": return parseFloat(v) === 0;
    case "width": case "height": case "max-width": case "max-height": return ZERO.test(v);
    case "left": case "right": case "top": case "bottom": case "inset": case "margin-left": case "margin-top": case "text-indent": return FAR.test(v);
    case "transform": case "translate": case "scale": return /scale\w*\(\s*0\s*[,)]|^0$/.test(v) || FAR.test(v);
    case "clip": case "clip-path": return v !== "auto" && v !== "none";
  }
  return false;
}
const HIDE_PROPS = ["opacity", "width", "height", "max-width", "max-height", "left", "right", "top", "bottom", "inset", "margin-left", "margin-top", "text-indent", "transform", "translate", "scale", "clip", "clip-path"];
function shown(el, env) {
  let vis = null;
  for (let n = el; n && n.tag !== "#root"; n = n.parent) {
    if (display(n, env) === "none") return false;
    if (vis === null) vis = declared(n, "visibility", env); // inherited: the nearest declared value
    if (n !== el && declared(n, "content-visibility", env) === "hidden") return false;
    for (const p of HIDE_PROPS) { const v = declared(n, p, env); if (v && hidingDecl(p, v)) return false; }
  }
  return !(vis === "hidden" || vis === "collapse");
}

// The composer in a tile, as the app mounts it (web/index.html and createTileShellEl).
function mount(id, state = {}) {
  const tree = parseHTML('<html><body><div id="app" class="app"><div class="app-main-col"><div class="shell"><main id="main" class="main"><div class="chat-tile-root"><section class="chat-tile" data-tile-id="L1" data-bot-id="' + id + '"><div class="chat-tile-head" draggable="true"></div><div class="thread"><div class="thread-banner-slot"></div><div class="thread-stage"><div class="thread-scroll"></div></div><div class="thread-composer-slot">' + render(id) + "</div></div></section></div></main></div></div></div></body></html>");
  const comp = one(tree, "composer");
  for (const c of state.composer || []) comp.classes.add(c);
  if (state.menuOpen) delete one(tree, "composer-more-menu").attrs.hidden;
  return tree;
}

// ---- The "Configure a default AI model" notice (backlog #173). ----------
// It is on screen when no model is ready and at no other time: its own
// display rule must not win over the hidden attribute.
for (const ready of [true, false]) {
  sandbox.isBotLLMBlocked = () => !ready;
  const tree = mount("bot-a");
  for (const env of [{ vw: 1400, vh: 900, slot: 600 }, { vw: 390, vh: 740, slot: 380, touch: true }]) {
    assert.equal(shown(one(tree, "composer-llm-gate"), env), !ready, "model notice with llm_ready=" + ready + " at slot " + env.slot);
  }
}
delete sandbox.isBotLLMBlocked;

// ---- Fail closed: refuse what the evaluator does not model. -------------
// A rule "could apply" when its selector matches an element of the composer
// or one of its ancestors in some state (opt mode: every state pseudo-class
// may hold), in any of the mounted states. Such a rule must not use a query
// feature or syntax, @-block, nesting or state pseudo-class that the
// evaluator cannot decide, when it declares something that can hide or
// reveal an element. Rules that match nothing here are not checked, so the
// rest of styles.css may use anything.
{
  const trees = [{}, { menuOpen: true }, { composer: ["has-content"] }, { composer: ["has-content", "is-focused"] }, { composer: ["recording"] }].map((st) => mount("bot-b", st));
  const els = trees.flatMap((t) => all(t));
  const envs = [{ vw: 1400, vh: 900, slot: 600 }, { vw: 390, vh: 740, slot: 380, touch: true }];
  const refusals = [];
  for (const r of RULES) {
    const hiding = r.allDecls.filter((d) => hidingDecl(d.prop, d.val.toLowerCase()));
    if (!hiding.length) continue;
    const condUnknown = r.conds.find((c) => envs.some((e) => condValue(c, e) === null));
    const pseudo = unmodelledPseudos(r.sel);
    if (!r.unknown && !condUnknown && !pseudo.length) continue;
    if (!els.some((el) => matchSelector(el, r.sel, "opt"))) continue;
    const why = r.unknown || (condUnknown && "query " + condUnknown) || "state/relational pseudo-class " + pseudo.join(" ");
    refusals.push(why + " in rule '" + r.sel + "' (" + hiding.map((d) => d.prop + ": " + d.val).join("; ") + ")");
  }
  assert.deepEqual(refusals, [], "the composer layout check does not model these rules that can hide or show composer controls; extend the evaluator in composer_layout_test.go or write the rule without them");
}

function rowAt(env, state) {
  const tree = mount("bot-a", state);
  const out = [];
  if (shown(one(tree, "composer-input"), env)) out.push("input");
  for (const [k, cls] of Object.entries(ROW_BUTTON)) if (k !== "send" && byClass(tree, cls).length && shown(one(tree, cls), env)) out.push(k);
  const send = one(tree, "composer-send-btn");
  if (shown(send, env)) out.push("send");
  const order = ["attach", "input", "more", "settings", "voice", "send"];
  out.sort((a, b) => order.indexOf(a) - order.indexOf(b));
  return { tree, row: out, word: shown(one(tree, "composer-send-word"), env), glyph: shown(one(tree, "composer-send-glyph"), env) };
}
const DESK = { vw: 1400, vh: 900 };
const layoutOf = (slot) => (slot >= 420 ? "full" : slot >= 340 ? "compact" : "minimal");
for (const slot of [200, 240, 300, 339, 340, 380, 419, 420, 600, 1100]) {
  const env = { ...DESK, slot }, L = layoutOf(slot);
  const r = rowAt(env);
  assert.deepEqual(r.row, LAYOUT_ROW[L], "slot " + slot + " (" + L + ") row");
  assert.deepEqual([r.word, r.glyph], L === "full" ? [true, false] : [false, true], "slot " + slot + ": Send word/⏎");
  if (L !== "full") {
    const tree = mount("bot-a", { menuOpen: true });
    const secs = byClass(tree, "composer-more-section").filter((s) => shown(s, env)).map((s) => s.attrs["data-composer-ctl"]);
    assert.deepEqual(secs, LAYOUT_MENU[L], "slot " + slot + " menu sections");
    for (const s of byClass(tree, "composer-more-section").filter((x) => shown(x, env)))
      for (const b of all(s).filter((e) => e.tag === "button")) assert.ok(shown(b, env), "slot " + slot + ": menu entry " + b.attrs["data-action"] + " shown");
  }
}
// Phones keep master's keyboard rules on top: Send only with text, input alone while focused.
for (const [vw, slot] of [[390, 380], [360, 350], [320, 310]]) {
  const env = { vw, vh: 740, slot, touch: true }, L = layoutOf(slot);
  assert.deepEqual(rowAt(env).row, LAYOUT_ROW[L].filter((x) => x !== "send"), vw + " empty");
  assert.deepEqual(rowAt(env, { composer: ["has-content"] }).row, LAYOUT_ROW[L], vw + " with text");
  assert.deepEqual(rowAt(env, { composer: ["has-content", "is-focused"] }).row, ["input"], vw + " focused");
}

// ---- The controls and their actions, against the expectation. ----------
const controls = Array.from(sandbox.COMPOSER_CONTROLS);
assert.deepEqual(Array.from(controls, (c) => c.key), Object.keys(EXPECTED), "registry keys");
const acts = (n) => all(n).filter((e) => e.tag === "button" && e.attrs["data-action"] && !e.attrs["data-action"].startsWith("toggle-")).map((e) => e.attrs["data-action"]);
{
  const tree = mount("bot-a");
  const inner = one(tree, "composer-inner");
  const menu = one(tree, "composer-more-menu");
  for (const [k, want] of Object.entries(EXPECTED)) {
    const rowEl = inner.children.find((c) => c.attrs["data-composer-ctl"] === k);
    assert.ok(rowEl, k + " on the row");
    assert.deepEqual(acts({ children: [rowEl] }), want, k + ": row actions");
    const sec = menu.children.find((c) => c.attrs["data-composer-ctl"] === k);
    assert.ok(sec, k + " in the menu");
    assert.deepEqual(acts(sec), want, k + ": menu actions");
    for (const b of all(sec).filter((e) => e.tag === "button")) assert.ok(/^menuitem/.test(b.attrs.role || ""), k + ": " + b.attrs["data-action"] + " is a menu item");
  }
  assert.equal(menu.attrs.role, "menu");
  const more = one(tree, "composer-more-btn");
  assert.equal(more.attrs["aria-haspopup"], "menu");
  assert.equal(more.attrs["aria-expanded"], "false");
  const send = one(tree, "composer-send-btn");
  assert.equal(send.attrs["aria-label"], "Send");
}

// ---- Every control button carries its own bot id; no ids. ---------------
for (const id of ["bot-a", "bot-b"]) {
  const html = render(id);
  assert.ok(!/\sid="/.test(html), id + ": no id= attributes");
  const btns = all(one(mount(id), "composer-inner")).filter((e) => e.tag === "button");
  assert.ok(btns.length >= 12, id + ": buttons rendered");
  for (const b of btns) assert.equal(b.attrs["data-bot-id"], id, id + ": " + b.attrs.class);
}
assert.match(render("bot-a"), /composer-more-btn has-active"/, "settings active (auto-send on) shows on the menu button");
assert.match(render("bot-b"), /composer-more-btn has-active has-attachments"/, "a pending attachment shows on the menu button");

// ---- The click handlers act on the clicked element's tile. --------------
{
  const calls = [];
  const tileOf = (id) => ({
    id, dataset: { botId: id },
    querySelector: (sel) => ({ click: () => calls.push(["click", id, sel]) }),
  });
  const A = tileOf("bot-a"), B = tileOf("bot-b");
  const elIn = (tile, inMenu) => ({ __tile: tile, dataset: {}, closest: (sel) => (inMenu && sel === ".composer-more-menu" ? {} : null) });
  const hs = {
    calls, e: { detail: 1 },
    resolveTileEl: (el) => el.__tile,
    botForTileEl: (t) => ({ id: t.dataset.botId }),
    selectedBot: () => ({ id: "bot-b" }),
    toggleVoice: (target) => calls.push(["voice", target && target.botId]),
    closeComposerMenus: () => calls.push(["close"]),
    toggleComposerMenu: (menu, btn, el) => calls.push(["toggle", menu, el.__tile.id]),
    openDrawStudio: () => calls.push(["draw"]),
    startInterview: () => {},
  };
  vm.createContext(hs);
  vm.runInContext("function dispatch(action, el) { const e = this.e; switch (action) {\n" + process.env.SEC_CASES + "\n} }", hs);
  const run = (action, el) => { calls.length = 0; hs.__a = action; hs.__el = el; vm.runInContext("dispatch(__a, __el)", hs); return calls.map((c) => c.join(" ")); };
  assert.deepEqual(run("voice-toggle", elIn(A, false)), ["voice bot-a"], "row mic records for its own tile's bot");
  assert.deepEqual(run("voice-toggle", elIn(A, true)), ["close", "voice bot-a"], "menu voice closes the menu and records for its own tile's bot");
  assert.deepEqual(run("open-image-picker", elIn(A)), ["close", "click bot-a .composer-file"]);
  assert.deepEqual(run("open-file-picker", elIn(A)), ["close", "click bot-a .composer-generic-file"]);
  assert.deepEqual(run("toggle-composer-more", elIn(A)), ["toggle composer-more-menu bot-a"]);
  assert.deepEqual(run("toggle-attach-menu", elIn(A)), ["toggle composer-attach-menu bot-a"]);
  assert.deepEqual(run("toggle-input-settings", elIn(A)), ["toggle composer-settings-menu bot-a"]);
}
// ---- The placeholder shown at compact and minimal follows the bot. ------
// There it is the wrapper's data-placeholder (drawn by a ::before rule, so
// it can end in an ellipsis); the textarea's own one is transparent.
assert.ok(RULES.some((r) => /composer-input-wrap/.test(r.sel) && /::before$/.test(r.sel) && r.decls.some((d) => d.prop === "content" && d.val === "attr(data-placeholder)")), "the narrow placeholder is drawn from data-placeholder");
{
  const fakeComposer = () => {
    const wrap = { dataset: { placeholder: "Message old…" } };
    const ta = { placeholder: "Message old…", value: "", closest: (sel) => (sel === ".composer-input-wrap" ? wrap : null), focus() {}, setSelectionRange() {} };
    return { wrap, ta };
  };
  // A rename reaches a mounted composer through the tile's reconcile.
  const { wrap, ta } = fakeComposer();
  sandbox.__slot = { hidden: false, querySelector: (sel) => (sel === ".composer" ? {} : sel === ".composer-input" ? ta : null) };
  sandbox.__renamed = { id: "bot-a", display_name: "Renamed bot" };
  vm.runInContext("(function (composerSlot, bot, locked, tileEl, pod, opts) { const updateTileTimeline = () => {}; const mountComposer = () => { throw new Error('remounted'); };\n" + process.env.SEC_RECONCILE + "\n})(__slot, __renamed, false, {}, null, {})", sandbox);
  assert.equal(ta.placeholder, "Message Renamed bot…", "rename: textarea placeholder");
  assert.equal(wrap.dataset.placeholder, "Message Renamed bot…", "rename: the narrow layouts' visible placeholder");
  // The interview prompt with an empty input.
  const c2 = fakeComposer();
  sandbox.__tile = { querySelector: (sel) => (sel === ".composer-input" ? c2.ta : null) };
  vm.runInContext("(function () { const state = { composerDrafts: new Map() }; const resolveTileEl = () => __tile; const botForTileEl = () => ({ id: 'bot-a', display_name: 'bot-a' }); const selectedBot = () => null; const findComposerInputForBot = () => null; const persistComposerDrafts = () => {}; const autosize = () => {}; const postMessage = () => {}; const interviewKickoff = (t) => t;\n" + process.env.SEC_INTERVIEW + "\nstartInterview(null); })()", sandbox);
  assert.equal(c2.ta.placeholder, "Type your project / task to interview about…", "interview: textarea placeholder");
  assert.equal(c2.wrap.dataset.placeholder, "Type your project / task to interview about…", "interview: the narrow layouts' visible placeholder");
}
console.log("ok");
`

// A chat tile clips what does not fit it: a chat dragged to the 0.15 bound
// (about 40 px tall) must not spill its composer over the divider below, where
// a click would land in the chat instead of on the divider (backlog #86).
// Checked in headless Firefox; here the rule is pinned.
func TestChatTileClipsItsOverflow(t *testing.T) {
	rec := httptest.NewRecorder()
	Handler().ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/styles.css", nil))
	css := rec.Body.String()
	i := strings.Index(css, ".chat-tile:not(.tool-tile) {")
	if i < 0 {
		t.Fatal("styles.css: no .chat-tile:not(.tool-tile) rule")
	}
	end := strings.Index(css[i:], "}")
	// clip, not hidden: a hidden box can still be scrolled by focus or
	// scrollIntoView, which would shift the whole chat inside its tile.
	if end < 0 || !strings.Contains(css[i:i+end], "overflow: clip;") {
		t.Fatalf("styles.css: chat tiles must clip their overflow:\n%s", css[i:])
	}
}

// The slash-command list opens upward inside the chat tile, which clips it: it
// is fitted to the room above it, as the composer's popovers are, so in a
// short tile (a chat at the 0.15 bound of a vertical split) it scrolls instead
// of losing its first entries past the tile's top. The 0.15 tile was checked
// in headless Firefox; here the call and the fitter's arithmetic are pinned.
func TestSlashAutocompleteFitsItsTile(t *testing.T) {
	rec := httptest.NewRecorder()
	Handler().ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/app.js", nil))
	appJS := rec.Body.String()
	slice := func(start, end string) string {
		t.Helper()
		i := strings.Index(appJS, start)
		if i < 0 {
			t.Fatalf("app.js missing %q", start)
		}
		j := strings.Index(appJS[i:], end)
		if j <= 0 {
			t.Fatalf("app.js missing %q after %q", end, start)
		}
		return appJS[i : i+j]
	}
	update := slice("function updateSlashAutocomplete(", "function hideSlashAutocomplete(")
	shown := strings.Index(update, "pop.hidden = false;")
	fit := strings.Index(update, "fitComposerMenuInTile(pop, tileEl);")
	if shown < 0 || fit < shown {
		t.Fatalf("updateSlashAutocomplete must fit the list to its tile after showing it:\n%s", update)
	}
	nodeBin := findNodeBinary()
	if nodeBin == "" {
		t.Skip("node binary not available for the fitter check")
	}
	script := `
const assert = require("node:assert/strict");
const vm = require("node:vm");
const box = (top, bottom) => ({ getBoundingClientRect: () => ({ top, bottom }) });
const menu = (bottom, scrollHeight) => ({ style: { maxHeight: "stale" }, scrollHeight, getBoundingClientRect: () => ({ top: bottom - scrollHeight, bottom }) });
const tile = (top, threadTop) => ({ getBoundingClientRect: () => ({ top }), querySelector: (s) => (s === ".thread-scroll" ? box(threadTop, threadTop + 10) : null) });
const sb = {};
vm.createContext(sb);
vm.runInContext(process.env.SEC_FIT, sb);
// A 111 px tile at y=689 (ratio 0.15 of a vertical split at 800): the list's
// bottom 6 px above the composer at y=744, thread too short to use.
let m = menu(744, 110);
sb.fitComposerMenuInTile(m, tile(689, 720));
assert.equal(m.style.maxHeight, "53px", "a short tile: the list is capped at the room up to the tile's top");
// A tall tile: room up to the thread's top, which the list fits.
m = menu(700, 110);
sb.fitComposerMenuInTile(m, tile(100, 140));
assert.equal(m.style.maxHeight, "", "a tall tile: the list keeps its own height");
// Taller than the room above the thread: capped there.
m = menu(300, 240);
sb.fitComposerMenuInTile(m, tile(100, 140));
assert.equal(m.style.maxHeight, "154px", "capped at the room up to the thread's top");
`
	cmd := exec.Command(nodeBin, "-e", script)
	cmd.Env = append(os.Environ(), "SEC_FIT="+slice("function fitComposerMenuInTile(", "// Keys inside the"))
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("fitter check failed: %v\n%s", err, out)
	}
}
