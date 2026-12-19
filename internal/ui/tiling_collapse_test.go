package ui

import (
	"os"
	"os/exec"
	"strings"
	"testing"
)

// Where the grid shows one tile at a time: phones and narrow windows as
// before; with tool tiles also wherever the old right sidebar was a single
// pane (a shell under 1100 px: landscape phones, 721-1100 px windows, 1280 with
// the left sidebar open), and wherever a tool tile would leave a chat under
// 380 px. A chat-only grid keeps its own rule. Dragging (or double-clicking) a
// split does not push a chat under that width beside tool tiles.
func TestTilingCollapseBesideToolTilesVM(t *testing.T) {
	_, slice := appJSForVM(t)
	nodeBin := findNodeBinary()
	if nodeBin == "" {
		t.Skip("node binary not available for the tiling collapse VM test")
	}
	code := strings.Join([]string{
		tilesScriptForVM(t),
		slice("const MIN_SIDE_BY_SIDE_SHELL_PX = 1100;", "\n"),
		slice("function workspaceShellWidth()", "function workspaceViewportHeight()"),
		slice("function isNarrowWorkspace()", "// Breakpoint buckets"),
		slice("const CHAT_TILE_RESIZER_PX = 6;", "const TILE_BOT_DRAG_MIME"),
		slice("// The grid's layout mode for `root`", "function getVisibleTileLeaves()"),
		slice("function setupChatTileResizers()", "// ---------------------------------------------------------------------------\n// 9b."),
	}, "\n")
	script := `
const assert = require("node:assert/strict");
const vm = require("node:vm");
const listeners = {};
const on = (target) => (type, fn) => { (listeners[target + ":" + type] ||= []).push(fn); };
const fire = (target, type, e) => (listeners[target + ":" + type] || []).forEach((fn) => fn(e));
const mainEl = { hidden: false, clientWidth: 0, addEventListener: on("main") };
const sb = {
  window: { innerWidth: 1600, addEventListener: on("window") },
  document: { documentElement: { clientWidth: 0 }, body: { classList: { add() {}, remove() {}, toggle() {} } } },
  $: (sel) => (sel === "#main" ? mainEl : null),
  leftCollapsed: false,
  sidebarCollapsed: () => sb.leftCollapsed,
  persistTileLayout: () => {},
  syncSplitRatiosInPlace: () => {},
  state: { tileRoot: null },
};
vm.createContext(sb);
vm.runInContext(process.env.SEC_CODE, sb);
const run = (src) => vm.runInContext(src, sb);
const chat = (id) => ({ type: "leaf", id, botId: "b-" + id, podId: "p" });
const tool = (id, kind) => ({ type: "leaf", id, kind, podId: "p", follow: true });
const split = (id, dir, ratio, a, b) => ({ type: "split", id, dir, ratio, a, b });
// The grid fills the shell beside the left sidebar.
const at = (w, leftOpen = true) => {
  sb.window.innerWidth = w;
  sb.leftCollapsed = !leftOpen;
  mainEl.clientWidth = w - (leftOpen ? (w <= 860 ? 230 : 288) : 0);
  return run("computeChatTilingCollapsed()");
};

const twoTools = split("s", "horizontal", 0.5, chat("c"), split("t", "horizontal", 0.5, tool("f", "files"), tool("x", "terminal")));
const oneTool = split("s", "horizontal", 0.7, chat("c"), tool("f", "files"));
const twoChats = split("s", "horizontal", 0.5, chat("c"), chat("d"));

// A landscape phone (844 x 390): the old sidebar was a single pane there.
sb.state.tileRoot = twoTools;
assert.equal(at(844, false), true, "844 with tools: one tile at a time");
assert.equal(at(800, false), true, "800 with tools");
assert.equal(at(1280, true), true, "1280 with the left sidebar open (shell 992)");
// Wide enough: side by side, as the old sidebar was.
sb.state.tileRoot = oneTool;
assert.equal(at(1600, true), false, "1600: tiles side by side");
assert.equal(at(1280, false), false, "1280 with the left sidebar closed (shell 1280)");
// A chat-only grid keeps its own rule (720 px window, 640 px grid).
sb.state.tileRoot = twoChats;
assert.equal(at(844, false), false, "two chats at 844 still tile");
assert.equal(at(800, false), false);
assert.equal(at(720, false), true);
// A tool tile that would squeeze a chat under 380 px: one tile at a time.
sb.state.tileRoot = split("s", "horizontal", 0.25, chat("c"), tool("f", "files"));
assert.equal(at(1600, true), true, "chat 0.25 x 1306 = 326 px");
sb.state.tileRoot = split("s", "horizontal", 0.3, chat("c"), tool("f", "files"));
assert.equal(at(1600, true), false, "chat 392 px");
sb.state.tileRoot = split("s", "horizontal", 1 - 926 / 1306, chat("c"), tool("f", "files"));
assert.equal(at(1600, true), false, "a chat of exactly 380 px (a migrated clamp) holds");
sb.state.tileRoot = split("s", "horizontal", 379.8 / 1306, chat("c"), tool("f", "files"));
assert.equal(at(1600, true), false, "rounding under 380 by a fraction of a pixel holds");
sb.state.tileRoot = split("s", "horizontal", 379 / 1306, chat("c"), tool("f", "files"));
assert.equal(at(1600, true), true, "a whole pixel under does not");
sb.state.tileRoot = split("o", "horizontal", 0.6, twoChats, tool("f", "files"));
assert.equal(at(1600, true), false, "two chats of 389 px beside Files");
assert.equal(at(1500, false), false, "two chats of 448 px");
assert.equal(at(1500, true), true, "two chats of 362 px beside Files");
// Only tool tiles: no chat to squeeze, the shell rule alone.
sb.state.tileRoot = split("s", "horizontal", 0.5, tool("f", "files"), tool("x", "terminal"));
assert.equal(at(1600, true), false);
assert.equal(at(1000, true), true);
// The left sidebar's width animation: the page's widths lag behind it, the
// answer does not (it is taken from the sidebar's settled state).
sb.state.tileRoot = split("o", "horizontal", 0.5, twoChats, tool("f", "files"));
sb.window.innerWidth = 1600;
sb.leftCollapsed = true;
mainEl.clientWidth = 1312; // still animating closed
assert.equal(run("computeChatTilingCollapsed()"), false, "closing: two chats of 396 px");
sb.leftCollapsed = false;
mainEl.clientWidth = 1600; // still animating open
assert.equal(run("computeChatTilingCollapsed()"), true, "opening: two chats of 324 px");

// Dragging: a split beside tool tiles stops where a chat would go under 380.
at(1600, true); // grid 1312 px
run("setupChatTileResizers()");
const splitEl = { isConnected: true, dataset: { splitDir: "horizontal" }, classList: { contains: (c) => c === "chat-tile-split" },
  getBoundingClientRect: () => ({ left: 0, top: 0, width: 1312, height: 800 }),
  children: [{ classList: { contains: (c) => c === "branch-a" }, style: {} }, {}, { classList: { contains: (c) => c === "branch-b" }, style: {} }] };
const handle = { dataset: { resizerSplitId: "s" }, parentElement: splitEl, classList: { add() {}, remove() {} }, setPointerCapture() {}, releasePointerCapture() {} };
handle.closest = () => handle;
sb.state.tileRoot = split("s", "horizontal", 0.5, chat("c"), tool("f", "files"));
fire("main", "pointerdown", { target: handle, pointerId: 1, preventDefault() {} });
const drag = (x) => { fire("window", "pointermove", { clientX: x, clientY: 0 }); return sb.state.tileRoot.ratio; };
const r1 = drag(500); // chat ~497 px
assert.ok(Math.abs(r1 - (500 - 3) / 1306) < 1e-9, String(r1));
const r2 = drag(300); // chat ~297 px: refused
assert.equal(r2, r1, "the drag stops before the chat goes under 380 px");
const r3 = drag(390); // back over the line
assert.ok(Math.abs(r3 - (390 - 3) / 1306) < 1e-9, "a drag over the line is taken: " + r3);
fire("window", "pointerup", {});
// Without a tool tile the drag goes as far as the ratio clamp allows.
sb.state.tileRoot = split("s", "horizontal", 0.5, chat("c"), chat("d"));
fire("main", "pointerdown", { target: handle, pointerId: 1, preventDefault() {} });
assert.ok(Math.abs(drag(300) - (300 - 3) / 1306) < 1e-9, "two chats: free");
fire("window", "pointerup", {});
// Once squeezed (a narrower window), widening the chat is still allowed.
sb.state.tileRoot = split("s", "horizontal", 0.2, chat("c"), tool("f", "files"));
fire("main", "pointerdown", { target: handle, pointerId: 1, preventDefault() {} });
assert.ok(drag(330) > 0.2, "moving out of a squeeze is taken");
fire("window", "pointerup", {});
// Double-click to 50/50 is refused when it would squeeze a chat beside tools.
sb.state.tileRoot = split("s", "horizontal", 0.8, split("cs", "horizontal", 0.5, chat("c"), chat("d")), tool("f", "files"));
fire("main", "dblclick", { target: handle });
assert.equal(sb.state.tileRoot.ratio, 0.8, "50/50 would leave each chat 324 px");
sb.state.tileRoot = split("s", "horizontal", 0.8, chat("c"), tool("f", "files"));
fire("main", "dblclick", { target: handle });
assert.equal(sb.state.tileRoot.ratio, 0.5);
console.log("ok");
`
	cmd := exec.Command(nodeBin, "-e", script)
	cmd.Env = append(os.Environ(), "SEC_CODE="+code)
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("tiling collapse VM test failed: %v\n%s", err, out)
	}
	if !strings.Contains(string(out), "ok") {
		t.Fatalf("unexpected output: %s", out)
	}
}
