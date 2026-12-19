package ui

import (
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"regexp"
	"strings"
	"testing"
)

// The page header carries nothing bound to one bot on desktop; every chat tile
// has its own title bar (even when it is the only tile) whose ■ Stop and ⋯ act
// on that tile's own bot. On narrow windows and phones the one visible tile's
// title bar is hidden and the header carries that focused tile's controls.
// Close/Reopen of a task lives in the task's ⋯ menu.
func TestHeaderAndChatTileTitleBarsVM(t *testing.T) {
	h := Handler()
	req := httptest.NewRequest(http.MethodGet, "/app.js", nil)
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /app.js: status = %d", rec.Code)
	}
	appJS := rec.Body.String()
	if strings.Contains(appJS, "function renderThreadHead(") {
		t.Error("app.js: the unused renderThreadHead must stay deleted")
	}

	nodeBin := findNodeBinary()
	if nodeBin == "" {
		t.Skip("node binary not available for header/title bar VM test")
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
	code := strings.Join([]string{
		slice("const ESC_MAP =", "function num("),
		slice("function isTaskBot(b)", "function nestedTasks("),
		slice("function taskTitle(t)", "function selectedBot()"),
		slice("function renderHeader()", "const mobileBackStack"),
		slice("function openTaskMenu(", "// Right-click (or long-press)"),
		slice("function renderStatePill(s, bot)", "function pauseBanner("),
		slice("function chatTitleTooltip(", "function createTileShellEl("),
		slice("function updateTileHeadEl(", "function updateGlobalAutoLockBannerSlot("),
		slice("function toolTileKindLabel(kind)", "function createToolTileShellEl("),
		slice("function addToolTileKinds()", "function openAddTileMenu("),
		slice("// The tool tile a narrow window shows now", "// Shows a tile on a narrow window"),
		slice("const TOOL_TILE_SWITCHER_ICONS", "// Removes a tool tile from the grid"),
	}, "\n")

	script := `
const assert = require("node:assert/strict");
const vm = require("node:vm");
const pods = [
  { id: "p-web", slug: "webapp", display_name: "webapp" },
  { id: "p-vault", slug: "vault", locked: true, encrypted: true },
];
const bots = [
  { id: "b-coder", pod_id: "p-web", display_name: "coder", description: "Writes code" },
  { id: "b-idle", pod_id: "p-web", display_name: "idler" },
  { id: "t-1", kind: "task", parent_bot_id: "b-coder", pod_id: "p-web", task_title: "Fix login", task_status: "open", task_description: "lands on /login" },
  { id: "t-2", kind: "task", parent_bot_id: "b-coder", pod_id: "p-web", task_title: "Bump deps", task_status: "closed" },
  { id: "b-keeper", pod_id: "p-vault", display_name: "keeper" },
];
const states = { "b-coder": "thinking", "t-1": "running_tool", "b-keeper": "thinking" };
const header = { innerHTML: "" };
const ctx = { menu: "" };
const sb = {
  state: { me: { username: "u" }, sse: "open", selectedBotId: null, pods, tileRoot: null, narrowTileId: "", get tileCollapsed() { return sb.__narrow; } },
  POD_LOCKED_EMOJI: "L",
  botToolDotHTML: () => "",
  chatTextScale: 1,
  __narrow: false,
  __leaves: [],
  $: (sel) => (sel === "#header" ? header : null),
  displayNameForMe: () => "u",
  isAdmin: () => true,
  unreadErrorCount: () => 2,
  sidebarCollapsed: () => true,
  selectedBot: () => bots.find((b) => b.id === sb.state.selectedBotId) || null,
  selectedPod: () => { const b = sb.selectedBot(); return b ? pods.find((p) => p.id === b.pod_id) : null; },
  findBot: (id) => bots.find((b) => b.id === id) || null,
  findPodForBot: (id) => { const b = bots.find((x) => x.id === id); return b ? pods.find((p) => p.id === b.pod_id) || null : null; },
  findParentBot: (id) => { const b = bots.find((x) => x.id === id); return b && b.parent_bot_id ? bots.find((x) => x.id === b.parent_bot_id) : null; },
  isPodLocked: (p) => Boolean(p && p.locked),
  botStateOf: (b) => ({ state: states[b.id] || "sleeping" }),
  isBotActive: (b) => Boolean(states[b.id]),
  isNarrowWorkspace: () => sb.__narrow,
  workspaceBreakpoint: () => (sb.__narrow ? "phone" : "wide"),
  collectTileLeaves: () => sb.__leaves,
  getVisibleTileLeaves: () => (sb.__narrow ? sb.__leaves.slice(0, 1) : sb.__leaves),
  findTileLeafById: (_r, id) => sb.__leaves.find((l) => l.id === id) || null,
  isToolTileLeaf: (l) => Boolean(l && l.kind),
  toolTilePodId: (l) => l.podId || "",
  activeWorkspaceView: () => "hidden",
  getVisibleWsTools: () => [],
  isAnyPodPreviewEnabled: () => false,
  allThreads: () => [{ active_schedule_count: 1 }],
  peekIsPrimaryAudioTab: () => true,
  updateTtsSpeakingPill: () => {},
  contextMenuItemHTML: (label, action, o) => "[" + action + " " + ((o && o.extra) || "") + "]",
  openContextMenu: (trigger, items) => { ctx.menu = items; },
};
vm.createContext(sb);
vm.runInContext(process.env.SEC_CODE, sb);

const tiles = new Map();
const tileEl = (leafId) => {
  if (!tiles.has(leafId)) {
    const head = { hidden: true, innerHTML: "", dataset: {}, draggable: true };
    tiles.set(leafId, { head, querySelector: (s) => (s === ".chat-tile-head" ? head : null) });
  }
  return tiles.get(leafId);
};
sb.getTileElById = (id) => tileEl(id);
sb.findTileLeafByBotId = (_root, botId) => sb.__leaves.find((l) => l.botId === botId) || null;
sb.resolveLeafBotAndPod = (leaf) => { const bot = sb.findBot(leaf.botId); return { bot, pod: bot ? sb.findPodForBot(bot.id) : null }; };
const setLeaves = (...ids) => { sb.__leaves = ids.map((id, i) => ({ id: "L" + i, botId: id })); };
const headFor = (leafIdx) => {
  const leaf = sb.__leaves[leafIdx];
  const el = tileEl(leaf.id);
  sb.__a = [el, leaf, sb.findBot(leaf.botId), sb.findPodForBot(leaf.botId)];
  vm.runInContext("updateTileHeadEl(...__a)", sb);
  return el.head;
};
const renderHeader = () => { vm.runInContext("renderHeader()", sb); return header.innerHTML; };
const tag = (html, re) => { const m = html.match(re); return m ? m[0] : null; };

// 1. Desktop: whatever is selected, the header carries nothing bound to one bot.
for (const sel of ["b-coder", "b-idle", "t-1", "t-2", "b-keeper", null]) {
  sb.state.selectedBotId = sel;
  setLeaves(sel || "b-idle");
  const html = renderHeader();
  for (const banned of ["data-bot-id", "data-task-id", 'data-action="stop"', "bot-menu", "task-menu", "task-close", "task-reopen", "header-bot-title", "thread-state-pill"]) {
    assert.ok(!html.includes(banned), sel + ": desktop header must not contain " + banned);
  }
  assert.ok(html.includes('data-action="toggle-user-menu"'), "user menu stays");
  assert.ok(html.includes('id="header-error-badge"'), "errors badge stays");
  assert.ok(html.includes('id="header-schedules-badge"'), "schedules badge stays");
  if (sel) {
    // "＋ Tile" for the focused chat's Pod (the locked vault's too: its menu asks to unlock).
    const pid = sel === "b-keeper" ? "p-vault" : "p-web";
    const add = tag(html, /<button[^>]*data-action="open-add-tile-menu"[^>]*>/);
    assert.ok(add && add.includes('data-pod-id="' + pid + '"'), sel + ": ＋ Tile for the focused chat's Pod");
    assert.ok(add.includes("Terminal or Files tile"), add);
  }
  assert.ok(!html.includes("set-workspace-view"), "no sidebar pill in the header");
}

// 2. A single tile renders its own title bar, with its own controls and no ×.
sb.state.selectedBotId = "b-coder";
setLeaves("b-coder");
let head = headFor(0);
assert.equal(head.hidden, false, "single tile: title bar shown");
assert.ok(head.innerHTML.includes(">coder<"), "single tile: bot name");
assert.ok(head.innerHTML.includes("Thinking"), "single tile: state pill");
assert.ok(/title="coder\nWrites code"/.test(head.innerHTML), "description is the name's tooltip");
assert.ok(tag(head.innerHTML, /<button[^>]*data-action="stop"[^>]*>/).includes('data-bot-id="b-coder"'));
assert.ok(tag(head.innerHTML, /<button[^>]*data-action="bot-menu"[^>]*>/).includes('aria-label="Bot menu (coder)"'));
assert.ok(!head.innerHTML.includes("close-tile"), "single tile: no × (the last tile cannot close)");
assert.equal(head.dataset.tileDragBotId, "b-coder");

// 3. Several tiles: each title bar's Stop and ⋯ carry its own bot id, whichever has focus.
sb.state.selectedBotId = "b-idle";
setLeaves("b-coder", "t-1", "b-idle", "b-keeper", "t-2");
const heads = sb.__leaves.map((_, i) => headFor(i).innerHTML);
const stops = heads.map((h) => [...h.matchAll(/data-action="stop" data-bot-id="([^"]+)"/g)].map((m) => m[1]));
assert.deepEqual(stops, [["b-coder"], ["t-1"], [], [], []], "Stop only on working, unlocked tiles, each its own bot");
assert.ok(heads[0].includes('data-action="bot-menu" data-bot-id="b-coder"'));
assert.ok(heads[1].includes('data-action="task-menu" data-task-id="t-1"'));
assert.ok(heads[1].includes('data-action="select-bot" data-bot-id="b-coder"'), "task tile: parent opens");
assert.ok(heads[2].includes('data-action="bot-menu" data-bot-id="b-idle"'));
assert.ok(heads[3].includes("Locked") && heads[3].includes('data-action="bot-menu" data-bot-id="b-keeper"'), "locked Pod: lock, name, ⋯, no Stop");
assert.ok(heads[4].includes("Closed") && heads[4].includes('data-action="task-menu" data-task-id="t-2"'));
for (const [i, h] of heads.entries()) assert.ok(h.includes('data-action="close-tile" data-tile-id="L' + i + '"'), "× on every tile when several");
for (const [i] of heads.entries()) assert.equal(tileEl("L" + i).head.hidden, false);

// 4. Close/Reopen is in the task's ⋯ menu.
const menuFor = (id) => { vm.runInContext("openTaskMenu", sb)({ dataset: { taskId: id } }); return ctx.menu; };
assert.ok(menuFor("t-1").includes('[task-close data-task-id="t-1"]'));
assert.ok(menuFor("t-2").includes('[task-reopen data-task-id="t-2"]'));

// 5. Narrow: the header carries the focused tile's controls; its title bar is hidden.
sb.__narrow = true;
sb.state.selectedBotId = "b-coder";
setLeaves("b-coder", "t-1");
let html = renderHeader();
assert.ok(html.includes("header-bot-title") && html.includes(">coder<"), "narrow: focused title");
assert.deepEqual([...html.matchAll(/data-action="stop" data-bot-id="([^"]+)"/g)].map((m) => m[1]), ["b-coder"]);
assert.ok(html.includes('data-action="bot-menu" data-bot-id="b-coder"'));
assert.ok(html.includes('data-action="toggle-pane-menu"'), "narrow: the tile switcher");
assert.deepEqual([...html.matchAll(/data-action="narrow-show-tile" data-tile-id="([^"]+)"/g)].map((m) => m[1]), ["L0", "L1"], "narrow: every tile listed");
assert.ok(html.includes('data-action="add-tool-tile" data-kind="terminal" data-pod-id="p-web"'), "narrow: ＋ entries for the focused chat's Pod");
assert.ok(!html.includes("open-add-tile-menu"), "narrow: no separate ＋ Tile button");
head = headFor(0);
assert.equal(head.hidden, true, "narrow: tile title bar hidden");
assert.equal(head.innerHTML, "");
sb.state.selectedBotId = "t-1";
html = renderHeader();
assert.ok(html.includes('data-action="task-menu" data-task-id="t-1"'));
assert.ok(html.includes('data-action="stop" data-bot-id="t-1"'));
assert.ok(!html.includes("task-close") && !html.includes("task-reopen"), "Close/Reopen moved into the ⋯ menu");
sb.state.selectedBotId = "b-idle";
html = renderHeader();
assert.ok(!html.includes('data-action="stop"'), "idle: no Stop");
assert.ok(html.includes('data-action="bot-menu" data-bot-id="b-idle"'));
sb.state.selectedBotId = "b-keeper";
html = renderHeader();
assert.ok(html.includes('aria-label="Locked"') && !html.includes('data-action="stop"'), "locked Pod: lock, no Stop");

// 6. Crossing the narrow breakpoint refreshes every visible tile's title bar.
tiles.clear();
sb.__narrow = false;
setLeaves("b-coder", "b-idle");
sb.state.selectedBotId = "b-coder";
vm.runInContext("updateThreadHead(selectedBot())", sb);
assert.equal(tileEl("L1").head.hidden, false, "wide: unfocused tile's title bar shown too");
sb.__narrow = true;
vm.runInContext("updateThreadHead(selectedBot())", sb);
assert.equal(tileEl("L0").head.hidden, true, "narrow: focused tile's title bar hidden");
sb.__narrow = false;
vm.runInContext("updateThreadHead(selectedBot())", sb);
assert.equal(tileEl("L0").head.hidden, false);
assert.equal(tileEl("L1").head.hidden, false);
console.log("ok");
`
	cmd := exec.Command(nodeBin, "-e", script)
	cmd.Env = append(os.Environ(), "SEC_CODE="+code)
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("header/title bar VM test failed: %v\n%s", err, out)
	}
	if !strings.Contains(string(out), "ok") {
		t.Fatalf("unexpected output: %s", out)
	}
}

// Live events refresh the title bars of the tiles they affect, focused or not:
// bot_state (Stop appears and goes), a rename (the bot's own tile and the
// "Parent › Task" title of its tasks' tiles), a task closed or reopened, and a
// Pod locking (reconcile). Also: the crowded-header levels and the user-menu
// fallbacks for the badges, and a CSS guard for selector lists cut short.
func TestTileTitleBarsLiveRefreshVM(t *testing.T) {
	h := Handler()
	get := func(path string) string {
		t.Helper()
		req := httptest.NewRequest(http.MethodGet, path, nil)
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		if rec.Code != http.StatusOK {
			t.Fatalf("GET %s: status = %d", path, rec.Code)
		}
		return rec.Body.String()
	}
	appJS := get("/app.js")
	css := get("/styles.css")

	// F1 guard: the zero-flicker rule survives, and no selector list ends in a
	// comma followed by a blank line or a comment (a deleted last selector).
	if !strings.Contains(css, "body.ws-pane-open:not(.ws-narrow) .header .ws-view-pill { display: none; }") {
		t.Error("styles.css: the header tool pill must hide while the right pane is open")
	}
	lines := strings.Split(css, "\n")
	for i := 0; i+1 < len(lines); i++ {
		cur := strings.TrimSpace(lines[i])
		next := strings.TrimSpace(lines[i+1])
		if strings.HasSuffix(cur, ",") && (next == "" || strings.HasPrefix(next, "/*")) {
			t.Errorf("styles.css:%d: selector list %q ends in a comma before %q", i+1, cur, next)
		}
	}
	for _, want := range []string{".header-tight-1 .pane-label", ".header-tight-2 .header-error-btn", ".header-tight-2 .header-schedules-btn", ".header-tight-2 .user-menu-alert"} {
		if !strings.Contains(css, want) {
			t.Errorf("styles.css missing %q", want)
		}
	}
	// At level 2 the user button may shrink, but keeps a floor wide enough to
	// show a few letters of the name beside the dot and the caret.
	if !regexp.MustCompile(`\.header-tight-2 \.user-menu-wrap \{[^}]*min-width: calc\(2\.5em \+ 52px\)`).MatchString(css) {
		t.Error("styles.css: the user name needs a min-width floor at header-tight-2")
	}
	if !regexp.MustCompile(`(?m)^\.user-email-btn \{[^}]*min-width: 0;`).MatchString(css) {
		t.Error("styles.css: the user button must be able to shrink below its name (min-width: 0)")
	}

	// The user menu's Active Schedules item closes the menu before the modal
	// opens (Escape and Android Back must reach the modal, not a hidden menu).
	if !strings.Contains(appJS, `case "user-menu-active-schedules":
      closeUserMenu();
      void openActiveSchedulesModal();`) {
		t.Error(`app.js: "user-menu-active-schedules" must close the user menu, then open Active Schedules`)
	}

	nodeBin := findNodeBinary()
	if nodeBin == "" {
		t.Skip("node binary not available for title bar live refresh VM test")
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
	code := strings.Join([]string{
		slice("const ESC_MAP =", "function num("),
		slice("function isTaskBot(b)", "function nestedTasks("),
		slice("function taskTitle(t)", "function selectedBot()"),
		slice("function renderHeader()", "const mobileBackStack"),
		slice("function taskMetadataFromRecord(", "// Merge a task metadata edit"),
		slice("function renderStatePill(s, bot)", "function pauseBanner("),
		slice("function chatTitleTooltip(", "function createTileShellEl("),
		slice("function updateTileHeadEl(", "function updateTileBanner("),
		slice("function reconcileMountedTileEl(", "function renderMain("),
		slice("function handleBotState(ev)", "function handleBotCreated("),
		slice("function handleBotUpdated(ev)", "function handleBotDeleted("),
		slice("// The tool tile a narrow window shows now", "// Shows a tile on a narrow window"),
		slice("const TOOL_TILE_SWITCHER_ICONS", "// Removes a tool tile from the grid"),
	}, "\n")

	script := `
const assert = require("node:assert/strict");
const vm = require("node:vm");
const pods = [
  { id: "p-web", slug: "webapp", display_name: "webapp" },
  { id: "p-sec", slug: "sec", encrypted: true, vm_status: { state: "active" } },
];
const bots = [
  { id: "b-coder", pod_id: "p-web", display_name: "coder" },
  { id: "b-other", pod_id: "p-web", display_name: "other" },
  { id: "t-1", kind: "task", parent_bot_id: "b-coder", pod_id: "p-web", task_title: "Fix login", task_status: "open" },
  { id: "b-sec", pod_id: "p-sec", display_name: "secret" },
];
const states = {};
const header = { innerHTML: "" };
const sb = {
  state: { me: { username: "u" }, sse: "open", selectedBotId: "b-other", pods, tileRoot: null, focusedTileId: "L1", narrowTileId: "", tileCollapsed: false, userMenuOpen: false },
  POD_LOCKED_EMOJI: "L", botToolDotHTML: () => "", chatTextScale: 1, __leaves: [], __errs: 0, __scheds: 0,
  $: (sel) => (sel === "#header" ? header : null),
  displayNameForMe: () => "u", isAdmin: () => true, unreadErrorCount: () => sb.__errs, sidebarCollapsed: () => true,
  selectedBot: () => bots.find((b) => b.id === sb.state.selectedBotId) || null,
  selectedPod: () => { const b = sb.selectedBot(); return b ? pods.find((p) => p.id === b.pod_id) : null; },
  findBot: (id) => bots.find((b) => b.id === id) || null,
  findPodForBot: (id) => { const b = bots.find((x) => x.id === id); return b ? pods.find((p) => p.id === b.pod_id) || null : null; },
  findParentBot: (id) => { const b = bots.find((x) => x.id === id); return b && b.parent_bot_id ? bots.find((x) => x.id === b.parent_bot_id) : null; },
  isPodLocked: (p) => Boolean(p && p.encrypted && p.vm_status && p.vm_status.state === "locked"),
  botStateOf: (b) => ({ state: states[b.id] || "sleeping" }),
  isBotActive: (b) => Boolean(states[b.id] && states[b.id] !== "sleeping"),
  applyBotState: (id, s) => { states[id] = s || "sleeping"; },
  touchBotActivity: () => {}, renderSidebar: () => {}, updateTileBanner: () => {}, updateTileTimeline: () => {},
  updateComposerSettingsMenu: () => {}, mountComposer: () => {}, deselectArchivedOrRemovedBot: () => {},
  deselectChildTaskIfParentArchived: () => {}, refreshOpenPodBotsPane: () => {},
  isNarrowWorkspace: () => false, workspaceBreakpoint: () => "wide",
  collectTileLeaves: () => sb.__leaves, getVisibleTileLeaves: () => sb.__leaves,
  findTileLeafById: (_r, id) => sb.__leaves.find((l) => l.id === id) || null,
  isToolTileLeaf: (l) => Boolean(l && l.kind && l.kind !== "chat"),
  activeWorkspaceView: () => "shown", getVisibleWsTools: () => [], isAnyPodPreviewEnabled: () => false,
  allThreads: () => [{ active_schedule_count: sb.__scheds }], peekIsPrimaryAudioTab: () => true, updateTtsSpeakingPill: () => {},
};
const tiles = new Map();
const tileEl = (id) => {
  if (!tiles.has(id)) {
    const head = { hidden: true, innerHTML: "", dataset: {}, draggable: true };
    const cls = new Set();
    tiles.set(id, { head, dataset: { tileId: id }, classList: { toggle: (c, on) => (on ? cls.add(c) : cls.delete(c)) },
      querySelector: (s) => (s === ".chat-tile-head" ? head : null) });
  }
  return tiles.get(id);
};
sb.getTileElById = (id) => tileEl(id);
sb.findTileElForBot = (botId) => { const l = sb.__leaves.find((x) => x.botId === botId); return l ? tileEl(l.id) : null; };
sb.resolveLeafBotAndPod = (leaf) => { const bot = sb.findBot(leaf.botId); return { bot, pod: bot ? sb.findPodForBot(bot.id) : null }; };
vm.createContext(sb);
vm.runInContext(process.env.SEC_CODE, sb);
sb.__leaves = [{ id: "L0", botId: "b-coder" }, { id: "L1", botId: "b-other" }, { id: "L2", botId: "t-1" }, { id: "L3", botId: "b-sec" }];
const head = (id) => tileEl(id).head.innerHTML;
const ev = (name, e) => { sb.__e = e; vm.runInContext(name + "(__e)", sb); };

// bot_state on an unfocused tile: its own Stop appears, then goes.
ev("handleBotState", { bot_id: "b-coder", payload: { state: "thinking" } });
assert.ok(head("L0").includes('data-action="stop" data-bot-id="b-coder"'), "bot_state: unfocused tile gets its Stop");
assert.ok(head("L0").includes("Thinking"));
ev("handleBotState", { bot_id: "b-coder", payload: { state: "sleeping" } });
assert.ok(!head("L0").includes('data-action="stop"'), "bot_state: Stop goes when idle");
ev("handleBotState", { bot_id: "t-1", payload: { state: "running_tool" } });
assert.ok(head("L2").includes('data-action="stop" data-bot-id="t-1"'), "bot_state: task tile's Stop is the task's");

// Rename of the parent: its own tile and its task's "Parent › Task" title.
tiles.get("L2").head.innerHTML = "";
ev("handleBotUpdated", { bot_id: "b-coder", payload: { display_name: "Builder" } });
assert.ok(head("L0").includes(">Builder<"), "rename: own tile");
assert.ok(head("L2").includes(">Builder<") && head("L2").includes(">Fix login<"), "rename: the task tile's parent name follows");

// Task closed, then reopened.
ev("handleBotUpdated", { bot_id: "t-1", payload: { kind: "task", task_status: "closed", task_title: "Fix login" } });
assert.ok(head("L2").includes("Closed"), "task closed: pill");
ev("handleBotUpdated", { bot_id: "t-1", payload: { kind: "task", task_status: "open", task_title: "Fix login" } });
assert.ok(!head("L2").includes("Closed"), "task reopened");

// Pod locks: reconcile shows the lock and drops Stop on that tile.
ev("handleBotState", { bot_id: "b-sec", payload: { state: "thinking" } });
assert.ok(head("L3").includes('data-action="stop" data-bot-id="b-sec"'));
pods[1].vm_status = { state: "locked" };
sb.__leaf = sb.__leaves[3];
vm.runInContext("reconcileMountedTileEl(getTileElById('L3'), __leaf, true, {})", sb);
assert.ok(head("L3").includes("Locked") && !head("L3").includes('data-action="stop"'), "locked Pod: tile title bar shows the lock, no Stop");

// Labels name their chat.
assert.ok(head("L0").includes('aria-label="Bot menu (Builder)"'));
assert.ok(head("L2").includes('aria-label="Task menu (Fix login)"'));
ev("handleBotState", { bot_id: "b-coder", payload: { state: "thinking" } });
assert.ok(head("L0").includes('aria-label="Stop Builder"'));

// Badges' fallbacks for a crowded header: user-menu dot and Active Schedules item,
// present only for non-zero counts; the item has its own action that closes the menu.
const popover = () => header.innerHTML.split('id="user-menu-popover"')[1];
sb.__errs = 2; sb.__scheds = 3;
vm.runInContext("renderHeader()", sb);
assert.ok(header.innerHTML.includes('class="user-menu-alert" role="img" aria-label="2 unread system errors, 3 active schedules"'));
assert.ok(/data-action="user-menu-active-schedules"[^]*Active Schedules/.test(popover()), "user menu reaches Active Schedules");
assert.ok(popover().includes('data-action="open-logs"'), "user menu reaches Logs");
assert.ok(header.innerHTML.split('id="user-menu-popover"')[0].includes('data-action="open-active-schedules"'), "the schedules badge keeps its own action");
sb.__errs = 0; sb.__scheds = 0;
vm.runInContext("renderHeader()", sb);
assert.ok(!header.innerHTML.includes("user-menu-alert"), "no dot at zero counts");
assert.ok(!header.innerHTML.includes("Active Schedules"), "no Active Schedules item at zero schedules");
sb.__errs = 0; sb.__scheds = 2;
vm.runInContext("renderHeader()", sb);
assert.ok(header.innerHTML.includes('aria-label="2 active schedules"'));
assert.ok(header.innerHTML.includes("Active Schedules"));

// The status dot names the state (the pill may be hidden).
assert.ok(head("L0").includes('aria-label="State: Thinking…"'), "tile dot names its state");

// Level choice, as a function of what each level measures (pure, no layout).
const choose = (rows) => vm.runInContext("chooseHeaderTightLevel", sb)((lvl) => rows[Math.min(lvl, rows.length - 1)]);
const ok = { overflow: false, nameBelowFloor: false }, narrowName = { overflow: false, nameBelowFloor: true }, over = { overflow: true, nameBelowFloor: true };
assert.equal(choose([ok]), 0, "fits: no level");
assert.equal(choose([narrowName, ok]), 1, "name under its floor: drop labels before squeezing it");
assert.equal(choose([narrowName, narrowName, narrowName]), 2, "level 3 is never taken for the name floor alone");
assert.equal(choose([over, over, over, over]), 3, "overflow at level 2: the title may shrink further");
assert.equal(choose([over, narrowName, ok]), 2);

// fitHeaderToWidth: levels follow the measured overflow, come off again when
// the header widens, and a ResizeObserver on the header re-fits on width change.
let observed = null, observerCb = null;
sb.ResizeObserver = class { constructor(cb) { observerCb = cb; } observe(el) { observed = el; } };
const fakeHeader = (need) => {
  const cls = new Set();
  const fh = { need, cls, classList: { add: (c) => cls.add(c), remove: (...cs) => cs.forEach((c) => cls.delete(c)) }, clientWidth: 300,
    querySelector: () => null,
    get scrollWidth() { return fh.clientWidth + Math.max(0, fh.need - 60 * cls.size); } };
  return fh;
};
const fh = fakeHeader(0);
sb.$ = () => fh;
for (const [need, want] of [[0, []], [40, ["header-tight-1"]], [100, ["header-tight-1", "header-tight-2"]], [150, ["header-tight-1", "header-tight-2", "header-tight-3"]], [0, []]]) {
  fh.need = need;
  vm.runInContext("fitHeaderToWidth()", sb);
  assert.deepEqual([...fh.cls], want, "overflow " + need);
}
assert.equal(observed, fh, "the header is observed for resizes");
const resized = (w) => observerCb([{ contentRect: { width: w } }]);
fh.need = 100; fh.clientWidth = 280;
resized(248);
assert.deepEqual([...fh.cls], ["header-tight-1", "header-tight-2"], "a width change re-fits");
fh.need = 0; fh.clientWidth = 900;
resized(868);
assert.deepEqual([...fh.cls], [], "widening un-collapses");
// The sidebar animates the header's padding: clientWidth (padding included)
// stays the same while the content box shrinks; the observer must re-fit.
fh.need = 100;
resized(810);
assert.deepEqual([...fh.cls], ["header-tight-1", "header-tight-2"], "a padding change that narrows the content box re-fits");
fh.need = 0;
resized(810);
assert.deepEqual([...fh.cls], ["header-tight-1", "header-tight-2"], "no re-fit when the content box did not change (no loop)");
vm.runInContext("fitHeaderToWidth()", sb);
assert.deepEqual([...fh.cls], [], "reset");
// The name floor: a name squeezed under ~12 characters takes level 1 even without overflow.
const nameEl = { clientWidth: 30, scrollWidth: 400 };
fh.querySelector = (q) => (q === ".header-bot-name" ? nameEl : null);
sb.getComputedStyle = () => ({ fontSize: "14px" });
vm.runInContext("fitHeaderToWidth()", sb);
assert.deepEqual([...fh.cls], ["header-tight-1", "header-tight-2"], "a squeezed name drops labels and folds badges, never level 3");
nameEl.clientWidth = 120;
vm.runInContext("fitHeaderToWidth()", sb);
assert.deepEqual([...fh.cls], [], "a readable name needs no level");
nameEl.clientWidth = 30; nameEl.scrollWidth = 30;
vm.runInContext("fitHeaderToWidth()", sb);
assert.deepEqual([...fh.cls], [], "a short name shown whole needs no level");
console.log("ok");
`
	cmd := exec.Command(nodeBin, "-e", script)
	cmd.Env = append(os.Environ(), "SEC_CODE="+code)
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("title bar live refresh VM test failed: %v\n%s", err, out)
	}
	if !strings.Contains(string(out), "ok") {
		t.Fatalf("unexpected output: %s", out)
	}
}
