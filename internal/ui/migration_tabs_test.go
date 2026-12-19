package ui

import (
	"os"
	"os/exec"
	"strings"
	"testing"
)

// Two tabs and the old right sidebar's one-time migration: a tab that loaded
// its tree before another tab migrated never saves that tree over the
// migrated one (it saves nothing until it has settled the migration); seeing
// the flag, it takes the stored tree, keeping the chat it shows; the migrating
// tab stores the tree before the flag. Each interleaving is run in turn on two
// VM contexts sharing one localStorage. A tab still running the app from
// before tool tiles saves its chat-only tree under the old key, which the new
// code reads only as the seed, before its first save.
func TestSidebarMigrationAcrossTabsVM(t *testing.T) {
	_, slice := appJSForVM(t)
	nodeBin := findNodeBinary()
	if nodeBin == "" {
		t.Skip("node binary not available for the two-tab migration VM test")
	}
	code := strings.Join([]string{
		tilesScriptForVM(t),
		slice("const CHAT_TILE_LAYOUT_KEY = ", "const CHAT_TILE_RESIZER_PX"),
		`const WS_TILE_LAYOUT_KEY = "ratchet.wsTileLayout";`,
		`const SIDEBAR_MIGRATED_KEY = "ratchet.sidebarMigrated";`,
		slice("// The workspaces this tab knows", "// ---------------------------------------------------------------------------\n// 1c."),
		slice("// 1c. Tool tiles", "// The grid's layout mode for `root`"),
		"function __listenStorage() {\n" + slice("  window.addEventListener(\"storage\", (ev) => {\n    if (ev.key === SIDEBAR_MIGRATED_KEY", "\n  });") + "\n  });\n}",
	}, "\n")
	script := `
const assert = require("node:assert/strict");
const vm = require("node:vm");
const store = new Map();
const writes = [];
// Keys whose writes are dropped, as the app's storageSet drops a write that
// throws (a full storage): the other keys are still written.
const failKeys = new Set();
const pods = [{ id: "pod-1", bots: [{ id: "bot-a" }, { id: "bot-b" }] }];
const microtasks = [];
const flush = () => { while (microtasks.length) microtasks.shift()(); };
const tab = (name, selectedBotId) => {
  const sess = new Map();
  const sb = {
    name,
    state: { tileRoot: null, focusedTileId: "", focusedToolTileId: "", narrowTileId: "", selectedBotId, pods: [], me: { username: "u" }, podPreviewEnabled: false, podPreviewCdpEnabled: false },
    window: { innerWidth: 1600, addEventListener: (type, fn) => { if (type === "storage") sb.onStorage = fn; } },
    document: { documentElement: { clientWidth: 0 } },
    initialDeepLinkHandled: false,
    renders: 0,
    queueMicrotask: (fn) => microtasks.push(fn),
    storageGet: (k) => (store.has(k) ? store.get(k) : null),
    storageSet: (k, v) => { writes.push(name + ":" + k); if (!failKeys.has(k)) store.set(k, String(v)); },
    storageRemove: (k) => { writes.push(name + ":-" + k); store.delete(k); },
    sessionStorageGet: (k) => (sess.has(k) ? sess.get(k) : null),
    sessionStorageSet: (k, v) => sess.set(k, String(v)),
    sidebarCollapsed: () => true,
    tileFollowPodId: () => (sb.state.selectedBotId ? "pod-1" : ""),
    findBot: (id) => pods[0].bots.find((b) => b.id === id) || null,
    findPodForBot: () => pods[0],
    // What refreshPods' reconcile does to storage: saves the tree.
    reconcileTileTreeWithPods: () => vm.runInContext("persistTileLayout()", sb),
    renderSidebar: () => {}, renderMain: () => { sb.renders++; }, ensureVisibleTileThreadsLoaded: async () => {}, sendPresence: () => {},
  };
  vm.createContext(sb);
  vm.runInContext(process.env.SEC_CODE, sb); // module load: reads the flag, then the tree
  sb.run = (src) => vm.runInContext(src, sb);
  return sb;
};
// The stored tree: workspace 1's in the workspaces document.
const stored = () => { const d = JSON.parse(store.get("ratchet.tileWorkspaces.v1") || "null"); const t = d ? d.workspaces.find((w) => w.id === "ws1") : null; const s = (n) => !n ? "-" : n.type === "split" ? n.dir[0] + "(" + s(n.a) + "," + s(n.b) + ")" : n.kind ? n.kind : "chat:" + n.botId; return t ? s(t.tileRoot) : "none"; };
const shape = (sb) => { const s = (n) => !n ? "-" : n.type === "split" ? n.dir[0] + "(" + s(n.a) + "," + s(n.b) + ")" : n.kind ? n.kind : "chat:" + n.botId; return s(sb.state.tileRoot); };
const fresh = () => {
  store.clear(); writes.length = 0; microtasks.length = 0;
  store.set("ratchet.wsTileLayout", JSON.stringify({ root: { type: "leaf", id: "w1", tool: "files" }, lastFocusedTool: "files" }));
};
// Boot up to refreshPods: the Pods arrive and the grid gets its chat.
const boot = (sb) => {
  sb.state.pods = pods;
  if (!sb.state.tileRoot) sb.run('state.tileRoot = createTileLeaf(state.selectedBotId, "pod-1"); state.focusedTileId = state.tileRoot.id;');
};
const migrate = (sb) => sb.run("migrateSidebarToTilesOnce()");

// 1. The race seen in the browser: B loads with A, A migrates, then B saves
// (its reconcile) and only then reaches its migration check.
fresh();
let A = tab("A", "bot-a"), B = tab("B", "bot-a");
boot(B);
B.run("persistTileLayout()");
assert.equal(store.has("ratchet.tileWorkspaces.v1"), false, "an unsettled tab saves nothing");
boot(A);
assert.equal(migrate(A), true);
assert.equal(stored(), "h(chat:bot-a,files)");
assert.deepEqual(writes.filter((w) => w.startsWith("A:")), ["A:ratchet.tileWorkspaces.v1", "A:ratchet.sidebarMigrated"], "the tree is stored before the flag");
B.run("persistTileLayout()"); // B's reconcile
assert.equal(stored(), "h(chat:bot-a,files)", "B's stale tree is not saved over A's");
assert.equal(shape(B), "chat:bot-a", "B takes the stored tree once its turn ends");
flush();
assert.equal(shape(B), "h(chat:bot-a,files)", "B took A's migrated tree");
assert.equal(migrate(B), false);
B.run("persistTileLayout()");
assert.equal(stored(), "h(chat:bot-a,files)", "and saves it from then on");
assert.equal(B.run("tileLayoutMigrationSettled"), true);

// 2. B reaches its migration check first (no save before it): it takes the
// stored tree there, keeping the chat it shows.
fresh();
A = tab("A", "bot-a"); B = tab("B", "bot-b");
boot(A); boot(B);
assert.equal(migrate(A), true);
assert.equal(migrate(B), false);
assert.equal(shape(B), "h(chat:bot-b,files)", "B keeps its chat in A's migrated grid");
assert.equal(stored(), "h(chat:bot-b,files)");
flush();
assert.equal(shape(B), "h(chat:bot-b,files)", "a queued take is a no-op once settled");

// 3. After the take B's edits are saved as usual; A's are too (the general
// two-tab case is last writer wins, but the tools are in both).
B.run('state.tileRoot = { type: "split", id: "s9", dir: "vertical", ratio: 0.5, a: state.tileRoot, b: createTileLeaf("bot-a", "pod-1") }');
B.run("persistTileLayout()");
assert.equal(stored(), "v(h(chat:bot-b,files),chat:bot-a)");

// 4. A tab loaded after the flag is settled at once and saves.
const C = tab("C", "bot-a");
assert.equal(C.run("tileLayoutMigrationSettled"), true);
assert.equal(shape(C), "v(h(chat:bot-b,files),chat:bot-a)", "it loaded the migrated tree");

// 5. No other tab: an unsettled tab saves nothing until its own migration
// runs; a wait (no Pod yet) keeps it unsettled; nothing to move settles it.
fresh();
A = tab("A", "");
A.state.pods = pods;
A.run('state.tileRoot = createTileLeaf("", "pod-1")');
A.run("persistTileLayout()");
assert.equal(migrate(A), false, "a wait");
A.run("persistTileLayout()");
assert.equal(store.has("ratchet.tileWorkspaces.v1"), false);
assert.equal(store.has("ratchet.sidebarMigrated"), false);
store.delete("ratchet.wsTileLayout");
assert.equal(migrate(A), false, "nothing to move");
assert.equal(stored(), "chat:", "its own tree is saved");
assert.equal(store.get("ratchet.sidebarMigrated"), "1");

// 6. Both tabs migrate before either sees the flag: each stores a migrated
// tree, so whichever is saved last still has the tools.
fresh();
A = tab("A", "bot-a"); B = tab("B", "bot-b");
boot(A); boot(B);
const flagThenTree = store.get("ratchet.sidebarMigrated");
assert.equal(flagThenTree, undefined);
const getBefore = B.storageGet;
const staleReads = { "ratchet.sidebarMigrated": 1, "ratchet.tileWorkspaces.v1": 1 };
B.storageGet = (k) => (staleReads[k] > 0 && staleReads[k]-- > 0 ? null : getBefore(k)); // B read the flag and the workspaces just before A wrote them
assert.equal(migrate(A), true);
assert.equal(migrate(B), true);
B.storageGet = getBefore;
assert.equal(stored(), "h(chat:bot-b,files)");

// 7. A take after the first render re-renders the tab.
fresh();
A = tab("A", "bot-a"); B = tab("B", "bot-a");
boot(A); boot(B);
B.initialDeepLinkHandled = true;
assert.equal(migrate(A), true);
B.run("persistTileLayout()");
flush();
assert.equal(B.renders, 1, "B shows the taken tree");

// 7b. A tab that saves nothing and checks nothing still takes the migrated
// tree when the flag's storage event arrives.
fresh();
A = tab("A", "bot-a"); B = tab("B", "bot-b");
boot(A); boot(B);
B.run("__listenStorage()");
assert.equal(migrate(A), true);
B.onStorage({ key: "ratchet.someOtherKey", newValue: "{}" });
flush();
assert.equal(shape(B), "chat:bot-b", "another key's event changes nothing");
B.onStorage({ key: "ratchet.sidebarMigrated", newValue: "1" });
flush();
assert.equal(shape(B), "h(chat:bot-b,files)", "the flag's event: B took A's migrated tree");

// 8. A tab still running the old app (no tool tiles, no flag, the old key).
const oldSave = (botId) => store.set("ratchet.tileLayout", JSON.stringify({ v: 1, tileRoot: { type: "leaf", id: "o-" + botId, botId, podId: "pod-1" }, focusedTileId: "o-" + botId }));
fresh();
oldSave("bot-a"); // what the old app saved before the upgrade
A = tab("A", "");
assert.equal(shape(A), "chat:bot-a", "the old key seeds the first load");
assert.equal(A.state.selectedBotId, "bot-a");
boot(A);
assert.equal(migrate(A), true);
assert.equal(stored(), "h(chat:bot-a,files)", "seeded tree plus the migrated tools, under the new key");
oldSave("bot-b"); // the old tab saves after the upgrade (a bot picked there)
assert.equal(stored(), "h(chat:bot-a,files)", "the old tab cannot touch the new key");
B = tab("B", "");
assert.equal(shape(B), "h(chat:bot-a,files)", "a new tab loads the new key, not the old tab's tree");
A.run("persistTileLayout()");
assert.equal(writes.filter((w) => /:-?ratchet\.tileLayout$/.test(w)).length, 0, "the new code never writes or removes the old key");
assert.equal(JSON.parse(store.get("ratchet.tileLayout")).tileRoot.botId, "bot-b", "a rollback finds the old app's own tree");
assert.ok(store.has("ratchet.wsTileLayout"), "and its sidebar layout");
// An empty tree is saved, not removed, so the old key never seeds again.
A.run("state.tileRoot = null; state.focusedTileId = ''; persistTileLayout()");
assert.equal(stored(), "-");
const D = tab("D", "");
assert.equal(shape(D), "-", "no seed from the old key after the first save");
// A browser that ran this build before the new key: the flag without it.
fresh();
store.set("ratchet.sidebarMigrated", "1");
store.set("ratchet.tileLayout", JSON.stringify({ v: 1, tileRoot: { type: "split", id: "s1", dir: "horizontal", ratio: 0.7, a: { type: "leaf", id: "c1", botId: "bot-a", podId: "pod-1" }, b: { type: "leaf", id: "f1", kind: "files", podId: "pod-1", follow: true } }, focusedTileId: "c1" }));
const E = tab("E", "");
assert.equal(shape(E), "h(chat:bot-a,files)");
assert.equal(E.run("tileLayoutMigrationSettled"), true);
E.run("persistTileLayout()");
assert.equal(stored(), "h(chat:bot-a,files)", "carried over to the new key");

// 9. The save of the migrated tree fails (storage full for it, other writes
// still land): the tab keeps the migrated tree, the flag stays unset, nothing
// is retried beyond the tab's own later saves, and the next load migrates
// again from the old keys, once.
const files = (sb) => sb.run("collectToolTileLeaves(state.tileRoot)").length;
fresh();
oldSave("bot-a");
failKeys.add("ratchet.tileWorkspaces.v1");
A = tab("A", "");
boot(A);
assert.equal(migrate(A), true);
assert.equal(shape(A), "h(chat:bot-a,files)", "the tab runs on with the migrated tree");
assert.equal(store.has("ratchet.tileWorkspaces.v1"), false);
assert.equal(store.has("ratchet.sidebarMigrated"), false, "no flag without the stored tree");
assert.equal(writes.filter((w) => w === "A:ratchet.sidebarMigrated").length, 0, "the flag is not even written");
assert.equal(migrate(A), false, "no second migration in the same tab");
assert.equal(files(A), 1, "no duplicate tools");
A.run("persistTileLayout()");
assert.equal(writes.filter((w) => w === "A:ratchet.tileWorkspaces.v1").length, 2, "one write per save, no retry loop");
assert.equal(store.has("ratchet.sidebarMigrated"), false);
failKeys.clear(); // the next load: storage has room again
B = tab("B", "");
assert.equal(shape(B), "chat:bot-a", "the old key seeds again");
assert.equal(B.run("tileLayoutMigrationSettled"), false);
boot(B);
assert.equal(migrate(B), true);
assert.equal(stored(), "h(chat:bot-a,files)", "the tools are back, once");
assert.equal(store.get("ratchet.sidebarMigrated"), "1");
assert.equal(files(tab("B2", "")), 1);

// 9b. The storage frees up while the tab runs: its next save stores the tree
// and sets the flag; a later load is settled and migrates nothing more.
fresh();
oldSave("bot-a");
failKeys.add("ratchet.tileWorkspaces.v1");
A = tab("A", "");
boot(A);
assert.equal(migrate(A), true);
failKeys.clear();
A.run("persistTileLayout()");
assert.equal(stored(), "h(chat:bot-a,files)");
assert.equal(store.get("ratchet.sidebarMigrated"), "1", "the flag follows the first save that sticks");
const writesBefore = writes.length;
A.run("persistTileLayout()");
assert.deepEqual(writes.slice(writesBefore), ["A:ratchet.tileWorkspaces.v1"], "then saves are plain again");
const C2 = tab("C2", "");
assert.equal(C2.run("tileLayoutMigrationSettled"), true);
boot(C2);
assert.equal(migrate(C2), false);
assert.equal(files(C2), 1);

// 9c. The tree is stored but the flag's write fails: the stored document is
// the migration's record, so it stays, and the next load migrates nothing.
fresh();
oldSave("bot-a");
failKeys.add("ratchet.sidebarMigrated");
A = tab("A", "");
boot(A);
assert.equal(migrate(A), true);
assert.equal(stored(), "h(chat:bot-a,files)", "the migrated tree stays stored without the flag");
assert.equal(A.run("sidebarMigrationFlagPending"), true, "the flag is still owed");
// The user's own workspaces after it: later saves, the flag still failing,
// never remove the document.
A.run("state.tileRoot = { type: 'split', id: 'sx', dir: 'vertical', ratio: 0.5, a: state.tileRoot, b: { type: 'leaf', id: 'cx', botId: 'bot-b', podId: 'pod-1' } }");
A.run("persistTileLayout()");
assert.equal(stored(), "v(h(chat:bot-a,files),chat:bot-b)", "a later save keeps the document");
assert.equal(writes.filter((w) => w === "A:-ratchet.tileWorkspaces.v1").length, 0, "never removed");
B = tab("B", "");
assert.equal(B.run("tileLayoutMigrationSettled"), true, "the document settles the migration");
boot(B);
assert.equal(migrate(B), false, "no second migration");
assert.equal(shape(B), "v(h(chat:bot-a,files),chat:bot-b)", "the reload finds the user's layout");
assert.equal(files(B), 1);
failKeys.clear();
A.run("persistTileLayout()");
assert.equal(store.get("ratchet.sidebarMigrated"), "1", "the owed flag lands at the next save that can write it");
assert.equal(A.run("sidebarMigrationFlagPending"), false);

// 10. A browser that ran the app before workspaces: the flag and its tree
// under the v2 key. That tree becomes workspace 1; the v2 key is never written
// or removed, and is not read again once the workspaces are saved.
fresh();
store.set("ratchet.sidebarMigrated", "1");
const v2 = JSON.stringify({ v: 2, tileRoot: { type: "split", id: "s1", dir: "horizontal", ratio: 0.6, a: { type: "leaf", id: "c1", botId: "bot-b", podId: "pod-1" }, b: { type: "leaf", id: "t1", kind: "terminal", podId: "pod-1" } }, focusedTileId: "c1" });
store.set("ratchet.tileLayout.v2", v2);
A = tab("A", "");
assert.equal(shape(A), "h(chat:bot-b,terminal)", "the v2 tree is shown");
assert.equal(A.state.selectedBotId, "bot-b");
assert.equal(A.run("tileLayoutMigrationSettled"), true);
assert.equal(store.has("ratchet.tileWorkspaces.v1"), false, "nothing is written by loading");
boot(A);
assert.equal(migrate(A), false, "the sidebar was migrated before");
A.run("persistTileLayout()");
assert.equal(stored(), "h(chat:bot-b,terminal)", "the v2 tree is workspace 1");
assert.equal(JSON.parse(store.get("ratchet.tileWorkspaces.v1")).workspaces[0].tileRoot.b.id, "t1", "the terminal keeps its tile id (its tmux view)");
// A tab still running that app saves its own tree under v2: unseen here.
store.set("ratchet.tileLayout.v2", JSON.stringify({ v: 2, tileRoot: { type: "leaf", id: "z", botId: "bot-a", podId: "pod-1" }, focusedTileId: "z" }));
B = tab("B", "");
assert.equal(shape(B), "h(chat:bot-b,terminal)", "a new tab loads the workspaces, not v2");
B.run("persistTileLayout()");
assert.equal(writes.filter((w) => /:-?ratchet\.tileLayout(\.v2)?$/.test(w)).length, 0, "v2 and the old key are never written or removed");
assert.equal(JSON.parse(store.get("ratchet.tileLayout.v2")).tileRoot.id, "z", "a rollback finds the old tab's tree");
console.log("ok");
`
	cmd := exec.Command(nodeBin, "-e", script)
	cmd.Env = append(os.Environ(), "SEC_CODE="+code)
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("two-tab migration VM test failed: %v\n%s", err, out)
	}
	if !strings.Contains(string(out), "ok") {
		t.Fatalf("unexpected output: %s", out)
	}
}
