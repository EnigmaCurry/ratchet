package ui

import (
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"strings"
	"testing"
)

// Files state and Files tiles, run in a VM with the real app.js code: the Pod
// cache is shared by every Files view of a Pod and each view keeps its own
// open file; two Files tiles on one Pod show different files and share one
// directory listing (one fetch, both re-rendered); a following tile moves to
// another Pod and finds its old view again; a locked Pod keeps its tiles with
// the lock screen; closing a tile forgets its views only; and the Shift+click
// entry point adds a Files tile, or falls back when the grid is collapsed.
func TestFilesTilesVM(t *testing.T) {
	rec := httptest.NewRecorder()
	Handler().ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/app.js", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /app.js: status = %d", rec.Code)
	}
	appJS := rec.Body.String()

	// The Files pill's Shift+click is the entry point.
	if !strings.Contains(appJS, `if (e.shiftKey && el.dataset.view === "files") {`) || !strings.Contains(appJS, "if (pod) openFilesTileForPod(pod.id);") {
		t.Error(`app.js: Shift+click on the Files pill ("set-workspace-view", view "files") must open a Files tile`)
	}

	nodeBin := findNodeBinary()
	if nodeBin == "" {
		t.Skip("node binary not available for the Files tiles VM test")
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
		slice("function getWsState(podId)", "function cancelWorkspaceAutoRefresh(ws)"),
		slice("function renderWorkspacePaneIfVisible(podId)", "function syncWorkspacePane()"),
		slice("function filterInternalEntries(entries)", "async function ensureWorkspaceDir("),
		slice("function isAnyFilesViewVisibleForPod(podId)", "function isWorkspaceFilesVisibleForPod(podId)"),
		slice("function placeToolTileBeside(", "// ---- Files tiles ----"),
		slice("// ---- Files tiles ----", "function renderMain("),
	}, "\n")

	script := `
const assert = require("node:assert/strict");
const vm = require("node:vm");
const pods = [{ id: "p1", slug: "web" }, { id: "p2", slug: "infra" }];
const locked = new Set();
const fetches = [];
const renders = [];
const calls = { toast: [], wsView: [], unlock: [], render: 0, layout: [] };
const listing = (dir) => [{ name: "a.md", path: dir + "/a.md", is_dir: false, size: 1 }, { name: "b.txt", path: dir + "/b.txt", is_dir: false, size: 1 }];
const sidebarHost = { id: "ws-files-host", dataset: {}, innerHTML: "", isConnected: true, closest: () => null };
const sb = {
  state: { pods, workspaceByPod: new Map(), filesViews: new Map(), tileRoot: null, focusedTileId: "", focusedToolTileId: "" },
  activeWsContextMenu: null,
  WORKSPACE_AUTOREFRESH_DEBOUNCE_MS: 300,
  sidebarVisible: false,
  selectedPodId: "p1",
  collapsed: false,
  storageGet: () => null,
  clampWorkspaceGalleryZoom: (n) => n,
  loadPersistedOpenDirsForPod: () => [],
  persistOpenDirsForPod() {}, pruneOpenDir() {},
  $: (sel) => (sel === "#workspace-pane" ? { hidden: !sb.sidebarVisible } : null),
  workspaceFilesHost: () => sidebarHost,
  selectedPod: () => pods.find((p) => p.id === sb.selectedPodId) || null,
  isPodLocked: (p) => Boolean(p && locked.has(p.id)),
  isWorkspaceFilesVisibleForPod: (podId) => sb.sidebarVisible && podId === sb.selectedPodId,
  fetchWorkspaceDir: (podId, dir) => {
    fetches.push(podId + ":" + dir);
    return Promise.resolve(listing(dir));
  },
  wsSignature: (pod, ws) => JSON.stringify([pod.id, Boolean(ws.locked || locked.has(pod.id)), ws.hydratedTree, ws.hydratingTree, ws.filePath, [...ws.dirEntries.keys()].sort(), [...ws.openDirs].sort()]),
  renderWorkspacePane: (pod, ws) => {
    const h = sb.filesViewHost(ws);
    if (!h) return;
    h.dataset.podId = pod.id;
    h.dataset.signature = sb.wsSignature(pod, ws);
    const rows = (ws.dirEntries.get("/workspace") || []).map((e) => e.name).join(",");
    h.innerHTML = locked.has(pod.id) || ws.locked ? "LOCKED" : "file=" + ws.filePath + " rows=" + rows;
    renders.push(ws.viewId + "@" + pod.id);
  },
  renderWorkspaceTree: (pod, ws) => sb.renderWorkspacePane(pod, ws),
  renderWorkspaceViewer: (pod, ws) => sb.renderWorkspacePane(pod, ws),
  closeWorkspaceFile: (ws) => { ws.filePath = ""; ws.dirPath = ""; ws.file = null; },
  closeWorkspaceContextMenu() {},
  cancelWorkspaceAutoRefresh() {},
  ensureWorkspaceDir() {},
  flushWorkspaceAutoRefresh() {},
  openWorkspaceTarget: (podId, path, opts) => { opts.view.filePath = path; },
  isDemoMode: () => false,
  applyWorkspaceSplit() {}, isWorkspaceTerminalVisible: () => false, fitActiveTerminal() {},
  syncFilesViewLayoutFor: (ws) => calls.layout.push(ws.viewId),
  requestAnimationFrame: (fn) => fn(),
  setTimeout: () => 0, clearTimeout() {},
  computeChatTilingCollapsed: () => sb.collapsed,
  toast: (m) => calls.toast.push(m),
  setWorkspaceView: (v, o) => calls.wsView.push(v + (o && o.force ? "!" : "")),
  openUnlockPodModal: (id) => calls.unlock.push(id),
  getTileElById: () => null,
  persistTileLayout() {},
  renderMain() { calls.render++; },
};
vm.createContext(sb);
vm.runInContext(process.env.SEC_CODE, sb);
const run = (src) => vm.runInContext(src, sb);
const flush = async () => { for (let i = 0; i < 6; i++) await new Promise((r) => setImmediate(r)); };

// A Files tile's DOM: a .chat-tile holding a .files-tile-host.
function tileEl(id) {
  const el = { dataset: { tileId: id, filesView: id } };
  const host = {
    dataset: { filesView: id },
    innerHTML: "",
    isConnected: true,
    closest: (s) => (s === "[hidden]" ? null : s === ".chat-tile" ? el : s === ".ws-files-host[data-files-view]" ? host : null),
  };
  el.querySelector = (s) => (s === ".files-tile-host" ? host : null);
  el.host = host;
  return el;
}
const reconcile = (el, podId) => run("reconcileFilesTileEl")(el, { id: el.dataset.tileId, kind: "files", podId }, pods.find((p) => p.id === podId) || null);
const view = (id, podId) => run("getFilesView")(id, podId);

(async () => {
  // ---- The split: one Pod cache, a view per Files view and Pod.
  const side = run("getWsState")("p1");
  const v1 = view("T1", "p1");
  const cache = run("getWsPodCache")("p1");
  assert.equal(side, view("sidebar", "p1"), "getWsState is the sidebar's view");
  assert.equal(v1.dirEntries, cache.dirEntries, "a view reads the Pod cache's listings");
  assert.equal(side.openDirs, v1.openDirs, "every view of a Pod shares its open folders");
  v1.locked = true;
  assert.equal(cache.locked, true, "a view writes through to the cache");
  v1.locked = false;
  v1.filePath = "/workspace/x";
  assert.equal(side.filePath, "", "the open file is the view's own");
  assert.equal(cache.filePath, undefined, "the cache holds no view state");
  assert.notEqual(view("T1", "p2").dirEntries, v1.dirEntries, "another Pod has its own cache");
  assert.deepEqual(Array.from(run("filesViewsOfPod")("p1")).map((w) => w.viewId).sort(), ["T1", "sidebar"]);
  v1.filePath = "";
  sb.state.filesViews.clear();
  sb.state.workspaceByPod.clear();

  // ---- Two Files tiles on p1: one listing fetch, both drawn from it.
  const A = tileEl("A"), B = tileEl("B");
  reconcile(A, "p1");
  reconcile(B, "p1");
  assert.equal(A.host.dataset.viewPodId, "p1");
  assert.equal(B.host.dataset.viewPodId, "p1");
  await flush();
  assert.deepEqual(fetches, ["p1:/workspace"], "one /workspace fetch for both tiles");
  assert.equal(A.host.innerHTML, "file= rows=a.md,b.txt");
  assert.equal(B.host.innerHTML, "file= rows=a.md,b.txt");
  const va = view("A", "p1"), vb = view("B", "p1");
  assert.equal(va.dirEntries, vb.dirEntries, "the two tiles share the Pod's listing");

  // Different files in each, drawn per tile; the sidebar's view is untouched.
  va.filePath = "/workspace/a.md";
  vb.filePath = "/workspace/b.txt";
  run("syncFilesTiles")();
  assert.equal(A.host.innerHTML, "file=/workspace/a.md rows=a.md,b.txt");
  assert.equal(B.host.innerHTML, "file=/workspace/b.txt rows=a.md,b.txt");
  assert.equal(run("getWsState")("p1").filePath, "");
  // Nothing changed: no re-render, only a layout sync.
  renders.length = 0;
  run("syncFilesTiles")();
  assert.deepEqual(renders, [], "an unchanged tile is not re-rendered");

  // The element-to-view lookup finds each tile's own view.
  const rowIn = (el) => ({ closest: (s) => (s === ".ws-files-host[data-files-view]" ? el.host : null) });
  assert.equal(run("filesViewForEl")(rowIn(A)), va);
  assert.equal(run("filesViewForEl")(rowIn(B)), vb);
  assert.equal(run("filesViewForEl")({ closest: () => null }), run("getWsState")("p1"), "outside a tile: the sidebar's view of the selected Pod");

  // A refresh (or an auto-refresh) fetches once and redraws both tiles.
  renders.length = 0;
  fetches.length = 0;
  await run("hydrateWorkspaceTree")("p1", { force: true });
  assert.deepEqual(fetches, ["p1:/workspace"]);
  assert.ok(renders.includes("A@p1") && renders.includes("B@p1"), "both tiles redraw from the one fetch: " + renders);

  // ---- Following: B moves to p2 with a view of its own, and back finds its p1 view.
  fetches.length = 0;
  reconcile(B, "p2");
  await flush();
  assert.equal(B.host.dataset.viewPodId, "p2");
  assert.deepEqual(fetches, ["p2:/workspace"]);
  assert.equal(B.host.innerHTML, "file= rows=a.md,b.txt");
  assert.equal(A.host.innerHTML, "file=/workspace/a.md rows=a.md,b.txt", "the pinned tile stays");
  reconcile(B, "p1");
  assert.equal(B.host.innerHTML, "file=/workspace/b.txt rows=a.md,b.txt", "back on p1, B finds its own file again");
  assert.equal(fetches.length, 1, "no refetch of p1's cached listing");

  // A Pod that no longer exists.
  reconcile(B, "gone");
  assert.equal(B.host.innerHTML, '<div class="ws-loading">This Pod no longer exists.</div>');
  reconcile(B, "p1");

  // ---- Locked Pod: the tiles stay with the lock screen; files are closed.
  locked.add("p1");
  run("syncFilesTiles")();
  assert.equal(A.host.innerHTML, "LOCKED");
  assert.equal(B.host.innerHTML, "LOCKED");
  assert.equal(va.filePath, "");
  assert.equal(va.dirEntries.size, 0, "the Pod's listings are dropped");
  assert.ok(run("filesTileHosts").has("A") && run("filesTileHosts").has("B"), "the tiles stay");
  // Unlocked: hydrated again.
  locked.delete("p1");
  run("getWsPodCache")("p1").locked = true;
  fetches.length = 0;
  run("syncFilesTiles")();
  await flush();
  assert.deepEqual(fetches, ["p1:/workspace"]);
  assert.equal(A.host.innerHTML, "file= rows=a.md,b.txt");

  // ---- A hidden tile is not drawn.
  const C = tileEl("C");
  C.host.closest = (s) => (s === "[hidden]" ? {} : null);
  reconcile(C, "p1");
  assert.equal(C.host.innerHTML, "", "a tile in a hidden branch is not drawn");

  // ---- Closing a tile forgets its views only.
  run("disposeFilesTile")("B");
  assert.ok(!run("filesTileHosts").has("B"));
  assert.ok(![...sb.state.filesViews.values()].some((w) => w.viewId === "B"), "B's views are gone");
  assert.ok([...sb.state.filesViews.values()].some((w) => w.viewId === "A"), "A's view stays");
  assert.ok(sb.state.workspaceByPod.has("p1"), "the Pod cache stays");

  // ---- Entry point: a Files tile beside the focused tile; locked asks to
  // unlock; a collapsed grid opens the sidebar's Files instead.
  sb.state.tileRoot = { type: "leaf", id: "L1", botId: "b1", podId: "p1" };
  sb.state.focusedTileId = "L1";
  run("openFilesTileForPod")("p1");
  const leaves = run("collectTileLeaves")(sb.state.tileRoot);
  const files = leaves.filter((l) => l.kind === "files");
  assert.equal(files.length, 1);
  assert.equal(files[0].podId, "p1");
  assert.equal(sb.state.focusedToolTileId, files[0].id, "the new tile is focused");
  assert.equal(calls.render, 1);
  run("openFilesTileForPod")("p1");
  assert.equal(run("collectTileLeaves")(sb.state.tileRoot).filter((l) => l.kind === "files").length, 2, "several Files tiles per Pod");
  locked.add("p2");
  run("openFilesTileForPod")("p2");
  assert.deepEqual(calls.unlock, ["p2"]);
  sb.collapsed = true;
  run("openFilesTileForPod")("p1");
  assert.equal(run("collectTileLeaves")(sb.state.tileRoot).filter((l) => l.kind === "files").length, 2, "no tile when the grid is collapsed");
  assert.deepEqual(calls.wsView, ["files!"]);
  assert.ok(/wider window/.test(calls.toast[0]));
  console.log("ok");
})().catch((e) => { console.error(e); process.exit(1); });
`
	cmd := exec.Command(nodeBin, "-e", script)
	cmd.Env = append(os.Environ(), "SEC_CODE="+code)
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("Files tiles VM test failed: %v\n%s", err, out)
	}
	if !strings.Contains(string(out), "ok") {
		t.Fatalf("unexpected output: %s", out)
	}
}
