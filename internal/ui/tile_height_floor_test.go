package ui

import (
	"os"
	"os/exec"
	"strings"
	"testing"
)

// The tools' height floor in the app: the grid's mode is asked with the
// window's height, so four tools stacked beside a chat tuck away on a short
// window and come back on a tall one; while a text field has the focus (an
// on-screen keyboard shrinks the window) the height seen before stays, at the
// same width, so typing never tucks the tools away; a button's focus, a new
// width or a taller window take the new height at once.
func TestTileHeightFloorVM(t *testing.T) {
	appJS, slice := appJSForVM(t)
	// Wiring the VM below cannot reach: boot listens for the focus leaving.
	if !strings.Contains(appJS, `document.addEventListener("focusout", onTileLayoutFocusOut);`) {
		t.Error("app.js does not ask the layout mode again on focusout")
	}
	nodeBin := findNodeBinary()
	if nodeBin == "" {
		t.Skip("node binary not available for the tile height floor VM test")
	}
	code := strings.Join([]string{
		tilesScriptForVM(t),
		slice("function currentTileLayoutMode(root = state.tileRoot)", "// The header's tile switcher shows"),
		slice("// The tree the grid lays out side by side", "function getVisibleTileLeaves()"),
		slice("function syncResponsiveChatTiling() {", "function activePodBots(pod)"),
	}, "\n")
	script := `
const assert = require("node:assert/strict");
const vm = require("node:vm");
// A touch device (coarse pointer) unless a test says otherwise.
let coarse = true;
const mediaAsked = [];
const win = { innerWidth: 1440, innerHeight: 900, matchMedia: (q) => { mediaAsked.push(q); return { matches: q === "(pointer: coarse)" && coarse }; } };
const doc = { activeElement: null, body: {}, documentElement: { clientWidth: 0, clientHeight: 0 } };
const observers = [];
class FakeMO {
  constructor(cb) { this.cb = cb; this.on = false; observers.push(this); }
  observe(target, opts) { this.on = true; this.target = target; this.opts = opts; }
  disconnect() { this.on = false; }
}
const liveObservers = () => observers.filter((o) => o.on);
const timers = [];
const ratioSyncs = [];
const mainEl = { classList: { contains: (c) => c === "is-multi-tile" } };
doc.getElementById = (id) => (id === "main" ? mainEl : null);
const sb = { window: win, document: doc, state: { tileRoot: null, tileMode: "wide" }, sidebarCollapsed: () => false, console,
  activeTileWorkspaceId: "w1",
  setTimeout: (fn) => { timers.push(fn); return timers.length; }, clearTimeout: (id) => { if (id) timers[id - 1] = null; },
  applyTileLayoutMode: () => { sb.state.tileMode = vm.runInContext("currentTileLayoutMode()", sb); return null; },
  noteTileLayoutChange() {}, renderMain() {}, renderSidebar() {}, ensureVisibleTileThreadsLoaded: async () => {}, sendPresence() {},
  syncSplitRatiosInPlace: (el, node) => ratioSyncs.push(node), MutationObserver: FakeMO };
vm.createContext(sb);
vm.runInContext(process.env.SEC_CODE, sb);
const run = (s) => vm.runInContext(s, sb);
run(` + "`" + `
  var chat = { type: "leaf", id: "c", kind: "chat", botId: "b" };
  var tool = (id) => ({ type: "leaf", id, kind: "files", podId: "p" });
  var stack4 = { type: "split", id: "s1", dir: "vertical", ratio: 0.5,
    a: { type: "split", id: "s2", dir: "vertical", ratio: 0.5, a: tool("t1"), b: tool("t2") },
    b: { type: "split", id: "s3", dir: "vertical", ratio: 0.5, a: tool("t3"), b: tool("t4") } };
  state.tileRoot = { type: "split", id: "root", dir: "horizontal", ratio: 0.5, a: chat, b: stack4 };
` + "`" + `);
const mode = () => run("currentTileLayoutMode()");
assert.equal(mode(), "wide", "four stacked tools fit at 1440x900 (206 px each)");
win.innerHeight = 720;
assert.equal(mode(), "tucked", "and tuck away at 1440x720 (164 px each)");
win.innerHeight = 900;
assert.equal(mode(), "wide", "and come back");

// The keyboard opens over a focused composer: the window shrinks, the tools stay.
doc.activeElement = { tagName: "TEXTAREA" };
win.innerHeight = 500;
assert.equal(mode(), "wide", "typing keeps the height seen before");
doc.activeElement = { tagName: "INPUT", type: "text" };
assert.equal(mode(), "wide", "a text input too");
doc.activeElement = { tagName: "DIV", isContentEditable: true };
assert.equal(mode(), "wide", "and an editable element");
doc.activeElement = { tagName: "INPUT", type: "checkbox" };
assert.equal(mode(), "tucked", "a checkbox is no keyboard: the real height counts");
win.innerHeight = 900;
assert.equal(mode(), "wide");
doc.activeElement = { tagName: "TEXTAREA" };
win.innerHeight = 500;
assert.equal(mode(), "wide");
win.innerWidth = 1400;
assert.equal(mode(), "tucked", "a new width (a rotation) takes the real height");
win.innerWidth = 1440; win.innerHeight = 900;
assert.equal(mode(), "wide", "a taller window counts at once");
doc.activeElement = null;
win.innerHeight = 500;
assert.equal(mode(), "tucked", "the keyboard gone with the focus, a short window tucks");
assert.equal(run("currentTileLayoutMode({ type: 'leaf', id: 'c', kind: 'chat', botId: 'b' })"), "wide", "chats alone keep their own rules");

// A taller window counts at once while a field keeps the focus (the hold
// keeps only a height larger than the window's).
const sync = () => { run("syncResponsiveChatTiling()"); return sb.state.tileMode; };
doc.activeElement = null;
win.innerWidth = 1440; win.innerHeight = 720;
assert.equal(sync(), "tucked", "164 px each at 720");
doc.activeElement = { tagName: "TEXTAREA" };
win.innerHeight = 500;
assert.equal(sync(), "tucked", "held at 720, still tucked");
win.innerHeight = 900;
assert.equal(sync(), "wide", "the window grew: 900 counts though the field keeps the focus");

// The focus leaving the field asks again, once it has settled: chat | 4
// stacked tools at 1440x900, the composer focused, the window to 500.
win.innerHeight = 500;
assert.equal(sync(), "wide", "the keyboard's height is held");
const field = { tagName: "TEXTAREA" };
doc.activeElement = field;
// The focus moves to another field: nothing flaps.
timers.length = 0;
run("onTileLayoutFocusOut()");
run("onTileLayoutFocusOut()");
doc.activeElement = { tagName: "INPUT", type: "text" };
timers.filter(Boolean).forEach((fn) => fn());
assert.equal(timers.filter(Boolean).length, 1, "one check for two focusouts");
assert.equal(sb.state.tileMode, "wide", "another field keeps the hold");
// The focus leaves for good: the real height tucks the tools.
timers.length = 0;
run("onTileLayoutFocusOut()");
doc.activeElement = null;
assert.equal(sb.state.tileMode, "wide", "not before the focus settles");
timers.filter(Boolean).forEach((fn) => fn());
assert.equal(sb.state.tileMode, "tucked", "after the blur the tools tuck at 500");

// A field gone from the page, or another workspace, holds nothing.
win.innerHeight = 900; doc.activeElement = { tagName: "TEXTAREA" };
assert.equal(sync(), "wide");
win.innerHeight = 500;
assert.equal(sync(), "wide", "held");
doc.activeElement = { tagName: "TEXTAREA", isConnected: false };
assert.equal(sync(), "tucked", "the focused field left the page");
win.innerHeight = 900; doc.activeElement = { tagName: "TEXTAREA" };
assert.equal(sync(), "wide");
win.innerHeight = 500;
sb.activeTileWorkspaceId = "w2";
assert.equal(sync(), "tucked", "another workspace takes the real height");
sb.activeTileWorkspaceId = "w1";
doc.activeElement = null;

// The focus in a Webview or Preview tile's page (the frame is the active
// element) holds the height as a field does; a frame outside a tool tile not.
const inTool = (sel) => (sel === ".tool-tile" ? {} : null);
win.innerHeight = 900; doc.activeElement = { tagName: "TEXTAREA" };
assert.equal(sync(), "wide");
win.innerHeight = 500;
assert.equal(sync(), "wide", "held over the composer");
doc.activeElement = { tagName: "IFRAME", closest: inTool };
timers.length = 0;
run("onTileLayoutFocusOut()");
timers.filter(Boolean).forEach((fn) => fn());
assert.equal(sb.state.tileMode, "wide", "the focus moved into the Webview's page: still held");
doc.activeElement = { tagName: "IFRAME", closest: () => null };
assert.equal(sync(), "tucked", "a frame in no tool tile is no field");
doc.activeElement = null;

// A held field leaving the page asks again at once (no focusout comes, and no
// resize): it is watched only while its height is held.
win.innerHeight = 900;
const gone = { tagName: "TEXTAREA", isConnected: true };
doc.activeElement = gone;
assert.equal(sync(), "wide");
assert.equal(liveObservers().length, 0, "nothing watched while nothing is held");
win.innerHeight = 500;
assert.equal(sync(), "wide", "held");
assert.equal(liveObservers().length, 1, "the held field is watched");
assert.equal(liveObservers()[0].target, doc.body);
assert.ok(liveObservers()[0].opts.childList && liveObservers()[0].opts.subtree);
timers.length = 0;
liveObservers()[0].cb([]);
assert.equal(timers.filter(Boolean).length, 0, "a change that leaves the field in the page asks nothing");
gone.isConnected = false;
doc.activeElement = { tagName: "BODY" };
const watcher = liveObservers()[0];
watcher.cb([]);
assert.equal(watcher.on, false, "the watch ends");
assert.equal(sb.state.tileMode, "wide", "not before the focus settles");
timers.filter(Boolean).forEach((fn) => fn());
assert.equal(sb.state.tileMode, "tucked", "the field gone, the real height tucks the tools");
assert.equal(liveObservers().length, 0);
doc.activeElement = null;

// A terminal short only because of its split's ratio (0.85 under a chat) is
// drawn at its floor and stays shown; the stored ratio stays; a drag may
// store only what is drawn.
win.innerWidth = 1920; win.innerHeight = 1080;
run(` + "`" + `state.tileRoot = { type: "split", id: "v", dir: "vertical", ratio: 0.85, a: chat, b: { type: "leaf", id: "t", kind: "terminal", podId: "p" } };` + "`" + `);
assert.equal(sync(), "wide", "the strip stays shown");
const drawn = run("tiledRootNode()");
assert.ok(Math.abs(drawn.ratio - (1 - 180 / 1022)) < 1e-9, "drawn at the terminal's floor: " + drawn.ratio);
assert.equal(run("state.tileRoot.ratio"), 0.85, "the stored ratio stays");
assert.equal(run("tileSplitMoveAllowed(setTileSplitRatio(state.tileRoot, 'v', 0.83), 'v')"), false, "a drag stops before a ratio drawn otherwise");
assert.equal(run("tileSplitMoveAllowed(setTileSplitRatio(state.tileRoot, 'v', 0.8), 'v')"), true, "and stores one drawn as it is");
// The same mode at another height: the drawn ratio follows it.
ratioSyncs.length = 0;
win.innerHeight = 768;
assert.equal(sync(), "wide");
assert.equal(ratioSyncs.length, 1, "the ratios are drawn again");
assert.ok(Math.abs(ratioSyncs[0].ratio - (1 - 180 / 710)) < 1e-9, "at the new height: " + ratioSyncs[0].ratio);
// On a desktop (fine pointer) there is no on-screen keyboard: nothing is held,
// for a text field or a tool tile's page alike, and a shrunk window is laid
// out at once.
coarse = false;
doc.activeElement = null;
win.innerWidth = 1440; win.innerHeight = 900;
run(` + "`" + `state.tileRoot = { type: "split", id: "root", dir: "horizontal", ratio: 0.5, a: chat, b: stack4 };` + "`" + `);
assert.equal(sync(), "wide");
doc.activeElement = { tagName: "TEXTAREA" };
win.innerHeight = 500;
assert.equal(sync(), "tucked", "desktop: a focused field holds nothing");
assert.ok(mediaAsked.includes("(pointer: coarse)"), "the pointer is asked");
win.innerHeight = 900;
assert.equal(sync(), "wide");
doc.activeElement = { tagName: "IFRAME", closest: inTool };
win.innerHeight = 500;
assert.equal(sync(), "tucked", "desktop: a focused tool page holds nothing");
assert.equal(liveObservers().length, 0, "and nothing is watched");
// Without matchMedia (an old browser): no hold.
coarse = true;
delete win.matchMedia;
win.innerHeight = 900; doc.activeElement = { tagName: "TEXTAREA" };
assert.equal(sync(), "wide");
win.innerHeight = 500;
assert.equal(sync(), "tucked", "no matchMedia: no hold");
console.log("ok");
`
	cmd := exec.Command(nodeBin, "-e", script)
	cmd.Env = append(os.Environ(), "SEC_CODE="+code)
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("tile height floor VM test failed: %v\n%s", err, out)
	}
	if !strings.Contains(string(out), "ok") {
		t.Fatalf("unexpected output: %s", out)
	}
}
