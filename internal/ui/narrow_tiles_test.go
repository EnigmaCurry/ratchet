package ui

import (
	"os"
	"os/exec"
	"strings"
	"testing"
)

// The narrow tile switcher and Back: on a collapsed grid one tile is shown;
// showing a tool tile pushes one "tile" Back layer (switching tools keeps it
// and drops the last tile's folder steps); Back from a tool returns to the
// chat and Back from the chat leaves; a Files tile's folder steps come first;
// closing the shown tile, focusing a chat or crossing the breakpoint returns
// to the chat; the shown tool tile is the only visible leaf (presence counts no
// chat); and the switcher lists every tile, then "＋" entries for the focused
// chat's Pod.
func TestNarrowTileSwitcherAndBackVM(t *testing.T) {
	appJS, slice := appJSForVM(t)
	for _, want := range []string{
		`case "narrow-show-tile":
      closePaneMenu();
      showNarrowTile(el.dataset.tileId);`,
		`} else if (top === "tile") {
      showNarrowChat({ fromPopstate: true });`,
		`if (narrowShownFilesView() && !stepBackInMobileFiles()) showNarrowChat();`,
		`const tileControl = state.tileCollapsed
    ? collectTileLeaves(state.tileRoot).length
      ? renderTileSwitcher(pod || null)
      : ""
    : pod
      ? renderAddTileButton(pod)
      : "";`,
	} {
		if !strings.Contains(appJS, want) {
			t.Errorf("app.js missing %q", want)
		}
	}
	for _, gone := range []string{"mobileActivePane", "setMobileActivePane", "renderPaneSwitcher"} {
		if strings.Contains(appJS, gone) {
			t.Errorf("app.js still has %q", gone)
		}
	}
	nodeBin := findNodeBinary()
	if nodeBin == "" {
		t.Skip("node binary not available for the narrow tile VM test")
	}
	popBody := slice("const top = mobileBackStack.pop();", "\n  });\n\n  if (!sidebar) return;")
	code := strings.Join([]string{
		tilesScriptForVM(t),
		tileWorkspacesUIStubJS,
		slice("const ESC_MAP =", "function num("),
		slice("const mobileBackStack = [];", "function sidebarCollapsed()"),
		slice("function getVisibleTileLeaves()", "// The focused tile id always names a chat leaf"),
		slice("// The Pod a tool leaf shows now", "// Responsive layout mode sync."),
		slice("function toolTileKindLabel(kind)", "function createToolTileShellEl("),
		slice("function addToolTileKinds()", "const TOOL_TILE_MENU_ICONS"),
		slice("// lastKnown marks", "const SPEAKER_ON_SVG"),
		slice("function focusToolTile(tileId)", "// ---- Narrow windows and phones"),
		slice("// The tool tile a narrow window shows now", "function closeTile(tileId)"),
		slice("// Takes the layout mode for the tree", "// The tree the grid lays out"),
		slice("function syncResponsiveChatTiling()", "function activePodBots(pod)"),
		"function __backPop() {\n" + popBody + "\n}",
	}, "\n")
	script := `
const assert = require("node:assert/strict");
const vm = require("node:vm");
const calls = [];
const hist = { pushes: 0, replaces: 0, goes: [] };
const pods = [
  { id: "p-web", slug: "web", display_name: "Web", vm_status: { tmux_active: true } },
  { id: "p-vault", slug: "vault", locked: true },
];
const bots = [
  { id: "b1", name: "Ada", pod_id: "p-web" },
  { id: "b2", name: "Bob", pod_id: "p-web" },
];
const filesViews = new Map();
let filesSteps = 0;
const sb = {
  queueMicrotask: (fn) => fn(),
  history: {
    pushState: () => { hist.pushes++; },
    replaceState: () => { hist.replaces++; },
    go: (n) => { hist.goes.push(n); },
  },
  location: { href: "http://x/#/bot/b1", hash: "#/bot/b1" },
  document: { hidden: false },
  state: {
    pods, bots, tileMode: "narrow", tileCollapsed: true, narrowTileId: "", focusedToolTileId: "",
    focusedTileId: "c1", selectedBotId: "b1", paneMenuOpen: false,
    unreadCountByBot: new Map(), podPreviewEnabled: false, podPreviewCdpEnabled: false,
    tileRoot: {
      type: "split", id: "s1", dir: "horizontal", ratio: 0.5,
      a: { type: "split", id: "s2", dir: "vertical", ratio: 0.5,
        a: { type: "leaf", id: "c1", botId: "b1", podId: "p-web" },
        b: { type: "leaf", id: "c2", botId: "b2", podId: "p-web" } },
      b: { type: "split", id: "s3", dir: "vertical", ratio: 0.5,
        a: { type: "leaf", id: "t-term", kind: "terminal", podId: "p-web", follow: true },
        b: { type: "split", id: "s4", dir: "horizontal", ratio: 0.5,
          a: { type: "leaf", id: "t-files", kind: "files", podId: "p-web", follow: false },
          b: { type: "leaf", id: "t-files2", kind: "files", podId: "p-web", follow: true } } },
    },
  },
  selectedPod: () => pods[0],
  findBot: (id) => bots.find((b) => b.id === id) || null,
  findParentBot: () => null,
  findPodForBot: () => pods[0],
  isTaskBot: () => false,
  taskTitle: (b) => b.name,
  botLabel: (b) => b.name,
  isPodLocked: (p) => Boolean(p && p.locked),
  isAnyPodPreviewEnabled: () => Boolean(sb.state.podPreviewEnabled || sb.state.podPreviewCdpEnabled),
  getFilesView: (viewId, podId) => {
    const k = viewId + "|" + podId;
    if (!filesViews.has(k)) filesViews.set(k, { viewId, podId });
    return filesViews.get(k);
  },
  stepBackInMobileFiles: () => { if (filesSteps > 0) { filesSteps--; calls.push(["filesStep"]); return true; } return false; },
  renderMain: (o) => calls.push(["renderMain", o && o.scroll]),
  sendPresence: () => calls.push(["presence"]),
  syncTileFocusClasses: () => calls.push(["focusClasses"]),
  renderSidebar: () => {}, renderHeader: () => {}, syncWorkspacePane: () => {},
  syncFollowingToolTiles: () => {}, syncTwaPttArm: () => {},
  ensureVisibleTileThreadsLoaded: async () => {},
  syncFocusedSelectionFromTileTree: () => {
    const l = sb.findTileLeafById(sb.state.tileRoot, sb.state.focusedTileId);
    sb.state.selectedBotId = (l && l.botId) || "";
  },
  persistTileLayout: () => {}, persistSelectedBot: () => {},
  syncBotHash: () => {}, ensureSpeechHistoryLoaded: () => {},
  markBotRead: (id) => { calls.push(["read", id]); sb.state.unreadCountByBot.delete(id); },
  pruneUnfocusedAutoTts: () => {}, getTileElById: () => null,
  getTerminalTileCtrl: () => null, disposeMountedTileEl: (id) => calls.push(["dispose", id]),
  api: (url, o) => { calls.push(["api", url, o && o.method]); return Promise.resolve({}); },
  closeModal: () => {}, isModalOpen: () => false, closeUserMenu: () => {}, closePaneMenu: () => {},
  closeComposerMenus: () => {}, setSidebarCollapsed: () => {}, sidebarCollapsed: () => true,
  __mode: "narrow",
  currentTileLayoutMode: () => sb.__mode,
};
vm.createContext(sb);
vm.runInContext(process.env.SEC_CODE, sb);
const run = (expr) => vm.runInContext(expr, sb);
const stack = () => [...run("mobileBackStack")];
const visible = () => run("getVisibleTileLeaves().map((l) => l.id)").join(",");
// The browser's Back: history pops one entry and the popstate handler runs.
const back = () => run("__backPop()");

// The chat is shown first.
assert.equal(visible(), "c1");
assert.equal(run("narrowShownToolLeaf()"), null);

// Showing a tool tile: one "tile" layer, focus marked, render + presence.
run('showNarrowTile("t-term")');
assert.equal(visible(), "t-term", "the shown tool tile is the one visible leaf");
assert.equal(sb.state.focusedToolTileId, "t-term");
assert.deepEqual(stack(), ["tile"]);
assert.equal(hist.pushes, 1);
assert.ok(calls.some((c) => c[0] === "renderMain") && calls.some((c) => c[0] === "presence"));
assert.deepEqual([...run("getVisibleTileBotIds()")], [], "presence counts no chat while a tool tile is shown");

// Switching to another tool keeps the one layer; its folder steps go.
run('mobileBackStack.push("ws")');
run('showNarrowTile("t-files")');
assert.deepEqual(stack(), ["tile"], "switching tools drops the last tile's folder steps, keeps the tile layer");
assert.deepEqual(hist.goes, [-1], "the dropped folder step leaves history");
assert.equal(hist.pushes, 1, "no second tile layer");
assert.equal(visible(), "t-files");
assert.ok(run("isNarrowShownFilesView(getFilesView('t-files', 'p-web'))"));
assert.ok(!run("isNarrowShownFilesView(getFilesView('t-files2', 'p-web'))"));

// Back through a folder step first, then at the root Back goes on to the chat.
run('mobileBackStack.push("ws")'); filesSteps = 1;
back();
assert.equal(visible(), "t-files", "Back takes a folder step first");
assert.deepEqual(calls.filter((c) => c[0] === "filesStep").length, 1);
assert.deepEqual(stack(), ["tile"]);
run('mobileBackStack.push("ws")');
hist.goes.length = 0;
back();
assert.equal(visible(), "c1", "Back at the folder root returns to the chat");
assert.deepEqual(stack(), [], "and takes the tile layer with it");
assert.deepEqual(hist.goes, [-1], "the tile layer's history entry goes too");
assert.equal(sb.state.focusedToolTileId, "");

// Back from a tool tile returns to the chat; history is not unwound twice.
run('showNarrowTile("t-term")');
hist.goes.length = 0;
back();
assert.equal(visible(), "c1");
assert.deepEqual(stack(), []);
assert.deepEqual(hist.goes, [], "popstate already took the entry");
// Back from the chat: no layer left, so it leaves as before.
calls.length = 0;
back();
assert.equal(visible(), "c1");
assert.equal(calls.filter((c) => c[0] === "renderMain").length, 0);

// Showing the focused chat from the switcher equals Back.
run('showNarrowTile("t-term")');
hist.goes.length = 0;
run('showNarrowTile("c1")');
assert.equal(visible(), "c1");
assert.deepEqual(stack(), []);
assert.deepEqual(hist.goes, [-1]);

// Picking another chat focuses it and leaves the tool.
run('showNarrowTile("t-term")');
run('showNarrowTile("c2")');
assert.equal(sb.state.focusedTileId, "c2");
assert.equal(sb.state.selectedBotId, "b2");
assert.equal(visible(), "c2");
assert.deepEqual(stack(), []);
assert.equal(sb.state.focusedToolTileId, "");

// focusTile on the already-focused chat while a tool is shown re-renders.
run('showNarrowTile("t-term")');
calls.length = 0;
run('focusTile("c2")');
assert.equal(visible(), "c2");
assert.ok(calls.some((c) => c[0] === "renderMain"), "the chat is drawn again");
assert.deepEqual(stack(), []);

// Closing the shown tool tile returns to the chat.
run('showNarrowTile("t-files2")');
run('closeToolTile(findTileLeafById(state.tileRoot, "t-files2"))');
assert.equal(sb.state.narrowTileId, "");
assert.equal(visible(), "c2");
assert.deepEqual(stack(), []);
assert.equal(run('findTileLeafById(state.tileRoot, "t-files2")'), null);

// Crossing the breakpoint resets to the chat and drops the layers.
run('showNarrowTile("t-term")');
run("noteTileCollapsedChange(true, false)");
assert.equal(sb.state.narrowTileId, "");
assert.deepEqual(stack(), []);
sb.state.tileCollapsed = false;
assert.equal(visible(), "c1,c2,t-term,t-files", "a wide grid shows every tile");
run("noteTileCollapsedChange(false, false)");
// A wide window: revealToolTile focuses, no layer.
run('revealToolTile("t-files")');
assert.equal(sb.state.focusedToolTileId, "t-files");
assert.equal(sb.state.narrowTileId, "");
assert.deepEqual(stack(), []);
sb.state.tileCollapsed = true;
sb.state.focusedToolTileId = "";
run('revealToolTile("t-files")');
assert.equal(visible(), "t-files", "a narrow window shows the revealed tile");
assert.deepEqual(stack(), ["tile"]);
run("showNarrowChat()");

// The switcher: chats, tools (numbered per Pod and kind), live dot, adds.
sb.state.tileRoot = {
  type: "split", id: "s1", dir: "horizontal", ratio: 0.5,
  a: { type: "leaf", id: "c1", botId: "b1", podId: "p-web" },
  b: { type: "split", id: "s2", dir: "vertical", ratio: 0.5,
    a: { type: "leaf", id: "t-term", kind: "terminal", podId: "p-web", follow: true },
    b: { type: "split", id: "s3", dir: "vertical", ratio: 0.5,
      a: { type: "leaf", id: "t-f1", kind: "files", podId: "p-web", follow: false },
      b: { type: "leaf", id: "t-f2", kind: "files", podId: "p-web", follow: true } } },
};
sb.state.focusedTileId = "c1";
const attr = (tag, name) => { const m = tag.match(new RegExp(name + '="([^"]*)"')); return m ? m[1] : ""; };
const items = (html) => [...html.matchAll(/<button([^>]*)>([\s\S]*?)<\/button>/g)]
  .map((m) => ({ action: attr(m[1], "data-action"), tile: attr(m[1], "data-tile-id"), kind: attr(m[1], "data-kind"), text: m[2].replace(/<[^>]+>/g, "").trim() }));
let html = run("renderTileSwitcher(state.pods[0])");
let its = items(html);
assert.equal(its[0].action, "toggle-pane-menu");
assert.match(its[0].text, /Chat/, "the trigger names the chat while it is shown");
assert.deepEqual(its.slice(1).map((i) => i.action + ":" + (i.tile || i.kind)),
  ["narrow-show-tile:c1", "narrow-show-tile:t-term", "narrow-show-tile:t-f1", "narrow-show-tile:t-f2", "add-tool-tile:terminal", "add-tool-tile:files"]);
assert.match(its[1].text, /Ada/);
assert.match(its[2].text, /Terminal · Web/);
assert.match(its[3].text, /Files 1 · Web/);
assert.match(its[4].text, /Files 2 · Web/);
assert.match(html, /data-tile-id="t-term"><span>[^<]*<\/span><span class="pane-dot live">/, "a live tmux marks its terminal");
assert.match(html, /data-tile-id="c1"/);
assert.match(html, /class="pane-dropdown-item active" role="menuitem" data-action="narrow-show-tile" data-tile-id="c1"/);
assert.match(html, /role="menu" hidden/);
sb.state.podPreviewEnabled = true;
assert.equal(items(run("renderTileSwitcher(state.pods[0])")).filter((i) => i.action === "add-tool-tile").length, 3, "Preview is offered when on");
sb.state.podPreviewEnabled = false;
run('showNarrowTile("t-f1")');
html = run("renderTileSwitcher(state.pods[0])");
assert.match(items(html)[0].text, /Files/, "the trigger names the shown tool");
assert.match(html, /class="pane-dropdown-item active" role="menuitem" data-action="narrow-show-tile" data-tile-id="t-f1"/);
assert.ok(!/active[^>]*data-tile-id="c1"/.test(html));
assert.equal(items(run("renderTileSwitcher(state.pods[1])")).filter((i) => i.action === "add-tool-tile").length, 0, "a locked Pod offers no tool tiles");
assert.equal(items(run("renderTileSwitcher(null)")).filter((i) => i.action === "add-tool-tile").length, 0);

// A stale narrowTileId (the tile is gone) shows the chat.
sb.state.narrowTileId = "gone";
assert.equal(visible(), "c1");
sb.state.narrowTileId = "";

// The layout mode changing reads each chat that comes into sight, once.
{
  const reads = () => calls.filter((c) => c[0] === "read").map((c) => c[1]);
  const at = (mode) => { sb.__mode = mode; sb.state.tileMode = mode; sb.state.tileCollapsed = mode !== "wide"; };
  const keepRoot = sb.state.tileRoot;
  sb.state.tileRoot = { type: "split", id: "o", dir: "horizontal", ratio: 0.7,
    a: { type: "split", id: "cs", dir: "horizontal", ratio: 0.5,
      a: { type: "leaf", id: "c1", botId: "b1", podId: "p-web" },
      b: { type: "leaf", id: "c2", botId: "b2", podId: "p-web" } },
    b: { type: "leaf", id: "t-term", kind: "terminal", podId: "p-web", follow: true } };
  at("narrow");
  sb.state.narrowTileId = "";
  sb.state.focusedTileId = "c1"; sb.state.selectedBotId = "b1";
  sb.state.unreadCountByBot.set("b1", 1); sb.state.unreadCountByBot.set("b2", 3);
  calls.length = 0;
  sb.__mode = "wide";
  run("syncResponsiveChatTiling()");
  assert.equal(sb.state.tileMode, "wide");
  assert.deepEqual(reads().slice().sort(), ["b1", "b2"], "going wide reads both chats, each once: " + reads());
  // Narrow to tucked: the second chat comes into sight.
  at("narrow");
  sb.state.unreadCountByBot.set("b2", 2);
  calls.length = 0;
  sb.__mode = "tucked";
  run("syncResponsiveChatTiling()");
  assert.deepEqual(reads(), ["b2"], "the tools tucked away: the chat now in sight is read");
  // Tucked to narrow with a tool shown: it stays shown, nothing is read.
  run('showNarrowTile("t-term")');
  sb.state.unreadCountByBot.set("b1", 1);
  calls.length = 0;
  sb.__mode = "narrow";
  run("syncResponsiveChatTiling()");
  assert.equal(sb.state.narrowTileId, "t-term", "a narrower window keeps the tool shown");
  assert.deepEqual(reads(), []);
  // Unchanged mode: nothing happens.
  calls.length = 0;
  run("syncResponsiveChatTiling()");
  assert.deepEqual(calls, []);
  run("showNarrowChat()");
  sb.state.unreadCountByBot.clear();
  at("narrow");
  sb.state.tileRoot = keepRoot;
  calls.length = 0;
}

// The tools tucked away: every chat shows, laid out as without the tools; the
// switcher's trigger says which and how many tool tiles it holds, shows one in
// place of the chats, and Back returns to them.
sb.state.tileMode = "tucked";
const savedRoot = sb.state.tileRoot;
sb.state.tileRoot = {
  type: "split", id: "o", dir: "horizontal", ratio: 0.7,
  a: { type: "split", id: "cs", dir: "horizontal", ratio: 0.5,
    a: { type: "leaf", id: "c1", botId: "b1", podId: "p-web" },
    b: { type: "leaf", id: "c2", botId: "b2", podId: "p-web" } },
  b: { type: "split", id: "ts", dir: "vertical", ratio: 0.5,
    a: { type: "leaf", id: "t-term", kind: "terminal", podId: "p-web", follow: true },
    b: { type: "leaf", id: "t-f1", kind: "files", podId: "p-web", follow: false } },
};
assert.equal(visible(), "c1,c2", "the chats stay side by side");
assert.equal(run("isOneTileShown()"), false);
html = run("renderTileSwitcher(state.pods[0])");
assert.match(items(html)[0].text, /Chats/, "the trigger names the chats");
assert.match(html, /<span class="pane-tool-count" title="2 tool tiles here">[^<]* 2<\/span>/, "and counts the tools behind it");
assert.deepEqual(items(html).slice(1, 5).map((i) => i.tile), ["c1", "c2", "t-term", "t-f1"]);
run('showNarrowTile("t-term")');
assert.equal(visible(), "t-term", "one tool in place of the chats");
assert.equal(run("isOneTileShown()"), true);
assert.deepEqual(stack(), ["tile"]);
html = run("renderTileSwitcher(state.pods[0])");
assert.match(items(html)[0].text, /Terminal/);
assert.ok(!html.includes("pane-tool-count"), "no count while a tool is shown");
back();
assert.equal(visible(), "c1,c2", "Back returns to the chats");
assert.deepEqual(stack(), []);
// One chat: the trigger says Chat.
sb.state.tileRoot = { type: "split", id: "o", dir: "horizontal", ratio: 0.7,
  a: { type: "leaf", id: "c1", botId: "b1", podId: "p-web" },
  b: { type: "leaf", id: "t-f1", kind: "files", podId: "p-web", follow: false } };
html = run("renderTileSwitcher(state.pods[0])");
assert.match(items(html)[0].text, /^💬\s*Chat\s*📁\s*▾$/u, items(html)[0].text);
sb.state.tileMode = "narrow";
assert.ok(!run("renderTileSwitcher(state.pods[0])").includes("pane-tool-count"), "no count on a narrow window");
sb.state.tileRoot = savedRoot;

// Unread: while a tool tile covers the chat, its replies count unread (the
// chat is not in sight); the chat shown again by any route reads them.
const reads = () => calls.filter((c) => c[0] === "read").map((c) => c[1]);
const unreadWhileTool = (tile = "t-term") => {
  run('showNarrowTile("' + tile + '")');
  assert.equal(run('isBotVisibleInTiles("b1")'), false, "a covered chat is not in sight");
  sb.state.unreadCountByBot.set("b1", 2);
  calls.length = 0;
};
sb.state.tileCollapsed = true;
sb.state.focusedTileId = "c1"; sb.state.selectedBotId = "b1";
// 1. Back.
unreadWhileTool();
back();
assert.equal(visible(), "c1");
assert.deepEqual(reads(), ["b1"], "Back reads the chat");
assert.equal(sb.state.unreadCountByBot.has("b1"), false);
// 2. The switcher's chat entry.
unreadWhileTool();
run('showNarrowTile("c1")');
assert.deepEqual(reads(), ["b1"], "the switcher's chat entry reads it");
// 3. The window going wide.
unreadWhileTool();
sb.state.tileCollapsed = false;
run("noteTileCollapsedChange(true, false)");
assert.deepEqual(reads(), ["b1"], "crossing to wide reads it");
sb.state.tileCollapsed = true;
// 4. Picking the bot (focusTile on its chat).
unreadWhileTool();
run('focusTile("c1")');
assert.ok(reads().includes("b1"), "picking the bot reads it");
// Showing a tool reads nothing; a hidden tab reads nothing on Back.
unreadWhileTool();
assert.deepEqual(reads(), []);
sb.document.hidden = true;
back();
assert.deepEqual(reads(), [], "a hidden tab leaves it unread");
assert.equal(sb.state.unreadCountByBot.get("b1"), 2);
sb.document.hidden = false;
// The chat already in sight with nothing unread: no extra reads.
calls.length = 0;
run("showNarrowChat()");
assert.deepEqual(reads(), []);
console.log("ok");
`
	cmd := exec.Command(nodeBin, "-e", script)
	cmd.Env = append(os.Environ(), "SEC_CODE="+code)
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("narrow tile VM test failed: %v\n%s", err, out)
	}
	if !strings.Contains(string(out), "ok") {
		t.Fatalf("unexpected output: %s", out)
	}
}
