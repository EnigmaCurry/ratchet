package ui

import (
	"os"
	"os/exec"
	"strings"
	"testing"
)

// The grid's three layout modes, from the window's width, the left sidebar's
// settled state and the tree (tileLayoutMode): "narrow" (phones and narrow
// windows) shows one tile at a time; "tucked" (the tools do not fit: only
// where they would push a chat under 380 px that is wider without them, or a
// tool tile would be under 240 px) lays
// the chats out as they would be without the tool tiles and shows one tool in
// their place from the header's switcher; "wide" shows every tile. Every tile
// side by side, dragging (or double-clicking) a split stops before it would
// tuck the tools away; with the tools tucked, the chat splits move as in a
// chat-only grid, and the mode is asked again when the drag ends.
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

// Where every chat keeps 380 px and every tool 240 px the tools show, however
// small the grid (where the old right sidebar was one pane at a time, too).
sb.state.tileRoot = twoTools;
assert.equal(at(976, false), "wide", "976: a chat of 485 px, tools of 239.5 px");
assert.equal(at(975, false), "tucked", "975: tools of 239.25 px, under the tool minimum");
assert.equal(at(844, false), "tucked", "844: a chat of 419 px, but tools of 206 px");
assert.equal(at(1280, true), "wide", "1280 with the left sidebar open (shell 992): 493 px, tools 243 px");
assert.equal(at(720, false), "narrow", "a phone: one tile at a time");
sb.state.tileRoot = oneTool;
assert.equal(at(1600, true), "wide", "1600: tiles side by side");
assert.equal(at(1280, false), "wide", "1280 with the left sidebar closed (shell 1280)");
// One chat (0.7) and Files: side by side once Files has 240 px, from a
// 1093 px window with the left sidebar open and 805 px with it closed; below
// that (down to the smallest grid that tiles) the tools tuck away.
for (let w = 940; w <= 1092; w += 19) assert.equal(at(w, true), "tucked", "open " + w);
for (let w = 1093; w <= 1380; w += 20) assert.equal(at(w, true), "wide", "open " + w);
for (let w = 740; w <= 804; w += 16) assert.equal(at(w, false), "tucked", "closed " + w);
for (let w = 805; w <= 1080; w += 20) assert.equal(at(w, false), "wide", "closed " + w);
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
// Only tool tiles: no chat to squeeze, so side by side wherever the grid
// tiles at all.
sb.state.tileRoot = split("s", "horizontal", 0.5, tool("f", "files"), tool("x", "terminal"));
assert.equal(at(1600, true), "wide");
assert.equal(at(1000, true), "wide");
assert.equal(at(900, true), "narrow", "a 612 px grid");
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
// It stops too where the tool tile would go under 240 px.
const r4 = drag(1060); // Files 249 px
assert.ok(Math.abs(r4 - 1057 / 1306) < 1e-9, String(r4));
assert.equal(drag(1100), r4, "Files would have 209 px: refused");
assert.equal(drag(1075), r4, "Files would have 234 px: refused");
const r5 = drag(1068); // Files 241 px
assert.ok(Math.abs(r5 - 1065 / 1306) < 1e-9, String(r5));
assert.equal(sb.state.tileMode, "wide");
syncs = 0;
fire("window", "pointerup", {});
assert.equal(syncs, 1, "the mode is asked again when a drag ends");
assert.equal(sb.state.tileMode, "wide");
// A split between two tool tiles stops before either goes under 240 px.
sb.state.tileRoot = split("o", "horizontal", 0.4, chat("c"), split("s", "horizontal", 0.5, tool("f", "files"), tool("x", "terminal")));
at(1600, false); // tools 1594 x 0.6 = 953 px less the resizer
assert.equal(sb.state.tileMode, "wide");
fire("main", "pointerdown", { target: handle, pointerId: 1, preventDefault() {} });
assert.ok(Math.abs(drag(700) - 697 / 1306) < 1e-9, "both tools over 240 px");
assert.equal(drag(1100), 697 / 1306, "the terminal would go under 240 px: refused");
fire("window", "pointerup", {});
// Without a tool tile the drag goes as far as the ratio clamp allows.
sb.state.tileRoot = split("s", "horizontal", 0.5, chat("c"), chat("d"));
at(1600, true);
fire("main", "pointerdown", { target: handle, pointerId: 1, preventDefault() {} });
assert.ok(Math.abs(drag(300) - (300 - 3) / 1306) < 1e-9, "two chats: free");
fire("window", "pointerup", {});
// The tools tucked away: a split between chats moves freely, even where the
// tools would fit again; the mode is asked again when the drag ends.
sb.state.tileRoot = split("o", "horizontal", 0.8, split("s", "horizontal", 0.2, chat("c"), chat("d")), tool("f", "files"));
assert.equal(at(1600, false), "tucked", "chat c 254 px beside Files, 318 px without");
fire("main", "pointerdown", { target: handle, pointerId: 1, preventDefault() {} });
assert.ok(Math.abs(drag(300) - (300 - 3) / 1306) < 1e-9, "a chat split moves with the tools tucked away");
assert.ok(Math.abs(drag(656) - (656 - 3) / 1306) < 1e-9, "also where the tools would fit");
assert.equal(sb.state.tileMode, "tucked", "not under the pointer");
fire("window", "pointerup", {});
assert.equal(sb.state.tileMode, "wide", "the tools come back once the drag ends");
// The tools tucked away on a laptop (3 chats + Files, left sidebar open, at
// 1366 and 1440): the chat dividers move as freely as in a chat-only grid,
// across the whole ratio clamp, even where the tools stay tucked on a wider
// window too; the user can drag back, and the switcher shows the tools.
for (const vw of [1366, 1440]) {
  for (const id of ["c3", "c4"]) {
    sb.state.tileRoot = split("o", "horizontal", 0.8, split("c3", "horizontal", 1 / 3, chat("a"), split("c4", "horizontal", 0.5, chat("b"), chat("e"))), tool("f", "files"));
    assert.equal(at(vw, true), "tucked", vw + ": three chats and Files do not fit");
    handle.dataset.resizerSplitId = id;
    fire("main", "pointerdown", { target: handle, pointerId: 1, preventDefault() {} });
    for (const x of [100, 199, 250, 341, 394, 500, 700, 900, 1115, 1200]) {
      const want = Math.min(0.85, Math.max(0.15, (x - 3) / 1306));
      assert.ok(Math.abs(drag(x) - want) < 1e-9, vw + " " + id + " x=" + x + ": as in a chat-only grid");
    }
    assert.equal(sb.state.tileMode, "tucked", "not under the pointer");
    fire("window", "pointerup", {});
  }
}
handle.dataset.resizerSplitId = "s";
assert.equal(run("tileLayoutMode(state.tileRoot, 2560, true)"), "tucked", "a chat dragged to 0.85 of the chats keeps the tools tucked even at 2560: accepted");
// Double-click to 50/50 is refused when it would tuck the tools away.
sb.state.tileRoot = split("s", "horizontal", 0.8, split("cs", "horizontal", 0.5, chat("c"), chat("d")), tool("f", "files"));
at(1600, true);
fire("main", "dblclick", { target: handle });
assert.equal(sb.state.tileRoot.ratio, 0.8, "50/50 would leave each chat 324 px");
sb.state.tileRoot = split("s", "horizontal", 0.8, chat("c"), tool("f", "files"));
fire("main", "dblclick", { target: handle });
assert.equal(sb.state.tileRoot.ratio, 0.5);
// With the tools tucked away it is taken, and the mode asked again.
sb.state.tileRoot = split("o", "horizontal", 0.8, split("s", "horizontal", 0.2, chat("c"), chat("d")), tool("f", "files"));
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
