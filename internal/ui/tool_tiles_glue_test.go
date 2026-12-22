package ui

import (
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"strings"
	"testing"
)

// The app.js glue around tool tiles, run in a VM with the real tiles.js:
// closing a terminal tile deletes exactly its own tmux view (never the
// sidebar's, never a Pod-wide stop, nothing while the Pod is locked) and
// disposes its controller; focusing a tool tile never changes the selected
// bot; a chat taking focus (selectBot) drops the tool tile's highlight; and
// reconciling against /api/pods keeps, removes or moves tool tiles.
func TestToolTilesGlueVM(t *testing.T) {
	rec := httptest.NewRecorder()
	Handler().ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/app.js", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /app.js: status = %d", rec.Code)
	}
	appJS := rec.Body.String()
	nodeBin := findNodeBinary()
	if nodeBin == "" {
		t.Skip("node binary not available for the tool tiles glue VM test")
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
		tilesScriptForVM(t),
		slice("function syncFocusedSelectionFromTileTree()", "function syncResponsiveChatTiling()"),
		slice("function activePodBots(pod)", "function archivedPodBots("),
		slice("function isTaskBot(b)", "function openTasksOf("),
		slice("function selectedBot()", "function getThread("),
		slice("function isPodLocked(pod)", "// Fully scrub a locked encrypted Pod"),
		slice("function disposeMountedTileEl(", "function disposeAllMountedTileEls("),
		slice("// Highlights the tile holding keyboard focus", "async function stopBot("),
		slice("function getTerminalTileCtrl(", "// The controllers of every terminal tile"),
		slice("function togglePod(id) {", "function toggleCheckpoint("),
	}, "\n")

	script := `
const assert = require("node:assert/strict");
const vm = require("node:vm");
const calls = { api: [], disposed: [], persistSelected: 0, botHash: [] };
const sb = {
  state: {},
  voice: { state: "idle" },
  isPodEditorOrOwner: () => true,
  document: { hidden: false },
  mountedTileEls: new Map(),
  tileRuntimeState: new Map(),
  api: (path, opts) => { calls.api.push({ path, method: (opts && opts.method) || "GET" }); return Promise.resolve({}); },
  disposeTerminalTile: (view) => { calls.disposed.push(view); },
  persistTileLayout() {},
  persistSelectedBot() { calls.persistSelected++; },
  syncBotHash(id) { calls.botHash.push(id); },
  renderMain() {}, renderSidebar() {}, renderHeader() {}, syncWorkspacePane() {},
  syncTwaPttArm() {}, sendPresence() {}, markBotRead() {}, ensureSpeechHistoryLoaded() {},
  pruneUnfocusedAutoTts() {}, ensureVisibleTileThreadsLoaded() {}, captureComposerDraft() {},
  finishVoice() {}, loadThread() {}, openUnlockPodModal() {}, persistClosedPods() {},
  getThread: () => ({ loaded: true }),
  getTileElById: (id) => sb.mountedTileEls.get(id) || null,
  $$: () => [],
  cancelAnimationFrame() {}, clearTimeout() {},
};
vm.createContext(sb);
vm.runInContext(process.env.SEC_CODE, sb);
const run = (src) => vm.runInContext(src, sb);

const lockedPod = (id, bots) => ({ id, encrypted: true, vm_status: { state: "locked", locked: true }, bots });
const pod = (id, bots) => ({ id, bots });
const bot = (id, podId) => ({ id, pod_id: podId });
const chat = (id, botId, podId) => ({ type: "leaf", id, botId, podId });
const term = (id, podId, follow) => (follow ? { type: "leaf", id, kind: "terminal", podId, follow: true } : { type: "leaf", id, kind: "terminal", podId });
const split = (id, a, b) => ({ type: "split", id, dir: "horizontal", ratio: 0.5, a, b });
const leafIds = () => Array.from(run("collectTileLeaves(state.tileRoot)"), (l) => l.id);
const reset = (s) => {
  calls.api.length = 0; calls.disposed.length = 0; calls.persistSelected = 0; calls.botHash.length = 0;
  sb.mountedTileEls.clear();
  sb.state = Object.assign({ terminalsByTile: new Map(), unreadCountByBot: new Map(), focusedToolTileId: "", selectedLockedPodId: null, tileCollapsed: false }, s);
};
// A mounted terminal tile with its live controller.
const mountTerm = (leafId, podId) => {
  const view = run("terminalViewIdForTile")(leafId);
  sb.state.terminalsByTile.set(view, { podId, view });
  sb.mountedTileEls.set(leafId, { dataset: { tileId: leafId, toolKind: "terminal", termView: view }, isConnected: true });
  return view;
};

// --- closeToolTile: exactly one DELETE of the tile's own view. ---
reset({
  pods: [pod("p1", [bot("b-a", "p1")])],
  tileRoot: split("S0", chat("L0", "b-a", "p1"), term("T1", "p1")),
  focusedTileId: "L0", selectedBotId: "b-a",
});
const view1 = mountTerm("T1", "p1");
assert.notEqual(view1, "sidebar");
sb.state.focusedToolTileId = "T1";
run("closeTile")("T1");
assert.deepEqual(calls.api, [{ path: "/api/pods/p1/terminal/views/" + encodeURIComponent(view1), method: "DELETE" }]);
assert.ok(!calls.api.some((c) => c.path.includes("sidebar")), "never the sidebar's view");
assert.ok(!calls.api.some((c) => c.path.includes("/terminal/stop")), "no Pod-wide stop");
assert.deepEqual(calls.disposed, [view1], "the tile's controller is disposed");
assert.equal(sb.state.terminalsByTile.has(view1), false, "and forgotten");
assert.equal(sb.mountedTileEls.has("T1"), false);
assert.deepEqual(leafIds(), ["L0"]);
assert.equal(sb.state.selectedBotId, "b-a");
assert.equal(sb.state.focusedTileId, "L0");
assert.equal(sb.state.focusedToolTileId, "");

// A sidebar terminal of the same Pod is untouched by closing a tile.
reset({
  pods: [pod("p1", [bot("b-a", "p1")])],
  tileRoot: split("S0", chat("L0", "b-a", "p1"), term("T1", "p1")),
  focusedTileId: "L0", selectedBotId: "b-a",
});
const sidebarCtrl = { podId: "p1", view: "sidebar" };
sb.state.terminalsByTile.set("sidebar", sidebarCtrl);
mountTerm("T1", "p1");
run("closeTile")("T1");
assert.equal(calls.api.length, 1);
assert.equal(sb.state.terminalsByTile.get("sidebar"), sidebarCtrl, "the sidebar's controller stays");
assert.ok(!calls.disposed.includes("sidebar"));

// Locked Pod: no DELETE (the server would refuse; the view is swept later).
reset({
  pods: [pod("p1", [bot("b-a", "p1")]), lockedPod("p2", [])],
  tileRoot: split("S0", chat("L0", "b-a", "p1"), term("T2", "p2")),
  focusedTileId: "L0", selectedBotId: "b-a",
});
const view2 = mountTerm("T2", "p2");
run("closeTile")("T2");
assert.deepEqual(calls.api, []);
assert.deepEqual(calls.disposed, [view2]);
assert.deepEqual(leafIds(), ["L0"]);

// --- disposeMountedTileEl: drops the connection, never the view. ---
reset({ pods: [pod("p1", [])], tileRoot: term("T1", "p1"), focusedTileId: "" });
const view3 = mountTerm("T1", "p1");
run("disposeMountedTileEl")("T1");
assert.deepEqual(calls.disposed, [view3]);
assert.equal(sb.state.terminalsByTile.has(view3), false);
assert.deepEqual(calls.api, [], "leaving the grid deletes no view");

// --- focusTile on a tool tile leaves the selected bot alone. ---
const focusSetup = () => reset({
  pods: [pod("p1", [bot("b-a", "p1"), bot("b-b", "p1")])],
  tileRoot: split("S0", split("S1", chat("L0", "b-a", "p1"), chat("L1", "b-b", "p1")), term("T1", "p1")),
  focusedTileId: "L1", selectedBotId: "b-b",
});
focusSetup();
run("focusTile")("T1");
assert.equal(sb.state.focusedToolTileId, "T1");
assert.equal(sb.state.focusedTileId, "L1");
assert.equal(sb.state.selectedBotId, "b-b");
assert.equal(calls.persistSelected, 0, "the selected bot is not re-saved");
assert.deepEqual(calls.botHash, [], "nor put in the URL");
// A chat click takes the focus back.
run("focusTile")("L0");
assert.equal(sb.state.focusedToolTileId, "");
assert.equal(sb.state.selectedBotId, "b-a");

// --- selectBot (sidebar pick) drops the tool tile's highlight and keeps existing chat tiles. ---
// A bot that is already the focused chat:
focusSetup();
run("focusTile")("T1");
run("selectBot")("b-b");
assert.equal(sb.state.focusedToolTileId, "");
assert.equal(sb.state.focusedTileId, "L1");
// A bot shown in another chat tile:
focusSetup();
run("focusTile")("T1");
run("selectBot")("b-a");
assert.equal(sb.state.focusedToolTileId, "");
assert.equal(sb.state.focusedTileId, "L0");
// A bot not on the grid yet: opens a new chat tile beside L0 without evicting b-a!
reset({
  pods: [pod("p1", [bot("b-a", "p1"), bot("b-c", "p1")])],
  tileRoot: split("S0", chat("L0", "b-a", "p1"), term("T1", "p1")),
  focusedTileId: "L0", selectedBotId: "b-a",
});
run("focusTile")("T1");
assert.equal(sb.state.focusedToolTileId, "T1");
run("selectBot")("b-c");
assert.equal(sb.state.focusedToolTileId, "");
assert.equal(sb.state.selectedBotId, "b-c");
assert.ok(run("findTileLeafByBotId")(sb.state.tileRoot, "b-a"), "b-a stays in its workspace");
assert.ok(run("findTileLeafByBotId")(sb.state.tileRoot, "b-c"), "b-c opens beside it");

// --- closeTile can close all tiles down to an empty workspace. ---
reset({
  pods: [pod("p1", [bot("b-a", "p1")])],
  tileRoot: chat("L0", "b-a", "p1"),
  focusedTileId: "L0", selectedBotId: "b-a",
});
run("closeTile")("L0");
assert.equal(sb.state.tileRoot, null, "sole chat tile closes to empty desktop");
assert.equal(sb.state.focusedTileId, "");
assert.equal(sb.state.selectedBotId, null);

// --- reconcileTileTreeWithPods with tool tiles. ---
// The focused chat's Pod p3 is deleted: its chat and its tool tiles go (tool
// tiles never follow onto another Pod), the other chat takes focus, a locked
// Pod's tile stays, and a live Pod's tile stays.
reset({
  pods: [pod("p1", [bot("b-a", "p1")]), lockedPod("p2", [])],
  tileRoot: split("S0",
    split("S1", chat("L0", "b-c", "p3"), chat("L1", "b-a", "p1")),
    split("S2", split("S3", term("T1", "p1"), term("T2", "p2")), split("S4", term("T3", "p3", true), term("T4", "p3")))),
  focusedTileId: "L0", selectedBotId: "b-c",
});
sb.state.focusedToolTileId = "T4";
run("reconcileTileTreeWithPods")();
assert.deepEqual(leafIds().sort(), ["L1", "T1", "T2"]);
assert.equal(sb.state.focusedTileId, "L1");
assert.equal(sb.state.selectedBotId, "b-a");
assert.equal(run("findTileLeafById")(sb.state.tileRoot, "T3"), null, "deleted Pod's tool tiles go instead of following");
assert.equal(run("findTileLeafById")(sb.state.tileRoot, "T2").podId, "p2", "a locked Pod keeps its tile");
assert.equal(sb.state.focusedToolTileId, "", "focus on a removed tile is dropped");

// No chat or Pod remains: tree reconciles to null and stays empty even if active bots exist.
reset({
  pods: [pod("p1", [bot("b-a", "p1")])],
  tileRoot: null,
  focusedTileId: "", selectedBotId: null,
});
run("reconcileTileTreeWithPods")();
assert.equal(sb.state.tileRoot, null, "an empty workspace is never auto-populated with active bots");
assert.equal(sb.state.selectedBotId, null);

// --- A locked Pod clicked in the sidebar with only a tool tile open: its
// lock screen becomes the focused chat and the tool focus goes. ---
reset({
  pods: [lockedPod("p2", [])],
  tileRoot: term("T1", "p2"),
  focusedTileId: "", selectedBotId: null,
});
sb.state.focusedToolTileId = "T1";
run("togglePod")("p2");
assert.equal(sb.state.focusedToolTileId, "");
assert.equal(sb.state.selectedLockedPodId, "p2");
const lockLeaf = run("findTileLeafById")(sb.state.tileRoot, sb.state.focusedTileId);
assert.ok(run("isChatTileLeaf")(lockLeaf), "the focus is on a chat tile");
assert.equal(lockLeaf.podId, "p2");
assert.equal(lockLeaf.botId || "", "");
assert.deepEqual(leafIds().sort(), [lockLeaf.id, "T1"].sort(), "the terminal tile stays");
// Clicked again, the lock screen keeps the focus; the terminal is not focused.
run("togglePod")("p2");
assert.equal(sb.state.focusedToolTileId, "");
assert.equal(sb.state.focusedTileId, lockLeaf.id);

console.log("ok");
`
	cmd := exec.Command(nodeBin, "-e", script)
	cmd.Env = append(os.Environ(), "SEC_CODE="+code)
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("tool tiles glue VM test failed: %v\n%s", err, out)
	}
	if !strings.Contains(string(out), "ok") {
		t.Fatalf("unexpected output: %s", out)
	}
}
