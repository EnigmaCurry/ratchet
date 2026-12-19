package ui

import (
	"os"
	"os/exec"
	"strings"
	"testing"
)

// The grid's three layout modes, from the window's width, the left sidebar's
// settled state and the tree (tileLayoutMode): "narrow" (phones and narrow
// windows) shows one tile at a time; "tucked" (the tools do not fit: a shell
// under 1100 px, where the old right sidebar was a single pane, or tools that
// would push a chat under 380 px that is wider without them) lays the chats out
// as they would be without the tool tiles and shows one tool in their place
// from the header's switcher; "wide" shows every tile. Every tile side by side,
// dragging (or double-clicking) a split stops before it would tuck the tools
// away; with the tools tucked, the chats' splits move freely and the mode is
// asked again when the drag ends.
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
		slice("// The grid's layout mode for `root`", "// The header's tile switcher shows"),
		slice("function computeChatTilingCollapsed()", "// Takes the layout mode for the tree"),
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
  state: { tileRoot: null, tileMode: "wide" },
};
vm.createContext(sb);
vm.runInContext(process.env.SEC_CODE, sb);
const run = (src) => vm.runInContext(src, sb);
const chat = (id) => ({ type: "leaf", id, botId: "b-" + id, podId: "p" });
const tool = (id, kind) => ({ type: "leaf", id, kind, podId: "p", follow: true });
const split = (id, dir, ratio, a, b) => ({ type: "split", id, dir, ratio, a, b });
// The grid fills the shell beside the left sidebar; mainEl.clientWidth is
// what the page shows (it lags the sidebar's animation) and is never read.
let syncs = 0;
sb.syncResponsiveChatTiling = () => { syncs++; sb.state.tileMode = run("currentTileLayoutMode()"); };
const at = (w, leftOpen = true) => {
  sb.window.innerWidth = w;
  sb.leftCollapsed = !leftOpen;
  mainEl.clientWidth = 1; // whatever the page shows mid-animation
  sb.state.tileMode = run("currentTileLayoutMode()");
  assert.equal(run("computeChatTilingCollapsed()"), sb.state.tileMode !== "wide");
  return sb.state.tileMode;
};

const twoTools = split("s", "horizontal", 0.5, chat("c"), split("t", "horizontal", 0.5, tool("f", "files"), tool("x", "terminal")));
const oneTool = split("s", "horizontal", 0.7, chat("c"), tool("f", "files"));
const twoChats = split("s", "horizontal", 0.5, chat("c"), chat("d"));

// Where the old sidebar was a single pane (a landscape phone, 844 x 390; 1280
// with the left sidebar open): the tools tuck away, the chats stay.
sb.state.tileRoot = twoTools;
assert.equal(at(844, false), "tucked", "844 with tools");
assert.equal(at(800, false), "tucked", "800 with tools");
assert.equal(at(1280, true), "tucked", "1280 with the left sidebar open (shell 992)");
assert.equal(at(720, false), "narrow", "a phone: one tile at a time");
// Wide enough: side by side, as the old sidebar was.
sb.state.tileRoot = oneTool;
assert.equal(at(1600, true), "wide", "1600: tiles side by side");
assert.equal(at(1280, false), "wide", "1280 with the left sidebar closed (shell 1280)");
// A chat-only grid keeps its own rule (720 px window, 640 px grid).
sb.state.tileRoot = twoChats;
assert.equal(at(844, false), "wide", "two chats at 844 still tile");
assert.equal(at(800, false), "wide");
assert.equal(at(720, false), "narrow");
assert.equal(at(927, true), "narrow", "a 639 px grid");
// A tool tile that would squeeze a chat under 380 px: the tools tuck away.
sb.state.tileRoot = split("s", "horizontal", 0.25, chat("c"), tool("f", "files"));
assert.equal(at(1600, true), "tucked", "chat 0.25 x 1306 = 326 px");
sb.state.tileRoot = split("s", "horizontal", 0.3, chat("c"), tool("f", "files"));
assert.equal(at(1600, true), "wide", "chat 392 px");
sb.state.tileRoot = split("s", "horizontal", 1 - 926 / 1306, chat("c"), tool("f", "files"));
assert.equal(at(1600, true), "wide", "a chat of exactly 380 px (a migrated clamp) holds");
sb.state.tileRoot = split("s", "horizontal", 379.8 / 1306, chat("c"), tool("f", "files"));
assert.equal(at(1600, true), "wide", "rounding under 380 by a fraction of a pixel holds");
sb.state.tileRoot = split("s", "horizontal", 379 / 1306, chat("c"), tool("f", "files"));
assert.equal(at(1600, true), "tucked", "a whole pixel under does not");
sb.state.tileRoot = split("o", "horizontal", 0.6, twoChats, tool("f", "files"));
assert.equal(at(1600, true), "wide", "two chats of 389 px beside Files");
assert.equal(at(1500, false), "wide", "two chats of 448 px");
assert.equal(at(1500, true), "tucked", "two chats of 362 px beside Files");
// Three chats and Files at 1600 with the left sidebar open (346 px each):
// the tools tuck away and the three chats stay side by side.
const threeChats = split("c3", "horizontal", 1 / 3, chat("a"), split("c4", "horizontal", 0.5, chat("b"), chat("e")));
sb.state.tileRoot = split("o", "horizontal", 0.8, threeChats, tool("f", "files"));
assert.equal(at(1600, true), "tucked");
// Chats as narrow without the tools are no reason: a tool below a chat takes
// no width from any chat.
sb.state.tileRoot = split("c3", "horizontal", 1 / 3, chat("a"), split("c4", "horizontal", 0.5, chat("b"), split("v", "vertical", 0.5, chat("e"), tool("f", "files"))));
assert.equal(at(1100, false), "wide", "three chats of 364 px with Files below one");
// Only tool tiles: no chat to tuck them beside, so one tile at a time.
sb.state.tileRoot = split("s", "horizontal", 0.5, tool("f", "files"), tool("x", "terminal"));
assert.equal(at(1600, true), "wide");
assert.equal(at(1000, true), "narrow");
// The left sidebar's width animation: the answer is the settled one at once.
sb.state.tileRoot = split("o", "horizontal", 0.5, twoChats, tool("f", "files"));
assert.equal(at(1600, false), "wide", "closed: two chats of 396 px");
assert.equal(at(1600, true), "tucked", "open: two chats of 324 px");

// Dragging, every tile side by side: a split beside tool tiles stops where a
// chat would go under 380.
at(1600, true); // grid 1312 px
run("setupChatTileResizers()");
const splitEl = { isConnected: true, dataset: { splitDir: "horizontal" }, classList: { contains: (c) => c === "chat-tile-split" },
  getBoundingClientRect: () => ({ left: 0, top: 0, width: 1312, height: 800 }),
  children: [{ classList: { contains: (c) => c === "branch-a" }, style: {} }, {}, { classList: { contains: (c) => c === "branch-b" }, style: {} }] };
const handle = { dataset: { resizerSplitId: "s" }, parentElement: splitEl, classList: { add() {}, remove() {} }, setPointerCapture() {}, releasePointerCapture() {} };
handle.closest = () => handle;
sb.state.tileRoot = split("s", "horizontal", 0.5, chat("c"), tool("f", "files"));
at(1600, true);
fire("main", "pointerdown", { target: handle, pointerId: 1, preventDefault() {} });
const drag = (x) => { fire("window", "pointermove", { clientX: x, clientY: 0 }); return run("findTileSplitById(state.tileRoot, '" + handle.dataset.resizerSplitId + "')").ratio; };
const r1 = drag(500); // chat ~497 px
assert.ok(Math.abs(r1 - (500 - 3) / 1306) < 1e-9, String(r1));
const r2 = drag(300); // chat ~297 px: refused
assert.equal(r2, r1, "the drag stops before the chat goes under 380 px");
const r3 = drag(390); // back over the line
assert.ok(Math.abs(r3 - (390 - 3) / 1306) < 1e-9, "a drag over the line is taken: " + r3);
syncs = 0;
fire("window", "pointerup", {});
assert.equal(syncs, 1, "the mode is asked again when a drag ends");
assert.equal(sb.state.tileMode, "wide");
// Without a tool tile the drag goes as far as the ratio clamp allows.
sb.state.tileRoot = split("s", "horizontal", 0.5, chat("c"), chat("d"));
at(1600, true);
fire("main", "pointerdown", { target: handle, pointerId: 1, preventDefault() {} });
assert.ok(Math.abs(drag(300) - (300 - 3) / 1306) < 1e-9, "two chats: free");
fire("window", "pointerup", {});
// The tools tucked away: a split between chats moves freely, even where the
// tools would fit again; the mode is asked again when the drag ends.
sb.state.tileRoot = split("o", "horizontal", 0.9, split("s", "horizontal", 0.2, chat("c"), chat("d")), tool("f", "files"));
assert.equal(at(1600, false), "tucked", "chat c 285 px beside Files, 317 px without");
fire("main", "pointerdown", { target: handle, pointerId: 1, preventDefault() {} });
assert.ok(Math.abs(drag(300) - (300 - 3) / 1306) < 1e-9, "a chat split moves with the tools tucked away");
assert.ok(Math.abs(drag(656) - (656 - 3) / 1306) < 1e-9, "also where the tools would fit");
assert.equal(sb.state.tileMode, "tucked", "not under the pointer");
fire("window", "pointerup", {});
assert.equal(sb.state.tileMode, "wide", "the tools come back once the drag ends");
// Double-click to 50/50 is refused when it would tuck the tools away.
sb.state.tileRoot = split("s", "horizontal", 0.8, split("cs", "horizontal", 0.5, chat("c"), chat("d")), tool("f", "files"));
at(1600, true);
fire("main", "dblclick", { target: handle });
assert.equal(sb.state.tileRoot.ratio, 0.8, "50/50 would leave each chat 324 px");
sb.state.tileRoot = split("s", "horizontal", 0.8, chat("c"), tool("f", "files"));
fire("main", "dblclick", { target: handle });
assert.equal(sb.state.tileRoot.ratio, 0.5);
// With the tools tucked away it is taken, and the mode asked again.
sb.state.tileRoot = split("o", "horizontal", 0.9, split("s", "horizontal", 0.2, chat("c"), chat("d")), tool("f", "files"));
at(1600, false);
syncs = 0;
fire("main", "dblclick", { target: handle });
assert.equal(sb.state.tileRoot.a.ratio, 0.5);
assert.equal(syncs, 1);
assert.equal(sb.state.tileMode, "wide");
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
