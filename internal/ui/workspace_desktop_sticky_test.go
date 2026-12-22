package ui

import (
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"strings"
	"testing"
)

// Regression coverage for workspace desktop, closing all tiles, cross-workspace
// sticky conversations, non-following tool tiles, and workspace-only header.
func TestWorkspaceDesktopAndStickyConversationsVM(t *testing.T) {
	appJS, slice := appJSForVM(t)

	for _, gone := range []string{
		"function renderNarrowTileHeaderHTML(",
		"function lockedPodHeaderTitleHTML(",
		"function toggleToolTileFollow(",
		"function tileFollowPodId(",
		"function syncFollowingToolTiles(",
		"tile-toggle-follow",
		"chat-tile-follow",
	} {
		if strings.Contains(appJS, gone) {
			t.Errorf("app.js must not contain %q", gone)
		}
	}

	rec := httptest.NewRecorder()
	Handler().ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/styles.css", nil))
	css := rec.Body.String()
	for _, goneCSS := range []string{".chat-tile-follow", ".header-bot-title", ".header-bot-name", ".header-pod-name"} {
		if strings.Contains(css, goneCSS) {
			t.Errorf("styles.css must not contain %q", goneCSS)
		}
	}
	for _, wantCSS := range []string{".workspace-desktop {", ".workspace-desktop-title {", ".workspace-desktop-hint {"} {
		if !strings.Contains(css, wantCSS) {
			t.Errorf("styles.css missing %q", wantCSS)
		}
	}

	nodeBin := findNodeBinary()
	if nodeBin == "" {
		t.Skip("node binary not available for workspace desktop VM test")
	}

	code := strings.Join([]string{
		tilesScriptForVM(t),
		slice("const ESC_MAP =", "function num("),
		slice("const CHAT_TILE_LAYOUT_KEY = ", "const CHAT_TILE_RESIZER_PX"),
		`const WS_TILE_LAYOUT_KEY = "ratchet.wsTileLayout";`,
		`const SIDEBAR_MIGRATED_KEY = "ratchet.sidebarMigrated";`,
		`var sidebarMigrationFlagPending = false;`,
		slice("function persistSelectedBot()", "function filesTreeModeInitial()"),
		slice("// The workspaces this tab knows", "// ---------------------------------------------------------------------------\n// 1c."),
		slice("function getVisibleTileLeaves()", "// Responsive layout mode sync."),
		slice("// 1d. Tile workspaces", "// ---------------------------------------------------------------------------\n// 2. Markdown"),
		slice("function activePodBots(pod)", "function archivedPodBots("),
		slice("function isTaskBot(b)", "function openTasksOf("),
		slice("function selectedBot()", "function getThread("),
		slice("function isPodLocked(pod)", "// Fully scrub a locked encrypted Pod"),
		slice("function renderWorkspaceDesktopHTML()", "// ---- Mounted Chat Tile Registry"),
		slice("function toolTileKindLabel(kind)", "function createToolTileShellEl("),
		slice("function terminalTileDotState(", "function renderWebviewTileHeadHTML("),
		slice("function syncBotHash(botId)", "async function refreshPods()"),
		slice("// Highlights the tile holding keyboard focus", "async function stopBot("),
	}, "\n")

	script := `
const assert = require("node:assert/strict");
const vm = require("node:vm");

const store = new Map([["ratchet.sidebarMigrated", "1"]]);
const sess = new Map();
const pods = [
  { id: "pod-1", slug: "alpha", display_name: "Alpha Pod", bots: [{ id: "bot-a", pod_id: "pod-1", display_name: "Ada" }, { id: "bot-b", pod_id: "pod-1", display_name: "Bob" }] },
  { id: "pod-2", slug: "beta", display_name: "Beta Pod", bots: [{ id: "bot-c", pod_id: "pod-2", display_name: "Cy" }] },
];
const mainEl = { innerHTML: "", classList: { remove() {}, toggle() {} }, dataset: {} };
const headerEl = { innerHTML: "" };

const sb = {
  location: { pathname: "/", search: "", hash: "" },
  history: {
    replaceState: (_s, _t, url) => {
      const idx = String(url).indexOf("#");
      sb.location.hash = idx >= 0 ? String(url).slice(idx) : "";
    },
    pushState: () => {},
    go: () => {},
  },
  document: { hidden: false, activeElement: null, querySelector: () => null },
  queueMicrotask: (fn) => fn(),
  state: {
    pods,
    tileRoot: null,
    focusedTileId: "",
    focusedToolTileId: "",
    narrowTileId: "",
    selectedBotId: null,
    selectedLockedPodId: null,
    mountedBotId: null,
    tileMode: "wide",
    tileCollapsed: false,
    paneMenuOpen: false,
    userMenuOpen: false,
    unreadCountByBot: new Map(),
    botToolDots: new Map(),
    terminalsByTile: new Map(),
  },
  voice: { state: "idle", target: null },
  storageGet: (k) => (store.has(k) ? store.get(k) : null),
  storageSet: (k, v) => store.set(k, String(v)),
  storageRemove: (k) => store.delete(k),
  sessionStorageGet: (k) => (sess.has(k) ? sess.get(k) : null),
  sessionStorageSet: (k, v) => sess.set(k, String(v)),
  findBot: (id) => pods.flatMap((p) => p.bots).find((b) => b.id === id) || null,
  findPodForBot: (id) => pods.find((p) => p.bots.some((b) => b.id === id)) || null,
  findParentBot: () => null,
  botLabel: (b) => b.display_name || b.id,
  taskTitle: (b) => b.display_name || b.id,
  isPodEditorOrOwner: () => true,
  getTerminalTileCtrl: () => null,
  captureComposerDraft: () => {},
  closePaneMenu: () => {},
  finishVoice: () => { sb.voice.state = "idle"; },
  pruneUnfocusedAutoTts: () => {},
  renderSidebar: () => {},
  renderHeader: () => { headerEl.innerHTML = vm.runInContext("renderTileWorkspaceTabs()", sb); },
  renderMain: () => {
    const vis = vm.runInContext("getVisibleTileLeaves()", sb);
    if (!vis.length) mainEl.innerHTML = vm.runInContext("emptyState()", sb);
    else mainEl.innerHTML = vis.map((l) => l.botId || l.kind).join(",");
    sb.renderHeader();
  },
  syncWorkspacePane: () => {},
  ensureVisibleTileThreadsLoaded: async () => {},
  syncTwaPttArm: () => {},
  sendPresence: () => {},
  markBotRead: (id) => sb.state.unreadCountByBot.delete(id),
  ensureSpeechHistoryLoaded: () => {},
  getThread: () => ({ loaded: true }),
  loadThread: async () => {},
  disposeMountedTileEl: () => {},
  getTileElById: () => ({ isConnected: true, querySelector: () => null }),
  $$: () => [],
  toast: () => {},
  prompt: () => sb.promptAnswer,
  confirm: () => true,
  api: () => Promise.resolve({}),
  scheduleAdoptStoredTileLayout: () => {},
};

vm.createContext(sb);
vm.runInContext(process.env.SEC_CODE, sb);
const run = (src) => vm.runInContext(src, sb);
const shape = (n) => !n ? "-" : n.type === "split" ? n.dir[0] + "(" + shape(n.a) + "," + shape(n.b) + ")" : n.kind ? n.kind + "@" + n.podId : "chat:" + n.botId;

// 1. Initial Workspace 1 starts empty and renders the Workspace 1 desktop.
sb.renderMain();
assert.equal(sb.state.tileRoot, null);
assert.match(mainEl.innerHTML, /workspace-desktop-title">Workspace 1</);
assert.match(mainEl.innerHTML, /Select or drag a conversation from the sidebar/);

// 2. Selecting Ada opens Ada on Workspace 1 and sets #/bot/bot-a.
run('selectBot("bot-a")');
assert.equal(shape(sb.state.tileRoot), "chat:bot-a");
assert.equal(sb.state.selectedBotId, "bot-a");
assert.equal(sb.location.hash, "#/bot/bot-a");

// 3. Creating Workspace 2 starts initially empty (Ada stays on Workspace 1) and shows Workspace 2 desktop.
run("addTileWorkspaceTab()");
const ws2 = run("activeTileWorkspaceId");
assert.notEqual(ws2, "ws1");
assert.equal(sb.state.tileRoot, null, "new workspace starts empty");
assert.equal(sb.state.selectedBotId, null, "conversation does not follow to new workspace");
assert.equal(sb.location.hash, "", "bot hash cleared on empty workspace");
assert.match(mainEl.innerHTML, /workspace-desktop-title">Workspace 2</);

// Renaming an empty workspace updates the desktop title immediately.
sb.promptAnswer = "Ops Desk";
run("renameTileWorkspaceTab(activeTileWorkspaceId)");
assert.match(mainEl.innerHTML, /workspace-desktop-title">Ops Desk</);

// 4. Opening Bob and then Cy on Workspace 2 splits them side-by-side without evicting Bob.
run('selectBot("bot-b")');
assert.equal(shape(sb.state.tileRoot), "chat:bot-b");
run('selectBot("bot-c")');
assert.equal(shape(sb.state.tileRoot), "h(chat:bot-b,chat:bot-c)");
assert.equal(sb.state.selectedBotId, "bot-c");

// 5. Clicking Ada (who lives on Workspace 1) automatically switches to Workspace 1!
run('selectBot("bot-a")');
assert.equal(run("activeTileWorkspaceId"), "ws1", "automatically switched to Ada's workspace");
assert.equal(shape(sb.state.tileRoot), "chat:bot-a");
assert.equal(sb.state.selectedBotId, "bot-a");

// Clicking Bob automatically switches back to Workspace 2 and focuses Bob!
run('selectBot("bot-b")');
assert.equal(run("activeTileWorkspaceId"), ws2, "automatically switched to Bob's workspace");
assert.equal(sb.state.selectedBotId, "bot-b");
assert.equal(run("findTileLeafById(state.tileRoot, state.focusedTileId).botId"), "bot-b");

// 6. Tool tiles have no pin/follow toggle and stay fixed to their Pod when chat focus moves across Pods.
const termLeaf = run('createToolTileLeaf("terminal", "pod-1")');
assert.equal("follow" in termLeaf, false);
const toolHead = run("renderToolTileHeadHTML")(termLeaf, pods[0]);
assert.ok(!toolHead.includes("tile-toggle-follow") && !toolHead.includes("chat-tile-follow"), "no pin/follow button in tool tile head");
assert.ok(toolHead.includes('data-action="close-tile"'), "tool tile has close × button");
run('selectBot("bot-c")'); // bot-c is on pod-2
assert.equal(sb.state.selectedBotId, "bot-c");
assert.equal(run("toolTilePodId")(termLeaf), "pod-1", "tool tile stays on pod-1 when pod-2 chat is focused");

// 7. Closing all tiles on Workspace 2 leaves it empty and shows Ops Desk desktop again.
for (const leaf of [...run("collectTileLeaves(state.tileRoot)")]) {
  run("closeTile")(leaf.id);
}
assert.equal(sb.state.tileRoot, null);
assert.equal(sb.state.selectedBotId, null);
assert.equal(sb.location.hash, "");
assert.match(mainEl.innerHTML, /workspace-desktop-title">Ops Desk</);

console.log("ok");
`
	cmd := exec.Command(nodeBin, "-e", script)
	cmd.Env = append(os.Environ(), "SEC_CODE="+code)
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("workspace desktop & sticky conversations VM test failed: %v\n%s", err, out)
	}
	if !strings.Contains(string(out), "ok") {
		t.Fatalf("unexpected output: %s", out)
	}
}
