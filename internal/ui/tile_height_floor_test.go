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
	_, slice := appJSForVM(t)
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
const win = { innerWidth: 1440, innerHeight: 900 };
const doc = { activeElement: null, documentElement: { clientWidth: 0, clientHeight: 0 } };
const timers = [];
const ratioSyncs = [];
const mainEl = { classList: { contains: (c) => c === "is-multi-tile" } };
doc.getElementById = (id) => (id === "main" ? mainEl : null);
const sb = { window: win, document: doc, state: { tileRoot: null, tileMode: "wide" }, sidebarCollapsed: () => false, console,
  activeTileWorkspaceId: "w1",
  setTimeout: (fn) => { timers.push(fn); return timers.length; }, clearTimeout: (id) => { if (id) timers[id - 1] = null; },
  applyTileLayoutMode: () => { sb.state.tileMode = vm.runInContext("currentTileLayoutMode()", sb); return null; },
  noteTileLayoutChange() {}, renderMain() {}, renderSidebar() {}, ensureVisibleTileThreadsLoaded: async () => {}, sendPresence() {},
  syncSplitRatiosInPlace: (el, node) => ratioSyncs.push(node) };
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

const sync = () => { run("syncResponsiveChatTiling()"); return sb.state.tileMode; };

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
