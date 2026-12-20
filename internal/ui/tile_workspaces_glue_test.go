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

// tileWorkspacesUIStubJS stands in for the workspace tabs (app.js section 1d)
// in VM tests of the header and the tile switcher that are not about them: a
// single workspace, nothing waiting.
const tileWorkspacesUIStubJS = `
function renderTileWorkspaceTabs() { return ""; }
function tileWorkspaceMenuHTML() { return { items: "", waiting: false }; }
function syncTileWorkspaceMarks() {}
function syncTileWorkspaceStrip() {}
`

// tileWorkspacesVMCode is app.js's storage of the workspaces (section 1b),
// the workspaces themselves (section 1d), what is on screen and the
// shortcuts' guards, with the tile model, for the VM tests below.
func tileWorkspacesVMCode(t *testing.T) string {
	t.Helper()
	_, slice := appJSForVM(t)
	return strings.Join([]string{
		tilesScriptForVM(t),
		slice("const ESC_MAP =", "function num("),
		slice("const CHAT_TILE_LAYOUT_KEY = ", "const CHAT_TILE_RESIZER_PX"),
		`const WS_TILE_LAYOUT_KEY = "ratchet.wsTileLayout";`,
		`const SIDEBAR_MIGRATED_KEY = "ratchet.sidebarMigrated";`,
		`var sidebarMigrationFlagPending = false;`,
		slice("// The workspaces this tab knows", "// ---------------------------------------------------------------------------\n// 1c."),
		slice("// 1d. Tile workspaces", "// ---------------------------------------------------------------------------\n// 2. Markdown"),
		slice("function getVisibleTileLeaves()", "// The focused tile id always names a chat leaf"),
		slice("function escapeKeyBelongsToField(el)", "function escapeLeavesShownToolTile(e)"),
	}, "\n")
}

func runTileWorkspacesVM(t *testing.T, name, script string) {
	t.Helper()
	nodeBin := findNodeBinary()
	if nodeBin == "" {
		t.Skip("node binary not available for the tile workspaces VM tests")
	}
	cmd := exec.Command(nodeBin, "-e", tileWorkspacesVMHarness+script+"\nconsole.log(\"ok\");\n")
	cmd.Env = append(os.Environ(), "SEC_CODE="+tileWorkspacesVMCode(t))
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("%s VM test failed: %v\n%s", name, err, out)
	}
	if !strings.HasSuffix(strings.TrimSpace(string(out)), "ok") {
		t.Fatalf("%s: unexpected output: %s", name, out)
	}
}

// A browser (one localStorage) with tabs (each its own sessionStorage and
// app state). Rendering is counted, not done; the Pods' reconcile gives an
// empty workspace the focused chat, as reconcileTileTreeWithPods does.
const tileWorkspacesVMHarness = `
const assert = require("node:assert/strict");
const vm = require("node:vm");
const store = new Map();
const writes = [];
const failKeys = new Set();
const microtasks = [];
const flush = () => { while (microtasks.length) microtasks.shift()(); };
const bots = { "bot-a": "Alpha", "bot-b": "Bravo", "bot-c": "Charlie", "bot-d": "Delta" };
const pods = [{ id: "pod-1", bots: [{ id: "bot-a" }, { id: "bot-b" }, { id: "bot-c" }] }, { id: "pod-2", bots: [{ id: "bot-d" }] }];
const tab = (name, opts = {}) => {
  const sess = new Map();
  const sb = {
    name,
    state: { tileRoot: null, focusedTileId: "", focusedToolTileId: "", narrowTileId: "", selectedBotId: opts.selectedBotId || "", mountedBotId: null, pods, tileMode: "wide", tileCollapsed: false, paneMenuOpen: false, userMenuOpen: false, unreadCountByBot: new Map(), botToolDots: new Map() },
    calls: [],
    renders: 0,
    headers: 0,
    presence: 0,
    apiCalls: [],
    voice: { state: "idle", target: null },
    contextMenu: null,
    activeWsContextMenu: null,
    document: { activeElement: null, querySelector: () => null },
    queueMicrotask: (fn) => microtasks.push(fn),
    storageGet: (k) => (store.has(k) ? store.get(k) : null),
    storageSet: (k, v) => { writes.push(name + ":" + k); if (!failKeys.has(k)) store.set(k, String(v)); },
    storageRemove: (k) => { writes.push(name + ":-" + k); store.delete(k); },
    sessionStorageGet: (k) => (sess.has(k) ? sess.get(k) : null),
    sessionStorageSet: (k, v) => sess.set(k, String(v)),
    findBot: (id) => (bots[id] ? { id, display_name: bots[id] } : null),
    findPodForBot: (id) => pods.find((p) => p.bots.some((b) => b.id === id)) || null,
    termCtrls: new Map(),
    getTerminalTileCtrl: (id) => sb.termCtrls.get(id) || null,
    toolTilePodId: (leaf) => (leaf.follow ? sb.followPodId || leaf.podId : leaf.podId),
    findParentBot: () => null,
    isTaskBot: () => false,
    isPodLocked: () => false,
    viewerPods: new Set(),
    isPodEditorOrOwner: (p) => !sb.viewerPods.has(p.id),
    botLabel: (b) => b.display_name,
    reconcileTileTreeWithPods: () => {
      if (!vm.runInContext("collectChatTileLeaves", sb)(sb.state.tileRoot).length && sb.state.selectedBotId) {
        const res = vm.runInContext("ensureChatTileLeaf", sb)(sb.state.tileRoot, sb.state.selectedBotId, "pod-1");
        sb.state.tileRoot = res.root;
        sb.state.focusedTileId = res.chatTileId;
      }
      sb.calls.push("reconcile");
      vm.runInContext("persistTileLayout()", sb);
    },
    captureComposerDraft: (id) => sb.calls.push("draft:" + id),
    showNarrowChat: () => { sb.state.narrowTileId = ""; },
    closePaneMenu: () => {},
    finishVoice: (send) => { sb.calls.push("voice:" + send); sb.voice.state = "idle"; },
    syncBotHash: () => {},
    pruneUnfocusedAutoTts: () => {},
    renderSidebar: () => {},
    renderMain: () => { sb.renders++; },
    renderHeader: () => { sb.headers++; vm.runInContext("renderTileWorkspaceTabs()", sb); },
    ensureVisibleTileThreadsLoaded: async () => {},
    markShownChatsRead: () => sb.calls.push("read"),
    syncTwaPttArm: () => {},
    sendPresence: () => { sb.presence++; },
    toast: (m) => sb.calls.push("toast:" + m),
    prompt: () => sb.promptAnswer,
    confirm: () => { sb.calls.push("confirm"); return sb.confirmAnswer; },
    api: (url, o) => { sb.apiCalls.push((o && o.method) + " " + url); return Promise.resolve({}); },
    focusTile: (id) => sb.calls.push("focus:" + id),
    closeTile: (id) => sb.calls.push("close:" + id),
    showNarrowTile: (id) => sb.calls.push("show:" + id),
    narrowShownToolLeaf: () => null,
    isOneTileShown: () => sb.state.tileMode === "narrow",
    tiledRootNode: () => sb.state.tileRoot,
    isModalOpen: () => false,
    scheduleAdoptStoredTileLayout: () => {},
  };
  vm.createContext(sb);
  if (opts.before) opts.before(sb);
  vm.runInContext(process.env.SEC_CODE, sb); // module load: hydrates this tab's workspace
  sb.run = (src) => vm.runInContext(src, sb);
  sb.sess = sess;
  return sb;
};
// What another tab's save does here: the storage event.
const hear = (sb) => sb.run("adoptStoredTileWorkspaces()");
const shape = (n) => !n ? "-" : n.type === "split" ? n.dir[0] + "(" + shape(n.a) + "," + shape(n.b) + ")" : n.kind ? n.kind + "@" + n.podId : "chat:" + n.botId;
const doc = () => JSON.parse(store.get("ratchet.tileWorkspaces.v1") || "null");
const names = () => doc().workspaces.map((w) => w.name);
const treeOf = (id) => shape((doc().workspaces.find((w) => w.id === id) || {}).tileRoot);
// A browser whose old right sidebar was migrated (stage 2 or later).
const fresh = () => { store.clear(); writes.length = 0; microtasks.length = 0; failKeys.clear(); store.set("ratchet.sidebarMigrated", "1"); };
const grid = (sb, root) => { sb.state.tileRoot = root; const c = sb.run("collectChatTileLeaves")(root)[0]; sb.state.focusedTileId = c.id; sb.state.selectedBotId = c.botId; };
const L = (id, botId) => ({ type: "leaf", id, botId, podId: "pod-1" });
const T = (id, kind = "terminal") => ({ type: "leaf", id, kind, podId: "pod-1" });
const S = (id, dir, a, b, ratio = 0.5) => ({ type: "split", id, dir, ratio, a, b });
`

// Switching, adding, renaming, closing and moving workspaces: each tab shows
// its own and the set is shared; storage is written only to the new key and
// survives a full storage; a hidden workspace is unmounted and not viewed.
func TestTileWorkspacesSwitchingVM(t *testing.T) {
	runTileWorkspacesVM(t, "switching", `
// 1. Boot from a stage 2 profile: the v2 tree is workspace 1.
fresh();
store.set("ratchet.sidebarMigrated", "1");
store.set("ratchet.tileLayout.v2", JSON.stringify({ v: 2, tileRoot: S("s1", "horizontal", L("c1", "bot-a"), T("t1")), focusedTileId: "c1" }));
const A = tab("A");
assert.equal(shape(A.state.tileRoot), "h(chat:bot-a,terminal@pod-1)");
assert.equal(A.run("activeTileWorkspaceId"), "ws1");
A.run("persistTileLayout()");
assert.deepEqual(names(), ["Workspace 1"]);

// 2. A new workspace: added after the active one, shown at once with the
// focused chat; the tree left behind is saved, its chats' drafts kept.
A.run("addTileWorkspaceTab()");
const w2 = A.run("activeTileWorkspaceId");
assert.notEqual(w2, "ws1");
assert.deepEqual(names(), ["Workspace 1", "Workspace 2"]);
assert.equal(shape(A.state.tileRoot), "chat:bot-a", "a new workspace starts with the focused chat");
assert.equal(treeOf("ws1"), "h(chat:bot-a,terminal@pod-1)", "the tree left behind is saved");
assert.equal(treeOf(w2), "chat:bot-a");
assert.ok(A.calls.includes("draft:bot-a"));
assert.ok(A.renders > 0 && A.presence > 0, "rendered (unmounting the hidden tiles) and presence sent");
assert.ok(A.calls.includes("read"), "the chats now shown are read");
assert.equal(A.sess.get("ratchet.activeTileWorkspace"), w2, "this tab's own");
assert.equal(store.get("ratchet.lastTileWorkspace"), w2, "a new tab opens it");
// Presence and unread go by the active workspace only.
grid(A, S("s2", "vertical", L("c2", "bot-b"), L("c3", "bot-c")));
A.run("persistTileLayout()");
assert.deepEqual([...A.run("getVisibleTileBotIds()")], ["bot-b", "bot-c"], "bot-a (in the hidden workspace) is not viewed");

// 3. Back to workspace 1: its tree as saved, the terminal under its tile id.
A.calls.length = 0;
assert.equal(A.run("switchTileWorkspace('ws1')"), true);
assert.equal(shape(A.state.tileRoot), "h(chat:bot-a,terminal@pod-1)");
assert.equal(A.run("collectToolTileLeaves(state.tileRoot)[0].id"), "t1", "same tile id: same tmux view");
assert.equal(A.state.selectedBotId, "bot-a");
assert.ok(A.calls.includes("draft:bot-b") && A.calls.includes("draft:bot-c"));
assert.equal(A.run("switchTileWorkspace('ws1')"), false, "already shown");
assert.equal(A.run("switchTileWorkspace('nope')"), false);
assert.deepEqual([...A.run("getVisibleTileBotIds()")], ["bot-a"]);

// 4. A recording aimed at a chat going out of sight is dropped; one aimed at
// a chat that stays is kept.
A.voice.state = "recording"; A.voice.target = { botId: "bot-a" };
A.run("switchTileWorkspace(" + JSON.stringify(w2) + ")");
assert.ok(A.calls.includes("voice:false"));
A.calls.length = 0;
A.voice.state = "recording"; A.voice.target = { botId: "bot-b" };
A.run("cycleTileWorkspace(1)");
assert.equal(A.run("activeTileWorkspaceId"), "ws1", "wraps around");
assert.ok(A.calls.includes("voice:false"), "bot-b is not in workspace 1");
A.calls.length = 0;
A.voice.state = "recording"; A.voice.target = { botId: "bot-a" };
grid(A, S("s5", "horizontal", L("c1", "bot-a"), T("t1")));
A.run("persistTileLayout()");
A.run("addTileWorkspaceTab()");
assert.equal(A.calls.includes("voice:false"), false, "bot-a is in the new workspace too");
A.voice.state = "idle";
A.run("closeTileWorkspaceTab(activeTileWorkspaceId)");
assert.equal(A.run("activeTileWorkspaceId"), w2, "the next one takes the place of a closed one");
A.run("switchTileWorkspace('ws1')");

// 5. A second tab opens the workspace last shown; switching there does not
// switch the first; the set is shared.
const B = tab("B");
assert.equal(B.run("activeTileWorkspaceId"), "ws1", "the last shown");
B.run("switchTileWorkspace(" + JSON.stringify(w2) + ")");
assert.equal(A.run("activeTileWorkspaceId"), "ws1", "A still shows its own");
assert.equal(shape(B.state.tileRoot), "v(chat:bot-b,chat:bot-c)");
// A reload keeps each tab's own.
const B2 = tab("B2", { before: (sb) => sb.sessionStorageSet("ratchet.activeTileWorkspace", "ws1") });
assert.equal(B2.run("activeTileWorkspaceId"), "ws1");

// 6. Rename and move in B: A hears of it and keeps its tree; A's next save
// keeps B's name and order.
B.promptAnswer = "  Logs  ";
B.run("renameTileWorkspaceTab(" + JSON.stringify(w2) + ")");
B.run("moveTileWorkspaceTab(" + JSON.stringify(w2) + ", 0)");
assert.deepEqual(names(), ["Logs", "Workspace 1"]);
const headersBefore = A.headers;
hear(A);
assert.ok(A.headers > headersBefore, "A redraws its tabs");
assert.deepEqual([...A.run("currentTileWorkspaces().workspaces.map((w) => w.name)")], ["Logs", "Workspace 1"]);
assert.equal(shape(A.state.tileRoot), "h(chat:bot-a,terminal@pod-1)", "A's own tree stays");
grid(A, S("s3", "horizontal", L("c4", "bot-a"), L("c5", "bot-c")));
A.run("persistTileLayout()");
assert.deepEqual(names(), ["Logs", "Workspace 1"]);
assert.equal(treeOf("ws1"), "h(chat:bot-a,chat:bot-c)");
B.promptAnswer = "   ";
B.run("renameTileWorkspaceTab(" + JSON.stringify(w2) + ")");
assert.deepEqual(names(), ["Logs", "Workspace 1"], "an empty name changes nothing");
B.promptAnswer = null;
B.run("renameTileWorkspaceTab(" + JSON.stringify(w2) + ")");
assert.deepEqual(names(), ["Logs", "Workspace 1"], "cancel changes nothing");

// 7. Close: asks when there is more than one tile, deletes the workspace's
// terminal views, and the tab showing it moves to another; its later save
// does not bring it back.
A.run("addTileWorkspaceTab()");
const w3 = A.run("activeTileWorkspaceId");
grid(A, S("s4", "horizontal", L("c6", "bot-b"), T("t9")));
A.run("persistTileLayout()");
assert.equal(B.run("switchTileWorkspace(" + JSON.stringify(w3) + ")"), false, "B has not heard of it yet");
hear(B);
B.run("switchTileWorkspace(" + JSON.stringify(w3) + ")");
assert.equal(shape(B.state.tileRoot), "h(chat:bot-b,terminal@pod-1)");
A.confirmAnswer = false;
A.run("closeTileWorkspaceTab(" + JSON.stringify(w3) + ")");
assert.ok(A.calls.includes("confirm"));
assert.equal(doc().workspaces.length, 3, "refused: nothing closed");
A.confirmAnswer = true;
A.run("closeTileWorkspaceTab(" + JSON.stringify(w3) + ")");
assert.equal(doc().workspaces.length, 2);
assert.ok(doc().closed.includes(w3));
assert.notEqual(A.run("activeTileWorkspaceId"), w3, "the closing tab shows the next one");
assert.deepEqual(A.apiCalls, ["DELETE /api/pods/pod-1/terminal/views/t9"], "its terminal's tmux view goes");
// B still shows w3 until it hears; a save before then changes nothing.
B.run("persistTileLayout()");
assert.equal(doc().workspaces.length, 2, "B's save does not bring it back");
flush();
assert.notEqual(B.run("activeTileWorkspaceId"), w3, "B moved to another workspace");
assert.equal(doc().workspaces.length, 2);
// Closing a hidden one with a single tile does not ask; the last one cannot close.
const keep = A.run("activeTileWorkspaceId");
A.run("addTileWorkspaceTab()");
const single = A.run("activeTileWorkspaceId");
A.run("switchTileWorkspace(" + JSON.stringify(keep) + ")");
A.calls.length = 0;
A.run("closeTileWorkspaceTab(" + JSON.stringify(single) + ")");
assert.equal(A.calls.includes("confirm"), false);
assert.equal(A.run("activeTileWorkspaceId"), keep, "closing a hidden one stays where it is");
const others = doc().workspaces.map((w) => w.id).filter((id) => id !== keep);
A.run("closeTileWorkspaceTab(" + JSON.stringify(others[0]) + ")");
assert.equal(doc().workspaces.length, 1);
A.run("closeTileWorkspaceTab(activeTileWorkspaceId)");
assert.equal(doc().workspaces.length, 1, "the last workspace stays");
hear(B);
flush();
assert.equal(B.run("activeTileWorkspaceId"), A.run("activeTileWorkspaceId"), "B rescued onto the one left");

// 8. At most MAX_TILE_WORKSPACES.
for (let i = 0; i < 20; i++) A.run("addTileWorkspaceTab()");
assert.equal(doc().workspaces.length, A.run("MAX_TILE_WORKSPACES"));
assert.ok(A.calls.some((c) => c.startsWith("toast:")));

// 9. Storage that fails: the tab runs on in memory, nothing is lost by
// switching, and the old keys are never written.
fresh();
const F = tab("F", { selectedBotId: "bot-a" });
grid(F, L("c1", "bot-a"));
F.run("persistTileLayout()");
failKeys.add("ratchet.tileWorkspaces.v1");
assert.equal(F.run("persistTileLayout()"), true, "nothing changed: what is stored is what was saved");
grid(F, S("f1", "horizontal", L("c1", "bot-a"), L("c2", "bot-b")));
assert.equal(F.run("persistTileLayout()"), false, "a save that does not read back");
grid(F, L("c1", "bot-a"));
F.run("addTileWorkspaceTab()");
const fw = F.run("activeTileWorkspaceId");
assert.notEqual(fw, "ws1", "added in memory");
grid(F, L("c7", "bot-c"));
F.run("switchTileWorkspace('ws1')");
assert.equal(shape(F.state.tileRoot), "chat:bot-a");
F.run("switchTileWorkspace(" + JSON.stringify(fw) + ")");
assert.equal(shape(F.state.tileRoot), "chat:bot-c", "the unsaved workspace kept its tree");
failKeys.clear();
assert.equal(F.run("persistTileLayout()"), true);
assert.equal(doc().workspaces.length, 2, "saved once storage has room");
assert.equal(writes.filter((w) => /:-?ratchet\.tileLayout(\.v2)?$/.test(w)).length, 0, "the old keys are never written or removed");
// This build's version with nothing usable in it: the tab seeds (here from
// nothing) and the next save replaces it.
fresh();
store.set("ratchet.tileWorkspaces.v1", JSON.stringify({ v: 1, workspaces: [{ id: "bad id" }] }));
const G = tab("G", { selectedBotId: "bot-b" });
assert.equal(G.state.tileRoot, null);
grid(G, L("g1", "bot-b"));
G.run("persistTileLayout()");
assert.equal(treeOf("ws1"), "chat:bot-b");

// A newer build's document (v: 3; this build writes 1, and 2 while a tree
// has a Webview tile): read as far as it can be understood, and never written
// over, whatever this tab does; its changes stay in memory.
fresh();
const future = JSON.stringify({ v: 3, workspaces: [{ id: "ws1", name: "Main", tileRoot: L("f1", "bot-a"), extra: 1 }, { id: "wf", name: "Future", tileRoot: L("f2", "bot-c"), focusedTileId: "f2" }], closed: [], newField: true });
store.set("ratchet.tileWorkspaces.v1", future);
writes.length = 0;
const N = tab("N", { selectedBotId: "bot-a" });
assert.deepEqual([...N.run("currentTileWorkspaces()").workspaces.map((w) => w.name)], ["Main", "Future"], "understood read-only");
assert.equal(shape(N.state.tileRoot), "chat:bot-a");
grid(N, S("sn", "horizontal", L("f1", "bot-a"), L("n2", "bot-b")));
assert.equal(N.run("persistTileLayout()"), false, "nothing saved");
N.promptAnswer = "Mine";
N.run("renameTileWorkspaceTab('ws1')");
assert.equal(N.run("currentTileWorkspaces()").workspaces[0].name, "Mine", "the rename holds in memory");
N.run("persistTileLayout()");
assert.equal(N.run("currentTileWorkspaces()").workspaces[0].name, "Mine", "and is not undone by the next save from the document it may not write");
N.run("addTileWorkspaceTab()");
N.run("switchTileWorkspace")("wf");
N.run("closeTileWorkspaceTab")("ws1");
assert.equal(store.get("ratchet.tileWorkspaces.v1"), future, "the newer document is untouched");
assert.equal(writes.filter((w) => /tileWorkspaces/.test(w)).length, 0, "not even written");
assert.equal(N.calls.filter((c) => c.startsWith("toast:")).length, 1, "the user is told once");
assert.match(N.calls.find((c) => c.startsWith("toast:")), /A newer Ratchet saved the tile layout/, "a newer version: told so");
// One it cannot understand at all: the tree of the app before workspaces, in
// memory, and still nothing written.
fresh();
store.set("ratchet.tileWorkspaces.v1", "{not json");
store.set("ratchet.tileLayout.v2", JSON.stringify({ v: 2, tileRoot: L("o1", "bot-b"), focusedTileId: "o1" }));
writes.length = 0;
const M = tab("M", { selectedBotId: "bot-b" });
assert.equal(shape(M.state.tileRoot), "chat:bot-b", "from the stage 2 tree");
M.run("addTileWorkspaceTab()");
M.run("persistTileLayout()");
assert.equal(store.get("ratchet.tileWorkspaces.v1"), "{not json");
assert.equal(writes.filter((w) => /tileWorkspaces/.test(w)).length, 0);
// Not told a newer Ratchet wrote it (backlog #85): it cannot be read.
assert.deepEqual(M.calls.filter((c) => c.startsWith("toast:")).map((c) => /cannot be read/.test(c) && !/newer/.test(c)), [true]);
// Nor for a version that is no newer build's (a string, 0, none, an array).
for (const bad of [{ v: "1", workspaces: [] }, { v: 0, workspaces: [] }, { workspaces: [] }, [1, 2, 3], 42]) {
  fresh();
  store.set("ratchet.tileWorkspaces.v1", JSON.stringify(bad));
  const J = tab("J", { selectedBotId: "bot-a" });
  grid(J, L("j1", "bot-a"));
  J.run("persistTileLayout()");
  assert.deepEqual(J.calls.filter((c) => c.startsWith("toast:")).map((c) => /cannot be read/.test(c)), [true], JSON.stringify(bad));
  assert.equal(store.get("ratchet.tileWorkspaces.v1"), JSON.stringify(bad));
}
`)
}

// The tabs in the header and the narrow switcher's menu: names, the active
// one, unread counts and waiting shows of hidden workspaces; the header
// redraws when those change.
func TestTileWorkspaceTabsVM(t *testing.T) {
	runTileWorkspacesVM(t, "tabs", `
fresh();
const A = tab("A", { selectedBotId: "bot-a" });
grid(A, S("s1", "horizontal", L("c1", "bot-a"), L("c2", "bot-b")));
A.run("persistTileLayout()");
let html = A.run("renderTileWorkspaceTabs()");
assert.match(html, /tile-ws-tabs is-single/);
assert.match(html, /data-action="tile-ws-add"/);
assert.doesNotMatch(html, /class="tile-ws-tab /, "one workspace: only its ＋");
A.run("addTileWorkspaceTab()");
grid(A, L("c3", "bot-c"));
A.run("persistTileLayout()");
A.state.unreadCountByBot.set("bot-a", 2);
A.state.unreadCountByBot.set("bot-b", 1);
A.state.unreadCountByBot.set("bot-c", 7);
A.state.botToolDots.set("bot-b", { kind: "files" });
html = A.run("renderTileWorkspaceTabs()");
const tabsHtml = html.split('class="tile-ws-tab ');
assert.equal(tabsHtml.length, 3, "two tabs");
assert.match(tabsHtml[1], /^"[^>]*data-ws-id="ws1"/);
assert.match(tabsHtml[1], /tile-ws-unread">3</, "hidden: its chats' unread replies, each bot once");
assert.match(tabsHtml[1], /tile-ws-dot/, "and the dot of a show waiting");
assert.match(tabsHtml[1], /Alpha, Bravo/, "its chats in the tooltip");
assert.match(tabsHtml[2], /^is-active/);
assert.doesNotMatch(tabsHtml[2], /tile-ws-unread|tile-ws-dot/, "the active one shows none");
assert.match(tabsHtml[2], /aria-selected="true"/);
assert.match(tabsHtml[2], /data-action="tile-ws-close"/);
// Crowded: the tabs scroll in their own strip, with an arrow over each end,
// and ＋ stays outside it.
assert.match(html, /<div class="tile-ws-bar">\s*<div class="tile-ws-strip">\s*<div class="tile-ws-tabs" role="tablist"/);
assert.match(html, /data-action="tile-ws-scroll" data-dir="-1"/);
assert.match(html, /data-action="tile-ws-scroll" data-dir="1"/);
assert.match(html, /›<\/button>\s*<\/div>\s*<button type="button" class="tile-ws-add"/, "＋ after the strip");
// Marks change: the sidebar's redraw redraws the header, once.
const h0 = A.headers;
A.run("syncTileWorkspaceMarks()");
assert.equal(A.headers, h0, "nothing changed since drawn");
A.state.unreadCountByBot.set("bot-a", 5);
A.run("syncTileWorkspaceMarks()");
assert.equal(A.headers, h0 + 1);
A.state.unreadCountByBot.set("bot-c", 9);
A.run("syncTileWorkspaceMarks()");
assert.equal(A.headers, h0 + 1, "the active workspace's unread does not mark a tab");
// Narrow: no header tabs; the switcher's menu has them, and its button a dot.
A.state.tileMode = "narrow";
assert.equal(A.run("renderTileWorkspaceTabs()"), "");
const menu = A.run("tileWorkspaceMenuHTML()");
assert.equal(menu.waiting, true);
assert.match(menu.items, /data-action="tile-ws-switch" data-ws-id="ws1"/);
assert.match(menu.items, /tile-ws-item active[^>]*data-ws-id="/);
assert.match(menu.items, /data-action="tile-ws-add"/);
assert.match(menu.items, /data-action="tile-ws-rename"/);
assert.match(menu.items, /data-action="tile-ws-close" data-ws-id="/);
A.state.unreadCountByBot.clear();
A.state.botToolDots.clear();
assert.equal(A.run("tileWorkspaceMenuHTML()").waiting, false);
A.state.tileMode = "wide";
assert.equal(A.run("tileWorkspaceMenuHTML()").items, "", "wide: not in the menu");
// Names are escaped.
A.promptAnswer = '<img src=x onerror=1>"x';
A.run("renameTileWorkspaceTab(activeTileWorkspaceId)");
const named = A.run("renderTileWorkspaceTabs()");
assert.doesNotMatch(named, /<img/, "never markup");
assert.match(named, /<span class="tile-ws-name">&lt;img src=x onerror=1&gt;&quot;x<\/span>/, "the tab's name");
assert.match(named, /title="&lt;img src=x onerror=1&gt;&quot;x · /, "the tab's title");
assert.match(named, /aria-label="Close workspace &lt;img src=x onerror=1&gt;&quot;x"/);
A.state.tileMode = "narrow";
const namedMenu = A.run("tileWorkspaceMenuHTML()").items;
assert.doesNotMatch(namedMenu, /<img/);
assert.match(namedMenu, /<span>▦ &lt;img src=x onerror=1&gt;&quot;x<\/span>/, "the menu's name");
A.state.tileMode = "wide";
`)
}

// A crowded header: the bar gives way first, the tabs keep a readable width
// (cut with an ellipsis), the strip scrolls with arrows laid over its ends.
func TestTileWorkspaceTabsCSS(t *testing.T) {
	rec := httptest.NewRecorder()
	Handler().ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/styles.css", nil))
	css := rec.Body.String()
	for _, re := range []string{
		`(?s)\.tile-ws-bar \{[^}]*flex: 0 1000 auto;[^}]*min-width: min\(12\.5em, 100%\);`,
		`(?s)\.tile-ws-tabs \{[^}]*overflow-x: auto;`,
		`(?s)\.tile-ws-tab \{[^}]*flex: 0 0 auto;[^}]*max-width: 11em;`,
		`(?s)\.tile-ws-name \{[^}]*text-overflow: ellipsis;`,
		`(?s)\.tile-ws-scroll \{[^}]*display: none;[^}]*position: absolute;`,
		`\.tile-ws-bar\.can-scroll-left \.tile-ws-scroll\.is-left,\s*\.tile-ws-bar\.can-scroll-right \.tile-ws-scroll\.is-right \{ display: inline-block; \}`,
	} {
		if !regexp.MustCompile(re).MatchString(css) {
			t.Errorf("styles.css missing %s", re)
		}
	}
	appJS, _ := appJSForVM(t)
	if !strings.Contains(appJS, "    case \"tile-ws-scroll\":\n      scrollTileWorkspaceStrip(Number(el.dataset.dir) || 1);") {
		t.Error("the strip's arrows must scroll it")
	}
	if !regexp.MustCompile(`(?s)function fitHeaderToWidth\(\) \{.*?\n  syncTileWorkspaceStrip\(\);\n\}`).MatchString(appJS) {
		t.Error("each header fit must sync the tab strip")
	}
}

// The workspaces are wired into the app: another tab's save is heard, the
// shortcuts listen, the tabs' drag and double-click are wired once at boot,
// the tab and menu clicks act, and the sidebar's redraws (unread replies, a
// bot's show) refresh the tabs' marks.
func TestTileWorkspacesWiring(t *testing.T) {
	appJS, slice := appJSForVM(t)
	storage := regexp.MustCompile(`window\.addEventListener\("storage", \(ev\) => \{\n(?:[^\n]*\n){0,4}?\s*if \(ev\.key === TILE_WORKSPACES_KEY\) adoptStoredTileWorkspaces\(\);\n\s*\}\);\n\s*wireTileWorkspaceTabDrag\(\);\n`)
	if !storage.MatchString(appJS) {
		t.Error("boot must hear other tabs' workspace saves and wire the tabs' drag")
	}
	if !regexp.MustCompile(`(?m)^document\.addEventListener\("keydown", tileShortcutKeydown\);$`).MatchString(appJS) {
		t.Error("the grid's shortcuts must listen for keydown")
	}
	for _, want := range []string{
		"case \"tile-ws-switch\":\n      closePaneMenu();\n      switchTileWorkspace(el.dataset.wsId);\n      break;",
		"case \"tile-ws-add\":\n      closePaneMenu();\n      addTileWorkspaceTab();\n      break;",
		"case \"tile-ws-rename\":\n      closePaneMenu();\n      renameTileWorkspaceTab(el.dataset.wsId);\n      break;",
		"case \"tile-ws-close\":\n      closePaneMenu();\n      closeTileWorkspaceTab(el.dataset.wsId);\n      break;",
	} {
		if !strings.Contains(appJS, want) {
			t.Errorf("click handler missing %q", want)
		}
	}
	if !strings.Contains(slice("function renderSidebar() {", "\n}\n"), "syncTileWorkspaceMarks();") {
		t.Error("renderSidebar must refresh the workspace tabs' marks")
	}
}

// Dragging a tab onto another moves it before or after that one; a
// double-click renames the active tab.
func TestTileWorkspaceTabDragVM(t *testing.T) {
	runTileWorkspacesVM(t, "tab drag", `
fresh();
const A = tab("A", { selectedBotId: "bot-a" });
grid(A, L("c1", "bot-a"));
A.run("persistTileLayout()");
A.run("addTileWorkspaceTab(); addTileWorkspaceTab(); addTileWorkspaceTab()");
const handlers = {};
A.document.addEventListener = (type, fn) => { handlers[type] = fn; };
A.$$ = () => [];
A.run("wireTileWorkspaceTabDrag()");
const ids = () => doc().workspaces.map((w) => w.id);
const tabEl = (id) => ({ dataset: { wsId: id }, classList: { add() {}, remove() {} }, getBoundingClientRect: () => ({ left: 100, width: 80 }), closest(sel) { return sel === ".tile-ws-tab" ? this : null; } });
const dt = () => { const d = new Map(); return { types: [], setData(k, v) { d.set(k, v); this.types = [...d.keys()]; }, getData: (k) => d.get(k) || "" }; };
const drag = (fromId, toId, x) => {
  const transfer = dt();
  handlers.dragstart({ target: tabEl(fromId), dataTransfer: transfer });
  let prevented = false;
  handlers.dragover({ target: tabEl(toId), dataTransfer: transfer, clientX: x, preventDefault() { prevented = true; } });
  assert.equal(prevented, true, "a tab is a drop target for a tab");
  handlers.drop({ target: tabEl(toId), dataTransfer: transfer, clientX: x, preventDefault() {} });
};
const [a, b, c, d] = ids();
drag(a, c, 170); // after c
assert.deepEqual(ids(), [b, c, a, d]);
drag(a, b, 110); // before b
assert.deepEqual(ids(), [a, b, c, d]);
drag(d, b, 170); // after b
assert.deepEqual(ids(), [a, b, d, c]);
drag(b, c, 110); // before c, from before it
assert.deepEqual(ids(), [a, d, b, c]);
drag(c, a, 110); // before the first
assert.deepEqual(ids(), [c, a, d, b]);
// Something else dragged over a tab (a file, a bot) is not taken.
let prevented = false;
handlers.dragover({ target: tabEl(a), dataTransfer: { types: ["Files"] }, clientX: 110, preventDefault() { prevented = true; } });
assert.equal(prevented, false);
// Double-click renames the active tab only.
A.promptAnswer = "Main";
const active = A.run("activeTileWorkspaceId");
const other = ids().find((id) => id !== active);
const nameOf = (id) => doc().workspaces.find((w) => w.id === id).name;
const before = nameOf(other);
handlers.dblclick({ target: { closest: () => ({ dataset: { wsId: other } }) } });
assert.equal(nameOf(other), before, "not a hidden one");
handlers.dblclick({ target: { closest: () => ({ dataset: { wsId: active } }) } });
assert.equal(nameOf(active), "Main");
`)
}

// Storage edges: a stored document settles the migration without the flag; a
// tab that has not settled adopts nothing; a heard save keeps what only this
// tab has; a closed workspace's tab lands on the one last shown; a locked
// Pod's terminal views are left to the sweep.
func TestTileWorkspacesStorageEdgesVM(t *testing.T) {
	runTileWorkspacesVM(t, "storage edges", `
// 1. Workspaces stored, flag missing (its write failed after the document
// stuck): the migration counts as done, so the tab saves.
fresh();
store.delete("ratchet.sidebarMigrated");
store.set("ratchet.tileWorkspaces.v1", JSON.stringify({ v: 1, workspaces: [{ id: "ws1", name: "Main", tileRoot: L("c1", "bot-a"), focusedTileId: "c1" }], closed: [] }));
const A = tab("A");
assert.equal(A.run("persistTileLayout()"), true, "a stored document settles the migration");

// 2. A tab that has not settled the migration takes no other tab's save.
fresh();
store.delete("ratchet.sidebarMigrated");
const U = tab("U", { selectedBotId: "bot-a" });
store.set("ratchet.tileWorkspaces.v1", JSON.stringify({ v: 1, workspaces: [{ id: "ws1", name: "Main", tileRoot: L("c1", "bot-a") }, { id: "wx", name: "Other", tileRoot: null }], closed: [] }));
hear(U);
assert.equal(U.run("currentTileWorkspaces()").workspaces.length, 1, "unsettled: nothing adopted");

// 3. A workspace added while storage is full stays through another tab's save.
fresh();
const P = tab("P", { selectedBotId: "bot-a" });
const Q = tab("Q", { selectedBotId: "bot-b" });
failKeys.add("ratchet.tileWorkspaces.v1");
P.run("addTileWorkspaceTab()");
const local = P.run("activeTileWorkspaceId");
assert.notEqual(local, "ws1");
failKeys.clear();
Q.promptAnswer = "Renamed";
Q.run("renameTileWorkspaceTab('ws1')");
hear(P);
assert.equal(P.run("activeTileWorkspaceId"), local, "P stays on its own workspace");
assert.deepEqual([...P.run("currentTileWorkspaces()").workspaces.map((w) => w.name)], ["Renamed", "Workspace 2"]);

// 4. A tab whose workspace was closed elsewhere shows the one last shown.
fresh();
const X = tab("X", { selectedBotId: "bot-a" });
X.run("addTileWorkspaceTab()");
const w2 = X.run("activeTileWorkspaceId");
X.run("addTileWorkspaceTab()");
const w3 = X.run("activeTileWorkspaceId");
const Y = tab("Y", { selectedBotId: "bot-b" });
assert.equal(Y.run("activeTileWorkspaceId"), w3);
X.run("switchTileWorkspace")(w2);
X.run("closeTileWorkspaceTab")(w3);
hear(Y);
flush();
assert.equal(Y.run("activeTileWorkspaceId"), w2, "the last shown, not the first");
// A rescue with its workspace still there does nothing.
X.run("switchTileWorkspace")("ws1");
Y.run("rescueClosedTileWorkspace()");
assert.equal(Y.run("activeTileWorkspaceId"), w2);

// 5. Closing a workspace whose Pod is locked deletes no tmux view.
fresh();
const K = tab("K", { selectedBotId: "bot-a" });
K.run("addTileWorkspaceTab()");
grid(K, S("s9", "horizontal", L("c9", "bot-b"), T("t9")));
K.confirmAnswer = true;
K.isPodLocked = () => true;
K.run("closeTileWorkspaceTab(activeTileWorkspaceId)");
assert.equal(K.run("activeTileWorkspaceId"), "ws1");
assert.deepEqual(K.apiCalls, [], "a locked Pod's views are left to the sweep");
// Nor on a Pod where this user is only a viewer (the server would refuse it, 403).
fresh();
const VW = tab("VW", { selectedBotId: "bot-a" });
VW.run("addTileWorkspaceTab()");
grid(VW, S("sw", "horizontal", L("cw", "bot-b"), S("sw2", "vertical", T("tw1"), { type: "leaf", id: "tw2", kind: "terminal", podId: "pod-2" })));
VW.confirmAnswer = true;
VW.viewerPods.add("pod-1");
VW.run("closeTileWorkspaceTab(activeTileWorkspaceId)");
assert.deepEqual(VW.apiCalls, ["DELETE /api/pods/pod-2/terminal/views/tw2"], "a viewer's Pod: no DELETE; an editor's: deleted");

// 5b. A closed workspace's terminal views are deleted on the Pod each tile is
// on: a following tile's is its workspace's focused chat's Pod (hidden) or
// its live controller's (shown), not the Pod stored in the leaf; a view a
// remaining workspace still uses stays.
fresh();
const V = tab("V", { selectedBotId: "bot-a" });
V.run("addTileWorkspaceTab()");
const hiddenWs = V.run("activeTileWorkspaceId");
grid(V, S("sv", "horizontal", L("cd", "bot-d"), { ...T("tf"), follow: true }));
V.run("persistTileLayout()");
V.run("switchTileWorkspace")("ws1");
V.confirmAnswer = true;
V.run("closeTileWorkspaceTab")(hiddenWs);
assert.deepEqual(V.apiCalls, ["DELETE /api/pods/pod-2/terminal/views/tf"], "hidden: its focused chat's Pod");
V.apiCalls.length = 0;
// With two chats on two Pods, it is the focused chat's Pod, not the first chat's.
V.run("addTileWorkspaceTab()");
const twoChatWs = V.run("activeTileWorkspaceId");
V.state.tileRoot = S("st", "horizontal", S("st2", "vertical", L("cx", "bot-a"), L("cy", "bot-d")), { ...T("tf2"), follow: true });
V.state.focusedTileId = "cy";
V.state.selectedBotId = "bot-d";
V.run("persistTileLayout()");
V.run("switchTileWorkspace")("ws1");
V.run("closeTileWorkspaceTab")(twoChatWs);
assert.deepEqual(V.apiCalls, ["DELETE /api/pods/pod-2/terminal/views/tf2"], "hidden, two chats: the focused one's Pod");
V.apiCalls.length = 0;
V.run("addTileWorkspaceTab()");
grid(V, S("sv2", "horizontal", L("ca", "bot-a"), { ...T("tg"), follow: true }));
V.termCtrls.set("tg", { podId: "pod-2" });
V.run("closeTileWorkspaceTab(activeTileWorkspaceId)");
assert.deepEqual(V.apiCalls, ["DELETE /api/pods/pod-2/terminal/views/tg"], "shown: the Pod its live terminal is on");
V.apiCalls.length = 0;
V.run("addTileWorkspaceTab()");
const sharedWs = V.run("activeTileWorkspaceId");
grid(V, S("sv3", "horizontal", L("cb", "bot-b"), S("sv4", "vertical", T("tq"), T("tr"))));
V.run("persistTileLayout()");
V.run("switchTileWorkspace")("ws1");
grid(V, S("sv5", "horizontal", L("c0", "bot-a"), T("tq")));
V.run("closeTileWorkspaceTab")(sharedWs);
assert.deepEqual(V.apiCalls, ["DELETE /api/pods/pod-1/terminal/views/tr"], "a view still used in another workspace stays");

// 5c. The close goes by the freshest stored copy: a terminal another tab
// added to the workspace, unheard here, is counted and its view deleted.
fresh();
const P2 = tab("P2", { selectedBotId: "bot-a" });
P2.run("addTileWorkspaceTab()");
const fw = P2.run("activeTileWorkspaceId");
P2.run("switchTileWorkspace")("ws1");
const Q2 = tab("Q2", { selectedBotId: "bot-b" });
Q2.run("switchTileWorkspace")(fw);
grid(Q2, S("sq", "horizontal", L("cq", "bot-b"), T("tb")));
Q2.run("persistTileLayout()");
P2.confirmAnswer = true;
P2.run("closeTileWorkspaceTab")(fw);
assert.ok(P2.calls.includes("confirm"), "asked: it holds two tiles now");
assert.deepEqual(P2.apiCalls, ["DELETE /api/pods/pod-1/terminal/views/tb"]);

// 6. A tab that slept through a close cannot bring the workspace back, even
// after more closes than the closed list remembers.
fresh();
const Z = tab("Z", { selectedBotId: "bot-a" });
Z.run("addTileWorkspaceTab()");
const zw = Z.run("activeTileWorkspaceId");
const O = tab("O", { selectedBotId: "bot-b" });
O.run("switchTileWorkspace")("ws1");
O.run("closeTileWorkspaceTab")(zw);
for (let i = 0; i < 70; i++) {
  O.run("addTileWorkspaceTab()");
  O.run("closeTileWorkspaceTab(activeTileWorkspaceId)");
}
assert.ok(!doc().closed.includes(zw), "its id has left the closed list");
grid(Z, S("sz", "horizontal", L("cz", "bot-a"), T("tz")));
Z.run("persistTileLayout()");
assert.ok(!doc().workspaces.some((w) => w.id === zw), "not brought back by the sleeping tab's save");
flush();
assert.equal(Z.run("activeTileWorkspaceId"), "ws1", "the sleeping tab moves to a workspace that is there");

// 6b. A switch reads the stored document again, not this tab's copy: a tab
// that missed another tab's storage event shows the newer tree and its next
// save does not write its stale one over it (backlog #85, m25).
fresh();
const SA = tab("SA", { selectedBotId: "bot-a" });
SA.run("addTileWorkspaceTab()");
const sw2 = SA.run("activeTileWorkspaceId");
grid(SA, L("old1", "bot-a"));
SA.run("persistTileLayout()");
SA.run("switchTileWorkspace")("ws1");
const SB2 = tab("SB2", { selectedBotId: "bot-b" });
SB2.run("switchTileWorkspace")(sw2);
grid(SB2, S("nw", "horizontal", L("new1", "bot-b"), T("tnew")));
SB2.run("persistTileLayout()");
// SA never hears it.
SA.run("switchTileWorkspace")(sw2);
assert.equal(shape(SA.state.tileRoot), "h(chat:bot-b,terminal@pod-1)", "the newer tree, read at the switch");
SA.run("persistTileLayout()");
assert.equal(treeOf(sw2), "h(chat:bot-b,terminal@pod-1)", "not written over by a stale copy");

// 7. Pending ids stay bounded while writes fail (backlog #85): a workspace
// added and closed here is pending no more, so 30 add+close pairs leave none.
fresh();
const PB = tab("PB", { selectedBotId: "bot-a" });
failKeys.add("ratchet.tileWorkspaces.v1");
for (let i = 0; i < 30; i++) {
  PB.run("addTileWorkspaceTab()");
  PB.run("closeTileWorkspaceTab(activeTileWorkspaceId)");
}
assert.equal(PB.run("pendingTileWorkspaceIds.size"), 0, "closed here: nothing left pending");
for (let i = 0; i < 20; i++) PB.run("addTileWorkspaceTab()");
assert.ok(PB.run("pendingTileWorkspaceIds.size") <= PB.run("MAX_TILE_WORKSPACES"), "never more than the workspaces it holds");
failKeys.clear();
PB.run("persistTileLayout()");
assert.equal(PB.run("pendingTileWorkspaceIds.size"), 0, "stored: none pending");
assert.equal(PB.calls.filter((c) => /could not be kept/.test(c)).length, 0, "nothing was lost");

// 8. A tab's unsaved workspace when other tabs fill the store to 12 meanwhile
// (backlog #85): it cannot be kept, and the user is told (once); the tab
// moves to a workspace that is there and never adds it back.
fresh();
const QA = tab("QA", { selectedBotId: "bot-a" });
QA.run("persistTileLayout()");
failKeys.add("ratchet.tileWorkspaces.v1");
QA.run("addTileWorkspaceTab()");
const unsaved = QA.run("activeTileWorkspaceId");
QA.promptAnswer = "Mine";
QA.run("renameTileWorkspaceTab(activeTileWorkspaceId)");
grid(QA, S("qa", "horizontal", L("qa1", "bot-a"), T("tqa")));
failKeys.clear();
const QB = tab("QB", { selectedBotId: "bot-b" });
for (let i = 0; i < 11; i++) QB.run("addTileWorkspaceTab()");
assert.equal(doc().workspaces.length, 12, "the store is full");
QA.calls.length = 0;
hear(QA);
flush();
const lost = QA.calls.filter((c) => c.startsWith("toast:"));
assert.equal(lost.length, 1, "told once");
assert.match(lost[0], /"Mine" could not be kept: other tabs filled all 12 workspaces/);
assert.equal(QA.run("pendingTileWorkspaceIds.size"), 0);
assert.notEqual(QA.run("activeTileWorkspaceId"), unsaved, "moved to a workspace that is there");
QA.run("persistTileLayout()");
assert.ok(!doc().workspaces.some((w) => w.id === unsaved), "never added back");
assert.equal(doc().workspaces.length, 12);
assert.equal(QA.calls.filter((c) => c.startsWith("toast:")).length, 1, "and not told again");
`)
}

// The grid's shortcuts act only outside text fields and terminals, with no
// menu, modal or drag in the way, and then always take the key from the
// browser (Alt+Left would go back in history).
func TestTileShortcutsVM(t *testing.T) {
	runTileWorkspacesVM(t, "shortcuts", `
fresh();
const A = tab("A", { selectedBotId: "bot-a" });
// a | b
//   | t
grid(A, S("s1", "horizontal", L("a", "bot-a"), S("s2", "vertical", L("b", "bot-b"), T("t"))));
A.run("persistTileLayout()");
const body = { tagName: "BODY", closest: () => null };
const key = (k, mods = {}, target = body) => {
  const e = { key: k, code: "", altKey: true, ctrlKey: false, metaKey: false, shiftKey: false, repeat: false, isComposing: false, defaultPrevented: false, target, ...mods, prevented: false };
  e.preventDefault = () => { e.prevented = true; };
  A.calls.length = 0;
  A.run("tileShortcutKeydown")(e);
  return e;
};
let e = key("ArrowRight");
assert.equal(e.prevented, true);
assert.deepEqual(A.calls, ["focus:b"]);
e = key("ArrowLeft");
assert.equal(e.prevented, true, "taken from the browser even with no tile there");
assert.deepEqual(A.calls, []);
A.state.focusedTileId = "b";
key("ArrowDown");
assert.deepEqual(A.calls, ["focus:t"]);
A.state.focusedToolTileId = "t";
key("ArrowLeft");
assert.deepEqual(A.calls, ["focus:a"], "from the focused tool tile");
key("w", { code: "KeyW" });
assert.deepEqual(A.calls, ["close:t"], "Alt+W closes the focused tool tile");
e = key("w", { code: "KeyW", repeat: true });
assert.equal(e.prevented, true);
assert.deepEqual(A.calls, [], "not again on key repeat");
A.state.focusedToolTileId = "";
key("w", { code: "KeyW" });
assert.deepEqual(A.calls, ["close:b"], "else the focused chat");
// A tool tile tucked away is not the one closed or moved from.
A.state.tileMode = "tucked"; A.state.tileCollapsed = true; A.state.focusedToolTileId = "t";
A.tiledRootNode = () => A.run("chatOnlyTileTree(state.tileRoot)");
key("w", { code: "KeyW" });
assert.deepEqual(A.calls, ["close:b"]);
key("ArrowLeft");
assert.deepEqual(A.calls, ["focus:a"]);
A.state.tileMode = "wide"; A.state.tileCollapsed = false; A.state.focusedToolTileId = ""; A.tiledRootNode = () => A.state.tileRoot;
// One tile at a time: step through the tiles in order.
A.state.tileMode = "narrow"; A.state.tileCollapsed = true; A.state.focusedTileId = "a";
key("ArrowRight");
assert.deepEqual(A.calls, ["show:b"]);
key("ArrowDown");
assert.deepEqual(A.calls, ["show:b"]);
key("ArrowLeft");
assert.deepEqual(A.calls, [], "no tile before the first");
A.state.focusedTileId = "b";
key("ArrowUp");
assert.deepEqual(A.calls, ["show:a"]);
A.state.tileMode = "wide"; A.state.tileCollapsed = false;
// Workspaces.
A.run("addTileWorkspaceTab()");
const w2 = A.run("activeTileWorkspaceId");
e = key("PageDown", { ctrlKey: true });
assert.equal(e.prevented, true);
assert.equal(A.run("activeTileWorkspaceId"), "ws1", "wraps to the first");
key("PageUp", { ctrlKey: true });
assert.equal(A.run("activeTileWorkspaceId"), w2);
// Not ours: other keys, a text field, a terminal, a menu, a modal, a drag,
// a key another handler took, an IME composition.
const field = (tagName, extra = {}) => ({ tagName, closest: () => null, ...extra });
const notTaken = (e) => { assert.equal(e.prevented, false); assert.deepEqual(A.calls, []); };
notTaken(key("ArrowRight", { altKey: false }));
notTaken(key("ArrowRight", { shiftKey: true }));
notTaken(key("PageDown", { ctrlKey: true, altKey: false }));
for (const t of [field("INPUT"), field("TEXTAREA"), field("SELECT"), field("DIV", { isContentEditable: true }), { tagName: "DIV", closest: (sel) => (sel.includes(".xterm") ? {} : null) }]) {
  notTaken(key("PageDown", { ctrlKey: true }, t));
  A.document.activeElement = t;
  notTaken(key("PageDown", { ctrlKey: true }));
  A.document.activeElement = null;
}
A.state.paneMenuOpen = true; notTaken(key("PageDown", { ctrlKey: true })); A.state.paneMenuOpen = false;
A.state.userMenuOpen = true; notTaken(key("PageDown", { ctrlKey: true })); A.state.userMenuOpen = false;
A.contextMenu = {}; notTaken(key("PageDown", { ctrlKey: true })); A.contextMenu = null;
A.activeWsContextMenu = {}; notTaken(key("PageDown", { ctrlKey: true })); A.activeWsContextMenu = null;
A.isModalOpen = () => true; notTaken(key("PageDown", { ctrlKey: true })); A.isModalOpen = () => false;
A.document.body = { classList: { contains: (c) => c === "ws-resizing" } }; notTaken(key("PageDown", { ctrlKey: true })); A.document.body = undefined;
notTaken(key("PageDown", { ctrlKey: true, defaultPrevented: true }));
notTaken(key("PageDown", { ctrlKey: true, isComposing: true }));
assert.equal(A.run("activeTileWorkspaceId"), w2, "none of those switched");
`)
}

// Closing a terminal tile deletes its tmux view only where the user may: not
// on a locked Pod, and not on one where they are only a viewer (the server
// refuses it with 403; backlog #85). The view is then left to the Pod's sweep.
func TestCloseTerminalTileDeletesViewOnlyForEditorsVM(t *testing.T) {
	_, slice := appJSForVM(t)
	nodeBin := findNodeBinary()
	if nodeBin == "" {
		t.Skip("node binary not available")
	}
	code := tilesScriptForVM(t) + "\n" + slice("// Removes a tool tile from the grid", "function focusTile(")
	script := `
const assert = require("node:assert/strict");
const vm = require("node:vm");
const calls = [];
const sb = {
  state: { tileRoot: null, focusedTileId: "c", focusedToolTileId: "", narrowTileId: "", pods: [{ id: "p1" }, { id: "p2" }, { id: "p3" }] },
  getTerminalTileCtrl: () => null,
  toolTilePodId: (leaf) => leaf.podId,
  isPodLocked: (p) => p.id === "p3",
  isPodEditorOrOwner: (p) => p.id !== "p2",
  showNarrowChat: () => {},
  disposeMountedTileEl: () => {},
  persistTileLayout: () => {},
  renderMain: () => {},
  api: (url, o) => { calls.push(o.method + " " + url); return Promise.resolve({}); },
};
vm.createContext(sb);
vm.runInContext(process.env.SEC_CODE, sb);
const t = (id, podId) => ({ type: "leaf", id, kind: "terminal", podId });
for (const [podId, want] of [["p1", ["DELETE /api/pods/p1/terminal/views/t"]], ["p2", []], ["p3", []]]) {
  calls.length = 0;
  const leaf = t("t", podId);
  sb.state.tileRoot = { type: "split", id: "s", dir: "horizontal", ratio: 0.5, a: { type: "leaf", id: "c", botId: "b" }, b: leaf };
  vm.runInContext("closeToolTile", sb)(leaf);
  assert.equal(sb.state.tileRoot.id, "c", podId + ": the tile closes either way");
  assert.deepEqual(calls, want, podId);
}
console.log("ok");
`
	cmd := exec.Command(nodeBin, "-e", script)
	cmd.Env = append(os.Environ(), "SEC_CODE="+code)
	out, err := cmd.CombinedOutput()
	if err != nil || !strings.Contains(string(out), "ok") {
		t.Fatalf("close terminal tile VM test failed: %v\n%s", err, out)
	}
}

// The tab strip, run in a VM with a stand-in strip (backlog #85, m12-m15,
// m23): a redraw puts the strip back where it was and never brings the active
// tab into view against the user's scrolling; a switch, or the strip's width
// changing, does; the arrows show on the sides with more tabs and scroll that
// way; a single workspace's ＋ is laid out without the strip's scrolling.
func TestTileWorkspaceStripVM(t *testing.T) {
	_, slice := appJSForVM(t)
	nodeBin := findNodeBinary()
	if nodeBin == "" {
		t.Skip("node binary not available")
	}
	code := slice("// The tab strip's scroll position across header redraws", "// The workspaces in a narrow window's tile switcher menu")
	script := `
const assert = require("node:assert/strict");
const vm = require("node:vm");
// 12 tabs of 100 px in a 300 px strip.
const makeStrip = (activeIndex) => {
  const bar = { cls: new Set(), classList: { toggle(c, on) { on ? bar.cls.add(c) : bar.cls.delete(c); } } };
  const strip = {
    scrollWidth: 1200, clientWidth: 300, scrollLeft: 0, dataset: {},
    addEventListener(type, fn) { if (type === "scroll") strip.onscroll = fn; },
    closest: () => bar,
    parentElement: bar,
    getBoundingClientRect: () => ({ left: 0, width: strip.clientWidth }),
    querySelector: (sel) => (sel === ".tile-ws-tab.is-active" ? { getBoundingClientRect: () => ({ left: activeIndex * 100 - strip.scrollLeft, width: 100 }) } : null),
  };
  return { strip, bar };
};
let live = null;
const sb = {
  activeTileWorkspaceId: "w0",
  document: { querySelector: (sel) => (sel === "#header .tile-ws-tabs:not(.is-single)" ? live && live.strip : null) },
  Math, Number,
};
vm.createContext(sb);
vm.runInContext(process.env.SEC_CODE, sb);
const sync = () => vm.runInContext("syncTileWorkspaceStrip()", sb);
const userScroll = (s, x) => { s.strip.scrollLeft = x; s.strip.onscroll(); };
// First draw, active tab 0: at the start; only the right arrow.
live = makeStrip(0);
sync();
assert.equal(live.strip.scrollLeft, 0);
assert.deepEqual([...live.bar.cls], ["can-scroll-right"]);
// The user scrolls to the middle: both arrows.
userScroll(live, 450);
assert.deepEqual([...live.bar.cls].sort(), ["can-scroll-left", "can-scroll-right"]);
// A redraw (an unread reply): a new strip, put back where the user left it,
// not brought back to the active tab.
live = makeStrip(0);
sync();
assert.equal(live.strip.scrollLeft, 450, "a redraw keeps the user's scroll");
sync();
assert.equal(live.strip.scrollLeft, 450, "and another sync does not fight it");
// A switch to the last tab brings it into view (clear of the arrow).
sb.activeTileWorkspaceId = "w11";
live = makeStrip(11);
sync();
assert.equal(live.strip.scrollLeft, 1200 + 30 - 300, "the active tab in view");
assert.deepEqual([...live.bar.cls], ["can-scroll-left"], "only the left arrow at the end");
// The arrows scroll their way: left by 80% of the strip, right back.
vm.runInContext("scrollTileWorkspaceStrip(-1)", sb);
assert.equal(live.strip.scrollLeft, 930 - 240);
vm.runInContext("scrollTileWorkspaceStrip(1)", sb);
assert.equal(live.strip.scrollLeft, 900, "clamped to the end");
vm.runInContext("scrollTileWorkspaceStrip(-1)", sb);
vm.runInContext("scrollTileWorkspaceStrip(-1)", sb);
vm.runInContext("scrollTileWorkspaceStrip(-1)", sb);
vm.runInContext("scrollTileWorkspaceStrip(-1)", sb);
assert.equal(live.strip.scrollLeft, 0, "clamped to the start");
// The strip's width changing brings the active tab into view again.
live.strip.onscroll();
live.strip.clientWidth = 400;
sync();
assert.equal(live.strip.scrollLeft, 1200 + 30 - 400);
console.log("ok");
`
	cmd := exec.Command(nodeBin, "-e", script)
	cmd.Env = append(os.Environ(), "SEC_CODE="+code)
	out, err := cmd.CombinedOutput()
	if err != nil || !strings.Contains(string(out), "ok") {
		t.Fatalf("tab strip VM test failed: %v\n%s", err, out)
	}
	rec := httptest.NewRecorder()
	Handler().ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/styles.css", nil))
	if !strings.Contains(rec.Body.String(), ".tile-ws-tabs.is-single { flex: 0 0 auto; overflow: visible; }") {
		t.Error("styles.css: a single workspace's ＋ must not take the strip's shrinking, scrolling layout")
	}
}
