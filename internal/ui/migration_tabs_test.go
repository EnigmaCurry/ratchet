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
// VM contexts sharing one localStorage.
func TestSidebarMigrationAcrossTabsVM(t *testing.T) {
	_, slice := appJSForVM(t)
	nodeBin := findNodeBinary()
	if nodeBin == "" {
		t.Skip("node binary not available for the two-tab migration VM test")
	}
	code := strings.Join([]string{
		tilesScriptForVM(t),
		`const CHAT_TILE_LAYOUT_KEY = "ratchet.tileLayout";`,
		`const WS_TILE_LAYOUT_KEY = "ratchet.wsTileLayout";`,
		`const SIDEBAR_MIGRATED_KEY = "ratchet.sidebarMigrated";`,
		slice("function persistTileLayout()", "// ---------------------------------------------------------------------------\n// 1c."),
		slice("// 1c. Tool tiles", "// The grid's layout mode for `root`"),
	}, "\n")
	script := `
const assert = require("node:assert/strict");
const vm = require("node:vm");
const store = new Map();
const writes = [];
const pods = [{ id: "pod-1", bots: [{ id: "bot-a" }, { id: "bot-b" }] }];
const microtasks = [];
const flush = () => { while (microtasks.length) microtasks.shift()(); };
const tab = (name, selectedBotId) => {
  const sb = {
    name,
    state: { tileRoot: null, focusedTileId: "", focusedToolTileId: "", narrowTileId: "", selectedBotId, pods: [], me: { username: "u" }, podPreviewEnabled: false, podPreviewCdpEnabled: false },
    window: { innerWidth: 1600 },
    document: { documentElement: { clientWidth: 0 } },
    initialDeepLinkHandled: false,
    renders: 0,
    queueMicrotask: (fn) => microtasks.push(fn),
    storageGet: (k) => (store.has(k) ? store.get(k) : null),
    storageSet: (k, v) => { writes.push(name + ":" + k); store.set(k, String(v)); },
    storageRemove: (k) => { writes.push(name + ":-" + k); store.delete(k); },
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
const stored = () => { const t = JSON.parse(store.get("ratchet.tileLayout") || "null"); const s = (n) => !n ? "-" : n.type === "split" ? n.dir[0] + "(" + s(n.a) + "," + s(n.b) + ")" : n.kind ? n.kind : "chat:" + n.botId; return t ? s(t.tileRoot) : "none"; };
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
assert.equal(store.has("ratchet.tileLayout"), false, "an unsettled tab saves nothing");
boot(A);
assert.equal(migrate(A), true);
assert.equal(stored(), "h(chat:bot-a,files)");
assert.deepEqual(writes.filter((w) => w.startsWith("A:")), ["A:ratchet.tileLayout", "A:ratchet.sidebarMigrated"], "the tree is stored before the flag");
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
assert.equal(store.has("ratchet.tileLayout"), false);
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
B.storageGet = (k) => (k === "ratchet.sidebarMigrated" ? null : getBefore(k)); // B read the flag just before A wrote it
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
